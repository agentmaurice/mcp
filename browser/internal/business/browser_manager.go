package business

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

type snapshotState struct {
	previousViewURL    string
	currentSnapshotID  string
	currentSnapshotURL string
	truncated          bool
	refElements        map[string]shared.SnapshotElement
	snapshotElements   []shared.SnapshotElement
}

type capturedImage struct {
	data      []byte
	width     int
	height    int
	timestamp time.Time
}

type captureState struct {
	captures   map[string]*capturedImage
	totalBytes int64
}

type frameState struct {
	currentFrameSelector string
	currentFrameURL      string
	currentFrameTitle    string
}

type interactionReplayEntry struct {
	fingerprint string
	sessionKey  string
	targetKey   string
	expectedURL string
	navigation  *shared.NavigateResult
	state       interactionReplayState
	response    *browser.InteractionReplayResponse
}

type interactionReplayState string

const (
	interactionReplayPending   interactionReplayState = "pending"
	interactionReplayUncertain interactionReplayState = "uncertain"
	interactionReplayCompleted interactionReplayState = "completed"
)

// BrowserManager manages browser lifecycle and operations
type BrowserManager struct {
	client *browserPoolClient
	// profiles holds sessions kept for people on entities (AGENT-1971).
	profiles         *profile.Service
	profileSweepStop chan struct{}
	config           *config.BrowserConfig
	logger           *zap.Logger
	baseCtx          context.Context
	running          bool
	mu               sync.RWMutex
	// opMu serializes CDP-backed tool operations so concurrent sessions cannot
	// overlap chromedp.Run calls on a shared browser target.
	opMu               sync.Mutex
	feedbackGeneration uint64 // serialized by opMu

	// interactionMu protects the in-memory idempotency rail for bounded
	// navigation+observe replays. Pending/uncertain entries are retained so a
	// retry can reconcile by observation only and never dispatch a second
	// navigation for the same request_ref. Capacity and target leases are
	// scoped per session.
	interactionMu      sync.Mutex
	interactionReplays map[string]interactionReplayEntry
	// Leases are scoped to one session and target. An uncertain target cannot
	// be redelivered under a different request_ref.
	interactionReplayLeases map[string]string

	refsMu         sync.RWMutex
	snapshotBySess map[string]*snapshotState

	capturesMu     sync.RWMutex
	capturesBySess map[string]*captureState

	networkMu     sync.RWMutex
	networkBySess map[string]*browser.NetworkState

	framesMu    sync.RWMutex
	frameBySess map[string]*frameState

	// Test hooks (left nil in production).
	ensureConnectedFn     func(context.Context) error
	reconnectFn           func(context.Context) error
	interactionNavigateFn func(context.Context, shared.NavigateRequest) (*shared.NavigateResult, error)
	interactionObserveFn  func(context.Context, browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error)
	interactionGetURLFn   func(context.Context) (string, error)
	interactionH3TextFn   func(context.Context, shared.GetTextRequest) (*shared.GetTextResult, error)
	interactionAnchorFn   func(context.Context, string, time.Duration) error
	interactionWaitFn     func(context.Context, shared.WaitForSelectorRequest) (*shared.WaitForSelectorResult, error)
}

// NewBrowserManager creates a new browser manager
func NewBrowserManager(cfg *config.BrowserConfig, logger *zap.Logger) *BrowserManager {
	manager := &BrowserManager{
		config:                  cfg,
		logger:                  logger.Named("browser-manager"),
		snapshotBySess:          make(map[string]*snapshotState),
		capturesBySess:          make(map[string]*captureState),
		networkBySess:           make(map[string]*browser.NetworkState),
		frameBySess:             make(map[string]*frameState),
		interactionReplays:      make(map[string]interactionReplayEntry),
		interactionReplayLeases: make(map[string]string),
	}

	client, err := newBrowserPoolClient(cfg, logger)
	if err != nil {
		manager.logger.Fatal("failed to create browser pool", zap.Error(err))
	}
	client.SetSessionEvictedHook(manager.clearSnapshotRefs)
	manager.client = client

	return manager
}

func (m *BrowserManager) isRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.running
}

func (m *BrowserManager) sessionKey(ctx context.Context) string {
	return shared.SessionKeyFromContext(ctx)
}

func (m *BrowserManager) ensureSessionContext(ctx context.Context) context.Context {
	return shared.WithSessionKey(ctx, m.sessionKey(ctx))
}

func (m *BrowserManager) sessionState(sessionKey string) *snapshotState {
	if m.snapshotBySess == nil {
		m.snapshotBySess = make(map[string]*snapshotState)
	}
	state, ok := m.snapshotBySess[sessionKey]
	if ok {
		return state
	}
	state = &snapshotState{
		refElements: make(map[string]shared.SnapshotElement),
	}
	m.snapshotBySess[sessionKey] = state
	return state
}

// Start starts the browser manager (lazy connection - doesn't require browser at startup)
func (m *BrowserManager) Start(ctx context.Context) error {
	if m.isRunning() {
		return nil
	}

	m.mu.Lock()
	m.running = true
	// Keep a long-lived context for (re)connect operations.
	m.baseCtx = ctx
	m.mu.Unlock()

	// Keep a long-lived context for (re)connect operations.
	m.logger.Info("starting browser manager")

	// Try to connect but don't fail if browser is not available
	connectCtx := shared.WithSessionKey(ctx, shared.DefaultSessionKey)
	if err := m.client.Connect(connectCtx); err != nil {
		m.logger.Warn("browser not available at startup (will retry on first tool call)",
			zap.String("pool_mode", normalizePoolMode(m.config.PoolMode)),
			zap.Error(err))
	}

	m.logger.Info("browser manager started")
	return nil
}

// Stop stops the browser manager
func (m *BrowserManager) Stop() error {
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return nil
	}
	m.running = false
	if m.profileSweepStop != nil {
		close(m.profileSweepStop)
		m.profileSweepStop = nil
	}
	m.mu.Unlock()

	m.logger.Info("stopping browser manager")

	if err := m.client.Disconnect(); err != nil {
		m.logger.Error("failed to disconnect browser", zap.Error(err))
	}
	m.clearAllSnapshotRefs()
	// Keep uncertain replay leases across Stop/Start in this process. AGENT-2119
	// still has to persist this authority across a process crash.

	m.logger.Info("browser manager stopped")
	return nil
}

// ObserveInteraction runs the common interaction-dom observe operation through
// the pooled browser client. The request carries the complete binding context;
// no selector or caller-provided JavaScript is accepted here.
func (m *BrowserManager) ObserveInteraction(ctx context.Context, req browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error) {
	if err := validateInteractionSessionBinding(ctx, req.Context.SessionRef); err != nil {
		return nil, err
	}
	return executeWithRecoveryResult(ctx, m, "interaction_observe", func() (*browser.InteractionObserveResponse, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}
		if m.interactionObserveFn != nil {
			return m.interactionObserveFn(m.ensureSessionContext(ctx), req)
		}
		return m.client.ObserveInteraction(m.ensureSessionContext(ctx), req)
	})
}

// ExecuteInteractionOp runs one interaction_dom/v1 operation of a published
// capability on the session bound to ctx (AGENT-2144). The binding of the
// request to the MCP session is checked here, as for observe.
func (m *BrowserManager) ExecuteInteractionOp(ctx context.Context, req browser.InteractionOpRequest) (*browser.InteractionOpResponse, string, error) {
	if err := validateInteractionSessionBinding(ctx, req.Context.SessionRef); err != nil {
		return nil, "", err
	}
	// Not retried through reconnection: a replayed op could repeat an effect.
	if !m.isRunning() {
		return nil, "", shared.ErrServiceUnavailable("browser-manager")
	}
	return m.client.ExecuteInteractionOp(m.ensureSessionContext(ctx), req)
}

// ForgetInteractionState drops the kernel worlds of the session bound to ctx.
func (m *BrowserManager) ForgetInteractionState(ctx context.Context) error {
	if !m.isRunning() {
		return shared.ErrServiceUnavailable("browser-manager")
	}
	return m.client.ForgetInteractionState(m.ensureSessionContext(ctx))
}

// NavigationsBlocked is the number of document requests the navigation guard of
// the session bound to ctx refused since its client started (read-only
// evidence: a refused origin leaves a trace a caller can measure).
func (m *BrowserManager) NavigationsBlocked(ctx context.Context) (int64, error) {
	if !m.isRunning() {
		return 0, shared.ErrServiceUnavailable("browser-manager")
	}
	return m.client.NavigationsBlocked(m.ensureSessionContext(ctx))
}

// PageHoldsSecret reads the whole page of the session bound to ctx and reports
// whether it holds a secret (read-only, nothing leaves the connector).
func (m *BrowserManager) PageHoldsSecret(ctx context.Context) (bool, error) {
	if !m.isRunning() {
		return false, shared.ErrServiceUnavailable("browser-manager")
	}
	return m.client.PageHoldsSecret(m.ensureSessionContext(ctx))
}

