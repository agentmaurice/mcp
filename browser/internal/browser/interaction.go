package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser/interactiondom"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// InteractionContext identifies the session, route, document and frame to
// which an observation belongs. All fields are required so a stale observation
// cannot be silently reused for another document.
type InteractionContext struct {
	SessionRef         string `json:"session_ref"`
	ScopeRef           string `json:"scope_ref"`
	ObservationRef     string `json:"observation_ref"`
	RouteRef           string `json:"route_ref"`
	DocumentRef        string `json:"document_ref"`
	DocumentGeneration int64  `json:"document_generation"`
	FrameRef           string `json:"frame_ref"`
	FrameGeneration    int64  `json:"frame_generation"`
}

// InteractionBudget bounds work performed by the DOM kernel.
type InteractionBudget struct {
	DeadlineMS   int `json:"deadline_ms"`
	WaitMS       int `json:"wait_ms"`
	MaxResults   int `json:"max_results"`
	MaxTextBytes int `json:"max_text_bytes"`
}

// InteractionObserveRequest is the first, read-only operation of the common
// DOM interaction kernel. It deliberately has no user-provided JavaScript.
type InteractionObserveRequest struct {
	RequestRef string             `json:"request_ref"`
	Context    InteractionContext `json:"context"`
	Budget     InteractionBudget  `json:"budget"`
}

// InteractionObserveResponse is the validated kernel response. Result and
// coverage are kept as JSON because the embedded contract owns their exact
// response shape.
type InteractionObserveResponse struct {
	SchemaVersion string             `json:"schema_version"`
	RequestRef    string             `json:"request_ref"`
	Operation     string             `json:"op"`
	Status        string             `json:"status"`
	Context       InteractionContext `json:"context"`
	Result        json.RawMessage    `json:"result,omitempty"`
	Coverage      json.RawMessage    `json:"coverage,omitempty"`
	Error         *InteractionError  `json:"error,omitempty"`
}

// InteractionReplayResponse contains one bounded navigation followed by one
// observation. A successful response is safe to return again when the caller
// lost its acknowledgement: the manager caches it by request and session.
type InteractionReplayResponse struct {
	Navigation  *shared.NavigateResult      `json:"navigation"`
	Observation *InteractionObserveResponse `json:"observation"`
}

// InteractionError is a contract-level failure, such as document_changed or
// element_stale.
type InteractionError struct {
	Code string `json:"code"`
}

type interactionWorld struct {
	sessionRef         string
	scopeRef           string
	routeRef           string
	frameRef           string
	frameID            cdp.FrameID
	documentRef        string
	documentGeneration int64
	frameGeneration    int64
	executionContextID runtime.ExecutionContextID
	currentURL         string
}

