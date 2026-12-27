package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

var cardHistoryStageOrder = []struct {
	key        string
	label      string
	alwaysShow bool
}{
	{key: "planned", label: "Запланирована", alwaysShow: true},
	{key: "development", label: "Разработка", alwaysShow: true},
	{key: "review", label: "Ревью карточки", alwaysShow: true},
	{key: "testing", label: "Проверка"},
	{key: "pull_request", label: "PR"},
	{key: "release", label: "Релиз"},
}

func formatCardDurationWithUnknown(ms *int64, unknown bool) string {
	if ms != nil {
		return FormatReportDurationMS(ms)
	}
	if unknown {
		return "неизв."
	}
	return "н/д"
}

func formatTransitionClock(raw string) string {
	if raw == "" {
		return "—"
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return "—"
	}
	return t.Local().Format("15:04:05")
}

func formatTransitionAuthorRU(author, cardID, secret string) string {
	switch author {
	case domain.Coordinator:
		return "координатор"
	case domain.RequestOwner:
		return "владелец"
	case "":
		return "—"
	}
	if cardID != "" && author == cardID {
		return "разработчик"
	}
	clean := SanitizeInline(RedactSecret(author, secret))
	if isCanonicalUUID(clean) {
		return ShortID(clean)
	}
	return clean
}

func cardHistoryDisplayTitle(d *CardHistoryDetail, secret string) string {
	if d.CardTitle != "" {
		if clean := SanitizeInline(RedactSecret(d.CardTitle, secret)); clean != "" {
			return clean
		}
	}
	return cardDisplayName(d.CardID, d.CardTitles, secret)
}

func cardHistoryHeaderStageText(d *CardHistoryDetail) string {
	if d.TaskMetrics != nil {
		if d.TaskStale {
			if d.TransitionsLoaded && !d.TransitionsStale && !d.TransitionsClipped && cardHistorySnapshotsDisagree(d) {
				return "стадия обновляется"
			}
			return "стадия устарела"
		}
		if d.TransitionsLoaded && !d.TransitionsStale && !d.TransitionsClipped && cardHistorySnapshotsDisagree(d) {
			return "стадия обновляется"
		}
		if d.TaskMetrics.Flow.State != "" {
			return cardStageRU(d.TaskMetrics.Flow.State)
		}
		return ""
	}
	if d.TransitionsLoaded && !d.TransitionsClipped {
		if d.TransitionsStale {
			return "стадия устарела"
		}
		if len(d.Transitions) > 0 {
			return cardStageRU(d.Transitions[len(d.Transitions)-1].To)
		}
	}
	return ""
}

func taskMetricsCurrentStageConfirmed(d *CardHistoryDetail) bool {
	if d == nil || d.TaskMetrics == nil || d.TaskStale {
		return false
	}
	if d.TransitionsLoaded && !d.TransitionsStale && !d.TransitionsClipped && cardHistorySnapshotsDisagree(d) {
		return false
	}
	return true
}

func isConfirmedOngoingTailTransition(tr domain.CardTransition, next *domain.CardTransition, d *CardHistoryDetail) bool {
	if next != nil || d == nil || d.TransitionsClipped || d.TransitionsStale ||
		tr.To == "done" || d.requestTerminatedNonDone() {
		return false
	}
	if d.TaskMetrics == nil || d.TaskStale {
		return false
	}
	if d.TaskMetrics.Flow.State != tr.To || cardHistoryTailAfterAsOf(d) {
		return false
	}
	return true
}

func appendCardHistoryHeaderLines(d *CardHistoryDetail, width int, secret string) []styledLine {
	title := cardHistoryDisplayTitle(d, secret)
	hdr := "ИСТОРИЯ КАРТОЧКИ — " + title
	shortCard := ShortID(d.CardID)
	if !strings.Contains(title, shortCard) {
		hdr += " (" + shortCard + ")"
	}
	if stageText := cardHistoryHeaderStageText(d); stageText != "" {
		hdr += " · " + stageText
	}
	hdr += " · Запрос " + ShortID(d.RequestID)
	switch d.RequestState {
	case domain.RequestClosedExternal:
		hdr += " · Запрос закрыт владельцем"
	case domain.RequestPlanRejected:
		hdr += " · Запрос отклонён владельцем"
	}
	if d.ProjectName != "" {
		hdr += " · Проект: " + SanitizeInline(RedactSecret(d.ProjectName, secret))
	}
	if d.TaskMetrics != nil {
		if clk := formatSnapshotClock(d.TaskMetrics.Window.AsOf); clk != "" {
			hdr += " · Снимок: " + clk
		}
	}
	lines := appendIndentedWrapped(nil, " ", hdr, width, ansiBoldCyn, secret)
	if d.RequestGoal != "" {
		goal := SanitizeInline(RedactSecret(d.RequestGoal, secret))
		goalBudget := max(20, width-DisplayWidth(" Цель: "))
		lines = append(lines, styledLine{text: " Цель: " + Truncate(goal, goalBudget)})
	}
	return lines
}

