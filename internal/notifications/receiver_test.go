package notifications

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	_ "modernc.org/sqlite"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

type recordedSend struct {
	SessionID string
	Message   string
}

type fakeSender struct {
	mu      sync.Mutex
	client  string
	calls   []recordedSend
	handler func(sessionID, message string, callNum int) SendResult
}

func (f *fakeSender) Client() string {
	if f.client != "" {
		return f.client
	}
	return domain.NotificationClientAgterm
}

func (f *fakeSender) Send(_ context.Context, sessionID, message string) SendResult {
	f.mu.Lock()
	f.calls = append(f.calls, recordedSend{SessionID: sessionID, Message: message})
	n := len(f.calls)
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(sessionID, message, n)
	}
	return SendResult{Outcome: domain.NotificationAttemptQueued}
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeSender) sessionCalls(sessionID string) []recordedSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedSend
	for _, c := range f.calls {
		if c.SessionID == sessionID {
			out = append(out, c)
		}
	}
	return out
}

type testNotifHarness struct {
	t       *testing.T
	dbPath  string
	token   string
	srv     *httptest.Server
	host    string
	mu      sync.Mutex
	down    bool
	hook    func(w http.ResponseWriter, r *http.Request, next http.Handler) bool
	cancel  context.CancelFunc
	store   *store.Store
	handler http.Handler
}

func newTestNotifHarness(t *testing.T) *testNotifHarness {
	t.Helper()
	root := t.TempDir()
	priv := filepath.Join(root, "priv")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	token, err := local.InitToken(filepath.Join(priv, "owner.token"))
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	h := &testNotifHarness{
		t:      t,
		dbPath: filepath.Join(dataDir, "artel.sqlite"),
		token:  token,
	}
	h.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		down := h.down
		handler := h.handler
		hook := h.hook
		h.mu.Unlock()
		if down || handler == nil {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		if hook != nil && hook(w, r, handler) {
			return
		}
		handler.ServeHTTP(w, r)
	}))
	localtest.Start(t, h.srv)
	h.host = strings.TrimPrefix(h.srv.URL, "https://")
	h.start()
	t.Cleanup(func() {
		h.stop()
		h.srv.Close()
	})
	return h
}

func (h *testNotifHarness) start() {
	h.t.Helper()
	s, err := store.Open(h.t.Context(), h.dbPath)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := s.RecoverACP(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(h.t.Context())
	handler := api.Protect(h.token, h.host, api.New(ctx, s))
	h.mu.Lock()
	h.store = s
	h.cancel = cancel
	h.handler = handler
	h.down = false
	h.mu.Unlock()
}

func (h *testNotifHarness) stop() {
	h.mu.Lock()
	h.down = true
	cancel := h.cancel
	s := h.store
	h.cancel = nil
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

func (h *testNotifHarness) client() *Client {
	h.t.Helper()
	c, err := NewClient(localtest.Daemon(h.t, h.srv.URL), h.token)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(c.Close)
	return c
}

func (h *testNotifHarness) eventClient() *requestevents.Client {
	h.t.Helper()
	c, err := requestevents.NewClient(localtest.Daemon(h.t, h.srv.URL), h.token)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(c.Close)
	return c
}

func initTempGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		// #nosec G204 -- Test-only git fixture command in t.TempDir().
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "init")
}

func createTestProject(t *testing.T, s *store.Store) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	initTempGitRepo(t, repo)
	name := "NotifProj"
	res, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     &name,
		RootPath: &repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	var p domain.Project
	if err := json.Unmarshal(res.Body, &p); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func createStartedTestRequest(t *testing.T, s *store.Store, projID, goal string) domain.Request {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action: "create",
		Actor:  domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:       projID,
		Goal:            goal,
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action:    "start",
		Actor:     domain.Coordinator,
		RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	return req
}

func askTestDecision(t *testing.T, s *store.Store, reqID, question string) domain.RequestDecision {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action:    "ask",
		Actor:     domain.Coordinator,
		RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Question:       question,
		Scope:          "API",
		Options:        []string{"yes", "no"},
		Recommendation: "yes",
	})
	if err != nil {
		t.Fatal(err)
	}
	var dec domain.RequestDecision
	if err := json.Unmarshal(res.Body, &dec); err != nil {
		t.Fatal(err)
	}
	return dec
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestReceiverLiveLateBindingFilterAndConfirm(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req1 := createStartedTestRequest(t, h.store, projID, "Req 1")
	req2 := createStartedTestRequest(t, h.store, projID, "Req 2")
	client := h.client()

	sess1 := uuid.NewV4().String()
	sess2 := uuid.NewV4().String()
	if _, err := client.PutBinding(t.Context(), req1.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sess1,
	}); err != nil {
		t.Fatal(err)
	}

	// On req2, ask decAnswered + decOpen BEFORE late binding, answer decAnswered.
	decAnswered := askTestDecision(t, h.store, req2.ID, "Already answered?")
	if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
		Action: "answer", Actor: domain.RequestOwner, RequestID: req2.ID, DecisionID: decAnswered.ID,
	}, uuid.NewV4().String(), store.RequestInput{Choice: "yes"}); err != nil {
		t.Fatal(err)
	}
	decOpen := askTestDecision(t, h.store, req2.ID, "Open late question?")

	var events []ReceiverEvent
	var evMu sync.Mutex
	sender := &fakeSender{}
	connected := make(chan struct{}, 1)

	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RequestID:     req1.ID, // Filtered strictly to req1 first.
		ReceiverID:    "test-recv-1",
		RetryInterval: 50 * time.Millisecond,
		BackoffMin:    20 * time.Millisecond,
		BackoffMax:    100 * time.Millisecond,
		OnConnect: func(string) {
			select {
			case connected <- struct{}{}:
			default:
			}
		},
		OnEvent: func(ev ReceiverEvent) error {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()
	<-connected

	// Emit dec1 on req1 and late-bind req2; receiver filtered to req1 must deliver only dec1.
	dec1 := askTestDecision(t, h.store, req1.ID, "Live question?")
	if _, err := client.PutBinding(t.Context(), req2.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sess2,
	}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 5*time.Second, func() bool {
		page, e := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: req1.ID})
		return e == nil && len(page.Notifications) == 1 && page.Notifications[0].State == domain.NotificationStateQueued
	}, "req1 live delivery")
	if len(sender.sessionCalls(sess2)) != 0 {
		t.Fatalf("filtered receiver delivered req2 notification: %+v", sender.sessionCalls(sess2))
	}

	// Verify queued is NOT confirmed automatically; confirm explicitly.
	page1, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: req1.ID})
	if err != nil || len(page1.Notifications) != 1 || page1.Notifications[0].State != domain.NotificationStateQueued {
		t.Fatalf("expected single queued notification, got %+v err=%v", page1, err)
	}
	if page1.Notifications[0].ConfirmedAt != nil {
		t.Fatal("queued notification unexpectedly confirmed")
	}
	sent1 := sender.sessionCalls(sess1)[0].Message
	wantSig1 := "artel:decision_requested:" + page1.Notifications[0].ID
	if sent1 != wantSig1 || strings.Contains(sent1, dec1.Question) {
		t.Fatalf("unexpected sent signal=%q want=%q (question=%q)", sent1, wantSig1, dec1.Question)
	}
	confirmed, err := client.ConfirmNotification(t.Context(), page1.Notifications[0].ID, uuid.NewV4().String(), page1.Notifications[0].Version)
	if err != nil || confirmed.State != domain.NotificationStateConfirmed || confirmed.ConfirmedAt == nil {
		t.Fatalf("explicit confirm failed: %+v err=%v", confirmed, err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver 1 exit: %v", err)
	}

	// Start an unfiltered receiver to verify late-bound req2 picks up ONLY decOpen (not decAnswered).
	assertUnfilteredLateBinding(t, h, client, req2.ID, sess2, decOpen, decAnswered)
}

func assertUnfilteredLateBinding(t *testing.T, h *testNotifHarness, client *Client, req2ID, sess2 string, decOpen, decAnswered domain.RequestDecision) {
	t.Helper()
	sender2 := &fakeSender{}
	rec2, err := NewReceiver(client, h.eventClient(), sender2, ReceiverOptions{
		RetryInterval: 50 * time.Millisecond,
		BackoffMin:    20 * time.Millisecond,
		BackoffMax:    100 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	done2 := make(chan error, 1)
	go func() { done2 <- rec2.Run(ctx2) }()

	waitUntil(t, 5*time.Second, func() bool { return len(sender2.sessionCalls(sess2)) == 1 }, "req2 late binding delivery")
	page2, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: req2ID})
	if err != nil || len(page2.Notifications) != 1 || page2.Notifications[0].DecisionID != decOpen.ID {
		t.Fatalf("unexpected req2 notifications: %+v err=%v", page2, err)
	}
	sent2 := sender2.sessionCalls(sess2)[0].Message
	wantSig2 := "artel:decision_requested:" + page2.Notifications[0].ID
	if sent2 != wantSig2 {
		t.Fatalf("unexpected late signal=%q want=%q", sent2, wantSig2)
	}
	if strings.Contains(sent2, decOpen.Question) || strings.Contains(sent2, decAnswered.Question) {
		t.Fatalf("late signal leaked sensitive question text: %q", sent2)
	}

	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("receiver 2 exit: %v", err)
	}
}

