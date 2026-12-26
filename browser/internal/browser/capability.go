package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
)

// EntityProfile is the published profile of an entity (origins, markers,
// versioned capabilities with their DOM walk-through). The connector runs any
// capability it publishes through the pinned interaction-dom asset; it holds no
// DOM engine of its own (PIL-19).
type EntityProfile struct {
	Ref       string                     `json:"ref"`
	Version   string                     `json:"version"`
	Origins   []string                   `json:"origines"`
	Markers   map[string]json.RawMessage `json:"marqueurs,omitempty"`
	Caps      []Capability               `json:"capacites"`
	Qualified string                     `json:"qualification,omitempty"`
}

// Capability is one published, versioned capability of a profile.
type Capability struct {
	ID            string     `json:"id"`
	Version       string     `json:"version"`
	Effect        string     `json:"effet"` // lecture | ecriture
	Arguments     []string   `json:"arguments"`
	Status        string     `json:"statut,omitempty"` // bloque: published but not runnable
	DependsOn     string     `json:"depend_de,omitempty"`
	Steps         []StepSpec `json:"deroule"`
	Postcondition string     `json:"postcondition,omitempty"`

	// postQuery is the wait query of the published postcondition marker,
	// resolved when the profile is parsed (nil without postcondition).
	postQuery json.RawMessage
}

// marker is one published landmark of a profile: a locator the kernel can
// wait for, which may name capability arguments.
type marker struct {
	Locator json.RawMessage `json:"locator"`
}

var markerLocatorKinds = map[string]bool{"role_name": true, "label": true, "text": true, "test_id": true}

// postconditionQuery resolves the marker a capability names as postcondition.
func (p EntityProfile) postconditionQuery(c Capability) (json.RawMessage, error) {
	if c.Postcondition == "" {
		return nil, nil
	}
	raw, ok := p.Markers[c.Postcondition]
	if !ok {
		return nil, fmt.Errorf("capability %s@%s: postcondition %q is not a published marker", c.ID, c.Version, c.Postcondition)
	}
	var m marker
	if err := json.Unmarshal(raw, &m); err != nil || len(m.Locator) == 0 {
		return nil, fmt.Errorf("marker %q has no locator", c.Postcondition)
	}
	// The locator is checked here, at publication: a malformed one must not
	// reach the kernel after a write was sent.
	var loc struct {
		Kind  string `json:"kind"`
		Value string `json:"value"`
		Exact *bool  `json:"exact"`
	}
	dec := json.NewDecoder(bytes.NewReader(m.Locator))
	dec.DisallowUnknownFields() // kind, value, exact: nothing else, typed
	if err := dec.Decode(&loc); err != nil || !markerLocatorKinds[loc.Kind] || strings.TrimSpace(loc.Value) == "" {
		return nil, fmt.Errorf("marker %q: locator needs a kind (role_name, label, text, test_id), a value and an optional boolean exact", c.Postcondition)
	}
	return mustJSON(map[string]json.RawMessage{"locator": m.Locator}), nil
}

// StepSpec is one ABI operation of a walk-through.
type StepSpec struct {
	Op        string          `json:"op"`
	As        string          `json:"as,omitempty"`
	Target    string          `json:"target,omitempty"`
	Locator   json.RawMessage `json:"locator,omitempty"`
	Query     json.RawMessage `json:"query,omitempty"`
	Condition string          `json:"condition,omitempty"`
	Action    json.RawMessage `json:"action,omitempty"`
	Assertion json.RawMessage `json:"assertion,omitempty"`
}

