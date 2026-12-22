package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const reportQuestionTextMarker = "СКРЫТЫЙ_ТЕКСТ_ВОПРОСА"

var reportQuestionsAsOf = time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)

var reportFrameANSI = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

// plainFrame removes the ANSI styling of a recorded frame and joins wrapped
// lines, so assertions are independent of styling and terminal width. A
// styled line that wraps carries its escape sequences at the break.
func plainFrame(frame string) string {
	return flattenFrame(reportFrameANSI.ReplaceAllString(frame, " "))
}

// reportClock renders a fixture offset the way the report does for questions
// read at the given snapshot: a time of day, with the calendar date when the
// event falls on another local day than that snapshot. Tests must follow the
// same rule, because the local day of a fixture time depends on the time zone
// of the machine.
func reportClock(questionsSnapshot time.Time, d time.Duration) string {
	return markClock{ref: questionsSnapshot}.at(reportQuestionsAsOf.Add(d))
}

// reportQuestionsFixture serves a live and a completed request whose decision
// history can fail independently of stats request and stats reviews. Question,
// option, and choice text carry markers that must never reach the screen.
// Stats reviews is read after stats request and carries a later snapshot.
type reportQuestionsFixture struct {
	overviewHits  atomic.Int32
	turns         atomic.Int32
	countQuestion atomic.Bool
	// snapshotShift moves the stats request snapshot forward in seconds, and
	// autoAdvance moves it one second further on every overview tick.
	snapshotShift atomic.Int32
	autoAdvance   atomic.Bool
	// liveAnswered makes stats request report question B as answered.
	liveAnswered atomic.Bool
	// liveQuestionAnswered makes requests decisions report question B as
	// answered three minutes after it was asked.
	liveQuestionAnswered atomic.Bool
	// doneClosingTurn leaves a closing coordinator turn open on the completed
	// request, so its report keeps settling.
	doneClosingTurn atomic.Bool

	liveMetrics      atomic.Int32
	liveReviews      atomic.Int32
	liveQuestions    atomic.Int32
	failLiveMetrics  atomic.Bool
	failLiveQuestion atomic.Bool

	doneMetrics      atomic.Int32
	doneReviews      atomic.Int32
	doneQuestions    atomic.Int32
	failDoneQuestion atomic.Bool
}

func (f *reportQuestionsFixture) snapshot() time.Time {
	shift := f.snapshotShift.Load()
	if f.autoAdvance.Load() {
		shift += f.overviewHits.Load() % 3600
	}
	return reportQuestionsAsOf.Add(time.Duration(shift) * time.Second)
}

func reportDecisionPage(w http.ResponseWriter, decisions []domain.RequestDecision) {
	_ = json.NewEncoder(w).Encode(struct {
		Items     []domain.RequestDecision `json:"items"`
		NextAfter int64                    `json:"next_after"`
	}{Items: decisions})
}

// liveQuestionDecisions has question A answered (asked 10m, answered 8m before
// the base snapshot) and question B asked 5m before it. B is open until the
// owner answers it; the answered and the open wait do not overlap, so the
// de-overlapped decision wait is 2m plus the open wait of B.
func liveQuestionDecisions(answered bool) []domain.RequestDecision {
	at := func(d time.Duration) string { return reportQuestionsAsOf.Add(d).Format(time.RFC3339Nano) }
	b := domain.RequestDecision{
		ID: testQuestionB, RequestID: testLiveReqID, Author: domain.Coordinator, Recipient: domain.RequestOwner,
		Question: "Ещё вопрос " + reportQuestionTextMarker, Options: []string{"Да", "Нет"},
		Recommendation: "Да", CreatedAt: at(-5 * time.Minute),
	}
	if answered {
		b.Choice, b.AnsweredBy, b.AnsweredAt = "Да", domain.RequestOwner, at(-2*time.Minute)
	}
	return []domain.RequestDecision{
		{
			ID: testQuestionA, RequestID: testLiveReqID, Author: domain.Coordinator, Recipient: domain.RequestOwner,
			Question: "Подход " + reportQuestionTextMarker, Scope: "UI", Options: []string{"Вариант А", "Вариант Б"},
			Recommendation: "Вариант А", Choice: "Вариант Б", AnsweredBy: domain.RequestOwner,
			CreatedAt: at(-10 * time.Minute), AnsweredAt: at(-8 * time.Minute),
		},
		b,
	}
}

