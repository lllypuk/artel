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

func ptrInt64(v int64) *int64 { return &v }
func ptrInt(v int) *int       { return &v }
func ptrBool(v bool) *bool    { return &v }

// TestRequestSummaryAndReportWallClockVsSummedActive protects against the
// visible failure where "Активно" in ViewRequest or ViewRequestReport displays
// summed parallel turn durations (TotalMS) instead of wall_clock_active_ms, or
// where live overview ticks overwrite Effort with summed overview ActiveMS.
func TestRequestSummaryAndReportWallClockVsSummedActive(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	metrics := &store.RequestMetricsReport{
		ProjectID: testProjID,
		RequestID: testLiveReqID,
		Window:    store.MetricsWindow{AsOf: asOf},
		Flow: store.RequestFlow{
			State:               "in_progress",
			OpenElapsedMS:       ptrInt64(180_000),
			QueueTimeTotalMS:    ptrInt64(5_000),
			QueueTimeInPeriodMS: ptrInt64(5_000),
		},
		Effort: store.RoleEffortSummary{
			Total: store.EffortMetric{
				ClaimedTurns:       3,
				OverlappingTurns:   3,
				KnownDurationTurns: 3,
				TotalMS:            ptrInt64(150_000), // 2m30s summed across overlapping agents
				WallClockActiveMS:  ptrInt64(90_000),  // 1m30s de-overlapped wall clock
			},
			Coordinator: store.EffortMetric{
				ClaimedTurns:       1,
				KnownDurationTurns: 1,
				TotalMS:            ptrInt64(60_000),
				WallClockActiveMS:  ptrInt64(60_000),
			},
			Developer: store.EffortMetric{
				ClaimedTurns:       2,
				KnownDurationTurns: 2,
				TotalMS:            ptrInt64(90_000),
				WallClockActiveMS:  ptrInt64(70_000),
			},
		},
		Usage: store.UsageMetrics{
			ACPTurns: 3,
			TotalTokens: store.UsageCounter{
				Total:         ptrInt64(12345),
				ReportedTurns: 3,
				TotalTurns:    3,
			},
		},
	}

	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{
		FetchedAt: now,
		Projects:  []ProjectOverview{{ID: testProjID, Name: "Альфа", ActiveCount: 1}},
		ActiveRequests: []RequestRow{{
			Key:          "req:" + testLiveReqID,
			ProjectID:    testProjID,
			ProjectName:  "Альфа",
			RequestID:    testLiveReqID,
			Goal:         "Параллельные ходы",
			State:        "in_progress",
			DisplayState: "В работе",
			ElapsedMS:    ptrInt64(180_000),
			ActiveMS:     ptrInt64(150_000), // overview summed ActiveMS
		}},
	}, nil)

	// Open ViewRequest and apply metrics with overlapping turns.
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID:   testLiveReqID,
			ProjectName: "Альфа",
			Loaded:      true,
			Request:     &domain.Request{ID: testLiveReqID, State: "in_progress", Goal: "Параллельные ходы"},
			Metrics:     cloneMetricsReport(metrics),
		},
	})

	reqText := strings.Join(RenderPlainLines(s, 120, 30, now), "\n")
	if !strings.Contains(reqText, "Активно ACP: 1м 30с (сумма ходов 2м 30с)") {
		t.Fatalf("ViewRequest summary must show wall_clock_active_ms (1м 30с), not bare summed 2м 30с:\n%s", reqText)
	}

	// Simulate an overview tick with a larger summed ActiveMS (200s): must NOT overwrite WallClockActiveMS or TotalMS.
	tickSnap := s.Snapshot
	tickSnap.ActiveRequests = []RequestRow{{
		Key:          "req:" + testLiveReqID,
		ProjectID:    testProjID,
		ProjectName:  "Альфа",
		RequestID:    testLiveReqID,
		Goal:         "Параллельные ходы",
		State:        "in_progress",
		DisplayState: "В работе",
		ElapsedMS:    ptrInt64(185_000),
		ActiveMS:     ptrInt64(200_000),
	}}
	s.ApplySnapshot(tickSnap, nil)
	if got := *s.CurrentView().Request.Metrics.Effort.Total.WallClockActiveMS; got != 90_000 {
		t.Fatalf("overview tick overwrote WallClockActiveMS: got %d want 90000", got)
	}
	if got := *s.CurrentView().Request.Metrics.Effort.Total.TotalMS; got != 150_000 {
		t.Fatalf("overview tick overwrote TotalMS with overview ActiveMS: got %d want 150000", got)
	}
	if got := *s.CurrentView().Request.Metrics.Flow.OpenElapsedMS; got != 185_000 {
		t.Fatalf("overview tick failed to update OpenElapsedMS: got %d want 185000", got)
	}

	// Open ViewRequestReport via 't', apply data, and verify wall_clock_active_ms in report.
	act := s.HandleKey(Key{Code: KeyRune, Rune: 't'}, 30)
	if act.Kind != ActionFetchDetail || act.View != ViewRequestReport || act.RequestID != testLiveReqID {
		t.Fatalf("expected 't' on ViewRequest to open ViewRequestReport, got %+v", act)
	}
	s.ApplyRequestReport(RequestReportDetail{
		RequestID:   testLiveReqID,
		ProjectName: "Альфа",
		RequestGoal: "Параллельные ходы",
		Loaded:      true,
		Metrics:     cloneMetricsReport(metrics),
		Reviews: &store.RequestReviewsMetricsReport{
			ProjectID:    testProjID,
			RequestID:    testLiveReqID,
			RequestState: "in_progress",
			Window:       store.MetricsWindow{AsOf: asOf},
			Rounds:       []store.RequestReviewRoundMetrics{},
			ACP: store.RequestReviewACPSummary{
				Intervals: []store.RequestReviewACPInterval{{
					Kind:   store.ReviewIntervalBeforeFirstReview,
					Window: store.MetricsWindow{AsOf: asOf},
					Effort: metrics.Effort,
					Usage:  metrics.Usage,
				}},
			},
		},
	})
	repText := strings.Join(RenderPlainLines(s, 120, 32, now), "\n")
	if !strings.Contains(repText, "Активно ACP (без перекрытий): 1м 30с (сумма ходов: 2м 30с)") {
		t.Fatalf("ViewRequestReport must display wall_clock_active_ms with distinct summed total:\n%s", repText)
	}
}

