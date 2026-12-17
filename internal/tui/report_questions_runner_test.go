package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const reportQuestionTextMarker = "СКРЫТЫЙ_ТЕКСТ_ВОПРОСА"

// reportQuestionsFixture serves a live and a completed request whose decision
// history can fail independently of stats request and stats reviews. Question,
// option, and choice text carry markers that must never reach the screen.
type reportQuestionsFixture struct {
	overviewHits  atomic.Int32
	turns         atomic.Int32
	countQuestion atomic.Bool
	// snapshotShift moves the report snapshot of stats request and stats
	// reviews forward in seconds.
	snapshotShift atomic.Int32
	// liveAnswered makes stats request report question B as answered.
	liveAnswered atomic.Bool
	// liveQuestionAnswered makes requests decisions report question B as
	// answered three minutes after it was asked.
	liveQuestionAnswered atomic.Bool

	liveMetrics      atomic.Int32
	liveReviews      atomic.Int32
	liveQuestions    atomic.Int32
	failLiveQuestion atomic.Bool

	doneMetrics      atomic.Int32
	doneReviews      atomic.Int32
	doneQuestions    atomic.Int32
	failDoneQuestion atomic.Bool
}

var reportQuestionsAsOf = time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)

var reportFrameANSI = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

// plainFrame removes the ANSI styling of a recorded frame and joins wrapped
// lines, so assertions are independent of styling and terminal width. A
// styled line that wraps carries its escape sequences at the break.
func plainFrame(frame string) string {
	return flattenFrame(reportFrameANSI.ReplaceAllString(frame, " "))
}

// reportQuestionsClock renders a fixture time the way the report does, in the
// local time zone of the terminal.
func reportQuestionsClock(d time.Duration) string {
	return reportQuestionsAsOf.Add(d).Local().Format("15:04:05")
}

func (f *reportQuestionsFixture) snapshot() time.Time {
	return reportQuestionsAsOf.Add(time.Duration(f.snapshotShift.Load()) * time.Second)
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
// de-overlapped decision wait is 7m with B open and 5m with B answered.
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
	asOf := f.snapshot().Format(time.RFC3339Nano)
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
		answered, open, waitMS := 1, 1, int64(420_000)
		if f.liveAnswered.Load() {
			answered, open, waitMS = 2, 0, 300_000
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
		_ = enc.Encode(store.RequestMetricsReport{
			ProjectID: testProjID, RequestID: testDoneReqID, Window: store.MetricsWindow{AsOf: asOf},
			Flow:   store.RequestFlow{State: "done", LeadTimeMS: ptrInt64(120_000), QueueTimeTotalMS: ptrInt64(2_000)},
			Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(80_000), TotalMS: ptrInt64(80_000)}},
			Waits:  store.WaitMetric{OwnerDecisionWaitMS: 60_000, CombinedHumanWaitMS: 60_000},
			Autonomy: store.RequestAutonomyMetrics{
				OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 0,
			},
			Usage: store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(9900), ReportedTurns: 2, TotalTurns: 2}},
		})
	case "/v1/stats/requests/" + testDoneReqID + "/reviews":
		f.doneReviews.Add(1)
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

func runReportQuestionsTUI(t *testing.T, fx *reportQuestionsFixture, height int) (screen *recordingScreen, keys chan Key, runDone <-chan error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fx.handle))
	t.Cleanup(srv.Close)
	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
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
	waitUntilCond(t, "initial overview", func() bool { return fx.overviewHits.Load() >= 2 }, diag)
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
	diag := openRequestReport(t, fx, screen, keys, []Key{{Code: KeyEnter}}, func() { fx.failLiveQuestion.Store(true) })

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
		fmt.Sprintf("Вопрос aaaaaaaa: запрошен %s", reportQuestionsClock(-10*time.Minute)),
		fmt.Sprintf("Вопрос aaaaaaaa: ответ %s · ожидание 2м 00с", reportQuestionsClock(-8*time.Minute)),
		fmt.Sprintf("Вопрос bbbbbbbb: запрошен %s · ответа нет", reportQuestionsClock(-5*time.Minute)),
		fmt.Sprintf("Открыты на снимок %s: bbbbbbbb (ожидание 5м 00с)", reportQuestionsClock(0)),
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
			strings.Contains(f, fmt.Sprintf("Вопрос bbbbbbbb: запрошен %s", reportQuestionsClock(-5*time.Minute)))
	}, diag)

	quitReportTUI(t, keys, runDone)
}

