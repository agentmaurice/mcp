package faults

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// hookNames are strings that exist in a binary only if a hook is compiled in.
var hookNames = []string{"crash-before-ack", "tamper-token", "reuse-challenge", "rollback-with-effect-in-flight", "evict-or-restart", "drop-ack", "pause-before-interact"}

func buildBinary(t *testing.T, tags string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "browser")
	args := []string{"build", "-trimpath", "-o", out}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	cmd := exec.Command("go", append(args, "../../cmd/browser")...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", tags, err, b)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestDistributedBuildHasNoFaultHooks proves the hooks are absent from the
// binary that ships (cmd/browser without the benchfaults tag) and present in
// the test build, so the absence check cannot pass vacuously.
func TestDistributedBuildHasNoFaultHooks(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two binaries")
	}
	dist := buildBinary(t, "")
	for _, name := range hookNames {
		if bytes.Contains(dist, []byte(name)) {
			t.Errorf("distributed binary contains fault hook marker %q", name)
		}
	}
	bench := buildBinary(t, "benchfaults")
	for _, name := range hookNames {
		if !bytes.Contains(bench, []byte(name)) {
			t.Errorf("benchfaults binary lacks marker %q: the absence check is vacuous", name)
		}
	}
}
