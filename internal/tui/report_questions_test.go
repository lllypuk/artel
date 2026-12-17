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
)

// Visible failure protected by the tests in this file: the report showed only
// the summed decision wait, so the owner could not see when each question was
// asked and answered, which one was still open, or how the per-question waits
// relate to the total. Checks of the aggregate lines alone pass without any
// question mark and would also pass with marks in the wrong place or with the
// summed waits presented as the total.

func answeredQuestionMark(id string, asked, answered time.Time) ReportQuestionMark {
	return ReportQuestionMark{ID: id, AskedAt: asked.Format(time.RFC3339Nano), AnsweredAt: answered.Format(time.RFC3339Nano), Answered: true}
}

func openQuestionMark(id string, asked time.Time) ReportQuestionMark {
	return ReportQuestionMark{ID: id, AskedAt: asked.Format(time.RFC3339Nano)}
}

// twoRoundQuestionReport is a mandatory-revmux request whose questions are
// asked before, during, and between review rounds, with two open questions
// overlapping each other:
//
//	A [10:02 .. 10:04) answered       wait 2m
//	B [10:06 .. 10:12=snapshot) open  wait 6m
//	C [10:09 .. 10:12=snapshot) open  wait 3m
//
// The summed waits are 11m; the de-overlapped union reported as
// waits.owner_decision_wait_ms is 8m (B and C overlap for 3m).
func twoRoundQuestionReport() (*RequestReportDetail, time.Time) {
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
		// Deliberately not in ask order: the timeline must order marks by time.
		Questions: []ReportQuestionMark{
			openQuestionMark(testQuestionC, base.Add(9*time.Minute)),
			answeredQuestionMark(testQuestionA, base.Add(2*time.Minute), base.Add(4*time.Minute)),
			openQuestionMark(testQuestionB, base.Add(6*time.Minute)),
		},
		Metrics: &store.RequestMetricsReport{
			ProjectID: testProjID,
			RequestID: testLiveReqID,
			Window:    store.MetricsWindow{AsOf: at(12 * time.Minute)},
			Flow:      store.RequestFlow{State: "in_progress", OpenElapsedMS: ptrInt64(12 * 60_000)},
			Waits: store.WaitMetric{
				OwnerDecisionWaitMS: 8 * 60_000,
				CombinedHumanWaitMS: 8 * 60_000,
			},
			Autonomy: store.RequestAutonomyMetrics{OwnerDecisionsAsked: 3, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 2},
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

// noRevmuxQuestionReport is a request without mandatory revmux and without
// review rounds, so there is no round to align questions with.
func noRevmuxQuestionReport() (*RequestReportDetail, time.Time) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return base.Add(d).Format(time.RFC3339Nano) }
	return &RequestReportDetail{
		RequestID: testDoneReqID, ProjectName: "Альфа", RequestGoal: "Без обязательного ревью", Loaded: true, QuestionsLoaded: true,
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

func clockAt(t time.Time) string {
	return t.Local().Format("15:04:05")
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

func TestRequestReportQuestionMarksInterleaveByTimeWithoutDoubleCount(t *testing.T) {
	rep, base := twoRoundQuestionReport()
	frame := renderQuestionReport(rep, base.Add(12*time.Minute))

	// Each mark sits by its ask time between the existing ACP and review lines
	// and shows when the decision was requested, when it was answered, and how
	// long the wait lasted.
	assertFrameOrder(t, frame,
		"До раунда 1 (ACP):",
		fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание 2м 00с", ShortID(testQuestionA), clockAt(base.Add(2*time.Minute)), clockAt(base.Add(4*time.Minute))),
		"Раунд 1 (hybrid):",
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание 6м 00с (на снимок)", ShortID(testQuestionB), clockAt(base.Add(6*time.Minute))),
		"Между раундами 1 и 2 (ACP):",
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание 3м 00с (на снимок)", ShortID(testQuestionC), clockAt(base.Add(9*time.Minute))),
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
			clockAt(base.Add(12*time.Minute)), ShortID(testQuestionB), ShortID(testQuestionC)),
	)
	assertAbsent(t, frame, "Ожидание: решения 11м", "расходятся", "неполная")

	// Without overlapping questions the sum equals the total and no overlap
	// is claimed.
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
	// instead of disappearing behind the preceding interval.
	rep.Questions = append(rep.Questions, openQuestionMark(testQuestionC, base.Add(10*time.Minute)))
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 3, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 2}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"Между раундами 1 и 2 (ACP):",
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет", ShortID(testQuestionC), clockAt(base.Add(10*time.Minute))),
		"Раунд 2 (hybrid-final):",
	)
}

