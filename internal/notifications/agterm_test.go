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

type fakeAgtermPaths struct {
	bin         string
	recordPath  string
	modePath    string
	stderrPath  string
	startedPath string
}

func writeFakeAgtermBinary(t *testing.T) fakeAgtermPaths {
	t.Helper()
	dir := t.TempDir()
	p := fakeAgtermPaths{
		bin:         filepath.Join(dir, "agtermctl"),
		recordPath:  filepath.Join(dir, "record.json"),
		modePath:    filepath.Join(dir, "mode.txt"),
		stderrPath:  filepath.Join(dir, "stderr.txt"),
		startedPath: filepath.Join(dir, "started.txt"),
	}
	script := `#!/usr/bin/env python3
import json, os, signal, sys, time
from pathlib import Path

record_path = Path(` + jsonQuote(p.recordPath) + `)
mode_path = Path(` + jsonQuote(p.modePath) + `)
stderr_path = Path(` + jsonQuote(p.stderrPath) + `)
started_path = Path(` + jsonQuote(p.startedPath) + `)

record_path.write_text(json.dumps({
    "argv": sys.argv[1:],
    "env_keys": sorted(os.environ.keys()),
}), encoding="utf-8")

mode = mode_path.read_text(encoding="utf-8").strip() if mode_path.exists() else "ok"
if mode == "ok":
    sys.stdout.write("ok\n")
    sys.exit(0)
if mode == "ok_advisory":
    sys.stdout.write("ok\nbadge updated, but \"Show notification banners\" is off, so no banner was posted\n")
    sys.exit(0)
if mode == "sleep":
    started_path.write_text("started\n", encoding="utf-8")
    time.sleep(5)
    sys.exit(0)
if mode == "signal":
    os.kill(os.getpid(), signal.SIGKILL)
if mode == "stdout_on_err":
    sys.stdout.write("partial output\n")
    sys.stderr.write("session busy\n")
    sys.exit(1)
if mode == "multiline":
    sys.stderr.write("session busy\nadditional details\n")
    sys.exit(1)
if mode == "custom_stderr":
    sys.stderr.write(stderr_path.read_text(encoding="utf-8") if stderr_path.exists() else "")
    sys.exit(1)
sys.exit(1)
`
	if err := os.WriteFile(p.bin, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Owner-only executable permission on test-owned substitute script in t.TempDir().
	if err := os.Chmod(p.bin, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func writeTestTextFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAgtermSenderPassiveNotifyAndStrictEnvAllowlist(t *testing.T) {
	p := writeFakeAgtermBinary(t)
	writeTestTextFile(t, p.modePath, "ok_advisory\n")

	t.Setenv("ARTEL_OWNER_TOKEN", "secret-owner-token")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "/tmp/secret.grant")
	t.Setenv("artel_lowercase_secret", "secret")
	t.Setenv("AGTERM_SESSION_ID", uuid.NewV4().String())
	t.Setenv("AGTERM_SOCKET", "/tmp/ambient-agterm.sock")
	t.Setenv("AGTERM_PANE_ID", "pane-ambient")
	t.Setenv("OPENAI_API_KEY", "sk-secret")
	t.Setenv("ARBITRARY_SECRET_CANARY", "do-not-inherit")

	sessID := uuid.NewV4().String()
	notifID := uuid.NewV4().String()
	signal := "artel:" + domain.NotificationKindDecisionRequested + ":" + notifID
	sockPath := filepath.Join(t.TempDir(), "agterm.sock")

	sender := AgtermSender{Binary: p.bin, Socket: sockPath, Timeout: 2 * time.Second}
	if sender.Client() != domain.NotificationClientAgterm {
		t.Fatalf("unexpected client: %q", sender.Client())
	}
	res := sender.Send(t.Context(), strings.ToUpper(sessID), signal)
	if res.Outcome != domain.NotificationAttemptQueued || res.FailureReason != "" || res.UnknownReason != "" {
		t.Fatalf("expected queued outcome, got %+v", res)
	}

	// #nosec G304 -- Test-owned record path inside t.TempDir().
	raw, err := os.ReadFile(p.recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Argv    []string `json:"argv"`
		EnvKeys []string `json:"env_keys"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	wantArgv := []string{"notify", signal, "--title", "Artel", "--target", sessID, "--socket", sockPath}
	if !slices.Equal(got.Argv, wantArgv) {
		t.Fatalf("argv=%v want=%v", got.Argv, wantArgv)
	}
	for _, k := range got.EnvKeys {
		if _, ok := allowedAgtermEnvKeys[k]; !ok {
			t.Fatalf("non-allowlisted env var %q inherited by agtermctl child: keys=%v", k, got.EnvKeys)
		}
	}

	// Without Socket, --socket must not be passed.
	writeTestTextFile(t, p.modePath, "ok\n")
	resNoSock := (AgtermSender{Binary: p.bin, Timeout: 2 * time.Second}).Send(t.Context(), sessID, signal)
	if resNoSock.Outcome != domain.NotificationAttemptQueued {
		t.Fatalf("expected queued without socket, got %+v", resNoSock)
	}
	// #nosec G304 -- Test-owned record path inside t.TempDir().
	rawNoSock, err := os.ReadFile(p.recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotNoSock struct {
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal(rawNoSock, &gotNoSock); err != nil {
		t.Fatal(err)
	}
	wantNoSockArgv := []string{"notify", signal, "--title", "Artel", "--target", sessID}
	if !slices.Equal(gotNoSock.Argv, wantNoSockArgv) {
		t.Fatalf("argv without socket=%v want=%v", gotNoSock.Argv, wantNoSockArgv)
	}
}

func TestAgtermSenderRejectsInvalidInputsWithoutSpawning(t *testing.T) {
	p := writeFakeAgtermBinary(t)
	validSess := uuid.NewV4().String()
	validSig := "artel:decision_requested:" + uuid.NewV4().String()

	for _, tc := range []struct {
		sess   string
		sig    string
		reason string
	}{
		{"active", validSig, domain.NotificationFailureSessionUnavailable},
		{validSess[:8], validSig, domain.NotificationFailureSessionUnavailable},
		{uuid.Nil().String(), validSig, domain.NotificationFailureSessionUnavailable},
		{validSess, "-evil-flag", domain.NotificationFailureSessionUnavailable},
		{validSess, "Choose output format?", domain.NotificationFailureSessionUnavailable},
		{validSess, "artel:bogus_kind:" + uuid.NewV4().String(), domain.NotificationFailureSessionUnavailable},
		{validSess, "artel:decision_requested:" + uuid.NewV4().String() + ":extra", domain.NotificationFailureSessionUnavailable},
	} {
		res := (AgtermSender{Binary: p.bin, Timeout: time.Second}).Send(t.Context(), tc.sess, tc.sig)
		if res.Outcome != domain.NotificationAttemptRetryableFailure || res.FailureReason != tc.reason {
			t.Fatalf("invalid input (%q, %q) -> %+v", tc.sess, tc.sig, res)
		}
	}
	if _, err := os.Stat(p.recordPath); !os.IsNotExist(err) {
		t.Fatalf("invalid input unexpectedly spawned agtermctl")
	}

	// Relative socket or symlink socket must be rejected without spawning.
	linkDir := t.TempDir()
	realSock := filepath.Join(linkDir, "real.sock")
	symSock := filepath.Join(linkDir, "sym.sock")
	writeTestTextFile(t, realSock, "")
	if err := os.Symlink(realSock, symSock); err != nil {
		t.Fatal(err)
	}
	for _, badSock := range []string{"relative.sock", "/tmp/bad\nsock", symSock} {
		res := (AgtermSender{Binary: p.bin, Socket: badSock, Timeout: time.Second}).Send(t.Context(), validSess, validSig)
		if res.Outcome != domain.NotificationAttemptRetryableFailure || res.FailureReason != domain.NotificationFailureClientUnavailable {
			t.Fatalf("bad socket %q -> %+v", badSock, res)
		}
	}
	if _, err := os.Stat(p.recordPath); !os.IsNotExist(err) {
		t.Fatalf("bad socket unexpectedly spawned agtermctl")
	}
}

func TestAgtermSenderClassificationBoundaries(t *testing.T) {
	p := writeFakeAgtermBinary(t)
	sessID := uuid.NewV4().String()
	signal := "artel:decision_requested:" + uuid.NewV4().String()

	// Missing binary -> client_unavailable.
	missing := (AgtermSender{Binary: filepath.Join(t.TempDir(), "does-not-exist"), Timeout: time.Second}).Send(t.Context(), sessID, signal)
	if missing.Outcome != domain.NotificationAttemptRetryableFailure || missing.FailureReason != domain.NotificationFailureClientUnavailable {
		t.Fatalf("missing binary outcome=%+v", missing)
	}

	// Deterministic pre-notify refusals -> retryable_failure.
	otherSessID := uuid.NewV4().String()
	writeTestTextFile(t, p.modePath, "custom_stderr\n")
	for _, tc := range []struct {
		stderr string
		reason string
	}{
		{"error: session is busy\n", domain.NotificationFailureSessionBusy},
		{"error: session " + sessID + " is busy\n", domain.NotificationFailureSessionBusy},
		{"error: session " + strings.ToUpper(sessID) + " is locked\n", domain.NotificationFailureSessionBusy},
		{"session closed\n", domain.NotificationFailureSessionClosed},
		{"session " + sessID + " gone\n", domain.NotificationFailureSessionClosed},
		{"notFound\n", domain.NotificationFailureSessionUnavailable},
		{"session not found\n", domain.NotificationFailureSessionUnavailable},
		{"Error: target " + sessID + " not found.\n", domain.NotificationFailureSessionUnavailable},
		{"Error: connect(/tmp/agterm.sock) failed: No such file or directory — agterm may be stopped or unable to accept connections\n", domain.NotificationFailureTemporaryError},
		{"connection refused to local agterm socket\n", domain.NotificationFailureTemporaryError},
		{"Error: failed to connect to local agterm: connection refused.\n", domain.NotificationFailureTemporaryError},
	} {
		writeTestTextFile(t, p.stderrPath, tc.stderr)
		res := (AgtermSender{Binary: p.bin, Timeout: 2 * time.Second}).Send(t.Context(), sessID, signal)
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
		{"custom_stderr", "session " + otherSessID + " closed\n"},
		{"custom_stderr", "Error: target " + otherSessID + " not found.\n"},
		{"custom_stderr", "partial banner: session busy after socket write\n"},
		{"custom_stderr", "warning: connection closed while waiting for response\n"},
		{"custom_stderr", ""},
		{"stdout_on_err", ""},
		{"multiline", ""},
		{"signal", ""},
	} {
		writeTestTextFile(t, p.modePath, tc.mode+"\n")
		writeTestTextFile(t, p.stderrPath, tc.stderr)
		res := (AgtermSender{Binary: p.bin, Timeout: 2 * time.Second}).Send(t.Context(), sessID, signal)
		if res.Outcome != domain.NotificationAttemptUnknown || res.UnknownReason != domain.NotificationUnknownAmbiguousExit {
			t.Fatalf("case (%s, %q) -> %+v, want unknown/ambiguous_exit", tc.mode, tc.stderr, res)
		}
	}

	// Timeout -> unknown/timeout.
	writeTestTextFile(t, p.modePath, "sleep\n")
	timedOut := (AgtermSender{Binary: p.bin, Timeout: 100 * time.Millisecond}).Send(t.Context(), sessID, signal)
	if timedOut.Outcome != domain.NotificationAttemptUnknown || timedOut.UnknownReason != domain.NotificationUnknownTimeout {
		t.Fatalf("timeout -> %+v, want unknown/timeout", timedOut)
	}

	// Parent cancel after start -> unknown/interrupted.
	_ = os.Remove(p.startedPath)
	ctx, cancel := context.WithCancel(t.Context())
	go cancelAfterStartedFile(cancel, p.startedPath)
	interrupted := (AgtermSender{Binary: p.bin, Timeout: 5 * time.Second}).Send(ctx, sessID, signal)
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
