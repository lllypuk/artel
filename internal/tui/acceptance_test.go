package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const testAccCardID = "aaaaaaaa-1111-4111-8111-111111111111"

func makeValidAcceptanceMetrics(reqID, state, asOf string) store.RequestMetricsReport {
	return store.RequestMetricsReport{
		ProjectID: testProjID,
		RequestID: reqID,
		Window:    store.MetricsWindow{AsOf: asOf},
		Live: store.LiveMetrics{
			Counts:            store.LiveCounts{},
			Running:           []store.LiveRunningItem{},
			Queued:            []store.LiveQueuedItem{},
			WaitingForOwner:   []store.LiveOwnerWaitItem{},
			Blocked:           []store.LiveBlockedItem{},
			DependencyWaiting: []store.LiveDependencyWaitItem{},
		},
		Flow: store.RequestFlow{
			State:          state,
			CreatedAt:      asOf,
			CardsCompleted: 1,
			CardsBacklog: store.CardBacklog{
				Total:   0,
				ByStage: map[string]int{},
			},
		},
		Effort: store.RoleEffortSummary{
			Total: store.EffortMetric{
				ClaimedTurns:       2,
				OverlappingTurns:   2,
				KnownDurationTurns: 2,
				TotalMS:            ptrInt64(60_000),
				WallClockActiveMS:  ptrInt64(60_000),
			},
		},
		Waits: store.WaitMetric{},
		Quality: store.QualityMetrics{
			ReviewSubmissions:            1,
			ReviewReturns:                0,
			ReworkReturns:                0,
			CompletedCards:               1,
			ReviewedCompletedCards:       1,
			UnreviewedCompletedCards:     0,
			FirstPassAcceptedCards:       1,
			FirstPassAcceptanceRate:      ptrFloat64(1.0),
			CompletedReviewIterations:    1,
			AvgIterationsPerReviewedCard: ptrFloat64(1.0),
		},
		Autonomy: store.RequestAutonomyMetrics{
			CompletedWithoutRecordedOwnerHelp: ptrBool(state == "done"),
			DecisionFree:                      ptrBool(state == "done"),
			ConfirmedRecoveryFree:             ptrBool(state == "done"),
		},
		Reliability: store.ReliabilityMetrics{
			TotalTurns:     2,
			PromptedTurns:  2,
			CompletedTurns: 2,
			ByFailureKind:  map[string]int{},
			ByRecoveryMode: map[string]int{},
		},
		Usage: store.UsageMetrics{
			ACPTurns:    2,
			TotalTokens: store.UsageCounter{Total: ptrInt64(5000), ReportedTurns: 2, TotalTurns: 2},
		},
		Cards: []store.RequestCardSummary{
			{
				CardID:                 testAccCardID,
				State:                  "done",
				DependsOn:              []string{},
				StageTime:              map[string]store.StageTimeMetric{},
				QueueTimeInPeriod:      store.StageTimeMetric{},
				DependencyWaitInPeriod: store.StageTimeMetric{},
				Quality: store.CardQualityMetrics{
					ReviewSubmissions:         1,
					LifetimeReviewSubmissions: 1,
					FirstPassAccepted:         ptrBool(true),
				},
				DeveloperEffort: store.EffortMetric{ClaimedTurns: 1, OverlappingTurns: 1, KnownDurationTurns: 1, TotalMS: ptrInt64(40_000), WallClockActiveMS: ptrInt64(40_000)},
				Usage:           store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(3000), ReportedTurns: 1, TotalTurns: 1}},
			},
		},
		Agents: []store.AgentGroupStats{},
	}
}

func makeValidAcceptanceReviews(reqID, state, asOf string, required bool, rounds []store.RequestReviewRoundMetrics) store.RequestReviewsMetricsReport {
	byState := map[string]int{}
	active := 0
	for _, rd := range rounds {
		byState[string(rd.State)]++
		if rd.State == domain.RequestReviewPending || rd.State == domain.RequestReviewRunning {
			active++
		}
	}
	if rounds == nil {
		rounds = []store.RequestReviewRoundMetrics{}
	}
	return store.RequestReviewsMetricsReport{
		ProjectID:      testProjID,
		RequestID:      reqID,
		RequestState:   state,
		ReviewRequired: required,
		Window:         store.MetricsWindow{AsOf: asOf},
		Revmux: store.RequestReviewRevmuxSummary{
			TotalRounds:       len(rounds),
			ActiveRounds:      active,
			ByState:           byState,
			ByTelemetryStatus: map[string]int{},
			DurationMS:        store.RevmuxCounter{TotalRounds: len(rounds)},
			Tokens:            store.RevmuxCounter{TotalRounds: len(rounds)},
			DaemonDurationMS:  store.RevmuxCounter{TotalRounds: len(rounds)},
		},
		Rounds: rounds,
		ACP: store.RequestReviewACPSummary{
			Intervals: []store.RequestReviewACPInterval{},
		},
	}
}

func ptrFloat64(v float64) *float64 { return &v }

// TestRequestAcceptanceNavigationRefreshHelpAndSiblings protects against the
// observable failure where opening "Приёмка и помощь" (p / з) from "Время и ревью"
// fails, drops ViewRequestReport scroll/context on Esc/Backspace, breaks narrow
// or wide report footer hints, loses scroll behind '?' help, or disturbs
// existing sibling views (card compare, card history, agent compare).
//
// Coverage gap: existing report_test.go, card_compare_test.go, and
// agent_compare_test.go do not test ViewRequestAcceptance or the 'p' binding.
func TestRequestAcceptanceNavigationRefreshHelpAndSiblings(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	metrics := makeValidAcceptanceMetrics(testDoneReqID, "done", asOf)
	reviews := makeValidAcceptanceReviews(testDoneReqID, "done", asOf, true, []store.RequestReviewRoundMetrics{{
		ReviewID:     "11111111-1111-4111-8111-111111111111",
		Round:        1,
		Cycle:        1,
		Profile:      "hybrid-final",
		State:        domain.RequestReviewPassed,
		GatePassed:   ptrBool(true),
		GatingCount:  ptrInt(0),
		HeadRevision: strings.Repeat("a", 40),
		Revmux:       domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
	}})

	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{
		FetchedAt: now,
		Projects:  []ProjectOverview{{ID: testProjID, Name: "Альфа", DoneCount: 1}},
		DoneRequests: []RequestRow{{
			Key: "req:" + testDoneReqID, ProjectID: testProjID, ProjectName: "Альфа",
			RequestID: testDoneReqID, Goal: "Проверка навигации приёмки", State: "done", DisplayState: "Завершён",
		}},
	}, nil)
	s.Views = append(s.Views,
		ViewFrame{Kind: ViewRequest, Request: &RequestDetail{
			RequestID: testDoneReqID, ProjectName: "Альфа", Loaded: true,
			Cards: []domain.RequestCard{{ID: testAccCardID, Title: "Ядро приёмки", State: "done"}},
		}},
		ViewFrame{Kind: ViewRequestReport, Report: &RequestReportDetail{
			RequestID: testDoneReqID, ProjectName: "Альфа", RequestGoal: "Проверка навигации приёмки",
			Loaded: true, Metrics: &metrics, Reviews: &reviews,
		}},
	)

	// Narrow 40-col and wide 120-col report footers must expose c/Enter, a, and p.
	narrowFooter := RenderPlainLines(s, 40, 10, now)[9]
	if DisplayWidth(narrowFooter) > 40 || !strings.Contains(narrowFooter, "c/Enter карт.") ||
		!strings.Contains(narrowFooter, "a агенты") || !strings.Contains(narrowFooter, "p приёмка") {
		t.Fatalf("narrow 40-col report footer missing required keys: %q", narrowFooter)
	}
	wideFooter := RenderPlainLines(s, 120, 10, now)[9]
	if !strings.Contains(wideFooter, "c/Enter сравнение карточек") || !strings.Contains(wideFooter, "a агенты") ||
		!strings.Contains(wideFooter, "p приёмка и помощь") {
		t.Fatalf("wide 120-col report footer missing required keys: %q", wideFooter)
	}

	// Scroll ViewRequestReport before opening acceptance view.
	s.CurrentView().Scroll = 4
	_ = RenderPlainLines(s, 120, 10, now)
	savedReportScroll := s.CurrentView().Scroll
	if savedReportScroll == 0 {
		t.Fatal("expected non-zero scroll in ViewRequestReport")
	}

	// Open with 'p' and verify seeded context + ActionFetchDetail.
	act := s.HandleKey(Key{Code: KeyRune, Rune: 'p'}, 16)
	if act.Kind != ActionFetchDetail || act.View != ViewRequestAcceptance || act.RequestID != testDoneReqID {
		t.Fatalf("expected ActionFetchDetail for ViewRequestAcceptance, got %+v", act)
	}
	if s.CurrentView().Kind != ViewRequestAcceptance || s.CurrentView().Acceptance == nil {
		t.Fatalf("expected ViewRequestAcceptance on stack, got %+v", s.CurrentView())
	}
	if s.CurrentView().Acceptance.CardTitles[testAccCardID] != "Ядро приёмки" {
		t.Fatalf("expected seeded card titles from ViewRequest stack, got %+v", s.CurrentView().Acceptance.CardTitles)
	}

	s.ApplyRequestAcceptance(RequestAcceptanceDetail{
		RequestID: testDoneReqID, Loaded: true,
		Metrics: &metrics, Reviews: &reviews,
		CardTitles: map[string]string{testAccCardID: "Ядро приёмки"}, CardsLoaded: true,
		TransitionsLoaded: true, DecisionsLoaded: true,
	})

	// Scroll inside ViewRequestAcceptance, open '?' help, check 'p' documented, close help preserving scroll.
	verifyAcceptanceHelpRefreshAndReturn(t, s, savedReportScroll, now)
	verifyAcceptanceRuKeyAndSiblings(t, s, savedReportScroll)
}

func verifyAcceptanceHelpRefreshAndReturn(t *testing.T, s *State, savedReportScroll int, now time.Time) {
	t.Helper()
	s.HandleKey(Key{Code: KeyDown}, 12)
	s.HandleKey(Key{Code: KeyDown}, 12)
	if s.CurrentView().Scroll != 2 {
		t.Fatalf("expected ViewRequestAcceptance scroll=2, got %d", s.CurrentView().Scroll)
	}
	s.HandleKey(Key{Code: KeyRune, Rune: '?'}, 12)
	if s.CurrentView().Kind != ViewHelp {
		t.Fatalf("expected ViewHelp, got %s", s.CurrentView().Kind)
	}
	helpPlain := strings.Join(RenderPlainLines(s, 110, 40, now), "\n")
	for _, want := range []string{"Приёмка и помощь", "сравнение агентов", "сравнение карточек"} {
		if !strings.Contains(helpPlain, want) {
			t.Fatalf("help missing %q:\n%s", want, helpPlain)
		}
	}
	s.HandleKey(Key{Code: KeyEsc}, 12)
	if s.CurrentView().Kind != ViewRequestAcceptance || s.CurrentView().Scroll != 2 {
		t.Fatalf("closing help must restore ViewRequestAcceptance scroll=2, got view=%s scroll=%d", s.CurrentView().Kind, s.CurrentView().Scroll)
	}
	if rAct := s.HandleKey(Key{Code: KeyRune, Rune: 'r'}, 12); rAct.Kind != ActionRefresh {
		t.Fatalf("expected ActionRefresh on 'r', got %+v", rAct)
	}
	if s.CurrentView().Scroll != 2 {
		t.Fatalf("refresh must keep scroll=2, got %d", s.CurrentView().Scroll)
	}
	backAct := s.HandleKey(Key{Code: KeyBackspace}, 10)
	if backAct.Kind != ActionFetchDetail || backAct.View != ViewRequestReport || backAct.RequestID != testDoneReqID {
		t.Fatalf("expected return refresh for ViewRequestReport, got %+v", backAct)
	}
	if s.CurrentView().Kind != ViewRequestReport || s.CurrentView().Scroll != savedReportScroll {
		t.Fatalf("expected ViewRequestReport scroll=%d preserved, got view=%s scroll=%d", savedReportScroll, s.CurrentView().Kind, s.CurrentView().Scroll)
	}
}

func verifyAcceptanceRuKeyAndSiblings(t *testing.T, s *State, savedReportScroll int) {
	t.Helper()
	ruAct := s.HandleKey(Key{Code: KeyRune, Rune: 'з'}, 16)
	if ruAct.Kind != ActionFetchDetail || ruAct.View != ViewRequestAcceptance {
		t.Fatalf("expected Russian 'з' to open ViewRequestAcceptance, got %+v", ruAct)
	}
	s.HandleKey(Key{Code: KeyEsc}, 16)
	if s.CurrentView().Kind != ViewRequestReport || s.CurrentView().Scroll != savedReportScroll {
		t.Fatalf("expected Esc to return to ViewRequestReport with scroll=%d, got view=%s scroll=%d", savedReportScroll, s.CurrentView().Kind, s.CurrentView().Scroll)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: 'c'}, 16); act.View != ViewCardCompare {
		t.Fatalf("expected 'c' to open ViewCardCompare, got %+v", act)
	}
	if act := s.HandleKey(Key{Code: KeyEnter}, 16); act.View != ViewCardHistory || act.CardID != testAccCardID {
		t.Fatalf("expected Enter in ViewCardCompare to open ViewCardHistory, got %+v", act)
	}
	s.HandleKey(Key{Code: KeyEsc}, 16)
	s.HandleKey(Key{Code: KeyEsc}, 16)
	if act := s.HandleKey(Key{Code: KeyRune, Rune: 'a'}, 16); act.View != ViewAgentCompare {
		t.Fatalf("expected 'a' to open ViewAgentCompare, got %+v", act)
	}
	s.HandleKey(Key{Code: KeyEsc}, 16)
	if s.CurrentView().Kind != ViewRequestReport || s.CurrentView().Scroll != savedReportScroll {
		t.Fatalf("sibling round-trip altered ViewRequestReport scroll: got %d want %d", s.CurrentView().Scroll, savedReportScroll)
	}
}

