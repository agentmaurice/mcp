package faults

import "testing"

func TestHooksAreInertUntilArmed(t *testing.T) {
	Reset()
	if Fire(LostResponse) {
		t.Fatal("an unarmed hook fired")
	}
	if got := Mutate(TamperToken, "abc"); got != "abc" {
		t.Fatalf("unarmed mutate changed the value: %q", got)
	}
}