func appendCardHistoryWarnings(lines []styledLine, d *CardHistoryDetail, width int, secret string) []styledLine {
	if d.RequestError != "" {
		lines = appendIndentedWrapped(lines, " ! ", "Не удалось обновить состояние запроса: "+d.RequestError, width, ansiYellow, secret)
	}
	if d.finalMetricsPending() {
		lines = appendIndentedWrapped(lines, " ! ", "Итоговые данные ещё подтверждаются. Обновить вручную — r.", width, ansiYellow, secret)
	}
	if d.TaskStale && d.TaskError != "" {
		msg := "Не удалось обновить метрики карточки (stats task): " + d.TaskError
		if d.TaskMetrics != nil {
			if clk := formatSnapshotClock(d.TaskMetrics.Window.AsOf); clk != "" {
				msg += " (показаны прежние данные от " + clk + ")"
			} else {
				msg += " (показаны прежние данные)"
			}
		}
		lines = appendIndentedWrapped(lines, " ! ", msg, width, ansiYellow, secret)
	}
	if d.TransitionsStale && d.TransitionsError != "" {
		lines = appendIndentedWrapped(lines, " ! ",
			"Не удалось обновить переходы карточки: "+d.TransitionsError+" (показаны прежние переходы)",
			width, ansiYellow, secret)
	}
	if d.TransitionsClipped {
		lines = appendIndentedWrapped(lines, " ! ",
			fmt.Sprintf("История переходов ограничена окном чтения (показаны первые %d переходов) — часть переходов, повторных открытий и ревизий могла не войти.", len(d.Transitions)),
			width, ansiYellow, secret)
	}
	return lines
}

func renderCardHistoryBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	if cur.CardHistory == nil {
		return []styledLine{{text: "  Нет выбранной карточки.", style: ansiDim}}
	}
	d := cur.CardHistory
	lines := appendCardHistoryHeaderLines(d, width, s.Secret)
	if !d.Loaded && d.TaskMetrics == nil && !d.TransitionsLoaded {
		lines = append(lines, styledLine{}, styledLine{text: "  Загрузка истории карточки…", style: ansiYellow})
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	lines = appendCardHistoryWarnings(lines, d, width, s.Secret)
	lines = appendCardHistorySummaryLines(lines, d, width, s.Secret)
	lines = appendCardHistoryStageLines(lines, d, width, s.Secret)
	lines = appendCardHistoryReturnLines(lines, d, width, s.Secret)
	lines = appendCardHistoryRevisionLines(lines, d, width, s.Secret)
	lines = appendCardHistoryTransitionLines(lines, d, width, s.Secret)
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func appendCardHistorySummaryLines(lines []styledLine, d *CardHistoryDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{}, styledLine{
		text:  " Сводка карточки (stats task):",
		style: ansiBoldCyn,
	})
	if d.TaskMetrics == nil {
		errText := d.TaskError
		if errText == "" {
			errText = "метрики карточки недоступны"
		}
		lines = appendIndentedWrapped(lines, "  ! ", "Не удалось загрузить метрики карточки (stats task): "+errText, width, ansiRed, secret)
		lines = appendIndentedWrapped(lines, "  ", "Нажмите r для повтора; переходы карточки ниже загружаются независимо.", width, ansiDim, secret)
		return lines
	}
	m := d.TaskMetrics
	lines = appendIndentedWrapped(lines, "  ", cardHistoryLifecycle(d), width, "", secret)

	if len(m.Flow.DependsOn) > 0 {
		depNames := make([]string, 0, len(m.Flow.DependsOn))
		for _, depID := range m.Flow.DependsOn {
			depNames = append(depNames, cardDisplayName(depID, d.CardTitles, secret))
		}
		lines = appendIndentedWrapped(lines, "  ",
			fmt.Sprintf("Зависимости (%d): %s", len(m.Flow.DependsOn), strings.Join(depNames, ", ")),
			width, "", secret)
	}

	timing := fmt.Sprintf("Ожид. завис.: %s · Очередь: %s · Акт. разраб.: %s · Ходы ACP: %d",
		formatCardStageTimeMetric(m.Flow.DependencyWaitInPeriod, true),
		formatCardStageTimeMetric(m.Flow.QueueTimeInPeriod, true),
		formatCardDevEffort(m.DeveloperEffort),
		m.Usage.ACPTurns,
	)
	lines = appendIndentedWrapped(lines, "  ", timing, width, "", secret)

	tokLine := "Токены разраб.: " + formatCardDevTokens(m.Usage.TotalTokens)
	if m.DeveloperBlockedMS > 0 || m.DeveloperUnknownBlockIntervals > 0 {
		tokLine += " · Блокировка разраб.: " + formatBlockedDuration(m.DeveloperBlockedMS, m.DeveloperUnknownBlockIntervals)
	}
	lines = appendIndentedWrapped(lines, "  ", tokLine, width, "", secret)
	lines = appendIndentedWrapped(lines, "  ",
		"Координатор и финальный revmux относятся к запросу целиком и по карточкам не распределяются.",
		width, ansiDim, secret)

	if !d.requestTerminatedNonDone() {
		lines = appendCardHistoryLiveLines(lines, d, m, d.CardTitles, width, secret)
	}
	return lines
}

