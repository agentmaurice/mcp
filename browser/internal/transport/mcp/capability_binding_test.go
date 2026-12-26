package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// AGENT-2190: a browser_capability_run context is bound to one capability and
// one set of arguments; the call is checked and filtered before the authority
// is asked anything, and the authority is shown what the effect executes.

func TestCapabilityArgumentsDigestMatchesTheCallingServer(t *testing.T) {
	// Same vector as calling server heldsession sharedArgumentsVector
	// (entities.DigestProfileArguments).
	got := capabilityArgumentsDigest(map[string]string{"reference": "ORV-2026-114", "name": "Acme"})
	if got != "c74e6b626821da293823b05313c2d21fbeb68d31895ba9a9d96b99fa929a8e2a" {
		t.Fatalf("digest = %s", got)
	}
}

func TestAGrantForOneCapabilityRunsNoOtherCapabilityNorOtherArguments(t *testing.T) {
	h, fb, auth := capabilityHandler(t)
	granted := map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme"}}
	header := capHeaderFor(granted)
	for name, args := range map[string]map[string]any{
		"other capability":    {"capability": "record.attach", "arguments": map[string]any{"name": "Acme"}},
		"pinned version":      {"capability": "record.open@1.0.0", "arguments": map[string]any{"name": "Acme"}},
		"other argument":      {"capability": "record.open", "arguments": map[string]any{"name": "Evil"}},
		"extra argument":      {"capability": "record.open", "arguments": map[string]any{"name": "Acme", "note": "x"}},
		"no arguments":        {"capability": "record.open"},
		"capability with sp.": {"capability": " record.open", "arguments": map[string]any{"name": "Acme"}},
	} {
		_, out := callProfileTool(t, h, header, capabilityRunToolName, args)
		if !strings.Contains(out, "capability_not_granted") {
			t.Fatalf("%s: %s", name, out)
		}
	}
	if len(fb.ops) != 0 || len(fb.navigated) != 0 || len(auth.phases) != 0 {
		t.Fatalf("refused calls reached the authority or the page: ops=%d nav=%v phases=%v", len(fb.ops), fb.navigated, auth.phases)
	}
	// The granted call itself runs, once: the variants above were refused by
	// the binding, not by a consumed operation (the authority saw nothing).
	if _, out := callProfileTool(t, h, header, capabilityRunToolName, granted); !strings.Contains(out, `ok\":true`) {
		t.Fatalf("granted call refused: %s", out)
	}
	if len(auth.phases) != 3 || !strings.HasPrefix(auth.phases[0], "claim:") || auth.phases[1] != "begin" || auth.phases[2] != "confirm:done" {
		t.Fatalf("authority phases = %v", auth.phases)
	}
	if len(auth.bindings) != 2 || auth.bindings[0].CapabilityRef != "record.open@1.0.0" || auth.bindings[0].Arguments["name"] != "Acme" {
		t.Fatalf("bindings = %+v", auth.bindings)
	}
	// The same grant, once spent, is refused at the authority.
	if _, out := callProfileTool(t, h, header, capabilityRunToolName, granted); !strings.Contains(out, "profile_authority_refused") {
		t.Fatalf("spent grant served: %s", out)
	}
}

func TestTheAuthorityIsShownTheExecutedCapabilityAndArgumentsAtClaimAndBegin(t *testing.T) {
	h, _, auth := capabilityHandler(t)
	if _, out := callCap(t, h, map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme"}}); !strings.Contains(out, `ok\":true`) {
		t.Fatalf("run refused: %s", out)
	}
	if len(auth.bindings) != 2 {
		t.Fatalf("bindings = %+v", auth.bindings)
	}
	for i, b := range auth.bindings {
		if b.Tool != capabilityRunToolName || b.CapabilityRef != "record.open@1.0.0" || len(b.Arguments) != 1 || b.Arguments["name"] != "Acme" {
			t.Fatalf("binding %d = %+v", i, b)
		}
	}
	// An authority refusal (409: other capability or arguments) stops before
	// any effect.
	h2, fb2, auth2 := capabilityHandler(t)
	auth2.deny = "claim"
	if _, out := callCap(t, h2, map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme"}}); !strings.Contains(out, "profile_authority_refused") {
		t.Fatalf("claim refusal ignored: %s", out)
	}
	h3, fb3, auth3 := capabilityHandler(t)
	auth3.deny = "begin"
	if _, out := callCap(t, h3, map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme"}}); !strings.Contains(out, "profile_authority_refused") {
		t.Fatalf("begin refusal ignored: %s", out)
	}
	if len(fb2.ops)+len(fb3.ops)+len(fb2.navigated)+len(fb3.navigated) != 0 {
		t.Fatal("an effect ran after an authority refusal")
	}
}

