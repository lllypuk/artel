package tui

import (
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func formatPercent1(part, base int64) string {
	pct := float64(part) * 100.0 / float64(base)
	return fmt.Sprintf("%.1f%%", pct)
}

// formatAgentTimeShare formats a slice's share of total active ACP turn
// duration (EffortMetric.TotalMS), qualifying incomplete denominators and never
// collapsing unknown durations to 0%.
func formatAgentTimeShare(part, base store.EffortMetric) string {
	baseTurns := base.KnownDurationTurns + base.UnknownDurationTurns
	partTurns := part.KnownDurationTurns + part.UnknownDurationTurns
	if baseTurns == 0 {
		return "— (0 ходов)"
	}
	if partTurns == 0 {
		if base.TotalMS == nil {
			if base.UnknownDurationTurns > 0 {
				return fmt.Sprintf("н/д (база без изв. длит.: 0/%d ход.)", baseTurns)
			}
			return "—"
		}
		if *base.TotalMS <= 0 {
			if base.UnknownDurationTurns > 0 {
				return fmt.Sprintf("н/д (по изв. 0с, база %d/%d ход.; неизв. ход.: %d)", base.KnownDurationTurns, baseTurns, base.UnknownDurationTurns)
			}
			return "— (итого 0с)"
		}
		if base.UnknownDurationTurns > 0 {
			return fmt.Sprintf("0.0%% (0 ход.; база неполн.: %d/%d ход.)", base.KnownDurationTurns, baseTurns)
		}
		return "0.0% (0 ход.)"
	}
	if part.TotalMS == nil {
		if part.UnknownDurationTurns > 0 {
			return fmt.Sprintf("н/д (неизв. длит.: %d ход.)", part.UnknownDurationTurns)
		}
		return "н/д (нет суммы длит.)"
	}
	if base.TotalMS == nil {
		return fmt.Sprintf("н/д (база без изв. длит.: 0/%d ход.)", baseTurns)
	}
	if *base.TotalMS == 0 {
		if base.UnknownDurationTurns > 0 {
			return fmt.Sprintf("н/д (изв. база 0с; неизв. ход.: %d)", base.UnknownDurationTurns)
		}
		return "— (итого 0с)"
	}
	if *part.TotalMS > *base.TotalMS {
		return "н/д (расхождение итога)"
	}
	pct := formatPercent1(*part.TotalMS, *base.TotalMS)
	if part.UnknownDurationTurns > 0 || base.UnknownDurationTurns > 0 {
		return fmt.Sprintf("%s по изв. (неполн.: база %d/%d ход.)", pct, base.KnownDurationTurns, baseTurns)
	}
	return pct
}

// formatAgentTokenShare formats a slice's share of total reported ACP tokens
// (UsageMetrics.TotalTokens), qualifying incomplete denominators and never
// treating missing or overflowed counters as zero.
func formatAgentTokenShare(part, base store.UsageCounter) string {
	if base.Overflow || part.Overflow {
		return "н/д (переполн.)"
	}
	if base.TotalTurns == 0 {
		return "— (0 ходов)"
	}
	if part.TotalTurns == 0 {
		if base.Total == nil {
			if base.MissingTurns > 0 {
				return fmt.Sprintf("н/д (база без данных: 0/%d ход.)", base.TotalTurns)
			}
			return "—"
		}
		if *base.Total <= 0 {
			if base.MissingTurns > 0 {
				return fmt.Sprintf("н/д (по учтённым 0, база %d/%d ход.; без данных: %d)", base.ReportedTurns, base.TotalTurns, base.MissingTurns)
			}
			return "— (итого 0)"
		}
		if base.MissingTurns > 0 {
			return fmt.Sprintf("0.0%% (0 ход.; база неполн.: %d/%d ход.)", base.ReportedTurns, base.TotalTurns)
		}
		return "0.0% (0 ход.)"
	}
	if part.Total == nil {
		if part.ReportedTurns > 0 {
			return "н/д (нет суммы токенов)"
		}
		return fmt.Sprintf("н/д (нет данных: 0/%d ход.)", part.TotalTurns)
	}
	if base.Total == nil {
		return fmt.Sprintf("н/д (нет данных по итогу: 0/%d ход.)", base.TotalTurns)
	}
	if *base.Total == 0 {
		if base.MissingTurns > 0 {
			return fmt.Sprintf("н/д (по учтённым 0; без данных: %d ход.)", base.MissingTurns)
		}
		return "— (итого 0)"
	}
	if *part.Total > *base.Total {
		return "н/д (расхождение итога)"
	}
	pct := formatPercent1(*part.Total, *base.Total)
	if part.MissingTurns > 0 || base.MissingTurns > 0 {
		return fmt.Sprintf("%s от учт. (неполн.: база %d/%d ход.)", pct, base.ReportedTurns, base.TotalTurns)
	}
	return pct
}

func formatEffortTotalDuration(e store.EffortMetric) string {
	totalTurns := e.KnownDurationTurns + e.UnknownDurationTurns
	if totalTurns == 0 {
		return "0с (0 ход.)"
	}
	if e.TotalMS == nil {
		if e.UnknownDurationTurns > 0 {
			return fmt.Sprintf("н/д (неизв.: %d/%d ход.)", e.UnknownDurationTurns, totalTurns)
		}
		return fmt.Sprintf("н/д (нет данных: %d ход.)", totalTurns)
	}
	base := FormatReportDurationMS(e.TotalMS)
	if e.UnknownDurationTurns > 0 {
		return fmt.Sprintf("%s (неполн.: изв. %d/%d ход.)", base, e.KnownDurationTurns, totalTurns)
	}
	return base
}

func formatSubPhaseDuration(ms *int64, known, unknown int) string {
	total := known + unknown
	if total == 0 {
		return "0с (0 ход.)"
	}
	if ms == nil {
		if unknown > 0 {
			return fmt.Sprintf("н/д (неизв.: %d/%d ход.)", unknown, total)
		}
		return fmt.Sprintf("н/д (нет данных: %d ход.)", total)
	}
	base := FormatReportDurationMS(ms)
	if unknown > 0 {
		return fmt.Sprintf("%s (неполн.: %d/%d ход.)", base, known, total)
	}
	return base
}

func formatPromptPhaseDuration(e store.EffortMetric, promptedTurns int) string {
	accounted := e.PromptKnownTurns + e.PromptUnknownTurns
	unknown := e.PromptUnknownTurns
	if promptedTurns > accounted {
		unknown += promptedTurns - accounted
	}
	ms := e.PromptMS
	if e.PromptKnownTurns == 0 && unknown > 0 {
		ms = nil
	}
	return formatSubPhaseDuration(ms, e.PromptKnownTurns, unknown)
}

func formatModelCallsSummary(u store.UsageCounter) string {
	if !u.Overflow && u.TotalTurns > 0 && u.Total == nil {
		return fmt.Sprintf("н/д (0/%d ход.; не равно числу ходов ACP)", u.TotalTurns)
	}
	return formatUsageTokensExact(u)
}

func formatUsageTokenPart(u store.UsageCounter) string {
	if u.Overflow {
		return fmt.Sprintf("переполн. (%d/%d)", u.ReportedTurns, u.TotalTurns)
	}
	if u.TotalTurns == 0 {
		return "—"
	}
	if u.Total == nil {
		return fmt.Sprintf("н/д (0/%d)", u.TotalTurns)
	}
	if u.MissingTurns > 0 {
		return fmt.Sprintf("%d (неполн. %d/%d)", *u.Total, u.ReportedTurns, u.TotalTurns)
	}
	return fmt.Sprintf("%d", *u.Total)
}

func formatReportedCost(cost store.UsageCostSummary, secret string) string {
	if cost.TotalTurns == 0 {
		return "— (0 ходов)"
	}
	if len(cost.ByCurrency) == 0 {
		return fmt.Sprintf("н/д (0/%d ход.)", cost.TotalTurns)
	}
	parts := make([]string, 0, len(cost.ByCurrency))
	for _, c := range cost.ByCurrency {
		curr := SanitizeInline(RedactSecret(c.Currency, secret))
		if curr == "" {
			curr = "CUR"
		}
		if c.Overflow || c.Total == nil {
			parts = append(parts, fmt.Sprintf("%s переполн.", curr))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %.6g", curr, *c.Total))
	}
	joined := strings.Join(parts, ", ")
	if cost.MissingTurns > 0 {
		return fmt.Sprintf("%s (неполн.: %d/%d ход.)", joined, cost.ReportedTurns, cost.TotalTurns)
	}
	return fmt.Sprintf("%s (%d/%d ход.)", joined, cost.ReportedTurns, cost.TotalTurns)
}

func formatReportedCostSummary(cost store.UsageCostSummary, secret string) string {
	if cost.TotalTurns > 0 && len(cost.ByCurrency) == 0 {
		return fmt.Sprintf("н/д (0/%d ход.; адаптер не сообщил, из токенов не выводится)", cost.TotalTurns)
	}
	return formatReportedCost(cost, secret)
}

func formatTurnsBreakdown(r store.ReliabilityMetrics) string {
	text := fmt.Sprintf("%d (с заданием: %d, только подгот.: %d", r.TotalTurns, r.PromptedTurns, r.SetupOnlyAttempts)
	if r.OpenTurns > 0 {
		text += fmt.Sprintf(", откр.: %d", r.OpenTurns)
	}
	return text + ")"
}

func formatTokenBreakdownLine(u store.UsageMetrics, secret string) string {
	text := fmt.Sprintf("Токены: вход %s · выход %s · кеш-чт. %s · кеш-зап. %s",
		formatUsageTokenPart(u.InputTokens),
		formatUsageTokenPart(u.OutputTokens),
		formatUsageTokenPart(u.CachedReadTokens),
		formatUsageTokenPart(u.CachedWriteTokens),
	)
	if u.ThoughtTokens.ReportedTurns > 0 || u.ThoughtTokens.Overflow {
		text += " · рассужд. " + formatUsageTokenPart(u.ThoughtTokens)
	}
	if len(u.Cost.ByCurrency) > 0 {
		text += " · стоим. " + formatReportedCost(u.Cost, secret)
	}
	return text
}

func formatReliabilityRetryLine(r store.ReliabilityMetrics) string {
	text := fmt.Sprintf("Повторы/восст.: автоповт. подгот. %d · автоперепост. %d · восст. владельцем (разблок. ходов) %d · повт. после сбоя %d",
		r.AutomaticSetupRetries,
		r.AutomaticSetupRequeues,
		r.ConfirmedOwnerUnblocks,
		r.FollowUpTurnsAfterFailure,
	)
	var followParts []string
	if r.FollowUpAfterSetupRetry > 0 {
		followParts = append(followParts, fmt.Sprintf("после автоповт.: %d", r.FollowUpAfterSetupRetry))
	}
	if r.FollowUpAfterAutoRequeue > 0 {
		followParts = append(followParts, fmt.Sprintf("после перепост.: %d", r.FollowUpAfterAutoRequeue))
	}
	if r.FollowUpAfterOwnerUnblock > 0 {
		followParts = append(followParts, fmt.Sprintf("после разблок.: %d", r.FollowUpAfterOwnerUnblock))
	}
	if len(followParts) > 0 {
		text += " (" + strings.Join(followParts, ", ") + ")"
	}
	var failParts []string
	if r.BlockedTurns > 0 {
		failParts = append(failParts, fmt.Sprintf("заблок. ход.: %d", r.BlockedTurns))
	}
	if r.FailedStarts > 0 {
		failParts = append(failParts, fmt.Sprintf("неусп. старт: %d", r.FailedStarts))
	}
	if r.Timeouts > 0 {
		failParts = append(failParts, fmt.Sprintf("таймаут: %d", r.Timeouts))
	}
	if r.StalledTurns > 0 {
		failParts = append(failParts, fmt.Sprintf("завис.: %d", r.StalledTurns))
	}
	if r.Interruptions > 0 {
		if r.DaemonRestartInterruptions > 0 {
			failParts = append(failParts, fmt.Sprintf("прерыв.: %d (перезап. демона: %d)", r.Interruptions, r.DaemonRestartInterruptions))
		} else {
			failParts = append(failParts, fmt.Sprintf("прерыв.: %d", r.Interruptions))
		}
	}
	if len(failParts) > 0 {
		text += " · сбои: " + strings.Join(failParts, ", ")
	}
	return text
}

func formatAgentOptAttr(p *string, secret string) string {
	if p == nil {
		return "неизв."
	}
	clean := SanitizeInline(RedactSecret(*p, secret))
	if clean == "" {
		return "неизв."
	}
	return clean
}

func formatAgentGroupIdentity(idx int, key store.AgentGroupKey, secret string) string {
	head := fmt.Sprintf("%d. [%s] адаптер: %s · профиль: %s · модель: %s",
		idx+1,
		agentGroupRoleBadgeRU(key.Role),
		formatAgentOptAttr(key.Adapter, secret),
		formatAgentOptAttr(key.ProfileKey, secret),
		formatAgentOptAttr(key.ConfiguredModel, secret),
	)
	if key.ConfiguredLevelID != nil || key.ConfiguredLevelValue != nil {
		lvlID := formatAgentOptAttr(key.ConfiguredLevelID, secret)
		lvlVal := formatAgentOptAttr(key.ConfiguredLevelValue, secret)
		switch {
		case key.ConfiguredLevelID != nil && key.ConfiguredLevelValue != nil:
			head += fmt.Sprintf(" · уровень: %s=%s", lvlID, lvlVal)
		case key.ConfiguredLevelValue != nil:
			head += " · уровень: " + lvlVal
		default:
			head += " · уровень: " + lvlID
		}
	}
	return head
}

func agentCompareHeaderState(d *AgentCompareDetail) (state, asOf string) {
	if d.Metrics != nil {
		state = d.Metrics.Flow.State
	}
	if state == "" && d.Reviews != nil {
		state = d.Reviews.RequestState
	}
	if state == "" {
		state = d.RequestState
	}
	if d.Agents != nil {
		asOf = d.Agents.Window.AsOf
	}
	if asOf == "" && d.Metrics != nil {
		asOf = d.Metrics.Window.AsOf
	}
	if asOf == "" && d.Reviews != nil {
		asOf = d.Reviews.Window.AsOf
	}
	return state, asOf
}

func appendAgentCompareHeader(d *AgentCompareDetail, width int, secret string) []styledLine {
	state, asOf := agentCompareHeaderState(d)
	hdr := fmt.Sprintf("СРАВНЕНИЕ АГЕНТОВ — Запрос %s", ShortID(d.RequestID))
	if d.ProjectName != "" {
		hdr += " · Проект: " + SanitizeInline(RedactSecret(d.ProjectName, secret))
	}
	if state != "" {
		hdr += " · " + requestStateRU(state)
	}
	if clk := formatSnapshotClock(asOf); clk != "" {
		hdr += " · Снимок: " + clk
	}
	lines := appendIndentedWrapped(nil, " ", hdr, width, ansiBoldCyn, secret)
	if d.RequestGoal != "" {
		goal := SanitizeInline(RedactSecret(d.RequestGoal, secret))
		goalBudget := max(20, width-DisplayWidth(" Цель: "))
		lines = append(lines, styledLine{text: " Цель: " + Truncate(goal, goalBudget)})
	}
	return lines
}

func appendAgentCompareStaleWarning(lines []styledLine, label, errMsg, asOf string, width int, secret string) []styledLine {
	msg := "Не удалось обновить " + label + ": " + errMsg
	if clk := formatSnapshotClock(asOf); clk != "" {
		msg += " (показаны прежние данные от " + clk + ")"
	} else {
		msg += " (показаны прежние данные)"
	}
	return appendIndentedWrapped(lines, " ! ", msg, width, ansiYellow, secret)
}

func appendAgentCompareWarnings(lines []styledLine, d *AgentCompareDetail, width int, secret string) []styledLine {
	if d.finalPending() {
		lines = appendIndentedWrapped(lines, " ! ", "Итоговые данные ещё подтверждаются. Обновить вручную — r.", width, ansiYellow, secret)
	}
	if d.AgentsStale && d.AgentsError != "" {
		asOf := ""
		if d.Agents != nil {
			asOf = d.Agents.Window.AsOf
		}
		lines = appendAgentCompareStaleWarning(lines, "метрики агентов (stats agents)", d.AgentsError, asOf, width, secret)
	}
	if d.MetricsStale && d.MetricsError != "" {
		asOf := ""
		if d.Metrics != nil {
			asOf = d.Metrics.Window.AsOf
		}
		lines = appendAgentCompareStaleWarning(lines, "контекст запроса (stats request)", d.MetricsError, asOf, width, secret)
	}
	if d.ReviewsStale && d.ReviewsError != "" {
		asOf := ""
		if d.Reviews != nil {
			asOf = d.Reviews.Window.AsOf
		}
		lines = appendAgentCompareStaleWarning(lines, "данные revmux (stats reviews)", d.ReviewsError, asOf, width, secret)
	}
	if agentCompareSnapshotsDisagree(d) {
		lines = appendIndentedWrapped(lines, " ! ", "Снимки stats agents и stats request сняты в разные моменты (идёт обновление); доли считаются строго внутри снимка stats agents.", width, ansiYellow, secret)
	}
	return lines
}

func renderAgentCompareBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	if cur.AgentCompare == nil {
		return []styledLine{{text: "  Нет выбранного запроса.", style: ansiDim}}
	}
	d := cur.AgentCompare
	lines := appendAgentCompareHeader(d, width, s.Secret)
	if !d.Loaded && d.Agents == nil {
		lines = append(lines, styledLine{})
		lines = appendIndentedWrapped(lines, "  ", "Загрузка сравнения агентов…", width, ansiYellow, s.Secret)
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	lines = appendAgentCompareWarnings(lines, d, width, s.Secret)
	lines = appendAgentCompareSummarySection(lines, d, width, s.Secret)
	if d.Agents != nil {
		lines = appendAgentCompareRolesSection(lines, d, width, s.Secret)
		lines = appendAgentCompareGroupsSection(lines, d, width, s.Secret)
	}
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func formatRequestElapsedForAgents(d *AgentCompareDetail) string {
	if d.Metrics == nil {
		if d.MetricsError != "" {
			return "н/д (ошибка stats request: " + d.MetricsError + ")"
		}
		return "н/д"
	}
	m := d.Metrics
	elapsed := m.Flow.OpenElapsedMS
	if m.Flow.State == "done" || elapsed == nil {
		elapsed = m.Flow.LeadTimeMS
	}
	out := FormatReportDurationMS(elapsed)
	switch m.Flow.State {
	case "in_progress":
		out += " (выполняется)"
	case "todo":
		out += " (в очереди)"
	case "done":
		out += " (завершён)"
	case "unknown":
		out += " (состояние неизв.)"
	}
	return out
}

func formatRevmuxSeparateLine(d *AgentCompareDetail) (string, string) {
	switch {
	case d.Reviews != nil:
		rev := d.Reviews
		if rev.Revmux.TotalRounds == 0 {
			return "Внешнее ревью revmux (отдельно от ACP, в доли агентов не входит): раундов 0 · длит. — · токены —", ansiDim
		}
		partialRounds := rev.Revmux.ByTelemetryStatus[string(domain.RequestReviewTelemetryPartial)]
		durStr := formatRevmuxDurationExact(rev.Revmux.DurationMS, partialRounds)
		daemonStr := formatRevmuxDurationExact(rev.Revmux.DaemonDurationMS, 0)
		tokStr := formatRevmuxTokensExact(rev.Revmux.Tokens, partialRounds)
		roundInfo := fmt.Sprintf("%d", rev.Revmux.TotalRounds)
		if rev.Revmux.ActiveRounds > 0 {
			roundInfo += fmt.Sprintf(" (акт.: %d)", rev.Revmux.ActiveRounds)
		}
		text := fmt.Sprintf("Внешнее ревью revmux (отдельно от ACP, в доли агентов не входит): раундов %s · длит. revmux %s (демон: %s) · токены revmux %s",
			roundInfo, durStr, daemonStr, tokStr)
		if d.ReviewsStale {
			text += " (прежн.)"
		}
		return text, ansiCyan
	case d.ReviewsError != "":
		return "Внешнее ревью revmux (отдельно от ACP): ошибка загрузки — " + d.ReviewsError, ansiYellow
	default:
		return "Внешнее ревью revmux (отдельно от ACP): загрузка…", ansiYellow
	}
}

func formatCompletenessBasisLine(tot store.AgentTotals) string {
	durTurns := tot.Effort.KnownDurationTurns + tot.Effort.UnknownDurationTurns
	var durPart string
	switch {
	case durTurns == 0:
		durPart = "время: нет ходов ACP"
	case tot.Effort.TotalMS == nil:
		durPart = fmt.Sprintf("время: неизв. (0/%d ход.) — доли времени не рассчитываются", durTurns)
	case tot.Effort.UnknownDurationTurns > 0:
		durPart = fmt.Sprintf("время: неполн. (%d/%d ход., неизв.: %d) — доли только по известным ходам, неизв. ≠ 0",
			tot.Effort.KnownDurationTurns, durTurns, tot.Effort.UnknownDurationTurns)
	default:
		durPart = fmt.Sprintf("время: полн. (%d/%d ход.)", tot.Effort.KnownDurationTurns, durTurns)
	}

	tok := tot.Usage.TotalTokens
	var tokPart string
	switch {
	case tok.Overflow:
		tokPart = fmt.Sprintf("токены: переполн. (%d/%d ход.) — доли токенов не рассчитываются", tok.ReportedTurns, tok.TotalTurns)
	case tok.TotalTurns == 0:
		tokPart = "токены: нет ходов ACP"
	case tok.Total == nil:
		tokPart = fmt.Sprintf("токены: нет данных (0/%d ход.) — доли токенов не рассчитываются", tok.TotalTurns)
	case tok.MissingTurns > 0:
		tokPart = fmt.Sprintf("токены: неполн. (%d/%d ход., без данных: %d) — доли только от учтённых ходов, неизв. ≠ 0",
			tok.ReportedTurns, tok.TotalTurns, tok.MissingTurns)
	default:
		tokPart = fmt.Sprintf("токены: полн. (%d/%d ход.)", tok.ReportedTurns, tok.TotalTurns)
	}

	line := "Полнота и основание долей: " + durPart + " · " + tokPart
	if tot.Effort.OpenTurns > 0 || tot.Reliability.OpenTurns > 0 {
		line += " · есть открытые ходы (доли на момент снимка)"
	}
	return line
}

func appendRequestLevelOwnerContext(lines []styledLine, d *AgentCompareDetail, width int, secret string) []styledLine {
	if d.Metrics == nil {
		return lines
	}
	a := d.Metrics.Autonomy
	reqOwner := fmt.Sprintf("На уровне запроса (не относится к одному профилю): снятий блокировки в канале %d · решений владельца %d (ответов %d, откр. %d) · сообщений владельца %d",
		a.ConfirmedOperationalRecoveries, a.OwnerDecisionsAsked, a.OwnerDecisionsAnswered, a.OwnerDecisionsOpenAtEnd, a.OwnerMessages)
	if a.OtherOwnerContactMessages > 0 {
		reqOwner += fmt.Sprintf(" (прочих: %d)", a.OtherOwnerContactMessages)
	}
	return appendIndentedWrapped(lines, "  ", reqOwner, width, ansiDim, secret)
}

func appendAgentCompareSummarySection(lines []styledLine, d *AgentCompareDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Сводка ресурсов запроса (длительность работы агентов ACP, время запроса и revmux разделены):", width, ansiBoldCyn, secret)

	if d.Agents == nil {
		errText := d.AgentsError
		if errText == "" {
			errText = "метрики агентов недоступны"
		}
		lines = appendIndentedWrapped(lines, "  ! ", "Не удалось загрузить сравнение агентов (stats agents): "+errText, width, ansiRed, secret)
		lines = appendIndentedWrapped(lines, "    ", "Нажмите r для повтора или Esc для возврата в «Время и ревью».", width, ansiDim, secret)
		lines = appendIndentedWrapped(lines, "  ", "Прошедшее время запроса: "+formatRequestElapsedForAgents(d), width, "", secret)
		revText, revStyle := formatRevmuxSeparateLine(d)
		lines = appendIndentedWrapped(lines, "  ", revText, width, revStyle, secret)
		if d.Metrics != nil {
			lines = appendIndentedWrapped(lines, "  ", formatReliabilityRetryLine(d.Metrics.Reliability), width, "", secret)
			lines = appendRequestLevelOwnerContext(lines, d, width, secret)
		}
		return lines
	}

	tot := d.Agents.Totals
	timeLine := fmt.Sprintf("Прошедшее время запроса: %s · Работа агентов ACP (без перекрытий): %s · Сумма ходов ACP (база долей): %s",
		formatRequestElapsedForAgents(d),
		formatEffortWallClock(tot.Effort),
		formatEffortTotalDuration(tot.Effort),
	)
	lines = appendIndentedWrapped(lines, "  ", timeLine, width, "", secret)

	phaseLine := fmt.Sprintf("Фазы ACP: работа с заданием %s · подготовка %s · Ходы ACP: %s · Запросы к модели: %s",
		formatPromptPhaseDuration(tot.Effort, tot.Reliability.PromptedTurns),
		formatSubPhaseDuration(tot.Effort.SetupMS, tot.Effort.SetupKnownTurns, tot.Effort.SetupUnknownTurns),
		formatTurnsBreakdown(tot.Reliability),
		formatModelCallsSummary(tot.Usage.ModelCalls),
	)
	lines = appendIndentedWrapped(lines, "  ", phaseLine, width, "", secret)

	tokLine := fmt.Sprintf("Токены ACP: всего %s · вход %s · выход %s · кеш-чт. %s · кеш-зап. %s",
		formatUsageTokensExact(tot.Usage.TotalTokens),
		formatUsageTokenPart(tot.Usage.InputTokens),
		formatUsageTokenPart(tot.Usage.OutputTokens),
		formatUsageTokenPart(tot.Usage.CachedReadTokens),
		formatUsageTokenPart(tot.Usage.CachedWriteTokens),
	)
	if tot.Usage.ThoughtTokens.ReportedTurns > 0 || tot.Usage.ThoughtTokens.Overflow {
		tokLine += " · рассужд. " + formatUsageTokenPart(tot.Usage.ThoughtTokens)
	}
	lines = appendIndentedWrapped(lines, "  ", tokLine, width, "", secret)

	costLine := "Стоимость ACP: " + formatReportedCostSummary(tot.Usage.Cost, secret)
	lines = appendIndentedWrapped(lines, "  ", costLine, width, ansiDim, secret)

	revText, revStyle := formatRevmuxSeparateLine(d)
	lines = appendIndentedWrapped(lines, "  ", revText, width, revStyle, secret)

	lines = appendIndentedWrapped(lines, "  ", formatCompletenessBasisLine(tot), width, ansiYellow, secret)
	lines = appendIndentedWrapped(lines, "  ", formatReliabilityRetryLine(tot.Reliability), width, "", secret)
	return appendRequestLevelOwnerContext(lines, d, width, secret)
}

func appendAgentCompareRolesSection(lines []styledLine, d *AgentCompareDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Доли по ролям (база: сумма времени ходов ACP и учтённые токены ACP):", width, ansiBoldCyn, secret)

	tot := d.Agents.Totals
	hasActivity := tot.Reliability.TotalTurns > 0 || tot.Effort.OverlappingTurns > 0 || tot.Effort.ClaimedTurns > 0 || tot.Usage.ACPTurns > 0
	if len(d.Agents.Groups) == 0 {
		if !hasActivity {
			return appendIndentedWrapped(lines, "  ", "Активности агентов ACP по запросу пока нет.", width, ansiDim, secret)
		}
		return appendIndentedWrapped(lines, "  ! ", "Разбивка по ролям недоступна: отсутствуют срезы групп при ненулевых итогах.", width, ansiYellow, secret)
	}

	roles := aggregateRolesFromAgents(d)
	for _, r := range roles {
		timeShare := formatAgentTimeShare(r.Effort, tot.Effort)
		tokShare := formatAgentTokenShare(r.Usage.TotalTokens, tot.Usage.TotalTokens)
		timeVal := formatEffortTotalDuration(r.Effort)
		if r.WallClockMS != nil && r.Effort.TotalMS != nil && *r.Effort.TotalMS > *r.WallClockMS {
			timeVal += fmt.Sprintf(", без перекр. %s", FormatReportDurationMS(r.WallClockMS))
		}
		head := fmt.Sprintf("%s — время: %s (%s) · токены: %s (%s)",
			r.Label, timeShare, timeVal, tokShare, formatUsageTokensExact(r.Usage.TotalTokens))
		lines = appendIndentedWrapped(lines, "  • ", head, width, ansiBold, secret)

		turnsLine := fmt.Sprintf("Ходы: %s · задание %s · подгот. %s · запросы к модели: %s",
			formatTurnsBreakdown(r.Reliability),
			formatPromptPhaseDuration(r.Effort, r.Reliability.PromptedTurns),
			formatSubPhaseDuration(r.Effort.SetupMS, r.Effort.SetupKnownTurns, r.Effort.SetupUnknownTurns),
			formatUsageTokensExact(r.Usage.ModelCalls),
		)
		lines = appendIndentedWrapped(lines, "    ", turnsLine, width, "", secret)
		lines = appendIndentedWrapped(lines, "    ", formatTokenBreakdownLine(r.Usage, secret), width, ansiDim, secret)
		lines = appendIndentedWrapped(lines, "    ", formatReliabilityRetryLine(r.Reliability), width, ansiDim, secret)
	}
	return lines
}

func appendAgentCompareGroupsSection(lines []styledLine, d *AgentCompareDetail, width int, secret string) []styledLine {
	groups := d.Agents.Groups
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", fmt.Sprintf("Разбивка по профилям и моделям (срезов: %d):", len(groups)), width, ansiBoldCyn, secret)
	if len(groups) == 0 {
		return appendIndentedWrapped(lines, "  ", "Срезов агентов по профилям и моделям пока нет.", width, ansiDim, secret)
	}
	tot := d.Agents.Totals
	for i, g := range groups {
		lines = appendIndentedWrapped(lines, "  ", formatAgentGroupIdentity(i, g.Key, secret), width, ansiCyan, secret)

		timeShare := formatAgentTimeShare(g.Effort, tot.Effort)
		tokShare := formatAgentTokenShare(g.Usage.TotalTokens, tot.Usage.TotalTokens)
		timeVal := formatEffortTotalDuration(g.Effort)
		if g.Effort.WallClockActiveMS != nil && g.Effort.TotalMS != nil && *g.Effort.TotalMS > *g.Effort.WallClockActiveMS {
			timeVal += fmt.Sprintf(", без перекр. %s", FormatReportDurationMS(g.Effort.WallClockActiveMS))
		}
		shareLine := fmt.Sprintf("Доли: время %s (%s) · токены %s (%s)",
			timeShare, timeVal, tokShare, formatUsageTokensExact(g.Usage.TotalTokens))
		lines = appendIndentedWrapped(lines, "    ", shareLine, width, "", secret)

		turnsLine := fmt.Sprintf("Ходы: %s · задание %s · подгот. %s · запросы к модели: %s",
			formatTurnsBreakdown(g.Reliability),
			formatPromptPhaseDuration(g.Effort, g.Reliability.PromptedTurns),
			formatSubPhaseDuration(g.Effort.SetupMS, g.Effort.SetupKnownTurns, g.Effort.SetupUnknownTurns),
			formatUsageTokensExact(g.Usage.ModelCalls),
		)
		lines = appendIndentedWrapped(lines, "    ", turnsLine, width, "", secret)
		lines = appendIndentedWrapped(lines, "    ", formatTokenBreakdownLine(g.Usage, secret), width, ansiDim, secret)
		lines = appendIndentedWrapped(lines, "    ", formatReliabilityRetryLine(g.Reliability), width, ansiDim, secret)
	}
	return lines
}
