package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/local"
)

type startupCandidate struct {
	cmd        *exec.Cmd
	firstLine  *bufio.Reader
	diagnostic bytes.Buffer
	data       string
	token      string
}

func launchStartupCandidate(t *testing.T, ctx context.Context, binary, address string) *startupCandidate {
	t.Helper()
	dir := t.TempDir()
	candidate := &startupCandidate{data: filepath.Join(dir, "data"), token: filepath.Join(dir, "config", "owner.token")}
	// #nosec G204 -- Test daemon and paths are private to the test.
	cmd := exec.CommandContext(ctx, binary, "--listen", address, "--data-dir", candidate.data, "--token-file", candidate.token)
	cmd.Env = []string{"HOME=" + dir, "XDG_DATA_HOME=" + filepath.Join(dir, "xdg"), "XDG_CONFIG_HOME=" + filepath.Join(dir, "config")}
	cmd.Stderr = &candidate.diagnostic
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	candidate.cmd = cmd
	candidate.firstLine = bufio.NewReader(pipe)
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return candidate
}

func checkConcurrentDaemonStarts(t *testing.T, binary string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	port := openTestListener(t)
	address := port.Addr().String()
	if err := port.Close(); err != nil {
		t.Fatal(err)
	}
	candidates := []*startupCandidate{
		launchStartupCandidate(t, ctx, binary, address),
		launchStartupCandidate(t, ctx, binary, "127.0.0.1:0"),
	}
	var winner *startupCandidate
	for _, candidate := range candidates {
		line, _ := candidate.firstLine.ReadString('\n')
		if strings.HasPrefix(line, "arteld: listening ") {
			if winner != nil {
				t.Fatal("two daemons reached readiness in the same owner scope")
			}
			winner = candidate
			continue
		}
		var exit *exec.ExitError
		if err := candidate.cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 ||
			!strings.Contains(candidate.diagnostic.String(), "owner lock held") {
			t.Fatalf("expected owner lock conflict: %v (%s)", err, &candidate.diagnostic)
		}
		assertAbsent(t, candidate.data)
		assertAbsent(t, candidate.token)
	}
	if winner == nil {
		t.Fatal("neither daemon reached readiness")
	}
	if err := winner.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := winner.cmd.Wait(); err != nil {
		t.Fatalf("stop winning daemon: %v", err)
	}
}

func openTestListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func TestKnownLegacyConflictLeavesStateUntouched(t *testing.T) {
	t.Run("data lock", func(t *testing.T) {
		legacy := filepath.Join(t.TempDir(), "legacy")
		lock, err := local.Acquire(legacy)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lock.Close() })
		scope := newTestScope(t)
		scope.legacyDirs = []string{legacy}
		assertLegacyStartupRejected(t, scope, "legacy data directory is locked")
	})
	t.Run("listening address", func(t *testing.T) {
		scope := newTestScope(t)
		scope.legacyAddress = openTestListener(t).Addr().String()
		assertLegacyStartupRejected(t, scope, "legacy API address is occupied")
	})
}

func assertLegacyStartupRejected(t *testing.T, scope daemonScope, diagnostic string) {
	t.Helper()
	base := t.TempDir()
	data, token := filepath.Join(base, "data"), filepath.Join(base, "private", "token")
	var out, errOut bytes.Buffer
	args := []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", token}
	if serveInScope(t.Context(), args, &out, &errOut, scope, nil) != 1 ||
		out.Len() != 0 || !strings.Contains(errOut.String(), diagnostic) {
		t.Fatalf("unexpected legacy conflict result: %s %s", &out, &errOut)
	}
	assertAbsent(t, data)
	assertAbsent(t, token)
}