// NavigateOnce performs exactly one navigation of the session bound to ctx and
// returns the final URL (the caller checks the origin before and after).
func (m *BrowserManager) NavigateOnce(ctx context.Context, url string, timeoutMS int) (string, error) {
	if !m.isRunning() {
		return "", shared.ErrServiceUnavailable("browser-manager")
	}
	res, err := m.client.NavigateInteractionOnce(m.ensureSessionContext(ctx), shared.NavigateRequest{URL: url, Timeout: timeoutMS})
	if err != nil {
		return "", err
	}
	return res.URL, nil
}

// InteractionPostcondition is read from the currently bound Twenty tab.
type InteractionPostcondition struct {
	URL            string `json:"url"`
	ObservationRef string `json:"observation_ref"`
	VisibleHeading string `json:"visible_heading"`
}

// ObserveInteractionPostcondition verifies the actual current route and visible
// H3 under the signed session. A lost acknowledgement can also lose the previous
// kernel document reference, so this read uses a fixed isolated CDP probe.
func (m *BrowserManager) ObserveInteractionPostcondition(ctx context.Context, req browser.InteractionObserveRequest, expectedURL string) (InteractionPostcondition, error) {
	if err := validateInteractionSessionBinding(ctx, req.Context.SessionRef); err != nil {
		return InteractionPostcondition{}, err
	}
	return executeWithRecoveryResult(ctx, m, "interaction_observe_postcondition", func() (InteractionPostcondition, error) {
		if !m.isRunning() {
			return InteractionPostcondition{}, shared.ErrServiceUnavailable("browser-manager")
		}
		current, err := m.currentInteractionURL(ctx)
		if err != nil || current != expectedURL {
			return InteractionPostcondition{}, fmt.Errorf("interaction postcondition requires the exact current Twenty detail URL")
		}
		var heading *shared.GetTextResult
		if m.interactionH3TextFn != nil {
			heading, err = m.interactionH3TextFn(m.ensureSessionContext(ctx), shared.GetTextRequest{Selector: "h3", Timeout: req.Budget.WaitMS})
		} else if m.client != nil {
			heading, err = m.client.ReadVisibleInteractionH3(m.ensureSessionContext(ctx), req, expectedURL)
		} else {
			return InteractionPostcondition{}, fmt.Errorf("interaction observe cannot read h3: browser client unavailable")
		}
		if err != nil || heading == nil || strings.TrimSpace(heading.Text) == "" {
			return InteractionPostcondition{}, fmt.Errorf("interaction postcondition requires a visible h3")
		}
		confirmedURL, err := m.currentInteractionURL(ctx)
		if err != nil || confirmedURL != current {
			return InteractionPostcondition{}, fmt.Errorf("interaction postcondition URL changed during observation")
		}
		var random [12]byte
		if _, err := rand.Read(random[:]); err != nil {
			return InteractionPostcondition{}, fmt.Errorf("mint interaction observation reference: %w", err)
		}
		return InteractionPostcondition{
			URL: confirmedURL, ObservationRef: "observation-server-" + hex.EncodeToString(random[:]),
			VisibleHeading: strings.TrimSpace(heading.Text),
		}, nil
	})
}

// ReplayOpportunity derives a detail URL from the currently bound Twenty
// opportunity list origin. The caller supplies only the business identifier;
// arbitrary origin/URL pairs are not accepted as proof of the target.
func (m *BrowserManager) ReplayOpportunity(ctx context.Context, opportunityID string, req browser.InteractionObserveRequest) (*browser.InteractionReplayResponse, error) {
	return m.replayOpportunity(ctx, opportunityID, req, req.RequestRef)
}

