package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// Pinned copy of pilote-maurice/contracts/capability-arguments/v1/vectors.json
// (AGENT-2199): the filter below is replayed on the common vector so a drift
// from Relay and the Chrome AM extension fails here.
const capabilityVectorsSHA256 = "ff5f78fcf32fe7d54e0eb81f15b9123d4ce04a841a22446c3ccd6519ee5803f0"

type capabilityVectors struct {
	Keys   []struct{ Key, Verdict string }   `json:"keys"`
	Values []struct{ Value, Verdict string } `json:"values"`
	Only   struct {
		Values []struct{ Value, Verdict string } `json:"values"`
	} `json:"mcp_browser_only"`
}

func loadCapabilityVectors(t *testing.T) capabilityVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/capability-arguments-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != capabilityVectorsSHA256 {
		t.Fatalf("the pinned copy differs from contracts/capability-arguments/v1/vectors.json: sha256 %x", sum)
	}
	var v capabilityVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func verdictOf(err error) string {
	if err != nil {
		return "refuse"
	}
	return "accept"
}

func TestCapabilityArgumentsFollowTheCommonVector(t *testing.T) {
	v := loadCapabilityVectors(t)
	for _, c := range v.Keys {
		_, err := checkCapabilityArguments(map[string]interface{}{c.Key: "x"}, true)
		if got := verdictOf(err); got != c.Verdict {
			t.Errorf("key %q: %s, vector says %s", c.Key, got, c.Verdict)
		}
	}
	for _, c := range append(v.Values, v.Only.Values...) {
		_, err := checkCapabilityArguments(map[string]interface{}{"name": c.Value}, true)
		if got := verdictOf(err); got != c.Verdict {
			t.Errorf("value %q: %s, vector says %s", c.Value, got, c.Verdict)
		}
	}
}
