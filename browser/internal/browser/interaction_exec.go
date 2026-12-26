package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

// InteractionOpRequest is any operation of the pinned interaction-dom ABI
// (observe, find, wait, interact, verify). The DOM semantics stay in the
// embedded asset (PIL-19): this layer only binds the call to a session,
// document and frame and runs the asset in the isolated world.
type InteractionOpRequest struct {
	RequestRef string             `json:"request_ref"`
	Context    InteractionContext `json:"context"`
	Budget     InteractionBudget  `json:"budget"`
	Op         string             `json:"op"`
	// AnchorRef is the profile anchor the kernel binds targets to.
	AnchorRef string `json:"-"`
	// Operands, by op; each is the JSON the ABI defines, passed unchanged.
	Query     json.RawMessage `json:"query,omitempty"`
	Condition json.RawMessage `json:"condition,omitempty"`
	Target    json.RawMessage `json:"target,omitempty"`
	Action    json.RawMessage `json:"action,omitempty"`
	Assertion json.RawMessage `json:"assertion,omitempty"`
}

// InteractionOpResponse is the kernel response, validated against the request.
type InteractionOpResponse struct {
	SchemaVersion  string             `json:"schema_version"`
	RequestRef     string             `json:"request_ref"`
	Operation      string             `json:"op"`
	Status         string             `json:"status"`
	ActionDispatch string             `json:"action_dispatch,omitempty"`
	Context        InteractionContext `json:"context"`
	Result         json.RawMessage    `json:"result,omitempty"`
	Coverage       json.RawMessage    `json:"coverage,omitempty"`
	Error          *InteractionError  `json:"error,omitempty"`
}

// ErrOpNotSent marks a failure that happened before the operation reached the
// page: nothing was sent, whatever the operation was.
var ErrOpNotSent = errors.New("interaction not sent")

func notSent(err error) error { return fmt.Errorf("%w: %v", ErrOpNotSent, err) }

var interactionOps = map[string]bool{"observe": true, "find": true, "wait": true, "interact": true, "verify": true}

func validateInteractionOpRequest(req InteractionOpRequest) error {
	if !interactionOps[req.Op] {
		return fmt.Errorf("interaction op %q is not part of interaction_dom/v1", req.Op)
	}
	if err := validateInteractionObserveRequest(InteractionObserveRequest{RequestRef: req.RequestRef, Context: req.Context, Budget: req.Budget}); err != nil {
		return err
	}
	if req.AnchorRef != "" && !validInteractionOpaqueRef(req.AnchorRef) {
		return fmt.Errorf("interaction anchor ref is invalid")
	}
	return nil
}

// ExecuteInteractionOp runs one ABI operation in the isolated top-frame world.
// The kernel instance lives in that world, so a target found by one call can be
// acted on by the next one and goes stale when the document changes.
func (c *Client) ExecuteInteractionOp(ctx context.Context, req InteractionOpRequest) (*InteractionOpResponse, string, error) {
	if err := validateInteractionOpRequest(req); err != nil {
		return nil, "", notSent(err)
	}
	asset, err := c.loadInteractionAsset()
	if err != nil {
		return nil, "", notSent(fmt.Errorf("load embedded interaction DOM asset: %w", err))
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.requireSessionLocked(); err != nil {
		return nil, "", notSent(err)
	}
	timeout := c.config.DefaultTimeout
	if d := timeoutForBudget(req.Budget); d > timeout {
		timeout = d
	}
	opCtx, cancel := c.actionContextBound(ctx, timeout)
	defer cancel()
	world, err := c.ensureInteractionWorld(opCtx, req.Context)
	if err != nil {
		return nil, "", notSent(err)
	}
	if err := world.matches(req.Context); err != nil {
		return nil, "", notSent(err)
	}
	requestJSON, err := marshalInteractionOp(req)
	if err != nil {
		return nil, "", notSent(err)
	}
	script := buildInteractionOpScript(string(asset), string(requestJSON), req.AnchorRef)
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
		return nil, "", fmt.Errorf("evaluate interaction %s in isolated world: %w", req.Op, err)
	}
	if exception != nil {
		c.forgetInteractionWorld(world)
		return nil, "", fmt.Errorf("interaction %s rejected by isolated world: %s", req.Op, exception.Text)
	}
	if result == nil || len(result.Value) == 0 {
		c.forgetInteractionWorld(world)
		return nil, "", fmt.Errorf("interaction %s returned no response", req.Op)
	}
	var refusal struct {
		SecretFiltered bool `json:"__secret_filtered"`
	}
	if json.Unmarshal([]byte(result.Value), &refusal) == nil && refusal.SecretFiltered {
		// The page held a secret at the instant of the click: nothing was sent.
		return nil, "", fmt.Errorf("%w: %w", ErrOpNotSent, ErrSecretFiltered)
	}
	var response InteractionOpResponse
	if err := json.Unmarshal([]byte(result.Value), &response); err != nil {
		c.forgetInteractionWorld(world)
		return nil, "", fmt.Errorf("decode interaction %s response: %w", req.Op, err)
	}
	if response.SchemaVersion != "agentmaurice.interaction_dom_response/v1" ||
		response.RequestRef != req.RequestRef || response.Operation != req.Op || response.Context != req.Context {
		c.forgetInteractionWorld(world)
		return nil, "", fmt.Errorf("interaction %s response binding mismatch", req.Op)
	}
	url, _ := c.probeInteractionWorld(opCtx, world) // empty when the click left the document
	return &response, url, nil
}