func TestReceiverUnavailableSessionDoesNotBlockHealthyAndRetries(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	reqA := createStartedTestRequest(t, h.store, projID, "Req A")
	reqB := createStartedTestRequest(t, h.store, projID, "Req B")
	client := h.client()

	sessBusy := uuid.NewV4().String()
	sessHealthy := uuid.NewV4().String()
	if _, err := client.PutBinding(t.Context(), reqA.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessBusy,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PutBinding(t.Context(), reqB.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessHealthy,
	}); err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, reqA.ID, "Question A")
	askTestDecision(t, h.store, reqB.ID, "Question B")

	var busyGateMu sync.Mutex
	allowBusy := false
	busyStarted := make(chan struct{})
	var busyStartedOnce sync.Once
	releaseBusy := make(chan struct{})
	var releaseBusyOnce sync.Once
	closeBusy := func() { releaseBusyOnce.Do(func() { close(releaseBusy) }) }
	t.Cleanup(closeBusy)

	sender := &fakeSender{
		handler: func(sessionID, _ string, _ int) SendResult {
			if sessionID == sessHealthy {
				return SendResult{Outcome: domain.NotificationAttemptQueued}
			}
			busyStartedOnce.Do(func() {
				close(busyStarted)
				<-releaseBusy
			})
			busyGateMu.Lock()
			ok := allowBusy
			busyGateMu.Unlock()
			if !ok {
				return SendResult{
					Outcome:       domain.NotificationAttemptRetryableFailure,
					FailureReason: domain.NotificationFailureSessionBusy,
				}
			}
			return SendResult{Outcome: domain.NotificationAttemptQueued}
		},
	}

	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 40 * time.Millisecond,
		BackoffMin:    30 * time.Millisecond,
		BackoffMax:    80 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	// Healthy session B must deliver to queued BEFORE busy session A finishes its blocked send.
	<-busyStarted
	waitUntil(t, 5*time.Second, func() bool {
		page, e := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqB.ID})
		return e == nil && len(page.Notifications) == 1 && page.Notifications[0].State == domain.NotificationStateQueued
	}, "healthy session queued while busy session blocked")

	closeBusy()
	waitUntil(t, 5*time.Second, func() bool { return len(sender.sessionCalls(sessBusy)) >= 1 }, "busy session failed at least once")

	busyGateMu.Lock()
	allowBusy = true
	busyGateMu.Unlock()

	waitUntil(t, 5*time.Second, func() bool {
		page, e := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqA.ID})
		return e == nil && len(page.Notifications) == 1 && page.Notifications[0].State == domain.NotificationStateQueued
	}, "busy session recovered and queued")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func TestReceiverPreExecAnsweredDecisionSkipsClient(t *testing.T) {
	t.Run("direct", func(t *testing.T) { checkAnsweredDecision(t, false) })
	t.Run("lost_claim_response", func(t *testing.T) { checkAnsweredDecision(t, true) })
}

func checkAnsweredDecision(t *testing.T, loseReceipt bool) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req := createStartedTestRequest(t, h.store, projID, "Req PreExec")
	client := h.client()

	sessID := uuid.NewV4().String()
	if _, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	}); err != nil {
		t.Fatal(err)
	}
	dec := askTestDecision(t, h.store, req.ID, "Race answer?")

	// Answer after the claim commits, before the receiver gets its receipt.
	var firstClaim atomic.Bool
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/claim") || firstClaim.Swap(true) {
			return false
		}
		recorder := httptest.NewRecorder()
		next.ServeHTTP(recorder, r)
		if _, err := h.store.MutateRequest(r.Context(), store.RequestTarget{
			Action: "answer", Actor: domain.RequestOwner, RequestID: req.ID, DecisionID: dec.ID,
		}, uuid.NewV4().String(), store.RequestInput{Choice: "yes"}); err != nil {
			t.Errorf("answer decision: %v", err)
		}
		if loseReceipt {
			http.Error(w, "lost claim response", http.StatusBadGateway)
		} else {
			w.WriteHeader(recorder.Code)
			_, _ = w.Write(recorder.Body.Bytes())
		}
		return true
	}
	h.mu.Unlock()

	sender := &fakeSender{}
	var sawSupersededStale sync.WaitGroup
	sawSupersededStale.Add(1)
	var staleOnce sync.Once
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 50 * time.Millisecond,
		BackoffMin:    20 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			if ev.Type == "superseded_stale" {
				staleOnce.Do(sawSupersededStale.Done)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	waitDone := make(chan struct{})
	go func() { sawSupersededStale.Wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for superseded_stale event")
	}

	if sender.count() != 0 {
		t.Fatalf("expected 0 sender calls for decision answered after claim, got %d", sender.count())
	}
	page, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: req.ID})
	if err != nil || len(page.Notifications) != 1 || page.Notifications[0].State != domain.NotificationStateSuperseded {
		t.Fatalf("expected superseded notification, got %+v err=%v", page, err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func TestReceiverLostAttemptResponseRebindRecoveryAndRestart(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	reqLost := createStartedTestRequest(t, h.store, projID, "Req Lost")
	reqUnknown := createStartedTestRequest(t, h.store, projID, "Req Unknown")
	client := h.client()

	sessLost := uuid.NewV4().String()
	sessOld := uuid.NewV4().String()
	sessNew := uuid.NewV4().String()
	if _, err := client.PutBinding(t.Context(), reqLost.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessLost,
	}); err != nil {
		t.Fatal(err)
	}
	bOld, err := client.PutBinding(t.Context(), reqUnknown.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessOld,
	})
	if err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, reqLost.ID, "Lost response question")
	askTestDecision(t, h.store, reqUnknown.ID, "Timeout question")

	// Lose both receipts, first before sending, then after sending.
	lostPage, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqLost.ID})
	if err != nil || len(lostPage.Notifications) != 1 {
		t.Fatalf("expected 1 notification for reqLost, got %+v err=%v", lostPage, err)
	}
	checkReceipts := installLostReceiptHook(h, lostPage.Notifications[0].ID)

	sender := &fakeSender{
		handler: func(sessionID, _ string, _ int) SendResult {
			if sessionID == sessOld {
				return SendResult{
					Outcome:       domain.NotificationAttemptUnknown,
					UnknownReason: domain.NotificationUnknownTimeout,
				}
			}
			return SendResult{Outcome: domain.NotificationAttemptQueued}
		},
	}

	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 40 * time.Millisecond,
		BackoffMin:    20 * time.Millisecond,
		BackoffMax:    80 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	// Both notifications reach their expected terminal/wait states; sessLost runs sender ONCE.
	waitUntil(t, 5*time.Second, func() bool {
		p1, e1 := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqLost.ID})
		p2, e2 := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqUnknown.ID})
		return e1 == nil && e2 == nil &&
			len(p1.Notifications) == 1 && p1.Notifications[0].State == domain.NotificationStateQueued &&
			len(p2.Notifications) == 1 && p2.Notifications[0].State == domain.NotificationStateUnknown
	}, "lost report recovered and unknown entered unknown state")

	// Wait a couple extra ticks to prove unknown is NEVER blindly retried.
	time.Sleep(150 * time.Millisecond)
	if len(sender.sessionCalls(sessLost)) != 1 {
		t.Fatalf("expected exactly 1 sender call for sessLost across lost report, got %d", len(sender.sessionCalls(sessLost)))
	}
	if len(sender.sessionCalls(sessOld)) != 1 {
		t.Fatalf("expected exactly 1 sender call for unknown sessOld (no blind retry), got %d", len(sender.sessionCalls(sessOld)))
	}

	checkReceipts(t)

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver 1 exit: %v", err)
	}

	assertRebindRecoveryAndRestart(t, h, client, reqLost.ID, reqUnknown.ID, bOld.Version, sessNew)
}

