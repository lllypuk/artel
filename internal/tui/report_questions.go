package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/store"
)

type reportQuestionState int

const (
	// questionAnswered: an answer is recorded together with a parseable time.
	questionAnswered reportQuestionState = iota
	// questionOpen: no answer is recorded.
	questionOpen
	// questionAnswerNoTime: an answer is recorded without a parseable time.
	questionAnswerNoTime
)

// reportQuestion is one request decision reduced to what the «Время и ревью»
// timeline needs: an identifier, the recorded ask and answer times, and the
// wait derived from them. It never carries question, option, or choice text
// and never names who asked or answered.
type reportQuestion struct {
	id       string
	state    reportQuestionState
	askedAt  time.Time
	hasAsked bool
	answerAt time.Time
	// answeredForMetrics mirrors the daemon's answered rule (a recorded choice
	// with a parseable time) so the loaded history can be reconciled with the
	// decision counters of stats request.
	answeredForMetrics bool
	// waitMS is nil whenever the wait cannot be measured from recorded data;
	// waitUnknown then names the reason instead of inventing a value.
	waitMS      *int64
	waitUnknown string
	// afterSnapshot: the question was asked later than the report snapshot, so
	// the snapshot's counters and totals cannot account for it yet.
	afterSnapshot bool
}

// reportQuestions is the derived per-question view of one report snapshot. It
// keeps the wait of every question separate from the de-overlapped total of
// stats request and only claims a relation between the two when the loaded
// history reproduces that total exactly.
type reportQuestions struct {
	// items holds questions with a usable ask time in ask order. Questions
	// without one cannot be placed on the timeline and are listed separately.
	items   []reportQuestion
	untimed []reportQuestion

	asOf    time.Time
	hasAsOf bool

	// Display counts over the whole loaded history. open counts questions that
	// were open at the snapshot; openLater counts questions asked after it,
	// which are open now but unknown to the snapshot's totals.
	withAnswer int
	open       int
	openLater  int
	// Parity counts under the daemon's window rule (asked no later than the
	// snapshot), matching autonomy.owner_decisions_* of stats request.
	asked      int
	answered   int
	openInSnap int

	clipped bool
	metrics *store.RequestMetricsReport

	// countsMatch: the loaded history agrees with the decision counters of
	// stats request (asked, answered, open at end).
	countsMatch bool
	// timingKnown: every placed question has a measured wait.
	timingKnown bool
	// unionMatches: the de-overlapped union of the per-question waits equals
	// waits.owner_decision_wait_ms, so the breakdown explains the total exactly.
	unionMatches bool
	overlapNS    time.Duration
	sumNS        time.Duration

	clockRef    time.Time
	hasClockRef bool
	secret      string
}

// shortID identifies a question by a short identifier. The identifier is
// redacted before it is shortened, so a value carrying the owner credential
// never shows even a prefix of it.
func (qs *reportQuestions) shortID(id string) string {
	return ShortID(RedactSecret(id, qs.secret))
}

type reportWaitSpan struct {
	start, end time.Time
}

func reportDurationMS(d time.Duration) *int64 {
	v := max(int64(0), d.Milliseconds())
	return &v
}

// buildReportQuestions derives per-question waits from the loaded decision
// history and reconciles them with stats request. An open question is measured
// up to the same snapshot time as the reported total; an unknown timestamp
// yields an explicitly unknown wait rather than an estimate.
func buildReportQuestions(d *RequestReportDetail, secret string) reportQuestions {
	qs := reportQuestions{clipped: d.QuestionsClipped, timingKnown: true, secret: secret}
	if d.Metrics != nil {
		qs.metrics = d.Metrics
	}
	if _, asOfRaw := reportRequestState(d); asOfRaw != "" {
		qs.asOf, qs.hasAsOf = parseRFC3339Time(asOfRaw)
	}

	var spans []reportWaitSpan
	for _, m := range d.Questions {
		q := parseReportQuestion(m)
		if !q.hasAsked {
			q.waitUnknown = "время запроса неизвестно"
			qs.untimed = append(qs.untimed, q)
			continue
		}
		if span, known := qs.measureWait(&q); known {
			spans = append(spans, span)
		} else {
			qs.timingKnown = false
		}
		qs.items = append(qs.items, q)
	}
	slices.SortStableFunc(qs.items, func(a, b reportQuestion) int {
		return a.askedAt.Compare(b.askedAt)
	})
	qs.count()

	var unionNS time.Duration
	var unionMS int64
	qs.sumNS, unionNS, unionMS = reportWaitTotals(spans)
	qs.overlapNS = qs.sumNS - unionNS
	qs.setClockReference()
	qs.reconcile(unionMS)
	return qs
}