func doneQuestionDecisions() []domain.RequestDecision {
	at := func(d time.Duration) string { return reportQuestionsAsOf.Add(d).Format(time.RFC3339Nano) }
	return []domain.RequestDecision{{
		ID: testQuestionA, RequestID: testDoneReqID, Author: domain.Coordinator, Recipient: domain.RequestOwner,
		Question: "Формат " + reportQuestionTextMarker, Options: []string{"JSON", "YAML"}, Recommendation: "JSON",
		Choice: "JSON", AnsweredBy: domain.RequestOwner, CreatedAt: at(-10 * time.Minute), AnsweredAt: at(-9 * time.Minute),
	}}
}

func (f *reportQuestionsFixture) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testSecretToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	snapshot := f.snapshot()
	asOf := snapshot.Format(time.RFC3339Nano)
	// Stats reviews is read after stats request, so its snapshot is later.
	reviewsAsOf := snapshot.Add(time.Minute).Format(time.RFC3339Nano)
	turns := int(f.turns.Load())
	switch r.URL.Path {
	case "/v1/overview":
		f.overviewHits.Add(1)
		_ = enc.Encode(store.OverviewReport{
			AsOf:     asOf,
			Projects: []store.OverviewProject{{ID: testProjID, Name: "Альфа", ReviewMode: domain.ReviewModeRevmux, HasRequests: true, OpenCount: 1}},
			OpenRequests: []store.OverviewOpenRequest{{
				ID: testLiveReqID, ProjectID: testProjID, Goal: "Активный отчёт", State: "in_progress",
				ReviewRequired: true, CreatedAt: "2026-12-16T10:59:00Z",
				Usage: store.OverviewUsage{ACPTurns: turns},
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
		f.liveMetrics.Add(1)
		if f.failLiveMetrics.Load() {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		answered, open := 1, 1
		// A waits 2m; B is open since 5m before the base snapshot and keeps
		// waiting as the snapshot moves on.
		waitMS := int64(7*60_000) + snapshot.Sub(reportQuestionsAsOf).Milliseconds()
		if f.liveAnswered.Load() {
			// B answered 3m after it was asked.
			answered, open, waitMS = 2, 0, 5*60_000
		}
		_ = enc.Encode(store.RequestMetricsReport{
			ProjectID: testProjID, RequestID: testLiveReqID, Window: store.MetricsWindow{AsOf: asOf},
			Flow:   store.RequestFlow{State: "in_progress", OpenElapsedMS: ptrInt64(60_000), QueueTimeTotalMS: ptrInt64(1_000)},
			Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: turns, KnownDurationTurns: turns, WallClockActiveMS: ptrInt64(35_000), TotalMS: ptrInt64(50_000)}},
			Waits:  store.WaitMetric{OwnerDecisionWaitMS: waitMS, CombinedHumanWaitMS: waitMS},
			Autonomy: store.RequestAutonomyMetrics{
				OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: answered, OwnerDecisionsOpenAtEnd: open,
			},
			Usage: store.UsageMetrics{ACPTurns: turns, TotalTokens: store.UsageCounter{Total: ptrInt64(7777), ReportedTurns: 1, TotalTurns: 1}},
		})
	case "/v1/stats/requests/" + testLiveReqID + "/reviews":
		f.liveReviews.Add(1)
		_ = enc.Encode(store.RequestReviewsMetricsReport{
			ProjectID: testProjID, RequestID: testLiveReqID, RequestState: "in_progress", ReviewRequired: true,
			Window: store.MetricsWindow{AsOf: reviewsAsOf},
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
	case "/acp/v1/requests/" + testLiveReqID + "/decisions":
		if f.countQuestion.Load() {
			f.liveQuestions.Add(1)
		}
		if f.failLiveQuestion.Load() {
			http.Error(w, "decisions unavailable", http.StatusServiceUnavailable)
			return
		}
		reportDecisionPage(w, liveQuestionDecisions(f.liveQuestionAnswered.Load()))
	case "/v1/stats/requests/" + testDoneReqID:
		f.doneMetrics.Add(1)
		_ = enc.Encode(f.doneMetricsReport(asOf))
	case "/v1/stats/requests/" + testDoneReqID + "/reviews":
		f.doneReviews.Add(1)
		_ = enc.Encode(f.doneReviewsReport(reviewsAsOf))
	case "/acp/v1/requests/" + testDoneReqID + "/decisions":
		if f.countQuestion.Load() {
			f.doneQuestions.Add(1)
		}
		if f.failDoneQuestion.Load() {
			http.Error(w, "decisions unavailable", http.StatusServiceUnavailable)
			return
		}
		reportDecisionPage(w, doneQuestionDecisions())
	case "/acp/v1/events":
		_ = enc.Encode(map[string]any{"instance_id": testInstID, "items": []any{}, "next_after": 0, "has_more": false})
	default:
		_ = enc.Encode(map[string]any{"items": []any{}, "next_after": 0})
	}
}

// doneMetricsReport is the stats request of the completed request: question A
// answered after a wait of 1m. While the closing coordinator turn is open the
// report keeps settling.
func (f *reportQuestionsFixture) doneMetricsReport(asOf string) store.RequestMetricsReport {
	metrics := store.RequestMetricsReport{
		ProjectID: testProjID, RequestID: testDoneReqID, Window: store.MetricsWindow{AsOf: asOf},
		Flow:   store.RequestFlow{State: "done", LeadTimeMS: ptrInt64(120_000), QueueTimeTotalMS: ptrInt64(2_000)},
		Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(80_000), TotalMS: ptrInt64(80_000)}},
		Waits:  store.WaitMetric{OwnerDecisionWaitMS: 60_000, CombinedHumanWaitMS: 60_000},
		Autonomy: store.RequestAutonomyMetrics{
			OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 0,
		},
		Usage: store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(9900), ReportedTurns: 2, TotalTurns: 2}},
	}
	if f.doneClosingTurn.Load() {
		metrics.Live.Running = []store.LiveRunningItem{{Role: domain.Coordinator}}
		metrics.Effort.Total = store.EffortMetric{ClaimedTurns: 2, OpenTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(61_000), TotalMS: ptrInt64(61_000)}
		metrics.Reliability.OpenTurns = 1
	}
	return metrics
}

