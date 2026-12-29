package main

import (
	"context"
	"io"
	"os/exec"
	"testing"
)

func newTestScope(t *testing.T) daemonScope {
	t.Helper()
	return daemonScope{lockBase: t.TempDir(), legacyDirs: []string{}}
}

func serveTest(t *testing.T, ctx context.Context, args []string, out, errOut io.Writer) int {
	t.Helper()
	return serveInScope(ctx, args, out, errOut, newTestScope(t), nil)
}

func buildTestDaemon(t *testing.T, binary, scope string) {
	t.Helper()
	if reuseCachedTestBinary("arteld", binary, scope) {
		return
	}
	flags := "-X github.com/lllypuk/artel/internal/local.ownerLockBase=" + scope + " -X main.legacyAddress=127.0.0.1:0"
	// #nosec G204 -- Builds only the daemon with a test-owned path.
	if output, err := exec.CommandContext(t.Context(), "go", "build", "-ldflags", flags, "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v: %s", err, output)
	}
}