// TestRequestReportMissingIncompleteZeroAndOngoing verifies that missing data,
// incomplete/partial coverage, overflow, sub-second durations, and explicit
// zeros remain clearly distinguishable across legacy and ongoing requests.
func TestRequestReportMissingIncompleteZeroAndOngoing(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 5, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	// Sub-second duration check: positive sub-second must never become "0с".
	if got := FormatReportDurationMS(ptrInt64(0)); got != "0с" {
		t.Fatalf("zero ms formatted as %q, want 0с", got)
	}
	if got := FormatReportDurationMS(ptrInt64(450)); got != "450мс" {
		t.Fatalf("450ms formatted as %q, want 450мс (must not collapse to 0с)", got)
	}
	if got := FormatReportDurationMS(ptrInt64(4100)); got != "4.1с" {
		t.Fatalf("4100ms formatted as %q, want 4.1с", got)
	}
	if got := FormatReportDurationMS(nil); got != "н/д" {
		t.Fatalf("nil ms formatted as %q, want н/д", got)
	}

	s := NewState("http://127.0.0.1:7331")
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequestReport,
		Report: &RequestReportDetail{
			RequestID:   testLiveReqID,
			ProjectName: "Легаси",
			RequestGoal: "Запрос с неполным покрытием",
			Loaded:      true,
			Metrics: &store.RequestMetricsReport{
				ProjectID: testProjID,
				RequestID: testLiveReqID,
				Window:    store.MetricsWindow{AsOf: asOf},
				Flow: store.RequestFlow{
					State:         "in_progress",
					OpenElapsedMS: ptrInt64(450), // sub-second ongoing request
					// QueueTimeTotalMS & QueueTimeInPeriodMS nil (legacy missing started_at)
				},
				Effort: store.RoleEffortSummary{
					Total: store.EffortMetric{
						ClaimedTurns:         2,
						OpenTurns:            1,
						KnownDurationTurns:   0,
						UnknownDurationTurns: 2, // all reconciled -> WallClockActiveMS nil
					},
				},
				Waits: store.WaitMetric{
					OwnerDecisionWaitMS:   0,
					BlockedMS:             0,
					CombinedHumanWaitMS:   0,
					UnknownBlockIntervals: 1, // unknown block interval -> must NOT show "0с"
				},
				Usage: store.UsageMetrics{
					ACPTurns: 2,
					TotalTokens: store.UsageCounter{
						Total:         nil,
						ReportedTurns: 0,
						MissingTurns:  2,
						TotalTurns:    2,
					},
				},
			},
			Reviews: &store.RequestReviewsMetricsReport{
				ProjectID:      testProjID,
				RequestID:      testLiveReqID,
				RequestState:   "in_progress",
				ReviewRequired: true,
				Window:         store.MetricsWindow{AsOf: asOf},
				Revmux: store.RequestReviewRevmuxSummary{
					TotalRounds:  3,
					ActiveRounds: 1,
					ByTelemetryStatus: map[string]int{
						string(domain.RequestReviewTelemetryComplete):    0,
						string(domain.RequestReviewTelemetryPartial):     1,
						string(domain.RequestReviewTelemetryUnavailable): 0,
						string(domain.RequestReviewTelemetryUnknown):     2,
					},
					DurationMS:       store.RevmuxCounter{Total: ptrInt64(3100), ReportedRounds: 1, MissingRounds: 2, TotalRounds: 3},
					Tokens:           store.RevmuxCounter{Total: ptrInt64(9500), ReportedRounds: 1, MissingRounds: 2, TotalRounds: 3},
					DaemonDurationMS: store.RevmuxCounter{Total: ptrInt64(7400), ReportedRounds: 2, MissingRounds: 1, TotalRounds: 3},
				},
				Rounds: []store.RequestReviewRoundMetrics{
					{
						// Legacy pre-v21 passed round: explicit 0 gating_count, known daemon duration, unknown revmux telemetry
						ReviewID:         "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
						Round:            1,
						Cycle:            1,
						Profile:          "hybrid",
						State:            domain.RequestReviewPassed,
						GatePassed:       ptrBool(true),
						GatingCount:      ptrInt(0),
						DaemonDurationMS: ptrInt64(4200),
						Revmux:           domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryUnknown, Source: domain.RequestReviewTelemetrySourceNone},
					},
					{
						// Degraded/partial round: non-nil duration & tokens MUST still be marked (неполн.)
						ReviewID:         "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
						Round:            2,
						Cycle:            1,
						Profile:          "hybrid",
						State:            domain.RequestReviewDegraded,
						GatePassed:       ptrBool(false),
						GatingCount:      ptrInt(1),
						Degraded:         ptrBool(true),
						Sources:          &store.RequestReviewSourcesSummary{Expected: 3, Reported: 2, DegradedCount: 1},
						DaemonDurationMS: ptrInt64(3200),
						Revmux: domain.RequestReviewTelemetry{
							Status:     domain.RequestReviewTelemetryPartial,
							Source:     domain.RequestReviewTelemetrySourceReport,
							DurationMS: ptrInt64(3100),
							Tokens:     ptrInt64(9500),
						},
					},
					{
						// Interrupted round: gating_count nil, daemon_duration_ms nil, revmux telemetry unknown
						ReviewID: "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
						Round:    3,
						Cycle:    1,
						Profile:  "hybrid-final",
						State:    domain.RequestReviewInterrupted,
						Revmux:   domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryUnknown, Source: domain.RequestReviewTelemetrySourceNone},
					},
				},
				ACP: store.RequestReviewACPSummary{
					Intervals: []store.RequestReviewACPInterval{
						{
							Kind:        store.ReviewIntervalBeforeFirstReview,
							BeforeRound: ptrInt(1),
							Usage: store.UsageMetrics{
								ACPTurns:    1,
								TotalTokens: store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, TotalTurns: 1}, // explicit zero!
							},
						},
						{
							Kind:        store.ReviewIntervalBetweenReviews,
							AfterRound:  ptrInt(1),
							BeforeRound: ptrInt(2),
							Usage: store.UsageMetrics{
								ACPTurns:    1,
								TotalTokens: store.UsageCounter{Overflow: true, ReportedTurns: 1, TotalTurns: 1},
							},
						},
						{
							Kind:        store.ReviewIntervalBetweenReviews,
							AfterRound:  ptrInt(2),
							BeforeRound: ptrInt(3),
							Usage:       store.UsageMetrics{ACPTurns: 0},
						},
					},
				},
			},
		},
	})

	lines := RenderPlainLines(s, 140, 40, now)
	for i, line := range lines {
		if DisplayWidth(line) > 140 {
			t.Fatalf("line %d exceeded width 140 (%d): %q", i, DisplayWidth(line), line)
		}
	}
	frame := strings.Join(lines, "\n")
	flat := strings.Join(strings.Fields(frame), " ")
	for _, want := range []string{
		"Общий срок: 450мс · Очередь до старта: н/д · выполняется",
		"Активно ACP (без перекрытий): н/д (неизв. ходов: 2) · ходов ACP: 2 (откр.: 1)",
		"блокировки н/д (неизв. интервалов: 1)",
		"объединение (решения ∪ блокировки) н/д (неизв. интервалов: 1)",
		"Токены ACP: н/д (0/2 ход.)",
		"Токены revmux (отдельно): 9500 (неполн.: 1/3 раунд.)",
		"Раунд 1 (hybrid): пройдено · блок. замечаний: 0 · длит.: revmux н/д (неизв.), демон 4.2с · токены revmux: н/д",
		"Раунд 2 (hybrid): неполный отчёт (источники 2/3, дегр. 1) · блок. замечаний: 1 · длит.: revmux 3.1с (неполн.), демон 3.2с · токены revmux: 9500 (неполн.)",
		"Раунд 3 (hybrid-final): ревью прервано · блок. замечаний: н/д · длит.: revmux н/д (неизв.) · токены revmux: н/д",
		"До раунда 1 (ACP): активно н/д · ходов 1 · токены 0 (1/1 ход.)",
		"Между раундами 1 и 2 (ACP): активно н/д · ходов 1 · токены переполн. (учтено 1/1 ход.)",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("missing %q in incomplete/legacy report:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "блокировки 0с") {
		t.Fatalf("unknown block interval falsely rendered as 0с:\n%s", frame)
	}
}

