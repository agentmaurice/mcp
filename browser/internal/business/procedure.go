package business

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// Procedure runs a complete, parameterized journey in one ordinary session.
// A recording is emitted only after its postconditions pass. It carries no
// permission, session state, resolved values or selectors.
func (m *BrowserManager) Procedure(ctx context.Context, req shared.ProcedureRequest) (*shared.ProcedureResult, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	key := m.sessionKey(ctx)
	if shared.IsProfileSessionKey(key) {
		return nil, shared.ErrValidation("procedures cannot use a held profile")
	}
	// Keep the entire sequence on a single target. Never wrap it in
	// executeWithRecovery: a later failure cannot justify repeating a write.
	m.opMu.Lock()
	defer m.opMu.Unlock()
	ctx, cancel := context.WithTimeout(m.ensureSessionContext(ctx), 15*time.Second)
	defer cancel()
	if ctx.Err() != nil || !m.isRunning() || m.ensureConnected(ctx) != nil {
		return nil, shared.ErrServiceUnavailable("browser-manager")
	}
	var seed shared.SnapshotElement
	var source string
	if req.Mode == "record" {
		var err error
		seed, err = m.resolveElement(key, "", req.Ref)
		if err != nil || seed.Target == nil {
			return nil, shared.ErrValidation("procedure requires a current semantic ref")
		}
		m.refsMu.RLock()
		if state := m.snapshotBySess[normalizeSessionKey(key)]; state != nil {
			source = state.currentSnapshotURL
		}
		m.refsMu.RUnlock()
		if source == "" {
			return nil, shared.ErrValidation("procedure requires an active snapshot")
		}
	}
	// Private observations invalidate the kernel's previously published refs.
	m.storeSnapshotRefs(key, &shared.SnapshotResult{})
	return withClientResult(ctx, m.client, func(c *browser.Client) (*shared.ProcedureResult, error) {
		return runProcedure(ctx, c, req, seed, source)
	})
}

type procedurePage interface {
	ConfirmProcedureTarget(context.Context, *shared.SnapshotTarget, string) bool
	GetPageInfo(context.Context) (*shared.PageInfo, error)
	ProcedureSnapshot(context.Context) (*shared.SnapshotResult, error)
	Click(context.Context, shared.ClickRequest) (*shared.ClickResult, error)
	Fill(context.Context, shared.FillRequest) (*shared.FillResult, error)
	Assert(context.Context, shared.AssertRequest) (*shared.AssertResult, error)
}

func procedureOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func runProcedure(ctx context.Context, page procedurePage, req shared.ProcedureRequest, seed shared.SnapshotElement, source string) (*shared.ProcedureResult, error) {
	plan := req.Procedure
	plan.Steps = append([]shared.ProcedureStep(nil), plan.Steps...)
	if req.Mode == "record" {
		plan.Version = 1
		plan.Origin = procedureOrigin(source)
	}
	if plan.Origin == "" {
		return nil, shared.ErrValidation("procedure requires an HTTP(S) origin")
	}
	for i := range plan.Steps {
		step := &plan.Steps[i]
		var code string
		switch step.Action {
		case "assert_url", "assert_text":
			code = checkPostcondition(ctx, page, plan.Origin, step.Action, req.Params[step.Expected])
		case "click", "fill":
			code = procedureAction(ctx, page, step, req.Params, plan.Origin, seed, source)
			seed, source = shared.SnapshotElement{}, ""
		default:
			code = "invalid_step"
		}
		if code != "" {
			return nil, shared.ErrValidationf("procedure stopped at step %d: %s. Check the page before retrying", i+1, code)
		}
	}
	result := &shared.ProcedureResult{Completed: len(plan.Steps)}
	if req.Mode == "record" {
		result.Procedure = &plan
	}
	return result, nil
}

func procedureAction(ctx context.Context, page procedurePage, step *shared.ProcedureStep, params map[string]string, origin string, seed shared.SnapshotElement, source string) string {
	if !atProcedureOrigin(ctx, page, origin) {
		return "origin_unverified"
	}
	snap, err := page.ProcedureSnapshot(ctx)
	if err != nil || snap == nil {
		return "incomplete_snapshot"
	}
	if procedureOrigin(snap.URL) != origin {
		return "origin_changed"
	}
	if source != "" {
		if snap.URL != source {
			return "stale_ref"
		}
		step.Role = seed.Role
	}
	var match *shared.SnapshotElement
	for i := range snap.Elements {
		el := &snap.Elements[i]
		if !shared.ProcedureRoleAllowed(step.Action, el.Role) || step.Role != "" && step.Role != el.Role || !strings.Contains(el.Name, params[step.Target]) {
			continue
		}
		if match != nil {
			return "ambiguous_target"
		}
		match = el
	}
	if match == nil || match.Target == nil {
		return "target_missing"
	}
	if snap.Truncated && !page.ConfirmProcedureTarget(ctx, match.Target, params[step.Target]) {
		return "incomplete_snapshot"
	}
	if source != "" && match.Name != seed.Name {
		return "stale_ref"
	}
	if strings.EqualFold(match.Type, "password") || strings.EqualFold(match.Type, "file") {
		return "protected_target"
	}
	step.Role = match.Role
	if !atProcedureOrigin(ctx, page, origin) {
		return "origin_unverified"
	}
	if step.Action == "click" {
		result, err := page.Click(ctx, shared.ClickRequest{Target: match.Target, Ref: match.Ref, Timeout: 3000})
		if err != nil || result == nil || !result.Success {
			return "click_unconfirmed"
		}
	} else {
		result, err := page.Fill(ctx, shared.FillRequest{Target: match.Target, Ref: match.Ref, Value: params[step.Value], Clear: true, Timeout: 3000})
		if err != nil || result == nil || !result.Success {
			return "fill_unconfirmed"
		}
	}
	if !atProcedureOrigin(ctx, page, origin) {
		return "origin_unverified"
	}
	return ""
}

func atProcedureOrigin(ctx context.Context, page procedurePage, origin string) bool {
	if ctx.Err() != nil {
		return false
	}
	info, err := page.GetPageInfo(ctx)
	return err == nil && info != nil && procedureOrigin(info.URL) == origin && ctx.Err() == nil
}

// Only observations are polled. Neither parameters nor page text are included
// in errors, including errors raised by the underlying driver.
func checkPostcondition(ctx context.Context, page procedurePage, origin, action, expected string) string {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		info, err := page.GetPageInfo(ctx)
		if err != nil || info == nil || procedureOrigin(info.URL) != origin {
			return "origin_unverified"
		}
		if action == "assert_url" {
			decoded, err := url.PathUnescape(strings.TrimPrefix(info.URL, origin))
			if err == nil && strings.Contains(decoded, expected) && ctx.Err() == nil {
				return ""
			}
		} else {
			res, err := page.Assert(ctx, shared.AssertRequest{Assertion: "text_contains", Selector: "body", Expected: expected})
			if err == nil && res != nil && res.Pass && atProcedureOrigin(ctx, page, origin) {
				return ""
			}
		}
		select {
		case <-ctx.Done():
			return "assertion_failed"
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "assertion_failed"
}
