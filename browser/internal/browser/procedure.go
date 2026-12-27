package browser

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// ConfirmProcedureTarget verifies a candidate from a capped observation.
// A kernel find without within_ref searches the whole document, including
// elements beyond the result cap. It fails on ambiguity or partial coverage.
// Neither the discovered target nor a fallback selector is dispatched here.
func (c *Client) ConfirmProcedureTarget(ctx context.Context, ref *shared.SnapshotTarget, label string) bool {
	if ref == nil || label == "" {
		return false
	}
	seq := legacyInteractionSequence.Add(1)
	binding, anchor, err := c.legacyInteractionBinding(ctx, seq)
	if err != nil {
		return false
	}
	binding.ScopeRef = snapshotScope(binding.ScopeRef, true)
	if ref.SessionRef != binding.SessionRef || ref.ScopeRef != binding.ScopeRef {
		return false
	}
	binding.ObservationRef = ref.ObservationRef
	// A full label can distinguish the link from its enclosing card, whose
	// accessible name also contains the link text. Never relax a full match.
	query, err := json.Marshal(map[string]any{"locator": map[string]any{"kind": "label", "value": label, "exact": label == ref.Name}})
	if err != nil {
		return false
	}
	reply, _, err := c.ExecuteInteractionOp(ctx, InteractionOpRequest{
		RequestRef: fmt.Sprintf("procedure/check/%d", seq), Op: "find", Context: binding, AnchorRef: anchor,
		Budget: InteractionBudget{DeadlineMS: 3000, MaxResults: 2, MaxTextBytes: 16384}, Query: query,
	})
	if err != nil || reply == nil || reply.Status != "completed" {
		return false
	}
	var matches legacyInteractionMatches
	if json.Unmarshal(reply.Result, &matches) != nil || len(matches.Elements) != 1 {
		return false
	}
	m := matches.Elements[0]
	return m.Unique && m.Visible && m.Role == ref.Role && m.AccessibleName == ref.Name && m.ProfileAnchorRef == anchor
}

// ProcedureSnapshot begins a new observation, never an action on a cached
// node. A full reload can reuse the list URL but destroy its isolated world.
// Retire only the current session's legacy snapshot binding for this URL.
// Signed interactions and other session keys keep their own bindings.
func (c *Client) ProcedureSnapshot(ctx context.Context) (*shared.SnapshotResult, error) {
	if err := c.ForgetSnapshotBinding(ctx); err != nil {
		return nil, err
	}
	return c.Snapshot(ctx, shared.SnapshotRequest{MaxElements: 100})
}

// ForgetSnapshotBinding retires a stale world when a previously observed
// address has been loaded as a new document.
func (c *Client) ForgetSnapshotBinding(ctx context.Context) error {
	binding, _, err := c.legacyInteractionBinding(ctx, legacyInteractionSequence.Add(1))
	if err != nil {
		return err
	}
	key := binding.SessionRef + "\x00" + snapshotScope(binding.ScopeRef, true)
	c.interactionMu.Lock()
	delete(c.interactionWorlds, key)
	delete(c.interactionWorlds, binding.SessionRef+"\x00"+snapshotScope(binding.ScopeRef, false))
	c.interactionMu.Unlock()
	return nil
}
