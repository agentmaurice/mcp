//go:build e2e

package business

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestE2ENavigationGuardOnRealChrome(t *testing.T) {
	endpoint := startChrome(t)
	var extHits atomic.Int64
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<h1 id=ext>external</h1>`)
	}))
	defer ext.Close()

	mux := http.NewServeMux()
	page := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, body)
		}
	}
	mux.HandleFunc("/home", page(`<h1 id=me>welcome</h1>`))
	mux.HandleFunc("/inner", page(`<h1 id=inner>inner</h1>`))
	mux.HandleFunc("/redir", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, ext.URL+"/x", http.StatusFound) })
	mux.HandleFunc("/nav", page(fmt.Sprintf(
		`<a id=ext href="%s/x">ext</a><a id=redir href="/redir">redir</a><a id=inner href="/inner">inner</a>`+
			`<button id=pop onclick="window.open('%s/pop')">pop</button><a id=blank target=_blank href="%s/blank">blank</a>`,
		ext.URL, ext.URL, ext.URL)))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := &config.BrowserConfig{
		CDPEndpoint: endpoint, Headless: true, DefaultTimeout: 20 * time.Second, NavigationTimeout: 30 * time.Second,
		WindowWidth: 1024, WindowHeight: 768, PoolMode: "single", PoolSize: 1,
		SessionIdleTTL: 10 * time.Minute, AcquireTimeout: 5 * time.Second, MaxQueueDepth: 8, SelectionPolicy: "least_loaded",
	}
	m := NewBrowserManager(cfg, zap.NewNop())
	defer m.client.Disconnect()
	store, err := profile.NewSealedStore(t.TempDir(), []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	m.EnableProfiles(store, profile.Options{WaitTimeout: 5 * time.Second})
	ctx := context.Background()

	// The check page shows #me to everyone here: the guard, not the login, is
	// under test, so the configuration check is bypassed by sealing the recipe
	// the way a held session would carry it.
	ref, _ := profile.Ref("alice", "site")
	if err := store.SaveState(ref, &profile.State{Version: 1, Spec: profile.Spec{
		Check: profile.CheckSpec{URL: srv.URL + "/home", LoggedInSelector: "#me"}},
		SavedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	rc, err := m.Profiles().Restore(ctx, ref)
	if err != nil || rc.State != profile.StateConnected {
		t.Fatalf("restore: %+v %v", rc, err)
	}
	c := m.client.lookupProfile(ref)
	if c == nil {
		t.Fatal("no profile client")
	}
	back := func() {
		if _, err := c.Navigate(ctx, shared.NavigateRequest{URL: srv.URL + "/nav"}); err != nil {
			t.Fatalf("navigate /nav: %v", err)
		}
	}
	location := func() string {
		time.Sleep(1500 * time.Millisecond)
		u, _ := c.GetURL(ctx)
		return u
	}
	hits := func() int64 { return extHits.Load() }

	// Internal navigation stays accepted.
	back()
	if _, err := c.Click(ctx, shared.ClickRequest{Selector: "#inner"}); err != nil {
		t.Fatal(err)
	}
	if u := location(); u != srv.URL+"/inner" {
		t.Fatalf("internal navigation refused: %s", u)
	}

	// Click on an external link.
	back()
	_, _ = c.Click(ctx, shared.ClickRequest{Selector: "#ext"})
	if u := location(); strings.HasPrefix(u, ext.URL) || hits() != 0 {
		t.Fatalf("external click went through: %s hits=%d", u, hits())
	}

	// Server redirect to an external origin.
	back()
	_, _ = c.Click(ctx, shared.ClickRequest{Selector: "#redir"})
	if u := location(); strings.HasPrefix(u, ext.URL) || hits() != 0 {
		t.Fatalf("external redirect went through: %s hits=%d", u, hits())
	}

	// A direct navigate to the redirecting URL reports the refusal.
	_, err = c.Navigate(ctx, shared.NavigateRequest{URL: srv.URL + "/redir"})
	if err == nil || !strings.Contains(err.Error(), "navigation_origin_forbidden") || hits() != 0 {
		t.Fatalf("navigate through a redirect: err=%v hits=%d", err, hits())
	}

	// window.open and target=_blank: no tab may be left on the external site.
	port := strings.TrimPrefix(endpoint, "ws://")
	openTabs := func() []string {
		resp, err := http.Get("http://" + port + "/json/list")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var tabs []struct{ URL, Type string }
		_ = json.NewDecoder(resp.Body).Decode(&tabs)
		var urls []string
		for _, tb := range tabs {
			if tb.Type == "page" {
				urls = append(urls, tb.URL)
			}
		}
		return urls
	}
	for _, sel := range []string{"#pop", "#blank"} {
		back()
		_, _ = c.Click(ctx, shared.ClickRequest{Selector: sel})
		time.Sleep(2 * time.Second)
		for _, u := range openTabs() {
			if strings.HasPrefix(u, ext.URL) {
				t.Fatalf("%s left a tab on the external site: %s", sel, u)
			}
		}
	}
}
