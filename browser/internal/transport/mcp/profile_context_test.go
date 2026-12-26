package mcp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
)

var testContextKey = []byte("0123456789abcdef0123456789abcdef-key")

const testKeyID = "k1"

func testKeys() func(string) []byte {
	return keyringOf(map[string][]byte{testKeyID: testContextKey})
}

// fakeAuthority is an in-memory control authority: one dispatch per operation.
type fakeAuthority struct {
	mu     sync.Mutex
	phases []string
	ops    map[string]int
	deny   string
	// bindings are what the claims and the begins presented, in order.
	bindings []profileClaimBinding
}

func (f *fakeAuthority) Claim(_ context.Context, grant string, b profileClaimBinding) (profileAuthorityDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phases = append(f.phases, "claim:"+b.Tool+":"+b.Person+":"+b.Entity)
	f.bindings = append(f.bindings, b)
	if f.deny == "claim" {
		return profileAuthorityDecision{}, errors.New("denied")
	}
	if f.ops == nil {
		f.ops = map[string]int{}
	}
	f.ops[b.Operation]++
	if f.ops[b.Operation] > 1 {
		return profileAuthorityDecision{}, errors.New("operation already claimed")
	}
	return profileAuthorityDecision{Decision: "reserved", Generation: 1}, nil
}

func (f *fakeAuthority) Begin(_ context.Context, _ string, g int64, b profileClaimBinding) (profileAuthorityDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phases = append(f.phases, "begin")
	f.bindings = append(f.bindings, b)
	if f.deny == "begin" {
		return profileAuthorityDecision{}, errors.New("denied")
	}
	return profileAuthorityDecision{Decision: "dispatch", Generation: g, ProofChallenge: "proof"}, nil
}

func (f *fakeAuthority) Confirm(_ context.Context, _ string, _ int64, o profileObservation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phases = append(f.phases, "confirm:"+o.Outcome)
	return nil
}

var opCounter atomic.Int64

func claimsFor(person, entity string, ttl time.Duration, tool string) ProfileContextClaims {
	c := ProfileContextClaims{Person: person, Entity: entity, Origin: "https://example.test", KeyID: testKeyID,
		Expiry: time.Now().Add(ttl), Scope: profileScopeUse}
	if isProfileControlTool(tool) {
		c.Scope, c.Tool = profileScopeControl, tool
		c.Operation = fmt.Sprintf("op%d", opCounter.Add(1))
		if tool == capabilityRunToolName {
			c.Capability, c.ArgsDigest = "record.open", capabilityArgumentsDigest(map[string]string{"name": "x"})
		}
	}
	return c
}

func profileTestHandler(t *testing.T) http.Handler {
	t.Helper()
	cfg := &config.BrowserConfig{CDPEndpoint: "ws://127.0.0.1:1", PoolMode: "single", PoolSize: 1,
		SessionIdleTTL: time.Hour, AcquireTimeout: time.Second, MaxQueueDepth: 1, SelectionPolicy: "least_loaded"}
	m := business.NewBrowserManager(cfg, zap.NewNop())
	modern := newModernMCPServer("browser-mcp", "1.0.0")
	s := &Server{
		browserManager: m,
		mcpServer:      server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)),
		modernServer:   modern,
		logger:         zap.NewNop(),
		contextKeys:    testKeys(),
		authority:      &fakeAuthority{},
	}
	s.registerTools()
	return profileContextMiddleware(testKeys(), modern.Handler())
}

