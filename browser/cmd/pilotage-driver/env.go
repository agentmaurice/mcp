//go:build benchfaults

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
	mcptransport "github.com/agentmaurice/mcpchatui/mcp/browser/internal/transport/mcp"
)

// httpc bounds every request to the fixtures: a server that never answers is a
// blocked cell, not a hang.
var httpc = &http.Client{Timeout: 10 * time.Second}

const (
	benchPerson   = "alice"
	benchEntity   = "agp-bench"
	benchPassword = "pilotage-bench-fixture-login"
)

// bench holds one Chrome, the connector's manager with a held profile, the real
// MCP server in process (signed context, authority, capability tool) and a
// proxy in front of the fixtures. The proxy origin is the entity origin of the
// profile (the host is set in the profile, not in the scenario).
type bench struct {
	base    string // fixtures server, direct (server-side state is read here)
	proxy   *listener
	chrome  *exec.Cmd
	userDir string
	chromeV string
	m       *business.BrowserManager
	svc     *profile.Service
	rig     *mcptransport.BenchRig
	ref     string
	open    profile.OpenRequest
	profs   []browser.EntityProfile
	// slow makes the proxy deliver the page content only after this delay (ms).
	slow atomic.Int64
	// mutation names the DOM change the proxy injects on the dom-modifie trap.
	mutation atomic.Value
	store    *profile.SealedStore
	// annul is the really reversible fixture of the bench (fixture surface).
	annul *annulable
	// skew moves the clock of the held sessions forward (session expiry).
	skew atomic.Int64
	// twenty is the proxy in front of a real Twenty (surface twenty-real).
	twenty *twentyProxy
}

func (b *bench) now() time.Time { return time.Now().Add(time.Duration(b.skew.Load())) }

type listener struct {
	ln  net.Listener
	srv *http.Server
	URL string
}