// TestRequestAcceptanceRejectsMalformedOrIncompletePayloads protects against the
// observable failure where empty JSON, omitted external_completion, malformed
// external_completion (bad SHA, invalid assistance_source, non-owner credential),
// or missing live.blocked/autonomy flags render false zeros or "no external help",
// and verifies strict isolation between stats request and stats reviews.
//
// Coverage gap: report_test.go does not validate external_completion, live
// blockers, autonomy completion booleans, or recovery counters.
func TestRequestAcceptanceRejectsMalformedOrIncompletePayloads(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 10, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	validReviews := makeValidAcceptanceReviews(testDoneReqID, "done", asOf, true, []store.RequestReviewRoundMetrics{{
		ReviewID:    "22222222-2222-4222-8222-222222222222",
		Round:       1,
		Cycle:       1,
		Profile:     "hybrid",
		State:       domain.RequestReviewPassed,
		GatePassed:  ptrBool(true),
		GatingCount: ptrInt(0),
		Revmux:      domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
	}})

	validMetrics := makeValidAcceptanceMetrics(testDoneReqID, "done", asOf)
	validRawBytes, err := json.Marshal(validMetrics)
	if err != nil {
		t.Fatal(err)
	}
	var baseObj map[string]any
	if err := json.Unmarshal(validRawBytes, &baseObj); err != nil {
		t.Fatal(err)
	}
	cloneBase := func() map[string]any {
		raw, _ := json.Marshal(baseObj)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	missingExt := cloneBase()
	delete(missingExt, "external_completion")

	badSHA := cloneBase()
	badSHA["external_completion"] = map[string]any{
		"request_id": testDoneReqID,
		"claimed":    map[string]any{"revision": "not-a-sha", "assistance_source": "human"},
		"observed":   map[string]any{"recorded_at": asOf, "recorded_by_credential": "owner"},
	}

	badSource := cloneBase()
	badSource["external_completion"] = map[string]any{
		"request_id": testDoneReqID,
		"claimed":    map[string]any{"revision": strings.Repeat("b", 40), "assistance_source": "magic"},
		"observed":   map[string]any{"recorded_at": asOf, "recorded_by_credential": "owner"},
	}

	badCred := cloneBase()
	badCred["external_completion"] = map[string]any{
		"request_id": testDoneReqID,
		"claimed":    map[string]any{"revision": strings.Repeat("b", 40), "assistance_source": "human"},
		"observed":   map[string]any{"recorded_at": asOf, "recorded_by_credential": "coordinator"},
	}

	missingBlocked := cloneBase()
	missingBlocked["live"] = map[string]any{"counts": map[string]any{"blocked_assignments": 0, "waiting_for_owner_decisions": 0}}

	cases := []struct {
		name    string
		payload any
	}{
		{"empty_object", map[string]any{}},
		{"missing_external_completion_key", missingExt},
		{"bad_external_completion_sha", badSHA},
		{"bad_external_completion_source", badSource},
		{"bad_external_completion_credential", badCred},
		{"missing_live_blocked", missingBlocked},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/v1/stats/requests/" + testDoneReqID:
					_ = json.NewEncoder(w).Encode(tc.payload)
				case "/v1/stats/requests/" + testDoneReqID + "/reviews":
					_ = json.NewEncoder(w).Encode(validReviews)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			det := client.FetchRequestAcceptance(t.Context(), testDoneReqID, "Альфа", "Проверка валидации")
			if det.hasUsableMetrics() || det.MetricsError == "" {
				t.Fatalf("expected invalid payload %s to be rejected, got metrics=%+v err=%q accErr=%q",
					tc.name, det.Metrics, det.MetricsError, det.MetricsAcceptanceError)
			}
			if det.Reviews == nil || det.ReviewsError != "" {
				t.Fatalf("stats reviews must stay isolated and loaded when stats request fails: rev=%+v err=%q", det.Reviews, det.ReviewsError)
			}

			s := NewState(srv.URL)
			s.Views = append(s.Views, ViewFrame{Kind: ViewRequestAcceptance, Acceptance: &det})
			plain := strings.Join(RenderPlainLines(s, 120, 40, now), "\n")
			flat := strings.Join(strings.Fields(plain), " ")
			if !strings.Contains(flat, "Не удалось загрузить данные приёмки и помощи (stats request)") {
				t.Fatalf("missing stats request error banner:\n%s", plain)
			}
			if !strings.Contains(flat, "Итоговый revmux: пройден (раунд 1 из 1") {
				t.Fatalf("isolated stats reviews must still render final revmux outcome:\n%s", plain)
			}
			for _, forbid := range []string{"Статус записи: не зарегистрирована", "Завершён без зарегистрированной помощи (в Artel): да"} {
				if strings.Contains(flat, forbid) {
					t.Fatalf("rejected payload must never fabricate %q:\n%s", forbid, plain)
				}
			}
		})
	}

	// Missing/incomplete per-agent recovery counters must NOT synthesize zeros,
	// while preserving the request-level summary intact.
	t.Run("incomplete_agent_recovery_counters_preserves_request_summary", func(t *testing.T) {
		verifyIncompleteAgentRecoveryCounters(t, cloneBase(), validReviews, now)
	})
}

func verifyIncompleteAgentRecoveryCounters(t *testing.T, badAgents map[string]any, validReviews store.RequestReviewsMetricsReport, now time.Time) {
	t.Helper()
	badAgents["agents"] = []map[string]any{{
		"key":         map[string]any{"role": "developer"},
		"reliability": map[string]any{"automatic_setup_retries": 0}, // missing confirmed_owner_unblocks & blocked_turns
	}}
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/stats/requests/" + testDoneReqID:
			_ = json.NewEncoder(w).Encode(badAgents)
		case "/v1/stats/requests/" + testDoneReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(validReviews)
		case "/acp/v1/requests/" + testDoneReqID + "/cards":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestCard{}, "next_after": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	det := client.FetchRequestAcceptance(t.Context(), testDoneReqID, "Альфа", "Неполные счётчики агента")
	if !det.hasUsableMetrics() || det.MetricsAgentsError == "" {
		t.Fatalf("expected usable request metrics with MetricsAgentsError, got metrics=%v agentsErr=%q", det.Metrics != nil, det.MetricsAgentsError)
	}
	if isSettledDoneAcceptance(det) {
		t.Fatal("incomplete agent recovery counters must not be cached as settled done")
	}
	s := NewState(srv.URL)
	s.Views = append(s.Views, ViewFrame{Kind: ViewRequestAcceptance, Acceptance: &det})
	flat := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 50, now), "\n")), " ")
	for _, want := range []string{
		"Состояние в Artel: завершён",
		"Разбивка повторов и восстановлений по агентам недоступна:",
		"сводка запроса выше сохранена",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("incomplete agents recovery missing %q:\n%s", want, flat)
		}
	}
}

// TestRequestAcceptanceStaleSnapshotAndClippedTransitionsNeverFabricateAutonomy
// protects against the observable failures where:
//   - a stale snapshot after a failed refresh looks like confirmed autonomous acceptance;
//   - a stats reviews failure makes revmux look passed or not required;
//   - failed or clipped card transitions for a card with rework_returns > review_returns
//     collapse reopens to 0 instead of "н/д".
//
// Coverage gap: existing report and card history tests do not check stale
// acceptance caveats or candidate-card reopen fallback.
func TestRequestAcceptanceStaleSnapshotAndClippedTransitionsNeverFabricateAutonomy(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 20, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	metrics := makeValidAcceptanceMetrics(testDoneReqID, "done", asOf)
	metrics.Quality.ReviewReturns = 1
	metrics.Quality.ReworkReturns = 2 // 1 post-review return (candidate reopen)
	metrics.Cards[0].Quality.ReviewReturns = 1
	metrics.Cards[0].Quality.ReworkReturns = 2
	metrics.Cards[0].Quality.LifetimeReworkReturns = 2

	// Case 1: transitions failed + reviews failed -> reopens must be "н/д", revmux unknown, autonomy qualified.
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequestAcceptance,
		Acceptance: &RequestAcceptanceDetail{
			RequestID:        testDoneReqID,
			ProjectName:      "Альфа",
			RequestGoal:      "Проверка устаревшего снимка",
			Loaded:           true,
			Metrics:          cloneMetricsReport(&metrics),
			ReviewsError:     "Не удалось загрузить данные с arteld",
			CardTitles:       map[string]string{testAccCardID: "Карточка с доработкой"},
			CardsLoaded:      true,
			CardReopens:      map[string]CardReopenInfo{testAccCardID: {Error: "Не удалось загрузить данные с arteld"}},
			TransitionsError: "Не удалось загрузить данные с arteld",
			DecisionsLoaded:  true,
		},
	})
	plain := strings.Join(RenderPlainLines(s, 130, 50, now), "\n")
	flat := strings.Join(strings.Fields(plain), " ")
	for _, want := range []string{
		"Переоткрытия (из «готова»): н/д (возвратов после ревью всего: 1; ошибка загрузки переходов)",
		"Карточка с доработкой [готова]: возвратов с ревью 1 · переоткрытий н/д (возвратов после ревью: 1)",
		"Не удалось загрузить итог финального ревью (stats reviews)",
		"Статус итогового revmux неизвестен (не считать пройденным или не требующимся)",
		"итог финального ревью неизвестен",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("missing expected failure-safe fragment %q:\n%s", want, plain)
		}
	}
	if strings.Contains(flat, "Переоткрытия (из «готова»): 0") {
		t.Fatalf("failed transitions must never render 0 reopens:\n%s", plain)
	}

	// Case 2: refresh fails transiently -> merge preserves prior data as stale and qualifies autonomy.
	s.ApplyRequestAcceptance(RequestAcceptanceDetail{
		RequestID:    testDoneReqID,
		Loaded:       true,
		MetricsError: "Не удалось загрузить данные с arteld",
		ReviewsError: "Не удалось загрузить данные с arteld",
	})
	stalePlain := strings.Join(RenderPlainLines(s, 130, 55, now), "\n")
	staleFlat := strings.Join(strings.Fields(stalePlain), " ")
	for _, want := range []string{
		"вывод об автономной приёмке по устаревшему снимку не подтверждён",
		"снимок устарел или обновляется — автономная приёмка не подтверждена",
	} {
		if !strings.Contains(staleFlat, want) {
			t.Errorf("stale snapshot missing explicit non-confirmation %q:\n%s", want, stalePlain)
		}
	}

	// Case 3: clipped transitions on candidate card with 1 confirmed reopen -> must show "н/д" + "≥1", never exact 1 or 0.
	s.CurrentView().Acceptance.MetricsStale = false
	s.CurrentView().Acceptance.MetricsError = ""
	s.CurrentView().Acceptance.TransitionsError = ""
	s.CurrentView().Acceptance.TransitionsLoaded = true
	s.CurrentView().Acceptance.TransitionsClipped = true
	s.CurrentView().Acceptance.CardReopens = map[string]CardReopenInfo{
		testAccCardID: {Reopens: 1, Loaded: true, Clipped: true},
	}
	clipFlat := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 55, now), "\n")), " ")
	if !strings.Contains(clipFlat, "Переоткрытия (из «готова»): н/д (возвратов после ревью всего: 1; часть истории переходов усечена) · подтв. не менее 1") {
		t.Fatalf("clipped transitions must report incomplete reopen count:\n%s", clipFlat)
	}

	// Case 4 & 5: fresh stats request + failed/stale transitions on card 1 (prior testing->dev, 0 reopens)
	// alongside fresh transitions on card 2, plus successful empty transitions on a candidate card.
	verifyFreshMetricsWithStaleAndEmptyTransitions(t, now, asOf)
}

