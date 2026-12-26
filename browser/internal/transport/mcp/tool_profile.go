package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// ProfileTools hold the instance-side session of a person on an entity
// (AGENT-1971). A credential is only ever named by `credential_ref`: the
// password is read from the vault by the service and typed by it, never
// returned to the caller or to a model. There is no assisted login here.
type ProfileTools struct {
	browserManager *business.BrowserManager
	logger         *zap.Logger
}

// NewProfileTools creates the profile tools.
func NewProfileTools(m *business.BrowserManager, logger *zap.Logger) *ProfileTools {
	return &ProfileTools{browserManager: m, logger: logger.Named("tool-profile")}
}

func (t *ProfileTools) service() (*profile.Service, error) {
	if svc := t.browserManager.Profiles(); svc != nil {
		return svc, nil
	}
	return nil, errors.New("profile_vault_unavailable: held sessions are not configured on this instance")
}

func profileError(err error) *mcp.CallToolResult {
	if errors.Is(err, profile.ErrUnavailable) {
		return createErrorResult(errors.New("profile_vault_unavailable: held sessions are not configured on this instance"))
	}
	return createErrorResult(err)
}

func str(prop string) map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": prop}
}

// OpenDefinition is browser_profile_open.
func (t *ProfileTools) OpenDefinition() mcp.Tool {
	return mcp.Tool{
		Name: "browser_profile_open",
		Description: "Open the held session of a person on a web entity in an isolated browser profile. " +
			"Restores the sealed session; else logs in with the vault credential named by credential_ref (a password site, never a second factor or CAPTCHA); " +
			"else reports open_tab_only. Returns a receipt naming the route (restored_session, vault_credentials, open_tab_only) and the state " +
			"(connected, reconnection_required, open_tab_only). Use the returned profile_ref as session_key for every later browser_* call.",
		InputSchema: mcp.ToolInputSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"check_url":          str("URL that shows whether the session is connected."),
				"logged_in_selector": str("CSS selector visible only when connected."),
				"login_url":          str("Password form URL (with credential_ref)."),
				"username_selector":  str("Username field selector (optional)."),
				"password_selector":  str("Password field selector (with credential_ref)."),
				"submit_selector":    str("Submit button selector (with credential_ref)."),
				"credential_ref":     str("Opaque vault reference of the credential. Never a password."),
				"allowed_origins": map[string]interface{}{
					"type":        "array",
					"items":       map[string]interface{}{"type": "string"},
					"description": "Identity-provider origins (scheme://host[:port]) this profile may navigate to besides the entity's own site.",
				},
			},
			Required: []string{"check_url", "logged_in_selector"},
		},
	}
}

// OpenHandler handles browser_profile_open.
func (t *ProfileTools) OpenHandler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := getArgsMap(request.Params.Arguments)
		if err != nil {
			return createErrorResult(err), nil
		}
		// The person and the entity are bound by the trusted caller, never by an
		// argument: an argument comes from the model.
		for _, k := range []string{"person_ref", "entity_ref"} {
			if _, given := args[k]; given {
				return createErrorResult(errors.New("profile_forbidden: person_ref and entity_ref are not accepted as arguments")), nil
			}
		}
		trusted, ok := shared.TrustedProfileFromContext(ctx)
		if !ok {
			return createErrorResult(errors.New("profile_context_required: held sessions need a trusted caller context")), nil
		}
		get := func(k string, req bool) string {
			v, e := getStringArg(args, k, req)
			if e != nil && err == nil {
				err = e
			}
			return strings.TrimSpace(v)
		}
		req := profile.OpenRequest{
			PersonRef: trusted.Person,
			EntityRef: trusted.Entity,
			Check: profile.CheckSpec{
				URL:              get("check_url", true),
				LoggedInSelector: get("logged_in_selector", true),
			},
			CredentialRef: get("credential_ref", false),
		}
		if raw, ok := args["allowed_origins"]; ok {
			list, isList := raw.([]interface{})
			if !isList {
				return createErrorResult(errors.New("allowed_origins must be an array of origins")), nil
			}
			for _, v := range list {
				o, isStr := v.(string)
				if !isStr {
					return createErrorResult(errors.New("allowed_origins must be an array of origins")), nil
				}
				req.AllowedOrigins = append(req.AllowedOrigins, strings.TrimSpace(o))
			}
		}
		if loginURL := get("login_url", false); loginURL != "" || req.CredentialRef != "" {
			req.Login = &profile.LoginSpec{
				URL:              loginURL,
				UsernameSelector: get("username_selector", false),
				PasswordSelector: get("password_selector", false),
				SubmitSelector:   get("submit_selector", false),
			}
		}
		if err != nil {
			return createErrorResult(err), nil
		}
		// The site is the entity's own, bound by the trusted caller: a model
		// cannot point a held session at another origin (AGENT-2146).
		if err := bindOpenToTrustedOrigin(&req, trusted); err != nil {
			return createErrorResult(err), nil
		}
		svc, err := t.service()
		if err != nil {
			return createErrorResult(err), nil
		}
		receipt, err := svc.Open(ctx, req)
		if err != nil {
			return profileError(err), nil
		}
		return createTextResult(receipt)
	}
}