func cardHistoryLifecycle(d *CardHistoryDetail) string {
	m := d.TaskMetrics
	confirmed := taskMetricsCurrentStageConfirmed(d)
	var lifecycle string
	switch {
	case m.Flow.State == "done" && confirmed:
		dur := formatCardDurationWithUnknown(m.Flow.LeadTimeMS, m.Flow.CreatedAt == nil || m.Flow.CompletedAt == nil)
		lifecycle = fmt.Sprintf("Стадия: %s · Срок до завершения: %s", cardStageRU(m.Flow.State), dur)
	case m.Flow.State == "done" && d.TaskStale:
		dur := formatCardDurationWithUnknown(m.Flow.LeadTimeMS, m.Flow.CreatedAt == nil || m.Flow.CompletedAt == nil)
		lifecycle = fmt.Sprintf("Стадия (по прежнему снимку stats task): %s · Срок до завершения: %s (данные устарели)", cardStageRU(m.Flow.State), dur)
	case m.Flow.State == "done":
		dur := formatCardDurationWithUnknown(m.Flow.LeadTimeMS, m.Flow.CreatedAt == nil || m.Flow.CompletedAt == nil)
		lifecycle = fmt.Sprintf("Стадия (по снимку stats task): %s · Срок до завершения: %s (снимки расходятся — обновление…)", cardStageRU(m.Flow.State), dur)
	case d.requestTerminatedNonDone() && confirmed:
		dur := d.durationUntilExternalClosure(derefString(m.Flow.CreatedAt))
		if d.RequestState == domain.RequestPlanRejected {
			lifecycle = fmt.Sprintf("Стадия при отклонении запроса: %s · От создания до отклонения: %s", cardStageRU(m.Flow.State), dur)
		} else {
			lifecycle = fmt.Sprintf("Стадия при закрытии запроса: %s · От создания до закрытия: %s", cardStageRU(m.Flow.State), dur)
		}
	case d.requestTerminatedNonDone():
		lifecycle = fmt.Sprintf("Стадия при завершении запроса уточняется · По снимку stats task: %s", cardStageRU(m.Flow.State))
	case confirmed:
		dur := formatCardDurationWithUnknown(m.Flow.OpenElapsedMS, m.Flow.CreatedAt == nil)
		lifecycle = fmt.Sprintf("Стадия: %s · Открыта: %s (незавершённый интервал)", cardStageRU(m.Flow.State), dur)
	case d.TaskStale:
		dur := formatCardDurationWithUnknown(m.Flow.OpenElapsedMS, m.Flow.CreatedAt == nil)
		lifecycle = fmt.Sprintf("Стадия (по прежнему снимку stats task): %s · Открыта: %s (данные устарели)", cardStageRU(m.Flow.State), dur)
	default:
		dur := formatCardDurationWithUnknown(m.Flow.OpenElapsedMS, m.Flow.CreatedAt == nil)
		lifecycle = fmt.Sprintf("Стадия (по снимку stats task): %s · Открыта: %s (снимки расходятся — обновление…)", cardStageRU(m.Flow.State), dur)
	}
	return lifecycle
}

