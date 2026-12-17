package efficiency

import (
	"fmt"
	"sort"
	"strings"
)

func buildCompleteness(report *AnalysisReport) {
	u := usageOrEmpty(report.Totals.Usage)
	currencies := make([]string, 0, len(u.Cost.ByCurrency))
	hasCostOverflow := false
	for _, c := range u.Cost.ByCurrency {
		currencies = append(currencies, c.Currency)
		if c.Overflow {
			hasCostOverflow = true
		}
	}
	hasOverflow := u.ModelCalls.Overflow || u.InputTokens.Overflow || u.OutputTokens.Overflow ||
		u.CachedReadTokens.Overflow || u.CachedWriteTokens.Overflow || u.ThoughtTokens.Overflow ||
		u.TotalTokens.Overflow || hasCostOverflow

	hasReworkSlice := false
	for _, r := range report.Requests {
		if r.ReworkAttribution.ReworkWindowSliceUsage != nil {
			hasReworkSlice = true
			break
		}
	}

	comp := CompletenessReport{
		UsageKnown:              report.Totals.UsageKnown,
		UsageKnownRequests:      report.Totals.UsageKnownRequests,
		CoordinatorScopeMissing: report.Totals.CoordinatorScopeMissing,
		TotalRequests:           report.Totals.Requests,
		HasEffortData:           report.Totals.Effort != nil,
		HasWaitData:             report.Totals.Waits != nil,
		HasStageTimeData:        len(report.Stages) > 0,
		HasModelBreakdown:       len(report.Models) > 0,
		HasReviewRoundDetails:   report.ReviewSummary.RequestsWithDetail > 0,
		HasReworkWindowSlices:   hasReworkSlice,
		HasOverflow:             hasOverflow,
		CurrenciesObserved:      currencies,
		Gaps:                    collectAttributionGaps(report, hasReworkSlice, hasOverflow),
	}
	if !report.Totals.UsageKnown {
		const noStats = "нет данных (отчёты stats отсутствуют)"
		comp.ModelCallsCoverage = noStats
		comp.InputTokensCoverage = noStats
		comp.OutputTokensCoverage = noStats
		comp.CachedReadCoverage = noStats
		comp.CachedWriteCoverage = noStats
		comp.ThoughtTokensCoverage = noStats
		comp.TotalTokensCoverage = noStats
		comp.CostCoverage = noStats
	} else {
		comp.TotalTurns = intPtr(u.ACPTurns)
		comp.ModelCallsCoverage = counterCoverageString(u.ModelCalls)
		comp.InputTokensCoverage = counterCoverageString(u.InputTokens)
		comp.OutputTokensCoverage = counterCoverageString(u.OutputTokens)
		comp.CachedReadCoverage = counterCoverageString(u.CachedReadTokens)
		comp.CachedWriteCoverage = counterCoverageString(u.CachedWriteTokens)
		comp.ThoughtTokensCoverage = counterCoverageString(u.ThoughtTokens)
		comp.TotalTokensCoverage = counterCoverageString(u.TotalTokens)
		comp.CostCoverage = coverageString(u.Cost.ReportedTurns, u.Cost.TotalTurns, hasCostOverflow)
	}
	report.Completeness = comp
}

func collectTokenUsageGaps(u UsageMetrics) []AttributionGap {
	var gaps []AttributionGap
	if u.ACPTurns == 0 {
		return gaps
	}
	if u.Cost.ReportedTurns < u.Cost.TotalTurns {
		gaps = append(gaps, AttributionGap{
			Area:      "Стоимость в деньгах (cost.by_currency)",
			Severity:  "high",
			Gap:       fmt.Sprintf("Покрытие стоимости: %d/%d ходов.", u.Cost.ReportedTurns, u.Cost.TotalTurns),
			Limit:     "Без данных о стоимости в валюте нельзя перевести total_tokens и cached_read_tokens в деньги; высокая доля cached_read_tokens не доказывает пропорциональный денежный расход.",
			NextCheck: "Проверить, отдаёт ли адаптер per-turn cost в PromptResponse.usage, или сопоставлять отчёт с внешним биллингом по датам и ролям вне Artel.",
		})
	}
	if u.ModelCalls.ReportedTurns < u.ModelCalls.TotalTurns {
		gaps = append(gaps, AttributionGap{
			Area:      "Число обращений к модели (model_calls)",
			Severity:  "high",
			Gap:       fmt.Sprintf("Покрытие model_calls: %d/%d ходов.", u.ModelCalls.ReportedTurns, u.ModelCalls.TotalTurns),
			Limit:     "Один ход ACP может содержать десятки вызовов модели с инструментами; без model_calls нельзя отличить длинную цепочку вызовов с перечитыванием кеша от чрезмерного контекста на один вызов.",
			NextCheck: "Сохранять полные отчёты artelctl stats request/agents и отдельно оценивать поддержку model_calls конкретным адаптером (agy/Codex/Pi).",
		})
	}
	if u.CachedReadTokens.CoverageUnknown {
		gaps = append(gaps, AttributionGap{
			Area:      "Покрытие cached_read_tokens по ходам",
			Severity:  "medium",
			Gap:       "Для cached_read_tokens " + counterCoverageString(u.CachedReadTokens) + ".",
			Limit:     "Доля cached_read_tokens / total_tokens и разность total_tokens - cached_read_tokens отражают сравнение переданных чисел и могут быть смещены, если часть ходов не сообщала cached_read_tokens.",
			NextCheck: "Выгружать полные JSON-отчёты artelctl stats request --request <UUID> с явными полями reported_turns и missing_turns для каждого счётчика.",
		})
	}
	if hasPartialTokenSplit(u) {
		gaps = append(gaps, AttributionGap{
			Area:      "Разбивка токенов (input / output / cached_write / thought)",
			Severity:  "high",
			Gap:       fmt.Sprintf("input=%d/%d, output=%d/%d, cached_write=%d/%d, thought=%d/%d.", u.InputTokens.ReportedTurns, u.InputTokens.TotalTurns, u.OutputTokens.ReportedTurns, u.OutputTokens.TotalTurns, u.CachedWriteTokens.ReportedTurns, u.CachedWriteTokens.TotalTurns, u.ThoughtTokens.ReportedTurns, u.ThoughtTokens.TotalTurns),
			Limit:     "Без отдельных счётчиков input, output, cached_write и thought состав разности total_tokens - cached_read_tokens неизвестен; нельзя приписывать её свежему вводу, выводу или размышлениям.",
			NextCheck: "Выгружать полные JSON-отчёты artelctl stats request --request <UUID> и artelctl stats agents --request <UUID>, сохраняя все поля usage.",
		})
	}
	return gaps
}

