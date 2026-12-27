//go:build e2e

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// The CDP endpoint must be able to reach this test process on loopback.
func actionFixture(t *testing.T, html string) (*Server, string) {
	t.Helper()
	address := os.Getenv("BROWSER_E2E_LOCAL_CDP")
	if address == "" {
		t.Skip("set BROWSER_E2E_LOCAL_CDP for a browser sharing the test's network namespace")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, html)
	}))
	t.Cleanup(site.Close)
	l := zap.NewNop()
	manager := business.NewBrowserManager(&config.BrowserConfig{CDPEndpoint: address, DefaultTimeout: 5 * time.Second, NavigationTimeout: 10 * time.Second, PoolMode: "single", PoolSize: 1, WindowWidth: 1280, WindowHeight: 760}, l)
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Stop() })
	s := NewServer(manager, &config.ServerConfig{Address: ":0", HealthPath: "/health", SSEPath: "/sse", MessagePath: "/message"}, &config.BufferConfig{}, "none", l)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	callTool(t, s, "browser_navigate", map[string]any{"url": site.URL})
	return s, site.URL
}

func TestActionFeedbackLive(t *testing.T) {
	s, _ := actionFixture(t, `<!doctype html><title>demo</title><button onclick="this.outerHTML='&lt;button onclick=&quot;document.title=123&quot;&gt;Next&lt;/button&gt;'">Open</button>`)
	found := callTool(t, s, "browser_find", map[string]any{"by": "role", "value": "button", "name": "Openn", "format": "json"})
	var f shared.FindResult
	if json.Unmarshal([]byte(found), &f) != nil || f.Count != 0 || f.Diagnostic == nil || len(f.Diagnostic.Suggestions) != 1 {
		t.Fatal(found)
	}
	old := f.Diagnostic.Suggestions[0].Ref
	response := callTool(t, s, "browser_click", map[string]any{"ref": old, "feedback": true})
	var result shared.ClickResult
	if json.Unmarshal([]byte(response), &result) != nil || result.Feedback == nil || len(result.Feedback.Added) != 1 || result.Feedback.Added[0].Name != "Next" || result.Feedback.Added[0].Ref == old {
		t.Fatal(response)
	}
	rejected, err := s.CallToolForTest(context.Background(), "browser_click", map[string]any{"session_key": "e2e-test", "ref": old})
	if err != nil || !rejected.IsError {
		t.Fatal("old ref unexpectedly usable")
	}
	plain := callTool(t, s, "browser_click", map[string]any{"ref": result.Feedback.Added[0].Ref})
	if strings.Contains(plain, "feedback") || !strings.Contains(callTool(t, s, "browser_get_page_info", nil), "123") {
		t.Fatal("ref did not activate new control or response changed")
	}
}

func TestPanelReturnLive(t *testing.T) {
	s, _ := actionFixture(t, `<!doctype html><title>List</title><button onclick="history.replaceState(null,'','?panel=1');document.title='Panel'">Open</button>`)
	open := func() {
		t.Helper()
		raw := callTool(t, s, "browser_snapshot", map[string]any{"format": "json"})
		var snap shared.SnapshotResult
		if json.Unmarshal([]byte(raw), &snap) != nil || len(snap.Elements) != 1 {
			t.Fatal(raw)
		}
		response := callTool(t, s, "browser_click", map[string]any{"ref": snap.Elements[0].Ref, "feedback": true})
		var clicked shared.ClickResult
		if json.Unmarshal([]byte(response), &clicked) != nil || clicked.Feedback == nil || !clicked.Feedback.CanRestoreView || strings.Contains(response, "?panel=") {
			t.Fatal(response)
		}
	}
	reject := func(session string) {
		result, err := s.CallToolForTest(context.Background(), "browser_go_back", map[string]any{"session_key": session, "restore_view": true})
		if err != nil || result == nil || !result.IsError {
			t.Fatal("unexpected history fallback")
		}
	}
	open()
	reject("different")
	result := callTool(t, s, "browser_go_back", map[string]any{"restore_view": true})
	if !strings.Contains(result, "restored previous view") {
		t.Fatal(result)
	}
	reject("e2e-test")
	info := callTool(t, s, "browser_get_page_info", nil)
	if strings.Contains(info, "?panel=") || !strings.Contains(info, "List") {
		t.Fatal(info)
	}
	open()
	callTool(t, s, "browser_evaluate", map[string]any{"script": "history.replaceState(null,'','?different=1'); true"})
	reject("e2e-test")
	if !strings.Contains(callTool(t, s, "browser_get_page_info", nil), "?different=1") {
		t.Fatal("unrelated page changed")
	}
}