// doneReviewsReport is the stats reviews of the completed request, carrying
// the same open closing turn as its stats request.
func (f *reportQuestionsFixture) doneReviewsReport(asOf string) store.RequestReviewsMetricsReport {
	openTurns := 0
	if f.doneClosingTurn.Load() {
		openTurns = 1
	}
	return store.RequestReviewsMetricsReport{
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
			Totals: store.RequestReviewACPTotals{
				Effort:      store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, OpenTurns: openTurns, KnownDurationTurns: 2}},
				Reliability: store.ReliabilityMetrics{OpenTurns: openTurns},
			},
			Intervals: []store.RequestReviewACPInterval{{Kind: store.ReviewIntervalBeforeFirstReview, BeforeRound: ptrInt(1)}},
		},
	}
}

func newReportQuestionsClient(t *testing.T, fx *reportQuestionsFixture) *Client {
	t.Helper()
	srv := localtest.NewServer(t, http.HandlerFunc(fx.handle))
	t.Cleanup(srv.Close)
	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func runReportQuestionsTUI(t *testing.T, fx *reportQuestionsFixture, height int) (screen *recordingScreen, keys chan Key, runDone <-chan error) {
	t.Helper()
	client := newReportQuestionsClient(t, fx)
	screen = &recordingScreen{w: 120, h: height}
	keys = make(chan Key, 32)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval:    15 * time.Millisecond,
			MetricsRetryDelay:  15 * time.Millisecond,
			ReportLiveInterval: 45 * time.Millisecond,
		})
	}()
	return screen, keys, done
}

var reportOpenLive = []Key{{Code: KeyEnter}}

var reportOpenDone = []Key{{Code: KeyRune, Rune: 'c'}, {Code: KeyRune, Rune: 'G'}, {Code: KeyEnter}}

