package business

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func replayTestRequest() browser.InteractionObserveRequest {
	return browser.InteractionObserveRequest{
		RequestRef: "scenario/twenty/opportunity-open/1",
		Context: browser.InteractionContext{
			SessionRef:         "session-1",
			ScopeRef:           "tab-1",
			ObservationRef:     "obs-1",
			RouteRef:           "opportunity.open",
			DocumentRef:        "doc-1",
			DocumentGeneration: 1,
			FrameRef:           "top",
			FrameGeneration:    1,
		},
		Budget: browser.InteractionBudget{
			DeadlineMS:   1000,
			WaitMS:       0,
			MaxResults:   10,
			MaxTextBytes: 4096,
		},
	}
}

func allowInteractionAnchorCheck(manager *BrowserManager) {
	manager.interactionAnchorFn = func(context.Context, string, time.Duration) error { return nil }
}

func TestReplayInteractionRetriesLostAckWithoutSecondNavigation(t *testing.T) {
	manager := &BrowserManager{
		config:             &config.BrowserConfig{AutoReconnect: false},
		logger:             zap.NewNop(),
		running:            true,
		interactionReplays: make(map[string]interactionReplayEntry),
	}
	manager.ensureConnectedFn = func(context.Context) error { return nil }
	allowInteractionAnchorCheck(manager)
	var navigations, observations atomic.Int32
	currentURL := "https://twenty.test/objects/opportunity"
	manager.interactionNavigateFn = func(_ context.Context, req shared.NavigateRequest) (*shared.NavigateResult, error) {
		if req.Timeout != 1000 {
			t.Fatalf("navigation timeout = %d, want 1000", req.Timeout)
		}
		navigations.Add(1)
		currentURL = req.URL
		return &shared.NavigateResult{URL: req.URL, Title: "Opportunity"}, nil
	}
	manager.interactionObserveFn = func(_ context.Context, req browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error) {
		observations.Add(1)
		return &browser.InteractionObserveResponse{
			SchemaVersion: "agentmaurice.interaction_dom_response/v1",
			RequestRef:    req.RequestRef,
			Operation:     "observe",
			Status:        "completed",
			Context:       req.Context,
		}, nil
	}
	manager.interactionGetURLFn = func(context.Context) (string, error) { return currentURL, nil }
	manager.interactionWaitFn = func(_ context.Context, req shared.WaitForSelectorRequest) (*shared.WaitForSelectorResult, error) {
		if req.Selector != "h3" || req.State != "visible" || req.Timeout != 25 {
			t.Fatalf("unexpected readiness wait: %#v", req)
		}
		return &shared.WaitForSelectorResult{Found: true}, nil
	}

	ctx := shared.WithSessionKey(context.Background(), "session-1")
	req := replayTestRequest()
	req.Budget.WaitMS = 25
	const opportunityID = "bca5283f-bcd3-478a-8a29-82e114d3dfe2"
	first, err := manager.ReplayOpportunity(ctx, opportunityID, req)
	if err != nil {
		t.Fatalf("first replay: %v", err)
	}
	if first == nil || first.Observation == nil {
		t.Fatal("first replay returned no observation")
	}

	const concurrentRetries = 8
	results := make(chan *browser.InteractionReplayResponse, concurrentRetries)
	errs := make(chan error, concurrentRetries)
	var wg sync.WaitGroup
	for i := 0; i < concurrentRetries; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, replayErr := manager.ReplayOpportunity(ctx, opportunityID, req)
			results <- result
			errs <- replayErr
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for replayErr := range errs {
		if replayErr != nil {
			t.Fatalf("concurrent retry: %v", replayErr)
		}
	}
	for result := range results {
		if result == nil || result.Observation == nil {
			t.Fatal("concurrent retry returned no observation")
		}
	}
	if got := navigations.Load(); got != 1 {
		t.Fatalf("navigation count = %d, want 1", got)
	}
	if got := observations.Load(); got != 1 {
		t.Fatalf("observation count = %d, want 1", got)
	}

	if _, err := manager.ReplayOpportunity(ctx, "00000000-0000-4000-8000-000000000002", req); err == nil {
		t.Fatal("expected request_ref payload conflict")
	}
	if got := navigations.Load(); got != 1 {
		t.Fatalf("navigation count after conflict = %d, want 1", got)
	}
}

