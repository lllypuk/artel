package requestevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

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
	if err != nil || !exists || got != want {
		t.Fatalf("loaded=%+v exists=%v err=%v", got, exists, err)
	}

	// Filter/instance/after mismatch must fail closed with ErrCursorMismatch.
	client, err := NewClient("http://127.0.0.1:7331", "token")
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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	client, err := NewClient(srv.URL, "owner-secret")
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
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", inst)
		_, _ = fmt.Fprintf(w, ": connected\n\nid: 3\nevent: %s\ndata: %s\n\n", ev3.Kind, b3)
	}))
	defer failSrv.Close()
	failClient, err := NewClient(failSrv.URL, "owner-secret")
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
	if err != nil || savedAfterReset != saved {
		t.Fatalf("cursor changed on reset_required: %+v", savedAfterReset)
	}

	// FetchPage must return a non-nil error on HTTP 5xx.
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv500.Close()
	c500, err := NewClient(srv500.URL, "owner-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer c500.Close()
	if _, err := c500.FetchPage(t.Context(), store.RequestEventQuery{}); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected non-nil HTTP 500 error from FetchPage, got %v", err)
	}
}
