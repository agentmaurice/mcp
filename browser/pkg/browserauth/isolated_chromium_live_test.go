package browserauth

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

func TestLiveIsolatedChromiumSeparateProcesses(t *testing.T) {
	executable := os.Getenv("RELAY_TEST_CHROMIUM")
	if executable == "" {
		t.Skip("set RELAY_TEST_CHROMIUM to the isolated Chrome executable")
	}
	cfg := IsolatedChromiumConfig{Executable: executable}
	a, err := StartIsolatedChromium(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := StartIsolatedChromium(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if a.Endpoint() == b.Endpoint() || a.ProfileDir() == b.ProfileDir() {
		t.Fatal("profiles or CDP endpoints shared")
	}
	for _, lease := range []*IsolatedChromium{a, b} {
		ep, err := url.Parse(lease.Endpoint())
		if err != nil || ep.Hostname() != "127.0.0.1" {
			t.Fatal("unexpected CDP binding")
		}
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://" + ep.Host + "/json/version")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatal("CDP status is not ready")
		}
	}
	aDir, bDir := a.ProfileDir(), b.ProfileDir()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(aDir); !os.IsNotExist(err) {
		t.Fatal("closed profile survived")
	}
	if _, err := os.Stat(bDir); err != nil {
		t.Fatal("closing one lease affected the other")
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bDir); !os.IsNotExist(err) {
		t.Fatal("second profile survived")
	}
}
