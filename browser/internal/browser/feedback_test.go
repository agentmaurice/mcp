package browser

import (
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"testing"
)

func TestActionEventsReportCounts(t *testing.T) {
	a := &ActionEvents{}
	a.observe(&network.EventLoadingFailed{Canceled: true})
	a.observe(&network.EventLoadingFailed{})
	a.observe(&network.EventResponseReceived{Response: &network.Response{Status: 204}})
	a.observe(&network.EventResponseReceived{Response: &network.Response{Status: 503}})
	a.observe(&runtime.EventConsoleAPICalled{Type: runtime.APITypeError})
	a.observe(&runtime.EventExceptionThrown{})
	var result shared.ActionFeedback
	a.Report(&result)
	if result.ConsoleErrors != 2 || result.NetworkErrors != 2 {
		t.Fatal(result)
	}
}