func TestObserveInteractionPostconditionReadsVisibleCanonicalHeading(t *testing.T) {
	manager := &BrowserManager{
		config: &config.BrowserConfig{AutoReconnect: false}, logger: zap.NewNop(), running: true,
	}
	manager.ensureConnectedFn = func(context.Context) error { return nil }
	manager.interactionObserveFn = func(_ context.Context, _ browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error) {
		t.Fatal("recovery must not reuse the previous kernel document")
		return nil, nil
	}
	const detail = "https://twenty.test/object/opportunity/bca5283f-bcd3-478a-8a29-82e114d3dfe2"
	manager.interactionGetURLFn = func(context.Context) (string, error) { return detail, nil }
	manager.interactionH3TextFn = func(_ context.Context, req shared.GetTextRequest) (*shared.GetTextResult, error) {
		if req.Selector != "h3" {
			t.Fatalf("heading selector = %q", req.Selector)
		}
		return &shared.GetTextResult{Selector: "h3", Text: "Acme — AGENT-2096 QA Opportunity"}, nil
	}
	req := replayTestRequest()
	ctx := shared.WithSessionKey(context.Background(), "session-1")
	response, err := manager.ObserveInteractionPostcondition(ctx, req, detail)
	if err != nil {
		t.Fatal(err)
	}
	if response.URL != detail || response.VisibleHeading != "Acme — AGENT-2096 QA Opportunity" ||
		response.ObservationRef == "" || response.ObservationRef == req.Context.ObservationRef {
		t.Fatalf("postcondition response = %#v", response)
	}
	if _, err := manager.ObserveInteractionPostcondition(ctx, req, "https://elsewhere.test/object/opportunity/id"); err == nil {
		t.Fatal("accepted an unexpected URL")
	}
}

func TestDispatchLeasedOpportunityChecksOriginAndNeverRetries(t *testing.T) {
	manager := &BrowserManager{config: &config.BrowserConfig{AutoReconnect: true},
		logger: zap.NewNop(), running: true}
	const id = "bca5283f-bcd3-478a-8a29-82e114d3dfe2"
	const expected = "https://twenty.test/object/opportunity/" + id
	current := "https://other.test/objects/opportunities"
	manager.interactionGetURLFn = func(context.Context) (string, error) { return current, nil }
	manager.interactionAnchorFn = func(context.Context, string, time.Duration) error { return nil }
	stale := errors.New("list document changed")
	manager.interactionObserveFn = func(_ context.Context, req browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error) {
		if req.Context.DocumentGeneration < 2 {
			return nil, stale
		}
		return &browser.InteractionObserveResponse{Status: "completed", Context: req.Context}, nil
	}
	var calls int
	deliveryFailed := errors.New("connection lost after sending navigation")
	manager.interactionNavigateFn = func(context.Context, shared.NavigateRequest) (*shared.NavigateResult, error) {
		calls++
		return nil, deliveryFailed
	}
	ctx := shared.WithSessionKey(context.Background(), "session-1")
	req := replayTestRequest()
	if _, err := manager.DispatchLeasedOpportunity(ctx, id, req, expected); err == nil || calls != 0 {
		t.Fatalf("foreign origin entered dispatch: %v, calls=%d", err, calls)
	}
	current = "https://twenty.test/objects/opportunities?view=default"
	req.Context.DocumentGeneration = 1
	if _, err := manager.DispatchLeasedOpportunity(ctx, id, req, expected); !errors.Is(err, stale) || calls != 0 {
		t.Fatalf("stale observation entered dispatch: %v, calls=%d", err, calls)
	}
	req.Context.DocumentGeneration = 2
	if _, err := manager.DispatchLeasedOpportunity(ctx, id, req, expected); !errors.Is(err, deliveryFailed) || calls != 1 {
		t.Fatalf("dispatch failure retried: %v, calls=%d", err, calls)
	}
}

