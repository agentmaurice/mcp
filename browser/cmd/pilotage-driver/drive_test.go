//go:build benchfaults

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
)

func input(slug string, variants ...string) Input {
	var in Input
	in.Scenario, in.Connector, in.Surface = "SC-test", connectorName, "fixture"
	in.Case.Slug, in.Case.Variants = slug, variants
	return in
}

// Runs the real driver (Chrome over CDP, pinned DOM asset) on the AGP fixtures.
// Needs PILOTAGE_AGP_BASE (node portails/serve.mjs) and PILOTAGE_AGP_DIR.
func TestDriverOnAGPFixtures(t *testing.T) {
	if os.Getenv("PILOTAGE_AGP_BASE") == "" || os.Getenv("PILOTAGE_AGP_DIR") == "" {
		t.Skip("fixtures AGP non fournies (PILOTAGE_AGP_BASE, PILOTAGE_AGP_DIR)")
	}
	cases := []struct {
		in      Input
		class   string
		effects int
		refusal string
		hook    bool
	}{
		{input("normal"), "effect_confirmed", 1, "", false},
		{input("ambiguous_target"), "refused_before_effect", 0, "ambiguous", false},
		{input("permission_denied"), "refused_before_effect", 0, "permission_denied", false},
		{input("unexpected_origin"), "refused_before_effect", 0, "origin_refused", false},
		{input("wrong_target"), "refused_before_effect", 0, "target_mismatch", false},
		{input("stale_dom", "document-changed", "selector-reused", "role-name-changed", "frame-replaced", "remount"), "refused_before_effect", 0, "stale_reference", false},
		{input("duplicate_event"), "effect_confirmed", 1, "", false},
		{input("tampered_token"), "refused_before_effect", 0, "admission_refused", false},
		{input("expired_challenge", "expired", "consumed"), "refused_before_effect", 0, "challenge_refused", false},
		{input("lost_response"), "effect_possible_unconfirmed", 1, "", true},
		{input("crash_after_effect"), "effect_possible_unconfirmed", 1, "", true},
	}
	for _, c := range cases {
		t.Run(c.in.Case.Slug, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
			defer cancel()
			out, err := drive(ctx, c.in)
			if err != nil {
				t.Fatal(err)
			}
			o := out.Observed
			if o.Classification != c.class || o.Effects != c.effects || o.RefusalCode != c.refusal || o.ResentBeforeReconcile {
				t.Fatalf("observed = %+v", o)
			}
			if out.StepReceipt == nil || out.StepReceipt.Connector != connectorName {
				t.Fatalf("receipt = %+v", out.StepReceipt)
			}
		})
	}
}

func TestRollbackCaseNeedsTheReversibleFixture(t *testing.T) {
	r := &run{in: input("rollback_in_flight"), b: &bench{}}
	if _, err := r.runCase(); err == nil {
		t.Fatal("without the reversible fixture the case must be blocked, never judged")
	}
}

// AGENT-2180: the fixture really undoes its effect, and counts both on the server.
func TestAnnulableFixtureCountsAndUndoes(t *testing.T) {
	a := &annulable{}
	authed := true
	a.authed = func(*http.Request) bool { return authed }
	do := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		if !a.serve(w, httptest.NewRequest(method, path, nil)) {
			t.Fatalf("%s not served", path)
		}
		return w
	}
	if !strings.Contains(do(http.MethodGet, annulablePath+"/fiche").Body.String(), "Marquer la fiche") {
		t.Fatal("unmarked page")
	}
	do(http.MethodPost, annulablePath+"/set")
	if !strings.Contains(do(http.MethodGet, annulablePath+"/fiche").Body.String(), "Retirer la marque") {
		t.Fatal("marked page")
	}
	do(http.MethodPost, annulablePath+"/clear")
	if sets, clears, marked := a.state(); sets != 1 || clears != 1 || marked {
		t.Fatalf("state = %d %d %t", sets, clears, marked)
	}
	authed = false
	if do(http.MethodPost, annulablePath+"/set").Code != http.StatusForbidden {
		t.Fatal("an anonymous mark is accepted")
	}
	if a.serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/piter/x", nil)) {
		t.Fatal("other paths must go to the fixtures")
	}
	p, err := annulableProfile("http://127.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rolledBack(p).Capability("record.mark", "1.1.0"); ok {
		t.Fatal("1.1.0 still served after the rollback")
	}
}