func verifyFreshMetricsWithStaleAndEmptyTransitions(t *testing.T, now time.Time, asOf string) {
	t.Helper()
	const testAccCardID2 = "bbbbbbbb-2222-4222-8222-222222222222"

	prevMetrics := makeValidAcceptanceMetrics(testDoneReqID, "in_progress", asOf)
	prevMetrics.Quality.ReviewReturns = 0
	prevMetrics.Quality.ReworkReturns = 1
	prevMetrics.Cards[0].Quality.ReviewReturns = 0
	prevMetrics.Cards[0].Quality.ReworkReturns = 1
	prevMetrics.Cards[0].Quality.LifetimeReworkReturns = 1

	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequestAcceptance,
		Acceptance: &RequestAcceptanceDetail{
			RequestID:         testDoneReqID,
			ProjectName:       "Альфа",
			Loaded:            true,
			Metrics:           cloneMetricsReport(&prevMetrics),
			CardTitles:        map[string]string{testAccCardID: "Карточка 1"},
			CardsLoaded:       true,
			CardReopens:       map[string]CardReopenInfo{testAccCardID: {Reopens: 0, OtherPostReview: 1, Loaded: true}},
			TransitionsLoaded: true,
			DecisionsLoaded:   true,
		},
	})

	// Fresh stats request: card 1 now has 2 post-review returns (testing->dev + done->dev),
	// card 2 has 1 reopen (done->dev). Card 1 transitions refresh fails; card 2 succeeds.
	freshMetrics := makeValidAcceptanceMetrics(testDoneReqID, "done", asOf)
	freshMetrics.Quality.ReviewReturns = 0
	freshMetrics.Quality.ReworkReturns = 3
	freshMetrics.Cards[0].Quality.ReviewReturns = 0
	freshMetrics.Cards[0].Quality.ReworkReturns = 2
	freshMetrics.Cards[0].Quality.LifetimeReworkReturns = 2
	card2 := freshMetrics.Cards[0]
	card2.CardID = testAccCardID2
	card2.Quality.ReworkReturns = 1
	card2.Quality.LifetimeReworkReturns = 1
	freshMetrics.Cards = append(freshMetrics.Cards, card2)

	rev := makeValidAcceptanceReviews(testDoneReqID, "done", asOf, false, nil)
	s.ApplyRequestAcceptance(RequestAcceptanceDetail{
		RequestID:   testDoneReqID,
		Loaded:      true,
		Metrics:     cloneMetricsReport(&freshMetrics),
		Reviews:     cloneReviewsReport(&rev),
		CardTitles:  map[string]string{testAccCardID: "Карточка 1", testAccCardID2: "Карточка 2"},
		CardsLoaded: true,
		CardReopens: map[string]CardReopenInfo{
			testAccCardID:  {Error: "Не удалось загрузить данные с arteld"},
			testAccCardID2: {Reopens: 1, Loaded: true},
		},
		TransitionsLoaded: true,
		TransitionsError:  "Не удалось загрузить данные с arteld",
		DecisionsLoaded:   true,
	})

	mixedPlain := strings.Join(RenderPlainLines(s, 140, 60, now), "\n")
	mixedFlat := strings.Join(strings.Fields(mixedPlain), " ")
	for _, want := range []string{
		"Переоткрытия (из «готова»): н/д (возвратов после ревью всего: 3; ошибка обновления переходов) · подтв. не менее 1",
		"Карточка 1 [готова]: возвратов с ревью 0 · переоткрытий н/д (переходы устарели; после ревью: 2)",
		"Карточка 2 [готова]: возвратов с ревью 0 · переоткрытий 1 · всего возвратов в разработку 1",
	} {
		if !strings.Contains(mixedFlat, want) {
			t.Errorf("fresh metrics + stale card 1 transitions missing %q:\n%s", want, mixedPlain)
		}
	}
	for _, forbid := range []string{
		"Переоткрытия (из «готова»): 0",
		"Переоткрытия (из «готова»): 1",
		"Карточка 1 [готова]: возвратов с ревью 0 · переоткрытий 0",
	} {
		if strings.Contains(mixedFlat, forbid) {
			t.Errorf("fresh metrics + stale transitions must never fabricate exact count %q:\n%s", forbid, mixedPlain)
		}
	}
	if isSettledDoneAcceptance(*s.CurrentView().Acceptance) {
		t.Fatal("mixed stale transitions must not be treated as settled done")
	}

	// Successful empty transitions response (200 OK, items=[]) for a candidate card with postRev=2 -> must show н/д, not 0.
	emptyDet := RequestAcceptanceDetail{
		RequestID:   testDoneReqID,
		ProjectName: "Альфа",
		Loaded:      true,
		Metrics:     cloneMetricsReport(&freshMetrics),
		Reviews:     cloneReviewsReport(&rev),
		CardTitles:  map[string]string{testAccCardID: "Карточка 1", testAccCardID2: "Карточка 2"},
		CardsLoaded: true,
		CardReopens: map[string]CardReopenInfo{
			testAccCardID:  {Reopens: 0, OtherPostReview: 0, Loaded: true},
			testAccCardID2: {Reopens: 1, Loaded: true},
		},
		TransitionsLoaded: true,
		DecisionsLoaded:   true,
	}
	if isSettledDoneAcceptance(emptyDet) {
		t.Fatal("empty transitions disagreeing with candidate post-review returns must not settle or cache")
	}
	s.CurrentView().Acceptance = &emptyDet
	emptyPlain := strings.Join(RenderPlainLines(s, 140, 60, now), "\n")
	emptyFlat := strings.Join(strings.Fields(emptyPlain), " ")
	for _, want := range []string{
		"Переоткрытия (из «готова»): н/д (возвратов после ревью всего: 3; снимок переходов расходится со stats request) · подтв. не менее 1",
		"Карточка 1 [готова]: возвратов с ревью 0 · переоткрытий н/д (расхождение переходов со stats request; после ревью: 2)",
		"Карточка 2 [готова]: возвратов с ревью 0 · переоткрытий 1 · всего возвратов в разработку 1",
	} {
		if !strings.Contains(emptyFlat, want) {
			t.Errorf("empty transitions mismatch missing %q:\n%s", want, emptyPlain)
		}
	}
	if strings.Contains(emptyFlat, "Карточка 1 [готова]: возвратов с ревью 0 · переоткрытий 0") {
		t.Fatalf("empty transitions for candidate card must never show 0 reopens:\n%s", emptyPlain)
	}

	// Done request with nil completed_without_recorded_owner_help, unloaded decisions without error
	// (with live.waiting_for_owner), and request-vs-card counter mismatch with empty candidate list.
	doneNilFlag := makeValidAcceptanceMetrics(testDoneReqID, "done", asOf)
	doneNilFlag.Autonomy.CompletedWithoutRecordedOwnerHelp = nil
	doneNilFlag.Autonomy.OwnerDecisionsAsked = 1
	doneNilFlag.Autonomy.OwnerDecisionsOpenAtEnd = 1
	doneNilFlag.Live.WaitingForOwner = []store.LiveOwnerWaitItem{{
		ProjectID: testProjID, RequestID: testDoneReqID,
		DecisionID: "99999999-9999-4999-8999-999999999999", Author: domain.Coordinator,
		CreatedAt: asOf, ElapsedMS: 5000, BlockerKind: "owner_decision",
	}}
	doneNilFlag.Quality.ReworkReturns = 1 // request-level post-review return, while card list has 0 candidates
	doneNilDet := RequestAcceptanceDetail{
		RequestID:         testDoneReqID,
		ProjectName:       "Альфа",
		Loaded:            true,
		Metrics:           &doneNilFlag,
		Reviews:           cloneReviewsReport(&rev),
		CardsLoaded:       true,
		TransitionsLoaded: true,
		DecisionsLoaded:   false,
	}
	if isSettledDoneAcceptance(doneNilDet) {
		t.Fatal("request-vs-card post-review mismatch with empty candidates must not be cached as settled done")
	}
	s.CurrentView().Acceptance = &doneNilDet
	nilFlat := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 140, 60, now), "\n")), " ")
	for _, want := range []string{
		"Завершён без зарегистрированной помощи (в Artel): н/д (нет данных итогового флага)",
		"Список решений не загружен (счётчики выше сохранены из stats request).",
		"[ждёт ответа] решение 99999999 · автор: коорд · ожидание 5с",
		"Переоткрытия (из «готова»): н/д (возвратов после ревью всего: 1; счётчики карточек расходятся со сводкой запроса)",
	} {
		if !strings.Contains(nilFlat, want) {
			t.Errorf("done-nil-flag / unloaded-decisions / empty-candidate-mismatch missing %q:\n%s", want, nilFlat)
		}
	}
	if strings.Contains(nilFlat, "запрос не завершён") {
		t.Fatalf("done request with nil autonomy flag must not claim request is unfinished:\n%s", nilFlat)
	}
}

// TestRequestAcceptanceRevmuxStatesAndCoordinatorMode protects against the
// observable failure where coordinator mode (review_required=false, 0 rounds)
// looks like a missing/failed revmux, or where mandatory revmux failed/degraded/
// error/interrupted/running/unconfirmed-gate states look like a passed review.
//
// Coverage gap: report_test.go checks round lines, not a distinct final revmux
// verdict or coordinator-mode interpretation.
func TestRequestAcceptanceRevmuxStatesAndCoordinatorMode(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 30, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	cases := []struct {
		name     string
		required bool
		state    string
		rounds   []store.RequestReviewRoundMetrics
		want     []string
		forbid   []string
	}{
		{
			name:     "coordinator_mode_no_revmux",
			required: false,
			state:    "done",
			rounds:   nil,
			want: []string{
				"Режим ревью: coordinator (обязательный revmux не требуется)",
				"Итоговый revmux: не требовался (раундов: 0; приёмка на уровне карточек и закрытия координатором)",
			},
			forbid: []string{"не пройден", "ошибка выполнения"},
		},
		{
			name:     "mandatory_revmux_failed",
			required: true,
			state:    "in_progress",
			rounds: []store.RequestReviewRoundMetrics{{
				ReviewID: "33333333-3333-4333-8333-333333333333", Round: 1, Cycle: 1, Profile: "hybrid",
				State: domain.RequestReviewFailed, GatePassed: ptrBool(false), GatingCount: ptrInt(2),
				Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
			}},
			want: []string{
				"Режим ревью: обязательный revmux",
				"Итоговый revmux: не пройден — есть блокирующие замечания (раунд 1 из 1, профиль hybrid, блок. замечаний: 2)",
			},
			forbid: []string{"Итоговый revmux: пройден"},
		},
		{
			name:     "mandatory_revmux_degraded",
			required: true,
			state:    "in_progress",
			rounds: []store.RequestReviewRoundMetrics{{
				ReviewID: "44444444-4444-4444-8444-444444444444", Round: 1, Cycle: 1, Profile: "hybrid",
				State: domain.RequestReviewDegraded, GatePassed: ptrBool(false),
				Sources: &store.RequestReviewSourcesSummary{Expected: 4, Reported: 3, DegradedCount: 1},
				Revmux:  domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryPartial},
			}},
			want:   []string{"Итоговый revmux: не пройден — неполный отчёт источников (раунд 1 из 1, профиль hybrid, источники 3/4, дегр. 1)"},
			forbid: []string{"Итоговый revmux: пройден"},
		},
		{
			name:     "mandatory_revmux_error",
			required: true,
			state:    "in_progress",
			rounds: []store.RequestReviewRoundMetrics{{
				ReviewID: "55555555-5555-4555-8555-555555555555", Round: 1, Cycle: 1, Profile: "hybrid",
				State: domain.RequestReviewError, ExitCode: ptrInt(2),
				Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryUnavailable},
			}},
			want:   []string{"Итоговый revmux: ошибка выполнения (раунд 1 из 1, профиль hybrid, код 2)"},
			forbid: []string{"Итоговый revmux: пройден"},
		},
		{
			name:     "mandatory_revmux_done_zero_rounds",
			required: true,
			state:    "done",
			rounds:   nil,
			want:     []string{"Итоговый revmux: н/д (раундов: 0 при завершённом запросе с обязательным revmux)"},
			forbid:   []string{"Итоговый revmux: пройден", "не требовался"},
		},
		{
			name:     "mandatory_revmux_gate_unconfirmed",
			required: true,
			state:    "done",
			rounds: []store.RequestReviewRoundMetrics{{
				ReviewID: "66666666-6666-4666-8666-666666666666", Round: 1, Cycle: 1, Profile: "hybrid-final",
				State: domain.RequestReviewPassed, GatePassed: ptrBool(false), GatingCount: ptrInt(0),
				Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
			}},
			want:   []string{"Итоговый revmux: пройдено, но gate не подтверждён"},
			forbid: []string{"Итоговый revmux: пройден ("},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := makeValidAcceptanceMetrics(testDoneReqID, tc.state, asOf)
			rev := makeValidAcceptanceReviews(testDoneReqID, tc.state, asOf, tc.required, tc.rounds)
			s := NewState("http://127.0.0.1:7331")
			s.Views = append(s.Views, ViewFrame{
				Kind: ViewRequestAcceptance,
				Acceptance: &RequestAcceptanceDetail{
					RequestID: testDoneReqID, ProjectName: "Альфа", Loaded: true,
					Metrics: &m, Reviews: &rev, CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
				},
			})
			flat := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 130, 50, now), "\n")), " ")
			for _, w := range tc.want {
				if !strings.Contains(flat, w) {
					t.Errorf("%s: missing %q in:\n%s", tc.name, w, flat)
				}
			}
			for _, f := range tc.forbid {
				if strings.Contains(flat, f) {
					t.Errorf("%s: must not contain %q in:\n%s", tc.name, f, flat)
				}
			}
		})
	}

	verifyPreClosurePassedRevmuxAndInvalidRounds(t, now)
}

func verifyPreClosurePassedRevmuxAndInvalidRounds(t *testing.T, now time.Time) {
	t.Helper()
	t1 := now.Add(-5 * time.Minute).Format(time.RFC3339Nano) // card completed before round
	t2 := now.Add(-4 * time.Minute).Format(time.RFC3339Nano) // round requested/passed
	t3 := now.Add(-1 * time.Minute).Format(time.RFC3339Nano) // card re-accepted AFTER round on same SHA
	sha := strings.Repeat("a", 40)

	passedRound := store.RequestReviewRoundMetrics{
		ReviewID: "66666666-6666-4666-8666-666666666661", Round: 1, Cycle: 1, Profile: "hybrid-final",
		State: domain.RequestReviewPassed, GatePassed: ptrBool(true), GatingCount: ptrInt(0),
		HeadRevision: sha, CreatedAt: t2, FinishedAt: strPtr(t2),
		Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
	}

	// 1. Pre-closure passed round (request still in_progress, card completed before round):
	//    must NOT show green final approval; must qualify applicability until closure.
	m1 := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", t3)
	m1.Cards[0].CompletedAt = strPtr(t1)
	rev1 := makeValidAcceptanceReviews(testLiveReqID, "in_progress", t3, true, []store.RequestReviewRoundMetrics{passedRound})
	d1 := RequestAcceptanceDetail{
		RequestID: testLiveReqID, ProjectName: "Альфа", Loaded: true,
		Metrics: &m1, Reviews: &rev1, CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
	}
	out1, style1 := formatFinalRevmuxOutcome(&d1, &rev1, false, "")
	if style1 == ansiGreen || !strings.Contains(out1, "последний записанный раунд 1 из 1") || !strings.Contains(out1, "не подтверждена до закрытия") {
		t.Fatalf("pre-closure passed round must not render green final approval: style=%q text=%q", style1, out1)
	}

	// 2. Reopened card currently in development after passed round -> explicitly outdated.
	m2 := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", t3)
	m2.Flow.CardsBacklog.Total = 1
	m2.Cards[0].State = "development"
	d2 := d1
	d2.Metrics = &m2
	out2, style2 := formatFinalRevmuxOutcome(&d2, &rev1, false, "")
	if style2 == ansiGreen || !strings.Contains(out2, "раунд устарел (есть незавершённые карточки: 1)") {
		t.Fatalf("reopened card in development must mark passed round outdated: style=%q text=%q", style2, out2)
	}

	// 3. Reopened AND re-accepted on the SAME SHA after passed round (all cards done, CompletedAt > round CreatedAt) -> explicitly outdated!
	m3 := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", t3)
	m3.Cards[0].State = "done"
	m3.Cards[0].CompletedAt = strPtr(t3)
	d3 := d1
	d3.Metrics = &m3
	out3, style3 := formatFinalRevmuxOutcome(&d3, &rev1, false, "")
	if style3 == ansiGreen || !strings.Contains(out3, "раунд устарел (карточки принимались/обновлялись после запуска раунда)") {
		t.Fatalf("re-accepted card after passed round must mark round outdated: style=%q text=%q", style3, out3)
	}

	// 4. Incomplete rounds (TotalRounds=2, len=1) and duplicate round numbers -> never confident verdict, never settled.
	revIncomp := makeValidAcceptanceReviews(testDoneReqID, "done", t3, true, []store.RequestReviewRoundMetrics{passedRound})
	revIncomp.Revmux.TotalRounds = 2
	dIncomp := RequestAcceptanceDetail{
		RequestID: testDoneReqID, Loaded: true, Metrics: &m1, Reviews: &revIncomp,
		CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
	}
	outIncomp, styleIncomp := formatFinalRevmuxOutcome(&dIncomp, &revIncomp, false, "")
	if styleIncomp == ansiGreen || !strings.Contains(outIncomp, "неполный набор раундов (1 из 2)") {
		t.Fatalf("incomplete rounds must not render confident verdict: style=%q text=%q", styleIncomp, outIncomp)
	}
	revDup := makeValidAcceptanceReviews(testDoneReqID, "done", t3, true, []store.RequestReviewRoundMetrics{passedRound, passedRound})
	dDup := dIncomp
	dDup.Reviews = &revDup
	outDup, styleDup := formatFinalRevmuxOutcome(&dDup, &revDup, false, "")
	if styleDup == ansiGreen || !strings.Contains(outDup, "некорректные или дублирующиеся номера раундов") {
		t.Fatalf("duplicate round numbers must not render confident verdict: style=%q text=%q", styleDup, outDup)
	}
	mDone := makeValidAcceptanceMetrics(testDoneReqID, "done", t3)
	dDup.Metrics = &mDone
	if isSettledDoneAcceptance(dDup) {
		t.Fatal("duplicate review rounds must not be cached as settled done")
	}

	verifyDoneWithOpenClosingTurnAndStateMismatch(t, now, t1, t3, passedRound)
}

