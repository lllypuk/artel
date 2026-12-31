package requestevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestCursorLoadSaveAndValidation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	cursorPath := filepath.Join(dir, "cursor.json")

	// Missing cursor returns exists=false without error.
	if _, exists, err := LoadCursor(cursorPath); err != nil || exists {
		t.Fatalf("missing cursor: exists=%v err=%v", exists, err)
	}

	inst := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	evID := uuid.NewV4().String()
	want := CursorState{
		Version:     1,
		InstanceID:  inst,
		RequestID:   reqID,
		LastSeq:     4,
		LastEventID: evID,
		UpdatedAt:   "2026-12-13T12:00:00Z",
	}
	if err := SaveCursor(cursorPath, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(cursorPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("cursor perms=%v err=%v", info.Mode().Perm(), err)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir perms=%v err=%v", dirInfo.Mode().Perm(), err)
	}
	got, exists, err := LoadCursor(cursorPath)
	if err != nil || !exists || !reflect.DeepEqual(got, want) {
		t.Fatalf("loaded=%+v exists=%v err=%v", got, exists, err)
	}

	// Filter/instance/after mismatch must fail closed with ErrCursorMismatch.
	client, err := NewClient(local.DaemonConnection{}, "token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, opts := range []WatchOptions{
		{RequestID: uuid.NewV4().String(), CursorFile: cursorPath, OnEvent: func(domain.RequestEvent) error { return nil }},
		{RequestID: reqID, ProjectID: uuid.NewV4().String(), CursorFile: cursorPath, OnEvent: func(domain.RequestEvent) error { return nil }},
		{RequestID: reqID, InstanceID: uuid.NewV4().String(), CursorFile: cursorPath, OnEvent: func(domain.RequestEvent) error { return nil }},
		{RequestID: reqID, After: 0, HasAfter: true, CursorFile: cursorPath, OnEvent: func(domain.RequestEvent) error { return nil }},
	} {
		if err := client.Watch(t.Context(), opts); !errors.Is(err, ErrCursorMismatch) {
			t.Fatalf("expected ErrCursorMismatch for %+v, got %v", opts, err)
		}
	}
	for _, opts := range []WatchOptions{
		{Until: "bogus", RequestID: reqID, CursorFile: cursorPath, OnEvent: func(domain.RequestEvent) error { return nil }},
		{Until: WatchUntilAttention, CursorFile: cursorPath, OnEvent: func(domain.RequestEvent) error { return nil }},
		{Until: WatchUntilAttention, RequestID: reqID, OnEvent: func(domain.RequestEvent) error { return nil }},
	} {
		if err := client.Watch(t.Context(), opts); err == nil {
			t.Fatalf("expected validation error for %+v", opts)
		}
	}
}