// ParseEntityProfile reads and validates a profile.
func ParseEntityProfile(data []byte) (EntityProfile, error) {
	var p EntityProfile
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("entity profile unreadable: %w", err)
	}
	if p.Ref == "" || p.Version == "" || len(p.Origins) == 0 || len(p.Caps) == 0 {
		return p, errors.New("entity profile needs ref, version, origines and capacites")
	}
	for i, o := range p.Origins {
		canon := originOfURL(o)
		if canon == "" || canon != strings.ToLower(strings.TrimRight(o, "/")) {
			return p, fmt.Errorf("entity profile origin %q is not a bare origin", o)
		}
		p.Origins[i] = canon // a trailing slash is another spelling of the same origin
	}
	seen := map[string]bool{}
	for i := range p.Caps {
		c := &p.Caps[i]
		key := c.ID + "@" + c.Version
		if c.ID == "" || c.Version == "" || seen[key] {
			return p, fmt.Errorf("capability %q: id/version missing or duplicated", key)
		}
		seen[key] = true
		if c.Status == "bloque" {
			continue
		}
		if len(c.Steps) == 0 {
			return p, fmt.Errorf("capability %s has no walk-through", key)
		}
		for i, s := range c.Steps {
			if !interactionOps[s.Op] {
				return p, fmt.Errorf("capability %s step %d: op %q is not part of interaction_dom/v1", key, i, s.Op)
			}
		}
		// A postcondition names a published marker: a name the executor cannot
		// evaluate is refused at publication, never skipped at run time.
		q, err := p.postconditionQuery(*c)
		if err != nil {
			return p, err
		}
		c.postQuery = q
	}
	return p, nil
}

// Capability returns the published capability id@version ("" version = any).
func (p EntityProfile) Capability(id, version string) (Capability, bool) {
	for _, c := range p.Caps {
		if c.ID == id && (version == "" || c.Version == version) {
			return c, true
		}
	}
	return Capability{}, false
}

// OpExecutor runs ABI operations on a page. *Client implements it through CDP.
type OpExecutor interface {
	ExecuteInteractionOp(ctx context.Context, req InteractionOpRequest) (*InteractionOpResponse, string, error)
	ForgetInteractionState()
	// PageHoldsSecret reads the whole page (never the capped observation) and
	// reports whether it holds a secret. An error is a refusal, never a pass.
	PageHoldsSecret(ctx context.Context) (bool, error)
}

// Errors of the capability runner that a lost or interrupted acknowledgement
// can produce after the effect was dispatched.
var (
	ErrResponseLost = errors.New("capability response lost after dispatch")
	ErrCrashed      = errors.New("connector crashed after dispatch")
	ErrRolledBack   = errors.New("migration rolled back with an effect in flight")
)

// OpReceipt is the redacted journal line of one operation.
type OpReceipt struct {
	Op         string `json:"op"`
	RequestRef string `json:"request_ref"`
	Status     string `json:"status"`
	Code       string `json:"code,omitempty"`
	Dispatch   string `json:"dispatch,omitempty"`
	// Effect key of the operation this run belongs to (echoed, never invented).
	OperationID  string `json:"operation_id,omitempty"`
	ExecutionRef string `json:"execution_ref,omitempty"`
	StepRef      string `json:"step_ref,omitempty"`
}

// CapabilityResult is the outcome of one capability run.
type CapabilityResult struct {
	CapabilityRef string      `json:"capability_ref"`
	Ops           []OpReceipt `json:"ops"`
	OK            bool        `json:"ok"`
	// EffectDispatched is true as soon as an interact op was sent or may have been.
	EffectDispatched bool   `json:"effect_dispatched"`
	Code             string `json:"code,omitempty"`
	// FinalURL is the document the walk-through ended on (identity proof of a
	// navigation such as opening a record).
	FinalURL string `json:"final_url,omitempty"`
	// NavigationsBlocked counts the document requests the navigation guard
	// refused during the call (nil when the counter could not be read).
	NavigationsBlocked *int64 `json:"navigations_blocked,omitempty"`
}

