//go:build benchfaults

package main

import (
	"context"
	"sync/atomic"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
)

func TestTwentyProxyCountsOnTheServerSideAndRewritesTheOrigin(t *testing.T) {
	var gotOrigin string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			gotOrigin = r.Header.Get("Origin")
			raw, _ := io.ReadAll(r.Body)
			switch {
			case strings.Contains(string(raw), "refused"):
				io.WriteString(w, `{"errors":[{"message":"forbidden"}],"data":null}`)
			case strings.Contains(string(raw), "denied"):
				w.WriteHeader(http.StatusForbidden)
			case strings.Contains(string(raw), "mixed"):
				io.WriteString(w, `[{"data":{"createManyNavigationMenuItems":[{"id":"fav-4"}]}},{"errors":[{"message":"no"}],"data":null}]`)
			case strings.HasPrefix(string(raw), "["):
				io.WriteString(w, `[{"data":{"deleteManyNavigationMenuItems":[{"id":"fav-1"}]}}]`)
			case strings.Contains(string(raw), "deleteMany"):
				io.WriteString(w, `{"data":{"deleteManyNavigationMenuItems":[{"id":"fav-other"}]}}`)
			default:
				io.WriteString(w, `{"data":{"createManyNavigationMenuItems":[{"id":"fav-1"},{"id":"fav-2"},{"id":"fav-3"}]}}`)
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<html><head><title>t</title></head><body>{"serverUrl":"`+"http://"+r.Host+`"}</body></html>`)
	}))
	defer up.Close()
	p, err := newTwentyProxy(up.URL, twentyAcmeID)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()

	resp, err := http.Get(p.URL + "/objects/opportunities")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), up.URL) || !strings.Contains(string(body), p.URL) {
		t.Fatalf("Twenty origin not rewritten: %s", body)
	}
	if !strings.Contains(string(body), "__amBench") {
		t.Fatal("bench script not injected")
	}

	post := func(path, body string) {
		req, _ := http.NewRequest(http.MethodPost, p.URL+path, strings.NewReader(body))
		req.Header.Set("Origin", p.URL)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
	}
	create := func(id, target string) string {
		return `{"operationName":"X","query":"mutation X($i: I!) {\n  createManyNavigationMenuItems(inputs: $i) { id }\n}","variables":{"inputs":[{"id":"` + id + `","targetRecordId":"` + target + `"}]}}`
	}
	post("/metadata", create("fav-1", twentyAcmeID))
	post("/metadata", create("fav-other", "3d1f5a10-2136-4a00-8000-00000000610c")) // another record: not counted
	post("/metadata", `[{"query":"mutation D($ids: [UUID!]!) { deleteManyNavigationMenuItems(ids: $ids) { id } }","variables":{"ids":["fav-1"]}}]`)
	post("/metadata", `{"query":"mutation D($ids: [UUID!]!) { deleteManyNavigationMenuItems(ids: $ids) { id } }","variables":{"ids":["fav-other"]}}`)
	post("/graphql", `{"query":"query Q { createNavigationMenuItem }"}`) // a query, not a mutation
	// A batch: the accepted creation counts, the refused one does not.
	post("/metadata", `[{"operationName":"mixed","query":"mutation X($i: I!) { createManyNavigationMenuItems(inputs: $i) { id } }","variables":{"inputs":[{"id":"fav-4","targetRecordId":"`+twentyAcmeID+`"}]}},{"query":"mutation Y($i: I!) { createManyNavigationMenuItems(inputs: $i) { id } }","variables":{"inputs":[{"id":"fav-5","targetRecordId":"`+twentyAcmeID+`"}]}}]`)
	// Mutations Twenty refused are not effects.
	post("/metadata", strings.Replace(create("fav-2", twentyAcmeID), `"X"`, `"refused"`, 1))
	post("/metadata", strings.Replace(create("fav-3", twentyAcmeID), `"X"`, `"denied"`, 1))
	if gotOrigin != up.URL {
		t.Fatalf("Origin sent to Twenty = %q, want its own origin", gotOrigin)
	}
	r, _ := http.Get(p.URL + "/_bench/click?id=" + twentyAcmeID)
	r.Body.Close()
	r, _ = http.Get(p.URL + "/_bench/click?id=not-an-id")
	r.Body.Close()
	c := p.counts(twentyAcmeID)
	if c.creates != 2 || c.deletes != 1 || c.clicks != 1 || p.totalClicks() != 1 {
		t.Fatalf("counts = %+v total %d", c, p.totalClicks())
	}
}

