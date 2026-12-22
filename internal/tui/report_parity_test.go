package tui_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	_ "modernc.org/sqlite"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/tui"
)

const parityOwnerToken = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"

// TestRequestReportRealSQLiteAndHTTPParity verifies end-to-end numerical parity
// between real SQLite-backed GET /v1/stats/requests/{id} + /reviews (the exact
// endpoints backing artelctl stats request and artelctl stats reviews) and the
// rendered "Время и ревью" screen in arteltui across:
//  1. Overlapping ACP turns, owner decision wait overlapping a blocked turn,
//     confirmed owner recovery, card review & rework returns, and 2 revmux rounds.
//  2. A completed request without reviews (review_required=false, 0 rounds).
//  3. A legacy/incomplete request (reconciled turn + pre-v21 round with unknown telemetry).
//  4. Question events against requests decisions: the ask and answer of a
//     question placed by their own times before a review round, overlapping
//     questions answered out of ask order together with an open one on a
//     request without mandatory revmux, and an explicit absence of questions.
//  5. Separate waits that keep a fraction of a millisecond: the daemon
//     truncates their union once, and the report must reconcile with it.
func TestRequestReportRealSQLiteAndHTTPParity(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "artel.sqlite")
	st, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	base := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Second)
	revProjID := seedProject(t, db, "Проект с ревью", filepath.Join(dir, "repo-rev"), domain.ReviewModeRevmux, base)
	plainProjID := seedProject(t, db, "Проект без ревью", filepath.Join(dir, "repo-plain"), domain.ReviewModeCoordinator, base)

	revReqID := seedMultiRoundOverlapRequest(t, db, revProjID, base)
	noRevReqID := seedNoReviewRequest(t, db, plainProjID, base)
	legacyReqID := seedLegacyIncompleteRequest(t, db, revProjID, base)
	questionsReqID, firstID, secondID, openID := seedQuestionTimelineRequest(t, db, plainProjID, base)
	fractionReqID := seedDisjointFractionWaitsRequest(t, db, plainProjID, base)

	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = api.Protect(parityOwnerToken, srv.Listener.Addr().String(), api.New(t.Context(), st))
	localtest.Start(t, srv)
	defer srv.Close()

	client, err := tui.NewClient(localtest.Daemon(t, srv.URL), parityOwnerToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	t.Run("overlap_wait_return_multi_round_cli_parity", func(t *testing.T) {
		checkMultiRoundOverlapParity(t, srv.URL, client, revReqID, base)
	})
	t.Run("no_review_variant_cli_parity", func(t *testing.T) {
		checkNoReviewParity(t, srv.URL, client, noRevReqID, base)
	})
	t.Run("legacy_incomplete_no_false_zeros", func(t *testing.T) {
		checkLegacyIncompleteParity(t, srv.URL, client, legacyReqID, base)
	})
	t.Run("interleaved_questions_without_revmux_cli_parity", func(t *testing.T) {
		checkQuestionTimelineParity(t, srv.URL, client, questionsReqID, firstID, secondID, openID)
	})
	t.Run("disjoint_sub_millisecond_waits_cli_parity", func(t *testing.T) {
		checkDisjointWaitsParity(t, srv.URL, client, fractionReqID)
	})
}

// localClockSince renders a timestamp the way the report does for questions
// read at the snapshot ref: a time of day in the local time zone of the
// terminal, with the calendar date when the event falls on another local day
// than that snapshot. Tests must follow the same rule, because the local day
// of a fixture time depends on the time zone of the machine.
func localClockSince(ref, ts time.Time) string {
	r, l := ref.Local(), ts.Local()
	if r.Year() != l.Year() || r.YearDay() != l.YearDay() {
		return l.Format("02.01.2006 15:04:05")
	}
	return l.Format("15:04:05")
}

// askedMarkText is the ask mark the report must render for a decision served
// by requests decisions, or "" when its ask time is unusable.
func askedMarkText(ref time.Time, dec domain.RequestDecision) string {
	asked, err := time.Parse(time.RFC3339Nano, dec.CreatedAt)
	if err != nil {
		return ""
	}
	if dec.AnsweredAt == "" {
		return fmt.Sprintf("Вопрос %s: запрошен %s · ответа нет", tui.ShortID(dec.ID), localClockSince(ref, asked))
	}
	return fmt.Sprintf("Вопрос %s: запрошен %s", tui.ShortID(dec.ID), localClockSince(ref, asked))
}

// answeredMarkText is the answer mark the report must render for a decision
// served by requests decisions, or "" when a time is unusable. The wait of the
// question is shown on this mark alone.
func answeredMarkText(ref time.Time, dec domain.RequestDecision) string {
	asked, err := time.Parse(time.RFC3339Nano, dec.CreatedAt)
	if err != nil {
		return ""
	}
	answered, err := time.Parse(time.RFC3339Nano, dec.AnsweredAt)
	if err != nil {
		return ""
	}
	wait := answered.Sub(asked).Milliseconds()
	return fmt.Sprintf("Вопрос %s: ответ %s · ожидание %s",
		tui.ShortID(dec.ID), localClockSince(ref, answered), tui.FormatReportDurationMS(&wait))
}

// flatFrame renders a report with every line visible and returns the frame
// both as lines and with wrapped lines joined.
func flatFrame(s *tui.State, now time.Time) (flat, plain string) {
	plain = strings.Join(tui.RenderPlainLines(s, 120, 40, now), "\n")
	return strings.Join(strings.Fields(plain), " "), plain
}

func assertFlatContains(t *testing.T, flat, plain, label string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(flat, want) {
			t.Fatalf("%s: missing %q in rendered report:\n%s", label, want, plain)
		}
	}
}

