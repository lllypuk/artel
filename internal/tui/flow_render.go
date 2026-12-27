package tui

import (
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/store"
)

func formatFlowFooter(f *FlowViewState, width int) string {
	var full, compact string
	switch {
	case f == nil || f.Mode == FlowModeSummary:
		full = " ↑/↓ показатель · Enter список · d/w день/неделя · p проект · r обновить · Esc назад · q выход"
		compact = " ↑/↓ · Enter · d/w · p · r · Esc"
	case f.Mode == FlowModeList:
		full = " ↑/↓ задача · Enter история · n/b стр. · r обновить · Esc сводка · q выход"
		compact = " ↑/↓ · Enter · n/b · r · Esc"
	default:
		full = " ↑/↓ попытка · Enter отчёт запроса · r обновить · Esc список · q выход"
		compact = " ↑/↓ · Enter · r · Esc"
	}
	if DisplayWidth(full) <= width {
		return full
	}
	return compact
}

func renderFlowBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	f := cur.Flow
	if f == nil || f.ProjectID == "" {
		lines := []styledLine{
			{text: " Поток задач", style: ansiBoldCyn},
			{text: " Нет активных проектов для отчёта потока.", style: ansiDim},
		}
		return padBodyLines(lines, bodyHeight)
	}
	var all []styledLine
	title := fmt.Sprintf(" Поток · %s · шаг: %s", flowProjectLabel(f), flowBucketLabel(f.Bucket))
	if f.Report != nil {
		title += fmt.Sprintf(" · TZ: %s", f.Report.Window.Timezone)
	}
	all = append(all, styledLine{text: title, style: ansiBoldCyn})
	if f.StaleNotice != "" {
		all = append(all, styledLine{text: " ! " + f.StaleNotice, style: ansiBoldYel})
	}
	if f.LoadError != "" {
		all = append(all, styledLine{text: " ! " + f.LoadError, style: ansiBoldRed})
	}
	if f.Loading && f.Report == nil {
		all = append(all, styledLine{text: " Загрузка среза потока…", style: ansiDim})
		return padBodyLines(all, bodyHeight)
	}
	if f.Report == nil {
		all = append(all, styledLine{text: " Нет данных потока (нажмите r для обновления).", style: ansiDim})
		return padBodyLines(all, bodyHeight)
	}

	selectedLine := -1
	switch f.Mode {
	case FlowModeSummary:
		all = append(all, renderFlowSummaryLines(f, width)...)
	case FlowModeList:
		if !f.hasFreshLoadedData() {
			all = append(all, styledLine{text: " Загрузка списка задач…", style: ansiDim})
			break
		}
		headerCount := len(all) + 1 // title + notices + list header line
		listLines := renderFlowListLines(f)
		all = append(all, listLines...)
		if f.currentListRowCount() > 0 {
			selectedLine = headerCount + f.SelectedIdx
		}
	case FlowModeUnit:
		if !f.hasFreshLoadedData() {
			all = append(all, styledLine{text: " Загрузка истории задачи…", style: ansiDim})
			break
		}
		all = append(all, renderFlowUnitLines(f)...)
	}
	if selectedLine >= 0 && bodyHeight > 0 {
		if selectedLine < cur.Scroll {
			cur.Scroll = selectedLine
		} else if selectedLine >= cur.Scroll+bodyHeight {
			cur.Scroll = selectedLine - bodyHeight + 1
		}
	}
	return sliceScrolledLines(all, cur, bodyHeight)
}

