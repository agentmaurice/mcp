package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// InteractionObserveTool exposes the read-only common interaction-dom kernel.
// The tool accepts only the explicit contract context and budget; arbitrary
// JavaScript is intentionally not part of this entry point.
type InteractionObserveTool struct {
	browserManager *business.BrowserManager
	logger         *zap.Logger
}

func NewInteractionObserveTool(browserManager *business.BrowserManager, logger *zap.Logger) *InteractionObserveTool {
	return &InteractionObserveTool{browserManager: browserManager, logger: logger.Named("tool-interaction-observe")}
}

func (t *InteractionObserveTool) Definition() mcp.Tool {
	return mcp.Tool{
		Name:        "browser_interaction_observe",
		Description: "Observe the current page through interaction-dom 0.1.4 using an explicit session, route, document and frame binding. Read-only; no caller JavaScript.",
		InputSchema: interactionInputSchema(nil),
	}
}

func (t *InteractionObserveTool) Handler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := getArgsMap(request.Params.Arguments)
		if err != nil {
			return createErrorResult(err), nil
		}
		observeReq, err := interactionObserveRequestFromArgs(args)
		if err != nil {
			return createErrorResult(err), nil
		}

		result, err := t.browserManager.ObserveInteraction(ctx, observeReq)
		if err != nil {
			t.logger.Error("interaction observe failed", zap.Error(err))
			return createErrorResult(err), nil
		}
		return createTextResult(result)
	}
}

// InteractionReplayTool exposes the bounded opportunity-open-shaped path:
// exactly one navigation derived from the bound Twenty list origin, then one observe.
// Successful request_ref values are idempotent for the lifetime of the
// manager, allowing a retry after a lost MCP acknowledgement without another
// navigation.
type InteractionReplayTool struct {
	browserManager  *business.BrowserManager
	authority       interactionAuthority
	twentyOrigin    *url.URL
	twentyOriginErr error
	logger          *zap.Logger
}

var interactionOpportunityIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

func NewInteractionReplayTool(browserManager *business.BrowserManager, logger *zap.Logger) *InteractionReplayTool {
	origin, originErr := interactionTwentyOriginFromEnv()
	return &InteractionReplayTool{browserManager: browserManager, authority: newInteractionAuthorityFromEnv(), twentyOrigin: origin, twentyOriginErr: originErr, logger: logger.Named("tool-interaction-replay")}
}

func newInteractionReplayToolWithAuthority(browserManager *business.BrowserManager, authority interactionAuthority, logger *zap.Logger) *InteractionReplayTool {
	return &InteractionReplayTool{browserManager: browserManager, authority: authority,
		twentyOrigin: &url.URL{Scheme: "https", Host: "twenty.test"}, logger: logger.Named("tool-interaction-replay")}
}

func (t *InteractionReplayTool) Definition() mcp.Tool {
	schema := interactionInputSchema(map[string]interface{}{
		"interaction_grant": map[string]interface{}{
			"type":        "string",
			"description": "Signed, human-proven server grant. It is consumed by the configured interaction authority; session_key alone is not authorization.",
		},
		"opportunity_id": map[string]interface{}{
			"type":        "string",
			"description": "Twenty opportunity UUID. The detail URL is derived from the already bound list origin.",
		},
		"operation_id":  map[string]interface{}{"type": "string"},
		"execution_ref": map[string]interface{}{"type": "string"},
		"step_ref":      map[string]interface{}{"type": "string"},
	})
	schema.Required = append(schema.Required, "opportunity_id", "interaction_grant", "operation_id", "execution_ref", "step_ref")
	return mcp.Tool{
		Name:        "browser_interaction_replay",
		Description: "Open one Twenty opportunity by UUID from the currently bound opportunity-list origin, require the derived final URL, then observe through interaction-dom 0.1.4. Retries with the same request_ref are replay-safe; no caller JavaScript or arbitrary URL.",
		InputSchema: schema,
	}
}

