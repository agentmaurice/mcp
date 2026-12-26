package browser

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
)

type secretVectors struct {
	Match      [][]string `json:"match"`
	Additional [][]string `json:"additional"`
	Clean      []string   `json:"clean"`
}

func loadVectors(t *testing.T) secretVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/secret_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v secretVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSecretRuleVectors(t *testing.T) {
	v := loadVectors(t)
	for _, parts := range append(append([][]string{}, v.Match...), v.Additional...) {
		if s := strings.Join(parts, ""); !ContainsSecret(s) {
			t.Errorf("secret not recognised: %q", s)
		}
	}
	for _, s := range v.Clean {
		if ContainsSecret(s) {
			t.Errorf("clean text refused: %q", s)
		}
	}
}

// The rule of the extension is the one applied here: same sources as its
// SECRET_PATTERNS when its repository is next to this one, same verdict on the
// shared vectors always. The extension rule alone recognises every "match"
// vector, and nothing it refuses is clean.
func TestSecretRuleParityWithExtension(t *testing.T) {
	v := loadVectors(t)
	for _, parts := range v.Match {
		s := strings.Join(parts, "")
		hit := false
		for _, p := range extensionPatterns {
			if p.compile().MatchString(s) {
				hit = true
			}
		}
		if !hit {
			t.Errorf("extension patterns miss %q", s)
		}
	}
	// The snapshot of the extension rule is always compared: the rule here is
	// the extension's, pattern for pattern, even where its repository is absent.
	snap, err := os.ReadFile("testdata/extension_secret_patterns.txt")
	if err != nil {
		t.Fatal(err)
	}
	var want []jsPattern
	for _, line := range strings.Split(string(snap), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		flag, src, _ := strings.Cut(line, "|")
		want = append(want, jsPattern{src: src, ignoreCase: flag == "i"})
	}
	if len(want) != len(extensionPatterns) {
		t.Fatalf("snapshot has %d patterns, rule %d", len(want), len(extensionPatterns))
	}
	for i := range want {
		if want[i] != extensionPatterns[i] {
			t.Errorf("pattern %d differs from the snapshot of the extension: %q vs %q", i, extensionPatterns[i].src, want[i].src)
		}
	}
	// Where the extension repository is next to this one, the snapshot itself is
	// compared with its live source, so that drift is seen.
	path := os.Getenv("FRERE_PROFILE_CAPABILITY_TS")
	if path == "" {
		path = "../../../../frere-maurice/src/tools/profile-capability.ts"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Logf("extension source not reachable (%v): snapshot only", err)
		return
	}
	block := regexp.MustCompile(`(?s)const SECRET_PATTERNS: RegExp\[\] = \[(.*?)\n\];`).FindSubmatch(raw)
	if block == nil {
		t.Fatal("SECRET_PATTERNS not found in the extension source")
	}
	lit := regexp.MustCompile(`(?m)^\s*/(.+)/(iu|u)\s*,?\s*$`).FindAllStringSubmatch(string(block[1]), -1)
	if len(lit) != len(want) {
		t.Fatalf("the extension now has %d patterns, the snapshot %d: update the snapshot and the rule (AGENT-2214)", len(lit), len(want))
	}
	for i, m := range lit {
		if m[1] != want[i].src || (m[2] == "iu") != want[i].ignoreCase {
			t.Errorf("extension pattern %d drifted from the snapshot: %s/%s", i, m[1], m[2])
		}
	}
}

