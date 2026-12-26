package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
)

const capProfileJSON = `{"ref":"profile:test:crm","version":"1.0.0","origines":["https://example.test"],
"capacites":[
 {"id":"record.open","version":"1.0.0","effet":"lecture","arguments":["name"],"deroule":[
   {"op":"observe"},
   {"op":"find","as":"l","locator":{"kind":"role_name","value":"Ouvrir {{name}}","exact":true}},
   {"op":"interact","target":"l","action":{"kind":"click"}}]},
 {"id":"record.attach","version":"1.0.0","effet":"ecriture","statut":"bloque","depend_de":"AGENT-1949","arguments":[],"deroule":[]}]}`

type fakeBackend struct {
	mu        sync.Mutex
	ops       []browser.InteractionOpRequest
	sessions  []string
	navigated []string
	allowErr  error
	landOn    string
	blocked   int64
	// blockPerNavigation is what the guard refuses during each navigation.
	blockPerNavigation int64
	navErr             error
	// page is the whole text the secret scan reads.
	page string
}

func (f *fakeBackend) ExecuteInteractionOp(ctx context.Context, r browser.InteractionOpRequest) (*browser.InteractionOpResponse, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, r)
	f.sessions = append(f.sessions, r.Context.SessionRef)
	resp := &browser.InteractionOpResponse{SchemaVersion: "agentmaurice.interaction_dom_response/v1", RequestRef: r.RequestRef,
		Operation: r.Op, Status: "completed", Context: r.Context}
	if r.Op == "find" {
		resp.Result = json.RawMessage(`{"elements":[{"ref":"e1"}]}`)
	}
	if r.Op == "interact" {
		resp.ActionDispatch = "sent"
	}
	return resp, "https://example.test/a", nil
}
func (f *fakeBackend) PageHoldsSecret(context.Context) (bool, error) {
	return browser.ContainsSecret(f.page), nil
}
func (f *fakeBackend) ForgetInteractionState(context.Context) error      { return nil }
func (f *fakeBackend) NavigationsBlocked(context.Context) (int64, error) { return f.blocked, nil }
func (f *fakeBackend) NavigateOnce(_ context.Context, u string, _ int) (string, error) {
	f.navigated = append(f.navigated, u)
	f.blocked += f.blockPerNavigation
	if f.navErr != nil {
		return "", f.navErr
	}
	if f.landOn != "" {
		return f.landOn, nil
	}
	return u, nil
}
func (f *fakeBackend) AllowNavigation(_, u string) error {
	if f.allowErr != nil {
		return f.allowErr
	}
	if !strings.HasPrefix(u, "https://example.test/") {
		return http.ErrNotSupported
	}
	return nil
}

func capabilityHandler(t *testing.T) (http.Handler, *fakeBackend, *fakeAuthority) {
	t.Helper()
	p, err := browser.ParseEntityProfile([]byte(capProfileJSON))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewCapabilityRegistry([]browser.EntityProfile{p})
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBackend{}
	auth := &fakeAuthority{}
	modern := newModernMCPServer("browser-mcp", "1.0.0")
	s := &Server{mcpServer: server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)), modernServer: modern,
		logger: zap.NewNop(), contextKeys: testKeys(), authority: auth}
	tool := &CapabilityRunTool{backend: fb, registry: func() *capabilityRegistry { return reg }, logger: zap.NewNop()}
	s.addCapabilityTool(tool)
	return profileContextMiddleware(testKeys(), modern.Handler()), fb, auth
}

// capHeaderFor signs a control context bound to the capability and the
// arguments of call (AGENT-2190), as the calling server does.
func capHeaderFor(call map[string]any) string {
	c := claimsFor("alice", "crm", 60e9, capabilityRunToolName)
	c.Capability, _ = call["capability"].(string)
	args := map[string]string{}
	if m, ok := call["arguments"].(map[string]any); ok {
		for k, v := range m {
			s, _ := v.(string)
			args[k] = s
		}
	}
	c.ArgsDigest = capabilityArgumentsDigest(args)
	c.OpenPath, _ = call["open_path"].(string)
	if d, ok := call["deadline_ms"].(int); ok {
		c.DeadlineMS = int64(d)
	}
	tok, err := SignProfileContext(testContextKey, c)
	if err != nil {
		panic(err)
	}
	return tok
}

