package business

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestDiffFeedbackMatchesSemanticMultisetAndUsesAfterRefs(t *testing.T) {
	before := feedbackSnapshot("https://example.test/a", false,
		shared.SnapshotElement{Ref: "@old", Role: "button", Name: "Save"},
		shared.SnapshotElement{Ref: "@gone", Role: "link", Name: "Old"},
	)
	after := feedbackSnapshot("https://example.test/a", false,
		shared.SnapshotElement{Ref: "@new-number", Role: "button", Name: "Save"},
		shared.SnapshotElement{Ref: "@add", Role: "link", Name: "New"},
	)
	got := diffFeedback(before, after, nil)
	if got.Status != "changed" || len(got.Added) != 1 || got.Added[0].Ref != "@add" || len(got.Removed) != 1 || got.Removed[0].Ref != "" {
		t.Fatalf("feedback = %+v", got)
	}
}

func TestDiffFeedbackTruncationDoesNotInventRemovals(t *testing.T) {
	before := feedbackSnapshot("https://example.test", true, shared.SnapshotElement{Ref: "@gone", Role: "link", Name: "Gone"})
	after := feedbackSnapshot("https://example.test", false)
	got := diffFeedback(before, after, nil)
	if got.Status != "partial" || !got.Truncated || len(got.Removed) != 0 {
		t.Fatalf("feedback = %+v", got)
	}
}

func TestDiffFeedbackUnavailableAndNavigation(t *testing.T) {
	if got := diffFeedback(nil, feedbackSnapshot("u", false), nil); got.Status != "unavailable" {
		t.Fatalf("nil before = %+v", got)
	}
	got := diffFeedback(feedbackSnapshot("https://a", false), feedbackSnapshot("https://b", false), nil)
	if got.Status != "changed" || !got.URLChanged {
		t.Fatalf("navigation = %+v", got)
	}
}

func TestDiffFeedbackBoundsAndDoesNotEchoSensitiveNames(t *testing.T) {
	afterElements := make([]shared.SnapshotElement, 0, 10)
	for i := 0; i < 10; i++ {
		afterElements = append(afterElements, shared.SnapshotElement{Ref: "@" + string(rune('a'+i)), Role: "link", Name: "Item" + string(rune('a'+i))})
	}
	afterElements = append(afterElements, shared.SnapshotElement{Ref: "@secret", Role: "text", Name: "top-secret-value"})
	got := diffFeedback(feedbackSnapshot("u", false), feedbackSnapshot("u", false, afterElements...), []string{"secret-value"})
	if len(got.Added) != feedbackDiffLimit {
		t.Fatalf("added bound = %d", len(got.Added))
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "secret-value") || strings.Contains(string(raw), "top-secret") || strings.Contains(string(raw), "selector") {
		t.Fatalf("sensitive data leaked: %s", raw)
	}
}

func feedbackSnapshot(url string, truncated bool, elements ...shared.SnapshotElement) *shared.SnapshotResult {
	return &shared.SnapshotResult{URL: url, Truncated: truncated, Elements: elements}
}

func TestFeedbackDoesNotEchoSensitiveOrLongNames(t *testing.T) {
	after := feedbackSnapshot("https://example.test/?secret=query", false,
		shared.SnapshotElement{Role: "textbox", Type: "password", Name: "passphrase"},
		shared.SnapshotElement{Role: "link", Name: "invoice CUSTOMER", Selector: "#secret"},
		shared.SnapshotElement{Role: "button", Name: strings.Repeat("ü", 512), Text: "secret body"})
	d := diffFeedback(feedbackSnapshot("a", false), after, []string{"customer"})
	data, _ := json.Marshal(d)
	if !d.URLChanged || len(d.Added) != 1 || len(data) > 420 || strings.Contains(string(data), "passphrase") || strings.Contains(string(data), "secret") || strings.Contains(string(data), "CUSTOMER") {
		t.Fatalf("unsafe diff %q", data)
	}
}

func TestRestoreViewScope(t *testing.T) {
	const prev = "https://app.example/list?filter=abc"
	for _, tc := range []struct {
		name, key, before, after string
		ok                       bool
	}{
		{"panel", "a", prev, prev + "&panel=123", true},
		{"profile", "profile:a", prev, prev + "&panel=123", false},
		{"unchanged", "a", prev, prev, false},
		{"fragment", "a", prev, prev + "#detail", false},
		{"other site", "a", prev, "https://other.example/list?panel=1", false},
		{"other route", "a", prev, "https://app.example/item?panel=1", false},
		{"credentials", "a", prev, "https://someone@app.example/list?panel=1", false},
		{"scheme", "a", prev, "http://app.example/list?panel=1", false},
		{"opaque", "a", "about:blank", "about:blank?view=1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &BrowserManager{}
			snap := &shared.SnapshotResult{URL: tc.after}
			m.storeSnapshotRefs(tc.key, snap)
			if got := m.rememberView(tc.key, tc.before); got != tc.ok {
				t.Fatalf("can restore = %v", got)
			}
			if m.rememberView("other", tc.before) {
				t.Fatal("cross-session restoration")
			}
			m.storeSnapshotRefs(tc.key, snap)
			if m.snapshotBySess[tc.key].previousViewURL != "" {
				t.Fatal("retained previous view after snapshot replacement")
			}
		})
	}
}
