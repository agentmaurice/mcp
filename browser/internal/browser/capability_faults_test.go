//go:build benchfaults

package browser

import (
	"context"
	"errors"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
)

func TestHooksBreakTheAckOfTheEffectStepOnly(t *testing.T) {
	cases := []struct {
		hook   string
		want   error
		forget int
	}{
		{faults.LostResponse, ErrResponseLost, 0},
		{faults.CrashBeforeAck, ErrCrashed, 1},
		{faults.Rollback, ErrRolledBack, 0},
	}
	for _, c := range cases {
		faults.Reset()
		f := &fakeExec{}
		s, p := session(t, f)
		cp, _ := p.Capability("item.save", "")
		if err := faults.Arm(c.hook); err != nil {
			t.Fatal(err)
		}
		res, err := s.Run(context.Background(), cp, nil)
		if !errors.Is(err, c.want) || !res.EffectDispatched || f.forget() != c.forget {
			t.Fatalf("%s: err=%v res=%+v forgot=%d", c.hook, err, res, f.forgot)
		}
		// the effect step is the click; the wait after it never ran
		for _, r := range f.reqs {
			if r.Op == "wait" {
				t.Fatalf("%s: the walk-through continued after the broken ack", c.hook)
			}
		}
	}
	faults.Reset()
}

func (f *fakeExec) forget() int { return f.forgot }

func TestReadCapabilityIsNeverBrokenByHooks(t *testing.T) {
	faults.Reset()
	f := &fakeExec{}
	s, p := session(t, f)
	cp, _ := p.Capability("item.read", "")
	_ = faults.Arm(faults.LostResponse)
	res, err := s.Run(context.Background(), cp, map[string]string{"name": "x"})
	if err != nil || !res.OK {
		t.Fatalf("a read has no effect to lose: err=%v res=%+v", err, res)
	}
	faults.Reset()
}

func TestHookDoesNotFireWhenTheEffectClickWasRefused(t *testing.T) {
	faults.Reset()
	f := &fakeExec{}
	s, p := session(t, f)
	cp, _ := p.Capability("item.save", "")
	// the only interact of item.save is refused before sending
	f.results = map[string]InteractionOpResponse{"interact": {Status: "failed", ActionDispatch: "not_sent", Error: &InteractionError{Code: "element_stale"}}}
	_ = faults.Arm(faults.LostResponse)
	res, err := s.Run(context.Background(), cp, nil)
	if err != nil || res.EffectDispatched || res.Code != "element_stale" {
		t.Fatalf("a refused click is not an effect: err=%v res=%+v", err, res)
	}
	if !faults.Fire(faults.LostResponse) {
		t.Fatal("the armed hook must stay armed when there was no effect to lose")
	}
	faults.Reset()
}