func installLostReceiptHook(h *testNotifHarness, notifID string) func(*testing.T) {
	prefix := "/acp/v1/notifications/" + notifID
	keys := make(map[string][]string)
	var keysMu sync.Mutex
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if r.Method != http.MethodPost || (r.URL.Path != prefix+"/claim" && !strings.HasPrefix(r.URL.Path, prefix+"/attempts/")) {
			return false
		}
		keysMu.Lock()
		keys[r.URL.Path] = append(keys[r.URL.Path], r.Header.Get("Idempotency-Key"))
		first := len(keys[r.URL.Path]) == 1
		keysMu.Unlock()
		if !first {
			return false
		}
		next.ServeHTTP(httptest.NewRecorder(), r)
		http.Error(w, "lost response after commit", http.StatusBadGateway)
		return true
	}
	h.mu.Unlock()
	return func(t *testing.T) {
		t.Helper()
		keysMu.Lock()
		defer keysMu.Unlock()
		if len(keys) != 2 {
			t.Fatalf("expected one claim and one attempt path, got %v", keys)
		}
		for path, calls := range keys {
			if len(calls) != 2 || calls[0] == "" || calls[0] != calls[1] {
				t.Fatalf("expected one replay with the same idempotency key for %s, got %v", path, calls)
			}
		}
	}
}

func assertRebindRecoveryAndRestart(t *testing.T, h *testNotifHarness, client *Client, reqLostID, reqUnknownID string, bOldVer int64, sessNew string) {
	t.Helper()
	// Rebind reqUnknown to sessNew while old notification remains unknown on revoked bOld.
	if _, err := client.PutBinding(t.Context(), reqUnknownID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client:          domain.NotificationClientAgterm,
		SessionID:       sessNew,
		ExpectedVersion: &bOldVer,
	}); err != nil {
		t.Fatal(err)
	}

	// Also leave a stuck delivering notification in reqLost's store before daemon restart.
	decStuck := askTestDecision(t, h.store, reqLostID, "Stuck across restart")
	pageStuck, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqLostID, State: domain.NotificationStatePending})
	if err != nil || len(pageStuck.Notifications) != 1 || pageStuck.Notifications[0].DecisionID != decStuck.ID {
		t.Fatalf("expected pending notification for decStuck, got %+v err=%v", pageStuck, err)
	}
	stuck := pageStuck.Notifications[0]
	if _, err := client.ClaimNotification(t.Context(), stuck.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: stuck.Version, BindingID: stuck.BindingID, SessionID: stuck.SessionID,
	}); err != nil {
		t.Fatal(err)
	}

	// Restart daemon: RecoverNotifications reconciles stuck delivering -> unknown (daemon_restart).
	h.stop()
	h.start()

	var rec2Mu sync.Mutex
	var recoveryEvents []ReceiverEvent
	sender2 := &fakeSender{}
	rec2, err := NewReceiver(client, h.eventClient(), sender2, ReceiverOptions{
		RetryInterval: 40 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			rec2Mu.Lock()
			if ev.Type == "recovery_required" {
				recoveryEvents = append(recoveryEvents, ev)
			}
			rec2Mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	done2 := make(chan error, 1)
	go func() { done2 <- rec2.Run(ctx2) }()

	waitUntil(t, 5*time.Second, func() bool {
		rec2Mu.Lock()
		defer rec2Mu.Unlock()
		return len(recoveryEvents) >= 2
	}, "recovery_required events for old-binding unknown and daemon_restart")

	rec2Mu.Lock()
	assertRestartRecoveryGuidance(t, recoveryEvents)
	rec2Mu.Unlock()

	if sender2.count() != 0 {
		t.Fatalf("expected 0 blind sender calls on unknown/daemon_restart, got %d", sender2.count())
	}

	// Verify old-binding unknown resolves to one pending replacement on sessNew.
	pOldUnk, err := client.ListNotifications(t.Context(), store.NotificationQuery{
		RequestID: reqUnknownID, State: domain.NotificationStateUnknown,
	})
	if err != nil || len(pOldUnk.Notifications) != 1 {
		t.Fatalf("expected old unknown notification, got %+v err=%v", pOldUnk, err)
	}
	oldUnk := pOldUnk.Notifications[0]
	if _, err := client.ResolveNotification(t.Context(), oldUnk.ID, uuid.NewV4().String(), store.ResolveNotificationInput{
		Action: domain.NotificationResolvePending, ExpectedVersion: oldUnk.Version,
	}); err != nil {
		t.Fatalf("resolve old unknown to pending replacement failed: %v", err)
	}

	waitUntil(t, 5*time.Second, func() bool { return len(sender2.sessionCalls(sessNew)) == 1 }, "replacement delivered once to sessNew")

	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("receiver 2 exit: %v", err)
	}
}

func assertRestartRecoveryGuidance(t *testing.T, events []ReceiverEvent) {
	t.Helper()
	sawDaemonRestart := false
	for _, ev := range events {
		if ev.Recovery == nil || len(ev.Recovery.Steps) < 2 {
			t.Fatalf("missing recovery guide steps on event: %+v", ev)
		}
		if ev.UnknownReason == domain.NotificationUnknownDaemonRestart {
			sawDaemonRestart = true
		}
		if !strings.Contains(ev.Recovery.Warning, "agtermctl notify child") || !strings.Contains(ev.Recovery.Warning, "exited") {
			t.Fatalf("unknown recovery warning must require checking process exit first: %s", ev.Recovery.Warning)
		}
		if !strings.Contains(ev.Recovery.Steps[1], "agtermctl notify child have exited") ||
			!strings.Contains(ev.Recovery.Steps[2], "agtermctl notify child have exited") {
			t.Fatalf("both pending recovery paths must require confirming process exit first: %+v", ev.Recovery.Steps)
		}
	}
	if !sawDaemonRestart {
		t.Fatalf("expected daemon_restart recovery_required event, got %+v", events)
	}
}

func TestReceiverSurfacesLiveStuckDeliveringBeforeRestart(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req := createStartedTestRequest(t, h.store, projID, "Req Stuck Delivering")
	client := h.client()

	sessID := uuid.NewV4().String()
	if _, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	}); err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, req.ID, "Orphaned delivering")
	page, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: req.ID})
	if err != nil || len(page.Notifications) != 1 {
		t.Fatal(err)
	}
	n := page.Notifications[0]
	if _, err := client.ClaimNotification(t.Context(), n.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: n.Version, BindingID: n.BindingID, SessionID: n.SessionID, ReceiverID: "dead-receiver",
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got []ReceiverEvent
	sender := &fakeSender{}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 40 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			if ev.Type == "recovery_required" {
				mu.Lock()
				got = append(got, ev)
				mu.Unlock()
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 1
	}, "recovery_required for stuck delivering")

	mu.Lock()
	ev := got[0]
	mu.Unlock()
	if ev.State != domain.NotificationStateDelivering || ev.Recovery == nil || len(ev.Recovery.Steps) < 3 {
		t.Fatalf("unexpected delivering recovery event: %+v", ev)
	}
	if ev.Recovery.Reason != "in_flight_attempt" || strings.Contains(strings.ToLower(ev.Message), "stuck") ||
		strings.Contains(strings.ToLower(ev.Recovery.Reason), "stuck") {
		t.Fatalf("delivering recovery should not claim attempt is stuck: reason=%q msg=%q", ev.Recovery.Reason, ev.Message)
	}
	if !strings.Contains(ev.Recovery.Warning, "does NOT stop") ||
		!strings.Contains(ev.Recovery.Steps[0], "exited") ||
		!strings.Contains(ev.Recovery.Steps[1], "--action unknown") ||
		!strings.Contains(ev.Recovery.Steps[2], "pending") {
		t.Fatalf("delivering recovery guidance missing safety checks: %+v", ev.Recovery)
	}
	if sender.count() != 0 {
		t.Fatalf("expected 0 sends for in-flight delivering, got %d", sender.count())
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func TestReceiverWaitsForSSEValidationAndDetectsInstanceSwap(t *testing.T) {
	t.Run("delayed_sse_reset_prevents_initial_claim", assertDelayedSSEResetPreventsClaim)
	t.Run("daemon_db_replacement_aborts_reconcile", assertDaemonDBReplacementAbortsReconcile)
}

func assertDelayedSSEResetPreventsClaim(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req := createStartedTestRequest(t, h.store, projID, "SSE Validation Gate")
	client := h.client()

	sessID := uuid.NewV4().String()
	if _, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	}); err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, req.ID, "Should not claim before SSE connects?")

	privDir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cursorFile := filepath.Join(privDir, "foreign.cursor.json")
	if err := requestevents.SaveCursor(cursorFile, requestevents.CursorState{
		Version:    1,
		InstanceID: uuid.NewV4().String(),
		RequestID:  req.ID,
		LastSeq:    0,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}

	var claimHits atomic.Int64
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if strings.HasSuffix(r.URL.Path, "/acp/v1/stream") {
			time.Sleep(120 * time.Millisecond)
		}
		if strings.HasSuffix(r.URL.Path, "/claim") {
			claimHits.Add(1)
		}
		next.ServeHTTP(w, r)
		return true
	}
	h.mu.Unlock()

	sender := &fakeSender{}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RequestID:     req.ID,
		CursorFile:    cursorFile,
		RetryInterval: 25 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	err = rec.Run(t.Context())
	if !errors.Is(err, requestevents.ErrResetRequired) {
		t.Fatalf("expected ErrResetRequired from delayed SSE mismatch, got %v", err)
	}
	if claimHits.Load() != 0 || sender.count() != 0 {
		t.Fatalf("expected 0 claims and 0 sends before SSE validation, got claims=%d sends=%d", claimHits.Load(), sender.count())
	}
}

