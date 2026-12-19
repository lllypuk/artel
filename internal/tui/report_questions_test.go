package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	testQuestionA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
	testQuestionB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1"
	testQuestionC = "cccccccc-cccc-4ccc-8ccc-ccccccccccc1"
	testQuestionD = "dddddddd-dddd-4ddd-8ddd-dddddddddddd1"
)

// Visible failure protected by the tests in this file:
//   - the report showed only the summed decision wait, so the owner could not
//     see when each question was asked and answered or which one was still
//     open. Checks of the aggregate lines alone pass without any mark;
//   - one glued mark per question ordered by ask time broke the order of
//     events: with A asked 10:00, B asked 10:01, B answered 10:02 and A
//     answered 10:03, the answer of A appeared before the answer of B;
//   - a question without an ask time vanished from the status counts and the
//     list of open questions;
//   - after a failed questions refresh the wait of a still-open question was
//     extended to the newer metrics snapshot although it might have been
//     answered meanwhile;
//   - two disjoint waits of 1000.6 ms made a complete history look
//     inconsistent: the union was truncated span by span (2000 ms) while the
//     daemon truncates it once (2001 ms), and the explanation of the total
//     disappeared. The fixtures used whole seconds or merged every wait into
//     one interval, so no check ever summed separate sub-millisecond parts;
//   - an answer given after the snapshot or a question asked after it was
//     reconciled with a summary that cannot know it, and a missing snapshot
//     of the questions was neither explained nor left unreconciled.

func answeredQuestionMark(id string, asked, answered time.Time) ReportQuestionMark {
	return ReportQuestionMark{ID: id, AskedAt: asked.Format(time.RFC3339Nano), AnsweredAt: answered.Format(time.RFC3339Nano), Answered: true}
}

func openQuestionMark(id string, asked time.Time) ReportQuestionMark {
	return ReportQuestionMark{ID: id, AskedAt: asked.Format(time.RFC3339Nano)}
}

// reportTimelineFixture builds a request with two review rounds, Round 1 from
// 10:05 to 10:08 and Round 2 from 10:10 to 10:11, and the given questions.
func reportTimelineFixture(questions []ReportQuestionMark, autonomy store.RequestAutonomyMetrics, totalMS int64) (*RequestReportDetail, time.Time) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return base.Add(d).Format(time.RFC3339Nano) }
	interval := func(kind store.RequestReviewACPIntervalKind, from, to *string, decorate func(*store.RequestReviewACPInterval)) store.RequestReviewACPInterval {
		iv := store.RequestReviewACPInterval{
			Kind:   kind,
			Window: store.MetricsWindow{AsOf: at(12 * time.Minute), From: from, To: to},
			Usage:  store.UsageMetrics{ACPTurns: 1},
		}
		decorate(&iv)
		return iv
	}
	round := func(id string, n int, profile string, state domain.RequestReviewState, started, finished time.Duration) store.RequestReviewRoundMetrics {
		return store.RequestReviewRoundMetrics{
			ReviewID:   id,
			Round:      n,
			Profile:    profile,
			State:      state,
			CreatedAt:  at(started - time.Second),
			StartedAt:  strPtr(at(started)),
			FinishedAt: strPtr(at(finished)),
		}
	}
	return &RequestReportDetail{
		RequestID:       testLiveReqID,
		ProjectName:     "Альфа",
		RequestGoal:     "Вопросы между раундами",
		Loaded:          true,
		QuestionsLoaded: true,
		QuestionsAsOf:   at(12 * time.Minute),
		Questions:       questions,
		Metrics: &store.RequestMetricsReport{
			ProjectID: testProjID,
			RequestID: testLiveReqID,
			Window:    store.MetricsWindow{AsOf: at(12 * time.Minute)},
			Flow:      store.RequestFlow{State: "in_progress", OpenElapsedMS: ptrInt64(12 * 60_000)},
			Waits: store.WaitMetric{
				OwnerDecisionWaitMS: totalMS,
				CombinedHumanWaitMS: totalMS,
			},
			Autonomy: autonomy,
		},
		Reviews: &store.RequestReviewsMetricsReport{
			ProjectID:      testProjID,
			RequestID:      testLiveReqID,
			RequestState:   "in_progress",
			ReviewRequired: true,
			Window:         store.MetricsWindow{AsOf: at(12 * time.Minute)},
			Rounds: []store.RequestReviewRoundMetrics{
				round("11111111-1111-4111-8111-111111111110", 1, "hybrid", domain.RequestReviewFailed, 5*time.Minute, 8*time.Minute),
				round("22222222-2222-4222-8222-222222222220", 2, "hybrid-final", domain.RequestReviewPassed, 10*time.Minute, 11*time.Minute),
			},
			ACP: store.RequestReviewACPSummary{Intervals: []store.RequestReviewACPInterval{
				interval(store.ReviewIntervalBeforeFirstReview, nil, strPtr(at(5*time.Minute)), func(iv *store.RequestReviewACPInterval) { iv.BeforeRound = ptrInt(1) }),
				interval(store.ReviewIntervalDuringReview, strPtr(at(5*time.Minute)), strPtr(at(8*time.Minute)), func(iv *store.RequestReviewACPInterval) { iv.Round = ptrInt(1) }),
				interval(store.ReviewIntervalBetweenReviews, strPtr(at(8*time.Minute)), strPtr(at(10*time.Minute)), func(iv *store.RequestReviewACPInterval) {
					iv.AfterRound, iv.BeforeRound = ptrInt(1), ptrInt(2)
				}),
				interval(store.ReviewIntervalDuringReview, strPtr(at(10*time.Minute)), strPtr(at(11*time.Minute)), func(iv *store.RequestReviewACPInterval) { iv.Round = ptrInt(2) }),
				interval(store.ReviewIntervalAfterLastReview, strPtr(at(11*time.Minute)), nil, func(iv *store.RequestReviewACPInterval) { iv.AfterRound = ptrInt(2) }),
			}},
		},
	}, base
}

