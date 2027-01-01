package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

type restartableEventHarness struct {
	t         *testing.T
	dbPath    string
	tokenPath string
	token     string
	srv       *httptest.Server
	host      string
	mu        sync.Mutex
	down      bool
	cancelAPI context.CancelFunc
	store     *store.Store
	handler   http.Handler
}

func newRestartableEventHarness(t *testing.T) *restartableEventHarness {
	t.Helper()
	root := t.TempDir()
	priv := filepath.Join(root, "private")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(priv, "owner.token")
	token, err := local.InitToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	h := &restartableEventHarness{
		t:         t,
		dbPath:    filepath.Join(dataDir, "artel.sqlite"),
		tokenPath: tokenPath,
		token:     token,
	}
	h.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		down := h.down
		handler := h.handler
		h.mu.Unlock()
		if down || handler == nil {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	localtest.Start(t, h.srv)
	h.host = strings.TrimPrefix(h.srv.URL, "https://")
	h.startStore()
	t.Cleanup(func() {
		h.stopStore()
		h.srv.Close()
	})
	return h
}

func (h *restartableEventHarness) startStore() {
	h.t.Helper()
	s, err := store.Open(h.t.Context(), h.dbPath)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(h.t.Context())
	handler := api.Protect(h.token, h.host, api.New(ctx, s))
	h.mu.Lock()
	h.store = s
	h.cancelAPI = cancel
	h.handler = handler
	h.down = false
	h.mu.Unlock()
}

func (h *restartableEventHarness) stopStore() {
	h.mu.Lock()
	h.down = true
	cancel := h.cancelAPI
	s := h.store
	h.cancelAPI = nil
	h.store = nil
	h.handler = nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	h.srv.CloseClientConnections()
	if s != nil {
		if err := s.Close(); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *restartableEventHarness) callCLI(want int, args ...string) string {
	h.t.Helper()
	var out, errOut bytes.Buffer
	if code := run(append([]string{"requests"}, args...), &out, &errOut); code != want {
		h.t.Fatalf("requests %v exit=%d want=%d stderr=%s", args, code, want, errOut.String())
	}
	return out.String()
}

func TestEventReplayTimeout(t *testing.T) {
	err := fmt.Errorf("local API unavailable: %w", context.DeadlineExceeded)
	if got := formatRequestEventError(err); got != err.Error() {
		t.Fatalf("events lost API failure: %s", got)
	}
}

func TestRequestsEventsAndWatchCLI(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newRestartableEventHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)

	projName := "CLI Events"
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

	// Owner-only CLI commands reject --agent-file and ignore ARTEL_REQUEST_CREDENTIAL_FILE.
	h.callCLI(2, "events", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--agent-file", "/tmp/does-not-matter")
	h.callCLI(2, "watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--agent-file", "/tmp/does-not-matter")

	var req1, req2 domain.Request
	if err := json.Unmarshal([]byte(h.callCLI(0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "Primary")), &req1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(h.callCLI(0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--goal", "Noise")), &req2); err != nil {
		t.Fatal(err)
	}
	priv := filepath.Dir(h.tokenPath)
	coord1 := filepath.Join(priv, "c1.grant")
	coord2 := filepath.Join(priv, "c2.grant")
	h.callCLI(0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1.ID, "--participant", "coordinator", "--output", coord1)
	h.callCLI(0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req2.ID, "--participant", "coordinator", "--output", coord2)

	started1 := decodeCLIRequest(t, h.callCLI(0, "start", "--endpoint", h.srv.URL, "--agent-file", coord1))
	_ = decodeCLIRequest(t, h.callCLI(0, "start", "--endpoint", h.srv.URL, "--agent-file", coord2))

	var card1 domain.RequestCard
	if err := json.Unmarshal([]byte(h.callCLI(0, "add-card", "--endpoint", h.srv.URL, "--agent-file", coord1, "--title", "C1")), &card1); err != nil {
		t.Fatal(err)
	}
	dev1 := filepath.Join(priv, "d1.grant")
	h.callCLI(0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1.ID, "--participant", card1.ID, "--output", dev1)
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", dev1, "--card", card1.ID, "--state", "development", "--expected-version", "1")
	rev1 := commitCLIFile(t, started1.Workspace.Path, "one.txt", "1\n", "c1")
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", dev1, "--card", card1.ID, "--state", "review", "--expected-version", "2", "--revision", rev1)
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", coord1, "--card", card1.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "SECRET_REASON")

	// Emit unrelated req2 event.
	h.callCLI(0, "ask", "--endpoint", h.srv.URL, "--agent-file", coord2, "--question", "Ignore?", "--scope", "req2", "--option", "yes", "--option", "no", "--recommendation", "yes")

	// Setting ARTEL_REQUEST_CREDENTIAL_FILE must not interfere with owner-only events/watch.
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", coord1)

	// Verify `requests events` replay filters to req1 (0 events before decisions/close in review_flow_v1) and hides sensitive text.
	eventsOut := h.callCLI(0, "events", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1.ID)
	if strings.Contains(eventsOut, "SECRET_REASON") {
		t.Fatalf("events leaked reason text: %s", eventsOut)
	}
	var page store.RequestEventPage
	if err := json.Unmarshal([]byte(eventsOut), &page); err != nil || len(page.Events) != 0 {
		t.Fatalf("unexpected events output: %s (%v)", eventsOut, err)
	}

	assertCLIWatchResumeAndShutdown(t, h, req1.ID, req2.ID, coord1, rev1)
}

func assertCLIWatchResumeAndShutdown(t *testing.T, h *restartableEventHarness, req1ID, req2ID, coord1, rev1 string) {
	t.Helper()
	cursorPath := filepath.Join(t.TempDir(), "watch-priv", "cursor.json")
	pr, pw := io.Pipe()
	watchCtx, cancelWatch := context.WithCancel(t.Context())
	defer cancelWatch()
	var watchErr bytes.Buffer
	watchDone := make(chan int, 1)
	go func() {
		defer func() { _ = pw.Close() }()
		watchDone <- runRequestWatch(watchCtx, []string{
			"--endpoint", h.srv.URL,
			"--token-file", h.tokenPath,
			"--request", req1ID,
			"--cursor-file", cursorPath,
		}, pw, &watchErr)
	}()

	reader := bufio.NewScanner(pr)

	// Ask question while connected -> live NDJSON delivery.
	var dec domain.RequestDecision
	if err := json.Unmarshal([]byte(h.callCLI(0, "ask", "--endpoint", h.srv.URL, "--agent-file", coord1, "--question", "SECRET_Q?", "--scope", "s", "--option", "a", "--option", "b", "--recommendation", "a")), &dec); err != nil {
		t.Fatal(err)
	}
	ev2 := readCLIEventLine(t, reader)
	if ev2.Kind != domain.RequestEventDecisionRequested || ev2.DecisionID != dec.ID {
		t.Fatalf("expected decision_requested, got %+v", ev2)
	}

	// Stop server + close SQLite, commit answer directly while server is down, restart server.
	h.stopStore()
	offlineStore, err := store.Open(t.Context(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := offlineStore.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req1ID, Actor: domain.RequestOwner, DecisionID: dec.ID, Action: "answer",
	}, uuid.NewV4().String(), store.RequestInput{Choice: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := offlineStore.Close(); err != nil {
		t.Fatal(err)
	}
	h.startStore()

	// Watch automatically reconnects and delivers the missed decision_answered event.
	ev3 := readCLIEventLine(t, reader)
	if ev3.Kind != domain.RequestEventDecisionAnswered || ev3.DecisionID != dec.ID {
		t.Fatalf("expected decision_answered after server restart, got %+v", ev3)
	}

	// Close req1 while connected -> card_done then request_completed.
	h.callCLI(0, "close", "--endpoint", h.srv.URL, "--agent-file", coord1, "--revision", rev1, "--verification", "verified", "--summary", "closed req1")
	evCardDone := readCLIEventLine(t, reader)
	if evCardDone.Kind != domain.RequestEventCardDone || evCardDone.RequestID != req1ID {
		t.Fatalf("expected card_done on close, got %+v", evCardDone)
	}
	ev4 := readCLIEventLine(t, reader)
	if ev4.Kind != domain.RequestEventRequestCompleted || ev4.Revision != rev1 {
		t.Fatalf("expected request_completed, got %+v", ev4)
	}

	cancelWatch()
	_ = pr.Close()
	if code := <-watchDone; code != 0 {
		t.Fatalf("watch exit=%d stderr=%s", code, watchErr.String())
	}

	assertLateAndBrokenCLIWatch(t, h, req1ID, req2ID, cursorPath)
}

func assertLateAndBrokenCLIWatch(t *testing.T, h *restartableEventHarness, req1ID, req2ID, cursorPath string) {
	t.Helper()
	// Reusing cursor with a different --request must fail with exit 1.
	h.callCLI(1, "watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req2ID, "--cursor-file", cursorPath)

	// Late watch from a fresh cursor after close replays all 4 events cleanly.
	lateCursor := filepath.Join(t.TempDir(), "late-priv", "cursor.json")
	lateCtx, cancelLate := context.WithCancel(t.Context())
	defer cancelLate()
	latePR, latePW := io.Pipe()
	lateDone := make(chan int, 1)
	go func() {
		defer func() { _ = latePW.Close() }()
		lateDone <- runRequestWatch(lateCtx, []string{
			"--endpoint", h.srv.URL,
			"--token-file", h.tokenPath,
			"--request", req1ID,
			"--cursor-file", lateCursor,
		}, latePW, io.Discard)
	}()
	lateScanner := bufio.NewScanner(latePR)
	var lateEvents []domain.RequestEvent
	for range 4 {
		lateEvents = append(lateEvents, readCLIEventLine(t, lateScanner))
	}
	cancelLate()
	_ = latePR.Close()
	if code := <-lateDone; code != 0 {
		t.Fatalf("late watch exit=%d", code)
	}
	if lateEvents[3].Kind != domain.RequestEventRequestCompleted {
		t.Fatalf("unexpected late events: %+v", lateEvents)
	}

	// Failing stdout leaves cursor unadvanced.
	brokenCursor := filepath.Join(t.TempDir(), "broken-priv", "cursor.json")
	var brokenErr bytes.Buffer
	if code := runRequestWatch(t.Context(), []string{
		"--endpoint", h.srv.URL,
		"--token-file", h.tokenPath,
		"--request", req1ID,
		"--cursor-file", brokenCursor,
	}, brokenWriter{}, &brokenErr); code != 1 {
		t.Fatalf("expected exit 1 on broken stdout, got %d (%s)", code, brokenErr.String())
	}
	saved, exists, err := requestevents.LoadCursor(brokenCursor)
	if err != nil || !exists || saved.LastSeq != 0 {
		t.Fatalf("cursor advanced despite stdout error: %+v exists=%v err=%v", saved, exists, err)
	}
}

func decodeCLIRequest(t *testing.T, raw string) domain.Request {
	t.Helper()
	var r domain.Request
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("decode request: %v (%s)", err, raw)
	}
	return r
}

func commitCLIFile(t *testing.T, wtDir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wtDir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, wtDir, "add", name)
	runCLIGit(t, wtDir, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", msg)
	return runCLIGit(t, wtDir, "rev-parse", "HEAD")
}

func readCLIEventLine(t *testing.T, scanner *bufio.Scanner) domain.RequestEvent {
	t.Helper()
	if !scanner.Scan() {
		t.Fatalf("NDJSON stream ended early: %v", scanner.Err())
	}
	line := scanner.Text()
	for _, secret := range []string{"SECRET_REASON", "SECRET_Q"} {
		if strings.Contains(line, secret) {
			t.Fatalf("NDJSON leaked secret text %q: %s", secret, line)
		}
	}
	var ev domain.RequestEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		t.Fatalf("invalid NDJSON line %q: %v", line, err)
	}
	return ev
}

type cursorSabotageWriter struct {
	buf       bytes.Buffer
	cursorDir string
	armed     bool
}

func (w *cursorSabotageWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if w.armed {
		w.armed = false
		_ = os.Chmod(w.cursorDir, 0o500) // #nosec G302 -- Read-only private directory in test to fail cursor write.
	}
	return n, err
}

func waitUntilCLI(t *testing.T, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}

func decodeSingleEventOutput(t *testing.T, raw string, forbidden ...string) domain.RequestEvent {
	t.Helper()
	for _, secret := range forbidden {
		if strings.Contains(raw, secret) {
			t.Fatalf("output leaked secret %q: %s", secret, raw)
		}
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) != 1 || strings.TrimSpace(lines[0]) == "" {
		t.Fatalf("expected exactly one NDJSON event line, got %q", raw)
	}
	var ev domain.RequestEvent
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil {
		t.Fatalf("decode event line %q: %v", lines[0], err)
	}
	return ev
}

func TestRequestsWatchUntilAttentionCLI(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newRestartableEventHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)

	projName := "CLI Watch Until Attention"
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
	if err := json.Unmarshal([]byte(h.callCLI(0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "Primary attention")), &req1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(h.callCLI(0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "Foreign request")), &req2); err != nil {
		t.Fatal(err)
	}

	assertUntilAttentionFlagValidation(t, h, req1.ID)

	priv := filepath.Dir(h.tokenPath)
	coord1 := filepath.Join(priv, "c1.grant")
	coord2 := filepath.Join(priv, "c2.grant")
	h.callCLI(0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1.ID, "--participant", "coordinator", "--output", coord1)
	h.callCLI(0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req2.ID, "--participant", "coordinator", "--output", coord2)

	started1 := decodeCLIRequest(t, h.callCLI(0, "start", "--endpoint", h.srv.URL, "--agent-file", coord1))
	started2 := decodeCLIRequest(t, h.callCLI(0, "start", "--endpoint", h.srv.URL, "--agent-file", coord2))

	var card1 domain.RequestCard
	if err := json.Unmarshal([]byte(h.callCLI(0, "add-card", "--endpoint", h.srv.URL, "--agent-file", coord1, "--title", "C1")), &card1); err != nil {
		t.Fatal(err)
	}
	dev1 := filepath.Join(priv, "d1.grant")
	h.callCLI(0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1.ID, "--participant", card1.ID, "--output", dev1)
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", dev1, "--card", card1.ID, "--state", "development", "--expected-version", "1")
	rev1 := commitCLIFile(t, started1.Workspace.Path, "one.txt", "1\n", "c1")
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", dev1, "--card", card1.ID, "--state", "review", "--expected-version", "2", "--revision", rev1)
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", coord1, "--card", card1.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "SECRET_REASON")

	// Emit foreign request attention events (decision_requested and request_completed) that must never wake req1.
	var dec2 domain.RequestDecision
	if err := json.Unmarshal([]byte(h.callCLI(0, "ask", "--endpoint", h.srv.URL, "--agent-file", coord2, "--question", "SECRET_FOREIGN_Q?", "--scope", "req2", "--option", "yes", "--option", "no", "--recommendation", "yes")), &dec2); err != nil {
		t.Fatal(err)
	}
	h.callCLI(0, "answer", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req2.ID, "--decision", dec2.ID, "--choice", "yes")
	var card2 domain.RequestCard
	if err := json.Unmarshal([]byte(h.callCLI(0, "add-card", "--endpoint", h.srv.URL, "--agent-file", coord2, "--title", "C2")), &card2); err != nil {
		t.Fatal(err)
	}
	dev2 := filepath.Join(priv, "d2.grant")
	h.callCLI(0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req2.ID, "--participant", card2.ID, "--output", dev2)
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", dev2, "--card", card2.ID, "--state", "development", "--expected-version", "1")
	rev2 := commitCLIFile(t, started2.Workspace.Path, "two.txt", "2\n", "c2")
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", dev2, "--card", card2.ID, "--state", "review", "--expected-version", "2", "--revision", rev2)
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", coord2, "--card", card2.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "accepted")
	h.callCLI(0, "close", "--endpoint", h.srv.URL, "--agent-file", coord2, "--revision", rev2, "--verification", "verified", "--summary", "SECRET_FOREIGN_SUMMARY")

	cursorPath := filepath.Join(t.TempDir(), "att-priv", "cursor.json")
	evDec, decID := assertWatchUntilAttentionReconnect(t, h, req1.ID, cursorPath)
	assertWatchUntilAttentionSequence(t, h, proj.ID, req1.ID, coord1, rev1, decID, cursorPath, evDec)
	assertWatchUntilAttentionErrors(t, h, req1.ID, req2.ID, cursorPath, evDec)
	assertWatchUntilAttentionCancellation(t, h, req1.ID, cursorPath)
}

func assertUntilAttentionFlagValidation(t *testing.T, h *restartableEventHarness, reqID string) {
	t.Helper()
	validCursor := filepath.Join(t.TempDir(), "val-priv", "cursor.json")
	linkDir := t.TempDir()
	symlinkPath := filepath.Join(linkDir, "cursor.link")
	if err := os.Symlink(filepath.Join(linkDir, "target.json"), symlinkPath); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--cursor-file", validCursor, "--until", "attention"},
		{"watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--until", "attention"},
		{"watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--cursor-file", validCursor, "--until", "bogus"},
		{"watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--cursor-file", validCursor, "--until", ""},
		{"watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--cursor-file", "relative/cursor.json", "--until", "attention"},
		{"watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--cursor-file", symlinkPath, "--until", "attention"},
		{"events", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--until", "attention"},
	} {
		h.callCLI(2, args...)
	}
}

func assertWatchUntilAttentionReconnect(t *testing.T, h *restartableEventHarness, req1ID, cursorPath string) (domain.RequestEvent, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runRequestWatch(t.Context(), []string{
			"--endpoint", h.srv.URL,
			"--token-file", h.tokenPath,
			"--request", req1ID,
			"--cursor-file", cursorPath,
			"--until", "attention",
		}, &out, &errOut)
	}()

	// Wait until watch finishes initial replay and persists cursor, while ignoring req2's attention events.
	waitUntilCLI(t, "initial replay cursor saved", func() bool {
		saved, exists, err := requestevents.LoadCursor(cursorPath)
		return err == nil && exists && saved.InstanceID != ""
	})
	select {
	case code := <-done:
		t.Fatalf("watch exited early before req1 attention event: code=%d out=%q err=%q", code, out.String(), errOut.String())
	default:
	}

	// Simulate daemon outage + offline decision_requested mutation + restart; watch must reconnect and deliver it.
	h.stopStore()
	offlineStore, err := store.Open(t.Context(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := offlineStore.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req1ID, Actor: domain.Coordinator, Action: "ask",
	}, uuid.NewV4().String(), store.RequestInput{
		Question: "SECRET_Q?", Scope: "s", Options: []string{"a", "b"}, Recommendation: "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	var dec domain.RequestDecision
	if err := json.Unmarshal(res.Body, &dec); err != nil {
		t.Fatal(err)
	}
	if err := offlineStore.Close(); err != nil {
		t.Fatal(err)
	}
	h.startStore()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("watch --until attention exit=%d stderr=%s", code, errOut.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reconnected watch --until attention")
	}
	ev := decodeSingleEventOutput(t, out.String(), "SECRET_REASON", "SECRET_Q", "SECRET_FOREIGN_Q", "SECRET_FOREIGN_SUMMARY")
	if ev.Kind != domain.RequestEventDecisionRequested || ev.RequestID != req1ID || ev.DecisionID != dec.ID {
		t.Fatalf("unexpected first attention event: %+v", ev)
	}
	saved, exists, err := requestevents.LoadCursor(cursorPath)
	if err != nil || !exists || saved.LastSeq != ev.Seq || saved.LastEventID != ev.EventID {
		t.Fatalf("cursor not saved at decision_requested: %+v exists=%v err=%v", saved, exists, err)
	}
	return ev, dec.ID
}

func assertWatchAttentionCursorStep(t *testing.T, h *restartableEventHarness, reqID, cursorPath, wantKind string, minSeq int64, forbidden ...string) domain.RequestEvent {
	t.Helper()
	out := h.callCLI(0, "watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--cursor-file", cursorPath, "--until", "attention")
	ev := decodeSingleEventOutput(t, out, forbidden...)
	if ev.Kind != wantKind || ev.RequestID != reqID || ev.Seq <= minSeq {
		t.Fatalf("unexpected %s event: %+v (minSeq=%d)", wantKind, ev, minSeq)
	}
	saved, exists, err := requestevents.LoadCursor(cursorPath)
	if err != nil || !exists || saved.LastSeq != ev.Seq || saved.LastEventID != ev.EventID {
		t.Fatalf("cursor not saved at %s: %+v exists=%v err=%v", wantKind, saved, exists, err)
	}
	return ev
}

func assertWatchUntilAttentionSequence(t *testing.T, h *restartableEventHarness, projID, req1ID, coord1, rev1, decID, cursorPath string, evDec domain.RequestEvent) {
	t.Helper()
	// Answer decision (decision_answered), trigger ACP work_blocked, then unblock and close (request_completed).
	h.callCLI(0, "answer", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1ID, "--decision", decID, "--choice", "a")
	a, err := h.store.ClaimACP(t.Context(), projID)
	if err != nil || a == nil || a.RequestID != req1ID {
		t.Fatalf("claim ACP for req1: %+v err=%v", a, err)
	}
	if err := h.store.StartACPPrompt(t.Context(), a, uuid.NewV4().String(), "test-profile"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.callCLI(0, "message", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1ID, "--recipient", "coordinator", "--text", "SECRET_UNBLOCK")
	h.callCLI(0, "close", "--endpoint", h.srv.URL, "--agent-file", coord1, "--revision", rev1, "--verification", "SECRET_VERIFY", "--summary", "SECRET_SUMMARY")

	// Second sequential run skips decision_requested (already consumed) and decision_answered, returns work_blocked.
	evBlock := assertWatchAttentionCursorStep(t, h, req1ID, cursorPath, domain.RequestEventWorkBlocked, evDec.Seq, "SECRET_UNBLOCK", "SECRET_VERIFY", "SECRET_SUMMARY")
	if evBlock.BlockSource != domain.RequestBlockSourceACP {
		t.Fatalf("unexpected block source: %+v", evBlock)
	}

	// Third sequential run returns request_completed.
	evDone := assertWatchAttentionCursorStep(t, h, req1ID, cursorPath, domain.RequestEventRequestCompleted, evBlock.Seq, "SECRET_VERIFY", "SECRET_SUMMARY")
	if evDone.Revision != rev1 {
		t.Fatalf("unexpected completed revision: %+v want=%s", evDone, rev1)
	}
}

func assertWatchUntilAttentionErrors(t *testing.T, h *restartableEventHarness, req1ID, req2ID, cursorPath string, evDec domain.RequestEvent) {
	t.Helper()
	// Reusing req1's cursor for foreign req2 fails with exit 1.
	h.callCLI(1, "watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req2ID, "--cursor-file", cursorPath, "--until", "attention")

	// Corrupt cursor JSON fails with exit 1.
	badDir := filepath.Join(t.TempDir(), "bad-priv")
	if err := os.Mkdir(badDir, 0o700); err != nil {
		t.Fatal(err)
	}
	badCursor := filepath.Join(badDir, "cursor.json")
	if err := os.WriteFile(badCursor, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.callCLI(1, "watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1ID, "--cursor-file", badCursor, "--until", "attention")

	// reset_required when cursor last_seq is ahead of log fails with exit 1 and leaves cursor unchanged.
	aheadCursor := filepath.Join(t.TempDir(), "ahead-priv", "cursor.json")
	aheadState := requestevents.CursorState{
		Version:    1,
		InstanceID: evDec.InstanceID,
		RequestID:  req1ID,
		LastSeq:    999,
		UpdatedAt:  "2026-12-15T00:00:00Z",
	}
	if err := requestevents.SaveCursor(aheadCursor, aheadState); err != nil {
		t.Fatal(err)
	}
	h.callCLI(1, "watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1ID, "--cursor-file", aheadCursor, "--until", "attention")
	afterReset, exists, err := requestevents.LoadCursor(aheadCursor)
	if err != nil || !exists || !reflect.DeepEqual(afterReset, aheadState) {
		t.Fatalf("cursor mutated on reset_required: %+v exists=%v err=%v", afterReset, exists, err)
	}

	assertWatchUntilAttentionWriteFailures(t, h, req1ID, evDec)
}

func assertWatchUntilAttentionWriteFailures(t *testing.T, h *restartableEventHarness, req1ID string, evDec domain.RequestEvent) {
	t.Helper()
	// Broken stdout leaves cursor unadvanced past the skipped card_done (must not advance to decision_requested).
	brokenCursor := filepath.Join(t.TempDir(), "broken-att", "cursor.json")
	var brokenErr bytes.Buffer
	if code := runRequestWatch(t.Context(), []string{
		"--endpoint", h.srv.URL,
		"--token-file", h.tokenPath,
		"--request", req1ID,
		"--cursor-file", brokenCursor,
		"--until", "attention",
	}, brokenWriter{}, &brokenErr); code != 1 {
		t.Fatalf("expected exit 1 on broken stdout, got %d (%s)", code, brokenErr.String())
	}
	savedBroken, exists, err := requestevents.LoadCursor(brokenCursor)
	if err != nil || !exists || savedBroken.LastSeq >= evDec.Seq {
		t.Fatalf("cursor advanced to decision_requested despite stdout error: %+v exists=%v err=%v", savedBroken, exists, err)
	}

	// Cursor save failure after stdout write returns exit 1 (no false confirmation), leaves cursor unadvanced, and allows deduped retry.
	sabotageDir := filepath.Join(t.TempDir(), "sabotage-priv")
	sabotageCursor := filepath.Join(sabotageDir, "cursor.json")
	t.Cleanup(func() { _ = os.Chmod(sabotageDir, 0o700) }) // #nosec G302 -- Restore owner directory mode for TempDir cleanup.
	sw := &cursorSabotageWriter{cursorDir: sabotageDir, armed: true}
	var sabErr bytes.Buffer
	if code := runRequestWatch(t.Context(), []string{
		"--endpoint", h.srv.URL,
		"--token-file", h.tokenPath,
		"--request", req1ID,
		"--cursor-file", sabotageCursor,
		"--until", "attention",
	}, sw, &sabErr); code != 1 {
		t.Fatalf("expected exit 1 on cursor write failure, got %d (%s)", code, sabErr.String())
	}
	emittedBeforeFail := decodeSingleEventOutput(t, sw.buf.String())
	if emittedBeforeFail.EventID != evDec.EventID || emittedBeforeFail.InstanceID != evDec.InstanceID {
		t.Fatalf("unexpected emitted event before cursor failure: %+v", emittedBeforeFail)
	}
	// #nosec G302 -- Restore owner directory mode to verify cursor remained unadvanced and recover on retry.
	if err := os.Chmod(sabotageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	savedSab, exists, err := requestevents.LoadCursor(sabotageCursor)
	if err != nil || !exists || savedSab.LastSeq >= evDec.Seq {
		t.Fatalf("cursor should not have advanced on save failure: %+v exists=%v err=%v", savedSab, exists, err)
	}
	retryOut := h.callCLI(0, "watch", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1ID, "--cursor-file", sabotageCursor, "--until", "attention")
	retryEv := decodeSingleEventOutput(t, retryOut)
	if retryEv.InstanceID != emittedBeforeFail.InstanceID || retryEv.EventID != emittedBeforeFail.EventID {
		t.Fatalf("retry did not replay same (instance_id, event_id): first=%+v retry=%+v", emittedBeforeFail, retryEv)
	}
}

func assertWatchUntilAttentionCancellation(t *testing.T, h *restartableEventHarness, req1ID, cursorPath string) {
	t.Helper()
	// Cancellation while connected before any new attention event returns exit 1 with empty stdout; normal watch still returns exit 0.
	cancelCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	var cancelOut, cancelErr bytes.Buffer
	if code := runRequestWatch(cancelCtx, []string{
		"--endpoint", h.srv.URL,
		"--token-file", h.tokenPath,
		"--request", req1ID,
		"--cursor-file", cursorPath,
		"--until", "attention",
	}, &cancelOut, &cancelErr); code != 1 || cancelOut.Len() != 0 {
		t.Fatalf("expected exit 1 and empty stdout on connected cancel, got code=%d out=%q err=%q", code, cancelOut.String(), cancelErr.String())
	}

	normalCtx, cancelNormal := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelNormal()
	var normalOut, normalErr bytes.Buffer
	if code := runRequestWatch(normalCtx, []string{
		"--endpoint", h.srv.URL,
		"--token-file", h.tokenPath,
		"--request", req1ID,
		"--cursor-file", cursorPath,
	}, &normalOut, &normalErr); code != 0 {
		t.Fatalf("expected normal watch cancel to exit 0, got code=%d err=%q", code, normalErr.String())
	}

	// Cancellation during reconnect while server is down returns exit 1 with empty stdout.
	h.stopStore()
	reconnCtx, cancelReconn := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancelReconn()
	var reconnOut, reconnErr bytes.Buffer
	if code := runRequestWatch(reconnCtx, []string{
		"--endpoint", h.srv.URL,
		"--token-file", h.tokenPath,
		"--request", req1ID,
		"--cursor-file", cursorPath,
		"--until", "attention",
	}, &reconnOut, &reconnErr); code != 1 || reconnOut.Len() != 0 {
		t.Fatalf("expected exit 1 and empty stdout on reconnect cancel, got code=%d out=%q err=%q", code, reconnOut.String(), reconnErr.String())
	}
}

func startCLIWatchTLSFixture(t *testing.T, ownerDir, database string, handler http.HandlerFunc) *http.Server {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	record, cfg, err := local.NewDaemonTLS(listener.Addr().String(), database)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := local.AcquireOwner(ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.PublishDaemonRecord(ownerDir, lock, record); err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	_ = lock.Close()
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(tls.NewListener(listener, cfg)) }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("stop watch TLS fixture: %v", err)
		}
	})
	return srv
}

func TestRequestsWatchCLIExitsResetRequiredOnDatabaseAndPortChange(t *testing.T) {
	t.Setenv("ARTEL_ENDPOINT", "")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	ownerDir := filepath.Join(t.TempDir(), "owner")
	prevDiscover := discoverDaemon
	discoverDaemon = func(endpoint string) (local.DaemonConnection, error) {
		return local.DiscoverDaemonIn(endpoint, ownerDir)
	}
	t.Cleanup(func() { discoverDaemon = prevDiscover })

	tokenPath := filepath.Join(t.TempDir(), "private", "owner.token")
	token, err := local.InitToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	db1 := uuid.NewV4().String()
	db2 := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	ev1 := domain.RequestEvent{
		InstanceID:  db1,
		EventID:     uuid.NewV4().String(),
		Seq:         1,
		Kind:        domain.RequestEventCardDone,
		RequestID:   reqID,
		ProjectID:   uuid.NewV4().String(),
		CardID:      uuid.NewV4().String(),
		CardVersion: 1,
		Revision:    strings.Repeat("a", 40),
		OccurredAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	payload, err := json.Marshal(ev1)
	if err != nil {
		t.Fatal(err)
	}

	srv1 := startCLIWatchTLSFixture(t, ownerDir, db1, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", db1)
		_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev1.Seq, ev1.Kind, payload)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	cursorPath := filepath.Join(t.TempDir(), "watch-priv", "cursor.json")
	pr, pw := io.Pipe()
	watchCtx, cancelWatch := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelWatch()
	var watchErr bytes.Buffer
	watchDone := make(chan int, 1)
	go func() {
		defer func() { _ = pw.Close() }()
		watchDone <- runRequestWatch(watchCtx, []string{
			"--token-file", tokenPath,
			"--request", reqID,
			"--cursor-file", cursorPath,
		}, pw, &watchErr)
	}()

	reader := bufio.NewScanner(pr)
	got := readCLIEventLine(t, reader)
	if got.EventID != ev1.EventID || got.InstanceID != db1 {
		t.Fatalf("unexpected first event: %+v", got)
	}
	if err := srv1.Close(); err != nil {
		t.Fatal(err)
	}

	// Replacement daemon uses a new ephemeral port AND a new database UUID.
	var foreignRequests atomic.Int64
	startCLIWatchTLSFixture(t, ownerDir, db2, func(w http.ResponseWriter, _ *http.Request) {
		foreignRequests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	})

	select {
	case code := <-watchDone:
		if code != 1 {
			t.Fatalf("expected exit 1 on DB+port change, got %d (stderr=%q)", code, watchErr.String())
		}
		if !strings.Contains(watchErr.String(), "event stream reset required") {
			t.Fatalf("expected reset required diagnostic, got %q", watchErr.String())
		}
	case <-watchCtx.Done():
		t.Fatal("requests watch did not exit on simultaneous database and port change")
	}
	_ = pr.Close()
	if foreignRequests.Load() != 0 {
		t.Fatalf("requests watch contacted foreign database listener %d times", foreignRequests.Load())
	}
	saved, exists, err := requestevents.LoadCursor(cursorPath)
	if err != nil || !exists || saved.InstanceID != db1 || saved.LastSeq != 1 || saved.LastEventID != ev1.EventID {
		t.Fatalf("cursor mutated on reset_required: exists=%v err=%v cursor=%+v", exists, err, saved)
	}
	cursorLock, err := local.AcquireFileLock(cursorPath)
	if err != nil {
		t.Fatalf("cursor lock still held after requests watch exit: %v", err)
	}
	if err := cursorLock.Close(); err != nil {
		t.Fatal(err)
	}
}

func createProjectAndStartReqForWatch(t *testing.T, h *restartableEventHarness, name, goal string) (projID, reqID string) {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)
	projRes, err := app.New(h.store).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &name, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal([]byte(h.callCLI(0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--goal", goal)), &req); err != nil {
		t.Fatal(err)
	}
	coord := filepath.Join(filepath.Dir(h.tokenPath), name+".grant")
	h.callCLI(0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--participant", "coordinator", "--output", coord)
	_ = decodeCLIRequest(t, h.callCLI(0, "start", "--endpoint", h.srv.URL, "--agent-file", coord))
	return proj.ID, req.ID
}

func emitACPBlockOnStore(t *testing.T, s *store.Store, projectID, reason string) {
	t.Helper()
	a, err := s.ClaimACP(t.Context(), projectID)
	if err != nil || a == nil {
		t.Fatalf("ClaimACP(%s): %+v %v", projectID, a, err)
	}
	if err := s.FinishACP(t.Context(), a, reason); err != nil {
		t.Fatalf("FinishACP(%s): %v", projectID, err)
	}
}

func resumeAndReblockOffline(t *testing.T, h *restartableEventHarness, projA, reqA string) {
	t.Helper()
	h.stopStore()
	offlineStore, err := store.Open(t.Context(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := offlineStore.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqA, Actor: domain.RequestOwner, Action: "message",
	}, uuid.NewV4().String(), store.RequestInput{Recipient: domain.Coordinator, Text: "addressed resume"}); err != nil {
		t.Fatal(err)
	}
	emitACPBlockOnStore(t, offlineStore, projA, "radzu stall 2 after resume")
	if err := offlineStore.Close(); err != nil {
		t.Fatal(err)
	}
	h.startStore()
}

func assertConsumerDedupReplayFromZero(t *testing.T, h *restartableEventHarness, wantFirstID, wantSecondID string) {
	t.Helper()
	pr, pw := io.Pipe()
	watchCtx, cancelWatch := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelWatch()
	var watchErr bytes.Buffer
	watchDone := make(chan int, 1)
	go func() {
		defer func() { _ = pw.Close() }()
		watchDone <- runRequestWatch(watchCtx, []string{
			"--endpoint", h.srv.URL,
			"--token-file", h.tokenPath,
			"--kind", domain.RequestEventWorkBlocked,
			"--consumer", "leadmes",
			"--after", "0",
		}, pw, &watchErr)
	}()
	reader := bufio.NewScanner(pr)
	replay1 := readCLIEventLine(t, reader)
	replay2 := readCLIEventLine(t, reader)
	if replay1.EventID != wantFirstID || replay2.EventID != wantSecondID {
		t.Fatalf("consumer dedup replay got [%+v, %+v], want [%s, %s]", replay1, replay2, wantFirstID, wantSecondID)
	}
	cancelWatch()
	if code := <-watchDone; code != 0 {
		t.Fatalf("replay watch exited with %d stderr=%q", code, watchErr.String())
	}
	_ = pr.Close()
}

func TestRequestEventDeliveryWatchReconnectParallelProjectsAndReblock(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newRestartableEventHarness(t)
	projA, reqA := createProjectAndStartReqForWatch(t, h, "radzu", "Radzu #87")
	projB, reqB := createProjectAndStartReqForWatch(t, h, "inspect", "Inspect #88")

	// Emit non-block events on Project A so --kind work_blocked filtering is exercised.
	coordA := filepath.Join(filepath.Dir(h.tokenPath), "radzu.grant")
	var dec domain.RequestDecision
	if err := json.Unmarshal([]byte(h.callCLI(0, "ask", "--endpoint", h.srv.URL, "--agent-file", coordA, "--question", "Ignore?", "--scope", "radzu", "--option", "a", "--option", "b", "--recommendation", "a")), &dec); err != nil {
		t.Fatal(err)
	}
	h.callCLI(0, "answer", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqA, "--decision", dec.ID, "--choice", "a")
	emitACPBlockOnStore(t, h.store, projA, "radzu stall 1")
	emitACPBlockOnStore(t, h.store, projB, "inspect stall 1")

	cursorPath := filepath.Join(t.TempDir(), "leadmes-priv", "cursor.json")
	pr, pw := io.Pipe()
	watchCtx, cancelWatch := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelWatch()
	var watchErr bytes.Buffer
	watchDone := make(chan int, 1)
	go func() {
		defer func() { _ = pw.Close() }()
		watchDone <- runRequestWatch(watchCtx, []string{
			"--endpoint", h.srv.URL,
			"--token-file", h.tokenPath,
			"--kind", domain.RequestEventWorkBlocked,
			"--consumer", "leadmes",
			"--cursor-file", cursorPath,
		}, pw, &watchErr)
	}()

	reader := bufio.NewScanner(pr)
	evA1 := readCLIEventLine(t, reader)
	evB1 := readCLIEventLine(t, reader)
	if evA1.Kind != domain.RequestEventWorkBlocked || evA1.ProjectID != projA || evA1.RequestID != reqA ||
		evB1.Kind != domain.RequestEventWorkBlocked || evB1.ProjectID != projB || evB1.RequestID != reqB {
		t.Fatalf("unexpected initial parallel work_blocked events: %+v, %+v", evA1, evB1)
	}

	// Confirm ONLY Project A delivery via CLI; reconciliation query leaves ONLY Project B unconfirmed.
	confOut := h.callCLI(0, "confirm-event-delivery",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--event", evA1.EventID, "--consumer", "leadmes", "--instance-id", evA1.InstanceID, "--delivery-ref", "tg:chat:101")
	var conf domain.EventDeliveryConfirmation
	if err := json.Unmarshal([]byte(confOut), &conf); err != nil || conf.AlreadyConfirmed || conf.Delivery.DeliveryState != domain.EventDeliveryStateConfirmed {
		t.Fatalf("unexpected confirm-event-delivery output: %s (%v)", confOut, err)
	}
	unconfOut := h.callCLI(0, "event-deliveries",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--consumer", "leadmes", "--kind", domain.RequestEventWorkBlocked, "--state", domain.EventDeliveryStateUnconfirmed)
	var unconfPage store.RequestEventDeliveryPage
	if err := json.Unmarshal([]byte(unconfOut), &unconfPage); err != nil || len(unconfPage.Deliveries) != 1 || unconfPage.Deliveries[0].EventID != evB1.EventID {
		t.Fatalf("expected only projB unconfirmed, got %s (%v)", unconfOut, err)
	}

	// Restart daemon while Project A resumes and blocks AGAIN -> live watcher reconnects and emits evA2.
	resumeAndReblockOffline(t, h, projA, reqA)
	evA2 := readCLIEventLine(t, reader)
	if evA2.Kind != domain.RequestEventWorkBlocked || evA2.ProjectID != projA || evA2.RequestID != reqA || evA2.EventID == evA1.EventID || evA2.Seq <= evB1.Seq {
		t.Fatalf("expected distinct re-block event after reconnect, got %+v (first=%+v)", evA2, evA1)
	}
	cancelWatch()
	if code := <-watchDone; code != 0 {
		t.Fatalf("watch exited with %d stderr=%q", code, watchErr.String())
	}
	_ = pr.Close()

	assertConsumerDedupReplayFromZero(t, h, evB1.EventID, evA2.EventID)
}