func assertDaemonDBReplacementAbortsReconcile(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req := createStartedTestRequest(t, h.store, projID, "Instance Swap Old")
	client := h.client()

	if _, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}

	var claimHits atomic.Int64
	connected := make(chan struct{}, 1)
	sender := &fakeSender{}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 40 * time.Millisecond,
		OnConnect: func(string) {
			select {
			case connected <- struct{}{}:
			default:
			}
		},
		OnEvent: func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rec.Run(t.Context()) }()
	<-connected

	// Replace DB with a fresh instance while holding /acp/v1/stream open until reset or cleanup.
	h.stop()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(h.dbPath + suffix)
	}
	streamHold := make(chan struct{})
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(streamHold) }) }
	t.Cleanup(releaseStream)
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if strings.HasSuffix(r.URL.Path, "/acp/v1/stream") {
			select {
			case <-streamHold:
			case <-r.Context().Done():
			}
		}
		if strings.HasSuffix(r.URL.Path, "/claim") {
			claimHits.Add(1)
		}
		next.ServeHTTP(w, r)
		return true
	}
	h.mu.Unlock()
	h.start()

	projNew := createTestProject(t, h.store)
	reqNew := createStartedTestRequest(t, h.store, projNew, "Instance Swap New")
	if _, err := client.PutBinding(t.Context(), reqNew.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, reqNew.ID, "Foreign DB item must not claim")

	select {
	case err := <-done:
		releaseStream()
		if !errors.Is(err, requestevents.ErrResetRequired) {
			t.Fatalf("expected ErrResetRequired on DB replacement, got %v", err)
		}
	case <-time.After(5 * time.Second):
		releaseStream()
		t.Fatal("timed out waiting for receiver reset on instance swap")
	}
	if claimHits.Load() != 0 || sender.count() != 0 {
		t.Fatalf("expected 0 claims and 0 sends on swapped DB, got claims=%d sends=%d", claimHits.Load(), sender.count())
	}
}

func TestReceiverPrunesStaleBackoffAndBacksOffPermanentPrepareError(t *testing.T) {
	t.Run("prunes_stale_backoff_after_answer_and_unbind", assertPrunesStaleBackoffAfterAnswerAndUnbind)
	t.Run("permanent_prepare_error_backs_off_without_tight_loop", assertPermanentPrepareErrorBacksOff)
}