// twoRoundQuestionReport has one answered question before Round 1 and two open
// questions that overlap each other:
//
//	A [10:02 .. 10:04) answered       wait 2m
//	B [10:06 .. 10:12=snapshot) open  wait 6m
//	C [10:09 .. 10:12=snapshot) open  wait 3m
//
// The summed waits are 11m; the de-overlapped union reported as
// waits.owner_decision_wait_ms is 8m (B and C overlap for 3m).
func twoRoundQuestionReport() (*RequestReportDetail, time.Time) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	// Deliberately not in ask order: the timeline must order events by time.
	return reportTimelineFixture([]ReportQuestionMark{
		openQuestionMark(testQuestionC, base.Add(9*time.Minute)),
		answeredQuestionMark(testQuestionA, base.Add(2*time.Minute), base.Add(4*time.Minute)),
		openQuestionMark(testQuestionB, base.Add(6*time.Minute)),
	}, store.RequestAutonomyMetrics{OwnerDecisionsAsked: 3, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 2}, 8*60_000)
}

// noRevmuxQuestionReport is a request without mandatory revmux and without
// review rounds. Its answered question A [10s..50s) overlaps a still-open
// question B asked at 30s.
func noRevmuxQuestionReport() (*RequestReportDetail, time.Time) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return base.Add(d).Format(time.RFC3339Nano) }
	return &RequestReportDetail{
		RequestID: testDoneReqID, ProjectName: "Альфа", RequestGoal: "Без обязательного ревью", Loaded: true, QuestionsLoaded: true,
		QuestionsAsOf: at(70 * time.Second),
		Questions: []ReportQuestionMark{
			answeredQuestionMark(testQuestionA, base.Add(10*time.Second), base.Add(50*time.Second)),
			openQuestionMark(testQuestionB, base.Add(30*time.Second)),
		},
		Metrics: &store.RequestMetricsReport{
			ProjectID: testProjID, RequestID: testDoneReqID,
			Window:   store.MetricsWindow{AsOf: at(70 * time.Second)},
			Flow:     store.RequestFlow{State: "in_progress"},
			Waits:    store.WaitMetric{OwnerDecisionWaitMS: 60_000, CombinedHumanWaitMS: 60_000},
			Autonomy: store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 1},
		},
		Reviews: &store.RequestReviewsMetricsReport{
			ProjectID: testProjID, RequestID: testDoneReqID, RequestState: "in_progress", ReviewRequired: false,
			Window: store.MetricsWindow{AsOf: at(70 * time.Second)},
			Rounds: []store.RequestReviewRoundMetrics{},
			ACP: store.RequestReviewACPSummary{Intervals: []store.RequestReviewACPInterval{{
				Kind: store.ReviewIntervalBeforeFirstReview, Window: store.MetricsWindow{AsOf: at(70 * time.Second)},
			}}},
		},
	}, base
}

// renderQuestionReport renders a report at a height that shows every line and
// returns the frame with wrapped lines joined, so assertions are independent of
// the terminal width.
func renderQuestionReport(rep *RequestReportDetail, now time.Time) string {
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{Kind: ViewRequestReport, Report: rep})
	return flattenFrame(strings.Join(RenderPlainLines(s, 120, 64, now), "\n"))
}

func flattenFrame(frame string) string {
	return strings.Join(strings.Fields(frame), " ")
}

// clockSince renders a time the way the report does against the snapshot of
// the questions: a time of day, with the calendar date when the event falls
// on another local day than that snapshot. Tests must follow the same rule,
// because the local day of a fixture time depends on the time zone.
func clockSince(ref, ts time.Time) string {
	r, l := ref.Local(), ts.Local()
	if r.Year() != l.Year() || r.YearDay() != l.YearDay() {
		return l.Format("02.01.2006 15:04:05")
	}
	return l.Format("15:04:05")
}

// markClock renders the marks of a report read at the snapshot ref.
type markClock struct{ ref time.Time }

func (c markClock) at(t time.Time) string { return clockSince(c.ref, t) }

func (c markClock) asked(id string, asked time.Time) string {
	return fmt.Sprintf("Вопрос %s: запрошен %s", ShortID(id), c.at(asked))
}

func (c markClock) answered(id string, answered time.Time, wait string) string {
	return fmt.Sprintf("Вопрос %s: ответ %s · ожидание %s", ShortID(id), c.at(answered), wait)
}

func (c markClock) open(id string, asked time.Time) string {
	return c.asked(id, asked) + " · ответа нет"
}

// assertFrameOrder fails when the markers do not appear in the given order.
func assertFrameOrder(t *testing.T, frame string, markers ...string) {
	t.Helper()
	prev := -1
	for _, marker := range markers {
		idx := strings.Index(frame, marker)
		if idx < 0 || idx <= prev {
			t.Fatalf("expected %q after the previous marker (idx=%d prev=%d):\n%s", marker, idx, prev, frame)
		}
		prev = idx
	}
}

func assertAbsent(t *testing.T, frame string, unwanted ...string) {
	t.Helper()
	for _, text := range unwanted {
		if strings.Contains(frame, text) {
			t.Fatalf("frame must not contain %q:\n%s", text, frame)
		}
	}
}

