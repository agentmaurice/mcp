package mcp

import (
	"testing"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
)

func TestInteractionToolDefinitionsExposeBoundedContract(t *testing.T) {
	observe := NewInteractionObserveTool(nil, zap.NewNop()).Definition()
	if observe.Name != "browser_interaction_observe" {
		t.Fatalf("observe tool name = %q", observe.Name)
	}
	if _, ok := observe.InputSchema.Properties["script"]; ok {
		t.Fatal("observe schema must not expose caller JavaScript")
	}

	replay := NewInteractionReplayTool(nil, zap.NewNop()).Definition()
	if replay.Name != "browser_interaction_replay" {
		t.Fatalf("replay tool name = %q", replay.Name)
	}
	for _, required := range []string{"request_ref", "context", "budget", "opportunity_id", "interaction_grant", "operation_id", "execution_ref", "step_ref"} {
		if !containsString(replay.InputSchema.Required, required) {
			t.Fatalf("replay schema missing required %q", required)
		}
	}
	if _, ok := replay.InputSchema.Properties["script"]; ok {
		t.Fatal("replay schema must not expose caller JavaScript")
	}
}

func TestInteractionObserveRequestFromArgsValidatesAllBindings(t *testing.T) {
	args := map[string]interface{}{
		"request_ref": "req-1",
		"context": map[string]interface{}{
			"session_ref":         "session-1",
			"scope_ref":           "tab-1",
			"observation_ref":     "obs-1",
			"route_ref":           "opportunity.open",
			"document_ref":        "doc-1",
			"document_generation": 1,
			"frame_ref":           "top",
			"frame_generation":    1,
		},
		"budget": map[string]interface{}{
			"deadline_ms":    1000,
			"wait_ms":        0,
			"max_results":    10,
			"max_text_bytes": 4096,
		},
	}
	req, err := interactionObserveRequestFromArgs(args)
	if err != nil {
		t.Fatalf("valid interaction request rejected: %v", err)
	}
	if req.Context.RouteRef != "opportunity.open" || req.Budget.MaxResults != 10 {
		t.Fatalf("unexpected decoded request: %#v", req)
	}

	delete(args["context"].(map[string]interface{}), "document_ref")
	if _, err := interactionObserveRequestFromArgs(args); err == nil {
		t.Fatal("missing document_ref was accepted")
	}
	args["context"].(map[string]interface{})["document_ref"] = "doc-1"
	args["budget"].(map[string]interface{})["deadline_ms"] = 1.5
	if _, err := interactionObserveRequestFromArgs(args); err == nil {
		t.Fatal("fractional deadline was accepted")
	}
}

func TestInteractionObserveRequestDoesNotAcceptArbitraryJavaScript(t *testing.T) {
	args := map[string]interface{}{"script": "document.body"}
	if _, err := interactionObserveRequestFromArgs(args); err == nil {
		t.Fatal("arbitrary JavaScript-only request was accepted")
	}
	if err := browser.ValidateInteractionObserveRequest(browser.InteractionObserveRequest{}); err == nil {
		t.Fatal("empty interaction contract was accepted")
	}
}

func TestInteractionTwentyOriginRejectsUntrustedConfiguration(t *testing.T) {
	t.Setenv("BROWSER_INTERACTION_TWENTY_ORIGIN", "http://127.0.0.1:19896")
	if _, err := interactionTwentyOriginFromEnv(); err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{"http://example.test", "https://twenty.test/object", "https://twenty.test?token=fixture"} {
		t.Setenv("BROWSER_INTERACTION_TWENTY_ORIGIN", origin)
		if _, err := interactionTwentyOriginFromEnv(); err == nil {
			t.Fatalf("unsafe Twenty origin accepted: %s", origin)
		}
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