func assertPrunesStaleBackoffAfterAnswerAndUnbind(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	reqAns := createStartedTestRequest(t, h.store, projID, "Busy then answered")
	reqUnbind := createStartedTestRequest(t, h.store, projID, "Busy then unbound")
	client := h.client()

	if _, err := client.PutBinding(t.Context(), reqAns.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	bUnbind, err := client.PutBinding(t.Context(), reqUnbind.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	decAns := askTestDecision(t, h.store, reqAns.ID, "Busy Q1")
	askTestDecision(t, h.store, reqUnbind.ID, "Busy Q2")

	var listHits atomic.Int64
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/acp/v1/notifications" {
			listHits.Add(1)
		}
		next.ServeHTTP(w, r)
		return true
	}
	h.mu.Unlock()

	var busyAttempts atomic.Int64
	sender := &fakeSender{
		handler: func(string, string, int) SendResult {
			busyAttempts.Add(1)
			return SendResult{
				Outcome:       domain.NotificationAttemptRetryableFailure,
				FailureReason: domain.NotificationFailureSessionBusy,
			}
		},
	}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 250 * time.Millisecond,
		BackoffMin:    40 * time.Millisecond,
		BackoffMax:    80 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool { return busyAttempts.Load() >= 2 }, "initial busy attempts")
	if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
		Action: "answer", Actor: domain.RequestOwner, RequestID: reqAns.ID, DecisionID: decAns.ID,
	}, uuid.NewV4().String(), store.RequestInput{Choice: "yes"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.DeleteBinding(t.Context(), reqUnbind.ID, uuid.NewV4().String(), &bUnbind.Version); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 5*time.Second, func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return len(rec.backoff) == 0 && rec.activeSlots == 0
	}, "stale backoff entries pruned")

	before := listHits.Load()
	time.Sleep(450 * time.Millisecond)
	delta := listHits.Load() - before
	if delta > 12 {
		t.Fatalf("expected steady RetryInterval polling (~2*3=6 list calls), got %d calls (10ms tight loop regression)", delta)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func assertPermanentPrepareErrorBacksOff(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req := createStartedTestRequest(t, h.store, projID, "Prepare 400")
	client := h.client()

	if _, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, req.ID, "Permanent prepare fail")

	var decisionHits, claimHits, prepareErrs atomic.Int64
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/decisions") {
			decisionHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalid_request","message":"permanent test error"}`))
			return true
		}
		if strings.HasSuffix(r.URL.Path, "/claim") {
			claimHits.Add(1)
		}
		next.ServeHTTP(w, r)
		return true
	}
	h.mu.Unlock()

	sender := &fakeSender{}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 500 * time.Millisecond,
		BackoffMin:    100 * time.Millisecond,
		BackoffMax:    400 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			if ev.Type == "prepare_error" {
				prepareErrs.Add(1)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool { return prepareErrs.Load() >= 1 }, "prepare_error emitted")
	time.Sleep(250 * time.Millisecond)

	if hits := decisionHits.Load(); hits > 4 {
		t.Fatalf("expected exponential backoff on permanent prepare error (<= 4 calls), got %d", hits)
	}
	if claimHits.Load() != 0 || sender.count() != 0 {
		t.Fatalf("expected 0 claims/sends on prepare error, got claims=%d sends=%d", claimHits.Load(), sender.count())
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func seedLargeAttemptHistory(t *testing.T, dbPath, notifID, bindingID, sessID string, total int) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(t.Context(),
		`INSERT INTO request_notification_attempts(id,notification_id,binding_id,session_id,attempt_number,receiver_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at)
 VALUES(?,?,?,?,?,'rx-seed','retryable_failure','session_busy','','2026-12-13T10:00:00Z','2026-12-13T10:00:01Z','',NULL)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= total; i++ {
		if _, err := stmt.ExecContext(t.Context(), uuid.NewV4().String(), notifID, bindingID, sessID, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(),
		`UPDATE request_notifications SET attempt_count=?, version=version+1, last_failure_reason='session_busy' WHERE id=?`,
		total, notifID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func askWorstCaseEscapedDecision(t *testing.T, s *store.Store, reqID string) domain.RequestDecision {
	t.Helper()
	q := strings.Repeat("<", 4096)
	scope := strings.Repeat("<", 4096)
	opts := make([]string, 32)
	fill := strings.Repeat("<", 1022)
	for i := range opts {
		opts[i] = fmt.Sprintf("%02d%s", i, fill)
	}
	res, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action:    "ask",
		Actor:     domain.Coordinator,
		RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Question:       q,
		Scope:          scope,
		Options:        opts,
		Recommendation: opts[0],
	})
	if err != nil {
		t.Fatal(err)
	}
	var dec domain.RequestDecision
	if err := json.Unmarshal(res.Body, &dec); err != nil {
		t.Fatal(err)
	}
	return dec
}

func TestReceiverAndClientHandleHugeAttemptHistoryAndMaxDecisions(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	reqAttempts := createStartedTestRequest(t, h.store, projID, "Huge Attempt History")
	reqDecisions := createStartedTestRequest(t, h.store, projID, "Max Escaped Decisions")
	client := h.client()

	sessID := uuid.NewV4().String()
	b, err := client.PutBinding(t.Context(), reqAttempts.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	})
	if err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, reqAttempts.ID, "Survives 12k retries?")
	p0, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqAttempts.ID})
	if err != nil || len(p0.Notifications) != 1 {
		t.Fatalf("expected 1 notification, got %+v err=%v", p0, err)
	}
	notif := p0.Notifications[0]

	const seededAttempts = 12000
	h.stop()
	seedLargeAttemptHistory(t, h.dbPath, notif.ID, b.ID, sessID, seededAttempts)
	h.start()

	// Both attempts_limit=0 (O(1) freshness state) and paginated GET succeed below 4 MiB.
	assertHugeHistoryReadPages(t, client, notif.ID, seededAttempts)

	// Receiver verifies pre-exec freshness via attempts_limit=0 and queues attempt 12001.
	sender := &fakeSender{}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RequestID:     reqAttempts.ID,
		RetryInterval: 50 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool {
		p, e := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqAttempts.ID})
		return e == nil && len(p.Notifications) == 1 && p.Notifications[0].State == domain.NotificationStateQueued
	}, "huge-history notification queued")

	if len(sender.sessionCalls(sessID)) != 1 {
		t.Fatalf("expected 1 send for huge-history notification, got %d", len(sender.sessionCalls(sessID)))
	}
	finalTail, err := client.GetNotificationPage(t.Context(), notif.ID, store.NotificationDetailQuery{
		AttemptsAfter: seededAttempts, AttemptsLimit: 10, HasAttemptsLimit: true,
	})
	if err != nil || len(finalTail.Attempts) != 1 || finalTail.Attempts[0].AttemptNumber != seededAttempts+1 {
		t.Fatalf("expected attempt %d after delivery, got %+v err=%v", seededAttempts+1, finalTail, err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}

	assertMaxEscapedDecisionPagination(t, h.store, client, reqDecisions.ID)
}

func assertHugeHistoryReadPages(t *testing.T, client *Client, notifID string, seededAttempts int) {
	t.Helper()
	stateOnly, err := client.GetNotificationState(t.Context(), notifID)
	if err != nil || stateOnly.AttemptCount != seededAttempts {
		t.Fatalf("GetNotificationState failed: %+v err=%v", stateOnly, err)
	}
	firstPage, err := client.GetNotification(t.Context(), notifID)
	if err != nil || len(firstPage.Attempts) != 100 || firstPage.NextAttemptsAfter != 100 || !firstPage.HasMoreAttempts {
		t.Fatalf("unexpected default page: len=%d next=%d more=%v err=%v", len(firstPage.Attempts), firstPage.NextAttemptsAfter, firstPage.HasMoreAttempts, err)
	}
	tailPage, err := client.GetNotificationPage(t.Context(), notifID, store.NotificationDetailQuery{
		AttemptsAfter: seededAttempts - 10, AttemptsLimit: 50, HasAttemptsLimit: true,
	})
	if err != nil || len(tailPage.Attempts) != 10 || tailPage.Attempts[9].AttemptNumber != seededAttempts || tailPage.HasMoreAttempts {
		t.Fatalf("unexpected tail page: len=%d next=%d more=%v err=%v", len(tailPage.Attempts), tailPage.NextAttemptsAfter, tailPage.HasMoreAttempts, err)
	}
}

func assertMaxEscapedDecisionPagination(t *testing.T, s *store.Store, client *Client, reqID string) {
	t.Helper()
	// Create 18 worst-case '<'-filled max-size decisions (~4.5 MiB total > 4 MiB) and find #18 cleanly.
	var lastDec domain.RequestDecision
	for range 18 {
		lastDec = askWorstCaseEscapedDecision(t, s, reqID)
	}
	foundDec, ok, err := client.FindDecision(t.Context(), reqID, lastDec.ID)
	if err != nil || !ok || foundDec.ID != lastDec.ID {
		t.Fatalf("FindDecision failed across max-escaped pages: ok=%v err=%v id=%s want=%s", ok, err, foundDec.ID, lastDec.ID)
	}
}

func TestReceiverCrossRequestSessionClaimConflictBacksOff(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req1 := createStartedTestRequest(t, h.store, projID, "Shared Sess Holder")
	req2 := createStartedTestRequest(t, h.store, projID, "Shared Sess Contender")
	req3 := createStartedTestRequest(t, h.store, projID, "Other Healthy Session")
	client := h.client()

	sessShared := uuid.NewV4().String()
	sessHealthy := uuid.NewV4().String()
	for _, pair := range []struct {
		reqID, sess string
	}{
		{req1.ID, sessShared},
		{req2.ID, sessShared},
		{req3.ID, sessHealthy},
	} {
		if _, err := client.PutBinding(t.Context(), pair.reqID, uuid.NewV4().String(), store.PutNotificationBindingInput{
			Client: domain.NotificationClientAgterm, SessionID: pair.sess,
		}); err != nil {
			t.Fatal(err)
		}
		askTestDecision(t, h.store, pair.reqID, "Question for "+pair.reqID)
	}

	n1 := mustGetFirstNotif(t, client, req1.ID)
	n2 := mustGetFirstNotif(t, client, req2.ID)
	claimed1, err := client.ClaimNotification(t.Context(), n1.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: n1.Version, BindingID: n1.BindingID, SessionID: sessShared, ReceiverID: "external-rx",
	})
	if err != nil {
		t.Fatal(err)
	}

	var claimHitsN2, claim409N2 atomic.Int64
	installClaimStatusCounterHook(h, n2.ID, http.StatusConflict, &claimHitsN2, &claim409N2)

	sender := &fakeSender{}
	assertSessionConflictAndHealthyProgress(t, client, h.eventClient(), sender, n1, claimed1.Attempt.ID, n2.ID, req3.ID, sessShared, sessHealthy, &claimHitsN2, &claim409N2)
}

func installClaimStatusCounterHook(h *testNotifHarness, notifID string, status int, totalHits, matchedHits *atomic.Int64) {
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/acp/v1/notifications/"+notifID+"/claim" {
			totalHits.Add(1)
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			if rec.Code == status {
				matchedHits.Add(1)
			}
			for k, vals := range rec.Header() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return true
		}
		return false
	}
	h.mu.Unlock()
}

func assertSessionConflictAndHealthyProgress(t *testing.T, client *Client, evClient *requestevents.Client, sender *fakeSender, n1 domain.RequestNotification, attempt1ID, n2ID, req3ID, sessShared, sessHealthy string, claimHitsN2, claim409N2 *atomic.Int64) {
	t.Helper()
	rec, err := NewReceiver(client, evClient, sender, ReceiverOptions{
		RetryInterval: 500 * time.Millisecond,
		BackoffMin:    100 * time.Millisecond,
		BackoffMax:    250 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool {
		p, e := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: req3ID})
		return e == nil && len(p.Notifications) == 1 && p.Notifications[0].State == domain.NotificationStateQueued
	}, "healthy session queued despite shared-session 409 conflict")

	waitUntil(t, 5*time.Second, func() bool { return claim409N2.Load() >= 1 }, "first 409 claim on shared session")
	time.Sleep(220 * time.Millisecond)
	if hits := claimHitsN2.Load(); hits > 4 {
		t.Fatalf("expected exponential backoff after 409 claim conflict (<= 4 calls), got %d", hits)
	}
	if len(sender.sessionCalls(sessShared)) != 0 {
		t.Fatalf("expected 0 sends while shared session held externally, got %d", len(sender.sessionCalls(sessShared)))
	}

	if _, err := client.RecordAttempt(t.Context(), n1.ID, attempt1ID, uuid.NewV4().String(), store.RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptQueued,
	}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 5*time.Second, func() bool {
		d, e := client.GetNotificationState(t.Context(), n2ID)
		return e == nil && d.State == domain.NotificationStateQueued
	}, "contending shared-session notification queued after lock released")

	if len(sender.sessionCalls(sessHealthy)) != 1 || len(sender.sessionCalls(sessShared)) != 1 {
		t.Fatalf("unexpected sends: healthy=%d shared=%d", len(sender.sessionCalls(sessHealthy)), len(sender.sessionCalls(sessShared)))
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func mustGetFirstNotif(t *testing.T, client *Client, reqID string) domain.RequestNotification {
	t.Helper()
	p, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqID})
	if err != nil || len(p.Notifications) != 1 {
		t.Fatalf("expected 1 notification for %s, got %+v err=%v", reqID, p, err)
	}
	return p.Notifications[0]
}

func TestReceiverRecalculatesBackoffTimerAfterSlotRelease(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	reqA := createStartedTestRequest(t, h.store, projID, "Slot Release ReqA")
	reqB := createStartedTestRequest(t, h.store, projID, "Slot Release ReqB")
	client := h.client()

	sessA := uuid.NewV4().String()
	sessB := uuid.NewV4().String()
	for _, pair := range []struct{ req, sess string }{{reqA.ID, sessA}, {reqB.ID, sessB}} {
		if _, err := client.PutBinding(t.Context(), pair.req, uuid.NewV4().String(), store.PutNotificationBindingInput{
			Client: domain.NotificationClientAgterm, SessionID: pair.sess,
		}); err != nil {
			t.Fatal(err)
		}
	}
	askTestDecision(t, h.store, reqA.ID, "Question A backoff")

	bStarted := make(chan struct{})
	releaseB := make(chan struct{})
	var bStartOnce, bRelOnce sync.Once
	closeB := func() { bRelOnce.Do(func() { close(releaseB) }) }
	t.Cleanup(closeB)
	var aCount atomic.Int64

	sender := &fakeSender{
		handler: func(sessionID, _ string, _ int) SendResult {
			if sessionID == sessB {
				bStartOnce.Do(func() { close(bStarted) })
				<-releaseB
				return SendResult{Outcome: domain.NotificationAttemptQueued}
			}
			if aCount.Add(1) == 1 {
				return SendResult{Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy}
			}
			return SendResult{Outcome: domain.NotificationAttemptQueued}
		},
	}

	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		MaxConcurrent: 1,
		RetryInterval: 5 * time.Second,
		BackoffMin:    250 * time.Millisecond,
		BackoffMax:    350 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	// Wait until reqA entered future backoff (~180ms), then occupy the single slot with reqB.
	waitUntil(t, 5*time.Second, func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return aCount.Load() == 1 && len(rec.backoff) == 1 && rec.activeSlots == 0
	}, "reqA in future backoff")

	askTestDecision(t, h.store, reqB.ID, "Occupy slot while reqA backed off")
	<-bStarted
	waitUntil(t, 5*time.Second, func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.activeSlots == 1
	}, "reqB holding the single slot")
	time.Sleep(25 * time.Millisecond)

	// Release reqB while reqA's backoff is still in the future; receiver must NOT sleep 5s.
	closeB()
	waitUntil(t, 1500*time.Millisecond, func() bool {
		return mustGetFirstNotif(t, client, reqA.ID).State == domain.NotificationStateQueued
	}, "reqA queued promptly after slot release without 5s RetryInterval stall")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func TestReceiverPreservesFreshRecoveryAcrossStaleSnapshot(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req := createStartedTestRequest(t, h.store, projID, "Stale Snapshot Recovery")
	client := h.client()

	sessID := uuid.NewV4().String()
	if _, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	}); err != nil {
		t.Fatal(err)
	}
	askTestDecision(t, h.store, req.ID, "Timeout during stale snapshot")

	workerClaimed := make(chan struct{})
	releaseWorker := make(chan struct{})
	staleCaptured := make(chan struct{})
	unknownRecorded := make(chan struct{})
	var workerOnce, capOnce, relWorkerOnce, recUnkOnce sync.Once
	closeWorker := func() { relWorkerOnce.Do(func() { close(releaseWorker) }) }
	t.Cleanup(closeWorker)

	var captureUnknown atomic.Bool
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if captureUnknown.Load() && r.Method == http.MethodGet && r.URL.Path == "/acp/v1/notifications" && r.URL.Query().Get("state") == "unknown" {
			captureUnknown.Store(false)
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			capOnce.Do(func() { close(staleCaptured) })
			<-unknownRecorded
			for k, vals := range rec.Header() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return true
		}
		return false
	}
	h.mu.Unlock()

	sender := &fakeSender{
		handler: func(string, string, int) SendResult {
			workerOnce.Do(func() { close(workerClaimed) })
			<-releaseWorker
			return SendResult{Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownTimeout}
		},
	}

	var evMu sync.Mutex
	var unknownEvents, recoveryEvents int
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RetryInterval: 50 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			evMu.Lock()
			switch ev.Type {
			case "unknown":
				unknownEvents++
				recUnkOnce.Do(func() { close(unknownRecorded) })
			case "recovery_required":
				recoveryEvents++
			}
			evMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	<-workerClaimed
	captureUnknown.Store(true)
	rec.triggerReconcile()
	<-staleCaptured
	closeWorker()
	<-unknownRecorded

	time.Sleep(180 * time.Millisecond)
	evMu.Lock()
	gotUnk, gotRec := unknownEvents, recoveryEvents
	evMu.Unlock()
	if gotUnk != 1 || gotRec != 0 {
		t.Fatalf("expected 1 unknown event and 0 duplicate recovery_required events after stale snapshot, got unknown=%d recovery=%d", gotUnk, gotRec)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func TestReceiverWorkBlockedFallsBackOnOversizedReview(t *testing.T) {
	h := newTestNotifHarness(t)
	mode := domain.ReviewModeRevmux
	repo := filepath.Join(t.TempDir(), "rev-repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	initTempGitRepo(t, repo)
	projRes, err := app.New(h.store).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: ptrStr("RevNotifProj"), RootPath: &repo, ReviewMode: &mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	req := createStartedTestRequest(t, h.store, proj.ID, "Oversized Review Fallback")
	client := h.client()
	rvID := seedDegradedReviewOnRequest(t, h.store, proj.ID, req.ID, proj.RootPath)

	sessID := uuid.NewV4().String()
	if _, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	}); err != nil {
		t.Fatal(err)
	}

	// Return > 4 MiB on GET review detail so GetRequestReview fails with ErrResponseTooLarge.
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/acp/v1/requests/"+req.ID+"/reviews/"+rvID {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"padding":"` + strings.Repeat("a", maxResponseBytes+100) + `"}`))
			return true
		}
		return false
	}
	h.mu.Unlock()

	sender := &fakeSender{}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RequestID:     req.ID,
		RetryInterval: 50 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool {
		return mustGetFirstNotif(t, client, req.ID).State == domain.NotificationStateQueued
	}, "oversized-review work_blocked notification queued with opaque signal")

	notifBlk := mustGetFirstNotif(t, client, req.ID)
	calls := sender.sessionCalls(sessID)
	if len(calls) != 1 {
		t.Fatalf("expected 1 send for work_blocked, got %d", len(calls))
	}
	wantBlkSig := "artel:work_blocked:" + notifBlk.ID
	if calls[0].Message != wantBlkSig {
		t.Fatalf("expected opaque work_blocked signal %q, got %q", wantBlkSig, calls[0].Message)
	}
	for _, secret := range []string{rvID, req.ID, "degraded", "Oversized"} {
		if strings.Contains(calls[0].Message, secret) {
			t.Fatalf("opaque work_blocked signal leaked %q: %q", secret, calls[0].Message)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}

func ptrStr(s string) *string { return &s }

func seedDegradedReviewOnRequest(t *testing.T, s *store.Store, projID, reqID, projectRoot string) string {
	t.Helper()
	baseSHA := strings.Repeat("1", 40)
	revSHA := strings.Repeat("2", 40)
	if _, _, err := s.PinRequestWorkspace(t.Context(), store.RequestWorkspace{
		RequestID:     reqID,
		ProjectRoot:   projectRoot,
		RepoCommonDir: filepath.Join(projectRoot, ".git"),
		BaseRevision:  baseSHA,
		Branch:        store.RequestWorkspaceBranchPrefix + reqID,
		WorktreePath:  "/tmp/wt-" + reqID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), reqID, store.RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: filepath.Join(projectRoot, ".git", "worktrees", reqID), AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "add-card",
	}, uuid.NewV4().String(), store.RequestInput{Title: "Card"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		actor, state, reviewAction, rev, reason string
		ver                                     int64
	}{
		{card.ID, "development", "", "", "", 1},
		{card.ID, "review", "", revSHA, "", 2},
		{domain.Coordinator, "review", domain.CardReviewActionAccept, "", "ok", 3},
	} {
		if _, err := s.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqID, Actor: m.actor, CardID: card.ID, Action: "move",
		}, uuid.NewV4().String(), store.RequestInput{
			State: m.state, ReviewAction: m.reviewAction, ExpectedVersion: m.ver, Revision: m.rev, Reason: m.reason,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rvRes, err := s.MutateRequestVerified(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: revSHA, Verification: "ok", CardVersions: []string{card.ID + "@4"},
	}, &store.RequestCommitGuard{ReviewPolicy: &store.ReviewPolicy{MaxRounds: store.MaxReviewMaxRounds}})
	if err != nil {
		t.Fatal(err)
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(rvRes.Body, &rv); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimReview(t.Context(), projID, 3)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit0 := 0
	if _, err := s.FinishReview(t.Context(), claimed, store.ReviewFinish{
		State: domain.RequestReviewDegraded, ExitCode: &exit0, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}},
	}, 3); err != nil {
		t.Fatal(err)
	}
	return rv.ID
}