// ObserveInteraction executes the embedded interaction-dom observe operation
// in a top-frame isolated world. The caller must provide the complete explicit
// session/scope/document/frame context; no world is selected implicitly.
func (c *Client) ObserveInteraction(ctx context.Context, req InteractionObserveRequest) (*InteractionObserveResponse, error) {
	if err := validateInteractionObserveRequest(req); err != nil {
		return nil, err
	}
	asset, err := c.loadInteractionAsset()
	if err != nil {
		return nil, fmt.Errorf("load embedded interaction DOM asset: %w", err)
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.requireSessionLocked(); err != nil {
		return nil, err
	}
	opCtx, cancel := c.actionContextBound(ctx, c.config.DefaultTimeout)
	defer cancel()

	world, err := c.ensureInteractionWorld(opCtx, req.Context)
	if err != nil {
		return nil, err
	}
	if err := world.matches(req.Context); err != nil {
		return nil, err
	}

	payload := struct {
		SchemaVersion string             `json:"schema_version"`
		RequestRef    string             `json:"request_ref"`
		Op            string             `json:"op"`
		Context       InteractionContext `json:"context"`
		Budget        InteractionBudget  `json:"budget"`
	}{
		SchemaVersion: "agentmaurice.interaction_dom_request/v1",
		RequestRef:    req.RequestRef,
		Op:            "observe",
		Context:       req.Context,
		Budget:        req.Budget,
	}
	requestJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal interaction observe request: %w", err)
	}
	script := buildInteractionObserveScript(string(asset), string(requestJSON))
	var result *runtime.RemoteObject
	var exception *runtime.ExceptionDetails
	err = chromedp.Run(opCtx, chromedp.ActionFunc(func(actionCtx context.Context) error {
		var evalErr error
		result, exception, evalErr = runtime.Evaluate(script).
			WithContextID(world.executionContextID).
			WithReturnByValue(true).
			WithAwaitPromise(true).
			Do(actionCtx)
		return evalErr
	}))
	if err != nil {
		c.forgetInteractionWorld(world)
		return nil, fmt.Errorf("evaluate interaction observe in isolated world: %w", err)
	}
	if exception != nil {
		c.forgetInteractionWorld(world)
		return nil, fmt.Errorf("interaction observe rejected by isolated world: %s", exception.Text)
	}
	if result == nil || len(result.Value) == 0 {
		c.forgetInteractionWorld(world)
		return nil, fmt.Errorf("interaction observe returned no response")
	}
	var response InteractionObserveResponse
	if err := json.Unmarshal([]byte(result.Value), &response); err != nil {
		c.forgetInteractionWorld(world)
		return nil, fmt.Errorf("decode interaction observe response: %w", err)
	}
	if response.SchemaVersion != "agentmaurice.interaction_dom_response/v1" ||
		response.RequestRef != req.RequestRef || response.Operation != "observe" ||
		response.Context != req.Context {
		c.forgetInteractionWorld(world)
		return nil, fmt.Errorf("interaction observe response binding mismatch")
	}
	return &response, nil
}

func (c *Client) loadInteractionAsset() ([]byte, error) {
	if c.interactionAssetFn != nil {
		return c.interactionAssetFn()
	}
	asset, _, err := interactiondom.Load()
	return asset, err
}

// CheckOpportunityListAnchor verifies the unique visible detail link for an
// opportunity while the browser is still on the bound list page. The script
// is fixed here and receives only the validated UUID; callers cannot provide
// JavaScript or a selector. A non-zero wait polls briefly so a list that is
// still rendering can become ready without allowing an unbounded wait.
func (c *Client) CheckOpportunityListAnchor(ctx context.Context, opportunityID string, wait time.Duration) error {
	if !validInteractionOpportunityID(opportunityID) {
		return fmt.Errorf("opportunity_id must be a UUID")
	}
	expectedHref := "/object/opportunity/" + opportunityID
	expectedJSON, err := json.Marshal(expectedHref)
	if err != nil {
		return fmt.Errorf("marshal opportunity anchor href: %w", err)
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.requireSessionLocked(); err != nil {
		return err
	}

	script := `(() => {
		const expected = ` + string(expectedJSON) + `;
		const path = location.pathname.replace(/\/+$/, '') || '/';
		if (!['/objects/opportunities', '/objects/opportunity', '/object/opportunity'].includes(path)) return false;
		const links = document.querySelectorAll('a[href]');
		let link = null;
		let count = 0;
		for (let i = 0; i < links.length; i++) {
			if (links[i].getAttribute('href') === expected) { link = links[i]; count++; }
		}
		if (count !== 1 || link === null) return false;
		const rect = link.getBoundingClientRect();
		const style = getComputedStyle(link);
		const viewportWidth = document.documentElement.clientWidth || window.innerWidth;
		const viewportHeight = document.documentElement.clientHeight || window.innerHeight;
		return rect.width > 0 && rect.height > 0 &&
			style.display !== 'none' && style.visibility !== 'hidden' && style.opacity !== '0' &&
			rect.bottom > 0 && rect.right > 0 && rect.top < viewportHeight && rect.left < viewportWidth;
	})()`
	deadline := time.Now().Add(wait)
	for {
		var found bool
		if err := c.evaluateFixedInteractionIsolated(ctx, c.config.DefaultTimeout, script, &found); err != nil {
			return fmt.Errorf("opportunity list anchor is not uniquely visible: %w", err)
		}
		if found {
			return nil
		}
		if wait <= 0 || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(30 * time.Millisecond):
		}
	}
	return fmt.Errorf("opportunity list anchor is not uniquely visible on a permitted list route: href %q", expectedHref)
}