// TestRequestReportSingleScreenNoReviewAndTerminalSafety verifies:
// 1. A rich multi-round request with overlap, wait, block, and card returns fits on one 120x32 screen without implying human presence or review causality.
// 2. A request without reviews renders cleanly without errors or missing-data confusion.
// 3. Owner bearer secrets and ANSI/OSC/BiDi escapes are stripped and narrow 58x18 terminals stay within bounds.
func TestRequestReportSingleScreenNoReviewAndTerminalSafety(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 10, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	s := NewState("http://127.0.0.1:7331")
	s.Secret = testSecretToken
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now

	richReport := &RequestReportDetail{
		RequestID:   testDoneReqID,
		ProjectName: "Альфа \x1b]0;HIJACK\x07",
		RequestGoal: "Секрет " + testSecretToken + " и \u202eпереворот",
		Loaded:      true,
		Metrics: &store.RequestMetricsReport{
			ProjectID: testProjID,
			RequestID: testDoneReqID,
			Window:    store.MetricsWindow{AsOf: asOf},
			Flow: store.RequestFlow{
				State:            "done",
				LeadTimeMS:       ptrInt64(600_000),
				QueueTimeTotalMS: ptrInt64(10_000),
			},
			Effort: store.RoleEffortSummary{
				Total: store.EffortMetric{
					ClaimedTurns:       5,
					OverlappingTurns:   5,
					KnownDurationTurns: 5,
					TotalMS:            ptrInt64(210_000),
					WallClockActiveMS:  ptrInt64(160_000),
				},
				Coordinator: store.EffortMetric{KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(50_000), TotalMS: ptrInt64(50_000)},
				Developer:   store.EffortMetric{KnownDurationTurns: 3, WallClockActiveMS: ptrInt64(140_000), TotalMS: ptrInt64(160_000)},
			},
			Waits: store.WaitMetric{
				OwnerDecisionWaitMS: 120_000,
				BlockedMS:           90_000,
				CombinedHumanWaitMS: 180_000,
				OverlapMS:           30_000,
			},
			Quality: store.QualityMetrics{
				ReviewSubmissions:      2,
				ReviewReturns:          1,
				ReworkReturns:          2,
				CompletedCards:         1,
				ReviewedCompletedCards: 1,
				FirstPassAcceptedCards: 0,
			},
			Autonomy: store.RequestAutonomyMetrics{
				OwnerDecisionsAsked:            1,
				OwnerDecisionsAnswered:         1,
				OwnerMessages:                  2,
				ConfirmedOperationalRecoveries: 1,
				OtherOwnerContactMessages:      1,
			},
			Usage: store.UsageMetrics{
				ACPTurns:    5,
				TotalTokens: store.UsageCounter{Total: ptrInt64(25000), ReportedTurns: 5, TotalTurns: 5},
			},
		},
		Reviews: &store.RequestReviewsMetricsReport{
			ProjectID:      testProjID,
			RequestID:      testDoneReqID,
			RequestState:   "done",
			ReviewRequired: true,
			Window:         store.MetricsWindow{AsOf: asOf},
			Revmux: store.RequestReviewRevmuxSummary{
				TotalRounds:       2,
				ByTelemetryStatus: map[string]int{string(domain.RequestReviewTelemetryComplete): 2},
				DurationMS:        store.RevmuxCounter{Total: ptrInt64(6400), ReportedRounds: 2, TotalRounds: 2},
				Tokens:            store.RevmuxCounter{Total: ptrInt64(18500), ReportedRounds: 2, TotalRounds: 2},
				DaemonDurationMS:  store.RevmuxCounter{Total: ptrInt64(6600), ReportedRounds: 2, TotalRounds: 2},
			},
			Rounds: []store.RequestReviewRoundMetrics{
				{
					ReviewID: "11111111-1111-4111-8111-111111111110", Round: 1, Cycle: 1,
					Profile: "hybrid\x1b[31m" + testSecretToken, State: domain.RequestReviewFailed,
					GatePassed: ptrBool(false), GatingCount: ptrInt(2), DaemonDurationMS: ptrInt64(4200),
					Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, DurationMS: ptrInt64(4100), Tokens: ptrInt64(12000)},
				},
				{
					ReviewID: "22222222-2222-4222-8222-222222222220", Round: 2, Cycle: 1,
					Profile: "hybrid-final", State: domain.RequestReviewPassed,
					GatePassed: ptrBool(true), GatingCount: ptrInt(0), DaemonDurationMS: ptrInt64(2400),
					Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, DurationMS: ptrInt64(2300), Tokens: ptrInt64(6500)},
				},
			},
			ACP: store.RequestReviewACPSummary{
				Intervals: []store.RequestReviewACPInterval{
					{
						Kind: store.ReviewIntervalBeforeFirstReview, BeforeRound: ptrInt(1),
						Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(90_000), TotalMS: ptrInt64(110_000)}},
						Usage:  store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(15000), ReportedTurns: 2, TotalTurns: 2}},
					},
					{
						Kind: store.ReviewIntervalDuringReview, Round: ptrInt(1),
					},
					{
						Kind: store.ReviewIntervalBetweenReviews, AfterRound: ptrInt(1), BeforeRound: ptrInt(2),
						Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(60_000), TotalMS: ptrInt64(90_000)}},
						Usage:  store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(8000), ReportedTurns: 2, TotalTurns: 2}},
					},
					{
						Kind: store.ReviewIntervalDuringReview, Round: ptrInt(2),
					},
					{
						Kind: store.ReviewIntervalAfterLastReview, AfterRound: ptrInt(2),
						Effort: store.RoleEffortSummary{
							Total:       store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(10_000), TotalMS: ptrInt64(10_000)},
							Coordinator: store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(10_000), TotalMS: ptrInt64(10_000)},
						},
						Usage: store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(2000), ReportedTurns: 1, TotalTurns: 1}},
					},
				},
			},
		},
	}

	s.Views = append(s.Views, ViewFrame{Kind: ViewRequestReport, Report: richReport})

	// 1. Everything fits on one 120x32 screen without scrolling.
	plain := strings.Join(RenderPlainLines(s, 120, 32, now), "\n")
	for _, want := range []string{
		"Общий срок: 10м 00с",
		"Активно ACP (без перекрытий): 2м 40с (сумма ходов: 3м 30с)",
		"Ожидание: решения 2м 00с · блокировки 1м 30с · объединение (решения ∪ блокировки) 3м 00с · пересечение 30с",
		"Токены ACP: 25000 (5/5 ход.) · Токены revmux (отдельно): 18500 (2/2 раунд.)",
		"отправок на ревью 2 · возвратов с ревью 1 · всего возвратов в разработку 2",
		"От имени владельца: решений 1 (ответов 1, откр. 0) · сообщений 2 · подтв. снятий блокировки 1",
		"До раунда 1 (ACP):",
		"Раунд 1 (",
		"блок. замечаний: 2",
		"Между раундами 1 и 2 (ACP):",
		"Раунд 2 (hybrid-final): пройдено · блок. замечаний: 0",
		"После раунда 2 (ACP):",
		"[СКРЫТО]",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expected %q visible on single 120x32 screen:\n%s", want, plain)
		}
	}
	// Secret and terminal escape protection in full ANSI Render().
	rawANSI := Render(s, 120, 32, now)
	if strings.Contains(rawANSI, testSecretToken) {
		t.Fatal("owner bearer secret leaked in Render output")
	}
	if strings.Contains(rawANSI, "\x1b]0;HIJACK") || strings.ContainsRune(rawANSI, '\u202e') {
		t.Fatal("unsafe OSC/BiDi sequence leaked in Render output")
	}
	// Narrow terminal width safety (58x18).
	narrow := RenderPlainLines(s, 58, 18, now)
	if len(narrow) != 18 {
		t.Fatalf("expected 18 lines at 58x18, got %d", len(narrow))
	}
	for i, line := range narrow {
		if DisplayWidth(line) > 58 {
			t.Fatalf("narrow report line %d exceeded 58 cols (%d): %q", i, DisplayWidth(line), line)
		}
	}

	// 2. Variant without reviews (review_required=false, 0 rounds).
	s.Views[len(s.Views)-1].Report = &RequestReportDetail{
		RequestID:   testDoneReqID,
		ProjectName: "Альфа",
		RequestGoal: "Без внешнего ревью",
		Loaded:      true,
		Metrics: &store.RequestMetricsReport{
			ProjectID: testProjID,
			RequestID: testDoneReqID,
			Window:    store.MetricsWindow{AsOf: asOf},
			Flow:      store.RequestFlow{State: "done", LeadTimeMS: ptrInt64(45_000), QueueTimeTotalMS: ptrInt64(2_000)},
			Effort: store.RoleEffortSummary{
				Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(30_000), TotalMS: ptrInt64(30_000)},
			},
			Usage: store.UsageMetrics{
				ACPTurns:    2,
				TotalTokens: store.UsageCounter{Total: ptrInt64(4200), ReportedTurns: 2, TotalTurns: 2},
			},
		},
		Reviews: &store.RequestReviewsMetricsReport{
			ProjectID:      testProjID,
			RequestID:      testDoneReqID,
			RequestState:   "done",
			ReviewRequired: false,
			Window:         store.MetricsWindow{AsOf: asOf},
			Rounds:         []store.RequestReviewRoundMetrics{},
			ACP: store.RequestReviewACPSummary{
				Intervals: []store.RequestReviewACPInterval{{
					Kind:   store.ReviewIntervalBeforeFirstReview,
					Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(30_000), TotalMS: ptrInt64(30_000)}},
					Usage:  store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(4200), ReportedTurns: 2, TotalTurns: 2}},
				}},
			},
		},
	}
	noRevPlain := strings.Join(RenderPlainLines(s, 120, 30, now), "\n")
	for _, want := range []string{
		"Токены ACP: 4200 (2/2 ход.) · Токены revmux (отдельно): — (0 раундов)",
		"Внешнее ревью: не требуется · раундов: 0",
		"Работа ACP (без ревью): активно 30с · ходов 2 · токены 4200 (2/2 ход.)",
	} {
		if !strings.Contains(noRevPlain, want) {
			t.Fatalf("missing %q in no-review report:\n%s", want, noRevPlain)
		}
	}
}

