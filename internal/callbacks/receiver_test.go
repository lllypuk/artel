package callbacks_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/callbacks"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

type stubAdapter struct {
	mu           sync.Mutex
	client       string
	checkRep     callbacks.CapabilityReport
	dispatchRes  callbacks.DispatchResult
	beforeGuard  func()
	dispatchHook func(convID, payload string) callbacks.DispatchResult
	dispatches   []string
	checkCount   int
}

func (a *stubAdapter) Client() string { return a.client }

func (a *stubAdapter) Check(_ context.Context, convID string) callbacks.CapabilityReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checkCount++
	rep := a.checkRep
	rep.Client = a.client
	rep.ConversationID = convID
	return rep
}

func (a *stubAdapter) Dispatch(ctx context.Context, convID, payload string, beforeSend callbacks.PreSendGuard) callbacks.DispatchResult {
	a.mu.Lock()
	pre := a.beforeGuard
	hook := a.dispatchHook
	res := a.dispatchRes
	a.mu.Unlock()
	if pre != nil {
		pre()
	}
	if beforeSend == nil {
		return callbacks.DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}
	}
	if err := beforeSend(ctx); err != nil {
		return callbacks.DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}
	}
	a.mu.Lock()
	a.dispatches = append(a.dispatches, payload)
	a.mu.Unlock()
	if hook != nil {
		return hook(convID, payload)
	}
	return res
}

func (a *stubAdapter) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.dispatches)
}

