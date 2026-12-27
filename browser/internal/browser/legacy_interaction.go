package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

var legacyInteractionSequence atomic.Uint64

type legacyInteractionTarget struct {
	ElementRef        string          `json:"element_ref"`
	TargetFingerprint string          `json:"target_fingerprint"`
	ProfileAnchorRef  string          `json:"profile_anchor_ref"`
	Role              string          `json:"role"`
	AccessibleName    string          `json:"accessible_name"`
	Locator           json.RawMessage `json:"locator"`
	Unique            bool            `json:"unique"`
	Visible           bool            `json:"visible"`
}

type legacyInteractionMatches struct {
	Elements []legacyInteractionTarget `json:"elements"`
}

// executeLegacyInteraction preserves the public selector/ref tools while making
// their effect pass through interaction-dom. Selectors are used only to locate
// the corresponding published snapshot entry; the kernel receives a semantic
// locator and its opaque target, never caller JavaScript or a CSS selector.
func (c *Client) executeLegacyInteraction(ctx context.Context, selector string, ref *shared.SnapshotTarget, action map[string]any, clear bool, timeoutMS int) error {
	if ref != nil {
		return c.executeLegacySemanticInteraction(ctx, ref, true, action, clear, timeoutMS)
	}
	if strings.TrimSpace(selector) == "" {
		return shared.ErrValidation("selector is required")
	}
	snapshot, err := c.snapshot(ctx, shared.SnapshotRequest{Format: "json", MaxElements: 200}, false)
	if err != nil {
		return err
	}
	var element *shared.SnapshotElement
	for i := range snapshot.Elements {
		if snapshot.Elements[i].Selector == selector {
			element = &snapshot.Elements[i]
			break
		}
	}
	if element == nil {
		return shared.ErrValidationf("selector %q is not present in the current interaction snapshot. Use browser_find with the expected role and name", selector)
	}
	if semanticLocator(*element) == nil {
		return shared.ErrValidationf("selector %q has no safe interaction locator", selector)
	}
	return c.executeLegacySemanticInteraction(ctx, element.Target, false, action, clear, timeoutMS)
}

func semanticLocator(element shared.SnapshotElement) map[string]any {
	if element.TestID != "" {
		return map[string]any{"kind": "test_id", "value": element.TestID, "exact": true}
	}
	if element.Name != "" {
		return map[string]any{"kind": "label", "value": element.Name, "exact": true}
	}
	if element.Text != "" {
		return map[string]any{"kind": "text", "value": element.Text, "exact": true}
	}
	return nil
}