type reportRunnerFixture struct {
	overviewHits    atomic.Int32
	openMetricsHits atomic.Int32
	openReviewsHits atomic.Int32
	doneMetricsHits atomic.Int32
	doneReviewsHits atomic.Int32
	failOpenReviews atomic.Bool
	malformedReview atomic.Bool
	openTurns       atomic.Int32
}

func (f *reportRunnerFixture) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testSecretToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	asOf := time.Date(2026, 12, 16, 10, 20, int(f.overviewHits.Load()%50), 0, time.UTC).Format(time.RFC3339Nano)
	el := int64(60_000)

	switch r.URL.Path {
	case "/v1/overview":
		f.overviewHits.Add(1)
		_ = enc.Encode(store.OverviewReport{
			AsOf:     asOf,
			Projects: []store.OverviewProject{{ID: testProjID, Name: "Альфа", ReviewMode: domain.ReviewModeRevmux, HasRequests: true, OpenCount: 1}},
			OpenRequests: []store.OverviewOpenRequest{{
				ID: testLiveReqID, ProjectID: testProjID, Goal: "Активный отчёт", State: "in_progress",
				ReviewRequired: true, CreatedAt: "2026-12-16T10:19:00Z", ElapsedMS: &el,
				Usage: store.OverviewUsage{ACPTurns: int(f.openTurns.Load()), ActiveMS: &el},
			}},
			QueuedRequests: []store.OverviewOpenRequest{},
			DoneRequests: []store.OverviewDoneRequest{{
				ID: testDoneReqID, ProjectID: testProjID, Goal: "Закрытый отчёт", State: "done", HasSummary: true, CreatedAt: "2026-12-16T09:00:00Z",
			}},
			OpenQuestions: []store.OverviewQuestion{},
			Blockers:      []store.OverviewBlocker{},
		})
	case "/acp/v1/requests/" + testLiveReqID:
		_ = enc.Encode(domain.Request{ID: testLiveReqID, ProjectID: testProjID, Goal: "Активный отчёт", State: "in_progress", ReviewRequired: true})
	case "/acp/v1/requests/" + testDoneReqID:
		_ = enc.Encode(domain.Request{ID: testDoneReqID, ProjectID: testProjID, Goal: "Закрытый отчёт", State: "done", ReviewRequired: true, Result: &domain.RequestResult{Summary: "Готово"}})
	case "/v1/stats/requests/" + testLiveReqID:
		f.openMetricsHits.Add(1)
		_ = enc.Encode(store.RequestMetricsReport{
			ProjectID: testProjID, RequestID: testLiveReqID, Window: store.MetricsWindow{AsOf: asOf},
			Flow:   store.RequestFlow{State: "in_progress", OpenElapsedMS: ptrInt64(60_000), QueueTimeTotalMS: ptrInt64(1_000)},
			Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: int(f.openTurns.Load()), KnownDurationTurns: int(f.openTurns.Load()), WallClockActiveMS: ptrInt64(35_000), TotalMS: ptrInt64(50_000)}},
			Usage:  store.UsageMetrics{ACPTurns: int(f.openTurns.Load()), TotalTokens: store.UsageCounter{Total: ptrInt64(7777), ReportedTurns: 1, TotalTurns: 1}},
		})
	case "/v1/stats/requests/" + testLiveReqID + "/reviews":
		f.openReviewsHits.Add(1)
		if f.failOpenReviews.Load() {
			http.Error(w, "reviews unavailable", http.StatusServiceUnavailable)
			return
		}
		if f.malformedReview.Load() {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_ = enc.Encode(store.RequestReviewsMetricsReport{
			ProjectID: testProjID, RequestID: testLiveReqID, RequestState: "in_progress", ReviewRequired: true,
			Window: store.MetricsWindow{AsOf: asOf},
			Revmux: store.RequestReviewRevmuxSummary{
				TotalRounds: 1, ByTelemetryStatus: map[string]int{string(domain.RequestReviewTelemetryComplete): 1},
				DurationMS: store.RevmuxCounter{Total: ptrInt64(2500), ReportedRounds: 1, TotalRounds: 1},
				Tokens:     store.RevmuxCounter{Total: ptrInt64(5100), ReportedRounds: 1, TotalRounds: 1},
			},
			Rounds: []store.RequestReviewRoundMetrics{{
				ReviewID: "dddddddd-dddd-4ddd-8ddd-dddddddddddd", Round: 1, Cycle: 1, Profile: "hybrid",
				State: domain.RequestReviewFailed, GatePassed: ptrBool(false), GatingCount: ptrInt(1), DaemonDurationMS: ptrInt64(2600),
				Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, DurationMS: ptrInt64(2500), Tokens: ptrInt64(5100)},
			}},
			ACP: store.RequestReviewACPSummary{
				Intervals: []store.RequestReviewACPInterval{{Kind: store.ReviewIntervalBeforeFirstReview, BeforeRound: ptrInt(1)}},
			},
		})
	case "/v1/stats/requests/" + testDoneReqID:
		f.doneMetricsHits.Add(1)
		_ = enc.Encode(store.RequestMetricsReport{
			ProjectID: testProjID, RequestID: testDoneReqID, Window: store.MetricsWindow{AsOf: asOf},
			Flow:   store.RequestFlow{State: "done", LeadTimeMS: ptrInt64(120_000), QueueTimeTotalMS: ptrInt64(2_000)},
			Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(80_000), TotalMS: ptrInt64(80_000)}},
			Usage:  store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(9900), ReportedTurns: 2, TotalTurns: 2}},
		})
	case "/v1/stats/requests/" + testDoneReqID + "/reviews":
		f.doneReviewsHits.Add(1)
		_ = enc.Encode(store.RequestReviewsMetricsReport{
			ProjectID: testProjID, RequestID: testDoneReqID, RequestState: "done", ReviewRequired: true,
			Window: store.MetricsWindow{AsOf: asOf},
			Revmux: store.RequestReviewRevmuxSummary{
				TotalRounds: 1, ByTelemetryStatus: map[string]int{string(domain.RequestReviewTelemetryComplete): 1},
				DurationMS: store.RevmuxCounter{Total: ptrInt64(1800), ReportedRounds: 1, TotalRounds: 1},
				Tokens:     store.RevmuxCounter{Total: ptrInt64(4400), ReportedRounds: 1, TotalRounds: 1},
			},
			Rounds: []store.RequestReviewRoundMetrics{{
				ReviewID: "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", Round: 1, Cycle: 1, Profile: "hybrid-final",
				State: domain.RequestReviewPassed, GatePassed: ptrBool(true), GatingCount: ptrInt(0), DaemonDurationMS: ptrInt64(1900),
				Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, DurationMS: ptrInt64(1800), Tokens: ptrInt64(4400)},
			}},
			ACP: store.RequestReviewACPSummary{
				Intervals: []store.RequestReviewACPInterval{{Kind: store.ReviewIntervalBeforeFirstReview, BeforeRound: ptrInt(1)}},
			},
		})
	case "/acp/v1/events":
		_ = enc.Encode(map[string]any{"instance_id": testInstID, "items": []any{}, "next_after": 0, "has_more": false})
	default:
		_ = enc.Encode(map[string]any{"items": []any{}, "next_after": 0})
	}
}

