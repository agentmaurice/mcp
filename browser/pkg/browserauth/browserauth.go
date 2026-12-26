// Package browserauth contains the native, credential-free control plane for a
// bounded browser login. It deliberately does not expose an MCP tool surface.
//
// A caller supplies an opaque credential reference and a resolver that stays in
// the native secret plane. The resolver output is consumed only by Driver.Fill;
// it is never included in Result, AuditEvent, or an error returned by Manager.
package browserauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultSessionTTL = 5 * time.Minute
	maxSessionTTL     = 15 * time.Minute
	defaultStepTTL    = 20 * time.Second
)

// Status is the only state returned to the caller. It intentionally contains
// no document, cookie, selector value, or browser error text.
type Status string

const (
	StatusConnected   Status = "connected"
	StatusMFARequired Status = "mfa_required"
	StatusRefused     Status = "refused"
	StatusReconnect   Status = "reconnect"
)

var (
	ErrInvalidRequest        = errors.New("browserauth: invalid request")
	ErrCDPNotLoopback        = errors.New("browserauth: cdp endpoint is not loopback")
	ErrOriginRefused         = errors.New("browserauth: origin refused")
	ErrCredentialUnavailable = errors.New("browserauth: credential unavailable")
	ErrBrowserUnavailable    = errors.New("browserauth: browser unavailable")
	ErrHandleNotFound        = errors.New("browserauth: handle not found")
	ErrBindingRefused        = errors.New("browserauth: binding refused")
	ErrExpired               = errors.New("browserauth: handle expired")
	ErrReconnectRequired     = errors.New("browserauth: reconnect required")
	ErrLeaseActive           = errors.New("browserauth: cdp lease already active")
)

// Credentials is a short-lived native-only value. A resolver should return it
// by value and the Manager clears both byte slices immediately after the last
// form operation. It must never be used as an MCP argument or result.
type Credentials struct {
	Email    []byte
	Password []byte
}

// Credential is the short name used by native host integrations. It is an
// alias, not a second wire type; neither name is accepted by MCP.
type Credential = Credentials

func (c *Credentials) clear() {
	if c == nil {
		return
	}
	for i := range c.Email {
		c.Email[i] = 0
	}
	for i := range c.Password {
		c.Password[i] = 0
	}
	c.Email = nil
	c.Password = nil
}

// SecretResolver resolves an opaque native credential reference. The reference
// is never logged or returned by this package.
type SecretResolver func(context.Context, string) (Credentials, error)

// Document is the minimum browser state needed by the trust policy. Drivers
// must not return HTML, cookies, storage, headers, or network bodies here.
type Document struct {
	Origin string
}

// Driver is the deliberately small privileged browser surface. There is no
// Evaluate, DOM extraction, cookie, screenshot, or network-capture method.
type Driver interface {
	Navigate(context.Context, string) error
	CurrentDocument(context.Context) (Document, error)
	Fill(context.Context, string, string) error
	Click(context.Context, string) error
	WaitForAny(context.Context, ...string) (string, error)
	Clear(context.Context, string) error
	Close() error
}

// originGuard is intentionally private: a production driver must install a
// CDP document-request guard before the first navigation, while test drivers
// can implement the same contract without exposing a broader browser API.
type originGuard interface {
	GuardOrigin(context.Context, string) error
}

// DriverFactory opens one dedicated CDP browser session. Implementations must
// reject non-loopback endpoints; Manager also validates them before opening.
type DriverFactory interface {
	Open(context.Context, string) (Driver, error)
}

// DriverFactoryFunc adapts a function for tests or a native host.
type DriverFactoryFunc func(context.Context, string) (Driver, error)

func (f DriverFactoryFunc) Open(ctx context.Context, endpoint string) (Driver, error) {
	return f(ctx, endpoint)
}

// AuditEvent is safe to log: it has no URL, handle, binding, selector, or
// caller-provided value. The Logger receives only fixed policy outcomes.
type AuditEvent struct {
	Event    string
	Status   Status
	Code     string
	Duration time.Duration
}

