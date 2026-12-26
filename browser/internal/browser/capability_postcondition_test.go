package browser

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const postProfile = `{"ref":"profile:test:post","version":"1.0.0","origines":["http://127.0.0.1:1"],
"marqueurs":{"fiche":{"locator":{"kind":"role_name","value":"Fiche {{name}}","exact":true},"note":"n"}},
"capacites":[
 {"id":"item.open","version":"1.0.0","effet":"lecture","arguments":["name"],"deroule":[
   {"op":"observe"},
   {"op":"find","as":"b","locator":{"kind":"role_name","value":"Ouvrir","exact":true}},
   {"op":"interact","target":"b","action":{"kind":"click"}}],
  "postcondition":"fiche"}
]}`

// AGENT-2180: the published postcondition is observed after the walk-through.
func TestPostconditionIsEvaluatedAfterTheWalkThrough(t *testing.T) {
	p, err := ParseEntityProfile([]byte(postProfile))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeExec{}
	s := NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	c, _ := p.Capability("item.open", "1.0.0")
	res, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if err != nil || !res.OK {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	last := f.reqs[len(f.reqs)-1]
	if last.Op != "wait" || !strings.Contains(string(last.Query), `"Fiche Acme"`) || !strings.Contains(string(last.Condition), "present") {
		t.Fatalf("postcondition not waited for: %+v", last)
	}
	// After the click the page may be another document: a fresh world observes it first.
	if prev := f.reqs[len(f.reqs)-2]; prev.Op != "observe" || prev.Context.ScopeRef == "scope/t" || prev.Context.ObservationRef != "observation/1" || f.forgot == 0 {
		t.Fatalf("postcondition not observed in a fresh world after the effect: %+v forgot=%d", prev, f.forgot)
	}
	if res.Ops[len(res.Ops)-1].Op != "postcondition" {
		t.Fatalf("no postcondition receipt: %+v", res.Ops)
	}
}

func TestFailedPostconditionFailsTheCapability(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	f := &fakeExec{results: map[string]InteractionOpResponse{"wait": {Status: "timeout"}}}
	s := NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	c, _ := p.Capability("item.open", "1.0.0")
	res, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if err != nil || res.OK || res.Code != "postcondition_failed" || !res.EffectDispatched || res.Ops[len(res.Ops)-1].Status != "timeout" {
		t.Fatalf("a missing postcondition must fail the capability after its effect: %+v %v", res, err)
	}
}

func TestPostconditionMustNameAPublishedMarker(t *testing.T) {
	bad := strings.Replace(postProfile, `"postcondition":"fiche"`, `"postcondition":"inconnu"`, 1)
	if _, err := ParseEntityProfile([]byte(bad)); err == nil || !strings.Contains(err.Error(), "not a published marker") {
		t.Fatalf("unknown marker accepted: %v", err)
	}
	for _, loc := range []string{`true`, `{"kind":"xpath","value":"//a"}`, `{"kind":"role_name","value":" "}`,
		`{"kind":"role_name","value":"Terminé","exact":"true"}`, `{"kind":"role_name","value":"A","within":"x"}`} {
		bad := strings.Replace(postProfile, `{"kind":"role_name","value":"Fiche {{name}}","exact":true}`, loc, 1)
		if _, err := ParseEntityProfile([]byte(bad)); err == nil {
			t.Fatalf("malformed marker locator %s accepted", loc)
		}
	}
	noLoc := strings.Replace(postProfile, `{"locator":{"kind":"role_name","value":"Fiche {{name}}","exact":true},"note":"n"}`, `{"note":"n"}`, 1)
	if _, err := ParseEntityProfile([]byte(noLoc)); err == nil {
		t.Fatal("marker without locator accepted")
	}
}

func TestPostconditionArgumentsAreCheckedBeforeAnyOperation(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(strings.Replace(postProfile, "Fiche {{name}}", "Fiche {{autre}}", 1)))
	f := &fakeExec{}
	s := NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	c, _ := p.Capability("item.open", "1.0.0")
	if _, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"}); err == nil || len(f.reqs) != 0 {
		t.Fatalf("missing postcondition argument not refused before the walk-through: %v (%d ops)", err, len(f.reqs))
	}
}