// openRequestReport opens the «Время и ревью» report of the request selected
// by openKeys and starts counting the decisions reads of the report alone.
//
// The request detail reads the same decisions endpoint for its own list, and
// its header is rendered before that read has finished. The report is therefore
// opened only once the detail is fully loaded and has settled, and prepare
// (which typically starts a failure) runs only then, so a detail read is never
// counted as a report read.
func openRequestReport(t *testing.T, fx *reportQuestionsFixture, screen *recordingScreen, keys chan Key, openKeys []Key, prepare func()) func() string {
	t.Helper()
	diag := func() string { return screen.LastFrame() }
	waitUntilCond(t, "initial overview", func() bool {
		return fx.overviewHits.Load() >= 2 && screenContainsAll(screen, "> [Альфа] Активный отчёт", "ЗАВЕРШЁННЫЕ (1)")
	}, diag)
	for _, k := range openKeys {
		keys <- k
	}
	waitUntilCond(t, "request detail loaded", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Состояние:") && !strings.Contains(f, "Загрузка данных запроса")
	}, diag)
	settled := fx.overviewHits.Load()
	waitUntilCond(t, "request detail settled", func() bool { return fx.overviewHits.Load() >= settled+3 }, diag)
	prepare()
	fx.countQuestion.Store(true)
	keys <- Key{Code: KeyRune, Rune: 't'}
	return diag
}

func quitReportTUI(t *testing.T, keys chan Key, runDone <-chan error) {
	t.Helper()
	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

// waitOverviewTicks lets a number of automatic refreshes pass.
func waitOverviewTicks(t *testing.T, fx *reportQuestionsFixture, n int32, diag func() string) {
	t.Helper()
	base := fx.overviewHits.Load()
	waitUntilCond(t, "overview ticks", func() bool { return fx.overviewHits.Load() >= base+n }, diag)
}

// TestRunnerRequestReportQuestionsIndependentFailureRecoveryAndContent
// protects the question timeline of the «Время и ревью» report:
//  1. a failing decisions read is isolated: the summary and the review timeline
//     stay visible, the questions section reports its own error, and its
//     automatic retries stop at the cap while healthy sections keep polling;
//  2. manual 'r' recovers it and a later transient failure keeps the previous
//     marks as stale data;
//  3. only identifiers and times reach the screen: question, option, and
//     choice text served by the daemon never appear.
func TestRunnerRequestReportQuestionsIndependentFailureRecoveryAndContent(t *testing.T) {
	fx := &reportQuestionsFixture{}
	screen, keys, runDone := runReportQuestionsTUI(t, fx, 32)
	diag := openRequestReport(t, fx, screen, keys, reportOpenLive, func() { fx.failLiveQuestion.Store(true) })
	at := func(d time.Duration) string { return reportClock(reportQuestionsAsOf, d) }

	// 1. The report was opened while decisions returned 503.
	waitUntilCond(t, "isolated questions error with summary and review timeline intact", func() bool {
		f := screen.LastFrame()
		return fx.liveQuestions.Load() == maxAutoMetricsRetries &&
			strings.Contains(f, "Не удалось загрузить вопросы владельцу (requests decisions)") &&
			strings.Contains(f, "Раунд 1 (hybrid)") &&
			strings.Contains(f, "Токены ACP: 7777")
	}, diag)
	if strings.Contains(screen.LastFrame(), "не задавали") || strings.Contains(screen.LastFrame(), "загрузка…") {
		t.Fatalf("a failed questions read must not look like absence or loading:\n%s", screen.LastFrame())
	}
	// Healthy stats request keeps its live cadence across the next backoff
	// window, but the exhausted questions error cap is never bypassed.
	metricsAtCap := fx.liveMetrics.Load()
	waitUntilCond(t, "live ticks past the next backoff window", func() bool {
		return fx.liveMetrics.Load() >= metricsAtCap+6
	}, diag)
	if got := fx.liveQuestions.Load(); got != maxAutoMetricsRetries {
		t.Fatalf("questions auto-retries exceeded cap %d while other sections kept polling: got %d", maxAutoMetricsRetries, got)
	}

	// 2. Manual 'r' recovers the questions; the timeline then shows each event
	// by its own time and reconciles the waits with the total.
	fx.failLiveQuestion.Store(false)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntilCond(t, "manual r recovered questions", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Вопросы владельцу: 2 · с ответом 1 · открыто 1") &&
			strings.Contains(f, "перекрытий нет, сумма равна общему ожиданию решений 7м 00с.")
	}, diag)
	loaded := plainFrame(screen.LastFrame())
	assertFrameOrder(t, loaded,
		"Раунд 1 (hybrid)",
		fmt.Sprintf("Вопрос aaaaaaaa: запрошен %s", at(-10*time.Minute)),
		fmt.Sprintf("Вопрос aaaaaaaa: ответ %s · ожидание 2м 00с", at(-8*time.Minute)),
		fmt.Sprintf("Вопрос bbbbbbbb: запрошен %s · ответа нет", at(-5*time.Minute)),
		fmt.Sprintf("Открыты на снимок %s: bbbbbbbb (ожидание 5м 00с)", at(0)),
	)
	if !strings.Contains(loaded, "Ожидание: решения 7м 00с") {
		t.Fatalf("the summary must keep reporting the de-overlapped decision wait:\n%s", loaded)
	}
	// 3. No dialogue content and no answering participant is rendered.
	assertAbsent(t, loaded, reportQuestionTextMarker, "Вариант", "Не удалось загрузить вопросы", "не сверены")

	// A transient failure on a later material change keeps the previous marks.
	fx.failLiveQuestion.Store(true)
	fx.turns.Add(1)
	waitUntilCond(t, "stale questions retained on transient 503", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Не удалось обновить вопросы") &&
			strings.Contains(f, "(показаны прежние данные") &&
			strings.Contains(f, fmt.Sprintf("Вопрос bbbbbbbb: запрошен %s", at(-5*time.Minute)))
	}, diag)

	quitReportTUI(t, keys, runDone)
}