func (t *InteractionReplayTool) Handler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := getArgsMap(request.Params.Arguments)
		if err != nil {
			return createErrorResult(err), nil
		}
		opportunityID, err := getStringArg(args, "opportunity_id", true)
		if err != nil {
			return createErrorResult(err), nil
		}
		if !interactionOpportunityIDPattern.MatchString(strings.TrimSpace(opportunityID)) {
			return createErrorResult(fmt.Errorf("opportunity_id must be a UUID")), nil
		}
		grant, err := getStringArg(args, "interaction_grant", true)
		if err != nil {
			return createErrorResult(err), nil
		}
		operationID, err := getStringArg(args, "operation_id", true)
		if err != nil {
			return createErrorResult(err), nil
		}
		executionRef, err := getStringArg(args, "execution_ref", true)
		if err != nil {
			return createErrorResult(err), nil
		}
		stepRef, err := getStringArg(args, "step_ref", true)
		if err != nil {
			return createErrorResult(err), nil
		}
		observeReq, err := interactionObserveRequestFromArgs(args)
		if err != nil {
			return createErrorResult(err), nil
		}

		if t.authority == nil {
			return createErrorResult(fmt.Errorf("interaction authority is not configured")), nil
		}
		if t.twentyOriginErr != nil || t.twentyOrigin == nil {
			return createErrorResult(fmt.Errorf("Twenty interaction origin is not configured")), nil
		}
		sessionRef := shared.SessionKeyFromContext(ctx)
		if sessionRef == "" || sessionRef != observeReq.Context.SessionRef {
			return createErrorResult(fmt.Errorf("MCP session does not match the interaction context")), nil
		}
		opportunityID = strings.ToLower(strings.TrimSpace(opportunityID))
		expectedBinding := interactionClaimBinding{SessionRef: sessionRef, ContextRef: observeReq.Context.ScopeRef,
			OpportunityID: opportunityID, OperationID: operationID, ExecutionRef: executionRef, StepRef: stepRef}
		claim, err := t.authority.Claim(ctx, grant, expectedBinding)
		if err != nil {
			return createErrorResult(err), nil
		}
		if err := validateInteractionGrantBinding(ctx, opportunityID, observeReq, operationID, executionRef, stepRef, claim); err != nil {
			return createErrorResult(err), nil
		}
		// A claim is only a reservation. A legacy authority returning dispatch
		// directly is rejected before any browser call; this prevents an old
		// server from silently bypassing the begin gate.
		if claim.Decision == "dispatch" {
			return createErrorResult(fmt.Errorf("interaction authority returned dispatch before begin")), nil
		}
		expiresAt, err := time.Parse(time.RFC3339, claim.ExpiresAt)
		if err != nil {
			return createErrorResult(fmt.Errorf("interaction authority claim expiry is invalid")), nil
		}
		actionCtx, cancel := context.WithDeadline(ctx, expiresAt)
		defer cancel()
		boundCtx := shared.WithSessionKey(actionCtx, claim.SessionRef)
		if claim.Decision == "pending" || claim.Decision == "confirmed" {
			return createTextResult(claim)
		}
		expected := *t.twentyOrigin
		expected.Path = "/object/opportunity/" + opportunityID
		if claim.Decision == "reserved" {
			if t.browserManager == nil {
				return createErrorResult(fmt.Errorf("browser manager is not configured")), nil
			}
			if err := t.browserManager.PreflightLeasedOpportunity(boundCtx, opportunityID, observeReq, expected.String()); err != nil {
				return createErrorResult(err), nil
			}
			begun, beginErr := t.authority.Begin(actionCtx, grant, claim.Generation)
			if beginErr != nil {
				return createErrorResult(beginErr), nil
			}
			if err := validateInteractionAuthorityClaim(begun); err != nil {
				return createErrorResult(err), nil
			}
			if err := validateInteractionAuthorityTransition(claim, begun); err != nil {
				return createErrorResult(err), nil
			}
			claim = begun
			if claim.Decision == "pending" || claim.Decision == "confirmed" || claim.Decision == "reserved" {
				return createTextResult(claim)
			}
			// Keep the begin response's binding for the effect and its
			// reconciliation. The original deadline remains the outer bound.
			boundCtx = shared.WithSessionKey(actionCtx, claim.SessionRef)
		}
		var replay *browser.InteractionReplayResponse
		if claim.Decision == "dispatch" {
			if t.browserManager == nil {
				return createErrorResult(fmt.Errorf("browser manager is not configured")), nil
			}
			replay, err = t.browserManager.DispatchLeasedOpportunity(boundCtx, opportunityID, observeReq, expected.String())
			if err != nil {
				t.logger.Error("interaction replay failed", zap.Error(err))
				return createErrorResult(err), nil
			}
		}
		if claim.Decision != "dispatch" && claim.Decision != "observe" {
			return createErrorResult(fmt.Errorf("interaction authority returned an unsupported decision after begin")), nil
		}
		if t.browserManager == nil {
			return createErrorResult(fmt.Errorf("browser manager is not configured")), nil
		}
		proof, err := t.browserManager.ObserveInteractionPostcondition(boundCtx, observeReq, expected.String())
		if err != nil {
			return createErrorResult(err), nil
		}
		observation := interactionAuthorityObservation{ObservationRef: proof.ObservationRef,
			Path: expected.Path, VisibleHeading: proof.VisibleHeading, ProofChallenge: claim.ProofChallenge}
		var receipt json.RawMessage
		if claim.Decision == "observe" {
			receipt, err = t.authority.Reconcile(actionCtx, grant, claim.Generation, observation)
		} else {
			receipt, err = t.authority.Confirm(actionCtx, grant, claim.Generation, observation)
		}
		if err != nil {
			return createErrorResult(err), nil
		}
		return createTextResult(struct {
			Claim   interactionAuthorityClaim          `json:"claim"`
			Replay  *browser.InteractionReplayResponse `json:"replay,omitempty"`
			Receipt json.RawMessage                    `json:"receipt"`
		}{claim, replay, receipt})
	}
}

