package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// capabilityRunToolName is a control tool: the signed context that allows it is
// bound to this tool and to one operation, and the authority dispatches it once
// (claim, begin, effect, confirm), like the held-session control tools.
const capabilityRunToolName = "browser_capability_run"

const capabilityProfilesDirKey = "BROWSER_ENTITY_PROFILES_DIR"

// capabilityRegistry holds the published entity profiles of this instance. They
// come from the operator's directory, never from a caller: a model cannot
// supply a walk-through.
type capabilityRegistry struct {
	profiles []browser.EntityProfile
}

// NewCapabilityRegistry builds a registry from validated profiles. Two
// profiles that publish the same capability id on a shared origin are refused:
// the capability a call resolves must never depend on the order of the files.
func NewCapabilityRegistry(profiles []browser.EntityProfile) (*capabilityRegistry, error) {
	// Ownership is by position, not by name: two files that carry the same
	// ref and version are two publications, and they conflict like any other.
	seen := map[string]int{}
	for i, p := range profiles {
		for _, o := range p.Origins {
			for _, c := range p.Caps {
				k := o + " " + c.ID
				if prev, dup := seen[k]; dup && prev != i {
					q := profiles[prev]
					return nil, fmt.Errorf("capability_conflict: %s is published on %s by %s@%s and by %s@%s",
						c.ID, o, q.Ref, q.Version, p.Ref, p.Version)
				}
				seen[k] = i
			}
		}
	}
	return &capabilityRegistry{profiles: profiles}, nil
}

// loadCapabilityRegistry reads every *.json of the configured directory; nil
// when none is configured. A profile that does not validate makes the whole
// load fail: nothing half-published is served.
func loadCapabilityRegistry() (*capabilityRegistry, error) {
	dir := strings.TrimSpace(os.Getenv(capabilityProfilesDirKey))
	if dir == "" {
		return nil, nil
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var all []browser.EntityProfile
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		p, err := browser.ParseEntityProfile(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(f), err)
		}
		all = append(all, p)
	}
	reg, err := NewCapabilityRegistry(all)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return reg, nil
}

// find returns the capability published for the entity origin bound by the
// signed context. A profile that does not list that origin is not eligible.
func (r *capabilityRegistry) find(origin, id, version string) (browser.EntityProfile, browser.Capability, bool) {
	if r == nil {
		return browser.EntityProfile{}, browser.Capability{}, false
	}
	for _, p := range r.profiles {
		listed := false
		for _, o := range p.Origins {
			listed = listed || o == origin
		}
		if !listed {
			continue
		}
		if c, ok := p.Capability(id, version); ok {
			return p, c, true
		}
	}
	return browser.EntityProfile{}, browser.Capability{}, false
}

// capabilityBackend is what the tool needs from the browser: the pooled client
// of the held profile through the manager, and the held-profile navigation rule.
type capabilityBackend interface {
	ExecuteInteractionOp(ctx context.Context, req browser.InteractionOpRequest) (*browser.InteractionOpResponse, string, error)
	ForgetInteractionState(ctx context.Context) error
	NavigateOnce(ctx context.Context, url string, timeoutMS int) (string, error)
	AllowNavigation(ref, url string) error
	NavigationsBlocked(ctx context.Context) (int64, error)
	PageHoldsSecret(ctx context.Context) (bool, error)
}

type managerBackend struct{ m *business.BrowserManager }

func (b managerBackend) ExecuteInteractionOp(ctx context.Context, req browser.InteractionOpRequest) (*browser.InteractionOpResponse, string, error) {
	return b.m.ExecuteInteractionOp(ctx, req)
}
func (b managerBackend) ForgetInteractionState(ctx context.Context) error {
	return b.m.ForgetInteractionState(ctx)
}
func (b managerBackend) NavigateOnce(ctx context.Context, url string, timeoutMS int) (string, error) {
	return b.m.NavigateOnce(ctx, url, timeoutMS)
}
func (b managerBackend) PageHoldsSecret(ctx context.Context) (bool, error) {
	return b.m.PageHoldsSecret(ctx)
}
func (b managerBackend) NavigationsBlocked(ctx context.Context) (int64, error) {
	return b.m.NavigationsBlocked(ctx)
}
func (b managerBackend) AllowNavigation(ref, url string) error {
	svc := b.m.Profiles()
	if svc == nil {
		return errors.New("profile_vault_unavailable: held sessions are not configured on this instance")
	}
	return svc.AllowNavigation(ref, url)
}