func TestPreflightLeasedOpportunityIsReadOnly(t *testing.T) {
	manager := &BrowserManager{config: &config.BrowserConfig{AutoReconnect: false}, logger: zap.NewNop(), running: true}
	const id = "bca5283f-bcd3-478a-8a29-82e114d3dfe2"
	const expected = "https://twenty.test/object/opportunity/" + id
	manager.interactionGetURLFn = func(context.Context) (string, error) {
		return "https://twenty.test/objects/opportunities", nil
	}
	var observed, anchored atomic.Int32
	manager.interactionObserveFn = func(_ context.Context, _ browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error) {
		observed.Add(1)
		return &browser.InteractionObserveResponse{Status: "completed"}, nil
	}
	manager.interactionAnchorFn = func(_ context.Context, gotID string, _ time.Duration) error {
		if gotID != id {
			t.Fatalf("anchor opportunity id = %q", gotID)
		}
		anchored.Add(1)
		return nil
	}
	ctx := shared.WithSessionKey(context.Background(), "session-1")
	if err := manager.PreflightLeasedOpportunity(ctx, id, replayTestRequest(), expected); err != nil {
		t.Fatal(err)
	}
	if observed.Load() != 1 || anchored.Load() != 1 {
		t.Fatalf("preflight checks = observed:%d anchored:%d", observed.Load(), anchored.Load())
	}
}

func TestOpportunityDetailURLRequiresBoundListRoute(t *testing.T) {
	id := "bca5283f-bcd3-478a-8a29-82e114d3dfe2"
	plural, err := opportunityDetailURL("https://twenty.test/objects/opportunities", id)
	if err != nil || plural != "https://twenty.test/object/opportunity/"+id {
		t.Fatalf("plural list route derived URL = %q, err=%v", plural, err)
	}
	got, err := opportunityDetailURL("https://twenty.test/objects/opportunity?view=all", id)
	if err != nil {
		t.Fatalf("list route rejected: %v", err)
	}
	if got != "https://twenty.test/object/opportunity/"+id {
		t.Fatalf("derived URL = %q", got)
	}
	if _, err := opportunityDetailURL("https://attacker.test/dashboard", id); err == nil {
		t.Fatal("unbound route was accepted")
	}
}

func TestReplayInteractionRefusesNonUniqueListAnchorBeforeNavigation(t *testing.T) {
	manager := &BrowserManager{
		config:             &config.BrowserConfig{AutoReconnect: false},
		logger:             zap.NewNop(),
		running:            true,
		interactionReplays: make(map[string]interactionReplayEntry),
	}
	manager.ensureConnectedFn = func(context.Context) error { return nil }
	var navigations atomic.Int32
	manager.interactionAnchorFn = func(_ context.Context, opportunityID string, wait time.Duration) error {
		if opportunityID != "bca5283f-bcd3-478a-8a29-82e114d3dfe2" || wait != 25*time.Millisecond {
			t.Fatalf("unexpected anchor precondition: id=%q wait=%s", opportunityID, wait)
		}
		return context.DeadlineExceeded
	}
	currentURL := "https://twenty.test/objects/opportunities"
	manager.interactionNavigateFn = func(_ context.Context, req shared.NavigateRequest) (*shared.NavigateResult, error) {
		navigations.Add(1)
		currentURL = req.URL
		return &shared.NavigateResult{URL: req.URL}, nil
	}
	manager.interactionGetURLFn = func(context.Context) (string, error) { return currentURL, nil }
	manager.interactionWaitFn = func(context.Context, shared.WaitForSelectorRequest) (*shared.WaitForSelectorResult, error) {
		return &shared.WaitForSelectorResult{Found: true}, nil
	}

	ctx := shared.WithSessionKey(context.Background(), "session-1")
	req := replayTestRequest()
	req.Budget.WaitMS = 25
	if _, err := manager.ReplayOpportunity(ctx, "bca5283f-bcd3-478a-8a29-82e114d3dfe2", req); err == nil {
		t.Fatal("non-unique anchor was accepted")
	}
	if got := navigations.Load(); got != 0 {
		t.Fatalf("navigation happened after anchor refusal: %d", got)
	}
	if len(manager.interactionReplays) != 0 {
		t.Fatal("anchor refusal left a replay entry that could be retried as an effect")
	}
}