// callProfileTool posts a tools/call and returns the HTTP status and the tool text.
func callProfileTool(t *testing.T, h http.Handler, header, tool string, args map[string]any) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args, "_meta": modernMeta(modernProtocolVersion)}})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", tool)
	if header != "" {
		req.Header.Set(profileContextHeader, header)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func signed(person, entity string, ttl time.Duration, tool ...string) string {
	t := ""
	if len(tool) > 0 {
		t = tool[0]
	}
	v, err := SignProfileContext(testContextKey, claimsFor(person, entity, ttl, t))
	if err != nil {
		panic(err)
	}
	return v
}

func TestProfileToolsRefuseModelSuppliedIdentity(t *testing.T) {
	h := profileTestHandler(t)
	openArgs := map[string]any{"check_url": "https://example.test/", "logged_in_selector": "#me"}

	// No trusted context: fail closed.
	if _, out := callProfileTool(t, h, "", "browser_profile_open", openArgs); !strings.Contains(out, "profile_context_required") {
		t.Fatalf("no context: %s", out)
	}
	// The model supplies another person's profile as arguments: refused, even
	// with a valid context for someone else.
	args := map[string]any{"person_ref": "victim", "entity_ref": "acme", "check_url": "https://example.test/", "logged_in_selector": "#me"}
	if _, out := callProfileTool(t, h, signed("attacker", "acme", time.Minute, "browser_profile_open"), "browser_profile_open", args); !strings.Contains(out, "profile_forbidden") {
		t.Fatalf("argument identity accepted: %s", out)
	}
	// A valid context passes authorization (the sealed store is not configured
	// in this test, which is the next, distinct refusal).
	if _, out := callProfileTool(t, h, signed("attacker", "acme", time.Minute, "browser_profile_open"), "browser_profile_open", openArgs); !strings.Contains(out, "profile_vault_unavailable") {
		t.Fatalf("valid context refused: %s", out)
	}
}

func TestAnotherPersonsProfileIsNeverServed(t *testing.T) {
	h := profileTestHandler(t)
	victim, _ := profile.Ref("victim", "acme")
	own := signed("attacker", "acme", time.Minute)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"browser_profile_status", map[string]any{"profile_ref": victim}},
		{"browser_profile_close", map[string]any{"profile_ref": victim}},
		{"browser_navigate", map[string]any{"url": "https://example.test/", "session_key": victim}},
		{"browser_get_text", map[string]any{"selector": "body", "session_key": victim}},
	} {
		header := own
		if isProfileControlTool(tc.tool) {
			header = signed("attacker", "acme", time.Minute, tc.tool)
		}
		if _, out := callProfileTool(t, h, header, tc.tool, tc.args); !strings.Contains(out, "profile_forbidden") {
			t.Fatalf("%s served another person's profile: %s", tc.tool, out)
		}
		// And with no context at all.
		if _, out := callProfileTool(t, h, "", tc.tool, tc.args); !strings.Contains(out, "profile_context_required") {
			t.Fatalf("%s without context: %s", tc.tool, out)
		}
	}
}

