package browserauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeChromium(t *testing.T, portFile string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "chromium-fake")
	script := "#!/bin/sh\n" +
		"profile=\n" +
		"for arg in \"$@\"; do case \"$arg\" in --user-data-dir=*) profile=${arg#*=};; esac; done\n" +
		"test -z \"$AGENTMAURICE_ISOLATION_TEST_CANARY\" || exit 1\n" +
		"printf '%s' \"$AGENTMAURICE_ISOLATION_TEST_CANARY\" > \"$profile/environment-canary.txt\"\n" +
		"printf '9222\\n/devtools/browser/fake\\n' > \"$profile/" + portFile + "\"\n" +
		"trap 'exit 0' TERM INT\n" +
		"while :; do sleep 1; done\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStartIsolatedChromiumLifecycle(t *testing.T) {
	t.Setenv("AGENTMAURICE_ISOLATION_TEST_CANARY", "must-not-reach-chromium")
	executable := fakeChromium(t, devToolsActivePort)
	b, err := StartIsolatedChromium(context.Background(), IsolatedChromiumConfig{Executable: executable})
	if err != nil {
		t.Fatal(err)
	}
	profile := b.ProfileDir()
	if profile == "" || b.Endpoint() != "ws://127.0.0.1:9222/devtools/browser/fake" {
		t.Fatalf("profile=%q endpoint=%q", profile, b.Endpoint())
	}
	filepath.WalkDir(profile, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if d.IsDir() {
			return nil
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(contents), "must-not-reach-chromium") {
			t.Fatalf("isolation canary leaked into profile file %s", path)
		}
		return nil
	})
	info, err := os.Stat(profile)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatalf("profile permissions: %v, mode=%v", err, info.Mode().Perm())
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profile still exists: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStartIsolatedChromiumHonorsDeadlineAndCleansUp(t *testing.T) {
	const canary = "deadline-canary-must-not-escape"
	t.Setenv("AGENTMAURICE_ISOLATION_TEST_CANARY", canary)
	executable := fakeChromium(t, "never-written")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	b, err := StartIsolatedChromium(ctx, IsolatedChromiumConfig{Executable: executable})
	if b != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("start = %v, %v; want deadline failure", b, err)
	}
	if strings.Contains(err.Error(), canary) {
		t.Fatal("deadline error exposed the isolation canary")
	}
}

func TestStartIsolatedChromiumRejectsUntrustedConfig(t *testing.T) {
	for _, executable := range []string{"", "chromium", "/does/not/exist"} {
		if _, err := StartIsolatedChromium(context.Background(), IsolatedChromiumConfig{Executable: executable}); !errors.Is(err, ErrInvalidRequest) && !errors.Is(err, ErrBrowserUnavailable) {
			t.Fatalf("executable %q: %v", executable, err)
		}
	}
	if _, err := StartIsolatedChromium(nil, IsolatedChromiumConfig{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil context: %v", err)
	}
}