// PreflightLeasedOpportunity proves the currently bound list document is still
// a valid source for the requested target. It is intentionally read-only: a
// caller must complete this check before asking the authority to begin, and
// DispatchLeasedOpportunity repeats it immediately before navigation to close
// the resulting time-of-check/time-of-use window.
func (m *BrowserManager) PreflightLeasedOpportunity(ctx context.Context, opportunityID string, req browser.InteractionObserveRequest, expectedDetailURL string) error {
	if err := browser.ValidateInteractionObserveRequest(req); err != nil {
		return shared.ErrValidation(err.Error())
	}
	if err := validateInteractionSessionBinding(ctx, req.Context.SessionRef); err != nil {
		return err
	}
	if req.Context.DocumentGeneration == 2147483647 || expectedDetailURL == "" {
		return shared.ErrValidation("interaction replay requires a fresh document generation and bound detail URL")
	}
	ctx, cancel := context.WithTimeout(m.ensureSessionContext(ctx), time.Duration(req.Budget.DeadlineMS)*time.Millisecond)
	defer cancel()
	if !m.isRunning() {
		return shared.ErrServiceUnavailable("browser-manager")
	}
	current, err := m.currentInteractionURL(ctx)
	if err != nil {
		return fmt.Errorf("interaction replay cannot prove current page binding: %w", err)
	}
	target, err := opportunityDetailURL(current, opportunityID)
	if err != nil || target != expectedDetailURL {
		return fmt.Errorf("interaction replay requires the configured Twenty list origin")
	}
	// Revalidate the exact list document before dispatch. A successful
	// post-navigation observation cannot retroactively authorize a stale one.
	observe := m.interactionObserveFn
	if observe == nil && m.client != nil {
		observe = m.client.ObserveInteraction
	}
	if observe == nil {
		return shared.ErrServiceUnavailable("browser-client")
	}
	observed, err := observe(ctx, req)
	if err != nil {
		return fmt.Errorf("interaction replay refused stale list observation: %w", err)
	}
	if observed == nil || observed.Status != "completed" {
		return fmt.Errorf("interaction replay requires a completed list observation before dispatch")
	}
	if err := m.checkOpportunityListAnchor(ctx, opportunityID, time.Duration(req.Budget.WaitMS)*time.Millisecond); err != nil {
		return fmt.Errorf("interaction replay refused before navigation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// DispatchLeasedOpportunity consumes one dispatch decision from the shared
// authority. The durable lease owns replay control, including uncertain effects
// that a different connector may reconcile while MCP Browser is offline.
func (m *BrowserManager) DispatchLeasedOpportunity(ctx context.Context, opportunityID string, req browser.InteractionObserveRequest, expectedDetailURL string) (*browser.InteractionReplayResponse, error) {
	if err := m.PreflightLeasedOpportunity(ctx, opportunityID, req, expectedDetailURL); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(m.ensureSessionContext(ctx), time.Duration(req.Budget.DeadlineMS)*time.Millisecond)
	defer cancel()
	current, err := m.currentInteractionURL(ctx)
	if err != nil {
		return nil, fmt.Errorf("interaction replay cannot prove current page binding: %w", err)
	}
	target, err := opportunityDetailURL(current, opportunityID)
	if err != nil || target != expectedDetailURL {
		return nil, fmt.Errorf("interaction replay requires the configured Twenty list origin")
	}
	return m.replayInteractionLocked(ctx, "", target, req)
}

func (m *BrowserManager) replayOpportunity(ctx context.Context, opportunityID string, req browser.InteractionObserveRequest, correlation string) (*browser.InteractionReplayResponse, error) {
	opportunityID = strings.ToLower(strings.TrimSpace(opportunityID))
	if !validOpportunityID(opportunityID) {
		return nil, shared.ErrValidation("opportunity_id must be a UUID")
	}
	if err := browser.ValidateInteractionObserveRequest(req); err != nil {
		return nil, shared.ErrValidation(err.Error())
	}
	if req.Context.DocumentGeneration == 2147483647 {
		return nil, shared.ErrValidation("interaction replay requires room for a new document generation")
	}
	if strings.TrimSpace(req.Context.SessionRef) == "" {
		return nil, shared.ErrValidation("interaction replay requires context.session_ref")
	}
	if err := validateInteractionSessionBinding(ctx, req.Context.SessionRef); err != nil {
		return nil, err
	}

	fingerprint, err := interactionReplayFingerprint(opportunityID, req)
	if err != nil {
		return nil, err
	}
	replayCtx, cancel := context.WithTimeout(m.ensureSessionContext(ctx), time.Duration(req.Budget.DeadlineMS)*time.Millisecond)
	defer cancel()
	return executeWithRecoveryResult(replayCtx, m, "interaction_replay", func() (*browser.InteractionReplayResponse, error) {
		sessionKey := normalizeSessionKey(m.sessionKey(ctx))
		cacheKey := sessionKey + "\x00" + correlation
		targetKey := interactionReplayTargetKey(sessionKey, opportunityID)
		m.interactionMu.Lock()
		cached, found := m.interactionReplays[cacheKey]
		leasedBy := m.interactionReplayLeases[targetKey]
		m.interactionMu.Unlock()
		if found {
			if cached.fingerprint != fingerprint {
				return nil, shared.ErrValidation("interaction replay request_ref already used with a different payload")
			}
			if cached.state == interactionReplayCompleted {
				return cached.response, nil
			}
			return m.reconcileInteractionLocked(replayCtx, cacheKey, cached, req)
		}
		if leasedBy != "" && leasedBy != cacheKey {
			return nil, fmt.Errorf("interaction replay target is reserved by an uncertain request; reconcile request_ref %q first", strings.TrimPrefix(leasedBy, sessionKey+"\x00"))
		}
		currentURL, err := m.currentInteractionURL(replayCtx)
		if err != nil {
			return nil, fmt.Errorf("interaction replay cannot prove current page binding: %w", err)
		}
		targetURL, err := opportunityDetailURL(currentURL, opportunityID)
		if err != nil {
			return nil, err
		}
		if err := m.checkOpportunityListAnchor(replayCtx, opportunityID, time.Duration(req.Budget.WaitMS)*time.Millisecond); err != nil {
			return nil, fmt.Errorf("interaction replay refused before navigation: %w", err)
		}
		if err := m.beginInteractionReplay(cacheKey, interactionReplayEntry{
			fingerprint: fingerprint,
			sessionKey:  sessionKey,
			targetKey:   targetKey,
			expectedURL: targetURL,
			state:       interactionReplayPending,
		}); err != nil {
			return nil, err
		}
		return m.replayInteractionLocked(replayCtx, cacheKey, targetURL, req)
	})
}

func (m *BrowserManager) checkOpportunityListAnchor(ctx context.Context, opportunityID string, wait time.Duration) error {
	if m.interactionAnchorFn != nil {
		return m.interactionAnchorFn(m.ensureSessionContext(ctx), opportunityID, wait)
	}
	if m.client == nil {
		return fmt.Errorf("interaction replay cannot check list anchor: browser client unavailable")
	}
	return m.client.CheckOpportunityListAnchor(m.ensureSessionContext(ctx), opportunityID, wait)
}

func (m *BrowserManager) replayInteractionLocked(ctx context.Context, cacheKey, url string, req browser.InteractionObserveRequest) (*browser.InteractionReplayResponse, error) {
	if !m.isRunning() {
		m.removeInteractionReplay(cacheKey)
		return nil, shared.ErrServiceUnavailable("browser-manager")
	}
	var navigate func(context.Context, shared.NavigateRequest) (*shared.NavigateResult, error)
	if m.interactionNavigateFn != nil {
		navigate = m.interactionNavigateFn
	} else if m.client == nil {
		m.removeInteractionReplay(cacheKey)
		return nil, shared.ErrServiceUnavailable("browser-client")
	} else if cacheKey == "" {
		navigate = m.client.NavigateInteractionOnce
	} else {
		navigate = m.client.Navigate
	}
	navigation, navErr := navigate(m.ensureSessionContext(ctx), shared.NavigateRequest{URL: url, Timeout: req.Budget.DeadlineMS})
	if navErr != nil {
		m.markInteractionUncertain(cacheKey, nil)
		return nil, navErr
	}
	if navigation == nil || navigation.URL != url {
		actual := ""
		if navigation != nil {
			actual = navigation.URL
		}
		m.markInteractionUncertain(cacheKey, navigation)
		return nil, fmt.Errorf("interaction replay final URL mismatch: expected %q, got %q", url, actual)
	}
	confirmedURL, urlErr := m.currentInteractionURL(ctx)
	if urlErr != nil || confirmedURL != url {
		m.markInteractionUncertain(cacheKey, navigation)
		if urlErr != nil {
			return nil, fmt.Errorf("interaction replay cannot prove final URL independently: %w", urlErr)
		}
		return nil, fmt.Errorf("interaction replay final URL mismatch after navigation: expected %q, got %q", url, confirmedURL)
	}
	m.markInteractionNavigation(cacheKey, navigation)
	if err := m.waitForInteractionH3(ctx, req); err != nil {
		m.markInteractionUncertain(cacheKey, navigation)
		return nil, err
	}
	observation, observeErr := m.observeInteractionFresh(ctx, req, url)
	if observeErr != nil {
		m.markInteractionUncertain(cacheKey, navigation)
		return nil, observeErr
	}
	if observation == nil || observation.Status != "completed" {
		m.markInteractionUncertain(cacheKey, navigation)
		return nil, fmt.Errorf("interaction replay observation did not complete")
	}
	confirmedURL, urlErr = m.currentInteractionURL(ctx)
	if urlErr != nil || confirmedURL != url {
		m.markInteractionUncertain(cacheKey, navigation)
		if urlErr != nil {
			return nil, fmt.Errorf("interaction replay cannot prove URL after observation: %w", urlErr)
		}
		return nil, fmt.Errorf("interaction replay URL changed during observation: expected %q, got %q", url, confirmedURL)
	}
	response := &browser.InteractionReplayResponse{Navigation: navigation, Observation: observation}

	m.interactionMu.Lock()
	if entry, ok := m.interactionReplays[cacheKey]; ok {
		entry.navigation = navigation
		entry.response = response
		entry.state = interactionReplayCompleted
		m.interactionReplays[cacheKey] = entry
		delete(m.interactionReplayLeases, entry.targetKey)
	}
	m.interactionMu.Unlock()
	return response, nil
}

func (m *BrowserManager) reconcileInteractionLocked(ctx context.Context, cacheKey string, entry interactionReplayEntry, req browser.InteractionObserveRequest) (*browser.InteractionReplayResponse, error) {
	currentURL, err := m.currentInteractionURL(ctx)
	if err != nil {
		return nil, fmt.Errorf("interaction replay reconciliation cannot prove current URL: %w", err)
	}
	if currentURL != entry.expectedURL {
		return nil, fmt.Errorf("interaction replay is uncertain; expected exact detail URL %q before reconciliation, got %q", entry.expectedURL, currentURL)
	}
	if err := m.waitForInteractionH3(ctx, req); err != nil {
		return nil, fmt.Errorf("interaction replay reconciliation: %w", err)
	}
	observation, observeErr := m.observeInteractionFresh(ctx, req, entry.expectedURL)
	if observeErr != nil {
		return nil, observeErr
	}
	if observation == nil || observation.Status != "completed" {
		return nil, fmt.Errorf("interaction replay reconciliation observation did not complete")
	}
	confirmedURL, urlErr := m.currentInteractionURL(ctx)
	if urlErr != nil || confirmedURL != entry.expectedURL {
		if urlErr != nil {
			return nil, fmt.Errorf("interaction replay cannot prove URL after reconciliation observation: %w", urlErr)
		}
		return nil, fmt.Errorf("interaction replay URL changed during reconciliation: expected %q, got %q", entry.expectedURL, confirmedURL)
	}
	navigation := entry.navigation
	if navigation == nil {
		navigation = &shared.NavigateResult{URL: entry.expectedURL}
	}
	response := &browser.InteractionReplayResponse{Navigation: navigation, Observation: observation}
	m.interactionMu.Lock()
	if current, ok := m.interactionReplays[cacheKey]; ok {
		current.response = response
		current.navigation = navigation
		current.state = interactionReplayCompleted
		m.interactionReplays[cacheKey] = current
		delete(m.interactionReplayLeases, current.targetKey)
	}
	m.interactionMu.Unlock()
	return response, nil
}

func (m *BrowserManager) waitForInteractionH3(ctx context.Context, req browser.InteractionObserveRequest) error {
	var waitForSelector func(context.Context, shared.WaitForSelectorRequest) (*shared.WaitForSelectorResult, error)
	if m.interactionWaitFn != nil {
		waitForSelector = m.interactionWaitFn
	} else if m.client == nil {
		return fmt.Errorf("interaction replay cannot verify h3: browser client unavailable")
	} else {
		waitForSelector = m.client.WaitForSelector
	}
	ready, waitErr := waitForSelector(m.ensureSessionContext(ctx), shared.WaitForSelectorRequest{
		Selector: "h3",
		CSSOnly:  true,
		State:    "visible",
		Timeout:  req.Budget.WaitMS,
	})
	if waitErr != nil {
		return fmt.Errorf("interaction replay h3 readiness: %w", waitErr)
	}
	if ready == nil || !ready.Found {
		return fmt.Errorf("interaction replay h3 readiness timed out")
	}
	return nil
}

func (m *BrowserManager) observeInteractionFresh(ctx context.Context, req browser.InteractionObserveRequest, verifiedDetailURL string) (*browser.InteractionObserveResponse, error) {
	var observe func(context.Context, browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error)
	if m.client == nil && m.interactionObserveFn == nil {
		return nil, fmt.Errorf("interaction replay cannot observe: browser client unavailable")
	}
	if m.client != nil {
		observe = m.client.ObserveInteraction
	}
	if m.interactionObserveFn != nil {
		observe = m.interactionObserveFn
	}
	// The caller's observation belongs to the list. The detail document gets
	// its own references after an independent check of the actual CDP URL.
	// Keep them stable across reconciliation of the same operation.
	route := sha256.Sum256([]byte(verifiedDetailURL))
	document := sha256.Sum256([]byte(req.Context.DocumentRef + "\x00" + req.RequestRef + "\x00" + verifiedDetailURL))
	req.Context.RouteRef = fmt.Sprintf("route-twenty-%x", route)
	req.Context.DocumentRef = fmt.Sprintf("document-twenty-%x", document)
	req.Context.ObservationRef = fmt.Sprintf("observation-twenty-%x", document)
	req.Context.DocumentGeneration++
	return observe(m.ensureSessionContext(ctx), req)
}

func (m *BrowserManager) beginInteractionReplay(cacheKey string, entry interactionReplayEntry) error {
	m.interactionMu.Lock()
	defer m.interactionMu.Unlock()
	if m.interactionReplays == nil {
		m.interactionReplays = make(map[string]interactionReplayEntry)
	}
	if m.interactionReplayLeases == nil {
		m.interactionReplayLeases = make(map[string]string)
	}
	if currentKey := m.interactionReplayLeases[entry.targetKey]; currentKey != "" && currentKey != cacheKey {
		if current, ok := m.interactionReplays[currentKey]; ok && current.state != interactionReplayCompleted {
			return fmt.Errorf("interaction replay target is already reserved by an uncertain request")
		}
		delete(m.interactionReplayLeases, entry.targetKey)
	}
	if replayCountForSession(m.interactionReplays, entry.sessionKey) >= 256 {
		for key, current := range m.interactionReplays {
			if (current.sessionKey == entry.sessionKey || strings.HasPrefix(key, entry.sessionKey+"\x00")) && current.state == interactionReplayCompleted {
				delete(m.interactionReplays, key)
				if m.interactionReplayLeases[current.targetKey] == key {
					delete(m.interactionReplayLeases, current.targetKey)
				}
				break
			}
		}
		if replayCountForSession(m.interactionReplays, entry.sessionKey) >= 256 {
			return fmt.Errorf("interaction replay idempotency cache is full for session %q", entry.sessionKey)
		}
	}
	m.interactionReplays[cacheKey] = entry
	m.interactionReplayLeases[entry.targetKey] = cacheKey
	return nil
}

func (m *BrowserManager) markInteractionNavigation(cacheKey string, navigation *shared.NavigateResult) {
	m.interactionMu.Lock()
	defer m.interactionMu.Unlock()
	if entry, ok := m.interactionReplays[cacheKey]; ok {
		entry.navigation = navigation
		m.interactionReplays[cacheKey] = entry
	}
}

func (m *BrowserManager) markInteractionUncertain(cacheKey string, navigation *shared.NavigateResult) {
	m.interactionMu.Lock()
	defer m.interactionMu.Unlock()
	if entry, ok := m.interactionReplays[cacheKey]; ok {
		if navigation != nil {
			entry.navigation = navigation
		}
		entry.state = interactionReplayUncertain

		m.interactionReplays[cacheKey] = entry
		if m.interactionReplayLeases == nil {
			m.interactionReplayLeases = make(map[string]string)
		}
		m.interactionReplayLeases[entry.targetKey] = cacheKey
	}
}

func (m *BrowserManager) removeInteractionReplay(cacheKey string) {
	m.interactionMu.Lock()
	defer m.interactionMu.Unlock()
	entry, ok := m.interactionReplays[cacheKey]
	if !ok {
		return
	}
	delete(m.interactionReplays, cacheKey)
	if m.interactionReplayLeases[entry.targetKey] == cacheKey {
		delete(m.interactionReplayLeases, entry.targetKey)
	}
}

func replayCountForSession(entries map[string]interactionReplayEntry, sessionKey string) int {
	count := 0
	for key, entry := range entries {
		if entry.sessionKey == sessionKey && sessionKey != "" ||
			(sessionKey == "" && entry.sessionKey == "") ||
			strings.HasPrefix(key, sessionKey+"\x00") {
			count++
		}
	}
	return count
}

func interactionReplayTargetKey(sessionKey, opportunityID string) string {
	return sessionKey + "\x00" + strings.ToLower(opportunityID)
}

func interactionReplayFingerprint(identity string, req browser.InteractionObserveRequest) (string, error) {
	fingerprintBytes, err := json.Marshal(struct {
		Identity string                            `json:"identity"`
		Request  browser.InteractionObserveRequest `json:"request"`
	}{Identity: identity, Request: req})
	if err != nil {
		return "", fmt.Errorf("interaction replay fingerprint: %w", err)
	}
	return string(fingerprintBytes), nil
}

func (m *BrowserManager) currentInteractionURL(ctx context.Context) (string, error) {
	if m.interactionGetURLFn != nil {
		return m.interactionGetURLFn(m.ensureSessionContext(ctx))
	}
	return m.client.GetURL(m.ensureSessionContext(ctx))
}

func opportunityDetailURL(currentURL, opportunityID string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(currentURL))
	if err != nil || u.Scheme == "" || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", shared.ErrValidation("interaction replay requires an http(s) Twenty list URL")
	}
	path := strings.TrimRight(u.Path, "/")
	if path != "/objects/opportunities" && path != "/objects/opportunity" && path != "/object/opportunity" {
		return "", shared.ErrValidation("interaction replay requires the bound Twenty opportunity list route")
	}
	u.Path = "/object/opportunity/" + opportunityID
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

var opportunityIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

func validOpportunityID(value string) bool {
	return opportunityIDPattern.MatchString(strings.TrimSpace(value))
}

func validateInteractionSessionBinding(ctx context.Context, sessionRef string) error {
	if normalizeSessionKey(sessionRef) != normalizeSessionKey(shared.SessionKeyFromContext(ctx)) {
		return shared.ErrValidation("interaction session_ref does not match the bound MCP session_key")
	}
	return nil
}

// Name returns the manager name
func (m *BrowserManager) Name() string {
	return "BrowserManager"
}

// Health checks the health of the browser manager
func (m *BrowserManager) Health(ctx context.Context) error {
	if !m.isRunning() {
		return fmt.Errorf("browser manager not running")
	}

	status := m.client.PoolStatus()
	if status.ConnectedCount == 0 {
		return fmt.Errorf("browser not connected")
	}

	return nil
}

// GetClient returns the browser client
func (m *BrowserManager) GetClient() shared.BrowserClient {
	return m.client
}

// Navigate navigates to a URL
func (m *BrowserManager) Navigate(ctx context.Context, req shared.NavigateRequest) (*shared.NavigateResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "navigate", func() (*shared.NavigateResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		m.logger.Debug("navigating", zap.String("url", req.URL))
		result, err := m.client.Navigate(m.ensureSessionContext(ctx), req)
		if err == nil {
			m.clearSnapshotRefs(sessionKey)
		}
		return result, err
	})
}

// Click clicks on an element
func (m *BrowserManager) Click(ctx context.Context, req shared.ClickRequest) (*shared.ClickResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "click", func() (*shared.ClickResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		element, err := m.resolveElement(sessionKey, req.Selector, req.Ref)
		if err != nil {
			return nil, err
		}
		resolved := req
		resolved.Selector, resolved.Ref, resolved.Target = element.Selector, element.Ref, element.Target

		m.logger.Debug("clicking", zap.String("selector", resolved.Selector), zap.String("ref", resolved.Ref))
		before, events := m.startFeedback(ctx, req.Feedback)
		defer events.Stop()
		var previous string
		if req.Feedback && before != nil && !shared.IsProfileSessionKey(sessionKey) {
			if live, e := m.client.GetURL(m.ensureSessionContext(ctx)); e == nil && live == before.URL {
				previous = live
			}
		}
		result, err := m.client.Click(m.ensureSessionContext(ctx), resolved)
		if err == nil && result != nil && req.Feedback {
			result.Feedback = m.observeFeedback(ctx, before, nil)
			if previous != "" && result.Feedback.URLChanged {
				result.Feedback.CanRestoreView = m.rememberView(sessionKey, previous)
			}
			events.Report(result.Feedback)
		}
		return result, err
	})
}

