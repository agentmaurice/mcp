package browser

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestLegacySemanticLocatorUsesOnlySnapshotIdentity(t *testing.T) {
	cases := []struct {
		name    string
		element shared.SnapshotElement
		want    string
	}{
		{name: "test id", element: shared.SnapshotElement{TestID: "save", Name: "Enregistrer"}, want: "test_id"},
		{name: "accessible name", element: shared.SnapshotElement{Name: "Enregistrer"}, want: "label"},
		{name: "text", element: shared.SnapshotElement{Text: "Continuer"}, want: "text"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := semanticLocator(tc.element)
			if got == nil || got["kind"] != tc.want || got["exact"] != true {
				t.Fatalf("locator = %#v, want exact %s", got, tc.want)
			}
		})
	}
	if got := semanticLocator(shared.SnapshotElement{Selector: "#unsafe"}); got != nil {
		t.Fatalf("selector-only snapshot entry became an executable locator: %#v", got)
	}
}

func TestLegacyInteractionUsesKernelOperationsOnly(t *testing.T) {
	script := buildInteractionOpScript("asset", `{"op":"interact"}`, "legacy/anchor")
	if !strings.Contains(script, "createDomInteraction") || !strings.Contains(script, "dispatchAction") {
		t.Fatal("legacy interaction script does not use the pinned kernel")
	}
	for _, action := range []string{"a.kind==='hover'", "a.kind==='press_key'"} {
		if !strings.Contains(script, action) {
			t.Fatalf("legacy interaction script does not dispatch %s", action)
		}
	}
	if strings.Contains(script, "chromedp.Click") || strings.Contains(script, "SendKeys") {
		t.Fatal("legacy interaction script contains a direct CDP fallback")
	}
}