// Observable failure: when both fresh stats request and stats reviews report
// "done" with a gate-passed final revmux round while the coordinator's closing
// ACP turn is still open, coupling final revmux confirmation to !finalPending()
// falsely renders "запрос не завершён" and denies final review applicability.
// Coverage gap: TestRunnerRequestReportSettlingOpenTurnOnDoneAndReopen covers
// only ViewRequestReport, not ViewRequestAcceptance's final revmux verdict.
func verifyDoneWithOpenClosingTurnAndStateMismatch(t *testing.T, now time.Time, t1, t3 string, passedRound store.RequestReviewRoundMetrics) {
	t.Helper()

	mOpen := makeValidAcceptanceMetrics(testDoneReqID, "done", t3)
	mOpen.Cards[0].CompletedAt = strPtr(t1)
	mOpen.Live.Running = []store.LiveRunningItem{{
		ProjectID: testProjID, RequestID: testDoneReqID,
		Participant: domain.Coordinator, Role: domain.Coordinator,
		RequestState: "done", TurnPhase: "running",
	}}
	mOpen.Effort.Total.OpenTurns = 1
	mOpen.Reliability.OpenTurns = 1
	revOpen := makeValidAcceptanceReviews(testDoneReqID, "done", t3, true, []store.RequestReviewRoundMetrics{passedRound})
	revOpen.ACP.Totals.Effort.Total.OpenTurns = 1
	revOpen.ACP.Totals.Reliability.OpenTurns = 1

	dOpen := RequestAcceptanceDetail{
		RequestID: testDoneReqID, ProjectName: "Альфа", Loaded: true,
		Metrics: &mOpen, Reviews: &revOpen,
		CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
	}
	if !dOpen.finalPending() {
		t.Fatal("expected finalPending=true while closing coordinator ACP turn is open")
	}
	if isSettledDoneAcceptance(dOpen) {
		t.Fatal("must not cache done acceptance while closing coordinator ACP turn is open")
	}
	outOpen, styleOpen := formatFinalRevmuxOutcome(&dOpen, &revOpen, false, "")
	if styleOpen != ansiGreen || !strings.Contains(outOpen, "пройден (раунд 1 из 1, профиль hybrid-final, блок. замечаний: 0)") || strings.Contains(outOpen, "запрос не завершён") {
		t.Fatalf("coherent done with open closing ACP turn must confirm passed final revmux: style=%q text=%q", styleOpen, outOpen)
	}
	flatOpen := renderAcceptanceFlat(&dOpen, now)
	assertFlatContainsAll(t, "done-open-closing-turn", flatOpen, []string{
		"Итоговые данные ещё подтверждаются. Обновить вручную — r.",
		"Итоговый revmux: пройден (раунд 1 из 1, профиль hybrid-final, блок. замечаний: 0)",
		"автономная приёмка не подтверждена",
	})
	assertFlatForbidsAll(t, "done-open-closing-turn", flatOpen, []string{"запрос не завершён"})

	// Stale done snapshot must stay yellow (never green).
	dStale := dOpen
	dStale.MetricsStale = true
	if _, st := formatFinalRevmuxOutcome(&dStale, &revOpen, false, ""); st != ansiYellow {
		t.Fatalf("stale metrics on done must keep yellow style, got %q", st)
	}
	if _, st := formatFinalRevmuxOutcome(&dOpen, &revOpen, true, ""); st != ansiYellow {
		t.Fatalf("stale reviews on done must keep yellow style, got %q", st)
	}

	// State mismatch (stats reviews=done vs stats request=in_progress) must NOT confirm passed revmux.
	mMismatch := makeValidAcceptanceMetrics(testDoneReqID, "in_progress", t3)
	mMismatch.Cards[0].CompletedAt = strPtr(t1)
	dMismatch := dOpen
	dMismatch.Metrics = &mMismatch
	outMis, styleMis := formatFinalRevmuxOutcome(&dMismatch, &revOpen, false, "")
	if styleMis == ansiGreen || !strings.Contains(outMis, "расходятся по состоянию запроса") {
		t.Fatalf("state mismatch must not confirm passed revmux: style=%q text=%q", styleMis, outMis)
	}

	// Once closing ACP turn finishes, finalPending clears and acceptance settles for caching.
	mSettled := makeValidAcceptanceMetrics(testDoneReqID, "done", t3)
	mSettled.Cards[0].CompletedAt = strPtr(t1)
	revSettled := makeValidAcceptanceReviews(testDoneReqID, "done", t3, true, []store.RequestReviewRoundMetrics{passedRound})
	dSettled := RequestAcceptanceDetail{
		RequestID: testDoneReqID, ProjectName: "Альфа", Loaded: true,
		Metrics: &mSettled, Reviews: &revSettled,
		CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
	}
	if dSettled.finalPending() || !isSettledDoneAcceptance(dSettled) {
		t.Fatalf("settled done acceptance must clear finalPending and allow caching: pending=%v settled=%v",
			dSettled.finalPending(), isSettledDoneAcceptance(dSettled))
	}
	outSet, styleSet := formatFinalRevmuxOutcome(&dSettled, &revSettled, false, "")
	if styleSet != ansiGreen || !strings.Contains(outSet, "пройден (раунд 1 из 1, профиль hybrid-final, блок. замечаний: 0)") {
		t.Fatalf("settled done acceptance must confirm passed revmux: style=%q text=%q", styleSet, outSet)
	}

	verifyPreRoundOpenCardDoesNotInvalidatePassedRevmux(t, now, t1, t3, passedRound)
}

// Observable failure: when stats request was captured at t1 (before a passed
// revmux round at t2) with an open card and a partial refresh at t3 fails stats
// request (keeping MetricsStale=true) while stats reviews succeeds (done+passed),
// OR when both snapshots are in_progress with stats request captured at t1 < t2,
// formatPassedRevmuxOutcome falsely declared the newer passed round outdated
// ("раунд устарел (есть незавершённые карточки: 1)").
// Coverage gap: sibling subcases only tested a post-round open card (t3 > t2)
// and state mismatch with 0 open cards, not pre-round open cards under partial
// refresh failure or same-state in_progress chronology.
func verifyPreRoundOpenCardDoesNotInvalidatePassedRevmux(t *testing.T, now time.Time, t1, t3 string, passedRound store.RequestReviewRoundMetrics) {
	t.Helper()

	// 1. Partial refresh failure: prev at t1 has in_progress + 1 open card; at t3 stats request
	//    fails (merged as MetricsStale=true) while stats reviews returns fresh done + passed at t2.
	mT1Open := makeValidAcceptanceMetrics(testDoneReqID, "in_progress", t1)
	mT1Open.Flow.CardsBacklog.Total = 1
	mT1Open.Cards[0].State = "development"
	mT1Open.Cards[0].CompletedAt = nil
	prevAtT1 := &RequestAcceptanceDetail{
		RequestID: testDoneReqID, ProjectName: "Альфа", Loaded: true,
		Metrics: &mT1Open, CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
	}
	revFreshDone := makeValidAcceptanceReviews(testDoneReqID, "done", t3, true, []store.RequestReviewRoundMetrics{passedRound})
	mergedPartial := mergeRequestAcceptanceFrame(prevAtT1, RequestAcceptanceDetail{
		RequestID: testDoneReqID, Loaded: true,
		MetricsError: "Не удалось загрузить данные с arteld",
		Reviews:      &revFreshDone,
	})
	if !mergedPartial.MetricsStale {
		t.Fatal("expected MetricsStale=true after partial stats request refresh failure")
	}
	outPartial, stylePartial := formatFinalRevmuxOutcome(mergedPartial, mergedPartial.Reviews, mergedPartial.ReviewsStale, "")
	if stylePartial == ansiGreen || !strings.Contains(outPartial, "расходятся по состоянию запроса") {
		t.Fatalf("partial refresh mismatch with pre-round open card must report state mismatch: style=%q text=%q", stylePartial, outPartial)
	}
	assertFlatForbidsAll(t, "partial-refresh-pre-round-open-card", outPartial, []string{"раунд устарел", "есть незавершённые карточки"})
	flatPartial := renderAcceptanceFlat(mergedPartial, now)
	assertFlatForbidsAll(t, "partial-refresh-rendered", flatPartial, []string{"раунд устарел"})
	assertFlatContainsAll(t, "partial-refresh-rendered", flatPartial, []string{"расходятся по состоянию запроса"})

	// 2. Same state (in_progress in both) with stats request AsOf=t1 < round CreatedAt=t2
	//    and 1 open card at t1: must report unconfirmed chronology, never proven outdatedness.
	revInProg := makeValidAcceptanceReviews(testDoneReqID, "in_progress", t3, true, []store.RequestReviewRoundMetrics{passedRound})
	dSameStatePreRound := &RequestAcceptanceDetail{
		RequestID: testDoneReqID, ProjectName: "Альфа", Loaded: true,
		Metrics: &mT1Open, MetricsStale: true, MetricsError: "ошибка сети",
		Reviews: &revInProg, CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
	}
	outSame, styleSame := formatFinalRevmuxOutcome(dSameStatePreRound, &revInProg, false, "")
	if styleSame == ansiGreen || !strings.Contains(outSame, "актуальность не подтверждена") || !strings.Contains(outSame, "снят не позже запуска раунда") {
		t.Fatalf("same-state in_progress with pre-round metrics must report unconfirmed chronology: style=%q text=%q", styleSame, outSame)
	}
	assertFlatForbidsAll(t, "same-state-pre-round-open-card", outSame, []string{"раунд устарел", "есть незавершённые карточки"})

	// 3. Same state (in_progress) with open card and missing stats request timestamp -> uncertainty, not outdated.
	mNoAsOf := mT1Open
	mNoAsOf.Window.AsOf = ""
	dNoAsOf := *dSameStatePreRound
	dNoAsOf.Metrics = &mNoAsOf
	outNoAsOf, styleNoAsOf := formatFinalRevmuxOutcome(&dNoAsOf, &revInProg, false, "")
	if styleNoAsOf == ansiGreen || !strings.Contains(outNoAsOf, "актуальность не подтверждена") {
		t.Fatalf("unknown chronology with open card must report uncertainty: style=%q text=%q", styleNoAsOf, outNoAsOf)
	}
	assertFlatForbidsAll(t, "unknown-chronology-open-card", outNoAsOf, []string{"раунд устарел", "есть незавершённые карточки"})
}

