package mcp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// The identity of a held profile never comes from a tool argument: an argument
// comes from the model. It is bound by the trusted server-side caller (the
// calling server) in a signed context, verified here with a key the model never
// sees. Without a verified context every profile operation is refused (fail
// closed).
//
// The context travels in the X-Maurice-Profile-Context header on HTTP, and in
// the _meta of the tools/call on every transport (stdio, the sidecar's MQTT
// relay, SSE): the _meta key is the same signed token (AGENT-2146).
const (
	profileContextHeader  = "X-Maurice-Profile-Context"
	profileContextMetaKey = "agentmaurice.profile_context/v1"
	profileContextKeyFile = "BROWSER_PROFILE_CONTEXT_KEY_FILE"
	profileContextMaxTTL  = 5 * time.Minute
	profileContextMaxKeys = 8
	profileContextMaxSize = 4096
)

const (
	profileScopeControl = "control"
	profileScopeUse     = "use"
)

type profileContextPayload struct {
	Person     string   `json:"p"`
	Entity     string   `json:"e"`
	Origin     string   `json:"o"`
	IdP        []string `json:"i,omitempty"`
	Profile    string   `json:"r"`
	Scope      string   `json:"s"`
	Tool       string   `json:"t,omitempty"`
	Operation  string   `json:"n,omitempty"`
	Capability string   `json:"c,omitempty"`
	ArgsDigest string   `json:"d,omitempty"`
	OpenPath   string   `json:"w,omitempty"`
	DeadlineMS int64    `json:"l,omitempty"`
	KeyID      string   `json:"k"`
	Expiry     int64    `json:"x"`
	Aud        string   `json:"a"`
}

// profileContextAudience is versioned: a context of the previous shape (no
// origin, no scope) is refused.
const profileContextAudience = "browser-profile/v2"

var errProfileContext = errors.New("profile_context_invalid")

// ProfileContextClaims is what the trusted caller binds outside the model.
type ProfileContextClaims struct {
	Person string
	Entity string
	// Origin is the entity's own site (scheme://host[:port]), bound by the
	// caller; IdP are its declared identity-provider origins.
	Origin string
	IdP    []string
	// Scope is "control" (browser_profile_open|status|close, with Tool and a
	// unique Operation, claimed at the authority) or "use".
	Scope     string
	Tool      string
	Operation string
	// Capability and ArgsDigest are set for browser_capability_run only: the
	// capability the call named and capabilityArgumentsDigest of its arguments.
	Capability string
	ArgsDigest string
	// OpenPath is the path a capability run opens first ("" for none).
	OpenPath string
	// DeadlineMS is the operation budget of a capability run (0: default).
	DeadlineMS int64
	KeyID      string
	Expiry     time.Time
}

// keyRing holds the context keys by identifier. The file is re-read when it
// changes, so a rotation takes effect without a restart: put the new key in the
// file, let the issuer sign with it, then remove the old one once the longest
// context lifetime has passed.
type keyRing struct {
	path string
	mu   sync.Mutex
}

func newKeyRing(path string) *keyRing { return &keyRing{path: path} }

// loadProfileContextKeys is the key ring configured by the environment; nil
// disables the context (profile operations are then refused).
func loadProfileContextKeys() *keyRing {
	path := strings.TrimSpace(os.Getenv(profileContextKeyFile))
	if path == "" {
		return nil
	}
	return newKeyRing(path)
}

// parseKeyFile reads "kid=secret" lines. Blank lines and # comments are
// skipped. A key shorter than 32 bytes, a duplicate identifier or more than
// profileContextMaxKeys keys make the whole file unusable (fail closed).
func parseKeyFile(raw []byte) map[string][]byte {
	keys := map[string][]byte{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		kid, secret, ok := strings.Cut(line, "=")
		kid, secret = strings.TrimSpace(kid), strings.TrimSpace(secret)
		if !ok || kid == "" || len(kid) > 64 || !shared.ValidIdentityRef(kid) || len(secret) < 32 {
			return nil
		}
		if _, dup := keys[kid]; dup || len(keys) >= profileContextMaxKeys {
			return nil
		}
		keys[kid] = []byte(secret)
	}
	if len(keys) == 0 {
		return nil
	}
	return keys
}

func (r *keyRing) key(kid string) []byte {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Read on every use: the file is a few lines, and a cache keyed on size and
	// modification time would keep a retired key alive when a rotation leaves
	// both unchanged.
	info, err := os.Stat(r.path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil
	}
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return nil
	}
	return parseKeyFile(raw)[kid]
}

func keyringOf(keys map[string][]byte) func(string) []byte {
	return func(kid string) []byte { return keys[kid] }
}

