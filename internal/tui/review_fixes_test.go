package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// TestPartialFailureRetentionAndDetailSequencing protects against:
// 1. First-load partial HTTP failure claiming there are no questions/blockers.
// 2. Subsequent HTTP failure dropping known attention items or falsely
// marking an open question/blocker Resolved.
// 3. Transient detail refresh error wiping already-loaded question or request cards.
// 4. Out-of-order detail fetch results overwriting a newer recorded answer.
func TestPartialFailureRetentionAndDetailSequencing(t *testing.T) {
	now := time.Date(2026, 12, 15, 23, 55, 0, 0, time.UTC)

	// 1. First load with incomplete attention -> must NOT say "Вопросов владельцу и блокировок нет."
	s0 := NewState("http://127.0.0.1:7331")
	s0.ApplySnapshot(OverviewSnapshot{
		FetchedAt:          now,
		Projects:           []ProjectOverview{{ID: "p2", Name: "Бета"}},
		AttentionUncertain: true,
		IncompleteMetrics:  true,
		PartialWarnings:    []string{"Бета: метрики/внимание недоступны"},
	}, nil)
	firstText := strings.Join(RenderPlainLines(s0, 96, 20, now), "\n")
	if strings.Contains(firstText, "Вопросов владельцу и блокировок нет") {
		t.Fatalf("partial first load must not claim zero questions/blockers:\n%s", firstText)
	}
	if !strings.Contains(firstText, "Неполные данные") || !strings.Contains(firstText, "Бета: метрики/внимание недоступны") {
		t.Fatalf("expected visible PartialWarnings and uncertain attention state:\n%s", firstText)
	}

	// 2. Healthy load followed by HTTP 503 -> preserve attention and do NOT mark Resolved.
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

	s.ApplySnapshot(OverviewSnapshot{}, ErrUnavailable)
	if s.Snapshot.TotalQuestions != 1 || s.Snapshot.TotalBlockers != 1 {
		t.Fatalf("partial failure dropped retained attention counts: q=%d b=%d", s.Snapshot.TotalQuestions, s.Snapshot.TotalBlockers)
	}
	attnFrame := s.Views[1].Attention
	if attnFrame.Resolved {
		t.Fatal("partial failure falsely marked open question as Resolved")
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
	srv := localtest.NewServer(t, http.HandlerFunc(fx.handle))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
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
