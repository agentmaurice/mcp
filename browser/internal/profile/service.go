package profile

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// Routes name how the session was obtained (HOME-SI-01, HOME-SI-03).
const (
	RouteRestoredSession = "restored_session"
	RouteVaultPassword   = "vault_credentials"
	RouteOpenTabOnly     = "open_tab_only"
)

// States of a held session.
const (
	StateConnected            = "connected"
	StateReconnectionRequired = "reconnection_required"
	StateOpenTabOnly          = "open_tab_only"
	// StateUnknown: the check itself failed (browser or network error). The
	// session is kept as it is and the check is tried again later.
	StateUnknown = "unknown"
)

// Stable reasons. They never carry page content or secret material.
const (
	ReasonNoCredentials      = "no_credentials"
	ReasonSessionExpired     = "session_expired"
	ReasonLoginFailed        = "login_failed"
	ReasonLoginCooldown      = "login_cooldown"
	ReasonCredentialsMissing = "credentials_unavailable"
	ReasonOriginMismatch     = "credential_origin_mismatch"
	ReasonLoginLimit         = "login_limit"
	ReasonOwnerMismatch      = "credential_owner_mismatch"
	ReasonCheckFailed        = "check_failed"
)

// Driver is the browser side of a held profile. Every call addresses one
// profile reference and one isolated browser context.
type Driver interface {
	Open(ctx context.Context, ref string) error
	IsOpen(ref string) bool
	Close(ctx context.Context, ref string) error
	ExportCookies(ctx context.Context, ref string) ([]shared.SessionCookie, error)
	ImportCookies(ctx context.Context, ref string, cookies []shared.SessionCookie) error
	Navigate(ctx context.Context, ref, url string) error
	SubmitLoginStep(ctx context.Context, ref string, step shared.ProfileLoginStep) error
	WaitVisible(ctx context.Context, ref, selector string, timeout time.Duration) (bool, error)
	// SetNavigationGuard makes the profile's tabs refuse, before loading, any
	// document navigation to an origin outside the list. It covers clicks,
	// server redirects, scripts and new tabs.
	SetNavigationGuard(ctx context.Context, ref string, origins []string) error
	// CurrentOrigin is scheme://host[:port] of the page now loaded.
	CurrentOrigin(ctx context.Context, ref string) (string, error)
}

// Options bounds the service.
type Options struct {
	// MaxAge bounds how long a sealed session is kept (HOME-SI-09). Displayed
	// in every receipt.
	MaxAge time.Duration
	// LoginCooldown refuses a new automatic login after a failed one, so a
	// wrong password or a challenge never turns into a lockout loop.
	LoginCooldown time.Duration
	// WaitTimeout bounds each wait for the logged-in marker.
	WaitTimeout time.Duration
	// MaxAttempts caps the automatic logins per AttemptWindow; beyond it the
	// entity stays in reconnection_required with no new try.
	MaxAttempts   int
	AttemptWindow time.Duration
	// SaveInterval bounds how long a renewed cookie can stay unsaved while the
	// profile is in use.
	SaveInterval time.Duration
	Now          func() time.Time
}

// attemptWindow is never shorter than the rest delay.
func (o Options) attemptWindow() time.Duration {
	if o.LoginCooldown > o.AttemptWindow {
		return o.LoginCooldown
	}
	return o.AttemptWindow
}