// parseReportQuestion reads the recorded timestamps of one mark.
func parseReportQuestion(m ReportQuestionMark) reportQuestion {
	q := reportQuestion{id: m.ID, state: questionOpen}
	q.askedAt, q.hasAsked = parseRFC3339Time(m.AskedAt)
	if !m.Answered {
		return q
	}
	answerAt, hasAnswerTime := parseRFC3339Time(m.AnsweredAt)
	q.answeredForMetrics = hasAnswerTime
	if hasAnswerTime {
		q.state, q.answerAt = questionAnswered, answerAt
	} else {
		q.state = questionAnswerNoTime
		q.waitUnknown = "время ответа неизвестно"
	}
	return q
}

// measureWait derives the wait of one placed question and reports whether it
// is known. An open question waits until the snapshot; whatever the recorded
// data cannot support stays unknown, with the reason named.
func (qs *reportQuestions) measureWait(q *reportQuestion) (reportWaitSpan, bool) {
	if qs.hasAsOf && q.askedAt.After(qs.asOf) {
		q.afterSnapshot = true
		q.waitUnknown = "задан после снимка"
		return reportWaitSpan{}, false
	}
	switch {
	case q.state == questionAnswered && q.answerAt.Before(q.askedAt):
		q.waitUnknown = "ответ раньше запроса"
		return reportWaitSpan{}, false
	case q.state == questionAnswered:
		q.waitMS = reportDurationMS(q.answerAt.Sub(q.askedAt))
		return reportWaitSpan{start: q.askedAt, end: q.answerAt}, true
	case q.state == questionOpen && !qs.hasAsOf:
		q.waitUnknown = "нет времени снимка"
		return reportWaitSpan{}, false
	case q.state == questionOpen:
		q.waitMS = reportDurationMS(qs.asOf.Sub(q.askedAt))
		return reportWaitSpan{start: q.askedAt, end: qs.asOf}, true
	default:
		return reportWaitSpan{}, false
	}
}

// count tallies the loaded history for display and under the daemon's window
// rule, so it can be compared with the decision counters of stats request.
func (qs *reportQuestions) count() {
	for _, q := range qs.items {
		switch q.state {
		case questionOpen:
			if q.afterSnapshot {
				qs.openLater++
			} else {
				qs.open++
			}
		default:
			qs.withAnswer++
		}
		if q.afterSnapshot {
			continue
		}
		qs.asked++
		if q.answeredForMetrics {
			qs.answered++
		}
	}
	qs.openInSnap = qs.asked - qs.answered
}

// setClockReference picks the calendar day the event times are rendered
// against: the snapshot when it is known, otherwise the latest recorded event.
func (qs *reportQuestions) setClockReference() {
	if qs.hasAsOf {
		qs.clockRef, qs.hasClockRef = qs.asOf, true
		return
	}
	for _, q := range qs.items {
		qs.hasClockRef = true
		qs.clockRef = latestTime(qs.clockRef, q.askedAt)
		if q.state == questionAnswered {
			qs.clockRef = latestTime(qs.clockRef, q.answerAt)
		}
	}
}

func latestTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// reconcile decides whether the per-question waits may be related to the
// reported total: only when the loaded history is complete, agrees with the
// decision counters, and reproduces waits.owner_decision_wait_ms exactly.
func (qs *reportQuestions) reconcile(unionMS int64) {
	if qs.metrics == nil {
		return
	}
	autonomy := qs.metrics.Autonomy
	qs.countsMatch = !qs.clipped && len(qs.untimed) == 0 &&
		qs.asked == autonomy.OwnerDecisionsAsked &&
		qs.answered == autonomy.OwnerDecisionsAnswered &&
		qs.openInSnap == autonomy.OwnerDecisionsOpenAtEnd
	qs.unionMatches = qs.countsMatch && qs.timingKnown && unionMS == qs.metrics.Waits.OwnerDecisionWaitMS
}

