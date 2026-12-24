package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func makeCardCompareTestSummary(id string, activeMS, tok int64) store.RequestCardSummary {
	z := int64(0)
	return store.RequestCardSummary{
		CardID:                 id,
		State:                  "development",
		StageTime:              map[string]store.StageTimeMetric{"review": {TotalMS: &z, KnownCards: 1}},
		QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: &z, KnownCards: 1},
		DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: &z, KnownCards: 1},
		DeveloperEffort:        store.EffortMetric{WallClockActiveMS: &activeMS},
		Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: &tok, ReportedTurns: 1, TotalTurns: 1}},
	}
}

func TestCardHistoryNavigationAndReturnPreservation(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	t.Run("single_card_enter_opens_history_before_len_le_1_branch", func(t *testing.T) {
		checkCardHistorySingleCardEnter(t, asOf)
	})
	t.Run("empty_cards_enter_is_noop", func(t *testing.T) {
		checkCardHistoryEmptyCardsEnter(t, asOf)
	})
	t.Run("help_scroll_and_mismatched_card_drop", func(t *testing.T) {
		checkCardHistoryHelpScrollAndMismatchDrop(t, now, asOf)
	})
}

func checkCardHistorySingleCardEnter(t *testing.T, asOf string) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardCompare,
		CardCompare: &CardCompareDetail{
			RequestID:      testLiveReqID,
			ProjectName:    "Альфа",
			RequestGoal:    "Одиночная карточка",
			Loaded:         true,
			CardsLoaded:    true,
			SelectedCardID: testCardA,
			CardTitles:     map[string]string{testCardA: "Единственная карточка"},
			Metrics: &store.RequestMetricsReport{
				ProjectID: testProjID,
				RequestID: testLiveReqID,
				Window:    store.MetricsWindow{AsOf: asOf},
				Flow:      store.RequestFlow{State: "in_progress"},
				Cards:     []store.RequestCardSummary{makeCardCompareTestSummary(testCardA, 25_000, 1500)},
			},
		},
	})
	act := s.HandleKey(Key{Code: KeyEnter}, 20)
	if act.Kind != ActionFetchDetail || act.View != ViewCardHistory || act.RequestID != testLiveReqID || act.CardID != testCardA {
		t.Fatalf("Enter on single card must open ViewCardHistory, got act=%+v view=%s", act, s.CurrentView().Kind)
	}
	if s.CurrentView().Kind != ViewCardHistory || s.CurrentView().CardHistory.CardTitle != "Единственная карточка" {
		t.Fatalf("unexpected CardHistory state: %+v", s.CurrentView().CardHistory)
	}
	back := s.HandleKey(Key{Code: KeyBackspace}, 20)
	if back.Kind != ActionFetchDetail || back.View != ViewCardCompare || s.CurrentView().Kind != ViewCardCompare {
		t.Fatalf("Backspace must return to ViewCardCompare, got act=%+v view=%s", back, s.CurrentView().Kind)
	}
	if s.CurrentView().CardCompare.SelectedCardID != testCardA {
		t.Fatalf("expected selection %s preserved, got %s", testCardA, s.CurrentView().CardCompare.SelectedCardID)
	}
}

func checkCardHistoryEmptyCardsEnter(t *testing.T, asOf string) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardCompare,
		CardCompare: &CardCompareDetail{
			RequestID: testLiveReqID,
			Loaded:    true,
			Metrics: &store.RequestMetricsReport{
				ProjectID: testProjID,
				RequestID: testLiveReqID,
				Window:    store.MetricsWindow{AsOf: asOf},
				Flow:      store.RequestFlow{State: "in_progress"},
				Cards:     []store.RequestCardSummary{},
			},
		},
	})
	if act := s.HandleKey(Key{Code: KeyEnter}, 20); act.Kind != ActionNone || s.CurrentView().Kind != ViewCardCompare {
		t.Fatalf("Enter on 0 cards must be a no-op, got act=%+v view=%s", act, s.CurrentView().Kind)
	}
}

func checkCardHistoryHelpScrollAndMismatchDrop(t *testing.T, now time.Time, asOf string) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind:   ViewCardCompare,
		Scroll: 5,
		CardCompare: &CardCompareDetail{
			RequestID:      testLiveReqID,
			Loaded:         true,
			SelectedCardID: testCardB,
			CardTitles:     map[string]string{testCardA: "Карта А", testCardB: "Карта Б"},
			Metrics: &store.RequestMetricsReport{
				ProjectID: testProjID,
				RequestID: testLiveReqID,
				Window:    store.MetricsWindow{AsOf: asOf},
				Flow:      store.RequestFlow{State: "in_progress"},
				Cards:     []store.RequestCardSummary{makeCardCompareTestSummary(testCardA, 10_000, 500), makeCardCompareTestSummary(testCardB, 20_000, 900)},
			},
		},
	})
	act := s.HandleKey(Key{Code: KeyEnter}, 18)
	if act.View != ViewCardHistory || act.CardID != testCardB {
		t.Fatalf("expected ViewCardHistory for card B, got %+v", act)
	}
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID,
		CardID:    testCardA,
		CardTitle: "ЧУЖАЯ КАРТОЧКА",
		Loaded:    true,
	})
	if s.CurrentView().CardHistory.CardID != testCardB || s.CurrentView().CardHistory.Loaded {
		t.Fatalf("mismatched CardID corrupted open ViewCardHistory: %+v", s.CurrentView().CardHistory)
	}
	s.HandleKey(Key{Code: KeyDown}, 18)
	s.HandleKey(Key{Code: KeyDown}, 18)
	s.HandleKey(Key{Code: KeyRune, Rune: '?'}, 18)
	helpPlain := strings.Join(RenderPlainLines(s, 110, 30, now), "\n")
	if !strings.Contains(helpPlain, "историю выбранной карточки") {
		t.Fatalf("help missing card history shortcut:\n%s", helpPlain)
	}
	s.HandleKey(Key{Code: KeyEsc}, 18)
	if s.CurrentView().Kind != ViewCardHistory || s.CurrentView().Scroll != 2 {
		t.Fatalf("returning from help lost ViewCardHistory scroll: view=%s scroll=%d", s.CurrentView().Kind, s.CurrentView().Scroll)
	}
	s.HandleKey(Key{Code: KeyEsc}, 18)
	if s.CurrentView().Kind != ViewCardCompare || s.CurrentView().CardCompare.SelectedCardID != testCardB || s.CurrentView().Scroll != 5 {
		t.Fatalf("Esc did not preserve ViewCardCompare selection/scroll: view=%s sel=%s scroll=%d",
			s.CurrentView().Kind, s.CurrentView().CardCompare.SelectedCardID, s.CurrentView().Scroll)
	}
}

func serveTestTransitionsMode(w http.ResponseWriter, r *http.Request, mode string, transLimit25 *atomic.Int32) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	switch mode {
	case "null_items":
		_, _ = w.Write([]byte(`{"items":null,"next_after":0}`))
	case "empty_obj":
		_, _ = w.Write([]byte(`{}`))
	case "two_pages":
		if after == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.CardTransition{
					{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: "2026-12-16T11:50:00Z"},
				},
				"next_after": 1,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []domain.CardTransition{
				{RequestID: testLiveReqID, CardID: testCardA, From: "development", To: "review", Revision: "aaaa1111bbbb2222cccc3333dddd4444eeee5555", Version: 3, Author: testCardA, CreatedAt: "2026-12-16T11:55:00Z"},
			},
			"next_after": 0,
		})
	case "clipped_infinite":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []domain.CardTransition{
				{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: after + 2, Author: testCardA, CreatedAt: "2026-12-16T11:50:00Z"},
			},
			"next_after": after + 1,
		})
	case "backoff":
		if limit > 25 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		transLimit25.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []domain.CardTransition{
				{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: "2026-12-16T11:50:00Z"},
			},
			"next_after": 0,
		})
	}
}

