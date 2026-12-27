package mcp

import (
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestProcedureRequestFromArgsStrictAndSessionGuard(t *testing.T) {
	base := map[string]interface{}{
		"mode": "replay",
		"procedure": map[string]interface{}{
			"version": float64(1),
			"origin":  "https://example.test",
			"steps": []interface{}{
				map[string]interface{}{"action": "click", "target": "target", "role": "button"},
				map[string]interface{}{"action": "assert_url", "expected": "path"},
			},
		},
		"params":      map[string]interface{}{"target": "Submit", "path": "/done"},
		"session_key": "procedure-test",
	}
	if req, key, err := procedureRequestFromArgs(base); err != nil {
		t.Fatalf("valid request refused: %v", err)
	} else if key != "procedure-test" || req.Mode != "replay" || req.Validate() != nil {
		t.Fatalf("unexpected decoded request: key=%q mode=%q", key, req.Mode)
	}

	unknown := cloneMap(base)
	unknown["unexpected"] = true
	if _, _, err := procedureRequestFromArgs(unknown); err == nil {
		t.Fatal("unknown top-level field was accepted")
	}

	profile := cloneMap(base)
	profile["session_key"] = shared.ProfileKeyPrefix + "alice"
	if _, _, err := procedureRequestFromArgs(profile); err == nil {
		t.Fatal("profile session key was accepted")
	}

	missingParams := cloneMap(base)
	delete(missingParams, "params")
	if _, _, err := procedureRequestFromArgs(missingParams); err == nil {
		t.Fatal("missing params were accepted")
	}

	trimmed := cloneMap(base)
	trimmed["session_key"] = "  procedure-test  "
	if _, key, err := procedureRequestFromArgs(trimmed); err != nil || key != "procedure-test" {
		t.Fatalf("session key was not normalized: key=%q err=%v", key, err)
	}
}

func TestProcedureDefinitionRequiresExplicitSession(t *testing.T) {
	definition := (&ProcedureTool{}).Definition()
	found := false
	for _, required := range definition.InputSchema.Required {
		if required == "session_key" {
			found = true
		}
	}
	if !found {
		t.Fatal("session_key is not required by the schema")
	}
	procedure, ok := definition.InputSchema.Properties["procedure"].(map[string]interface{})
	if !ok {
		t.Fatal("procedure schema is missing")
	}
	required, ok := procedure["required"].([]string)
	if !ok {
		t.Fatal("procedure required schema has an unexpected type")
	}
	if len(required) != 1 || required[0] != "steps" {
		t.Fatalf("record procedure incorrectly requires replay metadata: %v", required)
	}
}

func cloneMap(in map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