// Logger is optional. A nil logger is a no-op. Implementations must not add
// request arguments or underlying driver errors to the event.
type Logger func(AuditEvent)

// Recipe is a trusted, bounded login recipe. It must be constructed by native
// code, not from MCP arguments or model-generated selectors.
type Recipe struct {
	Origin           string
	LoginURL         string
	EmailSelector    string
	ContinueSelector string
	PasswordSelector string
	SubmitSelector   string
	SuccessSelector  string
	MFASelector      string
	StepTimeout      time.Duration
}

// NewTwentyRecipe returns the two-step email -> password recipe used by the
// native Twenty connector. The caller chooses the exact HTTPS origin and login
// path; every selector remains fixed by this constructor.
func NewTwentyRecipe(origin, loginPath string) (Recipe, error) {
	canonical, err := normalizeHTTPSOrigin(origin)
	if err != nil {
		return Recipe{}, ErrInvalidRequest
	}
	loginPath = strings.TrimSpace(loginPath)
	if loginPath == "" || !strings.HasPrefix(loginPath, "/") || strings.ContainsAny(loginPath, "?#\r\n") {
		return Recipe{}, ErrInvalidRequest
	}
	return Recipe{
		Origin:           canonical,
		LoginURL:         canonical + loginPath,
		EmailSelector:    `input[type="email"],input[autocomplete="email"]`,
		ContinueSelector: `button[type="submit"]`,
		PasswordSelector: `input[type="password"]`,
		SubmitSelector:   `button[type="submit"]`,
		// Twenty lands on Companies, where the read-only table has no test ID.
		SuccessSelector: `[data-testid="workspace-dropdown"],[data-testid="record-fields-widget"],[data-testid^="record-table-"]`,
		MFASelector:     `input[autocomplete="one-time-code"],input[name="otp"]`,
		StepTimeout:     defaultStepTTL,
	}, nil
}

func (r Recipe) validate() (Recipe, error) {
	origin, err := normalizeHTTPSOrigin(r.Origin)
	if err != nil {
		return Recipe{}, ErrInvalidRequest
	}
	login, err := url.Parse(strings.TrimSpace(r.LoginURL))
	if err != nil || login.Scheme != "https" || login.User != nil || login.RawQuery != "" || login.Fragment != "" || login.Path == "" {
		return Recipe{}, ErrInvalidRequest
	}
	if originOf(login) != origin {
		return Recipe{}, ErrInvalidRequest
	}
	r.Origin = origin
	r.LoginURL = login.String()
	for _, selector := range []string{r.EmailSelector, r.ContinueSelector, r.PasswordSelector, r.SubmitSelector, r.SuccessSelector, r.MFASelector} {
		if !validSelector(selector) {
			return Recipe{}, ErrInvalidRequest
		}
	}
	if r.StepTimeout <= 0 {
		r.StepTimeout = defaultStepTTL
	}
	if r.StepTimeout > maxSessionTTL {
		return Recipe{}, ErrInvalidRequest
	}
	return r, nil
}

// StartRequest contains only opaque references and trusted native policy. In
// particular, it has no username, password, OTP, cookie, or DOM field.
type StartRequest struct {
	ConnectionRef string
	BindingRef    string
	CDPEndpoint   string
	CredentialRef string
	Recipe        Recipe
	ResolveSecret SecretResolver
}

// ResumeRequest binds a human MFA continuation to the original native caller.
type ResumeRequest struct {
	Handle     string
	BindingRef string
}