// TestRunnerRequestReportIndependentFailureCacheAndLongSession protects:
// 1. ViewMain and ViewRequest never fetch /stats/requests/{id}/reviews (lightweight feed).
// 2. stats reviews 503 leaves main stats request summary intact, backs off up to 3 retries without re-fetching stats request, and recovers on manual 'r'.
// 3. Transient reviews failure after load preserves previous review data with stale warning.
// 4. Settled completed reports are cached across ticks and reopens, and returning preserves ViewMain selection.
func TestRunnerRequestReportIndependentFailureCacheAndLongSession(t *testing.T) {
	fx := &reportRunnerFixture{}
	fx.openTurns.Store(1)
	fx.failOpenReviews.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(fx.handle))
	defer srv.Close()

	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Malformed/empty JSON on stats reviews must be rejected, never treated as "0 rounds".
	fx.failOpenReviews.Store(false)
	fx.malformedReview.Store(true)
	if _, err := client.RequestReviewsMetrics(t.Context(), testLiveReqID); err == nil {
		t.Fatal("empty {} JSON from stats reviews must fail validation, not pass as 0 rounds")
	}
	fx.malformedReview.Store(false)
	fx.failOpenReviews.Store(true)
	fx.openReviewsHits.Store(0)

	screen := &recordingScreen{w: 120, h: 32}
	keys := make(chan Key, 32)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval:   25 * time.Millisecond,
			MetricsRetryDelay: 35 * time.Millisecond,
		})
	}()

	diag := func() string { return screen.LastFrame() }

	// 1. Main view & ViewRequest must NEVER hit stats reviews.
	waitUntilCond(t, "initial overview", func() bool { return fx.overviewHits.Load() >= 2 }, diag)
	if fx.openReviewsHits.Load() != 0 || fx.doneReviewsHits.Load() != 0 {
		t.Fatalf("ViewMain fetched stats reviews prematurely: open=%d done=%d", fx.openReviewsHits.Load(), fx.doneReviewsHits.Load())
	}
	keys <- Key{Code: KeyEnter} // open active ViewRequest
	waitUntilCond(t, "active ViewRequest loaded", func() bool {
		return fx.openMetricsHits.Load() >= 1 && strings.Contains(screen.LastFrame(), "ДЕТАЛИ ЗАПРОСА")
	}, diag)
	if fx.openReviewsHits.Load() != 0 {
		t.Fatalf("ViewRequest fetched stats reviews before opening report: got %d", fx.openReviewsHits.Load())
	}

	// 2. Open ViewRequestReport while stats reviews returns 503:
	//    main summary must render, reviews error must be isolated, retries must cap at maxAutoMetricsRetries without re-querying stats request!
	metricsBeforeReport := fx.openMetricsHits.Load()
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitUntilCond(t, "report main summary + isolated reviews error + retry cap", func() bool {
		f := screen.LastFrame()
		return fx.openReviewsHits.Load() == maxAutoMetricsRetries &&
			strings.Contains(f, "Токены ACP: 7777") &&
			strings.Contains(f, "Не удалось загрузить отчёт ревью (stats reviews)")
	}, diag)
	if got := fx.openMetricsHits.Load(); got != metricsBeforeReport+1 {
		t.Fatalf("reviews-only retries must not re-fetch healthy stats request: got %d want %d", got, metricsBeforeReport+1)
	}
	baseOv := fx.overviewHits.Load()
	waitUntilCond(t, "ticks past retry cap", func() bool { return fx.overviewHits.Load() >= baseOv+4 }, diag)
	if got := fx.openReviewsHits.Load(); got != maxAutoMetricsRetries {
		t.Fatalf("reviews auto-retries exceeded cap %d: got %d", maxAutoMetricsRetries, got)
	}

	// 3. Recover reviews via manual 'r', then induce transient reviews 503 on material change -> must keep previous review data!
	fx.failOpenReviews.Store(false)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntilCond(t, "manual r recovered reviews", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Токены revmux (отдельно): 5100 (1/1 раунд.)") &&
			strings.Contains(f, "блок. замечаний: 1")
	}, diag)
	fx.failOpenReviews.Store(true)
	fx.openTurns.Store(2) // triggers fingerprint change
	waitUntilCond(t, "stale review retained on transient 503", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Не удалось обновить отчёт ревью") &&
			strings.Contains(f, "блок. замечаний: 1")
	}, diag)

	// 4. Return Esc -> ViewRequest -> Esc -> ViewMain preserving active selection; then open completed request report & verify settled cache!
	keys <- Key{Code: KeyEsc}
	waitUntilCond(t, "returned to ViewRequest", func() bool { return strings.Contains(screen.LastFrame(), "ДЕТАЛИ ЗАПРОСА") }, diag)
	keys <- Key{Code: KeyEsc}
	waitUntilCond(t, "returned to ViewMain with preserved selection", func() bool {
		return strings.Contains(screen.LastFrame(), "> [Альфа] Активный отчёт")
	}, diag)

	keys <- Key{Code: KeyRune, Rune: 'c'}
	keys <- Key{Code: KeyRune, Rune: 'G'}
	keys <- Key{Code: KeyEnter} // ViewRequest for doneReq
	waitUntilCond(t, "done ViewRequest loaded", func() bool { return strings.Contains(screen.LastFrame(), "Закрытый отчёт") }, diag)
	keys <- Key{Code: KeyEnter} // Enter on ViewRequest opens ViewRequestReport!
	waitUntilCond(t, "done ViewRequestReport loaded", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") &&
			strings.Contains(f, "Токены revmux (отдельно): 4400 (1/1 раунд.)") &&
			strings.Contains(f, "блок. замечаний: 0")
	}, diag)
	doneRevAfterOpen := fx.doneReviewsHits.Load()
	doneMetAfterOpen := fx.doneMetricsHits.Load()
	baseOv = fx.overviewHits.Load()
	waitUntilCond(t, "4+ ticks on settled done report", func() bool { return fx.overviewHits.Load() >= baseOv+4 }, diag)
	if fx.doneReviewsHits.Load() != doneRevAfterOpen || fx.doneMetricsHits.Load() != doneMetAfterOpen {
		t.Fatalf("settled done report re-fetched automatically: metrics=%d/%d reviews=%d/%d",
			fx.doneMetricsHits.Load(), doneMetAfterOpen, fx.doneReviewsHits.Load(), doneRevAfterOpen)
	}

	// Return to ViewRequest and reopen report -> must serve from doneReportCache (0 extra HTTP hits)!
	keys <- Key{Code: KeyEsc}
	waitUntilCond(t, "back to done ViewRequest", func() bool { return strings.Contains(screen.LastFrame(), "ДЕТАЛИ ЗАПРОСА") }, diag)
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitUntilCond(t, "reopened cached done report", func() bool { return strings.Contains(screen.LastFrame(), "ВРЕМЯ И РЕВЬЮ") }, diag)
	if fx.doneReviewsHits.Load() != doneRevAfterOpen {
		t.Fatalf("reopened settled done report bypassed cache: reviews hits=%d want %d", fx.doneReviewsHits.Load(), doneRevAfterOpen)
	}
	// Esc -> Esc back to ViewMain must preserve selection on the completed request!
	keys <- Key{Code: KeyEsc}
	keys <- Key{Code: KeyEsc}
	waitUntilCond(t, "back to ViewMain preserving done request selection", func() bool {
		return strings.Contains(screen.LastFrame(), "> [Альфа] Закрытый отчёт")
	}, diag)

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