func TestUnparsedPostconditionWithoutMarkerIsRefusedBeforeEffect(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	c, _ := p.Capability("item.open", "1.0.0")
	c.postQuery = nil
	c.Postcondition = "absent"
	f := &fakeExec{}
	s := NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	res, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if err != nil || res.OK || res.Code != "postcondition_unpublished" || len(f.reqs) != 0 {
		t.Fatalf("res=%+v err=%v ops=%d", res, err, len(f.reqs))
	}
}

// moving fails the first observations after the click, as a document that is
// still being replaced does.
type moving struct {
	fakeExec
	failures int
}

func (m *moving) ExecuteInteractionOp(ctx context.Context, r InteractionOpRequest) (*InteractionOpResponse, string, error) {
	if strings.HasSuffix(r.RequestRef, "postcondition-observe") && m.failures > 0 {
		m.failures--
		return nil, "", errors.New("execution context was destroyed")
	}
	return m.fakeExec.ExecuteInteractionOp(ctx, r)
}

func TestPostconditionWaitsForTheNewDocumentWithinTheBudget(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	m := &moving{failures: 2}
	s := NewCapabilitySession(m, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	c, _ := p.Capability("item.open", "1.0.0")
	res, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if err != nil || !res.OK || m.failures != 0 {
		t.Fatalf("postcondition not retried while the document settles: %+v %v", res, err)
	}
	m2 := &moving{failures: 1 << 20}
	s2 := NewCapabilitySession(m2, "session/t", "scope/t", "route-t", p, InteractionBudget{DeadlineMS: 300, MaxResults: 5, MaxTextBytes: 100})
	if res, err := s2.Run(context.Background(), c, map[string]string{"name": "Acme"}); err != nil || res.OK || res.Code != "postcondition_failed" {
		t.Fatalf("a document that never settles must fail within the budget: %+v %v", res, err)
	}
}

func TestTimedOutWaitOnSeveralElementsIsAmbiguous(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(testProfile))
	f := &fakeExec{results: map[string]InteractionOpResponse{
		"wait": {Status: "timeout"},
		"find": {Status: "failed", Error: &InteractionError{Code: "ambiguous"}},
	}}
	s := NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	c := Capability{ID: "x.read", Version: "1.0.0", Effect: "lecture", Steps: []StepSpec{{Op: "observe"},
		{Op: "wait", Query: json.RawMessage(`{"locator":{"kind":"role_name","value":"A","exact":true}}`), Condition: "present"}}}
	res, err := s.Run(context.Background(), c, nil)
	if err != nil || res.OK || res.Code != "ambiguous" || res.EffectDispatched {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	f.results["find"] = InteractionOpResponse{Status: "completed", Result: json.RawMessage(`{"elements":[]}`)}
	res, _ = s.Run(context.Background(), c, nil)
	if res.Code != "timeout" {
		t.Fatalf("an absent target stays a timeout: %+v", res)
	}
}

func TestPostconditionIsResolvedOnTheSessionProfileAtRunTime(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	c, _ := p.Capability("item.open", "1.0.0")
	p.Markers = map[string]json.RawMessage{"fiche": json.RawMessage(`{"locator":{"kind":"role_name","value":"Dossier {{name}}","exact":true}}`)}
	f := &fakeExec{}
	s := NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	if _, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"}); err != nil {
		t.Fatal(err)
	}
	if last := f.reqs[len(f.reqs)-1]; !strings.Contains(string(last.Query), "Dossier Acme") {
		t.Fatalf("stale postcondition evaluated: %s", last.Query)
	}
}