func TestDecodeSessionBlockedConflictAndRecoveryGuide(t *testing.T) {
	blockingID := uuid.NewV4().String()
	validBody := fmt.Sprintf(`{"code":"conflict","message":"another delivery is already in progress","blocking_notification_id":%q}`, blockingID)
	err := decodeAPIError(http.StatusConflict, []byte(validBody))
	if gotID, ok := SessionBlockingNotificationID(err); !ok || gotID != blockingID {
		t.Fatalf("expected (%s, true), got (%q, %v) for err=%v", blockingID, gotID, ok, err)
	}

	// Unknown JSON fields, wrong status/code, non-UUID IDs, or prose-only UUIDs must never match.
	badCases := []struct {
		status int
		body   string
	}{
		{http.StatusConflict, fmt.Sprintf(`{"code":"conflict","message":"msg","blocking_notification_id":%q,"extra":"nope"}`, blockingID)},
		{http.StatusBadRequest, fmt.Sprintf(`{"code":"conflict","message":"msg","blocking_notification_id":%q}`, blockingID)},
		{http.StatusConflict, fmt.Sprintf(`{"code":"invalid_request","message":"msg","blocking_notification_id":%q}`, blockingID)},
		{http.StatusConflict, `{"code":"conflict","message":"msg","blocking_notification_id":"not-a-uuid"}`},
		{http.StatusConflict, fmt.Sprintf(`{"code":"conflict","message":"blocked by notification %s"}`, blockingID)},
	}
	for _, tc := range badCases {
		parsed := decodeAPIError(tc.status, []byte(tc.body))
		if gotID, ok := SessionBlockingNotificationID(parsed); ok || gotID != "" {
			t.Fatalf("unexpected SessionBlockingNotificationID match for (%d, %s): (%q, %v)", tc.status, tc.body, gotID, ok)
		}
	}

	n := domain.RequestNotification{
		ID:        uuid.NewV4().String(),
		Client:    domain.NotificationClientAgterm,
		SessionID: uuid.NewV4().String(),
		State:     domain.NotificationStatePending,
	}
	guide := BuildSessionBlockedRecovery(n, blockingID)
	if guide == nil || guide.Reason != "session_reserved" || guide.InspectCommand != "artelctl notifications show --notification "+blockingID {
		t.Fatalf("unexpected session-blocked recovery guide: %+v", guide)
	}
	if !strings.Contains(guide.Warning, "Do not assume it is abandoned") ||
		!strings.Contains(guide.Warning, "agtermctl notify child have exited") ||
		len(guide.Steps) != 3 ||
		!strings.Contains(guide.Steps[2], "agtermctl notify child for "+blockingID+" have exited") {
		t.Fatalf("session-blocked recovery guide missing safety requirements: %+v", guide)
	}
}