type settlingReportFixture struct {
	overviewHits    atomic.Int32
	metricsHits     atomic.Int32
	reviewsHits     atomic.Int32
	closingTurnOpen atomic.Bool
}

func (f *settlingReportFixture) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testSecretToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	asOf := time.Date(2026, 12, 16, 11, 0, int(f.overviewHits.Load()%50), 0, time.UTC).Format(time.RFC3339Nano)

	switch r.URL.Path {
	case "/v1/overview":
		f.overviewHits.Add(1)
		_ = enc.Encode(store.OverviewReport{
			AsOf:           asOf,
			Projects:       []store.OverviewProject{{ID: testProjID, Name: "Альфа", ReviewMode: domain.ReviewModeRevmux, HasRequests: true}},
			OpenRequests:   []store.OverviewOpenRequest{},
			QueuedRequests: []store.OverviewOpenRequest{},
			DoneRequests: []store.OverviewDoneRequest{{
				ID: testDoneReqID, ProjectID: testProjID, Goal: "Закрывается последний ход", State: "done", HasSummary: true, CreatedAt: "2026-12-16T10:50:00Z",
			}},
			OpenQuestions: []store.OverviewQuestion{},
			Blockers:      []store.OverviewBlocker{},
		})
	case "/acp/v1/requests/" + testDoneReqID:
		_ = enc.Encode(domain.Request{
			ID: testDoneReqID, ProjectID: testProjID, Goal: "Закрывается последний ход", State: "done",
			ReviewRequired: true, Result: &domain.RequestResult{Summary: "Готово"},
		})
	case "/v1/stats/requests/" + testDoneReqID:
		f.metricsHits.Add(1)
		_ = enc.Encode(f.metricsReport(asOf))
	case "/v1/stats/requests/" + testDoneReqID + "/reviews":
		f.reviewsHits.Add(1)
		_ = enc.Encode(f.reviewsReport(asOf))
	case "/acp/v1/events":
		_ = enc.Encode(map[string]any{"instance_id": testInstID, "items": []any{}, "next_after": 0, "has_more": false})
	default:
		_ = enc.Encode(map[string]any{"items": []any{}, "next_after": 0})
	}
}