func renderFlowSummaryLines(f *FlowViewState, width int) []styledLine {
	rep := f.Report
	sum := rep.Summary
	lines := []styledLine{
		{text: fmt.Sprintf(" Окно: %s .. %s (as_of %s)", shortFlowTS(rep.Window.From), shortFlowTS(rep.Window.To), shortFlowTS(rep.Window.AsOf)), style: ansiDim},
	}

	switch {
	case sum.StateCounts.Total == 0 && sum.UnlinkedRequests == 0:
		lines = append(lines, styledLine{text: " Нет данных потока за выбранный период.", style: ansiDim})
	case sum.Throughput.Total == 0:
		lines = append(lines, styledLine{text: fmt.Sprintf(" Поставок: 0 (нет поставок) · WIP: %d · Вход: %d · Отменено: %d · Без связи: %d",
			sum.WIP, sum.StateCounts.Incoming, sum.StateCounts.Cancelled, sum.UnlinkedRequests)})
	default:
		lines = append(lines, styledLine{text: fmt.Sprintf(" Поставки: %d (лок:%d ветка:%d внеш:%d) · Лидтайм мед.: %s (%s..%s)",
			sum.Throughput.Total, sum.Throughput.LocalAcceptance, sum.Throughput.TargetBranch, sum.Throughput.ExternalAssisted,
			fmtFlowOptFloatMS(sum.LeadTime.All.MedianMS), fmtFlowOptMS(sum.LeadTime.All.MinMS), fmtFlowOptMS(sum.LeadTime.All.MaxMS)), style: ansiBoldGrn})
		lines = append(lines, styledLine{text: fmt.Sprintf(" WIP: %d (в работе:%d ждёт поставки:%d) · Возраст WIP: %s · До старта: %s",
			sum.WIP, sum.StateCounts.InProgress, sum.StateCounts.AwaitingDelivery,
			fmtFlowOptFloatMS(sum.OpenWIPAgeMS.AvgMS), fmtFlowOptFloatMS(sum.WaitToStartMS.AvgMS))})
	}

	w := sum.Waits
	lines = append(lines, styledLine{text: fmt.Sprintf(" Ожидания: реш.%s блок.%s пров.%s пост.%s · реш+пров:%s (пересеч.%s)",
		fmtFlowMS(w.DecisionWaitMS), fmtFlowMS(w.BlockWaitMS), fmtFlowMS(w.CheckWaitMS), fmtFlowMS(w.DeliveryWaitMS),
		fmtFlowMS(w.DecisionAndCheckCombinedMS), fmtFlowMS(w.DecisionAndCheckOverlapMS))})
	lines = append(lines, styledLine{text: fmt.Sprintf(" Участники: чел.%s иниц.%s неизв.%s · Автономность: %d/%d · Внеш.доля: %d/%d",
		fmtFlowMS(w.HumanResponderWaitMS), fmtFlowMS(w.InitiatorResponderWaitMS), fmtFlowMS(w.UnknownResponderWaitMS),
		sum.Autonomy.AutonomousAccepted, sum.Autonomy.LinkedRequestsCreated,
		sum.Autonomy.ExternalAssistedDeliveredUnits, sum.Autonomy.DeliveredUnitsInWindow), style: ansiDim})

	lines = append(lines, styledLine{text: " Серия (поставки / CFD: Вход|Раб|Жд|Пост|Отм):", style: ansiBold})
	barW := max(4, min(12, width-48))
	startIdx := max(0, len(rep.Series)-7)
	for _, b := range rep.Series[startIdx:] {
		bar := strings.Repeat("#", min(barW, b.Throughput.Total))
		if bar == "" {
			bar = "."
		}
		lines = append(lines, styledLine{
			text: fmt.Sprintf("  %s [%s] пост:%d  CFD %d|%d|%d|%d|%d",
				b.Label, bar, b.Throughput.Total,
				b.CFD.Incoming, b.CFD.InProgress, b.CFD.AwaitingDelivery, b.CFD.Delivered, b.CFD.Cancelled),
		})
	}

	lines = append(lines, styledLine{text: " Перейти к списку (Enter):", style: ansiBold})
	for i, opt := range flowIndicatorOptions {
		prefix := "   "
		style := ""
		if i == f.IndicatorIdx {
			prefix = " > "
			style = ansiReverse
		}
		lines = append(lines, styledLine{
			text:  fmt.Sprintf("%s%s (%d)", prefix, opt.Label, flowIndicatorCount(sum, opt.Kind)),
			style: style,
		})
	}
	return lines
}

func renderFlowListLines(f *FlowViewState) []styledLine {
	list := f.Report.List
	if list == nil {
		return []styledLine{{text: " Список не загружен (нажмите r).", style: ansiDim}}
	}
	pageInfo := fmt.Sprintf(" Список: %s · всего: %d · показаны: %d", list.Kind, list.Total, f.currentListRowCount())
	if list.NextCursor != nil && *list.NextCursor != "" {
		pageInfo += " · есть след. стр. (n)"
	}
	if len(f.CursorStack) > 0 {
		pageInfo += " · пред. стр. (b)"
	}
	lines := []styledLine{{text: pageInfo, style: ansiBold}}

	if list.Kind == store.FlowListUnlinked {
		if len(list.UnlinkedRequests) == 0 {
			return append(lines, styledLine{text: " Нет запросов без связи.", style: ansiDim})
		}
		for i, rq := range list.UnlinkedRequests {
			prefix, style := "   ", ""
			if i == f.SelectedIdx {
				prefix, style = " > ", ansiReverse
			}
			lines = append(lines, styledLine{
				text:  fmt.Sprintf("%s%s · %s · создан %s", prefix, shortFlowID(rq.RequestID), rq.State, shortFlowTS(rq.CreatedAt)),
				style: style,
			})
		}
		return lines
	}

	if len(list.Items) == 0 {
		return append(lines, styledLine{text: " Нет задач в выбранной категории.", style: ansiDim})
	}
	for i, it := range list.Items {
		prefix, style := "   ", ""
		if i == f.SelectedIdx {
			prefix, style = " > ", ansiReverse
		}
		stages := "-"
		if len(it.ActiveCardStages) > 0 {
			stages = strings.Join(it.ActiveCardStages, ",")
		}
		reasons := "-"
		if len(it.WaitReasons) > 0 {
			reasons = strings.Join(it.WaitReasons, ",")
		}
		extra := ""
		switch {
		case it.State == store.FlowUnitStateAwaitingDelivery && it.AwaitingSince != nil:
			extra = " принят:" + shortFlowTS(*it.AwaitingSince)
		case it.State == store.FlowUnitStateDelivered && it.LeadTimeMS != nil:
			extra = " лидтайм:" + fmtFlowMS(*it.LeadTimeMS)
		case it.AccountingCancelledOpen:
			extra = " [учёт отменён, запрос открыт]"
		}
		lines = append(lines, styledLine{
			text: fmt.Sprintf("%s%s [%s] возр:%s стад:%s жд:%s%s",
				prefix, shortFlowID(it.UnitID), it.State, fmtFlowOptMS(it.AgeMS), stages, reasons, extra),
			style: style,
		})
	}
	return lines
}