// CapabilitySession carries the binding of a run: session, scope, route,
// document and observation counters. A navigation opens a new document.
type CapabilitySession struct {
	Exec       OpExecutor
	SessionRef string
	ScopeRef   string
	RouteRef   string
	Profile    EntityProfile
	Budget     InteractionBudget
	// Operation, Execution and Step identify the effect this session runs for;
	// every receipt of the journal carries them.
	Operation, Execution, Step string

	generation  int64
	scopes      int
	observation int
	requests    int
	url         string
}

// NewCapabilitySession starts a session bound to the profile.
func NewCapabilitySession(exec OpExecutor, sessionRef, scopeRef, routeRef string, p EntityProfile, b InteractionBudget) *CapabilitySession {
	if b.DeadlineMS == 0 {
		b = InteractionBudget{DeadlineMS: 2000, MaxResults: 50, MaxTextBytes: 16384}
	}
	return &CapabilitySession{Exec: exec, SessionRef: sessionRef, ScopeRef: scopeRef, RouteRef: routeRef, Profile: p, Budget: b, generation: 1}
}

// NewDocument records that the page moved to another document: every target
// observed before is refused by the kernel as stale.
func (s *CapabilitySession) NewDocument(url string) {
	s.generation++
	s.observation = 0
	s.url = url
}

// freshScope starts a new kernel binding on the current page, as a new call
// does: new scope, first document, no observation. Targets of the previous
// scope are never reachable from it.
func (s *CapabilitySession) freshScope() {
	s.scopes++
	s.ScopeRef = fmt.Sprintf("%s/post-%d", strings.SplitN(s.ScopeRef, "/post-", 2)[0], s.scopes)
	s.generation = 1
	s.observation = 0
	s.url = ""
}

// Generation is the current document generation (for evidence only).
func (s *CapabilitySession) Generation() int64 { return s.generation }

func (s *CapabilitySession) context() InteractionContext {
	return InteractionContext{SessionRef: s.SessionRef, ScopeRef: s.ScopeRef, ObservationRef: fmt.Sprintf("observation/%d", s.observation),
		RouteRef: s.RouteRef, DocumentRef: fmt.Sprintf("document/%d", s.generation), DocumentGeneration: s.generation,
		FrameRef: "frame/top", FrameGeneration: 1}
}

var argRe = regexp.MustCompile(`\{\{(\w+)\}\}`)

func substitute(raw json.RawMessage, args map[string]string) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var missing string
	out := argRe.ReplaceAllFunc(raw, func(m []byte) []byte {
		name := string(argRe.FindSubmatch(m)[1])
		v, ok := args[name]
		if !ok {
			missing = name
			return m
		}
		enc, _ := json.Marshal(v)
		return enc[1 : len(enc)-1] // the JSON string body, quotes and escapes kept
	})
	if missing != "" {
		return nil, fmt.Errorf("argument missing: %s", missing)
	}
	return out, nil
}