func assertEventSliceNoSecrets(t *testing.T, events []ReceiverEvent, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			t.Fatalf("filtered receiver events leaked %q: %s", s, text)
		}
	}
}

func countSessionBlockedForBlocker(events []ReceiverEvent, blockerID string) int {
	n := 0
	for _, ev := range events {
		if ev.Type == "session_blocked" && ev.BlockingNotificationID == blockerID {
			n++
		}
	}
	return n
}

func TestReceiverFilteredSessionBlockedByDeliveringAndBlockerChange(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	reqA := createStartedTestRequest(t, h.store, projID, "Foreign Blocked Request A")
	reqB := createStartedTestRequest(t, h.store, projID, "Filtered Request B")
	client := h.client()

	sessShared := uuid.NewV4().String()
	for _, reqID := range []string{reqA.ID, reqB.ID} {
		if _, err := client.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutNotificationBindingInput{
			Client: domain.NotificationClientAgterm, SessionID: sessShared,
		}); err != nil {
			t.Fatal(err)
		}
	}
	askTestDecision(t, h.store, reqA.ID, "SECRET_REQ_A_PROSE")
	askTestDecision(t, h.store, reqB.ID, "Question for B")
	nA := mustGetFirstNotif(t, client, reqA.ID)
	nB := mustGetFirstNotif(t, client, reqB.ID)

	claimedA, err := client.ClaimNotification(t.Context(), nA.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: nA.Version, BindingID: nA.BindingID, SessionID: sessShared, ReceiverID: "dead-rx-a",
	})
	if err != nil {
		t.Fatal(err)
	}

	var swapMu sync.Mutex
	var claimHitsB atomic.Int64
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/acp/v1/notifications/"+nB.ID+"/claim" {
			swapMu.Lock()
			defer swapMu.Unlock()
			claimHitsB.Add(1)
			next.ServeHTTP(w, r)
			return true
		}
		return false
	}
	h.mu.Unlock()

	var evMu sync.Mutex
	var eventsB []ReceiverEvent
	senderB := &fakeSender{}
	recB, err := NewReceiver(client, h.eventClient(), senderB, ReceiverOptions{
		RequestID:     reqB.ID,
		RetryInterval: 300 * time.Millisecond,
		BackoffMin:    40 * time.Millisecond,
		BackoffMax:    80 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			evMu.Lock()
			eventsB = append(eventsB, ev)
			evMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- recB.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return claimHitsB.Load() >= 4 && countSessionBlockedForBlocker(eventsB, nA.ID) == 1
	}, "single deduplicated session_blocked event for nA across repeated 409s")

	assertInitialDeliveringSessionBlock(t, client, &evMu, &eventsB, senderB, nA.ID, nB.ID, reqA.ID, reqB.ID)

	// Switch blocker atomically under swapMu from nA (fenced to unknown) to nA2 (delivering).
	cA2 := swapForeignSessionBlocker(t, h.store, client, reqA.ID, claimedA.Notification, &swapMu)
	nA2ID := cA2.Notification.ID

	hitsBeforeSecond := claimHitsB.Load()
	waitUntil(t, 5*time.Second, func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return claimHitsB.Load() >= hitsBeforeSecond+4 && countSessionBlockedForBlocker(eventsB, nA2ID) == 1
	}, "single deduplicated session_blocked event after blocker changes to nA2")

	evMu.Lock()
	if got := countSessionBlockedForBlocker(eventsB, nA2ID); got != 1 {
		t.Fatalf("expected exactly 1 session_blocked for nA2, got %d", got)
	}
	assertEventSliceNoSecrets(t, eventsB, reqA.ID, "SECRET_REQ_A_PROSE")
	evMu.Unlock()
	if senderB.count() != 0 {
		t.Fatalf("expected 0 sender calls on B while blocked by nA2, got %d", senderB.count())
	}

	if _, err := client.RecordAttempt(t.Context(), nA2ID, cA2.Attempt.ID, uuid.NewV4().String(), store.RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptQueued,
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		return mustGetFirstNotif(t, client, reqB.ID).State == domain.NotificationStateQueued
	}, "nB delivered once blocker released")

	recB.mu.Lock()
	remainingBlocks := len(recB.sessionBlocks)
	recB.mu.Unlock()
	if len(senderB.sessionCalls(sessShared)) != 1 || remainingBlocks != 0 {
		t.Fatalf("expected 1 send and empty sessionBlocks after claim success, got sends=%d blocks=%d", len(senderB.sessionCalls(sessShared)), remainingBlocks)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver B exit: %v", err)
	}
}

func assertInitialDeliveringSessionBlock(t *testing.T, client *Client, evMu *sync.Mutex, eventsB *[]ReceiverEvent, senderB *fakeSender, nAID, nBID, reqAID, reqBID string) {
	t.Helper()
	evMu.Lock()
	defer evMu.Unlock()
	if got := countSessionBlockedForBlocker(*eventsB, nAID); got != 1 {
		t.Fatalf("expected exactly 1 session_blocked event for %s across >=4 409s, got %d", nAID, got)
	}
	assertEventSliceNoSecrets(t, *eventsB, reqAID, "SECRET_REQ_A_PROSE")
	var found *ReceiverEvent
	for i := range *eventsB {
		if (*eventsB)[i].Type == "session_blocked" && (*eventsB)[i].BlockingNotificationID == nAID {
			found = &(*eventsB)[i]
			break
		}
	}
	if found == nil || found.NotificationID != nBID || found.RequestID != reqBID || found.Recovery == nil ||
		found.Recovery.InspectCommand != "artelctl notifications show --notification "+nAID {
		t.Fatalf("unexpected session_blocked event payload: %+v", found)
	}
	stateB, err := client.GetNotificationState(t.Context(), nBID)
	if err != nil || stateB.State != domain.NotificationStatePending || stateB.AttemptCount != 0 {
		t.Fatalf("expected nB unchanged in pending with 0 attempts, got %+v err=%v", stateB, err)
	}
	if senderB.count() != 0 {
		t.Fatalf("expected 0 sender calls on B while blocked by nA, got %d", senderB.count())
	}
}

func swapForeignSessionBlocker(t *testing.T, s *store.Store, client *Client, reqAID string, nA domain.RequestNotification, swapMu *sync.Mutex) domain.NotificationClaimResult {
	t.Helper()
	dec2 := askTestDecision(t, s, reqAID, "SECRET_REQ_A_SECOND")
	pageA, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqAID, State: domain.NotificationStatePending})
	if err != nil || len(pageA.Notifications) != 1 || pageA.Notifications[0].DecisionID != dec2.ID {
		t.Fatalf("expected second pending notification on reqA, got %+v err=%v", pageA, err)
	}
	nA2 := pageA.Notifications[0]

	swapMu.Lock()
	defer swapMu.Unlock()
	if _, err := client.ResolveNotification(t.Context(), nA.ID, uuid.NewV4().String(), store.ResolveNotificationInput{
		Action: domain.NotificationResolveUnknown, ExpectedVersion: nA.Version,
	}); err != nil {
		t.Fatal(err)
	}
	cA2, err := client.ClaimNotification(t.Context(), nA2.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: nA2.Version, BindingID: nA2.BindingID, SessionID: nA2.SessionID, ReceiverID: "dead-rx-a2",
	})
	if err != nil {
		t.Fatal(err)
	}
	return cA2
}