// Fill fills in a form field
func (m *BrowserManager) Fill(ctx context.Context, req shared.FillRequest) (*shared.FillResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "fill", func() (*shared.FillResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		element, err := m.resolveElement(sessionKey, req.Selector, req.Ref)
		if err != nil {
			return nil, err
		}
		resolved := req
		resolved.Selector, resolved.Ref, resolved.Target = element.Selector, element.Ref, element.Target

		m.logger.Debug("filling", zap.String("selector", resolved.Selector), zap.String("ref", resolved.Ref))
		before, events := m.startFeedback(ctx, req.Feedback)
		defer events.Stop()
		result, err := m.client.Fill(m.ensureSessionContext(ctx), resolved)
		if err == nil && result != nil && req.Feedback {
			result.Feedback = m.observeFeedback(ctx, before, []string{req.Value})
			events.Report(result.Feedback)
		}
		return result, err
	})
}

// GetText extracts text from an element
func (m *BrowserManager) GetText(ctx context.Context, req shared.GetTextRequest) (*shared.GetTextResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "get_text", func() (*shared.GetTextResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		selector, err := m.resolveSelector(sessionKey, req.Selector, req.Ref)
		if err != nil {
			return nil, err
		}
		req.Selector = selector

		m.logger.Debug("getting text", zap.String("selector", req.Selector))
		return m.client.GetText(m.ensureSessionContext(ctx), req)
	})
}

