//go:build !benchfaults

package faults

import "testing"

func TestDistributedBuildRefusesArming(t *testing.T) {
	if Compiled || Arm(LostResponse) != ErrNotCompiled || Fire(LostResponse) {
		t.Fatal("the distributed build must not arm or fire any hook")
	}
}