func callCap(t *testing.T, h http.Handler, args map[string]any) (int, string) {
	t.Helper()
	return callProfileTool(t, h, capHeaderFor(args), capabilityRunToolName, args)
}

func TestCapabilityRunRunsAPublishedCapabilityOnTheCallersSession(t *testing.T) {
	h, fb, auth := capabilityHandler(t)
	ref, _ := profile.Ref("alice", "crm")
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"})
	if !strings.Contains(out, `ok\":true`) || strings.Contains(out, "profile_") {
		t.Fatalf("run refused: %s", out)
	}
	if len(fb.navigated) != 1 || fb.navigated[0] != "https://example.test/records" {
		t.Fatalf("navigation = %v", fb.navigated)
	}
	for _, s := range fb.sessions {
		if s != ref {
			t.Fatalf("session %q is not the caller's profile %q", s, ref)
		}
	}
	if len(auth.phases) < 3 || !strings.HasPrefix(auth.phases[2], "confirm:done") {
		t.Fatalf("authority phases = %v", auth.phases)
	}
	if !strings.Contains(out, "op") {
		t.Fatalf("no effect key in the receipt: %s", out)
	}
}

func TestCapabilityRunRefusesWithoutAControlContextForThisTool(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	args := map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "x"}}
	for name, header := range map[string]string{
		"none":          "",
		"use scope":     signed("alice", "crm", 60e9),
		"other control": signed("alice", "crm", 60e9, "browser_profile_close"),
	} {
		if _, out := callProfileTool(t, h, header, capabilityRunToolName, args); !strings.Contains(out, "profile_") {
			t.Fatalf("%s served: %s", name, out)
		}
	}
	if len(fb.ops) != 0 {
		t.Fatal("an operation ran without admission")
	}
}

func TestCapabilityRunIgnoresAnyIdentityChosenByTheModel(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	other, _ := profile.Ref("bob", "crm")
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "x"}, "session_key": other})
	if !strings.Contains(out, "profile_forbidden") || len(fb.ops) != 0 {
		t.Fatalf("another session was chosen: %s", out)
	}
	_, out = callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "x"}, "profile_ref": other})
	if !strings.Contains(out, "profile_forbidden") || len(fb.ops) != 0 {
		t.Fatalf("another profile was named: %s", out)
	}
}

func TestCapabilityRunRefusesUnpublishedBlockedAndForeignInputs(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	cases := map[string]struct {
		args map[string]any
		want string
	}{
		"unpublished":  {map[string]any{"capability": "record.delete"}, "capability_unpublished"},
		"blocked":      {map[string]any{"capability": "record.attach"}, "capability_unavailable"},
		"profile json": {map[string]any{"capability": "record.open", "profile": "{}"}, "not accepted"},
		"url":          {map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "x"}, "open_path": "https://evil.test/"}, "open_path"},
		"double slash": {map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "x"}, "open_path": "//evil.test/"}, "open_path"},
		"missing arg":  {map[string]any{"capability": "record.open"}, "argument missing"},
		"non string":   {map[string]any{"capability": "record.open", "arguments": map[string]any{"name": 3}}, "must be a string"},
		"bad deadline": {map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "x"}, "deadline_ms": 5}, "deadline_ms"},
	}
	for name, c := range cases {
		_, out := callCap(t, h, c.args)
		if !strings.Contains(out, c.want) {
			t.Fatalf("%s: %s", name, out)
		}
	}
	for _, r := range fb.ops {
		if r.Op == "interact" {
			t.Fatal("an interaction was sent for a refused call")
		}
	}
	if len(fb.navigated) != 0 {
		t.Fatalf("navigated on a refused call: %v", fb.navigated)
	}
}