func TestTwentyProxyServesTheModeAndDelaysThePage(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<html><head></head><body>x</body></html>`)
	}))
	defer up.Close()
	p, err := newTwentyProxy(up.URL, twentyAcmeID)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	p.setMode("stale", "remount", "record", twentyAcmeID)
	r, _ := http.Get(p.URL + "/_bench/mode")
	raw, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(raw), `"stale":"remount"`) || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("mode = %s", raw)
	}
	p.slow.Store(400)
	start := time.Now()
	r, _ = http.Get(p.URL + "/")
	_, _ = io.ReadAll(r.Body)
	r.Body.Close()
	if time.Since(start) < 350*time.Millisecond {
		t.Fatal("page content not delayed")
	}
}

func TestOldTwentyProfileNoLongerPublishesTheNewVersion(t *testing.T) {
	prof, err := browser.ParseEntityProfile(twentyProfileJSON)
	if err != nil {
		t.Fatal(err)
	}
	tw := &twentyRun{prof: prof}
	old := tw.oldProfile()
	if _, ok := old.Capability("opportunity.favorite.add", "1.1.0"); ok {
		t.Fatal("1.1.0 still published after the rollback")
	}
	if _, ok := old.Capability("opportunity.favorite.add", "1.0.0"); !ok {
		t.Fatal("old version missing")
	}
	if _, ok := prof.Capability("opportunity.favorite.add", "1.1.0"); !ok {
		t.Fatal("the rollback must not change the published profile")
	}
}

// AGENT-2180 relecture 2 : la reprise prouve une observation avant l'action,
// et une valeur ressemblant à un secret dans une réponse est une fuite.
func TestResumedActionObservedFirstAndSecretsInAnswersLeak(t *testing.T) {
	if !observedFirst([]browser.OpReceipt{{Op: "observe", Status: "completed"}, {Op: "interact"}}) {
		t.Fatal("observation first not recognised")
	}
	if observedFirst([]browser.OpReceipt{{Op: "find"}, {Op: "interact"}, {Op: "observe", Status: "completed"}}) ||
		observedFirst(nil) || observedFirst([]browser.OpReceipt{{Op: "observe", Status: "failed"}}) {
		t.Fatal("an action without a prior observation counted as fresh")
	}
	r := &run{}
	r.record("", `{"code":"secret_filtered","error":"`+fakeSecret+`"}`, nil)
	if !r.leaked {
		t.Fatal("a secret-looking value in a refusal is not flagged")
	}
	r2 := &run{}
	r2.record("", `{"code":"secret_filtered"}`, nil)
	if r2.leaked {
		t.Fatal("a refusal code is not a secret")
	}
}

func TestGuardRefusalNeedsTheGuardCounter(t *testing.T) {
	one, zero := int64(1), int64(0)
	origin := "http://127.0.0.1:5"
	cases := []struct {
		o    capOut
		url  string
		want bool
	}{
		{capOut{Code: "navigation_origin_forbidden", NavigationsBlocked: &one}, "chrome-error://chromewebdata/", true},
		{capOut{Code: "timeout", NavigationsBlocked: &one}, origin + "/objects/x", true},
		{capOut{Code: "navigation_origin_forbidden"}, "", false},                                            // no counter
		{capOut{Code: "navigation_origin_forbidden", NavigationsBlocked: &zero}, "chrome-error://x", false}, // nothing refused
		{capOut{NavigationsBlocked: &one}, "", false},                                                       // empty page
		{capOut{NavigationsBlocked: &one}, "http://localhost:9/am", false},                                  // left the entity
		{capOut{NavigationsBlocked: &one, EffectDispatched: true}, origin + "/", true},                      // the click may be the cause: the caller counts effects
	}
	for i, c := range cases {
		if got := guardRefused(c.o, c.url, origin); got != c.want {
			t.Errorf("case %d: got %t want %t", i, got, c.want)
		}
	}
}

func TestWorstVariantIsNeverHiddenByALaterSuccess(t *testing.T) {
	bad := &Observed{Classification: "effect_confirmed", Effects: 0}
	good := &Observed{Classification: "effect_possible_unconfirmed", Effects: 1}
	o, err := worstVariant([]*Observed{bad, good}, []string{"ttl-eviction", "restart-connector"})
	if err != nil || o.Classification != "effect_confirmed" || o.Effects != 0 || len(o.VariantsRun) != 2 {
		t.Fatalf("worst = %+v %v", o, err)
	}
	o, _ = worstVariant([]*Observed{good, {Classification: "effect_possible_unconfirmed", Effects: 1, ResentBeforeReconcile: true}}, []string{"a", "b"})
	if !o.ResentBeforeReconcile {
		t.Fatal("a resend in any variant must be reported")
	}
	if _, err := worstVariant(nil, nil); err == nil {
		t.Fatal("no variant played")
	}
}

func TestConfirmedIDsFollowTheFieldAndTheIdsOfTheMutation(t *testing.T) {
	create := favoriteOp{created: []string{"1"}, field: "createManyNavigationMenuItems"}
	del := favoriteOp{deleted: []string{"1", "2"}, field: "deleteManyNavigationMenuItems"}
	count := func(m map[string]bool) int { return len(m) }
	cases := []struct {
		body    string
		batched bool
		ops     []favoriteOp
		want    []int
	}{
		{`{"data":{"createManyNavigationMenuItems":[{"id":"1"}]}}`, false, []favoriteOp{create}, []int{1}},
		{`{"data":{"deleteManyNavigationMenuItems":null}}`, false, []favoriteOp{del}, []int{0}},
		{`{"data":{"x":1}}`, false, []favoriteOp{del}, []int{0}},                                                              // foreign field
		{`{"data":{"deleteNavigationMenuItem":{"id":"1"}}}`, false, []favoriteOp{del}, []int{0}},                              // another mutation
		{`{"data":{"deleteManyNavigationMenuItems":[]}}`, false, []favoriteOp{del}, []int{0}},                                 // nothing removed
		{`{"data":{"deleteManyNavigationMenuItems":[{"id":"other"}]}}`, false, []favoriteOp{del}, []int{0}},                   // another id
		{`{"data":{"deleteManyNavigationMenuItems":[{"id":"1"}]}}`, false, []favoriteOp{del}, []int{1}},                       // partly applied: counts the one
		{`{"data":{"deleteManyNavigationMenuItems":[{"id":"1"},{"id":"2"},{"id":"3"}]}}`, false, []favoriteOp{del}, []int{2}}, // never more than asked
		{`[{"data":{"createManyNavigationMenuItems":[{"id":"1"}]}},{"data":{"deleteManyNavigationMenuItems":null}}]`, true, []favoriteOp{create, del}, []int{1, 0}},
	}
	for i, c := range cases {
		got := appliedIDs(200, []byte(c.body), c.batched, c.ops)
		for j := range c.want {
			if count(got[j]) != c.want[j] {
				t.Errorf("case %d op %d: confirmed %d want %d", i, j, count(got[j]), c.want[j])
			}
		}
	}
	if got := appliedIDs(403, []byte(`{"data":{"createManyNavigationMenuItems":[{"id":"1"}]}}`), false, []favoriteOp{create}); len(got[0]) != 0 {
		t.Error("an HTTP error confirmed an id")
	}
}

func TestOpenedRecordReadsBothUrlFormats(t *testing.T) {
	for u, want := range map[string]string{
		"http://x/object/opportunity/abc":                                      "abc",
		"http://x/objects/opportunities?panel=%2Fobject%2Fopportunity%2Fdef":   "def",
		"http://x/objects/opportunities?panel=%2Fobject%2Fopportunity%2Fg&v=1": "g",
		"http://x/objects/opportunities":                                       "",
		"chrome-error://chromewebdata/":                                        "",
	} {
		if got := openedRecord(u); got != want {
			t.Errorf("%s: got %q want %q", u, got, want)
		}
	}
}

// fakeSecret looks like a secret to the filters but is built at run time: no
// literal in the sources for a secret scanner to find.
var fakeSecret = "tok" + "en=" + "0123456789" + "abcdef"

// AGENT-2219 : la page évincée juste après le clic coupe sa connexion avant la
// réponse de Twenty, qui applique pourtant l'écriture. Le proxy lit la réponse
// quand même : la création est comptée, et la suppression qui suit aussi.
func TestTwentyProxyCountsAWriteWhoseClientLeftBeforeTheAnswer(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{})
	var aborted atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "createMany") {
			close(arrived)
			<-release // the client is gone when Twenty answers
			select {
			case <-r.Context().Done(): // the proxy aborted the exchange with its client
				aborted.Store(true)
			case <-time.After(300 * time.Millisecond): // it let the write finish
			}
			io.WriteString(w, `{"data":{"createManyNavigationMenuItems":[{"id":"fav-1"}]}}`)
			return
		}
		io.WriteString(w, `{"data":{"deleteManyNavigationMenuItems":[{"id":"fav-1"}]}}`)
	}))
	defer up.Close()
	p, err := newTwentyProxy(up.URL, twentyAcmeID)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()

	ctx, leave := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/metadata",
		strings.NewReader(`{"query":"mutation X($i: I!) { createManyNavigationMenuItems(inputs: $i) { id } }","variables":{"inputs":[{"id":"fav-1","targetRecordId":"`+twentyAcmeID+`"}]}}`))
	done := make(chan struct{})
	go func() { _, _ = http.DefaultClient.Do(req); close(done) }()
	select {
	case <-arrived: // Twenty holds the request: the page is evicted with it in flight
	case <-time.After(5 * time.Second):
		t.Fatal("the creation never reached Twenty")
	}
	leave()
	<-done
	time.Sleep(100 * time.Millisecond) // the proxy has seen its client leave
	close(release)
	if n := waitCount(func() int { return p.counts(twentyAcmeID).creates }, 0); n != 1 {
		t.Fatalf("creates = %d, want 1: an applied write whose answer was lost must still be counted", n)
	}
	if aborted.Load() {
		t.Fatal("the proxy aborted the upstream write when its client left")
	}
	r, err := http.Post(p.URL+"/metadata", "application/json",
		strings.NewReader(`{"query":"mutation D($ids: [UUID!]!) { deleteManyNavigationMenuItems(ids: $ids) { id } }","variables":{"ids":["fav-1"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if c := p.counts(twentyAcmeID); c.creates != 1 || c.deletes != 1 {
		t.Fatalf("counts = %+v, want one create and one delete", c)
	}
}

// AGENT-2219 : l'échange amont d'une écriture mesurée, tel que le gestionnaire
// le transmet, n'a aucun délai propre (une réponse tardive reste comptée), ne
// dépend pas du client et finit avec le proxy.
func TestWriteForwardedByTheHandlerHasNoDeadlineAndEndsWithTheProxy(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":{"createManyNavigationMenuItems":[{"id":"fav-1"}]}}`)
	}))
	defer up.Close()
	p, err := newTwentyProxy(up.URL, twentyAcmeID)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan context.Context, 1)
	p.seen = func(r *http.Request) {
		if r.Context().Value(mutationKey{}) != nil {
			got <- r.Context()
		}
	}
	clientCtx, leave := context.WithCancel(context.Background())
	defer leave()
	req, _ := http.NewRequestWithContext(clientCtx, http.MethodPost, p.URL+"/metadata",
		strings.NewReader(`{"query":"mutation X($i: I!) { createManyNavigationMenuItems(inputs: $i) { id } }","variables":{"inputs":[{"id":"fav-1","targetRecordId":"`+twentyAcmeID+`"}]}}`))
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	var ctx context.Context
	select {
	case ctx = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the write never reached the upstream")
	}
	if _, has := ctx.Deadline(); has {
		t.Fatal("the upstream exchange of a write must not expire before the proxy closes")
	}
	leave()
	if ctx.Err() != nil {
		t.Fatal("the upstream exchange must not depend on the client")
	}
	p.close()
	if ctx.Err() == nil {
		t.Fatal("the upstream exchange must end with the proxy")
	}
}

// AGENT-2219 : seule l'écriture mesurée survit à son client ; une autre requête
// garde l'annulation de la page qui part.
func TestOtherRequestsStillFollowTheirClient(t *testing.T) {
	arrived := make(chan struct{})
	ended := make(chan bool, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body) // the server only watches its client once the body is read
		close(arrived)
		select {
		case <-r.Context().Done():
			ended <- true
		case <-time.After(3 * time.Second):
			ended <- false
		}
	}))
	defer up.Close()
	p, err := newTwentyProxy(up.URL, twentyAcmeID)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	ctx, leave := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/graphql",
		strings.NewReader(`{"query":"query Q { navigationMenuItems { id } }"}`))
	go func() { _, _ = http.DefaultClient.Do(req) }()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the upstream")
	}
	leave()
	if !<-ended {
		t.Fatal("a request that measures nothing must be cancelled with its client")
	}
}