func TestCardHistoryClientValidationAndBoundedPagination(t *testing.T) {
	asOf := "2026-12-16T12:00:00Z"
	var (
		taskPayload  atomic.Value
		transMode    atomic.Value
		transLimit25 atomic.Int32
	)
	taskPayload.Store(`{}`)
	transMode.Store("null_items")

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/stats/tasks/" + testCardA:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(taskPayload.Load().(string)))
		case "/acp/v1/requests/" + testLiveReqID + "/cards/" + testCardA + "/transitions":
			w.Header().Set("Content-Type", "application/json")
			serveTestTransitionsMode(w, r, transMode.Load().(string), &transLimit25)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), "test-owner-token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.CardMetrics(t.Context(), testLiveReqID, testCardA); err == nil {
		t.Fatalf("expected error on empty {} CardMetrics payload")
	}
	badIDPayload := fmt.Sprintf(`{"project_id":%q,"request_id":%q,"card_id":%q,"window":{"as_of":%q},"live":{},"flow":{"state":"development","stage_time":{},"queue_time_in_period":{"known_cards":1,"unknown_cards":0},"dependency_wait_in_period":{"known_cards":1,"unknown_cards":0}},"developer_effort":{"claimed_turns":0,"overlapping_turns":0,"open_turns":0,"known_duration_turns":0,"unknown_duration_turns":0},"developer_blocked_ms":0,"developer_unknown_block_intervals":0,"quality":{"review_submissions":0,"review_returns":0,"rework_returns":0},"reliability":{"open_turns":0,"automatic_setup_retries":0,"automatic_setup_requeues":0},"usage":{"acp_turns":0,"total_tokens":{"overflow":false,"reported_turns":0,"missing_turns":0,"total_turns":0}}}`,
		testProjID, testLiveReqID, testCardB, asOf)
	taskPayload.Store(badIDPayload)
	if _, err := client.CardMetrics(t.Context(), testLiveReqID, testCardA); err == nil {
		t.Fatalf("expected error on mismatched card_id in CardMetrics")
	}

	if _, _, err := client.ListCardTransitionsBounded(t.Context(), testLiveReqID, testCardA); err == nil {
		t.Fatalf("expected error on items:null transitions page")
	}
	transMode.Store("empty_obj")
	if _, _, err := client.ListCardTransitionsBounded(t.Context(), testLiveReqID, testCardA); err == nil {
		t.Fatalf("expected error on empty {} transitions page")
	}

	transMode.Store("two_pages")
	trs, clipped, err := client.ListCardTransitionsBounded(t.Context(), testLiveReqID, testCardA)
	if err != nil || clipped || len(trs) != 2 {
		t.Fatalf("expected 2 transitions unclipped, got len=%d clipped=%t err=%v", len(trs), clipped, err)
	}

	transMode.Store("clipped_infinite")
	trs, clipped, err = client.ListCardTransitionsBounded(t.Context(), testLiveReqID, testCardA)
	if err != nil || !clipped || len(trs) != maxTransitionPages {
		t.Fatalf("expected %d clipped transitions, got len=%d clipped=%t err=%v", maxTransitionPages, len(trs), clipped, err)
	}

	transMode.Store("backoff")
	trs, clipped, err = client.ListCardTransitionsBounded(t.Context(), testLiveReqID, testCardA)
	if err != nil || clipped || len(trs) != 1 || transLimit25.Load() == 0 {
		t.Fatalf("expected backoff pagination to succeed, got len=%d clipped=%t hits=%d err=%v", len(trs), clipped, transLimit25.Load(), err)
	}
}

func TestCardHistoryVerifiedRevisionsAndIntervalsRendering(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 10, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	t.Run("candidate_revision_not_treated_as_verified_and_reopen_tracked", func(t *testing.T) {
		candRev := "1111111111111111111111111111111111111111"
		ver1 := "2222222222222222222222222222222222222222"
		ver2 := "3333333333333333333333333333333333333333"

		// Only candidate submitted to review -> 0 verified revisions.
		onlyCand := []domain.CardTransition{
			{From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: "2026-12-16T12:00:00Z"},
			{From: "development", To: "review", Revision: candRev, Version: 3, Author: testCardA, CreatedAt: "2026-12-16T12:02:00Z"},
		}
		if got := extractVerifiedCardRevisions(onlyCand); len(got) != 0 {
			t.Fatalf("candidate revision in review must NOT be treated as verified: %+v", got)
		}

		// Return from review clears candidate; first acceptance verified; reopen marks it reopened; second acceptance verified.
		full := []domain.CardTransition{
			{From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: "2026-12-16T12:00:00Z"},
			{From: "development", To: "review", Revision: candRev, Version: 3, Author: testCardA, CreatedAt: "2026-12-16T12:02:00Z"},
			{From: "review", To: "development", Version: 4, Author: domain.Coordinator, Reason: "Нужен тест", CreatedAt: "2026-12-16T12:03:00Z"},
			{From: "development", To: "review", Revision: ver1, Version: 5, Author: testCardA, CreatedAt: "2026-12-16T12:05:00Z"},
			{From: "review", To: "done", Revision: ver1, Version: 6, Author: domain.Coordinator, Reason: "Принято v1", CreatedAt: "2026-12-16T12:06:00Z"},
			{From: "done", To: "development", Version: 7, Author: domain.Coordinator, Reason: "Замечание финального ревью", CreatedAt: "2026-12-16T12:07:00Z"},
			{From: "development", To: "review", Revision: ver2, Version: 8, Author: testCardA, CreatedAt: "2026-12-16T12:08:00Z"},
			{From: "review", To: "done", Revision: ver2, Version: 9, Author: domain.Coordinator, Reason: "Принято v2", CreatedAt: "2026-12-16T12:09:00Z"},
		}
		vers := extractVerifiedCardRevisions(full)
		if len(vers) != 2 {
			t.Fatalf("expected 2 verified revisions, got %+v", vers)
		}
		if vers[0].Revision != ver1 || !vers[0].ReopenedAfter || vers[1].Revision != ver2 || vers[1].ReopenedAfter {
			t.Fatalf("unexpected verified revisions metadata: %+v", vers)
		}

		s := NewState("http://127.0.0.1:7331")
		s.Views = append(s.Views, ViewFrame{
			Kind: ViewCardHistory,
			CardHistory: &CardHistoryDetail{
				RequestID:         testLiveReqID,
				CardID:            testCardA,
				CardTitle:         "История ревизий",
				Loaded:            true,
				TaskError:         "локальный API недоступен",
				TransitionsLoaded: true,
				Transitions:       full,
			},
		})
		plain := strings.Join(RenderPlainLines(s, 120, 60, now), "\n")
		flat := strings.Join(strings.Fields(plain), " ")
		for _, want := range []string{
			"Не удалось загрузить метрики карточки (stats task)",
			"По переходам: возвраты — всего 2 (с ревью 1) · повторные открытия (из «готова») — 1",
			ver1 + " — готова (v6",
			"[позже переоткрыта]",
			ver2 + " — готова (v9",
			"[возврат с ревью]",
			"[повторное открытие]",
			"рев. 11111111 (кандидат)",
		} {
			if !strings.Contains(flat, want) {
				t.Fatalf("missing %q in degraded transitions render:\n%s", want, plain)
			}
		}
		if strings.Contains(flat, "• "+candRev) {
			t.Fatalf("returned candidate revision must not appear in verified list:\n%s", plain)
		}
	})

	t.Run("clipped_transitions_never_fabricate_ongoing_interval", func(t *testing.T) {
		s := NewState("http://127.0.0.1:7331")
		s.Views = append(s.Views, ViewFrame{
			Kind: ViewCardHistory,
			CardHistory: &CardHistoryDetail{
				RequestID:          testLiveReqID,
				CardID:             testCardA,
				CardTitle:          "Длинная история",
				Loaded:             true,
				TransitionsLoaded:  true,
				TransitionsClipped: true,
				TaskMetrics: &store.CardMetricsReport{
					ProjectID: testProjID,
					RequestID: testLiveReqID,
					CardID:    testCardA,
					Window:    store.MetricsWindow{AsOf: asOf},
					Flow: store.CardFlow{
						State:     "development",
						StageTime: map[string]store.StageTimeMetric{},
					},
				},
				Transitions: []domain.CardTransition{
					{From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: "2026-12-16T12:00:00Z"},
				},
			},
		})
		plain := strings.Join(RenderPlainLines(s, 110, 40, now), "\n")
		flat := strings.Join(strings.Fields(plain), " ")
		if !strings.Contains(flat, "История переходов ограничена окном чтения") ||
			!strings.Contains(flat, "длит. в «разработка»: н/д (история ограничена)") {
			t.Fatalf("clipped transitions must show clipping warning and not fabricate ongoing duration:\n%s", plain)
		}
	})

	t.Run("impossible_transitions_and_invalid_revisions_never_verified", func(t *testing.T) {
		validSHA := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		invalid := []domain.CardTransition{
			{From: "planned", To: "done", Revision: validSHA, Version: 2, Author: domain.Coordinator, CreatedAt: "2026-12-16T12:01:00Z"},
			{From: "development", To: "done", Revision: validSHA, Version: 3, Author: domain.Coordinator, CreatedAt: "2026-12-16T12:02:00Z"},
			{From: "review", To: "done", Revision: validSHA, Version: 4, Author: testCardA, CreatedAt: "2026-12-16T12:03:00Z"},
			{From: "review", To: "done", Revision: "not-a-valid-sha", Version: 5, Author: domain.Coordinator, CreatedAt: "2026-12-16T12:04:00Z"},
			{From: "review", To: "done", Revision: strings.ToUpper(validSHA), Version: 6, Author: domain.Coordinator, CreatedAt: "2026-12-16T12:05:00Z"},
		}
		if got := extractVerifiedCardRevisions(invalid); len(got) != 0 {
			t.Fatalf("impossible transitions or invalid revisions must not be treated as verified: %+v", got)
		}
		s := NewState("http://127.0.0.1:7331")
		s.Views = append(s.Views, ViewFrame{
			Kind: ViewCardHistory,
			CardHistory: &CardHistoryDetail{
				RequestID:         testLiveReqID,
				CardID:            testCardA,
				CardTitle:         "Некорректные переходы",
				Loaded:            true,
				TransitionsLoaded: true,
				Transitions:       invalid,
			},
		})
		plain := strings.Join(RenderPlainLines(s, 120, 45, now), "\n")
		if strings.Contains(plain, "[подтв. рев.]") || !strings.Contains(plain, "Подтверждённых ревизий не записано.") {
			t.Fatalf("invalid transitions/revisions must not receive verified badge:\n%s", plain)
		}
	})
}