func appendCardHistoryLiveLines(lines []styledLine, d *CardHistoryDetail, m *store.CardMetricsReport, titles map[string]string, width int, secret string) []styledLine {
	confirmed := taskMetricsCurrentStageConfirmed(d)
	qual := "снимки расходятся — обновление…"
	if d.TaskStale {
		qual = "по прежнему снимку stats task"
	}
	if len(m.Live.Running) > 0 {
		r := m.Live.Running[0]
		spec := formatAgentSpec(r.Role, r.Adapter, r.ConfiguredModel)
		if confirmed {
			liveText := fmt.Sprintf("Сейчас идёт: %s (%s) · %s", spec, r.TurnPhase, FormatReportDurationMS(r.ElapsedMS))
			lines = appendIndentedWrapped(lines, "  ", liveText, width, ansiGreen, secret)
		} else {
			liveText := fmt.Sprintf("Ход (не подтверждено, %s): %s (%s) · %s", qual, spec, r.TurnPhase, FormatReportDurationMS(r.ElapsedMS))
			lines = appendIndentedWrapped(lines, "  ", liveText, width, ansiDim, secret)
		}
	}
	if len(m.Live.DependencyWaiting) > 0 {
		dw := m.Live.DependencyWaiting[0]
		unfin := make([]string, 0, len(dw.UnfinishedDependencies))
		for _, depID := range dw.UnfinishedDependencies {
			unfin = append(unfin, cardDisplayName(depID, titles, secret))
		}
		dur := formatCardDurationWithUnknown(dw.ElapsedMS, dw.CreatedAt == nil)
		if confirmed {
			text := fmt.Sprintf("Ждёт незавершённые зависимости (%s): %s", dur, strings.Join(unfin, ", "))
			lines = appendIndentedWrapped(lines, "  ", text, width, ansiYellow, secret)
		} else {
			text := fmt.Sprintf("Ожидание зависимостей (не подтверждено, %s): %s (%s)", qual, strings.Join(unfin, ", "), dur)
			lines = appendIndentedWrapped(lines, "  ", text, width, ansiDim, secret)
		}
	}
	if len(m.Live.Queued) > 0 {
		q := m.Live.Queued[0]
		reason := SanitizeInline(q.QueueReason)
		if confirmed {
			text := fmt.Sprintf("В очереди ACP (%s): %s", reason, FormatReportDurationMS(q.ElapsedMS))
			lines = appendIndentedWrapped(lines, "  ", text, width, ansiYellow, secret)
		} else {
			text := fmt.Sprintf("Очередь ACP (не подтверждено, %s): %s · %s", qual, reason, FormatReportDurationMS(q.ElapsedMS))
			lines = appendIndentedWrapped(lines, "  ", text, width, ansiDim, secret)
		}
	}
	if len(m.Live.Blocked) > 0 {
		b := m.Live.Blocked[0]
		kind := blockerKindRU(b.Blocker.Kind)
		if confirmed {
			text := fmt.Sprintf("Заблокирована (%s): %s", kind, FormatReportDurationMS(b.ElapsedMS))
			lines = appendIndentedWrapped(lines, "  ", text, width, ansiRed, secret)
		} else {
			text := fmt.Sprintf("Блокировка (не подтверждено, %s): %s · %s", qual, kind, FormatReportDurationMS(b.ElapsedMS))
			lines = appendIndentedWrapped(lines, "  ", text, width, ansiDim, secret)
		}
	}
	return lines
}

