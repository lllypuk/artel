package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type fakeScreen struct {
	mu       sync.Mutex
	w, h     int
	frames   []string
	restored bool
}

func (f *fakeScreen) Size() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.w, f.h
}

func (f *fakeScreen) WriteFrame(frame string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames = append(f.frames, frame)
	return nil
}

func (f *fakeScreen) Restore() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restored = true
	return nil
}

func (f *fakeScreen) lastFrame() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.frames) == 0 {
		return ""
	}
	return f.frames[len(f.frames)-1]
}

type testFixtureServer struct {
	server      *httptest.Server
	nonGetCount atomic.Int32
	listPages   atomic.Int32
	failOutage  atomic.Bool
}

const (
	testSecretToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testProjID      = "11111111-1111-4111-8111-111111111111"
	testLiveReqID   = "22222222-2222-4222-8222-222222222222"
	testDoneReqID   = "33333333-3333-4333-8333-333333333333"
	testInstID      = "44444444-4444-4444-8444-444444444444"
)

func newTestFixtureServer() *testFixtureServer {
	fx := &testFixtureServer{}
	fx.server = httptest.NewServer(http.HandlerFunc(fx.handle))
	return fx
}

func (fx *testFixtureServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		fx.nonGetCount.Add(1)
		http.Error(w, "write forbidden", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testSecretToken {
		http.Error(w, `{"code":"unauthorized","message":"denied"}`, http.StatusUnauthorized)
		return
	}
	if fx.failOutage.Load() {
		http.Error(w, `{"code":"unavailable","message":"restarting"}`, http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fx.route(w, r)
}

func (fx *testFixtureServer) route(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/projects":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []app.ProjectSummary{
				{ID: testProjID, Name: "БольшойПроект", RootPath: "/tmp/p", ReviewMode: domain.ReviewModeCoordinator, Version: 1},
			},
		})
	case "/acp/v1/requests":
		n := fx.listPages.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []domain.Request{
				{ID: testDoneReqID, ProjectID: testProjID, Goal: fmt.Sprintf("Старый запрос %d", n), State: "done", CreatedAt: "2026-12-15T10:00:00Z"},
			},
			"next_after": int64(n * 50),
		})
	case "/acp/v1/requests/" + testLiveReqID:
		_ = json.NewEncoder(w).Encode(domain.Request{
			ID: testLiveReqID, ProjectID: testProjID, Goal: "Живая разработка после истории", State: "in_progress", CreatedAt: "2026-12-15T20:00:00Z",
		})
	case "/v1/stats/projects/" + testProjID:
		el := int64(12_000)
		model := "gemini-pro"
		adapter := "agy"
		_ = json.NewEncoder(w).Encode(store.ProjectMetricsReport{
			ProjectID: testProjID,
			Window:    store.MetricsWindow{AsOf: "2026-12-15T20:00:12Z"},
			Live: store.LiveMetrics{
				Running: []store.LiveRunningItem{{
					ProjectID: testProjID, RequestID: testLiveReqID, Participant: domain.Coordinator,
					Role: domain.Coordinator, RequestState: "in_progress", TurnPhase: "running",
					Adapter: &adapter, ConfiguredModel: &model, ElapsedMS: &el,
				}},
			},
		})
	case "/v1/stats/requests/" + testLiveReqID:
		el := int64(12_000)
		_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
			ProjectID: testProjID,
			RequestID: testLiveReqID,
			Window:    store.MetricsWindow{AsOf: "2026-12-15T20:00:12Z"},
			Flow:      store.RequestFlow{State: "in_progress", OpenElapsedMS: &el},
			Usage: store.UsageMetrics{
				ACPTurns:    1,
				TotalTokens: store.UsageCounter{Total: nil, MissingTurns: 1, TotalTurns: 1},
			},
		})
	case "/acp/v1/events":
		_ = json.NewEncoder(w).Encode(store.RequestEventPage{
			InstanceID: testInstID,
			Events:     []domain.RequestEvent{},
			NextAfter:  0,
			HasMore:    false,
		})
	case "/acp/v1/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", testInstID)
		_, _ = w.Write([]byte(": connected\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	default:
		http.NotFound(w, r)
	}
}

func waitForScreenSubstr(t *testing.T, screen *fakeScreen, substr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(screen.lastFrame(), substr) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in frame:\n%s", substr, screen.lastFrame())
}

// TestClientReadOnlyBoundedAndRecovery verifies:
// 1. Only GET requests are ever sent (strictly read-only).
// 2. Unbounded request pagination is capped (<= maxRequestPages) while live requests are still rescued by ID.
// 3. Bearer token secret never appears in rendered frames or errors.
// 4. Temporary outage triggers disconnect banner and auto-recovers on next refresh while restoring terminal on exit.
func TestClientReadOnlyBoundedAndRecovery(t *testing.T) {
	fx := newTestFixtureServer()
	defer fx.server.Close()

	client, err := NewClient(fx.server.URL, testSecretToken)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	snap, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatalf("FetchOverview: %v", err)
	}
	if fx.nonGetCount.Load() != 0 {
		t.Fatalf("expected 0 non-GET requests, got %d", fx.nonGetCount.Load())
	}
	if fx.listPages.Load() != maxRequestPages {
		t.Fatalf("expected pagination bounded at %d pages, got %d", maxRequestPages, fx.listPages.Load())
	}
	if !snap.HistoryTruncated {
		t.Fatal("expected HistoryTruncated=true when pagination hit bound")
	}
	if len(snap.ActiveRequests) != 1 || snap.ActiveRequests[0].RequestID != testLiveReqID {
		t.Fatalf("expected live request %s rescued past history cap, got %+v", testLiveReqID, snap.ActiveRequests)
	}
	if !snap.IncompleteMetrics || !snap.ActiveRequests[0].TokensIncomplete {
		t.Fatalf("expected missing tokens on active turn flagged as incomplete, got %+v", snap.ActiveRequests[0])
	}

	screen := &fakeScreen{w: 100, h: 24}
	keys := make(chan Key, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, client, screen, keys, nil, RunConfig{RefreshInterval: 80 * time.Millisecond})
	}()

	waitForScreenSubstr(t, screen, "Живая разработка после истории")
	fx.failOutage.Store(true)
	waitForScreenSubstr(t, screen, "Связь потеряна")
	if !strings.Contains(screen.lastFrame(), "Живая разработка после истории") {
		t.Fatalf("outage cleared previously loaded screen data:\n%s", screen.lastFrame())
	}
	fx.failOutage.Store(false)
	waitForScreenSubstr(t, screen, "Свежие")

	keys <- Key{Code: KeyRune, Rune: 'q'}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not exit on 'q'")
	}

	screen.mu.Lock()
	restored := screen.restored
	allFrames := strings.Join(screen.frames, "\n")
	screen.mu.Unlock()
	if !restored {
		t.Fatal("expected screen.Restore() to be called on exit")
	}
	if strings.Contains(allFrames, testSecretToken) {
		t.Fatal("bearer token leaked into rendered terminal frames")
	}
	if fx.nonGetCount.Load() != 0 {
		t.Fatalf("expected strictly GET requests during Run, got %d writes", fx.nonGetCount.Load())
	}
}