func assertFlatAbsent(t *testing.T, flat, plain, label string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(flat, text) {
			t.Fatalf("%s: frame must not contain %q:\n%s", label, text, plain)
		}
	}
}

// assertFlatOrder fails when the markers do not appear in the given order.
func assertFlatOrder(t *testing.T, flat, plain, label string, markers ...string) {
	t.Helper()
	prev := -1
	for _, marker := range markers {
		idx := strings.Index(flat, marker)
		if idx <= prev {
			t.Fatalf("%s: expected %q after the previous marker (idx=%d prev=%d):\n%s", label, marker, idx, prev, plain)
		}
		prev = idx
	}
}

// fetchDecisions reads the request decision history the way artelctl does.
func fetchDecisions(t *testing.T, baseURL, reqID string) []domain.RequestDecision {
	t.Helper()
	var page struct {
		Items []domain.RequestDecision `json:"items"`
	}
	fetchOwnerJSON(t, baseURL+"/acp/v1/requests/"+reqID+"/decisions", &page)
	return page.Items
}

// checkQuestionTimelineParity verifies on isolated data, for a request without
// mandatory revmux, that the ask and answer events of overlapping questions are
// shown in the order of their own times, that each wait is shown once, that the
// reported total is the de-overlapped union rather than the sum, and that
// every figure agrees with stats request and requests decisions.
func checkQuestionTimelineParity(t *testing.T, baseURL string, client *tui.Client, reqID, firstID, secondID, openID string) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	first, second, open := questionParityDecisions(t, fetchDecisions(t, baseURL, reqID), firstID, secondID, openID)
	if cliReq.Autonomy.OwnerDecisionsAsked != 3 || cliReq.Autonomy.OwnerDecisionsAnswered != 2 || cliReq.Autonomy.OwnerDecisionsOpenAtEnd != 1 {
		t.Fatalf("expected two answered and one open decision in CLI counters: %+v", cliReq.Autonomy)
	}

	rep := client.FetchRequestReport(t.Context(), reqID, "Проект без ревью", "Вопросы без ревью")
	assertQuestionParityReport(t, &rep, firstID, secondID, openID)

	// The open wait is measured to the snapshot of the questions, which the
	// report binds to stats request. The daemon computes the total from the
	// same instant, so the two agree.
	if rep.QuestionsAsOf != rep.Metrics.Window.AsOf {
		t.Fatalf("questions must be bound to the snapshot of stats request: questions=%q metrics=%q", rep.QuestionsAsOf, rep.Metrics.Window.AsOf)
	}
	asOf, err := time.Parse(time.RFC3339Nano, rep.QuestionsAsOf)
	if err != nil {
		t.Fatal(err)
	}
	askedOpen, err := time.Parse(time.RFC3339Nano, open.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	openWait := asOf.Sub(askedOpen).Milliseconds()
	// The first question waits 40s and the second 10s. The second question and
	// the open one overlap the first one for 15s in total.
	sum := (50 * time.Second) + asOf.Sub(askedOpen)
	summedWait := tui.FormatReportDurationMS(int64Ptr(sum.Milliseconds()))
	wantTotal := tui.FormatReportDurationMS(&rep.Metrics.Waits.OwnerDecisionWaitMS)
	wantOpenMark := fmt.Sprintf("Вопрос %s: запрошен %s · ответа нет", tui.ShortID(openID), localClockSince(asOf, askedOpen))
	marks := []string{askedMarkText(asOf, *first), askedMarkText(asOf, *second), answeredMarkText(asOf, *second), wantOpenMark, answeredMarkText(asOf, *first)}
	for _, mark := range []string{marks[0], marks[1], marks[2], marks[4]} {
		if mark == "" {
			t.Fatal("seeded decision has no parseable ask and answer times")
		}
	}

	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestReport, Report: &rep})
	flat, plain := flatFrame(s, asOf)
	assertFlatContains(t, flat, plain, "question timeline parity mismatch",
		"Внешнее ревью: не требуется · раундов: 0",
		fmt.Sprintf("Ожидание: решения %s", wantTotal),
		"Вопросы владельцу: 3 · с ответом 2 · открыто 1",
		fmt.Sprintf("Сумма ожиданий %s, но перекрытие 15с учтено один раз — общее ожидание решений %s.", summedWait, wantTotal),
		fmt.Sprintf("Открыты на снимок %s: %s (ожидание %s)", localClockSince(asOf, asOf), tui.ShortID(openID), tui.FormatReportDurationMS(&openWait)),
	)
	// Events keep the order of their own times next to the single ACP
	// interval: the second question is asked and answered before the first
	// one is answered, and the open one is asked in between.
	assertFlatOrder(t, flat, plain, "question order broken", append([]string{"Работа ACP (без ревью):"}, marks...)...)
	assertFlatAbsent(t, flat, plain, "dialogue text leaked or summed waits reported as the decision wait",
		parityQuestionMarker, "Вариант", "Ожидание: решения "+summedWait)
}

// questionParityDecisions returns the seeded decisions as served by requests
// decisions: the first and the second one answered, the last one still open.
func questionParityDecisions(t *testing.T, decisions []domain.RequestDecision, firstID, secondID, openID string) (first, second, open *domain.RequestDecision) {
	t.Helper()
	for i := range decisions {
		switch decisions[i].ID {
		case firstID:
			first = &decisions[i]
		case secondID:
			second = &decisions[i]
		case openID:
			open = &decisions[i]
		}
	}
	if first == nil || second == nil || open == nil || first.Choice == "" || first.AnsweredAt == "" || second.Choice == "" || second.AnsweredAt == "" || open.Choice != "" || open.AnsweredAt != "" {
		t.Fatalf("expected two answered and one open decision: %+v", decisions)
	}
	return first, second, open
}