func TestWatchReconnectDedupTruncatedFrameAndReset(t *testing.T) {
	inst := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	decID := uuid.NewV4().String()
	ev1 := domain.RequestEvent{
		EventID:    uuid.NewV4().String(),
		Seq:        1,
		InstanceID: inst,
		Kind:       domain.RequestEventDecisionRequested,
		RequestID:  reqID,
		ProjectID:  projID,
		OccurredAt: "2026-12-13T12:00:00Z",
		DecisionID: decID,
	}
	ev2 := domain.RequestEvent{
		EventID:    uuid.NewV4().String(),
		Seq:        2,
		InstanceID: inst,
		Kind:       domain.RequestEventDecisionAnswered,
		RequestID:  reqID,
		ProjectID:  projID,
		OccurredAt: "2026-12-13T12:00:05Z",
		DecisionID: decID,
	}
	b1, _ := json.Marshal(ev1)
	b2, _ := json.Marshal(ev2)

	var mu sync.Mutex
	var attempts int
	var lastIDs []string
	var resetNow bool

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		attempt := attempts
		lastIDs = append(lastIDs, r.Header.Get("Last-Event-ID"))
		doReset := resetNow
		mu.Unlock()

		if doReset {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprint(w, `{"code":"reset_required","message":"reset"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", inst)
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, ": connected\n\n")
		if attempt == 1 {
			// Send event 1 and a truncated second frame (no trailing blank line) before dropping.
			_, _ = fmt.Fprintf(w, "id: 1\nevent: %s\ndata: %s\n\n", ev1.Kind, b1)
			_, _ = fmt.Fprintf(w, "id: 2\nevent: %s\ndata: {\"broken\":", ev2.Kind)
			flusher.Flush()
			return
		}
		// Attempt 2: resend duplicate ev1 (seq=1), duplicate event_id with higher seq=9, then ev2.
		ev1DupHigherSeq := ev1
		ev1DupHigherSeq.Seq = 9
		b1Dup, _ := json.Marshal(ev1DupHigherSeq)
		_, _ = fmt.Fprintf(w, "id: 1\nevent: %s\ndata: %s\n\n", ev1.Kind, b1)
		_, _ = fmt.Fprintf(w, "id: 9\nevent: %s\ndata: %s\n\n", ev1.Kind, b1Dup)
		_, _ = fmt.Fprintf(w, "id: 2\nevent: %s\ndata: %s\n\n", ev2.Kind, b2)
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	cursorPath := filepath.Join(t.TempDir(), "priv", "watch.cursor")
	client, err := NewClient(localtest.Daemon(t, srv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var got []domain.RequestEvent
	errCh := make(chan error, 1)
	go func() {
		errCh <- client.Watch(ctx, WatchOptions{
			RequestID:    reqID,
			CursorFile:   cursorPath,
			ReconnectMin: 10 * time.Millisecond,
			ReconnectMax: 20 * time.Millisecond,
			OnEvent: func(ev domain.RequestEvent) error {
				got = append(got, ev)
				if len(got) == 2 {
					cancel()
				}
				return nil
			},
		})
	}()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Watch failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not receive reconnected events in time")
	}

	if len(got) != 2 || got[0].EventID != ev1.EventID || got[1].EventID != ev2.EventID {
		t.Fatalf("unexpected received events: %+v", got)
	}
	if len(lastIDs) < 2 || lastIDs[0] != "" || lastIDs[1] != "1" {
		t.Fatalf("expected reconnect Last-Event-ID=1, got %v", lastIDs)
	}
	saved, exists, err := LoadCursor(cursorPath)
	if err != nil || !exists || saved.LastSeq != 2 || saved.LastEventID != ev2.EventID {
		t.Fatalf("unexpected saved cursor: %+v exists=%v err=%v", saved, exists, err)
	}

	assertWatchFailResetAndFetchError(t, client, inst, reqID, projID, cursorPath, saved, func() {
		mu.Lock()
		resetNow = true
		mu.Unlock()
	})
}

func assertWatchFailResetAndFetchError(t *testing.T, client *Client, inst, reqID, projID, cursorPath string, saved CursorState, triggerReset func()) {
	t.Helper()
	// Failed OnEvent must leave cursor unadvanced.
	ev3 := domain.RequestEvent{
		EventID:    uuid.NewV4().String(),
		Seq:        3,
		InstanceID: inst,
		Kind:       domain.RequestEventRequestCompleted,
		RequestID:  reqID,
		ProjectID:  projID,
		OccurredAt: "2026-12-13T12:00:10Z",
		Revision:   strings.Repeat("e", 40),
	}
	b3, _ := json.Marshal(ev3)
	failSrv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", inst)
		_, _ = fmt.Fprintf(w, ": connected\n\nid: 3\nevent: %s\ndata: %s\n\n", ev3.Kind, b3)
	}))
	defer failSrv.Close()
	failClient, err := NewClient(localtest.Daemon(t, failSrv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer failClient.Close()
	wantErr := errors.New("stdout broken")
	if err := failClient.Watch(t.Context(), WatchOptions{
		RequestID:  reqID,
		CursorFile: cursorPath,
		OnEvent:    func(domain.RequestEvent) error { return wantErr },
	}); !errors.Is(err, wantErr) {
		t.Fatalf("expected OnEvent error, got %v", err)
	}
	savedAfterFail, _, err := LoadCursor(cursorPath)
	if err != nil || savedAfterFail.LastSeq != 2 || savedAfterFail.LastEventID != saved.LastEventID {
		t.Fatalf("cursor advanced despite failed OnEvent: %+v err=%v", savedAfterFail, err)
	}

	// 409 reset_required terminates Watch cleanly without mutating the cursor file.
	triggerReset()
	if err := client.Watch(t.Context(), WatchOptions{
		RequestID:  reqID,
		CursorFile: cursorPath,
		OnEvent:    func(domain.RequestEvent) error { return nil },
	}); !errors.Is(err, ErrResetRequired) {
		t.Fatalf("expected ErrResetRequired, got %v", err)
	}
	savedAfterReset, _, err := LoadCursor(cursorPath)
	if err != nil || !reflect.DeepEqual(savedAfterReset, saved) {
		t.Fatalf("cursor changed on reset_required: %+v", savedAfterReset)
	}

	// FetchPage must return a non-nil error on HTTP 5xx.
	srv500 := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv500.Close()
	c500, err := NewClient(localtest.Daemon(t, srv500.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer c500.Close()
	if _, err := c500.FetchPage(t.Context(), store.RequestEventQuery{}); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected non-nil HTTP 500 error from FetchPage, got %v", err)
	}
}

func makeAttentionFixtureEvents(inst, reqID, projID string) []domain.RequestEvent {
	cardID := uuid.NewV4().String()
	decID := uuid.NewV4().String()
	rev := strings.Repeat("a", 40)
	return []domain.RequestEvent{
		{
			EventID: uuid.NewV4().String(), Seq: 1, InstanceID: inst,
			Kind: domain.RequestEventCardDone, RequestID: reqID, ProjectID: projID,
			OccurredAt: "2026-12-15T01:00:01Z", CardID: cardID, CardVersion: 3, Revision: rev,
		},
		{
			EventID: uuid.NewV4().String(), Seq: 2, InstanceID: inst,
			Kind: domain.RequestEventDecisionRequested, RequestID: reqID, ProjectID: projID,
			OccurredAt: "2026-12-15T01:00:02Z", DecisionID: decID,
		},
		{
			EventID: uuid.NewV4().String(), Seq: 3, InstanceID: inst,
			Kind: domain.RequestEventDecisionAnswered, RequestID: reqID, ProjectID: projID,
			OccurredAt: "2026-12-15T01:00:03Z", DecisionID: decID,
		},
		{
			EventID: uuid.NewV4().String(), Seq: 4, InstanceID: inst,
			Kind: domain.RequestEventWorkBlocked, RequestID: reqID, ProjectID: projID,
			OccurredAt: "2026-12-15T01:00:04Z", BlockSource: domain.RequestBlockSourceACP, Participant: domain.Coordinator,
		},
		{
			EventID: uuid.NewV4().String(), Seq: 5, InstanceID: inst,
			Kind: domain.RequestEventRequestCompleted, RequestID: reqID, ProjectID: projID,
			OccurredAt: "2026-12-15T01:00:05Z", Revision: rev,
		},
	}
}

func writeSSEEvent(w http.ResponseWriter, ev domain.RequestEvent) {
	b, _ := json.Marshal(ev)
	_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Kind, b)
}

func TestWatchUntilAttention(t *testing.T) {
	inst := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	events := makeAttentionFixtureEvents(inst, reqID, projID)

	cursorPath := filepath.Join(t.TempDir(), "att-priv", "watch.cursor")
	assertWatchUntilAttentionSequenceAndReconnect(t, inst, reqID, cursorPath, events)
	assertWatchUntilAttentionCancel(t, inst, reqID, cursorPath)
	assertWatchUntilAttentionErrors(t, inst, reqID, projID, events)
}

func assertWatchUntilAttentionSequenceAndReconnect(t *testing.T, inst, reqID, cursorPath string, events []domain.RequestEvent) {
	t.Helper()
	var mu sync.Mutex
	var attempts int
	var lastIDs []string
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		attempt := attempts
		lastIDs = append(lastIDs, r.Header.Get("Last-Event-ID"))
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", inst)
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, ": connected\n\n")
		switch attempt {
		case 1:
			// Deliver skipped card_done (seq 1) then disconnect before attention event.
			writeSSEEvent(w, events[0])
			flusher.Flush()
		case 2:
			// Replay duplicate card_done (seq 1 and higher seq 9), then burst remaining events.
			dupHigher := events[0]
			dupHigher.Seq = 9
			writeSSEEvent(w, events[0])
			writeSSEEvent(w, dupHigher)
			writeSSEEvent(w, events[1])
			writeSSEEvent(w, events[2])
			writeSSEEvent(w, events[3])
			flusher.Flush()
			<-r.Context().Done()
		case 3:
			// Second invocation resumes from seq 2; replay dup ev2, skipped decision_answered, then work_blocked + completed.
			writeSSEEvent(w, events[1])
			writeSSEEvent(w, events[2])
			writeSSEEvent(w, events[3])
			writeSSEEvent(w, events[4])
			flusher.Flush()
			<-r.Context().Done()
		default:
			// Third invocation resumes from seq 4 and receives request_completed.
			writeSSEEvent(w, events[4])
			flusher.Flush()
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	wantEvents := []domain.RequestEvent{events[1], events[3], events[4]}
	for i, want := range wantEvents {
		var got []domain.RequestEvent
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := client.Watch(ctx, WatchOptions{
			RequestID:    reqID,
			CursorFile:   cursorPath,
			Until:        WatchUntilAttention,
			ReconnectMin: 10 * time.Millisecond,
			ReconnectMax: 20 * time.Millisecond,
			OnEvent: func(ev domain.RequestEvent) error {
				got = append(got, ev)
				return nil
			},
		})
		cancel()
		if err != nil {
			t.Fatalf("run %d failed: %v", i+1, err)
		}
		if len(got) != 1 || got[0].EventID != want.EventID || got[0].Kind != want.Kind {
			t.Fatalf("run %d got=%+v want=%+v", i+1, got, want)
		}
		saved, exists, err := LoadCursor(cursorPath)
		if err != nil || !exists || saved.LastSeq != want.Seq || saved.LastEventID != want.EventID {
			t.Fatalf("run %d cursor=%+v exists=%v err=%v", i+1, saved, exists, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	wantIDs := []string{"", "1", "2", "4"}
	if len(lastIDs) != len(wantIDs) {
		t.Fatalf("lastIDs=%v want=%v", lastIDs, wantIDs)
	}
	for i := range wantIDs {
		if lastIDs[i] != wantIDs[i] {
			t.Fatalf("lastIDs=%v want=%v", lastIDs, wantIDs)
		}
	}
}

func assertWatchUntilAttentionCancel(t *testing.T, inst, reqID, cursorPath string) {
	t.Helper()
	// Connected stream with no attention event: cancel returns context.Canceled in --until attention, nil in endless mode.
	idleSrv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", inst)
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, ": connected\n\n")
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer idleSrv.Close()
	idleClient, err := NewClient(localtest.Daemon(t, idleSrv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer idleClient.Close()

	connCtx, cancelConn := context.WithCancel(t.Context())
	var gotCount int
	err = idleClient.Watch(connCtx, WatchOptions{
		RequestID:  reqID,
		CursorFile: cursorPath,
		Until:      WatchUntilAttention,
		OnConnect: func(string) {
			defer cancelConn()
			// A concurrent stream must fail before touching the cursor, even for
			// identical filters. The subsequent endless watch must be able to resume.
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			duplicate := idleClient.Watch(ctx, WatchOptions{
				RequestID: reqID, CursorFile: cursorPath, OnEvent: func(domain.RequestEvent) error { return nil },
				OnConnect: func(string) { cancel() },
			})
			if duplicate == nil || errors.Is(duplicate, context.DeadlineExceeded) {
				t.Errorf("concurrent cursor writer was not rejected: %v", duplicate)
			}
		},
		OnEvent: func(domain.RequestEvent) error {
			gotCount++
			return nil
		},
	})
	if !errors.Is(err, context.Canceled) || gotCount != 0 {
		t.Fatalf("connected cancel in until attention: err=%v got=%d", err, gotCount)
	}

	endlessCtx, cancelEndless := context.WithCancel(t.Context())
	if err := idleClient.Watch(endlessCtx, WatchOptions{
		RequestID:  reqID,
		CursorFile: cursorPath,
		OnConnect:  func(string) { cancelEndless() },
		OnEvent:    func(domain.RequestEvent) error { return nil },
	}); err != nil {
		t.Fatalf("endless watch cancel should return nil, got %v", err)
	}
}

// A synthetic 503 avoids real sockets, so synctest.Wait can only return
// after the failed request has finished and Watch is in its retry delay.
type unavailableStream struct{}

func (unavailableStream) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
}

func TestAttentionCancelDuringBackoff(t *testing.T) {
	cursor := filepath.Join(t.TempDir(), "private", "cursor")
	synctest.Test(t, func(t *testing.T) {
		client, err := NewClient(local.DaemonConnection{}, "owner-secret")
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.streamClient.Transport = unavailableStream{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		opts := WatchOptions{RequestID: uuid.NewV4().String(), CursorFile: cursor, Until: WatchUntilAttention, OnEvent: func(domain.RequestEvent) error { return nil }}
		go func() { done <- client.Watch(ctx, opts) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel during reconnect: %v", err)
		}
	})
}

func assertWatchUntilAttentionErrors(t *testing.T, inst, reqID, projID string, events []domain.RequestEvent) {
	t.Helper()
	// Foreign request event injected on stream must fail with ErrRejected without emitting or advancing cursor.
	foreignEv := events[1]
	foreignEv.RequestID = uuid.NewV4().String()
	foreignSrv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", inst)
		_, _ = fmt.Fprint(w, ": connected\n\n")
		writeSSEEvent(w, foreignEv)
	}))
	defer foreignSrv.Close()
	foreignClient, err := NewClient(localtest.Daemon(t, foreignSrv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer foreignClient.Close()

	foreignCursor := filepath.Join(t.TempDir(), "foreign-priv", "cursor.json")
	var foreignEmitted int
	if err := foreignClient.Watch(t.Context(), WatchOptions{
		RequestID:  reqID,
		CursorFile: foreignCursor,
		Until:      WatchUntilAttention,
		OnEvent: func(domain.RequestEvent) error {
			foreignEmitted++
			return nil
		},
	}); !errors.Is(err, ErrRejected) || foreignEmitted != 0 {
		t.Fatalf("foreign event: err=%v emitted=%d", err, foreignEmitted)
	}
	savedForeign, exists, err := LoadCursor(foreignCursor)
	if err != nil || !exists || savedForeign.LastSeq != 0 {
		t.Fatalf("foreign cursor advanced: %+v exists=%v err=%v", savedForeign, exists, err)
	}

	// Cursor save failure after OnEvent returns an error (no false nil confirmation) and leaves on-disk cursor unadvanced.
	okSrv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", inst)
		_, _ = fmt.Fprint(w, ": connected\n\n")
		writeSSEEvent(w, events[1])
	}))
	defer okSrv.Close()
	okClient, err := NewClient(localtest.Daemon(t, okSrv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer okClient.Close()

	sabDir := filepath.Join(t.TempDir(), "sab-priv")
	sabCursor := filepath.Join(sabDir, "cursor.json")
	t.Cleanup(func() { _ = os.Chmod(sabDir, 0o700) }) // #nosec G302 -- Restore owner directory mode for TempDir cleanup.
	var emitted domain.RequestEvent
	err = okClient.Watch(t.Context(), WatchOptions{
		RequestID:  reqID,
		CursorFile: sabCursor,
		Until:      WatchUntilAttention,
		OnEvent: func(ev domain.RequestEvent) error {
			emitted = ev
			return os.Chmod(sabDir, 0o500) // #nosec G302 -- Read-only private directory in test to fail cursor write.
		},
	})
	if err == nil || emitted.EventID != events[1].EventID {
		t.Fatalf("expected cursor save error after emitting ev, got err=%v emitted=%+v (proj=%s)", err, emitted, projID)
	}
	// #nosec G302 -- Restore owner directory mode to inspect unadvanced cursor file.
	if err := os.Chmod(sabDir, 0o700); err != nil {
		t.Fatal(err)
	}
	savedSab, exists, err := LoadCursor(sabCursor)
	if err != nil || !exists || savedSab.LastSeq != 0 {
		t.Fatalf("cursor advanced despite save failure: %+v exists=%v err=%v", savedSab, exists, err)
	}
}

func TestWatchCursorBindsConsumerKindsAndRejectsImpossibleAttentionFilter(t *testing.T) {
	inst := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	cursorDir := filepath.Join(t.TempDir(), "priv")
	cursorPath := filepath.Join(cursorDir, "cursor.json")

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	client, err := NewClient(localtest.Daemon(t, srv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// --until attention with non-attention kind filter fails closed before connecting.
	err = client.Watch(t.Context(), WatchOptions{
		RequestID:  reqID,
		CursorFile: cursorPath,
		Until:      WatchUntilAttention,
		Kinds:      []string{domain.RequestEventCardDone},
		OnEvent:    func(domain.RequestEvent) error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "attention") {
		t.Fatalf("expected impossible attention kind filter error, got %v", err)
	}

	// Legacy cursor without consumer/kinds must fail closed when resumed with consumer or kinds.
	legacy := CursorState{
		Version:    cursorVersion,
		InstanceID: inst,
		RequestID:  reqID,
		LastSeq:    5,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := SaveCursor(cursorPath, legacy); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]WatchOptions{
		"legacy-with-consumer": {RequestID: reqID, CursorFile: cursorPath, Consumer: "leadmes", OnEvent: func(domain.RequestEvent) error { return nil }},
		"legacy-with-kinds":    {RequestID: reqID, CursorFile: cursorPath, Kinds: []string{domain.RequestEventWorkBlocked}, OnEvent: func(domain.RequestEvent) error { return nil }},
	} {
		if err := client.Watch(t.Context(), opts); !errors.Is(err, ErrCursorMismatch) {
			t.Fatalf("%s: expected ErrCursorMismatch, got %v", name, err)
		}
	}

	// Cursor bound to consumer+kinds rejects mismatched consumer, mismatched kinds, or omitted filters.
	scoped := CursorState{
		Version:    cursorVersion,
		InstanceID: inst,
		RequestID:  reqID,
		Consumer:   "leadmes",
		Kinds:      []string{domain.RequestEventDecisionRequested, domain.RequestEventWorkBlocked},
		LastSeq:    5,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := SaveCursor(cursorPath, scoped); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]WatchOptions{
		"different-consumer": {RequestID: reqID, CursorFile: cursorPath, Consumer: "other", Kinds: scoped.Kinds, OnEvent: func(domain.RequestEvent) error { return nil }},
		"different-kinds":    {RequestID: reqID, CursorFile: cursorPath, Consumer: "leadmes", Kinds: []string{domain.RequestEventWorkBlocked}, OnEvent: func(domain.RequestEvent) error { return nil }},
		"omitted-consumer":   {RequestID: reqID, CursorFile: cursorPath, Kinds: scoped.Kinds, OnEvent: func(domain.RequestEvent) error { return nil }},
		"omitted-kinds":      {RequestID: reqID, CursorFile: cursorPath, Consumer: "leadmes", OnEvent: func(domain.RequestEvent) error { return nil }},
	} {
		if err := client.Watch(t.Context(), opts); !errors.Is(err, ErrCursorMismatch) {
			t.Fatalf("%s: expected ErrCursorMismatch, got %v", name, err)
		}
	}
}

func makeConfirmedBlockEvent(inst, reqID, projID string, seq int64) domain.RequestEvent {
	return domain.RequestEvent{
		EventID:     uuid.NewV4().String(),
		Seq:         seq,
		InstanceID:  inst,
		Kind:        domain.RequestEventWorkBlocked,
		RequestID:   reqID,
		ProjectID:   projID,
		OccurredAt:  "2026-12-30T10:00:00Z",
		BlockSource: domain.RequestBlockSourceACP,
		Participant: domain.Coordinator,
	}
}

func TestWatchConsumerDedupWindowBeyond4096TrafficAndMultiPageConfirmed(t *testing.T) {
	inst := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	rev := strings.Repeat("a", 40)
	cardID := uuid.NewV4().String()

	// Create 300 confirmed work_blocked events (seqs 1..300 -> spans 2 pages of 250),
	// followed by 4150 card_done SSE noise frames (seqs 301..4450 > dedupCapacity=4096),
	// followed by confirmed work_blocked at seq 4451 and unconfirmed work_blocked at seq 4452.
	confirmedEvents := make([]domain.RequestEvent, 0, 301)
	for seq := int64(1); seq <= 300; seq++ {
		confirmedEvents = append(confirmedEvents, makeConfirmedBlockEvent(inst, reqID, projID, seq))
	}
	lateConfirmed := makeConfirmedBlockEvent(inst, reqID, projID, 4451)
	confirmedEvents = append(confirmedEvents, lateConfirmed)
	finalUnconfirmed := makeConfirmedBlockEvent(inst, reqID, projID, 4452)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/acp/v1/events/deliveries":
			after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if limit <= 0 {
				limit = 250
			}
			var items []domain.RequestEventDelivery
			hasMore := false
			for _, ev := range confirmedEvents {
				if ev.Seq <= after {
					continue
				}
				if len(items) == limit {
					hasMore = true
					break
				}
				ts := "2026-12-30T10:00:01Z"
				lag := int64(1000)
				items = append(items, domain.RequestEventDelivery{
					RequestEvent:  ev,
					DeliveryKey:   domain.RequestEventDeliveryKey(inst, ev.EventID),
					Consumer:      "leadmes",
					DeliveryState: domain.EventDeliveryStateConfirmed,
					ConfirmedAt:   &ts,
					DeliveryLagMs: &lag,
				})
			}
			nextAfter := int64(4452)
			if hasMore {
				nextAfter = items[len(items)-1].Seq
			}
			if items == nil {
				items = []domain.RequestEventDelivery{}
			}
			_ = json.NewEncoder(w).Encode(store.RequestEventDeliveryPage{
				InstanceID: inst, Consumer: "leadmes", Deliveries: items, NextAfter: nextAfter, HasMore: hasMore,
			})
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Artel-Instance-ID", inst)
			_, _ = fmt.Fprint(w, ": connected\n\n")
			// Send first confirmed block, 4150 noise frames, late confirmed block, and final unconfirmed block.
			writeSSEEvent(w, confirmedEvents[0])
			for seq := int64(301); seq <= 4450; seq++ {
				writeSSEEvent(w, domain.RequestEvent{
					EventID: uuid.NewV4().String(), Seq: seq, InstanceID: inst,
					Kind: domain.RequestEventCardDone, RequestID: reqID, ProjectID: projID,
					OccurredAt: "2026-12-30T10:00:00Z", CardID: cardID, CardVersion: 2, Revision: rev,
				})
			}
			writeSSEEvent(w, lateConfirmed)
			writeSSEEvent(w, finalUnconfirmed)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var emitted []domain.RequestEvent
	err = client.Watch(ctx, WatchOptions{
		Consumer: "leadmes",
		Kinds:    []string{domain.RequestEventWorkBlocked},
		OnEvent: func(ev domain.RequestEvent) error {
			emitted = append(emitted, ev)
			cancel()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	if len(emitted) != 1 || emitted[0].EventID != finalUnconfirmed.EventID {
		t.Fatalf("expected only unconfirmed seq=4452 event (no confirmed leaks after 4150 SSE frames), got %+v", emitted)
	}
}

func TestWatchConsumerDoesNotCacheNegativeConfirmations(t *testing.T) {
	inst := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	ev1 := makeConfirmedBlockEvent(inst, reqID, projID, 1)
	ev2 := makeConfirmedBlockEvent(inst, reqID, projID, 2)
	ev3 := makeConfirmedBlockEvent(inst, reqID, projID, 3)

	var mu sync.Mutex
	confirmed := map[int64]domain.RequestEvent{}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/acp/v1/events/deliveries":
			after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
			mu.Lock()
			var items []domain.RequestEventDelivery
			for seq := int64(1); seq <= 3; seq++ {
				if seq <= after {
					continue
				}
				if ev, ok := confirmed[seq]; ok {
					ts := "2026-12-30T10:00:01Z"
					lag := int64(1000)
					items = append(items, domain.RequestEventDelivery{
						RequestEvent:  ev,
						DeliveryKey:   domain.RequestEventDeliveryKey(inst, ev.EventID),
						Consumer:      "leadmes",
						DeliveryState: domain.EventDeliveryStateConfirmed,
						ConfirmedAt:   &ts,
						DeliveryLagMs: &lag,
					})
				}
			}
			mu.Unlock()
			if items == nil {
				items = []domain.RequestEventDelivery{}
			}
			// Always report global high-water mark NextAfter=3 even when empty.
			_ = json.NewEncoder(w).Encode(store.RequestEventDeliveryPage{
				InstanceID: inst, Consumer: "leadmes", Deliveries: items, NextAfter: 3, HasMore: false,
			})
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Artel-Instance-ID", inst)
			_, _ = fmt.Fprint(w, ": connected\n\n")
			writeSSEEvent(w, ev1)
			writeSSEEvent(w, ev2)
			writeSSEEvent(w, ev3)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var emitted []domain.RequestEvent
	err = client.Watch(ctx, WatchOptions{
		Consumer: "leadmes",
		Kinds:    []string{domain.RequestEventWorkBlocked},
		OnEvent: func(ev domain.RequestEvent) error {
			emitted = append(emitted, ev)
			if ev.EventID == ev1.EventID {
				// External reconciliation confirms ev2 AFTER ev1's empty delivery lookup returned NextAfter=3!
				mu.Lock()
				confirmed[2] = ev2
				mu.Unlock()
			}
			if ev.EventID == ev3.EventID {
				cancel()
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	if len(emitted) != 2 || emitted[0].EventID != ev1.EventID || emitted[1].EventID != ev3.EventID {
		t.Fatalf("expected ev2 skipped after concurrent confirmation (emitted [ev1, ev3]), got %+v", emitted)
	}
}

func TestWatchUntilAttentionStopsOnReviewCandidateReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	instID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	revID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	sha := strings.Repeat("b", 40)
	ev := domain.RequestEvent{
		EventID: uuid.NewV4().String(), Seq: 5, InstanceID: instID,
		Kind: domain.RequestEventReviewCandidateReady, RequestID: reqID, ProjectID: projID,
		OccurredAt: time.Now().UTC().Format(time.RFC3339Nano),
		Revision:   sha, CardVersions: []string{cardID + "@7"}, ReviewID: revID,
		ConsumedRounds: 6, EffectiveMaxRounds: 6,
	}
	if !IsAttentionEventKind(ev.Kind) {
		t.Fatal("review_candidate_ready must be an attention event kind")
	}
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", instID)
		_, _ = fmt.Fprint(w, ": connected\n\n")
		writeSSEEvent(w, ev)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	cursorPath := filepath.Join(t.TempDir(), "priv", "cursor.json")
	var got []domain.RequestEvent
	if err := client.Watch(ctx, WatchOptions{
		RequestID:  reqID,
		CursorFile: cursorPath,
		Until:      WatchUntilAttention,
		OnEvent: func(e domain.RequestEvent) error {
			got = append(got, e)
			return nil
		},
	}); err != nil {
		t.Fatalf("Watch until attention failed: %v", err)
	}
	if len(got) != 1 || got[0].EventID != ev.EventID || got[0].Revision != sha || len(got[0].CardVersions) != 1 {
		t.Fatalf("expected review_candidate_ready event, got %+v", got)
	}
	saved, exists, err := LoadCursor(cursorPath)
	if err != nil || !exists || saved.LastSeq != 5 || saved.LastEventID != ev.EventID {
		t.Fatalf("unexpected saved cursor: %+v exists=%v err=%v", saved, exists, err)
	}
}
