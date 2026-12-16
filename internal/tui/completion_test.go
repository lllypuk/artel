package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestCompletionRefresh(t *testing.T) {
	for _, scenario := range []string{"request unavailable", "last turn running", "child retry", "help during completion", "manual retry"} {
		t.Run(scenario, func(t *testing.T) {
			const id = "22222222-2222-4222-8222-222222222222"
			var requests, metrics atomic.Int32
			var unavailable atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				enc := json.NewEncoder(w)
				switch r.URL.Path {
				case "/acp/v1/requests/" + id:
					if (requests.Add(1) == 1 && scenario == "request unavailable") || unavailable.Load() {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					_ = enc.Encode(domain.Request{ID: id, State: "done", Result: &domain.RequestResult{Summary: "Готово"}})
				case "/v1/stats/requests/" + id:
					rep := store.RequestMetricsReport{Flow: store.RequestFlow{State: "done"}}
					if metrics.Add(1) == 1 && scenario == "last turn running" {
						rep.Live.Running = []store.LiveRunningItem{{Role: domain.Coordinator}}
					} else {
						total := int64(4321)
						rep.Usage.TotalTokens = store.UsageCounter{Total: &total, ReportedTurns: 1, TotalTurns: 1}
					}
					_ = enc.Encode(rep)
				default:
					_ = enc.Encode(map[string]any{"items": []any{}, "next_after": 0})
				}
			}))
			defer srv.Close()
			client, err := NewClient(srv.URL, testSecretToken)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			st := NewState(srv.URL)
			st.Views = append(st.Views, ViewFrame{Kind: ViewRequest, Request: &RequestDetail{
				RequestID: id, Loaded: true, Request: &domain.Request{ID: id, State: "in_progress"},
				Metrics: &store.RequestMetricsReport{Flow: store.RequestFlow{State: "in_progress"}}, CardsFailed: scenario == "child retry",
			}})
			snap := OverviewSnapshot{DoneRequests: []RequestRow{{RequestID: id, State: "done"}}}
			if scenario == "child retry" {
				// Completion occurs after the overview was read but before GetRequest.
				snap = OverviewSnapshot{ActiveRequests: []RequestRow{{RequestID: id, State: "in_progress"}}}
			}
			r := runner{ctx: t.Context(), state: st, client: client, screen: &recordingScreen{w: 100, h: 30},
				detailCh:           make(chan detailResult, 1),
				detailFingerprints: map[string]string{},
				metricsRetryCount:  map[string]int{},
				metricsRetryAfter:  map[string]time.Time{},
			}
			if scenario == "child retry" {
				r.detailFingerprints["req:"+id] = requestMaterialFingerprint(snap, id)
			}
			if scenario == "help during completion" {
				cancelCompletionInHelp(t, &r, snap)
			}
			for range 3 {
				if err := r.handleOverviewResult(overviewResult{snap: snap}); err != nil {
					t.Fatal(err)
				}
				if r.detailInFlight {
					applyCompletionRead(t, &r)
				}
			}
			checkSettledRequest(t, *st.CurrentView().Request)
			before := metrics.Load()
			checkSettledRequest(t, client.FetchRequestDetail(t.Context(), id, ""))
			if metrics.Load() != before {
				t.Fatal("settled metrics were not cached")
			}
			if scenario == "manual retry" {
				checkManualRetry(t, &r, snap, &unavailable, &requests)
			}
		})
	}
}

func checkManualRetry(t *testing.T, r *runner, snap OverviewSnapshot, unavailable *atomic.Bool, requests *atomic.Int32) {
	t.Helper()
	unavailable.Store(true)
	r.refreshOpenDetail(true)
	applyCompletionRead(t, r)
	if d := r.state.CurrentView().Request; d.RefreshError == "" || d.Request == nil || d.Request.Result == nil {
		t.Fatal("failed manual refresh should preserve the result and show an error")
	}
	unavailable.Store(false)
	before := requests.Load()
	if err := r.handleOverviewResult(overviewResult{snap: snap}); err != nil {
		t.Fatal(err)
	}
	applyCompletionRead(t, r)
	checkSettledRequest(t, *r.state.CurrentView().Request)
	if requests.Load() != before+1 {
		t.Fatal("retry must read the request from the daemon, not the pre-failure cache")
	}
}

func applyCompletionRead(t *testing.T, r *runner) {
	t.Helper()
	if !r.detailInFlight {
		t.Fatal("detail read skipped")
	}
	select {
	case result := <-r.detailCh:
		if err := r.handleDetailResult(result); err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("detail timed out")
	}
}

// Exercise the real key path while the completion response is still in the queue.
func cancelCompletionInHelp(t *testing.T, r *runner, snap OverviewSnapshot) {
	t.Helper()
	if err := r.handleOverviewResult(overviewResult{snap: snap}); err != nil {
		t.Fatal(err)
	}
	var late detailResult
	select {
	case late = <-r.detailCh:
	case <-time.After(3 * time.Second):
		t.Fatal("missing initial response")
	}
	if _, err := r.handleKeyEvent(Key{Code: KeyRune, Rune: '?'}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleOverviewResult(overviewResult{snap: snap}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleDetailResult(late); err != nil {
		t.Fatal(err)
	}
	if _, err := r.handleKeyEvent(Key{Code: KeyEsc}); err != nil {
		t.Fatal(err)
	}
	if d := r.state.CurrentView().Request; d == nil || d.Request.State != "in_progress" {
		t.Fatal("cancelled result applied")
	}
}

func checkSettledRequest(t *testing.T, d RequestDetail) {
	t.Helper()
	if d.Request == nil || d.Request.Result == nil || d.Request.Result.Summary != "Готово" || d.RefreshError != "" {
		t.Fatalf("completion summary unavailable after refresh: %+v", d)
	}
	if d.Metrics == nil || len(d.Metrics.Live.Running) > 0 || d.Metrics.Usage.TotalTokens.Total == nil || *d.Metrics.Usage.TotalTokens.Total != 4321 {
		t.Fatalf("expected final usage after coordinator exit, got %+v", d.Metrics)
	}
}

func TestArchivedProjectAttention(t *testing.T) {
	for _, kind := range []AttentionKind{AttentionQuestion, AttentionBlocker} {
		t.Run(string(kind), func(t *testing.T) {
			s := NewState("http://127.0.0.1")
			item := AttentionItem{Kind: kind, Key: "attention", ProjectID: "p", RequestID: "r"}
			s.ApplySnapshot(OverviewSnapshot{Projects: []ProjectOverview{{ID: "p"}}, Attention: []AttentionItem{item}}, nil)
			detail := AttentionDetail{Loaded: true, Item: item}
			if kind == AttentionQuestion {
				detail.Decision = &domain.RequestDecision{Question: "Выбор?"}
			}
			s.Views = append(s.Views, ViewFrame{Kind: ViewAttention, Attention: &detail})
			s.ApplySnapshot(OverviewSnapshot{Projects: []ProjectOverview{{ID: "other"}}}, nil)
			check := func() {
				t.Helper()
				frame := strings.Join(RenderPlainLines(s, 110, 30, time.Now()), "\n")
				if !strings.Contains(frame, "Прежние данные") || strings.Contains(frame, "Ответ записан") || strings.Contains(frame, "Блокировка снята") {
					t.Fatalf("missing project should leave status unconfirmed:\n%s", frame)
				}
			}
			check()
			s.ApplyAttentionDetail(AttentionDetail{Loaded: true, Item: item, Decision: detail.Decision})
			check()
		})
	}
}