func (f *settlingReportFixture) metricsReport(asOf string) store.RequestMetricsReport {
	rep := store.RequestMetricsReport{
		ProjectID: testProjID, RequestID: testDoneReqID, Window: store.MetricsWindow{AsOf: asOf},
		Flow: store.RequestFlow{State: "done", LeadTimeMS: ptrInt64(120_000), QueueTimeTotalMS: ptrInt64(2_000)},
	}
	if f.closingTurnOpen.Load() {
		rep.Live.Running = []store.LiveRunningItem{{Role: domain.Coordinator}}
		rep.Effort.Total = store.EffortMetric{ClaimedTurns: 2, OpenTurns: 1, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(61_000), TotalMS: ptrInt64(61_000)}
		rep.Reliability.OpenTurns = 1
		rep.Usage = store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(6000), ReportedTurns: 1, MissingTurns: 1, TotalTurns: 2}}
		return rep
	}
	rep.Effort.Total = store.EffortMetric{ClaimedTurns: 2, OpenTurns: 0, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(75_000), TotalMS: ptrInt64(75_000)}
	rep.Usage = store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(8500), ReportedTurns: 2, TotalTurns: 2}}
	return rep
}

func (f *settlingReportFixture) reviewsReport(asOf string) store.RequestReviewsMetricsReport {
	openTurns := 0
	afterDur := int64(15_000)
	afterTok := store.UsageCounter{Total: ptrInt64(2500), ReportedTurns: 1, TotalTurns: 1}
	totDur := int64(75_000)
	totTok := store.UsageCounter{Total: ptrInt64(8500), ReportedTurns: 2, TotalTurns: 2}
	if f.closingTurnOpen.Load() {
		openTurns = 1
		afterDur = 1_000
		afterTok = store.UsageCounter{Total: nil, ReportedTurns: 0, MissingTurns: 1, TotalTurns: 1}
		totDur = 61_000
		totTok = store.UsageCounter{Total: ptrInt64(6000), ReportedTurns: 1, MissingTurns: 1, TotalTurns: 2}
	}
	return store.RequestReviewsMetricsReport{
		ProjectID: testProjID, RequestID: testDoneReqID, RequestState: "done", ReviewRequired: true,
		Window: store.MetricsWindow{AsOf: asOf},
		Revmux: store.RequestReviewRevmuxSummary{
			TotalRounds: 1, ActiveRounds: 0,
			ByTelemetryStatus: map[string]int{string(domain.RequestReviewTelemetryComplete): 1},
			DurationMS:        store.RevmuxCounter{Total: ptrInt64(2000), ReportedRounds: 1, TotalRounds: 1},
			Tokens:            store.RevmuxCounter{Total: ptrInt64(5000), ReportedRounds: 1, TotalRounds: 1},
		},
		Rounds: []store.RequestReviewRoundMetrics{{
			ReviewID: "ffffffff-ffff-4fff-8fff-ffffffffffff", Round: 1, Cycle: 1, Profile: "hybrid",
			State: domain.RequestReviewPassed, GatePassed: ptrBool(true), GatingCount: ptrInt(0), DaemonDurationMS: ptrInt64(2100),
			Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, DurationMS: ptrInt64(2000), Tokens: ptrInt64(5000)},
		}},
		ACP: store.RequestReviewACPSummary{
			Totals: store.RequestReviewACPTotals{
				Effort:      store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, OpenTurns: openTurns, KnownDurationTurns: 2, WallClockActiveMS: &totDur, TotalMS: &totDur}},
				Reliability: store.ReliabilityMetrics{OpenTurns: openTurns},
				Usage:       store.UsageMetrics{ACPTurns: 2, TotalTokens: totTok},
			},
			Intervals: []store.RequestReviewACPInterval{
				{
					Kind: store.ReviewIntervalBeforeFirstReview, BeforeRound: ptrInt(1),
					Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(60_000), TotalMS: ptrInt64(60_000)}},
					Usage:  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(6000), ReportedTurns: 1, TotalTurns: 1}},
				},
				{
					Kind: store.ReviewIntervalAfterLastReview, AfterRound: ptrInt(1),
					Effort: store.RoleEffortSummary{
						Total:       store.EffortMetric{ClaimedTurns: 1, OpenTurns: openTurns, KnownDurationTurns: 1, WallClockActiveMS: &afterDur, TotalMS: &afterDur},
						Coordinator: store.EffortMetric{ClaimedTurns: 1, OpenTurns: openTurns, KnownDurationTurns: 1, WallClockActiveMS: &afterDur, TotalMS: &afterDur},
					},
					Reliability: store.ReliabilityMetrics{OpenTurns: openTurns},
					Usage:       store.UsageMetrics{ACPTurns: 1, TotalTokens: afterTok},
				},
			},
		},
	}
}