// SignProfileContext builds the token. It is the contract for the trusted
// caller (and for tests); it is not an MCP tool.
func SignProfileContext(key []byte, c ProfileContextClaims) (string, error) {
	person, entity := c.Person, c.Entity
	ref, err := profile.Ref(person, entity)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(profileContextPayload{
		Person: person, Entity: entity, Origin: c.Origin, IdP: c.IdP, Profile: ref,
		Scope: c.Scope, Tool: c.Tool, Operation: c.Operation, Capability: c.Capability, ArgsDigest: c.ArgsDigest, OpenPath: c.OpenPath, DeadlineMS: c.DeadlineMS, KeyID: c.KeyID,
		Expiry: c.Expiry.Unix(), Aud: profileContextAudience,
	})
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(body))
	return body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// verifyProfileContext checks the token against the key named by its own key
// identifier. The identifier is read before the signature, but it only selects
// among keys the operator configured: an unknown identifier is refused.
func verifyProfileContext(keys func(string) []byte, value string, now time.Time) (shared.TrustedProfile, error) {
	if keys == nil || len(value) > profileContextMaxSize {
		return shared.TrustedProfile{}, errProfileContext
	}
	value = strings.TrimSpace(value)
	body, sig, ok := strings.Cut(value, ".")
	if !ok {
		return shared.TrustedProfile{}, errProfileContext
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return shared.TrustedProfile{}, errProfileContext
	}
	var p profileContextPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.Aud != profileContextAudience {
		return shared.TrustedProfile{}, errProfileContext
	}
	key := keys(p.KeyID)
	if len(key) == 0 {
		return shared.TrustedProfile{}, errProfileContext
	}
	given, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return shared.TrustedProfile{}, errProfileContext
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(body))
	if !hmac.Equal(given, mac.Sum(nil)) {
		return shared.TrustedProfile{}, errProfileContext
	}
	exp := time.Unix(p.Expiry, 0)
	if !now.Before(exp) || exp.After(now.Add(profileContextMaxTTL)) {
		return shared.TrustedProfile{}, errProfileContext
	}
	if !shared.ValidIdentityRef(p.Person) || !shared.ValidIdentityRef(p.Entity) {
		return shared.TrustedProfile{}, errProfileContext
	}
	ref, err := profile.Ref(p.Person, p.Entity)
	if err != nil || ref != p.Profile {
		return shared.TrustedProfile{}, errProfileContext
	}
	origin, ok := canonicalOrigin(p.Origin)
	if !ok {
		return shared.TrustedProfile{}, errProfileContext
	}
	idp := make([]string, 0, len(p.IdP))
	for _, o := range p.IdP {
		c, ok := canonicalOrigin(o)
		if !ok || len(idp) >= 16 {
			return shared.TrustedProfile{}, errProfileContext
		}
		idp = append(idp, c)
	}
	switch p.Scope {
	case profileScopeControl:
		if !isProfileControlTool(p.Tool) || !shared.ValidIdentityRef(p.Operation) {
			return shared.TrustedProfile{}, errProfileContext
		}
		// A capability run is bound to one capability and one set of
		// arguments (AGENT-2190); no other tool carries that binding.
		if p.Tool == capabilityRunToolName {
			if !capabilityRefRe.MatchString(p.Capability) || !argsDigestRe.MatchString(p.ArgsDigest) {
				return shared.TrustedProfile{}, errProfileContext
			}
		} else if p.Capability != "" || p.ArgsDigest != "" || p.OpenPath != "" || p.DeadlineMS != 0 {
			return shared.TrustedProfile{}, errProfileContext
		}
	case profileScopeUse:
		if p.Tool != "" || p.Operation != "" || p.Capability != "" || p.ArgsDigest != "" || p.OpenPath != "" || p.DeadlineMS != 0 {
			return shared.TrustedProfile{}, errProfileContext
		}
	default:
		return shared.TrustedProfile{}, errProfileContext
	}
	return shared.TrustedProfile{
		Person: p.Person, Entity: p.Entity, Origin: origin, IdPOrigins: idp, ProfileRef: ref,
		Scope: p.Scope, Tool: p.Tool, Operation: p.Operation, Grant: value,
		CapabilityRef: p.Capability, ArgumentsDigest: p.ArgsDigest, OpenPath: p.OpenPath, DeadlineMS: p.DeadlineMS,
	}, nil
}

// canonicalOrigin accepts only an origin already in canonical form
// (scheme://host[:port], lower case, no path), over https, or http on loopback.
func canonicalOrigin(raw string) (string, bool) {
	o := profile.OriginOf(raw)
	if p := portOf(o); p != "" && !validPort(p) {
		// Normalised before anything else: no leading zero, in range.
		return "", false
	}
	if o == "" || o != raw || strings.HasSuffix(o, ":443") && strings.HasPrefix(o, "https://") || strings.HasSuffix(o, ":80") && strings.HasPrefix(o, "http://") {
		// A default port is another spelling of the same origin: refused.
		return "", false
	}
	switch {
	case strings.HasPrefix(o, "https://"):
		return o, true
	case strings.HasPrefix(o, "http://"):
		host := strings.TrimPrefix(o, "http://")
		if i := strings.LastIndex(host, ":"); i >= 0 && !strings.HasSuffix(host, "]") {
			host = host[:i]
		}
		if host == "localhost" || host == "127.0.0.1" || host == "[::1]" {
			return o, true
		}
	}
	return "", false
}

