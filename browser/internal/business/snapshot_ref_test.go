package business

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestSnapshotRefResolution(t *testing.T) {
	m := &BrowserManager{}
	target := &shared.SnapshotTarget{ElementRef: "opaque-node", ObservationRef: "private-observation"}
	snap := &shared.SnapshotResult{SnapshotID: "s1", Elements: []shared.SnapshotElement{
		{Ref: "@e1", Role: "link", Name: "Acme", Target: target},
		{Ref: "@e2", Selector: "#other"},
		{Ref: "@e3"},
	}}
	m.storeSnapshotRefs("a", snap)
	for _, args := range [][2]string{{"", "@e1"}, {" @e1 ", ""}} {
		el, err := m.resolveElement("a", args[0], args[1])
		if err != nil || el.Target != target || el.Ref != "@e1" || el.Selector != "" {
			t.Fatalf("resolution = %+v, %v", el, err)
		}
	}
	if _, err := m.resolveSelector("a", "", "@e1"); err == nil {
		t.Fatal("CSS-only operation accepted an empty selector")
	}
	if _, err := m.resolveElement("b", "", "@e1"); err == nil {
		t.Fatal("cross-session ref accepted")
	}
	for _, ref := range []string{"", "@e3", "@e4"} {
		if _, err := m.resolveElement("a", "", ref); err == nil {
			t.Errorf("accepted invalid ref %q", ref)
		}
	}
	if sel, err := m.resolveSelector("a", "", "@e2"); err != nil || sel != "#other" {
		t.Fatalf("CSS ref = %q, %v", sel, err)
	}
	if el, err := m.resolveElement("a", "#explicit", "@e1"); err != nil || el.Selector != "#explicit" || el.Target != nil {
		t.Fatalf("explicit selector = %+v, %v", el, err)
	}
	raw, err := json.Marshal(snap)
	if err != nil || strings.Contains(string(raw), "opaque-node") || strings.Contains(string(raw), "private-observation") {
		t.Fatalf("exposed internal target: %s (%v)", raw, err)
	}
	var req shared.ClickRequest
	if err := json.Unmarshal([]byte(`{"ref":"@e1","target":{"ElementRef":"forged"}}`), &req); err != nil || req.Target != nil {
		t.Fatalf("untrusted target: %+v, %v", req, err)
	}
}