// mergeReportWaitSpans merges overlapping and touching waits the same way the
// daemon de-overlaps them, so a moment with several open questions is counted
// once.
func mergeReportWaitSpans(spans []reportWaitSpan) []reportWaitSpan {
	if len(spans) == 0 {
		return nil
	}
	sorted := slices.Clone(spans)
	slices.SortFunc(sorted, func(a, b reportWaitSpan) int {
		if a.start.Before(b.start) {
			return -1
		}
		if a.start.After(b.start) {
			return 1
		}
		return a.end.Compare(b.end)
	})
	merged := []reportWaitSpan{sorted[0]}
	for _, cur := range sorted[1:] {
		last := &merged[len(merged)-1]
		if !cur.start.After(last.end) {
			if cur.end.After(last.end) {
				last.end = cur.end
			}
			continue
		}
		merged = append(merged, cur)
	}
	return merged
}

// reportWaitTotals returns the exact summed duration of the individual waits,
// the exact duration of their de-overlapped union, and the same union in the
// daemon's millisecond arithmetic (each merged span truncated on its own).
func reportWaitTotals(spans []reportWaitSpan) (sumNS, unionNS time.Duration, unionMS int64) {
	for _, sp := range spans {
		sumNS += sp.end.Sub(sp.start)
	}
	for _, sp := range mergeReportWaitSpans(spans) {
		d := sp.end.Sub(sp.start)
		unionNS += d
		unionMS += d.Milliseconds()
	}
	return sumNS, unionNS, unionMS
}

func sameLocalDate(a, b time.Time) bool {
	a, b = a.Local(), b.Local()
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}

// clock renders an event time of day, adding the calendar date only when the
// event does not fall on the reference day, so a question asked on an earlier
// day is never mistaken for a later time of day.
func (qs *reportQuestions) clock(t time.Time) string {
	if qs.hasClockRef && !sameLocalDate(t, qs.clockRef) {
		return t.Local().Format("02.01.2006 15:04:05")
	}
	return t.Local().Format("15:04:05")
}

// formatMark renders one timeline mark: when the decision was requested, when
// it was answered, and how long the wait lasted. Open and unmeasurable
// questions are highlighted.
func (qs *reportQuestions) formatMark(q reportQuestion) (text string, style string) {
	id := qs.shortID(q.id)
	if !q.hasAsked {
		return fmt.Sprintf("Вопрос %s: время запроса неизвестно · %s · ожидание н/д", id, qs.answerPhrase(q)), ansiYellow
	}
	asked := qs.clock(q.askedAt)
	switch {
	case q.state == questionAnswered && q.waitMS != nil:
		return fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание %s",
			id, asked, qs.clock(q.answerAt), FormatReportDurationMS(q.waitMS)), ""
	case q.state == questionAnswered:
		return fmt.Sprintf("Вопрос %s: запрошен %s → ответ %s · ожидание н/д (%s)",
			id, asked, qs.clock(q.answerAt), q.waitUnknown), ansiYellow
	case q.state == questionAnswerNoTime:
		return fmt.Sprintf("Вопрос %s: запрошен %s → ответ записен, время ответа неизвестно · ожидание н/д", id, asked), ansiYellow
	case q.waitMS != nil:
		return fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание %s (на снимок)",
			id, asked, FormatReportDurationMS(q.waitMS)), ansiYellow
	default:
		return fmt.Sprintf("Вопрос %s: запрошен %s → ответа нет · ожидание н/д (%s)", id, asked, q.waitUnknown), ansiYellow
	}
}

func (qs *reportQuestions) answerPhrase(q reportQuestion) string {
	switch q.state {
	case questionAnswered:
		return "ответ " + qs.clock(q.answerAt)
	case questionAnswerNoTime:
		return "ответ записен, время неизвестно"
	default:
		return "ответа нет"
	}
}

