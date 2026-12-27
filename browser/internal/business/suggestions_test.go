package business

import (
	"context"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestDiagnoseFind(t *testing.T) {
	elements := []shared.SnapshotElement{
		{Ref: "@e1", Role: "button", Name: "Enregistrer"},
		{Ref: "@e2", Role: "button", Name: "Annuler"},
		{Ref: "@e3", Role: "link", Name: "Acme"},
	}

	t.Run("unique is nil", func(t *testing.T) {
		if got := diagnoseFind(shared.FindRequest{By: "label", Value: "ok"}, elements, []shared.FindMatch{{Ref: "@e1"}}); got != nil {
			t.Fatalf("diagnostic = %#v, want nil", got)
		}
	})

	t.Run("ambiguous is bounded and safe", func(t *testing.T) {
		got := diagnoseFind(shared.FindRequest{}, elements, []shared.FindMatch{
			{Ref: "@e2", Role: "button", Name: "Annuler", Selector: "[secret]"},
			{Ref: "@e1", Role: "button", Name: "Enregistrer"},
			{Ref: "@e3", Role: "link", Name: "Acme"},
			{Ref: "@e4", Role: "button", Name: "four"},
		})
		if got.Code != "ambiguous" || len(got.Suggestions) != 3 {
			t.Fatalf("diagnostic = %#v", got)
		}
		if got.Suggestions[0].Ref != "@e2" || got.Suggestions[0].Name != "Annuler" {
			t.Fatalf("suggestions = %#v", got.Suggestions)
		}
	})

	t.Run("accent typo and partial text", func(t *testing.T) {
		got := diagnoseFind(shared.FindRequest{By: "label", Value: "Enregistrr"}, elements, nil)
		if got.Code != "no_match" || len(got.Suggestions) != 1 || got.Suggestions[0].Ref != "@e1" {
			t.Fatalf("diagnostic = %#v", got)
		}
		got = diagnoseFind(shared.FindRequest{By: "label", Value: "Acm"}, []shared.SnapshotElement{{Ref: "@e1", Role: "link", Name: "Àcmé"}}, nil)
		if len(got.Suggestions) != 1 || got.Suggestions[0].Ref != "@e1" {
			t.Fatalf("accent diagnostic = %#v", got)
		}
	})

	t.Run("role remains a constraint", func(t *testing.T) {
		got := diagnoseFind(shared.FindRequest{By: "role", Value: "button", Name: "Annulr"}, elements, nil)
		if len(got.Suggestions) != 1 || got.Suggestions[0].Ref != "@e2" {
			t.Fatalf("role diagnostic = %#v", got)
		}
		got = diagnoseFind(shared.FindRequest{By: "role", Value: "button", Name: "Acme"}, elements, nil)
		if len(got.Suggestions) != 0 {
			t.Fatalf("role constraint leaked: %#v", got.Suggestions)
		}
	})
}

func TestFindRecoveryIsAdvisoryAndSessionBound(t *testing.T) {
	m := &BrowserManager{}
	m.storeSnapshotRefs("fixture", &shared.SnapshotResult{SnapshotID: "s1", Elements: []shared.SnapshotElement{
		{Ref: "@e1", Role: "link", Name: "Acme – invoice", Selector: "sensitive-selector"},
		{Ref: "@e2", Role: "link", Name: "Invoice Acme 1234"},
		{Ref: "@e3", Role: "button", Name: "Acne – invoice"},
	}})
	ctx := shared.WithSessionKey(context.Background(), "fixture")
	res, err := m.Find(ctx, shared.FindRequest{By: "role", Value: "link", Name: "Acne – invoice", Exact: true})
	if err != nil || res.Count != 0 || len(res.Matches) != 0 || res.Diagnostic == nil || len(res.Diagnostic.Suggestions) != 1 || res.Diagnostic.Suggestions[0].Ref != "@e1" {
		t.Fatalf("unresolved typo: %#v %v", res, err)
	}
	res, err = m.Find(ctx, shared.FindRequest{By: "role", Value: "link", Name: "Acme", MaxResults: 1})
	if err != nil || res.Count != 1 || res.Diagnostic == nil || res.Diagnostic.Code != "ambiguous" || len(res.Diagnostic.Suggestions) != 2 {
		t.Fatalf("hidden ambiguity: %#v %v", res, err)
	}
	if _, err = m.resolveElement("other", "", "@e1"); err == nil {
		t.Fatal("cross-session ref")
	}
}

func TestDiagnosticEmbeddedLabel(t *testing.T) {
	el := []shared.SnapshotElement{{Ref: "@e1", Name: "2m ago Order Acme Ltd — total 312", Role: "link"}, {Ref: "@e2", Role: "link", Name: "Acme Ltd", Type: "password"}}
	d := diagnoseFind(shared.FindRequest{By: "role", Value: "link", Name: "Acne Ltd"}, el, nil)
	if len(d.Suggestions) != 1 || d.Suggestions[0].Ref != "@e1" {
		t.Fatal(d)
	}
}
