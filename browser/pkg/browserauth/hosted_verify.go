package browserauth

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/chromedp/chromedp"
)

// VerifyPage checks a fixed native page after login in the same guarded tab.
// Arguments come from trusted native configuration, never from the model.
// Only success or a fixed error leaves the browser.
func (s *HostedSession) VerifyPage(ctx context.Context, path, selector, expectedText string) error {
	if s == nil || ctx == nil {
		return ErrInvalidRequest
	}
	relative, err := url.ParseRequestURI(path)
	if err != nil || relative.IsAbs() || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") ||
		relative.RawQuery != "" || relative.ForceQuery || strings.ContainsAny(path, "#\\") ||
		strings.TrimSpace(selector) == "" || strings.TrimSpace(expectedText) == "" || len(selector) > 256 || len(expectedText) > 256 {
		return ErrInvalidRequest
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.session.(*Session)
	if !ok || s.closed || !s.started || s.canResume {
		return ErrReconnectRequired
	}
	active, err := session.manager.lookup(session.handle, session.bindingRef)
	if err != nil {
		return ErrReconnectRequired
	}
	active.mu.Lock()
	defer active.mu.Unlock()
	if active.closed || active.status != StatusConnected || !session.manager.now().Before(active.expiresAt) {
		return ErrReconnectRequired
	}
	driver, ok := active.driver.(*chromedpDriver)
	if !ok {
		return ErrBrowserUnavailable
	}

	step, cancel := context.WithTimeout(ctx, active.recipe.StepTimeout)
	defer cancel()
	if err := driver.Navigate(step, active.recipe.Origin+path); err != nil {
		return ErrBrowserUnavailable
	}
	if err := requireOrigin(step, driver, active.recipe.Origin); err != nil {
		return ErrOriginRefused
	}
	return driver.verifyText(step, path, selector, expectedText)
}

func (d *chromedpDriver) verifyText(ctx context.Context, path, selector, text string) error {
	args, err := json.Marshal([]string{path, selector, text})
	if err != nil {
		return ErrInvalidRequest
	}
	actionCtx, cancel := d.actionContext(ctx)
	defer cancel()
	script := `(([path, selector, text]) => {
	  return location.pathname === path && Array.from(document.querySelectorAll(selector)).some(element => {
	    const style = window.getComputedStyle(element);
	    return element.getClientRects().length > 0 && style.visibility === "visible" &&
	      (element.innerText ?? "").includes(text);
	  });
	})(` + string(args) + `)`
	var visible bool
	if err := chromedp.Run(actionCtx, chromedp.Poll(script, &visible)); err != nil || !visible {
		return ErrBrowserUnavailable
	}
	return nil
}
