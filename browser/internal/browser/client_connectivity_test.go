package browser

import (
	"context"
	"testing"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func TestIsConnectedFalseWhenSessionContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := &Client{
		connected: true,
		ctx:       ctx,
	}

	if client.IsConnected() {
		t.Fatalf("expected IsConnected to be false when session context is cancelled")
	}
}

func TestIsConnectedTrueWhenSessionContextAlive(t *testing.T) {
	client := &Client{
		connected: true,
		ctx:       context.Background(),
	}

	if !client.IsConnected() {
		t.Fatalf("expected IsConnected to be true when session context is alive")
	}
}

func TestRequireSessionLockedRejectsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := &Client{
		connected: true,
		ctx:       ctx,
	}

	err := client.requireSessionLocked()
	if err == nil {
		t.Fatal("expected unavailable error for cancelled session")
	}
	if !shared.IsTransientBrowserError(err) {
		t.Fatalf("expected transient unavailable error, got %v", err)
	}
}

func TestScreenshotBudget(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		normal, nav, caller, want time.Duration
	}{
		{"render", 5, 15, 18, 15}, {"caller", 5, 15, 3, 3}, {"configured", 20, 15, 30, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{ctx: context.Background(), config: &config.BrowserConfig{DefaultTimeout: tc.normal * time.Second, NavigationTimeout: tc.nav * time.Second}}
			start := time.Now()
			ctx, cancel := context.WithDeadline(context.Background(), start.Add(tc.caller*time.Second))
			defer cancel()
			op, stop := c.screenshotContext(ctx)
			defer stop()
			end, ok := op.Deadline()
			if !ok || end.Before(start.Add(tc.want*time.Second)) || end.After(time.Now().Add(tc.want*time.Second)) {
				t.Fatalf("capture deadline %v", end)
			}
			if caller, _ := ctx.Deadline(); end.After(caller) {
				t.Fatal("capture exceeds caller deadline")
			}
		})
	}
}