func TestRequestReportQuestionEventsInterleaveByOwnTimeWithoutDoubleCount(t *testing.T) {
	rep, base := twoRoundQuestionReport()
	c := markClock{ref: base.Add(12 * time.Minute)}
	frame := renderQuestionReport(rep, base.Add(12*time.Minute))

	// Every event takes its own place by its own time between the existing ACP
	// and review lines: the ask shows when the decision was requested, the
	// answer shows when it was given and how long that question waited.
	assertFrameOrder(t, frame,
		"До раунда 1 (ACP):",
		c.asked(testQuestionA, base.Add(2*time.Minute)),
		c.answered(testQuestionA, base.Add(4*time.Minute), "2м 00с"),
		"Раунд 1 (hybrid):",
		"Во время раунда 1 (ACP):",
		c.open(testQuestionB, base.Add(6*time.Minute)),
		"Между раундами 1 и 2 (ACP):",
		c.open(testQuestionC, base.Add(9*time.Minute)),
		"Раунд 2 (hybrid-final):",
		"После раунда 2 (ACP):",
		"Вопросы владельцу: 3 · с ответом 1 · открыто 2",
	)

	// The reported total stays the de-overlapped union. The summed per-question
	// waits are named as a sum together with the overlap, never as the total.
	assertFrameOrder(t, frame,
		"Ожидание: решения 8м 00с",
		"Сумма ожиданий 11м 00с, но перекрытие 3м 00с учтено один раз — общее ожидание решений 8м 00с.",
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание 6м 00с), %s (ожидание 3м 00с)",
			c.at(base.Add(12*time.Minute)), ShortID(testQuestionB), ShortID(testQuestionC)),
	)
	assertAbsent(t, frame, "Ожидание: решения 11м", "расходятся", "неполная", "События без времени")
	// Each wait is shown exactly once: on the answer mark of an answered
	// question, in the list of open questions otherwise.
	for _, wait := range []string{"ожидание 2м 00с", "ожидание 6м 00с", "ожидание 3м 00с"} {
		if got := strings.Count(frame, wait); got != 1 {
			t.Fatalf("wait %q must be shown once, shown %d times:\n%s", wait, got, frame)
		}
	}

	// Overlapping questions answered in the reverse order of their asks: B is
	// asked during Round 1 and answered between the rounds, A is asked before
	// Round 1 and answered during Round 2. The answers keep their own order.
	rep, base = reportTimelineFixture([]ReportQuestionMark{
		answeredQuestionMark(testQuestionA, base.Add(0), base.Add(10*time.Minute+30*time.Second)),
		answeredQuestionMark(testQuestionB, base.Add(6*time.Minute), base.Add(9*time.Minute)),
	}, store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 2, OwnerDecisionsOpenAtEnd: 0}, 630_000)
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"До раунда 1 (ACP):",
		c.asked(testQuestionA, base.Add(0)),
		"Раунд 1 (hybrid):",
		"Во время раунда 1 (ACP):",
		c.asked(testQuestionB, base.Add(6*time.Minute)),
		"Между раундами 1 и 2 (ACP):",
		c.answered(testQuestionB, base.Add(9*time.Minute), "3м 00с"),
		"Раунд 2 (hybrid-final):",
		"Во время раунда 2 (ACP):",
		c.answered(testQuestionA, base.Add(10*time.Minute+30*time.Second), "10м 30с"),
		"После раунда 2 (ACP):",
		"Сумма ожиданий 13м 30с, но перекрытие 3м 00с учтено один раз — общее ожидание решений 10м 30с.",
	)
	assertAbsent(t, frame, "ответа нет", "Открыты на снимок")

	// Without overlapping questions the sum equals the total and no overlap
	// is claimed.
	rep, base = twoRoundQuestionReport()
	rep.Questions = []ReportQuestionMark{
		answeredQuestionMark(testQuestionA, base.Add(2*time.Minute), base.Add(4*time.Minute)),
		openQuestionMark(testQuestionB, base.Add(6*time.Minute)),
	}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 1}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	if !strings.Contains(frame, "перекрытий нет, сумма равна общему ожиданию решений 8м 00с.") {
		t.Fatalf("expected the non-overlapping relation to the total:\n%s", frame)
	}
	assertAbsent(t, frame, "Сумма ожиданий", ShortID(testQuestionC))

	// A question asked exactly when a round starts is listed before that round
	// instead of disappearing behind the preceding interval; so is an answer
	// given at that moment.
	rep.Questions = append(rep.Questions, openQuestionMark(testQuestionC, base.Add(10*time.Minute)))
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 3, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 2}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"Между раундами 1 и 2 (ACP):",
		c.open(testQuestionC, base.Add(10*time.Minute)),
		"Раунд 2 (hybrid-final):",
	)
}

// TestRequestReportQuestionUnionTruncatedOnceLikeTheDaemon protects the
// reconciliation of separate waits that carry a fraction of a millisecond. The
// daemon truncates the whole union once; truncating every merged span on its
// own dropped each fraction and made a complete history look inconsistent.
func TestRequestReportQuestionUnionTruncatedOnceLikeTheDaemon(t *testing.T) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	t0 := base.Add(10 * time.Second)
	bothAnswered := store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 2, OwnerDecisionsOpenAtEnd: 0}

	// Two disjoint waits of 1000.6 ms each: 2001 ms once the union is
	// truncated, 2000 ms when every span is truncated on its own.
	disjoint, _ := reportTimelineFixture([]ReportQuestionMark{
		answeredQuestionMark(testQuestionA, t0, t0.Add(1000600*time.Microsecond)),
		answeredQuestionMark(testQuestionB, t0.Add(5*time.Second), t0.Add(5*time.Second+1000600*time.Microsecond)),
	}, bothAnswered, 2001)
	frame := renderQuestionReport(disjoint, base.Add(12*time.Minute))
	if !strings.Contains(frame, "перекрытий нет, сумма равна общему ожиданию решений 2.001с.") {
		t.Fatalf("two disjoint waits of 1000.6 ms must reconcile with the total of 2001 ms:\n%s", frame)
	}
	assertAbsent(t, frame, "не сверены", "не воспроизводят", "расходятся", "Сумма ожиданий")

	// Touching waits keep the fraction as well: 1000.6 ms and 1000.6 ms are
	// one union of 2001.2 ms.
	touching, _ := reportTimelineFixture([]ReportQuestionMark{
		answeredQuestionMark(testQuestionA, t0, t0.Add(1000600*time.Microsecond)),
		answeredQuestionMark(testQuestionB, t0.Add(1000600*time.Microsecond), t0.Add(2001200*time.Microsecond)),
	}, bothAnswered, 2001)
	frame = renderQuestionReport(touching, base.Add(12*time.Minute))
	if !strings.Contains(frame, "перекрытий нет, сумма равна общему ожиданию решений 2.001с.") {
		t.Fatalf("two touching waits of 1000.6 ms must reconcile with the total of 2001 ms:\n%s", frame)
	}

	// A positive overlap shorter than a millisecond is named as such instead
	// of collapsing to a zero duration: A waits 2000.6 ms, B starts 0.4 ms
	// before A is answered and waits 1000 ms, so the union is 3000.2 ms.
	fraction, _ := reportTimelineFixture([]ReportQuestionMark{
		answeredQuestionMark(testQuestionA, t0, t0.Add(2000600*time.Microsecond)),
		answeredQuestionMark(testQuestionB, t0.Add(2000200*time.Microsecond), t0.Add(3000200*time.Microsecond)),
	}, bothAnswered, 3000)
	frame = renderQuestionReport(fraction, base.Add(12*time.Minute))
	if !strings.Contains(frame, "Сумма ожиданий 3с, но перекрытие <1 мс учтено один раз — общее ожидание решений 3с.") {
		t.Fatalf("a sub-millisecond overlap must be shown as <1 мс:\n%s", frame)
	}
}