func hasPartialTokenSplit(u UsageMetrics) bool {
	return u.InputTokens.ReportedTurns < u.InputTokens.TotalTurns ||
		u.OutputTokens.ReportedTurns < u.OutputTokens.TotalTurns ||
		u.CachedWriteTokens.ReportedTurns < u.CachedWriteTokens.TotalTurns ||
		u.ThoughtTokens.ReportedTurns < u.ThoughtTokens.TotalTurns
}

func collectScopeCoverageGaps(report *AnalysisReport) []AttributionGap {
	var gaps []AttributionGap
	tot := report.Totals
	switch {
	case !tot.UsageKnown && tot.Requests > 0:
		gaps = append(gaps, AttributionGap{
			Area:      "Метрики запросов (artelctl stats)",
			Severity:  "high",
			Gap:       fmt.Sprintf("Для %d из %d запросов передана только история ревью без отчётов artelctl stats request; ходы ACP, токены, стоимость и возвраты карточек неизвестны.", tot.Requests, tot.Requests),
			Limit:     "Отсутствие отчётов stats нельзя трактовать как 0 ходов ACP, 0 токенов или 0 возвратов карточек.",
			NextCheck: "Выгрузить artelctl stats request --request <UUID> и artelctl stats agents --request <UUID> для каждого запроса.",
		})
	case report.Scope.UsageSourceScope == "requests" && tot.UsageKnownRequests < tot.Requests:
		missing := tot.Requests - tot.UsageKnownRequests
		gaps = append(gaps, AttributionGap{
			Area:      "Неполный охват запросов (stats request)",
			Severity:  "high",
			Gap:       fmt.Sprintf("Метрики usage, ходы ACP и возвраты карточек присутствуют только для %d из %d запросов; для остальных %d запросов передана только история ревью.", tot.UsageKnownRequests, tot.Requests, missing),
			Limit:     "Наблюдаемые суммы ходов ACP, токенов, стоимости, возвратов и вклад ролей относятся только к охваченным запросам и не являются полным итогом всей выборки.",
			NextCheck: "Выгрузить недостающие отчёты artelctl stats request --request <UUID> для всех запросов выборки.",
		})
	case (report.Scope.UsageSourceScope == "project_fallback" || report.Scope.UsageSourceScope == "agent_slice_fallback") && tot.Requests > 0:
		gaps = append(gaps, AttributionGap{
			Area:      "Метрики уровня отдельных запросов (stats request)",
			Severity:  "medium",
			Gap:       fmt.Sprintf("Для %d запроса(ов) с историей ревью отсутствуют индивидуальные отчёты stats request (возвраты карточек и расход конкретного запроса неизвестны); метрики usage взяты из отдельной области %s.", tot.Requests, report.Scope.UsageSourceScope),
			Limit:     "Нельзя приписывать агрегаты проектного/агентского среза конкретному запросу и нельзя считать отсутствующие возвраты карточек нулём.",
			NextCheck: "Выгрузить artelctl stats request --request <UUID> для каждого запроса с историей ревью.",
		})
	}
	if tot.CoordinatorScopeMissing > 0 {
		gaps = append(gaps, AttributionGap{
			Area:      "Область координатора и полный список карточек (только stats task)",
			Severity:  "high",
			Gap:       fmt.Sprintf("Для %d из %d запросов переданы только отчёты stats task (уровень карточек разработчика): ходы и токены координатора, а также наличие других карточек и полные возвраты запроса неизвестны.", tot.CoordinatorScopeMissing, tot.Requests),
			Limit:     "Отсутствие области координатора нельзя трактовать как 0 ходов координатора, а 0 возвратов в отдельной карточке не доказывает 0 возвратов по всему запросу; доли ролей не рассчитываются.",
			NextCheck: "Выгрузить artelctl stats request --request <UUID> для получения полного итога обеих ролей и всех карточек запроса.",
		})
	}
	if tot.Requests > 0 && report.ReviewSummary.RequestsWithRoundCount < tot.Requests {
		gaps = append(gaps, AttributionGap{
			Area:      "Охват истории раундов revmux",
			Severity:  "medium",
			Gap:       fmt.Sprintf("Число раундов revmux известно только для %d из %d запросов.", report.ReviewSummary.RequestsWithRoundCount, tot.Requests),
			Limit:     "Суммарное число раундов revmux является наблюдаемой нижней оценкой по охваченным запросам; запросы без истории ревью не считаются имеющими 0 раундов.",
			NextCheck: "Сохранять все страницы artelctl requests reviews --request <UUID> для каждого запроса выборки.",
		})
	}
	return gaps
}