// TestRequestAcceptanceNarrowScreenSanitizationAndRedaction protects against the
// observable failure where a narrow terminal (40 or 58 cols) clips or overflows
// lines containing a 40/64-char external_completion SHA, loses simultaneous
// blocker + external_completion text, or leaks raw ANSI/OSC/BiDi escapes or the
// owner bearer token.
//
// Coverage gap: existing narrow-screen tests do not render ViewRequestAcceptance
// or a full external_completion SHA alongside an active blocker.
func TestRequestAcceptanceNarrowScreenSanitizationAndRedaction(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 40, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	sha64 := strings.Repeat("deadbeef", 8)

	m := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", asOf)
	m.Live.Counts.BlockedAssignments = 1
	m.Live.Blocked = []store.LiveBlockedItem{{
		ProjectID: testProjID, RequestID: testLiveReqID,
		Participant: domain.Coordinator, Role: domain.Coordinator,
		RequestState: "in_progress",
		BlockedSince: strPtr(asOf),
		ElapsedMS:    ptrInt64(90_000),
		Blocker:      store.LiveBlocker{Kind: "review_failed", StopReason: strPtr("secret " + testSecretToken)},
	}}
	m.ExternalCompletion = &domain.ExternalCompletion{
		RequestID: testLiveReqID,
		Claimed: domain.ExternalCompletionClaimed{
			Revision:         sha64,
			AssistanceSource: domain.ExternalAssistanceInitiatorAgent,
		},
		Observed: domain.ExternalCompletionObserved{
			RecordedAt:           asOf,
			RecordedByCredential: domain.RequestOwner,
		},
	}
	rev := makeValidAcceptanceReviews(testLiveReqID, "in_progress", asOf, true, []store.RequestReviewRoundMetrics{{
		ReviewID:    "77777777-7777-4777-8777-777777777777",
		Round:       1,
		Cycle:       1,
		Profile:     "hybrid\x1b]0;PWN\x07",
		State:       domain.RequestReviewFailed,
		GatePassed:  ptrBool(false),
		GatingCount: ptrInt(1),
		Revmux:      domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
	}})

	s := NewState("http://127.0.0.1:7331")
	s.Secret = testSecretToken
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequestAcceptance,
		Acceptance: &RequestAcceptanceDetail{
			RequestID:         testLiveReqID,
			ProjectName:       "Проект\x1b[31m " + testSecretToken,
			RequestGoal:       "Цель\u202e с токеном " + testSecretToken,
			Loaded:            true,
			Metrics:           &m,
			Reviews:           &rev,
			CardsLoaded:       true,
			TransitionsLoaded: true,
			DecisionsLoaded:   true,
		},
	})

	for _, width := range []int{40, 58, 80} {
		lines := RenderPlainLines(s, width, 120, now)
		for i, line := range lines {
			if w := DisplayWidth(line); w > width {
				t.Errorf("width=%d line %d exceeded width (%d): %q", width, i, w, line)
			}
		}
		joined := strings.Join(lines, "\n")
		if strings.Contains(joined, testSecretToken) {
			t.Fatalf("width=%d leaked owner bearer token:\n%s", width, joined)
		}
		if strings.Contains(joined, "\x1b") || strings.Contains(joined, "\u202e") {
			t.Fatalf("width=%d leaked escape or BiDi control sequence:\n%s", width, joined)
		}
		// Remove whitespace/linebreaks to confirm the full 64-char SHA wrapped cleanly without truncation.
		compact := strings.ReplaceAll(strings.Join(strings.Fields(joined), ""), "\n", "")
		if !strings.Contains(compact, sha64) {
			t.Fatalf("width=%d truncated 64-char external_completion SHA:\n%s", width, joined)
		}
		flat := strings.Join(strings.Fields(joined), " ")
		for _, want := range []string{"Запрос заблокирован в Artel", "external_completion", "initiator_agent"} {
			if !strings.Contains(flat, want) {
				t.Errorf("width=%d missing %q:\n%s", width, want, joined)
			}
		}
	}
}

type acceptanceRunnerFixture struct {
	liveReqState    atomic.Value
	hasExtComp      atomic.Bool
	closingTurnOpen atomic.Bool
	reqStatsHits    atomic.Int32
	revStatsHits    atomic.Int32
	cardsHits       atomic.Int32
	transHits       atomic.Int32
	decHits         atomic.Int32
	sha40           string
	asOf            string
}

func newAcceptanceRunnerServer(t *testing.T, f *acceptanceRunnerFixture) *httptest.Server {
	return localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		st := f.liveReqState.Load().(string)
		switch r.URL.Path {
		case "/v1/overview":
			openReqs := []store.OverviewOpenRequest{}
			doneReqs := []store.OverviewDoneRequest{}
			if st == "done" {
				doneReqs = []store.OverviewDoneRequest{{ID: testLiveReqID, ProjectID: testProjID, Goal: "Проверка приёмки", CreatedAt: f.asOf}}
			} else {
				openReqs = []store.OverviewOpenRequest{{
					ID: testLiveReqID, ProjectID: testProjID, Goal: "Проверка приёмки", State: "in_progress",
					ReviewRequired: true, ActiveBlockers: 1, CreatedAt: f.asOf,
				}}
			}
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:           f.asOf,
				Projects:       []store.OverviewProject{{ID: testProjID, Name: "Альфа", ReviewMode: domain.ReviewModeRevmux, HasRequests: true}},
				OpenRequests:   openReqs,
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests:   doneReqs,
				OpenQuestions:  []store.OverviewQuestion{},
				Blockers:       []store.OverviewBlocker{},
			})
		case "/acp/v1/events":
			_ = json.NewEncoder(w).Encode(map[string]any{"instance_id": "inst-1", "items": []any{}, "next_after": 0})
		case "/acp/v1/stream":
			<-r.Context().Done()
		case "/acp/v1/requests/" + testLiveReqID:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: testLiveReqID, ProjectID: testProjID, Goal: "Проверка приёмки", State: st, ReviewRequired: true, CreatedAt: f.asOf,
			})
		case "/acp/v1/requests/" + testLiveReqID + "/cards":
			f.cardsHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":      []domain.RequestCard{{ID: testAccCardID, RequestID: testLiveReqID, Title: "Ядро", State: "done"}},
				"next_after": 0,
			})
		case "/acp/v1/requests/" + testLiveReqID + "/cards/" + testAccCardID + "/transitions":
			f.transHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.CardTransition{}, "next_after": 0})
		case "/acp/v1/requests/" + testLiveReqID + "/decisions":
			f.decHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestDecision{}, "next_after": 0})
		case "/acp/v1/requests/" + testLiveReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestReview{}, "next_after": 0})
		case "/acp/v1/requests/" + testLiveReqID + "/channel":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.ChannelMessage{}, "next_after": 0})
		case "/v1/stats/requests/" + testLiveReqID:
			f.reqStatsHits.Add(1)
			m := makeValidAcceptanceMetrics(testLiveReqID, st, f.asOf)
			if st != "done" {
				m.Live.Counts.BlockedAssignments = 1
				m.Live.Blocked = []store.LiveBlockedItem{{
					ProjectID: testProjID, RequestID: testLiveReqID,
					Participant: domain.Coordinator, Role: domain.Coordinator,
					RequestState: "in_progress", Blocker: store.LiveBlocker{Kind: "review_failed"},
				}}
			} else if f.closingTurnOpen.Load() {
				m.Live.Running = []store.LiveRunningItem{{
					ProjectID: testProjID, RequestID: testLiveReqID,
					Participant: domain.Coordinator, Role: domain.Coordinator,
					RequestState: "done", TurnPhase: "running",
				}}
				m.Effort.Total.OpenTurns = 1
				m.Reliability.OpenTurns = 1
			}
			if f.hasExtComp.Load() {
				m.ExternalCompletion = &domain.ExternalCompletion{
					RequestID: testLiveReqID,
					Claimed:   domain.ExternalCompletionClaimed{Revision: f.sha40, AssistanceSource: domain.ExternalAssistanceHuman},
					Observed:  domain.ExternalCompletionObserved{RecordedAt: f.asOf, RecordedByCredential: domain.RequestOwner},
				}
			}
			_ = json.NewEncoder(w).Encode(m)
		case "/v1/stats/requests/" + testLiveReqID + "/reviews":
			f.revStatsHits.Add(1)
			rev := makeValidAcceptanceReviews(testLiveReqID, st, f.asOf, true, []store.RequestReviewRoundMetrics{{
				ReviewID: "88888888-8888-4888-8888-888888888888", Round: 1, Cycle: 1, Profile: "hybrid",
				State: domain.RequestReviewPassed, GatePassed: ptrBool(true), GatingCount: ptrInt(0),
				Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
			}})
			if st == "done" && f.closingTurnOpen.Load() {
				rev.ACP.Totals.Effort.Total.OpenTurns = 1
				rev.ACP.Totals.Reliability.OpenTurns = 1
			}
			_ = json.NewEncoder(w).Encode(rev)
		default:
			http.NotFound(w, r)
		}
	}))
}

func waitAcceptanceScreen(t *testing.T, screen *fakeScreen, label string, pred func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pred(screen.lastFrame()) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; last frame:\n%s", label, screen.lastFrame())
}

func verifyAcceptanceDoneOpenClosingTurn(t *testing.T, f *acceptanceRunnerFixture, screen *fakeScreen) {
	t.Helper()
	// First transition to done while coordinator's closing ACP turn is still open:
	// final revmux verdict must already show confirmed "пройден" (never "запрос не завершён"),
	// while the settling warning stays visible and live polling continues until OpenTurns reaches 0.
	f.hasExtComp.Store(false)
	f.closingTurnOpen.Store(true)
	f.liveReqState.Store("done")
	waitAcceptanceScreen(t, screen, "done acceptance with open closing ACP turn", func(fr string) bool {
		return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") &&
			strings.Contains(fr, "Состояние в Artel: завершён") &&
			strings.Contains(fr, "Итоговый revmux: пройден (раунд 1 из 1, профиль hybrid, блок. замечаний: 0)") &&
			strings.Contains(fr, "Итоговые данные ещё подтверждаются") &&
			!strings.Contains(fr, "запрос не завершён")
	})
	reqDuringOpen := f.reqStatsHits.Load()
	revDuringOpen := f.revStatsHits.Load()
	time.Sleep(180 * time.Millisecond)
	if f.reqStatsHits.Load() <= reqDuringOpen || f.revStatsHits.Load() <= revDuringOpen {
		t.Fatalf("done acceptance with open closing ACP turn must keep polling until settled: req %d->%d rev %d->%d",
			reqDuringOpen, f.reqStatsHits.Load(), revDuringOpen, f.revStatsHits.Load())
	}
	f.closingTurnOpen.Store(false)
	waitAcceptanceScreen(t, screen, "settled done acceptance without external_completion", func(fr string) bool {
		return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") &&
			strings.Contains(fr, "Состояние в Artel: завершён") &&
			strings.Contains(fr, "Итоговый revmux: пройден (раунд 1 из 1, профиль hybrid, блок. замечаний: 0)") &&
			!strings.Contains(fr, "Итоговые данные ещё подтверждаются") &&
			strings.Contains(fr, "Статус записи: не зарегистрирована")
	})
}

func verifyAcceptanceSettledCacheAndManualRefresh(t *testing.T, f *acceptanceRunnerFixture, screen *fakeScreen, keys chan<- Key) {
	t.Helper()
	verifyAcceptanceDoneOpenClosingTurn(t, f, screen)
	time.Sleep(80 * time.Millisecond)
	settledReq := f.reqStatsHits.Load()
	settledRev := f.revStatsHits.Load()
	settledCards := f.cardsHits.Load()
	time.Sleep(180 * time.Millisecond)
	if f.reqStatsHits.Load() != settledReq || f.revStatsHits.Load() != settledRev || f.cardsHits.Load() != settledCards {
		t.Fatalf("settled done acceptance view must stop live polling: req %d->%d rev %d->%d cards %d->%d",
			settledReq, f.reqStatsHits.Load(), settledRev, f.revStatsHits.Load(), settledCards, f.cardsHits.Load())
	}

	// Esc to ViewRequestReport (let ViewRequestReport settle on done and cache itself).
	keys <- Key{Code: KeyEsc}
	waitAcceptanceScreen(t, screen, "back to ViewRequestReport settled done", func(fr string) bool {
		return strings.Contains(fr, "ВРЕМЯ И РЕВЬЮ") && strings.Contains(fr, "завершён")
	})
	time.Sleep(80 * time.Millisecond)

	// Record first external_completion AFTER done and caching!
	// Reopening via 'p' WITHOUT pressing 'r' must bypass stale caches for stats request,
	// display SHA/source/recorded_at, and reuse settled reviews & card history (0 extra rev/cards hits).
	f.hasExtComp.Store(true)
	beforeReq, beforeRev, beforeCards := f.reqStatsHits.Load(), f.revStatsHits.Load(), f.cardsHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'p'}
	waitAcceptanceScreen(t, screen, "reopen shows external_completion recorded after done without r", func(fr string) bool {
		return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") &&
			strings.Contains(fr, f.sha40) &&
			strings.Contains(fr, "человек (заявлено, human)") &&
			strings.Contains(fr, f.asOf)
	})
	time.Sleep(80 * time.Millisecond)
	if f.reqStatsHits.Load() <= beforeReq {
		t.Fatalf("reopening done acceptance without external_completion must re-read stats request: %d->%d", beforeReq, f.reqStatsHits.Load())
	}
	if f.revStatsHits.Load() != beforeRev || f.cardsHits.Load() != beforeCards {
		t.Fatalf("reopening done acceptance must reuse settled reviews & history: rev %d->%d cards %d->%d",
			beforeRev, f.revStatsHits.Load(), beforeCards, f.cardsHits.Load())
	}

	// Now that immutable external_completion IS cached, reopening again serves from cache (0 extra hits).
	keys <- Key{Code: KeyEsc}
	waitAcceptanceScreen(t, screen, "back to ViewRequestReport second time", func(fr string) bool { return strings.Contains(fr, "ВРЕМЯ И РЕВЬЮ") })
	time.Sleep(60 * time.Millisecond)
	cachedReq, cachedRev, cachedCards := f.reqStatsHits.Load(), f.revStatsHits.Load(), f.cardsHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'p'}
	waitAcceptanceScreen(t, screen, "reopened immutable cached acceptance", func(fr string) bool {
		return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") && strings.Contains(fr, f.sha40)
	})
	time.Sleep(100 * time.Millisecond)
	if f.reqStatsHits.Load() != cachedReq || f.revStatsHits.Load() != cachedRev || f.cardsHits.Load() != cachedCards {
		t.Fatalf("reopening done acceptance with immutable external_completion must reuse cache: req %d->%d rev %d->%d cards %d->%d",
			cachedReq, f.reqStatsHits.Load(), cachedRev, f.revStatsHits.Load(), cachedCards, f.cardsHits.Load())
	}

	keys <- Key{Code: KeyRune, Rune: 'r'}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if f.reqStatsHits.Load() > cachedReq && f.revStatsHits.Load() > cachedRev {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("manual 'r' failed to invalidate acceptance cache: req %d->%d rev %d->%d",
		cachedReq, f.reqStatsHits.Load(), cachedRev, f.revStatsHits.Load())
}