// TestCardHistorySnapshotMismatchStaleAndRecovery protects against:
//  1. Fresh stats task (done) + stale transitions (review) falsely rendering a
//     growing "ревью … (идёт сейчас)" tail after the card already completed, and
//     verifies recovery once transitions succeed.
//  2. Stale stats task (review, older as_of) + fresh transitions (review -> development
//     or review -> done after as_of) falsely computing 0с (идёт сейчас) or showing
//     the stale stage as confirmed in the header/summary/stages, plus recovery.
//  3. Independent HTTP read race without HTTP error (transition later than as_of
//     or mismatched stage) falsely rendering 0с / (идёт сейчас) or poisoning settled cache.
//  4. Stale stats task or stale empty transitions on an empty transition list falsely
//     claiming an ongoing confirmed interval in the header or transition body.
func TestCardHistorySnapshotMismatchStaleAndRecovery(t *testing.T) {
	t.Run("fresh_done_task_with_stale_review_transitions_and_recovery", func(t *testing.T) {
		checkFreshDoneWithStaleReviewTransitions(t)
	})
	t.Run("stale_task_with_fresh_later_transitions_and_recovery", func(t *testing.T) {
		checkStaleTaskWithFreshLaterTransitions(t)
	})
	t.Run("no_http_error_independent_read_race_and_no_settled_cache", func(t *testing.T) {
		checkIndependentReadRaceWithoutHTTPError(t)
	})
	t.Run("empty_transitions_tail_and_header_with_stale_snapshots", func(t *testing.T) {
		checkEmptyTailWithStaleSnapshots(t)
	})
	t.Run("unconfirmed_live_categories_and_recovery", func(t *testing.T) {
		checkUnconfirmedLiveCategoriesAndRecovery(t)
	})
	t.Run("stale_peer_does_not_poll_healthy_done_section_forever", func(t *testing.T) {
		checkStalePeerDoesNotPollHealthyDoneSection(t)
	})
}

func makeSnapshotTestTaskMetrics(asOf, created, state string, completed *string, leadOrOpenMS, devMS, revMS int64) *store.CardMetricsReport {
	z := int64(0)
	rep := &store.CardMetricsReport{
		ProjectID: testProjID,
		RequestID: testLiveReqID,
		CardID:    testCardA,
		Window:    store.MetricsWindow{AsOf: asOf},
		Flow: store.CardFlow{
			State:       state,
			CreatedAt:   &created,
			CompletedAt: completed,
			StageTime: map[string]store.StageTimeMetric{
				"planned":     {TotalMS: &z, KnownCards: 1},
				"development": {TotalMS: &devMS, KnownCards: 1},
				"review":      {TotalMS: &revMS, KnownCards: 1},
			},
			QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: &z, KnownCards: 1},
			DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: &z, KnownCards: 1},
		},
		DeveloperEffort: store.EffortMetric{WallClockActiveMS: &devMS},
		Usage:           store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(1000), ReportedTurns: 1, TotalTurns: 1}},
	}
	if state == "done" {
		rep.Flow.LeadTimeMS = &leadOrOpenMS
	} else {
		rep.Flow.OpenElapsedMS = &leadOrOpenMS
	}
	return rep
}

func checkFreshDoneWithStaleReviewTransitions(t *testing.T) {
	t.Helper()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	created := t0.Format(time.RFC3339Nano)
	revCand := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	// Snapshot 1: consistent in-review state at t0 + 3m.
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardHistory,
		CardHistory: &CardHistoryDetail{
			RequestID: testLiveReqID, CardID: testCardA, CardTitle: "Карта ревью",
		},
	})
	snap1Trs := []domain.CardTransition{
		{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: t0.Add(10 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "development", To: "review", Revision: revCand, Version: 3, Author: testCardA, CreatedAt: t0.Add(2 * time.Minute).Format(time.RFC3339Nano)},
	}
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(3*time.Minute).Format(time.RFC3339Nano), created, "review", nil, 180_000, 110_000, 60_000),
		TransitionsLoaded: true,
		Transitions:       snap1Trs,
	})
	plain1 := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 50, t0.Add(3*time.Minute)), "\n")), " ")
	if !strings.Contains(plain1, "длит. в «ревью»: 1м 00с (идёт сейчас)") {
		t.Fatalf("snapshot 1 should show confirmed ongoing review interval:\n%s", plain1)
	}

	// Snapshot 2: card accepted to done at t0 + 3m30s; fresh stats task at t0 + 10m returns done,
	// while transitions fails so mergeCardHistoryFrame retains the old review tail with TransitionsStale=true.
	doneAt := t0.Add(3*time.Minute + 30*time.Second).Format(time.RFC3339Nano)
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(10*time.Minute).Format(time.RFC3339Nano), created, "done", &doneAt, 210_000, 110_000, 90_000),
		TransitionsLoaded: false,
		TransitionsError:  "локальный API недоступен (HTTP 503)",
	})
	plain2 := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 55, t0.Add(10*time.Minute)), "\n")), " ")
	for _, want := range []string{
		"ИСТОРИЯ КАРТОЧКИ — Карта ревью",
		"готова",
		"Не удалось обновить переходы карточки",
		"длит. в «разработка»: 1м 50с", // confirmed closed interval preserved!
		"длит. в «ревью»: н/д (переходы устарели; по stats task стадия «готова»)",
	} {
		if !strings.Contains(plain2, want) {
			t.Fatalf("snapshot 2 missing %q:\n%s", want, plain2)
		}
	}
	if strings.Contains(plain2, "идёт сейчас") || strings.Contains(plain2, "8м 00с") {
		t.Fatalf("snapshot 2 must NOT claim review is ongoing or grow review duration to 8m:\n%s", plain2)
	}

	// Snapshot 3: transitions recovers with review -> done; confirmed intervals and verified revision appear.
	snap3Trs := append(cloneCardTransitions(snap1Trs), domain.CardTransition{
		RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "done", Revision: revCand,
		Version: 4, Author: domain.Coordinator, Reason: "Принято", CreatedAt: doneAt,
	})
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(10*time.Minute+5*time.Second).Format(time.RFC3339Nano), created, "done", &doneAt, 210_000, 110_000, 90_000),
		TransitionsLoaded: true,
		Transitions:       snap3Trs,
	})
	plain3 := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 55, t0.Add(10*time.Minute+5*time.Second)), "\n")), " ")
	for _, want := range []string{
		"длит. в «ревью»: 1м 30с",
		"карточка завершена",
		revCand + " — готова (v4",
	} {
		if !strings.Contains(plain3, want) {
			t.Fatalf("snapshot 3 recovery missing %q:\n%s", want, plain3)
		}
	}
	if strings.Contains(plain3, "переходы устарели") {
		t.Fatalf("snapshot 3 should clear stale transitions warning:\n%s", plain3)
	}
}

func checkStaleTaskWithFreshLaterTransitions(t *testing.T) {
	t.Helper()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	created := t0.Format(time.RFC3339Nano)
	revCand := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// Snapshot 1: consistent in-review state at t0 + 3m.
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardHistory,
		CardHistory: &CardHistoryDetail{
			RequestID: testLiveReqID, CardID: testCardA, CardTitle: "Карта возврата",
		},
	})
	snap1Trs := []domain.CardTransition{
		{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: t0.Add(10 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "development", To: "review", Revision: revCand, Version: 3, Author: testCardA, CreatedAt: t0.Add(2 * time.Minute).Format(time.RFC3339Nano)},
	}
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(3*time.Minute).Format(time.RFC3339Nano), created, "review", nil, 180_000, 110_000, 60_000),
		TransitionsLoaded: true,
		Transitions:       snap1Trs,
	})

	// Snapshot 2: stats task fails (retains old review as_of=t0+3m with TaskStale=true),
	// while fresh transitions includes review -> development at t0+4m (AFTER stale as_of!).
	snap2Trs := append(cloneCardTransitions(snap1Trs), domain.CardTransition{
		RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "development",
		Version: 4, Author: domain.Coordinator, Reason: "Исправить", CreatedAt: t0.Add(4 * time.Minute).Format(time.RFC3339Nano),
	})
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, Loaded: true,
		TaskError:         "локальный API недоступен (HTTP 503)",
		TransitionsLoaded: true,
		Transitions:       snap2Trs,
	})
	plain2 := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 60, t0.Add(4*time.Minute+30*time.Second)), "\n")), " ")
	for _, want := range []string{
		"Карта возврата (" + ShortID(testCardA) + ") · стадия обновляется",
		"Не удалось обновить метрики карточки (stats task)",
		"Стадия (по прежнему снимку stats task): ревью",
		"Ревью карточки: 1м 00с (по прежнему снимку)",
		"длит. в «ревью»: 2м 00с", // confirmed closed interval preserved!
		"длит. в «разработка»: н/д (метрики stats task устарели)",
	} {
		if !strings.Contains(plain2, want) {
			t.Fatalf("stale-task snapshot 2 missing %q:\n%s", want, plain2)
		}
	}
	if strings.Contains(plain2, "идёт сейчас") || strings.Contains(plain2, "длит. в «разработка»: 0с") {
		t.Fatalf("stale-task snapshot 2 must NOT claim ongoing stage or false 0с:\n%s", plain2)
	}

	// Snapshot 3: stats task recovers at t0 + 4m30s with development state -> confirmed 30s ongoing interval!
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(4*time.Minute+30*time.Second).Format(time.RFC3339Nano), created, "development", nil, 270_000, 140_000, 120_000),
		TransitionsLoaded: true,
		Transitions:       snap2Trs,
	})
	plain3 := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 60, t0.Add(4*time.Minute+30*time.Second)), "\n")), " ")
	for _, want := range []string{
		"Карта возврата (" + ShortID(testCardA) + ") · разработка",
		"Разработка: 2м 20с (идёт сейчас)",
		"длит. в «разработка»: 30с (идёт сейчас)",
	} {
		if !strings.Contains(plain3, want) {
			t.Fatalf("stale-task recovery snapshot 3 missing %q:\n%s", want, plain3)
		}
	}
}

