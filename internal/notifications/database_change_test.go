package notifications

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

func startNotifTLSFixture(t *testing.T, ownerDir, address, database string, handler http.HandlerFunc) (*http.Server, string) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	actualAddr := listener.Addr().String()
	record, cfg, err := local.NewDaemonTLS(actualAddr, database)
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
			t.Errorf("stop notification TLS fixture: %v", err)
		}
	})
	return srv, actualAddr
}

func writeNotifSSEEvent(w http.ResponseWriter, ev domain.RequestEvent) {
	raw, err := json.Marshal(ev)
	if err != nil {
		panic(err)
	}
	_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Kind, raw)
	w.(http.Flusher).Flush()
}

func waitForNotifCursorSeq(t *testing.T, path string, wantSeq int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		saved, exists, err := requestevents.LoadCursor(path)
		if err == nil && exists && saved.LastSeq == wantSeq {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for cursor seq %d at %s", wantSeq, path)
}

func waitForNotifBool(t *testing.T, flag *atomic.Bool, label string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !flag.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !flag.Load() {
		t.Fatalf("timed out waiting for %s", label)
	}
}

func assertNotifCursorReleased(t *testing.T, cursorFile, wantDB string) {
	t.Helper()
	saved, exists, err := requestevents.LoadCursor(cursorFile)
	if err != nil || !exists || saved.InstanceID != wantDB {
		t.Fatalf("cursor must preserve db %s, got exists=%v err=%v cursor=%+v", wantDB, exists, err, saved)
	}
	cursorLock, err := local.AcquireFileLock(cursorFile)
	if err != nil {
		t.Fatalf("cursor lock still held after reset_required exit: %v", err)
	}
	if err := cursorLock.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertNoNotifPendingState(t *testing.T, recv *Receiver) {
	t.Helper()
	recv.mu.Lock()
	pendingClaims, pendingReports := len(recv.pendingClaims), len(recv.pendingReports)
	recv.mu.Unlock()
	if pendingClaims != 0 || pendingReports != 0 {
		t.Fatalf("DB change left false pending state: pendingClaims=%d pendingReports=%d", pendingClaims, pendingReports)
	}
}

func newNotifClientsInOwnerDir(t *testing.T, ownerDir, token string) (*Client, *requestevents.Client) {
	t.Helper()
	conn, err := local.DiscoverDaemonIn("", ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(conn, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	eventClient, err := client.Events()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eventClient.Close)
	return client, eventClient
}

func makeNotifCardDoneEvent(dbID, reqID, projID string, seq int64) domain.RequestEvent {
	return domain.RequestEvent{
		InstanceID:  dbID,
		EventID:     uuid.NewV4().String(),
		Seq:         seq,
		Kind:        domain.RequestEventCardDone,
		RequestID:   reqID,
		ProjectID:   projID,
		CardID:      uuid.NewV4().String(),
		CardVersion: 1,
		Revision:    strings.Repeat("a", 40),
		OccurredAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func TestClientDatabaseChangeErrorClassification(t *testing.T) {
	wrappedReset := fmt.Errorf("outer: %w", requestevents.ErrResetRequired)
	wrappedDBChanged := fmt.Errorf("local API unavailable: %w", local.ErrDaemonDatabaseChanged)
	wrappedAPIReset := fmt.Errorf("outer: %w", &APIError{Status: http.StatusConflict, Code: "reset_required", Message: "instance changed"})
	transientNet := fmt.Errorf("local API unavailable: %w", errors.New("connection refused"))

	for _, err := range []error{
		requestevents.ErrResetRequired,
		wrappedReset,
		local.ErrDaemonDatabaseChanged,
		wrappedDBChanged,
		&APIError{Status: http.StatusConflict, Code: "reset_required"},
		wrappedAPIReset,
	} {
		if !IsResetRequired(err) {
			t.Fatalf("expected IsResetRequired(%v) == true", err)
		}
		if IsTransient(err) {
			t.Fatalf("expected IsTransient(%v) == false", err)
		}
	}
	for _, err := range []error{
		transientNet,
		&APIError{Status: http.StatusTooManyRequests, Code: "rate_limited"},
		&APIError{Status: http.StatusServiceUnavailable, Code: "daemon_unavailable"},
	} {
		if IsResetRequired(err) {
			t.Fatalf("expected IsResetRequired(%v) == false", err)
		}
		if !IsTransient(err) {
			t.Fatalf("expected IsTransient(%v) == true", err)
		}
	}
	for _, err := range []error{nil, context.Canceled, ErrResponseTooLarge, &APIError{Status: http.StatusConflict, Code: "conflict"}} {
		if IsTransient(err) {
			t.Fatalf("non-transient error %v classified as transient", err)
		}
	}
}

func TestClientDatabaseChangeTransportMapping(t *testing.T) {
	ownerDir := filepath.Join(t.TempDir(), "owner")
	db1 := uuid.NewV4().String()
	db2 := uuid.NewV4().String()
	token := strings.Repeat("e", 64)
	emptyHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"instance_id":%q,"notifications":[],"has_more":false,"next_after":0}`, db1)
	}

	srv1, addr1 := startNotifTLSFixture(t, ownerDir, "127.0.0.1:0", db1, emptyHandler)
	client, _ := newNotifClientsInOwnerDir(t, ownerDir, token)

	if _, instID, err := client.ListAllNotifications(t.Context(), store.NotificationQuery{}); err != nil || instID != db1 {
		t.Fatalf("initial ListAllNotifications failed: inst=%q err=%v", instID, err)
	}

	if err := srv1.Close(); err != nil {
		t.Fatal(err)
	}
	client.Close()
	srv1b, _ := startNotifTLSFixture(t, ownerDir, addr1, db1, emptyHandler)
	if _, instID, err := client.ListAllNotifications(t.Context(), store.NotificationQuery{}); err != nil || instID != db1 {
		t.Fatalf("same-DB rotated-cert reconnect failed: inst=%q err=%v", instID, err)
	}
	if err := srv1b.Close(); err != nil {
		t.Fatal(err)
	}
	client.Close()

	var foreignHits atomic.Int64
	startNotifTLSFixture(t, ownerDir, "127.0.0.1:0", db2, func(w http.ResponseWriter, _ *http.Request) {
		foreignHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	})

	_, _, err := client.ListAllNotifications(t.Context(), store.NotificationQuery{})
	if !errors.Is(err, requestevents.ErrResetRequired) || !IsResetRequired(err) || IsTransient(err) {
		t.Fatalf("expected requestevents.ErrResetRequired on DB+port change, got %v", err)
	}
	if foreignHits.Load() != 0 {
		t.Fatalf("foreign database listener received %d requests", foreignHits.Load())
	}
}

func TestReceiverDatabaseChangeDuringReconcileListWithOpenSSE(t *testing.T) {
	ownerDir := filepath.Join(t.TempDir(), "owner")
	db1 := uuid.NewV4().String()
	db2 := uuid.NewV4().String()
	token := strings.Repeat("f", 64)
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()

	ev1 := makeNotifCardDoneEvent(db1, reqID, projID, 1)
	ev2 := domain.RequestEvent{
		InstanceID: db1, EventID: uuid.NewV4().String(), Seq: 2,
		Kind: domain.RequestEventDecisionRequested, RequestID: reqID, ProjectID: projID,
		DecisionID: uuid.NewV4().String(), OccurredAt: time.Now().UTC().Format(time.RFC3339Nano),
	}

	sendEv2 := make(chan struct{})
	var initialReconcileDone atomic.Bool
	startNotifTLSFixture(t, ownerDir, "127.0.0.1:0", db1, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Artel-Instance-ID", db1)
			writeNotifSSEEvent(w, ev1)
			select {
			case <-sendEv2:
				writeNotifSSEEvent(w, ev2)
			case <-r.Context().Done():
				return
			}
			<-r.Context().Done()
		case "/acp/v1/notifications":
			if r.URL.Query().Get("state") == domain.NotificationStateDelivering {
				initialReconcileDone.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"instance_id":%q,"notifications":[],"has_more":false,"next_after":0}`, db1)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	client, eventClient := newNotifClientsInOwnerDir(t, ownerDir, token)
	cursorFile := filepath.Join(t.TempDir(), "priv", "cursor.json")
	sender := &fakeSender{}
	recv, err := NewReceiver(client, eventClient, sender, ReceiverOptions{
		Client: domain.NotificationClientAgterm, RequestID: reqID, CursorFile: cursorFile,
		ReceiverID: "notif-reset-list", RetryInterval: time.Hour,
		BackoffMin: 10 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
		OnEvent: func(ReceiverEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- recv.Run(ctx) }()

	waitForNotifCursorSeq(t, cursorFile, 1)
	waitForNotifBool(t, &initialReconcileDone, "initial notification reconcile")

	var foreignHits atomic.Int64
	startNotifTLSFixture(t, ownerDir, "127.0.0.1:0", db2, func(w http.ResponseWriter, _ *http.Request) {
		foreignHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	})
	close(sendEv2)

	select {
	case runErr := <-done:
		if !errors.Is(runErr, requestevents.ErrResetRequired) {
			t.Fatalf("expected requestevents.ErrResetRequired, got %v", runErr)
		}
	case <-ctx.Done():
		t.Fatal("notification receiver did not exit on DB change during reconcile list")
	}

	if foreignHits.Load() != 0 || sender.count() != 0 {
		t.Fatalf("unexpected foreign hits or sends: foreign=%d sends=%d", foreignHits.Load(), sender.count())
	}
	assertNoNotifPendingState(t, recv)
	assertNotifCursorReleased(t, cursorFile, db1)
}

func TestReceiverDatabaseChangeDuringClaimWithOpenSSE(t *testing.T) {
	ownerDir := filepath.Join(t.TempDir(), "owner")
	db1 := uuid.NewV4().String()
	db2 := uuid.NewV4().String()
	token := strings.Repeat("9", 64)
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	bindingID := uuid.NewV4().String()
	sessionID := uuid.NewV4().String()
	decID := uuid.NewV4().String()

	binding := domain.NotificationBinding{
		ID: bindingID, RequestID: reqID, ProjectID: projID,
		Client: domain.NotificationClientAgterm, SessionID: sessionID,
		DeliveryMode: domain.NotificationModeNotifyOnly, Status: domain.NotificationBindingActive, Version: 1,
	}
	pendingNotif := domain.RequestNotification{
		ID: uuid.NewV4().String(), RequestID: reqID, ProjectID: projID, BindingID: bindingID,
		Client: domain.NotificationClientAgterm, SessionID: sessionID,
		DeliveryMode: domain.NotificationModeNotifyOnly, Kind: domain.NotificationKindDecisionRequested,
		DecisionID: decID, State: domain.NotificationStatePending, Version: 1,
	}
	ev1 := makeNotifCardDoneEvent(db1, reqID, projID, 1)

	var switchOnce sync.Once
	var foreignHits, staleClaimHits atomic.Int64
	startNotifTLSFixture(t, ownerDir, "127.0.0.1:0", db1, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Artel-Instance-ID", db1)
			writeNotifSSEEvent(w, ev1)
			<-r.Context().Done()
		case r.URL.Path == "/acp/v1/requests/"+reqID+"/notification-binding":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(binding)
		case r.URL.Path == "/acp/v1/notifications":
			items := []domain.RequestNotification{}
			if r.URL.Query().Get("state") == domain.NotificationStatePending {
				items = []domain.RequestNotification{pendingNotif}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(store.NotificationPage{InstanceID: db1, Notifications: items})
		case r.URL.Path == "/acp/v1/requests/"+reqID+"/decisions":
			switchOnce.Do(func() {
				startNotifTLSFixture(t, ownerDir, "127.0.0.1:0", db2, func(fw http.ResponseWriter, _ *http.Request) {
					foreignHits.Add(1)
					fw.WriteHeader(http.StatusForbidden)
				})
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":      []domain.RequestDecision{{ID: decID, RequestID: reqID}},
				"next_after": 0,
			})
		case strings.HasSuffix(r.URL.Path, "/claim"):
			staleClaimHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	client, eventClient := newNotifClientsInOwnerDir(t, ownerDir, token)
	cursorFile := filepath.Join(t.TempDir(), "priv", "cursor.json")
	sender := &fakeSender{}
	var sawClaimError atomic.Bool
	recv, err := NewReceiver(client, eventClient, sender, ReceiverOptions{
		Client: domain.NotificationClientAgterm, RequestID: reqID, CursorFile: cursorFile,
		ReceiverID: "notif-reset-claim", RetryInterval: 25 * time.Millisecond,
		BackoffMin: 10 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
		OnEvent: func(ev ReceiverEvent) error {
			if ev.Type == "claim_error" {
				sawClaimError.Store(true)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if runErr := recv.Run(ctx); !errors.Is(runErr, requestevents.ErrResetRequired) {
		t.Fatalf("expected requestevents.ErrResetRequired on claim DB change, got %v", runErr)
	}
	if foreignHits.Load() != 0 || staleClaimHits.Load() != 0 || sender.count() != 0 || sawClaimError.Load() {
		t.Fatalf("unexpected activity on claim DB change: foreign=%d staleClaim=%d sends=%d claimErr=%v",
			foreignHits.Load(), staleClaimHits.Load(), sender.count(), sawClaimError.Load())
	}
	assertNoNotifPendingState(t, recv)
	assertNotifCursorReleased(t, cursorFile, db1)
}