// GetHTML extracts HTML from an element or page
func (m *BrowserManager) GetHTML(ctx context.Context, req shared.GetHTMLRequest) (*shared.GetHTMLResult, error) {
	return executeWithRecoveryResult(ctx, m, "get_html", func() (*shared.GetHTMLResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		m.logger.Debug("getting HTML", zap.String("selector", req.Selector))
		return m.client.GetHTML(m.ensureSessionContext(ctx), req)
	})
}

// Screenshot takes a screenshot
func (m *BrowserManager) Screenshot(ctx context.Context, req shared.ScreenshotRequest) (*shared.ScreenshotResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "screenshot", func() (*shared.ScreenshotResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		if req.Ref != "" || strings.HasPrefix(req.Selector, "@") {
			selector, err := m.resolveSelector(sessionKey, req.Selector, req.Ref)
			if err != nil {
				return nil, err
			}
			req.Selector = selector
		}

		m.logger.Debug("taking screenshot")
		return m.client.Screenshot(m.ensureSessionContext(ctx), req)
	})
}

// Evaluate evaluates JavaScript
func (m *BrowserManager) Evaluate(ctx context.Context, req shared.EvaluateRequest) (*shared.EvaluateResult, error) {
	return executeWithRecoveryResult(ctx, m, "evaluate", func() (*shared.EvaluateResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		m.logger.Debug("evaluating script")
		return m.client.Evaluate(m.ensureSessionContext(ctx), req)
	})
}

// WaitForSelector waits for a selector
func (m *BrowserManager) WaitForSelector(ctx context.Context, req shared.WaitForSelectorRequest) (*shared.WaitForSelectorResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "wait_for_selector", func() (*shared.WaitForSelectorResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		selector, err := m.resolveSelector(sessionKey, req.Selector, req.Ref)
		if err != nil {
			return nil, err
		}
		req.Selector = selector

		m.logger.Debug("waiting for selector", zap.String("selector", req.Selector))
		return m.client.WaitForSelector(m.ensureSessionContext(ctx), req)
	})
}

// GetPageInfo returns current page information
func (m *BrowserManager) GetPageInfo(ctx context.Context) (*shared.PageInfo, error) {
	return executeWithRecoveryResult(ctx, m, "get_page_info", func() (*shared.PageInfo, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		return m.client.GetPageInfo(m.ensureSessionContext(ctx))
	})
}

// GoBack navigates back
func (m *BrowserManager) GoBack(ctx context.Context) error {
	sessionKey := m.sessionKey(ctx)
	return m.executeWithRecovery(ctx, "go_back", func() error {
		if !m.isRunning() {
			return shared.ErrServiceUnavailable("browser-manager")
		}

		m.logger.Debug("navigating back")
		err := m.client.GoBack(m.ensureSessionContext(ctx))
		if err == nil {
			m.clearSnapshotRefs(sessionKey)
		}
		return err
	})
}

// GoForward navigates forward
func (m *BrowserManager) GoForward(ctx context.Context) error {
	sessionKey := m.sessionKey(ctx)
	return m.executeWithRecovery(ctx, "go_forward", func() error {
		if !m.isRunning() {
			return shared.ErrServiceUnavailable("browser-manager")
		}

		m.logger.Debug("navigating forward")
		err := m.client.GoForward(m.ensureSessionContext(ctx))
		if err == nil {
			m.clearSnapshotRefs(sessionKey)
		}
		return err
	})
}

// Reload reloads the page
func (m *BrowserManager) Reload(ctx context.Context) error {
	sessionKey := m.sessionKey(ctx)
	return m.executeWithRecovery(ctx, "reload", func() error {
		if !m.isRunning() {
			return shared.ErrServiceUnavailable("browser-manager")
		}

		m.logger.Debug("reloading page")
		err := m.client.Reload(m.ensureSessionContext(ctx))
		if err == nil {
			m.clearSnapshotRefs(sessionKey)
		}
		return err
	})
}

// SelectOption selects an option
func (m *BrowserManager) SelectOption(ctx context.Context, req shared.SelectOptionRequest) (*shared.SelectOptionResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "select_option", func() (*shared.SelectOptionResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		element, err := m.resolveElement(sessionKey, req.Selector, req.Ref)
		if err != nil {
			return nil, err
		}
		resolved := req
		resolved.Selector, resolved.Ref, resolved.Target = element.Selector, element.Ref, element.Target

		m.logger.Debug("selecting option", zap.String("selector", resolved.Selector), zap.String("ref", resolved.Ref))
		before, events := m.startFeedback(ctx, req.Feedback)
		defer events.Stop()
		result, err := m.client.SelectOption(m.ensureSessionContext(ctx), resolved)
		if err == nil && result != nil && req.Feedback {
			result.Feedback = m.observeFeedback(ctx, before, req.Values)
			events.Report(result.Feedback)
		}
		return result, err
	})
}

// Scroll scrolls the page or element
func (m *BrowserManager) Scroll(ctx context.Context, req shared.ScrollRequest) (*shared.ScrollResult, error) {
	return executeWithRecoveryResult(ctx, m, "scroll", func() (*shared.ScrollResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		m.logger.Debug("scrolling")
		return m.client.Scroll(m.ensureSessionContext(ctx), req)
	})
}

// GetAttribute gets an attribute from an element
func (m *BrowserManager) GetAttribute(ctx context.Context, req shared.GetAttributeRequest) (*shared.GetAttributeResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "get_attribute", func() (*shared.GetAttributeResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		selector, err := m.resolveSelector(sessionKey, req.Selector, req.Ref)
		if err != nil {
			return nil, err
		}
		req.Selector = selector

		m.logger.Debug("getting attribute", zap.String("selector", req.Selector), zap.String("attribute", req.Attribute))
		return m.client.GetAttribute(m.ensureSessionContext(ctx), req)
	})
}

// GetMarkdown extracts page content as Markdown
func (m *BrowserManager) GetMarkdown(ctx context.Context, req shared.GetMarkdownRequest) (*shared.GetMarkdownResult, error) {
	return executeWithRecoveryResult(ctx, m, "get_markdown", func() (*shared.GetMarkdownResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		m.logger.Debug("getting markdown", zap.String("strategy", req.Strategy))
		return m.client.GetMarkdown(m.ensureSessionContext(ctx), req)
	})
}

// Snapshot captures the current page interactive elements and assigns compact refs.
func (m *BrowserManager) Snapshot(ctx context.Context, req shared.SnapshotRequest) (*shared.SnapshotResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "snapshot", func() (*shared.SnapshotResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		result, err := m.client.Snapshot(m.ensureSessionContext(ctx), req)
		if err != nil {
			return nil, err
		}

		m.storeSnapshotRefs(sessionKey, result)
		return result, nil
	})
}

// Find searches semantic elements from the current snapshot.
func (m *BrowserManager) Find(ctx context.Context, req shared.FindRequest) (*shared.FindResult, error) {
	if strings.TrimSpace(req.By) == "" {
		return nil, shared.ErrValidation("find.by is required")
	}
	if strings.TrimSpace(req.Value) == "" {
		return nil, shared.ErrValidation("find.value is required")
	}
	if req.MaxResults <= 0 {
		req.MaxResults = 10
	}

	sessionKey := m.sessionKey(ctx)
	elements := m.getSnapshotElements(sessionKey)
	if len(elements) == 0 {
		// Lazy snapshot fallback so find can work even if no explicit snapshot call happened yet.
		if _, err := m.Snapshot(ctx, shared.SnapshotRequest{Format: "compact", MaxElements: 200}); err != nil {
			return nil, err
		}
		elements = m.getSnapshotElements(sessionKey)
	}

	by := strings.ToLower(strings.TrimSpace(req.By))
	needle := strings.TrimSpace(req.Value)
	nameNeedle := strings.TrimSpace(req.Name)

	matches := make([]shared.FindMatch, 0, len(elements))
	for _, el := range elements {
		score := matchScore(by, needle, nameNeedle, req.Exact, el)
		if score <= 0 {
			continue
		}
		matches = append(matches, shared.FindMatch{
			Ref:      el.Ref,
			Score:    score,
			Role:     el.Role,
			Name:     el.Name,
			Selector: el.Selector,
		})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score == matches[j].Score {
			return matches[i].Ref < matches[j].Ref
		}
		return matches[i].Score > matches[j].Score
	})

	diagnostic := diagnoseFind(req, elements, matches)
	if len(matches) > req.MaxResults {
		matches = matches[:req.MaxResults]
	}

	return &shared.FindResult{
		Diagnostic: diagnostic,
		By:         by,
		Value:      needle,
		Name:       nameNeedle,
		Count:      len(matches),
		Matches:    matches,
	}, nil
}