// slowMoving answers document_changed after a delay, to every postcondition wait.
type slowMoving struct {
	fakeExec
	delay time.Duration
	waits int
	obs   int
}

func (m *slowMoving) ExecuteInteractionOp(ctx context.Context, r InteractionOpRequest) (*InteractionOpResponse, string, error) {
	if strings.HasSuffix(r.RequestRef, "postcondition-observe") {
		m.obs++
	}
	if r.Op == "wait" && strings.HasSuffix(r.RequestRef, "/postcondition") {
		m.waits++
		time.Sleep(m.delay)
		return &InteractionOpResponse{SchemaVersion: "agentmaurice.interaction_dom_response/v1", RequestRef: r.RequestRef,
			Operation: r.Op, Context: r.Context, Status: "failed", Error: &InteractionError{Code: "document_changed"}}, "", nil
	}
	return m.fakeExec.ExecuteInteractionOp(ctx, r)
}

func TestPostconditionRetriesStayWithinOneBudget(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	m := &slowMoving{delay: 120 * time.Millisecond}
	s := NewCapabilitySession(m, "session/t", "scope/t", "route-t", p, InteractionBudget{DeadlineMS: 300, MaxResults: 5, MaxTextBytes: 100})
	c, _ := p.Capability("item.open", "1.0.0")
	start := time.Now()
	res, _ := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if took := time.Since(start); took > 600*time.Millisecond {
		t.Fatalf("postcondition took %s for a 300 ms budget (%d waits)", took, m.waits)
	}
	if res.OK {
		t.Fatal("a postcondition that never holds succeeded")
	}
}

// lateMarker answers the postcondition wait with the expected marker, but only
// after the budget has run out.
type lateMarker struct {
	fakeExec
	delay time.Duration
	obs   int
}

func (m *lateMarker) ExecuteInteractionOp(ctx context.Context, r InteractionOpRequest) (*InteractionOpResponse, string, error) {
	if strings.HasSuffix(r.RequestRef, "postcondition-observe") {
		m.obs++
	}
	if r.Op == "wait" && strings.HasSuffix(r.RequestRef, "/postcondition") {
		time.Sleep(m.delay)
	}
	return m.fakeExec.ExecuteInteractionOp(ctx, r)
}

// AGENT-2180 relecture différentielle : une réponse qui arrive après l'échéance
// ne prouve rien, et rien ne démarre après elle.
func TestPostconditionAnsweredAfterTheBudgetDoesNotCount(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	m := &lateMarker{delay: 400 * time.Millisecond}
	s := NewCapabilitySession(m, "session/t", "scope/t", "route-t", p, InteractionBudget{DeadlineMS: 300, MaxResults: 5, MaxTextBytes: 100})
	c, _ := p.Capability("item.open", "1.0.0")
	res, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if err != nil || res.OK || res.Code != "postcondition_failed" || !res.EffectDispatched {
		t.Fatalf("a marker found after the budget was accepted: %+v %v", res, err)
	}
	if last := res.Ops[len(res.Ops)-1]; last.Code != "postcondition_failed:timeout" {
		t.Fatalf("receipt = %+v", last)
	}
}

func TestNoObservationStartsAfterThePostconditionBudget(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	m := &slowMoving{delay: 250 * time.Millisecond}
	s := NewCapabilitySession(m, "session/t", "scope/t", "route-t", p, InteractionBudget{DeadlineMS: 300, MaxResults: 5, MaxTextBytes: 100})
	c, _ := p.Capability("item.open", "1.0.0")
	start := time.Now()
	res, _ := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if took := time.Since(start); took > 450*time.Millisecond || m.waits > 1 || m.obs > 1 || res.OK {
		t.Fatalf("a new observation started after the budget: took %s, %d waits, %d observations, ok=%t", took, m.waits, m.obs, res.OK)
	}
}