func checkIndependentReadRaceWithoutHTTPError(t *testing.T) {
	t.Helper()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	created := t0.Format(time.RFC3339Nano)

	// Subcase A: NO HTTP error; stats task was read at t0+3m (development), then transitions read at t0+4m
	// includes dev -> review -> development at t0+3m45s (same stage "development", but CreatedAt > as_of!).
	dSameStageLater := CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, CardTitle: "Гонка снимков", Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(3*time.Minute).Format(time.RFC3339Nano), created, "development", nil, 180_000, 170_000, 0),
		TransitionsLoaded: true,
		Transitions: []domain.CardTransition{
			{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: t0.Add(10 * time.Second).Format(time.RFC3339Nano)},
			{RequestID: testLiveReqID, CardID: testCardA, From: "development", To: "review", Version: 3, Author: testCardA, CreatedAt: t0.Add(3*time.Minute + 15*time.Second).Format(time.RFC3339Nano)},
			{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "development", Version: 4, Author: domain.Coordinator, CreatedAt: t0.Add(3*time.Minute + 45*time.Second).Format(time.RFC3339Nano)},
		},
	}
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{Kind: ViewCardHistory, CardHistory: &dSameStageLater})
	plain := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 55, t0.Add(4*time.Minute)), "\n")), " ")
	for _, want := range []string{
		"стадия обновляется",
		"снимки расходятся — обновление…",
		"длит. в «ревью»: 30с", // confirmed closed interval preserved
		"длит. в «разработка»: н/д (переход позже снимка stats task — обновление…)",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("same-stage later-transition race missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "идёт сейчас") || strings.Contains(plain, "длит. в «разработка»: 0с") {
		t.Fatalf("same-stage later-transition race must NOT produce false 0с or ongoing:\n%s", plain)
	}

	// Subcase B: NO HTTP error; transitions read at t0+3m (tail review), stats task read at t0+4m (done).
	// Must NOT be cached as settled done and must NOT claim review is ongoing.
	doneAt := t0.Add(3*time.Minute + 30*time.Second).Format(time.RFC3339Nano)
	dDoneVsReview := CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, CardTitle: "Гонка done/review", RequestState: "done", Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(4*time.Minute).Format(time.RFC3339Nano), created, "done", &doneAt, 210_000, 110_000, 90_000),
		TransitionsLoaded: true,
		Transitions: []domain.CardTransition{
			{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: t0.Add(10 * time.Second).Format(time.RFC3339Nano)},
			{RequestID: testLiveReqID, CardID: testCardA, From: "development", To: "review", Version: 3, Author: testCardA, CreatedAt: t0.Add(2 * time.Minute).Format(time.RFC3339Nano)},
		},
	}
	if isSettledDoneCardHistory(dDoneVsReview) {
		t.Fatalf("inconsistent done stats task + review transitions must NOT qualify for settled done cache")
	}
	if !cardHistoryTransitionsNeedsLivePoll(&dDoneVsReview) || !cardHistoryTaskNeedsLivePoll(&dDoneVsReview) {
		t.Fatalf("inconsistent snapshots must trigger live reconciliation poll")
	}
	s2 := NewState("http://127.0.0.1:7331")
	s2.Views = append(s2.Views, ViewFrame{Kind: ViewCardHistory, CardHistory: &dDoneVsReview})
	plain2 := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s2, 130, 55, t0.Add(4*time.Minute)), "\n")), " ")
	if !strings.Contains(plain2, "длит. в «ревью»: н/д (снимки stats task и transitions расходятся — обновление…)") ||
		strings.Contains(plain2, "идёт сейчас") {
		t.Fatalf("done-vs-review race must show mismatch and never ongoing review:\n%s", plain2)
	}
}

func checkEmptyTailWithStaleSnapshots(t *testing.T) {
	t.Helper()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	created := t0.Format(time.RFC3339Nano)

	// Subcase A: stale stats task (planned) + fresh empty transitions -> header must show stale stage,
	// empty transitions must NOT claim ongoing duration.
	dStaleTaskEmpty := CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, CardTitle: "Пустой хвост", Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(time.Minute).Format(time.RFC3339Nano), created, "planned", nil, 60_000, 0, 0),
		TaskStale:         true,
		TaskError:         "локальный API недоступен",
		TransitionsLoaded: true,
		Transitions:       []domain.CardTransition{},
	}
	s1 := NewState("http://127.0.0.1:7331")
	s1.Views = append(s1.Views, ViewFrame{Kind: ViewCardHistory, CardHistory: &dStaleTaskEmpty})
	p1 := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s1, 130, 50, t0.Add(2*time.Minute)), "\n")), " ")
	if !strings.Contains(p1, "Пустой хвост ("+ShortID(testCardA)+") · стадия устарела") ||
		!strings.Contains(p1, "Переходов не записано (метрики stats task устарели — текущая длительность уточняется).") ||
		strings.Contains(p1, "идёт сейчас") {
		t.Fatalf("stale task with empty transitions failed:\n%s", p1)
	}

	// Subcase B: fresh stats task (development) + stale empty transitions -> must NOT claim 0 transitions ongoing!
	dStaleEmptyTrans := CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, CardTitle: "Устаревший пустой хвост", Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(2*time.Minute).Format(time.RFC3339Nano), created, "development", nil, 120_000, 60_000, 0),
		TransitionsLoaded: true,
		TransitionsStale:  true,
		TransitionsError:  "локальный API недоступен",
		Transitions:       []domain.CardTransition{},
	}
	s2 := NewState("http://127.0.0.1:7331")
	s2.Views = append(s2.Views, ViewFrame{Kind: ViewCardHistory, CardHistory: &dStaleEmptyTrans})
	p2 := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s2, 130, 50, t0.Add(2*time.Minute)), "\n")), " ")
	if !strings.Contains(p2, "Переходы не обновлены (ранее было 0; по stats task стадия «разработка»).") ||
		strings.Contains(p2, "Переходов пока нет") {
		t.Fatalf("stale empty transitions must not claim 'Переходов пока нет':\n%s", p2)
	}
}

func makeAllFourLiveCategories(created string) store.LiveMetrics {
	adapter := "codex"
	model := "gpt-5"
	el15 := int64(15_000)
	el25 := int64(25_000)
	el35 := int64(35_000)
	el45 := int64(45_000)
	return store.LiveMetrics{
		Running: []store.LiveRunningItem{{
			Role: "developer", Adapter: &adapter, ConfiguredModel: &model,
			TurnPhase: "prompt", ElapsedMS: &el15,
		}},
		DependencyWaiting: []store.LiveDependencyWaitItem{{
			CardID: testCardA, Stage: "planned",
			UnfinishedDependencies: []string{testCardB},
			CreatedAt:              &created, ElapsedMS: &el25,
		}},
		Queued: []store.LiveQueuedItem{{
			QueueReason: "slot_busy", ElapsedMS: &el35,
		}},
		Blocked: []store.LiveBlockedItem{{
			Blocker:   store.LiveBlocker{Kind: "timeout"},
			ElapsedMS: &el45,
		}},
	}
}

func assertUnconfirmedLiveCategories(t *testing.T, label, flat, wantQual string) {
	t.Helper()
	for _, forbidden := range []string{
		"Сейчас идёт:",
		"Ждёт незавершённые зависимости",
		"В очереди ACP (",
		"Заблокирована (",
	} {
		if strings.Contains(flat, forbidden) {
			t.Fatalf("%s must NOT assert confirmed live status %q:\n%s", label, forbidden, flat)
		}
	}
	for _, want := range []string{
		"Ход (не подтверждено, " + wantQual + "):",
		"Ожидание зависимостей (не подтверждено, " + wantQual + "): Блокирующая карта",
		"Очередь ACP (не подтверждено, " + wantQual + "): slot_busy",
		"Блокировка (не подтверждено, " + wantQual + "): таймаут хода агента",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("%s missing unconfirmed live entry %q:\n%s", label, want, flat)
		}
	}
}

