package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/notifications"
	"github.com/lllypuk/artel/internal/store"
)

func callNotificationsCLI(t *testing.T, want int, args ...string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(append([]string{"notifications"}, args...), &out, &errOut); code != want {
		t.Fatalf("notifications %v exit=%d want=%d stdout=%s stderr=%s", args, code, want, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func writeFakeCLIAgterm(t *testing.T, logPath, modeFile string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-agtermctl")
	logLit, _ := json.Marshal(logPath)
	modeLit, _ := json.Marshal(modeFile)
	script := `#!/usr/bin/env python3
import json, os, sys
from pathlib import Path

entry = {
    "argv": sys.argv[1:],
    "env_keys": sorted(os.environ.keys()),
}
with open(` + string(logLit) + `, "a", encoding="utf-8") as fh:
    fh.write(json.dumps(entry) + "\n")

mode = Path(` + string(modeLit) + `).read_text(encoding="utf-8").strip()
if mode == "ok":
    sys.stdout.write("ok\n")
    sys.stderr.write("AGTERM_SECRET_STDERR\n")
    sys.exit(0)
if mode == "ambiguous":
    sys.stdout.write("AGTERM_SECRET_STDOUT\n")
    sys.stderr.write("AGTERM_SECRET_STDERR: connection closed after unknown step\n")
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
	if err := os.WriteFile(modeFile, []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestNotificationsCLIFlagsAndBoundaries(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "/tmp/ignored.grant")
	t.Setenv("AGTERM_SESSION_ID", uuid.NewV4().String())
	t.Setenv("AGTERM_SOCKET", "/tmp/ignored-ambient.sock")

	var helpOut, helpErr bytes.Buffer
	if code := run([]string{"--help"}, &helpOut, &helpErr); code != 0 || !strings.Contains(helpOut.String(), "notifications --help") {
		t.Fatalf("top-level --help code=%d out=%q err=%q", code, helpOut.String(), helpErr.String())
	}

	callNotificationsCLI(t, 0, "--help")
	callNotificationsCLI(t, 2)
	callNotificationsCLI(t, 2, "unknown-subcommand")
	for _, sub := range []string{"bind", "binding", "unbind", "list", "show", "details", "confirm", "resolve", "receive"} {
		callNotificationsCLI(t, 0, sub, "--help")
		callNotificationsCLI(t, 2, sub, "--agent-file", "/tmp/forbidden.grant")
	}
	for _, unsupported := range []string{"--auto-resume", "--resume", "--window", "--codex-bin", "--codex-timeout", "--codex-remote", "--codex-profile", "--codex-cd", "--codex-remote-auth-token-env"} {
		callNotificationsCLI(t, 2, "receive", unsupported, "x")
	}
	sess := uuid.NewV4().String()
	for _, badBind := range [][]string{
		{"bind", "--request", uuid.NewV4().String(), "--client", "pi", "--session", sess},
		{"bind", "--request", uuid.NewV4().String(), "--client", "codex", "--session", sess},
		{"bind", "--request", uuid.NewV4().String(), "--client", "agterm", "--session", "active"},
		{"bind", "--request", uuid.NewV4().String(), "--client", "agterm", "--session", sess[:8]},
		{"bind", "--request", uuid.NewV4().String(), "--client", "agterm"},
	} {
		callNotificationsCLI(t, 2, badBind...)
	}
	callNotificationsCLI(t, 2, "receive", "--client", "codex")
	callNotificationsCLI(t, 2, "details")
	callNotificationsCLI(t, 2, "resolve", "--notification", uuid.NewV4().String(), "--action", "bogus", "--expected-version", "1")
	callNotificationsCLI(t, 2, "show", "--notification", uuid.NewV4().String(), "--attempts-limit", "-1")
	callNotificationsCLI(t, 2, "show", "--notification", uuid.NewV4().String(), "--attempts-limit", "501")
	callNotificationsCLI(t, 2, "show", "--notification", uuid.NewV4().String(), "--attempts-after", "-1")
	callNotificationsCLI(t, 2, "receive", "--retry-interval", "10ms")
}

func TestNotificationsCLILifecycleAndReceive(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newRestartableEventHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)

	projName := "CLI Notifications"
	projRes, err := app.New(h.store).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	var req1, req2 domain.Request
	req1Out, _ := callRequestsCLI(t, 0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--goal", "CLI notif primary")
	req2Out, _ := callRequestsCLI(t, 0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--goal", "CLI notif secondary")
	if err := json.Unmarshal([]byte(req1Out), &req1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(req2Out), &req2); err != nil {
		t.Fatal(err)
	}
	priv := filepath.Dir(h.tokenPath)
	coord1 := filepath.Join(priv, "c1.grant")
	callRequestsCLI(t, 0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1.ID, "--participant", "coordinator", "--output", coord1)
	callRequestsCLI(t, 0, "start", "--endpoint", h.srv.URL, "--agent-file", coord1)

	// ARTEL_REQUEST_CREDENTIAL_FILE set to coord1 and ambient secrets must never leak or override owner auth.
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", coord1)
	t.Setenv("ARTEL_OWNER_TOKEN", h.token)
	t.Setenv("AGTERM_SESSION_ID", uuid.NewV4().String())
	t.Setenv("AGTERM_SOCKET", "/tmp/ambient-cli-agterm.sock")
	t.Setenv("CLI_ARBITRARY_SECRET", "must-not-be-inherited")

	sess1 := uuid.NewV4().String()
	sess2 := uuid.NewV4().String()

	assertCLIBindingLifecycle(t, h, req1.ID, sess1, sess2)

	logPath := filepath.Join(t.TempDir(), "agterm-calls.ndjson")
	modeFile := filepath.Join(t.TempDir(), "agterm.mode")
	fakeBin := writeFakeCLIAgterm(t, logPath, modeFile)
	sockPath := filepath.Join(t.TempDir(), "agterm.sock")
	cursorPath := filepath.Join(t.TempDir(), "notif-priv", "cursor.json")

	assertCLIReceiveAndRecovery(t, h, req1.ID, coord1, fakeBin, sockPath, modeFile, cursorPath)
	assertFakeAgtermLog(t, logPath, sess1, sockPath)

	// Cursor mismatch on receive exits 1; missing owner token on details/list exits 1 without leaking.
	callNotificationsCLI(t, 1, "receive", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req2.ID, "--cursor-file", cursorPath, "--agterm-bin", fakeBin)
	callNotificationsCLI(t, 1, "list", "--endpoint", h.srv.URL, "--token-file", filepath.Join(t.TempDir(), "missing.token"))
	callNotificationsCLI(t, 1, "details", "--endpoint", h.srv.URL, "--token-file", filepath.Join(t.TempDir(), "missing.token"), "--notification", uuid.NewV4().String())

	assertCLINotificationShowPagination(t, h, req2.ID, priv)
}

func assertCLINotificationShowPagination(t *testing.T, h *restartableEventHarness, reqID, priv string) {
	t.Helper()
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	coord2 := filepath.Join(priv, "c2.grant")
	callRequestsCLI(t, 0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--participant", "coordinator", "--output", coord2)
	callRequestsCLI(t, 0, "start", "--endpoint", h.srv.URL, "--agent-file", coord2)

	sess := uuid.NewV4().String()
	callNotificationsCLI(t, 0, "bind", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--client", "agterm", "--session", sess)
	callRequestsCLI(t, 0, "ask", "--endpoint", h.srv.URL, "--agent-file", coord2, "--question", "Show page?", "--scope", "cli", "--option", "y", "--option", "n", "--recommendation", "y")

	client, err := notifications.NewClient(localtest.Daemon(t, h.srv.URL), h.token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	listOut, _ := callNotificationsCLI(t, 0, "list", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID)
	var lp store.NotificationPage
	if err := json.Unmarshal([]byte(listOut), &lp); err != nil || len(lp.Notifications) != 1 {
		t.Fatalf("unexpected list output: %s (%v)", listOut, err)
	}
	n := lp.Notifications[0]
	c1, err := client.ClaimNotification(t.Context(), n.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: n.Version, BindingID: n.BindingID, SessionID: n.SessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	r1, err := client.RecordAttempt(t.Context(), n.ID, c1.Attempt.ID, uuid.NewV4().String(), store.RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy,
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := client.ClaimNotification(t.Context(), n.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: r1.Notification.Version, BindingID: n.BindingID, SessionID: n.SessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.RecordAttempt(t.Context(), n.ID, c2.Attempt.ID, uuid.NewV4().String(), store.RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptQueued,
	}); err != nil {
		t.Fatal(err)
	}
	assertCLINotificationShowPages(t, h, n.ID)
}

func assertCLINotificationShowPages(t *testing.T, h *restartableEventHarness, notifID string) {
	t.Helper()
	show0Out, _ := callNotificationsCLI(t, 0, "show", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", notifID, "--attempts-limit", "0")
	var v0 notificationShowOutput
	if err := json.Unmarshal([]byte(show0Out), &v0); err != nil || len(v0.Attempts) != 0 || v0.NextAttemptsAfter != 0 || !v0.HasMoreAttempts {
		t.Fatalf("unexpected show limit=0: %s (%v)", show0Out, err)
	}
	show1Out, _ := callNotificationsCLI(t, 0, "show", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", notifID, "--attempts-after", "0", "--attempts-limit", "1")
	var v1 notificationShowOutput
	if err := json.Unmarshal([]byte(show1Out), &v1); err != nil || len(v1.Attempts) != 1 || v1.Attempts[0].AttemptNumber != 1 || v1.NextAttemptsAfter != 1 || !v1.HasMoreAttempts {
		t.Fatalf("unexpected show page 1: %s (%v)", show1Out, err)
	}
	show2Out, _ := callNotificationsCLI(t, 0, "show", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", notifID, "--attempts-after", "1", "--attempts-limit", "1")
	var v2 notificationShowOutput
	if err := json.Unmarshal([]byte(show2Out), &v2); err != nil || len(v2.Attempts) != 1 || v2.Attempts[0].AttemptNumber != 2 || v2.NextAttemptsAfter != 2 || v2.HasMoreAttempts {
		t.Fatalf("unexpected show page 2: %s (%v)", show2Out, err)
	}
}

func assertCLIBindingLifecycle(t *testing.T, h *restartableEventHarness, reqID, sess1, sess2 string) {
	t.Helper()
	bindOut, _ := callNotificationsCLI(t, 0, "bind", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--client", "agterm", "--session", strings.ToUpper(sess1))
	var b1 domain.NotificationBinding
	if err := json.Unmarshal([]byte(bindOut), &b1); err != nil || b1.Version != 1 || b1.Client != domain.NotificationClientAgterm ||
		b1.SessionID != sess1 || b1.DeliveryMode != domain.NotificationModeNotifyOnly {
		t.Fatalf("unexpected bind output: %s (%v)", bindOut, err)
	}

	getOut, _ := callNotificationsCLI(t, 0, "binding", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID)
	var bGot domain.NotificationBinding
	if err := json.Unmarshal([]byte(getOut), &bGot); err != nil || bGot.ID != b1.ID {
		t.Fatalf("unexpected binding output: %s (%v)", getOut, err)
	}

	// Rebinding to another session requires --expected-version.
	callNotificationsCLI(t, 1, "bind", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--client", "agterm", "--session", sess2)
	rebindOut, _ := callNotificationsCLI(t, 0, "bind", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--client", "agterm", "--session", sess2, "--expected-version", "1")
	var b2 domain.NotificationBinding
	if err := json.Unmarshal([]byte(rebindOut), &b2); err != nil || b2.Version != 2 || b2.SessionID != sess2 {
		t.Fatalf("unexpected rebind output: %s (%v)", rebindOut, err)
	}

	unbindOut, _ := callNotificationsCLI(t, 0, "unbind", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--expected-version", "2")
	var b3 domain.NotificationBinding
	if err := json.Unmarshal([]byte(unbindOut), &b3); err != nil || b3.Status != domain.NotificationBindingRevoked || b3.Version != 3 {
		t.Fatalf("unexpected unbind output: %s (%v)", unbindOut, err)
	}

	callNotificationsCLI(t, 0, "bind", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--client", "agterm", "--session", sess1, "--expected-version", "3")
}

func assertCLIReceiveAndRecovery(t *testing.T, h *restartableEventHarness, reqID, coord1, fakeBin, sockPath, modeFile, cursorPath string) {
	t.Helper()
	pr, pw := io.Pipe()
	rxCtx, cancelRx := context.WithCancel(t.Context())
	defer cancelRx()
	var rxErr bytes.Buffer
	rxDone := make(chan int, 1)
	go func() {
		defer func() { _ = pw.Close() }()
		rxDone <- runNotificationsReceive(rxCtx, []string{
			"--endpoint", h.srv.URL,
			"--token-file", h.tokenPath,
			"--request", reqID,
			"--cursor-file", cursorPath,
			"--receiver-id", "cli-receiver",
			"--client", "agterm",
			"--agterm-bin", fakeBin,
			"--agterm-socket", sockPath,
			"--notify-timeout", "3s",
			"--retry-interval", "100ms",
		}, pw, &rxErr)
	}()

	scanner := bufio.NewScanner(pr)
	evConn := readNotifCLIEvent(t, scanner, h.token)
	if evConn.Type != "stream_connected" {
		t.Fatalf("expected stream_connected, got %+v", evConn)
	}

	// Ask question 1 -> delivered as opaque signal via agtermctl notify -> queued -> details -> confirm.
	assertCLIQueuedAndConfirmed(t, h, scanner, reqID, coord1)

	// Ask question 2 under ambiguous failure -> enters unknown and surfaces recovery in CLI show.
	assertCLIAmbiguousUnknownAndResolve(t, h, scanner, coord1, modeFile)

	cancelRx()
	_ = pr.Close()
	if code := <-rxDone; code != 0 {
		t.Fatalf("receive exit=%d stderr=%s", code, rxErr.String())
	}
}

func assertCLIQueuedAndConfirmed(t *testing.T, h *restartableEventHarness, scanner *bufio.Scanner, reqID, coord1 string) {
	t.Helper()
	callRequestsCLI(t, 0, "ask", "--endpoint", h.srv.URL, "--agent-file", coord1, "--question", "SECRET_CLI_QUESTION?", "--scope", "cli", "--option", "optA", "--option", "optB", "--recommendation", "optA")
	evQueued := readNotifCLIEvent(t, scanner, h.token)
	if evQueued.Type != "queued" || evQueued.State != domain.NotificationStateQueued {
		t.Fatalf("expected queued event, got %+v", evQueued)
	}

	listOut, _ := callNotificationsCLI(t, 0, "list", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--active-only")
	var listPage store.NotificationPage
	if err := json.Unmarshal([]byte(listOut), &listPage); err != nil || len(listPage.Notifications) != 1 || listPage.Notifications[0].State != domain.NotificationStateQueued {
		t.Fatalf("unexpected list output: %s (%v)", listOut, err)
	}
	notif1 := listPage.Notifications[0]

	showOut, _ := callNotificationsCLI(t, 0, "show", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", notif1.ID)
	var showView notificationShowOutput
	if err := json.Unmarshal([]byte(showOut), &showView); err != nil || len(showView.Attempts) != 1 || showView.Recovery != nil {
		t.Fatalf("unexpected show output for queued: %s (%v)", showOut, err)
	}

	detailsOut, _ := callNotificationsCLI(t, 0, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", notif1.ID)
	var det notifications.NotificationDetails
	if err := json.Unmarshal([]byte(detailsOut), &det); err != nil || det.Decision == nil ||
		det.Decision.Question != "SECRET_CLI_QUESTION?" || det.Decision.Recommendation != "optA" ||
		len(det.Decision.Options) != 2 || det.Commands.Confirm == "" || det.Commands.AnswerDecision == "" {
		t.Fatalf("unexpected details output: %s (%v)", detailsOut, err)
	}

	confirmOut, _ := callNotificationsCLI(t, 0, "confirm", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", notif1.ID, "--expected-version", "3")
	var confirmed domain.RequestNotification
	if err := json.Unmarshal([]byte(confirmOut), &confirmed); err != nil || confirmed.State != domain.NotificationStateConfirmed || confirmed.ConfirmedAt == nil {
		t.Fatalf("unexpected confirm output: %s (%v)", confirmOut, err)
	}
}

func assertCLIAmbiguousUnknownAndResolve(t *testing.T, h *restartableEventHarness, scanner *bufio.Scanner, coord1, modeFile string) {
	t.Helper()
	if err := os.WriteFile(modeFile, []byte("ambiguous\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	callRequestsCLI(t, 0, "ask", "--endpoint", h.srv.URL, "--agent-file", coord1, "--question", "Second question?", "--scope", "cli", "--option", "yes", "--option", "no", "--recommendation", "yes")
	evUnknown := readNotifCLIEvent(t, scanner, h.token)
	if evUnknown.Type != "unknown" || evUnknown.State != domain.NotificationStateUnknown || evUnknown.Recovery == nil {
		t.Fatalf("expected unknown event with recovery guide, got %+v", evUnknown)
	}

	showUnkOut, _ := callNotificationsCLI(t, 0, "show", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", evUnknown.NotificationID)
	var showUnk notificationShowOutput
	if err := json.Unmarshal([]byte(showUnkOut), &showUnk); err != nil || showUnk.Recovery == nil || len(showUnk.Recovery.Steps) < 2 {
		t.Fatalf("expected recovery guide in show output: %s (%v)", showUnkOut, err)
	}
	if !strings.Contains(showUnk.Recovery.Warning, "agtermctl notify child have exited") ||
		!strings.Contains(showUnk.Recovery.Steps[1], "agtermctl notify child have exited") {
		t.Fatalf("expected process-exit guard in unknown recovery guide: %+v", showUnk.Recovery)
	}

	resolveOut, _ := callNotificationsCLI(t, 0, "resolve", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", evUnknown.NotificationID, "--action", "dismissed", "--expected-version", "3")
	var resolved domain.RequestNotification
	if err := json.Unmarshal([]byte(resolveOut), &resolved); err != nil || resolved.State != domain.NotificationStateDismissed {
		t.Fatalf("unexpected resolve output: %s (%v)", resolveOut, err)
	}
}

func assertFakeAgtermLog(t *testing.T, logPath, sess1, sockPath string) {
	t.Helper()
	// #nosec G304 -- Test-owned log path inside t.TempDir().
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 agtermctl invocations, got %d:\n%s", len(lines), rawLog)
	}
	allowedEnv := map[string]bool{
		"PATH": true, "HOME": true, "XDG_DATA_HOME": true, "XDG_RUNTIME_DIR": true,
		"TMPDIR": true, "USER": true, "LOGNAME": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true,
	}
	for _, line := range lines {
		var entry struct {
			Argv    []string `json:"argv"`
			EnvKeys []string `json:"env_keys"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		for _, k := range entry.EnvKeys {
			if !allowedEnv[k] {
				t.Fatalf("agtermctl child inherited disallowed env key %q: %v", k, entry.EnvKeys)
			}
		}
		if slices.Contains(entry.Argv, "--window") || slices.Contains(entry.Argv, "--resume") {
			t.Fatalf("agtermctl child received forbidden flag: %v", entry.Argv)
		}
		if len(entry.Argv) != 8 || entry.Argv[0] != "notify" || !notifications.IsOpaqueNotificationSignal(entry.Argv[1]) ||
			entry.Argv[2] != "--title" || entry.Argv[3] != "Artel" ||
			entry.Argv[4] != "--target" || entry.Argv[5] != sess1 ||
			entry.Argv[6] != "--socket" || entry.Argv[7] != sockPath {
			t.Fatalf("unexpected agtermctl argv: %v", entry.Argv)
		}
		for _, secret := range []string{"SECRET_CLI_QUESTION", "optA", "optB", "Second question?"} {
			if strings.Contains(entry.Argv[1], secret) {
				t.Fatalf("agtermctl argv leaked %q: %v", secret, entry.Argv)
			}
		}
	}
}

func callRequestsCLI(t *testing.T, want int, args ...string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(append([]string{"requests"}, args...), &out, &errOut); code != want {
		t.Fatalf("requests %v exit=%d want=%d stdout=%s stderr=%s", args, code, want, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func readNotifCLIEvent(t *testing.T, scanner *bufio.Scanner, ownerToken string) notifications.ReceiverEvent {
	t.Helper()
	type scanRes struct {
		ok   bool
		line string
		err  error
	}
	ch := make(chan scanRes, 1)
	go func() {
		ok := scanner.Scan()
		ch <- scanRes{ok: ok, line: scanner.Text(), err: scanner.Err()}
	}()
	select {
	case res := <-ch:
		if !res.ok {
			t.Fatalf("receiver NDJSON ended early: %v", res.err)
		}
		for _, secret := range []string{ownerToken, "AGTERM_SECRET_STDOUT", "AGTERM_SECRET_STDERR", "SECRET_CLI_QUESTION"} {
			if secret != "" && strings.Contains(res.line, secret) {
				t.Fatalf("receiver NDJSON leaked %q: %s", secret, res.line)
			}
		}
		var ev notifications.ReceiverEvent
		if err := json.Unmarshal([]byte(res.line), &ev); err != nil {
			t.Fatalf("invalid receiver NDJSON %q: %v", res.line, err)
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for receiver NDJSON event")
		return notifications.ReceiverEvent{}
	}
}
