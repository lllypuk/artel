package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// FormatReportDurationMS formats a millisecond duration for the "Время и ревью"
// report without collapsing positive sub-second durations to "0с".
func FormatReportDurationMS(ms *int64) string {
	if ms == nil {
		return "н/д"
	}
	v := *ms
	if v < 0 {
		v = 0
	}
	if v == 0 {
		return "0с"
	}
	if v < 1000 {
		return fmt.Sprintf("%dмс", v)
	}
	if v < 60_000 {
		sec := v / 1000
		rem := v % 1000
		if rem == 0 {
			return fmt.Sprintf("%dс", sec)
		}
		frac := strings.TrimRight(fmt.Sprintf("%03d", rem), "0")
		return fmt.Sprintf("%d.%sс", sec, frac)
	}
	totalSec := v / 1000
	mins := totalSec / 60
	secs := totalSec % 60
	if mins < 60 {
		return fmt.Sprintf("%dм %02dс", mins, secs)
	}
	hours := mins / 60
	remMins := mins % 60
	if hours < 24 {
		if secs > 0 {
			return fmt.Sprintf("%dч %02dм %02dс", hours, remMins, secs)
		}
		return fmt.Sprintf("%dч %02dм", hours, remMins)
	}
	days := hours / 24
	remHours := hours % 24
	if remMins > 0 {
		return fmt.Sprintf("%dд %dч %02dм", days, remHours, remMins)
	}
	return fmt.Sprintf("%dд %dч", days, remHours)
}

func formatEffortWallClock(e store.EffortMetric) string {
	if e.WallClockActiveMS == nil {
		if e.UnknownDurationTurns > 0 {
			return fmt.Sprintf("н/д (неизв. ходов: %d)", e.UnknownDurationTurns)
		}
		return "н/д"
	}
	base := FormatReportDurationMS(e.WallClockActiveMS)
	if e.UnknownDurationTurns > 0 {
		return fmt.Sprintf("%s (неполн., без %d ход.)", base, e.UnknownDurationTurns)
	}
	return base
}

func formatBlockedDuration(blockedMS int64, unknownIntervals int) string {
	if unknownIntervals > 0 {
		if blockedMS == 0 {
			return fmt.Sprintf("н/д (неизв. интервалов: %d)", unknownIntervals)
		}
		return fmt.Sprintf("%s (неполн., неизв. интервалов: %d)", FormatReportDurationMS(&blockedMS), unknownIntervals)
	}
	return FormatReportDurationMS(&blockedMS)
}

func formatCombinedWaitDuration(w store.WaitMetric) string {
	if w.UnknownBlockIntervals > 0 {
		if w.CombinedHumanWaitMS == 0 && w.OwnerDecisionWaitMS == 0 {
			return fmt.Sprintf("н/д (неизв. интервалов: %d)", w.UnknownBlockIntervals)
		}
		return fmt.Sprintf("%s (неполн.)", FormatReportDurationMS(&w.CombinedHumanWaitMS))
	}
	return FormatReportDurationMS(&w.CombinedHumanWaitMS)
}

func formatUsageTokensExact(u store.UsageCounter) string {
	if u.Overflow {
		return fmt.Sprintf("переполн. (учтено %d/%d ход.)", u.ReportedTurns, u.TotalTurns)
	}
	if u.TotalTurns == 0 {
		return "— (0 ходов)"
	}
	if u.Total == nil {
		return fmt.Sprintf("н/д (0/%d ход.)", u.TotalTurns)
	}
	if u.MissingTurns > 0 {
		return fmt.Sprintf("%d (неполн.: %d/%d ход.)", *u.Total, u.ReportedTurns, u.TotalTurns)
	}
	return fmt.Sprintf("%d (%d/%d ход.)", *u.Total, u.ReportedTurns, u.TotalTurns)
}