// StatusDefinition is browser_profile_status.
func (t *ProfileTools) StatusDefinition() mcp.Tool {
	return mcp.Tool{
		Name: "browser_profile_status",
		Description: "Recheck a held session. If the provider asks for a new proof the state becomes reconnection_required; " +
			"a vault credential route reconnects once by itself.",
		InputSchema: mcp.ToolInputSchema{
			Type:       "object",
			Properties: map[string]interface{}{"profile_ref": str("Reference returned by browser_profile_open.")},
			Required:   []string{"profile_ref"},
		},
	}
}

// StatusHandler handles browser_profile_status.
func (t *ProfileTools) StatusHandler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		svc, ref, errRes := t.serviceAndRef(ctx, request)
		if errRes != nil {
			return errRes, nil
		}
		receipt, err := svc.Status(ctx, ref)
		if err != nil {
			return profileError(err), nil
		}
		return createTextResult(receipt)
	}
}

// CloseDefinition is browser_profile_close.
func (t *ProfileTools) CloseDefinition() mcp.Tool {
	return mcp.Tool{
		Name:        "browser_profile_close",
		Description: "Close a held session: the isolated browser context is disposed and the sealed session state is purged.",
		InputSchema: mcp.ToolInputSchema{
			Type:       "object",
			Properties: map[string]interface{}{"profile_ref": str("Reference returned by browser_profile_open.")},
			Required:   []string{"profile_ref"},
		},
	}
}

// CloseHandler handles browser_profile_close.
func (t *ProfileTools) CloseHandler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		svc, ref, errRes := t.serviceAndRef(ctx, request)
		if errRes != nil {
			return errRes, nil
		}
		if err := svc.Close(ctx, ref); err != nil {
			return profileError(err), nil
		}
		return createTextResult(map[string]interface{}{"profile_ref": ref, "closed": true})
	}
}

func (t *ProfileTools) serviceAndRef(ctx context.Context, request mcp.CallToolRequest) (*profile.Service, string, *mcp.CallToolResult) {
	args, err := getArgsMap(request.Params.Arguments)
	if err != nil {
		return nil, "", createErrorResult(err)
	}
	ref, err := getStringArg(args, "profile_ref", true)
	if err != nil {
		return nil, "", createErrorResult(err)
	}
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, "profile:") {
		return nil, "", createErrorResult(fmt.Errorf("profile_ref is invalid"))
	}
	if err := authorizeProfileKey(ctx, ref); err != nil {
		return nil, "", createErrorResult(err)
	}
	svc, err := t.service()
	if err != nil {
		return nil, "", createErrorResult(err)
	}
	return svc, ref, nil
}

// bindOpenToTrustedOrigin refuses an open that leaves the origin the trusted
// caller bound to the entity: check_url and login_url must be on it, and
// allowed_origins can only name identity providers the caller declared. When
// the model names none, the declared ones apply.
func bindOpenToTrustedOrigin(req *profile.OpenRequest, trusted shared.TrustedProfile) error {
	forbidden := func(what string) error {
		return errors.New("profile_origin_forbidden: " + what + " is not on the origin bound to this entity")
	}
	if profile.OriginOf(req.Check.URL) != trusted.Origin {
		return forbidden("check_url")
	}
	if req.Login != nil && strings.TrimSpace(req.Login.URL) != "" && profile.OriginOf(req.Login.URL) != trusted.Origin {
		return forbidden("login_url")
	}
	declared := map[string]bool{}
	for _, o := range trusted.IdPOrigins {
		declared[o] = true
	}
	for _, o := range req.AllowedOrigins {
		if !declared[o] {
			return forbidden("allowed_origins entry " + o)
		}
	}
	// A list the caller gave stays as narrow as given; none means the declared ones.
	if len(req.AllowedOrigins) == 0 {
		req.AllowedOrigins = append([]string(nil), trusted.IdPOrigins...)
	}
	return nil
}
