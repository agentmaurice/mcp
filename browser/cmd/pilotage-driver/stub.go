//go:build !benchfaults

package main

import (
	"context"
	"errors"
)

// drive refuses in a build without the fault hooks: the bench needs them, and
// a driver that cannot arm a fault must say so (blocked), not judge.
func drive(context.Context, Input) (Outcome, error) {
	return Outcome{}, errors.New("prérequis absent : driver non construit avec -tags benchfaults")
}