func collectAttributionGaps(report *AnalysisReport, hasReworkSlice, hasOverflow bool) []AttributionGap {
	var gaps []AttributionGap
	gaps = append(gaps, collectScopeCoverageGaps(report)...)
	if report.Totals.UsageKnown {
		gaps = append(gaps, collectTokenUsageGaps(usageOrEmpty(report.Totals.Usage))...)
	}

	if intPtrVal(report.ReviewSummary.TotalRounds) > 0 {
		gaps = append(gaps, AttributionGap{
			Area:      "Собственный расход revmux",
			Severity:  "high",
			Gap:       fmt.Sprintf("Зафиксировано раундов revmux: %d, но расход моделей внутри revmux не входит в artelctl stats.", intPtrVal(report.ReviewSummary.TotalRounds)),
			Limit:     "Нельзя приписывать токены из artelctl stats самому revmux и нельзя оценить полную стоимость многораундового ревью без отдельной телеметрии revmux.",
			NextCheck: "Собрать отдельно статистику запусков revmux по сохранённым архивам раундов или прогон-логам, не смешивая её с acp_turns Artel.",
		})
	}
	if !report.ReviewSummary.DetailsComplete && report.ReviewSummary.RequestsWithRoundCount > 0 {
		gaps = append(gaps, AttributionGap{
			Area:      "Детали и длительность раундов revmux",
			Severity:  "medium",
			Gap:       fmt.Sprintf("Детали доступны для %d раундов из %d известных. Полнота истории не подтверждена.", report.ReviewSummary.DetailedRoundCount, intPtrVal(report.ReviewSummary.TotalRounds)),
			Limit:     "Без requests reviews неизвестны длительность каждого раунда, доля degraded/error-повторов, профили (hybrid vs hybrid-final) и классы блокирующих замечаний (gating_count).",
			NextCheck: "Сохранять все страницы artelctl requests reviews --request <UUID> (следуя next_after) вместе с artelctl stats request.",
		})
	}
	if !hasReworkSlice && hasReviewRework(report) {
		gaps = append(gaps, AttributionGap{
			Area:      "Изолированный расход на исправления после ревью",
			Severity:  "medium",
			Gap:       "Отсутствуют оконные срезы stats request [from, to) по границе завершения первого раунда ревью / возврата карточки.",
			Limit:     "Полные агрегаты запроса и карточки смешивают первичную реализацию и доработки после замечаний; доступна лишь межзапросная корреляция или верхняя оценка по возвращённым карточкам.",
			NextCheck: "После ревью снимать два непересекающихся среза: artelctl stats request --request <UUID> --to <round1_finished_at> и --from <round1_finished_at>.",
		})
	}
	if len(report.Models) == 0 || report.ModelsConfounded {
		gapText := "Отсутствует разбивка по моделям, адаптерам и профилям (раздел agents)."
		if report.ModelsConfounded {
			gapText = "Разные модели закреплены строго за разными ролями (роль и модель полностью смешаны)."
		}
		gaps = append(gaps, AttributionGap{
			Area:      "Атрибуция по моделям и профилям",
			Severity:  "medium",
			Gap:       gapText,
			Limit:     "Нельзя делать вывод о превосходстве одной модели над другой, если они выполняли разные роли или их метаданные отсутствуют.",
			NextCheck: "Для сравнения моделей проводить парные испытания в одной и той же роли на сопоставимых задачах с выгрузкой artelctl stats agents --request <UUID>.",
		})
	}
	if report.Totals.Effort == nil || len(report.Stages) == 0 {
		gaps = append(gaps, AttributionGap{
			Area:      "Время этапов, активная работа (effort) и ожидания (waits)",
			Severity:  "medium",
			Gap:       "В сводке отсутствуют effort, waits, reliability и card_stage_time.",
			Limit:     "Нельзя отделить активную работу агентов от ожидания владельца, очередей, блокировок и автоповторов подготовки ACP.",
			NextCheck: "Выгружать полный JSON artelctl stats request --request <UUID> и artelctl stats project --project <UUID>.",
		})
	}
	if modelsWithoutRequests(report.Models) {
		gaps = append(gaps, AttributionGap{
			Area:      "Исходы запросов для групп моделей",
			Severity:  "medium",
			Gap:       "Часть групп моделей взята из проектного среза или среза stats agents без привязки к запросам: число запросов и их исходы для этих групп неизвестны.",
			Limit:     "Расход таких групп нельзя сопоставить с итогами запросов, раундами ревью и помощью владельца.",
			NextCheck: "Выгрузить artelctl stats request --request <UUID> для каждого запроса выборки.",
		})
	}
	if hasOverflow {
		gaps = append(gaps, AttributionGap{
			Area:      "Переполнение счётчиков (overflow)",
			Severity:  "high",
			Gap:       "Как минимум один счётчик в исходных отчётах имеет флаг overflow=true (значение null).",
			Limit:     "Переполненные счётчики исключены из сумм и долей; их нельзя трактовать как 0.",
			NextCheck: "Разбить отчёт на более узкие периоды [from, to) или отдельные запросы/карточки через artelctl stats.",
		})
	}
	return gaps
}

func buildInsights(report *AnalysisReport) {
	report.Observations = collectObservations(report)
	report.Hypotheses = collectHypotheses(report)
	report.Recommendations = collectRecommendations(report)
}

func totalTokensObservationPrefix(tot AggregateTotals, usageScope string) string {
	switch {
	case usageScope == "project_fallback" && tot.Requests > 0:
		return "По проектному срезу stats project (отдельно от истории ревью): "
	case usageScope == "agent_slice_fallback" && tot.Requests > 0:
		return "По срезу stats agents (отдельно от истории ревью): "
	case usageScope == "task_only":
		return fmt.Sprintf("Наблюдаемо только по карточкам разработчика stats task (%d из %d запросов; область координатора отсутствует): ", tot.UsageKnownRequests, tot.Requests)
	case usageScope == "requests" && !tot.UsageComplete && tot.Requests > 0:
		if tot.CoordinatorScopeMissing > 0 {
			return fmt.Sprintf("Наблюдаемо по %d из %d запросов (для %d запросов переданы только stats task без области координатора): ", tot.UsageKnownRequests, tot.Requests, tot.CoordinatorScopeMissing)
		}
		return fmt.Sprintf("Наблюдаемо по %d из %d запросов (охват неполный): ", tot.UsageKnownRequests, tot.Requests)
	default:
		return ""
	}
}

