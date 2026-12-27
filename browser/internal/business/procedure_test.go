package business

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

const exampleOrigin = "https://crm.example:9443"

type procedureFixture struct {
	url             string
	snap            shared.SnapshotResult
	clicks, fills   int
	postURL         string
	uncertain, pass bool
}

func (p *procedureFixture) GetPageInfo(context.Context) (*shared.PageInfo, error) {
	return &shared.PageInfo{URL: p.url}, nil
}
func (p *procedureFixture) ProcedureSnapshot(context.Context) (*shared.SnapshotResult, error) {
	return &p.snap, nil
}
func (p *procedureFixture) Click(_ context.Context, req shared.ClickRequest) (*shared.ClickResult, error) {
	p.clicks++
	if req.Target == nil || req.Ref != "@e22" || p.uncertain {
		return nil, errors.New("sensitive driver failure")
	}
	p.url = p.postURL
	return &shared.ClickResult{Success: true}, nil
}
func (p *procedureFixture) Fill(context.Context, shared.FillRequest) (*shared.FillResult, error) {
	p.fills++
	return &shared.FillResult{Success: true}, nil
}
func (p *procedureFixture) Assert(context.Context, shared.AssertRequest) (*shared.AssertResult, error) {
	return &shared.AssertResult{Pass: p.pass}, nil
}

func newProcedureFixture() (*procedureFixture, shared.ProcedureRequest) {
	list := exampleOrigin + "/?auth=sensitive"
	el := shared.SnapshotElement{Ref: "@e22", Role: "link", Name: "Acme sensitive", Target: &shared.SnapshotTarget{}}
	p := &procedureFixture{url: list, postURL: exampleOrigin + "/?panel=%2Fdetail%2F123", pass: true, snap: shared.SnapshotResult{URL: list, Elements: []shared.SnapshotElement{el}}}
	req := shared.ProcedureRequest{Mode: "record", Ref: "@e1", Params: map[string]string{"label": "Acme", "path": "/detail/123", "marker": "sensitive"}, Procedure: shared.Procedure{Steps: []shared.ProcedureStep{
		{Action: "click", Target: "label"}, {Action: "assert_url", Expected: "path"}, {Action: "assert_text", Expected: "marker"},
	}}}
	return p, req
}

func TestProcedureFreshTargetAndPortableResult(t *testing.T) {
	p, req := newProcedureFixture()
	seed := p.snap.Elements[0]
	seed.Ref = req.Ref
	out, err := runProcedure(context.Background(), p, req, seed, p.url)
	if err != nil || out.Completed != 3 || out.Procedure == nil || p.clicks != 1 {
		t.Fatalf("%v %v", out, err)
	}
	raw, _ := json.Marshal(out)
	for _, v := range []string{"sensitive", "@e", "Acme", "/detail", "auth="} {
		if strings.Contains(string(raw), v) {
			t.Fatal("data leaked")
		}
	}
	req.Mode = "replay"
	req.Ref = ""
	req.Procedure = *out.Procedure
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	p.url = p.snap.URL
	p.snap.Elements[0].Name = "Globex"
	req.Params["label"] = "Globex"
	out, err = runProcedure(context.Background(), p, req, shared.SnapshotElement{}, "")
	if err != nil || out.Procedure != nil || p.clicks != 2 {
		t.Fatal(err)
	}
}

func TestProcedureFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		clicks int
		code   string
	}{
		{"different origin", 0, "origin_unverified"}, {"truncated", 0, "incomplete_snapshot"}, {"duplicate", 0, "ambiguous_target"},
		{"missing", 0, "target_missing"}, {"stale", 0, "stale_ref"}, {"uncertain", 1, "click_unconfirmed"},
		{"redirect", 1, "origin_unverified"}, {"postcondition", 1, "assertion_failed"}, {"password", 0, "protected_target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, req := newProcedureFixture()
			el := &p.snap.Elements[0]
			seed := *el
			switch tc.name {
			case "different origin":
				p.url = "https://crm.example.attacker.invalid"
			case "truncated":
				p.snap.Truncated = true
			case "duplicate":
				p.snap.Elements = append(p.snap.Elements, *el)
			case "missing":
				el.Name = "Globex"
			case "stale":
				el.Name = "Acme other"
			case "uncertain":
				p.uncertain = true
			case "redirect":
				p.postURL = "https://crm.example:9443@other.invalid/"
			case "postcondition":
				p.pass = false
			case "password":
				el.Role = "textbox"
				el.Type = "password"
				seed = *el
				req.Procedure.Steps[0] = shared.ProcedureStep{Action: "fill", Target: "label", Value: "marker"}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			out, err := runProcedure(ctx, p, req, seed, p.snap.URL)
			if out != nil || err == nil || !strings.Contains(err.Error(), tc.code) || strings.Contains(err.Error(), "sensitive") || p.clicks != tc.clicks || p.fills != 0 {
				t.Fatalf("out=%v err=%v clicks=%d fills=%d", out, err, p.clicks, p.fills)
			}
		})
	}
}

func (p *procedureFixture) ConfirmProcedureTarget(context.Context, *shared.SnapshotTarget, string) bool {
	return false
}