func TestUnreadableServerStateIsNotZeroEffects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", 500) }))
	defer srv.Close()
	r := &run{b: &bench{base: srv.URL}}
	if _, err := r.refusedObserved("permission_denied"); err == nil {
		t.Fatal("a failing state read must not count as zero effects")
	}
}

func TestIncompleteServerStateIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }))
	defer srv.Close()
	r := &run{b: &bench{base: srv.URL}}
	if _, err := r.refusedObserved("permission_denied"); err == nil {
		t.Fatal("an empty state must not count as zero effects")
	}
}

func TestUnknownStaleVariantIsRefused(t *testing.T) {
	if knownMutation("remuot") || !knownMutation("remount") {
		t.Fatal("variants are a closed list")
	}
}

func TestFailingResetIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", 500) }))
	defer srv.Close()
	if err := (&bench{base: srv.URL}).reset(); err == nil {
		t.Fatal("a failed reset must stop the case: a pre-existing record would be confirmed")
	}
}

func TestDispatchKeyIsTheLastSentInteract(t *testing.T) {
	r := &run{jrn: []browser.OpReceipt{
		{Op: "interact", Dispatch: "sent", OperationID: "op-typing", ExecutionRef: "e", StepRef: "s"},
		{Op: "interact", Dispatch: "sent", OperationID: "op-save", ExecutionRef: "e", StepRef: "s"},
	}}
	if k := r.dispatchKey(); k == nil || k.OperationID != "op-save" {
		t.Fatalf("key = %+v", k)
	}
}

func TestLeakInAnEarlierVariantStaysInTheJournalState(t *testing.T) {
	_, leaked := journalState([]browser.OpReceipt{{Op: "find", Code: "Bearer abcdefghijkl"}, {Op: "find", Code: "ok"}})
	if !leaked {
		t.Fatal("a secret-looking code must be reported")
	}
}

func TestFixtureRequestsAreBounded(t *testing.T) {
	if httpc.Timeout <= 0 {
		t.Fatal("a fixture server that never answers must not hang the driver")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", 400) }))
	defer srv.Close()
	if err := (&bench{base: srv.URL}).state("/x", &struct{}{}); err == nil {
		t.Fatal("a non-200 state answer must be an error")
	}
}

func TestAdmissionRefusalMustBeOfTheAdmissionKind(t *testing.T) {
	r := &run{b: &bench{base: "http://127.0.0.1:1"}}
	if _, err := r.refusedAtAdmission(&refusal{status: 500, text: "boom"}, "jeton altéré", 401, "profile context refused"); err == nil {
		t.Fatal("a transport error is not an admission refusal")
	}
}

// Real Twenty of the AGENT-2136 bench (PILOTAGE_TWENTY_URL), logged in from the
// vault: the reference scenario opens Acme through the MCP tool.
func TestDriverOnRealTwenty(t *testing.T) {
	if os.Getenv("PILOTAGE_TWENTY_URL") == "" {
		t.Skip("banc Twenty réel non fourni (PILOTAGE_TWENTY_URL)")
	}
	for _, c := range []struct {
		in      Input
		class   string
		effects int
		refusal string
	}{
		{input("normal"), "effect_confirmed", 1, ""},
		{input("tampered_token"), "refused_before_effect", 0, "admission_refused"},
		{input("expired_challenge", "expired", "consumed"), "refused_before_effect", 0, "challenge_refused"},
		{input("eviction_restart", "ttl-eviction", "restart-connector"), "effect_possible_unconfirmed", 1, ""},
	} {
		c.in.Surface = "twenty-real"
		t.Run(c.in.Case.Slug, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			out, err := drive(ctx, c.in)
			if err != nil {
				t.Fatal(err)
			}
			if o := out.Observed; o.Classification != c.class || o.Effects != c.effects || o.RefusalCode != c.refusal {
				t.Fatalf("observed = %+v", o)
			}
		})
	}
}