func formatTotalTokensObservation(tot AggregateTotals, usageScope string) (string, bool) {
	if !tot.UsageKnown || tot.Usage == nil {
		return "", false
	}
	u := *tot.Usage
	if u.TotalTokens.Overflow || u.TotalTokens.Total == nil {
		return "", false
	}
	cov := fmt.Sprintf("%d/%d ходов", u.TotalTokens.ReportedTurns, u.TotalTokens.TotalTurns)
	prefix := totalTokensObservationPrefix(tot, usageScope)
	if u.TotalTokens.MissingTurns > 0 {
		prefix += "Нижняя оценка (неполное покрытие): "
	}
	line := fmt.Sprintf("%stotal_tokens = %s (покрытие %s)", prefix, formatInt64(*u.TotalTokens.Total), cov)
	if !u.CachedReadTokens.Overflow && u.CachedReadTokens.Total != nil {
		switch {
		case u.CachedReadTokens.CoverageUnknown:
			line += fmt.Sprintf(", cached_read_tokens = %s (%s)", formatInt64(*u.CachedReadTokens.Total), counterCoverageString(u.CachedReadTokens))
		case u.CachedReadTokens.MissingTurns > 0:
			line += fmt.Sprintf(", cached_read_tokens = %s (неполное покрытие %d/%d ходов)", formatInt64(*u.CachedReadTokens.Total), u.CachedReadTokens.ReportedTurns, u.CachedReadTokens.TotalTurns)
		default:
			line += fmt.Sprintf(", cached_read_tokens = %s (%d/%d ходов)", formatInt64(*u.CachedReadTokens.Total), u.CachedReadTokens.ReportedTurns, u.CachedReadTokens.TotalTurns)
		}
	}
	if tot.Derived.CachedReadShareOfTotal != nil && tot.Derived.NonCachedReadRemainder != nil {
		covNote := ""
		if !tot.Derived.CachedReadCoverageKnown {
			covNote = " (сравнение переданных чисел; покрытие cached_read по ходам неизвестно)"
		}
		line += fmt.Sprintf("; отношение cached_read / total_tokens = %.2f%%, разность (total_tokens - cached_read_tokens) = %s%s.",
			100**tot.Derived.CachedReadShareOfTotal, formatInt64(*tot.Derived.NonCachedReadRemainder), covNote)
	} else {
		line += "."
	}
	return line, true
}

func formatSummaryTurnsPhrase(tot AggregateTotals, usageScope string) string {
	turns := intPtrVal(tot.ACPTurns)
	switch {
	case !tot.UsageKnown || tot.Usage == nil:
		return "ходы ACP: нет данных (отчёты stats отсутствуют)"
	case usageScope == "project_fallback" && tot.Requests > 0:
		return fmt.Sprintf("ходы ACP (из stats project, отдельно от истории ревью): %d", turns)
	case usageScope == "agent_slice_fallback" && tot.Requests > 0:
		return fmt.Sprintf("ходы ACP (из stats agents, отдельно от истории ревью): %d", turns)
	case usageScope == "task_only":
		return fmt.Sprintf("наблюдаемо ходов ACP (только разработчик из stats task; область координатора отсутствует): %d (охват %d из %d запросов)", turns, tot.UsageKnownRequests, tot.Requests)
	case usageScope == "requests" && !tot.UsageComplete:
		if tot.CoordinatorScopeMissing > 0 {
			return fmt.Sprintf("наблюдаемо ходов ACP: %d (охват %d из %d запросов; для %d запросов отсутствует область координатора)", turns, tot.UsageKnownRequests, tot.Requests, tot.CoordinatorScopeMissing)
		}
		return fmt.Sprintf("наблюдаемо ходов ACP: %d (охват %d из %d запросов)", turns, tot.UsageKnownRequests, tot.Requests)
	default:
		return fmt.Sprintf("всего ходов ACP: %d", turns)
	}
}

func formatSummaryRoundsPhrase(tot AggregateTotals) string {
	if tot.RevmuxRounds == nil {
		return "раундов revmux: нет данных"
	}
	if !tot.RevmuxRoundsComplete {
		return fmt.Sprintf("наблюдаемых раундов revmux: %d (охват %d из %d запросов; неполная история)", *tot.RevmuxRounds, tot.RevmuxRoundsKnown, tot.Requests)
	}
	return fmt.Sprintf("раундов revmux: %d", *tot.RevmuxRounds)
}

func formatCardReturnsPhrase(tot AggregateTotals) string {
	if tot.CardReturns == nil {
		return "возвратов карточек: нет данных"
	}
	if !tot.CardReturnsComplete && tot.Requests > 0 {
		if tot.CardReturnsIncomplete > 0 && tot.CardReturnsKnown == tot.Requests {
			return fmt.Sprintf("наблюдаемых возвратов карточек: %d (неполн.: для %d из %d запросов переданы только stats task)", *tot.CardReturns, tot.CardReturnsIncomplete, tot.Requests)
		}
		if tot.CardReturnsIncomplete > 0 {
			return fmt.Sprintf("наблюдаемых возвратов карточек: %d (охват %d из %d запросов; неполн. по %d stats task)", *tot.CardReturns, tot.CardReturnsKnown, tot.Requests, tot.CardReturnsIncomplete)
		}
		return fmt.Sprintf("наблюдаемых возвратов карточек: %d (охват %d из %d запросов)", *tot.CardReturns, tot.CardReturnsKnown, tot.Requests)
	}
	return fmt.Sprintf("возвратов карточек: %d", *tot.CardReturns)
}

func formatCohortRoundsPhrase(c CohortStats) string {
	if c.RevmuxRounds == nil {
		return "раундов revmux: нет данных"
	}
	if !c.RevmuxRoundsComplete {
		return fmt.Sprintf("наблюдаемо %d раундов revmux (охват %d/%d запр.)", *c.RevmuxRounds, c.RevmuxRoundsKnown, c.Requests)
	}
	return fmt.Sprintf("%d раундов revmux", *c.RevmuxRounds)
}

