//go:build !benchfaults

package faults

import "time"

// Compiled reports whether the hooks exist in this binary.
const Compiled = false

// Arm always fails in a distributed build.
func Arm(string) error { return ErrNotCompiled }

// Fire is a constant false: the compiler removes every hook branch.
func Fire(string) bool { return false }

// ArmFor always fails in a distributed build.
func ArmFor(string, time.Duration) error { return ErrNotCompiled }

// Wait returns at once: no hook can hold an operation back.
func Wait(string) {}

// Reset does nothing.
func Reset() {}

// Mutate returns its input unchanged.
func Mutate(_ string, value string) string { return value }