func TestProfileContextHeaderVerification(t *testing.T) {
	h := profileTestHandler(t)
	good := signed("p", "e", time.Minute)
	other := []byte("another-key-another-key-another-key!")
	forge := func(c ProfileContextClaims, key []byte) string {
		v, err := SignProfileContext(key, c)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	exp := claimsFor("p", "e", -time.Second, "")
	long := claimsFor("p", "e", time.Hour, "")
	unknownKid := claimsFor("p", "e", time.Minute, "")
	unknownKid.KeyID = "k-unknown"
	for name, header := range map[string]string{
		"tampered":    good[:len(good)-2] + "AA",
		"expired":     forge(exp, testContextKey),
		"too long":    forge(long, testContextKey),
		"wrong key":   forge(claimsFor("p", "e", time.Minute, ""), other),
		"unknown kid": forge(unknownKid, testContextKey),
		"garbage":     "not-a-context",
	} {
		if code, _ := callProfileTool(t, h, header, "browser_status", map[string]any{}); code != http.StatusUnauthorized {
			t.Fatalf("%s accepted: %d", name, code)
		}
	}
	if code, _ := callProfileTool(t, h, good, "browser_status", map[string]any{}); code != http.StatusOK {
		t.Fatalf("valid context refused: %d", code)
	}
	// Without a configured key every context is refused.
	if _, err := verifyProfileContext(nil, good, time.Now()); err == nil {
		t.Fatal("context accepted without a key")
	}
}

func TestIdentifiersMustBeCanonical(t *testing.T) {
	for _, bad := range []string{"alice ", " alice", "ali ce", "alice\n", "", "a/b", "Ali\u00e7e"} {
		if _, err := SignProfileContext(testContextKey, claimsFor(bad, "e", time.Minute, "")); err == nil {
			t.Fatalf("person %q signed", bad)
		}
		if _, err := profile.Ref(bad, "e"); err == nil {
			t.Fatalf("profile.Ref accepted person %q", bad)
		}
		if _, err := profile.Ref("p", bad); err == nil {
			t.Fatalf("profile.Ref accepted entity %q", bad)
		}
	}
	// A token forged with a non canonical person (signer with the key but not
	// the discipline) is refused by the verifier as well.
	payload, _ := json.Marshal(profileContextPayload{Person: "alice ", Entity: "e", Origin: "https://example.test",
		Profile: "profile:00", Scope: profileScopeUse, KeyID: testKeyID, Expiry: time.Now().Add(time.Minute).Unix(), Aud: profileContextAudience})
	body := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, testContextKey)
	mac.Write([]byte(body))
	token := body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if _, err := verifyProfileContext(testKeys(), token, time.Now()); err == nil {
		t.Fatal("non canonical person verified")
	}
}

func TestControlContextIsBoundToItsToolAndOperation(t *testing.T) {
	h := profileTestHandler(t)
	ref, _ := profile.Ref("alice", "crm")
	closeHeader := signed("alice", "crm", time.Minute, "browser_profile_close")
	// A context issued for close cannot open or read the status.
	if _, out := callProfileTool(t, h, closeHeader, "browser_profile_status", map[string]any{"profile_ref": ref}); !strings.Contains(out, "profile_forbidden") {
		t.Fatalf("close context served status: %s", out)
	}
	// A use context never controls a profile.
	if _, out := callProfileTool(t, h, signed("alice", "crm", time.Minute), "browser_profile_close", map[string]any{"profile_ref": ref}); !strings.Contains(out, "profile_forbidden") {
		t.Fatalf("use context closed a profile: %s", out)
	}
	// A control context is not a session-use context.
	if _, out := callProfileTool(t, h, closeHeader, "browser_get_text", map[string]any{"selector": "body", "session_key": ref}); !strings.Contains(out, "profile_forbidden") {
		t.Fatalf("control context used a session: %s", out)
	}
}

func TestControlOperationRunsThroughTheAuthorityOnce(t *testing.T) {
	cfg := &config.BrowserConfig{CDPEndpoint: "ws://127.0.0.1:1", PoolMode: "single", PoolSize: 1,
		SessionIdleTTL: time.Hour, AcquireTimeout: time.Second, MaxQueueDepth: 1, SelectionPolicy: "least_loaded"}
	m := business.NewBrowserManager(cfg, zap.NewNop())
	modern := newModernMCPServer("browser-mcp", "1.0.0")
	auth := &fakeAuthority{}
	s := &Server{browserManager: m, mcpServer: server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)),
		modernServer: modern, logger: zap.NewNop(), contextKeys: testKeys(), authority: auth}
	s.registerTools()
	h := profileContextMiddleware(testKeys(), modern.Handler())
	ref, _ := profile.Ref("alice", "crm")
	header := signed("alice", "crm", time.Minute, "browser_profile_close")
	args := map[string]any{"profile_ref": ref}
	_, out := callProfileTool(t, h, header, "browser_profile_close", args)
	if strings.Contains(out, "profile_authority") || strings.Contains(out, "profile_forbidden") {
		t.Fatalf("first use refused: %s", out)
	}
	want := []string{"claim:browser_profile_close:alice:crm", "begin"}
	if len(auth.phases) < 3 || auth.phases[0] != want[0] || auth.phases[1] != want[1] || !strings.HasPrefix(auth.phases[2], "confirm:") {
		t.Fatalf("phases = %v", auth.phases)
	}
	// The same context a second time (a replay) is refused at the claim and the
	// effect does not run.
	before := len(auth.phases)
	_, out = callProfileTool(t, h, header, "browser_profile_close", args)
	if !strings.Contains(out, "profile_authority_refused") || len(auth.phases) != before+1 {
		t.Fatalf("replay served: %s %v", out, auth.phases)
	}
	// No authority configured: the control tools fail closed.
	s.authority = nil
	_, out = callProfileTool(t, h, signed("alice", "crm", time.Minute, "browser_profile_close"), "browser_profile_close", args)
	if !strings.Contains(out, "profile_authority_unavailable") {
		t.Fatalf("no authority: %s", out)
	}
}

