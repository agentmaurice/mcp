package browserauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const devToolsActivePort = "DevToolsActivePort"
const maxChromiumStartup = 10 * time.Second

var chromiumDevToolsPath = regexp.MustCompile(`^/devtools/browser/[a-zA-Z0-9_-]{1,128}$`)

// IsolatedChromiumConfig is trusted native configuration. It deliberately has
// no caller-supplied browser arguments: the login controller, not the model,
// chooses the executable and the fixed hardening flags below.
type IsolatedChromiumConfig struct {
	Executable string
}

// IsolatedChromium owns one Chromium process and one disposable profile.
// Endpoint and ProfileDir are for the native caller only; neither is an MCP
// result or a credential-bearing value.
type IsolatedChromium struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	profile  string
	endpoint string
	closed   bool
	done     chan struct{}
}

// StartIsolatedChromium starts a fresh headless Chromium with a loopback CDP
// listener on an OS-assigned port. The profile is removed on every exit path.
func StartIsolatedChromium(ctx context.Context, cfg IsolatedChromiumConfig) (*IsolatedChromium, error) {
	if ctx == nil {
		return nil, ErrInvalidRequest
	}
	executable := strings.TrimSpace(cfg.Executable)
	if !filepath.IsAbs(executable) || strings.ContainsAny(executable, "\x00\r\n") {
		return nil, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, maxChromiumStartup)
	defer cancel()
	info, err := os.Lstat(executable)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return nil, ErrBrowserUnavailable
	}
	profile, err := os.MkdirTemp("", "agentmaurice-browser-")
	if err != nil {
		return nil, ErrBrowserUnavailable
	}
	cleanup := func() { _ = os.RemoveAll(profile) }
	if err := os.Chmod(profile, 0700); err != nil {
		cleanup()
		return nil, ErrBrowserUnavailable
	}
	cmd := exec.Command(executable,
		"--headless=new",
		"--no-first-run",
		"--no-default-browser-check",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=0",
		"--user-data-dir="+profile,
		"about:blank",
	)
	// Do not inherit credentials carried in the native worker environment.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8", "HOME=" + profile, "TMPDIR=" + profile}
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, ErrBrowserUnavailable
	}
	b := &IsolatedChromium{cmd: cmd, profile: profile, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		cleanup()
		close(b.done)
	}()
	if err := b.waitReady(ctx); err != nil {
		_ = b.Close()
		return nil, err
	}
	return b, nil
}

func (b *IsolatedChromium) waitReady(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	path := filepath.Join(b.profile, devToolsActivePort)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if endpoint, ok := readDevToolsEndpoint(path); ok {
			b.endpoint = endpoint
			return nil
		}
		select {
		case <-b.done:
			return ErrBrowserUnavailable
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func readDevToolsEndpoint(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(raw) > 4096 {
		return "", false
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		return "", false
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	pathPart := strings.TrimSpace(lines[1])
	if !chromiumDevToolsPath.MatchString(pathPart) {
		return "", false
	}
	endpoint := fmt.Sprintf("ws://127.0.0.1:%d%s", port, pathPart)
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "ws" || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		return "", false
	}
	if err := ValidateLoopbackCDPEndpoint(endpoint); err != nil {
		return "", false
	}
	return endpoint, true
}

// Endpoint returns the validated loopback CDP endpoint.
func (b *IsolatedChromium) Endpoint() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.endpoint
}

// ProfileDir returns the private disposable profile directory for diagnostics.
func (b *IsolatedChromium) ProfileDir() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.profile
}

// Close terminates Chromium and removes its profile. It is idempotent.
func (b *IsolatedChromium) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	cmd, profile, done := b.cmd, b.profile, b.done
	b.endpoint = ""
	b.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		<-done
	}
	if profile == "" {
		return nil
	}
	if err := os.RemoveAll(profile); err != nil {
		return errors.New("browserauth: profile cleanup failed")
	}
	return nil
}