// TestRunnerRequestReportQuestionsStaleWaitIsNotExtendedToNewerMetrics
// protects the wait of an open question while the summary snapshot moves.
// On an unchanged fingerprint the visible wait advances by itself, because the
// questions are read together with the summary. Once the questions refresh
// fails, the retained list may still show the question as open although the
// summary already counts the answer: its wait then stays at the snapshot the
// questions were read with instead of growing to the newer one.
func TestRunnerRequestReportQuestionsStaleWaitIsNotExtendedToNewerMetrics(t *testing.T) {
	fx := &reportQuestionsFixture{}
	screen, keys, runDone := runReportQuestionsTUI(t, fx, 48)
	diag := openRequestReport(t, fx, screen, keys, reportOpenLive, func() {})
	shifted := reportQuestionsAsOf.Add(2 * time.Minute)
	later := reportQuestionsAsOf.Add(4 * time.Minute)

	// B is open and has waited 5m, read together with the summary.
	waitUntilCond(t, "open question wait read together with the summary", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, fmt.Sprintf("Открыты на снимок %s: bbbbbbbb (ожидание 5м 00с)", reportClock(reportQuestionsAsOf, 0))) &&
			strings.Contains(f, "перекрытий нет, сумма равна общему ожиданию решений 7м 00с.")
	}, diag)

	// The snapshot moves two minutes on while nothing else changes: no
	// material change of the request and no manual refresh. Live polling reads
	// the questions together with the summary, and the visible wait of the
	// open question follows on its own.
	questionsBefore, turnsBefore := fx.liveQuestions.Load(), fx.turns.Load()
	fx.snapshotShift.Store(120)
	waitUntilCond(t, "open wait follows the advancing snapshot", func() bool {
		f := plainFrame(screen.LastFrame())
		return strings.Contains(f, fmt.Sprintf("Открыты на снимок %s: bbbbbbbb (ожидание 7м 00с)", reportClock(shifted, 2*time.Minute))) &&
			strings.Contains(f, "перекрытий нет, сумма равна общему ожиданию решений 9м 00с.")
	}, diag)
	followed := plainFrame(screen.LastFrame())
	assertAbsent(t, followed, "не сверены", "не продлены", "прежние данные")
	if fx.liveQuestions.Load() <= questionsBefore {
		t.Fatal("the questions were not re-read together with the advancing summary")
	}
	if fx.turns.Load() != turnsBefore {
		t.Fatal("the test changed the request fingerprint although the wait must follow on an unchanged one")
	}

	// The questions endpoint starts failing, the owner answers B, and the
	// summary snapshot moves two more minutes on. The next live read brings a
	// new summary while the questions stay the old ones.
	fx.failLiveQuestion.Store(true)
	fx.liveAnswered.Store(true)
	fx.liveQuestionAnswered.Store(true)
	fx.snapshotShift.Store(240)
	waitUntilCond(t, "statuses diverge between retained questions and newer summary", func() bool {
		f := plainFrame(screen.LastFrame())
		return strings.Contains(f, fmt.Sprintf(
			"Вопросы прочитаны на снимок %s, сводка — на снимок %s: в списке задано 2, с ответом 1, открыто 1; в сводке задано 2, с ответом 2, открыто 0.",
			reportClock(shifted, 2*time.Minute), reportClock(shifted, 4*time.Minute))) &&
			strings.Contains(f, fmt.Sprintf("не продлены до снимка %s", reportClock(shifted, 4*time.Minute)))
	}, diag)
	stale := plainFrame(screen.LastFrame())
	assertFrameOrder(t, stale,
		fmt.Sprintf("Вопрос bbbbbbbb: запрошен %s · ответа нет", reportClock(shifted, -5*time.Minute)),
		fmt.Sprintf("Не удалось обновить вопросы: Не удалось загрузить данные с arteld (показаны прежние данные на снимок %s)", reportClock(shifted, 2*time.Minute)),
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1 (прежние данные)",
		fmt.Sprintf("Открыты на снимок %s: bbbbbbbb (ожидание 7м 00с)", reportClock(shifted, 2*time.Minute)),
		fmt.Sprintf("Ожидания открытых вопросов оставлены по снимку вопросов %s", reportClock(shifted, 2*time.Minute)),
	)
	// Extended to the newer snapshot, the wait would read 9m.
	assertAbsent(t, stale, "ожидание 9м 00с", "Сумма ожиданий", "перекрытий нет")

	// Once the questions can be read again, the answer appears where it was
	// given and the waits reconcile with the summary at the new snapshot.
	fx.failLiveQuestion.Store(false)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntilCond(t, "recovered questions show the answer", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Вопросы владельцу: 2 · с ответом 2 · открыто 0") &&
			strings.Contains(f, "перекрытий нет, сумма равна общему ожиданию решений 5м 00с.")
	}, diag)
	recovered := plainFrame(screen.LastFrame())
	assertFrameOrder(t, recovered,
		fmt.Sprintf("Вопрос aaaaaaaa: ответ %s · ожидание 2м 00с", reportClock(later, -8*time.Minute)),
		fmt.Sprintf("Вопрос bbbbbbbb: запрошен %s", reportClock(later, -5*time.Minute)),
		fmt.Sprintf("Вопрос bbbbbbbb: ответ %s · ожидание 3м 00с", reportClock(later, -2*time.Minute)),
	)
	assertAbsent(t, recovered, "не продлены", "Открыты на снимок", "ответа нет", "не сверены", "прежние данные")

	quitReportTUI(t, keys, runDone)
}