func TestUnsafeArgumentsAreRefusedBeforeAnyEffect(t *testing.T) {
	h, fb, auth := capabilityHandler(t)
	for _, extra := range []map[string]any{
		{"script": "x"}, {"scripts": "x"}, {"url": "x"}, {"selector": "x"}, {"html": "x"}, {"javascript": "x"},
		{"my_script": "x"}, {"scriptinjection": "x"}, {"descriptionscript": "x"}, {"scrdescriptionipt": "x"},
		{"descriptifurl": "x"}, {"source_url": "x"}, {"transcripthtml": "x"}, {"DescriptionScript": "x"},
		{"note": "<script>alert(1)</script>"}, {"note": "javascript:alert(1)"}, {"note": "JavaScript :alert(1)"},
		{"note": "a <b>x</b>"}, {"note": "http://x.test/"}, {"note": "file:///etc/passwd"}, {"note": "a > b"},
	} {
		args := map[string]any{"name": "Acme"}
		for k, v := range extra {
			args[k] = v
		}
		call := map[string]any{"capability": "record.open", "arguments": args}
		// Signed for exactly these arguments: the filter, not the binding, refuses.
		if _, out := callCap(t, h, call); !strings.Contains(out, "capability_arguments_refused") {
			t.Fatalf("%v accepted: %s", extra, out)
		}
	}
	if len(fb.ops) != 0 || len(fb.navigated) != 0 || len(auth.phases) != 0 {
		t.Fatalf("an unsafe call reached the authority or the page: %v", auth.phases)
	}
	// Words where "script" is only a substring, and plain text, pass.
	for _, extra := range []map[string]any{{"description": "Objet"}, {"descriptif": "## Contexte\nTexte"}, {"transcript": "x"}, {"source": "Portail Orvane"}} {
		args := map[string]any{"name": "Acme"}
		for k, v := range extra {
			args[k] = v
		}
		if _, out := callCap(t, h, map[string]any{"capability": "record.open", "arguments": args}); !strings.Contains(out, `ok\":true`) {
			t.Fatalf("%v refused: %s", extra, out)
		}
	}
}

func TestArgumentsAreBounded(t *testing.T) {
	h, fb, _ := capabilityHandler(t)
	big := map[string]any{"name": "Acme"}
	for _, k := range []string{"a", "b", "c"} {
		big[k] = strings.Repeat("x", 4000)
	}
	if _, out := callCap(t, h, map[string]any{"capability": "record.open", "arguments": big}); !strings.Contains(out, "exceed") {
		t.Fatalf("oversized arguments: %s", out)
	}
	if len(fb.ops) != 0 {
		t.Fatal("oversized arguments ran")
	}
}

func TestACapabilityContextWithoutBindingAndAnotherToolWithOneAreRefused(t *testing.T) {
	now := time.Now()
	c := claimsFor("alice", "crm", time.Minute, capabilityRunToolName)
	c.Capability, c.ArgsDigest = "", ""
	tok, _ := SignProfileContext(testContextKey, c)
	if _, err := verifyProfileContext(testKeys(), tok, now); err == nil {
		t.Fatal("unbound capability context accepted")
	}
	c = claimsFor("alice", "crm", time.Minute, capabilityRunToolName)
	c.ArgsDigest = "not-a-digest"
	tok, _ = SignProfileContext(testContextKey, c)
	if _, err := verifyProfileContext(testKeys(), tok, now); err == nil {
		t.Fatal("malformed digest accepted")
	}
	for _, tool := range []string{"browser_profile_close", ""} {
		c = claimsFor("alice", "crm", time.Minute, tool)
		c.Capability, c.ArgsDigest = "record.open", capabilityArgumentsDigest(nil)
		tok, _ = SignProfileContext(testContextKey, c)
		if _, err := verifyProfileContext(testKeys(), tok, now); err == nil {
			t.Fatalf("%q context with a capability binding accepted", tool)
		}
	}
	c = claimsFor("alice", "crm", time.Minute, capabilityRunToolName)
	tok, _ = SignProfileContext(testContextKey, c)
	tp, err := verifyProfileContext(testKeys(), tok, now)
	if err != nil || tp.CapabilityRef != "record.open" || tp.ArgumentsDigest != c.ArgsDigest {
		t.Fatalf("bound context: %+v %v", tp, err)
	}
}