func TestLegacyClickAndFillUseKernelOnRealChrome(t *testing.T) {
	c := realClient(t)
	page := serve(t, `<button id="go" onclick="window.__clicked=(window.__clicked||0)+1">Go</button><input id="q" aria-label="Search"><select id="color" aria-label="Color"><option value="red">Red</option><option value="green">Green</option></select>`)
	ctx := shared.WithSessionKey(context.Background(), "legacy-live")
	if _, err := c.Navigate(ctx, shared.NavigateRequest{URL: page.URL}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Click(ctx, shared.ClickRequest{Selector: "#go"}); err != nil {
		t.Fatalf("legacy click: %v", err)
	}
	if _, err := c.Fill(ctx, shared.FillRequest{Selector: "#q", Value: "orvane", Clear: true}); err != nil {
		t.Fatalf("legacy fill: %v", err)
	}
	if _, err := c.SelectOption(ctx, shared.SelectOptionRequest{Selector: "#color", Values: []string{"green"}}); err != nil {
		t.Fatalf("legacy select: %v", err)
	}
	value, err := c.Evaluate(ctx, shared.EvaluateRequest{Script: `({clicked: window.__clicked || 0, value: document.querySelector('#q').value})`})
	if err != nil {
		t.Fatal(err)
	}
	observed := value.Result.(map[string]interface{})
	if observed["clicked"] != float64(1) || observed["value"] != "orvane" {
		t.Fatalf("legacy kernel result = %#v", observed)
	}
	selected, err := c.Evaluate(ctx, shared.EvaluateRequest{Script: `document.querySelector('#color').value`})
	if err != nil || selected.Result != "green" {
		t.Fatalf("legacy kernel select result = %#v, err=%v", selected.Result, err)
	}
}

func TestLegacyClickKernelUnavailableHasZeroEffectOnRealChrome(t *testing.T) {
	c := realClient(t)
	page := serve(t, `<button id="go" onclick="window.__clicked=(window.__clicked||0)+1">Go</button>`)
	ctx := shared.WithSessionKey(context.Background(), "legacy-kernel-off")
	if _, err := c.Navigate(ctx, shared.NavigateRequest{URL: page.URL}); err != nil {
		t.Fatal(err)
	}
	c.interactionAssetFn = func() ([]byte, error) { return nil, errors.New("kernel disabled for test") }
	if _, err := c.Click(ctx, shared.ClickRequest{Selector: "#go"}); err == nil {
		t.Fatal("click succeeded with the interaction kernel unavailable")
	}
	value, err := c.Evaluate(ctx, shared.EvaluateRequest{Script: `window.__clicked || 0`})
	if err != nil {
		t.Fatal(err)
	}
	if value.Result != float64(0) {
		t.Fatalf("kernel-off click changed the page: %#v", value.Result)
	}
}

func TestLegacySelectKernelUnavailableHasZeroEffectOnRealChrome(t *testing.T) {
	c := realClient(t)
	page := serve(t, `<select id="color" aria-label="Color"><option value="red">Red</option><option value="green">Green</option></select>`)
	ctx := shared.WithSessionKey(context.Background(), "legacy-select-kernel-off")
	if _, err := c.Navigate(ctx, shared.NavigateRequest{URL: page.URL}); err != nil {
		t.Fatal(err)
	}
	c.interactionAssetFn = func() ([]byte, error) { return nil, errors.New("kernel disabled for test") }
	if _, err := c.SelectOption(ctx, shared.SelectOptionRequest{Selector: "#color", Values: []string{"green"}}); err == nil {
		t.Fatal("select succeeded with the interaction kernel unavailable")
	}
	value, err := c.Evaluate(ctx, shared.EvaluateRequest{Script: `document.querySelector('#color').value`})
	if err != nil {
		t.Fatal(err)
	}
	if value.Result != "red" {
		t.Fatalf("kernel-off select changed the page: %#v", value.Result)
	}
}

func TestSnapshotTargetsOnRealChrome(t *testing.T) {
	c := realClient(t)
	ctx := shared.WithSessionKey(context.Background(), "snapshot-live")
	page := serve(t, `<span id="label">Acme</span>
 <a href="#" id="link" aria-label="legacy name" aria-labelledby="label" onclick="window.hits++;return false">Go</a>
 <a href="#" aria-label="Acme" onclick="window.hits+=10;return false">Other</a>
 <input id="q" aria-label="Search">
 <select id="color" aria-label="Color"><option value="red">Red</option><option value="green">Green</option></select>
 <button id="noop">Noop</button><script>window.hits=0</script>`)
	if _, err := c.Navigate(ctx, shared.NavigateRequest{URL: page.URL}); err != nil {
		t.Fatal(err)
	}
	evaluate := func(script string) any {
		t.Helper()
		v, err := c.Evaluate(ctx, shared.EvaluateRequest{Script: script})
		if err != nil {
			t.Fatal(err)
		}
		return v.Result
	}
	snapshot := func() []shared.SnapshotElement {
		t.Helper()
		s, err := c.Snapshot(ctx, shared.SnapshotRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Elements) != 5 || s.Truncated {
			t.Fatalf("unexpected snapshot: %+v", s)
		}
		return s.Elements
	}
	els := snapshot()
	if _, err := c.Click(ctx, shared.ClickRequest{Selector: "#link"}); err != nil {
		t.Fatalf("explicit selector with duplicate accessible name: %v", err)
	}
	if evaluate("window.hits") != float64(1) {
		t.Fatal("explicit selector clicked the wrong link")
	}
	evaluate("window.hits=0")
	if els[0].Selector != "#link" || els[1].Selector == "#link" {
		t.Fatal("CSS metadata assigned to the wrong link")
	}
	// Keep the duplicate kernel name but give the second link a different legacy title.
	evaluate(`(()=>{const el=document.querySelectorAll('a')[1];el.removeAttribute('aria-label');el.title='Other';el.textContent='Acme';return true})()`)
	els = snapshot()
	if els[1].Selector != "" || els[1].Target == nil || els[1].Name != "Acme" {
		t.Fatalf("expected selectorless entry, got %+v", els[1])
	}
	if _, err := c.Click(ctx, shared.ClickRequest{Selector: "#noop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Click(ctx, shared.ClickRequest{Ref: els[1].Ref, Target: els[1].Target}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Fill(ctx, shared.FillRequest{Ref: els[2].Ref, Target: els[2].Target, Value: "ok", Clear: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SelectOption(ctx, shared.SelectOptionRequest{Ref: els[3].Ref, Target: els[3].Target, Values: []string{"green"}}); err != nil {
		t.Fatal(err)
	}
	if got := evaluate(`[window.hits,document.querySelector('#q').value,document.querySelector('#color').value].join('|')`); got != "10|ok|green" {
		t.Fatalf("wrong effects: %v", got)
	}
	reject := func(el shared.SnapshotElement) {
		t.Helper()
		if _, err := c.Click(ctx, shared.ClickRequest{Ref: el.Ref, Selector: el.Selector, Target: el.Target}); err == nil {
			t.Fatal("stale or ambiguous click accepted")
		}
		if evaluate("window.hits") != float64(10) {
			t.Fatal("rejected click had an effect")
		}
	}
	fresh := snapshot()
	reject(els[0])
	evaluate(`document.getElementById('link').setAttribute('role','button');true`)
	reject(fresh[0])
	evaluate(`const a=document.getElementById('link');a.removeAttribute('role');a.replaceWith(a.cloneNode(true));true`)
	reject(fresh[0])
	fresh = snapshot()
	// A renamed link may now contain a child with the old role and name.
	// The child must never inherit the parent's compact reference.
	evaluate(`document.getElementById('label').textContent='Renamed';document.getElementById('link').innerHTML='<span role="link" aria-label="Acme">Other</span>';true`)
	reject(fresh[0])
	evaluate(`history.pushState(null,'','/another'); true`)
	reject(fresh[1])
}

func TestSnapshotCoverageOnRealChrome(t *testing.T) {
	c := realClient(t)
	ctx := shared.WithSessionKey(context.Background(), "snapshot-budget")
	page := serve(t, strings.Repeat("<button>Open</button>", 101))
	if _, err := c.Navigate(ctx, shared.NavigateRequest{URL: page.URL}); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{1, 51, 100, 200} {
		s, err := c.Snapshot(ctx, shared.SnapshotRequest{MaxElements: limit})
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Elements) != min(limit, 100) || !s.Truncated {
			t.Fatalf("limit %d: len=%d truncated=%v", limit, len(s.Elements), s.Truncated)
		}
	}
}

func TestSnapshotWithoutCoverageIsPartial(t *testing.T) {
	raw := map[string]any{}
	if err := mergeKernelObservation(raw, &InteractionOpResponse{Result: []byte(`{"elements":[]}`)}); err != nil {
		t.Fatal(err)
	}
	if raw["truncated"] != true {
		t.Fatal("missing coverage reported as complete")
	}
}

func TestSnapshotCSSMetadataRequiresUniqueObservedMarker(t *testing.T) {
	raw := map[string]any{"elements": []any{
		map[string]any{"legacy_ref": "@e2", "role": "link", "name": "Acme", "selector": "#second"},
		map[string]any{"legacy_ref": "@e1", "role": "link", "name": "Acme", "selector": "#first"},
		map[string]any{"legacy_ref": "@e1", "role": "link", "name": "Acme", "selector": "#stale"},
	}}
	obs := &InteractionOpResponse{Result: []byte(`{"elements":[
 {"element_ref":"one","legacy_ref":"@e1","role":"link","accessible_name":"Acme"},
 {"element_ref":"two","legacy_ref":"@e2","role":"link","accessible_name":"Acme"}]}`)}
	if err := mergeKernelObservation(raw, obs); err != nil {
		t.Fatal(err)
	}
	els := raw["elements"].([]any)
	if getMapString(els[0].(map[string]any), "selector") != "" || getMapString(els[1].(map[string]any), "selector") != "#second" {
		t.Fatal("duplicate or out-of-order legacy markers misattributed CSS")
	}
}
