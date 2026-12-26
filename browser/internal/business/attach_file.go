package business

import (
	"context"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// AttachFile resolves the snapshot ref of the current isolated session to a
// selector and attaches the described file to that input type=file.
func (m *BrowserManager) AttachFile(ctx context.Context, ref, selector string, req browser.AttachFileRequest) (*browser.AttachFileResult, error) {
	sessionKey := m.sessionKey(ctx)
	return executeWithRecoveryResult(ctx, m, "attach_file", func() (*browser.AttachFileResult, error) {
		if !m.isRunning() {
			return nil, shared.ErrServiceUnavailable("browser-manager")
		}
		resolved, err := m.resolveSelector(sessionKey, selector, ref)
		if err != nil {
			return nil, err
		}
		req.Selector = resolved
		return withClientResult(m.ensureSessionContext(ctx), m.client, func(c *browser.Client) (*browser.AttachFileResult, error) {
			return c.AttachFile(ctx, req)
		})
	})
}