// Run walks one capability and stops at the first operation that is not
// completed. It never invents success: a blocked capability or an empty
// walk-through is a typed refusal.
func (s *CapabilitySession) Run(ctx context.Context, cap Capability, args map[string]string) (CapabilityResult, error) {
	res := CapabilityResult{CapabilityRef: cap.ID + "@" + cap.Version}
	if cap.Status == "bloque" || len(cap.Steps) == 0 {
		res.Code = "capability_unavailable"
		return res, nil
	}
	// The postcondition is resolved on the profile of this session at run
	// time: a marker changed after parsing is the one evaluated.
	cap.postQuery = nil
	if cap.Postcondition != "" {
		q, err := s.Profile.postconditionQuery(cap)
		if err != nil {
			res.Code = "postcondition_unpublished"
			return res, nil
		}
		cap.postQuery = q
	}
	if err := checkArguments(cap, args); err != nil {
		return res, err
	}
	targets := map[string]json.RawMessage{}
	// The effect of a write capability is its last interact: earlier ones only
	// edit the form. The fault hooks break the acknowledgement of that step.
	lastInteract := -1
	for i, st := range cap.Steps {
		if st.Op == "interact" {
			lastInteract = i
		}
	}
	for stepIndex, step := range cap.Steps {
		req := InteractionOpRequest{Op: step.Op, Budget: s.Budget, AnchorRef: anchorOf(s.Profile.Ref)}
		var err error
		switch step.Op {
		case "observe":
			s.observation++
		case "find":
			if req.Query, err = substitute(mustJSON(map[string]json.RawMessage{"locator": step.Locator}), args); err != nil {
				return res, err
			}
		case "wait":
			if req.Query, err = substitute(step.Query, args); err != nil {
				return res, err
			}
			req.Condition = mustJSON(map[string]string{"kind": step.Condition})
			req.Budget.WaitMS = req.Budget.DeadlineMS
			if req.Budget.WaitMS > 5000 {
				req.Budget.WaitMS = 5000
			}
		case "interact", "verify":
			t, ok := targets[step.Target]
			if !ok {
				res.Ops = append(res.Ops, OpReceipt{Op: step.Op, Status: "failed", Code: "element_stale", Dispatch: "not_sent"})
				res.Code = "element_stale"
				return res, nil
			}
			req.Target = t
			if step.Op == "interact" {
				if req.Action, err = substitute(step.Action, args); err != nil {
					return res, err
				}
			} else if req.Assertion, err = substitute(step.Assertion, args); err != nil {
				return res, err
			}
		}
		if step.Op == "interact" {
			faults.Wait(faults.PauseBeforeInteract) // bench: the page may change now
			// The last thing before the effect: the entire page is read after the
			// pause, so what the page grew meanwhile is read too. The kernel
			// observation is capped, hence this whole-page read.
			if code := s.secretGate(ctx); code != "" {
				res.Ops = append(res.Ops, OpReceipt{Op: step.Op, Status: "refused", Code: code, Dispatch: "not_sent",
					OperationID: s.Operation, ExecutionRef: s.Execution, StepRef: s.Step})
				res.Code = code
				return res, nil
			}
		}
		s.requests++
		req.RequestRef = fmt.Sprintf("req/%s/%d", safeRef(cap.ID), s.requests)
		req.Context = s.context()
		resp, url, err := s.Exec.ExecuteInteractionOp(ctx, req)
		if err != nil {
			if errors.Is(err, ErrSecretFiltered) {
				// The interaction script found a secret in the same evaluation as the
				// click and did not click.
				res.Ops = append(res.Ops, OpReceipt{Op: step.Op, Status: "refused", Code: "secret_filtered", Dispatch: "not_sent",
					OperationID: s.Operation, ExecutionRef: s.Execution, StepRef: s.Step})
				res.Code = "secret_filtered"
				return res, nil
			}
			if step.Op == "interact" && !errors.Is(err, ErrOpNotSent) {
				// The connector cannot tell whether the click reached the page.
				res.EffectDispatched = true
			}
			return res, err
		}
		if ContainsSecretJSON(resp) {
			// An answer that carries a secret is dropped, never journaled; an
			// effect already sent is still counted.
			if step.Op == "interact" && resp.ActionDispatch != "" && resp.ActionDispatch != "not_sent" {
				// Anything but a plain "not sent" may have reached the page.
				res.EffectDispatched = true
			}
			res.Ops = append(res.Ops, OpReceipt{Op: step.Op, RequestRef: req.RequestRef, Status: "refused", Code: "secret_filtered",
				Dispatch: dispatchOf(step.Op, resp.ActionDispatch), OperationID: s.Operation, ExecutionRef: s.Execution, StepRef: s.Step})
			res.Code = "secret_filtered"
			return res, nil
		}
		if s.url == "" {
			s.url = url // the first document the session sees
		}
		if url != "" {
			res.FinalURL = url
		}
		receipt := OpReceipt{Op: step.Op, RequestRef: req.RequestRef, Status: resp.Status, Dispatch: resp.ActionDispatch,
			OperationID: s.Operation, ExecutionRef: s.Execution, StepRef: s.Step}
		if resp.Error != nil {
			receipt.Code = resp.Error.Code
		}
		stepSent := step.Op == "interact" && (resp.ActionDispatch == "sent" || resp.ActionDispatch == "unknown")
		if stepSent {
			res.EffectDispatched = true
			if url != "" && s.url != "" && url != s.url {
				s.NewDocument(url)
			}
		}
		if step.Op == "verify" && resp.Status == "completed" && !assertionPassed(resp.Result) {
			receipt.Status, receipt.Code = "failed", "postcondition_failed"
		}
		if step.Op == "find" && resp.Status == "completed" {
			var r struct {
				Elements []json.RawMessage `json:"elements"`
			}
			_ = json.Unmarshal(resp.Result, &r)
			switch {
			case len(r.Elements) == 0:
				receipt.Status, receipt.Code = "failed", "no_match"
			case len(r.Elements) > 1:
				// Several elements answer the locator: the first is never chosen.
				receipt.Status, receipt.Code = "failed", "ambiguous"
			default:
				targets[step.As] = r.Elements[0]
			}
		}
		res.Ops = append(res.Ops, receipt)
		if stepSent && cap.Effect == "ecriture" && stepIndex == lastInteract {
			if err := injectedAfterDispatch(s.Exec); err != nil {
				return res, err
			}
		}
		if step.Op == "wait" && receipt.Status == "timeout" && receipt.Code == "" {
			// A wait for exactly one element that never came: tell an absent
			// target from several candidates, with a find that has no effect.
			receipt.Code = s.typeTimeout(ctx, cap, req)
		}
		if receipt.Status != "completed" {
			res.Code = receipt.Code
			if res.Code == "" {
				res.Code = resp.Status
			}
			return res, nil
		}
	}
	if cap.postQuery != nil {
		// The published postcondition is observed after the walk-through: the
		// capability succeeds on what the page shows, never on the return of
		// its last operation alone.
		ok, err := s.postcondition(ctx, cap, args, &res)
		if err != nil || !ok {
			return res, err
		}
	}
	res.OK = true
	return res, nil
}