// TestRequestAcceptanceRunnerLivePollPauseBehindHelpAndCacheInvalidation
// protects against the observable failures where:
//   - overview polling triggers per-row stats/history requests when ViewRequestAcceptance is closed;
//   - an unfinished blocked request fails to refresh live to show a newly recorded external_completion;
//   - live polling fails to pause when '?' help is open;
//   - a settled done request is not cached on reopen or fails to invalidate cache on manual 'r'.
//
// Coverage gap: existing runner tests do not exercise ViewRequestAcceptance
// scheduling, cache reuse/invalidation, or conditional history calls.
func TestRequestAcceptanceRunnerLivePollPauseBehindHelpAndCacheInvalidation(t *testing.T) {
	f := &acceptanceRunnerFixture{
		sha40: strings.Repeat("c", 40),
		asOf:  time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
	}
	f.liveReqState.Store("in_progress")
	srv := newAcceptanceRunnerServer(t, f)
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &fakeScreen{w: 120, h: 45}
	keys := make(chan Key, 32)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval:    35 * time.Millisecond,
			MetricsRetryDelay:  35 * time.Millisecond,
			ReportLiveInterval: 70 * time.Millisecond,
		})
	}()

	waitAcceptanceScreen(t, screen, "main overview", func(fr string) bool { return strings.Contains(fr, "Проверка приёмки") })
	time.Sleep(90 * time.Millisecond)
	if f.reqStatsHits.Load() != 0 || f.revStatsHits.Load() != 0 || f.cardsHits.Load() != 0 || f.transHits.Load() != 0 || f.decHits.Load() != 0 {
		t.Fatalf("overview must not query per-row stats/history: req=%d rev=%d cards=%d trans=%d dec=%d",
			f.reqStatsHits.Load(), f.revStatsHits.Load(), f.cardsHits.Load(), f.transHits.Load(), f.decHits.Load())
	}

	keys <- Key{Code: KeyEnter}
	waitAcceptanceScreen(t, screen, "ViewRequest", func(fr string) bool { return strings.Contains(fr, "ДЕТАЛИ ЗАПРОСА") })
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitAcceptanceScreen(t, screen, "ViewRequestReport", func(fr string) bool { return strings.Contains(fr, "ВРЕМЯ И РЕВЬЮ") })
	decBeforeAcc := f.decHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'p'}
	waitAcceptanceScreen(t, screen, "ViewRequestAcceptance blocked", func(fr string) bool {
		return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") && strings.Contains(fr, "Запрос заблокирован в Artel")
	})
	if f.transHits.Load() != 0 || f.decHits.Load() != decBeforeAcc {
		t.Fatalf("expected 0 transitions/decisions calls from acceptance view when none exist, got trans=%d dec=%d (before=%d)",
			f.transHits.Load(), f.decHits.Load(), decBeforeAcc)
	}

	f.hasExtComp.Store(true)
	waitAcceptanceScreen(t, screen, "live external_completion alongside blocker", func(fr string) bool {
		return strings.Contains(fr, "Запрос заблокирован в Artel") && strings.Contains(fr, f.sha40)
	})

	keys <- Key{Code: KeyRune, Rune: '?'}
	waitAcceptanceScreen(t, screen, "ViewHelp", func(fr string) bool { return strings.Contains(fr, "СПРАВКА ПО УПРАВЛЕНИЮ") })
	time.Sleep(40 * time.Millisecond)
	hitsUnderHelp := f.reqStatsHits.Load()
	time.Sleep(180 * time.Millisecond)
	if delta := f.reqStatsHits.Load() - hitsUnderHelp; delta > 1 {
		t.Fatalf("live polling must pause behind '?' help: extra stats hits=%d", delta)
	}
	keys <- Key{Code: KeyEsc}
	waitAcceptanceScreen(t, screen, "back from help", func(fr string) bool { return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") })

	verifyAcceptanceSettledCacheAndManualRefresh(t, f, screen, keys)

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

type acceptanceRetryFixture struct {
	failMetrics   atomic.Bool
	failDecisions atomic.Bool
	reqStatsHits  atomic.Int32
	cardsHits     atomic.Int32
	transHits     atomic.Int32
	decHits       atomic.Int32
	asOf          string
}

func newAcceptanceRetryServer(t *testing.T, f *acceptanceRetryFixture) *httptest.Server {
	return localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/overview":
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:           f.asOf,
				Projects:       []store.OverviewProject{{ID: testProjID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true}},
				OpenRequests:   []store.OverviewOpenRequest{{ID: testLiveReqID, ProjectID: testProjID, Goal: "Проверка истории при r", State: "in_progress", CreatedAt: f.asOf}},
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests:   []store.OverviewDoneRequest{},
				OpenQuestions:  []store.OverviewQuestion{},
				Blockers:       []store.OverviewBlocker{},
			})
		case "/acp/v1/events":
			_ = json.NewEncoder(w).Encode(map[string]any{"instance_id": "inst-2", "items": []any{}, "next_after": 0})
		case "/acp/v1/stream":
			<-r.Context().Done()
		case "/acp/v1/requests/" + testLiveReqID:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: testLiveReqID, ProjectID: testProjID, Goal: "Проверка истории при r", State: "in_progress", CreatedAt: f.asOf,
			})
		case "/acp/v1/requests/" + testLiveReqID + "/cards":
			f.cardsHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":      []domain.RequestCard{{ID: testAccCardID, RequestID: testLiveReqID, Title: "Переоткрытая карточка", State: "development"}},
				"next_after": 0,
			})
		case "/acp/v1/requests/" + testLiveReqID + "/cards/" + testAccCardID + "/transitions":
			f.transHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.CardTransition{{
					RequestID: testLiveReqID, CardID: testAccCardID, From: "done", To: "development",
					Version: 3, Author: domain.Coordinator, CreatedAt: f.asOf,
				}},
				"next_after": 0,
			})
		case "/acp/v1/requests/" + testLiveReqID + "/decisions":
			f.decHits.Add(1)
			if f.failDecisions.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.RequestDecision{{
					ID: "12345678-1234-4123-8123-123456789012", RequestID: testLiveReqID,
					Author: domain.Coordinator, Scope: "Релиз", Question: "Подтвердить?",
					Options: []string{"Да"}, Choice: "Да", CreatedAt: f.asOf, AnsweredAt: f.asOf,
				}},
				"next_after": 0,
			})
		case "/acp/v1/requests/" + testLiveReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestReview{}, "next_after": 0})
		case "/acp/v1/requests/" + testLiveReqID + "/channel":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.ChannelMessage{}, "next_after": 0})
		case "/v1/stats/requests/" + testLiveReqID:
			f.reqStatsHits.Add(1)
			if f.failMetrics.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			m := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", f.asOf)
			m.Quality.ReworkReturns = 1
			m.Cards[0].State = "development"
			m.Cards[0].Quality.ReworkReturns = 1
			m.Cards[0].Quality.LifetimeReworkReturns = 1
			m.Autonomy.OwnerDecisionsAsked = 1
			m.Autonomy.OwnerDecisionsAnswered = 1
			_ = json.NewEncoder(w).Encode(m)
		case "/v1/stats/requests/" + testLiveReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(makeValidAcceptanceReviews(testLiveReqID, "in_progress", f.asOf, false, nil))
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestRequestAcceptanceManualRefreshFailurePreservesHistoryAndCapsRetries
// protects against the observable failures where:
//   - pressing manual 'r' when stats request fails wipes previously loaded
//     decisions, card reopens, and loaded flags, or triggers dependent history
//     polls against stale metrics on subsequent overview ticks;
//   - live stats request polling bypasses the independent 3-attempt retry limit
//     for failing history endpoints on unchanged request state.
//
// Coverage gap: existing acceptance runner tests did not fail stats request on
// manual 'r' with loaded decisions/reopens or fail history during live polls.
func TestRequestAcceptanceManualRefreshFailurePreservesHistoryAndCapsRetries(t *testing.T) {
	f := &acceptanceRetryFixture{asOf: time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)}
	srv := newAcceptanceRetryServer(t, f)
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &fakeScreen{w: 140, h: 60}
	keys := make(chan Key, 32)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval:    30 * time.Millisecond,
			MetricsRetryDelay:  120 * time.Millisecond,
			ReportLiveInterval: 45 * time.Millisecond,
		})
	}()

	waitAcceptanceScreen(t, screen, "overview", func(fr string) bool { return strings.Contains(fr, "Проверка истории при r") })
	keys <- Key{Code: KeyEnter}
	waitAcceptanceScreen(t, screen, "ViewRequest", func(fr string) bool { return strings.Contains(fr, "ДЕТАЛИ ЗАПРОСА") })
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitAcceptanceScreen(t, screen, "ViewRequestReport", func(fr string) bool { return strings.Contains(fr, "ВРЕМЯ И РЕВЬЮ") })
	keys <- Key{Code: KeyRune, Rune: 'p'}
	waitAcceptanceScreen(t, screen, "acceptance loaded with decisions and reopens", func(fr string) bool {
		return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") &&
			strings.Contains(fr, "Переоткрытия (из «готова»): 1") &&
			strings.Contains(fr, "Релиз: Подтвердить?")
	})

	// 1. Fail stats request and press manual 'r' -> prior decisions and reopens MUST stay visible
	//    with stale warning, and subsequent overview ticks MUST NOT poll dependent history while metrics are stale.
	f.failMetrics.Store(true)
	cardsBeforeR, transBeforeR, decBeforeR := f.cardsHits.Load(), f.transHits.Load(), f.decHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitAcceptanceScreen(t, screen, "stale banner after failed manual r preserving history", func(fr string) bool {
		return strings.Contains(fr, "Не удалось обновить данные запроса (stats request)") &&
			strings.Contains(fr, "Переоткрытия (из «готова»): 1") &&
			strings.Contains(fr, "Релиз: Подтвердить?")
	})
	// Wait across multiple overview ticks (refresh=30ms) while stats request is failing/backing off:
	// dependent history endpoints MUST NOT be polled against stale metrics.
	time.Sleep(110 * time.Millisecond)
	if f.cardsHits.Load() != cardsBeforeR || f.transHits.Load() != transBeforeR || f.decHits.Load() != decBeforeR {
		t.Fatalf("dependent history must not be polled while stats request is stale/failing: cards %d->%d trans %d->%d dec %d->%d",
			cardsBeforeR, f.cardsHits.Load(), transBeforeR, f.transHits.Load(), decBeforeR, f.decHits.Load())
	}

	// 2. Recover stats request, fail /decisions, press 'r' to reset retry budget ->
	//    live metrics polling (45ms) MUST NOT bypass history's 3-attempt error cap (120ms -> 360ms).
	f.failMetrics.Store(false)
	f.failDecisions.Store(true)
	decBeforeCap := f.decHits.Load()
	reqBeforeCap := f.reqStatsHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitAcceptanceScreen(t, screen, "recovered metrics with failed decisions", func(fr string) bool {
		return strings.Contains(fr, "Не удалось обновить список решений") &&
			!strings.Contains(fr, "Не удалось обновить данные запроса (stats request)")
	})
	// Wait for multiple live metrics polls (45ms cadence -> >5 metrics polls in 350ms),
	// while history backoff (120ms then 360ms) caps decision attempts at <=2 within 350ms (<=3 total).
	time.Sleep(350 * time.Millisecond)
	if f.reqStatsHits.Load() < reqBeforeCap+3 {
		t.Fatalf("expected live metrics polling to continue during history failure: req %d->%d", reqBeforeCap, f.reqStatsHits.Load())
	}
	if deltaDec := f.decHits.Load() - decBeforeCap; deltaDec > maxAutoMetricsRetries {
		t.Fatalf("live metrics polling bypassed history 3-attempt retry cap: decision hits=%d (max %d)", deltaDec, maxAutoMetricsRetries)
	}

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

func renderAcceptanceFlat(d *RequestAcceptanceDetail, now time.Time) string {
	s := NewState("http://127.0.0.1:7331")
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{Kind: ViewRequestAcceptance, Acceptance: d})
	lines := RenderPlainLines(s, 140, 120, now)
	return strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")
}

func makeCoordStalledAt1900Metrics(asOf string) store.RequestMetricsReport {
	m := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", asOf)
	m.Live.Counts.BlockedAssignments = 1
	m.Live.Blocked = []store.LiveBlockedItem{{
		ProjectID: testProjID, RequestID: testLiveReqID,
		Participant: domain.Coordinator, Role: domain.Coordinator,
		RequestState: "in_progress",
		BlockedSince: strPtr("2026-12-15T19:00:00Z"),
		ElapsedMS:    ptrInt64(12 * 60 * 1000),
		Blocker: store.LiveBlocker{
			Kind:       "stalled",
			Outcome:    strPtr("stalled"),
			TurnPhase:  strPtr("running"),
			StopReason: strPtr("old acp stall"),
		},
	}}
	return m
}

func makeRound5FailedAt1910Reviews(asOf, revID string) store.RequestReviewsMetricsReport {
	rounds := make([]store.RequestReviewRoundMetrics, 0, 5)
	for i := 1; i <= 4; i++ {
		rounds = append(rounds, store.RequestReviewRoundMetrics{
			ReviewID: fmt.Sprintf("44444444-4444-4444-8444-44444444440%d", i), Round: i, Cycle: 1, Profile: "hybrid",
			State: domain.RequestReviewFailed, GatePassed: ptrBool(false), GatingCount: ptrInt(1),
			CreatedAt: "2026-12-15T18:50:00Z", FinishedAt: strPtr("2026-12-15T18:55:00Z"),
			Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
		})
	}
	rounds = append(rounds, store.RequestReviewRoundMetrics{
		ReviewID: revID, Round: 5, Cycle: 1, Profile: "hybrid-final",
		State: domain.RequestReviewFailed, GatePassed: ptrBool(false), GatingCount: ptrInt(2),
		CreatedAt: "2026-12-15T19:09:00Z", FinishedAt: strPtr("2026-12-15T19:10:00Z"),
		Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
	})
	return makeValidAcceptanceReviews(testLiveReqID, "in_progress", asOf, true, rounds)
}

func assertFlatContainsAll(t *testing.T, label, flat string, wants []string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(flat, want) {
			t.Fatalf("%s missing %q in:\n%s", label, want, flat)
		}
	}
}

func assertFlatForbidsAll(t *testing.T, label, flat string, forbids []string) {
	t.Helper()
	for _, forbid := range forbids {
		if strings.Contains(flat, forbid) {
			t.Fatalf("%s leaked forbidden %q in:\n%s", label, forbid, flat)
		}
	}
}