// TestRunnerRequestReportQuestionsFollowSettlingSummary protects a completed
// request whose closing ACP turn is still open. Its stats request snapshot
// keeps moving until the turn settles; the questions must follow it in the
// same read, otherwise they lag a tick behind the summary and the report keeps
// switching between two snapshots.
func TestRunnerRequestReportQuestionsFollowSettlingSummary(t *testing.T) {
	fx := &reportQuestionsFixture{}
	fx.doneClosingTurn.Store(true)
	fx.autoAdvance.Store(true)
	screen, keys, runDone := runReportQuestionsTUI(t, fx, 48)
	diag := openRequestReport(t, fx, screen, keys, reportOpenDone, func() {})
	waitUntilCond(t, "done report opened", func() bool {
		return strings.Contains(screen.LastFrame(), "ВРЕМЯ И РЕВЬЮ")
	}, diag)

	// While the turn settles, every read of the summary is accompanied by a
	// read of the questions, and the report always shows one snapshot. Reads
	// are counted from here on: the request detail below polls stats request
	// for its own live timer and never reads the questions.
	metricsAtOpen, questionsAtOpen := fx.doneMetrics.Load(), fx.doneQuestions.Load()
	waitUntilCond(t, "questions follow the settling summary", func() bool {
		f := plainFrame(screen.LastFrame())
		return fx.doneMetrics.Load() >= metricsAtOpen+4 &&
			strings.Contains(f, "перекрытий нет, сумма равна общему ожиданию решений 1м 00с.") &&
			!strings.Contains(f, "не сверены") && !strings.Contains(f, "не продлены")
	}, diag)
	summaryReads := fx.doneMetrics.Load() - metricsAtOpen
	questionReads := fx.doneQuestions.Load() - questionsAtOpen
	// One summary read may be in flight between its own GET and the decisions GET.
	if questionReads < summaryReads-1 {
		t.Fatalf("questions reads (%d) lag behind summary reads (%d) while the report settles", questionReads, summaryReads)
	}

	// Once the turn closes the report settles, and the reads stop.
	fx.doneClosingTurn.Store(false)
	waitUntilCond(t, "report settled after the closing turn", func() bool {
		f := plainFrame(screen.LastFrame())
		return !strings.Contains(f, "Итоговые данные ещё подтверждаются") &&
			strings.Contains(f, "перекрытий нет, сумма равна общему ожиданию решений 1м 00с.")
	}, diag)
	settledMetrics, settledQuestions := fx.doneMetrics.Load(), fx.doneQuestions.Load()
	waitOverviewTicks(t, fx, 6, diag)
	if fx.doneMetrics.Load() != settledMetrics || fx.doneQuestions.Load() != settledQuestions {
		t.Fatalf("settled done report kept polling: metrics=%d/%d questions=%d/%d",
			fx.doneMetrics.Load(), settledMetrics, fx.doneQuestions.Load(), settledQuestions)
	}

	quitReportTUI(t, keys, runDone)
}

