//go:build !benchfaults

package main

import (
	"context"
	"testing"
)

func TestBuildWithoutHooksIsBlockedNotJudged(t *testing.T) {
	if _, err := drive(context.Background(), Input{Connector: connectorName, Surface: "fixture"}); err == nil {
		t.Fatal("a driver without hooks must be blocked, never judge")
	}
}
