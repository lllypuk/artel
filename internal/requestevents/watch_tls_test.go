package requestevents

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

func TestWatchVerifiedRestartKeepsCursor(t *testing.T) {
	ownerDir := filepath.Join(t.TempDir(), "owner")
	database := uuid.NewV4().String()
	requestID := uuid.NewV4().String()
	events := makeAttentionFixtureEvents(database, requestID, uuid.NewV4().String())
	cursorFile := filepath.Join(t.TempDir(), "private", "cursor.json")

	first := watchTLSListener(t, "127.0.0.1:0")
	address := first.Addr().String()
	original := serveWatchTLS(t, first, database, ownerDir, func(w http.ResponseWriter, r *http.Request) {
		sendWatchTLSFrame(w, r, database, events[0])
	}, nil)
	connection, err := local.DiscoverDaemonIn("http://"+address, ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(connection, "fixture-owner-token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	seen := make(chan domain.RequestEvent, 2)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(ctx, WatchOptions{
			RequestID: requestID, CursorFile: cursorFile,
			ReconnectMin: 20 * time.Millisecond, ReconnectMax: 50 * time.Millisecond,
			OnEvent: func(event domain.RequestEvent) error {
				seen <- event
				if event.Seq == events[1].Seq {
					cancel()
				}
				return nil
			},
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("watch stopped: %v", err)
		}
		requireWatchCursor(t, cursorFile, events[1])
	})
	requireWatchEvent(t, ctx, seen, events[0])
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}

	unverified := watchTLSListener(t, address)
	attempt := make(chan struct{}, 1)
	var unverifiedRequests atomic.Int64
	decoy := serveWatchTLS(t, unverified, database, "", func(w http.ResponseWriter, _ *http.Request) {
		unverifiedRequests.Add(1)
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusBadRequest)
	}, func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case attempt <- struct{}{}:
			default:
			}
		}
	})
	select {
	case <-attempt:
	case <-ctx.Done():
		t.Fatal("watch did not try to reconnect while the replacement was listening")
	}
	if err := decoy.Close(); err != nil {
		t.Fatal(err)
	}
	if unverifiedRequests.Load() != 0 {
		t.Fatal("watch sent HTTP data before verifying the new TLS peer")
	}

	newListener := watchTLSListener(t, address)
	serveWatchTLS(t, newListener, database, ownerDir, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-owner-token" ||
			r.Header.Get("Last-Event-ID") != "1" || r.URL.Query().Get("after") != "1" {
			t.Error("verified reconnect did not resume from the delivered event")
		}
		sendWatchTLSFrame(w, r, database, events[1])
	}, nil)
	requireWatchEvent(t, t.Context(), seen, events[1])
}

func TestWatchDatabaseAndPortChangeExitsResetRequiredAndReleasesCursor(t *testing.T) {
	ownerDir := filepath.Join(t.TempDir(), "owner")
	database1 := uuid.NewV4().String()
	database2 := uuid.NewV4().String()
	requestID := uuid.NewV4().String()
	events := makeAttentionFixtureEvents(database1, requestID, uuid.NewV4().String())
	cursorFile := filepath.Join(t.TempDir(), "private", "cursor.json")

	first := watchTLSListener(t, "127.0.0.1:0")
	original := serveWatchTLS(t, first, database1, ownerDir, func(w http.ResponseWriter, r *http.Request) {
		sendWatchTLSFrame(w, r, database1, events[0])
	}, nil)
	connection, err := local.DiscoverDaemonIn("", ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(connection, "fixture-owner-token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	seen := make(chan domain.RequestEvent, 2)
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(ctx, WatchOptions{
			RequestID:    requestID,
			CursorFile:   cursorFile,
			ReconnectMin: 20 * time.Millisecond,
			ReconnectMax: 50 * time.Millisecond,
			OnEvent: func(event domain.RequestEvent) error {
				seen <- event
				return nil
			},
		})
	}()
	requireWatchEvent(t, ctx, seen, events[0])
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}

	// Restart daemon on a new ephemeral port with a different SQLite database UUID.
	second := watchTLSListener(t, "127.0.0.1:0")
	var foreignRequests atomic.Int64
	serveWatchTLS(t, second, database2, ownerDir, func(w http.ResponseWriter, _ *http.Request) {
		foreignRequests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}, nil)

	select {
	case err := <-done:
		if !errors.Is(err, ErrResetRequired) {
			t.Fatalf("expected ErrResetRequired on DB+port change, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("watch did not exit on simultaneous database and port change")
	}
	if foreignRequests.Load() != 0 {
		t.Fatalf("watch contacted foreign database listener %d times", foreignRequests.Load())
	}
	requireWatchCursor(t, cursorFile, events[0])

	// Cursor lock must be released on exit.
	cursorLock, err := local.AcquireFileLock(cursorFile)
	if err != nil {
		t.Fatalf("cursor lock still held after reset_required exit: %v", err)
	}
	if err := cursorLock.Close(); err != nil {
		t.Fatal(err)
	}
}

func requireWatchCursor(t *testing.T, path string, event domain.RequestEvent) {
	t.Helper()
	cursor, exists, err := LoadCursor(path)
	if err != nil || !exists || cursor.InstanceID != event.InstanceID ||
		cursor.LastSeq != event.Seq || cursor.LastEventID != event.EventID {
		t.Errorf("watch did not persist the resumed cursor: %+v, %v", cursor, err)
	}
}

func requireWatchEvent(t *testing.T, ctx context.Context, seen <-chan domain.RequestEvent, want domain.RequestEvent) {
	t.Helper()
	select {
	case event := <-seen:
		if event.EventID != want.EventID {
			t.Fatalf("received event %s, expected %s", event.EventID, want.EventID)
		}
	case <-ctx.Done():
		t.Fatal("watch did not receive expected event")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for expected event")
	}
}

func sendWatchTLSFrame(w http.ResponseWriter, r *http.Request, database string, event domain.RequestEvent) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Artel-Instance-ID", database)
	writeSSEEvent(w, event)
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func watchTLSListener(t *testing.T, address string) net.Listener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func serveWatchTLS(t *testing.T, listener net.Listener, database, ownerDir string, handler http.HandlerFunc, onState func(net.Conn, http.ConnState)) *http.Server {
	t.Helper()
	record, config, err := local.NewDaemonTLS(listener.Addr().String(), database)
	if err != nil {
		t.Fatal(err)
	}
	if ownerDir != "" {
		lock, err := local.AcquireOwner(ownerDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		if err := local.PublishDaemonRecord(ownerDir, lock, record); err != nil {
			t.Fatal(err)
		}
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second, ConnState: onState, ErrorLog: log.New(io.Discard, "", 0)}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(tls.NewListener(listener, config)) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-stopped; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("stop SSE fixture server: %v", err)
		}
	})
	return server
}