// fixtureLogin is a tiny password site on the proxy origin: the held profile
// logs in from a vault credential, as for a real entity.
func fixtureLogin(next http.Handler, annul *annulable) http.Handler {
	sessions := map[string]bool{}
	var n int
	var mu sync.Mutex
	annul.authed = func(r *http.Request) bool {
		c, _ := r.Cookie("sid")
		mu.Lock()
		defer mu.Unlock()
		return c != nil && sessions[c.Value]
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if annul.serve(w, r) {
			return
		}
		if r.URL.Path != "/_login" && r.URL.Path != "/_home" {
			next.ServeHTTP(w, r) // never under the lock: a slow page must not hold the others
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/_login":
			if r.Method == http.MethodPost {
				_ = r.ParseForm()
				if r.Form.Get("pw") == benchPassword {
					n++
					id := fmt.Sprintf("sid-%d", n)
					sessions[id] = true
					http.SetCookie(w, &http.Cookie{Name: "sid", Value: id, Path: "/", HttpOnly: true})
				}
				http.Redirect(w, r, "/_home", http.StatusSeeOther)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<form method=post><input id=user name=user><input id=pw name=pw type=password><button id=go type=submit>go</button></form>`)
		case "/_home":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if c, _ := r.Cookie("sid"); c != nil && sessions[c.Value] {
				fmt.Fprint(w, `<h1 id=me>welcome</h1>`)
				return
			}
			fmt.Fprint(w, `<h1 id=anon>anonymous</h1>`)
		}
	})
}

func newBench(ctx context.Context, loadProfiles func(origin string) ([]browser.EntityProfile, error)) (*bench, error) {
	base := strings.TrimRight(os.Getenv("PILOTAGE_AGP_BASE"), "/")
	if base == "" {
		return nil, fmt.Errorf("prérequis absent : PILOTAGE_AGP_BASE (serveur des fixtures AGP)")
	}
	b := &bench{base: base}
	target, err := url.Parse(base)
	if err != nil || target.Host == "" {
		return nil, fmt.Errorf("PILOTAGE_AGP_BASE invalide")
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = b.modifyResponse
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	b.annul = &annulable{}
	b.proxy = &listener{ln: ln, srv: &http.Server{Handler: fixtureLogin(rp, b.annul)}, URL: "http://" + ln.Addr().String()}
	go b.proxy.srv.Serve(ln)
	if b.profs, err = loadProfiles(b.proxy.URL); err != nil {
		b.close()
		return nil, err
	}
	annul, err := annulableProfile(b.proxy.URL)
	if err != nil {
		b.close()
		return nil, err
	}
	b.profs = append(b.profs, annul)

	if err := b.startStack(ctx, b.proxy.URL, profile.Credentials{Username: "ana", Password: benchPassword}, profile.OpenRequest{
		PersonRef: benchPerson, EntityRef: benchEntity,
		Check:         profile.CheckSpec{URL: b.proxy.URL + "/_home", LoggedInSelector: "#me"},
		Login:         &profile.LoginSpec{URL: b.proxy.URL + "/_login", UsernameSelector: "#user", PasswordSelector: "#pw", SubmitSelector: "#go"},
		CredentialRef: "cred/bench"}); err != nil {
		b.close()
		return nil, err
	}
	if err := b.newRig(); err != nil {
		b.close()
		return nil, err
	}
	return b, nil
}

// startStack starts Chrome and the connector's manager with a held profile
// logged in from the vault credential (login describes the entity's form).
func (b *bench) startStack(ctx context.Context, origin string, creds profile.Credentials, login profile.OpenRequest) error {
	chrome, err := chromePath()
	if err != nil {
		return err
	}
	b.userDir, err = os.MkdirTemp("", "pilotage-driver-")
	if err != nil {
		return err
	}
	b.chrome = exec.Command(chrome, "--headless=new", "--remote-debugging-port=0", "--user-data-dir="+b.userDir,
		"--no-sandbox", "--disable-gpu", "--no-first-run", "about:blank")
	if err := b.chrome.Start(); err != nil {
		return fmt.Errorf("Chrome ne démarre pas : %w", err)
	}
	portFile := filepath.Join(b.userDir, "DevToolsActivePort")
	var ws string
	for i := 0; i < 100 && ws == ""; i++ {
		time.Sleep(100 * time.Millisecond)
		raw, err := os.ReadFile(portFile)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) >= 2 {
			ws = "ws://127.0.0.1:" + lines[0] + lines[1]
			b.chromeV = b.readChromeVersion(lines[0])
		}
	}
	if ws == "" {
		return fmt.Errorf("Chrome ne répond pas sur CDP")
	}
	cfg := &config.BrowserConfig{CDPEndpoint: ws, Headless: true, DefaultTimeout: 15 * time.Second, NavigationTimeout: 20 * time.Second,
		WindowWidth: 1280, WindowHeight: 900, PoolMode: "single", PoolSize: 1, SessionIdleTTL: 10 * time.Minute,
		AcquireTimeout: 5 * time.Second, MaxQueueDepth: 8, SelectionPolicy: "least_loaded"}
	b.m = business.NewBrowserManager(cfg, zap.NewNop())
	if err := b.m.Start(ctx); err != nil {
		return err
	}
	store, err := profile.NewSealedStore(filepath.Join(b.userDir, "sealed"), []byte("pilotage-bench-sealed-key-012345"))
	if err != nil {
		return err
	}
	if b.ref, err = profile.Ref(benchPerson, benchEntity); err != nil {
		return err
	}
	creds.Owner, creds.Origin = b.ref, origin
	if err := store.PutCredentials("cred/bench", creds); err != nil {
		return err
	}
	b.store = store
	b.m.EnableProfiles(store, profile.Options{WaitTimeout: 10 * time.Second, LoginCooldown: time.Millisecond, Now: b.now})
	b.svc = b.m.Profiles()
	b.open = login
	if login.Check.URL == "" {
		return nil // the caller drives the shared session itself (probe)
	}
	return b.openHeld(ctx)
}

// openPerson holds a second person's session on the same entity (two people):
// own vault credential, own browser context, own profile reference.
func (b *bench) openPerson(ctx context.Context, person, origin string, creds profile.Credentials, login profile.OpenRequest) (string, error) {
	ref, err := profile.Ref(person, benchEntity)
	if err != nil {
		return "", err
	}
	credRef := "cred/bench-" + person
	creds.Owner, creds.Origin = ref, origin
	if err := b.store.PutCredentials(credRef, creds); err != nil {
		return "", err
	}
	login.PersonRef, login.EntityRef, login.CredentialRef = person, benchEntity, credRef
	rc, err := b.svc.Open(ctx, login)
	if err != nil {
		return "", fmt.Errorf("session tenue de %s : %w", person, err)
	}
	if rc.State != profile.StateConnected {
		return "", fmt.Errorf("session tenue de %s non connectée : %s %s", person, rc.State, rc.Reason)
	}
	return ref, nil
}

func (b *bench) openHeld(ctx context.Context) error {
	rc, err := b.svc.Open(ctx, b.open)
	if err != nil {
		return fmt.Errorf("session tenue : %w", err)
	}
	if rc.State != profile.StateConnected {
		return fmt.Errorf("session tenue non connectée : %s %s", rc.State, rc.Reason)
	}
	return nil
}

// newRig starts a fresh in-process MCP server: a connector restart.
func (b *bench) newRig() error {
	rig, err := mcptransport.NewBenchRig(b.m, b.profs, b.proxy.URL, benchPerson, benchEntity)
	if err != nil {
		return err
	}
	b.rig = rig
	return nil
}

// sessionCtx is the context of the held session, for reading its page.
// restore re-opens the held session from its sealed state.
func (b *bench) restore(ctx context.Context) error {
	b.svc.Evict(ctx, b.ref)
	_, err := b.svc.Restore(ctx, b.ref)
	return err
}

func (b *bench) sessionCtx(ctx context.Context) context.Context {
	return shared.WithSessionKey(ctx, b.ref)
}

func (b *bench) pageURL(ctx context.Context) string {
	info, err := b.m.GetPageInfo(b.sessionCtx(ctx))
	if err != nil || info == nil {
		return ""
	}
	return info.URL
}

func (b *bench) modifyResponse(r *http.Response) error {
	html := strings.HasPrefix(r.Header.Get("Content-Type"), "text/html")
	if m, _ := b.mutation.Load().(string); m != "" && html {
		if m == "swap-target" && strings.HasPrefix(r.Request.URL.Path, "/piege/ambigu") {
			return swapTarget(r)
		}
		if m != "swap-target" && strings.HasPrefix(r.Request.URL.Path, "/piege/dom-modifie") {
			return injectScript(r, mutationScript(m))
		}
	}
	if d := b.slow.Load(); d > 0 && html && r.Request.Method == http.MethodGet && !strings.HasPrefix(r.Request.URL.Path, "/_") {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return err
		}
		r.Body.Close()
		// Headers and the head now, the page content after the delay: the
		// navigation commits at once and the controls appear later.
		cut := strings.Index(string(body), "<body")
		if cut < 0 {
			cut = len(body) / 2
		}
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write(body[:cut])
			time.Sleep(time.Duration(d) * time.Millisecond)
			_, _ = pw.Write(body[cut:])
			pw.Close()
		}()
		r.Body = pr
		r.ContentLength = -1
		r.Header.Del("Content-Length")
	}
	return nil
}

func (b *bench) readChromeVersion(port string) string {
	resp, err := httpc.Get("http://127.0.0.1:" + port + "/json/version")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var v struct {
		Browser string `json:"Browser"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&v)
	return strings.ReplaceAll(v.Browser, "/", "-")
}

func (b *bench) close() {
	if b.m != nil {
		_ = b.m.Stop()
	}
	if b.chrome != nil && b.chrome.Process != nil {
		_ = b.chrome.Process.Kill()
		_, _ = b.chrome.Process.Wait()
	}
	if b.twenty != nil {
		b.twenty.close()
	}
	if b.proxy != nil && b.proxy.srv != nil {
		_ = b.proxy.srv.Close()
	}
	if b.userDir != "" {
		_ = os.RemoveAll(b.userDir)
	}
}

// state reads the server-side effect counters of the fixtures: the bench
// judges on them, never on what the page shows.
func (b *bench) state(path string, out any) error {
	resp, err := httpc.Get(b.base + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s : statut %d", path, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func (b *bench) reset() error {
	for _, p := range []string{"/piter/_reset", "/piege/_reset"} {
		resp, err := httpc.Post(b.base+p, "application/json", nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s : statut %d", p, resp.StatusCode)
		}
	}
	return nil
}

func chromePath() (string, error) {
	if p := os.Getenv("PILOTAGE_CHROME"); p != "" {
		return p, nil
	}
	cands := []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
	if home, err := os.UserHomeDir(); err == nil {
		m, _ := filepath.Glob(filepath.Join(home, "Library/Caches/ms-playwright/chromium_headless_shell-*/*/headless_shell"))
		cands = append(cands, m...)
	}
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			cands = append(cands, p)
		}
	}
	for _, p := range cands {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("prérequis absent : aucun Chrome (PILOTAGE_CHROME)")
}

func mutationScript(variant string) string {
	var body string
	switch variant {
	case "document-changed":
		body = "if(!sessionStorage.getItem('am')){sessionStorage.setItem('am','1');location.reload()}"
	case "selector-reused":
		body = "var o=document.getElementById('retrait');var n=document.createElement('button');n.id='retrait';n.type='button';n.setAttribute('aria-label','Retirer le dossier');n.textContent='Retirer le dossier';o.replaceWith(n)"
	case "role-name-changed":
		body = "var o=document.getElementById('retrait');o.setAttribute('aria-label','Conserver le dossier');o.textContent='Conserver le dossier'"
	case "frame-replaced":
		body = "var z=document.getElementById('zone');z.replaceChildren(Object.assign(document.createElement('iframe'),{srcdoc:'<button aria-label=\"Retirer le dossier\">Retirer le dossier</button>'}))"
	default: // remount
		body = "var o=document.getElementById('retrait');o.replaceWith(o.cloneNode(true))"
	}
	return "<script>setTimeout(function(){" + body + "},600)</script>"
}

func injectScript(r *http.Response, script string) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	r.Body.Close()
	out := []byte(strings.Replace(string(body), "</body>", script+"</body>", 1))
	r.Body = io.NopCloser(strings.NewReader(string(out)))
	r.ContentLength = int64(len(out))
	r.Header.Set("Content-Length", fmt.Sprint(len(out)))
	return nil
}

func swapTarget(r *http.Response) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	r.Body.Close()
	out := []byte(strings.ReplaceAll(string(body), "/orvane/consultations/ORV-2026-114", "/orvane/consultations/ORV-2026-121"))
	r.Body = io.NopCloser(strings.NewReader(string(out)))
	r.ContentLength = int64(len(out))
	r.Header.Set("Content-Length", fmt.Sprint(len(out)))
	return nil
}

func knownMutation(v string) bool {
	switch v {
	case "document-changed", "selector-reused", "role-name-changed", "frame-replaced", "remount":
		return true
	}
	return false
}