func TestReplayInteractionRecordsUncertainObservationAndReconcilesWithoutNavigation(t *testing.T) {
	manager := &BrowserManager{
		config:             &config.BrowserConfig{AutoReconnect: false},
		logger:             zap.NewNop(),
		running:            true,
		interactionReplays: make(map[string]interactionReplayEntry),
	}
	manager.ensureConnectedFn = func(context.Context) error { return nil }
	allowInteractionAnchorCheck(manager)
	currentURL := "https://twenty.test/objects/opportunities"
	manager.interactionGetURLFn = func(context.Context) (string, error) { return currentURL, nil }
	var navigations, observations atomic.Int32
	manager.interactionNavigateFn = func(_ context.Context, req shared.NavigateRequest) (*shared.NavigateResult, error) {
		navigations.Add(1)
		currentURL = req.URL
		return &shared.NavigateResult{URL: req.URL, Title: "Opportunity"}, nil
	}
	manager.interactionWaitFn = func(context.Context, shared.WaitForSelectorRequest) (*shared.WaitForSelectorResult, error) {
		return &shared.WaitForSelectorResult{Found: true}, nil
	}
	var failObservation atomic.Bool
	failObservation.Store(true)
	manager.interactionObserveFn = func(_ context.Context, req browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error) {
		observations.Add(1)
		if failObservation.Swap(false) {
			return nil, context.DeadlineExceeded
		}
		return &browser.InteractionObserveResponse{SchemaVersion: "agentmaurice.interaction_dom_response/v1", RequestRef: req.RequestRef, Operation: "observe", Status: "completed", Context: req.Context}, nil
	}

	ctx := shared.WithSessionKey(context.Background(), "session-1")
	req := replayTestRequest()
	req.RequestRef = "scenario/twenty/opportunity-open/uncertain"
	req.Budget.WaitMS = 25
	opportunityID := "bca5283f-bcd3-478a-8a29-82e114d3dfe2"
	if _, err := manager.ReplayOpportunity(ctx, opportunityID, req); err == nil {
		t.Fatal("observation failure was accepted as completed")
	}
	if got := navigations.Load(); got != 1 {
		t.Fatalf("navigation count after uncertain operation = %d, want 1", got)
	}

	currentURL = "https://twenty.test/objects/opportunities"
	if _, err := manager.ReplayOpportunity(ctx, opportunityID, req); err == nil {
		t.Fatal("uncertain operation reconciled from the list route")
	}
	if got := navigations.Load(); got != 1 || observations.Load() != 1 {
		t.Fatalf("wrong-route retry caused effects: navigations=%d observations=%d", got, observations.Load())
	}

	currentURL = "https://twenty.test/object/opportunity/" + opportunityID
	result, err := manager.ReplayOpportunity(ctx, opportunityID, req)
	if err != nil {
		t.Fatalf("reconciliation on exact detail route: %v", err)
	}
	if result == nil || result.Observation == nil || result.Observation.Status != "completed" {
		t.Fatal("reconciliation returned no completed observation")
	}
	if got := navigations.Load(); got != 1 {
		t.Fatalf("navigation count after reconciliation = %d, want 1", got)
	}
	if got := observations.Load(); got != 2 {
		t.Fatalf("observation count after reconciliation = %d, want 2", got)
	}
}

