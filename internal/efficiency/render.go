package efficiency

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

var (
	ansiOSC = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiDCS = regexp.MustCompile(`\x1b[P^_X][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiCSI = regexp.MustCompile(`(?:\x1b\[|\x{009b})[0-9;?]*[ -/]*[@-~]`)
	ansiEsc = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

func isStrippedRune(r rune) bool {
	if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
		return true
	}
	switch {
	case r == 0x061c, r == 0xfeff:
		return true
	case r >= 0x200b && r <= 0x200f:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	default:
		return unicode.Is(unicode.Cf, r) && r != 0x200d
	}
}

func sanitizeInline(raw string) string {
	s := strings.ToValidUTF8(raw, "\uFFFD")
	s = ansiOSC.ReplaceAllString(s, "")
	s = ansiDCS.ReplaceAllString(s, "")
	s = ansiCSI.ReplaceAllString(s, "")
	s = ansiEsc.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case isStrippedRune(r):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func escapeMDCell(s string) string {
	return strings.ReplaceAll(sanitizeInline(s), "|", `\|`)
}

// FormatJSON renders the structured AnalysisReport as deterministic indented JSON.
func FormatJSON(report *AnalysisReport) ([]byte, error) {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// FormatText renders a terminal-safe Russian human-readable efficiency report.
func FormatText(report *AnalysisReport) string {
	return renderReport(report, false)
}

// FormatMarkdown renders a GitHub Flavored Markdown Russian efficiency report.
func FormatMarkdown(report *AnalysisReport) string {
	return renderReport(report, true)
}

func renderReport(report *AnalysisReport, md bool) string {
	var b strings.Builder
	writeHeader(&b, report, md)
	writeScopeAndWarnings(&b, report, md)
	writeRequestsSection(&b, report, md)
	writeRolesSection(&b, report, md)
	writeModelsSection(&b, report, md)
	writeModelOutcomesSection(&b, report, md)
	writeStagesAndReviewsSection(&b, report, md)
	writeCohortSection(&b, report, md)
	writeCompletenessSection(&b, report, md)
	writeInsightsSection(&b, report, md)
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func writeSectionHeading(b *strings.Builder, title string, md bool) {
	if md {
		fmt.Fprintf(b, "\n## %s\n\n", sanitizeInline(title))
		return
	}
	fmt.Fprintf(b, "\n=== %s ===\n", sanitizeInline(title))
}

func writeHeader(b *strings.Builder, report *AnalysisReport, md bool) {
	if md {
		fmt.Fprintf(b, "# %s\n\n", sanitizeInline(report.Title))
		fmt.Fprintf(b, "> %s\n", sanitizeInline(report.OfflineBoundary))
		return
	}
	fmt.Fprintf(b, "%s\n%s\n", sanitizeInline(report.Title), sanitizeInline(report.OfflineBoundary))
}

func writeScopeAndWarnings(b *strings.Builder, report *AnalysisReport, md bool) {
	writeSectionHeading(b, "1. Область анализа, периоды и защита от двойного счёта", md)
	for _, note := range report.Notes {
		fmt.Fprintf(b, "- %s\n", sanitizeInline(note))
	}
	sc := report.Scope
	fmt.Fprintf(b, "- Источников: %d (запросов: %d, проектных отчётов: %d, карточек stats task: %d, срезов stats agents: %d, раундов revmux: %d, переходов: %d, сводных строк: %d); источник метрик usage: %s.\n",
		sc.InputCount, sc.RequestCount, sc.ProjectReportCount, sc.CardReportCount, sc.AgentReportCount, sc.ReviewRoundCount, sc.TransitionCount, sc.SummaryRowCount, usageSourceScopeLabel(sc.UsageSourceScope))
	fmt.Fprintf(b, "- Граница счётчиков: %s\n", sanitizeInline(report.Totals.RevmuxTokensNote))
	fmt.Fprintf(b, "- Счётчики токенов (`input`, `output`, `cached_read`, `cached_write`, `thought`, `total`) никогда не складываются повторно друг с другом; `null` (нет данных) и `overflow` не подменяются нулём.\n")
	for _, note := range sc.ScopesNotDoubleCount {
		fmt.Fprintf(b, "- Исключение двойного счёта: %s\n", sanitizeInline(note))
	}
	if len(report.Warnings) > 0 {
		fmt.Fprintln(b, "- Предупреждения по данным:")
		for _, w := range report.Warnings {
			fmt.Fprintf(b, "  - [%s | %s] %s\n", sanitizeInline(w.Code), sanitizeInline(w.Scope), sanitizeInline(w.Message))
		}
	}
	writeStandaloneScopes(b, report)
}

func writeStandaloneScopes(b *strings.Builder, report *AnalysisReport) {
	for _, p := range report.Projects {
		fmt.Fprintf(b, "- Проектный срез (%s, окно %s): ходов ACP=%d, total_tokens=%s, ожидания wall_clock: owner=%s, blocked=%s, combined=%s (пересечение=%s). %s\n",
			sanitizeInline(p.ProjectID), formatWindowShort(&p.Window), p.Usage.ACPTurns, formatCounterShort(p.Usage.TotalTokens),
			formatDurationMS(p.Waits.WallClock.OwnerDecisionWaitMS), formatDurationMS(p.Waits.WallClock.BlockedMS),
			formatDurationMS(p.Waits.WallClock.CombinedHumanWaitMS), formatDurationMS(p.Waits.WallClock.OverlapMS),
			sanitizeInline(p.ScopeNote))
	}
	for _, a := range report.AgentSlices {
		fmt.Fprintf(b, "- Срез stats agents (%s, окно %s): групп=%d, ходов ACP=%d, total_tokens=%s. %s\n",
			sanitizeInline(a.Source), formatWindowShort(&a.Window), len(a.Groups), a.Totals.Usage.ACPTurns,
			formatCounterShort(a.Totals.Usage.TotalTokens), sanitizeInline(a.ScopeNote))
	}
}

func writeRequestsSection(b *strings.Builder, report *AnalysisReport, md bool) {
	if len(report.Requests) == 0 {
		return
	}
	writeSectionHeading(b, "2. Сводка по запросам", md)
	if md {
		writeRequestsMarkdown(b, report)
	} else {
		for _, r := range report.Requests {
			writeRequestTextBlock(b, r)
		}
		writeTotalsTextLine(b, report)
	}
	fmt.Fprintf(b, "\nПримечание: %s\n", sanitizeInline(report.Totals.Derived.RemainderNote))
}

func formatRequestReturnsShort(r RequestAnalysis) string {
	if r.CardReturns == nil {
		return "нет данных"
	}
	if !r.CardReturnsComplete {
		return fmt.Sprintf("наблюдаемо %d (неполн.)", *r.CardReturns)
	}
	return strconv.Itoa(*r.CardReturns)
}

func writeRequestsMarkdown(b *strings.Builder, report *AnalysisReport) {
	fmt.Fprintln(b, "| Запрос | Исход | Раунды revmux | Возвраты | Ходы ACP (коорд./разраб.) | total_tokens | cached_read (% от total) | Разность (total - cached_read) | Доля разраб. (total) | Стоимость |")
	fmt.Fprintln(b, "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |")
	for _, r := range report.Requests {
		roundsStr := formatRequestRoundsShort(r.Reviews)
		returnsStr := formatRequestReturnsShort(r)
		if !r.UsageKnown || r.Usage == nil {
			fmt.Fprintf(b, "| %s | %s | %s | %s | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных |\n",
				escapeMDCell(r.Label), escapeMDCell(r.Outcome), escapeMDCell(roundsStr), escapeMDCell(returnsStr))
			continue
		}
		cachedCell := formatCounterShort(r.Usage.CachedReadTokens)
		if r.Derived.CachedReadShareOfTotal != nil {
			cachedCell = fmt.Sprintf("%s (%.2f%%)", cachedCell, 100**r.Derived.CachedReadShareOfTotal)
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			escapeMDCell(r.Label), escapeMDCell(r.Outcome), escapeMDCell(roundsStr), escapeMDCell(returnsStr),
			escapeMDCell(formatRequestTurnsMD(r)),
			formatCounterShort(r.Usage.TotalTokens), escapeMDCell(cachedCell), formatOptionalInt64(r.Derived.NonCachedReadRemainder),
			formatOptionalPercent(r.DevTokenShare), escapeMDCell(formatCostInline(r.Usage.Cost)))
	}
	writeTotalsMarkdownRow(b, report)
	writeRequestModelsMarkdown(b, report)
}

// writeRequestModelsMarkdown lists the model groups of each request by role,
// so a role that ran several models is visible for that request.
func writeRequestModelsMarkdown(b *strings.Builder, report *AnalysisReport) {
	listed := false
	for _, r := range report.Requests {
		if len(r.Models) > 0 {
			listed = true
			break
		}
	}
	if !listed {
		return
	}
	fmt.Fprintln(b, "\nМодели по ролям в каждом запросе (итоги запроса относятся ко всем его моделям):")
	fmt.Fprintln(b)
	fmt.Fprintln(b, "| Запрос | Роль | Модель · адаптер · профиль · уровень (ходов) | Моделей в роли |")
	fmt.Fprintln(b, "| --- | --- | --- | --- |")
	for _, r := range report.Requests {
		for start := 0; start < len(r.Models); {
			end := start
			for end < len(r.Models) && r.Models[end].Role == r.Models[start].Role {
				end++
			}
			groups := make([]string, 0, end-start)
			for _, m := range r.Models[start:end] {
				groups = append(groups, fmt.Sprintf("%s (%d)", modelLabel(m.ConfiguredModel, m.Adapter, m.ProfileKey, m.ConfiguredLevel), m.ACPTurns))
			}
			fmt.Fprintf(b, "| %s | %s | %s | %s |\n", escapeMDCell(r.Label), roleLabelRU(r.Models[start].Role),
				escapeMDCell(strings.Join(groups, "; ")), requestRoleModelsLabel(len(groups), r.ModelsCoverTurns))
			start = end
		}
	}
}

// requestRoleModelsLabel says how many models a role shows in a request. A
// turn that no group accounts for may have run on a model the export does
// not show, so one group is called one only where the groups cover the turns.
func requestRoleModelsLabel(groups int, coverTurns bool) string {
	several := "несколько: итоги не относятся к одной модели"
	switch {
	case groups > 1 && coverTurns:
		return several
	case groups > 1:
		return several + "; группы покрывают не все ходы запроса"
	case coverTurns:
		return "одна"
	default:
		return "одна наблюдаемая; группы покрывают не все ходы запроса"
	}
}

func writeTotalsMarkdownRow(b *strings.Builder, report *AnalysisReport) {
	tot := report.Totals
	scope := report.Scope.UsageSourceScope
	totRoundsStr := formatTotalRoundsShort(tot.RevmuxRounds, tot.RevmuxRoundsKnown, tot.Requests, tot.RevmuxRoundsComplete)
	totReturnsStr := formatTotalReturnsShort(tot)
	label := formatTotalsMDLabel(tot, scope)
	if !tot.UsageKnown || tot.Usage == nil {
		fmt.Fprintf(b, "| %s | закрыто: %d, блок.: %d | %s | %s | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных |\n",
			escapeMDCell(label), tot.ClosedRequests, tot.BlockedRequests, escapeMDCell(totRoundsStr), escapeMDCell(totReturnsStr))
		return
	}
	totCached := formatCounterShort(tot.Usage.CachedReadTokens)
	if tot.Derived.CachedReadShareOfTotal != nil {
		totCached = fmt.Sprintf("%s (%.2f%%)", totCached, 100**tot.Derived.CachedReadShareOfTotal)
	}
	coord, dev := findRole(report.Roles, "coordinator"), findRole(report.Roles, "developer")
	var coordT, devT *int
	var devShare *float64
	if coord != nil {
		if scope != "requests" || coord.ClaimsKnownRequests == tot.Requests {
			coordT = coord.ACPTurns
		}
	}
	if dev != nil {
		if scope != "requests" || dev.ClaimsKnownRequests == tot.Requests {
			devT = dev.ACPTurns
		}
		devShare = dev.TotalTokensShare
	}
	totTokensCell := formatCounterShort(tot.Usage.TotalTokens)
	if (scope == "requests" && !tot.UsageComplete) || scope == "task_only" {
		totTokensCell = "наблюдаемо " + totTokensCell
	}
	fmt.Fprintf(b, "| %s | закрыто: %d, блок.: %d | %s | %s | %s | %s | %s | %s | %s | %s |\n",
		escapeMDCell(label), tot.ClosedRequests, tot.BlockedRequests, escapeMDCell(totRoundsStr), escapeMDCell(totReturnsStr),
		escapeMDCell(formatTotalTurnsMD(tot, scope, coordT, devT)), escapeMDCell(totTokensCell), escapeMDCell(totCached),
		formatOptionalInt64(tot.Derived.NonCachedReadRemainder), formatOptionalPercent(devShare),
		escapeMDCell(formatCostInline(tot.Usage.Cost)))
}

func writeTotalsTextLine(b *strings.Builder, report *AnalysisReport) {
	tot := report.Totals
	scope := report.Scope.UsageSourceScope
	totRoundsStr := formatTotalRoundsShort(tot.RevmuxRounds, tot.RevmuxRoundsKnown, tot.Requests, tot.RevmuxRoundsComplete)
	totReturnsStr := formatTotalReturnsShort(tot)
	if !tot.UsageKnown || tot.Usage == nil {
		fmt.Fprintf(b, "ИТОГО (%d запросов; закрыто=%d, блокировка=%d): ходов ACP=нет данных, раундов revmux=%s, возвратов=%s, total_tokens=нет данных, cached_read=нет данных, разность=нет данных, стоимость=нет данных.\n",
			tot.Requests, tot.ClosedRequests, tot.BlockedRequests, totRoundsStr, totReturnsStr)
		return
	}
	header := fmt.Sprintf("ИТОГО (%d запросов; закрыто=%d, блокировка=%d)", tot.Requests, tot.ClosedRequests, tot.BlockedRequests)
	totalFieldName := "total_tokens"
	switch {
	case scope == "project_fallback" && tot.Requests > 0:
		header = fmt.Sprintf("ИТОГО (запросов в списке: %d, закрыто=%d, блокировка=%d; usage из stats project отдельно от истории ревью)", tot.Requests, tot.ClosedRequests, tot.BlockedRequests)
	case scope == "agent_slice_fallback" && tot.Requests > 0:
		header = fmt.Sprintf("ИТОГО (запросов в списке: %d, закрыто=%d, блокировка=%d; usage из stats agents отдельно от истории ревью)", tot.Requests, tot.ClosedRequests, tot.BlockedRequests)
	case scope == "task_only":
		header = fmt.Sprintf("ИТОГО (%d запросов; закрыто=%d, блокировка=%d; только stats task — область координатора отсутствует)", tot.Requests, tot.ClosedRequests, tot.BlockedRequests)
		totalFieldName = "наблюдаемо total_tokens"
	case scope == "requests" && !tot.UsageComplete:
		if tot.CoordinatorScopeMissing > 0 {
			header = fmt.Sprintf("ИТОГО (%d запросов; закрыто=%d, блокировка=%d; неполный охват usage: %d/%d запр., %d только stats task)", tot.Requests, tot.ClosedRequests, tot.BlockedRequests, tot.UsageKnownRequests, tot.Requests, tot.CoordinatorScopeMissing)
		} else {
			header = fmt.Sprintf("ИТОГО (%d запросов; закрыто=%d, блокировка=%d; неполный охват usage: %d/%d запр.)", tot.Requests, tot.ClosedRequests, tot.BlockedRequests, tot.UsageKnownRequests, tot.Requests)
		}
		totalFieldName = "наблюдаемо total_tokens"
	}
	fmt.Fprintf(b, "%s: ходов ACP=%s, раундов revmux=%s, возвратов=%s, %s=%s, cached_read=%s (%s), разность=%s, стоимость=%s.\n",
		header, formatTotalTurnsText(tot, scope), totRoundsStr, totReturnsStr, totalFieldName,
		formatCounterShort(tot.Usage.TotalTokens), formatCounterShort(tot.Usage.CachedReadTokens),
		formatOptionalPercent(tot.Derived.CachedReadShareOfTotal), formatOptionalInt64(tot.Derived.NonCachedReadRemainder),
		formatCostInline(tot.Usage.Cost))
}

func formatTotalsMDLabel(tot AggregateTotals, scope string) string {
	switch {
	case scope == "project_fallback" && tot.Requests > 0:
		return fmt.Sprintf("**Итого (%d запр.; usage: stats project)**", tot.Requests)
	case scope == "agent_slice_fallback" && tot.Requests > 0:
		return fmt.Sprintf("**Итого (%d запр.; usage: stats agents)**", tot.Requests)
	case scope == "task_only":
		return fmt.Sprintf("**Итого (%d; только stats task)**", tot.Requests)
	case scope == "requests" && !tot.UsageComplete:
		return fmt.Sprintf("**Итого (%d; usage %d/%d запр.)**", tot.Requests, tot.UsageKnownRequests, tot.Requests)
	default:
		return fmt.Sprintf("**Итого (%d)**", tot.Requests)
	}
}

func formatRequestTurnsMD(r RequestAnalysis) string {
	if !r.UsageKnown || r.Usage == nil {
		return "нет данных"
	}
	if r.Coordinator.ACPTurns == nil {
		return fmt.Sprintf("наблюдаемо %d (нет данных / %s)", r.Usage.ACPTurns, formatOptionalInt(r.Developer.ACPTurns))
	}
	return fmt.Sprintf("%d (%s / %s)", r.Usage.ACPTurns, formatOptionalInt(r.Coordinator.ACPTurns), formatOptionalInt(r.Developer.ACPTurns))
}

func formatRequestTurnsText(r RequestAnalysis) string {
	if !r.UsageKnown || r.Usage == nil {
		return "нет данных (коорд.=нет данных, разраб.=нет данных)"
	}
	if r.Coordinator.ACPTurns == nil {
		return fmt.Sprintf("наблюдаемо %d (коорд.=нет данных, разраб.=%s)", r.Usage.ACPTurns, formatOptionalInt(r.Developer.ACPTurns))
	}
	return fmt.Sprintf("%d (коорд.=%s, разраб.=%s)", r.Usage.ACPTurns, formatOptionalInt(r.Coordinator.ACPTurns), formatOptionalInt(r.Developer.ACPTurns))
}

func formatTotalTurnsText(tot AggregateTotals, scope string) string {
	if !tot.UsageKnown || tot.Usage == nil {
		return "нет данных"
	}
	switch {
	case scope == "project_fallback" && tot.Requests > 0:
		return fmt.Sprintf("%d (stats project)", tot.Usage.ACPTurns)
	case scope == "agent_slice_fallback" && tot.Requests > 0:
		return fmt.Sprintf("%d (stats agents)", tot.Usage.ACPTurns)
	case scope == "task_only":
		return fmt.Sprintf("наблюдаемо %d (только разраб., %d/%d запр.)", tot.Usage.ACPTurns, tot.UsageKnownRequests, tot.Requests)
	case scope == "requests" && !tot.UsageComplete:
		if tot.CoordinatorScopeMissing > 0 {
			return fmt.Sprintf("наблюдаемо %d (%d/%d запр.; без коорд. у %d)", tot.Usage.ACPTurns, tot.UsageKnownRequests, tot.Requests, tot.CoordinatorScopeMissing)
		}
		return fmt.Sprintf("наблюдаемо %d (%d/%d запр.)", tot.Usage.ACPTurns, tot.UsageKnownRequests, tot.Requests)
	default:
		return strconv.Itoa(tot.Usage.ACPTurns)
	}
}

func formatTotalTurnsMD(tot AggregateTotals, scope string, coordT, devT *int) string {
	if !tot.UsageKnown || tot.Usage == nil {
		return "нет данных"
	}
	if scope != "task_only" && (coordT == nil || devT == nil || *coordT+*devT != tot.Usage.ACPTurns) {
		coordT, devT = nil, nil
	}
	cStr, dStr := formatOptionalInt(coordT), formatOptionalInt(devT)
	switch {
	case scope == "project_fallback" && tot.Requests > 0:
		return fmt.Sprintf("%d (%s / %s; stats project)", tot.Usage.ACPTurns, cStr, dStr)
	case scope == "agent_slice_fallback" && tot.Requests > 0:
		return fmt.Sprintf("%d (%s / %s; stats agents)", tot.Usage.ACPTurns, cStr, dStr)
	case scope == "task_only":
		return fmt.Sprintf("наблюдаемо %d (нет данных / %s; только stats task)", tot.Usage.ACPTurns, dStr)
	case scope == "requests" && !tot.UsageComplete:
		return fmt.Sprintf("наблюдаемо %d (%s / %s; %d/%d запр.)", tot.Usage.ACPTurns, cStr, dStr, tot.UsageKnownRequests, tot.Requests)
	default:
		return fmt.Sprintf("%d (%s / %s)", tot.Usage.ACPTurns, cStr, dStr)
	}
}

func formatTotalReturnsShort(tot AggregateTotals) string {
	if tot.CardReturns == nil {
		return "нет данных"
	}
	if !tot.CardReturnsComplete && tot.Requests > 0 {
		if tot.CardReturnsIncomplete > 0 && tot.CardReturnsKnown == tot.Requests {
			return fmt.Sprintf("наблюдаемо %d (неполн., stats task)", *tot.CardReturns)
		}
		return fmt.Sprintf("наблюдаемо %d (%d/%d запр.)", *tot.CardReturns, tot.CardReturnsKnown, tot.Requests)
	}
	return strconv.Itoa(*tot.CardReturns)
}

func formatRequestRoundsShort(rv RequestReviewView) string {
	if !rv.RoundsKnown || rv.RoundsRecorded == nil {
		return "нет данных"
	}
	if !rv.RoundsComplete {
		return fmt.Sprintf("наблюдаемо %d (неполн.)", *rv.RoundsRecorded)
	}
	return strconv.Itoa(*rv.RoundsRecorded)
}

func formatTotalRoundsShort(total *int, known, totalReqs int, complete bool) string {
	if known == 0 || total == nil {
		return "нет данных"
	}
	if !complete {
		if totalReqs > 0 && known < totalReqs {
			return fmt.Sprintf("наблюдаемо %d (%d/%d запр., неполн.)", *total, known, totalReqs)
		}
		return fmt.Sprintf("наблюдаемо %d (неполн.)", *total)
	}
	return strconv.Itoa(*total)
}

func writeRequestTextBlock(b *strings.Builder, r RequestAnalysis) {
	roundsStr := formatRequestRoundsShort(r.Reviews)
	if r.Reviews.RoundsKnown && r.Reviews.TotalExecDurationMS != nil {
		roundsStr += fmt.Sprintf(" (выполнение %s)", formatOptionalDurationMS(r.Reviews.TotalExecDurationMS))
	}
	fmt.Fprintf(b, "- %s [%s | %s]: ходы ACP=%s, раунды revmux=%s, возвраты=%s\n",
		sanitizeInline(r.Label), sanitizeInline(r.Outcome), sanitizeInline(r.SourceKind),
		formatRequestTurnsText(r), roundsStr, formatRequestReturnsShort(r))
	if !r.UsageKnown || r.Usage == nil {
		fmt.Fprintln(b, "  токены: нет данных (отчёт stats request отсутствует)")
		fmt.Fprintln(b, "  роли: коорд.=нет данных | разраб.=нет данных")
		if r.TransitionsIncomplete {
			fmt.Fprintf(b, "  переходы: наблюдаемо %d (возвратов по переходам: %d; история переходов неполная: разрыв цепочки версий или next_after>0)\n", r.TransitionCount, r.ReturnTransitions)
		}
		return
	}
	fmt.Fprintf(b, "  токены: total=%s, cached_read=%s (%s), разность=%s, input=%s, output=%s, cached_write=%s, thought=%s, model_calls=%s, стоимость=%s\n",
		formatCounterShort(r.Usage.TotalTokens), formatCounterShort(r.Usage.CachedReadTokens),
		formatOptionalPercent(r.Derived.CachedReadShareOfTotal), formatOptionalInt64(r.Derived.NonCachedReadRemainder),
		formatCounterShort(r.Usage.InputTokens), formatCounterShort(r.Usage.OutputTokens),
		formatCounterShort(r.Usage.CachedWriteTokens), formatCounterShort(r.Usage.ThoughtTokens),
		formatCounterShort(r.Usage.ModelCalls), formatCostInline(r.Usage.Cost))
	coordRoleText := "нет данных"
	if r.Coordinator.UsageKnown && r.Coordinator.Usage != nil {
		coordRoleText = fmt.Sprintf("%s (%s/ход)", formatCounterShort(r.Coordinator.Usage.TotalTokens), formatOptionalFloat(r.Coordinator.Derived.AvgTotalTokensPerTurn, 0))
	}
	devRoleText := "нет данных"
	if r.Developer.UsageKnown && r.Developer.Usage != nil {
		devRoleText = fmt.Sprintf("%s (%s/ход, доля %s)", formatCounterShort(r.Developer.Usage.TotalTokens), formatOptionalFloat(r.Developer.Derived.AvgTotalTokensPerTurn, 0), formatOptionalPercent(r.DevTokenShare))
	}
	fmt.Fprintf(b, "  роли: коорд.=%s | разраб.=%s\n", coordRoleText, devRoleText)
	if line := formatRequestModelsText(r); line != "" {
		fmt.Fprintf(b, "  модели: %s\n", line)
	}
	// A result the reports left out reads «нет данных» for this request
	// wherever its models are compared; say so where the request is described.
	// Only a request report can leave these fields out: cards and summaries
	// never had them.
	if r.SourceKind == "stats_request" {
		if missing := unexportedResults(r); missing != "" {
			fmt.Fprintf(b, "  не выгружено: %s\n", missing)
		}
	}
	if r.Effort != nil || r.Waits != nil {
		fmt.Fprintf(b, "  время: lead_time=%s, активная работа(effort)=%s (коорд.=%s, разраб.=%s), ожидания людей=%s (owner=%s, blocked=%s, пересечение=%s)\n",
			formatOptionalDurationMS(r.LeadTimeMS), formatEffortPtr(r.Effort),
			formatEffortSide(r.Effort, true), formatEffortSide(r.Effort, false),
			formatWaitCombined(r.Waits), formatWaitField(r.Waits, "owner"), formatWaitField(r.Waits, "blocked"), formatWaitField(r.Waits, "overlap"))
	}
	if r.ReworkAttribution.ReworkWindowSliceUsage != nil {
		rw := r.ReworkAttribution.ReworkWindowSliceUsage
		fmt.Fprintf(b, "  оценка окна после раунда 1 (может включать и иные ходы): ходы=%d, total_tokens=%s, cached_read=%s, стоимость=%s\n",
			rw.ACPTurns, formatCounterShort(rw.TotalTokens), formatCounterShort(rw.CachedReadTokens), formatCostInline(rw.Cost))
	}
	if r.TransitionsIncomplete {
		fmt.Fprintf(b, "  переходы: наблюдаемо %d (возвратов по переходам: %d; история переходов неполная: разрыв цепочки версий или next_after>0)\n", r.TransitionCount, r.ReturnTransitions)
	}
}

func writeRolesScopeNote(b *strings.Builder, report *AnalysisReport, md bool) {
	note := ""
	switch {
	case report.Scope.UsageSourceScope == "task_only":
		note = "Примечание: переданы только отчёты stats task (уровень карточек разработчика); область координатора отсутствует, доли ролей не рассчитываются."
	case report.Scope.UsageSourceScope == "requests" && report.Totals.CoordinatorScopeMissing > 0:
		note = fmt.Sprintf("Примечание: для %d из %d запросов переданы только отчёты stats task без области координатора; вклад координатора неполный, доли ролей не рассчитываются.", report.Totals.CoordinatorScopeMissing, report.Totals.Requests)
	case report.Scope.UsageSourceScope == "requests" && !report.Totals.UsageComplete && report.Totals.Requests > 0:
		note = fmt.Sprintf("Примечание: вклад ролей рассчитан только по наблюдаемым запросам с метриками usage (%d из %d запросов).", report.Totals.UsageKnownRequests, report.Totals.Requests)
	case report.Scope.UsageSourceScope == "project_fallback" && report.Totals.Requests > 0:
		note = "Примечание: вклад ролей взят из проектного среза stats project (отдельно от истории ревью)."
	case report.Scope.UsageSourceScope == "agent_slice_fallback" && report.Totals.Requests > 0:
		note = "Примечание: вклад ролей взят из одиночного среза stats agents (отдельно от истории ревью)."
	}
	if coverage := roleCoverageNote(report); coverage != "" {
		note = strings.TrimSpace(note + " " + coverage)
	}
	if note != "" {
		fmt.Fprintln(b, note)
		if md {
			fmt.Fprintln(b)
		}
	}
}

func writeRolesSection(b *strings.Builder, report *AnalysisReport, md bool) {
	writeSectionHeading(b, "3. Вклад ролей (координатор vs разработчик)", md)
	if report.Totals.UnaggregatedReason != "" {
		fmt.Fprintf(b, "%s\n", sanitizeInline(report.Totals.UnaggregatedReason))
		return
	}
	if len(report.Roles) == 0 {
		fmt.Fprintln(b, "Нет данных о вкладе ролей (в переданных файлах отсутствуют отчёты artelctl stats / сводки запросов).")
		return
	}
	writeRolesScopeNote(b, report, md)
	if md {
		fmt.Fprintln(b, "| Роль | Ходы ACP (доля) | model_calls | input | output | cached_read (% от total) | cached_write | thought | total_tokens (доля) | Разность (total - cached_read) | Среднее total/ход | Стоимость |")
		fmt.Fprintln(b, "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |")
		for _, r := range report.Roles {
			if !r.UsageKnown || r.Usage == nil {
				fmt.Fprintf(b, "| %s | %s | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных |\n", roleLabelRU(r.Role), formatRoleClaims(r, report.Totals.Requests))
				continue
			}
			cachedCell := formatCounterShort(r.Usage.CachedReadTokens)
			if r.Derived.CachedReadShareOfTotal != nil {
				cachedCell = fmt.Sprintf("%s (%.2f%%)", cachedCell, 100**r.Derived.CachedReadShareOfTotal)
			}
			turnsCell := fmt.Sprintf("%s (%s)", formatRoleClaims(r, report.Totals.Requests), formatOptionalPercent(r.TurnShare))
			if !r.UsageComplete && report.Totals.Requests > 0 && r.UsageKnownRequests > 0 {
				turnsCell = fmt.Sprintf("%s (ходов с расходом — %d, %d/%d запр.)", formatRoleClaims(r, report.Totals.Requests), r.Usage.ACPTurns, r.UsageKnownRequests, report.Totals.Requests)
			}
			fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s (%s) | %s | %s | %s |\n",
				roleLabelRU(r.Role), escapeMDCell(turnsCell),
				formatCounterShort(r.Usage.ModelCalls), formatCounterShort(r.Usage.InputTokens),
				formatCounterShort(r.Usage.OutputTokens), cachedCell,
				formatCounterShort(r.Usage.CachedWriteTokens), formatCounterShort(r.Usage.ThoughtTokens),
				formatCounterShort(r.Usage.TotalTokens), formatOptionalPercent(r.TotalTokensShare),
				formatOptionalInt64(r.Derived.NonCachedReadRemainder),
				formatOptionalFloat(r.Derived.AvgTotalTokensPerTurn, 0), escapeMDCell(formatCostInline(r.Usage.Cost)))
		}
		return
	}
	for _, r := range report.Roles {
		if !r.UsageKnown || r.Usage == nil {
			note := sanitizeInline(r.Note)
			if note == "" {
				note = "нет полной разбивки расхода по ролям"
			}
			fmt.Fprintf(b, "- %s: ходы=%s, расход неизвестен (%s)\n", roleLabelRU(r.Role), formatRoleClaims(r, report.Totals.Requests), note)
			continue
		}
		roleHeader := roleLabelRU(r.Role)
		if !r.UsageComplete && report.Totals.Requests > 0 && r.UsageKnownRequests > 0 {
			roleHeader = fmt.Sprintf("%s (ходов с расходом — %d, %d/%d запр.)", roleHeader, r.Usage.ACPTurns, r.UsageKnownRequests, report.Totals.Requests)
		}
		fmt.Fprintf(b, "- %s: ходы=%s (%s), total_tokens=%s (доля %s, среднее %s/ход), cached_read=%s (%s), разность=%s, input=%s, output=%s, cached_write=%s, thought=%s, model_calls=%s, стоимость=%s",
			roleHeader, formatRoleClaims(r, report.Totals.Requests), formatOptionalPercent(r.TurnShare),
			formatCounterShort(r.Usage.TotalTokens), formatOptionalPercent(r.TotalTokensShare),
			formatOptionalFloat(r.Derived.AvgTotalTokensPerTurn, 0), formatCounterShort(r.Usage.CachedReadTokens),
			formatOptionalPercent(r.Derived.CachedReadShareOfTotal), formatOptionalInt64(r.Derived.NonCachedReadRemainder),
			formatCounterShort(r.Usage.InputTokens), formatCounterShort(r.Usage.OutputTokens),
			formatCounterShort(r.Usage.CachedWriteTokens), formatCounterShort(r.Usage.ThoughtTokens),
			formatCounterShort(r.Usage.ModelCalls), formatCostInline(r.Usage.Cost))
		if r.Effort != nil {
			fmt.Fprintf(b, ", effort=%s (setup=%s, prompt=%s)", formatOptionalDurationMS(r.Effort.TotalMS), formatOptionalDurationMS(r.Effort.SetupMS), formatOptionalDurationMS(r.Effort.PromptMS))
		}
		if r.Reliability != nil {
			fmt.Fprintf(b, ", reliability: setup_only=%d, prompted=%d, auto_setup_retries=%d, blocked=%d, follow_up_after_failure=%d",
				r.Reliability.SetupOnlyAttempts, r.Reliability.PromptedTurns, r.Reliability.AutomaticSetupRetries,
				r.Reliability.BlockedTurns, r.Reliability.FollowUpTurnsAfterFailure)
		}
		fmt.Fprintln(b)
	}
}

func writeModelsSection(b *strings.Builder, report *AnalysisReport, md bool) {
	writeSectionHeading(b, "4. Вклад моделей, адаптеров и профилей", md)
	fmt.Fprintf(b, "%s\n", sanitizeInline(report.ModelsNote))
	if len(report.Models) == 0 {
		return
	}
	if md {
		fmt.Fprintln(b)
		fmt.Fprintln(b, "| Роль | Адаптер | Модель | Уровень | Ходы ACP (setup_only / prompted) | model_calls | total_tokens | cached_read (% от total) | Активное время | Стоимость |")
		fmt.Fprintln(b, "| --- | --- | --- | --- | ---: | ---: | ---: | ---: | ---: | --- |")
		for _, m := range report.Models {
			cachedCell := formatCounterShort(m.Usage.CachedReadTokens)
			if m.Derived.CachedReadShareOfTotal != nil {
				cachedCell = fmt.Sprintf("%s (%.2f%%)", cachedCell, 100**m.Derived.CachedReadShareOfTotal)
			}
			fmt.Fprintf(b, "| %s | %s | %s | %s | %d (%d / %d) | %s | %s | %s | %s | %s |\n",
				roleLabelRU(m.Role), escapeMDCell(m.Adapter), escapeMDCell(m.ConfiguredModel), escapeMDCell(m.ConfiguredLevel),
				m.Usage.ACPTurns, m.Reliability.SetupOnlyAttempts, m.Reliability.PromptedTurns,
				formatCounterShort(m.Usage.ModelCalls), formatCounterShort(m.Usage.TotalTokens), cachedCell,
				escapeMDCell(formatEffortDuration(m.Effort)), escapeMDCell(formatCostInline(m.Usage.Cost)))
		}
		return
	}
	for _, m := range report.Models {
		fmt.Fprintf(b, "- %s | adapter=%s | model=%s (%s) | profile=%s: ходы=%d (setup_only=%d, prompted=%d), model_calls=%s, total=%s, cached_read=%s (%s), effort=%s, стоимость=%s\n",
			roleLabelRU(m.Role), sanitizeInline(m.Adapter), sanitizeInline(m.ConfiguredModel), sanitizeInline(m.ConfiguredLevel),
			sanitizeInline(m.ProfileKey), m.Usage.ACPTurns, m.Reliability.SetupOnlyAttempts, m.Reliability.PromptedTurns,
			formatCounterShort(m.Usage.ModelCalls), formatCounterShort(m.Usage.TotalTokens),
			formatCounterShort(m.Usage.CachedReadTokens), formatOptionalPercent(m.Derived.CachedReadShareOfTotal),
			sanitizeInline(formatEffortDuration(m.Effort)), formatCostInline(m.Usage.Cost))
	}
}

const modelOutcomesIntro = "Сравнение проводится только внутри роли и не является рейтингом. Число без пометки известно по всем ходам группы; «неполн. k/n» — счётчик передан на k из n ходов; «покр. неизв.» — число ходов, сообщивших значение, неизвестно; «нет данных» — счётчик не передан ни на одном ходу, это не ноль. total_tokens адаптер передаёт как есть, и его состав различается у адаптеров: чтение и запись кеша показаны отдельно и к total не прибавляются. Разность total − cached_read (derived.non_cached_read_remainder) — арифметическая разность двух сохранённых счётчиков, а не некешированный ввод и не стоимость. Стоимость приведена только там, где адаптер её передал, по каждой валюте отдельно."

const modelOutcomesCaveat = "Исходы относятся к запросу целиком. Они показаны для каждой группы, которая работала в запросе, и не делятся между моделями и ролями, поэтому суммы нескольких групп одной роли пересекаются. Отсутствие записей о помощи владельца не доказывает отсутствие участия человека."

type modelRoleScope struct {
	requests, shared, uncovered, groups int
}

// modelRoleScopes counts per role the requests where the role ran, the ones
// where it ran several model groups, the ones whose groups do not account
// for every turn, and the groups of the dataset.
func modelRoleScopes(report *AnalysisReport) map[string]modelRoleScope {
	scopes := make(map[string]modelRoleScope)
	for _, r := range report.Requests {
		seen := make(map[string]bool, len(r.Models))
		for _, m := range r.Models {
			sc := scopes[m.Role]
			if !seen[m.Role] {
				seen[m.Role] = true
				sc.requests++
				if m.SharedRole {
					sc.shared++
				}
				if !r.ModelsCoverTurns {
					sc.uncovered++
				}
			}
			scopes[m.Role] = sc
		}
	}
	for _, m := range report.Models {
		sc := scopes[m.Role]
		sc.groups++
		scopes[m.Role] = sc
	}
	return scopes
}

// modelOutcomeRoles lists the roles in the order the sorted models introduce them.
func modelOutcomeRoles(models []ModelBreakdown) []string {
	var roles []string
	seen := make(map[string]bool)
	for _, m := range models {
		if !seen[m.Role] {
			seen[m.Role] = true
			roles = append(roles, m.Role)
		}
	}
	return roles
}

func modelLabel(model, adapter, profile, level string) string {
	return strings.Join([]string{model, adapter, profile, level}, " · ")
}

func formatModelRoleHeader(role string, sc modelRoleScope) string {
	requests := "нет данных"
	if sc.requests > 0 {
		requests = strconv.Itoa(sc.requests)
		if sc.shared > 0 {
			requests += fmt.Sprintf(", из них с несколькими моделями в роли: %d", sc.shared)
		}
		if sc.uncovered > 0 {
			requests += fmt.Sprintf(", с неполным покрытием ходов группами: %d", sc.uncovered)
		}
	}
	return fmt.Sprintf("Роль: %s — запросов: %s, групп: %d", roleLabelRU(role), requests, sc.groups)
}

// formatModelRequestCount states the unique requests of a group and why their
// results may belong to more than this model.
func formatModelRequestCount(ro ModelRequestOutcomes) string {
	if !ro.Known {
		return "нет данных"
	}
	var notes []string
	if ro.SharedRoleRequests > 0 {
		notes = append(notes, fmt.Sprintf("в %d — с другой моделью роли", ro.SharedRoleRequests))
	}
	if ro.IncompleteCoverageRequests > 0 {
		notes = append(notes, fmt.Sprintf("в %d — группы не покрывают все ходы", ro.IncompleteCoverageRequests))
	}
	if len(notes) == 0 {
		return strconv.Itoa(ro.Count)
	}
	return fmt.Sprintf("%d (%s)", ro.Count, strings.Join(notes, ", "))
}

// formatKnownSuffix marks a result that was exported for only some requests.
func formatKnownSuffix(known, count int) string {
	if known >= count {
		return ""
	}
	return fmt.Sprintf(" (известно по %d из %d запр.)", known, count)
}

func formatModelStateCounts(ro ModelRequestOutcomes) string {
	if ro.StateKnownRequests == 0 {
		return "нет данных"
	}
	return fmt.Sprintf("закрыт: %d, блокировка: %d, прочие: %d%s",
		ro.ClosedRequests, ro.BlockedRequests, ro.OtherRequests, formatKnownSuffix(ro.StateKnownRequests, ro.Count))
}

func formatFirstRoundCounts(ro ModelRequestOutcomes) string {
	c := ro.FirstRound
	if c.Passed+c.NotPassed+c.NoVerdict+c.Running+c.None == 0 {
		return "нет данных"
	}
	parts := []string{
		fmt.Sprintf("прошло: %d", c.Passed),
		fmt.Sprintf("не прошло: %d", c.NotPassed),
	}
	if c.NoVerdict > 0 {
		parts = append(parts, fmt.Sprintf("без вердикта (деградация, сбой или прерывание ревью): %d", c.NoVerdict))
	}
	if c.Running > 0 {
		parts = append(parts, fmt.Sprintf("ещё идёт: %d", c.Running))
	}
	if c.None > 0 {
		parts = append(parts, fmt.Sprintf("без раундов ревью: %d", c.None))
	}
	return strings.Join(append(parts, fmt.Sprintf("нет данных: %d", c.Unknown)), ", ")
}

func formatOutcomeTotal(t OutcomeTotal, count int) string {
	if t.KnownRequests == 0 || t.Total == nil {
		return "нет данных"
	}
	s := strconv.Itoa(*t.Total)
	switch {
	case t.KnownRequests < count:
		s += fmt.Sprintf(" (по %d из %d запр.)", t.KnownRequests, count)
	case !t.Complete:
		s += " (неполн.)"
	}
	return s
}

func formatOwnerHelpOutcome(o OwnerHelpOutcome, count int) string {
	if o.KnownRequests == 0 {
		return "нет данных"
	}
	return fmt.Sprintf("в %d из %d запр. (решения владельца: %d, сообщения владельца: %d)%s",
		o.HelpedRequests, o.KnownRequests, o.DecisionsAnswered, o.OwnerMessages, formatKnownSuffix(o.KnownRequests, count))
}

// formatBlocksFailures separates the blocks and failures of the touched
// requests from those of the turns of this group alone. Each part is shown
// on its own evidence: the counters of the group's own turns do not depend on
// what the request reports carried, and the other way round.
func formatBlocksFailures(m ModelBreakdown) string {
	if !m.Requests.Known {
		return "нет данных"
	}
	bf := m.Requests.BlocksFailures
	request := ""
	if bf.KnownRequests > 0 {
		request = fmt.Sprintf("запросов с блокировками: %d, со сбоями: %d%s", bf.BlockedRequests, bf.FailedRequests, formatKnownSuffix(bf.KnownRequests, m.Requests.Count))
		if bf.IncompleteRequests > 0 {
			request += fmt.Sprintf(" (в %d запр. исходы части ходов неизвестны)", bf.IncompleteRequests)
		}
		request += fmt.Sprintf("; ходов всех ролей этих запросов: блокировки: %d, сбои: %d", bf.BlockedTurns, bf.FailedTurns)
	}
	own := ""
	if m.ReliabilityExported {
		own = fmt.Sprintf("собственных ходов группы: блокировки: %d, сбои: %d", m.Reliability.BlockedTurns, failedTurns(m.Reliability))
		if m.Reliability.OutcomesIncomplete {
			own += " (исходы части ходов неизвестны)"
		}
	}
	switch {
	case request == "" && own == "":
		return "нет данных"
	case request == "":
		return "запросов с блокировками: нет данных; " + own
	case own == "":
		return request + "; собственных ходов группы: нет данных"
	default:
		return request + "; " + own
	}
}

func formatModelOutcomeAttribution(ro ModelRequestOutcomes) string {
	switch ro.Attribution {
	case ModelOutcomesExclusive:
		return "по одной модели на роль в каждом запросе"
	case ModelOutcomesSharedRole:
		return "в каждом запросе роль работала с несколькими моделями: итоги не относятся к одной модели"
	case ModelOutcomesIncomplete:
		return fmt.Sprintf("единственность модели не доказана: %s; итоги не относятся к одной модели", attributionReasons(ro))
	case ModelOutcomesMixed:
		return fmt.Sprintf("%s: итоги этих запросов не относятся к одной модели", attributionReasons(ro))
	default:
		return "нет данных"
	}
}

// attributionReasons lists, over the linked requests, the two observations
// that keep their results from belonging to this model alone.
func attributionReasons(ro ModelRequestOutcomes) string {
	var reasons []string
	if ro.SharedRoleRequests > 0 {
		reasons = append(reasons, fmt.Sprintf("в %d из %d запр. роль работала с несколькими моделями", ro.SharedRoleRequests, ro.Count))
	}
	if ro.IncompleteCoverageRequests > 0 {
		reasons = append(reasons, fmt.Sprintf("в %d из %d запр. группы агентов не покрывают все ходы", ro.IncompleteCoverageRequests, ro.Count))
	}
	return strings.Join(reasons, ", ")
}

// formatTotalComposition words the numeric comparison of total_tokens with
// the separately reported counters. It states what the saved numbers show and
// leaves open how the adapter defines its counters.
func formatTotalComposition(m ModelBreakdown) string {
	counters, ok := reportedTotalCounters(m.Usage)
	if !ok {
		return "не проверено: total или отдельные счётчики известны не по всем ходам либо переполнены"
	}
	if len(counters) == 0 {
		return "не с чем сравнить: отдельные счётчики токенов не переданы"
	}
	labels := make([]string, 0, len(counters))
	for _, c := range counters {
		labels = append(labels, c.label)
	}
	list := strings.Join(labels, ", ")
	switch m.TotalComposition {
	case TotalCompositionEqual:
		return fmt.Sprintf("total численно равен сумме переданных счётчиков (%s); это наблюдение над сохранёнными числами, а не описание состава total у адаптера", list)
	case TotalCompositionAbove:
		return fmt.Sprintf("total численно больше суммы переданных счётчиков (%s): чем образована остальная часть, из выгрузки не видно", list)
	case TotalCompositionBelow:
		return fmt.Sprintf("сумма переданных счётчиков (%s) численно больше total: счётчики могут пересекаться, складывать их нельзя", list)
	default:
		return "не проверено: сумма счётчиков выходит за пределы диапазона"
	}
}

// formatEffortDuration renders the summed duration of turns and marks it
// where it is known for only some of them: with the count of turns where the
// merges kept both counts, otherwise as a fact without a denominator.
func formatEffortDuration(e EffortMetric) string {
	s := formatOptionalDurationMS(e.TotalMS)
	if e.TotalMS == nil {
		return s
	}
	known, unknown := intPtrVal(e.KnownDurationTurns), intPtrVal(e.UnknownDurationTurns)
	switch {
	case unknown > 0 && e.KnownDurationTurns != nil:
		s += fmt.Sprintf(" (известно для %d из %d ходов)", known, known+unknown)
	case e.DurationIncomplete || unknown > 0:
		// The counts were cleared by a merge, or a report stated
		// milliseconds without them: the fact stays, no share is derived.
		s += " (известно не для всех ходов)"
	}
	return s
}

// formatModelActiveTime adds the overlap-free duration only where it is known:
// it is not derived when a group spans several requests.
func formatModelActiveTime(e EffortMetric) string {
	s := formatEffortDuration(e)
	if e.TotalMS != nil && e.WallClockActiveMS != nil {
		s += fmt.Sprintf(" (без пересечений: %s)", formatDurationMS(*e.WallClockActiveMS))
	}
	return s
}

// formatRequestModelsText names the models of one request for the text block
// of section 2. Every label comes from the saved report and is sanitized.
func formatRequestModelsText(r RequestAnalysis) string {
	if len(r.Models) == 0 {
		return ""
	}
	parts := make([]string, 0, len(r.Models))
	covered := 0
	for _, m := range r.Models {
		covered += m.ACPTurns
		parts = append(parts, fmt.Sprintf("%s — %s (ходов: %d)",
			roleLabelRU(m.Role), sanitizeInline(modelLabel(m.ConfiguredModel, m.Adapter, m.ProfileKey, m.ConfiguredLevel)), m.ACPTurns))
	}
	notes := []string{requestModelAttributionLabel(r)}
	if !r.ModelsCoverTurns {
		notes = append(notes, requestGroupCoverageLabel(r, covered))
	}
	return strings.Join(parts, "; ") + ". " + strings.Join(notes, " ")
}

func requestModelAttributionLabel(r RequestAnalysis) string {
	switch r.ModelAttribution {
	case ModelAttributionShared:
		return "В роли работало несколько моделей: итоги запроса относятся ко всем им и не приписываются одной."
	case ModelAttributionIncomplete:
		return "Единственность модели не доказана: итоги запроса могут относиться и к модели, которой нет в выгрузке."
	default:
		return "По одной модели на роль."
	}
}

// requestGroupCoverageLabel says why the groups of a request do not account
// for every turn: turns without a group, or only the cards of the request.
func requestGroupCoverageLabel(r RequestAnalysis, covered int) string {
	if r.SourceKind == "stats_request" && r.ACPTurns != nil {
		return fmt.Sprintf("Группы агентов покрывают %d из %d ходов запроса.", covered, *r.ACPTurns)
	}
	return "Группы известны только по выгруженным карточкам: ходы остальной части запроса неизвестны."
}

// unexportedResults names the request results whose source fields the saved
// reports did not carry.
func unexportedResults(r RequestAnalysis) string {
	var missing []string
	if !r.StateKnown {
		missing = append(missing, "состояние запроса (flow.state, для открытого запроса — live.counts.blocked_requests)")
	}
	if !r.OwnerHelpKnown {
		missing = append(missing, "помощь владельца")
	}
	if !r.BlocksFailuresKnown {
		missing = append(missing, "блокировки и сбои")
	}
	return strings.Join(missing, ", ")
}

func writeModelOutcomesSection(b *strings.Builder, report *AnalysisReport, md bool) {
	writeSectionHeading(b, "5. Расход и результаты моделей по ролям", md)
	if report.Totals.UnaggregatedReason != "" {
		fmt.Fprintf(b, "%s\n", sanitizeInline(report.Totals.UnaggregatedReason))
		return
	}
	if len(report.Models) == 0 {
		fmt.Fprintln(b, "Нет данных о моделях: в переданных файлах отсутствует раздел agents.")
		return
	}
	fmt.Fprintf(b, "%s\n", sanitizeInline(modelOutcomesIntro))
	if md {
		fmt.Fprintln(b)
	}
	scopes := modelRoleScopes(report)
	for _, role := range modelOutcomeRoles(report.Models) {
		header := formatModelRoleHeader(role, scopes[role])
		if md {
			fmt.Fprintf(b, "**%s**\n\n", sanitizeInline(header))
			writeModelSpendMarkdown(b, report, role)
			fmt.Fprintln(b)
			writeModelResultsMarkdown(b, report, role)
			fmt.Fprintln(b)
			continue
		}
		fmt.Fprintf(b, "%s\n", sanitizeInline(header))
		for _, m := range report.Models {
			if m.Role == role {
				writeModelOutcomeTextBlock(b, m)
			}
		}
	}
	fmt.Fprintf(b, "\n%s\n", sanitizeInline(modelOutcomesCaveat))
}

func writeModelOutcomeTextBlock(b *strings.Builder, m ModelBreakdown) {
	fmt.Fprintf(b, "- %s\n", sanitizeInline(modelLabel(m.ConfiguredModel, m.Adapter, m.ProfileKey, m.ConfiguredLevel)))
	fmt.Fprintf(b, "    запросов: %s, ходов: %d, активное время: %s\n",
		formatModelRequestCount(m.Requests), m.Usage.ACPTurns, formatModelActiveTime(m.Effort))
	fmt.Fprintf(b, "    input: %s, output: %s, чтение кеша: %s, запись кеша: %s, thought: %s, total: %s, model_calls: %s\n",
		formatCounterShort(m.Usage.InputTokens), formatCounterShort(m.Usage.OutputTokens), formatCachedReadCell(m),
		formatCounterShort(m.Usage.CachedWriteTokens), formatCounterShort(m.Usage.ThoughtTokens),
		formatCounterShort(m.Usage.TotalTokens), formatCounterShort(m.Usage.ModelCalls))
	fmt.Fprintf(b, "    стоимость: %s\n", formatCostInline(m.Usage.Cost))
	fmt.Fprintf(b, "    total и счётчики: %s\n", sanitizeInline(formatTotalComposition(m)))
	ro := m.Requests
	if !ro.Known {
		fmt.Fprintln(b, "    исходы запросов: нет данных — группа взята из проектного среза или среза stats agents без привязки к запросам")
		return
	}
	fmt.Fprintf(b, "    исходы тех же запросов (%d): %s\n", ro.Count, formatModelStateCounts(ro))
	fmt.Fprintf(b, "    итоговое ревью с 1-го раунда: %s\n", formatFirstRoundCounts(ro))
	fmt.Fprintf(b, "    раунды revmux: %s, возвраты карточек: %s\n", formatOutcomeTotal(ro.Rounds, ro.Count), formatOutcomeTotal(ro.Returns, ro.Count))
	fmt.Fprintf(b, "    помощь владельца: %s\n", formatOwnerHelpOutcome(ro.OwnerHelp, ro.Count))
	fmt.Fprintf(b, "    блокировки и сбои: %s\n", formatBlocksFailures(m))
	fmt.Fprintf(b, "    атрибуция итогов: %s\n", formatModelOutcomeAttribution(ro))
}

func formatCachedReadCell(m ModelBreakdown) string {
	s := formatCounterShort(m.Usage.CachedReadTokens)
	if m.Derived.CachedReadShareOfTotal != nil {
		s += fmt.Sprintf(" (%.2f%% от total)", 100**m.Derived.CachedReadShareOfTotal)
	}
	return s
}

func writeModelSpendMarkdown(b *strings.Builder, report *AnalysisReport, role string) {
	fmt.Fprintln(b, "| Модель · адаптер · профиль · уровень | Запросов | Ходы | Активное время | input | output | Чтение кеша | Запись кеша | thought | total | Стоимость | Total и счётчики |")
	fmt.Fprintln(b, "| --- | --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- | --- |")
	for _, m := range report.Models {
		if m.Role != role {
			continue
		}
		fmt.Fprintf(b, "| %s | %s | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			escapeMDCell(modelLabel(m.ConfiguredModel, m.Adapter, m.ProfileKey, m.ConfiguredLevel)),
			escapeMDCell(formatModelRequestCount(m.Requests)), m.Usage.ACPTurns, escapeMDCell(formatModelActiveTime(m.Effort)),
			formatCounterShort(m.Usage.InputTokens), formatCounterShort(m.Usage.OutputTokens), escapeMDCell(formatCachedReadCell(m)),
			formatCounterShort(m.Usage.CachedWriteTokens), formatCounterShort(m.Usage.ThoughtTokens), formatCounterShort(m.Usage.TotalTokens),
			escapeMDCell(formatCostInline(m.Usage.Cost)), escapeMDCell(formatTotalComposition(m)))
	}
}

func writeModelResultsMarkdown(b *strings.Builder, report *AnalysisReport, role string) {
	fmt.Fprintln(b, "| Модель · адаптер · профиль · уровень | Запросов | Исход запроса | Итоговое ревью с 1-го раунда | Раунды revmux | Возвраты карточек | Помощь владельца | Блокировки и сбои | Атрибуция итогов |")
	fmt.Fprintln(b, "| --- | --- | --- | --- | ---: | ---: | --- | --- | --- |")
	for _, m := range report.Models {
		if m.Role != role {
			continue
		}
		label := escapeMDCell(modelLabel(m.ConfiguredModel, m.Adapter, m.ProfileKey, m.ConfiguredLevel))
		if !m.Requests.Known {
			fmt.Fprintf(b, "| %s | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных: группа без привязки к запросам |\n", label)
			continue
		}
		ro := m.Requests
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", label,
			escapeMDCell(formatModelRequestCount(ro)), escapeMDCell(formatModelStateCounts(ro)), escapeMDCell(formatFirstRoundCounts(ro)),
			escapeMDCell(formatOutcomeTotal(ro.Rounds, ro.Count)), escapeMDCell(formatOutcomeTotal(ro.Returns, ro.Count)),
			escapeMDCell(formatOwnerHelpOutcome(ro.OwnerHelp, ro.Count)), escapeMDCell(formatBlocksFailures(m)), escapeMDCell(formatModelOutcomeAttribution(ro)))
	}
}

func formatObservedReviews(c ReviewCounts) string {
	return fmt.Sprintf("passed=%d, failed=%d, degraded=%d, error/interrupted=%d, повторы=%d, gating_count=%d", c.PassedRounds, c.FailedRounds, c.DegradedRounds, c.ErrorOrInterrupted, c.RetryRounds, c.TotalGatingFindings)
}

func formatReviewSummaryHeader(rs AggregateReviewView, totalReqs int) string {
	switch {
	case rs.TotalRounds == nil:
		if totalReqs > 0 {
			return fmt.Sprintf("нет данных (охват 0 из %d запросов)", totalReqs)
		}
		return "нет данных"
	case !rs.RoundsComplete && (rs.RequestsWithRoundCount > 0 || totalReqs > 0):
		return fmt.Sprintf("наблюдаемо=%d (охват %d из %d запросов; неполных=%d)", *rs.TotalRounds, rs.RequestsWithRoundCount, totalReqs, rs.IncompleteRequests)
	default:
		return fmt.Sprintf("всего=%d", *rs.TotalRounds)
	}
}

func writeStagesAndReviewsSection(b *strings.Builder, report *AnalysisReport, md bool) {
	writeSectionHeading(b, "6. Этапы, возвраты, длительность раундов revmux и расходы на исправления", md)
	if len(report.Stages) > 0 {
		fmt.Fprintln(b, "Этапы карточек (card_stage_time):")
		for _, st := range report.Stages {
			line := fmt.Sprintf("- %s: %s (известно карточек=%d, неизвестно=%d)", st.Stage, formatOptionalDurationMS(st.TotalMS), st.KnownCards, st.UnknownCards)
			if st.Note != "" {
				line += " — " + sanitizeInline(st.Note)
			}
			fmt.Fprintln(b, line)
		}
	} else {
		fmt.Fprintln(b, "- Этапы карточек (card_stage_time): нет данных в переданных файлах.")
	}

	rs := report.ReviewSummary
	roundsHeader := formatReviewSummaryHeader(rs, report.Totals.Requests)
	outcomes := "Итоги раундов неизвестны"
	if rs.DetailsComplete {
		outcomes = formatObservedReviews(rs.Observed)
	}
	fmt.Fprintf(b, "- Раунды revmux: %s. Раундов с деталями — %d. %s. Длительность выполнения — %s (известна для %d раундов).\n", roundsHeader, rs.DetailedRoundCount, outcomes, formatOptionalDurationMS(rs.TotalExecDurationMS), rs.KnownExecDurationCnt)
	fmt.Fprintf(b, "- %s\n", sanitizeInline(rs.RevmuxTokensNote))

	for _, r := range report.Requests {
		if len(r.Reviews.DetailedRounds) > 0 {
			fmt.Fprintf(b, "  Раунды revmux для «%s»:\n", sanitizeInline(r.Label))
			for _, rd := range r.Reviews.DetailedRounds {
				fmt.Fprintf(b, "  - раунд %d (цикл %d, профиль %s): state=%s, gate_passed=%t, gating=%d, findings=%d (%s), очередь=%s, выполнение=%s, всего=%s",
					rd.Round, rd.Cycle, sanitizeInline(rd.Profile), sanitizeInline(rd.State), rd.GatePassed,
					rd.GatingCount, rd.FindingsCount, formatSeverityCounts(rd.SeverityCounts),
					formatOptionalDurationMS(rd.QueueWaitMS), formatOptionalDurationMS(rd.ExecDurationMS), formatOptionalDurationMS(rd.TotalDurationMS))
				if rd.FindingsTruncated {
					fmt.Fprint(b, ", findings_truncated=true")
				}
				if len(rd.DegradedSources) > 0 {
					fmt.Fprintf(b, ", degraded=%s", sanitizeInline(strings.Join(rd.DegradedSources, ",")))
				}
				if rd.RetryOf != "" {
					fmt.Fprintf(b, ", retry_of=%s", sanitizeInline(rd.RetryOf))
				}
				if rd.StopReason != "" {
					fmt.Fprintf(b, ", stop_reason=%s", sanitizeInline(rd.StopReason))
				}
				fmt.Fprintln(b)
			}
		}
		if r.ReworkAttribution.ReworkWindowSliceUsage != nil || r.ReworkAttribution.ReworkedCardCount > 0 {
			fmt.Fprintf(b, "  Атрибуция исправлений для «%s»: %s\n", sanitizeInline(r.Label), sanitizeInline(r.ReworkAttribution.MethodNote))
			if r.ReworkAttribution.ReworkWindowSliceUsage != nil {
				rw := r.ReworkAttribution.ReworkWindowSliceUsage
				fmt.Fprintf(b, "  - Оценка окна после раунда 1 (может включать и иные ходы): ходы=%d, total_tokens=%s, cached_read=%s, стоимость=%s\n",
					rw.ACPTurns, formatCounterShort(rw.TotalTokens), formatCounterShort(rw.CachedReadTokens), formatCostInline(rw.Cost))
			}
			if r.ReworkAttribution.ReworkedCardsDevUsage != nil {
				rc := r.ReworkAttribution.ReworkedCardsDevUsage
				fmt.Fprintf(b, "  - Карточки с возвратами (%d шт., разработчик, включая первичную разработку): ходы=%d, total_tokens=%s\n",
					r.ReworkAttribution.ReworkedCardCount, rc.ACPTurns, formatCounterShort(rc.TotalTokens))
			}
			if r.ReworkAttribution.FirstPassCardsDevUsage != nil {
				fc := r.ReworkAttribution.FirstPassCardsDevUsage
				fmt.Fprintf(b, "  - Карточки с 1-го раза (%d шт., разработчик): ходы=%d, total_tokens=%s\n",
					r.ReworkAttribution.FirstPassCardCount, fc.ACPTurns, formatCounterShort(fc.TotalTokens))
			}
		}
	}
}

func formatCohortRoundsCell(c CohortStats) string {
	if c.RevmuxRounds == nil {
		return "нет данных"
	}
	if !c.RevmuxRoundsComplete {
		return fmt.Sprintf("наблюдаемо %d (%d/%d запр.)", *c.RevmuxRounds, c.RevmuxRoundsKnown, c.Requests)
	}
	return strconv.Itoa(*c.RevmuxRounds)
}

func formatCohortReturnsCell(c CohortStats) string {
	if c.CardReturns == nil {
		return "нет данных"
	}
	if !c.CardReturnsComplete {
		return fmt.Sprintf("наблюдаемо %d (%d/%d запр.)", *c.CardReturns, c.CardReturnsKnown, c.Requests)
	}
	return strconv.Itoa(*c.CardReturns)
}

func writeCohortSection(b *strings.Builder, report *AnalysisReport, md bool) {
	if report.CohortCompare == nil {
		return
	}
	writeSectionHeading(b, "7. Сравнение когорт: закрытые за 1 раунд vs многораундовые/блокировка", md)
	cohorts := []CohortStats{report.CohortCompare.SingleRoundClosed, report.CohortCompare.MultiRoundBlocked}
	if report.CohortCompare.Other != nil {
		cohorts = append(cohorts, *report.CohortCompare.Other)
	}
	if md {
		fmt.Fprintln(b, "| Когорта | Запросов | Раундов revmux | Возвратов | Ходы ACP (доля) | total_tokens (доля) | Среднее total/запрос | Среднее коорд./ход | Среднее разраб./ход |")
		fmt.Fprintln(b, "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")
		for _, c := range cohorts {
			fmt.Fprintf(b, "| %s | %d | %s | %s | %d (%s) | %s (%s) | %s | %s | %s |\n",
				escapeMDCell(c.Name), c.Requests, escapeMDCell(formatCohortRoundsCell(c)), escapeMDCell(formatCohortReturnsCell(c)),
				c.ACPTurns, formatOptionalPercent(c.TurnShare),
				formatCounterShort(c.TotalTokens), formatOptionalPercent(c.TotalTokensShare),
				formatOptionalFloat(c.AvgTokensPerReq, 0), formatOptionalFloat(c.CoordAvgPerTurn, 0),
				formatOptionalFloat(c.DevAvgPerTurn, 0))
		}
	} else {
		for _, c := range cohorts {
			fmt.Fprintf(b, "- %s: запросов=%d, раундов=%s, возвратов=%s, ходы=%d (%s), total_tokens=%s (%s), среднее/запрос=%s, коорд./ход=%s, разраб./ход=%s\n",
				sanitizeInline(c.Name), c.Requests, formatCohortRoundsCell(c), formatCohortReturnsCell(c),
				c.ACPTurns, formatOptionalPercent(c.TurnShare),
				formatCounterShort(c.TotalTokens), formatOptionalPercent(c.TotalTokensShare),
				formatOptionalFloat(c.AvgTokensPerReq, 0), formatOptionalFloat(c.CoordAvgPerTurn, 0),
				formatOptionalFloat(c.DevAvgPerTurn, 0))
		}
	}
	fmt.Fprintf(b, "\nОговорка: %s\n", sanitizeInline(report.CohortCompare.Caveat))
}

func writeCompletenessSection(b *strings.Builder, report *AnalysisReport, md bool) {
	writeSectionHeading(b, "8. Полнота данных, неизвестные величины и пробелы атрибуции", md)
	c := report.Completeness
	tot := report.Totals
	scope := report.Scope.UsageSourceScope
	switch {
	case !c.UsageKnown || c.TotalTurns == nil:
		fmt.Fprintln(b, "- Покрытие счётчиков (ходы ACP: нет данных — отчёты artelctl stats отсутствуют):")
	case scope == "project_fallback" && tot.Requests > 0:
		fmt.Fprintf(b, "- Покрытие счётчиков (ходов ACP=%d из stats project; отчёты stats request отсутствуют для %d запросов):\n", *c.TotalTurns, tot.Requests)
	case scope == "agent_slice_fallback" && tot.Requests > 0:
		fmt.Fprintf(b, "- Покрытие счётчиков (ходов ACP=%d из stats agents; отчёты stats request отсутствуют для %d запросов):\n", *c.TotalTurns, tot.Requests)
	case scope == "task_only":
		fmt.Fprintf(b, "- Покрытие счётчиков (наблюдаемо ходов ACP=%d только по карточкам разработчика stats task; область координатора отсутствует для %d запросов):\n", *c.TotalTurns, tot.CoordinatorScopeMissing)
	case scope == "requests" && !tot.UsageComplete && tot.Requests > 0:
		if tot.CoordinatorScopeMissing > 0 {
			fmt.Fprintf(b, "- Покрытие счётчиков (наблюдаемо ходов ACP=%d по %d из %d запросов; для %d запросов отсутствует область координатора stats task):\n", *c.TotalTurns, tot.UsageKnownRequests, tot.Requests, tot.CoordinatorScopeMissing)
		} else {
			fmt.Fprintf(b, "- Покрытие счётчиков (наблюдаемо ходов ACP=%d по %d из %d запросов; отчёты stats отсутствуют для %d запросов):\n", *c.TotalTurns, tot.UsageKnownRequests, tot.Requests, tot.Requests-tot.UsageKnownRequests)
		}
	default:
		fmt.Fprintf(b, "- Покрытие счётчиков (всего ходов ACP=%d):\n", *c.TotalTurns)
	}
	fmt.Fprintf(b, "  - model_calls: %s\n", c.ModelCallsCoverage)
	fmt.Fprintf(b, "  - input_tokens: %s\n", c.InputTokensCoverage)
	fmt.Fprintf(b, "  - output_tokens: %s\n", c.OutputTokensCoverage)
	fmt.Fprintf(b, "  - cached_read_tokens: %s\n", c.CachedReadCoverage)
	fmt.Fprintf(b, "  - cached_write_tokens: %s\n", c.CachedWriteCoverage)
	fmt.Fprintf(b, "  - thought_tokens: %s\n", c.ThoughtTokensCoverage)
	fmt.Fprintf(b, "  - total_tokens: %s\n", c.TotalTokensCoverage)
	fmt.Fprintf(b, "  - cost: %s (валюты: %s)\n", c.CostCoverage, formatCurrenciesList(c.CurrenciesObserved))
	if len(c.Gaps) > 0 {
		fmt.Fprintln(b, "- Пробелы атрибуции и следующие проверки:")
		for _, g := range c.Gaps {
			fmt.Fprintf(b, "  - [%s] %s: %s Предел вывода: %s Следующая проверка: %s\n",
				sanitizeInline(g.Severity), sanitizeInline(g.Area), sanitizeInline(g.Gap),
				sanitizeInline(g.Limit), sanitizeInline(g.NextCheck))
		}
	}
}

func writeInsightsSection(b *strings.Builder, report *AnalysisReport, md bool) {
	writeSectionHeading(b, "9. Подтверждённые наблюдения (факты)", md)
	for _, o := range report.Observations {
		fmt.Fprintf(b, "- %s\n", sanitizeInline(o))
	}

	writeSectionHeading(b, "10. Гипотезы (требуют проверки на данных)", md)
	for _, h := range report.Hypotheses {
		fmt.Fprintf(b, "- %s\n", sanitizeInline(h))
	}

	writeSectionHeading(b, "11. Рекомендуемые оптимизации и критерии эксперимента (без автоизменений)", md)
	for _, rec := range report.Recommendations {
		fmt.Fprintf(b, "%d. **%s**\n", rec.Priority, sanitizeInline(rec.Title))
		fmt.Fprintf(b, "   - Основание: %s\n", sanitizeInline(rec.Rationale))
		fmt.Fprintf(b, "   - Гипотеза: %s\n", sanitizeInline(rec.Hypothesis))
		fmt.Fprintf(b, "   - Действие: %s\n", sanitizeInline(rec.Action))
		fmt.Fprintf(b, "   - Метрики успеха: %s\n", sanitizeInline(strings.Join(rec.Criteria.PrimaryMetrics, "; ")))
		fmt.Fprintf(b, "   - Критерии контроля качества: %s\n", sanitizeInline(strings.Join(rec.Criteria.QualityGuardrail, "; ")))
		fmt.Fprintf(b, "   - Следующая проверка: %s\n", sanitizeInline(rec.Criteria.NextCheck))
		fmt.Fprintf(b, "   - Ограничение: %s\n", sanitizeInline(rec.Criteria.NoAutoChange))
	}
}

func roleLabelRU(role string) string {
	switch role {
	case "coordinator":
		return "координатор"
	case "developer":
		return "разработчик"
	default:
		return sanitizeInline(role)
	}
}

func usageSourceScopeLabel(scope string) string {
	switch scope {
	case "requests":
		return "отчёты/сводки запросов"
	case "task_only":
		return "только карточки stats task (область координатора отсутствует)"
	case "project_fallback":
		return "stats project (история ревью агрегирована отдельно)"
	case "agent_slice_fallback":
		return "одиночный срез stats agents (история ревью агрегирована отдельно)"
	case "unmergeable_agent_slices":
		return "несуммируемые срезы stats agents (показаны раздельно)"
	case "reviews_only":
		return "только история ревью (метрики usage отсутствуют)"
	default:
		return "не определён"
	}
}

func formatInt64(v int64) string {
	neg := v < 0
	s := strconv.FormatInt(v, 10)
	if neg {
		s = s[1:]
	}
	n := len(s)
	if n <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var out strings.Builder
	rem := n % 3
	if neg {
		out.WriteByte('-')
	}
	if rem > 0 {
		out.WriteString(s[:rem])
		if n > rem {
			out.WriteByte(' ')
		}
	}
	for i := rem; i < n; i += 3 {
		out.WriteString(s[i : i+3])
		if i+3 < n {
			out.WriteByte(' ')
		}
	}
	return out.String()
}

func formatFloat0(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "нет данных"
	}
	return formatInt64(int64(math.Round(v)))
}

func formatOptionalInt(p *int) string {
	if p == nil {
		return "нет данных"
	}
	return strconv.Itoa(*p)
}

func formatOptionalInt64(p *int64) string {
	if p == nil {
		return "нет данных"
	}
	return formatInt64(*p)
}

func formatOptionalFloat(p *float64, decimals int) string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return "нет данных"
	}
	if decimals == 0 {
		return formatFloat0(*p)
	}
	return fmt.Sprintf("%.*f", decimals, *p)
}

func formatOptionalPercent(p *float64) string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return "нет данных"
	}
	return fmt.Sprintf("%.2f%%", 100**p)
}

func formatCounterShort(c UsageCounter) string {
	if c.CoverageUnknown && (c.Overflow || c.Total == nil) {
		return counterCoverageString(c)
	}
	if c.Overflow {
		return fmt.Sprintf("переполнение (%d/%d)", c.ReportedTurns, c.TotalTurns)
	}
	if c.Total == nil {
		if c.TotalTurns == 0 {
			return "нет данных (0/0)"
		}
		return fmt.Sprintf("нет данных (0/%d)", c.TotalTurns)
	}
	val := formatInt64(*c.Total)
	if c.CoverageUnknown && c.MissingTurns > 0 {
		return val + " (" + counterCoverageString(c) + ")"
	}
	if c.CoverageUnknown {
		return fmt.Sprintf("%s (покр. неизв.)", val)
	}
	if c.MissingTurns > 0 {
		return fmt.Sprintf("%s (неполн. %d/%d)", val, c.ReportedTurns, c.TotalTurns)
	}
	return val
}

func formatCurrencyCost(c CurrencyCost) string {
	if c.Overflow {
		return fmt.Sprintf("%s: переполнение (%d ходов)", sanitizeInline(c.Currency), c.ReportedTurns)
	}
	if c.Total == nil {
		return fmt.Sprintf("%s: нет данных (%d ходов)", sanitizeInline(c.Currency), c.ReportedTurns)
	}
	return fmt.Sprintf("%s %.4f (%d ходов)", sanitizeInline(c.Currency), *c.Total, c.ReportedTurns)
}

func formatCostInline(cost UsageCostSummary) string {
	if len(cost.ByCurrency) == 0 {
		if cost.TotalTurns == 0 {
			return "нет данных"
		}
		return fmt.Sprintf("нет данных (0/%d)", cost.TotalTurns)
	}
	parts := make([]string, 0, len(cost.ByCurrency))
	for _, c := range cost.ByCurrency {
		parts = append(parts, formatCurrencyCost(c))
	}
	res := strings.Join(parts, "; ")
	if cost.MissingTurns > 0 {
		res += fmt.Sprintf(" [покрытие %d/%d]", cost.ReportedTurns, cost.TotalTurns)
	}
	return res
}

func formatCurrenciesList(cur []string) string {
	if len(cur) == 0 {
		return "нет"
	}
	return strings.Join(cur, ", ")
}

func formatDurationMS(ms int64) string {
	if ms < 0 {
		return "нет данных"
	}
	if ms < 1000 {
		return fmt.Sprintf("%d мс", ms)
	}
	secs := ms / 1000
	if secs < 60 {
		return fmt.Sprintf("%.1f с", float64(ms)/1000.0)
	}
	mins := secs / 60
	remSecs := secs % 60
	if mins < 60 {
		return fmt.Sprintf("%d мин %d с", mins, remSecs)
	}
	hours := mins / 60
	remMins := mins % 60
	return fmt.Sprintf("%d ч %d мин %d с", hours, remMins, remSecs)
}

func formatOptionalDurationMS(p *int64) string {
	if p == nil {
		return "нет данных"
	}
	return formatDurationMS(*p)
}

func formatWindowShort(w *MetricsWindow) string {
	if w == nil {
		return "без окна"
	}
	from := "начало"
	if w.From != nil && *w.From != "" {
		from = *w.From
	}
	to := "as_of=" + w.AsOf
	if w.To != nil && *w.To != "" {
		to = *w.To
	}
	return fmt.Sprintf("[%s .. %s)", sanitizeInline(from), sanitizeInline(to))
}

func formatEffortPtr(e *RoleEffortSummary) string {
	if e == nil {
		return "нет данных"
	}
	return formatOptionalDurationMS(e.Total.TotalMS)
}

func formatEffortSide(e *RoleEffortSummary, isCoord bool) string {
	if e == nil {
		return "нет данных"
	}
	if isCoord {
		return formatOptionalDurationMS(e.Coordinator.TotalMS)
	}
	return formatOptionalDurationMS(e.Developer.TotalMS)
}

func formatWaitCombined(w *WaitMetric) string {
	if w == nil {
		return "нет данных"
	}
	return formatDurationMS(w.CombinedHumanWaitMS)
}

func formatWaitField(w *WaitMetric, kind string) string {
	if w == nil {
		return "нет данных"
	}
	switch kind {
	case "owner":
		return formatDurationMS(w.OwnerDecisionWaitMS)
	case "blocked":
		return formatDurationMS(w.BlockedMS)
	case "overlap":
		return formatDurationMS(w.OverlapMS)
	default:
		return "нет данных"
	}
}

func formatSeverityCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return "нет"
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", sanitizeInline(k), counts[k]))
	}
	return strings.Join(parts, ", ")
}