func TestRequestReportQuestionsWithoutMandatoryRevmuxAndAbsent(t *testing.T) {
	rep, base := noRevmuxQuestionReport()
	c := markClock{ref: base.Add(70 * time.Second)}

	// Coordinator mode without mandatory revmux: there is no round to align
	// with, so the events follow the single ACP interval in time order. B is
	// asked before A is answered, and the marks keep that order.
	frame := renderQuestionReport(rep, base.Add(70*time.Second))
	assertFrameOrder(t, frame,
		"Внешнее ревью: не требуется · раундов: 0",
		"Работа ACP (без ревью):",
		c.asked(testQuestionA, base.Add(10*time.Second)),
		c.open(testQuestionB, base.Add(30*time.Second)),
		c.answered(testQuestionA, base.Add(50*time.Second), "40с"),
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1",
		"Сумма ожиданий 1м 20с, но перекрытие 20с учтено один раз — общее ожидание решений 1м 00с.",
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание 40с)", c.at(base.Add(70*time.Second)), ShortID(testQuestionB)),
	)
	assertAbsent(t, frame, "Раунд 1", "Время интервалов и раундов неизвестно")

	// Overlapping questions without revmux answered in the reverse order of
	// their asks: A asked 10:00:00, B asked 10:00:01, B answered 10:00:02,
	// A answered 10:00:03.
	rep.Questions = []ReportQuestionMark{
		answeredQuestionMark(testQuestionA, base.Add(0), base.Add(3*time.Second)),
		answeredQuestionMark(testQuestionB, base.Add(time.Second), base.Add(2*time.Second)),
	}
	rep.Metrics.Waits = store.WaitMetric{OwnerDecisionWaitMS: 3_000, CombinedHumanWaitMS: 3_000}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 2}
	frame = renderQuestionReport(rep, base.Add(70*time.Second))
	assertFrameOrder(t, frame,
		"Работа ACP (без ревью):",
		c.asked(testQuestionA, base.Add(0)),
		c.asked(testQuestionB, base.Add(time.Second)),
		c.answered(testQuestionB, base.Add(2*time.Second), "1с"),
		c.answered(testQuestionA, base.Add(3*time.Second), "3с"),
		"Вопросы владельцу: 2 · с ответом 2 · открыто 0",
		"Сумма ожиданий 4с, но перекрытие 1с учтено один раз — общее ожидание решений 3с.",
	)
	assertAbsent(t, frame, "ответа нет", "Открыты ")

	// No questions at all is stated explicitly and differs from a section that
	// is still loading or failed to load.
	absent, _ := noRevmuxQuestionReport()
	absent.Questions = []ReportQuestionMark{}
	absent.Metrics.Waits = store.WaitMetric{}
	absent.Metrics.Autonomy = store.RequestAutonomyMetrics{}
	frame = renderQuestionReport(absent, base.Add(70*time.Second))
	assertFrameOrder(t, frame, "Работа ACP (без ревью):", "Вопросов владельцу в этом запросе не задавали.")
	assertAbsent(t, frame, "• Вопрос", "Ожидание по каждому вопросу", "Открыты ")

	loading, _ := noRevmuxQuestionReport()
	loading.QuestionsLoaded = false
	loading.Questions = nil
	if frame = renderQuestionReport(loading, base.Add(70*time.Second)); !strings.Contains(frame, "Вопросы владельцу: загрузка…") {
		t.Fatalf("unloaded question section must be announced:\n%s", frame)
	}

	failed, _ := noRevmuxQuestionReport()
	failed.QuestionsLoaded = false
	failed.Questions = nil
	failed.QuestionsError = "Не удалось загрузить данные с arteld"
	frame = renderQuestionReport(failed, base.Add(70*time.Second))
	assertFrameOrder(t, frame,
		"Работа ACP (без ревью):",
		"Не удалось загрузить вопросы владельцу (requests decisions): Не удалось загрузить данные с arteld",
		"Сводка и хронология ACP и ревью выше не затронуты.",
	)
	assertAbsent(t, frame, "не задавали", "• Вопрос")

	// A failed review report must not hide the questions and vice versa.
	noReviews, _ := noRevmuxQuestionReport()
	noReviews.Reviews = nil
	noReviews.ReviewsError = "Не удалось загрузить данные с arteld"
	frame = renderQuestionReport(noReviews, base.Add(70*time.Second))
	assertFrameOrder(t, frame,
		"Не удалось загрузить отчёт ревью (stats reviews)",
		c.asked(testQuestionA, base.Add(10*time.Second)),
		c.open(testQuestionB, base.Add(30*time.Second)),
		c.answered(testQuestionA, base.Add(50*time.Second), "40с"),
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1",
	)
	assertAbsent(t, frame, "Время интервалов и раундов неизвестно")

	// Stale questions kept after a failed refresh are marked as previous data
	// bound to the snapshot they were read with.
	stale, _ := noRevmuxQuestionReport()
	stale.QuestionsStale = true
	stale.QuestionsError = "Не удалось загрузить данные с arteld"
	frame = renderQuestionReport(stale, base.Add(70*time.Second))
	assertFrameOrder(t, frame,
		fmt.Sprintf("Не удалось обновить вопросы: Не удалось загрузить данные с arteld (показаны прежние данные на снимок %s)", c.at(base.Add(70*time.Second))),
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1 (прежние данные)",
	)
}

