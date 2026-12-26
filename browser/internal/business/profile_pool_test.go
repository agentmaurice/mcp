package business

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

func testPoolConfig() *config.BrowserConfig {
	return &config.BrowserConfig{
		CDPEndpoint: "ws://127.0.0.1:1", PoolMode: "single", PoolSize: 1,
		SessionIdleTTL: time.Hour, AcquireTimeout: time.Second, MaxQueueDepth: 1, SelectionPolicy: "least_loaded",
	}
}

// A profile key never falls back to the shared browser context: an unknown or
// unconfigured profile is refused.
func TestProfileKeyIsNeverServedBySharedClient(t *testing.T) {
	m := NewBrowserManager(testPoolConfig(), zap.NewNop())
	defer m.client.Disconnect()
	ctx := shared.WithSessionKey(context.Background(), shared.ProfileKeyPrefix+"deadbeef")
	if _, _, err := m.client.clientForContext(ctx); err == nil {
		t.Fatal("profile key served without an open profile")
	}
	if m.Profiles() != nil {
		t.Fatal("profiles must be off without a sealed store")
	}
}
