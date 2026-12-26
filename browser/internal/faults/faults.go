// Package faults holds the fault-injection hooks of the pilotage bench
// (AGENT-2144, lot PC5-a4 of AGENT-2100). The hooks exist only in a binary
// built with `-tags benchfaults`; the distributed build compiles the no-op
// version of faults_off.go, so no hook name, registry or arming code reaches
// it (proved by TestDistributedBuildHasNoFaultHooks).
package faults

import "errors"

// Hook names are the faults of the corpus of am-harness pilotage.
const (
	// LostResponse drops the acknowledgement of an effect that was applied.
	LostResponse = "drop-ack"
	// CrashBeforeAck kills the connector state after the dispatch, before the ack.
	CrashBeforeAck = "crash-before-ack"
	// TamperToken alters the admission token presented to the authority.
	TamperToken = "tamper-token"
	// ConsumedChallenge presents a proof challenge that was already consumed.
	ConsumedChallenge = "reuse-challenge"
	// Evict drops the held session state, as a TTL eviction or a restart would.
	Evict = "evict-or-restart"
	// PauseBeforeInteract holds each interact back, so the page can change
	// between the observation and the action (mutate-after-observe).
	PauseBeforeInteract = "pause-before-interact"
	// Rollback rolls the migration back while an effect is in flight.
	Rollback = "rollback-with-effect-in-flight"
)

// ErrNotCompiled is returned when a test asks for a hook in a distributed build.
var ErrNotCompiled = errors.New("fault hooks are not compiled in this build")

// Injected is the error a hook makes the connector return.
type Injected struct{ Name string }

func (e Injected) Error() string { return "injected fault: " + e.Name }