func TestReceiverDaemonRestartReservationBlocksFilteredRequestUntilResolve(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	reqA := createStartedTestRequest(t, h.store, projID, "Daemon Restart Reservation A")
	reqB := createStartedTestRequest(t, h.store, projID, "Filtered Contender B")
	reqC := createStartedTestRequest(t, h.store, projID, "Independent Session C")
	client := h.client()

	sessShared := uuid.NewV4().String()
	sessOther := uuid.NewV4().String()
	for _, pair := range []struct{ req, sess string }{{reqA.ID, sessShared}, {reqB.ID, sessShared}, {reqC.ID, sessOther}} {
		if _, err := client.PutBinding(t.Context(), pair.req, uuid.NewV4().String(), store.PutNotificationBindingInput{
			Client: domain.NotificationClientAgterm, SessionID: pair.sess,
		}); err != nil {
			t.Fatal(err)
		}
	}
	askTestDecision(t, h.store, reqA.ID, "SECRET_RESTART_A")
	askTestDecision(t, h.store, reqB.ID, "Question B after restart")
	askTestDecision(t, h.store, reqC.ID, "Independent question C")

	nA := mustGetFirstNotif(t, client, reqA.ID)
	nB := mustGetFirstNotif(t, client, reqB.ID)
	if _, err := client.ClaimNotification(t.Context(), nA.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: nA.Version, BindingID: nA.BindingID, SessionID: sessShared, ReceiverID: "rx-before-restart",
	}); err != nil {
		t.Fatal(err)
	}

	// Daemon restart moves nA -> unknown/daemon_restart, keeping sessShared reservation held.
	h.stop()
	h.start()

	var claimHitsB atomic.Int64
	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/acp/v1/notifications/"+nB.ID+"/claim" {
			claimHitsB.Add(1)
		}
		return false
	}
	h.mu.Unlock()

	var evMu sync.Mutex
	var eventsB []ReceiverEvent
	senderB, senderC := &fakeSender{}, &fakeSender{}
	recB, err := NewReceiver(client, h.eventClient(), senderB, ReceiverOptions{
		RequestID:     reqB.ID,
		RetryInterval: 300 * time.Millisecond,
		BackoffMin:    40 * time.Millisecond,
		BackoffMax:    80 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			evMu.Lock()
			eventsB = append(eventsB, ev)
			evMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	recC, err := NewReceiver(client, h.eventClient(), senderC, ReceiverOptions{
		RequestID:     reqC.ID,
		RetryInterval: 50 * time.Millisecond,
		OnEvent:       func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	doneB, doneC := make(chan error, 1), make(chan error, 1)
	go func() { doneB <- recB.Run(ctx) }()
	go func() { doneC <- recC.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool {
		return mustGetFirstNotif(t, client, reqC.ID).State == domain.NotificationStateQueued
	}, "independent session C queued despite daemon_restart reservation on sessShared")

	waitUntil(t, 5*time.Second, func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return claimHitsB.Load() >= 3 && countSessionBlockedForBlocker(eventsB, nA.ID) == 1
	}, "filtered B surfaced single session_blocked event against daemon_restart nA")

	assertDaemonRestartBlockedB(t, client, &evMu, &eventsB, senderB, nA.ID, nB.ID, reqA.ID)

	// Explicitly resolve nA (daemon_restart) -> releases sessShared reservation -> B delivers once.
	nACur, err := client.GetNotificationState(t.Context(), nA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ResolveNotification(t.Context(), nA.ID, uuid.NewV4().String(), store.ResolveNotificationInput{
		Action: domain.NotificationResolveDismissed, ExpectedVersion: nACur.Version,
	}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 5*time.Second, func() bool {
		return mustGetFirstNotif(t, client, reqB.ID).State == domain.NotificationStateQueued
	}, "nB delivered once daemon_restart blocker nA resolved")

	if len(senderB.sessionCalls(sessShared)) != 1 || len(senderC.sessionCalls(sessOther)) != 1 {
		t.Fatalf("unexpected sends: B=%d C=%d", len(senderB.sessionCalls(sessShared)), len(senderC.sessionCalls(sessOther)))
	}
	cancel()
	if err := <-doneB; err != nil {
		t.Fatalf("receiver B exit: %v", err)
	}
	if err := <-doneC; err != nil {
		t.Fatalf("receiver C exit: %v", err)
	}
}

func assertDaemonRestartBlockedB(t *testing.T, client *Client, evMu *sync.Mutex, eventsB *[]ReceiverEvent, senderB *fakeSender, nAID, nBID, reqAID string) {
	t.Helper()
	evMu.Lock()
	defer evMu.Unlock()
	if got := countSessionBlockedForBlocker(*eventsB, nAID); got != 1 {
		t.Fatalf("expected 1 session_blocked event for daemon_restart %s, got %d", nAID, got)
	}
	assertEventSliceNoSecrets(t, *eventsB, reqAID, "SECRET_RESTART_A")
	stateB, err := client.GetNotificationState(t.Context(), nBID)
	if err != nil || stateB.State != domain.NotificationStatePending || stateB.AttemptCount != 0 {
		t.Fatalf("expected nB held pending while daemon_restart active, got %+v err=%v", stateB, err)
	}
	if senderB.count() != 0 {
		t.Fatalf("expected 0 sends on B while daemon_restart reservation active, got %d", senderB.count())
	}
}

func TestReceiverSkipsLegacyUnsupportedClientWithoutSending(t *testing.T) {
	h := newTestNotifHarness(t)
	projID := createTestProject(t, h.store)
	req := createStartedTestRequest(t, h.store, projID, "Legacy client skip")
	dec := askTestDecision(t, h.store, req.ID, "Legacy decision?")
	client := h.client()

	// Seed a migrated legacy 'codex' active binding + pending notification in v16 SQLite.
	db, err := sql.Open("sqlite", h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	legacyBindID := uuid.NewV4().String()
	legacyNotifID := uuid.NewV4().String()
	legacySessID := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO request_notification_bindings(id,request_id,project_id,client,session_id,delivery_mode,status,version,created_at,updated_at,revoked_at)
 VALUES(?,?,?,'codex',?,'notify_only','active',1,?,?,NULL)`,
		legacyBindID, req.ID, projID, legacySessID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO request_notifications(id,request_id,project_id,binding_id,binding_version,client,session_id,delivery_mode,kind,source_id,state,version,attempt_count,decision_id,created_at,updated_at)
 VALUES(?,?,?,?,1,'codex',?,'notify_only','decision_requested',?,'pending',1,0,?,?,?)`,
		legacyNotifID, req.ID, projID, legacyBindID, legacySessID, "decision:"+dec.ID, dec.ID, now, now); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var evMu sync.Mutex
	var unsupported []ReceiverEvent
	sender := &fakeSender{}
	rec, err := NewReceiver(client, h.eventClient(), sender, ReceiverOptions{
		RequestID:     req.ID,
		RetryInterval: 40 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			if ev.Type == "unsupported_client" {
				evMu.Lock()
				unsupported = append(unsupported, ev)
				evMu.Unlock()
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()

	waitUntil(t, 5*time.Second, func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return len(unsupported) == 1
	}, "unsupported_client event emitted for legacy codex row")
	time.Sleep(150 * time.Millisecond)

	evMu.Lock()
	gotUnsupported := append([]ReceiverEvent(nil), unsupported...)
	evMu.Unlock()
	if len(gotUnsupported) != 1 || gotUnsupported[0].NotificationID != legacyNotifID || gotUnsupported[0].Client != "codex" || gotUnsupported[0].Recovery == nil {
		t.Fatalf("unexpected unsupported_client events: %+v", gotUnsupported)
	}
	if sender.count() != 0 {
		t.Fatalf("expected 0 sender calls for unsupported legacy client, got %d", sender.count())
	}

	// Rebind to agterm -> legacy pending is superseded and fresh agterm notification is delivered once.
	agSess := uuid.NewV4().String()
	verOne := int64(1)
	if _, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: agSess, ExpectedVersion: &verOne,
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		return len(sender.sessionCalls(agSess)) == 1
	}, "replacement agterm notification delivered")

	page, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: req.ID, ActiveOnly: true})
	if err != nil || len(page.Notifications) != 1 {
		t.Fatalf("unexpected active agterm notifications: %+v err=%v", page, err)
	}
	wantSig := "artel:decision_requested:" + page.Notifications[0].ID
	if got := sender.sessionCalls(agSess)[0].Message; got != wantSig {
		t.Fatalf("signal=%q want=%q", got, wantSig)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exit: %v", err)
	}
}
