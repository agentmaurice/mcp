//go:build benchfaults

package mcp

import (
	"strings"
	"testing"
	"time"
)

// RunCapability signs exactly the arguments it sends, whatever their Go type
// (AGENT-2199): a typed map must not be signed as an empty object.
func TestRunCapabilitySignsTheArgumentsItSends(t *testing.T) {
	rig, err := NewBenchRig(nil, nil, "https://example.test", "alice", "crm")
	if err != nil {
		t.Fatal(err)
	}
	want := capabilityArgumentsDigest(map[string]string{"name": "x", "tab": "1"})
	cases := map[string]map[string]any{
		"map[string]any":    {"capability": "record.open", "arguments": map[string]any{"name": "x", "tab": "1"}},
		"map[string]string": {"capability": "record.open", "arguments": map[string]string{"name": "x", "tab": "1"}},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			p, err := verifyProfileContext(rig.contextKeysForTest(), rig.mustContext(t, args), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if p.ArgumentsDigest != want {
				t.Fatalf("signed digest %s, sent arguments digest %s", p.ArgumentsDigest, want)
			}
		})
	}
}

func TestRunCapabilitySignsTheDeadlineOfAnyNumericType(t *testing.T) {
	rig, err := NewBenchRig(nil, nil, "https://example.test", "alice", "crm")
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]any{"int": 5000, "int64": int64(5000), "float64": float64(5000)} {
		t.Run(name, func(t *testing.T) {
			args := map[string]any{"capability": "record.open", "deadline_ms": d}
			p, err := verifyProfileContext(rig.contextKeysForTest(), rig.mustContext(t, args), time.Now())
			if err != nil || p.DeadlineMS != 5000 {
				t.Fatalf("deadline %d, err %v", p.DeadlineMS, err)
			}
		})
	}
}

func TestRunCapabilitySignsALargeDeadlineExactly(t *testing.T) {
	rig, err := NewBenchRig(nil, nil, "https://example.test", "alice", "crm")
	if err != nil {
		t.Fatal(err)
	}
	const big = int64(9007199254740993) // 2^53 + 1: a float64 cannot hold it
	p, err := verifyProfileContext(rig.contextKeysForTest(), rig.mustContext(t, map[string]any{"capability": "record.open", "deadline_ms": big}), time.Now())
	if err != nil || p.DeadlineMS != big {
		t.Fatalf("deadline %d, want %d, err %v", p.DeadlineMS, big, err)
	}
}

func (r *BenchRig) mustContext(t *testing.T, args map[string]any) string {
	t.Helper()
	h, err := r.capabilityContext(args)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// A call the calling server cannot sign is refused by the rig, and RunCapability
// answers an error without sending it: no other call can share its signed
// context (a number is not the string that spells it, a fractional deadline is
// not another deadline).
func TestRunCapabilityRefusesWhatTheCallingServerCannotSign(t *testing.T) {
	rig, err := NewBenchRig(nil, nil, "https://example.test", "alice", "crm")
	if err != nil {
		t.Fatal(err)
	}
	refused := func(what string, args map[string]any) {
		t.Helper()
		if h, err := rig.capabilityContext(args); err == nil {
			t.Errorf("%s was signed: %s", what, h)
		}
		if res := rig.RunCapability(args); !res.IsError || !strings.Contains(res.Text, "calling server cannot sign") {
			t.Errorf("%s was sent: %+v", what, res)
		}
	}
	for name, v := range map[string]any{"number": 7, "false": false, "null": nil, "array": []any{1}, "object": map[string]any{"a": "b"}} {
		refused("a "+name+" argument", map[string]any{"capability": "record.open", "arguments": map[string]any{"name": v}})
	}
	for name, d := range map[string]any{"fractional": 5000.5, "string": "5000"} {
		refused("a "+name+" deadline", map[string]any{"capability": "record.open", "deadline_ms": d})
	}
}

func TestRunCapabilityMatchesFieldNamesExactly(t *testing.T) {
	rig, err := NewBenchRig(nil, nil, "https://example.test", "alice", "crm")
	if err != nil {
		t.Fatal(err)
	}
	digest := func(args map[string]any) string {
		p, err := verifyProfileContext(rig.contextKeysForTest(), rig.mustContext(t, args), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return p.ArgumentsDigest
	}
	got := digest(map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "official"}, "aRgUmEnTs": map[string]any{"name": "variant"}})
	if want := digest(map[string]any{"capability": "record.open", "arguments": map[string]any{"name": "official"}}); got != want {
		t.Error("a differently cased field changed the signed arguments")
	}
}
