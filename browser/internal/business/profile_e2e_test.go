//go:build e2e

package business

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

const e2ePassword = "e2e-pw-not-a-real-secret"

// passwordSite is a tiny site: POST /login with the right password sets a
// session cookie; /home shows #me only for a valid cookie.
type passwordSite struct {
	mu       sync.Mutex
	sessions map[string]bool
	logins   int
}

func (s *passwordSite) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_ = r.ParseForm()
			if r.Form.Get("pw") == e2ePassword {
				s.mu.Lock()
				s.logins++
				id := fmt.Sprintf("sid-%d", s.logins)
				s.sessions[id] = true
				s.mu.Unlock()
				http.SetCookie(w, &http.Cookie{Name: "sid", Value: id, Path: "/", HttpOnly: true})
			}
			http.Redirect(w, r, "/home", http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<form method=post><input id=user name=user><input id=pw name=pw type=password><button id=go type=submit>go</button></form>`)
	})
	mux.HandleFunc("/home", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		c, _ := r.Cookie("sid")
		s.mu.Lock()
		ok := c != nil && s.sessions[c.Value]
		s.mu.Unlock()
		if ok {
			fmt.Fprint(w, `<h1 id=me>welcome</h1>`)
			return
		}
		fmt.Fprint(w, `<h1 id=anon>anonymous</h1>`)
	})
	return mux
}

func startChrome(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("BROWSER_E2E_CHROME")
	if bin == "" {
		bin = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skip("no Chrome available (set BROWSER_E2E_CHROME)")
	}
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cmd := exec.Command(bin, "--headless=new", "--no-sandbox", "--disable-gpu",
		fmt.Sprintf("--remote-debugging-port=%d", port), "--user-data-dir="+t.TempDir(), "about:blank")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	for i := 0; i < 50; i++ {
		if resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port)); err == nil {
			resp.Body.Close()
			return fmt.Sprintf("ws://127.0.0.1:%d", port)
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("Chrome did not start")
	return ""
}

func TestE2EHeldSessionOnRealChrome(t *testing.T) {
	endpoint := startChrome(t)
	site := &passwordSite{sessions: map[string]bool{}}
	srv := httptest.NewServer(site.handler())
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
	owner, _ := profile.Ref("alice", "site")
	if err := store.PutCredentials("cred/site", profile.Credentials{Username: "ana", Password: e2ePassword, Origin: srv.URL, Owner: owner}); err != nil {
		t.Fatal(err)
	}
	m.EnableProfiles(store, profile.Options{WaitTimeout: 10 * time.Second, LoginCooldown: time.Millisecond})
	svc := m.Profiles()
	ctx := context.Background()

	req := func(person string) profile.OpenRequest {
		return profile.OpenRequest{
			PersonRef: person, EntityRef: "site",
			Check:         profile.CheckSpec{URL: srv.URL + "/home", LoggedInSelector: "#me"},
			Login:         &profile.LoginSpec{URL: srv.URL + "/login", UsernameSelector: "#user", PasswordSelector: "#pw", SubmitSelector: "#go"},
			CredentialRef: "cred/site",
		}
	}

	// 1. Password login from the vault credential, on an isolated context.
	a, err := svc.Open(ctx, req("alice"))
	if err != nil {
		t.Fatal(err)
	}
	if a.Route != profile.RouteVaultPassword || a.State != profile.StateConnected {
		t.Fatalf("alice: %+v", a)
	}

	// 2. Another person on the same entity gets a distinct profile and, with
	// no credential, no session: cookies are not shared.
	noCred := req("bob")
	noCred.CredentialRef, noCred.Login = "", nil
	b, err := svc.Open(ctx, noCred)
	if err != nil {
		t.Fatal(err)
	}
	if b.ProfileRef == a.ProfileRef || b.State == profile.StateConnected {
		t.Fatalf("bob shares alice's session: %+v", b)
	}
	if m.client.lookupProfile(b.ProfileRef) != nil {
		t.Fatal("open_tab_only profile kept a browser context")
	}

	// 3. Eviction then restore: the browser context is gone, the session comes
	// back from the sealed store without typing the password again.
	svc.Evict(ctx, a.ProfileRef)
	if m.client.lookupProfile(a.ProfileRef) != nil {
		t.Fatal("profile client still open after eviction")
	}
	logins := site.logins
	r, err := svc.Restore(ctx, a.ProfileRef)
	if err != nil {
		t.Fatal(err)
	}
	if r.Route != profile.RouteRestoredSession || r.State != profile.StateConnected || site.logins != logins {
		t.Fatalf("restore: %+v logins %d->%d", r, logins, site.logins)
	}

	// 4. The provider drops the session: reconnection is required, once, and
	// the vault route logs in again by itself after the cooldown (none here:
	// the first attempt succeeds).
	site.mu.Lock()
	site.sessions = map[string]bool{}
	site.mu.Unlock()
	st, err := svc.Status(ctx, a.ProfileRef)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != profile.StateConnected || st.Route != profile.RouteVaultPassword || site.logins != logins+1 {
		t.Fatalf("status after expiry: %+v", st)
	}

	// 5. Close purges the sealed state.
	if err := svc.Close(ctx, a.ProfileRef); err != nil {
		t.Fatal(err)
	}
	if st, err := store.LoadState(a.ProfileRef); err == nil && len(st.Cookies) != 0 {
		t.Fatal("cookies not purged")
	}
	if strings.Contains(fmt.Sprint(st, r, a), e2ePassword) {
		t.Fatal("receipt leaks password")
	}
}

// Exercise the private credential path without giving generic tools access to
// password inputs. A rejected submission must leave both fields untouched.
func TestE2EProfileLoginRefusalsOnRealChrome(t *testing.T) {
	ctx := context.Background()
	cfg := &config.BrowserConfig{CDPEndpoint: startChrome(t), DefaultTimeout: 5 * time.Second, NavigationTimeout: 10 * time.Second, WindowWidth: 1024, WindowHeight: 768}
	c := browser.NewIsolatedClient(cfg, zap.NewNop())
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	const form = `<form method=post><input id=user name=user><input type=password id=pw><button type=submit id=go>go</button></form>`
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	cases := map[string]string{
		"username-get":      strings.Replace(form, "method=post", "method=get", 1),
		"username-override": strings.Replace(form, "<button", "<button formmethod=get", 1),
		"ambiguous":         form + `<input type=password id=pw>`,
		"hidden":            strings.Replace(form, "id=pw", "hidden id=pw", 1),
		"plaintext":         strings.Replace(form, "type=password", "type=text", 1),
		"wrong-form":        strings.Replace(form, "<button", "</form><form method=post><button", 1),
		"external":          strings.Replace(form, "<button", "<button formaction='"+other.URL+"'", 1),
		"get":               strings.Replace(form, "method=post", "method=get", 1),
		"wrong-origin":      form,
		"invalid-selector":  form,
		"override-method":   strings.Replace(form, "<button", "<button formmethod=get", 1),
		"other-target":      strings.Replace(form, "<button", "<button formtarget=_blank", 1),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, cases[strings.TrimPrefix(r.URL.Path, "/")])
	}))
	defer srv.Close()
	if err := c.SetNavigationGuard(ctx, []string{srv.URL, other.URL}); err != nil {
		t.Fatal(err)
	}
	for name := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := c.Navigate(ctx, shared.NavigateRequest{URL: srv.URL + "/" + name}); err != nil {
				t.Fatal(err)
			}
			step := shared.ProfileLoginStep{Origin: srv.URL, UsernameSelector: "#user", Username: "ana", PasswordSelector: "#pw", Password: e2ePassword, ButtonSelector: "#go"}
			if strings.HasPrefix(name, "username-") {
				step.PasswordSelector, step.Password = "", ""
			}
			if name == "invalid-selector" {
				step.PasswordSelector = "["
			}
			if name == "wrong-origin" {
				step.Origin = other.URL
			}
			if err := c.SubmitProfileLoginStep(ctx, step); err == nil || strings.Contains(err.Error(), e2ePassword) {
				t.Fatal("unsafe login or secret in error")
			}
			result, err := c.Evaluate(ctx, shared.EvaluateRequest{Script: `String(document.querySelectorAll('input').length >= 2 && [...document.querySelectorAll('input')].every(e=>e.value===''))`})
			if err != nil || result == nil || result.Result != "true" {
				t.Fatal("rejected form was modified or unavailable")
			}
		})
	}
}
