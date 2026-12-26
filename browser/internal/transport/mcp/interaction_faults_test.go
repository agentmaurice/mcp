//go:build benchfaults

package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
)

// consumingAuthority refuses a grant it did not sign and a challenge it has
// already consumed, like the calling server authority.
type consumingAuthority struct {
	mu       sync.Mutex
	consumed map[string]bool
	calls    int
}

func (a *consumingAuthority) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Grant       string                          `json:"grant"`
			Phase       string                          `json:"phase"`
			Observation interactionAuthorityObservation `json:"observation"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.calls++
		if p.Grant != "signed-grant" {
			http.Error(w, "admission refused", http.StatusForbidden)
			return
		}
		if p.Phase == "confirm" {
			if a.consumed[p.Observation.ProofChallenge] {
				http.Error(w, "challenge consumed", http.StatusConflict)
				return
			}
			a.consumed[p.Observation.ProofChallenge] = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"receipt":{"status":"confirmed"}}`))
	})
}

func TestTamperedTokenIsRefusedByTheAuthority(t *testing.T) {
	faults.Reset()
	a := &consumingAuthority{consumed: map[string]bool{}}
	srv := httptest.NewServer(a.handler(t))
	defer srv.Close()
	client, err := newInteractionAuthorityForTest(srv.URL, "test-authority-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	obs := interactionAuthorityObservation{ObservationRef: "o1", Path: "/object/opportunity/x", VisibleHeading: "Acme", ProofChallenge: "c-1"}
	if _, err := client.Confirm(context.Background(), "signed-grant", 1, obs); err != nil {
		t.Fatalf("an honest grant must pass: %v", err)
	}
	if err := faults.Arm(faults.TamperToken); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Claim(context.Background(), "signed-grant", interactionClaimBinding{}); err == nil {
		t.Fatal("a tampered grant must be refused")
	}
	if _, err := client.Claim(context.Background(), "signed-grant", interactionClaimBinding{}); err != nil && a.calls != 3 {
		t.Fatalf("the hook must fire once only (calls=%d, err=%v)", a.calls, err)
	}
}

func TestConsumedChallengeIsRefusedAndNotConfirmed(t *testing.T) {
	faults.Reset()
	a := &consumingAuthority{consumed: map[string]bool{}}
	srv := httptest.NewServer(a.handler(t))
	defer srv.Close()
	client, err := newInteractionAuthorityForTest(srv.URL, "test-authority-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := faults.Arm(faults.ConsumedChallenge); err != nil {
		t.Fatal(err)
	}
	obs := interactionAuthorityObservation{ObservationRef: "o2", Path: "/object/opportunity/x", VisibleHeading: "Acme", ProofChallenge: "c-2"}
	if _, err := client.Confirm(context.Background(), "signed-grant", 1, obs); err == nil {
		t.Fatal("a consumed challenge must not yield a receipt")
	}
}
