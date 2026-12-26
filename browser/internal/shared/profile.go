package shared

import (
	"context"
	"regexp"
	"strings"
)

// canonicalRefRE is the only accepted form of a person or entity identifier.
// There is no trimming and no case folding: a value that is not already in
// canonical form is refused, so "alice" and "alice " can never be two spellings
// of one identity nor two different profiles by accident (AGENT-2146).
var canonicalRefRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)

// ValidIdentityRef reports whether v is a canonical person or entity identifier.
func ValidIdentityRef(v string) bool { return canonicalRefRE.MatchString(v) }

// ProfileKeyPrefix marks a session key that is bound to a held profile (one
// browser profile per person and per entity, AGENT-1971 HOME-SI-02).
const ProfileKeyPrefix = "profile:"

// IsProfileSessionKey reports whether the key names a held profile.
func IsProfileSessionKey(key string) bool {
	return strings.HasPrefix(strings.TrimSpace(key), ProfileKeyPrefix)
}

// ProfileLoginStep is a single private form submission, never an MCP request.
// It must not be logged, persisted or returned to the caller.
type ProfileLoginStep struct {
	Origin, UsernameSelector, PasswordSelector, ButtonSelector string
	Username, Password                                         string `json:"-"`
}

func (ProfileLoginStep) String() string { return "profile login [REDACTED]" }

// SessionCookie is the portable form of a browser cookie. It is secret
// material: it is only ever written to the sealed store, never to a log, a
// tool result or a transcript.
type SessionCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires,omitempty"`
	HTTPOnly bool    `json:"http_only,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
	SameSite string  `json:"same_site,omitempty"`
}

// String never prints the value.
func (c SessionCookie) String() string {
	return "cookie{" + c.Name + "@" + c.Domain + ",value=REDACTED}"
}

type trustedProfileKey struct{}

// TrustedProfile is the person and entity a trusted server-side caller bound to
// the request, outside the model (a signed context header).
type TrustedProfile struct {
	Person string
	Entity string
	// Origin is the entity's own site, bound by the server that issued the
	// context (never by a tool argument); IdPOrigins are the identity-provider
	// origins it declared for that entity.
	Origin     string
	IdPOrigins []string
	// ProfileRef is the profile the context was issued for.
	ProfileRef string
	// Scope is "control" (open, status, close: needs the authority) or "use".
	Scope string
	// Tool is the tool a control context was issued for.
	Tool string
	// Operation is the unique operation reference of a control context.
	Operation string
	// CapabilityRef and ArgumentsDigest bind a browser_capability_run context
	// to the capability the call named ("id" or "id@version") and to the
	// canonical digest of its arguments (AGENT-2190). Empty for other tools.
	CapabilityRef   string
	ArgumentsDigest string
	// OpenPath is the path the run was signed to open first ("" for none).
	OpenPath string
	// DeadlineMS is the operation budget the run was signed for (0: default).
	DeadlineMS int64
	// Grant is the verified context token, presented to the authority.
	Grant string
}

// WithTrustedProfile stores the verified identity in the request context.
func WithTrustedProfile(ctx context.Context, p TrustedProfile) context.Context {
	return context.WithValue(ctx, trustedProfileKey{}, p)
}

// TrustedProfileFromContext returns the verified identity, if any.
func TrustedProfileFromContext(ctx context.Context) (TrustedProfile, bool) {
	if ctx == nil {
		return TrustedProfile{}, false
	}
	p, ok := ctx.Value(trustedProfileKey{}).(TrustedProfile)
	return p, ok && p.Person != "" && p.Entity != ""
}