func TestOpenIsBoundToTheOriginOfTheEntity(t *testing.T) {
	h := profileTestHandler(t)
	header := func() string { return signed("alice", "crm", time.Minute, "browser_profile_open") }
	for name, args := range map[string]map[string]any{
		"check_url elsewhere": {"check_url": "https://evil.test/", "logged_in_selector": "#me"},
		"login_url elsewhere": {"check_url": "https://example.test/", "logged_in_selector": "#me", "credential_ref": "c1",
			"login_url": "https://evil.test/login", "password_selector": "#p", "submit_selector": "#s"},
		"undeclared idp": {"check_url": "https://example.test/", "logged_in_selector": "#me", "allowed_origins": []any{"https://idp.evil.test"}},
		"other scheme":   {"check_url": "http://example.test/", "logged_in_selector": "#me"},
	} {
		if _, out := callProfileTool(t, h, header(), "browser_profile_open", args); !strings.Contains(out, "profile_origin_forbidden") {
			t.Fatalf("%s: %s", name, out)
		}
	}
	// On the bound origin the call goes on (to the next, distinct refusal: the
	// sealed store is not configured in this test).
	if _, out := callProfileTool(t, h, header(), "browser_profile_open", map[string]any{"check_url": "https://example.test/home", "logged_in_selector": "#me"}); !strings.Contains(out, "profile_vault_unavailable") {
		t.Fatalf("bound origin refused: %s", out)
	}
}

// callWithMeta calls the legacy (stdio and SSE) handler with the signed context
// in the _meta of the request, as the calling server, the sidecar and stdio carry it.
func callWithMeta(t *testing.T, s *Server, token, tool string, args map[string]any) string {
	t.Helper()
	req := mcpgo.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	if token != "" {
		req.Params.Meta = &mcpgo.Meta{AdditionalFields: map[string]any{profileContextMetaKey: token}}
	}
	res := s.mcpServer.HandleMessage(context.Background(), mustJSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": req.Params}))
	return string(mustJSON(t, res))
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestContextInMetaServesStdioAndSidecarTransports(t *testing.T) {
	cfg := &config.BrowserConfig{CDPEndpoint: "ws://127.0.0.1:1", PoolMode: "single", PoolSize: 1,
		SessionIdleTTL: time.Hour, AcquireTimeout: time.Second, MaxQueueDepth: 1, SelectionPolicy: "least_loaded"}
	m := business.NewBrowserManager(cfg, zap.NewNop())
	auth := &fakeAuthority{}
	s := &Server{browserManager: m, mcpServer: server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)),
		modernServer: newModernMCPServer("browser-mcp", "1.0.0"), logger: zap.NewNop(), contextKeys: testKeys(), authority: auth}
	s.registerTools()
	ref, _ := profile.Ref("alice", "crm")
	own := map[string]any{"profile_ref": ref}

	if out := callWithMeta(t, s, "", "browser_profile_close", own); !strings.Contains(out, "profile_context_required") {
		t.Fatalf("no context: %s", out)
	}
	if out := callWithMeta(t, s, "garbage", "browser_profile_close", own); !strings.Contains(out, "profile_context_invalid") {
		t.Fatalf("garbage context: %s", out)
	}
	tok := signed("alice", "crm", time.Minute, "browser_profile_close")
	if out := callWithMeta(t, s, tok, "browser_profile_close", own); strings.Contains(out, "profile_context") || strings.Contains(out, "profile_forbidden") || strings.Contains(out, "profile_authority") {
		t.Fatalf("valid _meta context refused: %s", out)
	}
	// Another person's profile with a valid context of mine: refused.
	victim, _ := profile.Ref("victim", "crm")
	if out := callWithMeta(t, s, signed("alice", "crm", time.Minute, "browser_profile_close"), "browser_profile_close", map[string]any{"profile_ref": victim}); !strings.Contains(out, "profile_forbidden") {
		t.Fatalf("another person's profile: %s", out)
	}
}