// GetStatus returns the current status of the browser connection.
func (m *BrowserManager) GetStatus(ctx context.Context) *shared.BrowserStatus {
	sessionKey := m.sessionKey(ctx)
	pool := m.client.PoolStatus()

	m.refsMu.RLock()
	state, ok := m.snapshotBySess[sessionKey]
	m.refsMu.RUnlock()

	status := &shared.BrowserStatus{
		ManagerRunning:   m.isRunning(),
		BrowserConnected: pool.ConnectedCount > 0,
		CDPEndpoint:      m.config.CDPEndpoint,
		PoolMode:         pool.Mode,
		PoolSize:         pool.TotalInstances,
		ActiveSessions:   pool.ActiveSessions,
		SessionKey:       sessionKey,
	}
	if ok && state != nil {
		status.SnapshotID = state.currentSnapshotID
		status.SnapshotURL = state.currentSnapshotURL
		status.RefCount = len(state.refElements)
	}
	return status
}

// Reconnect attempts to reconnect to the browser
func (m *BrowserManager) Reconnect(ctx context.Context) error {
	if !m.isRunning() {
		return shared.ErrServiceUnavailable("browser-manager")
	}

	m.logger.Info("attempting to reconnect to browser")

	sessionKey := m.sessionKey(ctx)
	connectCtx := m.baseCtx
	if connectCtx == nil {
		connectCtx = ctx
	}
	connectCtx = shared.WithSessionKey(connectCtx, sessionKey)

	if err := m.client.Reconnect(connectCtx); err != nil {
		m.logger.Error("failed to reconnect to browser", zap.Error(err))
		return fmt.Errorf("failed to reconnect: %w", err)
	}
	m.clearSnapshotRefs(sessionKey)

	m.logger.Info("successfully reconnected to browser")
	return nil
}

// EnsureConnected ensures the browser is connected, attempting to connect if not
func (m *BrowserManager) EnsureConnected(ctx context.Context) error {
	if !m.isRunning() {
		return shared.ErrServiceUnavailable("browser-manager")
	}

	m.logger.Debug("ensuring browser connection")
	sessionKey := m.sessionKey(ctx)
	connectCtx := m.baseCtx
	if connectCtx == nil {
		connectCtx = ctx
	}
	connectCtx = shared.WithSessionKey(connectCtx, sessionKey)

	if err := m.client.Connect(connectCtx); err != nil {
		return fmt.Errorf("browser not available: %w", err)
	}

	return nil
}

func (m *BrowserManager) operationMaxAttempts() int {
	if !m.config.AutoReconnect {
		return 1
	}
	attempts := m.config.ReconnectRetries + 1
	if attempts < 1 {
		return 1
	}
	return attempts
}

func (m *BrowserManager) ensureConnected(ctx context.Context) error {
	if m.ensureConnectedFn != nil {
		return m.ensureConnectedFn(ctx)
	}
	return m.EnsureConnected(ctx)
}

func (m *BrowserManager) reconnect(ctx context.Context) error {
	if m.reconnectFn != nil {
		return m.reconnectFn(ctx)
	}
	return m.Reconnect(ctx)
}

func (m *BrowserManager) isRecoverableBrowserError(err error) bool {
	return shared.IsTransientBrowserError(err)
}

func (m *BrowserManager) executeWithRecovery(ctx context.Context, action string, op func() error) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	maxAttempts := m.operationMaxAttempts()
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := m.ensureConnected(ctx); err != nil {
			return err
		}

		err := op()
		if err == nil {
			return nil
		}
		lastErr = err

		if attempt == maxAttempts || !m.isRecoverableBrowserError(err) {
			break
		}

		m.logger.Warn("browser action failed, reconnecting before retry",
			zap.String("action", action),
			zap.Int("attempt", attempt),
			zap.Int("max_attempts", maxAttempts),
			zap.Error(err))

		// Prefer the long-lived manager context so a cancelled request does not
		// abort reconnect after a transient CDP failure.
		reconnectCtx := m.baseCtx
		if reconnectCtx == nil {
			reconnectCtx = context.Background()
		}
		reconnectCtx = shared.WithSessionKey(reconnectCtx, m.sessionKey(ctx))

		if reconnectErr := m.reconnect(reconnectCtx); reconnectErr != nil {
			m.logger.Warn("browser reconnect failed",
				zap.String("action", action),
				zap.Error(reconnectErr))
			break
		}
	}

	return lastErr
}

func executeWithRecoveryResult[T any](ctx context.Context, m *BrowserManager, action string, op func() (T, error)) (T, error) {
	var (
		result T
		zero   T
	)

	err := m.executeWithRecovery(ctx, action, func() error {
		var opErr error
		result, opErr = op()
		return opErr
	})
	if err != nil {
		return zero, err
	}

	return result, nil
}

func (m *BrowserManager) storeSnapshotRefs(sessionKey string, snapshot *shared.SnapshotResult) {
	if snapshot == nil {
		return
	}
	sessionKey = normalizeSessionKey(sessionKey)

	refs := make(map[string]shared.SnapshotElement, len(snapshot.Elements))
	for _, el := range snapshot.Elements {
		refs[el.Ref] = el
	}

	m.refsMu.Lock()
	defer m.refsMu.Unlock()
	state := m.sessionState(sessionKey)
	state.previousViewURL = ""
	state.currentSnapshotID = snapshot.SnapshotID
	state.currentSnapshotURL = snapshot.URL
	state.truncated = snapshot.Truncated
	state.refElements = refs
	state.snapshotElements = append([]shared.SnapshotElement(nil), snapshot.Elements...)
}

func (m *BrowserManager) clearSnapshotRefs(sessionKey string) {
	sessionKey = normalizeSessionKey(sessionKey)

	m.refsMu.Lock()
	defer m.refsMu.Unlock()
	delete(m.snapshotBySess, sessionKey)

	m.capturesMu.Lock()
	defer m.capturesMu.Unlock()
	delete(m.capturesBySess, sessionKey)

	m.networkMu.Lock()
	defer m.networkMu.Unlock()
	state, ok := m.networkBySess[sessionKey]
	if ok && state != nil {
		// Cancel listener if active
		if state.ListenerCancel != nil {
			state.ListenerCancel()
		}
		// Wait for listener goroutine to exit
		if state.ListenerDone != nil {
			select {
			case <-state.ListenerDone:
			case <-time.After(100 * time.Millisecond):
				m.logger.Warn("timeout waiting for network listener to exit", zap.String("session_key", sessionKey))
			}
		}
	}
	delete(m.networkBySess, sessionKey)

	m.framesMu.Lock()
	defer m.framesMu.Unlock()
	delete(m.frameBySess, sessionKey)
}

func (m *BrowserManager) clearAllSnapshotRefs() {
	m.refsMu.Lock()
	defer m.refsMu.Unlock()
	m.snapshotBySess = make(map[string]*snapshotState)
}

func (m *BrowserManager) clearInteractionReplays() {
	m.interactionMu.Lock()
	defer m.interactionMu.Unlock()
	m.interactionReplays = make(map[string]interactionReplayEntry)
	m.interactionReplayLeases = make(map[string]string)
}

func (m *BrowserManager) getSnapshotElements(sessionKey string) []shared.SnapshotElement {
	sessionKey = normalizeSessionKey(sessionKey)

	m.refsMu.RLock()
	defer m.refsMu.RUnlock()
	state, ok := m.snapshotBySess[sessionKey]
	if !ok || state == nil {
		return nil
	}
	return append([]shared.SnapshotElement(nil), state.snapshotElements...)
}

// Capture takes a named screenshot and stores it in session state
func (m *BrowserManager) Capture(ctx context.Context, req shared.CaptureRequest) (*shared.CaptureResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "capture", func() (*shared.CaptureResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		// Take screenshot
		screenshotReq := shared.ScreenshotRequest{
			Selector: req.Selector,
			Ref:      req.Ref,
			FullPage: req.FullPage,
			Format:   "png",
		}

		screenshotResult, err := m.client.Screenshot(m.ensureSessionContext(ctx), screenshotReq)
		if err != nil {
			return nil, err
		}

		// Decode base64 data to get PNG bytes
		imageBytes, err := decodePNG(screenshotResult.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to process screenshot: %w", err)
		}

		// Check per-session limits
		m.capturesMu.Lock()
		defer m.capturesMu.Unlock()

		state := m.captureState(sessionKey)
		captureSize := int64(len(imageBytes))

		// Check max captures per session
		if len(state.captures) >= m.config.CaptureMaxPerSess {
			return nil, fmt.Errorf("capture limit per session exceeded (%d max)", m.config.CaptureMaxPerSess)
		}

		// Check max bytes per session
		if state.totalBytes+captureSize > m.config.CaptureMaxBytes {
			return nil, fmt.Errorf("capture memory limit per session exceeded (%d MB max)", m.config.CaptureMaxBytes/(1024*1024))
		}

		// Store capture
		captureID := fmt.Sprintf("capture_%d_%s", time.Now().UnixNano(), req.Name)
		state.captures[captureID] = &capturedImage{
			data:      imageBytes,
			width:     screenshotResult.Width,
			height:    screenshotResult.Height,
			timestamp: time.Now(),
		}
		state.totalBytes += captureSize

		m.logger.Debug("capture stored", zap.String("capture_id", captureID), zap.Int("size_bytes", len(imageBytes)))

		return &shared.CaptureResult{
			CaptureID: captureID,
			Dimensions: shared.ImageDimensions{
				Width:  screenshotResult.Width,
				Height: screenshotResult.Height,
			},
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		}, nil
	})
}