func checkUnconfirmedLiveCategoriesAndRecovery(t *testing.T) {
	t.Helper()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	created := t0.Format(time.RFC3339Nano)
	titles := map[string]string{testCardA: "Карта А", testCardB: "Блокирующая карта"}

	// Case 1: Fresh stats task says planned + all 4 live items, while fresh transitions already
	// advanced planned -> development (HTTP read race without HTTP error).
	mRace := makeSnapshotTestTaskMetrics(t0.Add(2*time.Minute).Format(time.RFC3339Nano), created, "planned", nil, 120_000, 0, 0)
	mRace.Live = makeAllFourLiveCategories(created)
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardHistory,
		CardHistory: &CardHistoryDetail{
			RequestID: testLiveReqID, CardID: testCardA, CardTitle: "Карта А", CardTitles: titles,
			Loaded: true, TaskMetrics: mRace, TransitionsLoaded: true,
			Transitions: []domain.CardTransition{
				{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: t0.Add(2*time.Minute + 5*time.Second).Format(time.RFC3339Nano)},
			},
		},
	})
	flatRace := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 140, 60, t0.Add(2*time.Minute+10*time.Second)), "\n")), " ")
	assertUnconfirmedLiveCategories(t, "mismatch planned->development", flatRace, "снимки расходятся — обновление…")

	// Case 2: Stale stats task (TaskStale=true) with all 4 old live items.
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, Loaded: true,
		TaskError:         "локальный API недоступен (HTTP 503)",
		TransitionsLoaded: true,
		Transitions: []domain.CardTransition{
			{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: t0.Add(2*time.Minute + 5*time.Second).Format(time.RFC3339Nano)},
		},
	})
	flatStale := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 140, 60, t0.Add(2*time.Minute+15*time.Second)), "\n")), " ")
	assertUnconfirmedLiveCategories(t, "stale stats task", flatStale, "по прежнему снимку stats task")

	// Case 3: Recovery with fresh consistent stats task (development, as_of after transition) ->
	// all 4 categories return as confirmed live status with Russian blockerKindRU.
	mFresh := makeSnapshotTestTaskMetrics(t0.Add(3*time.Minute).Format(time.RFC3339Nano), created, "development", nil, 180_000, 55_000, 0)
	mFresh.Live = makeAllFourLiveCategories(created)
	s.ApplyCardHistory(CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, Loaded: true,
		TaskMetrics: mFresh, TransitionsLoaded: true,
		Transitions: []domain.CardTransition{
			{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: t0.Add(2*time.Minute + 5*time.Second).Format(time.RFC3339Nano)},
		},
	})
	flatFresh := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 140, 60, t0.Add(3*time.Minute)), "\n")), " ")
	for _, want := range []string{
		"Сейчас идёт:",
		"Ждёт незавершённые зависимости (25с): Блокирующая карта",
		"В очереди ACP (slot_busy): 35с",
		"Заблокирована (таймаут хода агента): 45с",
	} {
		if !strings.Contains(flatFresh, want) {
			t.Fatalf("recovery missing confirmed live entry %q:\n%s", want, flatFresh)
		}
	}
	if strings.Contains(flatFresh, "не подтверждено") {
		t.Fatalf("recovery should clear unconfirmed live markers:\n%s", flatFresh)
	}
}

func checkStalePeerDoesNotPollHealthyDoneSection(t *testing.T) {
	t.Helper()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	created := t0.Format(time.RFC3339Nano)
	doneAt := t0.Add(3 * time.Minute).Format(time.RFC3339Nano)

	// Healthy done stats task + stale review transitions (after transitions hit retry cap):
	// healthy stats task must NOT keep polling infinitely.
	dStaleTrans := CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, RequestState: "done", Loaded: true,
		TaskMetrics:       makeSnapshotTestTaskMetrics(t0.Add(4*time.Minute).Format(time.RFC3339Nano), created, "done", &doneAt, 180_000, 120_000, 60_000),
		TransitionsLoaded: true, TransitionsStale: true, TransitionsError: "локальный API недоступен",
		Transitions: []domain.CardTransition{
			{From: "development", To: "review", Version: 3, Author: testCardA, CreatedAt: t0.Add(2 * time.Minute).Format(time.RFC3339Nano)},
		},
	}
	if cardHistoryTaskNeedsLivePoll(&dStaleTrans) {
		t.Fatalf("healthy done stats task must not poll indefinitely due to stale transitions")
	}

	// Healthy done transitions + stale development stats task (after stats task hit retry cap):
	// healthy transitions must NOT keep polling infinitely.
	dStaleTask := CardHistoryDetail{
		RequestID: testLiveReqID, CardID: testCardA, RequestState: "in_progress", Loaded: true,
		TaskMetrics: makeSnapshotTestTaskMetrics(t0.Add(2*time.Minute).Format(time.RFC3339Nano), created, "development", nil, 120_000, 110_000, 0),
		TaskStale:   true, TaskError: "локальный API недоступен",
		TransitionsLoaded: true,
		Transitions: []domain.CardTransition{
			{From: "review", To: "done", Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Version: 4, Author: domain.Coordinator, CreatedAt: doneAt},
		},
	}
	if cardHistoryTransitionsNeedsLivePoll(&dStaleTask) {
		t.Fatalf("healthy done transitions must not poll indefinitely due to stale stats task")
	}
}

func TestCardHistoryNarrowScreenAndSanitization(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 10, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	secret := "owner-secret-token-card-hist-999"
	s := NewState("http://127.0.0.1:7331")
	s.Secret = secret
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now

	z := int64(0)
	devMS := int64(45_000)
	tok := int64(1234)
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardHistory,
		CardHistory: &CardHistoryDetail{
			RequestID:         testLiveReqID,
			CardID:            testCardA,
			CardTitle:         "\x1b[31mКарточка \u202e" + secret + "\x1b]0;pwn\x07",
			ProjectName:       "Проект \x1b[32m" + secret,
			RequestGoal:       "Цель " + secret,
			Loaded:            true,
			TransitionsLoaded: true,
			TaskMetrics: &store.CardMetricsReport{
				ProjectID: testProjID,
				RequestID: testLiveReqID,
				CardID:    testCardA,
				Window:    store.MetricsWindow{AsOf: asOf},
				Flow: store.CardFlow{
					State: "development",
					StageTime: map[string]store.StageTimeMetric{
						"planned":     {TotalMS: &z, KnownCards: 1},
						"development": {TotalMS: &devMS, KnownCards: 1},
						"review":      {TotalMS: &z, KnownCards: 1},
					},
					QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: &z, KnownCards: 1},
					DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: &z, KnownCards: 1},
				},
				DeveloperEffort: store.EffortMetric{WallClockActiveMS: &devMS, OpenTurns: 1},
				Usage:           store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: &tok, ReportedTurns: 1, TotalTurns: 1}},
			},
			Transitions: []domain.CardTransition{
				{
					RequestID: testLiveReqID,
					CardID:    testCardA,
					From:      "development",
					To:        "review",
					Revision:  secret,
					Version:   3,
					Author:    testCardA,
					CreatedAt: "2026-12-16T12:07:00Z",
				},
				{
					RequestID: testLiveReqID,
					CardID:    testCardA,
					From:      "review",
					To:        "development",
					Version:   4,
					Author:    domain.Coordinator,
					Reason:    "Исправь \x1b[31mкрасный\x1b[0m и не свети " + secret + " \u202eпричину",
					CreatedAt: "2026-12-16T12:08:00Z",
				},
			},
		},
	})

	const width, height = 58, 45
	lines := RenderPlainLines(s, width, height, now)
	plain := strings.Join(lines, "\n")
	if !utf8.ValidString(plain) {
		t.Fatalf("rendered card history contains invalid UTF-8:\n%q", plain)
	}
	if strings.Contains(plain, secret) {
		t.Fatalf("owner secret leaked in card history:\n%s", plain)
	}
	if strings.Contains(plain, "\x1b") || strings.Contains(plain, "\u202e") || strings.Contains(plain, "\x07") {
		t.Fatalf("raw escape/BiDi leaked in card history:\n%q", plain)
	}
	for i, line := range lines {
		if w := DisplayWidth(line); w > width {
			t.Fatalf("narrow line %d exceeded width %d (got %d): %q", i, width, w, line)
		}
	}
	flat := strings.Join(strings.Fields(plain), " ")
	if !strings.Contains(flat, "рев. [СКРЫТО] (кандидат)") || !strings.Contains(plain, "ИСТОРИЯ КАРТОЧКИ") {
		t.Fatalf("expected intact redacted marker [СКРЫТО] on revision without byte truncation:\n%s", plain)
	}
}

type cardHistoryRunnerFixture struct {
	openTaskAHits      atomic.Int32
	openTransAHits     atomic.Int32
	openTaskBHits      atomic.Int32
	openTransBHits     atomic.Int32
	doneTaskHits       atomic.Int32
	doneTransHits      atomic.Int32
	doneCompareMetHits atomic.Int32
	doneCompareCrdHits atomic.Int32
	failOpenTransB     atomic.Bool
	openCardBState     atomic.Value
	openCardBVersion   atomic.Int64
	blockTaskACh       chan struct{}
	taskAEnteredCh     chan struct{}
	taskAEnteredOnce   atomic.Bool
	base               time.Time
}

func (fx *cardHistoryRunnerFixture) makeCardMetrics(reqID, cardID, state string, activeMS, tok int64) store.CardMetricsReport {
	created := fx.base.Format(time.RFC3339Nano)
	doneCompleted := fx.base.Add(3 * time.Minute).Format(time.RFC3339Nano)
	el := int64(300_000)
	z := int64(0)
	rep := store.CardMetricsReport{
		ProjectID: testProjID,
		RequestID: reqID,
		CardID:    cardID,
		Window:    store.MetricsWindow{AsOf: time.Now().UTC().Format(time.RFC3339Nano)},
		Flow: store.CardFlow{
			State:     state,
			CreatedAt: &created,
			StageTime: map[string]store.StageTimeMetric{
				"planned":     {TotalMS: &z, KnownCards: 1},
				"development": {TotalMS: &activeMS, KnownCards: 1},
				"review":      {TotalMS: &z, KnownCards: 1},
			},
			QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: &z, KnownCards: 1},
			DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: &z, KnownCards: 1},
		},
		DeveloperEffort: store.EffortMetric{WallClockActiveMS: &activeMS},
		Usage:           store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: &tok, ReportedTurns: 1, TotalTurns: 1}},
	}
	if state == "done" {
		rep.Flow.CompletedAt = &doneCompleted
		lead := int64(180_000)
		rep.Flow.LeadTimeMS = &lead
	} else {
		rep.Flow.OpenElapsedMS = &el
	}
	return rep
}