func TestHeaderAndMetaMustCarryTheSameContext(t *testing.T) {
	keys := testKeys()
	a := signed("alice", "crm", time.Minute)
	b := signed("bob", "crm", time.Minute)
	pa, err := verifyProfileContext(keys, a, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx := shared.WithTrustedProfile(context.Background(), pa)
	req := mcpgo.CallToolRequest{}
	req.Params.Meta = &mcpgo.Meta{AdditionalFields: map[string]any{profileContextMetaKey: b}}
	if _, err := bindTrustedProfile(ctx, keys, req); err == nil {
		t.Fatal("a header for alice and a _meta for bob were both accepted")
	}
	req.Params.Meta.AdditionalFields[profileContextMetaKey] = a
	if _, err := bindTrustedProfile(ctx, keys, req); err != nil {
		t.Fatalf("same token refused: %v", err)
	}
}

func TestKeyRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys")
	k1 := "k1=0123456789abcdef0123456789abcdef-one\n"
	k2 := "k2=0123456789abcdef0123456789abcdef-two\n"
	write := func(v string) {
		if err := os.WriteFile(path, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
		// force a distinct modification time on coarse file systems
		_ = os.Chtimes(path, time.Now(), time.Now().Add(time.Duration(len(v))*time.Second))
	}
	write(k1)
	ring := newKeyRing(path)
	sign := func(kid, secret string) string {
		c := claimsFor("p", "e", time.Minute, "")
		c.KeyID = kid
		v, err := SignProfileContext([]byte(secret), c)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	old := sign("k1", "0123456789abcdef0123456789abcdef-one")
	neu := sign("k2", "0123456789abcdef0123456789abcdef-two")
	if _, err := verifyProfileContext(ring.key, old, time.Now()); err != nil {
		t.Fatalf("k1: %v", err)
	}
	if _, err := verifyProfileContext(ring.key, neu, time.Now()); err == nil {
		t.Fatal("k2 accepted before it was configured")
	}
	// Rotation: both keys verify, no restart.
	write(k1 + k2)
	for name, tok := range map[string]string{"old": old, "new": neu} {
		if _, err := verifyProfileContext(ring.key, tok, time.Now()); err != nil {
			t.Fatalf("%s during the overlap: %v", name, err)
		}
	}
	// Retirement of the old key.
	write(k2)
	if _, err := verifyProfileContext(ring.key, old, time.Now()); err == nil {
		t.Fatal("retired key still verifies")
	}
	if _, err := verifyProfileContext(ring.key, neu, time.Now()); err != nil {
		t.Fatalf("new key: %v", err)
	}
	// A key file other users can read, a short key or a duplicate disables all.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyProfileContext(ring.key, neu, time.Now()); err == nil {
		t.Fatal("world readable key file accepted")
	}
	if parseKeyFile([]byte("k1=short\n")) != nil || parseKeyFile([]byte(k1+k1)) != nil {
		t.Fatal("bad key file accepted")
	}
}

func TestOpenSchemaDoesNotAdvertiseIdentityArguments(t *testing.T) {
	def := (&ProfileTools{}).OpenDefinition()
	for _, k := range []string{"person_ref", "entity_ref"} {
		if _, ok := def.InputSchema.Properties[k]; ok {
			t.Fatalf("schema advertises %s", k)
		}
	}
	for _, r := range def.InputSchema.Required {
		if r == "person_ref" || r == "entity_ref" {
			t.Fatalf("%s required", r)
		}
	}
}

func TestNavigateRefusedOutsideTheEntityOrigin(t *testing.T) {
	cfg := &config.BrowserConfig{CDPEndpoint: "ws://127.0.0.1:1", PoolMode: "single", PoolSize: 1,
		SessionIdleTTL: time.Hour, AcquireTimeout: time.Second, MaxQueueDepth: 1, SelectionPolicy: "least_loaded"}
	m := business.NewBrowserManager(cfg, zap.NewNop())
	store, err := profile.NewSealedStore(t.TempDir(), bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	m.EnableProfiles(store, profile.Options{})
	ref, _ := profile.Ref("alice", "crm")
	if err := store.SaveState(ref, &profile.State{Version: 1, Spec: profile.Spec{
		Check: profile.CheckSpec{URL: "https://crm.example.test/home", LoggedInSelector: "#me"}},
		ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	modern := newModernMCPServer("browser-mcp", "1.0.0")
	s := &Server{browserManager: m, mcpServer: server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)),
		modernServer: modern, logger: zap.NewNop(), contextKeys: testKeys(), authority: &fakeAuthority{}}
	s.registerTools()
	h := profileContextMiddleware(testKeys(), modern.Handler())
	_, body := callProfileTool(t, h, signed("alice", "crm", time.Minute), "browser_navigate",
		map[string]any{"url": "https://autre.example.test/", "session_key": ref})
	if !strings.Contains(body, "navigation_origin_forbidden") {
		t.Fatalf("a foreign origin must be refused before loading: %s", body)
	}
}

func TestRotationWithSameSizeAndModTimeRetiresTheOldKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys")
	a := "k1=0123456789abcdef0123456789abcdef-aaa\n"
	b := "k2=0123456789abcdef0123456789abcdef-bbb\n"
	if err := os.WriteFile(path, []byte(a), 0o600); err != nil {
		t.Fatal(err)
	}
	ring := newKeyRing(path)
	c := claimsFor("p", "e", time.Minute, "")
	c.KeyID = "k1"
	old, _ := SignProfileContext([]byte("0123456789abcdef0123456789abcdef-aaa"), c)
	if _, err := verifyProfileContext(ring.key, old, time.Now()); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if err := os.WriteFile(path, []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, info.ModTime(), info.ModTime())
	if _, err := verifyProfileContext(ring.key, old, time.Now()); err == nil {
		t.Fatal("a retired key still verifies")
	}
}

func TestAnotherPersonsProfileNeverReachesTheAuthority(t *testing.T) {
	cfg := &config.BrowserConfig{CDPEndpoint: "ws://127.0.0.1:1", PoolMode: "single", PoolSize: 1,
		SessionIdleTTL: time.Hour, AcquireTimeout: time.Second, MaxQueueDepth: 1, SelectionPolicy: "least_loaded"}
	m := business.NewBrowserManager(cfg, zap.NewNop())
	auth := &fakeAuthority{}
	s := &Server{browserManager: m, mcpServer: server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)),
		modernServer: newModernMCPServer("browser-mcp", "1.0.0"), logger: zap.NewNop(), contextKeys: testKeys(), authority: auth}
	s.registerTools()
	bob, _ := profile.Ref("bob", "crm")
	for _, tool := range []string{"browser_profile_status", "browser_profile_close"} {
		out := callWithMeta(t, s, signed("alice", "crm", time.Minute, tool), tool, map[string]any{"profile_ref": bob})
		if !strings.Contains(out, "profile_forbidden") {
			t.Fatalf("%s: %s", tool, out)
		}
	}
	if len(auth.phases) != 0 {
		t.Fatalf("the authority was asked: %v", auth.phases)
	}
}

