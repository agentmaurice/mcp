package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// ProcedureTool exposes the bounded, declarative browser procedure runner.
type ProcedureTool struct {
	browserManager *business.BrowserManager
	logger         *zap.Logger
}

func NewProcedureTool(browserManager *business.BrowserManager, logger *zap.Logger) *ProcedureTool {
	return &ProcedureTool{browserManager: browserManager, logger: logger.Named("tool-procedure")}
}

func (t *ProcedureTool) Definition() mcp.Tool {
	return mcp.Tool{
		Name:        "browser_procedure",
		Description: "Run a bounded browser procedure. mode=record requires ref @eN for the first action and derives roles and origin; mode=replay requires procedure version 1 and origin and replays the declared roles without a ref. Both modes require 2..12 steps, beginning with an action and ending with an assertion. Actions are click (target), fill (target,value), assert_text or assert_url (expected). Targets must be unique accessible-name substrings with link/button roles for click and textbox/searchbox/combobox roles for fill. Use params keys for target, value and expected; never put secrets in the procedure.",
		InputSchema: mcp.ToolInputSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"mode": map[string]interface{}{
					"type":        "string",
					"enum":        []string{"record", "replay"},
					"description": "record or replay",
				},
				"ref": map[string]interface{}{
					"type":        "string",
					"description": "Current snapshot ref (for record, the first action must use an @eN ref).",
				},
				"procedure": map[string]interface{}{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"steps"},
					"properties": map[string]interface{}{
						"version": map[string]interface{}{"type": "integer", "description": "Replay procedure version; replay currently accepts version 1."},
						"origin":  map[string]interface{}{"type": "string"},
						"steps": map[string]interface{}{
							"type":     "array",
							"minItems": 2,
							"maxItems": 12,
							"items": map[string]interface{}{
								"type":                 "object",
								"additionalProperties": false,
								"required":             []string{"action"},
								"properties": map[string]interface{}{
									"action":   map[string]interface{}{"type": "string", "enum": []string{"click", "fill", "assert_text", "assert_url"}},
									"target":   map[string]interface{}{"type": "string"},
									"role":     map[string]interface{}{"type": "string"},
									"value":    map[string]interface{}{"type": "string"},
									"expected": map[string]interface{}{"type": "string"},
								},
							},
						},
					},
				},
				"params": map[string]interface{}{
					"type":                 "object",
					"additionalProperties": map[string]interface{}{"type": "string"},
					"description":          "Dictionary of values referenced by target, value and expected fields.",
				},
				"session_key": map[string]interface{}{
					"type":        "string",
					"minLength":   1,
					"description": "Required non-profile sticky browser session key.",
				},
			},
			Required: []string{"mode", "procedure", "params", "session_key"},
		},
	}
}

func (t *ProcedureTool) Handler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := getArgsMap(request.Params.Arguments)
		if err != nil {
			return createErrorResult(err), nil
		}
		req, sessionKey, err := procedureRequestFromArgs(args)
		if err != nil {
			return createErrorResult(err), nil
		}
		if shared.SessionKeyFromContext(ctx) != sessionKey {
			return createErrorResult(fmt.Errorf("invalid_argument: session_key does not match the bound session")), nil
		}
		result, err := t.browserManager.Procedure(ctx, req)
		if err != nil {
			t.logger.Error("procedure failed")
			return createErrorResult(err), nil
		}
		return createTextResult(result)
	}
}

type procedureToolArgs struct {
	Mode       string            `json:"mode"`
	Ref        string            `json:"ref,omitempty"`
	Procedure  *shared.Procedure `json:"procedure"`
	Params     map[string]string `json:"params,omitempty"`
	SessionKey string            `json:"session_key"`
}

func procedureRequestFromArgs(args map[string]interface{}) (shared.ProcedureRequest, string, error) {
	var wire procedureToolArgs
	b, err := json.Marshal(args)
	if err != nil {
		return shared.ProcedureRequest{}, "", fmt.Errorf("invalid_argument: malformed procedure arguments")
	}
	decoder := json.NewDecoder(strings.NewReader(string(b)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return shared.ProcedureRequest{}, "", fmt.Errorf("invalid_argument: malformed procedure arguments")
	}
	wire.SessionKey = strings.TrimSpace(wire.SessionKey)
	if wire.SessionKey == "" {
		return shared.ProcedureRequest{}, "", fmt.Errorf("invalid_argument: session_key is required")
	}
	if shared.IsProfileSessionKey(wire.SessionKey) {
		return shared.ProcedureRequest{}, "", fmt.Errorf("invalid_argument: session_key must not be a profile session")
	}
	if wire.Procedure == nil {
		return shared.ProcedureRequest{}, "", fmt.Errorf("invalid_argument: procedure is required")
	}
	if wire.Params == nil {
		return shared.ProcedureRequest{}, "", fmt.Errorf("invalid_argument: params is required")
	}
	return shared.ProcedureRequest{Mode: wire.Mode, Ref: wire.Ref, Procedure: *wire.Procedure, Params: wire.Params}, wire.SessionKey, nil
}
