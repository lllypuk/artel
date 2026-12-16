package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// TestPartialFailureRetentionAndDetailSequencing protects against:
// 1. First-load partial HTTP failure claiming there are no questions/blockers.
// 2. Subsequent partial project failure dropping known attention items or falsely
// marking an open question/blocker Resolved.
// 3. Transient detail refresh error wiping already-loaded question or request cards.
// 4. Out-of-order detail fetch results overwriting a newer recorded answer.
func TestPartialFailureRetentionAndDetailSequencing(t *testing.T) {
	now := time.Date(2026, 12, 15, 23, 55, 0, 0, time.UTC)

	// 1. First load where a project failed stats -> must NOT say "Вопросов владельцу и блокировок нет."
	s0 := NewState("http://127.0.0.1:7331")
	s0.ApplySnapshot(OverviewSnapshot{
		FetchedAt:          now,
		Projects:           []ProjectOverview{{ID: "p2", Name: "Бета", MetricsFailed: true}},
		AttentionUncertain: true,
		IncompleteMetrics:  true,
		FailedProjectIDs:   map[string]bool{"p2": true},
		PartialWarnings:    []string{"Бета: метрики/внимание недоступны"},
	}, nil)
	firstText := strings.Join(RenderPlainLines(s0, 96, 20, now), "\n")
	if strings.Contains(firstText, "Вопросов владельцу и блокировок нет") {
		t.Fatalf("partial first load must not claim zero questions/blockers:\n%s", firstText)
	}
	if !strings.Contains(firstText, "Неполные данные") || !strings.Contains(firstText, "Бета: метрики/внимание недоступны") {
		t.Fatalf("expected visible PartialWarnings and uncertain attention state:\n%s", firstText)
	}

	// 2. Healthy load followed by partial 503 on project p2 -> preserve attention and do NOT mark Resolved.
	s := NewState("http://127.0.0.1:7331")
	healthy := makeSampleSnapshot()
	s.ApplySnapshot(healthy, nil)

	s.HandleKey(Key{Code: KeyEnter}, 24)
	s.ApplyAttentionDetail(AttentionDetail{
		Item:   healthy.Attention[0],
		Loaded: true,
		Decision: &domain.RequestDecision{
			ID: "d1", RequestID: "r2", Question: "Какой режим выбрать?",
			Options: []string{"A", "B"}, Recommendation: "A",
		},
	})
	s.HandleKey(Key{Code: KeyEnter}, 24)
	s.ApplyRequestDetail(RequestDetail{
		RequestID:   "r2",
		ProjectName: "Бета",
		Loaded:      true,
		Request:     &domain.Request{ID: "r2", ProjectID: "p2", Goal: "Настроить политику ревью", State: "in_progress"},
		Cards:       []domain.RequestCard{{ID: "c1", RequestID: "r2", Title: "Карточка 1", State: "development"}},
	})

	partial := OverviewSnapshot{
		FetchedAt:                now,
		Projects:                 []ProjectOverview{healthy.Projects[0], {ID: "p2", Name: "Бета", MetricsFailed: true, RequestsFailed: true}},
		ActiveRequests:           []RequestRow{healthy.ActiveRequests[1]},
		AttentionUncertain:       true,
		IncompleteMetrics:        true,
		FailedProjectIDs:         map[string]bool{"p2": true},
		RequestsFailedProjectIDs: map[string]bool{"p2": true},
		PartialWarnings:          []string{"Бета: список запросов недоступен"},
	}
	s.ApplySnapshot(partial, nil)

	if s.Snapshot.TotalQuestions != 1 || s.Snapshot.TotalBlockers != 1 {
		t.Fatalf("partial failure dropped retained attention counts: q=%d b=%d", s.Snapshot.TotalQuestions, s.Snapshot.TotalBlockers)
	}
	attnFrame := s.Views[1].Attention
	if attnFrame.Resolved {
		t.Fatal("partial failure falsely marked open question as Resolved")
	}
	if !attnFrame.Stale {
		t.Fatal("expected open question marked Stale during project partial failure")
	}

	// Child detail fetch error must NOT wipe already-loaded Decision or Cards.
	s.ApplyAttentionDetail(AttentionDetail{Item: healthy.Attention[0], Loaded: true, LoadError: "Не удалось загрузить данные с arteld"})
	if s.Views[1].Attention.Decision == nil || s.Views[1].Attention.Decision.Question != "Какой режим выбрать?" || s.Views[1].Attention.RefreshError == "" {
		t.Fatalf("child fetch error wiped loaded question or missed RefreshError: %+v", s.Views[1].Attention)
	}
	s.ApplyRequestDetail(RequestDetail{RequestID: "r2", Loaded: true, LoadError: "Не удалось загрузить данные с arteld"})
	if s.Views[2].Request.Request == nil || len(s.Views[2].Request.Cards) != 1 || s.Views[2].Request.RefreshError == "" {
		t.Fatalf("child fetch error wiped loaded request/cards: %+v", s.Views[2].Request)
	}

	// 3. Out-of-order detail result with stale sequence must NOT overwrite newer answered decision.
	screen := &fakeScreen{w: 90, h: 24}
	r := &runner{screen: screen, state: s, detailSeq: 5}
	s.ApplyAttentionDetail(AttentionDetail{
		Item:     healthy.Attention[0],
		Loaded:   true,
		Resolved: true,
		Decision: &domain.RequestDecision{ID: "d1", RequestID: "r2", Question: "Какой режим выбрать?", Choice: "A"},
	})
	if err := r.handleDetailResult(detailResult{
		seq: 4,
		attention: &AttentionDetail{
			Item:     healthy.Attention[0],
			Loaded:   true,
			Resolved: false,
			Decision: &domain.RequestDecision{ID: "d1", RequestID: "r2", Question: "Какой режим выбрать?", Choice: ""},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if s.Views[1].Attention.Decision == nil || s.Views[1].Attention.Decision.Choice != "A" || !s.Views[1].Attention.Resolved {
		t.Fatalf("stale out-of-order detail result overwrote answered decision: %+v", s.Views[1].Attention)
	}
}

func newMetricsPriorityServer(projAlpha, projBeta string, alphaTodos, betaActive []domain.Request, modeManyActive *atomic.Bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []app.ProjectSummary{
					{ID: projAlpha, Name: "Альфа", RootPath: "/tmp/a", ReviewMode: domain.ReviewModeCoordinator, Version: 1},
					{ID: projBeta, Name: "Бета", RootPath: "/tmp/b", ReviewMode: domain.ReviewModeCoordinator, Version: 1},
				},
			})
		case r.URL.Path == "/acp/v1/requests":
			pid := r.URL.Query().Get("project_id")
			switch {
			case pid == projAlpha:
				_ = json.NewEncoder(w).Encode(map[string]any{"items": alphaTodos, "next_after": 0})
			case modeManyActive.Load():
				_ = json.NewEncoder(w).Encode(map[string]any{"items": betaActive, "next_after": 0})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"items": betaActive[:1], "next_after": 0})
			}
		case strings.HasPrefix(r.URL.Path, "/v1/stats/projects/"):
			pid := strings.TrimPrefix(r.URL.Path, "/v1/stats/projects/")
			_ = json.NewEncoder(w).Encode(store.ProjectMetricsReport{
				ProjectID: pid,
				Window:    store.MetricsWindow{AsOf: "2026-12-15T12:00:00Z"},
			})
		case strings.HasPrefix(r.URL.Path, "/v1/stats/requests/"):
			rid := strings.TrimPrefix(r.URL.Path, "/v1/stats/requests/")
			tok := int64(1234)
			el := int64(5000)
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
				ProjectID: projBeta,
				RequestID: rid,
				Window:    store.MetricsWindow{AsOf: "2026-12-15T12:00:00Z"},
				Flow:      store.RequestFlow{State: "in_progress", OpenElapsedMS: &el},
				Usage: store.UsageMetrics{
					ACPTurns:    1,
					TotalTokens: store.UsageCounter{Total: &tok, ReportedTurns: 1, TotalTurns: 1},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestMetricsPriorityAndAntiStarvation verifies that:
// 1. 32 todo requests in Project Alpha never starve active requests in Project Beta.
// 2. When active requests exceed maxLiveRequestMetrics, rotation covers all of them
// across refreshes and marks skipped active items incomplete.
func TestMetricsPriorityAndAntiStarvation(t *testing.T) {
	const (
		projAlpha = "11111111-1111-4111-8111-111111111101"
		projBeta  = "11111111-1111-4111-8111-111111111102"
	)
	makeUUID := func(prefix string, idx int) string {
		return fmt.Sprintf("%s-1111-4111-8111-%012d", prefix, idx+1)
	}

	alphaTodos := make([]domain.Request, maxLiveRequestMetrics)
	for i := range alphaTodos {
		alphaTodos[i] = domain.Request{
			ID: makeUUID("aaaaaaaa", i), ProjectID: projAlpha,
			Goal: fmt.Sprintf("Todo %d", i), State: "todo", CreatedAt: "2026-12-15T10:00:00Z",
		}
	}
	betaActive := make([]domain.Request, maxLiveRequestMetrics+2)
	for i := range betaActive {
		betaActive[i] = domain.Request{
			ID: makeUUID("bbbbbbbb", i), ProjectID: projBeta,
			Goal: fmt.Sprintf("Active %d", i), State: "in_progress", CreatedAt: fmt.Sprintf("2026-12-15T11:%02d:00Z", i),
		}
	}

	var modeManyActive atomic.Bool
	srv := newMetricsPriorityServer(projAlpha, projBeta, alphaTodos, betaActive, &modeManyActive)
	defer srv.Close()

	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap1, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1.ActiveRequests) != 1 || snap1.ActiveRequests[0].TokensTotal == nil || *snap1.ActiveRequests[0].TokensTotal != 1234 {
		t.Fatalf("active Beta request was starved by Alpha todos: %+v", snap1.ActiveRequests)
	}

	modeManyActive.Store(true)
	seenFresh := make(map[string]bool)
	recordFresh := func(snap OverviewSnapshot) {
		for _, r := range snap.ActiveRequests {
			if r.TokensKnown && !r.TokensIncomplete {
				seenFresh[r.RequestID] = true
			}
		}
	}
	snapA, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapA.MetricsSkippedCount != 2 || !snapA.IncompleteMetrics {
		t.Fatalf("expected 2 skipped active requests flagged incomplete, got skipped=%d incomplete=%v", snapA.MetricsSkippedCount, snapA.IncompleteMetrics)
	}
	recordFresh(snapA)

	snapB, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	recordFresh(snapB)
	if len(seenFresh) != len(betaActive) {
		t.Fatalf("expected all %d active requests to get fresh metrics across 2 rotated refreshes, got %d", len(betaActive), len(seenFresh))
	}
}