// VisualDiff compares two captured screenshots and returns diff regions
func (m *BrowserManager) VisualDiff(ctx context.Context, req shared.VisualDiffRequest) (*shared.VisualDiffResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "visual_diff", func() (*shared.VisualDiffResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		m.capturesMu.RLock()
		state, ok := m.capturesBySess[sessionKey]
		m.capturesMu.RUnlock()

		if !ok || state == nil {
			return nil, shared.ErrValidation("no captures in session (use browser_capture first)")
		}

		// Retrieve before and after captures
		beforeCapture, ok := state.captures[req.Before]
		if !ok {
			return nil, fmt.Errorf("before capture not found: %s", req.Before)
		}

		afterCapture, ok := state.captures[req.After]
		if !ok {
			return nil, fmt.Errorf("after capture not found: %s", req.After)
		}

		// Default threshold
		threshold := req.Threshold
		if threshold <= 0 {
			threshold = 10
		}

		// Compute pixel diff
		diffResult, err := browser.ComputePixelDiff(beforeCapture.data, afterCapture.data, threshold)
		if err != nil {
			return nil, fmt.Errorf("diff computation failed: %w", err)
		}

		// Convert regions
		diffRegions := make([]shared.VisualDiffRegion, len(diffResult.Regions))
		for i, r := range diffResult.Regions {
			diffRegions[i] = shared.VisualDiffRegion{
				X:              r.X,
				Y:              r.Y,
				Width:          r.Width,
				Height:         r.Height,
				DiffPercentage: r.DiffPercentage,
			}
		}

		m.logger.Debug("visual diff completed",
			zap.String("before", req.Before),
			zap.String("after", req.After),
			zap.Float64("diff_percentage", diffResult.DiffPercentage),
			zap.Int("diff_pixels", diffResult.DiffPixelCount),
			zap.Int("region_count", len(diffRegions)))

		return &shared.VisualDiffResult{
			Match:          diffResult.Match,
			DiffPercentage: diffResult.DiffPercentage,
			DiffPixelCount: diffResult.DiffPixelCount,
			Dimensions: shared.ImageDimensions{
				Width:  diffResult.Width,
				Height: diffResult.Height,
			},
			Regions: diffRegions,
		}, nil
	})
}

func (m *BrowserManager) captureState(sessionKey string) *captureState {
	if m.capturesBySess == nil {
		m.capturesBySess = make(map[string]*captureState)
	}
	state, ok := m.capturesBySess[sessionKey]
	if ok && state != nil {
		return state
	}
	state = &captureState{
		captures: make(map[string]*capturedImage),
	}
	m.capturesBySess[sessionKey] = state
	return state
}

// decodePNG decodes base64 PNG data to bytes
func decodePNG(base64Data string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(base64Data)
}

func (m *BrowserManager) resolveSelector(sessionKey, selector, ref string) (string, error) {
	el, err := m.resolveElement(sessionKey, selector, ref)
	if err != nil {
		return "", err
	}
	if el.Selector == "" {
		return "", shared.ErrValidationf("ref %s has no CSS selector for this operation", el.Ref)
	}
	return el.Selector, nil
}

func (m *BrowserManager) resolveElement(sessionKey, selector, ref string) (shared.SnapshotElement, error) {
	sessionKey = normalizeSessionKey(sessionKey)
	selector = strings.TrimSpace(selector)
	ref = strings.TrimSpace(ref)

	if ref == "" && strings.HasPrefix(selector, "@") {
		ref = selector
		selector = ""
	}

	if selector != "" {
		return shared.SnapshotElement{Selector: selector}, nil
	}
	if ref == "" {
		return shared.SnapshotElement{}, shared.ErrValidation("either selector or ref is required")
	}

	m.refsMu.RLock()
	defer m.refsMu.RUnlock()
	state, ok := m.snapshotBySess[sessionKey]
	if !ok || state == nil {
		return shared.SnapshotElement{}, shared.ErrValidationf("unknown ref %s (no active snapshot for session %s, call browser_snapshot first)", ref, sessionKey)
	}
	if el, ok := state.refElements[ref]; ok {
		if el.Selector == "" && el.Target == nil {
			return shared.SnapshotElement{}, shared.ErrValidationf("ref %s has no actionable target, call browser_snapshot again", ref)
		}
		return el, nil
	}

	if state.currentSnapshotID == "" {
		return shared.SnapshotElement{}, shared.ErrValidationf("unknown ref %s (no active snapshot, call browser_snapshot first)", ref)
	}
	return shared.SnapshotElement{}, shared.ErrValidationf("unknown ref %s for snapshot %s, call browser_snapshot then browser_find to choose a current ref", ref, state.currentSnapshotID)
}

func matchScore(by, value, name string, exact bool, el shared.SnapshotElement) float64 {
	normalizedBy := strings.ToLower(strings.TrimSpace(by))
	needle := strings.ToLower(strings.TrimSpace(value))
	nameNeedle := strings.ToLower(strings.TrimSpace(name))
	if needle == "" {
		return 0
	}

	role := strings.ToLower(el.Role)
	primary := map[string]string{
		"role":        role,
		"text":        strings.ToLower(el.Text),
		"label":       strings.ToLower(el.Name),
		"placeholder": strings.ToLower(el.Placeholder),
		"testid":      strings.ToLower(el.TestID),
		"title":       strings.ToLower(el.Title),
		"alt":         strings.ToLower(el.Alt),
	}

	candidate, ok := primary[normalizedBy]
	if !ok {
		return 0
	}

	mainScore := basicScore(candidate, needle, exact)
	if mainScore == 0 {
		return 0
	}

	// For role-based search, support an optional name refinement.
	if normalizedBy == "role" && nameNeedle != "" {
		nameScore := basicScore(strings.ToLower(el.Name), nameNeedle, exact)
		if nameScore == 0 {
			nameScore = basicScore(strings.ToLower(el.Text), nameNeedle, exact)
		}
		if nameScore == 0 {
			return 0
		}
		return 0.7*mainScore + 0.3*nameScore
	}

	return mainScore
}

func basicScore(candidate, needle string, exact bool) float64 {
	candidate = strings.TrimSpace(candidate)
	needle = strings.TrimSpace(needle)
	if candidate == "" || needle == "" {
		return 0
	}

	if exact {
		if candidate == needle {
			return 1
		}
		return 0
	}

	if candidate == needle {
		return 1
	}
	if strings.HasPrefix(candidate, needle) {
		return 0.92
	}
	if strings.Contains(candidate, needle) {
		return 0.82
	}
	return 0
}

// NetworkCaptureStart starts network capture for a session
func (m *BrowserManager) NetworkCaptureStart(ctx context.Context) (string, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "network_capture_start", func() (string, error) {
		if !m.isRunning() {
			return "", shared.ErrServiceUnavailable("browser-manager")
		}

		m.networkMu.Lock()
		defer m.networkMu.Unlock()

		// Get or create network state
		state, ok := m.networkBySess[sessionKey]
		if !ok {
			state = &browser.NetworkState{
				MaxEntries:       100,
				ResponseBodySize: m.config.NetworkMaxBodyBytes,
				Mocks:            make(map[string]*browser.MockRule),
			}
			m.networkBySess[sessionKey] = state
		}

		if state.Capturing {
			return "", shared.ErrValidation("network capture already active")
		}

		// Generate capture ID
		captureID := fmt.Sprintf("cap_%d", time.Now().UnixNano())
		state.Capturing = true
		state.CaptureID = captureID

		// Create listener context
		listenerCtx, cancel := context.WithCancel(ctx)
		state.ListenerCtx = listenerCtx
		state.ListenerCancel = cancel
		state.ListenerDone = make(chan struct{})

		// Start listener goroutine (skeleton for when browser is available)
		go m.networkListenerGoroutine(sessionKey, listenerCtx, state.ListenerDone)

		m.logger.Debug("started network capture", zap.String("session_key", sessionKey), zap.String("capture_id", captureID))
		return captureID, nil
	})
}

// networkListenerGoroutine handles network capture in the background
func (m *BrowserManager) networkListenerGoroutine(sessionKey string, ctx context.Context, done chan struct{}) {
	defer close(done)

	// Check context before locking
	select {
	case <-ctx.Done():
		return
	default:
	}

	m.networkMu.RLock()
	state, ok := m.networkBySess[sessionKey]
	m.networkMu.RUnlock()

	if !ok || state == nil {
		return
	}

	// Skeleton implementation: when CDP integration is available, wire up:
	// chromedp.ListenTarget(ctx, func(ev interface{}) { ... })

	// For now, just wait for context cancellation
	<-ctx.Done()
}

