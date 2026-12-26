//go:build benchfaults

package faults

import "testing"

func TestArmedHookFiresOnce(t *testing.T) {
	Reset()
	if err := Arm(LostResponse); err != nil {
		t.Fatal(err)
	}
	if !Fire(LostResponse) || Fire(LostResponse) {
		t.Fatal("an armed hook must fire exactly once")
	}
	if Arm("nope") == nil {
		t.Fatal("an unknown fault must be refused")
	}
	if err := Arm(TamperToken); err != nil {
		t.Fatal(err)
	}
	if Mutate(TamperToken, "abc") == "abc" {
		t.Fatal("armed tamper must alter the token")
	}
}
