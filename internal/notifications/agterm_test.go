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
	"github.com/lllypuk/artel/internal/store"
)

type fakeAgtermPaths struct {
	bin         string
	recordPath  string
	modePath    string
	stderrPath  string
	startedPath string
	logPath     string
}

type fakeAgtermLogEntry struct {
	Argv     []string `json:"argv"`
	Mode     string   `json:"mode"`
	ExitCode int      `json:"exit_code"`
}

func (e fakeAgtermLogEntry) targetSession() string {
	for i := 0; i+1 < len(e.Argv); i++ {
		if e.Argv[i] == "--target" {
			return e.Argv[i+1]
		}
	}
	return ""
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
		logPath:     filepath.Join(dir, "log.jsonl"),
	}
	script := `#!/usr/bin/env python3
import fcntl, json, os, signal, sys, time
from pathlib import Path

record_path = Path(` + jsonQuote(p.recordPath) + `)
mode_path = Path(` + jsonQuote(p.modePath) + `)
stderr_path = Path(` + jsonQuote(p.stderrPath) + `)
started_path = Path(` + jsonQuote(p.startedPath) + `)
log_path = Path(` + jsonQuote(p.logPath) + `)

record_path.write_text(json.dumps({
    "argv": sys.argv[1:],
    "env_keys": sorted(os.environ.keys()),
}), encoding="utf-8")

mode = mode_path.read_text(encoding="utf-8").strip() if mode_path.exists() else "ok"

def append_log(exit_code):
    entry = {"argv": sys.argv[1:], "mode": mode, "exit_code": exit_code}
    with open(log_path, "a", encoding="utf-8") as logf:
        fcntl.flock(logf.fileno(), fcntl.LOCK_EX)
        logf.write(json.dumps(entry) + "\n")
        logf.flush()

if mode == "ok":
    sys.stdout.write("ok\n")
    append_log(0)
    sys.exit(0)
if mode == "ok_advisory":
    sys.stdout.write("ok\nbadge updated, but \"Show notification banners\" is off, so no banner was posted\n")
    append_log(0)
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
    append_log(1)
    sys.exit(1)
if mode == "stdout_and_custom_stderr":
    sys.stdout.write("partial output\n")
    sys.stderr.write(stderr_path.read_text(encoding="utf-8") if stderr_path.exists() else "")
    append_log(1)
    sys.exit(1)
if mode == "multiline":
    sys.stderr.write("session busy\nadditional details\n")
    append_log(1)
    sys.exit(1)
if mode == "custom_stderr":
    sys.stderr.write(stderr_path.read_text(encoding="utf-8") if stderr_path.exists() else "")
    append_log(1)
    sys.exit(1)
append_log(1)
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

func writeTestTextFileAtomic(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func readFakeAgtermLog(t *testing.T, path string) []fakeAgtermLogEntry {
	t.Helper()
	// #nosec G304 -- Test-owned JSONL log path inside t.TempDir().
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var entries []fakeAgtermLogEntry
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var entry fakeAgtermLogEntry
		if err := json.Unmarshal([]byte(trimmed), &entry); err != nil {
			t.Fatalf("parse log line %q: %v", trimmed, err)
		}
		entries = append(entries, entry)
	}
	return entries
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
		{"error: no such session: " + sessID + "\n", domain.NotificationFailureSessionUnavailable},
		{"Error: no such session: " + strings.ToUpper(sessID) + "\n", domain.NotificationFailureSessionUnavailable},
		{"no such session: " + sessID + "\n", domain.NotificationFailureSessionUnavailable},
		{"agtermctl notify: no such session: " + sessID + ".\n", domain.NotificationFailureSessionUnavailable},
		{"error: no such target: " + sessID + "\n", domain.NotificationFailureSessionUnavailable},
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
		{"custom_stderr", "error: no such session: " + otherSessID + "\n"},
		{"custom_stderr", "error: no such session: " + sessID[:8] + "\n"},
		{"custom_stderr", "error: no such session: \n"},
		{"custom_stderr", "error: no such session: " + sessID + " extra\n"},
		{"custom_stderr", "notice: error: no such session: " + sessID + "\n"},
		{"custom_stderr", "error: no such session: " + sessID + "\nadditional details\n"},
		{"stdout_and_custom_stderr", "error: no such session: " + sessID + "\n"},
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

func TestReceiverAgtermNoSuchSessionWaitAndSingleRecovery(t *testing.T) {
	p := writeFakeAgtermBinary(t)
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	client := h.client()

	sessBound := uuid.NewV4().String()
	writeTestTextFileAtomic(t, p.stderrPath, "error: no such session: "+sessBound+"\n")
	writeTestTextFileAtomic(t, p.modePath, "custom_stderr\n")

	reqWait := createStartedTestRequest(t, h.store, projID, "Wait for no such session recovery")
	if _, err := client.PutBinding(t.Context(), reqWait.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client:    domain.NotificationClientAgterm,
		SessionID: sessBound,
	}); err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, reqWait.ID, "Ready to deliver?")

	sender := AgtermSender{Binary: p.bin, Timeout: 2 * time.Second}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 30 * time.Millisecond,
		BackoffMin:    200 * time.Millisecond,
		BackoffMax:    300 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	assertAgtermSessionUnavailableRecovery(t, client, p, reqWait.ID, sessBound)
	assertAgtermForeignNoSuchSessionStaysUnknown(t, h, client, p, projID)

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func assertAgtermSessionUnavailableRecovery(t *testing.T, client *Client, p fakeAgtermPaths, reqID, sessBound string) {
	t.Helper()
	var notifWaitID string
	waitUntil(t, 5*time.Second, func() bool {
		page, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqID})
		if err != nil || len(page.Notifications) != 1 {
			return false
		}
		n := page.Notifications[0]
		if n.State == domain.NotificationStatePending &&
			n.AttemptCount >= 1 &&
			n.LastFailureReason == domain.NotificationFailureSessionUnavailable &&
			n.UnknownReason == "" {
			notifWaitID = n.ID
			return true
		}
		return false
	}, "pending session_unavailable wait state")

	beforeDetail, err := client.GetNotification(t.Context(), notifWaitID)
	if err != nil || len(beforeDetail.Attempts) < 1 {
		t.Fatalf("GetNotification before recovery: detail=%+v err=%v", beforeDetail, err)
	}
	first := beforeDetail.Attempts[0]
	if first.State != domain.NotificationAttemptRetryableFailure || first.FailureReason != domain.NotificationFailureSessionUnavailable {
		t.Fatalf("unexpected first attempt: %+v", first)
	}

	writeTestTextFileAtomic(t, p.modePath, "ok\n")
	waitUntil(t, 5*time.Second, func() bool {
		n, e := client.GetNotificationState(t.Context(), notifWaitID)
		return e == nil && n.State == domain.NotificationStateQueued
	}, "single-shot recovery to queued")

	time.Sleep(150 * time.Millisecond)
	afterDetail, err := client.GetNotification(t.Context(), notifWaitID)
	if err != nil {
		t.Fatalf("GetNotification after recovery: %v", err)
	}
	assertRecoveredAttemptHistory(t, afterDetail)
	assertAgtermRecoveryLog(t, p.logPath, sessBound, notifWaitID, afterDetail.Notification.AttemptCount-1)
}

func assertRecoveredAttemptHistory(t *testing.T, detail domain.RequestNotificationDetail) {
	t.Helper()
	n := detail.Notification
	if n.State != domain.NotificationStateQueued || n.AttemptCount < 2 {
		t.Fatalf("unexpected recovered notification state=%q attempt_count=%d", n.State, n.AttemptCount)
	}
	if len(detail.Attempts) != n.AttemptCount {
		t.Fatalf("expected %d recorded attempts, got %d", n.AttemptCount, len(detail.Attempts))
	}
	for i, att := range detail.Attempts {
		if i < len(detail.Attempts)-1 {
			if att.State != domain.NotificationAttemptRetryableFailure || att.FailureReason != domain.NotificationFailureSessionUnavailable {
				t.Fatalf("attempt[%d] unexpected pre-recovery state: %+v", i, att)
			}
			continue
		}
		if att.State != domain.NotificationAttemptQueued {
			t.Fatalf("final attempt[%d] unexpected state: %+v", i, att)
		}
	}
}

func assertAgtermRecoveryLog(t *testing.T, logPath, sessBound, notifWaitID string, wantFailures int) {
	t.Helper()
	wantArgv := []string{"notify", "artel:decision_requested:" + notifWaitID, "--title", "Artel", "--target", sessBound}
	var okCount, failCount int
	for _, entry := range readFakeAgtermLog(t, logPath) {
		if entry.targetSession() != sessBound {
			continue
		}
		switch entry.ExitCode {
		case 0:
			okCount++
			if !slices.Equal(entry.Argv, wantArgv) {
				t.Fatalf("ok argv=%v want=%v", entry.Argv, wantArgv)
			}
		case 1:
			failCount++
		default:
			t.Fatalf("unexpected exit code in fake log: %+v", entry)
		}
	}
	if okCount != 1 || failCount != wantFailures {
		t.Fatalf("log counts for %s: ok=%d (want 1) fail=%d (want %d)", sessBound, okCount, failCount, wantFailures)
	}
}

func assertAgtermForeignNoSuchSessionStaysUnknown(t *testing.T, h *testNotifHarness, client *Client, p fakeAgtermPaths, projID string) {
	t.Helper()
	sessForeign := uuid.NewV4().String()
	otherUUID := uuid.NewV4().String()
	writeTestTextFileAtomic(t, p.stderrPath, "error: no such session: "+otherUUID+"\n")
	writeTestTextFileAtomic(t, p.modePath, "custom_stderr\n")

	reqForeign := createStartedTestRequest(t, h.store, projID, "Foreign UUID no retry")
	if _, err := client.PutBinding(t.Context(), reqForeign.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client:    domain.NotificationClientAgterm,
		SessionID: sessForeign,
	}); err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, reqForeign.ID, "Foreign session check?")

	var notifForeignID string
	waitUntil(t, 5*time.Second, func() bool {
		page, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqForeign.ID})
		if err != nil || len(page.Notifications) != 1 {
			return false
		}
		if page.Notifications[0].State == domain.NotificationStateUnknown {
			notifForeignID = page.Notifications[0].ID
			return true
		}
		return false
	}, "foreign UUID no such session enters unknown")

	time.Sleep(250 * time.Millisecond)
	detail, err := client.GetNotification(t.Context(), notifForeignID)
	if err != nil {
		t.Fatalf("GetNotification foreign unknown: %v", err)
	}
	n := detail.Notification
	if n.State != domain.NotificationStateUnknown || n.UnknownReason != domain.NotificationUnknownAmbiguousExit || n.AttemptCount != 1 {
		t.Fatalf("expected single-attempt unknown/ambiguous_exit, got state=%q reason=%q attempts=%d", n.State, n.UnknownReason, n.AttemptCount)
	}
	var calls int
	for _, entry := range readFakeAgtermLog(t, p.logPath) {
		if entry.targetSession() == sessForeign {
			calls++
		}
	}
	if calls != 1 {
		t.Fatalf("expected strictly 1 substitute call for foreign UUID unknown, got %d", calls)
	}
}