func interactionTwentyOriginFromEnv() (*url.URL, error) {
	raw := strings.TrimSpace(os.Getenv("BROWSER_INTERACTION_TWENTY_ORIGIN"))
	if raw == "" {
		return nil, fmt.Errorf("BROWSER_INTERACTION_TWENTY_ORIGIN is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("BROWSER_INTERACTION_TWENTY_ORIGIN must be an origin")
	}
	if u.Scheme == "https" {
		return u, nil
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return u, nil
	}
	return nil, fmt.Errorf("BROWSER_INTERACTION_TWENTY_ORIGIN must use HTTPS or loopback HTTP")
}

func validateInteractionGrantBinding(ctx context.Context, opportunityID string, req browser.InteractionObserveRequest, operationID, executionRef, stepRef string, claim interactionAuthorityClaim) error {
	if strings.TrimSpace(claim.SessionRef) != strings.TrimSpace(req.Context.SessionRef) || strings.TrimSpace(claim.SessionRef) != strings.TrimSpace(shared.SessionKeyFromContext(ctx)) {
		return fmt.Errorf("interaction authority session_ref does not match the bound MCP session")
	}
	if claim.ContextRef != req.Context.ScopeRef {
		return fmt.Errorf("interaction authority context_ref does not match the bound interaction scope")
	}
	if strings.ToLower(strings.TrimSpace(claim.OpportunityID)) != strings.ToLower(strings.TrimSpace(opportunityID)) {
		return fmt.Errorf("interaction authority opportunity_id does not match the requested target")
	}
	if claim.OperationID != operationID || claim.ExecutionRef != executionRef || claim.StepRef != stepRef {
		return fmt.Errorf("interaction authority operation references do not match the requested operation")
	}
	return nil
}

func validateInteractionAuthorityTransition(previous, next interactionAuthorityClaim) error {
	if next.Generation != previous.Generation {
		return fmt.Errorf("interaction authority begin changed generation")
	}
	if next.SessionRef != previous.SessionRef || next.ContextRef != previous.ContextRef ||
		next.OpportunityID != previous.OpportunityID || next.OperationID != previous.OperationID ||
		next.ExecutionRef != previous.ExecutionRef || next.StepRef != previous.StepRef {
		return fmt.Errorf("interaction authority begin changed the reserved binding")
	}
	return nil
}

func interactionInputSchema(extra map[string]interface{}) mcp.ToolInputSchema {
	properties := map[string]interface{}{
		"request_ref": map[string]interface{}{
			"type":        "string",
			"description": "Opaque idempotency/reference key for this interaction request.",
		},
		"context": map[string]interface{}{
			"type":     "object",
			"required": []string{"session_ref", "scope_ref", "observation_ref", "route_ref", "document_ref", "document_generation", "frame_ref", "frame_generation"},
			"properties": map[string]interface{}{
				"session_ref":         map[string]interface{}{"type": "string"},
				"scope_ref":           map[string]interface{}{"type": "string"},
				"observation_ref":     map[string]interface{}{"type": "string"},
				"route_ref":           map[string]interface{}{"type": "string"},
				"document_ref":        map[string]interface{}{"type": "string"},
				"document_generation": map[string]interface{}{"type": "integer", "minimum": 1},
				"frame_ref":           map[string]interface{}{"type": "string"},
				"frame_generation":    map[string]interface{}{"type": "integer", "minimum": 1},
			},
		},
		"budget": map[string]interface{}{
			"type":     "object",
			"required": []string{"deadline_ms", "wait_ms", "max_results", "max_text_bytes"},
			"properties": map[string]interface{}{
				"deadline_ms":    map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 30000},
				"wait_ms":        map[string]interface{}{"type": "integer", "minimum": 0, "maximum": 5000},
				"max_results":    map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 100},
				"max_text_bytes": map[string]interface{}{"type": "integer", "minimum": 0, "maximum": 16384},
			},
		},
	}
	for key, value := range extra {
		properties[key] = value
	}
	return mcp.ToolInputSchema{
		Type:       "object",
		Properties: properties,
		Required:   []string{"request_ref", "context", "budget"},
	}
}