var errBudgetSpent = errors.New("postcondition budget spent")

// boundedOp runs one operation and returns at the latest when ctx ends, even
// if the executor ignores it: the postcondition never outlives its budget. A
// late answer is dropped.
func (s *CapabilitySession) boundedOp(ctx context.Context, req InteractionOpRequest) (*InteractionOpResponse, string, error) {
	type answer struct {
		resp *InteractionOpResponse
		url  string
		err  error
	}
	ch := make(chan answer, 1)
	go func() {
		r, u, e := s.Exec.ExecuteInteractionOp(ctx, req)
		ch <- answer{r, u, e}
	}()
	select {
	case a := <-ch:
		return a.resp, a.url, a.err
	case <-ctx.Done():
		return nil, "", errBudgetSpent
	}
}

// typeTimeout probes the query of a timed-out wait once: "ambiguous" when
// several elements answer it, "timeout" otherwise.
func (s *CapabilitySession) typeTimeout(ctx context.Context, cap Capability, wait InteractionOpRequest) string {
	var q struct {
		Locator json.RawMessage `json:"locator"`
	}
	if json.Unmarshal(wait.Query, &q) != nil || len(q.Locator) == 0 {
		return "timeout"
	}
	s.requests++
	probe := InteractionOpRequest{Op: "find", Budget: s.Budget, AnchorRef: wait.AnchorRef, Query: wait.Query,
		RequestRef: fmt.Sprintf("req/%s/%d/timeout-probe", safeRef(cap.ID), s.requests), Context: s.context()}
	probe.Budget.WaitMS = 0
	resp, _, err := s.Exec.ExecuteInteractionOp(ctx, probe)
	if err != nil {
		return "timeout"
	}
	if resp.Error != nil && resp.Error.Code == "ambiguous" {
		return "ambiguous"
	}
	// A completed find that lists several elements is the same ambiguity.
	var r struct {
		Elements []json.RawMessage `json:"elements"`
	}
	if resp.Status == "completed" && json.Unmarshal(resp.Result, &r) == nil && len(r.Elements) > 1 {
		return "ambiguous"
	}
	return "timeout"
}