func TestRequestReportQuestionIncompleteHistoryIsNotMadePrecise(t *testing.T) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	c := markClock{ref: base.Add(12 * time.Minute)}
	const unreconciled = " Ожидания по вопросам с общим ожиданием не сверены. Обновить вручную — r."

	// The summary counts disagree with the loaded history: no relation between
	// the per-question waits and the total may be claimed.
	rep, _ := twoRoundQuestionReport()
	rep.Metrics.Autonomy.OwnerDecisionsAnswered = 2
	rep.Metrics.Autonomy.OwnerDecisionsOpenAtEnd = 0
	frame := renderQuestionReport(rep, base.Add(12*time.Minute))
	if !strings.Contains(frame, "Вопросы расходятся со сводкой или история неполная: в списке задано 3, с ответом 1, открыто 2; в сводке задано 3, с ответом 2, открыто 0."+unreconciled) {
		t.Fatalf("disagreeing counters must be reported instead of reconciled silently:\n%s", frame)
	}
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет", "общее ожидание решений")
	// The per-question waits themselves stay visible and correct.
	assertFrameOrder(t, frame,
		c.answered(testQuestionA, base.Add(4*time.Minute), "2м 00с"),
		c.open(testQuestionB, base.Add(6*time.Minute)),
	)

	// A total the loaded history cannot reproduce is not explained either.
	rep, _ = twoRoundQuestionReport()
	rep.Metrics.Waits.OwnerDecisionWaitMS = 9 * 60_000
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	if !strings.Contains(frame, "Число вопросов сходится со сводкой, но их ожидания не воспроизводят общее ожидание решений:"+unreconciled) {
		t.Fatalf("a total the history cannot reproduce must not be explained:\n%s", frame)
	}
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет")

	// A clipped history is named incomplete and never reconciled.
	rep, _ = twoRoundQuestionReport()
	rep.QuestionsClipped = true
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"История вопросов неполная: прочитаны только первые 3 вопросов.",
		"Вопросы расходятся со сводкой или история неполная",
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет")

	// An event without a usable time is not given a made-up place: the other
	// event of the same question stands in the timeline by its own time and
	// the unknown one is named explicitly outside the sorting.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = []ReportQuestionMark{
		// ask time unknown, answered 10:04
		{ID: testQuestionA, AskedAt: "not-a-time", AnsweredAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), Answered: true},
		// asked 10:06, answer time unknown
		{ID: testQuestionB, AskedAt: base.Add(6 * time.Minute).Format(time.RFC3339Nano), AnsweredAt: "not-a-time", Answered: true},
		// asked after the snapshot, still open
		{ID: testQuestionC, AskedAt: base.Add(13 * time.Minute).Format(time.RFC3339Nano)},
	}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 0, OwnerDecisionsOpenAtEnd: 2}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"До раунда 1 (ACP):",
		fmt.Sprintf("Вопрос %s: ответ %s · ожидание н/д", ShortID(testQuestionA), c.at(base.Add(4*time.Minute))),
		"Раунд 1 (hybrid):",
		"Во время раунда 1 (ACP):",
		c.asked(testQuestionB, base.Add(6*time.Minute)),
		"Между раундами 1 и 2 (ACP):",
		"После раунда 2 (ACP):",
		c.open(testQuestionC, base.Add(13*time.Minute)),
		"События без времени (вне хронологии):",
		// Listed in question order: dated questions first, undated ones last.
		fmt.Sprintf("Вопрос %s: ответ записан, время ответа неизвестно", ShortID(testQuestionB)),
		fmt.Sprintf("Вопрос %s: время запроса неизвестно", ShortID(testQuestionA)),
		"Вопросы владельцу: 3 · с ответом 2 · открыто 1 · без времени запроса: 1",
		"Заданы после снимка (в сводке их ещё нет): "+ShortID(testQuestionC)+" (ожидание н/д)",
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет", "Открыты на снимок")

	// An answer recorded before its question is not turned into a wait: the
	// ask keeps its place, the answer is reported outside the sorting.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = []ReportQuestionMark{
		{ID: testQuestionA, AskedAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), AnsweredAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano), Answered: true},
	}
	rep.Metrics.Waits = store.WaitMetric{}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 1}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		c.asked(testQuestionA, base.Add(4*time.Minute)),
		"События без времени (вне хронологии):",
		fmt.Sprintf("Вопрос %s: ответ записан, время ответа раньше времени запроса", ShortID(testQuestionA)),
		"Вопросы владельцу: 1 · с ответом 1 · открыто 0",
	)
	assertAbsent(t, frame, "ожидание 0с", "перекрытий нет", "· ответ ")

	// Without stats request there is no total to relate the waits to. An open
	// wait is still measured, but only up to the snapshot the questions were
	// read with.
	rep, _ = twoRoundQuestionReport()
	rep.Metrics = nil
	rep.MetricsError = "Не удалось загрузить данные с arteld"
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		c.answered(testQuestionA, base.Add(4*time.Minute), "2м 00с"),
		"Сводка недоступна: ожидания по вопросам с общим ожиданием не сверены.",
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание 6м 00с)", c.at(base.Add(12*time.Minute)), ShortID(testQuestionB)),
	)
	assertAbsent(t, frame, "Сумма ожиданий")

	// With no snapshot time at all an open wait stays unknown instead of being
	// guessed from the wall clock.
	rep.QuestionsAsOf = ""
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		c.open(testQuestionB, base.Add(6*time.Minute)),
		fmt.Sprintf("Открыты (время снимка неизвестно): %s (ожидание н/д)", ShortID(testQuestionB)),
	)

	// Intervals and rounds without start times cannot be aligned with: the
	// existing timeline keeps its order and the events follow it in time order.
	rep, _ = twoRoundQuestionReport()
	for i := range rep.Reviews.ACP.Intervals {
		rep.Reviews.ACP.Intervals[i].Window = store.MetricsWindow{}
	}
	for i := range rep.Reviews.Rounds {
		rep.Reviews.Rounds[i].CreatedAt, rep.Reviews.Rounds[i].StartedAt, rep.Reviews.Rounds[i].FinishedAt = "", nil, nil
	}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"До раунда 1 (ACP):",
		"Раунд 1 (hybrid):",
		"Между раундами 1 и 2 (ACP):",
		"Раунд 2 (hybrid-final):",
		"После раунда 2 (ACP):",
		c.asked(testQuestionA, base.Add(2*time.Minute)),
		c.answered(testQuestionA, base.Add(4*time.Minute), "2м 00с"),
		c.open(testQuestionB, base.Add(6*time.Minute)),
		"Время интервалов и раундов неизвестно: отметки вопросов показаны после хронологии в порядке времени.",
	)
	// The waits and their relation to the total do not depend on the timeline.
	if !strings.Contains(frame, "перекрытие 3м 00с учтено один раз — общее ожидание решений 8м 00с.") {
		t.Fatalf("unaligned timeline must not affect the per-question waits:\n%s", frame)
	}

	// The note about marks moved behind the timeline needs dated marks. A
	// timeline without questions, or one of nothing but undated questions,
	// never shows it.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = []ReportQuestionMark{{ID: testQuestionD, AskedAt: "not-a-time"}}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{}
	rep.Metrics.Waits = store.WaitMetric{}
	for i := range rep.Reviews.Rounds {
		rep.Reviews.Rounds[i].CreatedAt, rep.Reviews.Rounds[i].StartedAt, rep.Reviews.Rounds[i].FinishedAt = "", nil, nil
	}
	for i := range rep.Reviews.ACP.Intervals {
		rep.Reviews.ACP.Intervals[i].Window = store.MetricsWindow{}
	}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"После раунда 2 (ACP):",
		"События без времени (вне хронологии):",
		fmt.Sprintf("Вопрос %s: время запроса неизвестно · ответа нет", ShortID(testQuestionD)),
	)
	assertAbsent(t, frame, "Время интервалов и раундов неизвестно")
}

