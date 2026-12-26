package browser

import (
	"context"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// browserContextID is the dedicated browser context of an isolated client.
func browserContextID(ctx context.Context) cdp.BrowserContextID {
	if c := chromedp.FromContext(ctx); c != nil {
		return c.BrowserContextID
	}
	return ""
}

// browserExecutor runs a command on the browser target: the storage domain
// takes a browserContextId only there.
func browserExecutor(ctx context.Context) context.Context {
	if c := chromedp.FromContext(ctx); c != nil && c.Browser != nil {
		return cdp.WithExecutor(ctx, c.Browser)
	}
	return ctx
}

// ExportCookies returns every cookie of this client's browser context. The
// result is secret material for the sealed store only.
func (c *Client) ExportCookies(ctx context.Context) ([]shared.SessionCookie, error) {
	var out []shared.SessionCookie
	err := c.runWithRetry(ctx, c.config.DefaultTimeout, "export_cookies", func(opCtx context.Context) error {
		return chromedp.Run(opCtx, chromedp.ActionFunc(func(ctx context.Context) error {
			cookies, err := storage.GetCookies().WithBrowserContextID(browserContextID(ctx)).Do(browserExecutor(ctx))
			if err != nil {
				return err
			}
			out = out[:0]
			for _, ck := range cookies {
				out = append(out, shared.SessionCookie{
					Name: ck.Name, Value: ck.Value, Domain: ck.Domain, Path: ck.Path,
					Expires: ck.Expires, HTTPOnly: ck.HTTPOnly, Secure: ck.Secure,
					SameSite: string(ck.SameSite),
				})
			}
			return nil
		}))
	})
	return out, err
}

// ImportCookies installs cookies in this client's browser context.
func (c *Client) ImportCookies(ctx context.Context, cookies []shared.SessionCookie) error {
	if len(cookies) == 0 {
		return nil
	}
	return c.runWithRetry(ctx, c.config.DefaultTimeout, "import_cookies", func(opCtx context.Context) error {
		return chromedp.Run(opCtx, chromedp.ActionFunc(func(ctx context.Context) error {
			params := make([]*network.CookieParam, 0, len(cookies))
			for _, ck := range cookies {
				p := &network.CookieParam{
					Name: ck.Name, Value: ck.Value, Domain: ck.Domain, Path: ck.Path,
					HTTPOnly: ck.HTTPOnly, Secure: ck.Secure,
					SameSite: network.CookieSameSite(ck.SameSite),
				}
				if ck.Expires > 0 {
					exp := cdp.TimeSinceEpoch(timeFromEpoch(ck.Expires))
					p.Expires = &exp
				}
				params = append(params, p)
			}
			return storage.SetCookies(params).WithBrowserContextID(browserContextID(ctx)).Do(browserExecutor(ctx))
		}))
	})
}

func timeFromEpoch(sec float64) time.Time {
	whole := int64(sec)
	return time.Unix(whole, int64((sec-float64(whole))*1e9))
}