// TestRunnerRequestReportSettlingOpenTurnOnDoneAndReopen protects against the
// long-session race where a request is already "done" with ActiveRounds=0 while
// the coordinator's closing ACP turn is still open in both stats request and
// stats reviews. On an unchanged "done" overview, the runner must re-read BOTH
// endpoints until OpenTurns reaches 0, never cache the stale pre-close review
// timeline, and serve the settled final timeline across close/reopen.
func TestRunnerRequestReportSettlingOpenTurnOnDoneAndReopen(t *testing.T) {
	fx := &settlingReportFixture{}
	fx.closingTurnOpen.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(fx.handle))
	defer srv.Close()

	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &recordingScreen{w: 130, h: 32}
	keys := make(chan Key, 32)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval:   25 * time.Millisecond,
			MetricsRetryDelay: 35 * time.Millisecond,
		})
	}()

	diag := func() string { return screen.LastFrame() }
	waitUntilCond(t, "overview loaded", func() bool { return fx.overviewHits.Load() >= 1 }, diag)

	// Expand done, open ViewRequest, open ViewRequestReport while closing turn is still open.
	keys <- Key{Code: KeyRune, Rune: 'c'}
	keys <- Key{Code: KeyRune, Rune: 'G'}
	keys <- Key{Code: KeyEnter}
	waitUntilCond(t, "done ViewRequest loaded", func() bool { return strings.Contains(screen.LastFrame(), "ДЕТАЛИ ЗАПРОСА") }, diag)
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitUntilCond(t, "provisional report with open closing turn", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Итоговые данные ещё подтверждаются") &&
			strings.Contains(f, "После раунда 1 (ACP): активно 1с") &&
			strings.Contains(f, "н/д (0/1 ход.)")
	}, diag)

	// Closing coordinator turn now finishes while overview remains unchanged ("done").
	fx.closingTurnOpen.Store(false)
	waitUntilCond(t, "both summary and review timeline settle to final values", func() bool {
		f := screen.LastFrame()
		return !strings.Contains(f, "Итоговые данные ещё подтверждаются") &&
			strings.Contains(f, "Токены ACP: 8500 (2/2 ход.)") &&
			strings.Contains(f, "После раунда 1 (ACP): активно 15с") &&
			strings.Contains(f, "токены 2500 (1/1 ход.)")
	}, diag)

	settledMetrics := fx.metricsHits.Load()
	settledReviews := fx.reviewsHits.Load()
	baseOv := fx.overviewHits.Load()
	waitUntilCond(t, "no extra fetches after settlement", func() bool { return fx.overviewHits.Load() >= baseOv+4 }, diag)
	if fx.metricsHits.Load() != settledMetrics || fx.reviewsHits.Load() != settledReviews {
		t.Fatalf("settled done report continued polling: metrics=%d/%d reviews=%d/%d",
			fx.metricsHits.Load(), settledMetrics, fx.reviewsHits.Load(), settledReviews)
	}

	// Close and reopen report: must hit cache (0 extra requests) AND retain the final settled timeline!
	keys <- Key{Code: KeyEsc}
	waitUntilCond(t, "returned to ViewRequest", func() bool { return strings.Contains(screen.LastFrame(), "ДЕТАЛИ ЗАПРОСА") }, diag)
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitUntilCond(t, "reopened cached report preserves final settled timeline", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") &&
			strings.Contains(f, "Токены ACP: 8500 (2/2 ход.)") &&
			strings.Contains(f, "После раунда 1 (ACP): активно 15с") &&
			strings.Contains(f, "токены 2500 (1/1 ход.)")
	}, diag)
	if fx.reviewsHits.Load() != settledReviews {
		t.Fatalf("reopened settled report bypassed cache: reviews=%d want %d", fx.reviewsHits.Load(), settledReviews)
	}

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

// TestRequestReportRejectsEmptyMetricsPayloadPreservingReviews protects against
// false zeros when GET /v1/stats/requests/{id} returns HTTP 200 with an empty
// "{}" object: the main summary section must report an error instead of drawing
// zero waits/returns/owner answers, while valid stats reviews stays intact.
func TestRequestReportRejectsEmptyMetricsPayloadPreservingReviews(t *testing.T) {
	asOf := time.Date(2026, 12, 16, 11, 10, 0, 0, time.UTC).Format(time.RFC3339Nano)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/stats/requests/" + testDoneReqID:
			_, _ = w.Write([]byte(`{}`))
		case "/v1/stats/requests/" + testDoneReqID + "/reviews":
			_ = json.NewEncoder(w).Encode(store.RequestReviewsMetricsReport{
				ProjectID: testProjID, RequestID: testDoneReqID, RequestState: "done", ReviewRequired: true,
				Window: store.MetricsWindow{AsOf: asOf},
				Revmux: store.RequestReviewRevmuxSummary{
					TotalRounds: 1, ByTelemetryStatus: map[string]int{string(domain.RequestReviewTelemetryComplete): 1},
					DurationMS: store.RevmuxCounter{Total: ptrInt64(2100), ReportedRounds: 1, TotalRounds: 1},
					Tokens:     store.RevmuxCounter{Total: ptrInt64(4800), ReportedRounds: 1, TotalRounds: 1},
				},
				Rounds: []store.RequestReviewRoundMetrics{{
					ReviewID: "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", Round: 1, Cycle: 1, Profile: "hybrid",
					State: domain.RequestReviewPassed, GatePassed: ptrBool(true), GatingCount: ptrInt(0), DaemonDurationMS: ptrInt64(2200),
					Revmux: domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, DurationMS: ptrInt64(2100), Tokens: ptrInt64(4800)},
				}},
				ACP: store.RequestReviewACPSummary{
					Totals: store.RequestReviewACPTotals{
						Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(40_000), TotalMS: ptrInt64(40_000)}},
						Usage:  store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(7100), ReportedTurns: 2, TotalTurns: 2}},
					},
					Intervals: []store.RequestReviewACPInterval{{
						Kind: store.ReviewIntervalBeforeFirstReview, BeforeRound: ptrInt(1),
						Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(40_000), TotalMS: ptrInt64(40_000)}},
						Usage:  store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(7100), ReportedTurns: 2, TotalTurns: 2}},
					}},
				},
			})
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

	rep := client.FetchRequestReport(t.Context(), testDoneReqID, "Альфа", "Проверка пустого ответа")
	if rep.Metrics != nil || rep.MetricsError == "" {
		t.Fatalf("empty {} stats request must fail validation as MetricsError, got metrics=%+v err=%q", rep.Metrics, rep.MetricsError)
	}
	if rep.Reviews == nil || rep.ReviewsError != "" {
		t.Fatalf("valid stats reviews must be preserved when stats request is empty: reviews=%+v err=%q", rep.Reviews, rep.ReviewsError)
	}

	s := NewState(srv.URL)
	s.Views = append(s.Views, ViewFrame{Kind: ViewRequestReport, Report: &rep})
	frame := strings.Join(RenderPlainLines(s, 130, 32, time.Date(2026, 12, 16, 11, 10, 0, 0, time.UTC)), "\n")
	for _, want := range []string{
		"Не удалось загрузить основную сводку (stats request)",
		"Итого ACP (из stats reviews): активно 40с · ходов 2 · токены 7100 (2/2 ход.)",
		"Раунд 1 (hybrid): пройдено · блок. замечаний: 0",
		"токены revmux: 4800",
	} {
		if !strings.Contains(frame, want) {
			t.Fatalf("missing %q in empty-metrics fallback report:\n%s", want, frame)
		}
	}
	for _, forbidden := range []string{
		"Ожидание: решения 0с",
		"Карточки: отправок на ревью 0",
		"От имени владельца: решений 0",
	} {
		if strings.Contains(frame, forbidden) {
			t.Fatalf("empty {} stats request rendered false zero %q:\n%s", forbidden, frame)
		}
	}
}