// CapabilityRunTool runs one published capability of an EntityProfile on the
// held session of the verified caller. Identity, origin and the right to act
// come from the signed context; the model names a capability and its arguments.
type CapabilityRunTool struct {
	backend  capabilityBackend
	registry func() *capabilityRegistry
	logger   *zap.Logger
}

// NewCapabilityRunTool creates the tool over the browser manager.
func NewCapabilityRunTool(m *business.BrowserManager, registry func() *capabilityRegistry, logger *zap.Logger) *CapabilityRunTool {
	return &CapabilityRunTool{backend: managerBackend{m}, registry: registry, logger: logger.Named("tool-capability")}
}

func (t *CapabilityRunTool) Definition() mcp.Tool {
	return mcp.Tool{
		Name: capabilityRunToolName,
		Description: "Run one published capability of the entity profile (by id, optionally id@version) on the caller's held session, " +
			"through the pinned interaction-dom kernel. The profile, the identity and the entity origin are bound by the signed caller context, " +
			"never by an argument; there is no caller JavaScript, selector or URL. open_path is a path on the entity's own origin.",
		InputSchema: mcp.ToolInputSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"capability": map[string]interface{}{"type": "string", "description": "Capability id, or id@version."},
				"arguments": map[string]interface{}{"type": "object", "description": "Capability arguments (string values).",
					"additionalProperties": map[string]interface{}{"type": "string"}},
				"open_path": map[string]interface{}{"type": "string", "description": "Optional path (starting with /) opened on the entity origin before the capability runs."},
				"deadline_ms": map[string]interface{}{"type": "integer", "minimum": 100, "maximum": 30000,
					"description": "Budget of each operation (default 2000)."},
			},
			Required: []string{"capability"},
		},
	}
}

var openPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@%/-]{0,255}(\?[A-Za-z0-9._~!$&'()*+,;=:@%/?-]{0,255})?$`)

// capabilityPlan is one checked call: the capability resolved from the
// registry, the filtered arguments, the budget and the path to open. The
// authority is shown exactly this plan and the effect runs exactly this plan.
type capabilityPlan struct {
	profile    browser.EntityProfile
	capability browser.Capability
	args       map[string]string
	budget     browser.InteractionBudget
	openPath   string
	// deadlineMS is the budget the call asked for, 0 when it took the default.
	deadlineMS int64
}

func (p *capabilityPlan) capabilityRef() string { return p.capability.ID + "@" + p.capability.Version }

type capabilityPlanKey struct{}

func withCapabilityPlan(ctx context.Context, p *capabilityPlan) context.Context {
	return context.WithValue(ctx, capabilityPlanKey{}, p)
}

// prepare checks a call before anything happens: the identity and the right to
// act come from the signed context; the capability must be published for the
// bound origin and be the one the context was signed for; the arguments pass
// the shared filter and are the ones the context was signed for (AGENT-2190).
func (t *CapabilityRunTool) prepare(ctx context.Context, request mcp.CallToolRequest) (*capabilityPlan, error) {
	trusted, ok := shared.TrustedProfileFromContext(ctx)
	if !ok || trusted.Scope != profileScopeControl || trusted.Tool != capabilityRunToolName {
		return nil, errors.New("profile_forbidden: this context was not issued for " + capabilityRunToolName)
	}
	args, err := getArgsMap(request.Params.Arguments)
	if err != nil {
		return nil, err
	}
	if sk, _ := getStringArg(args, "session_key", false); strings.TrimSpace(sk) != "" && strings.TrimSpace(sk) != trusted.ProfileRef {
		return nil, errors.New("profile_forbidden: the session is the caller's own, not a chosen one")
	}
	for k := range args {
		switch k {
		case "capability", "arguments", "open_path", "deadline_ms", "session_key", "profile_ref":
		default:
			return nil, fmt.Errorf("argument %q is not accepted", safeKey(k))
		}
	}
	if _, given := args["profile_ref"]; given {
		if pr, _ := args["profile_ref"].(string); pr != trusted.ProfileRef {
			return nil, errors.New("profile_forbidden: this profile does not belong to the caller")
		}
	}
	capArg, err := getStringArg(args, "capability", true)
	if err != nil {
		return nil, err
	}
	// The capability is the one the context was signed for, byte for byte.
	if capArg != trusted.CapabilityRef {
		return nil, errors.New("capability_not_granted: this context was issued for another capability")
	}
	id, version, _ := strings.Cut(capArg, "@")
	profileDoc, capability, found := t.registry().find(trusted.Origin, id, version)
	if !found {
		return nil, fmt.Errorf("capability_unpublished: %q is not published for %s", capArg, trusted.Origin)
	}
	if capability.Status == "bloque" {
		return nil, fmt.Errorf("capability_unavailable: %s is published but blocked (%s)", capArg, capability.DependsOn)
	}
	raw, present := args["arguments"]
	capArgs, err := checkCapabilityArguments(raw, present)
	if err != nil {
		return nil, err
	}
	if !boundArguments(trusted.ArgumentsDigest, capArgs) {
		return nil, errors.New("capability_not_granted: this context was issued for other arguments")
	}
	plan := &capabilityPlan{profile: profileDoc, capability: capability, args: capArgs,
		budget: browser.InteractionBudget{DeadlineMS: 2000, MaxResults: 50, MaxTextBytes: 16384}}
	if raw, present := args["deadline_ms"]; present {
		n, err := readInteractionInt(map[string]interface{}{"deadline_ms": raw}, "deadline_ms")
		if err != nil || n < 100 || n > 30000 {
			return nil, errors.New("deadline_ms must be between 100 and 30000")
		}
		plan.budget.DeadlineMS = n
		plan.deadlineMS = int64(n)
	}
	// The budget is the one the context was signed for.
	if plan.deadlineMS != trusted.DeadlineMS {
		return nil, errors.New("capability_not_granted: this context was issued for another deadline_ms")
	}
	// Missing arguments are refused before the page is touched.
	if err := browser.CheckArguments(capability, capArgs); err != nil {
		return nil, err
	}
	if p, _ := getStringArg(args, "open_path", false); p != "" {
		if !openPathRe.MatchString(p) || strings.Contains(p, "//") {
			return nil, errors.New("open_path must be a path on the entity origin")
		}
		plan.openPath = p
	}
	// The page opened first is the one the context was signed for.
	if plan.openPath != trusted.OpenPath {
		return nil, errors.New("capability_not_granted: this context was issued for another open_path")
	}
	return plan, nil
}

func (t *CapabilityRunTool) Handler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// The wrapper prepares the plan before the authority claim and passes
		// it on; the plan is checked again when it is absent, because the
		// identity and the binding are taken from the signed context and from
		// nothing else.
		plan, _ := ctx.Value(capabilityPlanKey{}).(*capabilityPlan)
		if plan == nil {
			var err error
			if plan, err = t.prepare(ctx, request); err != nil {
				return createErrorResult(err), nil
			}
		}
		trusted, ok := shared.TrustedProfileFromContext(ctx)
		if !ok || trusted.Scope != profileScopeControl || trusted.Tool != capabilityRunToolName {
			return createErrorResult(errors.New("profile_forbidden: this context was not issued for " + capabilityRunToolName)), nil
		}
		return t.execute(ctx, trusted, plan)
	}
}