func TestCapabilityRunIsBoundToTheEntityOrigin(t *testing.T) {
	p, _ := browser.ParseEntityProfile([]byte(strings.Replace(capProfileJSON, "https://example.test", "https://other.test", 1)))
	h, _, _ := capabilityHandler(t)
	_ = p
	// the registry lists only https://example.test: a context bound to another
	// origin finds nothing.
	hdr := func() string {
		c := claimsFor("alice", "crm", 60e9, capabilityRunToolName)
		c.Origin = "https://elsewhere.test"
		tok, _ := SignProfileContext(testKeys()(testKeyID), c)
		return tok
	}
	if _, out := callProfileTool(t, h, hdr(), capabilityRunToolName, map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "x"}}); !strings.Contains(out, "capability_unpublished") {
		t.Fatalf("foreign origin served: %s", out)
	}
}

func TestCapabilityRunReplayOfTheSameContextIsRefusedAtTheAuthority(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	args := map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "x"}}
	header := capHeaderFor(args)
	if _, out := callProfileTool(t, h, header, capabilityRunToolName, args); !strings.Contains(out, `ok\":true`) {
		t.Fatalf("first call failed: %s", out)
	}
	n := len(fb.ops)
	if _, out := callProfileTool(t, h, header, capabilityRunToolName, args); !strings.Contains(out, "profile_authority_refused") || len(fb.ops) != n {
		t.Fatalf("replay served: %s", out)
	}
}

func TestCapabilityRunFailsClosedWithoutAnAuthority(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	_ = fb
	// a server without authority
	p, _ := browser.ParseEntityProfile([]byte(capProfileJSON))
	reg, err := NewCapabilityRegistry([]browser.EntityProfile{p})
	if err != nil {
		t.Fatal(err)
	}
	modern := newModernMCPServer("browser-mcp", "1.0.0")
	s := &Server{mcpServer: server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)), modernServer: modern,
		logger: zap.NewNop(), contextKeys: testKeys()}
	tool := &CapabilityRunTool{backend: &fakeBackend{}, registry: func() *capabilityRegistry { return reg }, logger: zap.NewNop()}
	s.addCapabilityTool(tool)
	h = profileContextMiddleware(testKeys(), modern.Handler())
	if _, out := callCap(t, h, map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "x"}}); !strings.Contains(out, "profile_authority_unavailable") {
		t.Fatalf("no authority: %s", out)
	}
}

func TestCapabilityRunRefusesAPageThatLandedElsewhere(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	fb.landOn = "https://example.test/records/other"
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "x"}, "open_path": "/records/one?tab=1"})
	if !strings.Contains(out, "navigation_target_mismatch") {
		t.Fatalf("a swapped target was accepted: %s", out)
	}
	for _, r := range fb.ops {
		if r.Op == "interact" {
			t.Fatal("an interaction ran on the wrong page")
		}
	}
	fb.landOn = "https://example.test/records/one/"
	if _, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "x"}, "open_path": "/records/one?tab=1"}); strings.Contains(out, "navigation_target_mismatch") || !strings.Contains(out, `ok\":true`) {
		t.Fatalf("a trailing slash or a query is not another target, and the run must succeed: %s", out)
	}
}

func TestMissingArgumentIsRefusedBeforeNavigating(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	_, out := callCap(t, h, map[string]any{"capability": "record.open", "open_path": "/records"})
	if !strings.Contains(out, "argument missing") || len(fb.navigated) != 0 || len(fb.ops) != 0 {
		t.Fatalf("navigated or ran before refusing: %s nav=%v", out, fb.navigated)
	}
}