// TestRequestReportQuestionSnapshotBoundary protects the reconciliation at the
// boundary of the snapshot. The ask and the answer of a question are checked
// against it separately, as the daemon does: an answer given after the
// snapshot leaves the question answered on screen, but the summary of that
// snapshot still counts it as open and cannot be confirmed to match.
func TestRequestReportQuestionSnapshotBoundary(t *testing.T) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	c := markClock{ref: base.Add(12 * time.Minute)}
	const unreconciled = " Ожидания по вопросам с общим ожиданием не сверены. Обновить вручную — r."
	const newer = "Вопросы новее снимка сводки: есть события после снимка. "

	// A answered at 10:15, after the snapshot of 10:12. The summary of that
	// snapshot counts the question as open and its wait as [10:00 .. 10:12).
	answeredLater, _ := reportTimelineFixture([]ReportQuestionMark{
		answeredQuestionMark(testQuestionA, base.Add(0), base.Add(15*time.Minute)),
	}, store.RequestAutonomyMetrics{OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 0, OwnerDecisionsOpenAtEnd: 1}, 720_000)
	frame := renderQuestionReport(answeredLater, base.Add(12*time.Minute))
	// The latest visible status is kept: both marks stand by their own times.
	assertFrameOrder(t, frame,
		"До раунда 1 (ACP):",
		c.asked(testQuestionA, base.Add(0)),
		"Раунд 1 (hybrid):",
		"После раунда 2 (ACP):",
		c.answered(testQuestionA, base.Add(15*time.Minute), "15м 00с"),
		"Вопросы владельцу: 1 · с ответом 1 · открыто 0",
		newer+"в списке задано 1, с ответом 1, открыто 0; в сводке задано 1, с ответом 0, открыто 1."+unreconciled,
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет", "Открыты на снимок")

	// A question asked after the snapshot is unknown to the summary even when
	// every other count agrees: the divergence is shown together with the hint
	// to refresh.
	askedLater, _ := reportTimelineFixture([]ReportQuestionMark{
		answeredQuestionMark(testQuestionA, base.Add(2*time.Minute), base.Add(4*time.Minute)),
		openQuestionMark(testQuestionC, base.Add(13*time.Minute)),
	}, store.RequestAutonomyMetrics{OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 0}, 120_000)
	frame = renderQuestionReport(askedLater, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		c.answered(testQuestionA, base.Add(4*time.Minute), "2м 00с"),
		"После раунда 2 (ACP):",
		c.open(testQuestionC, base.Add(13*time.Minute)),
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1",
		newer+"в списке задано 2, с ответом 1, открыто 1; в сводке задано 1, с ответом 1, открыто 0."+unreconciled,
		"Заданы после снимка (в сводке их ещё нет): "+ShortID(testQuestionC)+" (ожидание н/д)",
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет")

	// Without a snapshot of the questions there is nothing to measure an open
	// wait against or to reconcile with: the absence is explained.
	noSnapshot, _ := twoRoundQuestionReport()
	noSnapshot.QuestionsAsOf = ""
	frame = renderQuestionReport(noSnapshot, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		c.open(testQuestionB, base.Add(6*time.Minute)),
		"Вопросы владельцу: 3 · с ответом 1 · открыто 2",
		"Время снимка вопросов неизвестно:"+unreconciled,
		"Открыты (время снимка неизвестно): "+ShortID(testQuestionB)+" (ожидание н/д), "+ShortID(testQuestionC)+" (ожидание н/д)",
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет", "Открыты на снимок")

	// The waits may only be reconciled for one and the same known snapshot in
	// both directions. Questions read with a later snapshot than the summary
	// are explained as such and their open waits are not called stale.
	newerQuestions, _ := twoRoundQuestionReport()
	newerQuestions.QuestionsAsOf = base.Add(20 * time.Minute).Format(time.RFC3339Nano)
	frame = renderQuestionReport(newerQuestions, base.Add(20*time.Minute))
	clockLater := markClock{ref: base.Add(20 * time.Minute)}
	assertFrameOrder(t, frame,
		"Вопросы владельцу: 3 · с ответом 1 · открыто 2",
		fmt.Sprintf("Вопросы прочитаны на снимок %s, сводка — на снимок %s:", clockLater.at(base.Add(20*time.Minute)), clockLater.at(base.Add(12*time.Minute)))+unreconciled,
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание 14м 00с), %s (ожидание 11м 00с)",
			clockLater.at(base.Add(20*time.Minute)), ShortID(testQuestionB), ShortID(testQuestionC)),
	)
	assertAbsent(t, frame, "не продлены", "Сумма ожиданий", "перекрытий нет")
}