// assertQuestionParityReport checks that the report loaded the request without
// mandatory revmux together with all three decisions, reduced to their identity
// and recorded answer state.
func assertQuestionParityReport(t *testing.T, rep *tui.RequestReportDetail, firstID, secondID, openID string) {
	t.Helper()
	if rep.MetricsError != "" || rep.ReviewsError != "" || rep.QuestionsError != "" ||
		!rep.QuestionsLoaded || rep.QuestionsClipped || len(rep.Questions) != 3 {
		t.Fatalf("unexpected report state: metrics=%q reviews=%q questions=%q loaded=%t clipped=%t marks=%d",
			rep.MetricsError, rep.ReviewsError, rep.QuestionsError, rep.QuestionsLoaded, rep.QuestionsClipped, len(rep.Questions))
	}
	if rep.Reviews.ReviewRequired || rep.Reviews.Revmux.TotalRounds != 0 {
		t.Fatalf("expected a request without mandatory revmux: required=%t rounds=%d", rep.Reviews.ReviewRequired, rep.Reviews.Revmux.TotalRounds)
	}
	byID := map[string]tui.ReportQuestionMark{}
	for _, m := range rep.Questions {
		byID[m.ID] = m
	}
	for id, wantAnswered := range map[string]bool{firstID: true, secondID: true, openID: false} {
		mark, ok := byID[id]
		if !ok || mark.Answered != wantAnswered || (mark.AnsweredAt != "") != wantAnswered {
			t.Fatalf("question marks diverge from requests decisions: %+v", rep.Questions)
		}
	}
}

// checkMultiRoundQuestionParity verifies that the answered question of the
// multi-round request is placed by its own event times between the leading ACP
// interval and Round 1 and reconciles with the decision wait of the CLI.
func checkMultiRoundQuestionParity(t *testing.T, baseURL string, s *tui.State, rep *tui.RequestReportDetail, flat, plain, wantDecWait string, now time.Time) {
	t.Helper()
	decisions := fetchDecisions(t, baseURL, rep.RequestID)
	if len(decisions) != 1 || decisions[0].Choice == "" || decisions[0].AnsweredAt == "" {
		t.Fatalf("expected one answered decision from requests decisions: %+v", decisions)
	}
	ref, err := time.Parse(time.RFC3339Nano, rep.QuestionsAsOf)
	if err != nil {
		t.Fatalf("questions must be bound to a snapshot of stats request: %q", rep.QuestionsAsOf)
	}
	wantAsked, wantAnswered := askedMarkText(ref, decisions[0]), answeredMarkText(ref, decisions[0])
	if wantAsked == "" || !strings.Contains(wantAnswered, "ожидание "+wantDecWait) {
		t.Fatalf("answer mark %q must carry the decision wait of CLI (%s)", wantAnswered, wantDecWait)
	}
	// The question was asked at 2m and answered at 4m, before Round 1 starts
	// at 5m, so both of its marks belong between the leading ACP interval and
	// Round 1, the ask before the answer.
	assertFlatOrder(t, flat, plain, "chronological order broken", "До раунда 1 (ACP):", wantAsked, wantAnswered, "Раунд 1 (hybrid):")
	if !rep.QuestionsLoaded || rep.QuestionsError != "" || len(rep.Questions) != 1 {
		t.Fatalf("report must load the single decision as one question mark: loaded=%t err=%q marks=%d",
			rep.QuestionsLoaded, rep.QuestionsError, len(rep.Questions))
	}
	s.Views[len(s.Views)-1].Report = rep
	questionsFlat, questionsPlain := flatFrame(s, now)
	assertFlatContains(t, questionsFlat, questionsPlain, "question summary parity mismatch",
		"Вопросы владельцу: 1 · с ответом 1 · открыто 0",
		fmt.Sprintf("перекрытий нет, сумма равна общему ожиданию решений %s.", wantDecWait))
	// The wait is shown once, on the answer mark, and is not repeated in the summary.
	if got := strings.Count(questionsFlat, "ожидание "+wantDecWait); got != 1 {
		t.Fatalf("the wait of the question must be shown exactly once, shown %d times:\n%s", got, questionsPlain)
	}
	assertFlatAbsent(t, questionsFlat, questionsPlain, "question or choice text leaked into the report", "Подход?", "owner", "ответа нет")
}

