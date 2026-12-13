package notifications

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func writeFakeCodexBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "codex")
	script := `#!/usr/bin/env python3
import json, os, signal, sys, time
from pathlib import Path

record_path = os.environ.get("FAKE_CODEX_RECORD")
if record_path:
    Path(record_path).write_text(json.dumps({
        "argv": sys.argv[1:],
        "artel_env": sorted(k for k in os.environ if k.upper().startswith("ARTEL_")),
    }))

mode = os.environ.get("FAKE_CODEX_MODE", "ok")
if mode == "ok":
    sys.exit(0)
if mode == "ok_warn":
    sys.stderr.write("warning: resume skipped\n")
    sys.exit(0)
if mode == "sleep":
    started_path = os.environ.get("FAKE_CODEX_STARTED_FILE")
    if started_path:
        Path(started_path).write_text("started\n")
    time.sleep(5)
    sys.exit(0)
if mode == "signal":
    os.kill(os.getpid(), signal.SIGKILL)
if mode == "stdout_on_err":
    sys.stdout.write("partial progress\n")
    sys.stderr.write("session busy\n")
    sys.exit(1)
if mode == "multiline":
    sys.stderr.write("session busy\nadditional details\n")
    sys.exit(1)
if mode == "custom_stderr":
    sys.stderr.write(os.environ.get("FAKE_CODEX_STDERR", ""))
    sys.exit(1)
sys.exit(1)
`
	if err := os.WriteFile(bin, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Owner-only executable permission on test-owned substitute script in t.TempDir().
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestCodexSenderQueuedNoResumeAndStripsArtelEnv(t *testing.T) {
	fakeBin := writeFakeCodexBinary(t)
	recordPath := filepath.Join(t.TempDir(), "record.json")
	t.Setenv("FAKE_CODEX_RECORD", recordPath)
	t.Setenv("FAKE_CODEX_MODE", "ok_warn")
	t.Setenv("ARTEL_OWNER_TOKEN", "secret-owner-token")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "/tmp/secret.grant")
	t.Setenv("artel_lowercase_secret", "secret")

	sessID := uuid.NewV4().String()
	sender := CodexSender{Binary: fakeBin, Timeout: 2 * time.Second}
	res := sender.Send(t.Context(), sessID, "hello notify-only")
	if res.Outcome != domain.NotificationAttemptQueued || res.FailureReason != "" || res.UnknownReason != "" {
		t.Fatalf("expected queued outcome, got %+v", res)
	}

	// #nosec G304 -- Test-owned record path inside t.TempDir().
	raw, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Argv     []string `json:"argv"`
		ArtelEnv []string `json:"artel_env"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	wantArgv := []string{"queue", "--thread", sessID, "--message", "hello notify-only"}
	if !slices.Equal(got.Argv, wantArgv) {
		t.Fatalf("argv=%v want=%v", got.Argv, wantArgv)
	}
	if len(got.ArtelEnv) != 0 {
		t.Fatalf("ARTEL_* env vars leaked to codex child: %v", got.ArtelEnv)
	}
}

func TestCodexSenderClassificationBoundaries(t *testing.T) {
	fakeBin := writeFakeCodexBinary(t)
	sessID := uuid.NewV4().String()

	// Missing binary -> client_unavailable.
	missing := (CodexSender{Binary: filepath.Join(t.TempDir(), "does-not-exist"), Timeout: time.Second}).Send(t.Context(), sessID, "msg")
	if missing.Outcome != domain.NotificationAttemptRetryableFailure || missing.FailureReason != domain.NotificationFailureClientUnavailable {
		t.Fatalf("missing binary outcome=%+v", missing)
	}

	// Deterministic pre-queue refusals (without UUID or matching target sessID) -> retryable_failure.
	otherSessID := uuid.NewV4().String()
	for _, tc := range []struct {
		stderr string
		reason string
	}{
		{"error: session is busy\n", domain.NotificationFailureSessionBusy},
		{"error: thread " + sessID + " is busy\n", domain.NotificationFailureSessionBusy},
		{"error: thread " + strings.ToUpper(sessID) + " is busy\n", domain.NotificationFailureSessionBusy},
		{"thread closed\n", domain.NotificationFailureSessionClosed},
		{"session " + sessID + " closed\n", domain.NotificationFailureSessionClosed},
		{"session not found\n", domain.NotificationFailureSessionUnavailable},
		{"Error: thread " + sessID + " not found.\n", domain.NotificationFailureSessionUnavailable},
		{"connection refused to local codex daemon\n", domain.NotificationFailureTemporaryError},
		{"Error: failed to connect to local app-server: connection refused.\n", domain.NotificationFailureTemporaryError},
	} {
		t.Setenv("FAKE_CODEX_MODE", "custom_stderr")
		t.Setenv("FAKE_CODEX_STDERR", tc.stderr)
		res := (CodexSender{Binary: fakeBin, Timeout: 2 * time.Second}).Send(t.Context(), sessID, "msg")
		if res.Outcome != domain.NotificationAttemptRetryableFailure || res.FailureReason != tc.reason {
			t.Fatalf("stderr %q -> %+v, want retryable_failure/%s", tc.stderr, res, tc.reason)
		}
	}

	// Refusals naming a DIFFERENT session UUID, arbitrary substrings, stdout, multiline, empty -> unknown/ambiguous_exit.
	for _, tc := range []struct {
		mode   string
		stderr string
	}{
		{"custom_stderr", "error: session " + otherSessID + " is busy\n"},
		{"custom_stderr", "thread " + otherSessID + " closed\n"},
		{"custom_stderr", "Error: thread " + otherSessID + " not found.\n"},
		{"custom_stderr", "queued item failed: session busy after partial write\n"},
		{"custom_stderr", "warning: connection closed while waiting for response\n"},
		{"custom_stderr", "unexpected failure: socket busy\n"},
		{"custom_stderr", ""},
		{"stdout_on_err", ""},
		{"multiline", ""},
		{"signal", ""},
	} {
		t.Setenv("FAKE_CODEX_MODE", tc.mode)
		t.Setenv("FAKE_CODEX_STDERR", tc.stderr)
		res := (CodexSender{Binary: fakeBin, Timeout: 2 * time.Second}).Send(t.Context(), sessID, "msg")
		if res.Outcome != domain.NotificationAttemptUnknown || res.UnknownReason != domain.NotificationUnknownAmbiguousExit {
			t.Fatalf("case (%s, %q) -> %+v, want unknown/ambiguous_exit", tc.mode, tc.stderr, res)
		}
	}

	// Timeout -> unknown/timeout.
	t.Setenv("FAKE_CODEX_MODE", "sleep")
	timedOut := (CodexSender{Binary: fakeBin, Timeout: 100 * time.Millisecond}).Send(t.Context(), sessID, "msg")
	if timedOut.Outcome != domain.NotificationAttemptUnknown || timedOut.UnknownReason != domain.NotificationUnknownTimeout {
		t.Fatalf("timeout -> %+v, want unknown/timeout", timedOut)
	}

	// Parent cancel after start -> unknown/interrupted.
	startedFile := filepath.Join(t.TempDir(), "sleep.started")
	t.Setenv("FAKE_CODEX_STARTED_FILE", startedFile)
	ctx, cancel := context.WithCancel(t.Context())
	go cancelAfterStartedFile(cancel, startedFile)
	interrupted := (CodexSender{Binary: fakeBin, Timeout: 5 * time.Second}).Send(ctx, sessID, "msg")
	if interrupted.Outcome != domain.NotificationAttemptUnknown || interrupted.UnknownReason != domain.NotificationUnknownInterrupted {
		t.Fatalf("cancelled -> %+v, want unknown/interrupted", interrupted)
	}
}

func cancelAfterStartedFile(cancel context.CancelFunc, path string) {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			cancel()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
}