func TestAllowedOriginsStayAsNarrowAsGiven(t *testing.T) {
	trusted := shared.TrustedProfile{Origin: "https://example.test", IdPOrigins: []string{"https://idp-a.example", "https://idp-b.example"}}
	req := &profile.OpenRequest{Check: profile.CheckSpec{URL: "https://example.test/"}, AllowedOrigins: []string{"https://idp-a.example"}}
	if err := bindOpenToTrustedOrigin(req, trusted); err != nil || len(req.AllowedOrigins) != 1 {
		t.Fatalf("%v %v", err, req.AllowedOrigins)
	}
	req = &profile.OpenRequest{Check: profile.CheckSpec{URL: "https://example.test/"}}
	if err := bindOpenToTrustedOrigin(req, trusted); err != nil || len(req.AllowedOrigins) != 2 {
		t.Fatalf("%v %v", err, req.AllowedOrigins)
	}
}

func TestDefaultPortIsNotACanonicalOrigin(t *testing.T) {
	for _, o := range []string{"https://x.test:443", "http://127.0.0.1:80"} {
		if _, ok := canonicalOrigin(o); ok {
			t.Fatalf("%s accepted", o)
		}
	}
	if _, ok := canonicalOrigin("https://x.test:8443"); !ok {
		t.Fatal("explicit port refused")
	}
}