func checkAcceptanceReviewSupersedesOlderACP(t *testing.T, now time.Time, asOf, revID string, failReviewHistory bool) {
	t.Helper()
	var reviewListHits atomic.Int32
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/stats/requests/" + testLiveReqID:
			_ = json.NewEncoder(w).Encode(makeCoordStalledAt1900Metrics(asOf))
		case "/v1/stats/requests/" + testLiveReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(makeRound5FailedAt1910Reviews(asOf, revID))
		case "/acp/v1/requests/" + testLiveReqID + "/cards":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestCard{}, "next_after": 0})
		case "/acp/v1/requests/" + testLiveReqID + "/reviews":
			reviewListHits.Add(1)
			if failReviewHistory {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.RequestReview{{
					ID: revID, RequestID: testLiveReqID, Round: 5, Profile: "hybrid-final",
					State: domain.RequestReviewFailed, StopReason: "max review rounds reached",
					CreatedAt: "2026-12-15T19:09:00Z", FinishedAt: "2026-12-15T19:10:00Z",
				}},
				"next_after": 0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	det := c.FetchRequestAcceptance(context.Background(), testLiveReqID, "Альфа", "Проверка блокировки ревью")
	if reviewListHits.Load() != 1 {
		t.Fatalf("expected 1 bounded /reviews read for blocked coordinator, got %d", reviewListHits.Load())
	}
	flat := renderAcceptanceFlat(&det, now)
	staleForbids := []string{"агент завис без прогресса", "исход=stalled", "фаза=running", "old acp stall", "19:00:00Z", "длительность 12м"}
	if failReviewHistory {
		assertFlatContainsAll(t, "stats-reviews-only", flat, []string{
			"Блокировка [коорд] ревью: блокирующие замечания или лимит раундов (раунд 5, профиль hybrid-final) · длительность 2м 00с · с 2026-12-15T19:10:00Z",
		})
		assertFlatForbidsAll(t, "stats-reviews-only", flat, append(staleForbids, "остановка="))
		return
	}
	if det.MetricsError != "" || det.ReviewsError != "" || det.LatestReviewError != "" {
		t.Fatalf("unexpected fetch errors: %+v", det)
	}
	assertFlatContainsAll(t, "review-with-history", flat, []string{
		"Блокировка [коорд] ревью: блокирующие замечания или лимит раундов (раунд 5, профиль hybrid-final, остановка=max review rounds reached) · длительность 2м 00с · с 2026-12-15T19:10:00Z",
	})
	assertFlatForbidsAll(t, "review-with-history", flat, staleForbids)
}

func checkAcceptanceReverseOrderAndDevelopers(t *testing.T, now time.Time, asOf, revID string) {
	t.Helper()
	dev1 := "55555555-5555-4555-8555-555555555555"
	dev2 := "66666666-6666-4666-8666-666666666666"

	t.Run("reverse_order_newer_coordinator_acp_kept", func(t *testing.T) {
		m := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", asOf)
		m.Live.Counts.BlockedAssignments = 1
		m.Live.Blocked = []store.LiveBlockedItem{{
			ProjectID: testProjID, RequestID: testLiveReqID,
			Participant: domain.Coordinator, Role: domain.Coordinator,
			RequestState: "in_progress",
			BlockedSince: strPtr("2026-12-15T19:05:00Z"),
			ElapsedMS:    ptrInt64(7 * 60 * 1000),
			Blocker:      store.LiveBlocker{Kind: "timeout", Outcome: strPtr("timeout"), TurnPhase: strPtr("running")},
		}}
		rev := makeValidAcceptanceReviews(testLiveReqID, "in_progress", asOf, true, []store.RequestReviewRoundMetrics{{
			ReviewID: revID, Round: 1, Cycle: 1, Profile: "hybrid",
			State: domain.RequestReviewDegraded, CreatedAt: "2026-12-15T18:59:00Z", FinishedAt: strPtr("2026-12-15T19:00:00Z"),
			Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
		}})
		det := &RequestAcceptanceDetail{
			RequestID: testLiveReqID, ProjectName: "Альфа", Loaded: true,
			Metrics: &m, Reviews: &rev, LatestReviewLoaded: true,
			LatestReview: &domain.RequestReview{
				ID: revID, RequestID: testLiveReqID, Round: 1, Profile: "hybrid",
				State: domain.RequestReviewDegraded, CreatedAt: "2026-12-15T18:59:00Z", FinishedAt: "2026-12-15T19:00:00Z",
			},
			CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
		}
		flat := renderAcceptanceFlat(det, now)
		assertFlatContainsAll(t, "reverse-order", flat, []string{
			"Блокировка [коорд] таймаут хода агента (исход=timeout, фаза=running) · длительность 7м 00с · с 2026-12-15T19:05:00Z",
		})
		assertFlatForbidsAll(t, "reverse-order", flat, []string{"Блокировка [коорд] ревью:"})
	})

	t.Run("developer_blockers_unaffected_by_newer_review_and_skip_reviews_history", func(t *testing.T) {
		var reviewListHits atomic.Int32
		m := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", asOf)
		m.Live.Counts.BlockedAssignments = 2
		m.Live.Blocked = []store.LiveBlockedItem{
			{
				ProjectID: testProjID, RequestID: testLiveReqID,
				Participant: dev1, Role: "developer", CardID: strPtr(dev1), CardStage: strPtr("development"),
				RequestState: "in_progress", BlockedSince: strPtr("2026-12-15T19:00:00Z"), ElapsedMS: ptrInt64(12 * 60 * 1000),
				Blocker: store.LiveBlocker{Kind: "timeout", Outcome: strPtr("timeout")},
			},
			{
				ProjectID: testProjID, RequestID: testLiveReqID,
				Participant: dev2, Role: "developer", CardID: strPtr(dev2), CardStage: strPtr("development"),
				RequestState: "in_progress", BlockedSince: strPtr("2026-12-15T19:05:00Z"), ElapsedMS: ptrInt64(7 * 60 * 1000),
				Blocker: store.LiveBlocker{Kind: "stalled", Outcome: strPtr("stalled")},
			},
		}
		srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/stats/requests/" + testLiveReqID:
				_ = json.NewEncoder(w).Encode(m)
			case "/v1/stats/requests/" + testLiveReqID + "/reviews":
				_ = json.NewEncoder(w).Encode(makeRound5FailedAt1910Reviews(asOf, revID))
			case "/acp/v1/requests/" + testLiveReqID + "/cards":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []domain.RequestCard{
						{ID: dev1, RequestID: testLiveReqID, Title: "Карточка 1", State: "development"},
						{ID: dev2, RequestID: testLiveReqID, Title: "Карточка 2", State: "development"},
					},
					"next_after": 0,
				})
			case "/acp/v1/requests/" + testLiveReqID + "/reviews":
				reviewListHits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestReview{}, "next_after": 0})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		det := c.FetchRequestAcceptance(context.Background(), testLiveReqID, "Альфа", "Блокировки разработчиков")
		if reviewListHits.Load() != 0 {
			t.Fatalf("developer-only blockers must not query /reviews history, got %d hits", reviewListHits.Load())
		}
		flat := renderAcceptanceFlat(&det, now)
		assertFlatContainsAll(t, "developer-blockers", flat, []string{
			"Блокировка [Карточка 1 [разработка]] таймаут хода агента (исход=timeout) · длительность 12м 00с · с 2026-12-15T19:00:00Z",
			"Блокировка [Карточка 2 [разработка]] агент завис без прогресса (исход=stalled) · длительность 7м 00с · с 2026-12-15T19:05:00Z",
		})
	})
}

func checkAcceptanceIncompleteAndStaleReviewBlockers(t *testing.T, now time.Time, asOf, revID string) {
	t.Helper()
	m := makeCoordStalledAt1900Metrics(asOf)
	incompleteRev := makeRound5FailedAt1910Reviews(asOf, revID)
	incompleteRev.Rounds = incompleteRev.Rounds[:1]
	detIncomplete := &RequestAcceptanceDetail{
		RequestID: testLiveReqID, ProjectName: "Альфа", Loaded: true,
		Metrics: &m, Reviews: &incompleteRev,
		LatestReviewLoaded: true, LatestReviewClipped: true,
		CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
	}
	flatInc := renderAcceptanceFlat(detIncomplete, now)
	assertFlatForbidsAll(t, "incomplete-review", flatInc, []string{"Блокировка [коорд] ревью:"})
	assertFlatContainsAll(t, "incomplete-review", flatInc, []string{
		"актуальность относительно ревью не подтверждена (данные раундов ревью неполны)",
	})

	rev := makeRound5FailedAt1910Reviews(asOf, revID)
	detStaleRev := &RequestAcceptanceDetail{
		RequestID: testLiveReqID, ProjectName: "Альфа", Loaded: true,
		Metrics: &m, Reviews: &rev, ReviewsStale: true, ReviewsError: "ошибка сети",
		LatestReviewLoaded: true, LatestReviewStale: true, LatestReviewError: "ошибка сети",
		LatestReview: &domain.RequestReview{
			ID: revID, RequestID: testLiveReqID, Round: 5, Profile: "hybrid-final",
			State: domain.RequestReviewFailed, StopReason: "max review rounds reached",
			CreatedAt: "2026-12-15T19:09:00Z", FinishedAt: "2026-12-15T19:10:00Z",
		},
		CardsLoaded: true, TransitionsLoaded: true, DecisionsLoaded: true,
	}
	flatStaleRev := renderAcceptanceFlat(detStaleRev, now)
	assertFlatContainsAll(t, "fresh-metrics-stale-review", flatStaleRev, []string{
		"прежние данные ревью — актуальный раунд не подтверждён",
	})
	assertFlatForbidsAll(t, "fresh-metrics-stale-review", flatStaleRev, []string{
		"агент завис без прогресса", "19:00:00Z", "длительность 2м", "длительность 12м",
	})

	detBothStale := *detStaleRev
	detBothStale.MetricsStale = true
	detBothStale.MetricsError = "ошибка сети"
	flatBothStale := renderAcceptanceFlat(&detBothStale, now)
	assertFlatContainsAll(t, "both-stale", flatBothStale, []string{
		"Блокировка [коорд] ревью: блокирующие замечания или лимит раундов (раунд 5, профиль hybrid-final, остановка=max review rounds reached) · длительность 2м 00с · с 2026-12-15T19:10:00Z",
	})
	assertFlatForbidsAll(t, "both-stale", flatBothStale, []string{"агент завис без прогресса", "19:00:00Z"})
}