func TestTheAuthorityClientPresentsTheBindingAtTheBegin(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		bodies = append(bodies, m)
		_, _ = w.Write([]byte(`{"decision":"dispatch","generation":1,"proof_challenge":"p"}`))
	}))
	defer srv.Close()
	c, err := newProfileAuthorityClient(srv.URL, strings.Repeat("k", 40), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	b := profileClaimBinding{Person: "alice", Entity: "crm", ProfileRef: "profile:x", Operation: "op1", Tool: capabilityRunToolName,
		CapabilityRef: "record.open@1.0.0", Arguments: map[string]string{"name": "Acme"}}
	if _, err := c.Begin(context.Background(), "grant", 1, b); err != nil {
		t.Fatal(err)
	}
	e, _ := bodies[0]["expected"].(map[string]any)
	args, _ := e["arguments"].(map[string]any)
	if bodies[0]["phase"] != "begin" || e["capability_ref"] != "record.open@1.0.0" || args["name"] != "Acme" {
		t.Fatalf("begin body = %v", bodies[0])
	}
}

func TestTheOpenPathIsTheOneTheContextWasSignedFor(t *testing.T) {
	h, fb, auth := capabilityHandler(t)
	granted := map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "open_path": "/records"}
	header := capHeaderFor(granted)
	for _, p := range []any{"/records/other", nil} {
		args := map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme"}}
		if p != nil {
			args["open_path"] = p
		}
		if _, out := callProfileTool(t, h, header, capabilityRunToolName, args); !strings.Contains(out, "capability_not_granted") {
			t.Fatalf("open_path %v: %s", p, out)
		}
	}
	if len(fb.navigated) != 0 || len(fb.ops) != 0 || len(auth.phases) != 0 {
		t.Fatalf("a swapped path reached the authority or the page: %v %v", fb.navigated, auth.phases)
	}
	if _, out := callProfileTool(t, h, header, capabilityRunToolName, granted); !strings.Contains(out, `ok\":true`) {
		t.Fatalf("granted call refused: %s", out)
	}
	if len(auth.bindings) != 2 || auth.bindings[0].OpenPath != "/records" || auth.bindings[1].OpenPath != "/records" {
		t.Fatalf("bindings = %+v", auth.bindings)
	}
}

func TestTheDeadlineIsTheOneTheContextWasSignedFor(t *testing.T) {
	h, fb, auth := capabilityHandler(t)
	granted := map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme"}, "deadline_ms": 100}
	header := capHeaderFor(granted)
	for _, d := range []any{30000, nil} {
		args := map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme"}}
		if d != nil {
			args["deadline_ms"] = d
		}
		if _, out := callProfileTool(t, h, header, capabilityRunToolName, args); !strings.Contains(out, "capability_not_granted") {
			t.Fatalf("deadline %v: %s", d, out)
		}
	}
	if len(fb.ops) != 0 || len(auth.phases) != 0 {
		t.Fatal("a changed deadline reached the authority or the page")
	}
	if _, out := callProfileTool(t, h, header, capabilityRunToolName, granted); !strings.Contains(out, `ok\":true`) {
		t.Fatalf("granted call refused: %s", out)
	}
	if auth.bindings[0].DeadlineMS != 100 || auth.bindings[1].DeadlineMS != 100 {
		t.Fatalf("bindings = %+v", auth.bindings)
	}
}

func TestDataURIsAreRefused(t *testing.T) {
	h, fb, auth := capabilityHandler(t)
	for _, v := range []string{"data:text/html,%3Cscript%3Ealert(1)%3C/script%3E", "DATA:image/svg+xml;base64,PHN2Zz4=", "x data:,hello", "data:;base64,AAAA", "data:x-test/plain,hello", "data:application/vnd.x+json,{}", "data:  text/plain,hi"} {
		if _, out := callCap(t, h, map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme", "note": v}}); !strings.Contains(out, "capability_arguments_refused") {
			t.Fatalf("%q accepted: %s", v, out)
		}
	}
	if len(fb.ops) != 0 || len(auth.phases) != 0 {
		t.Fatal("a data URI reached the authority or the page")
	}
	// Plain text that mentions data passes.
	if _, out := callCap(t, h, map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "Acme", "note": "data: 12 lignes, métadonnées"}}); !strings.Contains(out, `ok\":true`) {
		t.Fatalf("plain text refused: %s", out)
	}
}