// TestRunnerRequestReportQuestionsStaleWaitIsNotExtendedToNewerMetrics
// protects the wait of an open question when the questions refresh fails while
// the summary moves on. The retained list still shows the question as open
// although the summary already counts the answer, so its wait must stay at the
// snapshot the questions were read with instead of growing to the newer one.
func TestRunnerRequestReportQuestionsStaleWaitIsNotExtendedToNewerMetrics(t *testing.T) {
	fx := &reportQuestionsFixture{}
	screen, keys, runDone := runReportQuestionsTUI(t, fx, 48)
	diag := openRequestReport(t, fx, screen, keys, []Key{{Code: KeyEnter}}, func() {})

	// Questions and summary are read together: B is open and has waited 5m.
	waitUntilCond(t, "open question wait read together with the summary", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, fmt.Sprintf("Открыты на снимок %s: bbbbbbbb (ожидание 5м 00с)", reportQuestionsClock(0))) &&
			strings.Contains(f, "перекрытий нет, сумма равна общему ожиданию решений 7м 00с.")
	}, diag)

	// The questions endpoint starts failing, then the owner answers B and the
	// summary snapshot moves two minutes on. A material change forces every
	// section to refresh: the summary is new, the questions are the old ones.
	fx.failLiveQuestion.Store(true)
	fx.liveAnswered.Store(true)
	fx.liveQuestionAnswered.Store(true)
	fx.snapshotShift.Store(120)
	fx.turns.Add(1)
	waitUntilCond(t, "statuses diverge between retained questions and newer summary", func() bool {
		f := plainFrame(screen.LastFrame())
		return strings.Contains(f, fmt.Sprintf(
			"Вопросы прочитаны на снимок %s, сводка — на снимок %s: в списке задано 2, с ответом 1, открыто 1; в сводке задано 2, с ответом 2, открыто 0.",
			reportQuestionsClock(0), reportQuestionsClock(2*time.Minute))) &&
			strings.Contains(f, fmt.Sprintf("не продлены до снимка %s", reportQuestionsClock(2*time.Minute)))
	}, diag)
	stale := plainFrame(screen.LastFrame())
	assertFrameOrder(t, stale,
		fmt.Sprintf("Вопрос bbbbbbbb: запрошен %s · ответа нет", reportQuestionsClock(-5*time.Minute)),
		fmt.Sprintf("Не удалось обновить вопросы: Не удалось загрузить данные с arteld (показаны прежние данные на снимок %s)", reportQuestionsClock(0)),
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1 (прежние данные)",
		fmt.Sprintf("Открыты на снимок %s: bbbbbbbb (ожидание 5м 00с)", reportQuestionsClock(0)),
		fmt.Sprintf("Ожидания открытых вопросов оставлены по снимку вопросов %s", reportQuestionsClock(0)),
	)
	// Extended to the newer snapshot, the wait would read 7m.
	assertAbsent(t, stale, "ожидание 7м 00с", "Сумма ожиданий", "перекрытий нет")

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
		fmt.Sprintf("Вопрос aaaaaaaa: ответ %s · ожидание 2м 00с", reportQuestionsClock(-8*time.Minute)),
		fmt.Sprintf("Вопрос bbbbbbbb: запрошен %s", reportQuestionsClock(-5*time.Minute)),
		fmt.Sprintf("Вопрос bbbbbbbb: ответ %s · ожидание 3м 00с", reportQuestionsClock(-2*time.Minute)),
	)
	assertAbsent(t, recovered, "не продлены", "Открыты на снимок", "ответа нет", "не сверены", "прежние данные")

	quitReportTUI(t, keys, runDone)
}

// TestRunnerRequestReportQuestionsInSettledDoneCache protects the completed
// report cache: a report whose questions failed to load is never cached as
// settled (reopening reads it again), while a fully loaded one is served from
// the cache together with its question marks.
func TestRunnerRequestReportQuestionsInSettledDoneCache(t *testing.T) {
	fx := &reportQuestionsFixture{}
	screen, keys, runDone := runReportQuestionsTUI(t, fx, 32)
	diag := openRequestReport(t, fx, screen, keys,
		[]Key{{Code: KeyRune, Rune: 'c'}, {Code: KeyRune, Rune: 'G'}, {Code: KeyEnter}},
		func() { fx.failDoneQuestion.Store(true) })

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
		settled := fx.overviewHits.Load()
		waitUntilCond(t, label+" settled", func() bool { return fx.overviewHits.Load() >= settled+4 }, diag)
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
			strings.Contains(f, fmt.Sprintf("Вопрос aaaaaaaa: ответ %s · ожидание 1м 00с", reportQuestionsClock(-9*time.Minute)))
	}, diag)
	recovered := plainFrame(screen.LastFrame())
	assertFrameOrder(t, recovered,
		fmt.Sprintf("Вопрос aaaaaaaa: запрошен %s", reportQuestionsClock(-10*time.Minute)),
		fmt.Sprintf("Вопрос aaaaaaaa: ответ %s · ожидание 1м 00с", reportQuestionsClock(-9*time.Minute)),
	)
	assertAbsent(t, recovered, reportQuestionTextMarker, "JSON", "ответа нет")

	settledQuestions := fx.doneQuestions.Load()
	settledMetrics := fx.doneMetrics.Load()
	baseOverview := fx.overviewHits.Load()
	waitUntilCond(t, "ticks on settled done report", func() bool { return fx.overviewHits.Load() >= baseOverview+4 }, diag)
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
			strings.Contains(f, fmt.Sprintf("Вопрос aaaaaaaa: запрошен %s", reportQuestionsClock(-10*time.Minute)))
	}, diag)
	if fx.doneQuestions.Load() != cachedQuestions || fx.doneMetrics.Load() != cachedMetrics {
		t.Fatalf("reopened settled done report bypassed cache: questions=%d/%d metrics=%d/%d",
			fx.doneQuestions.Load(), cachedQuestions, fx.doneMetrics.Load(), cachedMetrics)
	}

	quitReportTUI(t, keys, runDone)
}