// ForgetInteractionState drops every kernel world, as a connector restart or a
// session eviction would. The next call builds a fresh world.
func (c *Client) ForgetInteractionState() { c.invalidateInteractionWorlds() }

func timeoutForBudget(b InteractionBudget) time.Duration {
	return time.Duration(b.DeadlineMS+1000) * time.Millisecond
}

func marshalInteractionOp(req InteractionOpRequest) ([]byte, error) {
	payload := struct {
		SchemaVersion string `json:"schema_version"`
		InteractionOpRequest
	}{SchemaVersion: "agentmaurice.interaction_dom_request/v1", InteractionOpRequest: req}
	out, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal interaction %s request: %w", req.Op, err)
	}
	return out, nil
}

// buildInteractionOpScript keeps one kernel per isolated world. The dispatch
// callback is the only DOM write: it performs exactly the action kind the
// kernel already validated against the resolved element.
func buildInteractionOpScript(asset, requestJSON, anchorRef string) string {
	anchor, _ := json.Marshal(strings.TrimSpace(anchorRef))
	return "(()=>{const request=" + requestJSON + ";" +
		"const g=globalThis;g.__amCtx=request.context;" +
		"if(!g.__amKernel){const factory=(()=>{" + asset + ";return AgentMauriceInteractionDom;})();" +
		"g.__amKernel=factory.createDomInteraction(document,{profileAnchorRef:" + string(anchor) + ",getContext:()=>g.__amCtx," +
		// The kernel resolves within_ref to its original, still attached node.
		// Match that node only, never a descendant with the same accessible name.
		"resolveConnectorRef:(root,ref)=>request.context.scope_ref.startsWith('snapshot/legacy/scope/')&&ref==='self'&&root.nodeType===1?root:undefined," +
		"dispatchAction:(el,a)=>{const W=el.ownerDocument.defaultView;" +
		"if(a.kind==='click'){el.click();}" +
		"else if(a.kind==='type'){el.focus();el.value=a.input;el.dispatchEvent(new W.Event('input',{bubbles:true}));el.dispatchEvent(new W.Event('change',{bubbles:true}));}" +
		"else if(a.kind==='select'){el.value=a.option;el.dispatchEvent(new W.Event('change',{bubbles:true}));}" +
		"else if(a.kind==='hover'){const r=el.getBoundingClientRect();const p={bubbles:true,clientX:r.left+r.width/2,clientY:r.top+r.height/2};el.dispatchEvent(new W.PointerEvent('pointerover',p));el.dispatchEvent(new W.MouseEvent('mouseover',p));el.dispatchEvent(new W.MouseEvent('mouseenter',p));}" +
		"else if(a.kind==='press_enter'){const p={key:'Enter',code:'Enter',bubbles:true};el.dispatchEvent(new W.KeyboardEvent('keydown',p));el.dispatchEvent(new W.KeyboardEvent('keyup',p));el.closest('form')?.requestSubmit();}" +
		"else if(a.kind==='press_key'){const p={key:a.key,code:a.key.length===1?'Key'+a.key.toUpperCase():a.key,ctrlKey:a.ctrl,altKey:a.alt,shiftKey:a.shift,metaKey:a.meta,bubbles:true};el.dispatchEvent(new W.KeyboardEvent('keydown',p));el.dispatchEvent(new W.KeyboardEvent('keyup',p));}" +
		"else if(a.kind==='clear'){el.value='';el.dispatchEvent(new W.Event('input',{bubbles:true}));}" +
		"else if(a.kind==='focus'){el.focus();}}});}" +
		"if(request.op==='interact'&&" + jsSecretCheck() + "){return {__secret_filtered:true};}" +
		"return g.__amKernel.execute(request);})()"
}