func TestReplayInteractionRejectsDistinctConcurrentRequestOnSharedSession(t *testing.T) {
	manager := &BrowserManager{
		config:             &config.BrowserConfig{AutoReconnect: false},
		logger:             zap.NewNop(),
		running:            true,
		interactionReplays: make(map[string]interactionReplayEntry),
	}
	manager.ensureConnectedFn = func(context.Context) error { return nil }
	allowInteractionAnchorCheck(manager)
	currentURL := "https://twenty.test/objects/opportunities"
	manager.interactionGetURLFn = func(context.Context) (string, error) { return currentURL, nil }
	var navigations atomic.Int32
	manager.interactionNavigateFn = func(_ context.Context, req shared.NavigateRequest) (*shared.NavigateResult, error) {
		navigations.Add(1)
		currentURL = req.URL
		return &shared.NavigateResult{URL: req.URL}, nil
	}
	manager.interactionObserveFn = func(_ context.Context, req browser.InteractionObserveRequest) (*browser.InteractionObserveResponse, error) {
		return &browser.InteractionObserveResponse{SchemaVersion: "agentmaurice.interaction_dom_response/v1", RequestRef: req.RequestRef, Operation: "observe", Status: "completed", Context: req.Context}, nil
	}
	manager.interactionWaitFn = func(context.Context, shared.WaitForSelectorRequest) (*shared.WaitForSelectorResult, error) {
		return &shared.WaitForSelectorResult{Found: true}, nil
	}

	ctx := shared.WithSessionKey(context.Background(), "session-1")
	firstReq := replayTestRequest()
	secondReq := replayTestRequest()
	secondReq.RequestRef = "scenario/twenty/opportunity-open/2"
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, req := range []browser.InteractionObserveRequest{firstReq, secondReq} {
		wg.Add(1)
		go func(req browser.InteractionObserveRequest) {
			defer wg.Done()
			_, err := manager.ReplayOpportunity(ctx, "bca5283f-bcd3-478a-8a29-82e114d3dfe2", req)
			errs <- err
		}(req)
	}
	wg.Wait()
	close(errs)
	var successes, failures int
	for err := range errs {
		if err == nil {
			successes++
		} else {
			failures++
		}
	}
	if successes != 1 || failures != 1 {
		t.Fatalf("concurrent distinct requests: successes=%d failures=%d", successes, failures)
	}
	if got := navigations.Load(); got != 1 {
		t.Fatalf("navigation count = %d, want 1", got)
	}
}

func TestInteractionReplayCacheNeverEvictsUncertainOperations(t *testing.T) {
	manager := &BrowserManager{
		interactionReplays:      make(map[string]interactionReplayEntry, 256),
		interactionReplayLeases: make(map[string]string),
	}
	for i := 0; i < 256; i++ {
		manager.interactionReplays[string(rune(i))] = interactionReplayEntry{state: interactionReplayUncertain}
	}
	if err := manager.beginInteractionReplay("new", interactionReplayEntry{state: interactionReplayPending}); err == nil {
		t.Fatal("pending operation was admitted by evicting an uncertain operation")
	}
	manager.interactionReplays = make(map[string]interactionReplayEntry, 256)
	for i := 0; i < 255; i++ {
		manager.interactionReplays[string(rune(i))] = interactionReplayEntry{state: interactionReplayUncertain}
	}
	manager.interactionReplays["completed"] = interactionReplayEntry{state: interactionReplayCompleted}
	if err := manager.beginInteractionReplay("new", interactionReplayEntry{state: interactionReplayPending}); err != nil {
		t.Fatalf("completed operation was not eligible for eviction: %v", err)
	}
}

