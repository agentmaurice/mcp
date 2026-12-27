package shared

import (
	"encoding/json"
	"testing"
)

func validReplayRequest() ProcedureRequest {
	return ProcedureRequest{
		Mode: "replay",
		Procedure: Procedure{
			Version: 1, Origin: "https://example.test",
			Steps: []ProcedureStep{
				{Action: "click", Target: "open", Role: "button"},
				{Action: "fill", Target: "query", Role: "textbox", Value: "term"},
				{Action: "assert_text", Expected: "result"},
			},
		},
		Params: map[string]string{"open": "open", "query": "query", "term": "value", "result": "done"},
	}
}

func TestProcedureRequestValidateReplay(t *testing.T) {
	if err := validReplayRequest().Validate(); err != nil {
		t.Fatalf("valid replay: %v", err)
	}
}

func TestProcedureRequestValidateRecord(t *testing.T) {
	r := ProcedureRequest{
		Mode: "record", Ref: "@e1",
		Procedure: Procedure{Steps: []ProcedureStep{
			{Action: "click", Target: "open"},
			{Action: "assert_text", Expected: "result"},
		}},
		Params: map[string]string{"open": "Open", "result": "Done"},
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("valid record: %v", err)
	}
	r.Ref = "e1"
	if err := r.Validate(); err == nil {
		t.Fatal("record without snapshot ref was accepted")
	}
}

func TestProcedureRequestValidateReplayRejectsContractViolations(t *testing.T) {
	tests := []struct {
		name string
		edit func(*ProcedureRequest)
	}{
		{"empty hostname", func(r *ProcedureRequest) { r.Procedure.Origin = "https://:443" }},
		{"empty fragment", func(r *ProcedureRequest) { r.Procedure.Origin += "#" }},
		{"origin path", func(r *ProcedureRequest) { r.Procedure.Origin += "/path" }},
		{"origin query", func(r *ProcedureRequest) { r.Procedure.Origin += "?x=1" }},
		{"ref", func(r *ProcedureRequest) { r.Ref = "@e1" }},
		{"first assertion", func(r *ProcedureRequest) { r.Procedure.Steps[0].Action = "assert_text" }},
		{"last action", func(r *ProcedureRequest) { r.Procedure.Steps[2].Action = "click" }},
		{"wrong role", func(r *ProcedureRequest) { r.Procedure.Steps[0].Role = "textbox" }},
		{"assertion role", func(r *ProcedureRequest) { r.Procedure.Steps[2].Role = "button" }},
		{"unused param", func(r *ProcedureRequest) { r.Params["extra"] = "x" }},
		{"missing param", func(r *ProcedureRequest) { delete(r.Params, "result") }},
		{"blank value", func(r *ProcedureRequest) { r.Params["result"] = "  " }},
		{"long value", func(r *ProcedureRequest) { r.Params["result"] = string(make([]byte, 513)) }},
		{"bad parameter name", func(r *ProcedureRequest) { r.Procedure.Steps[0].Target = "bad-name" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := validReplayRequest()
			test.edit(&r)
			if err := r.Validate(); err == nil {
				t.Fatal("invalid replay was accepted")
			}
		})
	}
}

func TestProcedureJSONTags(t *testing.T) {
	data, err := json.Marshal(ProcedureStep{Action: "click"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), `{"action":"click"}`; got != want {
		t.Fatalf("step json = %s, want %s", got, want)
	}
	data, err = json.Marshal(Procedure{Steps: []ProcedureStep{}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), `{"steps":[]}`; got != want {
		t.Fatalf("procedure json = %s, want %s", got, want)
	}
}

func TestProcedureRoleAllowed(t *testing.T) {
	for _, test := range []struct {
		action, role string
		want         bool
	}{{"click", "button", true},
		{"click", "link", true},
		{"click", "textbox", false},
		{"fill", "textbox", true},
		{"fill", "searchbox", true},
		{"fill", "combobox", true},
		{"fill", "button", false},
		{"assert_text", "button", false}} {
		if got := ProcedureRoleAllowed(test.action, test.role); got != test.want {
			t.Errorf("%s/%s = %v, want %v", test.action, test.role, got, test.want)
		}
	}
}

func TestProcedureRecordRejectsInvalidLaterSteps(t *testing.T) {
	for _, step := range []ProcedureStep{
		{Action: "evaluate", Value: "term"},
		{Action: "fill", Role: "textbox", Target: "query", Value: "term"},
		{Action: "fill", Target: "query", Value: "invalid-key"},
		{Action: "fill", Target: "query", Value: "missing"},
	} {
		r := validReplayRequest()
		r.Mode, r.Ref = "record", "@e3"
		r.Procedure.Version, r.Procedure.Origin = 0, ""
		r.Procedure.Steps[0].Role = ""
		r.Procedure.Steps[1] = step
		if r.Validate() == nil {
			t.Errorf("accepted %+v", step)
		}
	}
}