// checkDisjointWaitsParity verifies against the real store that separate waits
// keeping a fraction of a millisecond reconcile with the total. The daemon
// truncates the whole union once, so two disjoint waits of 1000.6 ms are
// 2001 ms; truncating every merged span on its own would make 2000 ms of them
// and a complete history look inconsistent.
func checkDisjointWaitsParity(t *testing.T, baseURL string, client *tui.Client, reqID string) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	if cliReq.Waits.OwnerDecisionWaitMS != 2001 || cliReq.Autonomy.OwnerDecisionsAnswered != 2 {
		t.Fatalf("expected two disjoint waits of 1000.6 ms to total 2001 ms in the CLI: waits=%+v autonomy=%+v", cliReq.Waits, cliReq.Autonomy)
	}

	rep := client.FetchRequestReport(t.Context(), reqID, "Проект без ревью", "Вопросы с долями миллисекунд")
	if rep.MetricsError != "" || rep.ReviewsError != "" || rep.QuestionsError != "" ||
		!rep.QuestionsLoaded || rep.QuestionsClipped || len(rep.Questions) != 2 {
		t.Fatalf("unexpected report state: metrics=%q reviews=%q questions=%q loaded=%t clipped=%t marks=%d",
			rep.MetricsError, rep.ReviewsError, rep.QuestionsError, rep.QuestionsLoaded, rep.QuestionsClipped, len(rep.Questions))
	}
	asOf, err := time.Parse(time.RFC3339Nano, rep.QuestionsAsOf)
	if err != nil {
		t.Fatalf("questions must be bound to a snapshot of stats request: %q", rep.QuestionsAsOf)
	}
	decisions := fetchDecisions(t, baseURL, reqID)
	if len(decisions) != 2 {
		t.Fatalf("expected two decisions from requests decisions: %+v", decisions)
	}

	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestReport, Report: &rep})
	flat, plain := flatFrame(s, asOf)
	assertFlatContains(t, flat, plain, "disjoint waits parity mismatch",
		"Вопросы владельцу: 2 · с ответом 2 · открыто 0",
		"перекрытий нет, сумма равна общему ожиданию решений 2.001с.",
		askedMarkText(asOf, decisions[0]),
		answeredMarkText(asOf, decisions[0]),
		askedMarkText(asOf, decisions[1]),
		answeredMarkText(asOf, decisions[1]),
	)
	assertFlatAbsent(t, flat, plain, "separate sub-millisecond waits must not look inconsistent",
		"не сверены", "не воспроизводят", "расходятся", "Сумма ожиданий", "ответа нет")
}

func int64Ptr(v int64) *int64 { return &v }

func checkMultiRoundOverlapParity(t *testing.T, baseURL string, client *tui.Client, revReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+revReqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+revReqID+"/reviews", &cliRev)

	// Sanity-check that real SQLite actually produced overlapping turns and overlapping waits.
	if cliReq.Effort.Total.WallClockActiveMS == nil || cliReq.Effort.Total.TotalMS == nil {
		t.Fatalf("expected non-nil effort metrics: %+v", cliReq.Effort.Total)
	}
	if *cliReq.Effort.Total.WallClockActiveMS >= *cliReq.Effort.Total.TotalMS {
		t.Fatalf("expected real SQLite turn overlap (wall < total): wall=%d total=%d",
			*cliReq.Effort.Total.WallClockActiveMS, *cliReq.Effort.Total.TotalMS)
	}
	if cliReq.Waits.OverlapMS <= 0 {
		t.Fatalf("expected real SQLite wait/block overlap > 0, got %+v", cliReq.Waits)
	}

	rep := client.FetchRequestReport(t.Context(), revReqID, "Проект с ревью", "Сложный запрос с ревью")
	if rep.MetricsError != "" || rep.ReviewsError != "" {
		t.Fatalf("unexpected report errors: metrics=%q reviews=%q", rep.MetricsError, rep.ReviewsError)
	}

	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(12 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestReport, Report: &rep})

	// Must be explainable on a single 120x32 screen and match every CLI figure verbatim.
	lines := tui.RenderPlainLines(s, 120, 32, base.Add(12*time.Minute))
	plain := strings.Join(lines, "\n")
	flat := strings.Join(strings.Fields(plain), " ")

	wantWall := tui.FormatReportDurationMS(cliReq.Effort.Total.WallClockActiveMS)
	wantSum := tui.FormatReportDurationMS(cliReq.Effort.Total.TotalMS)
	wantLead := tui.FormatReportDurationMS(cliReq.Flow.LeadTimeMS)
	wantDecWait := tui.FormatReportDurationMS(&cliReq.Waits.OwnerDecisionWaitMS)
	wantBlkWait := tui.FormatReportDurationMS(&cliReq.Waits.BlockedMS)
	wantCombWait := tui.FormatReportDurationMS(&cliReq.Waits.CombinedHumanWaitMS)
	wantOverlap := tui.FormatReportDurationMS(&cliReq.Waits.OverlapMS)

	var betweenIv *store.RequestReviewACPInterval
	for i := range cliRev.ACP.Intervals {
		if cliRev.ACP.Intervals[i].Kind == store.ReviewIntervalBetweenReviews {
			betweenIv = &cliRev.ACP.Intervals[i]
			break
		}
	}
	if betweenIv == nil || betweenIv.Effort.Total.WallClockActiveMS == nil || betweenIv.Usage.TotalTokens.Total == nil {
		t.Fatalf("expected populated between_reviews interval in CLI report: %+v", cliRev.ACP.Intervals)
	}
	wantBetweenLine := fmt.Sprintf("Между раундами 1 и 2 (ACP): активно %s · ходов %d",
		tui.FormatReportDurationMS(betweenIv.Effort.Total.WallClockActiveMS), betweenIv.Usage.ACPTurns)
	wantBetweenTok := fmt.Sprintf("токены %d (%d/%d ход.)",
		*betweenIv.Usage.TotalTokens.Total, betweenIv.Usage.TotalTokens.ReportedTurns, betweenIv.Usage.TotalTokens.TotalTurns)

	assertFlatContains(t, flat, plain, "parity mismatch in rendered 120x32 report",
		fmt.Sprintf("Общий срок: %s", wantLead),
		fmt.Sprintf("Активно ACP (без перекрытий): %s (сумма ходов: %s) · ходов ACP: %d", wantWall, wantSum, cliReq.Usage.ACPTurns),
		fmt.Sprintf("Ожидание: решения %s · блокировки %s · объединение (решения ∪ блокировки) %s · пересечение %s",
			wantDecWait, wantBlkWait, wantCombWait, wantOverlap),
		fmt.Sprintf("Токены ACP: %d (%d/%d ход.)", *cliReq.Usage.TotalTokens.Total, cliReq.Usage.TotalTokens.ReportedTurns, cliReq.Usage.TotalTokens.TotalTurns),
		fmt.Sprintf("Токены revmux (отдельно): %d (%d/%d раунд.)", *cliRev.Revmux.Tokens.Total, cliRev.Revmux.Tokens.ReportedRounds, cliRev.Revmux.Tokens.TotalRounds),
		fmt.Sprintf("отправок на ревью %d · возвратов с ревью %d · всего возвратов в разработку %d",
			cliReq.Quality.ReviewSubmissions, cliReq.Quality.ReviewReturns, cliReq.Quality.ReworkReturns),
		fmt.Sprintf("От имени владельца: решений %d (ответов %d, откр. %d) · сообщений %d · подтв. снятий блокировки %d",
			cliReq.Autonomy.OwnerDecisionsAsked, cliReq.Autonomy.OwnerDecisionsAnswered, cliReq.Autonomy.OwnerDecisionsOpenAtEnd,
			cliReq.Autonomy.OwnerMessages, cliReq.Autonomy.ConfirmedOperationalRecoveries),
		"До раунда 1 (ACP):",
		fmt.Sprintf("Раунд 1 (hybrid): есть замечания · блок. замечаний: %d · длит.: revmux %s",
			*cliRev.Rounds[0].GatingCount, tui.FormatReportDurationMS(cliRev.Rounds[0].Revmux.DurationMS)),
		fmt.Sprintf("токены revmux: %d", *cliRev.Rounds[0].Revmux.Tokens),
		wantBetweenLine,
		wantBetweenTok,
		fmt.Sprintf("Раунд 2 (hybrid-final): пройдено · блок. замечаний: %d · длит.: revmux %s",
			*cliRev.Rounds[1].GatingCount, tui.FormatReportDurationMS(cliRev.Rounds[1].Revmux.DurationMS)),
		fmt.Sprintf("токены revmux: %d", *cliRev.Rounds[1].Revmux.Tokens),
		"После раунда 2 (ACP):",
	)

	// Verify strict chronological ordering of intervals and rounds on screen,
	// with the answered question placed by its ask time before Round 1.
	checkMultiRoundQuestionParity(t, baseURL, s, &rep, flat, plain, wantDecWait, base.Add(12*time.Minute))
	assertFlatOrder(t, flat, plain, "chronological order broken",
		"До раунда 1 (ACP):",
		"Раунд 1 (hybrid):",
		wantBetweenLine,
		"Раунд 2 (hybrid-final):",
		"После раунда 2 (ACP):",
	)

	// Also verify ViewRequest summary uses wall_clock_active_ms matching CLI.
	reqDetail := client.FetchRequestDetail(t.Context(), revReqID, "Проект с ревью")
	sReq := tui.NewState(baseURL)
	sReq.Views = append(sReq.Views, tui.ViewFrame{Kind: tui.ViewRequest, Request: &reqDetail})
	reqPlain := strings.Join(tui.RenderPlainLines(sReq, 120, 30, base.Add(12*time.Minute)), "\n")
	wantSummaryActive := fmt.Sprintf("Активно ACP: %s (сумма ходов %s)", wantWall, wantSum)
	if !strings.Contains(reqPlain, wantSummaryActive) {
		t.Fatalf("ViewRequest summary must match CLI wall_clock_active_ms (%q):\n%s", wantSummaryActive, reqPlain)
	}
}

