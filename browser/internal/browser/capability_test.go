package browser

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
)

const testProfile = `{"ref":"profile:test:x","version":"1.0.0","origines":["http://127.0.0.1:1"],
"capacites":[
 {"id":"item.read","version":"1.0.0","effet":"lecture","arguments":["name"],"deroule":[
   {"op":"observe"},
   {"op":"find","as":"b","locator":{"kind":"role_name","value":"Ouvrir {{name}}","exact":true}},
   {"op":"interact","target":"b","action":{"kind":"click"}}]},
 {"id":"item.save","version":"1.0.0","effet":"ecriture","arguments":["name"],"deroule":[
   {"op":"observe"},
   {"op":"find","as":"b","locator":{"kind":"role_name","value":"Enregistrer","exact":true}},
   {"op":"interact","target":"b","action":{"kind":"click"}},
   {"op":"wait","query":{"locator":{"kind":"role_name","value":"Fait"}},"condition":"present"}]},
 {"id":"item.attach","version":"1.0.0","effet":"ecriture","statut":"bloque","depend_de":"AGENT-1949","arguments":[],"deroule":[]}
]}`

type fakeExec struct {
	reqs    []InteractionOpRequest
	results map[string]InteractionOpResponse // by op
	forgot  int
	// page is the whole text the secret scan reads; scanErr fails the scan.
	page    string
	scanErr error
	scans   int
	// onOp runs after each operation; order lists operations and scans.
	onOp  func(op string)
	order []string
}

func (f *fakeExec) ExecuteInteractionOp(_ context.Context, r InteractionOpRequest) (*InteractionOpResponse, string, error) {
	f.reqs = append(f.reqs, r)
	f.order = append(f.order, r.Op)
	if f.onOp != nil {
		defer f.onOp(r.Op)
	}
	resp, ok := f.results[r.Op]
	if !ok {
		resp = InteractionOpResponse{Status: "completed"}
	}
	resp.SchemaVersion, resp.RequestRef, resp.Operation, resp.Context = "agentmaurice.interaction_dom_response/v1", r.RequestRef, r.Op, r.Context
	if r.Op == "find" && resp.Result == nil {
		resp.Result = json.RawMessage(`{"elements":[{"ref":"e1"}]}`)
	}
	if r.Op == "interact" && resp.ActionDispatch == "" {
		resp.ActionDispatch = "sent"
	}
	return &resp, "", nil
}
func (f *fakeExec) ForgetInteractionState() { f.forgot++ }
func (f *fakeExec) PageHoldsSecret(context.Context) (bool, error) {
	f.scans++
	f.order = append(f.order, "scan")
	return ContainsSecret(f.page), f.scanErr
}

func session(t *testing.T, f *fakeExec) (*CapabilitySession, EntityProfile) {
	t.Helper()
	p, err := ParseEntityProfile([]byte(testProfile))
	if err != nil {
		t.Fatal(err)
	}
	return NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{}), p
}

