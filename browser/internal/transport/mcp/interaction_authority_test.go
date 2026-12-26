package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestInteractionAuthorityClaimUsesBearerAndFixedPayload(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(interactionAuthorityClaim{
			Decision: "pending", Generation: 3, ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
			SessionRef: "session-1", ContextRef: "tab-1", OpportunityID: "bca5283f-bcd3-478a-8a29-82e114d3dfe2",
			OperationID: "op-1", ExecutionRef: "exec-1", StepRef: "step-1",
		})
	}))
	defer server.Close()
	client, err := newInteractionAuthorityForTest(server.URL, "test-authority-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := client.Claim(context.Background(), "signed-grant", interactionClaimBinding{SessionRef: "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer test-authority-key" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	expected, _ := gotBody["expected"].(map[string]any)
	if gotBody["grant"] != "signed-grant" || gotBody["phase"] != "claim" || expected["session_ref"] != "session-1" {
		t.Fatalf("authority body = %#v", gotBody)
	}
	if claim.Decision != "pending" || claim.Generation != 3 {
		t.Fatalf("claim = %#v", claim)
	}
}

func TestInteractionReplayRejectsLegacyDispatchBeforeBrowser(t *testing.T) {
	authority := &stubInteractionAuthority{claim: interactionAuthorityClaim{
		Decision: "dispatch", Generation: 1, ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		SessionRef: "session-1", ContextRef: "tab-1", OpportunityID: "bca5283f-bcd3-478a-8a29-82e114d3dfe2",
		OperationID: "op-1", ExecutionRef: "exec-1", StepRef: "step-1", ProofChallenge: "challenge-1",
	}}
	tool := newInteractionReplayToolWithAuthority(nil, authority, zap.NewNop())
	result, err := tool.Handler()(shared.WithSessionKey(context.Background(), "session-1"), mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "browser_interaction_replay", Arguments: replayToolArgs("signed-grant"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || !result.IsError || !strings.Contains(result.Content[0].(mcp.TextContent).Text, "before begin") {
		t.Fatalf("legacy dispatch result = %#v", result)
	}
	if authority.beginCalled {
		t.Fatal("legacy dispatch unexpectedly reached begin")
	}
}

func TestInteractionAuthorityBeginUsesGenerationOnly(t *testing.T) {
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(interactionAuthorityClaim{
			Decision: "dispatch", Generation: 3, ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
			SessionRef: "session-1", ContextRef: "tab-1", OpportunityID: "bca5283f-bcd3-478a-8a29-82e114d3dfe2",
			OperationID: "op-1", ExecutionRef: "exec-1", StepRef: "step-1", ProofChallenge: "challenge-1",
		})
	}))
	defer server.Close()
	client, err := newInteractionAuthorityForTest(server.URL, "test-authority-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := client.Begin(context.Background(), "signed-grant", 3)
	if err != nil {
		t.Fatal(err)
	}
	if gotBody["grant"] != "signed-grant" || gotBody["phase"] != "begin" || gotBody["generation"] != float64(3) {
		t.Fatalf("authority begin body = %#v", gotBody)
	}
	if _, ok := gotBody["expected"]; ok {
		t.Fatalf("begin unexpectedly carried expected binding: %#v", gotBody)
	}
	if claim.Decision != "dispatch" || claim.Generation != 3 {
		t.Fatalf("claim = %#v", claim)
	}
}