// ReadVisibleH3 reads the first actually visible h3 in the CDP isolated world.
// The fixed script avoids page-replaced collection helpers and accepts no
// selector or expected text from the caller.
func (c *Client) ReadVisibleH3(ctx context.Context, wait time.Duration) (*shared.GetTextResult, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.requireSessionLocked(); err != nil {
		return nil, err
	}
	script := `(() => {
		const headings = document.querySelectorAll('h3');
		for (let i = 0; i < headings.length; i++) {
			const element = headings[i];
			const rect = element.getBoundingClientRect();
			const style = getComputedStyle(element);
			const width = document.documentElement.clientWidth || window.innerWidth;
			const height = document.documentElement.clientHeight || window.innerHeight;
			if (rect.width > 0 && rect.height > 0 && style.display !== 'none' && style.visibility !== 'hidden' && style.opacity !== '0' && rect.bottom > 0 && rect.right > 0 && rect.top < height && rect.left < width) {
				return (element.textContent || '').replace(/\s+/g, ' ').trim();
			}
		}
		return '';
	})()`
	deadline := time.Now().Add(wait)
	for {
		var heading string
		if err := c.evaluateFixedInteractionIsolated(ctx, c.config.DefaultTimeout, script, &heading); err != nil {
			return nil, fmt.Errorf("read visible h3 in isolated world: %w", err)
		}
		if heading = strings.TrimSpace(heading); heading != "" {
			return &shared.GetTextResult{Selector: "h3", Text: heading}, nil
		}
		if wait <= 0 || time.Now().After(deadline) {
			return nil, fmt.Errorf("no visible h3 found")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(30 * time.Millisecond):
		}
	}
}

// ReadVisibleInteractionH3 runs the pinned interaction-dom asset before
// reading the canonical visible heading. This is the postcondition path used
// after a lost acknowledgement: a raw h3 alone is not sufficient evidence,
// because an error or skeleton page can also expose one.
func (c *Client) ReadVisibleInteractionH3(ctx context.Context, req InteractionObserveRequest, expectedURL string) (*shared.GetTextResult, error) {
	if err := validateInteractionObserveRequest(req); err != nil {
		return nil, err
	}
	asset, _, err := interactiondom.Load()
	if err != nil {
		return nil, fmt.Errorf("load embedded interaction DOM asset: %w", err)
	}
	payload := struct {
		SchemaVersion string             `json:"schema_version"`
		RequestRef    string             `json:"request_ref"`
		Op            string             `json:"op"`
		Context       InteractionContext `json:"context"`
		Budget        InteractionBudget  `json:"budget"`
	}{
		SchemaVersion: "agentmaurice.interaction_dom_request/v1",
		RequestRef:    req.RequestRef,
		Op:            "observe",
		Context:       req.Context,
		Budget:        req.Budget,
	}
	requestJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal interaction postcondition request: %w", err)
	}
	expected, err := url.Parse(strings.TrimSpace(expectedURL))
	if err != nil || expected.Scheme == "" || expected.Host == "" || expected.Path == "" {
		return nil, fmt.Errorf("interaction postcondition expected URL is invalid")
	}
	expectedPathJSON, err := json.Marshal(strings.TrimRight(expected.Path, "/"))
	if err != nil {
		return nil, fmt.Errorf("marshal interaction postcondition route: %w", err)
	}
	script := buildInteractionPostconditionScript(string(asset), string(requestJSON), string(expectedPathJSON))
	var result struct {
		Observation InteractionObserveResponse `json:"observation"`
		Heading     string                     `json:"heading"`
		Identity    bool                       `json:"identity"`
	}
	if err := c.evaluateFixedInteractionIsolated(ctx, c.config.DefaultTimeout, script, &result); err != nil {
		return nil, fmt.Errorf("read interaction postcondition in isolated world: %w", err)
	}
	observation := result.Observation
	if observation.SchemaVersion != "agentmaurice.interaction_dom_response/v1" ||
		observation.RequestRef != req.RequestRef || observation.Operation != "observe" ||
		observation.Status != "completed" || observation.Context != req.Context || !result.Identity {
		return nil, fmt.Errorf("interaction postcondition DOM observation is not a completed bound observation")
	}
	heading := strings.TrimSpace(result.Heading)
	if heading == "" {
		return nil, fmt.Errorf("interaction postcondition requires a canonical visible opportunity h3")
	}
	return &shared.GetTextResult{Selector: "h3", Text: heading}, nil
}