func TestRequestReportQuestionsWithoutMandatoryRevmuxAndAbsent(t *testing.T) {
	rep, base := noRevmuxQuestionReport()

	// Coordinator mode without mandatory revmux: the marks follow the single
	// ACP interval in ask order.
	frame := renderQuestionReport(rep, base.Add(70*time.Second))
	assertFrameOrder(t, frame,
		"Внешнее ревью: не требуется · раундов: 0",
		"Работа ACP (без ревью):",
		fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание 40с", ShortID(testQuestionA), clockAt(base.Add(10*time.Second)), clockAt(base.Add(50*time.Second))),
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание 40с (на снимок)", ShortID(testQuestionB), clockAt(base.Add(30*time.Second))),
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1",
		"Сумма ожиданий 1м 20с, но перекрытие 20с учтено один раз — общее ожидание решений 1м 00с.",
	)
	assertAbsent(t, frame, "Раунд 1", "Время интервалов и раундов неизвестно")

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
		fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s", ShortID(testQuestionA), clockAt(base.Add(10*time.Second)), clockAt(base.Add(50*time.Second))),
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1",
	)
	assertAbsent(t, frame, "Время интервалов и раундов неизвестно")

	// Stale questions kept after a failed refresh are marked as previous data.
	stale, _ := noRevmuxQuestionReport()
	stale.QuestionsStale = true
	stale.QuestionsError = "Не удалось загрузить данные с arteld"
	frame = renderQuestionReport(stale, base.Add(70*time.Second))
	assertFrameOrder(t, frame,
		"Не удалось обновить вопросы: Не удалось загрузить данные с arteld (показаны прежние данные)",
		"Вопросы владельцу: 2 · с ответом 1 · открыто 1 (прежние данные)",
	)
}