func appendCardHistoryStageLines(lines []styledLine, d *CardHistoryDetail, width int, secret string) []styledLine {
	if d.TaskMetrics == nil {
		return lines
	}
	m := d.TaskMetrics
	confirmed := taskMetricsCurrentStageConfirmed(d)
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Длительности по стадиям карточки (отдельно от финального revmux):", width, ansiBoldCyn, secret)
	for _, st := range cardHistoryStageOrder {
		metric, present := m.Flow.StageTime[st.key]
		activeNow := m.Flow.State == st.key && m.Flow.State != "done"
		hasData := present && ((metric.TotalMS != nil && *metric.TotalMS > 0) || metric.UnknownCards > 0)
		if !st.alwaysShow && !hasData && !activeNow {
			continue
		}
		val := formatCardStageTimeMetric(metric, present)
		style := ""
		if activeNow {
			switch {
			case d.requestTerminatedNonDone() && confirmed && !d.finalMetricsPending():
				val += " (на момент закрытия запроса)"
			case d.requestTerminatedNonDone():
				val += " (итог уточняется)"
			case confirmed:
				val += " (идёт сейчас)"
				style = ansiCyan
			case d.TaskStale:
				val += " (по прежнему снимку)"
			default:
				val += " (обновляется)"
			}
		}
		lines = appendIndentedWrapped(lines, "  ", fmt.Sprintf("%s: %s", st.label, val), width, style, secret)
	}
	return lines
}

func appendCardHistoryReturnLines(lines []styledLine, d *CardHistoryDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{}, styledLine{
		text:  " Возвраты и повторные открытия:",
		style: ansiBoldCyn,
	})
	if d.TaskMetrics != nil {
		q := d.TaskMetrics.Quality
		line := fmt.Sprintf("Отправок на ревью: %d · Возвраты: всего %d (с ревью %d)",
			q.ReviewSubmissions, q.ReworkReturns, q.ReviewReturns)
		if q.FirstPassAccepted != nil {
			if *q.FirstPassAccepted {
				line += " · принята с 1-го раза"
			} else {
				line += " · не с 1-го раза"
			}
		}
		lines = appendIndentedWrapped(lines, "  ", line, width, "", secret)
		if d.TransitionsLoaded {
			reopens := countCardReopens(d.Transitions)
			rLine := fmt.Sprintf("Повторные открытия (из «готова»): %d", reopens)
			if d.TransitionsClipped {
				rLine += " (неполн., в пределах окна чтения)"
			}
			lines = appendIndentedWrapped(lines, "  ", rLine, width, "", secret)
		} else {
			lines = appendIndentedWrapped(lines, "  ", "Повторные открытия (из «готова»): н/д (переходы не загружены)", width, ansiDim, secret)
		}
		return lines
	}
	if d.TransitionsLoaded {
		rework, fromRev := countCardTransitionReturns(d.Transitions)
		reopens := countCardReopens(d.Transitions)
		line := fmt.Sprintf("По переходам: возвраты — всего %d (с ревью %d) · повторные открытия (из «готова») — %d",
			rework, fromRev, reopens)
		if d.TransitionsClipped {
			line += " (неполн., в пределах окна чтения)"
		}
		lines = appendIndentedWrapped(lines, "  ", line, width, "", secret)
		return lines
	}
	return appendIndentedWrapped(lines, "  ", "н/д (метрики и переходы не загружены)", width, ansiDim, secret)
}

func appendCardHistoryRevisionLines(lines []styledLine, d *CardHistoryDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{}, styledLine{
		text:  " Проверенные ревизии (подтверждённые переходами):",
		style: ansiBoldCyn,
	})
	if !d.TransitionsLoaded {
		return appendIndentedWrapped(lines, "  ", "н/д (переходы карточки не загружены)", width, ansiDim, secret)
	}
	verified := extractVerifiedCardRevisions(d.Transitions)
	if len(verified) == 0 {
		msg := "Подтверждённых ревизий не записано."
		if d.TransitionsClipped {
			msg = "В загруженных переходах подтверждённых ревизий нет (история ограничена)."
		}
		return appendIndentedWrapped(lines, "  ", msg, width, ansiDim, secret)
	}
	for _, vr := range verified {
		rev := SanitizeInline(RedactSecret(vr.Revision, secret))
		text := fmt.Sprintf("%s — %s (v%d, %s)", rev, cardStageRU(vr.Stage), vr.Version, formatTransitionClock(vr.CreatedAt))
		switch {
		case vr.ReopenedAfter:
			text += " [позже переоткрыта]"
		case vr.ReturnedAfter:
			text += " [позже возвращена]"
		case vr.InvalidatedAfter:
			text += " [приёмка отозвана]"
		}
		lines = appendIndentedWrapped(lines, "  • ", text, width, "", secret)
	}
	return lines
}