// postcondition waits for the marker the capability publishes as its
// postcondition, within the operation budget.
func (s *CapabilitySession) postcondition(ctx context.Context, cap Capability, args map[string]string, res *CapabilityResult) (bool, error) {
	q, err := substitute(cap.postQuery, args)
	if err != nil {
		return false, err
	}
	req := InteractionOpRequest{Op: "wait", Budget: s.Budget, AnchorRef: anchorOf(s.Profile.Ref), Query: q,
		Condition: mustJSON(map[string]string{"kind": "present"})}
	req.Budget.WaitMS = req.Budget.DeadlineMS
	if req.Budget.WaitMS > 5000 {
		req.Budget.WaitMS = 5000
	}
	// After an effect the page may be on another document, or still moving to
	// it: the postcondition is observed in a fresh world of the current
	// document, retried within the budget while the navigation settles.
	if res.EffectDispatched {
		s.Exec.ForgetInteractionState()
		s.freshScope()
	}
	// One budget for the whole postcondition, retries included: nothing starts
	// after it, no answer that arrives after it counts, and the caller's own
	// context is bounded by it.
	deadline := time.Now().Add(time.Duration(req.Budget.DeadlineMS) * time.Millisecond)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	late := func() bool { return !time.Now().Before(deadline) }
	var resp *InteractionOpResponse
	var url string
	timedOut := false
	for {
		if late() {
			timedOut = true
			break
		}
		if res.EffectDispatched {
			// A fresh world observes its document before anything is asked of it.
			s.observation++
			s.requests++
			obs := InteractionOpRequest{Op: "observe", Budget: s.Budget, AnchorRef: req.AnchorRef,
				RequestRef: fmt.Sprintf("req/%s/%d/postcondition-observe", safeRef(cap.ID), s.requests), Context: s.context()}
			var oresp *InteractionOpResponse
			oresp, _, err = s.boundedOp(ctx, obs)
			if errors.Is(err, errBudgetSpent) {
				timedOut = true
				break
			}
			// A refused observation (document_changed, frame_changed...) is not
			// an observation: the world is rebuilt and the postcondition waits.
			if err == nil && (oresp == nil || oresp.Status != "completed") {
				err = errors.New("postcondition observation not completed")
			}
		}
		if left := time.Until(deadline); left <= 0 {
			timedOut = true
			break
		} else if left < time.Duration(req.Budget.WaitMS)*time.Millisecond {
			req.Budget.WaitMS = int(left / time.Millisecond)
			if req.Budget.WaitMS < 1 {
				req.Budget.WaitMS = 1
			}
		}
		if err == nil {
			s.requests++
			req.RequestRef = fmt.Sprintf("req/%s/%d/postcondition", safeRef(cap.ID), s.requests)
			req.Context = s.context()
			resp, url, err = s.boundedOp(ctx, req)
			if errors.Is(err, errBudgetSpent) {
				timedOut = true
				break
			}
		}
		if late() {
			timedOut = true // an answer that comes back after the budget proves nothing
			break
		}
		// A single-page app that changes its route after the click answers
		// document_changed: the new document is observed again, within the budget.
		moved := err != nil || (resp != nil && resp.Error != nil && (resp.Error.Code == "document_changed" || resp.Error.Code == "frame_changed"))
		if !moved || !res.EffectDispatched || ctx.Err() != nil {
			break
		}
		if time.Until(deadline) <= 150*time.Millisecond {
			timedOut = true
			break
		}
		s.Exec.ForgetInteractionState()
		s.freshScope()
		time.Sleep(150 * time.Millisecond)
		err = nil
	}
	if timedOut {
		receipt := OpReceipt{Op: "postcondition", RequestRef: req.RequestRef, Status: "failed", Code: "postcondition_failed:timeout",
			OperationID: s.Operation, ExecutionRef: s.Execution, StepRef: s.Step}
		res.Ops = append(res.Ops, receipt)
		res.Code = "postcondition_failed"
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if url != "" {
		res.FinalURL = url
	}
	receipt := OpReceipt{Op: "postcondition", RequestRef: req.RequestRef, Status: resp.Status,
		OperationID: s.Operation, ExecutionRef: s.Execution, StepRef: s.Step}
	if resp.Status != "completed" {
		// The kernel's own status stays in the receipt (timeout, ambiguous...).
		receipt.Code = "postcondition_failed"
		if resp.Error != nil && resp.Error.Code != "" {
			receipt.Code = "postcondition_failed:" + resp.Error.Code
		}
		res.Ops = append(res.Ops, receipt)
		res.Code = "postcondition_failed"
		return false, nil
	}
	res.Ops = append(res.Ops, receipt)
	return true, nil
}

// SetURL records the document the session starts on (after the first navigation).
func (s *CapabilitySession) SetURL(url string) { s.url = url }

// injectedAfterDispatch is where the bench breaks the acknowledgement of an
// effect that was applied. In a distributed build every Fire is false.
func injectedAfterDispatch(exec OpExecutor) error {
	switch {
	case faults.Fire(faults.LostResponse):
		return ErrResponseLost
	case faults.Fire(faults.CrashBeforeAck):
		exec.ForgetInteractionState()
		return ErrCrashed
	case faults.Fire(faults.Evict):
		exec.ForgetInteractionState()
		return faults.Injected{Name: faults.Evict}
	case faults.Fire(faults.Rollback):
		return ErrRolledBack
	}
	return nil
}

func assertionPassed(raw json.RawMessage) bool {
	var r struct {
		Passed bool `json:"assertion_passed"`
	}
	return json.Unmarshal(raw, &r) == nil && r.Passed
}

func mustJSON(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

var unsafeRef = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func safeRef(s string) string { return unsafeRef.ReplaceAllString(s, "-") }

// SafeRef makes a capability id usable inside an opaque reference.
func SafeRef(s string) string { return safeRef(s) }

func anchorOf(profileRef string) string { return "anchor/" + safeRef(profileRef) }

// checkArguments refuses a run whose walk-through names an argument that is
// missing, before any operation is sent: a write must never discover a missing
// value after its effect.
// CheckArguments is the exported form, for a caller that navigates first.
func CheckArguments(c Capability, args map[string]string) error { return checkArguments(c, args) }

func checkArguments(c Capability, args map[string]string) error {
	raw, _ := json.Marshal(c.Steps)
	raw = append(raw, c.postQuery...)
	for _, m := range argRe.FindAllSubmatch(raw, -1) {
		if _, ok := args[string(m[1])]; !ok {
			return fmt.Errorf("argument missing: %s", m[1])
		}
	}
	return nil
}

// secretGate is "" when the whole page is clean, else the typed refusal code.
func (s *CapabilitySession) secretGate(ctx context.Context) string {
	found, err := s.Exec.PageHoldsSecret(ctx)
	if found || err != nil {
		// A page that cannot be read whole is refused as if it held a secret: the
		// extension does the same with what it cannot encode.
		return "secret_filtered"
	}
	return ""
}

// dispatchOf is the dispatch verdict of a refusal receipt: one of the three
// words the kernel speaks, never a free string from the answer (which may be
// the very thing the filter dropped).
func dispatchOf(op, dispatch string) string {
	if op != "interact" {
		return ""
	}
	switch dispatch {
	case "sent", "unknown", "not_sent":
		return dispatch
	}
	return "unknown"
}