func TestRequestReportQuestionsWithoutAskTimeKeepTheirStatus(t *testing.T) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	c := markClock{ref: base.Add(12 * time.Minute)}

	// A single open question without an ask time is counted as open and listed
	// with an unknown wait. It is not bound to the snapshot or reconciled.
	rep, _ := twoRoundQuestionReport()
	rep.Questions = []ReportQuestionMark{{ID: testQuestionD, AskedAt: "not-a-time"}}
	rep.Metrics.Waits = store.WaitMetric{}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{}
	frame := renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"После раунда 2 (ACP):",
		"События без времени (вне хронологии):",
		fmt.Sprintf("Вопрос %s: время запроса неизвестно · ответа нет", ShortID(testQuestionD)),
		"Вопросы владельцу: 1 · с ответом 0 · открыто 1 · без времени запроса: 1",
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание н/д)", c.at(base.Add(12*time.Minute)), ShortID(testQuestionD)),
	)
	// The question has no dated event, so it gets no place in the timeline.
	assertAbsent(t, frame, ": запрошен ", ": ответ ", "Сумма ожиданий", "перекрытий нет", "не задавали")

	// An answered question without an ask time keeps its answered status; its
	// answer stands in the timeline by its own time with an unknown wait.
	rep.Questions = []ReportQuestionMark{
		{ID: testQuestionD, AskedAt: "not-a-time", AnsweredAt: base.Add(6 * time.Minute).Format(time.RFC3339Nano), Answered: true},
	}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"Раунд 1 (hybrid):",
		"Во время раунда 1 (ACP):",
		fmt.Sprintf("Вопрос %s: ответ %s · ожидание н/д", ShortID(testQuestionD), c.at(base.Add(6*time.Minute))),
		"Между раундами 1 и 2 (ACP):",
		"События без времени (вне хронологии):",
		fmt.Sprintf("Вопрос %s: время запроса неизвестно", ShortID(testQuestionD)),
		"Вопросы владельцу: 1 · с ответом 1 · открыто 0 · без времени запроса: 1",
	)
	assertAbsent(t, frame, "ответа нет", "Открыты ", "Сумма ожиданий")

	// Without a usable answer time either, both events are reported outside
	// the sorting.
	rep.Questions = []ReportQuestionMark{{ID: testQuestionD, AskedAt: "not-a-time", AnsweredAt: "not-a-time", Answered: true}}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"После раунда 2 (ACP):",
		"События без времени (вне хронологии):",
		fmt.Sprintf("Вопрос %s: время запроса неизвестно · ответ записан, время ответа неизвестно", ShortID(testQuestionD)),
		"Вопросы владельцу: 1 · с ответом 1 · открыто 0 · без времени запроса: 1",
	)
	assertAbsent(t, frame, ": запрошен ", ": ответ ", "Открыты ")

	// Several such questions are all accounted for next to the dated ones.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = append(rep.Questions,
		ReportQuestionMark{ID: testQuestionC + "1", AskedAt: "not-a-time"},
		ReportQuestionMark{ID: testQuestionC + "2", AskedAt: "not-a-time", AnsweredAt: base.Add(7 * time.Minute).Format(time.RFC3339Nano), Answered: true},
	)
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	if !strings.Contains(frame, "Вопросы владельцу: 5 · с ответом 2 · открыто 3 · без времени запроса: 2") {
		t.Fatalf("questions without an ask time must be counted in the statuses:\n%s", frame)
	}
	assertAbsent(t, frame, "перекрытий нет", "Сумма ожиданий")
}

