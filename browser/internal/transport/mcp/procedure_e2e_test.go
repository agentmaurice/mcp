//go:build e2e

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestProcedureLive(t *testing.T) {
	s, origin := actionFixture(t, `<!doctype html><title>demo</title><input type="text" aria-label="Query"><button onclick="document.querySelector('p').textContent='Result '+document.querySelector('input').value">Apply</button><p></p>`)
	raw := callTool(t, s, "browser_snapshot", map[string]any{"format": "json"})
	var snap shared.SnapshotResult
	if json.Unmarshal([]byte(raw), &snap) != nil {
		t.Fatal(raw)
	}
	var ref string
	for _, el := range snap.Elements {
		if el.Name == "Query" {
			ref = el.Ref
		}
	}
	if ref == "" {
		t.Fatal("missing input")
	}
	args := map[string]any{
		"mode": "record", "ref": ref, "params": map[string]string{"field": "Query", "term": "Acme", "apply": "Apply", "message": "Result Acme"},
		"procedure": map[string]any{"steps": []map[string]string{
			{"action": "fill", "target": "field", "value": "term"},
			{"action": "click", "target": "apply"},
			{"action": "assert_text", "expected": "message"},
		}},
	}
	raw = callTool(t, s, "browser_procedure", args)
	var out shared.ProcedureResult
	if json.Unmarshal([]byte(raw), &out) != nil || out.Procedure == nil || out.Completed != 3 || out.Procedure.Origin != origin || strings.Contains(raw, "Acme") || strings.Contains(raw, "@e") {
		t.Fatal(raw)
	}
	delete(args, "ref")
	args["mode"] = "replay"
	args["procedure"] = out.Procedure
	args["params"] = map[string]string{"field": "Query", "term": "Globex", "apply": "Apply", "message": "Result Globex"}
	callTool(t, s, "browser_procedure", args)
	actual := callTool(t, s, "browser_evaluate", map[string]any{"script": "document.querySelector('p').textContent"})
	if !strings.Contains(actual, "Result Globex") {
		t.Fatal(actual)
	}
	out.Procedure.Origin = "https://other.invalid"
	denied, err := s.CallToolForTest(context.Background(), "browser_procedure", args)
	if err != nil || !denied.IsError {
		t.Fatal("unexpected replay outside origin")
	}
}

// A partial list cannot establish uniqueness. Even a full label must
// be rejected when another target exists beyond the observation limit.
func TestProcedureLiveTruncated(t *testing.T) {
	s, origin := actionFixture(t, `<!doctype html><title>untouched</title>
 <button onclick="document.title='wrong'">Duplicate</button>
 <button onclick="document.querySelector('p').textContent='Confirmed'">Unique</button>
 <p></p>`+strings.Repeat("<button>Other</button>", 105)+"<button>Duplicate</button><button>Unique secondary</button>")
	snap := callToolJSON(t, s, "browser_snapshot", map[string]any{"max_elements": 100, "format": "json"})
	if snap["truncated"] != true {
		t.Fatal("expected capped list")
	}
	args := map[string]any{
		"session_key": "e2e-test", "mode": "replay", "params": map[string]string{"label": "Duplicate", "marker": "Confirmed"},
		"procedure": map[string]any{"origin": origin, "version": 1, "steps": []map[string]string{
			{"action": "click", "role": "button", "target": "label"},
			{"action": "assert_text", "expected": "marker"},
		}},
	}
	result, err := s.CallToolForTest(context.Background(), "browser_procedure", args)
	if err != nil || !result.IsError || !strings.Contains(callTool(t, s, "browser_get_page_info", nil), "untouched") {
		t.Fatal("duplicate outside the cap should prevent dispatch")
	}
	args["params"] = map[string]string{"label": "Unique", "marker": "Confirmed"}
	callTool(t, s, "browser_procedure", args)
}