// Result is the bounded wire-safe result. Handle is opaque and expires at
// ExpiresAt; it carries no credential or browser state.
type Result struct {
	Status    Status    `json:"status"`
	Handle    string    `json:"handle,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// Session is a convenience wrapper for a single dedicated CDP profile. It is
// useful to a native harness that already owns the endpoint and does not need
// to expose the manager's binding fields. Resume still requires the opaque
// handoff handle returned by Login.
type Session struct {
	manager       *Manager
	endpoint      string
	recipe        Recipe
	connectionRef string
	bindingRef    string
	credentialRef string
	handle        string
}

// NewSession validates the endpoint and recipe without connecting to CDP.
func NewSession(endpoint string, recipe Recipe) (*Session, error) {
	if err := ValidateLoopbackCDPEndpoint(endpoint); err != nil {
		return nil, ErrCDPNotLoopback
	}
	validated, err := recipe.validate()
	if err != nil {
		return nil, ErrInvalidRequest
	}
	manager, err := New(Config{})
	if err != nil {
		return nil, err
	}
	connectionRef, err := newOpaqueHandle()
	if err != nil {
		return nil, ErrBrowserUnavailable
	}
	bindingRef, err := newOpaqueHandle()
	if err != nil {
		return nil, ErrBrowserUnavailable
	}
	return &Session{manager: manager, endpoint: endpoint, recipe: validated, connectionRef: connectionRef, bindingRef: bindingRef, credentialRef: "native"}, nil
}

// Login resolves a credential in the native caller and starts the trusted
// recipe. The resolver has no credential reference because the Session already
// owns its native binding.
func (s *Session) Login(ctx context.Context, resolve func(context.Context) (Credential, error)) (Result, error) {
	if s == nil || s.manager == nil || resolve == nil {
		return Result{Status: StatusRefused}, ErrInvalidRequest
	}
	result, err := s.manager.Start(ctx, StartRequest{
		ConnectionRef: s.connectionRef,
		BindingRef:    s.bindingRef,
		CDPEndpoint:   s.endpoint,
		CredentialRef: s.credentialRef,
		Recipe:        s.recipe,
		ResolveSecret: func(ctx context.Context, _ string) (Credentials, error) { return resolve(ctx) },
	})
	if result.Handle != "" {
		s.handle = result.Handle
	}
	return result, err
}

// Resume resumes the same browser session after human MFA. No secret or OTP
// is accepted and no resolver is called.
func (s *Session) Resume(ctx context.Context, handoffID string) (Result, error) {
	if s == nil || s.manager == nil {
		return Result{Status: StatusRefused}, ErrInvalidRequest
	}
	result, err := s.manager.Resume(ctx, ResumeRequest{Handle: handoffID, BindingRef: s.bindingRef})
	if result.Handle != "" {
		s.handle = result.Handle
	}
	return result, err
}

// Close revokes the session and closes its dedicated CDP connection.
func (s *Session) Close() error {
	if s == nil || s.manager == nil || s.handle == "" {
		return nil
	}
	err := s.manager.Close(s.handle, s.bindingRef)
	s.handle = ""
	return err
}

type loginSession struct {
	closed        bool
	mu            sync.Mutex
	handle        string
	connectionRef string
	bindingRef    string
	recipe        Recipe
	driver        Driver
	expiresAt     time.Time
	status        Status
	endpoint      string
}

// Config configures the native login manager. DriverFactory is injectable for
// hermetic tests; production callers should leave it nil to use CDP.
type Config struct {
	SessionTTL    time.Duration
	DriverFactory DriverFactory
	Now           func() time.Time
	Logger        Logger
}

// Manager owns the privileged browser sessions. It is intentionally separate
// from the MCP server so generic model tools cannot reach Driver.
type Manager struct {
	mu        sync.Mutex
	sessions  map[string]*loginSession
	endpoints map[string]struct{}
	ttl       time.Duration
	factory   DriverFactory
	now       func() time.Time
	logger    Logger
}

// New creates a browser-auth manager. It does not connect to a browser.
func New(cfg Config) (*Manager, error) {
	ttl := cfg.SessionTTL
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	if ttl > maxSessionTTL {
		return nil, ErrInvalidRequest
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	factory := cfg.DriverFactory
	if factory == nil {
		factory = NewChromedpFactory()
	}
	return &Manager{sessions: make(map[string]*loginSession), endpoints: make(map[string]struct{}), ttl: ttl, factory: factory, now: now, logger: cfg.Logger}, nil
}

// Start performs the two-step recipe. Secret resolution occurs only after the
// document origin is verified. MFA retains the same Driver and lease.
func (m *Manager) Start(ctx context.Context, req StartRequest) (Result, error) {
	started := m.now()
	recipe, err := req.Recipe.validate()
	if err != nil || strings.TrimSpace(req.ConnectionRef) == "" || strings.TrimSpace(req.BindingRef) == "" || strings.TrimSpace(req.CredentialRef) == "" || req.ResolveSecret == nil {
		m.audit("start", StatusRefused, "invalid_request", started)
		return Result{Status: StatusRefused}, ErrInvalidRequest
	}
	if err := ValidateLoopbackCDPEndpoint(req.CDPEndpoint); err != nil {
		m.audit("start", StatusRefused, "cdp_not_loopback", started)
		return Result{Status: StatusRefused}, ErrCDPNotLoopback
	}
	endpoint := strings.TrimSpace(req.CDPEndpoint)
	if !m.reserveEndpoint(endpoint) {
		m.audit("start", StatusRefused, "cdp_lease_active", started)
		return Result{Status: StatusRefused}, ErrLeaseActive
	}
	keepLease := false
	defer func() {
		if !keepLease {
			m.releaseEndpoint(endpoint)
		}
	}()

	driver, err := m.factory.Open(ctx, endpoint)
	if err != nil || driver == nil {
		m.audit("start", StatusRefused, "cdp_open", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	handle, err := newOpaqueHandle()
	if err != nil {
		_ = driver.Close()
		m.audit("start", StatusRefused, "handle_generation", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	session := &loginSession{
		handle:        handle,
		connectionRef: req.ConnectionRef,
		bindingRef:    req.BindingRef,
		recipe:        recipe,
		driver:        driver,
		endpoint:      endpoint,
		expiresAt:     m.now().Add(m.ttl),
		status:        StatusRefused,
	}
	keep := false
	defer func() {
		if !keep {
			_ = driver.Close()
		}
	}()
	guard, ok := driver.(originGuard)
	if !ok || guard.GuardOrigin(ctx, recipe.Origin) != nil {
		m.audit("start", StatusRefused, "document_guard_unavailable", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}

	if err := driver.Navigate(ctx, recipe.LoginURL); err != nil {
		m.audit("start", StatusRefused, "navigate", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	if err := requireOrigin(ctx, driver, recipe.Origin); err != nil {
		m.audit("start", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}
	if _, err := waitFor(ctx, driver, recipe.StepTimeout, recipe.EmailSelector); err != nil {
		m.audit("start", StatusRefused, "email_not_ready", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}

	credentials, err := req.ResolveSecret(ctx, req.CredentialRef)
	if err != nil || len(credentials.Email) == 0 || len(credentials.Password) == 0 {
		credentials.clear()
		m.audit("start", StatusRefused, "credential_unavailable", started)
		return Result{Status: StatusRefused}, ErrCredentialUnavailable
	}
	defer credentials.clear()

	if err := requireOrigin(ctx, driver, recipe.Origin); err != nil {
		m.audit("start", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}
	if err := driver.Fill(ctx, recipe.EmailSelector, string(credentials.Email)); err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "email_fill", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	if err := driver.Click(ctx, recipe.ContinueSelector); err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "continue_click", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	if err := requireOrigin(ctx, driver, recipe.Origin); err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}

	first, err := waitFor(ctx, driver, recipe.StepTimeout, recipe.PasswordSelector, recipe.MFASelector, recipe.SuccessSelector)
	if err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "password_step_unavailable", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	// A wait may have crossed a navigation or an origin change. Revalidate before
	// interpreting MFA/success and before retaining the session handle.
	if err := requireOrigin(ctx, driver, recipe.Origin); err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}
	if first == recipe.MFASelector || first == recipe.SuccessSelector {
		_ = clearFields(driver, recipe)
		if first == recipe.SuccessSelector {
			session.status = StatusConnected
			keep = true
			keepLease = true
			m.put(session)
			result := session.result()
			m.audit("start", result.Status, "connected", started)
			return result, nil
		}
		session.status = StatusMFARequired
		keep = true
		keepLease = true
		m.put(session)
		result := session.result()
		m.audit("start", result.Status, "mfa_required", started)
		return result, nil
	}

	if err := requireOrigin(ctx, driver, recipe.Origin); err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}
	if err := driver.Fill(ctx, recipe.PasswordSelector, string(credentials.Password)); err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "password_fill", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	if err := driver.Click(ctx, recipe.SubmitSelector); err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "submit_click", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	if err := requireOrigin(ctx, driver, recipe.Origin); err != nil {
		_ = clearFields(driver, recipe)
		m.audit("start", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}
	last, err := waitFor(ctx, driver, recipe.StepTimeout, recipe.SuccessSelector, recipe.MFASelector)
	_ = clearFields(driver, recipe)
	if err != nil {
		m.audit("start", StatusRefused, "result_unavailable", started)
		return Result{Status: StatusRefused}, ErrBrowserUnavailable
	}
	// Do not turn a post-submit success/MFA signal into a connected handle unless
	// the document is still on the trusted origin.
	if err := requireOrigin(ctx, driver, recipe.Origin); err != nil {
		m.audit("start", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}
	if last == recipe.MFASelector {
		session.status = StatusMFARequired
		keep = true
		keepLease = true
		m.put(session)
		result := session.result()
		m.audit("start", result.Status, "mfa_required", started)
		return result, nil
	}
	session.status = StatusConnected
	keep = true
	keepLease = true
	m.put(session)
	result := session.result()
	m.audit("start", result.Status, "connected", started)
	return result, nil
}

// Resume re-reads the real browser state after a human MFA handoff. It never
// calls a SecretResolver and never accepts an OTP or another credential.
func (m *Manager) Resume(ctx context.Context, req ResumeRequest) (Result, error) {
	started := m.now()
	session, err := m.lookup(req.Handle, req.BindingRef)
	if err != nil {
		m.audit("resume", StatusRefused, "handle_refused", started)
		return Result{Status: StatusRefused}, err
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return Result{Status: StatusRefused}, ErrHandleNotFound
	}
	if !m.now().Before(session.expiresAt) {
		_ = m.closeSession(session)
		m.audit("resume", StatusRefused, "expired", started)
		return Result{Status: StatusRefused}, ErrExpired
	}
	if err := requireOrigin(ctx, session.driver, session.recipe.Origin); err != nil {
		_ = m.closeSession(session)
		m.audit("resume", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}
	matched, err := waitFor(ctx, session.driver, session.recipe.StepTimeout, session.recipe.SuccessSelector, session.recipe.MFASelector)
	if err != nil {
		session.status = StatusReconnect
		result := session.result()
		m.audit("resume", result.Status, "state_unavailable", started)
		return result, ErrReconnectRequired
	}
	// Resume has the same post-wait trust boundary as Start. Close the retained
	// browser lease on any origin change and never return the matched result.
	if err := requireOrigin(ctx, session.driver, session.recipe.Origin); err != nil {
		_ = m.closeSession(session)
		m.audit("resume", StatusRefused, "origin_refused", started)
		return Result{Status: StatusRefused}, ErrOriginRefused
	}
	if matched == session.recipe.MFASelector {
		session.status = StatusMFARequired
		result := session.result()
		m.audit("resume", result.Status, "mfa_required", started)
		return result, nil
	}
	session.status = StatusConnected
	result := session.result()
	m.audit("resume", result.Status, "connected", started)
	return result, nil
}

// Close revokes a native login lease and closes its dedicated browser session.
func (m *Manager) Close(handle, bindingRef string) error {
	session, err := m.lookup(handle, bindingRef)
	if err != nil {
		return err
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return m.closeSession(session)
}

// closeSession runs under the session lock and keeps the endpoint reserved
// until the previous driver is closed.
func (m *Manager) closeSession(session *loginSession) error {
	if session.closed {
		return ErrHandleNotFound
	}
	session.closed = true
	defer m.removeSession(session)
	_ = clearFields(session.driver, session.recipe)
	if err := session.driver.Close(); err != nil {
		return ErrBrowserUnavailable
	}
	return nil
}

func (m *Manager) put(session *loginSession) {
	m.mu.Lock()
	m.sessions[session.handle] = session
	m.mu.Unlock()
}

func (m *Manager) reserveEndpoint(endpoint string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.endpoints[endpoint]; exists {
		return false
	}
	m.endpoints[endpoint] = struct{}{}
	return true
}

func (m *Manager) releaseEndpoint(endpoint string) {
	m.mu.Lock()
	delete(m.endpoints, endpoint)
	m.mu.Unlock()
}

func (m *Manager) removeSession(session *loginSession) {
	m.mu.Lock()
	delete(m.sessions, session.handle)
	delete(m.endpoints, session.endpoint)
	m.mu.Unlock()
}

func (m *Manager) lookup(handle, binding string) (*loginSession, error) {
	handle = strings.TrimSpace(handle)
	binding = strings.TrimSpace(binding)
	if handle == "" || binding == "" {
		return nil, ErrInvalidRequest
	}
	m.mu.Lock()
	session := m.sessions[handle]
	m.mu.Unlock()
	if session == nil {
		return nil, ErrHandleNotFound
	}
	if session.bindingRef != binding {
		return nil, ErrBindingRefused
	}
	return session, nil
}

func (s *loginSession) result() Result {
	return Result{Status: s.status, Handle: s.handle, ExpiresAt: s.expiresAt}
}

func (m *Manager) audit(event string, status Status, code string, started time.Time) {
	if m.logger == nil {
		return
	}
	// Only fixed strings and a duration leave this package. No caller input is
	// included, even when the underlying operation failed.
	m.logger(AuditEvent{Event: event, Status: status, Code: code, Duration: m.now().Sub(started)})
}

func waitFor(ctx context.Context, driver Driver, timeout time.Duration, selectors ...string) (string, error) {
	if timeout <= 0 {
		timeout = defaultStepTTL
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return driver.WaitForAny(waitCtx, selectors...)
}

func requireOrigin(ctx context.Context, driver Driver, expected string) error {
	doc, err := driver.CurrentDocument(ctx)
	if err != nil {
		return ErrOriginRefused
	}
	actual, err := normalizeHTTPSOrigin(doc.Origin)
	if err != nil || actual != expected {
		return ErrOriginRefused
	}
	return nil
}

func clearFields(driver Driver, recipe Recipe) error {
	clearCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var first error
	for _, selector := range []string{recipe.EmailSelector, recipe.PasswordSelector} {
		if err := driver.Clear(clearCtx, selector); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// ValidateLoopbackCDPEndpoint accepts only ws(s) endpoints addressed to a
// literal loopback address or the exact hostname localhost.
func ValidateLoopbackCDPEndpoint(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return ErrCDPNotLoopback
	}
	if u.Port() == "" {
		return ErrCDPNotLoopback
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return ErrCDPNotLoopback
		}
	}
	return nil
}

func normalizeHTTPSOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return "", ErrInvalidRequest
	}
	return originOf(u), nil
}

func originOf(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" || (u.Scheme == "https" && port == "443") {
		return u.Scheme + "://" + host
	}
	return u.Scheme + "://" + host + ":" + port
}

func validSelector(selector string) bool {
	selector = strings.TrimSpace(selector)
	return selector != "" && len(selector) <= 256 && !strings.ContainsAny(selector, "\x00\r\n")
}

func newOpaqueHandle() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "ba_" + base64.RawURLEncoding.EncodeToString(buf), nil
}