func TestRequestReportQuestionWaitIsNotExtendedToANewerSnapshot(t *testing.T) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	c := markClock{ref: base.Add(12 * time.Minute)}
	questionsClock, summaryClock := c.at(base.Add(12*time.Minute)), c.at(base.Add(20*time.Minute))

	// The questions were read at 10:12 and the summary moved on to 10:20: by
	// then an open question may already have been answered. Its wait stays at
	// 10:12 and is neither extended to 10:20 nor reconciled with the new total.
	rep, _ := twoRoundQuestionReport()
	rep.Metrics.Window.AsOf = base.Add(20 * time.Minute).Format(time.RFC3339Nano)
	frame := renderQuestionReport(rep, base.Add(20*time.Minute))
	assertFrameOrder(t, frame,
		fmt.Sprintf("Вопросы прочитаны на снимок %s, сводка — на снимок %s: ", questionsClock, summaryClock),
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание 6м 00с), %s (ожидание 3м 00с)",
			questionsClock, ShortID(testQuestionB), ShortID(testQuestionC)),
		fmt.Sprintf("Ожидания открытых вопросов оставлены по снимку вопросов %s и не продлены до снимка %s: ответ мог уже быть дан.",
			questionsClock, summaryClock),
	)
	assertAbsent(t, frame, "ожидание 14м", "ожидание 11м", "Сумма ожиданий", "перекрытий нет")

	// The same after a failed questions refresh, with the statuses diverging:
	// the summary already counts the answers while the retained list still
	// shows the questions as open.
	rep.QuestionsStale = true
	rep.QuestionsError = "Не удалось загрузить данные с arteld"
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 3, OwnerDecisionsAnswered: 3}
	frame = renderQuestionReport(rep, base.Add(20*time.Minute))
	assertFrameOrder(t, frame,
		fmt.Sprintf("Не удалось обновить вопросы: Не удалось загрузить данные с arteld (показаны прежние данные на снимок %s)", questionsClock),
		"Вопросы владельцу: 3 · с ответом 1 · открыто 2 (прежние данные)",
		fmt.Sprintf("Вопросы прочитаны на снимок %s, сводка — на снимок %s: в списке задано 3, с ответом 1, открыто 2; в сводке задано 3, с ответом 3, открыто 0. ",
			questionsClock, summaryClock)+"Ожидания по вопросам с общим ожиданием не сверены. Обновить вручную — r.",
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание 6м 00с), %s (ожидание 3м 00с)",
			questionsClock, ShortID(testQuestionB), ShortID(testQuestionC)),
		fmt.Sprintf("Ожидания открытых вопросов оставлены по снимку вопросов %s и не продлены до снимка %s: ответ мог уже быть дан.",
			questionsClock, summaryClock),
	)
	assertAbsent(t, frame, "ожидание 14м", "ожидание 11м", "Сумма ожиданий", "перекрытий нет")

	// Without an open question there is no wait to extend; the snapshots are
	// still reported as different and nothing is reconciled.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = rep.Questions[1:2]
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 1}
	rep.Metrics.Waits = store.WaitMetric{OwnerDecisionWaitMS: 120_000}
	rep.Metrics.Window.AsOf = base.Add(20 * time.Minute).Format(time.RFC3339Nano)
	frame = renderQuestionReport(rep, base.Add(20*time.Minute))
	assertFrameOrder(t, frame,
		fmt.Sprintf("Вопросы прочитаны на снимок %s, сводка — на снимок %s: Ожидания по вопросам с общим ожиданием не сверены. Обновить вручную — r.",
			questionsClock, summaryClock),
	)
	assertAbsent(t, frame, "не продлены", "Сумма ожиданий", "перекрытий нет")
}

func TestRequestReportQuestionMarksHideContentAndKeepCalendarDates(t *testing.T) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.Secret = testSecretToken

	// A decision identifier carrying the owner credential is redacted before it
	// is shortened, so not even a prefix of the credential is shown. The
	// report holds no question or answer text at all.
	rep, _ := twoRoundQuestionReport()
	rep.Questions[1].ID = testSecretToken
	s.Views = append(s.Views, ViewFrame{Kind: ViewRequestReport, Report: rep})
	raw := Render(s, 120, 64, base.Add(12*time.Minute))
	if strings.Contains(raw, testSecretToken[:8]) {
		t.Fatal("owner credential leaked through a shortened question identifier")
	}
	if !strings.Contains(raw, "Вопрос [СКРЫТО]: запрошен") || !strings.Contains(raw, "Вопрос [СКРЫТО]: ответ") {
		t.Fatalf("expected redacted question identifiers on both marks:\n%s", raw)
	}

	// Events on another calendar day than the snapshot carry their date, so a
	// question asked before midnight is not mistaken for a later time of day.
	// Local dates are used so the claim holds in any time zone.
	localBase := time.Date(2026, 12, 16, 10, 0, 0, 0, time.Local)
	askedPrevDay := time.Date(2026, 12, 15, 23, 50, 0, 0, time.Local)
	answeredNextDay := time.Date(2026, 12, 16, 0, 10, 0, 0, time.Local)
	rep, _ = twoRoundQuestionReport()
	rep.Metrics.Window.AsOf = localBase.Add(12 * time.Minute).Format(time.RFC3339Nano)
	rep.QuestionsAsOf = rep.Metrics.Window.AsOf
	rep.Questions = []ReportQuestionMark{
		answeredQuestionMark(testQuestionA, askedPrevDay, answeredNextDay),
		openQuestionMark(testQuestionB, localBase.Add(6*time.Hour)),
	}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 1}
	c := markClock{ref: localBase.Add(12 * time.Minute)}
	frame := renderQuestionReport(rep, localBase.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		fmt.Sprintf("Вопрос %s: запрошен %s", ShortID(testQuestionA), askedPrevDay.Format("02.01.2006 15:04:05")),
		fmt.Sprintf("Вопрос %s: ответ %s · ожидание 20м 00с", ShortID(testQuestionA), answeredNextDay.Format("15:04:05")),
		c.open(testQuestionB, localBase.Add(6*time.Hour)),
	)
}

func TestQuestionReportCapsUnansweredWaitAtExternalClosure(t *testing.T) {
	rep, base := noRevmuxQuestionReport()
	closedAt := base.Add(80 * time.Second)
	rep.Metrics.Flow.ExternalClosedAt = strPtr(closedAt.Format(time.RFC3339Nano))
	historical := renderQuestionReport(rep, base.Add(time.Hour))
	if !strings.Contains(historical, "с ответом 1 · открыто 1") || strings.Contains(historical, "без ответа на момент закрытия") {
		t.Fatalf("pre-closure questions lost their historical status: %s", historical)
	}

	rep.Metrics.Flow.State = "closed_external"
	rep.Metrics.Waits.OwnerDecisionWaitMS = 70_000
	rep.Metrics.Autonomy.OwnerDecisionsOpenAtEnd = 0
	for _, snapshot := range []time.Time{closedAt, closedAt.Add(time.Hour)} {
		rep.QuestionsAsOf = snapshot.Format(time.RFC3339Nano)
		rep.Metrics.Window.AsOf = rep.QuestionsAsOf
		frame := renderQuestionReport(rep, snapshot)
		for _, want := range []string{
			"с ответом 1 · открыто 0 · без ответа при закрытии 1",
			"· без ответа на момент закрытия",
			"Без ответа на момент закрытия: " + ShortID(testQuestionB) + " (ожидание 50с)",
			"общее ожидание решений 1м 10с",
		} {
			if !strings.Contains(frame, want) {
				t.Fatalf("snapshot %s missing %q in %s", snapshot, want, frame)
			}
		}
	}
}