func renderFlowUnitLines(f *FlowViewState) []styledLine {
	u := f.Report.Unit
	if u == nil {
		return []styledLine{{text: " История единицы не загружена.", style: ansiDim}}
	}
	it := u.Item
	lines := []styledLine{
		{text: fmt.Sprintf(" Задача %s · статус: %s · граница: %s %s", shortFlowID(it.UnitID), it.State, it.Boundary, it.TargetBranch), style: ansiBold},
		{text: fmt.Sprintf(" Поступление: %s · Обязательство: %s · Возраст: %s · Лидтайм: %s",
			shortFlowTS(it.ArrivedAt), fmtFlowOptTS(it.CommittedAt), fmtFlowOptMS(it.AgeMS), fmtFlowOptMS(it.LeadTimeMS))},
		{text: fmt.Sprintf(" Стадии карточек: %s · Причины ожидания: %s · Действие: %s",
			joinOrDash(it.ActiveCardStages), joinOrDash(it.WaitReasons), strOrDash(it.RequiredAction))},
		{text: fmt.Sprintf(" Ожидания: реш.%s блок.%s пров.%s пост.%s · пересеч.%s · внеш.помощь:%v",
			fmtFlowMS(it.Waits.DecisionWaitMS), fmtFlowMS(it.Waits.BlockWaitMS), fmtFlowMS(it.Waits.CheckWaitMS),
			fmtFlowMS(it.Waits.DeliveryWaitMS), fmtFlowMS(it.Waits.DecisionAndCheckOverlapMS), it.ExternalAssisted), style: ansiDim},
		{text: " Попытки (Enter → отчёт запроса):", style: ansiBold},
	}
	for i, a := range u.Attempts {
		prefix, style := "   ", ""
		if i == f.AttemptIdx {
			prefix, style = " > ", ansiReverse
		}
		lines = append(lines, styledLine{
			text: fmt.Sprintf("%s#%d %s [%s] rework:%d unblk:%d rev:%d extChk:%d",
				prefix, a.AttemptSeq, shortFlowID(a.RequestID), a.State, a.ReworkReturns, a.UnblockCount, a.ReviewRounds, len(a.ExternalChecks)),
			style: style,
		})
	}
	return lines
}

func flowIndicatorCount(sum store.FlowSummary, kind string) int {
	switch kind {
	case store.FlowListWIP:
		return sum.WIP
	case store.FlowListAwaitingDelivery:
		return sum.StateCounts.AwaitingDelivery
	case store.FlowListDelivered:
		return sum.Throughput.Total
	case store.FlowListIncoming:
		return sum.StateCounts.Incoming
	case store.FlowListCancelled:
		return sum.StateCounts.Cancelled
	case store.FlowListUnlinked:
		return sum.UnlinkedRequests
	default:
		return sum.StateCounts.Total
	}
}

func flowProjectLabel(f *FlowViewState) string {
	if f.ProjectName != "" {
		return f.ProjectName
	}
	return shortFlowID(f.ProjectID)
}

func flowBucketLabel(bucket string) string {
	if bucket == store.FlowBucketWeek {
		return "неделя"
	}
	return "день"
}

func shortFlowID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func shortFlowTS(raw string) string {
	if len(raw) >= 16 {
		return raw[:16]
	}
	return raw
}

func fmtFlowOptTS(raw *string) string {
	if raw == nil || *raw == "" {
		return "-"
	}
	return shortFlowTS(*raw)
}

func fmtFlowMS(ms int64) string {
	if ms < 60_000 {
		return fmt.Sprintf("%ds", ms/1000)
	}
	mins := ms / 60_000
	if mins < 60 {
		return fmt.Sprintf("%dm", mins)
	}
	return fmt.Sprintf("%dh%dm", mins/60, mins%60)
}

func fmtFlowOptMS(ms *int64) string {
	if ms == nil {
		return "-"
	}
	return fmtFlowMS(*ms)
}

func fmtFlowOptFloatMS(ms *float64) string {
	if ms == nil {
		return "-"
	}
	return fmtFlowMS(int64(*ms))
}

func joinOrDash(v []string) string {
	if len(v) == 0 {
		return "-"
	}
	return strings.Join(v, ",")
}

func strOrDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func padBodyLines(lines []styledLine, bodyHeight int) []styledLine {
	if len(lines) > bodyHeight {
		return lines[:bodyHeight]
	}
	for len(lines) < bodyHeight {
		lines = append(lines, styledLine{})
	}
	return lines
}