func TestInteractionAuthorityAcceptsReservedClaim(t *testing.T) {
	err := validateInteractionAuthorityClaim(interactionAuthorityClaim{
		Decision: "reserved", Generation: 1, ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		SessionRef: "session-1", ContextRef: "tab-1", OpportunityID: "bca5283f-bcd3-478a-8a29-82e114d3dfe2",
		OperationID: "op-1", ExecutionRef: "exec-1", StepRef: "step-1",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestInteractionAuthorityRequiresProofChallengeOnlyForEffectDecisions(t *testing.T) {
	base := interactionAuthorityClaim{
		Generation: 1, ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		SessionRef: "session-1", ContextRef: "tab-1", OpportunityID: "bca5283f-bcd3-478a-8a29-82e114d3dfe2",
		OperationID: "op-1", ExecutionRef: "exec-1", StepRef: "step-1",
	}
	missing := base
	missing.Decision = "dispatch"
	if err := validateInteractionAuthorityClaim(missing); err == nil || !strings.Contains(err.Error(), "proof challenge") {
		t.Fatalf("missing dispatch challenge error = %v", err)
	}
	reserved := base
	reserved.Decision = "reserved"
	reserved.ProofChallenge = "unexpected"
	if err := validateInteractionAuthorityClaim(reserved); err == nil || !strings.Contains(err.Error(), "unexpected proof challenge") {
		t.Fatalf("reserved challenge error = %v", err)
	}
}

func TestInteractionAuthorityRejectsRedirect(t *testing.T) {
	redirect := httptest.NewServer(http.RedirectHandler("http://127.0.0.1:1", http.StatusTemporaryRedirect))
	defer redirect.Close()
	client, err := newInteractionAuthorityForTest(redirect.URL, "test-authority-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Claim(context.Background(), "signed-grant", interactionClaimBinding{SessionRef: "session-1"}); err == nil || !strings.Contains(err.Error(), "status 307") {
		t.Fatalf("redirect error = %v", err)
	}
}

func TestInteractionAuthorityReconcileUsesReconcilePhase(t *testing.T) {
	var gotPhase string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Phase       string                          `json:"phase"`
			Observation interactionAuthorityObservation `json:"observation"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		gotPhase = payload.Phase
		w.Header().Set("Content-Type", "application/json")
		if payload.Observation.ProofChallenge != "challenge-1" {
			t.Fatalf("proof challenge = %q", payload.Observation.ProofChallenge)
		}
		_, _ = w.Write([]byte(`{"receipt":{"status":"reconciled"}}`))
	}))
	defer server.Close()
	client, err := newInteractionAuthorityForTest(server.URL, "test-authority-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Reconcile(context.Background(), "signed-grant", 4, interactionAuthorityObservation{ObservationRef: "obs-1", Path: "/object/opportunity/id", VisibleHeading: "Acme", ProofChallenge: "challenge-1"}); err != nil {
		t.Fatal(err)
	}
	if gotPhase != "reconcile" {
		t.Fatalf("phase = %q, want reconcile", gotPhase)
	}
}

func TestInteractionAuthorityFinalizeRequiresProofChallenge(t *testing.T) {
	client := &interactionAuthorityClient{}
	if _, err := client.Reconcile(context.Background(), "signed-grant", 1, interactionAuthorityObservation{}); err == nil || !strings.Contains(err.Error(), "proof challenge") {
		t.Fatalf("missing observation challenge error = %v", err)
	}
}

func TestInteractionAuthorityRejectsExpiredClaim(t *testing.T) {
	err := validateInteractionAuthorityClaim(interactionAuthorityClaim{
		Decision: "dispatch", Generation: 1, ExpiresAt: "2000-01-01T00:00:00Z",
		SessionRef: "session-1", ContextRef: "tab-1", OpportunityID: "bca5283f-bcd3-478a-8a29-82e114d3dfe2",
		OperationID: "op-1", ExecutionRef: "exec-1", StepRef: "step-1", ProofChallenge: "challenge-1",
	})
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired claim error = %v", err)
	}
}

func TestInteractionReplayRequiresGrantBeforeAuthorityOrBrowser(t *testing.T) {
	tool := newInteractionReplayToolWithAuthority(nil, nil, zap.NewNop())
	result, err := tool.Handler()(context.Background(), mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "browser_interaction_replay", Arguments: replayToolArgs(""),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || len(result.Content) == 0 || !strings.Contains(result.Content[0].(mcp.TextContent).Text, "interaction_grant") {
		t.Fatalf("missing-grant result = %#v", result)
	}
}

func TestInteractionReplayPendingDoesNotReachBrowser(t *testing.T) {
	authority := &stubInteractionAuthority{claim: interactionAuthorityClaim{
		Decision: "pending", Generation: 1, ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		SessionRef: "session-1", ContextRef: "tab-1", OpportunityID: "bca5283f-bcd3-478a-8a29-82e114d3dfe2",
		OperationID: "op-1", ExecutionRef: "exec-1", StepRef: "step-1",
	}}
	tool := newInteractionReplayToolWithAuthority(nil, authority, zap.NewNop())
	result, err := tool.Handler()(shared.WithSessionKey(context.Background(), "session-1"), mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "browser_interaction_replay", Arguments: replayToolArgs("signed-grant"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if authority.confirmed {
		t.Fatal("pending authority decision was confirmed")
	}
	if result == nil || result.IsError || len(result.Content) == 0 {
		t.Fatalf("invalid pending result: %+v", result)
	}
}

func TestInteractionGrantBindingRequiresExactScopeAndOperationRefs(t *testing.T) {
	claim := interactionAuthorityClaim{SessionRef: "session-1", ContextRef: "tab-1", OpportunityID: "bca5283f-bcd3-478a-8a29-82e114d3dfe2", OperationID: "op-1", ExecutionRef: "exec-1", StepRef: "step-1"}
	req := browser.InteractionObserveRequest{Context: browser.InteractionContext{SessionRef: "session-1", ScopeRef: "tab-1"}}
	ctx := shared.WithSessionKey(context.Background(), "session-1")
	if err := validateInteractionGrantBinding(ctx, claim.OpportunityID, req, "op-1", "exec-1", "step-1", claim); err != nil {
		t.Fatal(err)
	}
	if err := validateInteractionGrantBinding(ctx, claim.OpportunityID, req, "op-2", "exec-1", "step-1", claim); err == nil {
		t.Fatal("operation id divergence was accepted")
	}
	claim.ContextRef = "other-tab"
	if err := validateInteractionGrantBinding(ctx, claim.OpportunityID, req, "op-1", "exec-1", "step-1", claim); err == nil {
		t.Fatal("scope divergence was accepted")
	}
}

type stubInteractionAuthority struct {
	claim       interactionAuthorityClaim
	begin       interactionAuthorityClaim
	beginCalled bool
	confirmed   bool
	phase       string
}

func (s *stubInteractionAuthority) Claim(context.Context, string, interactionClaimBinding) (interactionAuthorityClaim, error) {
	return s.claim, nil
}

func (s *stubInteractionAuthority) Begin(context.Context, string, int64) (interactionAuthorityClaim, error) {
	s.beginCalled = true
	if s.begin.Decision == "" {
		return s.claim, nil
	}
	return s.begin, nil
}

func (s *stubInteractionAuthority) Confirm(context.Context, string, int64, interactionAuthorityObservation) (json.RawMessage, error) {
	s.confirmed = true
	s.phase = "confirm"
	return json.RawMessage(`{"receipt":"ok"}`), nil
}

func (s *stubInteractionAuthority) Reconcile(context.Context, string, int64, interactionAuthorityObservation) (json.RawMessage, error) {
	s.confirmed = true
	s.phase = "reconcile"
	return json.RawMessage(`{"receipt":"ok"}`), nil
}

func replayToolArgs(grant string) map[string]any {
	return map[string]any{
		"interaction_grant": grant,
		"opportunity_id":    "bca5283f-bcd3-478a-8a29-82e114d3dfe2",
		"operation_id":      "op-1",
		"execution_ref":     "exec-1",
		"step_ref":          "step-1",
		"request_ref":       "scenario/twenty/opportunity-open/1",
		"context": map[string]any{
			"session_ref": "session-1", "scope_ref": "tab-1", "observation_ref": "obs-1",
			"route_ref": "opportunity.open", "document_ref": "doc-1", "document_generation": 1,
			"frame_ref": "top", "frame_generation": 1,
		},
		"budget": map[string]any{"deadline_ms": 1000, "wait_ms": 0, "max_results": 10, "max_text_bytes": 4096},
	}
}
