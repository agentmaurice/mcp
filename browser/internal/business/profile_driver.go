package business

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// profileDriver drives the isolated browser clients of held profiles. It never
// goes through the shared client: a profile that has no dedicated context of
// its own cannot act.
type profileDriver struct {
	pool *browserPoolClient
	m    *BrowserManager
}

var _ profile.Driver = (*profileDriver)(nil)

func (d *profileDriver) client(ref string) (*browser.Client, error) {
	if c := d.pool.lookupProfile(ref); c != nil {
		return c, nil
	}
	return nil, shared.ErrValidation("profile is not open: call browser_profile_open")
}

func (d *profileDriver) Open(ctx context.Context, ref string) error {
	_, err := d.pool.openProfileClient(ctx, ref)
	return err
}

func (d *profileDriver) IsOpen(ref string) bool {
	c := d.pool.lookupProfile(ref)
	return c != nil && c.IsConnected()
}

func (d *profileDriver) Close(_ context.Context, ref string) error {
	d.pool.closeProfileClient(ref)
	d.m.clearSnapshotRefs(ref)
	return nil
}

func (d *profileDriver) ExportCookies(ctx context.Context, ref string) ([]shared.SessionCookie, error) {
	c, err := d.client(ref)
	if err != nil {
		return nil, err
	}
	return c.ExportCookies(ctx)
}

func (d *profileDriver) ImportCookies(ctx context.Context, ref string, cookies []shared.SessionCookie) error {
	c, err := d.client(ref)
	if err != nil {
		return err
	}
	return c.ImportCookies(ctx, cookies)
}

func (d *profileDriver) Navigate(ctx context.Context, ref, url string) error {
	c, err := d.client(ref)
	if err != nil {
		return err
	}
	_, err = c.Navigate(ctx, shared.NavigateRequest{URL: url})
	return err
}

func (d *profileDriver) SubmitLoginStep(ctx context.Context, ref string, step shared.ProfileLoginStep) error {
	c, err := d.client(ref)
	if err != nil {
		return err
	}
	return c.SubmitProfileLoginStep(ctx, step)
}

func (d *profileDriver) WaitVisible(ctx context.Context, ref, selector string, timeout time.Duration) (bool, error) {
	c, err := d.client(ref)
	if err != nil {
		return false, err
	}
	res, err := c.WaitForSelector(ctx, shared.WaitForSelectorRequest{
		Selector: selector, State: "visible", Timeout: int(timeout / time.Millisecond),
	})
	if err != nil {
		return false, err
	}
	if res != nil && res.Found {
		return true, nil
	}
	// Only a plain timeout is the answer "marker not shown". A broken
	// connection or a cancelled call is a failed check, never a lost session.
	if res != nil && !strings.Contains(res.Message, "deadline exceeded") {
		return false, shared.ErrValidation("check_failed: the page could not be inspected")
	}
	return false, nil
}

// EnableProfiles turns on held profiles with a sealed store. Without a store
// the profile tools answer "unavailable"; there is no clear-text fallback.
func (m *BrowserManager) EnableProfiles(store profile.Store, opts profile.Options) {
	driver := &profileDriver{pool: m.client, m: m}
	m.profiles = profile.NewService(store, driver, opts, m.logger)
	m.startProfileSweep()
	m.client.SetProfileHooks(
		func(ctx context.Context, ref string) error {
			rc, err := m.profiles.Restore(ctx, ref)
			if err != nil {
				return err
			}
			if rc.State != profile.StateConnected {
				// Never serve a profile that is not connected.
				m.client.closeProfileClient(ref)
				return shared.ErrValidation("session_expired: reconnection required, call browser_profile_status")
			}
			return nil
		},
		func(ref string) {
			m.profiles.Evict(context.Background(), ref)
		},
		m.profiles.Live,
	)
}

// Profiles returns the held-profile service, or nil when not enabled.
func (m *BrowserManager) Profiles() *profile.Service { return m.profiles }

func (d *profileDriver) SetNavigationGuard(ctx context.Context, ref string, origins []string) error {
	c, err := d.client(ref)
	if err != nil {
		return err
	}
	return c.SetNavigationGuard(ctx, origins)
}

func (d *profileDriver) CurrentOrigin(ctx context.Context, ref string) (string, error) {
	c, err := d.client(ref)
	if err != nil {
		return "", err
	}
	raw, err := c.GetURL(ctx)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", shared.ErrValidation("page has no origin")
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

// startProfileSweep purges sealed sessions past their bound, at start and then
// every ten minutes, until Stop.
func (m *BrowserManager) startProfileSweep() {
	m.mu.Lock()
	if m.profileSweepStop != nil {
		m.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	m.profileSweepStop = stop
	m.mu.Unlock()
	svc := m.profiles
	go func() {
		svc.Sweep(context.Background())
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				svc.Sweep(context.Background())
			case <-stop:
				return
			}
		}
	}()
}
