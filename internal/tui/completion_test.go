package tui

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestCompletionRefresh(t *testing.T) {
	for _, scenario := range []string{"request unavailable", "last turn running", "child retry", "help during completion", "manual retry"} {
		t.Run(scenario, func(t *testing.T) {
			const id = "22222222-2222-4222-8222-222222222222"
			var requests, metrics atomic.Int32
			var unavailable atomic.Bool
			srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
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

func TestOpenAttentionReconcilesExternalClosure(t *testing.T) {
	for _, choice := range []string{"", "yes"} {
		t.Run("choice="+choice, func(t *testing.T) {
			testOpenAttentionReconcilesExternalClosure(t, choice)
		})
	}
}

func testOpenAttentionReconcilesExternalClosure(t *testing.T, choice string) {
	t.Helper()
	item := AttentionItem{Kind: AttentionQuestion, Key: "question", ProjectID: testProjID, RequestID: testLiveReqID, DecisionID: testQuestionA}
	var parentReads, decisionReads atomic.Int32
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			t.Errorf("attention issued %s", req.Method)
		}
		switch req.URL.Path {
		case "/acp/v1/requests/" + item.RequestID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: item.RequestID, State: domain.RequestClosedExternal})
			parentReads.Add(1)
		case "/acp/v1/requests/" + item.RequestID + "/decisions":
			if decisionReads.Add(1) == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			dec := domain.RequestDecision{ID: item.DecisionID, RequestID: item.RequestID, Question: "Продолжать?", Options: []string{"yes", "no"}, Choice: choice}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestDecision{dec}, "next_after": 0})
		default:
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	s := NewState(srv.URL)
	open := OverviewSnapshot{Projects: []ProjectOverview{{ID: item.ProjectID}}, Attention: []AttentionItem{item},
		ActiveRequests: []RequestRow{{RequestID: item.RequestID, State: "in_progress"}}}
	s.ApplySnapshot(open, nil)
	late := AttentionDetail{Item: item, Loaded: true, Decision: &domain.RequestDecision{Question: "Продолжать?", Options: []string{"yes", "no"}}}
	s.Views = append(s.Views, ViewFrame{Kind: ViewAttention, Attention: &late})
	r := runner{ctx: t.Context(), state: s, client: client, screen: &recordingScreen{w: 120, h: 40},
		detailCh: make(chan detailResult, 1), detailFingerprints: map[string]string{}}

	// Closure and the question are both absent from this limited overview.
	s.ApplySnapshot(OverviewSnapshot{Projects: open.Projects}, nil)
	r.refreshOpenDetail(false)
	applyCompletionRead(t, &r)
	att := s.CurrentView().Attention
	if !att.requestClosedExternal || att.decisionCheckedAfterClosure || att.RefreshError == "" || att.Resolved {
		t.Fatalf("read failure was confused with an answer or final absence: %+v", att)
	}
	r.refreshOpenDetail(false)
	applyCompletionRead(t, &r)
	s.ApplySnapshot(open, nil) // A late snapshot and a pre-closure response cannot undo the outcome.
	s.ApplyAttentionDetail(late)
	assertClosedQuestionFrame(t, s, choice)
	r.refreshOpenDetail(false)
	if r.detailInFlight || parentReads.Load() != 1 || decisionReads.Load() != 2 {
		t.Fatalf("settled question read again: request=%d decisions=%d", parentReads.Load(), decisionReads.Load())
	}
}

func assertClosedQuestionFrame(t *testing.T, s *State, choice string) {
	t.Helper()
	frame := strings.Join(RenderPlainLines(s, 120, 40, time.Now()), "\n")
	if choice == "" {
		if !strings.Contains(frame, "Без ответа на момент закрытия запроса") || strings.Contains(frame, "Ответ записан") {
			t.Fatalf("wrong status for unanswered decision:\n%s", frame)
		}
	} else if !strings.Contains(frame, "Ответ записан") || !strings.Contains(frame, "Записанный выбор владельца") {
		t.Fatalf("answer recorded before closure was lost:\n%s", frame)
	}
	if strings.Contains(frame, "requests answer") || strings.Contains(frame, "bash: --choice") {
		t.Fatalf("closed question still offers a way to answer:\n%s", frame)
	}
}
