package browserauth

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// NewChromedpFactory returns the production CDP driver factory. The factory
// validates loopback before opening a remote allocator and exposes only the
// privileged login operations from Driver.
func NewChromedpFactory() DriverFactory {
	return chromedpFactory{}
}

type chromedpFactory struct{}

func (chromedpFactory) Open(_ context.Context, endpoint string) (Driver, error) {
	if err := ValidateLoopbackCDPEndpoint(endpoint); err != nil {
		return nil, ErrCDPNotLoopback
	}
	allocator, allocatorCancel := chromedp.NewRemoteAllocator(context.Background(), endpoint)
	browserCtx, browserCancel := chromedp.NewContext(allocator)
	driver := &chromedpDriver{ctx: browserCtx, browserCancel: browserCancel, allocatorCancel: allocatorCancel}
	if err := chromedp.Run(browserCtx); err != nil {
		_ = driver.Close()
		return nil, err
	}
	return driver, nil
}

type chromedpDriver struct {
	ctx             context.Context
	browserCancel   context.CancelFunc
	allocatorCancel context.CancelFunc
	guardMu         sync.Mutex
	guardOrigin     string
	guardEnabled    bool
}

func (d *chromedpDriver) Navigate(ctx context.Context, target string) error {
	actionCtx, cancel := d.actionContext(ctx)
	defer cancel()
	return chromedp.Run(actionCtx, chromedp.Navigate(target))
}

func (d *chromedpDriver) CurrentDocument(ctx context.Context) (Document, error) {
	var origin string
	actionCtx, cancel := d.actionContext(ctx)
	defer cancel()
	err := chromedp.Run(actionCtx, chromedp.Evaluate(`location.origin`, &origin))
	if err != nil {
		return Document{}, err
	}
	return Document{Origin: origin}, nil
}

func (d *chromedpDriver) Fill(ctx context.Context, selector, value string) error {
	actionCtx, cancel := d.actionContext(ctx)
	defer cancel()
	return chromedp.Run(actionCtx, chromedp.WaitVisible(selector), chromedp.Focus(selector), chromedp.Clear(selector), chromedp.SendKeys(selector, value))
}

func (d *chromedpDriver) Click(ctx context.Context, selector string) error {
	actionCtx, cancel := d.actionContext(ctx)
	defer cancel()
	return chromedp.Run(actionCtx, chromedp.WaitVisible(selector), chromedp.Click(selector))
}

// GuardOrigin pauses every Document request, including iframe documents, and
// continues it only when its HTTPS origin exactly matches the trusted recipe.
// The guard is installed before Navigate and therefore blocks redirects before
// any credential is injected into the document.
func (d *chromedpDriver) GuardOrigin(ctx context.Context, expected string) error {
	canonical, err := normalizeHTTPSOrigin(expected)
	if err != nil {
		return ErrOriginRefused
	}
	d.guardMu.Lock()
	defer d.guardMu.Unlock()
	if d.guardEnabled {
		if d.guardOrigin != canonical {
			return ErrOriginRefused
		}
		return nil
	}
	d.guardOrigin = canonical
	chromedp.ListenTarget(d.ctx, func(event any) {
		paused, ok := event.(*fetch.EventRequestPaused)
		if !ok || paused == nil || paused.Request == nil {
			return
		}
		browserCtx := d.ctx
		// ListenTarget invokes callbacks synchronously on the reader goroutine;
		// issuing the Fetch command inline would deadlock the paused request.
		go func() {
			actionCtx, cancel := context.WithTimeout(browserCtx, 5*time.Second)
			defer cancel()
			if paused.ResourceType == network.ResourceTypeDocument && !sameDocumentOrigin(paused.Request.URL, canonical) {
				_ = chromedp.Run(actionCtx, fetch.FailRequest(paused.RequestID, network.ErrorReasonBlockedByClient))
				return
			}
			_ = chromedp.Run(actionCtx, fetch.ContinueRequest(paused.RequestID))
		}()
	})
	actionCtx, cancel := d.actionContext(ctx)
	defer cancel()
	if err := chromedp.Run(actionCtx, fetch.Enable().WithPatterns([]*fetch.RequestPattern{{
		URLPattern:   "*",
		ResourceType: network.ResourceTypeDocument,
		RequestStage: fetch.RequestStageRequest,
	}})); err != nil {
		d.guardOrigin = ""
		return err
	}
	d.guardEnabled = true
	return nil
}

func (d *chromedpDriver) WaitForAny(ctx context.Context, selectors ...string) (string, error) {
	if len(selectors) == 0 {
		return "", fmt.Errorf("no selectors")
	}
	check := func(checkCtx context.Context) (string, error) {
		for _, selector := range selectors {
			visible, err := d.selectorVisible(checkCtx, selector)
			if err != nil {
				continue
			}
			if visible {
				return selector, nil
			}
		}
		return "", nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if selector, err := check(ctx); err != nil {
			return "", err
		} else if selector != "" {
			return selector, nil
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

func (d *chromedpDriver) selectorVisible(ctx context.Context, selector string) (bool, error) {
	var visible bool
	actionCtx, cancel := d.actionContext(ctx)
	defer cancel()
	err := chromedp.Run(actionCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
  const element = document.querySelector(%q);
  if (!element) return false;
  const style = window.getComputedStyle(element);
  return style.display !== "none" && style.visibility !== "hidden" && element.getClientRects().length > 0;
})()`, selector), &visible))
	return visible, err
}

func (d *chromedpDriver) Clear(ctx context.Context, selector string) error {
	actionCtx, cancel := d.actionContext(ctx)
	defer cancel()
	return chromedp.Run(actionCtx, chromedp.Clear(selector))
}

func (d *chromedpDriver) Close() error {
	if d.ctx != nil && d.guardEnabled {
		actionCtx, cancel := context.WithTimeout(d.ctx, 2*time.Second)
		_ = chromedp.Run(actionCtx, fetch.Disable())
		cancel()
	}
	if d.browserCancel != nil {
		d.browserCancel()
	}
	if d.allocatorCancel != nil {
		d.allocatorCancel()
	}
	d.ctx = nil
	d.browserCancel = nil
	d.allocatorCancel = nil
	d.guardOrigin = ""
	d.guardEnabled = false
	return nil
}

func (d *chromedpDriver) actionContext(requestCtx context.Context) (context.Context, context.CancelFunc) {
	if d.ctx == nil {
		if requestCtx == nil {
			return context.Background(), func() {}
		}
		return requestCtx, func() {}
	}
	if requestCtx == nil {
		return context.WithCancel(d.ctx)
	}
	var actionCtx context.Context
	var cancel context.CancelFunc
	if deadline, ok := requestCtx.Deadline(); ok {
		actionCtx, cancel = context.WithDeadline(d.ctx, deadline)
	} else {
		actionCtx, cancel = context.WithCancel(d.ctx)
	}
	stop := context.AfterFunc(requestCtx, cancel)
	return actionCtx, func() { stop(); cancel() }
}

func sameDocumentOrigin(rawURL, expected string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	return originOf(u) == expected
}