func TestRunsAnyPublishedCapabilityThroughTheKernelOps(t *testing.T) {
	f := &fakeExec{}
	s, p := session(t, f)
	c, _ := p.Capability("item.read", "1.0.0")
	res, err := s.Run(context.Background(), c, map[string]string{"name": "l'avis"})
	if err != nil || !res.OK || !res.EffectDispatched {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	var ops []string
	for _, r := range f.reqs {
		ops = append(ops, r.Op)
	}
	if strings.Join(ops, ",") != "observe,find,interact" {
		t.Fatalf("ops = %v", ops)
	}
	if !strings.Contains(string(f.reqs[1].Query), `"Ouvrir l'avis"`) {
		t.Fatalf("argument not substituted: %s", f.reqs[1].Query)
	}
	if f.reqs[2].Context.ObservationRef != "observation/1" || f.reqs[2].AnchorRef != "anchor/profile-test-x" {
		t.Fatalf("binding = %+v", f.reqs[2])
	}
}

func TestRunStopsAtFirstRefusalWithoutDispatch(t *testing.T) {
	f := &fakeExec{results: map[string]InteractionOpResponse{"find": {Status: "failed", Error: &InteractionError{Code: "ambiguous"}}}}
	s, p := session(t, f)
	c, _ := p.Capability("item.read", "")
	res, _ := s.Run(context.Background(), c, map[string]string{"name": "x"})
	if res.OK || res.EffectDispatched || res.Code != "ambiguous" || len(f.reqs) != 2 {
		t.Fatalf("res=%+v reqs=%d", res, len(f.reqs))
	}
}

func TestBlockedCapabilityIsNeverOK(t *testing.T) {
	f := &fakeExec{}
	s, p := session(t, f)
	c, _ := p.Capability("item.attach", "")
	res, err := s.Run(context.Background(), c, nil)
	if err != nil || res.OK || res.Code != "capability_unavailable" || len(f.reqs) != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestMissingArgumentFailsBeforeSending(t *testing.T) {
	f := &fakeExec{}
	s, p := session(t, f)
	c, _ := p.Capability("item.read", "")
	if _, err := s.Run(context.Background(), c, nil); err == nil || !strings.Contains(err.Error(), "argument missing") {
		t.Fatalf("err = %v", err)
	}
	for _, r := range f.reqs {
		if r.Op == "interact" {
			t.Fatal("an interaction was sent with a missing argument")
		}
	}
}

func TestNewDocumentMakesObservedTargetsStale(t *testing.T) {
	f := &fakeExec{}
	s, _ := session(t, f)
	before := s.context()
	s.NewDocument("http://127.0.0.1:1/b")
	after := s.context()
	if after.DocumentRef == before.DocumentRef || after.DocumentGeneration <= before.DocumentGeneration || after.ObservationRef != "observation/0" {
		t.Fatalf("before=%+v after=%+v", before, after)
	}
}

func TestProfileRejectsUnknownOpAndBareOriginOnly(t *testing.T) {
	bad := strings.Replace(testProfile, `"op":"observe"`, `"op":"evaluate_js"`, 1)
	if _, err := ParseEntityProfile([]byte(bad)); err == nil {
		t.Fatal("an op outside interaction_dom/v1 must be refused")
	}
	bad = strings.Replace(testProfile, `http://127.0.0.1:1`, `http://127.0.0.1:1/path`, 1)
	if _, err := ParseEntityProfile([]byte(bad)); err == nil {
		t.Fatal("an origin with a path must be refused")
	}
}

// In a distributed build no hook can break the acknowledgement.
func TestNoHookFiresWithoutArming(t *testing.T) {
	faults.Reset()
	f := &fakeExec{}
	s, p := session(t, f)
	c, _ := p.Capability("item.save", "")
	res, err := s.Run(context.Background(), c, nil)
	if err != nil || !res.OK || f.forgot != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !errors.Is(ErrCrashed, ErrCrashed) {
		t.Fatal("sentinel")
	}
}

func TestArgumentEndingWithAQuoteKeepsTheJSONValid(t *testing.T) {
	f := &fakeExec{}
	s, p := session(t, f)
	c, _ := p.Capability("item.read", "")
	if _, err := s.Run(context.Background(), c, map[string]string{"name": `Acme"`}); err != nil {
		t.Fatal(err)
	}
	var q struct {
		Locator struct {
			Value string `json:"value"`
		} `json:"locator"`
	}
	if err := json.Unmarshal(f.reqs[1].Query, &q); err != nil || q.Locator.Value != `Ouvrir Acme"` {
		t.Fatalf("query = %s err=%v", f.reqs[1].Query, err)
	}
}

func TestMissingArgumentOfALaterStepFailsBeforeAnyEffect(t *testing.T) {
	f := &fakeExec{}
	s, p := session(t, f)
	p.Caps = append(p.Caps, Capability{ID: "late.arg", Version: "1.0.0", Effect: "ecriture", Arguments: []string{"reference"}, Steps: []StepSpec{
		{Op: "observe"},
		{Op: "find", As: "b", Locator: json.RawMessage(`{"kind":"role_name","value":"Enregistrer"}`)},
		{Op: "interact", Target: "b", Action: json.RawMessage(`{"kind":"click"}`)},
		{Op: "wait", Query: json.RawMessage(`{"locator":{"kind":"role_name","value":"Fait {{reference}}"}}`), Condition: "present"},
	}})
	c, _ := p.Capability("late.arg", "")
	if _, err := s.Run(context.Background(), c, nil); err == nil || len(f.reqs) != 0 {
		t.Fatalf("err=%v reqs=%d: nothing may be sent", err, len(f.reqs))
	}
}

func TestReceiptsCarryTheEffectKeyOfTheSession(t *testing.T) {
	f := &fakeExec{}
	s, p := session(t, f)
	s.Operation, s.Execution, s.Step = "op-1234", "exec-1234", "step-1234"
	c, _ := p.Capability("item.read", "")
	res, _ := s.Run(context.Background(), c, map[string]string{"name": "x"})
	for _, r := range res.Ops {
		if r.OperationID != "op-1234" || r.ExecutionRef != "exec-1234" || r.StepRef != "step-1234" {
			t.Fatalf("receipt without the key: %+v", r)
		}
	}
}

type notSentExec struct{ fakeExec }

func (n *notSentExec) ExecuteInteractionOp(ctx context.Context, r InteractionOpRequest) (*InteractionOpResponse, string, error) {
	if r.Op == "interact" {
		return nil, "", notSent(errors.New("interaction observe document_changed"))
	}
	return n.fakeExec.ExecuteInteractionOp(ctx, r)
}

func TestErrorBeforeSendingIsNotAnEffect(t *testing.T) {
	f := &notSentExec{}
	p, _ := ParseEntityProfile([]byte(testProfile))
	s := NewCapabilitySession(f, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	c, _ := p.Capability("item.read", "")
	res, err := s.Run(context.Background(), c, map[string]string{"name": "x"})
	if err == nil || res.EffectDispatched {
		t.Fatalf("err=%v res=%+v: a refusal before sending is no effect", err, res)
	}
}

func TestOriginWithTrailingSlashIsNormalised(t *testing.T) {
	p, err := ParseEntityProfile([]byte(strings.Replace(testProfile, "http://127.0.0.1:1", "http://127.0.0.1:1/", 1)))
	if err != nil || p.Origins[0] != "http://127.0.0.1:1" {
		t.Fatalf("origins = %v err=%v", p.Origins, err)
	}
}