// TestRunnerRequestReportQuestionsBoundToStatsRequestSnapshotOnly protects the
// snapshot the open questions are measured against. Only stats request is read
// before the decisions; when it fails there is no preceding snapshot and the
// wait of an open question stays unknown instead of being dated by the later
// snapshot of stats reviews.
func TestRunnerRequestReportQuestionsBoundToStatsRequestSnapshotOnly(t *testing.T) {
	fx := &reportQuestionsFixture{}
	fx.failLiveMetrics.Store(true)
	client := newReportQuestionsClient(t, fx)

	undated := client.FetchRequestReport(t.Context(), testLiveReqID, "Альфа", "Активный отчёт")
	if undated.MetricsError == "" || undated.ReviewsError != "" || undated.QuestionsError != "" || !undated.QuestionsLoaded {
		t.Fatalf("expected a failed stats request beside loaded reviews and questions: %+v", undated)
	}
	if undated.QuestionsAsOf != "" {
		t.Fatalf("without a preceding snapshot the questions must stay undated, got %q (stats reviews is at %q)",
			undated.QuestionsAsOf, undated.Reviews.Window.AsOf)
	}
	frame := renderQuestionReport(&undated, reportQuestionsAsOf)
	// Without any snapshot the marks are rendered against the latest event,
	// which is this ask itself, so it always shows a bare time of day.
	assertFrameOrder(t, frame,
		fmt.Sprintf("Вопрос %s: запрошен %s · ответа нет", ShortID(testQuestionB), reportQuestionsAsOf.Add(-5*time.Minute).Local().Format("15:04:05")),
		"Сводка недоступна: ожидания по вопросам с общим ожиданием не сверены.",
		fmt.Sprintf("Открыты (время снимка неизвестно): %s (ожидание н/д)", ShortID(testQuestionB)),
	)

	// Once stats request answers, the questions are dated by its snapshot and
	// by no later one.
	fx.failLiveMetrics.Store(false)
	dated := client.FetchRequestReport(t.Context(), testLiveReqID, "Альфа", "Активный отчёт")
	if dated.MetricsError != "" || dated.QuestionsAsOf != dated.Metrics.Window.AsOf {
		t.Fatalf("questions must be bound to the stats request snapshot: questions=%q metrics=%q", dated.QuestionsAsOf, dated.Metrics.Window.AsOf)
	}
	if dated.Reviews.Window.AsOf == dated.QuestionsAsOf {
		t.Fatal("the fixture must read stats reviews with a later snapshot for this check to mean anything")
	}
	frame = renderQuestionReport(&dated, reportQuestionsAsOf)
	assertFrameOrder(t, frame,
		"перекрытий нет, сумма равна общему ожиданию решений 7м 00с.",
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание 5м 00с)", reportClock(reportQuestionsAsOf, 0), ShortID(testQuestionB)),
	)
}

