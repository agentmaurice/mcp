//go:build benchfaults

package faults

import (
	"fmt"
	"sync"
	"time"
)

// registryMarker is looked for by the absence test in the distributed binary.
const registryMarker = "AM_BENCH_FAULT_REGISTRY_ARMED"

// Compiled reports whether the hooks exist in this binary.
const Compiled = true

var (
	mu    sync.Mutex
	armed = map[string]int{}
	known = map[string]bool{
		LostResponse: true, CrashBeforeAck: true, TamperToken: true,
		ConsumedChallenge: true, Evict: true, Rollback: true, PauseBeforeInteract: true,
	}
)

// Arm makes the next Fire(name) return true once.
func Arm(name string) error {
	mu.Lock()
	defer mu.Unlock()
	if !known[name] {
		return fmt.Errorf("%s: unknown fault %q", registryMarker, name)
	}
	armed[name]++
	return nil
}

var pauses = map[string]time.Duration{}

// ArmFor arms a pause hook for d, until Reset.
func ArmFor(name string, d time.Duration) error {
	mu.Lock()
	defer mu.Unlock()
	if !known[name] {
		return fmt.Errorf("%s: unknown fault %q", registryMarker, name)
	}
	pauses[name] = d
	return nil
}

// Wait sleeps for the armed duration of name, if any.
func Wait(name string) {
	mu.Lock()
	d := pauses[name]
	mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
}

// Fire consumes one arming of name.
func Fire(name string) bool {
	mu.Lock()
	defer mu.Unlock()
	if armed[name] > 0 {
		armed[name]--
		return true
	}
	return false
}

// Reset disarms every hook.
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	armed = map[string]int{}
	pauses = map[string]time.Duration{}
}

// Mutate returns an altered copy of value when name is armed (one shot).
func Mutate(name string, value string) string {
	if !Fire(name) {
		return value
	}
	if value == "" {
		return "tampered"
	}
	b := []byte(value)
	b[len(b)-1] ^= 0x01
	return string(b)
}