func formatCohortReturnsPhrase(c CohortStats) string {
	if c.CardReturns == nil {
		return "возвратов карточек: нет данных"
	}
	if !c.CardReturnsComplete {
		return fmt.Sprintf("наблюдаемо %d возвратов карточек (охват %d/%d запр.)", *c.CardReturns, c.CardReturnsKnown, c.Requests)
	}
	return fmt.Sprintf("%d возвратов карточек", *c.CardReturns)
}

func usageScopeQualifier(tot AggregateTotals, usageScope string) string {
	switch {
	case usageScope == "project_fallback" && tot.Requests > 0:
		return " (по stats project)"
	case usageScope == "agent_slice_fallback" && tot.Requests > 0:
		return " (по stats agents)"
	case usageScope == "task_only":
		return fmt.Sprintf(" (только разработчик из stats task; %d из %d запросов)", tot.UsageKnownRequests, tot.Requests)
	case usageScope == "requests" && !tot.UsageComplete && tot.Requests > 0:
		if tot.CoordinatorScopeMissing > 0 {
			return fmt.Sprintf(" (наблюдаемо по %d из %d запросов; %d только stats task)", tot.UsageKnownRequests, tot.Requests, tot.CoordinatorScopeMissing)
		}
		return fmt.Sprintf(" (наблюдаемо по %d из %d запросов)", tot.UsageKnownRequests, tot.Requests)
	default:
		return ""
	}
}

func formatRoleClaims(role RoleBreakdown, requests int) string {
	count := formatOptionalInt(role.ACPTurns)
	if role.ACPTurns != nil && role.ClaimsKnownRequests > 0 && role.ClaimsKnownRequests < requests {
		return fmt.Sprintf("%s (по %d из %d запросов)", count, role.ClaimsKnownRequests, requests)
	}
	return count
}

func partialRoleObservation(role *RoleBreakdown, requests int) string {
	claims := formatRoleClaims(*role, requests)
	if !role.UsageKnown || role.Usage == nil {
		return fmt.Sprintf("ходов ACP — %s, расход неизвестен.", claims)
	}
	return fmt.Sprintf("ходов ACP — %s, total_tokens — %s (ходов с разбивкой — %d).", claims, formatCounterShort(role.Usage.TotalTokens), role.Usage.ACPTurns)
}