// execute runs a prepared plan on the caller's held session.
func (t *CapabilityRunTool) execute(ctx context.Context, trusted shared.TrustedProfile, plan *capabilityPlan) (*mcp.CallToolResult, error) {
	budget, capability, capArgs := plan.budget, plan.capability, plan.args
	sessionCtx := shared.WithSessionKey(ctx, trusted.ProfileRef)
	// The guard counter before anything moves: a navigation the guard refused
	// during this call is reported with the result.
	blockedBefore, blockedErr := t.backend.NavigationsBlocked(sessionCtx)
	if p := plan.openPath; p != "" {
		target := trusted.Origin + p
		if err := t.backend.AllowNavigation(trusted.ProfileRef, target); err != nil {
			return createErrorResult(err), nil
		}
		final, err := t.backend.NavigateOnce(sessionCtx, target, budget.DeadlineMS+3000)
		if err != nil {
			return t.navigationRefused(sessionCtx, plan, err, blockedBefore, blockedErr)
		}
		if !strings.HasPrefix(final, trusted.Origin+"/") && final != trusted.Origin {
			return t.navigationRefused(sessionCtx, plan, errors.New("navigation_origin_forbidden: the page left the entity origin"), blockedBefore, blockedErr)
		}
		if wantPath, gotPath := pathOnly(p), pathOnly(strings.TrimPrefix(final, trusted.Origin)); wantPath != gotPath {
			return t.navigationRefused(sessionCtx, plan, fmt.Errorf("navigation_target_mismatch: asked for %s, landed on %s", wantPath, gotPath), blockedBefore, blockedErr)
		}
	}
	// A scope per call: the kernel world of a previous call never answers this one.
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	scope := "scope/cap-" + hex.EncodeToString(rnd[:])
	_ = t.backend.ForgetInteractionState(sessionCtx)
	sess := browser.NewCapabilitySession(ctxExec{ctx: sessionCtx, b: t.backend}, trusted.ProfileRef, scope, "route-capability", plan.profile, budget)
	sess.Operation, sess.Execution, sess.Step = trusted.Operation, "exec-"+trusted.Operation, "cap-"+browser.SafeRef(capability.ID)
	res, runErr := sess.Run(sessionCtx, capability, capArgs)
	if blockedErr == nil {
		if after, err := t.backend.NavigationsBlocked(sessionCtx); err == nil {
			n := after - blockedBefore
			res.NavigationsBlocked = &n
		}
	}
	if runErr != nil {
		code := "capability_failed"
		switch {
		case errors.Is(runErr, browser.ErrResponseLost):
			code = "response_lost"
		case errors.Is(runErr, browser.ErrCrashed):
			code = "connector_crashed"
		case errors.Is(runErr, browser.ErrRolledBack):
			code = "rolled_back"
		case errors.As(runErr, new(faults.Injected)):
			code = "session_evicted"
		}
		res.Code = code
		t.logger.Warn("capability run interrupted", zap.String("capability", res.CapabilityRef), zap.String("code", code))
		return createTextErrorResult(struct {
			browser.CapabilityResult
			Error string `json:"error"`
		}{res, runErr.Error()})
	}
	if !res.OK {
		return createTextErrorResult(res)
	}
	return createTextResult(res)
}

// navigationRefused answers a refused first navigation with the guard counter
// of the call: the refusal the guard made is evidence, not lost.
func (t *CapabilityRunTool) navigationRefused(ctx context.Context, plan *capabilityPlan, err error, before int64, beforeErr error) (*mcp.CallToolResult, error) {
	var blocked *int64
	if beforeErr == nil {
		if after, e := t.backend.NavigationsBlocked(ctx); e == nil {
			n := after - before
			blocked = &n
		}
	}
	// A refusal that the guard made (its counter moved during this call) is
	// structured with its counter, whatever generic error the browser gave
	// (ERR_BLOCKED_BY_CLIENT); any other error keeps its own typed answer
	// (an expired session, a closed vault).
	code := navigationCodeRe.FindString(err.Error())
	if code == "" && blocked != nil && *blocked > 0 {
		code = "navigation_origin_forbidden"
	}
	if code == "" {
		return createErrorResult(err), nil
	}
	res := browser.CapabilityResult{CapabilityRef: plan.capabilityRef(), Code: code, NavigationsBlocked: blocked}
	return createTextErrorResult(struct {
		browser.CapabilityResult
		Error string `json:"error"`
	}{res, err.Error()})
}

var navigationCodeRe = regexp.MustCompile(`navigation_[a-z_]+`)

// ctxExec binds a backend to the call context so it satisfies browser.OpExecutor.
type ctxExec struct {
	ctx context.Context
	b   capabilityBackend
}

func (c ctxExec) ExecuteInteractionOp(_ context.Context, req browser.InteractionOpRequest) (*browser.InteractionOpResponse, string, error) {
	return c.b.ExecuteInteractionOp(c.ctx, req)
}
func (c ctxExec) PageHoldsSecret(context.Context) (bool, error) { return c.b.PageHoldsSecret(c.ctx) }
func (c ctxExec) ForgetInteractionState()                       { _ = c.b.ForgetInteractionState(c.ctx) }

func createTextErrorResult(v any) (*mcp.CallToolResult, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return createErrorResult(err), nil
	}
	return &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(string(raw))}, IsError: true}, nil
}

// pathOnly is the path of a path-and-query, without a trailing slash.
func pathOnly(p string) string {
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return p
}
