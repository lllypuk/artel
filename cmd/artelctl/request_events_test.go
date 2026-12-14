package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"uuid"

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
	h.srv.Start()
	h.host = strings.TrimPrefix(h.srv.URL, "http://")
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
	if err := json.Unmarshal([]byte(h.callCLI(0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--goal", "Primary")), &req1); err != nil {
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
	h.callCLI(0, "move", "--endpoint", h.srv.URL, "--agent-file", coord1, "--card", card1.ID, "--state", "done", "--expected-version", "3", "--reason", "SECRET_REASON")

	// Emit unrelated req2 event.
	h.callCLI(0, "ask", "--endpoint", h.srv.URL, "--agent-file", coord2, "--question", "Ignore?", "--scope", "req2", "--option", "yes", "--option", "no", "--recommendation", "yes")

	// Setting ARTEL_REQUEST_CREDENTIAL_FILE must not interfere with owner-only events/watch.
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", coord1)

	// Verify `requests events` replay filters to req1 and hides sensitive text.
	eventsOut := h.callCLI(0, "events", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req1.ID)
	if strings.Contains(eventsOut, "SECRET_REASON") {
		t.Fatalf("events leaked reason text: %s", eventsOut)
	}
	var page store.RequestEventPage
	if err := json.Unmarshal([]byte(eventsOut), &page); err != nil || len(page.Events) != 1 || page.Events[0].Kind != domain.RequestEventCardDone {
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
	ev1 := readCLIEventLine(t, reader)
	if ev1.Kind != domain.RequestEventCardDone || ev1.RequestID != req1ID {
		t.Fatalf("expected card_done for req1, got %+v", ev1)
	}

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

	// Close req1 while connected -> request_completed.
	h.callCLI(0, "close", "--endpoint", h.srv.URL, "--agent-file", coord1, "--revision", rev1, "--verification", "verified", "--summary", "closed req1")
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