func (fx *cardHistoryRunnerFixture) serveTaskOrTransitions(w http.ResponseWriter, r *http.Request) bool {
	created := fx.base.Format(time.RFC3339Nano)
	doneCompleted := fx.base.Add(3 * time.Minute).Format(time.RFC3339Nano)
	const verRev = "abcdef1234567890abcdef1234567890abcdef12"
	switch r.URL.Path {
	case "/v1/stats/tasks/" + testCardA:
		fx.openTaskAHits.Add(1)
		if fx.taskAEnteredOnce.CompareAndSwap(false, true) {
			close(fx.taskAEnteredCh)
		}
		select {
		case <-fx.blockTaskACh:
		case <-r.Context().Done():
			return true
		}
		_ = json.NewEncoder(w).Encode(fx.makeCardMetrics(testLiveReqID, testCardA, "development", 40_000, 1000))
		return true
	case "/acp/v1/requests/" + testLiveReqID + "/cards/" + testCardA + "/transitions":
		fx.openTransAHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items":      []domain.CardTransition{{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Version: 2, Author: testCardA, CreatedAt: created}},
			"next_after": 0,
		})
		return true
	case "/v1/stats/tasks/" + testCardB:
		fx.openTaskBHits.Add(1)
		_ = json.NewEncoder(w).Encode(fx.makeCardMetrics(testLiveReqID, testCardB, fx.openCardBState.Load().(string), 25_000, 2500))
		return true
	case "/acp/v1/requests/" + testLiveReqID + "/cards/" + testCardB + "/transitions":
		fx.openTransBHits.Add(1)
		if fx.failOpenTransB.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		trs := []domain.CardTransition{
			{RequestID: testLiveReqID, CardID: testCardB, From: "planned", To: "development", Version: 2, Author: testCardB, CreatedAt: created},
		}
		if fx.openCardBState.Load().(string) == "done" {
			trs = append(trs,
				domain.CardTransition{RequestID: testLiveReqID, CardID: testCardB, From: "development", To: "review", Revision: verRev, Version: 3, Author: testCardB, CreatedAt: fx.base.Add(time.Minute).Format(time.RFC3339Nano)},
				domain.CardTransition{RequestID: testLiveReqID, CardID: testCardB, From: "review", To: "done", Revision: verRev, Version: 4, Author: domain.Coordinator, Reason: "Ок", CreatedAt: doneCompleted},
			)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": trs, "next_after": 0})
		return true
	case "/v1/stats/tasks/" + testCardC:
		fx.doneTaskHits.Add(1)
		_ = json.NewEncoder(w).Encode(fx.makeCardMetrics(testDoneReqID, testCardC, "done", 40_000, 1000))
		return true
	case "/acp/v1/requests/" + testDoneReqID + "/cards/" + testCardC + "/transitions":
		fx.doneTransHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []domain.CardTransition{
				{RequestID: testDoneReqID, CardID: testCardC, From: "planned", To: "development", Version: 2, Author: testCardC, CreatedAt: created},
				{RequestID: testDoneReqID, CardID: testCardC, From: "development", To: "review", Revision: verRev, Version: 3, Author: testCardC, CreatedAt: fx.base.Add(time.Minute).Format(time.RFC3339Nano)},
				{RequestID: testDoneReqID, CardID: testCardC, From: "review", To: "done", Revision: verRev, Version: 4, Author: domain.Coordinator, Reason: "Готово", CreatedAt: doneCompleted},
			},
			"next_after": 0,
		})
		return true
	}
	return false
}

func newCardHistoryRunnerFixture(t *testing.T) (*httptest.Server, *cardHistoryRunnerFixture) {
	t.Helper()
	fx := &cardHistoryRunnerFixture{
		blockTaskACh:   make(chan struct{}),
		taskAEnteredCh: make(chan struct{}),
		base:           time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second),
	}
	fx.openCardBState.Store("development")
	fx.openCardBVersion.Store(2)

	created := fx.base.Format(time.RFC3339Nano)
	el := int64(300_000)
	makeCardSummary := func(cardID, state string, activeMS, tok int64) store.RequestCardSummary {
		s := makeCardCompareTestSummary(cardID, activeMS, tok)
		s.State = state
		return s
	}

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if fx.serveTaskOrTransitions(w, r) {
			return
		}
		asOf := time.Now().UTC().Format(time.RFC3339Nano)
		bState := fx.openCardBState.Load().(string)
		switch r.URL.Path {
		case "/v1/overview":
			cardsDone := 0
			if bState == "done" {
				cardsDone = 1
			}
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf: asOf,
				Projects: []store.OverviewProject{
					{ID: testProjID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 1},
				},
				OpenRequests: []store.OverviewOpenRequest{{
					ID: testLiveReqID, ProjectID: testProjID,
					Goal: "Живой запрос", State: "in_progress", CreatedAt: created,
					ElapsedMS: &el, CardsTotal: 2, CardsDone: cardsDone, CardVersionSum: fx.openCardBVersion.Load() + 2,
				}},
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests: []store.OverviewDoneRequest{{
					ID: testDoneReqID, ProjectID: testProjID,
					Goal: "Завершённый запрос", State: "done", HasSummary: true, CreatedAt: created,
				}},
				OpenQuestions: []store.OverviewQuestion{},
				Blockers:      []store.OverviewBlocker{},
			})
		case "/acp/v1/requests/" + testLiveReqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: testLiveReqID, ProjectID: testProjID, Goal: "Живой запрос", State: "in_progress", CreatedAt: created})
		case "/acp/v1/requests/" + testDoneReqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: testDoneReqID, ProjectID: testProjID, Goal: "Завершённый запрос", State: "done", CreatedAt: created})
		case "/acp/v1/requests/" + testLiveReqID + "/cards":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.RequestCard{
					{ID: testCardA, RequestID: testLiveReqID, Title: "Карточка Альфа", State: "development", Version: 2},
					{ID: testCardB, RequestID: testLiveReqID, Title: "Карточка Бета", State: bState, Version: fx.openCardBVersion.Load()},
				},
				"next_after": 0,
			})
		case "/acp/v1/requests/" + testDoneReqID + "/cards":
			fx.doneCompareCrdHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":      []domain.RequestCard{{ID: testCardC, RequestID: testDoneReqID, Title: "Готовая карточка", State: "done", Version: 4}},
				"next_after": 0,
			})
		case "/v1/stats/requests/" + testLiveReqID:
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
				ProjectID: testProjID, RequestID: testLiveReqID, Window: store.MetricsWindow{AsOf: asOf},
				Flow: store.RequestFlow{State: "in_progress", OpenElapsedMS: &el},
				Cards: []store.RequestCardSummary{
					makeCardSummary(testCardA, "development", 40_000, 1000),
					makeCardSummary(testCardB, bState, 25_000, 2500),
				},
			})
		case "/v1/stats/requests/" + testDoneReqID:
			fx.doneCompareMetHits.Add(1)
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
				ProjectID: testProjID, RequestID: testDoneReqID, Window: store.MetricsWindow{AsOf: asOf},
				Flow:  store.RequestFlow{State: "done", LeadTimeMS: &el},
				Cards: []store.RequestCardSummary{makeCardSummary(testCardC, "done", 40_000, 1000)},
			})
		case "/v1/stats/requests/" + testLiveReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(store.RequestReviewsMetricsReport{
				ProjectID: testProjID, RequestID: testLiveReqID, RequestState: "in_progress",
				Window: store.MetricsWindow{AsOf: asOf}, Rounds: []store.RequestReviewRoundMetrics{},
				ACP: store.RequestReviewACPSummary{Intervals: []store.RequestReviewACPInterval{}},
			})
		case "/v1/stats/requests/" + testDoneReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(store.RequestReviewsMetricsReport{
				ProjectID: testProjID, RequestID: testDoneReqID, RequestState: "done",
				Window: store.MetricsWindow{AsOf: asOf}, Rounds: []store.RequestReviewRoundMetrics{},
				ACP: store.RequestReviewACPSummary{Intervals: []store.RequestReviewACPInterval{}},
			})
		case "/acp/v1/events":
			_ = json.NewEncoder(w).Encode(map[string]any{"instance_id": "inst-1", "items": []any{}, "next_after": 0, "has_more": false})
		case "/acp/v1/stream":
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
		}
	}))
	return srv, fx
}