func checkNoReviewParity(t *testing.T, baseURL string, client *tui.Client, noRevReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+noRevReqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+noRevReqID+"/reviews", &cliRev)

	rep := client.FetchRequestReport(t.Context(), noRevReqID, "Проект без ревью", "Обычная задача")
	if rep.MetricsError != "" || rep.ReviewsError != "" {
		t.Fatalf("unexpected report errors: metrics=%q reviews=%q", rep.MetricsError, rep.ReviewsError)
	}
	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestReport, Report: &rep})
	flat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(s, 120, 30, base.Add(12*time.Minute)), "\n")), " ")

	assertFlatContains(t, flat, flat, "no-review parity mismatch",
		fmt.Sprintf("Общий срок: %s", tui.FormatReportDurationMS(cliReq.Flow.LeadTimeMS)),
		fmt.Sprintf("Токены ACP: %d (%d/%d ход.) · Токены revmux (отдельно): — (0 раундов)",
			*cliReq.Usage.TotalTokens.Total, cliReq.Usage.TotalTokens.ReportedTurns, cliReq.Usage.TotalTokens.TotalTurns),
		"Внешнее ревью: не требуется · раундов: 0",
		"Работа ACP (без ревью):",
	)

	// A request without decisions states their absence explicitly, matching
	// the zero decision counters of the CLI, instead of showing nothing.
	if !rep.QuestionsLoaded || rep.QuestionsError != "" || rep.QuestionsClipped || len(rep.Questions) != 0 || cliReq.Autonomy.OwnerDecisionsAsked != 0 {
		t.Fatalf("expected a loaded empty question history: loaded=%t err=%q marks=%d cli_asked=%d",
			rep.QuestionsLoaded, rep.QuestionsError, len(rep.Questions), cliReq.Autonomy.OwnerDecisionsAsked)
	}
	assertFlatContains(t, flat, flat, "absence of questions must be stated", "Вопросов владельцу в этом запросе не задавали.")
	assertFlatAbsent(t, flat, flat, "absent questions must not render marks", "• Вопрос")
}