func (qs *reportQuestions) waitPhrase(q reportQuestion) string {
	if q.waitMS == nil {
		return "ожидание н/д"
	}
	return "ожидание " + FormatReportDurationMS(q.waitMS)
}

// openIDsText lists the questions that were open at the snapshot, or the ones
// asked after it when later is set.
func (qs *reportQuestions) openIDsText(later bool) string {
	parts := make([]string, 0, qs.open+qs.openLater)
	for _, q := range qs.items {
		if q.state != questionOpen || q.afterSnapshot != later {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", qs.shortID(q.id), qs.waitPhrase(q)))
	}
	return strings.Join(parts, ", ")
}

func formatDurationNS(d time.Duration) string {
	return FormatReportDurationMS(reportDurationMS(d))
}

// appendReportQuestionMarkLines lists question marks in ask order when they
// cannot be interleaved with the ACP and review timeline.
func appendReportQuestionMarkLines(lines []styledLine, qs *reportQuestions, width int, secret string) []styledLine {
	for _, q := range qs.items {
		text, style := qs.formatMark(q)
		lines = appendIndentedWrapped(lines, "  • ", text, width, style, secret)
	}
	return lines
}

// appendReportQuestionLoadLines renders a question section that holds no data
// and reports whether usable data is present.
func appendReportQuestionLoadLines(lines []styledLine, d *RequestReportDetail, width int, secret string) ([]styledLine, bool) {
	switch {
	case !d.QuestionsLoaded && d.QuestionsError == "":
		return appendIndentedWrapped(lines, "  ", "Вопросы владельцу: загрузка…", width, ansiYellow, secret), false
	case !d.QuestionsLoaded:
		lines = appendIndentedWrapped(lines, "  ! ", "Не удалось загрузить вопросы владельцу (requests decisions): "+d.QuestionsError, width, ansiRed, secret)
		return appendIndentedWrapped(lines, "   ", "Сводка и хронология ACP и ревью выше не затронуты. Обновить вручную — r.", width, ansiDim, secret), false
	default:
		return lines, true
	}
}

// appendReportQuestionWarnings names the ways the loaded history may be
// incomplete: retained previous data or a history longer than the read bound.
func appendReportQuestionWarnings(lines []styledLine, d *RequestReportDetail, qs *reportQuestions, total int, width int, secret string) []styledLine {
	if d.QuestionsStale && d.QuestionsError != "" {
		lines = appendIndentedWrapped(lines, "  ! ", "Не удалось обновить вопросы: "+d.QuestionsError+" (показаны прежние данные)", width, ansiYellow, secret)
	}
	if qs.clipped {
		lines = appendIndentedWrapped(lines, "  ! ", fmt.Sprintf("История вопросов неполная: прочитаны только первые %d вопросов.", total), width, ansiYellow, secret)
	}
	return lines
}

func reportQuestionCountLine(d *RequestReportDetail, qs *reportQuestions, total int) string {
	countLine := fmt.Sprintf("Вопросы владельцу: %d · с ответом %d · открыто %d", total, qs.withAnswer, qs.open+qs.openLater)
	if len(qs.untimed) > 0 {
		countLine += fmt.Sprintf(" · без времени запроса: %d", len(qs.untimed))
	}
	if d.QuestionsStale {
		countLine += " (прежние данные)"
	}
	return countLine
}

// appendReportQuestionRelationLine states how the per-question waits relate to
// the reported total. A relation is only claimed for a history that reproduces
// the total exactly; otherwise the line says what prevents the comparison.
func appendReportQuestionRelationLine(lines []styledLine, qs *reportQuestions, total int, width int, secret string) []styledLine {
	if qs.metrics == nil {
		return appendIndentedWrapped(lines, "  ", "Сводка недоступна: ожидания по вопросам с общим ожиданием не сверены.", width, ansiDim, secret)
	}
	totalWait := FormatReportDurationMS(&qs.metrics.Waits.OwnerDecisionWaitMS)
	switch {
	case qs.unionMatches && qs.overlapNS > 0:
		return appendIndentedWrapped(lines, "  ", fmt.Sprintf(
			"Ожидание по каждому вопросу — отдельно. Сумма ожиданий %s, но перекрытие %s учтено один раз — общее ожидание решений %s.",
			formatDurationNS(qs.sumNS), formatDurationNS(qs.overlapNS), totalWait), width, "", secret)
	case qs.unionMatches:
		return appendIndentedWrapped(lines, "  ", fmt.Sprintf(
			"Ожидание по каждому вопросу — отдельно; перекрытий нет, сумма равна общему ожиданию решений %s.", totalWait), width, "", secret)
	case !qs.countsMatch:
		autonomy := qs.metrics.Autonomy
		return appendIndentedWrapped(lines, "  ! ", fmt.Sprintf(
			"Вопросы расходятся со сводкой или история неполная: в списке задано %d, с ответом %d, открыто %d; в сводке задано %d, с ответом %d, открыто %d. Ожидания по вопросам с общим не сверены. Обновить вручную — r.",
			total, qs.withAnswer, qs.open+qs.openLater,
			autonomy.OwnerDecisionsAsked, autonomy.OwnerDecisionsAnswered, autonomy.OwnerDecisionsOpenAtEnd), width, ansiYellow, secret)
	case !qs.timingKnown:
		return appendIndentedWrapped(lines, "  ! ", "Число вопросов сходится со сводкой, но время части вопросов неизвестно: ожидания по вопросам с общим ожиданием не сверены.", width, ansiYellow, secret)
	default:
		return appendIndentedWrapped(lines, "  ! ", "Число вопросов сходится со сводкой, но их ожидания не воспроизводят общее ожидание решений (снимки сняты в разные моменты): с общим не сверены. Обновить вручную — r.", width, ansiYellow, secret)
	}
}

// appendReportQuestionOpenLines names the questions still waiting: those open
// at the snapshot with their waits so far, and those asked after it.
func appendReportQuestionOpenLines(lines []styledLine, qs *reportQuestions, width int, secret string) []styledLine {
	if qs.open > 0 {
		label := "Открыты (время снимка неизвестно): "
		if qs.hasAsOf {
			label = "Открыты на снимок " + qs.clock(qs.asOf) + ": "
		}
		lines = appendIndentedWrapped(lines, "  ", label+qs.openIDsText(false), width, ansiYellow, secret)
	}
	if qs.openLater > 0 {
		lines = appendIndentedWrapped(lines, "  ", "Заданы после снимка (в сводке их ещё нет): "+qs.openIDsText(true), width, ansiYellow, secret)
	}
	return lines
}

// appendReportQuestionSummaryLines renders the per-question summary that keeps
// the wait of each question distinct from the reported total, names the
// questions that are still open, and states explicitly when the loaded history
// is incomplete or disagrees with the summary.
func appendReportQuestionSummaryLines(lines []styledLine, d *RequestReportDetail, qs *reportQuestions, aligned bool, width int, secret string) []styledLine {
	lines, loaded := appendReportQuestionLoadLines(lines, d, width, secret)
	if !loaded {
		return lines
	}
	total := len(qs.items) + len(qs.untimed)
	lines = appendReportQuestionWarnings(lines, d, qs, total, width, secret)
	if total == 0 && (qs.metrics == nil || qs.countsMatch) {
		return appendIndentedWrapped(lines, "  ", "Вопросов владельцу в этом запросе не задавали.", width, ansiDim, secret)
	}
	lines = appendIndentedWrapped(lines, "  ", reportQuestionCountLine(d, qs, total), width, "", secret)
	lines = appendReportQuestionRelationLine(lines, qs, total, width, secret)
	lines = appendReportQuestionOpenLines(lines, qs, width, secret)
	if total > 0 && !aligned {
		lines = appendIndentedWrapped(lines, "  ", "Время интервалов и раундов неизвестно: вопросы показаны после хронологии в порядке запроса.", width, ansiDim, secret)
	}
	for _, q := range qs.untimed {
		text, style := qs.formatMark(q)
		lines = appendIndentedWrapped(lines, "  • ", text, width, style, secret)
	}
	return lines
}