func setupCallbackEnv(t *testing.T) (*store.Store, *httptest.Server, *callbacks.Client, *requestevents.Client, string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	token := strings.Repeat("c", 64)
	a := app.New(s)
	srvCtx, srvCancel := context.WithCancel(t.Context())
	t.Cleanup(srvCancel)
	var handler http.Handler
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	handler = api.Protect(token, srv.Listener.Addr().String(), api.New(srvCtx, s))
	t.Cleanup(srv.Close)

	// Create project & started request.
	projRoot := filepath.Join(dir, "repo")
	if err := os.MkdirAll(projRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	pRes, err := a.Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     new("P"),
		RootPath: new(projRoot),
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj struct{ ID string }
	if err := unmarshalJSON(pRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	rRes, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:       proj.ID,
		Goal:            "SECRET_GOAL_CANARY_4B",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := unmarshalJSON(rRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "start", RequestID: req.ID, Actor: domain.Coordinator}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}

	cbClient, err := callbacks.NewClient(localtest.Daemon(t, srv.URL), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cbClient.Close)
	evClient, err := requestevents.NewClient(localtest.Daemon(t, srv.URL), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(evClient.Close)
	return s, srv, cbClient, evClient, req.ID, dir
}

func unmarshalJSON(data []byte, dst any) error {
	return json.Unmarshal(data, dst)
}

func TestReceiverFailsFastOnUnsupportedClientAtConnect(t *testing.T) {
	_, _, cbClient, evClient, reqID, dir := setupCallbackEnv(t)
	convID := uuid.NewV4().String()
	if _, err := cbClient.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client:         domain.CallbackClientCodex,
		ConversationID: convID,
	}); err != nil {
		t.Fatal(err)
	}

	adapter := &stubAdapter{
		client: domain.CallbackClientCodex,
		checkRep: callbacks.CapabilityReport{
			Supported:  false,
			Reason:     domain.CallbackFailureUnsupportedClient,
			Diagnostic: "missing thread/read",
		},
	}
	var events []callbacks.ReceiverEvent
	rec, err := callbacks.NewReceiver(cbClient, evClient, adapter, callbacks.ReceiverOptions{
		Client:     domain.CallbackClientCodex,
		RequestID:  reqID,
		CursorFile: filepath.Join(dir, "cb.cursor.json"),
		OnEvent: func(ev callbacks.ReceiverEvent) error {
			events = append(events, ev)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = rec.Run(t.Context())
	if !errors.Is(err, callbacks.ErrUnsupportedClient) {
		t.Fatalf("expected ErrUnsupportedClient, got %v", err)
	}
	if adapter.count() != 0 {
		t.Fatalf("unsupported client must never dispatch, got %d", adapter.count())
	}
	foundUnsupported := false
	for _, ev := range events {
		if ev.Type == "client_unsupported" {
			foundUnsupported = true
		}
	}
	if !foundUnsupported {
		t.Fatalf("expected client_unsupported NDJSON event, got %+v", events)
	}
}

func assertNoCallbackCanaryLeak(t *testing.T, payload, dir string) {
	t.Helper()
	for _, canary := range []string{"SECRET_GOAL_CANARY_4B", "SECRET_QUESTION_CANARY", "SECRET_SCOPE_CANARY", "SECRET_OPT_A", dir} {
		if strings.Contains(payload, canary) {
			t.Fatalf("canary %q leaked into callback payload: %q", canary, payload)
		}
	}
}

func runReceiverReplayBriefly(t *testing.T, cbClient *callbacks.Client, evClient *requestevents.Client, adapter *stubAdapter, reqID, cursorPath string) {
	t.Helper()
	connected := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	rec, err := callbacks.NewReceiver(cbClient, evClient, adapter, callbacks.ReceiverOptions{
		Client:        domain.CallbackClientCodex,
		RequestID:     reqID,
		CursorFile:    cursorPath,
		RetryInterval: 50 * time.Millisecond,
		OnConnect: func(string) {
			select {
			case connected <- struct{}{}:
			default:
			}
		},
		OnEvent: func(callbacks.ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for replay receiver connect")
	}
	time.Sleep(150 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("replay receiver Run failed: %v", err)
	}
}

func assertConfirmedCallbackNoReplay(t *testing.T, cbClient *callbacks.Client, evClient *requestevents.Client, adapter *stubAdapter, reqID, cbID, cursorPath, dir string) {
	t.Helper()
	savedCursor, exists, err := requestevents.LoadCursor(cursorPath)
	if err != nil || !exists || savedCursor.LastSeq < 1 {
		t.Fatalf("expected persisted cursor >= 1, got exists=%v cursor=%+v err=%v", exists, savedCursor, err)
	}
	cbState, _, err := cbClient.GetCallbackState(t.Context(), cbID)
	if err != nil {
		t.Fatal(err)
	}
	if cbState.State != domain.CallbackStateAccepted || cbState.AcceptedAt == nil || cbState.ProcessingConfirmedAt != nil || cbState.RepliedAt != nil {
		t.Fatalf("unexpected callback state after accepted: %+v", cbState)
	}
	proc, err := cbClient.AckProcessing(t.Context(), cbState.ID, uuid.NewV4().String(), cbState.Version)
	if err != nil || proc.State != domain.CallbackStateProcessing || proc.ProcessingConfirmedAt == nil {
		t.Fatalf("AckProcessing: %+v err=%v", proc, err)
	}
	rep, err := cbClient.ConfirmReply(t.Context(), proc.ID, uuid.NewV4().String(), proc.Version)
	if err != nil || rep.State != domain.CallbackStateReplied || rep.RepliedAt == nil {
		t.Fatalf("ConfirmReply: %+v err=%v", rep, err)
	}
	beforeCount := adapter.count()
	runReceiverReplayBriefly(t, cbClient, evClient, adapter, reqID, filepath.Join(dir, "cb-replay.cursor.json"))
	if adapter.count() != beforeCount {
		t.Fatalf("expected zero duplicate dispatches on replay, before=%d after=%d", beforeCount, adapter.count())
	}
}

func TestReceiverBusyToIdleReconnectDedupAndUnknownHalt(t *testing.T) {
	s, _, cbClient, evClient, reqID, dir := setupCallbackEnv(t)
	convID := uuid.NewV4().String()
	if _, err := cbClient.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client:         domain.CallbackClientCodex,
		ConversationID: convID,
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	attemptNum := 0
	var capturedPayload string
	adapter := &stubAdapter{
		client:   domain.CallbackClientCodex,
		checkRep: callbacks.CapabilityReport{Supported: true, TargetState: "active"},
		dispatchHook: func(_, payload string) callbacks.DispatchResult {
			mu.Lock()
			defer mu.Unlock()
			attemptNum++
			capturedPayload = payload
			switch attemptNum {
			case 1:
				return callbacks.DispatchResult{Outcome: domain.CallbackAttemptRetryableFailure, FailureReason: domain.CallbackFailureSessionBusy}
			case 2:
				return callbacks.DispatchResult{Outcome: domain.CallbackAttemptRetryableFailure, FailureReason: domain.CallbackFailureClientUnavailable}
			default:
				return callbacks.DispatchResult{Outcome: domain.CallbackAttemptAccepted, ClientRef: "turn-ok-1"}
			}
		},
	}

	acceptedCh := make(chan callbacks.ReceiverEvent, 4)
	cursorPath := filepath.Join(dir, "cb.cursor.json")
	rec, err := callbacks.NewReceiver(cbClient, evClient, adapter, callbacks.ReceiverOptions{
		Client:        domain.CallbackClientCodex,
		RequestID:     reqID,
		CursorFile:    cursorPath,
		RetryInterval: 50 * time.Millisecond,
		BackoffMin:    20 * time.Millisecond,
		BackoffMax:    40 * time.Millisecond,
		OnEvent: func(ev callbacks.ReceiverEvent) error {
			if ev.Type == "accepted" {
				acceptedCh <- ev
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

	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "ask", RequestID: reqID, Actor: domain.Coordinator}, uuid.NewV4().String(), store.RequestInput{
		Question:       "SECRET_QUESTION_CANARY",
		Scope:          "SECRET_SCOPE_CANARY",
		Options:        []string{"SECRET_OPT_A", "SECRET_OPT_B"},
		Recommendation: "SECRET_OPT_A",
	}); err != nil {
		t.Fatal(err)
	}

	var accEv callbacks.ReceiverEvent
	select {
	case accEv = <-acceptedCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for accepted callback")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver exited with error: %v", err)
	}

	mu.Lock()
	gotPayload := capturedPayload
	mu.Unlock()
	assertNoCallbackCanaryLeak(t, gotPayload, dir)
	assertConfirmedCallbackNoReplay(t, cbClient, evClient, adapter, reqID, accEv.CallbackID, cursorPath, dir)
}

func TestReceiverHaltsAutoRetryOnUnknownOutcomeAcrossRestart(t *testing.T) {
	s, _, cbClient, evClient, reqID, dir := setupCallbackEnv(t)
	convID := uuid.NewV4().String()
	if _, err := cbClient.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client:         domain.CallbackClientCodex,
		ConversationID: convID,
	}); err != nil {
		t.Fatal(err)
	}

	adapter := &stubAdapter{
		client:      domain.CallbackClientCodex,
		checkRep:    callbacks.CapabilityReport{Supported: true, TargetState: "idle"},
		dispatchRes: callbacks.DispatchResult{Outcome: domain.CallbackAttemptUnknown, UnknownReason: domain.CallbackUnknownTransportDisconnected},
	}
	unknownCh := make(chan callbacks.ReceiverEvent, 2)
	cursorPath := filepath.Join(dir, "cb-unk.cursor.json")
	rec, err := callbacks.NewReceiver(cbClient, evClient, adapter, callbacks.ReceiverOptions{
		Client:        domain.CallbackClientCodex,
		RequestID:     reqID,
		CursorFile:    cursorPath,
		RetryInterval: 50 * time.Millisecond,
		BackoffMin:    20 * time.Millisecond,
		BackoffMax:    40 * time.Millisecond,
		OnEvent: func(ev callbacks.ReceiverEvent) error {
			if ev.Type == "unknown" {
				unknownCh <- ev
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

	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "ask", RequestID: reqID, Actor: domain.Coordinator}, uuid.NewV4().String(), store.RequestInput{
		Question:       "Unknown outcome choice",
		Scope:          "cli",
		Options:        []string{"yes", "no"},
		Recommendation: "yes",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-unknownCh:
		if ev.UnknownReason != domain.CallbackUnknownTransportDisconnected || ev.Recovery == nil {
			t.Fatalf("expected unknown event with recovery guide, got %+v", ev)
		}
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for unknown event")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver 1 error: %v", err)
	}
	if adapter.count() != 1 {
		t.Fatalf("expected exactly 1 dispatch before unknown halt, got %d", adapter.count())
	}

	// Restart receiver: must emit recovery_required and NEVER re-dispatch.
	recoveryCh := make(chan callbacks.ReceiverEvent, 2)
	ctx2, cancel2 := context.WithCancel(t.Context())
	rec2, err := callbacks.NewReceiver(cbClient, evClient, adapter, callbacks.ReceiverOptions{
		Client:        domain.CallbackClientCodex,
		RequestID:     reqID,
		CursorFile:    cursorPath,
		RetryInterval: 50 * time.Millisecond,
		OnEvent: func(ev callbacks.ReceiverEvent) error {
			if ev.Type == "recovery_required" {
				recoveryCh <- ev
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done2 := make(chan error, 1)
	go func() { done2 <- rec2.Run(ctx2) }()
	select {
	case ev := <-recoveryCh:
		if ev.State != domain.CallbackStateUnknown || ev.Recovery == nil {
			cancel2()
			t.Fatalf("unexpected recovery_required event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		cancel2()
		t.Fatal("timed out waiting for recovery_required event after restart")
	}
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("restart receiver Run failed: %v", err)
	}
	if adapter.count() != 1 {
		t.Fatalf("unknown callback was blindly retried after restart: count=%d", adapter.count())
	}
}

func TestReceiverPreSendGuardAbortsAfterDaemonRestartWithoutLaunchOrOverwrite(t *testing.T) {
	s, _, cbClient, evClient, reqID, dir := setupCallbackEnv(t)
	convA := uuid.NewV4().String()
	convB := uuid.NewV4().String()
	bA, err := cbClient.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client:         domain.CallbackClientCodex,
		ConversationID: convA,
	})
	if err != nil {
		t.Fatal(err)
	}

	inResume := make(chan struct{})
	releaseResume := make(chan struct{})
	var once sync.Once
	adapter := &stubAdapter{
		client:      domain.CallbackClientCodex,
		checkRep:    callbacks.CapabilityReport{Supported: true, TargetState: "idle"},
		dispatchRes: callbacks.DispatchResult{Outcome: domain.CallbackAttemptAccepted, ClientRef: "turn-should-not-run"},
		beforeGuard: func() {
			once.Do(func() {
				close(inResume)
				<-releaseResume
			})
		},
	}
	abortedCh := make(chan callbacks.ReceiverEvent, 2)
	rec, err := callbacks.NewReceiver(cbClient, evClient, adapter, callbacks.ReceiverOptions{
		Client:        domain.CallbackClientCodex,
		RequestID:     reqID,
		CursorFile:    filepath.Join(dir, "cb-presend.cursor.json"),
		RetryInterval: 50 * time.Millisecond,
		OnEvent: func(ev callbacks.ReceiverEvent) error {
			if ev.Type == "dispatch_aborted" {
				abortedCh <- ev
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

	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "ask", RequestID: reqID, Actor: domain.Coordinator}, uuid.NewV4().String(), store.RequestInput{
		Question: "Pre-send guard choice", Scope: "cli", Options: []string{"a", "b"}, Recommendation: "a",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inResume:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for adapter resume phase")
	}

	// Simulate arteld crash+restart recovery while live receiver is inside thread/resume,
	// then rebind to convB before releasing resume!
	if err := s.RecoverCallbacks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := cbClient.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client:          domain.CallbackClientCodex,
		ConversationID:  convB,
		ExpectedVersion: &bA.Version,
	}); err != nil {
		t.Fatalf("rebind after RecoverCallbacks: %v", err)
	}
	close(releaseResume)

	var abortedEv callbacks.ReceiverEvent
	select {
	case abortedEv = <-abortedCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for dispatch_aborted event")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("receiver Run error: %v", err)
	}
	if adapter.count() != 0 {
		t.Fatalf("expected 0 launches after pre-send guard abort, got %d", adapter.count())
	}
	cbState, _, err := cbClient.GetCallbackState(t.Context(), abortedEv.CallbackID)
	if err != nil {
		t.Fatal(err)
	}
	if cbState.State != domain.CallbackStateUnknown || cbState.UnknownReason != domain.CallbackUnknownDaemonRestart {
		t.Fatalf("unknown/daemon_restart must not be overwritten after abort, got %+v", cbState)
	}
}