func (o Options) withDefaults() Options {
	if o.MaxAge <= 0 {
		o.MaxAge = 7 * 24 * time.Hour
	}
	if o.LoginCooldown <= 0 {
		o.LoginCooldown = 15 * time.Minute
	}
	if o.WaitTimeout <= 0 {
		o.WaitTimeout = 15 * time.Second
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.AttemptWindow <= 0 {
		o.AttemptWindow = time.Hour
	}
	if o.SaveInterval <= 0 {
		o.SaveInterval = 30 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// OpenRequest opens or restores the held session of a person on an entity.
type OpenRequest struct {
	PersonRef     string
	EntityRef     string
	Check         CheckSpec
	Login         *LoginSpec
	CredentialRef string
	// AllowedOrigins declares the identity-provider origins a navigation of
	// this profile may reach besides the entity's own.
	AllowedOrigins []string
}

// Receipt reports a held session. It names the route and carries no secret.
type Receipt struct {
	ProfileRef string `json:"profile_ref"`
	Route      string `json:"route"`
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	// ExpiresAt is the bounded retention of the sealed session (HOME-SI-09).
	ExpiresAt string `json:"expires_at,omitempty"`
}

// Service holds sessions for people on entities.
type Service struct {
	store  Store
	driver Driver
	opts   Options
	logger *zap.Logger

	mu        sync.Mutex
	locks     map[string]*sync.Mutex
	lastSaved map[string]time.Time
}

// NewService builds a service. store may be nil: every operation then fails
// with ErrUnavailable and nothing is ever written in clear.
func NewService(store Store, driver Driver, opts Options, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{
		store:     store,
		driver:    driver,
		opts:      opts.withDefaults(),
		logger:    logger.Named("profile"),
		locks:     map[string]*sync.Mutex{},
		lastSaved: map[string]time.Time{},
	}
}

func (s *Service) lock(ref string) func() {
	s.mu.Lock()
	l := s.locks[ref]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[ref] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func validateSpec(spec Spec) error {
	if strings.TrimSpace(spec.Check.URL) == "" || strings.TrimSpace(spec.Check.LoggedInSelector) == "" {
		return shared.ErrValidation("check.url and check.logged_in_selector are required")
	}
	if spec.CredentialRef != "" {
		l := spec.Login
		if l == nil || strings.TrimSpace(l.URL) == "" || strings.TrimSpace(l.PasswordSelector) == "" || strings.TrimSpace(l.SubmitSelector) == "" {
			return shared.ErrValidation("login.url, login.password_selector and login.submit_selector are required with credential_ref")
		}
	}
	for _, o := range spec.AllowedOrigins {
		if originOf(o) == "" || originOf(o) != strings.ToLower(strings.TrimRight(strings.TrimSpace(o), "/")) {
			return shared.ErrValidation("allowed_origins entries must be origins (scheme://host[:port])")
		}
	}
	if originOf(spec.Check.URL) == "" {
		return shared.ErrValidation("check.url must be an absolute URL")
	}
	return nil
}

// Open restores the session from the sealed state, else logs in with vault
// credentials, else reports that only an open tab can serve the entity.
func (s *Service) Open(ctx context.Context, req OpenRequest) (*Receipt, error) {
	if s.store == nil {
		return nil, ErrUnavailable
	}
	ref, err := Ref(req.PersonRef, req.EntityRef)
	if err != nil {
		return nil, err
	}
	spec := Spec{Check: req.Check, Login: req.Login, CredentialRef: strings.TrimSpace(req.CredentialRef), AllowedOrigins: req.AllowedOrigins}
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	defer s.lock(ref)()
	// A new configuration is first tried in a blank context: a marker that is
	// visible without any session proves nothing, so the configuration is
	// refused before it is sealed.
	if st, err := s.store.LoadState(ref); err != nil || !sameSpec(st.Spec, spec) {
		if err := s.probeBlank(ctx, ref, spec); err != nil {
			return nil, err
		}
	}
	return s.connect(ctx, ref, spec)
}

// allowedOrigins is the entity's origin and its declared identity providers.
func allowedOrigins(spec Spec) []string {
	out := []string{originOf(spec.Check.URL)}
	for _, o := range spec.AllowedOrigins {
		out = append(out, originOf(o))
	}
	return out
}

func sameSpec(a, b Spec) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// probeBlank opens check_url with no cookie at all, in a throwaway context.
func (s *Service) probeBlank(ctx context.Context, ref string, spec Spec) error {
	probe := ref + "~probe"
	if err := s.driver.Open(ctx, probe); err != nil {
		return err
	}
	defer func() { _ = s.driver.Close(ctx, probe) }()
	if err := s.driver.Navigate(ctx, probe, spec.Check.URL); err != nil {
		return err
	}
	if origin, err := s.driver.CurrentOrigin(ctx, probe); err != nil || origin != originOf(spec.Check.URL) {
		// Sent elsewhere without a session: the marker cannot be seen on the
		// entity's own origin, which is what the check will later require.
		return nil
	}
	wait := s.opts.WaitTimeout
	if wait > 1500*time.Millisecond {
		wait = 1500 * time.Millisecond
	}
	visible, err := s.markerVisibleWithin(ctx, probe, spec, wait)
	if err != nil {
		return err
	}
	if visible {
		return shared.ErrValidation("marker_visible_without_session: logged_in_selector is visible with no session, so it cannot prove a connection")
	}
	return nil
}

// AllowNavigation refuses a navigation of a held profile to an origin other
// than the entity's own or one declared for its identity provider. It runs
// before anything is loaded.
func (s *Service) AllowNavigation(ref, rawURL string) error {
	if s.store == nil {
		return ErrUnavailable
	}
	st, err := s.store.LoadState(ref)
	if err != nil {
		return shared.ErrValidation("navigation_origin_forbidden: no entity is bound to this profile")
	}
	target := originOf(rawURL)
	if target == "" {
		return shared.ErrValidation("navigation_origin_forbidden: only absolute http(s) URLs are allowed on a held profile")
	}
	if target == originOf(st.Spec.Check.URL) {
		return nil
	}
	for _, o := range st.Spec.AllowedOrigins {
		if target == originOf(o) {
			return nil
		}
	}
	return shared.ErrValidation("navigation_origin_forbidden: this profile may only navigate on the entity's own site")
}

// Restore reopens an evicted or restarted profile from its sealed state alone
// (HOME-SI-09). The recipe is read from the sealed state.
func (s *Service) Restore(ctx context.Context, ref string) (*Receipt, error) {
	if s.store == nil {
		return nil, ErrUnavailable
	}
	defer s.lock(ref)()
	st, err := s.store.LoadState(ref)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, shared.ErrNotFound("profile")
		}
		return nil, err
	}
	return s.connect(ctx, ref, st.Spec)
}

// connect runs with the profile lock held.
func (s *Service) connect(ctx context.Context, ref string, spec Spec) (*Receipt, error) {
	if err := s.driver.Open(ctx, ref); err != nil {
		return nil, err
	}
	// Every navigation of the profile, whoever starts it (a click, a redirect,
	// a script, a new tab), stays on the entity's site and its declared
	// identity providers.
	if err := s.driver.SetNavigationGuard(ctx, ref, allowedOrigins(spec)); err != nil {
		_ = s.driver.Close(ctx, ref)
		return nil, err
	}
	hadState := false
	st, err := s.store.LoadState(ref)
	switch {
	case err == nil:
		hadState = true
		if st.Reconnect != "" || !s.opts.Now().Before(st.ExpiresAt) {
			// Lost or past its bound: nothing to restore, a proof is needed.
			st = nil
		}
	case errors.Is(err, ErrNotFound):
		st = nil
	default:
		// Unreadable or tampered: drop it, never use it.
		_ = s.store.DeleteState(ref)
		st = nil
	}

	if st != nil {
		if err := s.driver.ImportCookies(ctx, ref, st.Cookies); err != nil {
			return nil, err
		}
		ok, err := s.checkConnected(ctx, ref, spec)
		if err != nil {
			return nil, err
		}
		if ok {
			s.logger.Info("session restored", zap.String("profile", short(ref)), zap.String("route", RouteRestoredSession))
			return s.connected(ctx, ref, spec, RouteRestoredSession)
		}
		if err := s.markReconnect(ref, spec, ReasonSessionExpired); err != nil {
			return nil, err
		}
		hadState = true
	}

	if spec.CredentialRef != "" {
		return s.passwordLogin(ctx, ref, spec)
	}
	if hadState {
		if err := s.markReconnect(ref, spec, ReasonSessionExpired); err != nil {
			return nil, err
		}
		return &Receipt{ProfileRef: ref, Route: RouteRestoredSession, State: StateReconnectionRequired, Reason: ReasonSessionExpired}, nil
	}
	// No route: the instance browser holds nothing for this entity, so it
	// serves nothing either. The open tab does.
	_ = s.driver.Close(ctx, ref)
	return &Receipt{ProfileRef: ref, Route: RouteOpenTabOnly, State: StateOpenTabOnly, Reason: ReasonNoCredentials}, nil
}

// markReconnect replaces the sealed state by a cookie-less marker: the session
// is gone, the entity needs a new proof, and that fact survives a restart.
func (s *Service) markReconnect(ref string, spec Spec, reason string) error {
	now := s.opts.Now()
	tries := s.attempts(ref)
	err := s.store.SaveState(ref, &State{Version: 1, Reconnect: reason, Spec: spec, SavedAt: now, ExpiresAt: s.markerBound(now, tries), Attempts: tries})
	if err == nil {
		return nil
	}
	// The cookies must not stay readable: delete, and if even that fails the
	// caller must not report a clean outcome.
	if derr := s.store.DeleteState(ref); derr != nil {
		s.logger.Error("session state could not be purged", zap.String("profile", short(ref)))
		return errors.New("profile: session state could not be purged")
	}
	return nil
}

// markerVisible tells whether the logged-in marker is visible on the current
// page and the password form is not: a form that is shown again after a wrong
// password must not count as connected, even if it carries the marker.
func (s *Service) markerVisible(ctx context.Context, ref string, spec Spec) (bool, error) {
	return s.markerVisibleWithin(ctx, ref, spec, s.opts.WaitTimeout)
}

func (s *Service) markerVisibleWithin(ctx context.Context, ref string, spec Spec, wait time.Duration) (bool, error) {
	ok, err := s.driver.WaitVisible(ctx, ref, spec.Check.LoggedInSelector, wait)
	if err != nil || !ok {
		return false, err
	}
	if spec.Login != nil && strings.TrimSpace(spec.Login.PasswordSelector) != "" {
		form, err := s.driver.WaitVisible(ctx, ref, spec.Login.PasswordSelector, 300*time.Millisecond)
		if err != nil {
			return false, err
		}
		if form {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) checkConnected(ctx context.Context, ref string, spec Spec) (bool, error) {
	if err := s.driver.Navigate(ctx, ref, spec.Check.URL); err != nil {
		return false, err
	}
	// After every redirect the page must still be on the origin of the check
	// URL: an identity provider showing the same marker is not a connection.
	origin, err := s.driver.CurrentOrigin(ctx, ref)
	if err != nil {
		// A failed read is not an answer: the caller treats it as an unknown
		// state and keeps the session.
		return false, err
	}
	if origin != originOf(spec.Check.URL) {
		return false, nil
	}
	return s.markerVisible(ctx, ref, spec)
}

// passwordLogin makes at most one attempt per cooldown window. The password is
// resolved here and typed by the service; it is not returned, logged or put in
// an error. The credential is only typed on its own origin.
func (s *Service) passwordLogin(ctx context.Context, ref string, spec Spec) (*Receipt, error) {
	route := RouteVaultPassword
	reconnect := func(reason string) (*Receipt, error) {
		// A rejected form may still contain credentials. Discard its tab.
		_ = s.driver.Close(ctx, ref)
		if err := s.markReconnect(ref, spec, reason); err != nil {
			return nil, err
		}
		return &Receipt{ProfileRef: ref, Route: route, State: StateReconnectionRequired, Reason: reason}, nil
	}
	// Rest window and cap, both read from the sealed state: a restart or a
	// reopen never resets them.
	tries := s.attempts(ref)
	if n := len(tries); n > 0 && s.opts.Now().Sub(tries[n-1]) < s.opts.LoginCooldown {
		return reconnect(ReasonLoginCooldown)
	}
	if len(tries) >= s.opts.MaxAttempts {
		return reconnect(ReasonLoginLimit)
	}
	creds, err := s.store.ResolveCredentials(spec.CredentialRef)
	if err != nil {
		return reconnect(ReasonCredentialsMissing)
	}
	// The credential belongs to one person on one entity: never typed for
	// another profile, whatever its configuration names.
	if creds.Owner != ref {
		return reconnect(ReasonOwnerMismatch)
	}
	l := spec.Login
	if creds.Origin == "" || originOf(l.URL) != creds.Origin || originOf(spec.Check.URL) != creds.Origin {
		return reconnect(ReasonOriginMismatch)
	}
	// Every automatic attempt, successful or not, starts the rest window: a
	// provider that keeps revoking the session never gets a login loop.
	if err := s.recordAttempt(ref, spec, tries); err != nil {
		return reconnect(ReasonLoginFailed)
	}
	fail := func() (*Receipt, error) { return reconnect(ReasonLoginFailed) }
	if err := s.driver.Navigate(ctx, ref, l.URL); err != nil {
		return nil, err
	}
	// A redirect may land on another site that shows the same fields.
	if origin, err := s.driver.CurrentOrigin(ctx, ref); err != nil || origin != creds.Origin {
		return reconnect(ReasonOriginMismatch)
	}
	step := shared.ProfileLoginStep{Origin: creds.Origin, UsernameSelector: l.UsernameSelector, Username: creds.Username}
	if strings.TrimSpace(l.NextSelector) != "" {
		step.ButtonSelector = l.NextSelector
		if strings.TrimSpace(step.UsernameSelector) == "" || s.driver.SubmitLoginStep(ctx, ref, step) != nil {
			return fail()
		}
		if shown, err := s.driver.WaitVisible(ctx, ref, l.PasswordSelector, s.opts.WaitTimeout); err != nil || !shown {
			return fail()
		}
		if origin, err := s.driver.CurrentOrigin(ctx, ref); err != nil || origin != creds.Origin {
			return reconnect(ReasonOriginMismatch)
		}
		step = shared.ProfileLoginStep{Origin: creds.Origin}
	}
	step.PasswordSelector = l.PasswordSelector
	step.Password = creds.Password
	step.ButtonSelector = l.SubmitSelector
	if s.driver.SubmitLoginStep(ctx, ref, step) != nil {
		return fail()
	}
	// The submit navigates on its own: look where it lands before navigating
	// again, which would cancel a request in flight.
	ok, err := s.markerVisible(ctx, ref, spec)
	if err == nil && ok {
		// Confirm on the protected page itself, not only where the submit landed.
		ok, err = s.checkConnected(ctx, ref, spec)
	} else if err == nil {
		ok, err = s.checkConnected(ctx, ref, spec)
	}
	if err != nil || !ok {
		// A challenge (second factor, CAPTCHA, device check) is not solved
		// here: the entity falls back to the open tab.
		return fail()
	}
	expires, err := s.persist(ctx, ref, spec)
	if err != nil {
		return nil, err
	}
	s.logger.Info("session obtained", zap.String("profile", short(ref)), zap.String("route", route))
	return &Receipt{ProfileRef: ref, Route: route, State: StateConnected, ExpiresAt: expires}, nil
}

// persist seals the current cookies. The retention bound is absolute: it is
// set by the login and never extended by a refresh.
func (s *Service) persist(ctx context.Context, ref string, spec Spec) (string, error) {
	cookies, err := s.driver.ExportCookies(ctx, ref)
	if err != nil {
		return "", err
	}
	now := s.opts.Now()
	expiresAt := now.Add(s.opts.MaxAge)
	// A held session keeps its bound even if a check ran past it: only a new
	// login (after a marker or no state) starts a new one.
	if prev, err := s.store.LoadState(ref); err == nil && prev.Reconnect == "" {
		expiresAt = prev.ExpiresAt
	}
	st := &State{Version: 1, Cookies: cookies, Spec: spec, SavedAt: now, ExpiresAt: expiresAt, Attempts: s.attempts(ref)}
	s.mu.Lock()
	s.lastSaved[ref] = now
	s.mu.Unlock()
	if err := s.store.SaveState(ref, st); err != nil {
		return "", errors.New("profile: sealing failed")
	}
	return st.ExpiresAt.UTC().Format(time.RFC3339), nil
}

// Live refuses to serve a session past its bound: the browser context is
// closed and the sealed state is replaced by a reconnection marker. Ordinary
// browser_* calls on a profile key go through it.
func (s *Service) Live(ctx context.Context, ref string) error {
	if s.store == nil {
		return ErrUnavailable
	}
	defer s.lock(ref)()
	st, err := s.store.LoadState(ref)
	if err != nil {
		return nil
	}
	if st.Reconnect == "" && s.opts.Now().Before(st.ExpiresAt) {
		// A cookie renewed while in use must survive a restart: save at most
		// every SaveInterval.
		s.mu.Lock()
		last := s.lastSaved[ref]
		s.mu.Unlock()
		if s.driver.IsOpen(ref) && s.opts.Now().Sub(last) >= s.opts.SaveInterval {
			if _, err := s.persist(ctx, ref, st.Spec); err != nil {
				s.logger.Warn("session not refreshed", zap.String("profile", short(ref)))
			}
		}
		return nil
	}
	if st.Reconnect == "" {
		if err := s.markReconnect(ref, st.Spec, ReasonSessionExpired); err != nil {
			return err
		}
	}
	_ = s.driver.Close(ctx, ref)
	return shared.ErrValidation("session_expired: reconnection required, call browser_profile_open or browser_profile_status")
}

// Status rechecks the session. When the provider asks for a new proof the
// entity becomes "reconnection_required", durably (HOME-SI-07); a vault
// credential route reconnects once by itself.
func (s *Service) Status(ctx context.Context, ref string) (*Receipt, error) {
	if s.store == nil {
		return nil, ErrUnavailable
	}
	defer s.lock(ref)()
	st, err := s.store.LoadState(ref)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, shared.ErrNotFound("profile")
		}
		return nil, err
	}
	// Evicted or restarted browser, lost or out-of-bound session: the same
	// path as an open, from the sealed recipe alone.
	if !s.driver.IsOpen(ref) || st.Reconnect != "" || !s.opts.Now().Before(st.ExpiresAt) {
		if st.Reconnect == "" && !s.opts.Now().Before(st.ExpiresAt) {
			_ = s.driver.Close(ctx, ref)
			if err := s.markReconnect(ref, st.Spec, ReasonSessionExpired); err != nil {
				return nil, err
			}
		}
		if st.Reconnect != "" && st.Spec.CredentialRef == "" && s.driver.IsOpen(ref) {
			return &Receipt{ProfileRef: ref, Route: RouteRestoredSession, State: StateReconnectionRequired, Reason: st.Reconnect}, nil
		}
		return s.connect(ctx, ref, st.Spec)
	}
	ok, err := s.checkConnected(ctx, ref, st.Spec)
	if err != nil {
		// The check itself failed: the session is neither confirmed nor lost.
		// Nothing is purged; the caller asks again later.
		s.logger.Warn("session check failed", zap.String("profile", short(ref)))
		return &Receipt{ProfileRef: ref, Route: RouteRestoredSession, State: StateUnknown, Reason: ReasonCheckFailed}, nil
	}
	if ok {
		return s.connected(ctx, ref, st.Spec, RouteRestoredSession)
	}
	if err := s.markReconnect(ref, st.Spec, ReasonSessionExpired); err != nil {
		return nil, err
	}
	if st.Spec.CredentialRef != "" {
		return s.passwordLogin(ctx, ref, st.Spec)
	}
	return &Receipt{ProfileRef: ref, Route: RouteRestoredSession, State: StateReconnectionRequired, Reason: ReasonSessionExpired}, nil
}

// Evict saves the session before the pool drops an idle profile and closes
// its browser context. The session stays in the sealed store, unless it is
// already past its bound or lost.
func (s *Service) Evict(ctx context.Context, ref string) {
	if s.store == nil {
		_ = s.driver.Close(ctx, ref)
		return
	}
	defer s.lock(ref)()
	if st, err := s.store.LoadState(ref); err == nil && st.Reconnect == "" && s.opts.Now().Before(st.ExpiresAt) {
		if _, err := s.persist(ctx, ref, st.Spec); err != nil {
			s.logger.Warn("session not saved on eviction", zap.String("profile", short(ref)))
		}
	}
	_ = s.driver.Close(ctx, ref)
}

// Close ends the session: the browser context is closed and the sealed state
// is purged, always (HOME-SI-11).
func (s *Service) Close(ctx context.Context, ref string) error {
	if s.store == nil {
		return ErrUnavailable
	}
	defer s.lock(ref)()
	_ = s.driver.Close(ctx, ref)
	// Session and cookies are purged. Only the times of recent automatic logins
	// stay, sealed and secret-free, until their window ends: closing and
	// reopening never resets the cap.
	tries := s.attempts(ref)
	if len(tries) == 0 {
		return s.store.DeleteState(ref)
	}
	return s.store.SaveState(ref, &State{
		Version: 1, Reconnect: "closed", SavedAt: s.opts.Now(),
		ExpiresAt: tries[len(tries)-1].Add(s.opts.attemptWindow()), Attempts: tries,
	})
}

func short(ref string) string {
	id := fileID(ref)
	if len(id) > 8 {
		id = id[:8]
	}
	return id
}

// Sweep deletes every sealed state past its bound, used or not, so that no
// cookie stays on disk after expires_at (HOME-SI-09). Open contexts of those
// profiles are closed.
func (s *Service) Sweep(ctx context.Context) {
	if s.store == nil {
		return
	}
	refs, err := s.store.ListStates()
	if err != nil {
		return
	}
	for _, ref := range refs {
		func() {
			defer s.lock(ref)()
			st, err := s.store.LoadState(ref)
			if err != nil {
				if !errors.Is(err, ErrNotFound) {
					_ = s.store.DeleteState(ref) // unreadable: never keep it
				}
				return
			}
			if s.opts.Now().Before(st.ExpiresAt) {
				return
			}
			_ = s.driver.Close(ctx, ref)
			// Cookies go; the rest window stays until it ends, so a sweep never
			// shortens it.
			if tries := s.attempts(ref); len(tries) > 0 && st.Reconnect != "closed" {
				if err := s.store.SaveState(ref, &State{Version: 1, Reconnect: "closed", SavedAt: s.opts.Now(),
					ExpiresAt: tries[len(tries)-1].Add(s.opts.attemptWindow()), Attempts: tries}); err == nil {
					return
				}
			}
			_ = s.store.DeleteState(ref)
		}()
	}
}

// attempts returns the automatic login times still inside the window.
func (s *Service) attempts(ref string) []time.Time {
	st, err := s.store.LoadState(ref)
	if err != nil {
		return nil
	}
	now := s.opts.Now()
	var kept []time.Time
	for _, t := range st.Attempts {
		if now.Sub(t) < s.opts.attemptWindow() {
			kept = append(kept, t)
		}
	}
	return kept
}

// recordAttempt seals the new attempt before anything is typed. The state it
// writes is a cookie-less marker: a login only runs when no session is held.
func (s *Service) recordAttempt(ref string, spec Spec, tries []time.Time) error {
	now := s.opts.Now()
	return s.store.SaveState(ref, &State{
		Version: 1, Reconnect: ReasonLoginFailed, Spec: spec, SavedAt: now,
		ExpiresAt: s.markerBound(now, append(append([]time.Time(nil), tries...), now)), Attempts: append(append([]time.Time(nil), tries...), now),
	})
}

// markerBound keeps a marker at least as long as the rest window it carries, so
// a sweep never clears a rest delay before its end.
func (s *Service) markerBound(now time.Time, tries []time.Time) time.Time {
	bound := now.Add(s.opts.MaxAge)
	if n := len(tries); n > 0 {
		if end := tries[n-1].Add(s.opts.attemptWindow()); end.After(bound) {
			bound = end
		}
	}
	return bound
}

// connected persists a verified session and reports it. A check that ended
// past the bound is not a connection: the entity needs a new proof.
func (s *Service) connected(ctx context.Context, ref string, spec Spec, route string) (*Receipt, error) {
	expires, err := s.persist(ctx, ref, spec)
	if err != nil {
		return nil, err
	}
	if st, err := s.store.LoadState(ref); err == nil && !s.opts.Now().Before(st.ExpiresAt) {
		if err := s.markReconnect(ref, spec, ReasonSessionExpired); err != nil {
			return nil, err
		}
		return &Receipt{ProfileRef: ref, Route: route, State: StateReconnectionRequired, Reason: ReasonSessionExpired}, nil
	}
	return &Receipt{ProfileRef: ref, Route: route, State: StateConnected, ExpiresAt: expires}, nil
}
