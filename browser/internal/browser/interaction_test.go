package browser

import (
	"strings"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser/interactiondom"
)

func validInteractionObserveRequest() InteractionObserveRequest {
	return InteractionObserveRequest{
		RequestRef: "req-1",
		Context: InteractionContext{
			SessionRef:         "session-1",
			ScopeRef:           "scope-1",
			ObservationRef:     "obs-1",
			RouteRef:           "route-1",
			DocumentRef:        "doc-1",
			DocumentGeneration: 1,
			FrameRef:           "frame-1",
			FrameGeneration:    1,
		},
		Budget: InteractionBudget{DeadlineMS: 1000, WaitMS: 100, MaxResults: 20, MaxTextBytes: 4096},
	}
}

func TestValidateInteractionObserveRequestRequiresBinding(t *testing.T) {
	base := validInteractionObserveRequest()
	tests := []struct {
		name string
		edit func(*InteractionObserveRequest)
	}{
		{name: "request ref", edit: func(req *InteractionObserveRequest) { req.RequestRef = "" }},
		{name: "session ref", edit: func(req *InteractionObserveRequest) { req.Context.SessionRef = "" }},
		{name: "document ref", edit: func(req *InteractionObserveRequest) { req.Context.DocumentRef = "" }},
		{name: "document generation", edit: func(req *InteractionObserveRequest) { req.Context.DocumentGeneration = 0 }},
		{name: "wait exceeds deadline", edit: func(req *InteractionObserveRequest) { req.Budget.WaitMS = 1001 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := base
			test.edit(&candidate)
			if err := validateInteractionObserveRequest(candidate); err == nil {
				t.Fatal("invalid binding was accepted")
			}
		})
	}
}

func TestInteractionWorldRejectsChangedDocumentAndFrame(t *testing.T) {
	world := &interactionWorld{
		sessionRef:         "session-1",
		scopeRef:           "scope-1",
		routeRef:           "route-1",
		frameRef:           "frame-1",
		documentRef:        "doc-1",
		documentGeneration: 1,
		frameGeneration:    1,
	}
	ctx := validInteractionObserveRequest().Context
	if err := world.matches(ctx); err != nil {
		t.Fatal(err)
	}
	ctx.DocumentGeneration++
	if err := world.matches(ctx); err == nil || !strings.Contains(err.Error(), "document_changed") {
		t.Fatalf("document drift error = %v", err)
	}
	ctx = validInteractionObserveRequest().Context
	ctx.RouteRef = "route-2"
	if err := world.matches(ctx); err == nil {
		t.Fatal("route drift was accepted")
	}
	ctx = validInteractionObserveRequest().Context
	ctx.FrameGeneration++
	if err := world.matches(ctx); err == nil || !strings.Contains(err.Error(), "frame_changed") {
		t.Fatalf("frame drift error = %v", err)
	}
}

func TestBuildInteractionObserveScriptUsesEmbeddedAssetAndRequestData(t *testing.T) {
	asset, _, err := interactiondom.Load()
	if err != nil {
		t.Fatal(err)
	}
	script := buildInteractionObserveScript(string(asset), `{"request_ref":"req-1","op":"observe"}`)
	if !strings.Contains(script, "AgentMauriceInteractionDom") || !strings.Contains(script, "createDomInteraction(document,{context:request.context})") {
		t.Fatal("script does not initialize the embedded interaction kernel")
	}
	if strings.Contains(script, "__agentMauriceInteractionDomKernel") {
		t.Fatal("read-only observations must not retain the previous SPA document's kernel")
	}
	if !strings.Contains(script, `"op":"observe"`) {
		t.Fatal("script does not carry an observe operation")
	}
}

func TestBuildInteractionPostconditionScriptUsesEmbeddedAssetAndBoundObservation(t *testing.T) {
	asset, _, err := interactiondom.Load()
	if err != nil {
		t.Fatal(err)
	}
	script := buildInteractionPostconditionScript(string(asset), `{"request_ref":"req-1","op":"observe","context":{}}`, `"/object/opportunity/id"`)
	for _, fragment := range []string{
		"AgentMauriceInteractionDom",
		"createDomInteraction(document,{context:request.context})",
		"Promise.resolve",
		"observation",
		"querySelectorAll('h3')",
		"top-bar-title",
		"record-fields-widget",
		"identity",
	} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("postcondition script missing %q", fragment)
		}
	}
}

func TestInteractionWorldNameIsStableAndScoped(t *testing.T) {
	first := interactionWorldName("session-1", "scope-1", "frame-1")
	if first != interactionWorldName("session-1", "scope-1", "frame-1") {
		t.Fatal("world name is not stable")
	}
	if first == interactionWorldName("session-2", "scope-1", "frame-1") {
		t.Fatal("world names are not session scoped")
	}
}