func TestSecretBeyondFiftiethElementIsRefusedBeforeEffect(t *testing.T) {
	// The kernel observation is capped at 50 elements; the gate reads the whole page.
	f := &fakeExec{page: strings.Repeat("Ligne ordinaire\n", 500) + "Copier token=" + strings.Join([]string{"abcdef", "0123456789", "abcdef01"}, "")}
	sess, p := session(t, f)
	capability, _ := p.Capability("item.save", "1.0.0")
	res, err := sess.Run(context.Background(), capability, map[string]string{"name": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Code != "secret_filtered" || res.EffectDispatched {
		t.Fatalf("want refusal before effect, got %+v", res)
	}
	for _, r := range f.reqs {
		if r.Op == "interact" {
			t.Fatal("an interact was sent")
		}
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "0123456789") {
		t.Fatalf("secret in the result: %s", raw)
	}
	last := res.Ops[len(res.Ops)-1]
	if last.Status != "refused" || last.Code != "secret_filtered" || last.Dispatch != "not_sent" {
		t.Fatalf("receipt: %+v", last)
	}
}

func TestCleanPagePassesTheSecretGate(t *testing.T) {
	f := &fakeExec{page: "Une page propre, avec un Token de texte et rien d'autre"}
	sess, p := session(t, f)
	capability, _ := p.Capability("item.save", "1.0.0")
	res, err := sess.Run(context.Background(), capability, map[string]string{"name": "x"})
	if err != nil || !res.OK || f.scans == 0 {
		t.Fatalf("res=%+v err=%v scans=%d", res, err, f.scans)
	}
}

func TestUnreadablePageFailsClosed(t *testing.T) {
	f := &fakeExec{scanErr: errors.New("page too large")}
	sess, p := session(t, f)
	capability, _ := p.Capability("item.save", "1.0.0")
	res, _ := sess.Run(context.Background(), capability, map[string]string{"name": "x"})
	if res.OK || res.Code != "secret_filtered" || res.EffectDispatched {
		t.Fatalf("an unreadable page must refuse: %+v", res)
	}
}

func TestSecretInAnAnswerIsNeverJournaled(t *testing.T) {
	secret := strings.Join([]string{"sk", "_live_", "abcdefghijklmnop1234"}, "")
	f := &fakeExec{results: map[string]InteractionOpResponse{
		"find": {Status: "completed", Result: json.RawMessage(`{"elements":[{"ref":"e1","name":"Clé ` + secret + `"}]}`)}}}
	sess, p := session(t, f)
	capability, _ := p.Capability("item.save", "1.0.0")
	res, _ := sess.Run(context.Background(), capability, map[string]string{"name": "x"})
	raw, _ := json.Marshal(res)
	if res.OK || res.Code != "secret_filtered" || strings.Contains(string(raw), secret) || res.EffectDispatched {
		t.Fatalf("unexpected: %s", raw)
	}
}

// A secret the page grows after the target was found, and before the click, is
// read: the scan is the last step before the effect.
func TestSecretGrownBeforeTheClickIsRefused(t *testing.T) {
	f := &fakeExec{page: "propre"}
	f.onOp = func(op string) {
		if op == "find" {
			f.page = "propre\npassword=" + strings.Join([]string{"abcdef", "123456"}, "")
		}
	}
	sess, p := session(t, f)
	capability, _ := p.Capability("item.save", "1.0.0")
	res, _ := sess.Run(context.Background(), capability, map[string]string{"name": "x"})
	if res.OK || res.Code != "secret_filtered" || res.EffectDispatched {
		t.Fatalf("a secret grown after the find must refuse: %+v", res)
	}
	for i, o := range f.order {
		if o == "interact" && (i == 0 || f.order[i-1] != "scan") {
			t.Fatalf("the click is not right after a scan: %v", f.order)
		}
	}
}

// A line break inside an answer is a real one for the rule, not an escaped pair.
func TestSecretAcrossALineBreakInAnAnswerIsRefused(t *testing.T) {
	answer := map[string]string{"name": "Bearer\n" + strings.Join([]string{"abcdefgh", "12345678"}, "")}
	if !ContainsSecretJSON(answer) {
		t.Fatal("a secret split by a line break escaped the answer scan")
	}
	if ContainsSecretJSON(map[string]string{"name": "Bearer\nshort"}) {
		t.Fatal("clean answer refused")
	}
}

// The encoding of an answer is not a line break: a clean label with a real one
// stays clean.
func TestAnswerWithARealLineBreakAfterAKeyWordIsNotASecret(t *testing.T) {
	if ContainsSecretJSON(map[string]string{"label": "password: abc\nnote ordinaire"}) {
		t.Fatal("clean answer taken for a secret")
	}
}

// The answer scan reads decoded strings at any depth, keys included, and never
// the escaped form of a line break.
func TestAnswerScanReadsNestedStringsAndKeys(t *testing.T) {
	secret := strings.Join([]string{"abcdefgh", "12345678"}, "")
	nested := map[string]any{"a": []any{map[string]any{"b": "Bearer " + secret}}}
	if !ContainsSecretJSON(nested) {
		t.Fatal("nested secret missed")
	}
	if !ContainsSecretJSON(map[string]string{"Bearer " + secret: "x"}) {
		t.Fatal("secret in a key missed")
	}
	if ContainsSecretJSON(map[string]any{"label": []string{"password: abc", "note ordinaire"}, "n": 3}) {
		t.Fatal("clean nested answer refused")
	}
}

// The refusal receipt never copies a free string of the dropped answer.
func TestRefusalReceiptNeverEchoesTheDroppedAnswer(t *testing.T) {
	leak := "password=" + strings.Join([]string{"abcdef", "123456"}, "")
	f := &fakeExec{results: map[string]InteractionOpResponse{"interact": {Status: "completed", ActionDispatch: leak}}}
	sess, p := session(t, f)
	capability, _ := p.Capability("item.save", "1.0.0")
	res, _ := sess.Run(context.Background(), capability, map[string]string{"name": "x"})
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), leak) || res.Code != "secret_filtered" || !res.EffectDispatched {
		t.Fatalf("the receipt must not carry the dropped value, and the sent effect stays counted: %s", raw)
	}
	for _, o := range res.Ops {
		if o.Op == "interact" && o.Status == "refused" && o.Dispatch != "unknown" {
			t.Fatalf("dispatch = %q", o.Dispatch)
		}
	}
}