func (c *Client) executeLegacySemanticInteraction(ctx context.Context, ref *shared.SnapshotTarget, published bool, action map[string]any, clear bool, timeoutMS int) error {
	if ref == nil || ref.Name == "" || ref.Role == "" || ref.ElementRef == "" || ref.ObservationRef == "" {
		return shared.ErrValidation("snapshot ref has no safe interaction locator")
	}
	if timeoutMS <= 0 {
		timeoutMS = int(c.config.DefaultTimeout.Milliseconds())
	}
	if timeoutMS < 1 || timeoutMS > 30000 {
		return shared.ErrValidation("interaction timeout is outside contract bounds")
	}
	seq := legacyInteractionSequence.Add(1)
	requestRef := fmt.Sprintf("legacy/request/%d", seq)
	waitMS := timeoutMS
	if waitMS > 5000 {
		waitMS = 5000
	}
	budget := InteractionBudget{DeadlineMS: timeoutMS, WaitMS: waitMS, MaxResults: 50, MaxTextBytes: 16384}
	interactionContext, anchorRef, err := c.legacyInteractionBinding(ctx, seq)
	if err != nil {
		return err
	}
	// Keep both CSS lookups and public refs scoped to their observed node.
	// A second observation would discard its identity and make homonyms ambiguous.
	interactionContext.ScopeRef = snapshotScope(interactionContext.ScopeRef, published)
	if ref.SessionRef != interactionContext.SessionRef || ref.ScopeRef != interactionContext.ScopeRef {
		return shared.ErrValidation("snapshot ref belongs to another session or document")
	}
	interactionContext.ObservationRef = ref.ObservationRef
	query, err := json.Marshal(map[string]any{
		"locator":    map[string]any{"kind": "connector_ref", "value": "self", "exact": true},
		"within_ref": ref.ElementRef,
	})
	if err != nil {
		return err
	}
	find, _, err := c.ExecuteInteractionOp(ctx, InteractionOpRequest{
		RequestRef: requestRef + "/find", Context: interactionContext, Budget: budget,
		Op: "find", Query: query, AnchorRef: anchorRef,
	})
	if err != nil {
		return err
	}
	if find == nil || find.Status != "completed" {
		if find == nil {
			return fmt.Errorf("legacy interaction find failed: empty response")
		}
		if find.Error != nil {
			return fmt.Errorf("legacy interaction find failed: %s", find.Error.Code)
		}
		return fmt.Errorf("legacy interaction find failed: status %s", find.Status)
	}
	var matches legacyInteractionMatches
	if err := json.Unmarshal(find.Result, &matches); err != nil || len(matches.Elements) != 1 {
		if err != nil {
			return fmt.Errorf("decode legacy interaction target: %w", err)
		}
		return fmt.Errorf("legacy interaction target was not unique. Inspect browser_snapshot and choose an unambiguous ref")
	}
	match := matches.Elements[0]
	if match.Role != ref.Role || match.AccessibleName != ref.Name || !match.Unique || !match.Visible || match.ProfileAnchorRef != anchorRef {
		return shared.ErrValidation("snapshot ref no longer matches the observed element. Refresh browser_snapshot before choosing a ref")
	}
	target, err := json.Marshal(match)
	if err != nil {
		return err
	}
	if clear {
		clearRaw, _ := json.Marshal(map[string]any{"kind": "clear"})
		cleared, _, err := c.ExecuteInteractionOp(ctx, InteractionOpRequest{RequestRef: requestRef + "/clear", Context: interactionContext, Budget: budget, Op: "interact", Target: target, Action: clearRaw, AnchorRef: anchorRef})
		if err != nil {
			return err
		}
		if cleared == nil || cleared.Status != "completed" || cleared.ActionDispatch != "sent" {
			return fmt.Errorf("legacy clear was not dispatched")
		}
	}
	actionRaw, err := json.Marshal(action)
	if err != nil {
		return err
	}
	result, _, err := c.ExecuteInteractionOp(ctx, InteractionOpRequest{RequestRef: requestRef + "/interact", Context: interactionContext, Budget: budget, Op: "interact", Target: target, Action: actionRaw, AnchorRef: anchorRef})
	if err != nil {
		return err
	}
	if result == nil || result.Status != "completed" || result.ActionDispatch != "sent" {
		return fmt.Errorf("legacy interaction was not dispatched")
	}
	return nil
}

func (c *Client) legacyInteractionBinding(ctx context.Context, seq uint64) (InteractionContext, string, error) {
	url, err := c.GetURL(ctx)
	if err != nil {
		return InteractionContext{}, "", err
	}
	urlHash := sha256.Sum256([]byte(url))
	ref := hex.EncodeToString(urlHash[:])
	sessionRef := shared.SessionKeyFromContext(ctx)
	if sessionRef == "" {
		sessionRef = "legacy-session"
	}
	return InteractionContext{
		SessionRef: sessionRef, ScopeRef: "legacy/scope/" + ref[:24],
		ObservationRef: fmt.Sprintf("legacy/observation/%d", seq), RouteRef: "legacy",
		DocumentRef: "legacy/document/" + ref[:24], DocumentGeneration: 1,
		FrameRef: "top", FrameGeneration: 1,
	}, "legacy/anchor/" + ref[:24], nil
}

// Separate public refs from transient selector lookups in the same session.
func snapshotScope(scope string, published bool) string {
	if !published {
		scope += "/selector"
	}
	return "snapshot/" + scope
}

// Observe through the kernel before returning a legacy semantic catalogue.
// This keeps discovery fail-closed when the pinned asset is unavailable while
// preserving the established snapshot response shape for existing callers.
func (c *Client) observeLegacyKernel(ctx context.Context, maxResults int, publish bool) (*InteractionOpResponse, error) {
	seq := legacyInteractionSequence.Add(1)
	binding, anchor, err := c.legacyInteractionBinding(ctx, seq)
	if err != nil {
		return nil, err
	}
	deadlineMS := int(c.config.DefaultTimeout.Milliseconds())
	if deadlineMS < 1 {
		deadlineMS = 2000
	}
	budget := InteractionBudget{DeadlineMS: deadlineMS, WaitMS: 0, MaxResults: maxResults, MaxTextBytes: 16384}
	binding.ScopeRef = snapshotScope(binding.ScopeRef, publish)
	response, _, err := c.ExecuteInteractionOp(ctx, InteractionOpRequest{Op: "observe", AnchorRef: anchor, RequestRef: fmt.Sprintf("legacy/discovery/%d", seq), Context: binding, Budget: budget})
	if err != nil {
		return nil, err
	}
	if response == nil || response.Status != "completed" {
		return nil, fmt.Errorf("legacy discovery observation was not completed")
	}
	return response, nil
}
