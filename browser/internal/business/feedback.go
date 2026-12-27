package business

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// The caller holds opMu across the action and the observation. Taking a fresh
// published snapshot before dispatch would invalidate an existing target.
func (m *BrowserManager) startFeedback(ctx context.Context, enabled bool) (*shared.SnapshotResult, *browser.ActionEvents) {
	if !enabled {
		return nil, nil
	}
	before := m.feedbackBaseline(ctx)
	watch, _ := withClientResult(m.ensureSessionContext(ctx), m.client, func(c *browser.Client) (*browser.ActionEvents, error) { return c.WatchAction(), nil })
	return before, watch
}

func (m *BrowserManager) feedbackBaseline(ctx context.Context) *shared.SnapshotResult {
	m.refsMu.RLock()
	state := m.snapshotBySess[normalizeSessionKey(m.sessionKey(ctx))]
	if state != nil && state.currentSnapshotID != "" {
		defer m.refsMu.RUnlock()
		return &shared.SnapshotResult{URL: state.currentSnapshotURL, Elements: state.snapshotElements, Truncated: state.truncated}
	}
	m.refsMu.RUnlock()
	before, _ := m.client.Snapshot(m.ensureSessionContext(ctx), shared.SnapshotRequest{MaxElements: 100})
	return before
}

// Never convert a missed observation into an action error. A retry of the
// enclosing operation would risk dispatching the same click or fill twice.
func (m *BrowserManager) observeFeedback(ctx context.Context, before *shared.SnapshotResult, sensitive []string) *shared.ActionFeedback {
	key := normalizeSessionKey(m.sessionKey(ctx))
	ctx, cancel := context.WithTimeout(m.ensureSessionContext(ctx), 1500*time.Millisecond)
	defer cancel()
	var after *shared.SnapshotResult
	var diff *shared.ActionFeedback
	for _, delay := range []time.Duration{60 * time.Millisecond, 140 * time.Millisecond, 250 * time.Millisecond} {
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		if ctx.Err() != nil {
			break
		}
		snap, err := m.client.Snapshot(ctx, shared.SnapshotRequest{MaxElements: 100})
		if err != nil || snap == nil {
			// The failed observation may itself have expired earlier kernel refs.
			after = nil
			continue
		}
		after = snap
		m.feedbackGeneration++
		for i := range after.Elements {
			// Never rebind an old @e1 to a different target through an implicit refresh.
			after.Elements[i].Ref = fmt.Sprintf("@e%d", 1000*m.feedbackGeneration+uint64(i+1))
		}
		diff = diffFeedback(before, after, sensitive)
		if diff.URLChanged || len(diff.Added) > 0 || len(diff.Removed) > 0 || before == nil {
			break
		}
	}
	if after == nil {
		m.storeSnapshotRefs(key, &shared.SnapshotResult{})
		return &shared.ActionFeedback{Status: "unavailable"}
	}
	m.storeSnapshotRefs(key, after)
	return diff
}

// A SPA can replace the current history entry when it opens a panel.
// Keep one observed destination, never a caller-provided URL. A fresh
// snapshot or another navigation expires it together with the old refs.
func (m *BrowserManager) rememberView(key, previous string) bool {
	m.refsMu.Lock()
	defer m.refsMu.Unlock()
	state := m.snapshotBySess[normalizeSessionKey(key)]
	if state == nil || shared.IsProfileSessionKey(key) {
		return false
	}
	a, err := url.Parse(previous)
	if err != nil || a.User != nil || a.Hostname() == "" || (a.Scheme != "http" && a.Scheme != "https") {
		return false
	}
	b, err := url.Parse(state.currentSnapshotURL)
	if err != nil || b.User != nil || a.Scheme != b.Scheme || a.Host != b.Host || a.EscapedPath() != b.EscapedPath() || a.RawQuery == b.RawQuery {
		return false
	}
	state.previousViewURL = previous
	return true
}

// RestoreView explicitly reopens the pre-click route. It never falls back
// to history.back(), which could leave the application.
func (m *BrowserManager) RestoreView(ctx context.Context) error {
	key := normalizeSessionKey(m.sessionKey(ctx))
	if shared.IsProfileSessionKey(key) {
		return shared.ErrValidation("view restoration is unavailable for held profiles")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.refsMu.Lock()
	var target, current string
	if state := m.snapshotBySess[key]; state != nil {
		target, current = state.previousViewURL, state.currentSnapshotURL
		state.previousViewURL = ""
	}
	m.refsMu.Unlock()
	if target == "" {
		return shared.ErrValidation("no restorable view for this session")
	}
	if !m.isRunning() || ctx.Err() != nil {
		return shared.ErrServiceUnavailable("browser-manager")
	}
	ctx = m.ensureSessionContext(ctx)
	defer m.storeSnapshotRefs(key, &shared.SnapshotResult{})
	_, err := withClientResult(ctx, m.client, func(c *browser.Client) (bool, error) {
		live, err := c.GetURL(ctx)
		if err != nil || live != current {
			return false, shared.ErrValidation("view changed since the observed click")
		}
		// The reload destroys both the panel and the original list worlds.
		// Retire both so another open/restore cycle can bind the same URLs.
		if err := c.ForgetSnapshotBinding(ctx); err != nil {
			return false, shared.ErrValidation("could not retire panel observation")
		}
		result, err := c.NavigateInteractionOnce(ctx, shared.NavigateRequest{URL: target})
		if err != nil || result == nil || result.URL != target {
			return false, shared.ErrValidation("could not confirm previous view")
		}
		if err := c.ForgetSnapshotBinding(ctx); err != nil {
			return false, shared.ErrValidation("view restored, refresh the snapshot")
		}
		return true, nil
	})
	return err
}