// TestRunnerRequestReportQuestionsInSettledDoneCache protects the completed
// report cache: a report whose questions failed to load is never cached as
// settled (reopening reads it again), while a fully loaded one is served from
// the cache together with its question marks.
func TestRunnerRequestReportQuestionsInSettledDoneCache(t *testing.T) {
	fx := &reportQuestionsFixture{}
	screen, keys, runDone := runReportQuestionsTUI(t, fx, 32)
	diag := openRequestReport(t, fx, screen, keys, reportOpenDone, func() { fx.failDoneQuestion.Store(true) })
	at := func(d time.Duration) string { return reportClock(reportQuestionsAsOf, d) }

	waitUntilCond(t, "done report with isolated questions error", func() bool {
		f := screen.LastFrame()
		return fx.doneQuestions.Load() == maxAutoMetricsRetries &&
			strings.Contains(f, "Не удалось загрузить вопросы владельцу (requests decisions)") &&
			strings.Contains(f, "Токены revmux (отдельно): 4400 (1/1 раунд.)")
	}, diag)

	// Not settled: reopening reads the report again instead of replaying an
	// unloaded question timeline from the cache.
	returnToRequest := func(label string) {
		keys <- Key{Code: KeyEsc}
		waitUntilCond(t, label, func() bool { return strings.Contains(screen.LastFrame(), "ДЕТАЛИ ЗАПРОСА") }, diag)
		// The request detail reads the same decisions endpoint for its own
		// list when it becomes current again; let that refresh settle so it is
		// never mistaken for a report read below.
		waitOverviewTicks(t, fx, 4, diag)
	}
	returnToRequest("back to done ViewRequest")
	metricsBeforeReopen := fx.doneMetrics.Load()
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitUntilCond(t, "reopened report re-reads instead of replaying an unloaded timeline", func() bool {
		f := screen.LastFrame()
		return fx.doneMetrics.Load() > metricsBeforeReopen &&
			strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") &&
			strings.Contains(f, "Не удалось загрузить вопросы владельцу (requests decisions)")
	}, diag)

	fx.failDoneQuestion.Store(false)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntilCond(t, "manual r recovered done questions", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Вопросы владельцу: 1 · с ответом 1 · открыто 0") &&
			strings.Contains(f, fmt.Sprintf("Вопрос aaaaaaaa: ответ %s · ожидание 1м 00с", at(-9*time.Minute)))
	}, diag)
	recovered := plainFrame(screen.LastFrame())
	assertFrameOrder(t, recovered,
		fmt.Sprintf("Вопрос aaaaaaaa: запрошен %s", at(-10*time.Minute)),
		fmt.Sprintf("Вопрос aaaaaaaa: ответ %s · ожидание 1м 00с", at(-9*time.Minute)),
	)
	assertAbsent(t, recovered, reportQuestionTextMarker, "JSON", "ответа нет")

	settledQuestions := fx.doneQuestions.Load()
	settledMetrics := fx.doneMetrics.Load()
	waitOverviewTicks(t, fx, 4, diag)
	if fx.doneQuestions.Load() != settledQuestions || fx.doneMetrics.Load() != settledMetrics {
		t.Fatalf("settled done report kept polling: questions=%d metrics=%d/%d",
			fx.doneQuestions.Load(), fx.doneMetrics.Load(), settledMetrics)
	}

	// Settled: reopening is served from the cache together with the marks.
	returnToRequest("back to done ViewRequest with questions")
	cachedQuestions, cachedMetrics := fx.doneQuestions.Load(), fx.doneMetrics.Load()
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitUntilCond(t, "reopened cached done report with question marks", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") &&
			strings.Contains(f, fmt.Sprintf("Вопрос aaaaaaaa: запрошен %s", at(-10*time.Minute)))
	}, diag)
	if fx.doneQuestions.Load() != cachedQuestions || fx.doneMetrics.Load() != cachedMetrics {
		t.Fatalf("reopened settled done report bypassed cache: questions=%d/%d metrics=%d/%d",
			fx.doneQuestions.Load(), cachedQuestions, fx.doneMetrics.Load(), cachedMetrics)
	}

	quitReportTUI(t, keys, runDone)
}
