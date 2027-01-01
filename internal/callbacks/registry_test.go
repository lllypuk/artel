package callbacks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

func testNormalizeRoomAddr(raw string) (string, bool) {
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "room:") {
		return "", false
	}
	slug := strings.TrimPrefix(lower, "room:")
	if len(slug) == 0 || len(slug) > 64 {
		return "", false
	}
	for i := range len(slug) {
		c := slug[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return "", false
		}
	}
	return "room:" + slug, true
}

type testMemAdapter struct {
	mu           sync.Mutex
	client       string
	normalizer   func(string) (string, bool)
	checkRep     CapabilityReport
	dispatchHook func(convID, payload string) DispatchResult
	beforeGuard  func()
	dispatches   []string
	checkConvs   []string
}

func (a *testMemAdapter) Client() string { return a.client }

func (a *testMemAdapter) Check(_ context.Context, convID string) CapabilityReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checkConvs = append(a.checkConvs, convID)
	rep := a.checkRep
	rep.Client = a.client
	rep.ConversationID = convID
	if a.normalizer != nil {
		if norm, ok := a.normalizer(convID); ok {
			rep.ConversationID = norm
		} else {
			rep.Supported = false
			rep.Reason = domain.CallbackFailureSessionUnavailable
			return rep
		}
	}
	return rep
}

func (a *testMemAdapter) Dispatch(ctx context.Context, convID, payload string, beforeSend PreSendGuard) DispatchResult {
	a.mu.Lock()
	pre := a.beforeGuard
	hook := a.dispatchHook
	norm := a.normalizer
	a.mu.Unlock()
	if norm != nil {
		if _, ok := norm(convID); !ok {
			return DispatchResult{
				Outcome:       domain.CallbackAttemptRetryableFailure,
				FailureReason: domain.CallbackFailureSessionUnavailable,
			}
		}
	}
	if !IsFixedCallbackPayload(payload) {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}
	}
	if pre != nil {
		pre()
	}
	if beforeSend == nil {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}
	}
	if err := beforeSend(ctx); err != nil {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}
	}
	a.mu.Lock()
	a.dispatches = append(a.dispatches, convID+"|"+payload)
	a.mu.Unlock()
	if hook != nil {
		return hook(convID, payload)
	}
	return DispatchResult{Outcome: domain.CallbackAttemptAccepted, ClientRef: "mem-turn-1"}
}

func (a *testMemAdapter) dispatchCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.dispatches)
}

