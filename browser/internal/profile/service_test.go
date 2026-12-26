package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

const (
	testPassword = "pw-S3CRET-do-not-leak"
	testCookie   = "cookie-S3CRET-do-not-leak"
)

// fakeSite models a password site seen through the Driver.
type fakeSite struct {
	open            map[string]bool
	cookies         map[string][]shared.SessionCookie
	typed           map[string]string
	valid           func(shared.SessionCookie) bool
	password        string
	logins          int
	anonymousForm   bool
	landOrigin      string
	afterNextOrigin string
	filled          []string
	clicked         []string
	nextClicked     bool
	waitErr         error
	originErr       error
	guards          map[string][]string
	publicMarker    bool
}

func newFakeSite() *fakeSite {
	return &fakeSite{
		open: map[string]bool{}, cookies: map[string][]shared.SessionCookie{}, typed: map[string]string{},
		valid:    func(c shared.SessionCookie) bool { return c.Value == testCookie },
		password: testPassword,
	}
}

func (f *fakeSite) Open(_ context.Context, ref string) error { f.open[ref] = true; return nil }
func (f *fakeSite) SetNavigationGuard(_ context.Context, ref string, origins []string) error {
	if f.guards == nil {
		f.guards = map[string][]string{}
	}
	f.guards[ref] = origins
	return nil
}
func (f *fakeSite) CurrentOrigin(context.Context, string) (string, error) {
	if f.originErr != nil {
		return "", f.originErr
	}
	if f.nextClicked && f.afterNextOrigin != "" {
		return f.afterNextOrigin, nil
	}
	if f.landOrigin != "" {
		return f.landOrigin, nil
	}
	return "https://example.test", nil
}
func (f *fakeSite) IsOpen(ref string) bool { return f.open[ref] }
func (f *fakeSite) Close(_ context.Context, ref string) error {
	delete(f.open, ref)
	delete(f.cookies, ref)
	return nil
}
func (f *fakeSite) ExportCookies(_ context.Context, ref string) ([]shared.SessionCookie, error) {
	return append([]shared.SessionCookie(nil), f.cookies[ref]...), nil
}
func (f *fakeSite) ImportCookies(_ context.Context, ref string, c []shared.SessionCookie) error {
	f.cookies[ref] = append([]shared.SessionCookie(nil), c...)
	return nil
}
func (f *fakeSite) Navigate(_ context.Context, ref, url string) error {
	if !f.open[ref] {
		return errors.New("not open")
	}
	return nil
}
func (f *fakeSite) SubmitLoginStep(_ context.Context, ref string, step shared.ProfileLoginStep) error {
	if step.UsernameSelector != "" {
		f.typed[ref+step.UsernameSelector] = step.Username
		f.filled = append(f.filled, step.UsernameSelector)
	}
	if step.PasswordSelector != "" {
		f.typed[ref+step.PasswordSelector] = step.Password
		f.filled = append(f.filled, step.PasswordSelector)
	}
	sel := step.ButtonSelector
	f.clicked = append(f.clicked, sel)
	if sel == "#next" {
		f.nextClicked = true
	}
	if f.typed[ref+"#pw"] == f.password {
		f.logins++
		f.cookies[ref] = []shared.SessionCookie{{Name: "sid", Value: testCookie, Domain: "example.test", Path: "/"}}
	}
	return nil
}
func (f *fakeSite) WaitVisible(_ context.Context, ref, sel string, _ time.Duration) (bool, error) {
	if f.waitErr != nil {
		return false, f.waitErr
	}
	if f.publicMarker && sel == "#me" {
		return true, nil
	}
	if f.anonymousForm {
		// The login form is shown again and carries the marker too.
		return sel == "#me" || sel == "#pw", nil
	}
	if sel == "#pw" {
		// A two-step form shows the password field once next was clicked.
		return f.nextClicked && len(f.cookies[ref]) == 0, nil
	}
	for _, c := range f.cookies[ref] {
		if f.valid(c) {
			return true, nil
		}
	}
	return false, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestService(t *testing.T) (*Service, *fakeSite, *SealedStore, *clock, *observer.ObservedLogs, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewSealedStore(dir, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	site := newFakeSite()
	clk := &clock{t: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}
	core, logs := observer.New(zap.DebugLevel)
	svc := NewService(store, site, Options{MaxAge: 48 * time.Hour, LoginCooldown: 10 * time.Minute, Now: clk.now}, zap.New(core))
	return svc, site, store, clk, logs, dir
}

func passwordReq(person, entity string) OpenRequest {
	return OpenRequest{
		PersonRef: person, EntityRef: entity,
		Check:         CheckSpec{URL: "https://example.test/home", LoggedInSelector: "#me"},
		Login:         &LoginSpec{URL: "https://example.test/login", UsernameSelector: "#user", PasswordSelector: "#pw", SubmitSelector: "#go"},
		CredentialRef: credRefFor(person, entity),
	}
}

func credRefFor(person, entity string) string {
	owner, _ := Ref(person, entity)
	return "cred/acme-" + fileID(owner)
}

func seedCreds(t *testing.T, s *SealedStore) {
	t.Helper()
	// Sealed for the profile of p1 on e1; the other tests' persons use their
	// own copy through seedCredsFor.
	seedCredsFor(t, s, "p1", "e1")
	for _, pe := range [][2]string{{"p2", "e1"}, {"p2", "e2"}, {"p", "e"}} {
		seedCredsFor(t, s, pe[0], pe[1])
	}
}

func seedCredsFor(t *testing.T, s *SealedStore, person, entity string) {
	t.Helper()
	owner, _ := Ref(person, entity)
	if err := s.PutCredentials("cred/acme-"+fileID(owner), Credentials{Username: "ana", Password: testPassword, Origin: "https://example.test", Owner: owner}); err != nil {
		t.Fatal(err)
	}
}

// assertNoSecret fails when a secret appears anywhere in the artefacts.
func assertNoSecret(t *testing.T, what string, b []byte) {
	t.Helper()
	for _, secret := range []string{testPassword, testCookie} {
		if bytes.Contains(b, []byte(secret)) {
			t.Fatalf("%s contains a secret", what)
		}
	}
}

func TestOpenPasswordLoginThenRestoreWithoutLogin(t *testing.T) {
	svc, site, store, _, logs, dir := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()

	r, err := svc.Open(ctx, passwordReq("p1", "e1"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Route != RouteVaultPassword || r.State != StateConnected || r.ExpiresAt == "" {
		t.Fatalf("unexpected receipt %+v", r)
	}
	if site.logins != 1 {
		t.Fatalf("logins = %d", site.logins)
	}

	// New browser (restart): the cookies are gone, the sealed state restores
	// the session without typing the password again.
	if err := site.Close(ctx, r.ProfileRef); err != nil {
		t.Fatal(err)
	}
	r2, err := svc.Open(ctx, passwordReq("p1", "e1"))
	if err != nil {
		t.Fatal(err)
	}
	if r2.Route != RouteRestoredSession || r2.State != StateConnected || site.logins != 1 {
		t.Fatalf("expected restore, got %+v logins=%d", r2, site.logins)
	}

	b1, _ := json.Marshal(r)
	b2, _ := json.Marshal(r2)
	assertNoSecret(t, "receipt", b1)
	assertNoSecret(t, "receipt", b2)
	for _, e := range logs.All() {
		assertNoSecret(t, "log", []byte(fmt.Sprint(e.Message, e.Context)))
	}
	filepath.Walk(dir, func(path string, info os.FileInfo, _ error) error {
		if info != nil && !info.IsDir() {
			raw, _ := os.ReadFile(path)
			assertNoSecret(t, "sealed file "+info.Name(), raw)
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("%s mode %v", path, info.Mode())
			}
		}
		return nil
	})
}

func TestProfilesAreIsolatedPerPersonAndEntity(t *testing.T) {
	a, _ := Ref("p1", "e1")
	b, _ := Ref("p2", "e1")
	c, _ := Ref("p1", "e2")
	d, _ := Ref("p1", "e1")
	if a == b || a == c || b == c || a != d {
		t.Fatal("profile refs must be distinct per pair and stable")
	}
	// A shifted boundary must not collide.
	x, _ := Ref("ab", "c")
	y, _ := Ref("a", "bc")
	if x == y {
		t.Fatal("collision across boundary")
	}
	if _, err := Ref("", "e"); err == nil {
		t.Fatal("empty person must be refused")
	}

	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r1, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	r2, _ := svc.Open(ctx, passwordReq("p2", "e1"))
	if r1.ProfileRef == r2.ProfileRef {
		t.Fatal("two persons share a profile")
	}
	// Closing one never touches the other.
	if err := svc.Close(ctx, r1.ProfileRef); err != nil {
		t.Fatal(err)
	}
	if len(site.cookies[r2.ProfileRef]) == 0 {
		t.Fatal("closing a profile removed another profile's session")
	}
	if _, err := store.LoadState(r2.ProfileRef); err != nil {
		t.Fatal("other profile state purged")
	}
	if st, err := store.LoadState(r1.ProfileRef); err == nil && len(st.Cookies) != 0 {
		t.Fatal("closed profile cookies must be purged")
	}
}

func TestNoCredentialsIsOpenTabOnly(t *testing.T) {
	svc, _, _, _, _, _ := newTestService(t)
	req := passwordReq("p1", "e1")
	req.CredentialRef, req.Login = "", nil
	r, err := svc.Open(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r.Route != RouteOpenTabOnly || r.State != StateOpenTabOnly {
		t.Fatalf("got %+v", r)
	}
}

func TestExpiryRequiresReconnectionThenAutoReloginOnce(t *testing.T) {
	svc, site, store, clk, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))

	// Provider invalidates the session and the vault password changes, after
	// the rest window of the first login.
	clk.t = clk.t.Add(11 * time.Minute)
	site.valid = func(shared.SessionCookie) bool { return false }
	site.password = "rotated"
	st, err := svc.Status(ctx, r.ProfileRef)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateReconnectionRequired || st.Reason != ReasonLoginFailed {
		t.Fatalf("got %+v", st)
	}
	if marker, err := store.LoadState(r.ProfileRef); err != nil || marker.Reconnect == "" || len(marker.Cookies) != 0 {
		t.Fatal("stale cookies must be replaced by a cookie-less reconnection marker")
	}
	// No second attempt within the cooldown: no lockout loop.
	logins := site.logins
	svc.Open(ctx, passwordReq("p1", "e1"))
	if site.logins != logins {
		t.Fatal("login retried during cooldown")
	}
	st, _ = svc.Open(ctx, passwordReq("p1", "e1"))
	if st.Reason != ReasonLoginCooldown {
		t.Fatalf("got %+v", st)
	}
	// After the cooldown, with the right password and a valid site, it recovers.
	clk.t = clk.t.Add(11 * time.Minute)
	site.valid = func(c shared.SessionCookie) bool { return c.Value == testCookie }
	site.password = testPassword
	st, _ = svc.Open(ctx, passwordReq("p1", "e1"))
	if st.State != StateConnected || st.Route != RouteVaultPassword {
		t.Fatalf("got %+v", st)
	}
}

func TestExpiredWithoutCredentialsReportsReconnection(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	// Re-record the spec without credentials (a session obtained elsewhere).
	st, _ := store.LoadState(r.ProfileRef)
	st.Spec.CredentialRef = ""
	store.SaveState(r.ProfileRef, st)
	site.valid = func(shared.SessionCookie) bool { return false }
	got, err := svc.Status(ctx, r.ProfileRef)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateReconnectionRequired || got.Reason != ReasonSessionExpired {
		t.Fatalf("got %+v", got)
	}
}

func TestRetentionIsBoundedAndNotExtendedByRefresh(t *testing.T) {
	svc, site, store, clk, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	first := r.ExpiresAt
	clk.t = clk.t.Add(24 * time.Hour)
	r, _ = svc.Status(ctx, r.ProfileRef)
	if r.ExpiresAt != first {
		t.Fatalf("refresh extended retention: %s -> %s", first, r.ExpiresAt)
	}
	// Past the bound the sealed state is dropped and the password route logs in again.
	clk.t = clk.t.Add(25 * time.Hour)
	site.Close(ctx, r.ProfileRef)
	r2, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	if r2.Route != RouteVaultPassword || r2.ExpiresAt == first {
		t.Fatalf("got %+v", r2)
	}
}

func TestEvictionKeepsSessionAndRestoreNeedsNoCaller(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	svc.Evict(ctx, r.ProfileRef)
	if site.open[r.ProfileRef] {
		t.Fatal("browser context must be closed on eviction")
	}
	got, err := svc.Restore(ctx, r.ProfileRef)
	if err != nil {
		t.Fatal(err)
	}
	if got.Route != RouteRestoredSession || got.State != StateConnected || site.logins != 1 {
		t.Fatalf("got %+v logins=%d", got, site.logins)
	}
	// An unknown profile is refused, never created.
	other, _ := Ref("nobody", "nothing")
	if _, err := svc.Restore(ctx, other); err == nil {
		t.Fatal("unknown profile restored")
	}
}

func TestSealedStoreTamperAndMoveAreRefused(t *testing.T) {
	_, _, store, _, _, dir := newTestService(t)
	a, _ := Ref("p1", "e1")
	b, _ := Ref("p2", "e1")
	st := &State{Version: 1, Cookies: []shared.SessionCookie{{Name: "sid", Value: testCookie}}, ExpiresAt: time.Now().Add(time.Hour)}
	if err := store.SaveState(a, st); err != nil {
		t.Fatal(err)
	}
	// A file copied to another profile does not open there.
	raw, _ := os.ReadFile(filepath.Join(dir, "state", fileID(a)+".sealed"))
	os.WriteFile(filepath.Join(dir, "state", fileID(b)+".sealed"), raw, 0o600)
	if _, err := store.LoadState(b); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatal("moved state must be refused")
	} else if strings.Contains(err.Error(), testCookie) {
		t.Fatal("error leaks secret")
	}
	// A wrong key cannot open it either.
	other, _ := NewSealedStore(dir, bytes.Repeat([]byte{9}, 32))
	if _, err := other.LoadState(a); err == nil {
		t.Fatal("wrong key opened the state")
	}
}

func TestUnavailableStoreNeverWritesClear(t *testing.T) {
	svc := NewService(nil, newFakeSite(), Options{}, nil)
	if _, err := svc.Open(context.Background(), passwordReq("p", "e")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
	if _, err := NewSealedStoreFromKeyFile(t.TempDir(), ""); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
}

func TestCredentialsNeverPrint(t *testing.T) {
	c := Credentials{Username: "u", Password: testPassword}
	for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%v %+v %#v", c, c, c)} {
		if strings.Contains(s, testPassword) {
			t.Fatal("credentials printed")
		}
	}
	ck := shared.SessionCookie{Name: "sid", Value: testCookie}
	if strings.Contains(fmt.Sprint(ck), testCookie) {
		t.Fatal("cookie printed")
	}
}

func TestValidation(t *testing.T) {
	svc, _, _, _, _, _ := newTestService(t)
	req := passwordReq("p", "e")
	req.Check.LoggedInSelector = ""
	if _, err := svc.Open(context.Background(), req); err == nil {
		t.Fatal("missing logged_in_selector accepted")
	}
	req = passwordReq("p", "e")
	req.Login = nil
	if _, err := svc.Open(context.Background(), req); err == nil {
		t.Fatal("credential_ref without login form accepted")
	}
}

func TestNULBoundaryDoesNotCollide(t *testing.T) {
	a, err := Ref("a\x00b", "c")
	if err == nil {
		t.Fatalf("NUL accepted: %s", a)
	}
	x, errX := Ref("a:1:b", "c")
	y, errY := Ref("a", "b:1:c")
	if errX != nil || errY != nil || x == y {
		t.Fatal("collision")
	}
}

func TestCredentialIsOnlyTypedOnItsOrigin(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	req := passwordReq("p1", "e1")
	req.Login.URL = "https://autre.test/login"
	r, err := svc.Open(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateReconnectionRequired || r.Reason != ReasonOriginMismatch || len(site.filled) != 0 {
		t.Fatalf("typed on a foreign origin: %+v filled=%v", r, site.filled)
	}
	req = passwordReq("p1", "e1")
	req.Check.URL = "https://autre.test/home"
	if r, _ = svc.Open(context.Background(), req); r.Reason != ReasonOriginMismatch || len(site.filled) != 0 {
		t.Fatalf("check on a foreign origin: %+v", r)
	}
	if err := store.PutCredentials("cred/x", Credentials{Password: "x", Origin: "https://a.test/path"}); err == nil {
		t.Fatal("origin with a path accepted")
	}
}

func TestAnonymousFormIsNotConnected(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	site.anonymousForm = true
	r, err := svc.Open(context.Background(), passwordReq("p1", "e1"))
	if err != nil {
		t.Fatal(err)
	}
	if r.State == StateConnected {
		t.Fatalf("anonymous form reported connected: %+v", r)
	}
}

func TestReconnectionRequiredIsDurable(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	site.valid = func(shared.SessionCookie) bool { return false }
	site.password = "rotated"
	for i := 0; i < 3; i++ {
		got, err := svc.Status(ctx, r.ProfileRef)
		if err != nil || got.State != StateReconnectionRequired {
			t.Fatalf("status %d: %+v %v", i, got, err)
		}
	}
}

func TestStatusAfterEvictionAndRouteOfTheSession(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	svc.Evict(ctx, r.ProfileRef)
	got, err := svc.Status(ctx, r.ProfileRef)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateConnected || got.Route != RouteRestoredSession || site.logins != 1 {
		t.Fatalf("got %+v logins=%d", got, site.logins)
	}
}

func TestSessionPastItsBoundIsNotServedNorExtended(t *testing.T) {
	svc, site, store, clk, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	first := r.ExpiresAt
	clk.t = clk.t.Add(49 * time.Hour)
	if err := svc.Live(ctx, r.ProfileRef); err == nil {
		t.Fatal("ordinary call served a session past its bound")
	}
	if site.open[r.ProfileRef] {
		t.Fatal("context left open past the bound")
	}
	// Status cannot push the bound: it starts a new login, a new bound.
	got, _ := svc.Status(ctx, r.ProfileRef)
	if got.State != StateConnected || got.ExpiresAt == first {
		t.Fatalf("got %+v", got)
	}
}

func TestRedirectToAnotherOriginBeforeTypingIsRefused(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	site.landOrigin = "https://evil.test"
	r, _ := svc.Open(context.Background(), passwordReq("p1", "e1"))
	if r.Reason != ReasonOriginMismatch || len(site.filled) != 0 {
		t.Fatalf("typed after a cross-origin redirect: %+v filled=%v", r, site.filled)
	}
}

func TestAutomaticLoginsAreRateLimitedEvenAfterSuccess(t *testing.T) {
	svc, site, store, clk, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	site.valid = func(shared.SessionCookie) bool { return false }
	site.logins = 0
	got, _ := svc.Status(ctx, r.ProfileRef)
	if got.Reason != ReasonLoginCooldown || site.logins != 0 {
		t.Fatalf("second login inside the window: %+v logins=%d", got, site.logins)
	}
	clk.t = clk.t.Add(11 * time.Minute)
	site.valid = func(c shared.SessionCookie) bool { return c.Value == testCookie }
	got, _ = svc.Status(ctx, r.ProfileRef)
	if got.State != StateConnected {
		t.Fatalf("after the window: %+v", got)
	}
}

func TestRenewedCookieIsSavedWhileInUseAndSweepPurgesExpired(t *testing.T) {
	svc, site, store, clk, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	site.cookies[r.ProfileRef] = []shared.SessionCookie{{Name: "sid", Value: testCookie, Domain: "example.test", Path: "/", Expires: 42}}
	clk.t = clk.t.Add(time.Minute)
	if err := svc.Live(ctx, r.ProfileRef); err != nil {
		t.Fatal(err)
	}
	st, _ := store.LoadState(r.ProfileRef)
	if len(st.Cookies) != 1 || st.Cookies[0].Expires != 42 {
		t.Fatalf("renewed cookie not saved: %+v", st.Cookies)
	}
	// Never called again: the sweep removes the cookies after the bound.
	svc.Evict(ctx, r.ProfileRef)
	clk.t = clk.t.Add(49 * time.Hour)
	svc.Sweep(ctx)
	if _, err := store.LoadState(r.ProfileRef); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired sealed state left on disk")
	}
}

func TestRestDelayAndCapSurviveARestart(t *testing.T) {
	svc, site, store, clk, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	logins := site.logins

	restart := func() *Service {
		return NewService(store, site, Options{MaxAge: 48 * time.Hour, LoginCooldown: 10 * time.Minute, Now: clk.now}, nil)
	}
	// Session lost; a new process tries to log in at once: refused.
	site.valid = func(shared.SessionCookie) bool { return false }
	site.password = "rotated"
	got, _ := restart().Status(ctx, r.ProfileRef)
	if got.Reason != ReasonLoginCooldown || site.logins != logins {
		t.Fatalf("restart reset the rest window: %+v", got)
	}
	// Window passed: one try each time, three in all, then no new try.
	for i := 0; i < 2; i++ {
		clk.t = clk.t.Add(11 * time.Minute)
		got, _ = restart().Status(ctx, r.ProfileRef)
		if got.Reason != ReasonLoginFailed {
			t.Fatalf("try %d: %+v", i, got)
		}
	}
	clk.t = clk.t.Add(11 * time.Minute)
	site.password = testPassword
	site.valid = func(c shared.SessionCookie) bool { return c.Value == testCookie }
	got, _ = restart().Status(ctx, r.ProfileRef)
	if got.State != StateReconnectionRequired || got.Reason != ReasonLoginLimit || site.logins != logins {
		t.Fatalf("cap not enforced: %+v", got)
	}
	// The window slides: after an hour from the first try, it can log in again.
	clk.t = clk.t.Add(time.Hour)
	got, _ = restart().Status(ctx, r.ProfileRef)
	if got.State != StateConnected {
		t.Fatalf("after the window: %+v", got)
	}
}

func TestCloseKeepsOnlyTheRateWindow(t *testing.T) {
	svc, _, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	if err := svc.Close(ctx, r.ProfileRef); err != nil {
		t.Fatal(err)
	}
	st, err := store.LoadState(r.ProfileRef)
	if err != nil || len(st.Cookies) != 0 || len(st.Attempts) != 1 {
		t.Fatalf("close must purge cookies and keep only the attempts: %+v %v", st, err)
	}
}

func TestOpenTabOnlyHoldsNoBrowserContext(t *testing.T) {
	svc, site, _, _, _, _ := newTestService(t)
	req := passwordReq("p1", "e1")
	req.CredentialRef, req.Login = "", nil
	r, _ := svc.Open(context.Background(), req)
	if r.State != StateOpenTabOnly || site.open[r.ProfileRef] {
		t.Fatalf("open_tab_only kept a context: %+v open=%v", r, site.open[r.ProfileRef])
	}
}

func TestRestWindowIsNeverShorterThanTheRestDelay(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewSealedStore(dir, bytes.Repeat([]byte{7}, 32))
	seedCreds(t, store)
	site := newFakeSite()
	site.password = "wrong"
	clk := &clock{t: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}
	svc := NewService(store, site, Options{LoginCooldown: 2 * time.Hour, AttemptWindow: time.Hour, Now: clk.now}, nil)
	svc.Open(context.Background(), passwordReq("p1", "e1"))
	clk.t = clk.t.Add(61 * time.Minute)
	r, _ := svc.Open(context.Background(), passwordReq("p1", "e1"))
	if r.Reason != ReasonLoginCooldown {
		t.Fatalf("rest delay cut short: %+v", r)
	}
}

func TestCheckStraddlingTheBoundDoesNotRenewIt(t *testing.T) {
	svc, _, store, clk, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	st, _ := store.LoadState(r.ProfileRef)
	bound := st.ExpiresAt
	clk.t = bound.Add(time.Second)
	if _, err := svc.persist(ctx, r.ProfileRef, st.Spec); err != nil {
		t.Fatal(err)
	}
	after, _ := store.LoadState(r.ProfileRef)
	if !after.ExpiresAt.Equal(bound) {
		t.Fatalf("bound renewed: %v -> %v", bound, after.ExpiresAt)
	}
}

func TestMarkerOutlivesItsRestWindowAndLateCheckIsNotConnected(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewSealedStore(dir, bytes.Repeat([]byte{7}, 32))
	seedCreds(t, store)
	site := newFakeSite()
	site.password = "wrong"
	clk := &clock{t: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}
	svc := NewService(store, site, Options{MaxAge: time.Minute, LoginCooldown: 15 * time.Minute, Now: clk.now}, nil)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	clk.t = clk.t.Add(2 * time.Minute)
	svc.Sweep(ctx)
	if _, err := store.LoadState(r.ProfileRef); err != nil {
		t.Fatalf("sweep cleared the rest window early: %v", err)
	}

	// A check that ends past the bound is not a connection.
	svc2, site2, store2, clk2, _, _ := newTestService(t)
	seedCreds(t, store2)
	a, _ := svc2.Open(ctx, passwordReq("p2", "e2"))
	st, _ := store2.LoadState(a.ProfileRef)
	clk2.t = st.ExpiresAt.Add(time.Second)
	site2.valid = func(c shared.SessionCookie) bool { return true }
	got, _ := svc2.Status(ctx, a.ProfileRef)
	if got.State == StateConnected && got.ExpiresAt == st.ExpiresAt.UTC().Format(time.RFC3339) {
		t.Fatalf("late check reported connected on an expired bound: %+v", got)
	}
}

type failingStore struct {
	*SealedStore
	failSave, failDelete bool
}

func (f *failingStore) SaveState(ref string, st *State) error {
	if f.failSave {
		return errors.New("disk full")
	}
	return f.SealedStore.SaveState(ref, st)
}
func (f *failingStore) DeleteState(ref string) error {
	if f.failDelete {
		return errors.New("read-only")
	}
	return f.SealedStore.DeleteState(ref)
}

func TestFailedPurgeIsNeverReportedAsClean(t *testing.T) {
	base, _ := NewSealedStore(t.TempDir(), bytes.Repeat([]byte{7}, 32))
	seedCreds(t, base)
	fs := &failingStore{SealedStore: base}
	site := newFakeSite()
	clk := &clock{t: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}
	svc := NewService(fs, site, Options{LoginCooldown: time.Minute, Now: clk.now}, nil)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	site.valid = func(shared.SessionCookie) bool { return false }
	fs.failSave, fs.failDelete = true, true
	if got, err := svc.Status(ctx, r.ProfileRef); err == nil {
		t.Fatalf("purge failure reported as outcome: %+v", got)
	}
}

func TestSweepKeepsTheRestWindowAfterASuccessfulLogin(t *testing.T) {
	store, _ := NewSealedStore(t.TempDir(), bytes.Repeat([]byte{7}, 32))
	seedCreds(t, store)
	site := newFakeSite()
	clk := &clock{t: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}
	svc := NewService(store, site, Options{MaxAge: time.Minute, LoginCooldown: 15 * time.Minute, Now: clk.now}, nil)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	clk.t = clk.t.Add(2 * time.Minute)
	svc.Sweep(ctx)
	st, err := store.LoadState(r.ProfileRef)
	if err != nil || len(st.Cookies) != 0 || len(st.Attempts) != 1 {
		t.Fatalf("sweep must drop cookies and keep the rest window: %+v %v", st, err)
	}
	site.Close(ctx, r.ProfileRef)
	got, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	if got.Reason != ReasonLoginCooldown {
		t.Fatalf("rest window cut short by the sweep: %+v", got)
	}
}

func TestAnotherPersonsCredentialIsNeverTyped(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	// B's configuration, by mistake or on purpose, names A's credential.
	req := passwordReq("p2", "e1")
	req.CredentialRef = credRefFor("p1", "e1")
	r, err := svc.Open(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r.State == StateConnected || r.Reason != ReasonOwnerMismatch || len(site.filled) != 0 {
		t.Fatalf("A's credential used for B: %+v filled=%v", r, site.filled)
	}
	if err := store.PutCredentials("cred/noowner", Credentials{Password: "x", Origin: "https://example.test"}); err == nil {
		t.Fatal("credential without owner accepted")
	}
}

func TestRedirectToAnIdentityProviderShowingTheMarkerIsNotConnected(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, _ := svc.Open(ctx, passwordReq("p1", "e1"))
	site.landOrigin = "https://idp.test" // the protected page now lands on the IdP, which shows #me too
	got, err := svc.Status(ctx, r.ProfileRef)
	if err != nil {
		t.Fatal(err)
	}
	if got.State == StateConnected {
		t.Fatalf("cross-origin landing reported connected: %+v", got)
	}
}

func TestRefRefusesNonCanonicalIdentifiers(t *testing.T) {
	// "alice" and "alice " must never be one profile nor two spellings of it.
	for _, bad := range []string{"alice ", " alice", "a b", "a|b", "a\nb", "é"} {
		if _, err := Ref(bad, "e"); err == nil {
			t.Fatalf("person %q accepted", bad)
		}
		if _, err := Ref("p", bad); err == nil {
			t.Fatalf("entity %q accepted", bad)
		}
	}
}

func TestRefVectorSharedWithTheCallingServer(t *testing.T) {
	// The calling server derives the same reference (heldsession.ProfileRef).
	got, err := Ref("alice", "crm")
	if err != nil || got != "profile:2a7d4c259556dd61cd6120b59a6929e6" {
		t.Fatalf("%s %v", got, err)
	}
}

func TestTwoStepLoginClicksNextBeforeThePassword(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCredsFor(t, store, "p1", "e1")
	req := passwordReq("p1", "e1")
	req.Login.NextSelector = "#next"
	// The password field only shows once the next button was clicked.
	rc, err := svc.Open(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if rc.State != StateConnected {
		t.Fatalf("receipt = %+v", rc)
	}
	if len(site.clicked) < 2 || site.clicked[0] != "#next" || site.clicked[1] != "#go" {
		t.Fatalf("clicks = %v: next must come before submit", site.clicked)
	}
}

func TestPasswordNotDeliveredAfterNextChangesOrigin(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	req := passwordReq("p1", "e1")
	req.Login.NextSelector = "#next"
	site.afterNextOrigin = "https://login.example.test"
	req.AllowedOrigins = []string{site.afterNextOrigin}
	r, err := svc.Open(context.Background(), req)
	if err != nil || r.Reason != ReasonOriginMismatch || len(site.filled) != 1 || site.filled[0] != req.Login.UsernameSelector || site.IsOpen(r.ProfileRef) {
		t.Fatal("login must stop before delivering the password to the second origin")
	}
}