// TestCardHistoryRunnerIsolationStaleDropAndCaching protects against:
//  1. Delayed stats task response from Card A overwriting Card B after switching cards.
//  2. Failing /transitions hiding stats task data or retrying > 3 times without manual r.
//  3. Live polling continuing while hidden behind '?' help.
//  4. Prematurely caching a done card inside an in_progress request (where reopen is still possible).
//  5. Missing settled-done cache reuse (or broken 'r' cache bypass) on a truly settled done request+card.
func TestCardHistoryRunnerIsolationStaleDropAndCaching(t *testing.T) {
	srv, fx := newCardHistoryRunnerFixture(t)
	defer srv.Close()
	fx.failOpenTransB.Store(true)

	client, err := NewClient(localtest.Daemon(t, srv.URL), "test-owner-token")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &recordingScreen{w: 120, h: 34}
	keys := make(chan Key, 32)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval:    25 * time.Millisecond,
			MetricsRetryDelay:  15 * time.Millisecond,
			ReportLiveInterval: 40 * time.Millisecond,
		})
	}()
	diag := func() string { return screen.LastFrame() }

	waitUntilCond(t, "main overview loaded", func() bool {
		return strings.Contains(screen.LastFrame(), "Живой запрос")
	}, diag)

	// Open ViewRequest -> ViewRequestReport -> ViewCardCompare.
	keys <- Key{Code: KeyEnter}
	waitUntilCond(t, "request detail loaded", func() bool { return strings.Contains(screen.LastFrame(), "ДЕТАЛИ ЗАПРОСА") }, diag)
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitUntilCond(t, "report loaded", func() bool { return strings.Contains(screen.LastFrame(), "ВРЕМЯ И РЕВЬЮ") }, diag)
	keys <- Key{Code: KeyRune, Rune: 'c'}
	waitUntilCond(t, "card compare loaded", func() bool { return strings.Contains(screen.LastFrame(), "Карточка Бета") }, diag)

	// Open Card A (blocks on stats task), then quickly Esc -> Down -> Enter on Card B.
	keys <- Key{Code: KeyEnter}
	select {
	case <-fx.taskAEnteredCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Card A stats task request")
	}
	keys <- Key{Code: KeyEsc}
	keys <- Key{Code: KeyDown}
	keys <- Key{Code: KeyEnter}
	close(fx.blockTaskACh) // Release delayed Card A response — must be dropped!

	waitUntilCond(t, "Card B history loaded with isolated transitions error", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ИСТОРИЯ КАРТОЧКИ — Карточка Бета") &&
			strings.Contains(f, "Токены разраб.: 2500 (1/1 ход.)") &&
			strings.Contains(f, "Не удалось загрузить переходы карточки")
	}, diag)
	if strings.Contains(screen.LastFrame(), "Карточка Альфа") {
		t.Fatalf("stale Card A response overwrote Card B history:\n%s", screen.LastFrame())
	}

	// Failing /transitions on Card B must cap at 3 automatic attempts.
	waitUntilCond(t, "transitions retry cap reached", func() bool {
		return fx.openTransBHits.Load() >= 3
	}, diag)
	time.Sleep(180 * time.Millisecond)
	if got := fx.openTransBHits.Load(); got != 3 {
		t.Fatalf("expected /transitions auto retries capped at 3, got %d", got)
	}

	// Recover /transitions and press manual 'r' -> transitions load cleanly.
	fx.failOpenTransB.Store(false)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntilCond(t, "transitions recovered via manual r", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Переходы по стадиям (1):") &&
			!strings.Contains(f, "Не удалось загрузить переходы карточки")
	}, diag)

	// Hide behind '?' help -> live polling on Card B must pause completely.
	keys <- Key{Code: KeyRune, Rune: '?'}
	waitUntilCond(t, "help opened", func() bool { return strings.Contains(screen.LastFrame(), "СПРАВКА ПО УПРАВЛЕНИЮ") }, diag)
	time.Sleep(30 * time.Millisecond)
	taskBeforeHelp := fx.openTaskBHits.Load()
	transBeforeHelp := fx.openTransBHits.Load()
	time.Sleep(130 * time.Millisecond)
	if fx.openTaskBHits.Load() != taskBeforeHelp || fx.openTransBHits.Load() != transBeforeHelp {
		t.Fatalf("live card history polling did not pause behind help: task %d->%d trans %d->%d",
			taskBeforeHelp, fx.openTaskBHits.Load(), transBeforeHelp, fx.openTransBHits.Load())
	}
	keys <- Key{Code: KeyEsc} // close help

	// Mark Card B done while the request is STILL in_progress -> must NOT be cached across reopen!
	fx.openCardBState.Store("done")
	fx.openCardBVersion.Store(4)
	waitUntilCond(t, "done card B refreshed in open request", func() bool {
		return strings.Contains(screen.LastFrame(), "abcdef1234567890abcdef1234567890abcdef12")
	}, diag)
	keys <- Key{Code: KeyEsc} // back to ViewCardCompare
	waitUntilCond(t, "back to open compare before reopen", func() bool {
		return strings.Contains(screen.LastFrame(), "СРАВНЕНИЕ КАРТОЧЕК")
	}, diag)
	hitsBeforeReopen := fx.openTaskBHits.Load()
	keys <- Key{Code: KeyEnter} // reopen Card B
	waitUntilCond(t, "done card in open request re-fetched instead of cached", func() bool {
		f := screen.LastFrame()
		return fx.openTaskBHits.Load() > hitsBeforeReopen &&
			strings.Contains(f, "ИСТОРИЯ КАРТОЧКИ — Карточка Бета") &&
			strings.Contains(f, "abcdef1234567890abcdef1234567890abcdef12")
	}, diag)

	verifySettledDoneCardHistoryCache(t, fx, screen, keys, diag)

	keys <- Key{Code: KeyRune, Rune: 'q'}
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("Run returned error: %v", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on q")
	}
}

func verifySettledDoneCardHistoryCache(t *testing.T, fx *cardHistoryRunnerFixture, screen *recordingScreen, keys chan<- Key, diag func() string) {
	t.Helper()
	// Navigate to settled done request -> Card C history -> verify settled cache reuse + 'r' bypass
	// and invalidation of parent analytics caches (ViewCardCompare / ViewRequestReport).
	keys <- Key{Code: KeyEsc} // ViewCardCompare
	keys <- Key{Code: KeyEsc} // ViewRequestReport
	keys <- Key{Code: KeyEsc} // ViewRequest
	keys <- Key{Code: KeyEsc} // ViewMain
	waitUntilCond(t, "back to main", func() bool { return strings.Contains(screen.LastFrame(), "ЗАВЕРШЁННЫЕ (1)") }, diag)
	keys <- Key{Code: KeyRune, Rune: 'c'} // expand done
	keys <- Key{Code: KeyEnd}
	keys <- Key{Code: KeyEnter} // ViewRequest (done)
	waitUntilCond(t, "done request loaded", func() bool {
		return screenContainsAll(screen, "ДЕТАЛИ ЗАПРОСА", "Завершённый запрос")
	}, diag)
	keys <- Key{Code: KeyEnter} // ViewRequestReport (done)
	waitUntilCond(t, "done report loaded", func() bool { return strings.Contains(screen.LastFrame(), "ВРЕМЯ И РЕВЬЮ") }, diag)
	keys <- Key{Code: KeyEnter} // ViewCardCompare (done, single card)
	waitUntilCond(t, "done compare loaded", func() bool { return strings.Contains(screen.LastFrame(), "Готовая карточка") }, diag)
	keys <- Key{Code: KeyEnter} // ViewCardHistory (done, single card!)
	waitUntilCond(t, "done card history loaded", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ИСТОРИЯ КАРТОЧКИ — Готовая карточка") &&
			strings.Contains(f, "abcdef1234567890abcdef1234567890abcdef12") &&
			strings.Contains(f, "Переходы по стадиям (3):")
	}, diag)

	keys <- Key{Code: KeyEsc} // back to ViewCardCompare
	waitUntilCond(t, "back to done compare", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "СРАВНЕНИЕ КАРТОЧЕК") && strings.Contains(f, "Готовая карточка")
	}, diag)
	// Record baseline counters AFTER Esc returned to ViewCardCompare.
	doneTask1 := fx.doneTaskHits.Load()
	doneTrans1 := fx.doneTransHits.Load()
	keys <- Key{Code: KeyEnter} // reopen Card C -> must hit settled cache!
	waitUntilCond(t, "reopened done card history payload rendered", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ИСТОРИЯ КАРТОЧКИ — Готовая карточка") &&
			strings.Contains(f, "abcdef1234567890abcdef1234567890abcdef12") &&
			strings.Contains(f, "Переходы по стадиям (3):")
	}, diag)
	time.Sleep(110 * time.Millisecond)
	if fx.doneTaskHits.Load() != doneTask1 || fx.doneTransHits.Load() != doneTrans1 {
		t.Fatalf("settled done card history was not cached on reopen: task %d->%d trans %d->%d",
			doneTask1, fx.doneTaskHits.Load(), doneTrans1, fx.doneTransHits.Load())
	}

	// Manual 'r' invalidates settled done card history cache AND parent done analytics caches.
	doneCompareMet1 := fx.doneCompareMetHits.Load()
	doneCompareCrd1 := fx.doneCompareCrdHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntilCond(t, "manual r bypassed settled card history cache", func() bool {
		return fx.doneTaskHits.Load() > doneTask1 && fx.doneTransHits.Load() > doneTrans1
	}, diag)
	keys <- Key{Code: KeyEsc} // return to ViewCardCompare -> must re-fetch invalidated parent compare cache!
	waitUntilCond(t, "manual r in history invalidated parent compare cache", func() bool {
		return fx.doneCompareMetHits.Load() > doneCompareMet1 && fx.doneCompareCrdHits.Load() > doneCompareCrd1
	}, diag)
}