func isProfileControlTool(name string) bool {
	switch name {
	case "browser_profile_open", "browser_profile_status", "browser_profile_close", capabilityRunToolName:
		return true
	}
	return false
}

// profileContextMiddleware verifies the signed header. A header that is
// present but invalid is rejected outright; an absent header leaves the
// request without identity.
func profileContextMiddleware(keys func(string) []byte, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if value := r.Header.Get(profileContextHeader); value != "" {
			p, err := verifyProfileContext(keys, value, time.Now())
			if err != nil {
				http.Error(w, "profile context refused", http.StatusUnauthorized)
				return
			}
			r = r.WithContext(shared.WithTrustedProfile(r.Context(), p))
		}
		next.ServeHTTP(w, r)
	})
}

// contextFromMeta returns the signed context carried in the _meta of a
// tools/call, if any. present is true when the key exists, even if invalid.
func contextFromMeta(request mcp.CallToolRequest) (value string, present bool) {
	if request.Params.Meta == nil || request.Params.Meta.AdditionalFields == nil {
		return "", false
	}
	raw, ok := request.Params.Meta.AdditionalFields[profileContextMetaKey]
	if !ok {
		return "", false
	}
	s, _ := raw.(string)
	return s, true
}

// bindTrustedProfile makes the verified identity of a tools/call available to
// the handlers. The header (HTTP) and the _meta (every transport) carry the
// same token; when both are present they must be the same token.
func bindTrustedProfile(ctx context.Context, keys func(string) []byte, request mcp.CallToolRequest) (context.Context, error) {
	headerCtx, hasHeader := shared.TrustedProfileFromContext(ctx)
	value, hasMeta := contextFromMeta(request)
	if !hasMeta {
		return ctx, nil
	}
	p, err := verifyProfileContext(keys, value, time.Now())
	if err != nil {
		return ctx, errProfileContext
	}
	if hasHeader && headerCtx.Grant != p.Grant {
		return ctx, errProfileContext
	}
	return shared.WithTrustedProfile(ctx, p), nil
}

// trustedProfileRef is the profile reference of the verified identity.
func trustedProfileRef(ctx context.Context) (string, error) {
	p, ok := shared.TrustedProfileFromContext(ctx)
	if !ok {
		return "", errors.New("profile_context_required: held sessions need a trusted caller context")
	}
	return p.ProfileRef, nil
}

// authorizeProfileKey refuses a profile session_key that is not the verified
// identity's own.
func authorizeProfileKey(ctx context.Context, sessionKey string) error {
	want, err := trustedProfileRef(ctx)
	if err != nil {
		return err
	}
	if sessionKey != want {
		return errors.New("profile_forbidden: this profile does not belong to the caller")
	}
	return nil
}

// authorizeProfileScope checks that a verified context was issued for this
// very tool: a control context is bound to one tool and one operation, a use
// context never opens, reads the status of or closes a profile.
func authorizeProfileScope(ctx context.Context, tool string) error {
	p, ok := shared.TrustedProfileFromContext(ctx)
	if !ok {
		return errors.New("profile_context_required: held sessions need a trusted caller context")
	}
	if isProfileControlTool(tool) {
		if p.Scope != profileScopeControl || p.Tool != tool {
			return errors.New("profile_forbidden: this context was not issued for " + tool)
		}
		return nil
	}
	if p.Scope != profileScopeUse {
		return errors.New("profile_forbidden: this context was not issued for session use")
	}
	return nil
}

// originsOf lists origins in a stable order for messages and tests.
func originsOf(p shared.TrustedProfile) []string {
	out := append([]string{p.Origin}, p.IdPOrigins...)
	sort.Strings(out)
	return out
}

// portOf is the port of a canonical-looking origin, "" when it has none.
func portOf(o string) string {
	host := o[strings.Index(o, "://")+3:]
	if strings.HasPrefix(host, "[") {
		if i := strings.Index(host, "]:"); i >= 0 {
			return host[i+2:]
		}
		return ""
	}
	if i := strings.LastIndex(host, ":"); i >= 0 {
		return host[i+1:]
	}
	return ""
}

// validPort accepts a decimal port from 1 to 65535 without a leading zero.
func validPort(p string) bool {
	if p == "" || p[0] == '0' || len(p) > 5 {
		return false
	}
	n := 0
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}