func parseRFC3339Maybe(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func (d *CardHistoryDetail) durationUntilExternalClosure(start string) string {
	startedAt, startOK := parseRFC3339Maybe(start)
	closedAt, closedOK := parseRFC3339Maybe(d.ExternalClosedAt)
	if !startOK || !closedOK || closedAt.Before(startedAt) {
		return "неизв."
	}
	ms := closedAt.Sub(startedAt).Milliseconds()
	return FormatReportDurationMS(&ms)
}

func formatTailTransitionDuration(tr domain.CardTransition, d *CardHistoryDetail) string {
	stageName := cardStageRU(tr.To)
	if d.TransitionsClipped {
		return fmt.Sprintf("длит. в «%s»: н/д (история ограничена)", stageName)
	}
	if d.TransitionsStale {
		if d.TaskMetrics != nil && !d.TaskStale && d.TaskMetrics.Flow.State != tr.To {
			return fmt.Sprintf("длит. в «%s»: н/д (переходы устарели; по stats task стадия «%s»)", stageName, cardStageRU(d.TaskMetrics.Flow.State))
		}
		return fmt.Sprintf("длит. в «%s»: н/д (переходы устарели — обновление…)", stageName)
	}
	if d.TaskMetrics == nil {
		if tr.To == "done" {
			return "карточка завершена"
		}
		return fmt.Sprintf("длит. в «%s»: н/д (нет stats task)", stageName)
	}
	if d.TaskStale {
		if tr.To == "done" {
			if d.TaskMetrics.Flow.State != "done" || cardHistoryTailAfterAsOf(d) {
				return "переход в «готова» записан (метрики stats task устарели)"
			}
			return "карточка завершена"
		}
		return fmt.Sprintf("длит. в «%s»: н/д (метрики stats task устарели)", stageName)
	}
	if d.TaskMetrics.Flow.State != tr.To {
		return fmt.Sprintf("длит. в «%s»: н/д (снимки stats task и transitions расходятся — обновление…)", stageName)
	}
	if cardHistoryTailAfterAsOf(d) {
		return fmt.Sprintf("длит. в «%s»: н/д (переход позже снимка stats task — обновление…)", stageName)
	}
	if tr.To == "done" {
		return "карточка завершена"
	}
	if d.requestTerminatedNonDone() {
		return fmt.Sprintf("длит. в «%s»: %s (до закрытия запроса)", stageName, d.durationUntilExternalClosure(tr.CreatedAt))
	}
	curTS, curOK := parseRFC3339Maybe(tr.CreatedAt)
	asOf, asOfOK := parseRFC3339Maybe(d.TaskMetrics.Window.AsOf)
	if curOK && asOfOK {
		ms := asOf.Sub(curTS).Milliseconds()
		return fmt.Sprintf("длит. в «%s»: %s (идёт сейчас)", stageName, FormatReportDurationMS(&ms))
	}
	return fmt.Sprintf("длит. в «%s»: неизв. (идёт сейчас)", stageName)
}

func formatTransitionIntervalDuration(tr domain.CardTransition, next *domain.CardTransition, d *CardHistoryDetail) string {
	stageName := cardStageRU(tr.To)
	if next != nil {
		curTS, curOK := parseRFC3339Maybe(tr.CreatedAt)
		nextTS, nextOK := parseRFC3339Maybe(next.CreatedAt)
		if !curOK || !nextOK {
			return fmt.Sprintf("длит. в «%s»: неизв.", stageName)
		}
		ms := max(int64(0), nextTS.Sub(curTS).Milliseconds())
		return fmt.Sprintf("длит. в «%s»: %s", stageName, FormatReportDurationMS(&ms))
	}
	return formatTailTransitionDuration(tr, d)
}

func appendEmptyCardTransitionsLines(lines []styledLine, d *CardHistoryDetail, width int, secret string) []styledLine {
	if d.TransitionsStale {
		if d.TaskMetrics != nil && !d.TaskStale && d.TaskMetrics.Flow.State != "" {
			return appendIndentedWrapped(lines, "  ",
				fmt.Sprintf("Переходы не обновлены (ранее было 0; по stats task стадия «%s»).", cardStageRU(d.TaskMetrics.Flow.State)),
				width, ansiYellow, secret)
		}
		return appendIndentedWrapped(lines, "  ", "Переходы не обновлены (ранее было 0) — данные устарели.", width, ansiYellow, secret)
	}
	if d.TaskMetrics == nil {
		return appendIndentedWrapped(lines, "  ", "Переходов не записано.", width, ansiDim, secret)
	}
	m := d.TaskMetrics
	if d.TaskStale {
		return appendIndentedWrapped(lines, "  ",
			"Переходов не записано (метрики stats task устарели — текущая длительность уточняется).",
			width, ansiDim, secret)
	}
	switch {
	case m.Flow.State == "done":
		return appendIndentedWrapped(lines, "  ", "Переходов не записано (карточка уже в состоянии «готова», длительность неизв.).", width, ansiDim, secret)
	case m.Flow.State != "planned":
		return appendIndentedWrapped(lines, "  ",
			fmt.Sprintf("Переходов не записано (по stats task стадия «%s» — снимки могут обновляться).", cardStageRU(m.Flow.State)),
			width, ansiDim, secret)
	case d.requestTerminatedNonDone():
		return appendIndentedWrapped(lines, "  ",
			fmt.Sprintf("Переходов нет · длит. в «%s»: %s (до закрытия запроса)",
				cardStageRU(m.Flow.State), d.durationUntilExternalClosure(derefString(m.Flow.CreatedAt))),
			width, ansiDim, secret)
	case m.Flow.CreatedAt != nil && m.Flow.OpenElapsedMS != nil:
		return appendIndentedWrapped(lines, "  ",
			fmt.Sprintf("Переходов пока нет · текущая стадия «%s»: %s (идёт сейчас)",
				cardStageRU(m.Flow.State), FormatReportDurationMS(m.Flow.OpenElapsedMS)),
			width, ansiCyan, secret)
	default:
		return appendIndentedWrapped(lines, "  ",
			fmt.Sprintf("Переходов пока нет · текущая стадия «%s»: длит. неизв. (нет даты создания)", cardStageRU(m.Flow.State)),
			width, ansiDim, secret)
	}
}

func appendCardHistoryTransitionLines(lines []styledLine, d *CardHistoryDetail, width int, secret string) []styledLine {
	hdr := " Переходы по стадиям:"
	if d.TransitionsLoaded {
		hdr = fmt.Sprintf(" Переходы по стадиям (%d):", len(d.Transitions))
	}
	lines = append(lines, styledLine{}, styledLine{text: hdr, style: ansiBoldCyn})
	if !d.TransitionsLoaded {
		errText := d.TransitionsError
		if errText == "" {
			errText = "переходы карточки недоступны"
		}
		lines = appendIndentedWrapped(lines, "  ! ", "Не удалось загрузить переходы карточки: "+errText, width, ansiRed, secret)
		lines = appendIndentedWrapped(lines, "  ", "Нажмите r для повтора.", width, ansiDim, secret)
		return lines
	}
	if len(d.Transitions) == 0 {
		return appendEmptyCardTransitionsLines(lines, d, width, secret)
	}

	if d.TaskMetrics != nil {
		first := d.Transitions[0]
		if d.TaskMetrics.Flow.CreatedAt != nil {
			cTS, cOK := parseRFC3339Maybe(*d.TaskMetrics.Flow.CreatedAt)
			fTS, fOK := parseRFC3339Maybe(first.CreatedAt)
			if cOK && fOK {
				ms := max(int64(0), fTS.Sub(cTS).Milliseconds())
				lines = appendIndentedWrapped(lines, "  ",
					fmt.Sprintf("0. %s Создание → %s · длит. в «%s»: %s",
						formatTransitionClock(*d.TaskMetrics.Flow.CreatedAt),
						cardStageRU(first.From), cardStageRU(first.From), FormatReportDurationMS(&ms)),
					width, ansiDim, secret)
			} else {
				lines = appendIndentedWrapped(lines, "  ",
					fmt.Sprintf("0. Создание → %s · длит. неизв.", cardStageRU(first.From)),
					width, ansiDim, secret)
			}
		} else {
			lines = appendIndentedWrapped(lines, "  ",
				fmt.Sprintf("0. Начальная стадия «%s» · длит. неизв. (нет даты создания)", cardStageRU(first.From)),
				width, ansiDim, secret)
		}
	}

	for i, tr := range d.Transitions {
		var next *domain.CardTransition
		if i+1 < len(d.Transitions) {
			next = &d.Transitions[i+1]
		}
		lines = appendCardHistorySingleTransition(lines, i+1, tr, next, d, width, secret)
	}
	return lines
}

func legacyCardTransitionTagsAndStyle(tr domain.CardTransition) ([]string, string) {
	var tags []string
	style := ""
	if tr.From == "done" {
		tags = append(tags, "[повторное открытие]")
		style = ansiYellow
	}
	switch {
	case tr.From == "review" && tr.To == "development":
		tags = append(tags, "[возврат с ревью]")
		style = ansiYellow
	case tr.To == "development" && tr.From != "done" && isReworkReturnSourceStage(tr.From):
		tags = append(tags, "[возврат в работу]")
		style = ansiYellow
	}
	return tags, style
}

func actionCardTransitionTagsAndStyle(tr domain.CardTransition) ([]string, string) {
	switch tr.Action {
	case domain.CardTransitionActionSubmit:
		return []string{"[сдача]"}, ""
	case domain.CardTransitionActionResubmit:
		return []string{"[повторная сдача]"}, ""
	case domain.CardTransitionActionAccept:
		return []string{"[промежут. приёмка]"}, ansiGreen
	case domain.CardTransitionActionRework:
		if tr.From == "review" {
			return []string{"[возврат с ревью]"}, ansiYellow
		}
		return []string{"[возврат на доработку]"}, ansiYellow
	case domain.CardTransitionActionDependencyInvalidated:
		return []string{"[отзыв зависимости]"}, ansiYellow
	case domain.CardTransitionActionStageAdvance:
		return []string{"[переход стадии]"}, ""
	case domain.CardTransitionActionApproveConsultation:
		return []string{"[соглас. плана]"}, ""
	case domain.CardTransitionActionCloseDone:
		return []string{"[закрытие запроса]"}, ansiGreen
	default:
		return []string{"[" + SanitizeInline(tr.Action) + "]"}, ""
	}
}

func cardTransitionTagsAndStyle(tr domain.CardTransition, next *domain.CardTransition, d *CardHistoryDetail, revClean string) ([]string, string) {
	var tags []string
	var style string
	if tr.Action == "" {
		tags, style = legacyCardTransitionTagsAndStyle(tr)
	} else {
		tags, style = actionCardTransitionTagsAndStyle(tr)
	}
	if isVerifiedCardTransition(tr) && !strings.Contains(revClean, "[СКРЫТО]") {
		tags = append(tags, "[подтв. рев.]")
	}
	if style == "" {
		switch {
		case isConfirmedOngoingTailTransition(tr, next, d):
			style = ansiCyan
		case tr.To == "done":
			style = ansiGreen
		}
	}
	return tags, style
}

func isCandidateRevisionTransition(tr domain.CardTransition) bool {
	if tr.Action != "" {
		return tr.Action == domain.CardTransitionActionSubmit || tr.Action == domain.CardTransitionActionResubmit
	}
	return tr.To == "review"
}

func appendCardHistorySingleTransition(
	lines []styledLine,
	num int,
	tr domain.CardTransition,
	next *domain.CardTransition,
	d *CardHistoryDetail,
	width int,
	secret string,
) []styledLine {
	revClean := SanitizeInline(RedactSecret(strings.TrimSpace(tr.Revision), secret))
	tags, style := cardTransitionTagsAndStyle(tr, next, d, revClean)

	head := fmt.Sprintf("%d. %s %s → %s (v%d, %s)",
		num,
		formatTransitionClock(tr.CreatedAt),
		cardStageRU(tr.From),
		cardStageRU(tr.To),
		tr.Version,
		formatTransitionAuthorRU(tr.Author, d.CardID, secret),
	)
	if len(tags) > 0 {
		head += " " + strings.Join(tags, " ")
	}
	lines = appendIndentedWrapped(lines, "  ", head, width, style, secret)

	meta := formatTransitionIntervalDuration(tr, next, d)
	if revClean != "" {
		if isCandidateRevisionTransition(tr) {
			meta += " · рев. " + ShortID(revClean) + " (кандидат)"
		} else {
			meta += " · рев. " + ShortID(revClean)
		}
	}
	lines = appendIndentedWrapped(lines, "     ", meta, width, ansiDim, secret)

	if reason := strings.TrimSpace(tr.Reason); reason != "" {
		lines = appendIndentedWrapped(lines, "     ", "Причина: "+reason, width, ansiDim, secret)
	}
	return lines
}