// An executor that ignores the context still cannot hold the postcondition
// past its budget.
func TestPostconditionReturnsAtTheBudgetEvenIfTheExecutorIgnoresIt(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	m := &lateMarker{delay: 2 * time.Second}
	s := NewCapabilitySession(m, "session/t", "scope/t", "route-t", p, InteractionBudget{DeadlineMS: 300, MaxResults: 5, MaxTextBytes: 100})
	c, _ := p.Capability("item.open", "1.0.0")
	start := time.Now()
	res, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if took := time.Since(start); took > 700*time.Millisecond || err != nil || res.OK || res.Code != "postcondition_failed" {
		t.Fatalf("took %s, res=%+v err=%v", took, res, err)
	}
}

// slowObserve ignores the context in the fresh-world observation.
type slowObserve struct {
	fakeExec
	delay time.Duration
}

func (m *slowObserve) ExecuteInteractionOp(ctx context.Context, r InteractionOpRequest) (*InteractionOpResponse, string, error) {
	if strings.HasSuffix(r.RequestRef, "postcondition-observe") {
		time.Sleep(m.delay)
	}
	return m.fakeExec.ExecuteInteractionOp(ctx, r)
}

func TestFirstPostconditionObservationIsBoundedByTheBudget(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	m := &slowObserve{delay: 2 * time.Second}
	s := NewCapabilitySession(m, "session/t", "scope/t", "route-t", p, InteractionBudget{DeadlineMS: 300, MaxResults: 5, MaxTextBytes: 100})
	c, _ := p.Capability("item.open", "1.0.0")
	start := time.Now()
	res, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if took := time.Since(start); took > 700*time.Millisecond || err != nil || res.OK || res.Code != "postcondition_failed" {
		t.Fatalf("took %s res=%+v err=%v", took, res, err)
	}
}

func TestCompletedFindWithSeveralElementsIsAmbiguous(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(testProfile))
	f := &fakeExec{results: map[string]InteractionOpResponse{
		"wait": {Status: "timeout"},
		"find": {Status: "completed", Result: json.RawMessage(`{"elements":[{"ref":"a"},{"ref":"b"}]}`)},
	}}
	s := NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	c := Capability{ID: "x.read", Version: "1.0.0", Effect: "lecture", Steps: []StepSpec{{Op: "observe"},
		{Op: "wait", Query: json.RawMessage(`{"locator":{"kind":"role_name","value":"A","exact":true}}`), Condition: "present"}}}
	res, err := s.Run(context.Background(), c, nil)
	if err != nil || res.Code != "ambiguous" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// A refused observation (status failed, no Go error) is not an observation.
type refusedObserve struct{ fakeExec }

func (m *refusedObserve) ExecuteInteractionOp(ctx context.Context, r InteractionOpRequest) (*InteractionOpResponse, string, error) {
	if strings.HasSuffix(r.RequestRef, "postcondition-observe") && m.fakeExec.forgot < 2 {
		return &InteractionOpResponse{SchemaVersion: "agentmaurice.interaction_dom_response/v1", RequestRef: r.RequestRef,
			Operation: r.Op, Context: r.Context, Status: "failed", Error: &InteractionError{Code: "document_changed"}}, "", nil
	}
	return m.fakeExec.ExecuteInteractionOp(ctx, r)
}

func TestPostconditionDoesNotSucceedOnARefusedObservation(t *testing.T) {
	p, _ := ParseEntityProfile([]byte(postProfile))
	m := &refusedObserve{}
	s := NewCapabilitySession(m, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	c, _ := p.Capability("item.open", "1.0.0")
	res, err := s.Run(context.Background(), c, map[string]string{"name": "Acme"})
	if err != nil || !res.OK {
		t.Fatalf("the postcondition must wait for a world that observes: %+v %v", res, err)
	}
	// The wait after a refused observation never counted: only an observed world answers.
	for _, r := range m.reqs {
		if strings.HasSuffix(r.RequestRef, "/postcondition") && r.Context.ScopeRef == "scope/t" {
			t.Fatal("the wait ran in the old world")
		}
	}
}