func (c *Client) evaluateFixedInteractionIsolated(ctx context.Context, timeout time.Duration, script string, out any) error {
	opCtx, cancel := c.actionContextBound(ctx, timeout)
	defer cancel()
	var executionContextID runtime.ExecutionContextID
	if err := chromedp.Run(opCtx, chromedp.ActionFunc(func(actionCtx context.Context) error {
		frameTree, err := page.GetFrameTree().Do(actionCtx)
		if err != nil || frameTree == nil || frameTree.Frame == nil {
			if err != nil {
				return err
			}
			return fmt.Errorf("top frame unavailable")
		}
		id, err := page.CreateIsolatedWorld(frameTree.Frame.ID).WithGrantUniveralAccess(false).Do(actionCtx)
		executionContextID = id
		return err
	})); err != nil {
		return err
	}
	var result *runtime.RemoteObject
	var exception *runtime.ExceptionDetails
	if err := chromedp.Run(opCtx, chromedp.ActionFunc(func(actionCtx context.Context) error {
		var err error
		result, exception, err = runtime.Evaluate(script).WithContextID(executionContextID).WithReturnByValue(true).WithAwaitPromise(true).Do(actionCtx)
		return err
	})); err != nil {
		return err
	}
	if exception != nil {
		return fmt.Errorf("isolated interaction script rejected: %s", exception.Text)
	}
	if result == nil || len(result.Value) == 0 {
		return fmt.Errorf("isolated interaction script returned no value")
	}
	return json.Unmarshal([]byte(result.Value), out)
}

// ValidateInteractionObserveRequest validates the contract envelope before a
// caller performs any browser operation (including a replay navigation).
func ValidateInteractionObserveRequest(req InteractionObserveRequest) error {
	return validateInteractionObserveRequest(req)
}

func validateInteractionObserveRequest(req InteractionObserveRequest) error {
	if !validInteractionOpaqueRef(req.RequestRef) {
		return fmt.Errorf("interaction observe request_ref is invalid")
	}
	ctx := req.Context
	if !validInteractionOpaqueRef(ctx.SessionRef) || !validInteractionOpaqueRef(ctx.ScopeRef) ||
		!validInteractionOpaqueRef(ctx.ObservationRef) || !validInteractionRouteRef(ctx.RouteRef) ||
		!validInteractionOpaqueRef(ctx.DocumentRef) || !validInteractionOpaqueRef(ctx.FrameRef) {
		return fmt.Errorf("interaction observe requires valid session, scope, observation, route, document and frame refs")
	}
	if ctx.DocumentGeneration < 1 || ctx.DocumentGeneration > 2147483647 || ctx.FrameGeneration < 1 || ctx.FrameGeneration > 2147483647 {
		return fmt.Errorf("interaction observe document and frame generations must be positive")
	}
	b := req.Budget
	if b.DeadlineMS < 1 || b.DeadlineMS > 30000 || b.WaitMS < 0 || b.WaitMS > 5000 ||
		b.MaxResults < 1 || b.MaxResults > 100 || b.MaxTextBytes < 0 || b.MaxTextBytes > 16384 {
		return fmt.Errorf("interaction observe budget is outside contract bounds")
	}
	if b.WaitMS > b.DeadlineMS {
		return fmt.Errorf("interaction observe wait_ms exceeds deadline_ms")
	}
	return nil
}