func TestRequestReportQuestionIncompleteHistoryIsNotMadePrecise(t *testing.T) {
	// The summary counts disagree with the loaded history: no relation between
	// the per-question waits and the total may be claimed.
	rep, base := twoRoundQuestionReport()
	rep.Metrics.Autonomy.OwnerDecisionsAnswered = 2
	rep.Metrics.Autonomy.OwnerDecisionsOpenAtEnd = 0
	frame := renderQuestionReport(rep, base.Add(12*time.Minute))
	if !strings.Contains(frame, "Вопросы расходятся со сводкой или история неполная: в списке задано 3, с ответом 1, открыто 2; в сводке задано 3, с ответом 2, открыто 0. Ожидания по вопросам с общим не сверены.") {
		t.Fatalf("disagreeing counters must be reported instead of reconciled silently:\n%s", frame)
	}
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет", "общее ожидание решений")
	// The per-question waits themselves stay visible and correct.
	assertFrameOrder(t, frame,
		fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание 2м 00с", ShortID(testQuestionA), clockAt(base.Add(2*time.Minute)), clockAt(base.Add(4*time.Minute))),
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание 6м 00с (на снимок)", ShortID(testQuestionB), clockAt(base.Add(6*time.Minute))),
	)

	// A total the loaded history cannot reproduce is not explained either.
	rep, _ = twoRoundQuestionReport()
	rep.Metrics.Waits.OwnerDecisionWaitMS = 9 * 60_000
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	if !strings.Contains(frame, "Число вопросов сходится со сводкой, но их ожидания не воспроизводят общее ожидание решений") {
		t.Fatalf("a total the history cannot reproduce must not be explained:\n%s", frame)
	}
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет")

	// Matching counts with an unknown wait: the daemon counts a choice without
	// a time as unanswered, so the counters agree while no wait can be given.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = []ReportQuestionMark{
		{ID: testQuestionB, AskedAt: base.Add(6 * time.Minute).Format(time.RFC3339Nano), AnsweredAt: "not-a-time", Answered: true},
	}
	rep.Metrics.Waits = store.WaitMetric{OwnerDecisionWaitMS: 6 * 60_000}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 0, OwnerDecisionsOpenAtEnd: 1}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"Вопрос bbbbbbbb: запрошен "+clockAt(base.Add(6*time.Minute))+" → ответ записен, время ответа неизвестно · ожидание н/д",
		"Вопросы владельцу: 1 · с ответом 1 · открыто 0",
		"Число вопросов сходится со сводкой, но время части вопросов неизвестно",
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет", "Открыты на снимок")

	// A clipped history is named incomplete and never reconciled.
	rep, _ = twoRoundQuestionReport()
	rep.QuestionsClipped = true
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"История вопросов неполная: прочитаны только первые 3 вопросов.",
		"Вопросы расходятся со сводкой или история неполная",
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет")

	// Unusable timestamps yield explicit unknowns: an unknown ask time is not
	// placed on the timeline, an answer without a time has no invented wait,
	// and a question asked after the snapshot has no wait measured against it.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = []ReportQuestionMark{
		{ID: testQuestionA, AskedAt: "not-a-time", AnsweredAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), Answered: true},
		{ID: testQuestionB, AskedAt: base.Add(6 * time.Minute).Format(time.RFC3339Nano), AnsweredAt: "not-a-time", Answered: true},
		{ID: testQuestionC, AskedAt: base.Add(13 * time.Minute).Format(time.RFC3339Nano)},
	}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 0, OwnerDecisionsOpenAtEnd: 2}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		"Во время раунда 1 (ACP):",
		fmt.Sprintf("Вопрос %s: запрошен %s → ответ записен, время ответа неизвестно · ожидание н/д", ShortID(testQuestionB), clockAt(base.Add(6*time.Minute))),
		"Между раундами 1 и 2 (ACP):",
		"После раунда 2 (ACP):",
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание н/д (задан после снимка)", ShortID(testQuestionC), clockAt(base.Add(13*time.Minute))),
		"Вопросы владельцу: 3 · с ответом 1 · открыто 1 · без времени запроса: 1",
		"Заданы после снимка (в сводке их ещё нет): "+ShortID(testQuestionC)+" (ожидание н/д)",
		fmt.Sprintf("Вопрос %s: время запроса неизвестно · ответ %s · ожидание н/д", ShortID(testQuestionA), clockAt(base.Add(4*time.Minute))),
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет", "Открыты на снимок")

	// An answer recorded before its question is not turned into a wait.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = []ReportQuestionMark{
		{ID: testQuestionA, AskedAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), AnsweredAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano), Answered: true},
	}
	rep.Metrics.Waits = store.WaitMetric{}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 1}
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	if !strings.Contains(frame, fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание н/д (ответ раньше запроса)",
		ShortID(testQuestionA), clockAt(base.Add(4*time.Minute)), clockAt(base.Add(2*time.Minute)))) {
		t.Fatalf("an answer earlier than its question must yield an unknown wait:\n%s", frame)
	}
	assertAbsent(t, frame, "ожидание 0с", "перекрытий нет")

	// Without stats request there is no total to relate the waits to. An open
	// wait is still measured, but only up to the snapshot time that is known.
	rep, _ = twoRoundQuestionReport()
	rep.Metrics = nil
	rep.MetricsError = "Не удалось загрузить данные с arteld"
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание 2м 00с", ShortID(testQuestionA), clockAt(base.Add(2*time.Minute)), clockAt(base.Add(4*time.Minute))),
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание 6м 00с (на снимок)", ShortID(testQuestionB), clockAt(base.Add(6*time.Minute))),
		"Вопросы владельцу: 3 · с ответом 1 · открыто 2",
		"Сводка недоступна: ожидания по вопросам с общим ожиданием не сверены.",
		fmt.Sprintf("Открыты на снимок %s:", clockAt(base.Add(12*time.Minute))),
	)
	assertAbsent(t, frame, "Сумма ожиданий", "перекрытий нет")

	// With neither stats request nor stats reviews there is no snapshot time at
	// all, so an open wait stays unknown instead of being guessed from the
	// wall clock.
	rep.Reviews = nil
	rep.ReviewsError = "Не удалось загрузить данные с arteld"
	frame = renderQuestionReport(rep, base.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание 2м 00с", ShortID(testQuestionA), clockAt(base.Add(2*time.Minute)), clockAt(base.Add(4*time.Minute))),
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание н/д (нет времени снимка)", ShortID(testQuestionB), clockAt(base.Add(6*time.Minute))),
		"Открыты (время снимка неизвестно): "+ShortID(testQuestionB)+" (ожидание н/д)",
	)
	assertAbsent(t, frame, "на снимок")

	// Intervals and rounds without start times cannot be aligned with: the
	// existing timeline keeps its order and questions follow it in ask order.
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
		fmt.Sprintf("Вопрос %s: запрошен %s", ShortID(testQuestionA), clockAt(base.Add(2*time.Minute))),
		fmt.Sprintf("Вопрос %s: запрошен %s", ShortID(testQuestionB), clockAt(base.Add(6*time.Minute))),
		"Время интервалов и раундов неизвестно: вопросы показаны после хронологии в порядке запроса.",
	)
	// The waits and their relation to the total do not depend on the timeline.
	if !strings.Contains(frame, "перекрытие 3м 00с учтено один раз — общее ожидание решений 8м 00с.") {
		t.Fatalf("unaligned timeline must not affect the per-question waits:\n%s", frame)
	}

	// A timeline without questions never shows the alignment note.
	rep, _ = twoRoundQuestionReport()
	rep.Questions = nil
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{}
	rep.Metrics.Waits = store.WaitMetric{}
	for i := range rep.Reviews.Rounds {
		rep.Reviews.Rounds[i].CreatedAt, rep.Reviews.Rounds[i].StartedAt, rep.Reviews.Rounds[i].FinishedAt = "", nil, nil
	}
	assertAbsent(t, renderQuestionReport(rep, base.Add(12*time.Minute)), "Время интервалов и раундов неизвестно", "• Вопрос")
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
	if !strings.Contains(raw, "Вопрос [СКРЫТО]: запрошен") {
		t.Fatalf("expected a redacted question identifier:\n%s", raw)
	}

	// Events on another calendar day than the snapshot carry their date, so a
	// question asked before midnight is not mistaken for a later time of day.
	// Local dates are used so the claim holds in any time zone.
	localBase := time.Date(2026, 12, 16, 10, 0, 0, 0, time.Local)
	askedPrevDay := time.Date(2026, 12, 15, 23, 50, 0, 0, time.Local)
	answeredNextDay := time.Date(2026, 12, 16, 0, 10, 0, 0, time.Local)
	rep, _ = twoRoundQuestionReport()
	rep.Metrics.Window.AsOf = localBase.Add(12 * time.Minute).Format(time.RFC3339Nano)
	rep.Questions = []ReportQuestionMark{
		answeredQuestionMark(testQuestionA, askedPrevDay, answeredNextDay),
		openQuestionMark(testQuestionB, localBase.Add(6*time.Hour)),
	}
	rep.Metrics.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 2, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 1}
	frame := renderQuestionReport(rep, localBase.Add(12*time.Minute))
	assertFrameOrder(t, frame,
		fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание 20м 00с",
			ShortID(testQuestionA), askedPrevDay.Format("02.01.2006 15:04:05"), answeredNextDay.Format("15:04:05")),
		fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет", ShortID(testQuestionB), localBase.Add(6*time.Hour).Format("15:04:05")),
	)
}