func TestRegistryDefaultsRoutingAndValidation(t *testing.T) {
	// Visible failure: production registry maintains a second independent client
	// list that drifts from domain/store/arteld, enables unconfirmed clients,
	// routes a second adapter to Codex, accepts --codex-socket for non-codex
	// clients, or allows mismatched adapter.Client().
	def := DefaultRegistry()
	if def.Clients() != domain.DefaultCallbackClientRegistry() {
		t.Fatal("DefaultRegistry().Clients() must share the exact domain.DefaultCallbackClientRegistry() instance")
	}
	if got := def.SupportedClients(); !slices.Equal(got, []string{domain.CallbackClientCodex}) {
		t.Fatalf("DefaultRegistry supported clients = %v, want [codex]", got)
	}
	assertRegistryCompletenessChecks(t)
	for _, unreg := range []string{"agterm", "claude", "agy", "testchat"} {
		if def.Supports(unreg) {
			t.Fatalf("DefaultRegistry must not support %q", unreg)
		}
		if _, err := def.BuildAdapter(unreg, AdapterConfig{}); !errors.Is(err, ErrUnsupportedClient) {
			t.Fatalf("BuildAdapter(%q) err=%v, want ErrUnsupportedClient", unreg, err)
		}
	}

	// Codex requires explicit valid --codex-socket.
	if _, err := def.BuildAdapter(domain.CallbackClientCodex, AdapterConfig{}); err == nil {
		t.Fatal("expected missing codex socket to fail")
	}
	sock := filepath.Join(t.TempDir(), "codex.sock")
	builtCodex, err := def.BuildAdapter(domain.CallbackClientCodex, AdapterConfig{CodexSocket: sock, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("BuildAdapter(codex): %v", err)
	}
	if _, ok := builtCodex.(CodexAppServerAdapter); !ok || builtCodex.Client() != domain.CallbackClientCodex {
		t.Fatalf("expected CodexAppServerAdapter, got %T (%q)", builtCodex, builtCodex.Client())
	}

	// Extended test registry routes testchat to its own adapter (never Codex) and rejects --codex-socket.
	mem := &testMemAdapter{client: "testchat", normalizer: testNormalizeRoomAddr, checkRep: CapabilityReport{Supported: true, TargetState: "idle"}}
	ext, err := def.With(AdapterRegistration{
		Spec:  domain.CallbackClientSpec{Name: "testchat", NormalizeConversationID: testNormalizeRoomAddr},
		Build: func(AdapterConfig) (Adapter, error) { return mem, nil },
	})
	if err != nil {
		t.Fatalf("With(testchat): %v", err)
	}
	if def.Supports("testchat") {
		t.Fatal("extending DefaultRegistry must not mutate production defaults")
	}
	if _, err := ext.BuildAdapter("testchat", AdapterConfig{CodexSocket: sock}); err == nil {
		t.Fatal("expected --codex-socket to be rejected for non-codex client")
	}
	builtTest, err := ext.BuildAdapter("testchat", AdapterConfig{Timeout: time.Second})
	if err != nil {
		t.Fatalf("BuildAdapter(testchat): %v", err)
	}
	if builtTest != mem || builtTest.Client() != "testchat" {
		t.Fatalf("expected testchat adapter, got %T (%q)", builtTest, builtTest.Client())
	}

	// Mismatched adapter.Client() fails closed.
	badReg, err := def.With(AdapterRegistration{
		Spec:  domain.CallbackClientSpec{Name: "misrouted", NormalizeConversationID: testNormalizeRoomAddr},
		Build: func(AdapterConfig) (Adapter, error) { return CodexAppServerAdapter{Socket: sock}, nil },
	})
	if err != nil {
		t.Fatalf("With(misrouted): %v", err)
	}
	if _, err := badReg.BuildAdapter("misrouted", AdapterConfig{}); err == nil {
		t.Fatal("expected adapter client mismatch to fail")
	}
}

func assertRegistryCompletenessChecks(t *testing.T) {
	t.Helper()
	extClients, err := domain.DefaultCallbackClientRegistry().With(domain.CallbackClientSpec{
		Name:                    "testchat",
		NormalizeConversationID: testNormalizeRoomAddr,
	})
	if err != nil {
		t.Fatalf("With(testchat): %v", err)
	}
	// Missing builder for a client present in domain must fail.
	if _, err := newRegistryForClients(extClients, defaultAdapterBuilders()); err == nil {
		t.Fatal("expected missing adapter builder for domain client to fail completeness check")
	}
	// Extra builder for a client absent from domain must fail.
	extraBuilders := defaultAdapterBuilders()
	extraBuilders["ghost"] = func(AdapterConfig) (Adapter, error) { return nil, nil }
	if _, err := newRegistryForClients(domain.DefaultCallbackClientRegistry(), extraBuilders); err == nil {
		t.Fatal("expected extra adapter builder outside domain client registry to fail completeness check")
	}
	// Matching builders bind directly to extClients without creating a second copy.
	matchedBuilders := defaultAdapterBuilders()
	matchedBuilders["testchat"] = func(AdapterConfig) (Adapter, error) {
		return &testMemAdapter{client: "testchat", normalizer: testNormalizeRoomAddr}, nil
	}
	bound, err := newRegistryForClients(extClients, matchedBuilders)
	if err != nil {
		t.Fatalf("newRegistryForClients(matched): %v", err)
	}
	if bound.Clients() != extClients {
		t.Fatal("newRegistryForClients must retain exact domain CallbackClientRegistry pointer")
	}
}

func setupMultiClientCallbackEnv(t *testing.T, reg *Registry) (*store.Store, *Client, *requestevents.Client, string, string) {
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
	s.SetCallbackClients(reg.Clients())

	token := strings.Repeat("d", 64)
	a := app.New(s)
	srvCtx, srvCancel := context.WithCancel(t.Context())
	t.Cleanup(srvCancel)
	var handler http.Handler
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	handler = api.Protect(token, srv.Listener.Addr().String(), api.New(srvCtx, s))
	t.Cleanup(srv.Close)

	projRoot := filepath.Join(dir, "repo")
	if err := os.MkdirAll(projRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	pRes, err := a.Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     new("MultiClientProj"),
		RootPath: new(projRoot),
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj struct{ ID string }
	if err := json.Unmarshal(pRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	cbClient, err := NewClient(localtest.Daemon(t, srv.URL), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cbClient.Close)
	evClient, err := requestevents.NewClient(localtest.Daemon(t, srv.URL), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(evClient.Close)
	return s, cbClient, evClient, proj.ID, dir
}

func mustCreateAndStartReq(t *testing.T, s *store.Store, projID, goal string) string {
	t.Helper()
	rRes, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projID, Goal: goal,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(rRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "start", RequestID: req.ID, Actor: domain.Coordinator}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	return req.ID
}

func mustAskCallbackDecision(t *testing.T, s *store.Store, reqID, question string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "ask", RequestID: reqID, Actor: domain.Coordinator}, uuid.NewV4().String(), store.RequestInput{
		Question: question, Scope: "callbacks", Options: []string{"opt-a", "opt-b"}, Recommendation: "opt-a",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMultiClientAcceptanceCodexAndSecondTestAdapter(t *testing.T) {
	// Visible failure: adding a second adapter with a non-UUID address breaks
	// busy-session deferral, reconnect deduplication, unknown-outcome halt +
	// recovery guidance, PreSendGuard abort, or same-address isolation with Codex.
	sharedUUID := uuid.NewV4().String()

	resumeEntered := make(chan struct{})
	releaseCodex := make(chan struct{})
	var resumeOnce sync.Once
	fakeCodex := startFakeCodexServer(t, sharedUUID, fakeCodexBehavior{
		threadStatus: "idle",
		onResumeReplied: func() {
			resumeOnce.Do(func() { close(resumeEntered) })
			<-releaseCodex
		},
	})

	altAdapter := &testMemAdapter{
		client:   "altclient",
		checkRep: CapabilityReport{Supported: true, TargetState: "idle"},
	}
	roomAdapter := &testMemAdapter{
		client:     "testchat",
		normalizer: testNormalizeRoomAddr,
		checkRep:   CapabilityReport{Supported: true, TargetState: "idle"},
	}

	reg, err := DefaultRegistry().With(
		AdapterRegistration{
			Spec:  domain.CallbackClientSpec{Name: "testchat", NormalizeConversationID: testNormalizeRoomAddr},
			Build: func(AdapterConfig) (Adapter, error) { return roomAdapter, nil },
		},
		AdapterRegistration{
			Spec: domain.CallbackClientSpec{
				Name: "altclient",
				NormalizeConversationID: func(raw string) (string, bool) {
					lower := strings.ToLower(raw)
					if !domain.ValidCallbackConversationID(lower) {
						return "", false
					}
					return lower, true
				},
			},
			Build: func(AdapterConfig) (Adapter, error) { return altAdapter, nil },
		},
	)
	if err != nil {
		t.Fatalf("build test registry: %v", err)
	}

	s, cbClient, evClient, projID, dir := setupMultiClientCallbackEnv(t, reg)

	// Scenario A: Same-address isolation between real CodexAppServerAdapter (fake WS) and altclient.
	verifyCrossClientSameAddressIsolation(t, reg, s, cbClient, evClient, projID, dir, fakeCodex, altAdapter, sharedUUID, resumeEntered, releaseCodex)

	// Scenario B: Non-UUID testchat (room:alpha-42) handles busy -> unavailable/reconnect -> single delivery without duplicate on restart.
	verifyNonUUIDBusyReconnectNoDuplicate(t, reg, s, cbClient, evClient, projID, dir, roomAdapter)

	// Scenario C: Non-UUID testchat (room:beta-99 / room:gamma-77) halts on unknown with RecoveryGuide and honors PreSendGuard on daemon restart.
	verifyNonUUIDUnknownStopAndPreSendGuard(t, reg, s, cbClient, evClient, projID, dir)
}

func startTestReceiver(
	t *testing.T,
	cbClient *Client,
	evClient *requestevents.Client,
	adapter Adapter,
	clients *domain.CallbackClientRegistry,
	reqID, cursorPath, wantEvent string,
) (context.CancelFunc, <-chan ReceiverEvent, <-chan error) {
	t.Helper()
	evCh := make(chan ReceiverEvent, 4)
	rec, err := NewReceiver(cbClient, evClient, adapter, ReceiverOptions{
		Client:        adapter.Client(),
		Clients:       clients,
		RequestID:     reqID,
		CursorFile:    cursorPath,
		RetryInterval: 40 * time.Millisecond,
		BackoffMin:    20 * time.Millisecond,
		BackoffMax:    80 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			if ev.Type == wantEvent {
				evCh <- ev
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
	return cancel, evCh, done
}

func waitReceiverEvent(t *testing.T, ch <-chan ReceiverEvent, label string) ReceiverEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return ReceiverEvent{}
	}
}

func stopTestReceiver(t *testing.T, cancel context.CancelFunc, done <-chan error, label string) {
	t.Helper()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("%s receiver error: %v", label, err)
	}
}

func verifyCrossClientSameAddressIsolation(
	t *testing.T,
	reg *Registry,
	s *store.Store,
	cbClient *Client,
	evClient *requestevents.Client,
	projID, dir string,
	fakeCodex *fakeCodexServer,
	altAdapter *testMemAdapter,
	sharedUUID string,
	resumeEntered, releaseCodex chan struct{},
) {
	t.Helper()
	reqCodex := mustCreateAndStartReq(t, s, projID, "SECRET_CODEX_GOAL")
	reqAlt := mustCreateAndStartReq(t, s, projID, "SECRET_ALT_GOAL")

	if _, err := cbClient.PutBinding(t.Context(), reqCodex, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: sharedUUID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cbClient.PutBinding(t.Context(), reqAlt, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: "altclient", ConversationID: sharedUUID,
	}); err != nil {
		t.Fatal(err)
	}

	codexAdapter, err := reg.BuildAdapter(domain.CallbackClientCodex, AdapterConfig{CodexSocket: fakeCodex.socketPath, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	builtAlt, err := reg.BuildAdapter("altclient", AdapterConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}

	codexCancel, codexAccepted, codexDone := startTestReceiver(t, cbClient, evClient, codexAdapter, reg.Clients(), reqCodex, filepath.Join(dir, "codex.cursor.json"), "accepted")
	defer codexCancel()

	mustAskCallbackDecision(t, s, reqCodex, "Codex decision")
	select {
	case <-resumeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for codex adapter to hold dispatching reservation")
	}

	// While (codex, sharedUUID) is actively dispatching, (altclient, sharedUUID) must deliver freely.
	altCancel, altAccepted, altDone := startTestReceiver(t, cbClient, evClient, builtAlt, reg.Clients(), reqAlt, filepath.Join(dir, "alt.cursor.json"), "accepted")
	defer altCancel()

	mustAskCallbackDecision(t, s, reqAlt, "AltClient decision")
	altEv := waitReceiverEvent(t, altAccepted, "altclient accepted (must not be blocked by codex)")
	if altEv.Client != "altclient" || altEv.ConversationID != sharedUUID {
		t.Fatalf("unexpected altclient accepted event: %+v", altEv)
	}
	stopTestReceiver(t, altCancel, altDone, "altclient")
	if altAdapter.dispatchCount() != 1 {
		t.Fatalf("expected 1 altclient dispatch, got %d", altAdapter.dispatchCount())
	}

	// Release Codex and verify it completes cleanly with 1 turn/start.
	close(releaseCodex)
	codexEv := waitReceiverEvent(t, codexAccepted, "codex accepted")
	if codexEv.Client != domain.CallbackClientCodex || codexEv.ConversationID != sharedUUID {
		t.Fatalf("unexpected codex accepted event: %+v", codexEv)
	}
	stopTestReceiver(t, codexCancel, codexDone, "codex")
	fakeCodex.mu.Lock()
	turns := fakeCodex.turnCount
	fakeCodex.mu.Unlock()
	if turns != 1 {
		t.Fatalf("expected 1 codex turn/start, got %d", turns)
	}
}

func verifyNonUUIDBusyReconnectNoDuplicate(
	t *testing.T,
	reg *Registry,
	s *store.Store,
	cbClient *Client,
	evClient *requestevents.Client,
	projID, dir string,
	roomAdapter *testMemAdapter,
) {
	t.Helper()
	reqID := mustCreateAndStartReq(t, s, projID, "SECRET_ROOM_CANARY_4B")
	binding, err := cbClient.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: "testchat", ConversationID: "ROOM:Alpha-42",
	})
	if err != nil {
		t.Fatal(err)
	}
	if binding.ConversationID != "room:alpha-42" {
		t.Fatalf("expected normalized room:alpha-42, got %q", binding.ConversationID)
	}

	var calls int
	roomAdapter.mu.Lock()
	roomAdapter.dispatchHook = func(convID, payload string) DispatchResult {
		if convID != "room:alpha-42" || strings.Contains(payload, "SECRET_ROOM_CANARY_4B") {
			t.Errorf("unexpected convID %q or leaked secret in payload %q", convID, payload)
		}
		calls++
		switch calls {
		case 1:
			return DispatchResult{Outcome: domain.CallbackAttemptRetryableFailure, FailureReason: domain.CallbackFailureSessionBusy}
		case 2:
			return DispatchResult{Outcome: domain.CallbackAttemptRetryableFailure, FailureReason: domain.CallbackFailureClientUnavailable}
		default:
			return DispatchResult{Outcome: domain.CallbackAttemptAccepted, ClientRef: "room-turn-1"}
		}
	}
	roomAdapter.mu.Unlock()

	cursorPath := filepath.Join(dir, "room.cursor.json")
	cancel, acceptedCh, done := startTestReceiver(t, cbClient, evClient, roomAdapter, reg.Clients(), reqID, cursorPath, "accepted")
	mustAskCallbackDecision(t, s, reqID, "Room decision")
	accEv := waitReceiverEvent(t, acceptedCh, "room adapter accepted")
	stopTestReceiver(t, cancel, done, "room")
	if calls != 3 || accEv.ConversationID != "room:alpha-42" {
		t.Fatalf("expected busy -> unavailable -> accepted (3 attempts) on room:alpha-42, got calls=%d ev=%+v", calls, accEv)
	}

	assertRoomAckConfirmAndNoReplay(t, reg, cbClient, evClient, roomAdapter, reqID, accEv.CallbackID, cursorPath)
}

func assertRoomAckConfirmAndNoReplay(
	t *testing.T,
	reg *Registry,
	cbClient *Client,
	evClient *requestevents.Client,
	roomAdapter *testMemAdapter,
	reqID, cbID, cursorPath string,
) {
	t.Helper()
	cur, _, err := cbClient.GetCallbackState(t.Context(), cbID)
	if err != nil {
		t.Fatal(err)
	}
	proc, err := cbClient.AckProcessing(t.Context(), cur.ID, uuid.NewV4().String(), cur.Version)
	if err != nil {
		t.Fatalf("AckProcessing: %v", err)
	}
	replied, err := cbClient.ConfirmReply(t.Context(), proc.ID, uuid.NewV4().String(), proc.Version)
	if err != nil || replied.State != domain.CallbackStateReplied {
		t.Fatalf("ConfirmReply: %+v err=%v", replied, err)
	}

	beforeRestart := roomAdapter.dispatchCount()
	rec2, err := NewReceiver(cbClient, evClient, roomAdapter, ReceiverOptions{
		Client: "testchat", Clients: reg.Clients(), RequestID: reqID, CursorFile: cursorPath,
		RetryInterval: 40 * time.Millisecond, BackoffMin: 20 * time.Millisecond, BackoffMax: 60 * time.Millisecond,
		OnEvent: func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel2()
	if err := rec2.Run(ctx2); err != nil {
		t.Fatalf("restarted room receiver error: %v", err)
	}
	if roomAdapter.dispatchCount() != beforeRestart {
		t.Fatalf("restarted receiver duplicated delivery: before=%d after=%d", beforeRestart, roomAdapter.dispatchCount())
	}
}

func verifyNonUUIDUnknownStopAndPreSendGuard(
	t *testing.T,
	reg *Registry,
	s *store.Store,
	cbClient *Client,
	evClient *requestevents.Client,
	projID, dir string,
) {
	t.Helper()
	verifyNonUUIDUnknownStop(t, reg, s, cbClient, evClient, projID, dir)
	verifyNonUUIDPreSendGuardAbort(t, reg, s, cbClient, evClient, projID, dir)
}

func verifyNonUUIDUnknownStop(
	t *testing.T,
	reg *Registry,
	s *store.Store,
	cbClient *Client,
	evClient *requestevents.Client,
	projID, dir string,
) {
	t.Helper()
	reqUnk := mustCreateAndStartReq(t, s, projID, "Unknown room goal")
	if _, err := cbClient.PutBinding(t.Context(), reqUnk, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: "testchat", ConversationID: "room:beta-99",
	}); err != nil {
		t.Fatal(err)
	}
	unkAdapter := &testMemAdapter{
		client: "testchat", normalizer: testNormalizeRoomAddr,
		checkRep: CapabilityReport{Supported: true, TargetState: "idle"},
		dispatchHook: func(string, string) DispatchResult {
			return DispatchResult{Outcome: domain.CallbackAttemptUnknown, UnknownReason: domain.CallbackUnknownTransportDisconnected}
		},
	}
	unkCursor := filepath.Join(dir, "room-unk.cursor.json")
	cancel, unkCh, done := startTestReceiver(t, cbClient, evClient, unkAdapter, reg.Clients(), reqUnk, unkCursor, "unknown")
	mustAskCallbackDecision(t, s, reqUnk, "Unknown outcome test")
	unkEv := waitReceiverEvent(t, unkCh, "room unknown")
	time.Sleep(120 * time.Millisecond)
	stopTestReceiver(t, cancel, done, "unknown")
	if unkAdapter.dispatchCount() != 1 || unkEv.Recovery == nil || !strings.Contains(unkEv.Recovery.Warning, "room:beta-99") {
		t.Fatalf("expected 1 dispatch and non-nil recovery for room:beta-99, count=%d ev=%+v", unkAdapter.dispatchCount(), unkEv)
	}
	details, err := FetchCallbackDetailsWithRegistry(t.Context(), cbClient, reg.Clients(), unkEv.CallbackID)
	if err != nil || details.Recovery == nil || !strings.Contains(details.Recovery.Warning, "room:beta-99") {
		t.Fatalf("expected non-nil recovery in FetchCallbackDetailsWithRegistry, details=%+v err=%v", details, err)
	}

	cancelR, recSurf, doneR := startTestReceiver(t, cbClient, evClient, unkAdapter, reg.Clients(), reqUnk, unkCursor, "recovery_required")
	surfEv := waitReceiverEvent(t, recSurf, "recovery_required")
	stopTestReceiver(t, cancelR, doneR, "restarted unknown")
	if surfEv.Recovery == nil || !strings.Contains(surfEv.Recovery.Warning, "room:beta-99") {
		t.Fatalf("expected recovery_required with room:beta-99, got %+v", surfEv)
	}
	if unkAdapter.dispatchCount() != 1 {
		t.Fatalf("unknown callback must never auto-retry across restart; count=%d", unkAdapter.dispatchCount())
	}
}

func verifyNonUUIDPreSendGuardAbort(
	t *testing.T,
	reg *Registry,
	s *store.Store,
	cbClient *Client,
	evClient *requestevents.Client,
	projID, dir string,
) {
	t.Helper()
	reqGuard := mustCreateAndStartReq(t, s, projID, "PreSendGuard room goal")
	if _, err := cbClient.PutBinding(t.Context(), reqGuard, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: "testchat", ConversationID: "room:gamma-77",
	}); err != nil {
		t.Fatal(err)
	}
	guardAdapter := &testMemAdapter{
		client: "testchat", normalizer: testNormalizeRoomAddr,
		checkRep: CapabilityReport{Supported: true, TargetState: "idle"},
		beforeGuard: func() {
			if err := s.RecoverCallbacks(context.Background()); err != nil {
				t.Errorf("RecoverCallbacks before guard: %v", err)
			}
		},
	}
	cancelG, abortedCh, doneG := startTestReceiver(t, cbClient, evClient, guardAdapter, reg.Clients(), reqGuard, filepath.Join(dir, "room-guard.cursor.json"), "dispatch_aborted")
	mustAskCallbackDecision(t, s, reqGuard, "PreSendGuard test")
	ev := waitReceiverEvent(t, abortedCh, "dispatch_aborted")
	stopTestReceiver(t, cancelG, doneG, "guard")
	if ev.ConversationID != "room:gamma-77" {
		t.Fatalf("unexpected dispatch_aborted event: %+v", ev)
	}
	if guardAdapter.dispatchCount() != 0 {
		t.Fatalf("PreSendGuard must abort external send before launch; got %d dispatches", guardAdapter.dispatchCount())
	}
}

// Observable failure (Revmux 03-final #6): card review callback alerts
// (including participantless below-limit degraded card reviews) MUST resolve
// via /cards/{card}/reviews/{review} and emit --card in Commands.ShowReview.
func TestFetchCallbackDetailsCardReviewAlert(t *testing.T) {
	cbID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	rvID := uuid.NewV4().String()
	sha := strings.Repeat("b", 40)
	var hitCardEndpoint, hitReqEndpoint bool

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/acp/v1/callbacks/" + cbID:
			_ = json.NewEncoder(w).Encode(domain.RequestCallbackDetail{
				Callback: domain.RequestCallback{
					ID: cbID, RequestID: reqID, Kind: domain.CallbackKindWorkBlocked,
					SourceID: domain.CardReviewSourceID(cardID, rvID), BlockSource: domain.RequestBlockSourceReview,
					Participant: "", ReviewID: rvID, ReviewState: string(domain.RequestReviewDegraded),
					State: domain.CallbackStateAccepted, Version: 2,
				},
			})
		case "/acp/v1/requests/" + reqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: reqID, State: "in_progress", ProtocolVersion: domain.RequestProtocolTaskResult})
		case "/acp/v1/requests/" + reqID + "/cards/" + cardID + "/reviews/" + rvID:
			hitCardEndpoint = true
			_ = json.NewEncoder(w).Encode(domain.CardReview{
				ID: rvID, RequestID: reqID, CardID: cardID, ResultVersion: 1, Round: 1, Cycle: 1,
				State: domain.RequestReviewDegraded, BaseRevision: sha, HeadRevision: sha,
			})
		case "/acp/v1/requests/" + reqID + "/reviews/" + rvID:
			hitReqEndpoint = true
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	client, err := NewClient(localtest.Daemon(t, srv.URL), "tok")
	if err != nil {
		t.Fatal(err)
	}
	det, err := FetchCallbackDetails(t.Context(), client, cbID)
	if err != nil {
		t.Fatalf("FetchCallbackDetails: %v", err)
	}
	if !hitCardEndpoint || hitReqEndpoint {
		t.Fatalf("expected card-scoped review endpoint only, hitCard=%v hitReq=%v", hitCardEndpoint, hitReqEndpoint)
	}
	if det.Review == nil || det.Review.ID != rvID || det.Review.State != domain.RequestReviewDegraded {
		t.Fatalf("expected populated Review from CardReview endpoint, got %+v", det.Review)
	}
	wantCmd := "artelctl requests review --request " + reqID + " --card " + cardID + " --review " + rvID
	if det.Commands.ShowReview != wantCmd {
		t.Fatalf("expected Commands.ShowReview=%q, got %q", wantCmd, det.Commands.ShowReview)
	}
}
