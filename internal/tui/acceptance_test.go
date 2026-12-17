package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

			client, err := NewClient(srv.URL, testSecretToken)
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
	liveReqState atomic.Value
	hasExtComp   atomic.Bool
	reqStatsHits atomic.Int32
	revStatsHits atomic.Int32
	cardsHits    atomic.Int32
	transHits    atomic.Int32
	decHits      atomic.Int32
	sha40        string
	asOf         string
}

func newAcceptanceRunnerServer(f *acceptanceRunnerFixture) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			_ = json.NewEncoder(w).Encode(makeValidAcceptanceReviews(testLiveReqID, st, f.asOf, true, []store.RequestReviewRoundMetrics{{
				ReviewID: "88888888-8888-4888-8888-888888888888", Round: 1, Cycle: 1, Profile: "hybrid",
				State: domain.RequestReviewPassed, GatePassed: ptrBool(true), GatingCount: ptrInt(0),
				Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete},
			}}))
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

func verifyAcceptanceSettledCacheAndManualRefresh(t *testing.T, f *acceptanceRunnerFixture, screen *fakeScreen, keys chan<- Key) {
	t.Helper()
	f.liveReqState.Store("done")
	waitAcceptanceScreen(t, screen, "settled done acceptance", func(fr string) bool {
		return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") && strings.Contains(fr, "Состояние в Artel: завершён")
	})
	time.Sleep(80 * time.Millisecond)
	settledReq := f.reqStatsHits.Load()
	settledRev := f.revStatsHits.Load()
	settledCards := f.cardsHits.Load()
	time.Sleep(180 * time.Millisecond)
	if f.reqStatsHits.Load() != settledReq || f.revStatsHits.Load() != settledRev || f.cardsHits.Load() != settledCards {
		t.Fatalf("settled done acceptance view must stop live polling: req %d->%d rev %d->%d cards %d->%d",
			settledReq, f.reqStatsHits.Load(), settledRev, f.revStatsHits.Load(), settledCards, f.cardsHits.Load())
	}

	keys <- Key{Code: KeyEsc}
	waitAcceptanceScreen(t, screen, "back to ViewRequestReport settled done", func(fr string) bool {
		return strings.Contains(fr, "ВРЕМЯ И РЕВЬЮ") && strings.Contains(fr, "завершён")
	})
	time.Sleep(80 * time.Millisecond)
	beforeReq, beforeRev, beforeCards := f.reqStatsHits.Load(), f.revStatsHits.Load(), f.cardsHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'p'}
	waitAcceptanceScreen(t, screen, "reopened cached acceptance", func(fr string) bool { return strings.Contains(fr, "ПРИЁМКА И ПОМОЩЬ") })
	time.Sleep(100 * time.Millisecond)
	if f.reqStatsHits.Load() != beforeReq || f.revStatsHits.Load() != beforeRev || f.cardsHits.Load() != beforeCards {
		t.Fatalf("reopening settled done acceptance must reuse cache: req %d->%d rev %d->%d cards %d->%d",
			beforeReq, f.reqStatsHits.Load(), beforeRev, f.revStatsHits.Load(), beforeCards, f.cardsHits.Load())
	}

	keys <- Key{Code: KeyRune, Rune: 'r'}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if f.reqStatsHits.Load() > beforeReq && f.revStatsHits.Load() > beforeRev {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("manual 'r' failed to invalidate acceptance cache: req %d->%d rev %d->%d",
		beforeReq, f.reqStatsHits.Load(), beforeRev, f.revStatsHits.Load())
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
	srv := newAcceptanceRunnerServer(f)
	defer srv.Close()

	client, err := NewClient(srv.URL, testSecretToken)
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
	if f.reqStatsHits.Load() != 0 || f.revStatsHits.Load() != 0 || f.transHits.Load() != 0 || f.decHits.Load() != 0 {
		t.Fatalf("overview must not query per-row stats/history: req=%d rev=%d trans=%d dec=%d",
			f.reqStatsHits.Load(), f.revStatsHits.Load(), f.transHits.Load(), f.decHits.Load())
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