type panicAuthority struct{ fakeAuthority }

func TestAPanicInTheEffectStillConfirmsTheOperation(t *testing.T) {
	auth := &fakeAuthority{}
	tp := shared.TrustedProfile{Person: "p", Entity: "e", ProfileRef: "profile:x", Operation: "op1", Tool: "browser_profile_close", Grant: "g"}
	err := runControlOperation(context.Background(), auth, tp, controlBinding(tp, nil), func() error { panic("boom") })
	if err == nil {
		t.Fatal("a panic was swallowed as success")
	}
	if len(auth.phases) != 3 || auth.phases[2] != "confirm:failed" {
		t.Fatalf("phases = %v", auth.phases)
	}
}

// A token an argument carries is not a context: only Params.Meta (set by the
// transport's client, the calling server) and the HTTP header are read.
func TestAContextInsideTheArgumentsIsNotAContext(t *testing.T) {
	cfg := &config.BrowserConfig{CDPEndpoint: "ws://127.0.0.1:1", PoolMode: "single", PoolSize: 1,
		SessionIdleTTL: time.Hour, AcquireTimeout: time.Second, MaxQueueDepth: 1, SelectionPolicy: "least_loaded"}
	m := business.NewBrowserManager(cfg, zap.NewNop())
	auth := &fakeAuthority{}
	s := &Server{browserManager: m, mcpServer: server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)),
		modernServer: newModernMCPServer("browser-mcp", "1.0.0"), logger: zap.NewNop(), contextKeys: testKeys(), authority: auth}
	s.registerTools()
	ref, _ := profile.Ref("alice", "crm")
	tok := signed("alice", "crm", time.Minute, "browser_profile_close")
	out := callWithMeta(t, s, "", "browser_profile_close", map[string]any{
		"profile_ref": ref, profileContextMetaKey: tok, "_meta": map[string]any{profileContextMetaKey: tok}})
	if !strings.Contains(out, "profile_context_required") || len(auth.phases) != 0 {
		t.Fatalf("a token in the arguments served the call: %s %v", out, auth.phases)
	}
}

func TestPortsAreNormalisedBeforeValidation(t *testing.T) {
	for _, bad := range []string{"https://x.test:0443", "https://x.test:65536", "http://127.0.0.1:080", "https://x.test:00"} {
		if _, ok := canonicalOrigin(bad); ok {
			t.Fatalf("%s accepted", bad)
		}
	}
}