type deepHistoryFixture struct {
	reqID          string
	targetDec      string
	totalDecPg     int
	totalChPg      int
	decZeroHits    atomic.Int32
	chZeroHits     atomic.Int32
	targetAnswered atomic.Bool
}

func (f *deepHistoryFixture) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	pageIdx := int(after / pageSize)

	switch r.URL.Path {
	case "/acp/v1/requests/" + f.reqID + "/decisions":
		f.handleDecisions(w, after, pageIdx)
	case "/acp/v1/requests/" + f.reqID + "/channel":
		f.handleChannel(w, after, pageIdx)
	case "/v1/stats/requests/" + f.reqID:
		_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
			RequestID: f.reqID,
			Live: store.LiveMetrics{
				Blocked: []store.LiveBlockedItem{{
					RequestID: f.reqID, Participant: domain.Coordinator, Role: domain.Coordinator,
					Blocker: store.LiveBlocker{Kind: "setup_failure"},
				}},
			},
		})
	case "/acp/v1/requests/" + f.reqID + "/reviews":
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestReview{}, "next_after": 0})
	default:
		http.NotFound(w, r)
	}
}

func (f *deepHistoryFixture) handleDecisions(w http.ResponseWriter, after int64, pageIdx int) {
	if after == 0 {
		f.decZeroHits.Add(1)
	}
	var items []domain.RequestDecision
	if pageIdx == f.totalDecPg-1 {
		choice := ""
		if f.targetAnswered.Load() {
			choice = "Выбранный вариант"
		}
		items = []domain.RequestDecision{{
			ID: f.targetDec, RequestID: f.reqID, Question: "Глубокий вопрос #451",
			Options: []string{"Выбранный вариант", "Другой"}, Recommendation: "Выбранный вариант", Choice: choice,
		}}
	} else {
		items = []domain.RequestDecision{{
			ID: fmt.Sprintf("77777777-7777-4777-8777-%012d", pageIdx+1), RequestID: f.reqID,
			Question: "Старый вопрос", Choice: "Да",
		}}
	}
	nextAfter := int64((pageIdx + 1) * pageSize)
	if pageIdx >= f.totalDecPg-1 {
		nextAfter = 0
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_after": nextAfter})
}

func (f *deepHistoryFixture) handleChannel(w http.ResponseWriter, after int64, pageIdx int) {
	if after == 0 {
		f.chZeroHits.Add(1)
	}
	var items []domain.ChannelMessage
	switch pageIdx {
	case 0:
		items = []domain.ChannelMessage{{ID: "m-old", RequestID: f.reqID, Author: "arteld", Recipient: "owner", Text: "Старая причина из начала истории"}}
	case f.totalChPg - 1:
		items = []domain.ChannelMessage{{ID: "m-new", RequestID: f.reqID, Author: "arteld", Recipient: "owner", Text: "Актуальная причина блокировки coordinator"}}
	}
	nextAfter := int64((pageIdx + 1) * pageSize)
	if pageIdx >= f.totalChPg-1 {
		nextAfter = 0
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_after": nextAfter})
}

// TestAdvancingCursorsForDeepDecisionsAndChannel verifies:
// 1. An open owner decision beyond 400 older decisions is reached across bounded
// cycles without rescanning from 0, and refreshes in O(1) once located.
// 2. A truncated channel (>250 messages) does NOT display an older notice as the
// current block reason, advances forward without rescanning from 0, and displays
// the real latest notice once the tail is reached.
func TestAdvancingCursorsForDeepDecisionsAndChannel(t *testing.T) {
	fx := &deepHistoryFixture{
		reqID:      "55555555-5555-4555-8555-555555555555",
		targetDec:  "66666666-6666-4666-8666-666666666666",
		totalDecPg: 10,
		totalChPg:  7,
	}
	srv := httptest.NewServer(http.HandlerFunc(fx.handle))
	defer srv.Close()

	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	qItem := AttentionItem{Key: "attn:question:" + fx.targetDec, Kind: AttentionQuestion, RequestID: fx.reqID, DecisionID: fx.targetDec}

	d1 := client.FetchAttentionDetail(context.Background(), qItem)
	if !d1.ScanningHistory || d1.Decision != nil || d1.LoadError != "" {
		t.Fatalf("expected ScanningHistory=true on first bounded step, got %+v", d1)
	}
	d2 := client.FetchAttentionDetail(context.Background(), qItem)
	if d2.Decision == nil || d2.Decision.Question != "Глубокий вопрос #451" || d2.Resolved {
		t.Fatalf("expected deep decision loaded on second bounded step, got %+v", d2)
	}
	if fx.decZeroHits.Load() != 1 {
		t.Fatalf("expected after=0 hit only once, got %d", fx.decZeroHits.Load())
	}
	fx.targetAnswered.Store(true)
	d3 := client.FetchAttentionDetail(context.Background(), qItem)
	if !d3.Resolved || d3.Decision == nil || d3.Decision.Choice != "Выбранный вариант" {
		t.Fatalf("expected O(1) refresh to observe external answer, got %+v", d3)
	}
	if fx.decZeroHits.Load() != 1 {
		t.Fatalf("expected zero rescan from 0 on O(1) refresh, got %d hits", fx.decZeroHits.Load())
	}

	bItem := AttentionItem{Key: "attn:blocker:" + fx.reqID + ":coordinator", Kind: AttentionBlocker, RequestID: fx.reqID, Participant: domain.Coordinator, Role: "коорд"}
	b1 := client.FetchAttentionDetail(context.Background(), bItem)
	if !b1.ChannelTruncated || b1.ChannelNotice != "" {
		t.Fatalf("truncated channel must not present old notice as current cause: truncated=%v notice=%q", b1.ChannelTruncated, b1.ChannelNotice)
	}
	b2 := client.FetchAttentionDetail(context.Background(), bItem)
	if b2.ChannelTruncated || !strings.Contains(b2.ChannelNotice, "Актуальная причина блокировки") {
		t.Fatalf("expected real tail notice on second bounded step, got truncated=%v notice=%q", b2.ChannelTruncated, b2.ChannelNotice)
	}
	if fx.chZeroHits.Load() != 1 {
		t.Fatalf("expected channel after=0 hit only once, got %d", fx.chZeroHits.Load())
	}
}