var (
	interactionOpaqueRefPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)
	interactionRouteRefPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]{0,127}$`)
	interactionOpportunityIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)
)

func validInteractionOpaqueRef(value string) bool {
	return interactionOpaqueRefPattern.MatchString(value)
}

func validInteractionRouteRef(value string) bool {
	return interactionRouteRefPattern.MatchString(value)
}

func validInteractionOpportunityID(value string) bool {
	return interactionOpportunityIDPattern.MatchString(value)
}

func (c *Client) ensureInteractionWorld(ctx context.Context, requestContext InteractionContext) (*interactionWorld, error) {
	key := requestContext.SessionRef + "\x00" + requestContext.ScopeRef
	c.interactionMu.Lock()
	defer c.interactionMu.Unlock()
	if c.interactionWorlds == nil {
		c.interactionWorlds = make(map[string]*interactionWorld)
	}
	var frameTree *page.FrameTree
	err := chromedp.Run(ctx, chromedp.ActionFunc(func(actionCtx context.Context) error {
		var frameErr error
		frameTree, frameErr = page.GetFrameTree().Do(actionCtx)
		return frameErr
	}))
	if err != nil || frameTree == nil || frameTree.Frame == nil {
		if err != nil {
			return nil, fmt.Errorf("interaction observe cannot prove top-frame binding: frame tree unavailable: %w", err)
		}
		return nil, fmt.Errorf("interaction observe cannot prove top-frame binding: frame tree unavailable")
	}
	if existing, ok := c.interactionWorlds[key]; ok {
		if existing.frameID == frameTree.Frame.ID {
			currentURL, probeErr := c.probeInteractionWorld(ctx, existing)
			if probeErr == nil && currentURL == existing.currentURL {
				return existing, nil
			}
			if requestContext.DocumentGeneration <= existing.documentGeneration || requestContext.DocumentRef == existing.documentRef {
				return nil, fmt.Errorf("interaction observe document_changed")
			}
		} else if requestContext.FrameGeneration <= existing.frameGeneration || requestContext.FrameRef == existing.frameRef {
			return nil, fmt.Errorf("interaction observe frame_changed")
		}
	}
	worldName := interactionWorldName(requestContext.SessionRef, requestContext.ScopeRef, requestContext.FrameRef)
	var executionContextID runtime.ExecutionContextID
	err = chromedp.Run(ctx, chromedp.ActionFunc(func(actionCtx context.Context) error {
		var worldErr error
		executionContextID, worldErr = page.CreateIsolatedWorld(frameTree.Frame.ID).
			WithWorldName(worldName).
			WithGrantUniveralAccess(false).
			Do(actionCtx)
		return worldErr
	}))
	if err != nil || executionContextID == 0 {
		if err != nil {
			return nil, fmt.Errorf("interaction observe cannot create isolated top-frame world: %w", err)
		}
		return nil, fmt.Errorf("interaction observe cannot create isolated top-frame world: empty execution context")
	}
	world := &interactionWorld{
		sessionRef:         requestContext.SessionRef,
		scopeRef:           requestContext.ScopeRef,
		routeRef:           requestContext.RouteRef,
		frameRef:           requestContext.FrameRef,
		frameID:            frameTree.Frame.ID,
		documentRef:        requestContext.DocumentRef,
		documentGeneration: requestContext.DocumentGeneration,
		frameGeneration:    requestContext.FrameGeneration,
		executionContextID: executionContextID,
	}
	currentURL, probeErr := c.probeInteractionWorld(ctx, world)
	if probeErr != nil {
		return nil, fmt.Errorf("interaction observe cannot prove current document: %w", probeErr)
	}
	world.currentURL = currentURL
	c.interactionWorlds[key] = world
	return world, nil
}

func (c *Client) probeInteractionWorld(ctx context.Context, world *interactionWorld) (string, error) {
	var result *runtime.RemoteObject
	var exception *runtime.ExceptionDetails
	err := chromedp.Run(ctx, chromedp.ActionFunc(func(actionCtx context.Context) error {
		var evalErr error
		result, exception, evalErr = runtime.Evaluate(`({url: String(location.href)})`).
			WithContextID(world.executionContextID).
			WithReturnByValue(true).
			Do(actionCtx)
		return evalErr
	}))
	if err != nil {
		return "", err
	}
	if exception != nil {
		return "", fmt.Errorf("document probe rejected: %s", exception.Text)
	}
	if result == nil || len(result.Value) == 0 {
		return "", fmt.Errorf("document probe returned no value")
	}
	var probe struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(result.Value), &probe); err != nil {
		return "", fmt.Errorf("decode document probe: %w", err)
	}
	if probe.URL == "" {
		return "", fmt.Errorf("document probe returned an empty URL")
	}
	return probe.URL, nil
}

func interactionWorldName(sessionRef, scopeRef, frameRef string) string {
	sum := sha256.Sum256([]byte(sessionRef + "\x00" + scopeRef + "\x00" + frameRef))
	return "agent-maurice.interaction-dom/" + hex.EncodeToString(sum[:8])
}

func (w *interactionWorld) matches(ctx InteractionContext) error {
	if w.sessionRef != ctx.SessionRef || w.scopeRef != ctx.ScopeRef || w.routeRef != ctx.RouteRef || w.frameRef != ctx.FrameRef {
		return fmt.Errorf("interaction observe frame or scope binding mismatch")
	}
	if w.documentRef != ctx.DocumentRef || w.documentGeneration != ctx.DocumentGeneration {
		return fmt.Errorf("interaction observe document_changed")
	}
	if w.frameGeneration != ctx.FrameGeneration {
		return fmt.Errorf("interaction observe frame_changed")
	}
	return nil
}

func buildInteractionObserveScript(asset, requestJSON string) string {
	return "(()=>{const request=" + requestJSON + ";" +
		"const kernel=(()=>{" + asset + ";return AgentMauriceInteractionDom;})();" +
		"return kernel.createDomInteraction(document,{context:request.context}).execute(request);})()"
}

func buildInteractionPostconditionScript(asset, requestJSON, expectedPathJSON string) string {
	return "(()=>{const request=" + requestJSON + ";" +
		"const expectedPath=" + expectedPathJSON + ";" +
		"const kernel=(()=>{" + asset + ";return AgentMauriceInteractionDom;})();" +
		"return Promise.resolve(kernel.createDomInteraction(document,{context:request.context}).execute(request)).then(observation=>{" +
		"const visible=element=>{const rect=element.getBoundingClientRect();const style=getComputedStyle(element);" +
		"let current=element;while(current){if(current.hasAttribute('hidden')||current.getAttribute('aria-hidden')==='true')return false;" +
		"const ancestorStyle=getComputedStyle(current);if(ancestorStyle.display==='none'||ancestorStyle.visibility==='hidden'||ancestorStyle.visibility==='collapse'||ancestorStyle.opacity==='0')return false;current=current.parentElement;}" +
		"const width=document.documentElement.clientWidth||window.innerWidth;const height=document.documentElement.clientHeight||window.innerHeight;" +
		"return rect.width>0&&rect.height>0&&style.display!=='none'&&style.visibility!=='hidden'&&style.opacity!=='0'&&rect.bottom>0&&rect.right>0&&rect.top<height&&rect.left<width;};" +
		"let heading='';for(const element of document.querySelectorAll('h3')){if(visible(element)){heading=(element.textContent||'').replace(/\\s+/g,' ').trim();if(heading)break;}}" +
		"const path=(location.pathname||'/').replace(/\\/+$/,'')||'/';" +
		"const breadcrumb=document.querySelector('[data-testid=\"top-bar-title\"]');" +
		"const fields=document.querySelector('[data-testid=\"record-fields-widget\"]');" +
		"const selfLink=[...document.querySelectorAll('a[href]')].some(link=>{try{const target=new URL(link.href,location.href);return target.pathname.replace(/\\/+$/,'')===expectedPath&&target.hash.length>1;}catch{return false;}});" +
		"const identity=path===expectedPath&&!!heading&&!!fields&&!!breadcrumb&&((breadcrumb.textContent||'').replace(/\\s+/g,' ').trim()).includes(heading)&&selfLink;" +
		"return {observation,heading,identity};});})()"
}

func (c *Client) invalidateInteractionWorlds() {
	c.interactionMu.Lock()
	defer c.interactionMu.Unlock()
	c.interactionWorlds = make(map[string]*interactionWorld)
}

func (c *Client) forgetInteractionWorld(world *interactionWorld) {
	if world == nil {
		return
	}
	c.interactionMu.Lock()
	defer c.interactionMu.Unlock()
	for key, current := range c.interactionWorlds {
		if current == world {
			delete(c.interactionWorlds, key)
			return
		}
	}
}