// AGENT-2180: two profiles publishing the same capability on a shared origin
// are refused; the resolution never depends on the order of the files.
func TestRegistryRefusesTheSameCapabilityTwiceOnAnOrigin(t *testing.T) {
	a, err := browser.ParseEntityProfile([]byte(capProfileJSON))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := browser.ParseEntityProfile([]byte(capProfileJSON))
	// The same ref and version in two files is two publications.
	if _, err := NewCapabilityRegistry([]browser.EntityProfile{a, b}); err == nil || !strings.Contains(err.Error(), "capability_conflict") {
		t.Fatalf("same profile published twice accepted: %v", err)
	}
	b.Ref = "profile:other:crm"
	if _, err := NewCapabilityRegistry([]browser.EntityProfile{a, b}); err == nil || !strings.Contains(err.Error(), "capability_conflict") {
		t.Fatalf("duplicate capability accepted: %v", err)
	}
	b.Origins = []string{"https://other.test"}
	if _, err := NewCapabilityRegistry([]browser.EntityProfile{a, b}); err != nil {
		t.Fatalf("same capability on distinct origins refused: %v", err)
	}
	if _, err := NewCapabilityRegistry([]browser.EntityProfile{a}); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryDirectoryWithAConflictDoesNotLoad(t *testing.T) {
	dir := t.TempDir()
	other := strings.Replace(capProfileJSON, `"ref":"profile:test:crm"`, `"ref":"profile:test:copy"`, 1)
	for name, body := range map[string]string{"a.json": capProfileJSON, "b.json": other} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(capabilityProfilesDirKey, dir)
	if _, err := loadCapabilityRegistry(); err == nil || !strings.Contains(err.Error(), "capability_conflict") {
		t.Fatalf("conflicting directory loaded: %v", err)
	}
}

func TestCapabilityRunReportsTheNavigationGuardCounter(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	fb.blocked = 5 // refusals before the call are not reported
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"})
	if !strings.Contains(out, `navigations_blocked\":0`) {
		t.Fatalf("guard counter not reported: %s", out)
	}
	fb.blockPerNavigation = 2
	_, out = callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"})
	if !strings.Contains(out, `navigations_blocked\":2`) {
		t.Fatalf("refusals of the call not counted: %s", out)
	}
}

func TestRefusedFirstNavigationKeepsTheGuardCounter(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	fb.blockPerNavigation = 1
	fb.navErr = errors.New("validation: navigation_origin_forbidden: this profile may only navigate on the entity's own site")
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"})
	if !strings.Contains(out, `navigations_blocked\": 1`) || !strings.Contains(out, `code\": \"navigation_origin_forbidden`) {
		t.Fatalf("refused navigation without its guard counter: %s", out)
	}
	if len(fb.ops) != 0 {
		t.Fatalf("the capability ran after a refused navigation: %d ops", len(fb.ops))
	}
}

func TestNavigationThatLandsElsewhereKeepsTheGuardCounter(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	fb.blockPerNavigation = 1
	fb.landOn = "chrome-error://chromewebdata/"
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"})
	if !strings.Contains(out, `navigations_blocked\": 1`) || !strings.Contains(out, `navigation_origin_forbidden`) || len(fb.ops) != 0 {
		t.Fatalf("landing elsewhere without the guard counter: %s", out)
	}
}

func TestRefusedNavigationOtherThanTheGuardKeepsItsOwnAnswer(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	fb.navErr = errors.New("validation: session_expired: reconnection required")
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"})
	if !strings.Contains(out, "session_expired") || strings.Contains(out, "navigation_failed") || strings.Contains(out, "navigations_blocked") {
		t.Fatalf("an expired session lost its own answer: %s", out)
	}
}

func TestGenericBlockedNavigationErrorIsCountedByTheGuard(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	fb.blocked = 5
	fb.blockPerNavigation = 1
	fb.navErr = errors.New("navigate: net::ERR_BLOCKED_BY_CLIENT")
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"})
	if !strings.Contains(out, `navigations_blocked\": 1`) || !strings.Contains(out, "navigation_origin_forbidden") {
		t.Fatalf("a refusal of the guard through a generic error lost its counter: %s", out)
	}
}

func TestCapabilityRunRefusesASecretOnThePageBeforeAnyEffect(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	secret := strings.Join([]string{"abcdef", "0123456789", "abcdef01"}, "")
	fb.page = strings.Repeat("ligne ordinaire\n", 300) + "Copier token=" + secret
	_, out := callCap(t, h, map[string]any{
		"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"})
	if !strings.Contains(out, "secret_filtered") || strings.Contains(out, `ok\":true`) || strings.Contains(out, secret) {
		t.Fatalf("expected a secret_filtered refusal without the secret: %s", out)
	}
	for _, op := range fb.ops {
		if op.Op == "interact" {
			t.Fatal("an interact reached the page")
		}
	}
	if len(out) > 4096 {
		t.Fatalf("answer not bounded: %d bytes", len(out))
	}
}