func interactionObserveRequestFromArgs(args map[string]interface{}) (browser.InteractionObserveRequest, error) {
	var req browser.InteractionObserveRequest
	requestRef, err := getStringArg(args, "request_ref", true)
	if err != nil {
		return req, err
	}
	contextArgs, err := getObjectArg(args, "context", true)
	if err != nil {
		return req, err
	}
	budgetArgs, err := getObjectArg(args, "budget", true)
	if err != nil {
		return req, err
	}
	readString := func(key string) (string, error) { return getStringArg(contextArgs, key, true) }
	if req.Context.SessionRef, err = readString("session_ref"); err != nil {
		return req, err
	}
	if req.Context.ScopeRef, err = readString("scope_ref"); err != nil {
		return req, err
	}
	if req.Context.ObservationRef, err = readString("observation_ref"); err != nil {
		return req, err
	}
	if req.Context.RouteRef, err = readString("route_ref"); err != nil {
		return req, err
	}
	if req.Context.DocumentRef, err = readString("document_ref"); err != nil {
		return req, err
	}
	if req.Context.FrameRef, err = readString("frame_ref"); err != nil {
		return req, err
	}
	if req.Context.DocumentGeneration, err = readInt64(contextArgs, "document_generation"); err != nil {
		return req, err
	}
	if req.Context.FrameGeneration, err = readInt64(contextArgs, "frame_generation"); err != nil {
		return req, err
	}
	if req.Budget.DeadlineMS, err = readInteractionInt(budgetArgs, "deadline_ms"); err != nil {
		return req, err
	}
	if req.Budget.WaitMS, err = readInteractionInt(budgetArgs, "wait_ms"); err != nil {
		return req, err
	}
	if req.Budget.MaxResults, err = readInteractionInt(budgetArgs, "max_results"); err != nil {
		return req, err
	}
	if req.Budget.MaxTextBytes, err = readInteractionInt(budgetArgs, "max_text_bytes"); err != nil {
		return req, err
	}
	req.RequestRef = requestRef
	if err := browser.ValidateInteractionObserveRequest(req); err != nil {
		return req, err
	}
	return req, nil
}

func readInt64(args map[string]interface{}, key string) (int64, error) {
	value, err := readInteractionInt(args, key)
	if err != nil {
		return 0, err
	}
	if value <= 0 {
		return 0, fmt.Errorf("argument %s must be a positive integer", key)
	}
	return int64(value), nil
}

func readInteractionInt(args map[string]interface{}, key string) (int, error) {
	value, ok := args[key]
	if !ok {
		return 0, fmt.Errorf("missing required argument: %s", key)
	}
	switch typed := value.(type) {
	case int:
		return typed, nil
	case int64:
		return int(typed), nil
	case float64:
		if math.Trunc(typed) != typed {
			return 0, fmt.Errorf("argument %s must be an integer", key)
		}
		return int(typed), nil
	default:
		return 0, fmt.Errorf("argument %s must be an integer", key)
	}
}