func formatRevmuxTokensExact(c store.RevmuxCounter, partialRounds int) string {
	if c.TotalRounds == 0 {
		return "— (0 раундов)"
	}
	if c.Overflow {
		return fmt.Sprintf("переполн. (учтено %d/%d раунд.)", c.ReportedRounds, c.TotalRounds)
	}
	if c.Total == nil {
		return fmt.Sprintf("н/д (0/%d раунд.)", c.TotalRounds)
	}
	if c.MissingRounds > 0 {
		return fmt.Sprintf("%d (неполн.: %d/%d раунд.)", *c.Total, c.ReportedRounds, c.TotalRounds)
	}
	if partialRounds > 0 {
		return fmt.Sprintf("%d (неполн., %d/%d раунд.)", *c.Total, c.ReportedRounds, c.TotalRounds)
	}
	return fmt.Sprintf("%d (%d/%d раунд.)", *c.Total, c.ReportedRounds, c.TotalRounds)
}

func formatRevmuxDurationExact(c store.RevmuxCounter, partialRounds int) string {
	if c.TotalRounds == 0 {
		return "— (0 раундов)"
	}
	if c.Overflow {
		return fmt.Sprintf("переполн. (%d/%d раунд.)", c.ReportedRounds, c.TotalRounds)
	}
	if c.Total == nil {
		return fmt.Sprintf("н/д (0/%d раунд.)", c.TotalRounds)
	}
	base := FormatReportDurationMS(c.Total)
	if c.MissingRounds > 0 {
		return fmt.Sprintf("%s (неполн.: %d/%d раунд.)", base, c.ReportedRounds, c.TotalRounds)
	}
	if partialRounds > 0 {
		return fmt.Sprintf("%s (неполн., %d/%d раунд.)", base, c.ReportedRounds, c.TotalRounds)
	}
	return base
}

func reviewTelemetryStatusRU(st domain.RequestReviewTelemetryStatus) string {
	switch st {
	case domain.RequestReviewTelemetryComplete:
		return "полн."
	case domain.RequestReviewTelemetryPartial:
		return "неполн."
	case domain.RequestReviewTelemetryUnavailable:
		return "недоступна"
	case domain.RequestReviewTelemetryUnknown:
		return "неизв."
	default:
		return "неизв."
	}
}

func formatSnapshotClock(raw string) string {
	if raw == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return ""
	}
	return t.Local().Format("15:04:05")
}

func appendIndentedWrapped(lines []styledLine, prefix, text string, width int, style, secret string) []styledLine {
	redacted := RedactSecret(text, secret)
	avail := max(10, width-DisplayWidth(prefix))
	cont := strings.Repeat(" ", DisplayWidth(prefix))
	for i, wl := range WrapText(redacted, avail) {
		if i == 0 {
			lines = append(lines, styledLine{text: prefix + wl, style: style})
		} else {
			lines = append(lines, styledLine{text: cont + wl, style: style})
		}
	}
	return lines
}

func reportRequestState(d *RequestReportDetail) (state, asOf string) {
	if d.Metrics != nil {
		state = d.Metrics.Flow.State
		asOf = d.Metrics.Window.AsOf
	}
	if state == "" && d.Reviews != nil {
		state = d.Reviews.RequestState
	}
	if asOf == "" && d.Reviews != nil {
		asOf = d.Reviews.Window.AsOf
	}
	return state, asOf
}

func renderRequestReportBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	if cur.Report == nil {
		return []styledLine{{text: "  Нет выбранного запроса.", style: ansiDim}}
	}
	d := cur.Report
	state, asOf := reportRequestState(d)
	hdr := fmt.Sprintf("ВРЕМЯ И РЕВЬЮ — Запрос %s", ShortID(d.RequestID))
	if d.ProjectName != "" {
		hdr += " · Проект: " + SanitizeInline(RedactSecret(d.ProjectName, s.Secret))
	}
	if state != "" {
		hdr += " · " + requestStateRU(state)
	}
	if clk := formatSnapshotClock(asOf); clk != "" {
		hdr += " · Снимок: " + clk
	}
	lines := appendIndentedWrapped(nil, " ", hdr, width, ansiBoldCyn, s.Secret)

	if d.RequestGoal != "" {
		goal := SanitizeInline(RedactSecret(d.RequestGoal, s.Secret))
		goalBudget := max(20, width-DisplayWidth(" Цель: "))
		lines = append(lines, styledLine{text: " Цель: " + Truncate(goal, goalBudget)})
	}
	if !d.Loaded {
		lines = append(lines, styledLine{}, styledLine{text: "  Загрузка отчёта «Время и ревью»…", style: ansiYellow})
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	if d.finalReportPending() {
		lines = appendIndentedWrapped(lines, " ! ", "Итоговые данные ещё подтверждаются. Обновить вручную — r.", width, ansiYellow, s.Secret)
	}

	lines = appendReportSummaryLines(lines, d, width, s.Secret)
	lines = appendReportQualityAutonomyLines(lines, d, width, s.Secret)
	lines = appendReportReviewsLines(lines, d, width, s.Secret)
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func appendReportSummaryLines(lines []styledLine, d *RequestReportDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Сводка времени и токенов (категории могут пересекаться и не складываются):", width, ansiBoldCyn, secret)
	if d.Metrics == nil {
		errText := d.MetricsError
		if errText == "" {
			errText = "данные недоступны"
		}
		lines = appendIndentedWrapped(lines, "  ! ", "Не удалось загрузить основную сводку (stats request): "+errText, width, ansiRed, secret)
		lines = appendIndentedWrapped(lines, "  ", "Нажмите r для повтора; раздел ревью ниже загружается независимо.", width, ansiDim, secret)
		return lines
	}
	if d.MetricsStale && d.MetricsError != "" {
		lines = appendIndentedWrapped(lines, "  ! ", "Не удалось обновить основную сводку: "+d.MetricsError+" (показаны прежние данные)", width, ansiYellow, secret)
	}

	m := d.Metrics
	lines = appendReportElapsedLine(lines, m, width, secret)
	lines = appendReportActiveLine(lines, m, width, secret)
	lines = appendReportWaitsLine(lines, m, width, secret)
	lines = appendReportTokensLine(lines, d, m, width, secret)
	return lines
}

func appendReportElapsedLine(lines []styledLine, m *store.RequestMetricsReport, width int, secret string) []styledLine {
	elapsed := m.Flow.OpenElapsedMS
	if m.Flow.State == "done" || elapsed == nil {
		elapsed = m.Flow.LeadTimeMS
	}
	queueMS := m.Flow.QueueTimeTotalMS
	if queueMS == nil {
		queueMS = m.Flow.QueueTimeInPeriodMS
	}
	queueLabel := "Очередь до старта"
	if m.Flow.State == "todo" {
		queueLabel = "В очереди"
	}
	text := fmt.Sprintf("Общий срок: %s · %s: %s",
		FormatReportDurationMS(elapsed), queueLabel, FormatReportDurationMS(queueMS))
	switch m.Flow.State {
	case "in_progress":
		text += " · выполняется"
	case "todo":
		text += " · в очереди"
	case "unknown":
		text += " · состояние неизв."
	}
	return appendIndentedWrapped(lines, "  ", text, width, "", secret)
}

func appendReportActiveLine(lines []styledLine, m *store.RequestMetricsReport, width int, secret string) []styledLine {
	tot := m.Effort.Total
	activeStr := formatEffortWallClock(tot)
	if tot.TotalMS != nil && tot.WallClockActiveMS != nil && *tot.TotalMS > *tot.WallClockActiveMS {
		activeStr += fmt.Sprintf(" (сумма ходов: %s)", FormatReportDurationMS(tot.TotalMS))
	}
	text := fmt.Sprintf("Активно ACP (без перекрытий): %s · ходов ACP: %d", activeStr, m.Usage.ACPTurns)
	if tot.OpenTurns > 0 {
		text += fmt.Sprintf(" (откр.: %d)", tot.OpenTurns)
	}
	if hasEffortActivity(m.Effort.Coordinator) || hasEffortActivity(m.Effort.Developer) {
		text += fmt.Sprintf(" · роли (не складывать): коорд %s, разраб %s",
			formatEffortWallClock(m.Effort.Coordinator), formatEffortWallClock(m.Effort.Developer))
	}
	return appendIndentedWrapped(lines, "  ", text, width, "", secret)
}

func appendReportWaitsLine(lines []styledLine, m *store.RequestMetricsReport, width int, secret string) []styledLine {
	w := m.Waits
	decWait := w.OwnerDecisionWaitMS
	text := fmt.Sprintf("Ожидание: решения %s · блокировки %s · объединение (решения ∪ блокировки) %s",
		FormatReportDurationMS(&decWait),
		formatBlockedDuration(w.BlockedMS, w.UnknownBlockIntervals),
		formatCombinedWaitDuration(w),
	)
	if w.OverlapMS > 0 {
		ov := w.OverlapMS
		text += " · пересечение " + FormatReportDurationMS(&ov)
	}
	if len(m.Live.WaitingForOwner) > 0 || len(m.Live.Blocked) > 0 {
		text += fmt.Sprintf(" · сейчас: откр. решений %d, блокировок %d", len(m.Live.WaitingForOwner), len(m.Live.Blocked))
	}
	return appendIndentedWrapped(lines, "  ", text, width, "", secret)
}

func appendReportTokensLine(lines []styledLine, d *RequestReportDetail, m *store.RequestMetricsReport, width int, secret string) []styledLine {
	acpTok := formatUsageTokensExact(m.Usage.TotalTokens)
	revTok := "загрузка…"
	switch {
	case d.Reviews != nil:
		partialRounds := d.Reviews.Revmux.ByTelemetryStatus[string(domain.RequestReviewTelemetryPartial)]
		revTok = formatRevmuxTokensExact(d.Reviews.Revmux.Tokens, partialRounds)
		if d.ReviewsStale {
			revTok += " (прежн.)"
		}
	case d.ReviewsError != "":
		revTok = "ошибка загрузки (см. ниже)"
	}
	text := fmt.Sprintf("Токены ACP: %s · Токены revmux (отдельно): %s", acpTok, revTok)
	return appendIndentedWrapped(lines, "  ", text, width, "", secret)
}

func appendReportQualityAutonomyLines(lines []styledLine, d *RequestReportDetail, width int, secret string) []styledLine {
	if d.Metrics == nil {
		return lines
	}
	m := d.Metrics
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Возвраты и записи от имени владельца (уровень запроса; наличие человека не выводится):", width, ansiBoldCyn, secret)

	q := m.Quality
	cardLine := fmt.Sprintf("Карточки: отправок на ревью %d · возвратов с ревью %d · всего возвратов в разработку %d",
		q.ReviewSubmissions, q.ReviewReturns, q.ReworkReturns)
	if q.CompletedCards > 0 {
		if q.ReviewedCompletedCards > 0 {
			cardLine += fmt.Sprintf(" · с 1-го раза: %d/%d", q.FirstPassAcceptedCards, q.ReviewedCompletedCards)
		}
		if q.UnreviewedCompletedCards > 0 {
			cardLine += fmt.Sprintf(" (без этапа ревью: %d)", q.UnreviewedCompletedCards)
		}
	}
	lines = appendIndentedWrapped(lines, "  ", cardLine, width, "", secret)

	a := m.Autonomy
	ownerLine := fmt.Sprintf("От имени владельца: решений %d (ответов %d, откр. %d) · сообщений %d · подтв. снятий блокировки %d",
		a.OwnerDecisionsAsked, a.OwnerDecisionsAnswered, a.OwnerDecisionsOpenAtEnd,
		a.OwnerMessages, a.ConfirmedOperationalRecoveries)
	if a.OtherOwnerContactMessages > 0 {
		ownerLine += fmt.Sprintf(" (прочих сообщений: %d)", a.OtherOwnerContactMessages)
	}
	autoRec := m.Reliability.AutomaticSetupRetries + m.Reliability.AutomaticSetupRequeues
	if autoRec > 0 {
		ownerLine += fmt.Sprintf(" · автовосст. подготовки: %d", autoRec)
	}
	return appendIndentedWrapped(lines, "  ", ownerLine, width, "", secret)
}

func appendReportReviewsLines(lines []styledLine, d *RequestReportDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Раунды ревью, интервалы ACP и вопросы владельцу (общая хронология по времени; работа между раундами не приписывается только ревью; вопрос и ответ не приписываются человеку или раунду):", width, ansiBoldCyn, secret)
	qs := buildReportQuestions(d, secret)

	if d.Reviews == nil {
		if d.ReviewsError != "" {
			lines = appendIndentedWrapped(lines, "  ! ", "Не удалось загрузить отчёт ревью (stats reviews): "+d.ReviewsError, width, ansiRed, secret)
			lines = appendIndentedWrapped(lines, "  ", "Основная сводка по запросу выше не затронута. Обновить вручную — r.", width, ansiDim, secret)
		} else {
			lines = appendIndentedWrapped(lines, "  ", "Загрузка отчёта ревью…", width, ansiYellow, secret)
		}
		// Questions are loaded independently of the review timeline.
		lines = appendReportEventLines(lines, &qs, width, secret)
		return appendReportQuestionSummaryLines(lines, d, &qs, true, width, secret)
	}
	if d.ReviewsStale && d.ReviewsError != "" {
		msg := "Не удалось обновить отчёт ревью: " + d.ReviewsError
		if clk := formatSnapshotClock(d.Reviews.Window.AsOf); clk != "" {
			msg += " (показаны прежние данные от " + clk + ")"
		} else {
			msg += " (показаны прежние данные)"
		}
		lines = appendIndentedWrapped(lines, "  ! ", msg, width, ansiYellow, secret)
	}

	rev := d.Reviews
	lines = appendRevmuxSummaryLine(lines, rev, width, secret)
	if d.Metrics == nil {
		totLine := fmt.Sprintf("Итого ACP (из stats reviews): активно %s · ходов %d · токены %s",
			formatEffortWallClock(rev.ACP.Totals.Effort.Total),
			rev.ACP.Totals.Usage.ACPTurns,
			formatUsageTokensExact(rev.ACP.Totals.Usage.TotalTokens),
		)
		lines = appendIndentedWrapped(lines, "  ", totLine, width, "", secret)
	}
	lines, aligned := appendChronologicalReviewTimeline(lines, rev, &qs, width, secret)
	return appendReportQuestionSummaryLines(lines, d, &qs, aligned, width, secret)
}

func appendRevmuxSummaryLine(lines []styledLine, rev *store.RequestReviewsMetricsReport, width int, secret string) []styledLine {
	reqMode := "не требуется"
	if rev.ReviewRequired {
		reqMode = "обязательно (revmux)"
	}
	if rev.Revmux.TotalRounds == 0 {
		text := fmt.Sprintf("Внешнее ревью: %s · раундов: 0 · длит. revmux: — · токены revmux: —", reqMode)
		return appendIndentedWrapped(lines, "  ", text, width, ansiDim, secret)
	}
	partialRounds := rev.Revmux.ByTelemetryStatus[string(domain.RequestReviewTelemetryPartial)]
	durStr := formatRevmuxDurationExact(rev.Revmux.DurationMS, partialRounds)
	daemonStr := formatRevmuxDurationExact(rev.Revmux.DaemonDurationMS, 0)
	tokStr := formatRevmuxTokensExact(rev.Revmux.Tokens, partialRounds)
	roundInfo := fmt.Sprintf("%d", rev.Revmux.TotalRounds)
	if rev.Revmux.ActiveRounds > 0 {
		roundInfo += fmt.Sprintf(" (акт.: %d)", rev.Revmux.ActiveRounds)
	}
	text := fmt.Sprintf("Внешнее ревью: %s · раундов: %s · длит. revmux: %s (демон: %s) · токены revmux: %s",
		reqMode, roundInfo, durStr, daemonStr, tokStr)
	return appendIndentedWrapped(lines, "  ", text, width, ansiCyan, secret)
}

// reportTimelineEntry is one ACP interval or review round of the chronological
// timeline, annotated with the time it starts so question marks can be
// interleaved by time without reordering the timeline itself.
type reportTimelineEntry struct {
	text  string
	style string
	start time.Time
	// timed is false when the entry has no usable start time, in which case
	// questions cannot be aligned with it and are listed after the timeline.
	timed bool
}

func acpIntervalStart(iv store.RequestReviewACPInterval) (time.Time, bool) {
	if iv.Window.From != nil {
		return parseRFC3339Time(*iv.Window.From)
	}
	// The leading interval has no start bound because it begins with the
	// recorded history of the request.
	return time.Time{}, iv.Kind == store.ReviewIntervalBeforeFirstReview
}

// reviewRoundStart mirrors the daemon's segmentation: a round occupies the
// timeline from its start, or from its recorded reconciliation time when it
// never started, and otherwise from its creation. CreatedAt only places the
// mark of a pending round. That round has not begun, and the ACP interval
// leading up to it is still open: its line covers the work up to the
// snapshot, while question events dated after the creation time follow the
// pending mark.
func reviewRoundStart(rd store.RequestReviewRoundMetrics) (time.Time, bool) {
	for _, raw := range []string{derefString(rd.StartedAt), derefString(rd.FinishedAt), rd.CreatedAt} {
		if t, ok := parseRFC3339Time(raw); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

func reviewTimelineEntries(rev *store.RequestReviewsMetricsReport, secret string) ([]reportTimelineEntry, bool) {
	roundByNum := make(map[int]store.RequestReviewRoundMetrics, len(rev.Rounds))
	emittedRound := make(map[int]bool, len(rev.Rounds))
	for _, rd := range rev.Rounds {
		roundByNum[rd.Round] = rd
	}
	entries := make([]reportTimelineEntry, 0, len(rev.ACP.Intervals)+len(rev.Rounds))
	aligned := true
	appendEntry := func(text, style string, start time.Time, timed bool) {
		entries = append(entries, reportTimelineEntry{text: text, style: style, start: start, timed: timed})
		if !timed {
			aligned = false
		}
	}

	for _, iv := range rev.ACP.Intervals {
		if iv.Kind == store.ReviewIntervalDuringReview && !hasIntervalActivity(iv) {
			continue
		}
		start, timed := acpIntervalStart(iv)
		appendEntry(formatACPIntervalText(iv), "", start, timed)
		if iv.BeforeRound != nil {
			rNum := *iv.BeforeRound
			if rd, ok := roundByNum[rNum]; ok && !emittedRound[rNum] {
				emittedRound[rNum] = true
				roundStart, roundTimed := reviewRoundStart(rd)
				appendEntry(formatReviewRoundText(rd, secret), reviewRoundStyle(rd.State), roundStart, roundTimed)
			}
		}
	}

	for _, rd := range rev.Rounds {
		if emittedRound[rd.Round] {
			continue
		}
		emittedRound[rd.Round] = true
		roundStart, roundTimed := reviewRoundStart(rd)
		appendEntry(formatReviewRoundText(rd, secret), reviewRoundStyle(rd.State), roundStart, roundTimed)
	}
	return entries, aligned
}

// appendChronologicalReviewTimeline keeps the existing order of ACP intervals
// and review rounds and interleaves each dated question event, ask or answer,
// before the first entry that starts at or after the event's own time. An
// event therefore follows the interval containing it and is never attached to
// a round. When any entry lacks a start time, the events are listed after the
// timeline in time order and aligned is false.
func appendChronologicalReviewTimeline(lines []styledLine, rev *store.RequestReviewsMetricsReport, qs *reportQuestions, width int, secret string) ([]styledLine, bool) {
	entries, aligned := reviewTimelineEntries(rev, secret)
	next := 0
	appendEvent := func() {
		text, style := qs.formatEvent(qs.events[next])
		lines = appendIndentedWrapped(lines, "  • ", text, width, style, secret)
		next++
	}
	for _, e := range entries {
		for aligned && next < len(qs.events) && !qs.events[next].at.After(e.start) {
			appendEvent()
		}
		lines = appendIndentedWrapped(lines, "  • ", e.text, width, e.style, secret)
	}
	for next < len(qs.events) {
		appendEvent()
	}
	return lines, aligned
}

func hasEffortActivity(e store.EffortMetric) bool {
	if e.ClaimedTurns > 0 || e.OverlappingTurns > 0 || e.UnknownDurationTurns > 0 {
		return true
	}
	return e.WallClockActiveMS != nil && *e.WallClockActiveMS > 0
}

func hasIntervalActivity(iv store.RequestReviewACPInterval) bool {
	return iv.Usage.ACPTurns > 0 || hasEffortActivity(iv.Effort.Total)
}

func formatACPIntervalText(iv store.RequestReviewACPInterval) string {
	label := acpIntervalLabel(iv)
	tot := iv.Effort.Total
	activeStr := formatEffortWallClock(tot)
	if tot.TotalMS != nil && tot.WallClockActiveMS != nil && *tot.TotalMS > *tot.WallClockActiveMS {
		activeStr += fmt.Sprintf(" (сумма %s)", FormatReportDurationMS(tot.TotalMS))
	}
	turnsStr := fmt.Sprintf("ходов %d", iv.Usage.ACPTurns)
	if tot.OverlappingTurns > iv.Usage.ACPTurns {
		turnsStr += fmt.Sprintf(" (пересеч. %d)", tot.OverlappingTurns)
	}
	roleHint := formatIntervalRoleHint(iv.Effort)
	tokStr := formatUsageTokensExact(iv.Usage.TotalTokens)
	if roleHint != "" {
		return fmt.Sprintf("%s: активно %s · %s · %s · токены %s", label, activeStr, turnsStr, roleHint, tokStr)
	}
	return fmt.Sprintf("%s: активно %s · %s · токены %s", label, activeStr, turnsStr, tokStr)
}

func acpIntervalLabel(iv store.RequestReviewACPInterval) string {
	switch iv.Kind {
	case store.ReviewIntervalBeforeFirstReview:
		if iv.BeforeRound != nil {
			return fmt.Sprintf("До раунда %d (ACP)", *iv.BeforeRound)
		}
		return "Работа ACP (без ревью)"
	case store.ReviewIntervalDuringReview:
		if iv.Round != nil {
			return fmt.Sprintf("Во время раунда %d (ACP)", *iv.Round)
		}
		return "Во время ревью (ACP)"
	case store.ReviewIntervalBetweenReviews:
		return fmt.Sprintf("Между раундами %d и %d (ACP)", derefInt(iv.AfterRound), derefInt(iv.BeforeRound))
	case store.ReviewIntervalAfterLastReview:
		return fmt.Sprintf("После раунда %d (ACP)", derefInt(iv.AfterRound))
	default:
		return "Интервал ACP"
	}
}

func formatIntervalRoleHint(eff store.RoleEffortSummary) string {
	hasCoord := hasEffortActivity(eff.Coordinator)
	hasDev := hasEffortActivity(eff.Developer)
	switch {
	case hasCoord && hasDev:
		return fmt.Sprintf("коорд %s, разраб %s", formatEffortWallClock(eff.Coordinator), formatEffortWallClock(eff.Developer))
	case hasCoord:
		return "коорд " + formatEffortWallClock(eff.Coordinator)
	case hasDev:
		return "разраб " + formatEffortWallClock(eff.Developer)
	default:
		return ""
	}
}

func formatReviewRoundText(rd store.RequestReviewRoundMetrics, secret string) string {
	prof := SanitizeInline(RedactSecret(rd.Profile, secret))
	if prof == "" {
		prof = "—"
	}
	meta := prof
	if rd.Cycle > 1 {
		meta = fmt.Sprintf("цикл %d, %s", rd.Cycle, meta)
	}
	if rd.RetryOf != nil && *rd.RetryOf != "" {
		meta += ", повтор"
	}

	outcome := reviewStateRU(rd.State)
	if rd.Sources != nil && (rd.State == domain.RequestReviewDegraded || rd.Sources.DegradedCount > 0 || rd.Sources.Reported < rd.Sources.Expected) {
		outcome += fmt.Sprintf(" (источники %d/%d, дегр. %d)", rd.Sources.Reported, rd.Sources.Expected, rd.Sources.DegradedCount)
	}
	if rd.State == domain.RequestReviewError && rd.ExitCode != nil {
		outcome += fmt.Sprintf(" (код %d)", *rd.ExitCode)
	}

	gating := "н/д"
	if rd.GatingCount != nil {
		gating = fmt.Sprintf("%d", *rd.GatingCount)
	}

	dur := formatRoundDurationPart(rd)
	tok := formatRoundTokensPart(rd)
	return fmt.Sprintf("Раунд %d (%s): %s · блок. замечаний: %s · длит.: %s · токены revmux: %s",
		rd.Round, meta, outcome, gating, dur, tok)
}

func formatRoundDurationPart(rd store.RequestReviewRoundMetrics) string {
	var revDur string
	if rd.Revmux.DurationMS != nil {
		revDur = FormatReportDurationMS(rd.Revmux.DurationMS)
		if rd.Revmux.Status == domain.RequestReviewTelemetryPartial {
			revDur += " (неполн.)"
		}
	} else {
		revDur = fmt.Sprintf("н/д (%s)", reviewTelemetryStatusRU(rd.Revmux.Status))
	}
	out := "revmux " + revDur
	if rd.DaemonDurationMS != nil {
		out += ", демон " + FormatReportDurationMS(rd.DaemonDurationMS)
	}
	if rd.QueueWaitMS > 0 {
		qw := rd.QueueWaitMS
		out += ", очередь " + FormatReportDurationMS(&qw)
	}
	return out
}

func formatRoundTokensPart(rd store.RequestReviewRoundMetrics) string {
	if rd.Revmux.Tokens != nil {
		if rd.Revmux.Status == domain.RequestReviewTelemetryPartial {
			return fmt.Sprintf("%d (неполн.)", *rd.Revmux.Tokens)
		}
		return fmt.Sprintf("%d", *rd.Revmux.Tokens)
	}
	if rd.Revmux.Status == domain.RequestReviewTelemetryPartial {
		return "н/д (неполн.)"
	}
	return "н/д"
}

func reviewRoundStyle(state domain.RequestReviewState) string {
	switch state {
	case domain.RequestReviewPassed:
		return ansiGreen
	case domain.RequestReviewFailed, domain.RequestReviewError:
		return ansiRed
	case domain.RequestReviewDegraded, domain.RequestReviewInterrupted, domain.RequestReviewRunning, domain.RequestReviewPending:
		return ansiYellow
	default:
		return ""
	}
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
