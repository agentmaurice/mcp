package profile

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestNavigationIsBoundToTheEntityOrigin(t *testing.T) {
	svc, _, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	req := passwordReq("p1", "e1")
	req.AllowedOrigins = []string{"https://idp.example.test"}
	r, err := svc.Open(context.Background(), req)
	if err != nil || r.State != StateConnected {
		t.Fatalf("open: %+v %v", r, err)
	}
	for _, ok := range []string{"https://example.test/page", "https://idp.example.test/sso"} {
		if err := svc.AllowNavigation(r.ProfileRef, ok); err != nil {
			t.Fatalf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"https://autre.example.test/", "http://example.test/", "javascript:alert(1)", "about:blank", ""} {
		err := svc.AllowNavigation(r.ProfileRef, bad)
		if err == nil || !strings.Contains(err.Error(), "navigation_origin_forbidden") {
			t.Fatalf("%q should be refused, got %v", bad, err)
		}
	}
	// A profile nobody sealed binds no entity: nothing is allowed.
	if err := svc.AllowNavigation("profile:unknown", "https://example.test/"); err == nil {
		t.Fatal("unknown profile must refuse")
	}
	// Declared provider origins are origins, not URLs with a path.
	bad := passwordReq("p2", "e2")
	bad.AllowedOrigins = []string{"https://idp.example.test/sso"}
	if _, err := svc.Open(context.Background(), bad); err == nil {
		t.Fatal("an allowed origin with a path must be refused")
	}
}

func TestMarkerVisibleWithoutSessionRefusesTheConfiguration(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	site.publicMarker = true
	req := passwordReq("p1", "e1")
	_, err := svc.Open(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "marker_visible_without_session") {
		t.Fatalf("expected refusal, got %v", err)
	}
	ref, _ := Ref("p1", "e1")
	if _, err := store.LoadState(ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nothing may be sealed for a refused configuration: %v", err)
	}
	if len(site.open) != 0 {
		t.Fatalf("the blank context must be closed: %v", site.open)
	}
	if site.logins != 0 {
		t.Fatal("no login may run on a refused configuration")
	}
}

func TestCheckFailureIsUnknownAndKeepsTheSession(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, err := svc.Open(ctx, passwordReq("p1", "e1"))
	if err != nil || r.State != StateConnected {
		t.Fatalf("open: %+v %v", r, err)
	}
	site.waitErr = errors.New("cdp: connection reset")
	st, err := svc.Status(ctx, r.ProfileRef)
	if err != nil || st.State != StateUnknown || st.Reason != ReasonCheckFailed {
		t.Fatalf("expected unknown, got %+v %v", st, err)
	}
	if strings.Contains(st.Reason, "cdp") {
		t.Fatal("the reason must not carry the raw error")
	}
	kept, err := store.LoadState(r.ProfileRef)
	if err != nil || kept.Reconnect != "" || len(kept.Cookies) == 0 {
		t.Fatalf("session must be kept untouched: %+v %v", kept, err)
	}
	site.waitErr = nil
	st, err = svc.Status(ctx, r.ProfileRef)
	if err != nil || st.State != StateConnected || site.logins != 1 {
		t.Fatalf("later retry should confirm: %+v %v logins=%d", st, err, site.logins)
	}
}

func TestOriginReadFailureIsUnknownAndKeepsTheSession(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	ctx := context.Background()
	r, err := svc.Open(ctx, passwordReq("p1", "e1"))
	if err != nil || r.State != StateConnected {
		t.Fatalf("open: %+v %v", r, err)
	}
	site.originErr = errors.New("cdp: transient")
	st, err := svc.Status(ctx, r.ProfileRef)
	if err != nil || st.State != StateUnknown || st.Reason != ReasonCheckFailed {
		t.Fatalf("expected unknown, got %+v %v", st, err)
	}
	kept, err := store.LoadState(r.ProfileRef)
	if err != nil || kept.Reconnect != "" || len(kept.Cookies) == 0 {
		t.Fatalf("session must be kept: %+v %v", kept, err)
	}
	site.originErr = nil
	if st, err = svc.Status(ctx, r.ProfileRef); err != nil || st.State != StateConnected {
		t.Fatalf("retry: %+v %v", st, err)
	}
}

func TestGuardIsSetWithTheEntityAndProviderOrigins(t *testing.T) {
	svc, site, store, _, _, _ := newTestService(t)
	seedCreds(t, store)
	req := passwordReq("p1", "e1")
	req.AllowedOrigins = []string{"https://idp.example.test"}
	r, err := svc.Open(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(site.guards[r.ProfileRef], ",")
	if got != "https://example.test,https://idp.example.test" {
		t.Fatalf("guard = %q", got)
	}
}