// Claims can be measured by effort for more requests than reported token usage.
func roleCoverageNote(report *AnalysisReport) string {
	if report.Scope.UsageSourceScope != "requests" && report.Scope.UsageSourceScope != "task_only" {
		return ""
	}
	var parts []string
	for _, role := range report.Roles {
		if role.UsageKnownRequests < report.Totals.Requests {
			parts = append(parts, fmt.Sprintf("%s — %d из %d запросов", roleLabelRU(role.Role), role.UsageKnownRequests, report.Totals.Requests))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Охват расхода по ролям (" + strings.Join(parts, ", ") + ")."
}

func formatRoleObservation(report *AnalysisReport) (string, bool) {
	tot := report.Totals
	if !tot.UsageKnown || tot.Usage == nil || tot.Usage.ACPTurns == 0 {
		return "", false
	}
	coord, dev := findRole(report.Roles, "coordinator"), findRole(report.Roles, "developer")
	if coord == nil || dev == nil {
		return "", false
	}
	if note := roleCoverageNote(report); note != "" {
		if tot.CoordinatorScopeMissing > 0 {
			note += fmt.Sprintf(" Для %d запросов есть только stats task без данных координатора. Доли ролей не рассчитываются.", tot.CoordinatorScopeMissing)
		}
		return fmt.Sprintf("%s У координатора %s У разработчика %s", note, partialRoleObservation(coord, tot.Requests), partialRoleObservation(dev, tot.Requests)), true
	}
	if !coord.UsageKnown || coord.Usage == nil || !dev.UsageKnown || dev.Usage == nil {
		return "", false
	}
	coordAvg := formatOptionalFloat(coord.Derived.AvgTotalTokensPerTurn, 0)
	devAvg := formatOptionalFloat(dev.Derived.AvgTotalTokensPerTurn, 0)
	return fmt.Sprintf(
		"Вклад ролей%s: разработчик — %d ходов (%s ходов), %s total_tokens (доля %s, среднее %s/ход); координатор — %d ходов (%s ходов), %s total_tokens (доля %s, среднее %s/ход).",
		usageScopeQualifier(tot, report.Scope.UsageSourceScope),
		dev.Usage.ACPTurns, formatOptionalPercent(dev.TurnShare), formatCounterShort(dev.Usage.TotalTokens), formatOptionalPercent(dev.TotalTokensShare), devAvg,
		coord.Usage.ACPTurns, formatOptionalPercent(coord.TurnShare), formatCounterShort(coord.Usage.TotalTokens), formatOptionalPercent(coord.TotalTokensShare), coordAvg,
	), true
}

func collectObservations(report *AnalysisReport) []string {
	var obs []string
	tot := report.Totals
	u := usageOrEmpty(tot.Usage)
	usageScope := report.Scope.UsageSourceScope

	if tot.UnaggregatedReason != "" {
		obs = append(obs, tot.UnaggregatedReason)
		return obs
	}
	if tot.Requests > 0 {
		obs = append(obs, fmt.Sprintf(
			"Проанализировано запросов: %d (закрыто: %d, блокировка: %d, прочие: %d); %s, %s, %s.",
			tot.Requests, tot.ClosedRequests, tot.BlockedRequests, tot.OtherRequests,
			formatSummaryTurnsPhrase(tot, usageScope),
			formatSummaryRoundsPhrase(tot),
			formatCardReturnsPhrase(tot),
		))
	}
	if line, ok := formatTotalTokensObservation(tot, usageScope); ok {
		obs = append(obs, line)
	}
	if line, ok := formatRoleObservation(report); ok {
		obs = append(obs, line)
	}
	if line, ok := formatSharedRoleObservation(report); ok {
		obs = append(obs, line)
	}

	if report.CohortCompare != nil {
		c1 := report.CohortCompare.SingleRoundClosed
		cm := report.CohortCompare.MultiRoundBlocked
		if cm.TurnShare != nil || cm.TotalTokensShare != nil {
			obs = append(obs, fmt.Sprintf(
				"Концентрация в многораундовых/заблокированных запросах: %d запрос(а/ов) дали %d ходов (%s всех ходов), %s total_tokens (%s всех токенов), %s и %s против %d закрытых за 1 раунд (%d ходов, %s total_tokens, %s).",
				cm.Requests, cm.ACPTurns, formatOptionalPercent(cm.TurnShare), formatCounterShort(cm.TotalTokens), formatOptionalPercent(cm.TotalTokensShare),
				formatCohortRoundsPhrase(cm), formatCohortReturnsPhrase(cm),
				c1.Requests, c1.ACPTurns, formatCounterShort(c1.TotalTokens), formatCohortReturnsPhrase(c1),
			))
		} else {
			obs = append(obs, fmt.Sprintf(
				"Сопоставление наблюдаемых когорт (доли от всей выборки не рассчитываются из-за неполного охвата usage): %d многораундовых/заблокированных запрос(а/ов) дали %d ходов, %s total_tokens, %s и %s против %d закрытых за 1 раунд (%d ходов, %s total_tokens, %s).",
				cm.Requests, cm.ACPTurns, formatCounterShort(cm.TotalTokens),
				formatCohortRoundsPhrase(cm), formatCohortReturnsPhrase(cm),
				c1.Requests, c1.ACPTurns, formatCounterShort(c1.TotalTokens), formatCohortReturnsPhrase(c1),
			))
		}
		if c1.CoordAvgPerTurn != nil && cm.CoordAvgPerTurn != nil && *c1.CoordAvgPerTurn > 0 {
			obs = append(obs, fmt.Sprintf(
				"По двум наблюдаемым группам среднее total_tokens/ход координатора составило %s в многораундовых/заблокированных запросах против %s в закрытых за 1 раунд (в %.2fx выше; наблюдение на малой выборке без доказательства характера зависимости).",
				formatFloat0(*cm.CoordAvgPerTurn), formatFloat0(*c1.CoordAvgPerTurn), *cm.CoordAvgPerTurn / *c1.CoordAvgPerTurn,
			))
		}
	}

	// Highlight highest per-turn developer outlier if present.
	if outlier, ok := maxDevPerTurnRequest(report.Requests); ok {
		obs = append(obs, fmt.Sprintf(
			"Максимальный средний расход разработчика на один ход ACP зафиксирован в запросе «%s»: %s total_tokens/ход за %d ход(а/ов) (исход: %s, раундов revmux: %s, возвратов: %s).",
			outlier.Label, formatOptionalFloat(outlier.Developer.Derived.AvgTotalTokensPerTurn, 0), intPtrVal(outlier.Developer.ACPTurns),
			outlier.Outcome, formatRequestRoundsShort(outlier.Reviews), formatRequestReturnsShort(outlier),
		))
	}

	if report.ReviewSummary.DetailsComplete && report.ReviewSummary.RequestsWithDetail > 0 {
		rs := report.ReviewSummary
		obs = append(obs, fmt.Sprintf("По %d раундам revmux с подробными данными из %s известных получены следующие результаты. %s", rs.DetailedRoundCount, formatOptionalInt(rs.TotalRounds), formatObservedReviews(rs.Observed)))
	}

	if tot.UsageKnown && len(u.Cost.ByCurrency) > 0 {
		parts := make([]string, 0, len(u.Cost.ByCurrency))
		for _, c := range u.Cost.ByCurrency {
			parts = append(parts, formatCurrencyCost(c))
		}
		obs = append(obs, fmt.Sprintf("Подтверждённая стоимость по валютам%s (покрытие %d/%d ходов): %s.", usageScopeQualifier(tot, usageScope), u.Cost.ReportedTurns, u.Cost.TotalTurns, strings.Join(parts, "; ")))
	}
	return obs
}

// formatSharedRoleObservation reports the requests in which a role ran several
// model groups. Their results belong to none of those models alone.
func formatSharedRoleObservation(report *AnalysisReport) (string, bool) {
	shared := make(map[string]int)
	requests := 0
	for _, r := range report.Requests {
		seen := make(map[string]bool, len(r.Models))
		for _, m := range r.Models {
			if m.SharedRole && !seen[m.Role] {
				seen[m.Role] = true
				shared[m.Role]++
			}
		}
		if len(seen) > 0 {
			requests++
		}
	}
	if requests == 0 {
		return "", false
	}
	roles := make([]string, 0, len(shared))
	for role := range shared {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	parts := make([]string, 0, len(roles))
	for _, role := range roles {
		parts = append(parts, fmt.Sprintf("%s (%d)", roleLabelRU(role), shared[role]))
	}
	return fmt.Sprintf("В %d запрос(е/ах) одна роль работала с несколькими моделями: %s. Итоги этих запросов относятся ко всем их моделям и не приписываются одной.", requests, strings.Join(parts, ", ")), true
}

func modelsWithoutRequests(models []ModelBreakdown) bool {
	for _, m := range models {
		if !m.Requests.Known {
			return true
		}
	}
	return false
}

func hasReviewRework(report *AnalysisReport) bool {
	if intPtrVal(report.Totals.CardReturns) > 0 || report.ReviewSummary.Observed.FailedRounds > 0 {
		return true
	}
	for _, r := range report.Requests {
		if (!r.Reviews.DetailsComplete && intPtrVal(r.Reviews.RoundsRecorded) > 1) || r.ReturnTransitions > 0 {
			return true
		}
	}
	return false
}

func collectHypotheses(report *AnalysisReport) []string {
	var hyps []string
	if hasReviewRework(report) {
		hyps = append(hyps, "Гипотеза (требует проверки на полных отчётах и оконных срезах): повторные раунды ревью и возвраты карточек добавляют дополнительные ходы обеих ролей, а часть длинных циклов завершается блокировкой на лимите раундов без закрытия.")
	}
	if report.Totals.UsageKnown && report.Totals.Derived.CachedReadShareOfTotal != nil && *report.Totals.Derived.CachedReadShareOfTotal >= 0.85 {
		covQual := ""
		if !report.Totals.Derived.CachedReadCoverageKnown {
			covQual = " при неизвестном покрытии cached_read по ходам"
		}
		hyps = append(hyps, fmt.Sprintf("Гипотеза (требует проверки через model_calls и cost): высокое отношение cached_read_tokens / total_tokens (%.2f%%%s) может отражать многократное перечитывание кешируемого префикса в серии внутренних вызовов модели внутри хода ACP, а не автоматически «лишний контекст» или пропорциональную полную цену.", 100**report.Totals.Derived.CachedReadShareOfTotal, covQual))
	}
	if r, ok := maxDevPerTurnRequest(report.Requests); ok && *r.Developer.Derived.AvgTotalTokensPerTurn >= 1_000_000 && hasCompleteCounter(r.Developer.Usage.TotalTokens) {
		hyps = append(hyps, fmt.Sprintf("В запросе «%s» разработчик за %d ходов ACP расходовал в среднем %s total_tokens за ход. Проверьте по stats task и срезам времени, повлияли ли размер задания и повторные чтения репозитория.", r.Label, r.Developer.Usage.ACPTurns, formatOptionalFloat(r.Developer.Derived.AvgTotalTokensPerTurn, 0)))
	}
	if report.Totals.Reliability != nil && (report.Totals.Reliability.SetupOnlyAttempts > 0 || report.Totals.Reliability.FollowUpTurnsAfterFailure > 0 || report.Totals.Reliability.FailedStarts > 0 || report.Totals.Reliability.Timeouts > 0 || report.Totals.Reliability.Interruptions > 0) {
		hyps = append(hyps, "Гипотеза: сбои подготовки или прерванные ходы добавляют холостые попытки и повторные ходы после восстановления; их вклад следует отслеживать отдельно по setup_only_attempts и follow_up_turns_after_failure.")
	}
	if len(hyps) == 0 {
		hyps = append(hyps, "Недостаточно сравнительных данных для содержательных гипотез: требуется выборка из нескольких запросов с полными отчётами artelctl stats request и requests reviews.")
	}
	return hyps
}

func buildReworkRecommendationRationale(report *AnalysisReport) string {
	if report.CohortCompare != nil {
		cm := report.CohortCompare.MultiRoundBlocked
		if cm.TotalTokensShare != nil && *cm.TotalTokensShare > 0.50 && cm.TurnShare != nil && *cm.TurnShare > 0.50 {
			return fmt.Sprintf(
				"По измеренным данным на многораундовые/заблокированные запросы (%d шт.) пришлась основная доля расхода: %.2f%% total_tokens и %.2f%% ходов ACP (%s, %s; внешний расход самого revmux в artelctl stats не входит).",
				cm.Requests, 100**cm.TotalTokensShare, 100**cm.TurnShare, formatCohortRoundsPhrase(cm), formatCohortReturnsPhrase(cm),
			)
		}
	}
	roundsText := "раундов revmux: нет данных"
	if report.ReviewSummary.TotalRounds != nil {
		roundsText = fmt.Sprintf("наблюдаемых раундов: %d, failed: %s", *report.ReviewSummary.TotalRounds, formatOptionalInt(report.ReviewSummary.FailedRounds))
	}
	return fmt.Sprintf(
		"В выборке зафиксированы повторные/неудачные раунды revmux и/или возвраты карточек (%s, %s, блокировок: %d), однако изолированный расход на исправления и доля многораундовых циклов в общем расходе по этим данным не доказаны (внешний расход самого revmux в artelctl stats не входит).",
		roundsText, formatCardReturnsPhrase(report.Totals), report.Totals.BlockedRequests,
	)
}

func collectRecommendations(report *AnalysisReport) []Recommendation {
	var recs []Recommendation
	nextPriority := 1

	// Priority 1: Multi-round revmux / rework reduction when observed.
	if hasReviewRework(report) {
		recs = append(recs, Recommendation{
			Priority:   nextPriority,
			Title:      "Сокращение повторных раундов revmux и возвратов карточек через пред-ревью чек-лист и узкий скоуп диффа",
			Rationale:  buildReworkRecommendationRationale(report),
			Hypothesis: "Обязательная локальная самопроверка разработчика/координатора по типовым блокирующим классам замечаний (граничные случаи CLI/путей, контракты, гонки, полный прогон локальных гейтов до request-review) снизит среднее число раундов revmux и возвратов карточек.",
			Action:     "Провести контролируемую серию из 4–6 сопоставимых запросов с единым пред-ревью чек-листом в задании запроса (без изменения ядра, планировщика, лимитов revmux и без автопереключения моделей), сохраняя после каждого запроса полный пакет отчётов.",
			Criteria: ExperimentCriteria{
				PrimaryMetrics: []string{
					"Доля запросов, закрытых с 1-го раунда revmux (first-round close rate)",
					"Среднее число раундов revmux и возвратов карточек (rework_returns) на запрос",
					"Суммарные total_tokens, раздельные счётчики input/output/cached_write/thought (при наличии) и число ходов ACP на закрытый запрос",
				},
				QualityGuardrail: []string{
					"Ноль обходов revmux и сохранение текущего лимита раундов",
					"Отсутствие роста числа дефектов, найденных после закрытия, и обязательное прохождение make check",
					"Отсутствие искусственного дробления или снижения полноты тестов ради ускорения",
				},
				NextCheck:    "Сохранять для каждого запроса artelctl stats request, artelctl requests reviews (все страницы) и срез stats request --from <round1_finished_at> при любом возврате.",
				NoAutoChange: "Ничего автоматически не менять в планировщике, лимитах revmux, промптах ядра или подборе моделей до подтверждения на контрольной серии.",
			},
		})
		nextPriority++
	}

	// Priority 2: Instrumentation & telemetry completeness before touching models/prompts.
	if len(report.Completeness.Gaps) > 0 {
		areas := make([]string, 0, len(report.Completeness.Gaps))
		for _, g := range report.Completeness.Gaps {
			areas = append(areas, g.Area)
		}
		recs = append(recs, Recommendation{
			Priority:   nextPriority,
			Title:      "Закрытие пробелов атрибуции и сбор полного офлайн-пакета метрик до изменений моделей",
			Rationale:  fmt.Sprintf("В текущем наборе зафиксированы пробелы атрибуции (%d): %s.", len(areas), strings.Join(areas, "; ")),
			Hypothesis: "Регулярная выгрузка полного набора уже существующих отчётов Artel (и отдельной сводки revmux без смешения с acp_turns) позволит точнее атрибутировать расход по этапам, карточкам, валютам и периодам исправлений без изменения схемы SQLite, API или ACP.",
			Action:     "Внедрить в ручной протокол пилота выгрузку комплекта JSON-отчётов после каждого запроса (stats request, stats agents, requests reviews со всеми страницами, при возвратах — парные окна --to/--from по finished_at раунда 1) и запускать artel-efficiency поверх сохранённого каталога.",
			Criteria: ExperimentCriteria{
				PrimaryMetrics: []string{
					"Покрытие входных полей (input/output/cached_read/cached_write/thought/total_tokens, effort, waits, stage_time) = 100% ходов, где адаптер отдаёт поля",
					"100% раундов revmux с сохранёнными timestamps, профилем, gating_count и статусом sources.degraded",
					"Наличие непересекающихся окон [from, to) «до раунда 1» и «после раунда 1» для каждого запроса с возвратами",
				},
				QualityGuardrail: []string{
					"Нулевое влияние на время выполнения и поведение агентов (выгрузка строго постфактум и офлайн)",
					"Никаких диалогов, секретов, путей профилей или токенов авторизации в сохранённых аналитических пакетах",
				},
				NextCheck:    "Снять полный пакет на 2–3 новых пилотных запросах и повторно прогнать artel-efficiency --format markdown.",
				NoAutoChange: "Не менять SQLite, HTTP API, адаптеры ACP или планировщик до оценки полных выгрузок уже существующих метрик.",
			},
		})
		nextPriority++
	}

	// Priority 3: Heavy developer turns / context & decomposition discipline.
	if dev := findRole(report.Roles, "developer"); dev != nil && dev.TotalTokensShare != nil && *dev.TotalTokensShare >= 0.70 {
		scopeQual := usageScopeQualifier(report.Totals, report.Scope.UsageSourceScope)
		rationale := fmt.Sprintf("Разработчик формирует %.1f%% total_tokens при %.1f%% ходов ACP%s", 100**dev.TotalTokensShare, 100*derefFloat(dev.TurnShare), scopeQual)
		if outlier, ok := maxDevPerTurnRequest(report.Requests); ok {
			rationale += fmt.Sprintf("; максимальный средний расход разработчика на один ход ACP — %s total_tokens/ход (запрос «%s»)", formatOptionalFloat(outlier.Developer.Derived.AvgTotalTokensPerTurn, 0), outlier.Label)
		}
		rationale += "."
		recs = append(recs, Recommendation{
			Priority:   nextPriority,
			Title:      "Профилирование и ограничение разрастания «тяжёлых» ходов разработчика на сложных карточках",
			Rationale:  rationale,
			Hypothesis: "На сложных задачах разбиение на 2–3 независимые/последовательные проверяемые карточки с явными точками приёмки и точным указанием затрагиваемых файлов сократит число внутренних итераций поиска/пересборки внутри одного длинного хода ACP и уменьшит накопление кеш-чтений.",
			Action:     "После сбора полных данных по model_calls/input/output/cost сравнить на парных сложных задачах 1 крупную карточку против 2–3 сфокусированных карточек с явным контрактом, не меняя модели и роли.",
			Criteria: ExperimentCriteria{
				PrimaryMetrics: []string{
					"total_tokens и раздельные счётчики input/output/cached_write/thought (при наличии) на закрытый запрос (суммарно по обеим ролям, чтобы учесть накладные расходы координатора)",
					"Медиана и максимум total_tokens на один ход ACP разработчика",
					"Активное время работы (effort.developer.total_ms) и общее lead_time_ms запроса",
				},
				QualityGuardrail: []string{
					"Рост числа ходов координатора не должен съедать экономию разработчика или увеличивать число возвратов с ревью",
					"Доля карточек, принятых с первого раза (first_pass_acceptance_rate), не снижается",
				},
				NextCheck:    "Сопоставить per-card stats task и stats request (общий итог обеих ролей) на 2 однокарточных и 2 многокарточных запросах сопоставимого размера.",
				NoAutoChange: "Не внедрять жёстких лимитов токенов/ходов и не менять модели ролей автоматически до подтверждения снижения суммарного расхода и реальной цены.",
			},
		})
	}
	return recs
}

func findRole(roles []RoleBreakdown, name string) *RoleBreakdown {
	for i := range roles {
		if roles[i].Role == name {
			return &roles[i]
		}
	}
	return nil
}

func maxDevPerTurnRequest(reqs []RequestAnalysis) (RequestAnalysis, bool) {
	var best RequestAnalysis
	found := false
	for _, r := range reqs {
		if !r.Developer.UsageKnown || r.Developer.Usage == nil || r.Developer.Derived.AvgTotalTokensPerTurn == nil || r.Developer.Usage.ACPTurns == 0 {
			continue
		}
		if !found || *r.Developer.Derived.AvgTotalTokensPerTurn > *best.Developer.Derived.AvgTotalTokensPerTurn {
			best = r
			found = true
		}
	}
	return best, found
}

func derefFloat(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}
