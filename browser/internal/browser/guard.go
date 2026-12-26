package browser

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// navGuard keeps the tabs of a held profile on the sites of its entity.
type navGuard struct {
	mu        sync.Mutex
	allowed   map[string]bool
	installed bool
	popups    map[target.ID]context.CancelFunc
	blocked   atomic.Int64
}

func originOfURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// permits tells whether a document may load. Non-network pages (about:blank,
// data:, blob:) hold no remote site and stay allowed; any other scheme is not.
func (g *navGuard) permits(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "about", "data", "blob":
		return true
	case "http", "https":
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.allowed[originOfURL(raw)]
	}
	return false
}

// SetNavigationGuard makes every tab of this client refuse, before loading,
// any document navigation (main frame and iframes) to an origin outside
// origins: clicks, server redirects, window.location and new tabs included.
// The list can be changed later; the interception is installed once.
func (c *Client) SetNavigationGuard(_ context.Context, origins []string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.requireSessionLocked(); err != nil {
		return err
	}
	g := &c.guard
	g.mu.Lock()
	g.allowed = map[string]bool{}
	for _, o := range origins {
		if o != "" {
			g.allowed[strings.ToLower(o)] = true
		}
	}
	already := g.installed
	g.installed = true
	if g.popups == nil {
		g.popups = map[target.ID]context.CancelFunc{}
	}
	g.mu.Unlock()
	if already {
		return nil
	}

	chromedp.ListenTarget(c.ctx, func(ev interface{}) {
		if e, ok := ev.(*fetch.EventRequestPaused); ok {
			c.decide(c.ctx, e, nil)
		}
	})
	if err := chromedp.Run(c.ctx, fetch.Enable().WithPatterns([]*fetch.RequestPattern{
		{URLPattern: "*", ResourceType: network.ResourceTypeDocument, RequestStage: fetch.RequestStageRequest},
	})); err != nil {
		g.mu.Lock()
		g.installed = false
		g.mu.Unlock()
		return shared.ErrInternal("navigation guard", err)
	}

	mainID := target.ID("")
	if cc := chromedp.FromContext(c.ctx); cc != nil && cc.Target != nil {
		mainID = cc.Target.TargetID
	}
	ctxID := browserContextID(c.ctx)
	chromedp.ListenTarget(c.ctx, func(ev interface{}) {
		switch e := ev.(type) {
		case *target.EventTargetCreated:
			ti := e.TargetInfo
			if ti.Type == "page" && ti.TargetID != mainID && ti.BrowserContextID == ctxID {
				go c.guardPopup(ti.TargetID)
			}
		case *target.EventTargetDestroyed:
			g.mu.Lock()
			if cancel, ok := g.popups[e.TargetID]; ok {
				cancel()
				delete(g.popups, e.TargetID)
			}
			g.mu.Unlock()
		}
	})
	return nil
}

// decide continues or fails one paused document request. It never blocks the
// event loop.
func (c *Client) decide(ctx context.Context, e *fetch.EventRequestPaused, onBlock func()) {
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if c.guard.permits(e.Request.URL) {
			_ = chromedp.Run(cctx, fetch.ContinueRequest(e.RequestID))
			return
		}
		c.guard.blocked.Add(1)
		_ = chromedp.Run(cctx, fetch.FailRequest(e.RequestID, network.ErrorReasonBlockedByClient))
		if onBlock != nil {
			onBlock()
		}
	}()
}

// guardPopup applies the same rule to a tab the page opened (window.open,
// target=_blank). A tab already sitting on a forbidden site is closed, and a
// forbidden navigation in it closes it.
func (c *Client) guardPopup(id target.ID) {
	pctx, cancel := chromedp.NewContext(c.ctx, chromedp.WithTargetID(id))
	g := &c.guard
	g.mu.Lock()
	g.popups[id] = cancel
	g.mu.Unlock()
	closeIt := func() {
		_ = target.CloseTarget(id).Do(browserExecutor(c.ctx))
	}
	chromedp.ListenTarget(pctx, func(ev interface{}) {
		if e, ok := ev.(*fetch.EventRequestPaused); ok {
			c.decide(pctx, e, closeIt)
		}
	})
	if err := chromedp.Run(pctx, fetch.Enable().WithPatterns([]*fetch.RequestPattern{
		{URLPattern: "*", ResourceType: network.ResourceTypeDocument, RequestStage: fetch.RequestStageRequest},
	})); err != nil {
		closeIt()
		return
	}
	var loc string
	if err := chromedp.Run(pctx, chromedp.Location(&loc)); err != nil || !g.permits(loc) {
		closeIt()
	}
}
