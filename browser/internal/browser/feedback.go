package browser

import (
	"context"
	"sync/atomic"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

// ActionEvents counts only events reported by this CDP target while the
// action runs. No console arguments, URLs, response bodies or headers escape.
type ActionEvents struct {
	cancel           context.CancelFunc
	console, network atomic.Uint32
}

func (c *Client) WatchAction() *ActionEvents {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.connected || c.ctx == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(c.ctx)
	events := &ActionEvents{cancel: cancel}
	chromedp.ListenTarget(ctx, events.observe)
	return events
}

func (a *ActionEvents) observe(event any) {
	switch e := event.(type) {
	case *runtime.EventExceptionThrown:
		a.console.Add(1)
	case *runtime.EventConsoleAPICalled:
		if e.Type == runtime.APITypeError {
			a.console.Add(1)
		}
	case *network.EventLoadingFailed:
		if !e.Canceled {
			a.network.Add(1)
		}
	case *network.EventResponseReceived:
		if e.Response != nil && e.Response.Status >= 400 {
			a.network.Add(1)
		}
	}
}

func (a *ActionEvents) Stop() {
	if a != nil && a.cancel != nil {
		a.cancel()
	}
}

func (a *ActionEvents) Report(out *shared.ActionFeedback) {
	if a == nil || out == nil {
		return
	}
	out.ConsoleErrors = a.console.Load()
	out.NetworkErrors = a.network.Load()
}