// Observable failure: when an owner unblocks an older stalled coordinator ACP turn
// (19:00) and a later revmux round (19:10) blocks coordinator, stats request's
// findBlockedTurn fallback still returns the old 19:00 ACP turn. Without applying
// resolveBlockerTarget against latest review metadata/timestamps, ViewRequestAcceptance
// displays the stale ACP reason, start time, and duration as the active blocker.
// Coverage gap: revmux_fixes_test.go:555-583 only covers FetchAttentionDetail and
// FetchRequestDetail, not ViewRequestAcceptance or its stats-reviews-only / stale /
// incomplete review fallbacks.
func TestRequestAcceptanceBlockerResolution(t *testing.T) {
	now := time.Date(2026, 12, 15, 19, 12, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	revID := "44444444-4444-4444-8444-444444444444"

	t.Run("review_supersedes_older_coordinator_acp_with_history_stop_reason", func(t *testing.T) {
		checkAcceptanceReviewSupersedesOlderACP(t, now, asOf, revID, false)
	})
	t.Run("stats_reviews_only_never_invents_stop_reason", func(t *testing.T) {
		checkAcceptanceReviewSupersedesOlderACP(t, now, asOf, revID, true)
	})
	checkAcceptanceReverseOrderAndDevelopers(t, now, asOf, revID)
	t.Run("incomplete_and_stale_review_data", func(t *testing.T) {
		checkAcceptanceIncompleteAndStaleReviewBlockers(t, now, asOf, revID)
	})
}

// Observable failure: in review_flow_v1, accepted cards stay in post-submission
// stages until atomic close and record close_done transitions / completed_at
// timestamps matching closure (after the passed revmux round). Without
// protocol-aware chronology, ViewRequestAcceptance falsely renders "раунд устарел"
// both before and after close, while genuine post-round rework/re-acceptance must
// still be flagged as outdated.
// Coverage gap: existing acceptance_test.go chronology tests cover only legacy
// requests (protocol_version == "") where cards move to done before revmux.
type rfChronologyTestFixture struct {
	now         time.Time
	tAcceptA    string
	tAcceptB    string
	tRound      string
	tAfterRound string
	tClose      string
	cardAID     string
	cardBID     string
	shaA        string
	shaB        string
	passedRound store.RequestReviewRoundMetrics
}

func (f rfChronologyTestFixture) cards(stateA, stateB string) map[string]domain.RequestCard {
	return map[string]domain.RequestCard{
		f.cardAID: {
			ID: f.cardAID, RequestID: testLiveReqID, Title: "Карта А", State: stateA,
			ReviewStatus: domain.CardReviewStatusAccepted, Revision: f.shaA, Version: 6,
			Acceptance: &domain.CardAcceptance{Version: 6, Revision: f.shaA, Author: domain.Coordinator, AcceptedAt: f.tAcceptA},
		},
		f.cardBID: {
			ID: f.cardBID, RequestID: testLiveReqID, Title: "Карта Б", State: stateB,
			DependsOn:    []string{f.cardAID},
			ReviewStatus: domain.CardReviewStatusAccepted, Revision: f.shaB, Version: 4,
			Acceptance: &domain.CardAcceptance{
				Version: 4, Revision: f.shaB, Author: domain.Coordinator, AcceptedAt: f.tAcceptB,
				Dependencies: []domain.CardDependencyAcceptance{{CardID: f.cardAID, Version: 6, Revision: f.shaA}},
			},
		},
	}
}

func TestRequestAcceptanceReviewFlowPassedRoundChronology(t *testing.T) {
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	tRound := now.Add(-4 * time.Minute).Format(time.RFC3339Nano)
	fx := rfChronologyTestFixture{
		now:         now,
		tAcceptA:    now.Add(-6 * time.Minute).Format(time.RFC3339Nano),
		tAcceptB:    now.Add(-5 * time.Minute).Format(time.RFC3339Nano),
		tRound:      tRound,
		tAfterRound: now.Add(-2 * time.Minute).Format(time.RFC3339Nano),
		tClose:      now.Add(-1 * time.Minute).Format(time.RFC3339Nano),
		cardAID:     "aaaaaaaa-1111-4111-8111-111111111111",
		cardBID:     "bbbbbbbb-2222-4222-8222-222222222222",
		shaA:        shaA,
		shaB:        shaB,
		passedRound: store.RequestReviewRoundMetrics{
			ReviewID: "99999999-9999-4999-8999-999999999991", Round: 1, Cycle: 1, Profile: "hybrid-final",
			State: domain.RequestReviewPassed, GatePassed: ptrBool(true), GatingCount: ptrInt(0),
			HeadRevision: shaB, CreatedAt: tRound, FinishedAt: strPtr(tRound),
			Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
		},
	}

	t.Run("before_close_all_accepted_not_marked_outdated", func(t *testing.T) {
		verifyReviewFlowBeforeClosePassedRevmux(t, fx)
	})
	t.Run("after_atomic_close_excludes_close_done_and_closure_completed_at", func(t *testing.T) {
		verifyReviewFlowAfterClosePassedRevmux(t, fx)
	})
	t.Run("genuine_post_round_rework_reaccept_and_legacy_checks", func(t *testing.T) {
		verifyReviewFlowPostRoundOutdatedAndLegacy(t, fx)
	})
}

func verifyReviewFlowBeforeClosePassedRevmux(t *testing.T, fx rfChronologyTestFixture) {
	t.Helper()
	m := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", fx.tAfterRound)
	m.Flow.CardsCompleted = 0
	m.Flow.CardsBacklog.Total = 2
	m.Cards = []store.RequestCardSummary{
		{CardID: fx.cardAID, State: "testing", DependsOn: []string{}},
		{CardID: fx.cardBID, State: "review", DependsOn: []string{fx.cardAID}},
	}
	rev := makeValidAcceptanceReviews(testLiveReqID, "in_progress", fx.tAfterRound, true, []store.RequestReviewRoundMetrics{fx.passedRound})
	det := &RequestAcceptanceDetail{
		RequestID: testLiveReqID, ProjectName: "Альфа", Loaded: true,
		ProtocolVersion: domain.RequestProtocolReviewFlow, RequestLoaded: true,
		Metrics: &m, Reviews: &rev,
		Cards: fx.cards("testing", "review"), CardsLoaded: true,
		TransitionsLoaded: true, DecisionsLoaded: true,
	}
	out, style := formatFinalRevmuxOutcome(det, &rev, false, "")
	if style != ansiYellow || !strings.Contains(out, "не подтверждена до закрытия") {
		t.Fatalf("pre-close accepted review_flow_v1 must qualify until close without outdated warning: style=%q text=%q", style, out)
	}
	assertFlatForbidsAll(t, "rf-pre-close", out, []string{"раунд устарел", "есть незавершённые карточки"})
}

func verifyReviewFlowAfterClosePassedRevmux(t *testing.T, fx rfChronologyTestFixture) {
	t.Helper()
	m := makeValidAcceptanceMetrics(testDoneReqID, "done", fx.now.Format(time.RFC3339Nano))
	m.Flow.CompletedAt = strPtr(fx.tClose)
	m.Flow.CardsCompleted = 2
	m.Quality.ReworkReturns = 1
	m.Quality.ReviewReturns = 0
	m.Cards = []store.RequestCardSummary{
		{
			CardID: fx.cardAID, State: "done", DependsOn: []string{}, CompletedAt: strPtr(fx.tClose),
			StageTime: map[string]store.StageTimeMetric{},
			Quality:   store.CardQualityMetrics{ReworkReturns: 1, LifetimeReworkReturns: 1, ReviewSubmissions: 2},
		},
		{
			CardID: fx.cardBID, State: "done", DependsOn: []string{fx.cardAID}, CompletedAt: strPtr(fx.tClose),
			StageTime: map[string]store.StageTimeMetric{},
			Quality:   store.CardQualityMetrics{ReviewSubmissions: 1},
		},
	}
	rev := makeValidAcceptanceReviews(testDoneReqID, "done", fx.now.Format(time.RFC3339Nano), true, []store.RequestReviewRoundMetrics{fx.passedRound})
	closedCards := fx.cards("done", "done")
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/stats/requests/" + testDoneReqID:
			_ = json.NewEncoder(w).Encode(m)
		case "/v1/stats/requests/" + testDoneReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(rev)
		case "/acp/v1/requests/" + testDoneReqID:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: testDoneReqID, ProjectID: testProjID, State: "done",
				ProtocolVersion: domain.RequestProtocolReviewFlow,
				Result:          &domain.RequestResult{Revision: fx.shaB, CreatedAt: fx.tClose},
			})
		case "/acp/v1/requests/" + testDoneReqID + "/cards":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":      []domain.RequestCard{closedCards[fx.cardAID], closedCards[fx.cardBID]},
				"next_after": 0,
			})
		case "/acp/v1/requests/" + testDoneReqID + "/cards/" + fx.cardAID + "/transitions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.CardTransition{
					{RequestID: testDoneReqID, CardID: fx.cardAID, From: "testing", To: "testing", Action: domain.CardTransitionActionRework, Author: domain.Coordinator, CreatedAt: fx.now.Add(-8 * time.Minute).Format(time.RFC3339Nano)},
					{RequestID: testDoneReqID, CardID: fx.cardAID, From: "testing", To: "testing", Action: domain.CardTransitionActionResubmit, Revision: fx.shaA, Author: fx.cardAID, CreatedAt: fx.now.Add(-7 * time.Minute).Format(time.RFC3339Nano)},
					{RequestID: testDoneReqID, CardID: fx.cardAID, From: "testing", To: "testing", Action: domain.CardTransitionActionAccept, Revision: fx.shaA, Author: domain.Coordinator, CreatedAt: fx.tAcceptA},
					{RequestID: testDoneReqID, CardID: fx.cardAID, From: "testing", To: "done", Action: domain.CardTransitionActionCloseDone, Revision: fx.shaA, Author: domain.Coordinator, CreatedAt: fx.tClose},
				},
				"next_after": 0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	det := c.FetchRequestAcceptance(t.Context(), testDoneReqID, "Альфа", "Закрытый review_flow_v1")
	if det.MetricsError != "" || det.MetricsCardsError != "" || det.RequestError != "" || det.CardsError != "" || det.TransitionsError != "" {
		t.Fatalf("unexpected fetch errors: %+v", det)
	}
	if got := det.CardReopens[fx.cardAID].LatestTransitionAt; got != fx.tAcceptA {
		t.Fatalf("close_done must be excluded from LatestTransitionAt: got %q want %q", got, fx.tAcceptA)
	}
	out, style := formatFinalRevmuxOutcome(&det, det.Reviews, false, "")
	if style != ansiGreen || !strings.Contains(out, "пройден (раунд 1 из 1, профиль hybrid-final, блок. замечаний: 0)") {
		t.Fatalf("closed review_flow_v1 must confirm green passed revmux: style=%q text=%q", style, out)
	}
	assertFlatForbidsAll(t, "rf-post-close", out, []string{"раунд устарел", "не подтверждена"})
}

func verifyReviewFlowPostRoundOutdatedAndLegacy(t *testing.T, fx rfChronologyTestFixture) {
	t.Helper()
	revInProg := makeValidAcceptanceReviews(testLiveReqID, "in_progress", fx.tAfterRound, true, []store.RequestReviewRoundMetrics{fx.passedRound})

	// 1. Pre-close rework_requested card -> outdated.
	mRework := makeValidAcceptanceMetrics(testLiveReqID, "in_progress", fx.tAfterRound)
	mRework.Flow.CardsCompleted = 0
	mRework.Flow.CardsBacklog.Total = 2
	mRework.Cards = []store.RequestCardSummary{
		{CardID: fx.cardAID, State: "review", DependsOn: []string{}},
		{CardID: fx.cardBID, State: "review", DependsOn: []string{fx.cardAID}},
	}
	reworkCards := fx.cards("review", "review")
	cA := reworkCards[fx.cardAID]
	cA.ReviewStatus = domain.CardReviewStatusReworkRequested
	cA.Acceptance = nil
	reworkCards[fx.cardAID] = cA
	detRework := &RequestAcceptanceDetail{
		RequestID: testLiveReqID, Loaded: true, ProtocolVersion: domain.RequestProtocolReviewFlow, RequestLoaded: true,
		Metrics: &mRework, Reviews: &revInProg, Cards: reworkCards, CardsLoaded: true,
		TransitionsLoaded: true, DecisionsLoaded: true,
	}
	outRework, styleRework := formatFinalRevmuxOutcome(detRework, &revInProg, false, "")
	if styleRework == ansiGreen || !strings.Contains(outRework, "раунд устарел (есть незавершённые карточки: 2)") {
		t.Fatalf("rework of prerequisite invalidates both cards and must mark round outdated: style=%q text=%q", styleRework, outRework)
	}

	// 2. Pre-close card re-accepted AFTER round -> outdated via AcceptedAt.
	reacceptCards := fx.cards("review", "review")
	cA2 := reacceptCards[fx.cardAID]
	cA2.Acceptance.AcceptedAt = fx.tAfterRound
	reacceptCards[fx.cardAID] = cA2
	detReaccept := *detRework
	detReaccept.Cards = reacceptCards
	outReacc, styleReacc := formatFinalRevmuxOutcome(&detReaccept, &revInProg, false, "")
	if styleReacc == ansiGreen || !strings.Contains(outReacc, "раунд устарел (карточки принимались/обновлялись после запуска раунда)") {
		t.Fatalf("post-round re-acceptance must mark round outdated: style=%q text=%q", styleReacc, outReacc)
	}

	// 3. Post-close card whose Acceptance.AcceptedAt is after round -> still outdated even though CompletedAt == closedAt.
	mDone := makeValidAcceptanceMetrics(testDoneReqID, "done", fx.now.Format(time.RFC3339Nano))
	mDone.Flow.CompletedAt = strPtr(fx.tClose)
	mDone.Cards = []store.RequestCardSummary{
		{CardID: fx.cardAID, State: "done", CompletedAt: strPtr(fx.tClose)},
		{CardID: fx.cardBID, State: "done", DependsOn: []string{fx.cardAID}, CompletedAt: strPtr(fx.tClose)},
	}
	revDone := makeValidAcceptanceReviews(testDoneReqID, "done", fx.now.Format(time.RFC3339Nano), true, []store.RequestReviewRoundMetrics{fx.passedRound})
	doneReacceptCards := fx.cards("done", "done")
	cDoneA := doneReacceptCards[fx.cardAID]
	cDoneA.Acceptance.AcceptedAt = fx.tAfterRound
	doneReacceptCards[fx.cardAID] = cDoneA
	detDoneReacc := &RequestAcceptanceDetail{
		RequestID: testDoneReqID, Loaded: true, ProtocolVersion: domain.RequestProtocolReviewFlow, RequestLoaded: true,
		Metrics: &mDone, Reviews: &revDone, Cards: doneReacceptCards, CardsLoaded: true,
		TransitionsLoaded: true, DecisionsLoaded: true,
	}
	outDoneReacc, styleDoneReacc := formatFinalRevmuxOutcome(detDoneReacc, &revDone, false, "")
	if styleDoneReacc == ansiGreen || !strings.Contains(outDoneReacc, "раунд устарел (карточки принимались/обновлялись после запуска раунда)") {
		t.Fatalf("post-close card accepted after round must still be marked outdated: style=%q text=%q", styleDoneReacc, outDoneReacc)
	}

	// 4. Unknown protocol fails closed.
	detUnknown := *detRework
	detUnknown.ProtocolVersion = "review_flow_v99"
	outUnk, styleUnk := formatFinalRevmuxOutcome(&detUnknown, &revInProg, false, "")
	if styleUnk == ansiGreen || !strings.Contains(outUnk, "неподдерживаемый протокол запроса") {
		t.Fatalf("unknown protocol must fail closed: style=%q text=%q", styleUnk, outUnk)
	}

	// 5. Legacy protocol preserves done-only behavior (cards in review are unfinished; post-round CompletedAt is outdated).
	detLegacy := &RequestAcceptanceDetail{
		RequestID: testLiveReqID, Loaded: true, ProtocolVersion: domain.RequestProtocolLegacy, RequestLoaded: true,
		Metrics: &mRework, Reviews: &revInProg, Cards: fx.cards("review", "review"), CardsLoaded: true,
		TransitionsLoaded: true, DecisionsLoaded: true,
	}
	outLeg, styleLeg := formatFinalRevmuxOutcome(detLegacy, &revInProg, false, "")
	if styleLeg == ansiGreen || !strings.Contains(outLeg, "раунд устарел (есть незавершённые карточки: 2)") {
		t.Fatalf("legacy protocol must keep done-only check for non-done cards: style=%q text=%q", styleLeg, outLeg)
	}
	detLegacyDone := &RequestAcceptanceDetail{
		RequestID: testDoneReqID, Loaded: true, ProtocolVersion: domain.RequestProtocolLegacy, RequestLoaded: true,
		Metrics: &mDone, Reviews: &revDone, Cards: fx.cards("done", "done"), CardsLoaded: true,
		TransitionsLoaded: true, DecisionsLoaded: true,
	}
	outLegDone, styleLegDone := formatFinalRevmuxOutcome(detLegacyDone, &revDone, false, "")
	if styleLegDone == ansiGreen || !strings.Contains(outLegDone, "раунд устарел (карточки принимались/обновлялись после запуска раунда)") {
		t.Fatalf("legacy protocol must still flag post-round CompletedAt as outdated: style=%q text=%q", styleLegDone, outLegDone)
	}
}