func checkLegacyIncompleteParity(t *testing.T, baseURL string, client *tui.Client, legacyReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+legacyReqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+legacyReqID+"/reviews", &cliRev)

	if cliReq.Effort.Total.WallClockActiveMS != nil || cliRev.Rounds[0].Revmux.Status != domain.RequestReviewTelemetryUnknown {
		t.Fatalf("expected SQLite legacy/incomplete metrics: effort=%+v rev=%+v", cliReq.Effort.Total, cliRev.Rounds[0].Revmux)
	}

	rep := client.FetchRequestReport(t.Context(), legacyReqID, "Проект с ревью", "Старый запрос")
	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestReport, Report: &rep})
	plain := strings.Join(tui.RenderPlainLines(s, 130, 32, base.Add(12*time.Minute)), "\n")
	flat := strings.Join(strings.Fields(plain), " ")

	for _, want := range []string{
		"Активно ACP (без перекрытий): н/д (неизв. ходов: 1)",
		"Токены ACP: н/д (0/1 ход.)",
		"Токены revmux (отдельно): н/д (0/1 раунд.)",
		"Раунд 1 (hybrid): пройдено · блок. замечаний: 0 · длит.: revmux н/д (неизв.), демон 4.2с, очередь 100мс · токены revmux: н/д",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("legacy/incomplete parity mismatch: missing %q in:\n%s", want, plain)
		}
	}
}