func TestInteractionReplayCapacityAndLeaseAreSessionScoped(t *testing.T) {
	manager := &BrowserManager{
		interactionReplays:      make(map[string]interactionReplayEntry, 256),
		interactionReplayLeases: make(map[string]string),
	}
	for i := 0; i < 256; i++ {
		key := "session-a\x00request-" + string(rune(i))
		manager.interactionReplays[key] = interactionReplayEntry{
			sessionKey: "session-a",
			targetKey:  "session-a\x00target-" + string(rune(i)),
			state:      interactionReplayUncertain,
		}
	}
	if err := manager.beginInteractionReplay("session-b\x00request-1", interactionReplayEntry{
		sessionKey: "session-b",
		targetKey:  "session-b\x00target-1",
		state:      interactionReplayPending,
	}); err != nil {
		t.Fatalf("session B was blocked by session A capacity: %v", err)
	}
	if err := manager.beginInteractionReplay("session-a\x00request-new", interactionReplayEntry{
		sessionKey: "session-a",
		targetKey:  "session-a\x00target-new",
		state:      interactionReplayPending,
	}); err == nil {
		t.Fatal("session A exceeded its uncertain replay capacity")
	}
	if err := manager.beginInteractionReplay("session-b\x00request-2", interactionReplayEntry{
		sessionKey: "session-b",
		targetKey:  "session-b\x00target-1",
		state:      interactionReplayPending,
	}); err == nil {
		t.Fatal("uncertain target was redelivered under a new request_ref")
	}
}

func TestInteractionReplayEvictionPreservesNewerTargetLease(t *testing.T) {
	manager := &BrowserManager{
		interactionReplays:      make(map[string]interactionReplayEntry, 256),
		interactionReplayLeases: make(map[string]string),
	}
	if err := manager.beginInteractionReplay("session-1\x00a", interactionReplayEntry{
		sessionKey: "session-1",
		targetKey:  "session-1\x00target",
		state:      interactionReplayCompleted,
	}); err != nil {
		t.Fatal(err)
	}
	if err := manager.beginInteractionReplay("session-1\x00b", interactionReplayEntry{
		sessionKey: "session-1",
		targetKey:  "session-1\x00target",
		state:      interactionReplayUncertain,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 254; i++ {
		key := "session-1\x00filler-" + string(rune(i))
		if err := manager.beginInteractionReplay(key, interactionReplayEntry{
			sessionKey: "session-1",
			targetKey:  "session-1\x00filler-target-" + string(rune(i)),
			state:      interactionReplayUncertain,
		}); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	if err := manager.beginInteractionReplay("session-1\x00d", interactionReplayEntry{
		sessionKey: "session-1",
		targetKey:  "session-1\x00other",
		state:      interactionReplayPending,
	}); err != nil {
		t.Fatalf("completed eviction did not make room: %v", err)
	}
	if err := manager.beginInteractionReplay("session-1\x00e", interactionReplayEntry{
		sessionKey: "session-1",
		targetKey:  "session-1\x00target",
		state:      interactionReplayPending,
	}); err == nil {
		t.Fatal("eviction removed the newer uncertain target lease")
	}
}

func TestInteractionReplayPreDispatchFailureDoesNotLeaveLease(t *testing.T) {
	manager := &BrowserManager{
		interactionReplays:      make(map[string]interactionReplayEntry),
		interactionReplayLeases: make(map[string]string),
		running:                 false,
	}
	const cacheKey = "session-1\x00request"
	const targetKey = "session-1\x00target"
	manager.interactionReplays[cacheKey] = interactionReplayEntry{targetKey: targetKey, state: interactionReplayPending}
	manager.interactionReplayLeases[targetKey] = cacheKey
	if _, err := manager.replayInteractionLocked(context.Background(), cacheKey, "https://twenty.test/object/opportunity/id", replayTestRequest()); err == nil {
		t.Fatal("stopped manager unexpectedly replayed")
	}
	if _, ok := manager.interactionReplays[cacheKey]; ok {
		t.Fatal("pre-dispatch failure left a replay entry")
	}
	if _, ok := manager.interactionReplayLeases[targetKey]; ok {
		t.Fatal("pre-dispatch failure left a target lease")
	}
}