// NetworkCaptureStop stops network capture for a session
func (m *BrowserManager) NetworkCaptureStop(ctx context.Context) ([]interface{}, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "network_capture_stop", func() ([]interface{}, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		m.networkMu.Lock()
		defer m.networkMu.Unlock()

		state, ok := m.networkBySess[sessionKey]
		if !ok || state == nil {
			return nil, shared.ErrValidation("no network capture active")
		}

		if !state.Capturing {
			return nil, shared.ErrValidation("network capture not active")
		}

		state.Capturing = false

		// Cancel listener
		if state.ListenerCancel != nil {
			state.ListenerCancel()
		}

		// Get entries before clearing
		entries := state.GetEntries()
		result := make([]interface{}, len(entries))
		for i, entry := range entries {
			result[i] = entry
		}

		m.logger.Debug("stopped network capture", zap.String("session_key", sessionKey), zap.Int("entries", len(entries)))
		return result, nil
	})
}

// NetworkMock registers a mock rule for network interception
func (m *BrowserManager) NetworkMock(ctx context.Context, urlPattern string, method string, responseStatus int, responseHeaders map[string]interface{}, responseBody string, once bool) (string, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "network_mock", func() (string, error) {
		if !m.isRunning() {
			return "", shared.ErrServiceUnavailable("browser-manager")
		}

		m.networkMu.Lock()
		defer m.networkMu.Unlock()

		// Get or create network state
		state, ok := m.networkBySess[sessionKey]
		if !ok {
			state = &browser.NetworkState{
				MaxEntries:       100,
				ResponseBodySize: m.config.NetworkMaxBodyBytes,
				Mocks:            make(map[string]*browser.MockRule),
			}
			m.networkBySess[sessionKey] = state
		}

		// Convert headers from map[string]interface{} to map[string]string
		headers := make(map[string]string)
		if responseHeaders != nil {
			for k, v := range responseHeaders {
				if str, ok := v.(string); ok {
					headers[k] = str
				}
			}
		}

		// Generate mock ID
		mockID := fmt.Sprintf("mock_%d", time.Now().UnixNano())

		rule := &browser.MockRule{
			ID:              mockID,
			URLPattern:      urlPattern,
			Method:          method,
			ResponseStatus:  responseStatus,
			ResponseHeaders: headers,
			ResponseBody:    responseBody,
			Once:            once,
		}

		state.AddMock(rule)
		m.logger.Debug("registered mock rule", zap.String("session_key", sessionKey), zap.String("mock_id", mockID))
		return mockID, nil
	})
}

// NetworkMockClear clears all mock rules for a session
func (m *BrowserManager) NetworkMockClear(ctx context.Context) error {
	sessionKey := m.sessionKey(ctx)
	return m.executeWithRecovery(ctx, "network_mock_clear", func() error {
		if !m.isRunning() {
			return shared.ErrServiceUnavailable("browser-manager")
		}

		m.networkMu.Lock()
		defer m.networkMu.Unlock()

		state, ok := m.networkBySess[sessionKey]
		if !ok || state == nil {
			// Nothing to clear
			return nil
		}

		state.ClearMocks()
		m.logger.Debug("cleared all mock rules", zap.String("session_key", sessionKey))
		return nil
	})
}

// Hover hovers over an element
func (m *BrowserManager) Hover(ctx context.Context, req shared.HoverRequest) (*shared.HoverResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "hover", func() (*shared.HoverResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		selector, err := m.resolveSelector(sessionKey, req.Selector, req.Ref)
		if err != nil {
			return nil, err
		}
		req.Selector = selector

		m.logger.Debug("hovering", zap.String("selector", req.Selector))
		return m.client.Hover(m.ensureSessionContext(ctx), req)
	})
}

// PressKey sends keyboard input
func (m *BrowserManager) PressKey(ctx context.Context, req shared.PressKeyRequest) (*shared.PressKeyResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "press_key", func() (*shared.PressKeyResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		// Resolve selector if ref provided
		if req.Selector == "" && req.Ref != "" {
			selector, err := m.resolveSelector(sessionKey, req.Selector, req.Ref)
			if err != nil {
				return nil, err
			}
			req.Selector = selector
		}

		m.logger.Debug("pressing key", zap.String("key", req.Key))
		before, events := m.startFeedback(ctx, req.Feedback)
		defer events.Stop()
		result, err := m.client.PressKey(m.ensureSessionContext(ctx), req)
		if err == nil && result != nil && req.Feedback {
			result.Feedback = m.observeFeedback(ctx, before, nil)
			events.Report(result.Feedback)
		}
		return result, err
	})
}

// DragDrop performs drag-and-drop between elements
func (m *BrowserManager) DragDrop(ctx context.Context, req shared.DragDropRequest) (*shared.DragDropResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "drag_drop", func() (*shared.DragDropResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		sourceSelector, err := m.resolveSelector(sessionKey, req.SourceSelector, req.SourceRef)
		if err != nil {
			return nil, fmt.Errorf("source: %w", err)
		}
		req.SourceSelector = sourceSelector

		targetSelector, err := m.resolveSelector(sessionKey, req.TargetSelector, req.TargetRef)
		if err != nil {
			return nil, fmt.Errorf("target: %w", err)
		}
		req.TargetSelector = targetSelector

		m.logger.Debug("drag_drop",
			zap.String("source", req.SourceSelector),
			zap.String("target", req.TargetSelector))
		return m.client.DragDrop(m.ensureSessionContext(ctx), req)
	})
}

// Assert performs a DOM assertion
func (m *BrowserManager) Assert(ctx context.Context, req shared.AssertRequest) (*shared.AssertResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "assert", func() (*shared.AssertResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		// Resolve selector for element-based assertions
		if req.Assertion != "url_contains" && req.Assertion != "title_contains" {
			if req.Selector == "" && req.Ref != "" {
				selector, err := m.resolveSelector(sessionKey, req.Selector, req.Ref)
				if err != nil {
					return nil, err
				}
				req.Selector = selector
			}
		}

		m.logger.Debug("assert",
			zap.String("assertion", req.Assertion),
			zap.String("selector", req.Selector))
		return m.client.Assert(m.ensureSessionContext(ctx), req)
	})
}

// ListFrames lists all frames on the current page
func (m *BrowserManager) ListFrames(ctx context.Context) (*shared.ListFramesResult, error) {
	return executeWithRecoveryResult(ctx, m, "list_frames", func() (*shared.ListFramesResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		frames, err := m.client.ListFrames(m.ensureSessionContext(ctx))
		if err != nil {
			return nil, err
		}

		result := &shared.ListFramesResult{
			Frames: make([]shared.FrameInfo, len(frames)),
		}
		for i, f := range frames {
			result.Frames[i] = shared.FrameInfo{
				Selector: f.Selector,
				Name:     f.Name,
				URL:      f.URL,
				Visible:  f.Visible,
			}
		}
		return result, nil
	})
}

// SwitchFrame switches frame context for a session
func (m *BrowserManager) SwitchFrame(ctx context.Context, req shared.SwitchFrameRequest) (*shared.SwitchFrameResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "switch_frame", func() (*shared.SwitchFrameResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}

		// No parameters = reset to top frame
		if req.Selector == "" && req.Ref == "" && req.Name == "" {
			m.framesMu.Lock()
			delete(m.frameBySess, sessionKey)
			m.framesMu.Unlock()

			return &shared.SwitchFrameResult{
				Frame: "top",
				URL:   "",
				Title: "",
			}, nil
		}

		// Resolve selector
		selector := req.Selector
		if selector == "" && req.Ref != "" {
			var err error
			selector, err = m.resolveSelector(sessionKey, "", req.Ref)
			if err != nil {
				return nil, err
			}
		}
		if selector == "" && req.Name != "" {
			selector = fmt.Sprintf("iframe[name='%s']", req.Name)
		}

		// Verify frame exists
		if err := m.client.SwitchFrame(m.ensureSessionContext(ctx), selector); err != nil {
			return nil, err
		}

		// Look up frame info
		frames, err := m.client.ListFrames(m.ensureSessionContext(ctx))
		if err != nil {
			// Frame exists but couldn't get tree — store minimal state
			m.framesMu.Lock()
			m.frameBySess[sessionKey] = &frameState{
				currentFrameSelector: selector,
			}
			m.framesMu.Unlock()

			return &shared.SwitchFrameResult{
				Frame: selector,
			}, nil
		}

		var frameURL, frameTitle string
		for _, f := range frames {
			if f.Selector == selector || f.Name == req.Name {
				frameURL = f.URL
				frameTitle = f.Name
				break
			}
		}

		// Update state
		m.framesMu.Lock()
		m.frameBySess[sessionKey] = &frameState{
			currentFrameSelector: selector,
			currentFrameURL:      frameURL,
			currentFrameTitle:    frameTitle,
		}
		m.framesMu.Unlock()

		return &shared.SwitchFrameResult{
			Frame: selector,
			URL:   frameURL,
			Title: frameTitle,
		}, nil
	})
}
