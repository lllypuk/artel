package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"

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

func newTestFixtureServer(t *testing.T) *testFixtureServer {
	fx := &testFixtureServer{}
	fx.server = localtest.NewServer(t, http.HandlerFunc(fx.handle))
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
	case "/v1/overview":
		fx.listPages.Add(1)
		rep := store.OverviewReport{
			AsOf:           "2026-12-15T20:00:12Z",
			Projects:       []store.OverviewProject{{ID: testProjID, Name: "БольшойПроект", HasRequests: true, OpenCount: 1}},
			OpenRequests:   []store.OverviewOpenRequest{{ID: testLiveReqID, ProjectID: testProjID, Goal: "Живая разработка после истории", State: "in_progress", Usage: store.OverviewUsage{ACPTurns: 1, MissingTurns: 1}}},
			QueuedRequests: []store.OverviewOpenRequest{},
			OpenQuestions:  []store.OverviewQuestion{}, Blockers: []store.OverviewBlocker{},
			DoneRequests:  []store.OverviewDoneRequest{{ID: testDoneReqID, ProjectID: testProjID, Goal: "Старый запрос", State: "done"}},
			DoneTruncated: true,
		}
		_ = json.NewEncoder(w).Encode(rep)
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
// 2. Truncated done history does not obscure live requests.
// 3. Bearer token secret never appears in rendered frames or errors.
// 4. Temporary outage triggers disconnect banner and auto-recovers on next refresh while restoring terminal on exit.
func TestClientReadOnlyBoundedAndRecovery(t *testing.T) {
	fx := newTestFixtureServer(t)
	defer fx.server.Close()

	client, err := NewClient(localtest.Daemon(t, fx.server.URL), testSecretToken)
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
	if fx.listPages.Load() != 1 {
		t.Fatalf("expected one overview read, got %d", fx.listPages.Load())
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

func TestIncompleteOverviewKeepsAttention(t *testing.T) {
	valid := store.OverviewReport{
		AsOf:         "2026-12-15T20:00:12Z",
		Projects:     []store.OverviewProject{{ID: testProjID, Name: "Альфа"}},
		OpenRequests: []store.OverviewOpenRequest{}, QueuedRequests: []store.OverviewOpenRequest{},
		DoneRequests: []store.OverviewDoneRequest{}, OpenQuestions: []store.OverviewQuestion{}, Blockers: []store.OverviewBlocker{},
	}
	encoded, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"null", "open_questions", "blockers", "queued_requests", "attention_truncated", "total_open_questions", "as_of", "done_truncated"} {
		t.Run(field, func(t *testing.T) {
			var payload map[string]any
			if err := json.Unmarshal(encoded, &payload); err != nil {
				t.Fatal(err)
			}
			switch field {
			case "null":
				payload = nil
			case "blockers", "attention_truncated":
				payload[field] = nil
			case "open_questions":
				payload[field] = map[string]any{}
			default:
				delete(payload, field)
			}
			srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(payload) }))
			defer srv.Close()
			client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			st := NewState(srv.URL)
			st.ApplySnapshot(makeSampleSnapshot(), nil)
			st.HandleKey(Key{Code: KeyEnter}, 25)
			st.ApplySnapshot(client.FetchOverview(t.Context()))
			if st.Status != StatusDisconnected || st.CurrentView().Attention.Resolved || st.Snapshot.TotalQuestions == 0 {
				t.Fatal("invalid overview cleared pending attention or looked fresh")
			}
		})
	}
}

func TestReviewHistoryTail(t *testing.T) {
	for _, rounds := range []int{3, 5, 6} {
		t.Run(strconv.Itoa(rounds), func(t *testing.T) {
			srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				enc := json.NewEncoder(w)
				switch r.URL.Path {
				case "/acp/v1/requests/" + testLiveReqID:
					_ = enc.Encode(domain.Request{ID: testLiveReqID, State: "in_progress"})
				case "/acp/v1/requests/" + testLiveReqID + "/reviews":
					after, _ := strconv.Atoi(r.URL.Query().Get("after"))
					next := after + 1
					if next >= rounds {
						next = 0
					}
					_ = enc.Encode(map[string]any{"items": []domain.RequestReview{{Round: after + 1}}, "next_after": next})
				default:
					_ = enc.Encode(map[string]any{"items": []any{}})
				}
			}))
			defer srv.Close()
			client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			att := client.FetchAttentionDetail(t.Context(), AttentionItem{Kind: AttentionBlocker, RequestID: testLiveReqID})
			req := client.FetchRequestDetail(t.Context(), testLiveReqID, "")
			if rounds > 5 {
				if !req.HistoryClipped || !att.HistoryClipped || att.LatestReview != nil || len(req.Reviews) > 0 {
					t.Fatal("clipped prefix used as latest review")
				}
			} else if att.LatestReview == nil || att.LatestReview.Round != rounds || len(req.Reviews) == 0 || req.Reviews[len(req.Reviews)-1].Round != rounds {
				t.Fatalf("latest review should be round %d", rounds)
			}
		})
	}
}