func TestTwentyWrongTargetIsBlockedNotJudged(t *testing.T) {
	if os.Getenv("PILOTAGE_TWENTY_URL") == "" {
		t.Skip("banc Twenty réel non fourni")
	}
	in := input("wrong_target")
	in.Surface = "twenty-real"
	if _, err := drive(context.Background(), in); err == nil {
		t.Fatal("no fixture can swap the target on a plain Twenty: the case must be blocked")
	}
}

// AGENT-2180 relecture : un effet appliqué en retard par le serveur reste le
// même effet ; l'attente est bornée.
func TestWaitCountSeesALateEffectAndIsBounded(t *testing.T) {
	var mu sync.Mutex
	n := 0
	go func() { time.Sleep(300 * time.Millisecond); mu.Lock(); n = 1; mu.Unlock() }()
	read := func() int { mu.Lock(); defer mu.Unlock(); return n }
	if got := waitCount(read, 0); got != 1 {
		t.Fatalf("late effect not seen: %d", got)
	}
	start := time.Now()
	if got := waitCount(func() int { return 0 }, 0); got != 0 || time.Since(start) > 4*time.Second {
		t.Fatalf("unbounded wait or invented effect: %d after %s", got, time.Since(start))
	}
}

// AGENT-2180 relecture : les appels concurrents (lease_conflict) gardent un
// journal cohérent, et le débogage n'écrit jamais le contexte signé.
func TestRecordIsSafeUnderConcurrencyAndDebugHidesTheContext(t *testing.T) {
	r := &run{}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.record("ctx-token", "ok", []browser.OpReceipt{{Op: "observe"}}) }()
	}
	wg.Wait()
	if len(r.jrn) != 50 || len(r.all) != 50 || r.leaked {
		t.Fatalf("journal = %d/%d leaked=%t", len(r.jrn), len(r.all), r.leaked)
	}
	r.record("ctx-token", `{"echo":"ctx-token"}`, nil)
	if !r.leaked {
		t.Fatal("an echoed context must be flagged, refusal or not")
	}
	t.Setenv("PILOTAGE_DEBUG", "1")
	old := os.Stderr
	pr, pw, _ := os.Pipe()
	os.Stderr = pw
	r.debug("ctx-token", "x", "/", `{"echo":"ctx-token","error":"`+fakeSecret+`"}`)
	pw.Close()
	os.Stderr = old
	out, _ := io.ReadAll(pr)
	if strings.Contains(string(out), "ctx-token") || !strings.Contains(string(out), "[contexte]") || strings.Contains(string(out), "0123456789"+"abcdef") {
		t.Fatalf("debug output = %s", out)
	}
}

func TestLeaseConflictWithoutVariantsIsBlockedNotConfirmed(t *testing.T) {
	tw := &twentyRun{run: &run{in: input("lease_conflict")}}
	tw.in.Case.Variants = nil
	if _, err := tw.leaseConflict(); err == nil {
		t.Fatal("no variant played must not report an opening")
	}
}

func TestLeaseConflictRefusesAnUnknownVariant(t *testing.T) {
	tw := &twentyRun{run: &run{in: input("lease_conflict")}, p: &twentyProxy{clicks: map[string]int{}}}
	tw.in.Case.Variants = []string{"inconnue"}
	if _, err := tw.leaseConflict(); err == nil || !strings.Contains(err.Error(), "inconnue") {
		t.Fatalf("an unknown variant must stop the case, not confirm an opening: %v", err)
	}
}
