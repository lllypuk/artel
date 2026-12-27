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
	// questionAnswered: an answer is recorded together with a usable time.
	questionAnswered reportQuestionState = iota
	// questionOpen: no answer is recorded.
	questionOpen
	// questionAnswerNoTime: an answer is recorded without a usable time.
	questionAnswerNoTime
	questionClosedUnanswered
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
	// answerNote names why a recorded answer has no usable time.
	answerNote string
	// waitMS is nil whenever the wait cannot be measured from recorded data;
	// the report then shows an unknown wait instead of an estimate, and the
	// list or note carrying the question names the reason.
	waitMS  *int64
	waitEnd time.Time
	// afterSnapshot: the question was asked later than the snapshot the
	// questions were read with, so that snapshot's totals cannot account for
	// it yet.
	afterSnapshot bool
}

type reportEventKind int

const (
	reportEventAsked reportEventKind = iota
	reportEventAnswered
)

// reportEvent is one dated moment of a question: when it was asked or when it
// was answered. Both events of a question carry the same identifier and take
// their own place in time, so answers of overlapping questions keep the order
// in which they were given.
type reportEvent struct {
	kind reportEventKind
	at   time.Time
	q    *reportQuestion
}

type reportSnapshotOrder int

const (
	// snapshotsUnknown: the questions or the summary have no snapshot time.
	snapshotsUnknown reportSnapshotOrder = iota
	// snapshotsEqual: the questions were read with the summary's snapshot.
	snapshotsEqual
	// summaryLater: the summary moved on after the questions were read.
	summaryLater
	// questionsLater: the questions are newer than the summary.
	questionsLater
)

// snapshotOrderOf relates the snapshot the questions were read with to the
// snapshot of the summary. The waits of open questions are measured against
// the former and the reported total is computed at the latter, so they can
// only be compared when both are known and the same.
func snapshotOrderOf(hasQuestionsAsOf bool, questionsAsOf, metricsAsOf time.Time) reportSnapshotOrder {
	switch {
	case !hasQuestionsAsOf || metricsAsOf.IsZero():
		return snapshotsUnknown
	case questionsAsOf.Equal(metricsAsOf):
		return snapshotsEqual
	case metricsAsOf.After(questionsAsOf):
		return summaryLater
	default:
		return questionsLater
	}
}