func fetchOwnerJSON(t *testing.T, url string, out any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+parityOwnerToken)
	resp, err := localtest.Daemon(t, req.URL.Scheme+"://"+req.URL.Host).HTTPClient(5 * time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned HTTP %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

func seedProject(t *testing.T, db *sql.DB, name, root string, mode domain.ReviewMode, ts time.Time) string {
	t.Helper()
	id := uuid.NewV4().String()
	rec, err := json.Marshal(domain.Project{
		ID: id, Name: name, RootPath: root, ReviewMode: mode,
		Version: 1, CreatedAt: ts.Format(time.RFC3339Nano), UpdatedAt: ts.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO projects(id,root_path,archived,record,review_mode) VALUES(?,?,0,?,?)`,
		id, root, string(rec), string(mode)); err != nil {
		t.Fatal(err)
	}
	return id
}

func seedRequestRecord(t *testing.T, db *sql.DB, projID, goal, state string, revReq bool, created, started, completed *time.Time) string {
	t.Helper()
	id := uuid.NewV4().String()
	req := domain.Request{
		ID: id, ProjectID: projID, Goal: goal, State: state,
		Coordinator: domain.Coordinator, ReviewRequired: revReq,
		CreatedAt: created.UTC().Format(time.RFC3339Nano),
	}
	if completed != nil {
		req.Result = &domain.RequestResult{
			Summary: "Готово", Verification: "make check",
			Revision:  "1111111111111111111111111111111111111111",
			CreatedAt: completed.UTC().Format(time.RFC3339Nano),
		}
	}
	rec, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var startedStr any
	if started != nil {
		startedStr = started.UTC().Format(time.RFC3339Nano)
	}
	revFlag := 0
	if revReq {
		revFlag = 1
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO work_requests(id,project_id,record,started_at,review_required) VALUES(?,?,?,?,?)`,
		id, projID, string(rec), startedStr, revFlag); err != nil {
		t.Fatal(err)
	}
	return id
}

func seedCardAndTransitions(t *testing.T, db *sql.DB, reqID, title, finalState string, created time.Time, steps [][3]string) string {
	t.Helper()
	cardID := uuid.NewV4().String()
	cardRec, err := json.Marshal(domain.RequestCard{
		ID: cardID, RequestID: reqID, Title: title, Developer: cardID,
		DependsOn: []string{}, State: finalState, Version: int64(len(steps) + 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO request_cards(id,request_id,record,created_at) VALUES(?,?,?,?)`,
		cardID, reqID, string(cardRec), created.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	for i, st := range steps {
		trRec, err := json.Marshal(domain.CardTransition{
			RequestID: reqID, CardID: cardID,
			From: st[0], To: st[1], Version: int64(i + 2), Author: domain.Coordinator, CreatedAt: st[2],
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO request_transitions(request_id,card_id,record) VALUES(?,?,?)`,
			reqID, cardID, string(trRec)); err != nil {
			t.Fatal(err)
		}
	}
	return cardID
}

func seedTurn(t *testing.T, db *sql.DB, projID, reqID, participant, role string, cardID *string, claimed time.Time, ended, reconciled, unblocked *time.Time, blocked int, totalTokens *int64) {
	t.Helper()
	var endedStr, recStr, unblkStr, durMS, tokVal any
	outcome := "completed"
	var failKind any
	if ended != nil {
		endedStr = ended.UTC().Format(time.RFC3339Nano)
		durMS = ended.Sub(claimed).Milliseconds()
	} else if reconciled != nil {
		recStr = reconciled.UTC().Format(time.RFC3339Nano)
		outcome = "interrupted"
		failKind = "daemon_restart"
	}
	if blocked == 1 {
		outcome = "timeout"
		failKind = "timeout"
	}
	if unblocked != nil {
		unblkStr = unblocked.UTC().Format(time.RFC3339Nano)
	}
	if totalTokens != nil {
		tokVal = *totalTokens
	}
	var cardVal any
	if cardID != nil {
		cardVal = *cardID
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO acp_turns(
 claim_id,project_id,request_id,participant,role,card_id,status,phase,
 claimed_at,prompt_started_at,ended_at,reconciled_at,duration_ms,
 outcome,failure_kind,blocked,unblocked_at,usage_total_tokens
) VALUES(?,?,?,?,?,?,'closed','running',?,?,?,?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), projID, reqID, participant, role, cardVal,
		claimed.UTC().Format(time.RFC3339Nano), claimed.UTC().Format(time.RFC3339Nano),
		endedStr, recStr, durMS, outcome, failKind, blocked, unblkStr, tokVal,
	); err != nil {
		t.Fatal(err)
	}
}

func seedReviewRound(t *testing.T, db *sql.DB, reqID string, round int, profile string, state domain.RequestReviewState, gating int, started, finished time.Time, revmuxDurMS, revmuxTokens *int64) {
	t.Helper()
	revID := uuid.NewV4().String()
	rv := domain.RequestReview{
		ID: revID, RequestID: reqID, Round: round, Cycle: 1,
		RevmuxTask: "artel-" + reqID[:8], RevmuxRun: fmt.Sprintf("%02d-run", round),
		Profile: profile, State: state,
		BaseRevision: "0000000000000000000000000000000000000001",
		HeadRevision: fmt.Sprintf("00000000000000000000000000000000000000%02d", round+1),
		Cards:        []domain.VerifiedCard{}, Findings: []domain.RequestReviewFinding{},
		GatePassed: state == domain.RequestReviewPassed, GatingCount: gating,
		CreatedAt:  started.Add(-100 * time.Millisecond).UTC().Format(time.RFC3339Nano),
		StartedAt:  started.UTC().Format(time.RFC3339Nano),
		FinishedAt: finished.UTC().Format(time.RFC3339Nano),
	}
	rec, err := json.Marshal(rv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,
 base_revision,head_revision,cards_json,verification,retry_of,claim,record
) VALUES(?,?,?,?,?,?,?,?,?,?,'[]','make check','','',?)`,
		rv.ID, reqID, round, 1, rv.RevmuxTask, rv.RevmuxRun, profile, string(state),
		rv.BaseRevision, rv.HeadRevision, string(rec),
	); err != nil {
		t.Fatal(err)
	}
	if revmuxDurMS != nil && revmuxTokens != nil {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO request_review_metrics(
 review_id,request_id,round,cycle,revmux_task,revmux_run,base_revision,head_revision,
 telemetry_status,telemetry_source,revmux_started_at,revmux_finished_at,duration_ms,tokens,recorded_at
) VALUES(?,?,?,?,?,?,?,?,'complete','report',?,?,?,?,?)`,
			rv.ID, reqID, round, 1, rv.RevmuxTask, rv.RevmuxRun, rv.BaseRevision, rv.HeadRevision,
			started.UTC().Format(time.RFC3339Nano), finished.UTC().Format(time.RFC3339Nano),
			*revmuxDurMS, *revmuxTokens, finished.UTC().Format(time.RFC3339Nano),
		); err != nil {
			t.Fatal(err)
		}
	}
}

func seedMultiRoundOverlapRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(10 * time.Second)
	completed := base.Add(10 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Сложный запрос с ревью", "done", true, &base, &started, &completed)

	fmtTS := func(d time.Duration) string { return base.Add(d).UTC().Format(time.RFC3339Nano) }
	cardID := seedCardAndTransitions(t, db, reqID, "Карточка 1", "done", base.Add(15*time.Second), [][3]string{
		{"planned", "development", fmtTS(30 * time.Second)},
		{"development", "review", fmtTS(90 * time.Second)},
		{"review", "development", fmtTS(100 * time.Second)}, // review_return + rework_return
		{"development", "review", fmtTS(4 * time.Minute)},
		{"review", "done", fmtTS(4*time.Minute + 30*time.Second)},
		{"done", "development", fmtTS(5*time.Minute + 30*time.Second)}, // rework_return after Round 1 failed
		{"development", "review", fmtTS(7 * time.Minute)},
		{"review", "done", fmtTS(7*time.Minute + 30*time.Second)},
	})

	// Overlapping ACP turns before Round 1: coordinator [10s..70s] + developer [40s..130s] -> 30s overlap.
	t1End := base.Add(70 * time.Second)
	t2End := base.Add(130 * time.Second)
	tok1, tok2 := int64(3000), int64(9000)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(10*time.Second), &t1End, nil, nil, 0, &tok1)
	seedTurn(t, db, projID, reqID, cardID, "developer", &cardID, base.Add(40*time.Second), &t2End, nil, nil, 0, &tok2)

	// Decision wait [2m..4m] overlapping blocked turn [2m20s..3m50s] + confirmed owner unblock message.
	decRec, err := json.Marshal(domain.RequestDecision{
		ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.Coordinator,
		Question: "Подход?", Scope: "UI", Options: []string{"A", "B"}, Recommendation: "A",
		Choice: "A", CreatedAt: fmtTS(2 * time.Minute), AnsweredAt: fmtTS(4 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)`,
		uuid.NewV4().String(), reqID, string(decRec)); err != nil {
		t.Fatal(err)
	}
	t3End := base.Add(2*time.Minute + 20*time.Second)
	t3Unblk := base.Add(3*time.Minute + 50*time.Second)
	tok3 := int64(1000)
	seedTurn(t, db, projID, reqID, cardID, "developer", &cardID, base.Add(2*time.Minute+10*time.Second), &t3End, nil, &t3Unblk, 1, &tok3)

	msgRec, err := json.Marshal(domain.ChannelMessage{
		ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.RequestOwner,
		Recipient: cardID, Text: "Продолжай", CreatedAt: fmtTS(3*time.Minute + 50*time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_channel(id,request_id,record,released_block) VALUES(?,?,?,1)`,
		uuid.NewV4().String(), reqID, string(msgRec)); err != nil {
		t.Fatal(err)
	}

	// Round 1 (failed, 2 gating), dev work between rounds, Round 2 (passed, 0 gating), coordinator close.
	d1, tk1 := int64(4100), int64(12000)
	seedReviewRound(t, db, reqID, 1, "hybrid", domain.RequestReviewFailed, 2,
		base.Add(5*time.Minute), base.Add(5*time.Minute+4200*time.Millisecond), &d1, &tk1)

	t4End := base.Add(7 * time.Minute)
	tok4 := int64(8000)
	seedTurn(t, db, projID, reqID, cardID, "developer", &cardID, base.Add(6*time.Minute), &t4End, nil, nil, 0, &tok4)

	d2, tk2 := int64(2300), int64(6500)
	seedReviewRound(t, db, reqID, 2, "hybrid-final", domain.RequestReviewPassed, 0,
		base.Add(8*time.Minute), base.Add(8*time.Minute+2400*time.Millisecond), &d2, &tk2)

	t5End := base.Add(9*time.Minute + 15*time.Second)
	tok5 := int64(2000)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(9*time.Minute), &t5End, nil, nil, 0, &tok5)
	return reqID
}

func seedNoReviewRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(50 * time.Second)
	reqID := seedRequestRecord(t, db, projID, "Обычная задача", "done", false, &base, &started, &completed)
	t1End := base.Add(25 * time.Second)
	t2End := base.Add(45 * time.Second)
	tok1, tok2 := int64(1500), int64(2700)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(5*time.Second), &t1End, nil, nil, 0, &tok1)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(30*time.Second), &t2End, nil, nil, 0, &tok2)
	return reqID
}

const parityQuestionMarker = "СКРЫТЫЙ_ТЕКСТ_ДЛЯ_ОТЧЁТА"

// seedDecision stores one decision record with distinctive question, option,
// and recommendation text that must never reach the «Время и ревью» screen.
func seedDecision(t *testing.T, db *sql.DB, reqID string, asked time.Time, answered *time.Time) string {
	t.Helper()
	id := uuid.NewV4().String()
	dec := domain.RequestDecision{
		ID: id, RequestID: reqID, Author: domain.Coordinator, Recipient: domain.RequestOwner,
		Question: "Подход " + parityQuestionMarker, Scope: "UI",
		Options: []string{"Вариант А", "Вариант Б"}, Recommendation: "Вариант А",
		CreatedAt: asked.UTC().Format(time.RFC3339Nano),
	}
	if answered != nil {
		dec.Choice = "Вариант Б"
		dec.AnsweredBy = domain.RequestOwner
		dec.AnsweredAt = answered.UTC().Format(time.RFC3339Nano)
	}
	rec, err := json.Marshal(dec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)`,
		id, reqID, string(rec)); err != nil {
		t.Fatal(err)
	}
	return id
}

// seedQuestionTimelineRequest seeds an unfinished request without mandatory
// revmux with three questions whose events interleave:
//
//	first  asked at 10s, answered at 50s   (waits 40s)
//	second asked at 30s, answered at 40s   (waits 10s; answered before the first)
//	open   asked at 45s, still open
//
// The waits of the second and of the open question overlap the first one for
// 15s in total, so the summed waits exceed the de-overlapped decision wait.
func seedQuestionTimelineRequest(t *testing.T, db *sql.DB, projID string, base time.Time) (reqID, firstID, secondID, openID string) {
	t.Helper()
	started := base.Add(5 * time.Second)
	reqID = seedRequestRecord(t, db, projID, "Вопросы без ревью", "in_progress", false, &base, &started, nil)
	turnEnd := base.Add(25 * time.Second)
	tokens := int64(1500)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(5*time.Second), &turnEnd, nil, nil, 0, &tokens)
	firstAnswered := base.Add(50 * time.Second)
	firstID = seedDecision(t, db, reqID, base.Add(10*time.Second), &firstAnswered)
	secondAnswered := base.Add(40 * time.Second)
	secondID = seedDecision(t, db, reqID, base.Add(30*time.Second), &secondAnswered)
	openID = seedDecision(t, db, reqID, base.Add(45*time.Second), nil)
	return reqID, firstID, secondID, openID
}

// seedDisjointFractionWaitsRequest seeds a completed request without mandatory
// revmux with two answered questions whose waits are disjoint and keep a
// fraction of a millisecond: [10s .. 11.0006s) and [20s .. 21.0006s). The
// daemon truncates their union once, to 2001 ms.
func seedDisjointFractionWaitsRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(40 * time.Second)
	reqID := seedRequestRecord(t, db, projID, "Вопросы с долями миллисекунд", "done", false, &base, &started, &completed)
	for _, askedAt := range []time.Duration{10 * time.Second, 20 * time.Second} {
		answeredAt := base.Add(askedAt + 1000600*time.Microsecond)
		seedDecision(t, db, reqID, base.Add(askedAt), &answeredAt)
	}
	return reqID
}

func seedLegacyIncompleteRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(3 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Старый запрос", "done", true, &base, &started, &completed)
	recAt := base.Add(1 * time.Minute)
	// Reconciled turn: ended_at=nil, duration_ms=nil, total_tokens=nil.
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(10*time.Second), nil, &recAt, nil, 0, nil)
	// Legacy pre-v21 round: no request_review_metrics row -> status "unknown", duration_ms=nil, tokens=nil.
	seedReviewRound(t, db, reqID, 1, "hybrid", domain.RequestReviewPassed, 0,
		base.Add(2*time.Minute), base.Add(2*time.Minute+4200*time.Millisecond), nil, nil)
	return reqID
}