func TestOpenCardHistorySettlesAtExternalClosure(t *testing.T) {
	fx := cardHistoryRunnerFixture{base: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
	closedAt := fx.base.Add(2 * time.Minute).Format(time.RFC3339Nano)
	var taskReads, transitionReads atomic.Int32
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		enc := json.NewEncoder(w)
		switch req.URL.Path {
		case "/acp/v1/requests/" + testLiveReqID:
			_ = enc.Encode(domain.Request{ID: testLiveReqID, State: domain.RequestClosedExternal,
				ExternalClosure: &domain.ExternalRequestClosure{ClosedAt: closedAt}})
		case "/v1/stats/tasks/" + testCardA:
			m := fx.makeCardMetrics(testLiveReqID, testCardA, "development", 120_000, 1000)
			if taskReads.Add(1) == 1 {
				m.Window.AsOf = fx.base.Add(time.Minute).Format(time.RFC3339Nano)
				m.Flow.State = "planned"
			}
			_ = enc.Encode(m)
		case "/acp/v1/requests/" + testLiveReqID + "/cards/" + testCardA + "/transitions":
			transitionReads.Add(1)
			tr := domain.CardTransition{RequestID: testLiveReqID, CardID: testCardA, From: "planned",
				To: "development", CreatedAt: fx.base.Format(time.RFC3339Nano)}
			_ = enc.Encode(map[string]any{"items": []domain.CardTransition{tr}, "next_after": 0})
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
	open := OverviewSnapshot{ActiveRequests: []RequestRow{{RequestID: testLiveReqID, State: "in_progress"}}}
	s.ApplySnapshot(open, nil)
	late := CardHistoryDetail{RequestID: testLiveReqID, CardID: testCardA, RequestState: "in_progress"}
	s.Views = append(s.Views, ViewFrame{Kind: ViewCardHistory, CardHistory: &late})
	r := runner{ctx: t.Context(), state: s, client: client, screen: &recordingScreen{w: 120, h: 48},
		detailCh: make(chan detailResult, 1), detailFingerprints: map[string]string{}, cardHistoryLiveAfter: map[string]time.Time{}}

	s.ApplySnapshot(OverviewSnapshot{}, nil) // The closed request fell out of the overview.
	r.refreshOpenDetail(false)
	applyCompletionRead(t, &r)
	d := s.CurrentView().CardHistory
	if d.ExternalClosedAt != closedAt || !d.finalMetricsPending() || !cardHistorySnapshotsDisagree(d) {
		t.Fatalf("closure or outstanding snapshot mismatch lost: %+v", d)
	}
	s.ApplySnapshot(open, nil)
	late = *d
	late.RequestState = "in_progress"
	late.ExternalClosedAt = ""
	s.ApplyCardHistory(late)
	if s.CurrentView().CardHistory.RequestState != domain.RequestClosedExternal {
		t.Fatal("late overview or detail reopened a closed request")
	}
	s.ApplySnapshot(OverviewSnapshot{}, nil)
	r.refreshOpenDetail(false)
	applyCompletionRead(t, &r)
	frame := strings.Join(RenderPlainLines(s, 120, 48, time.Now()), "\n")
	if !strings.Contains(frame, "2м 00с (до закрытия запроса)") ||
		!strings.Contains(frame, "на момент закрытия запроса") || strings.Contains(frame, "идёт сейчас") {
		t.Fatalf("card history did not freeze the final stage at closure:\n%s", frame)
	}
	r.refreshOpenDetail(false)
	if r.detailInFlight || taskReads.Load() != 2 || transitionReads.Load() != 2 {
		t.Fatalf("settled history still polling: task=%d transitions=%d", taskReads.Load(), transitionReads.Load())
	}
}

func TestCardHistoryFreezesPlannedCardWithoutTransitions(t *testing.T) {
	fx := cardHistoryRunnerFixture{base: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
	m := fx.makeCardMetrics(testLiveReqID, testCardA, "planned", 0, 0)
	d := CardHistoryDetail{RequestID: testLiveReqID, CardID: testCardA, RequestState: domain.RequestClosedExternal,
		ExternalClosedAt: fx.base.Add(time.Minute).Format(time.RFC3339Nano), TaskMetrics: &m, Loaded: true, TransitionsLoaded: true}
	s := NewState("http://127.0.0.1")
	s.Views = append(s.Views, ViewFrame{Kind: ViewCardHistory, CardHistory: &d})
	frame := strings.Join(RenderPlainLines(s, 120, 48, time.Now()), "\n")
	if !strings.Contains(frame, "Переходов нет · длит. в «запланирована»: 1м 00с (до закрытия запроса)") {
		t.Fatalf("planned card duration did not end at closure:\n%s", frame)
	}
}

// TestCardHistoryReviewFlowPostCloseSettleAndActions verifies:
//   - After atomic close in review_flow_v1, matching post-close TaskMetrics
//     (state="done", Window.AsOf >= close_done.CreatedAt) and transitions
//     do not trigger cardHistorySnapshotsDisagree and settle without extra
//     live polling.
//   - Structured Action markers accurately drive verified revisions, return
//     counters (without counting dependency_invalidated or accept), and rendering.
func TestCardHistoryReviewFlowPostCloseSettleAndActions(t *testing.T) {
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	sha3 := strings.Repeat("c", 40)

	trs := []domain.CardTransition{
		{RequestID: testLiveReqID, CardID: testCardA, From: "planned", To: "development", Action: domain.CardTransitionActionStart, Version: 2, Author: testCardA, CreatedAt: base.Add(10 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "development", To: "review", Action: domain.CardTransitionActionSubmit, Revision: sha1, Version: 3, Author: testCardA, CreatedAt: base.Add(20 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "review", Action: domain.CardTransitionActionRework, Version: 4, Author: domain.Coordinator, Reason: "round 1 fix", CreatedAt: base.Add(30 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "review", Action: domain.CardTransitionActionResubmit, Revision: sha2, Version: 5, Author: testCardA, CreatedAt: base.Add(40 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "review", Action: domain.CardTransitionActionAccept, Revision: sha2, Version: 6, Author: domain.Coordinator, Reason: "accepted r2", CreatedAt: base.Add(50 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "review", Action: domain.CardTransitionActionDependencyInvalidated, Revision: sha2, Version: 7, Author: domain.Coordinator, Reason: "dep reworked", CreatedAt: base.Add(60 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "review", Action: domain.CardTransitionActionRework, Version: 8, Author: domain.Coordinator, Reason: "round 2 fix", CreatedAt: base.Add(70 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "review", Action: domain.CardTransitionActionResubmit, Revision: sha3, Version: 9, Author: testCardA, CreatedAt: base.Add(80 * time.Second).Format(time.RFC3339Nano)},
		{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "review", Action: domain.CardTransitionActionAccept, Revision: sha3, Version: 10, Author: domain.Coordinator, Reason: "accepted r3", CreatedAt: base.Add(90 * time.Second).Format(time.RFC3339Nano)},
		// Atomic close bumps Card.Version from pre-close Result.Cards[i].Version=10 to 11.
		{RequestID: testLiveReqID, CardID: testCardA, From: "review", To: "done", Action: domain.CardTransitionActionCloseDone, Revision: sha3, Version: 11, Author: domain.Coordinator, Reason: "closed", CreatedAt: base.Add(100 * time.Second).Format(time.RFC3339Nano)},
	}

	rework, fromRev := countCardTransitionReturns(trs)
	if rework != 2 || fromRev != 2 {
		t.Fatalf("review_flow transition returns = (%d,%d), want (2,2)", rework, fromRev)
	}
	if reopens := countCardReopens(trs); reopens != 0 {
		t.Fatalf("review_flow reopens = %d, want 0", reopens)
	}
	vers := extractVerifiedCardRevisions(trs)
	if len(vers) != 2 || vers[0].Revision != sha2 || !vers[0].InvalidatedAfter || vers[1].Revision != sha3 || vers[1].Stage != "done" || vers[1].Version != 11 {
		t.Fatalf("unexpected verified revisions for review_flow: %+v", vers)
	}

	fx := cardHistoryRunnerFixture{base: base}
	m := fx.makeCardMetrics(testLiveReqID, testCardA, "done", 2, 2)
	m.Window.AsOf = base.Add(110 * time.Second).Format(time.RFC3339Nano)
	m.Quality.ReviewSubmissions = 3
	d := CardHistoryDetail{
		RequestID:         testLiveReqID,
		CardID:            testCardA,
		RequestState:      "done",
		Loaded:            true,
		TaskMetrics:       &m,
		Transitions:       trs,
		TransitionsLoaded: true,
	}
	if cardHistorySnapshotsDisagree(&d) {
		t.Fatal("matching post-close metrics and close_done transition falsely triggered cardHistorySnapshotsDisagree")
	}
	if !isSettledDoneCardHistory(d) {
		t.Fatal("settled review_flow done card history must be considered settled")
	}
	if cardHistoryTaskNeedsLivePoll(&d) || cardHistoryTransitionsNeedsLivePoll(&d) {
		t.Fatal("settled review_flow done card history must not keep polling")
	}

	s := NewState("http://127.0.0.1")
	s.Views = append(s.Views, ViewFrame{Kind: ViewCardHistory, CardHistory: &d})
	frame := strings.Join(RenderPlainLines(s, 140, 80, base.Add(110*time.Second)), "\n")
	for _, want := range []string{
		"[сдача]", "[возврат с ревью]", "[повторная сдача]",
		"[промежут. приёмка]", "[отзыв зависимости]", "[закрытие запроса]",
		"[приёмка отозвана]",
	} {
		if !strings.Contains(frame, want) {
			t.Fatalf("rendered review_flow card history missing %q:\n%s", want, frame)
		}
	}
}