// reportQuestions is the derived per-question view of one report snapshot. It
// keeps the wait of every question separate from the de-overlapped total of
// stats request and only claims a relation between the two when the loaded
// history reproduces that total exactly.
type reportQuestions struct {
	// questions holds every loaded question: those with a usable ask time in
	// ask order, then the ones without such a time.
	questions []reportQuestion
	// events are the dated ask and answer moments in time order.
	events []reportEvent
	// undated holds questions with an event that has no usable time. That
	// event is reported explicitly outside the sorted timeline.
	undated []*reportQuestion
	// untimed counts questions without a usable ask time.
	untimed int

	// asOf is the snapshot of stats request the questions were read with.
	asOf     time.Time
	hasAsOf  bool
	closedAt time.Time // Closure visible at the questions snapshot.
	// metricsAsOf is the snapshot of the loaded summary, when there is one.
	metricsAsOf time.Time
	// order relates the snapshot of the questions to the snapshot of the
	// summary. The waits may only be reconciled when both are known and equal.
	order reportSnapshotOrder
	// eventsAfterSnapshot counts questions whose ask or answer is recorded
	// later than the snapshot of the questions. Such an event keeps its latest
	// visible status, but the summary of that snapshot cannot account for it.
	eventsAfterSnapshot int

	// Display counts over the whole loaded history. open counts questions open
	// at the snapshot, including ones without an ask time; openLater counts
	// questions asked after it, which are open now but unknown to the
	// snapshot's totals.
	withAnswer       int
	open             int
	openLater        int
	closedUnanswered int
	// openWithWait counts open questions whose wait is measured.
	openWithWait int
	// Parity counts under the daemon's window rule: a question is asked when
	// its ask time is not later than the snapshot and answered when its answer
	// time is not later than it either, matching autonomy.owner_decisions_*
	// of stats request.
	asked      int
	answered   int
	openInSnap int

	clipped bool
	metrics *store.RequestMetricsReport

	// countsMatch: the loaded history agrees with the decision counters of
	// stats request (asked, answered, open at end).
	countsMatch bool
	// timingKnown: every question has a measured wait.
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

// buildReportQuestions derives the ask and answer events and per-question
// waits from the loaded decision history and reconciles them with stats
// request. The wait of an open question is measured up to the snapshot the
// questions were read with, never up to a later one; an unknown timestamp
// yields an explicitly unknown wait rather than an estimate.
func buildReportQuestions(d *RequestReportDetail, secret string) reportQuestions {
	qs := reportQuestions{clipped: d.QuestionsClipped, timingKnown: true, secret: secret}
	if d.Metrics != nil {
		qs.metrics = d.Metrics
	}
	qs.asOf, qs.hasAsOf = parseRFC3339Time(d.QuestionsAsOf)
	if qs.metrics != nil {
		qs.metricsAsOf, _ = parseRFC3339Time(qs.metrics.Window.AsOf)
		qs.order = snapshotOrderOf(qs.hasAsOf, qs.asOf, qs.metricsAsOf)
		closedStr := derefString(qs.metrics.Flow.ExternalClosedAt)
		if closedStr == "" {
			closedStr = derefString(qs.metrics.Flow.RejectedAt)
		}
		closedAt, ok := parseRFC3339Time(closedStr)
		if qs.hasAsOf && ok && !closedAt.After(qs.asOf) {
			qs.closedAt = closedAt
		}
	}
	for _, m := range d.Questions {
		qs.questions = append(qs.questions, parseReportQuestion(m))
	}
	slices.SortStableFunc(qs.questions, compareReportQuestions)

	var spans []reportWaitSpan
	for i := range qs.questions {
		q := &qs.questions[i]
		if q.state == questionOpen && !qs.closedAt.IsZero() && !q.askedAt.After(qs.closedAt) {
			q.state = questionClosedUnanswered
		}
		q.measureWait(&qs)
		if q.hasAsked {
			qs.events = append(qs.events, reportEvent{kind: reportEventAsked, at: q.askedAt, q: q})
		} else {
			qs.untimed++
		}
		if q.state == questionAnswered {
			qs.events = append(qs.events, reportEvent{kind: reportEventAnswered, at: q.answerAt, q: q})
		}
		if q.hasUndatedEvent() {
			qs.undated = append(qs.undated, q)
		}
		if qs.hasAsOf && q.hasEventAfter(qs.asOf) {
			qs.eventsAfterSnapshot++
		}
		if q.waitMS == nil {
			qs.timingKnown = false
		} else {
			spans = append(spans, reportWaitSpan{start: q.askedAt, end: q.waitEnd})
		}
	}
	// Events take their own place in time. At one and the same moment the ask
	// precedes the answer; otherwise the loaded order is kept.
	slices.SortStableFunc(qs.events, func(a, b reportEvent) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return int(a.kind) - int(b.kind)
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

// parseReportQuestion reads the recorded timestamps of one mark. An answer is
// only usable together with a parseable time that is not earlier than the
// question.
func parseReportQuestion(m ReportQuestionMark) reportQuestion {
	q := reportQuestion{id: m.ID, state: questionOpen}
	q.askedAt, q.hasAsked = parseRFC3339Time(m.AskedAt)
	if !m.Answered {
		return q
	}
	answerAt, hasAnswerTime := parseRFC3339Time(m.AnsweredAt)
	q.answeredForMetrics = hasAnswerTime
	switch {
	case !hasAnswerTime:
		q.state = questionAnswerNoTime
		q.answerNote = "время ответа неизвестно"
	case q.hasAsked && answerAt.Before(q.askedAt):
		q.state = questionAnswerNoTime
		q.answerNote = "время ответа раньше времени запроса"
	default:
		q.state, q.answerAt = questionAnswered, answerAt
	}
	return q
}

func compareReportQuestions(a, b reportQuestion) int {
	switch {
	case a.hasAsked && b.hasAsked:
		return a.askedAt.Compare(b.askedAt)
	case a.hasAsked:
		return -1
	case b.hasAsked:
		return 1
	default:
		return 0
	}
}

// hasUndatedEvent reports whether one event of the question has no usable
// time and therefore cannot take its place in the sorted timeline.
func (q *reportQuestion) hasUndatedEvent() bool {
	return !q.hasAsked || q.state == questionAnswerNoTime
}

// measureWait derives the wait of one question. An open question waits until
// the snapshot its history was read with; whatever the recorded data cannot
// support stays unknown (waitMS nil).
func (q *reportQuestion) measureWait(qs *reportQuestions) {
	switch {
	case !q.hasAsked, q.state == questionAnswerNoTime:
		// Unknown: the ask time or the answer time is unusable.
	case q.state == questionAnswered:
		q.waitMS = reportDurationMS(q.answerAt.Sub(q.askedAt))
		q.waitEnd = q.answerAt
	case q.state == questionClosedUnanswered:
		q.waitMS = reportDurationMS(qs.closedAt.Sub(q.askedAt))
		q.waitEnd = qs.closedAt
	case qs.hasAsOf && q.askedAt.After(qs.asOf):
		// Asked after the snapshot, so the snapshot cannot measure its wait.
		q.afterSnapshot = true
	case !qs.hasAsOf:
		// No snapshot time to measure against.
	default:
		q.waitMS = reportDurationMS(qs.asOf.Sub(q.askedAt))
		q.waitEnd = qs.asOf
	}
}

// hasEventAfter reports whether the ask or the answer of the question is
// recorded later than the snapshot. Each time is checked on its own: an
// answer given after the snapshot leaves the question answered on screen, but
// it was still open when the snapshot was taken.
func (q *reportQuestion) hasEventAfter(snapshot time.Time) bool {
	return q.afterSnapshot || (q.state == questionAnswered && q.answerAt.After(snapshot))
}

// count tallies the loaded history for display and under the daemon's window
// rule, so it can be compared with the decision counters of stats request.
// Questions without an ask time take part in the statuses and the open list
// but never in the snapshot-bound reconciliation.
func (qs *reportQuestions) count() {
	for _, q := range qs.questions {
		switch q.state {
		case questionOpen:
			if q.afterSnapshot {
				qs.openLater++
			} else {
				qs.open++
				if q.waitMS != nil {
					qs.openWithWait++
				}
			}
		case questionClosedUnanswered:
			qs.closedUnanswered++
		default:
			qs.withAnswer++
		}
		if !q.hasAsked || !qs.hasAsOf || q.afterSnapshot {
			continue
		}
		qs.asked++
		if q.answeredForMetrics && !q.answerAt.After(qs.asOf) {
			qs.answered++
		}
	}
	if qs.closedAt.IsZero() {
		qs.openInSnap = qs.asked - qs.answered
	}
}

// setClockReference picks the calendar day the event times are rendered
// against: the snapshot when it is known, otherwise the latest recorded event.
func (qs *reportQuestions) setClockReference() {
	if qs.hasAsOf {
		qs.clockRef, qs.hasClockRef = qs.asOf, true
		return
	}
	for _, ev := range qs.events {
		qs.hasClockRef = true
		qs.clockRef = latestTime(qs.clockRef, ev.at)
	}
}

func latestTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// reconcile decides whether the per-question waits may be related to the
// reported total: only when the questions and the summary belong to one and
// the same known snapshot, no event lies after that snapshot, the loaded
// history is complete, agrees with the decision counters, and reproduces
// waits.owner_decision_wait_ms exactly.
func (qs *reportQuestions) reconcile(unionMS int64) {
	if qs.metrics == nil {
		return
	}
	qs.countsMatch = qs.order == snapshotsEqual && qs.eventsAfterSnapshot == 0 &&
		!qs.clipped && qs.untimed == 0 && !qs.countersDiffer()
	qs.unionMatches = qs.countsMatch && qs.timingKnown && unionMS == qs.metrics.Waits.OwnerDecisionWaitMS
}

// countersDiffer reports whether the snapshot-bound counts of the loaded
// history differ from the decision counters of stats request.
func (qs *reportQuestions) countersDiffer() bool {
	autonomy := qs.metrics.Autonomy
	return qs.asked != autonomy.OwnerDecisionsAsked ||
		qs.answered != autonomy.OwnerDecisionsAnswered ||
		qs.openInSnap != autonomy.OwnerDecisionsOpenAtEnd
}

// mergeReportWaitSpans merges overlapping and touching waits the same way the
// daemon's mergeIntervals de-overlaps them, dropping empty spans, so a moment
// with several open questions is counted once.
func mergeReportWaitSpans(spans []reportWaitSpan) []reportWaitSpan {
	sorted := make([]reportWaitSpan, 0, len(spans))
	for _, sp := range spans {
		if sp.end.After(sp.start) {
			sorted = append(sorted, sp)
		}
	}
	if len(sorted) == 0 {
		return nil
	}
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
// daemon's millisecond arithmetic. Like store.unionDurationMS, the whole
// union is truncated to milliseconds once: truncating every merged span on its
// own would drop the sub-millisecond part of each separate wait (two disjoint
// waits of 1000.6 ms are 2001 ms, not 2000) and make a complete history look
// like it disagrees with the summary. Every question contributes once,
// whichever of its events are shown.
func reportWaitTotals(spans []reportWaitSpan) (sumNS, unionNS time.Duration, unionMS int64) {
	for _, sp := range spans {
		sumNS += sp.end.Sub(sp.start)
	}
	for _, sp := range mergeReportWaitSpans(spans) {
		unionNS += sp.end.Sub(sp.start)
	}
	return sumNS, unionNS, max(int64(0), unionNS.Milliseconds())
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

// formatEvent renders one dated mark: the moment a question was asked or the
// moment it was answered. The wait of a question is shown once, on its answer
// mark; the wait of an open question is listed in the summary only.
func (qs *reportQuestions) formatEvent(ev reportEvent) (text string, style string) {
	id := qs.shortID(ev.q.id)
	switch {
	case ev.kind == reportEventAsked && ev.q.state == questionClosedUnanswered:
		return fmt.Sprintf("Вопрос %s: запрошен %s · без ответа на момент закрытия", id, qs.clock(ev.at)), ansiDim
	case ev.kind == reportEventAsked && ev.q.state == questionOpen:
		return fmt.Sprintf("Вопрос %s: запрошен %s · ответа нет", id, qs.clock(ev.at)), ansiYellow
	case ev.kind == reportEventAsked:
		return fmt.Sprintf("Вопрос %s: запрошен %s", id, qs.clock(ev.at)), ""
	case ev.q.waitMS != nil:
		return fmt.Sprintf("Вопрос %s: ответ %s · ожидание %s", id, qs.clock(ev.at), FormatReportDurationMS(ev.q.waitMS)), ""
	default:
		return fmt.Sprintf("Вопрос %s: ответ %s · ожидание н/д", id, qs.clock(ev.at)), ansiYellow
	}
}

// undatedText names the event of a question that has no usable time and is
// therefore reported outside the sorted timeline.
func (qs *reportQuestions) undatedText(q *reportQuestion) string {
	if !q.hasAsked {
		text := fmt.Sprintf("Вопрос %s: время запроса неизвестно", qs.shortID(q.id))
		switch q.state {
		case questionOpen:
			return text + " · ответа нет"
		case questionClosedUnanswered:
			return text + " · без ответа на момент закрытия"
		case questionAnswerNoTime:
			return fmt.Sprintf("%s · ответ записан, %s", text, q.answerNote)
		default:
			// The answer itself stands in the timeline by its own time.
			return text
		}
	}
	return fmt.Sprintf("Вопрос %s: ответ записан, %s", qs.shortID(q.id), q.answerNote)
}

func (qs *reportQuestions) waitPhrase(q *reportQuestion) string {
	if q.waitMS == nil {
		return "ожидание н/д"
	}
	return "ожидание " + FormatReportDurationMS(q.waitMS)
}

func (qs *reportQuestions) questionIDsText(state reportQuestionState, later bool) string {
	var parts []string
	for _, q := range qs.questions {
		if q.state != state || q.afterSnapshot != later {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", qs.shortID(q.id), qs.waitPhrase(&q)))
	}
	return strings.Join(parts, ", ")
}

func formatDurationNS(d time.Duration) string {
	return FormatReportDurationMS(reportDurationMS(d))
}

// formatOverlapNS renders the overlap of the waits. A positive overlap
// shorter than a millisecond is named as such instead of collapsing to a
// zero duration while the sum still exceeds the total.
func formatOverlapNS(d time.Duration) string {
	if d > 0 && d < time.Millisecond {
		return "<1 мс"
	}
	return formatDurationNS(d)
}

// appendReportEventLines lists the dated marks in time order when they cannot
// be interleaved with the ACP and review timeline.
func appendReportEventLines(lines []styledLine, qs *reportQuestions, width int, secret string) []styledLine {
	for _, ev := range qs.events {
		text, style := qs.formatEvent(ev)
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
		msg := "Не удалось обновить вопросы: " + d.QuestionsError + " (показаны прежние данные"
		if qs.hasAsOf {
			msg += " на снимок " + qs.clock(qs.asOf)
		}
		msg += ")"
		lines = appendIndentedWrapped(lines, "  ! ", msg, width, ansiYellow, secret)
	}
	if qs.clipped {
		lines = appendIndentedWrapped(lines, "  ! ", fmt.Sprintf("История вопросов неполная: прочитаны только первые %d вопросов.", total), width, ansiYellow, secret)
	}
	return lines
}

// appendReportUndatedLines reports the events that have no usable time. They
// are kept out of the sorted timeline instead of being given a made-up place.
func appendReportUndatedLines(lines []styledLine, qs *reportQuestions, width int, secret string) []styledLine {
	if len(qs.undated) == 0 {
		return lines
	}
	lines = appendIndentedWrapped(lines, "  ", "События без времени (вне хронологии):", width, ansiDim, secret)
	for _, q := range qs.undated {
		lines = appendIndentedWrapped(lines, "  • ", qs.undatedText(q), width, ansiYellow, secret)
	}
	return lines
}

func reportQuestionCountLine(d *RequestReportDetail, qs *reportQuestions, total int) string {
	countLine := fmt.Sprintf("Вопросы владельцу: %d · с ответом %d · открыто %d", total, qs.withAnswer, qs.open+qs.openLater)
	if qs.closedUnanswered > 0 {
		countLine += fmt.Sprintf(" · без ответа при закрытии %d", qs.closedUnanswered)
	}
	if qs.untimed > 0 {
		countLine += fmt.Sprintf(" · без времени запроса: %d", qs.untimed)
	}
	if d.QuestionsStale {
		countLine += " (прежние данные)"
	}
	return countLine
}

// countsText names the statuses of the loaded questions next to the decision
// counters of the summary.
func (qs *reportQuestions) countsText(total int) string {
	autonomy := qs.metrics.Autonomy
	return fmt.Sprintf("в списке задано %d, с ответом %d, открыто %d; в сводке задано %d, с ответом %d, открыто %d. ",
		total, qs.withAnswer, qs.open+qs.openLater,
		autonomy.OwnerDecisionsAsked, autonomy.OwnerDecisionsAnswered, autonomy.OwnerDecisionsOpenAtEnd)
}

// snapshotDifferenceText explains that the questions and the summary belong to
// different snapshots, so the waits are neither extended nor reconciled.
func (qs *reportQuestions) snapshotDifferenceText(total int) string {
	msg := fmt.Sprintf("Вопросы прочитаны на снимок %s, сводка — на снимок %s: ", qs.clock(qs.asOf), qs.clock(qs.metricsAsOf))
	if qs.countersDiffer() {
		msg += qs.countsText(total)
	}
	return msg + "Ожидания по вопросам с общим ожиданием не сверены. Обновить вручную — r."
}

// appendReportQuestionRelationLine states how the per-question waits relate to
// the reported total. A relation is only claimed for a history that belongs to
// the snapshot of the summary, has no event after it, and reproduces the total
// exactly; otherwise the line says what prevents the comparison.
func appendReportQuestionRelationLine(lines []styledLine, qs *reportQuestions, total int, width int, secret string) []styledLine {
	if qs.metrics == nil {
		return appendIndentedWrapped(lines, "  ", "Сводка недоступна: ожидания по вопросам с общим ожиданием не сверены.", width, ansiDim, secret)
	}
	warn := func(msg string) []styledLine {
		return appendIndentedWrapped(lines, "  ! ", msg, width, ansiYellow, secret)
	}
	totalWait := FormatReportDurationMS(&qs.metrics.Waits.OwnerDecisionWaitMS)
	const unreconciled = "Ожидания по вопросам с общим ожиданием не сверены. Обновить вручную — r."
	switch {
	case qs.unionMatches && qs.overlapNS > 0:
		return appendIndentedWrapped(lines, "  ", fmt.Sprintf(
			"Ожидание по каждому вопросу — отдельно. Сумма ожиданий %s, но перекрытие %s учтено один раз — общее ожидание решений %s.",
			formatDurationNS(qs.sumNS), formatOverlapNS(qs.overlapNS), totalWait), width, "", secret)
	case qs.unionMatches:
		return appendIndentedWrapped(lines, "  ", fmt.Sprintf(
			"Ожидание по каждому вопросу — отдельно; перекрытий нет, сумма равна общему ожиданию решений %s.", totalWait), width, "", secret)
	case qs.order == snapshotsUnknown:
		return warn("Время снимка вопросов неизвестно: " + unreconciled)
	case qs.order != snapshotsEqual:
		return warn(qs.snapshotDifferenceText(total))
	case qs.eventsAfterSnapshot > 0:
		// Asked or answered after the snapshot: the list is newer than the
		// summary, which cannot account for these events yet.
		return warn("Вопросы новее снимка сводки: есть события после снимка. " + qs.countsText(total) + unreconciled)
	case !qs.countsMatch:
		return warn("Вопросы расходятся со сводкой или история неполная: " + qs.countsText(total) + unreconciled)
	case !qs.timingKnown:
		return warn("Число вопросов сходится со сводкой, но время части вопросов неизвестно: " + unreconciled)
	default:
		return warn("Число вопросов сходится со сводкой, но их ожидания не воспроизводят общее ожидание решений: " + unreconciled)
	}
}

// appendReportQuestionOpenLines names the questions still waiting: those open
// at the snapshot with their waits so far, and those asked after it. When the
// summary moved on to a later snapshot, it says that the waits were not
// extended, because the answer may already have been given.
func appendReportQuestionOpenLines(lines []styledLine, qs *reportQuestions, width int, secret string) []styledLine {
	if qs.open > 0 {
		label := "Открыты (время снимка неизвестно): "
		if qs.hasAsOf {
			label = "Открыты на снимок " + qs.clock(qs.asOf) + ": "
		}
		lines = appendIndentedWrapped(lines, "  ", label+qs.questionIDsText(questionOpen, false), width, ansiYellow, secret)
	}
	if qs.closedUnanswered > 0 {
		lines = appendIndentedWrapped(lines, "  ", "Без ответа на момент закрытия: "+
			qs.questionIDsText(questionClosedUnanswered, false), width, ansiDim, secret)
	}
	if qs.openLater > 0 {
		lines = appendIndentedWrapped(lines, "  ", "Заданы после снимка (в сводке их ещё нет): "+qs.questionIDsText(questionOpen, true), width, ansiYellow, secret)
	}
	if qs.openWithWait > 0 && qs.order == summaryLater {
		lines = appendIndentedWrapped(lines, "  ! ", fmt.Sprintf(
			"Ожидания открытых вопросов оставлены по снимку вопросов %s и не продлены до снимка %s: ответ мог уже быть дан.",
			qs.clock(qs.asOf), qs.clock(qs.metricsAsOf)), width, ansiYellow, secret)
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
	total := len(qs.questions)
	lines = appendReportQuestionWarnings(lines, d, qs, total, width, secret)
	lines = appendReportUndatedLines(lines, qs, width, secret)
	if total == 0 && (qs.metrics == nil || qs.countsMatch) {
		return appendIndentedWrapped(lines, "  ", "Вопросов владельцу в этом запросе не задавали.", width, ansiDim, secret)
	}
	lines = appendIndentedWrapped(lines, "  ", reportQuestionCountLine(d, qs, total), width, "", secret)
	lines = appendReportQuestionRelationLine(lines, qs, total, width, secret)
	lines = appendReportQuestionOpenLines(lines, qs, width, secret)
	// Only dated marks are moved behind the timeline; a history of nothing but
	// undated events gives the note no meaning.
	if len(qs.events) > 0 && !aligned {
		lines = appendIndentedWrapped(lines, "  ", "Время интервалов и раундов неизвестно: отметки вопросов показаны после хронологии в порядке времени.", width, ansiDim, secret)
	}
	return lines
}
