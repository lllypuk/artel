package tui

import (
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

func formatMergeTrainFooter(m *MergeTrainViewState, width int) string {
	var candidates []string
	if m != nil && m.Mode == MergeTrainModeItem {
		candidates = []string{
			" ↑/↓ прокрутка · PgUp/Dn страница · Enter детали запроса · Esc к очереди · r обновить · ? справка · q выход",
			" ↑/↓ прокр. · Enter запрос · Esc очередь · r · ? · q",
		}
	} else {
		candidates = []string{
			" ↑/↓ выбор · Enter детали MR · f/p проект · Esc назад · r обновить · ? справка · q выход",
			" ↑/↓ выбор · Enter детали · f проект · Esc назад · r · ? · q",
			" ↑/↓ · Enter · f · Esc · r · q",
		}
	}
	for _, c := range candidates {
		if DisplayWidth(c) <= width {
			return c
		}
	}
	return candidates[len(candidates)-1]
}

func renderMergeTrainBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	m := cur.MergeTrain
	if m == nil {
		return []styledLine{{text: "  Нет данных очереди MR.", style: ansiDim}}
	}
	if m.Mode == MergeTrainModeItem {
		return renderMergeTrainItemBody(s, cur, m, width, bodyHeight)
	}
	return renderMergeTrainQueueBody(s, cur, m, width, bodyHeight)
}

func renderMergeTrainQueueBody(s *State, cur *ViewFrame, m *MergeTrainViewState, width, bodyHeight int) []styledLine {
	projLabel := m.ProjectName
	if projLabel == "" {
		projLabel = kanbanProjectName(s, nil, m.ProjectID)
	}
	header := fmt.Sprintf(" ОЧЕРЕДЬ MR · Проект: %s", SanitizeInline(projLabel))
	if m.Queue != nil {
		header += fmt.Sprintf(" · Задач: %d", len(m.Queue.Items))
	}
	all := []styledLine{{text: header, style: ansiBoldCyn}}
	all = appendMergeTrainStatusBanners(all, m)

	if m.Loading && m.Queue == nil {
		all = append(all, styledLine{}, styledLine{text: "  Загрузка очереди MR…", style: ansiYellow})
		return sliceScrolledLines(all, cur, bodyHeight)
	}
	if m.Queue == nil {
		all = append(all, styledLine{}, styledLine{text: "  Нет данных очереди MR (нажмите r для обновления).", style: ansiDim})
		return sliceScrolledLines(all, cur, bodyHeight)
	}

	all = appendMergeTrainRuntimeSummary(all, m.Queue)
	all = appendMergeTrainPlansSummary(all, m.Queue)

	if len(m.Queue.Items) == 0 {
		all = append(all, styledLine{}, styledLine{
			text:  "  Очередь MR пуста. Поставить задачу в очередь: artelctl merge-train enqueue …",
			style: ansiDim,
		})
		return sliceScrolledLines(all, cur, bodyHeight)
	}

	m.reconcileSelection()
	all = append(all, styledLine{}, styledLine{text: " Позиции очереди (Enter — подробности, попытки и тайминги):", style: ansiBold})
	selectedLine := -1
	for i, it := range m.Queue.Items {
		if i == m.SelectedIdx {
			selectedLine = len(all)
		}
		all = append(all, renderMergeTrainQueueItemLines(it, i == m.SelectedIdx, s.Secret)...)
	}
	if selectedLine >= 0 && bodyHeight > 0 {
		if selectedLine < cur.Scroll {
			cur.Scroll = selectedLine
		} else if selectedLine+1 >= cur.Scroll+bodyHeight {
			cur.Scroll = max(0, selectedLine+2-bodyHeight)
		}
	}
	return sliceScrolledLines(all, cur, bodyHeight)
}

func appendMergeTrainStatusBanners(lines []styledLine, m *MergeTrainViewState) []styledLine {
	switch {
	case m.LoadError != "":
		lines = append(lines, styledLine{text: " ! " + m.LoadError, style: ansiBoldRed})
	case m.RefreshError != "":
		lines = append(lines, styledLine{text: " ! " + m.RefreshError + " (показаны прежние данные)", style: ansiBoldYel})
	case m.Stale:
		lines = append(lines, styledLine{text: " ! Показаны прежние данные очереди MR — ожидание обновления…", style: ansiYellow})
	}
	return lines
}

func appendMergeTrainRuntimeSummary(lines []styledLine, q *domain.MergeTrainQueueView) []styledLine {
	scope := "внешняя поставка выключена (локальная проверка Git)"
	style := ansiDim
	if q.RuntimeExternalDeliveryEnabled {
		scope = "внешняя поставка включена (" + SanitizeInline(q.RuntimeDeliveryScope) + ")"
		style = ansiGreen
	}
	lines = append(lines, styledLine{text: " Режим: " + scope, style: style})
	if q.FrozenByItemID != "" {
		lines = append(lines, styledLine{
			text:  " ! Очередь заморожена из-за неизвестного исхода merge элемента " + ShortID(q.FrozenByItemID) + " — требуется сверка.",
			style: ansiBoldRed,
		})
	}
	return lines
}

func appendMergeTrainPlansSummary(lines []styledLine, q *domain.MergeTrainQueueView) []styledLine {
	if len(q.Plans) == 0 {
		return lines
	}
	lines = append(lines, styledLine{}, styledLine{text: " Прогресс планов (отдельно от приёмки плана):", style: ansiBold})
	for _, p := range q.Plans {
		text, style := formatMergeTrainPlanProgressLine(p, q.TargetBranch)
		lines = append(lines, styledLine{text: "  " + text, style: style})
	}
	return lines
}

func formatMergeTrainPlanProgressLine(p domain.MergeTrainPlanProgress, targetBranch string) (string, string) {
	target := p.TargetBranch
	if target == "" {
		target = targetBranch
	}
	if target == "" {
		target = domain.DefaultDeliveryTargetBranch
	}
	status := "план не принят"
	style := ansiYellow
	if p.PlanAccepted {
		status = "план принят"
		style = ansiBoldGrn
	}
	return fmt.Sprintf("План %s: %d из %d в %s · %s", ShortID(p.GroupID), p.MergedTasks, p.TotalTasks, SanitizeInline(target), status), style
}

func renderMergeTrainQueueItemLines(it domain.MergeTrainItem, selected bool, secret string) []styledLine {
	prefix := "  "
	if selected {
		prefix = "▸ "
	}
	pos := "[—]"
	if it.State == domain.MergeTrainStateMerged {
		pos = "[✓]"
	} else if it.QueuePosition > 0 {
		pos = fmt.Sprintf("#%d", it.QueuePosition)
	}
	label := domain.FormatMergeTrainBoardLabel(it)
	target := it.TargetBranch
	if target == "" {
		target = domain.DefaultDeliveryTargetBranch
	}
	head := fmt.Sprintf("%s%s %s → %s · %s", prefix, pos, ShortID(it.ID), SanitizeInline(target), SanitizeInline(RedactSecret(label, secret)))
	headStyle := mergeTrainStateStyle(it.State)
	if selected {
		headStyle = ansiReverse
	}

	var meta []string
	meta = append(meta, "запрос "+ShortID(it.CurrentRequestID))
	if it.BaseRevision != "" {
		meta = append(meta, "база "+ShortID(it.BaseRevision))
	}
	meta = append(meta, fmt.Sprintf("пров:%s рев:%s", boolMarkRU(it.ChecksPassed), boolMarkRU(it.ReviewPassed)))
	if it.CIStatus != "" && it.CIStatus != domain.MergeTrainCINone {
		meta = append(meta, "CI:"+mergeTrainCIStatusRU(it.CIStatus))
	}
	if it.MergedRevision != "" {
		meta = append(meta, "merge "+ShortID(it.MergedRevision))
	}
	if it.BlockedByMRIID != "" {
		meta = append(meta, "ждёт "+SanitizeInline(it.BlockedByMRIID))
	} else if it.BlockedByItemID != "" {
		meta = append(meta, "ждёт "+ShortID(it.BlockedByItemID))
	}
	sub := "     " + strings.Join(meta, " · ")
	return []styledLine{
		{text: head, style: headStyle},
		{text: sub, style: ansiDim},
	}
}

func renderMergeTrainItemBody(s *State, cur *ViewFrame, m *MergeTrainViewState, width, bodyHeight int) []styledLine {
	all := []styledLine{{
		text:  " ДЕТАЛИ ЭЛЕМЕНТА ОЧЕРЕДИ MR · " + ShortID(m.SelectedID),
		style: ansiBoldCyn,
	}}
	all = appendMergeTrainStatusBanners(all, m)
	if m.Loading && !m.hasLoadedDetail() {
		all = append(all, styledLine{}, styledLine{text: "  Загрузка деталей элемента очереди MR…", style: ansiYellow})
		return sliceScrolledLines(all, cur, bodyHeight)
	}
	if !m.hasLoadedDetail() {
		all = append(all, styledLine{}, styledLine{text: "  Нет данных элемента (нажмите r для повтора или Esc назад).", style: ansiDim})
		return sliceScrolledLines(all, cur, bodyHeight)
	}

	det := m.Detail
	it := det.Item
	all = appendMergeTrainItemOverview(all, it, det.PlanProgress, width, s.Secret)
	all = appendMergeTrainItemChecksAndTimings(all, it, s.Secret)
	all = appendMergeTrainItemRecovery(all, det.Recovery, width, s.Secret)
	all = appendMergeTrainItemAttempts(all, det.Attempts, s.Secret)
	all = appendMergeTrainItemIntents(all, det.Intents, s.Secret)
	all = appendMergeTrainItemRevisions(all, det.Revisions)
	return sliceScrolledLines(all, cur, bodyHeight)
}

func appendMergeTrainItemOverview(lines []styledLine, it domain.MergeTrainItem, plan *domain.MergeTrainPlanProgress, width int, secret string) []styledLine {
	label := domain.FormatMergeTrainBoardLabel(it)
	lines = append(lines,
		styledLine{text: " Статус: " + SanitizeInline(RedactSecret(label, secret)) + " (" + string(it.State) + ")", style: mergeTrainStateStyle(it.State)},
		styledLine{text: fmt.Sprintf(" Запрос: %s (рев. #%d) · Целевая ветка: %s · Ветка MR: %s",
			ShortID(it.CurrentRequestID), it.RevisionSeq, SanitizeInline(it.TargetBranch), SanitizeInline(it.DeliveryBranch))},
	)
	if it.MRIID != "" || it.MRURL != "" {
		mrLine := " MR: " + firstNonEmpty(SanitizeInline(it.MRIID), ShortID(it.MRID))
		if it.MRState != "" {
			mrLine += " [" + string(it.MRState) + "]"
		}
		if it.MRURL != "" {
			mrLine += " · " + SanitizeInline(RedactSecret(it.MRURL, secret))
		}
		for _, wl := range WrapText(mrLine, max(16, width-1)) {
			lines = append(lines, styledLine{text: " " + wl, style: ansiCyan})
		}
	}
	if it.QueuePosition > 0 && it.State != domain.MergeTrainStateMerged {
		lines = append(lines, styledLine{text: fmt.Sprintf(" Позиция в очереди: #%d", it.QueuePosition), style: ansiDim})
	}
	if it.BlockedByMRIID != "" || it.BlockedByItemID != "" {
		dep := it.BlockedByMRIID
		if dep == "" {
			dep = ShortID(it.BlockedByItemID)
		}
		lines = append(lines, styledLine{text: " Зависимость: ждёт " + SanitizeInline(dep), style: ansiYellow})
	}
	if it.WaitReason != "" {
		lines = append(lines, styledLine{text: " Причина ожидания: " + SanitizeInline(it.WaitReason), style: ansiYellow})
	}
	if it.BlockReason != "" {
		lines = append(lines, styledLine{text: " Причина блокировки: " + SanitizeInline(it.BlockReason), style: ansiRed})
	}
	lines = append(lines, styledLine{
		text: fmt.Sprintf(" Ревизии (поколение #%d): база=%s · запрос=%s · кандидат=%s",
			it.CandidateGen, shortSHAOrDash(it.BaseRevision), shortSHAOrDash(it.SourceRequestRevision), shortSHAOrDash(it.AssembledRevision)),
		style: ansiDim,
	})
	if it.MergedRevision != "" {
		mergedLine := " Итоговый merge SHA: " + ShortID(it.MergedRevision)
		if it.MergedAt != "" {
			mergedLine += " (" + shortFlowTS(it.MergedAt) + ")"
		}
		lines = append(lines, styledLine{text: mergedLine, style: ansiBoldGrn})
	}
	if plan != nil {
		pt, ps := formatMergeTrainPlanProgressLine(*plan, it.TargetBranch)
		lines = append(lines, styledLine{text: " " + pt, style: ps})
	}
	return lines
}

func appendMergeTrainItemChecksAndTimings(lines []styledLine, it domain.MergeTrainItem, secret string) []styledLine {
	lines = append(lines,
		styledLine{},
		styledLine{text: " Проверки, ревью и CI:", style: ansiBold},
		styledLine{text: fmt.Sprintf("  Локальные проверки: %s · Ревью задачи: %s (обязательно: %s)",
			boolMarkRU(it.ChecksPassed), boolMarkRU(it.ReviewPassed), boolMarkRU(it.ReviewRequired))},
	)
	if it.ChecksSummary != "" {
		lines = append(lines, styledLine{text: "  Сводка проверок: " + SanitizeInline(RedactSecret(it.ChecksSummary, secret)), style: ansiDim})
	}
	if it.EpicCheckRequired {
		lines = append(lines, styledLine{text: fmt.Sprintf("  Сквозная проверка плана (%s): %s · Итоговое ревью плана: %s",
			firstNonEmpty(SanitizeInline(it.PlanFinalCheckProfile), "default"),
			boolMarkRU(it.EpicCheckPassed), boolMarkRU(it.EpicReviewPassed))})
	}
	ciLine := fmt.Sprintf("  CI: %s (база=%s · вершина=%s)",
		mergeTrainCIStatusRU(it.CIStatus), shortSHAOrDash(it.CIBaseRevision), shortSHAOrDash(it.CIHeadRevision))
	lines = append(lines, styledLine{text: ciLine})

	t := it.Timings
	lines = append(lines,
		styledLine{},
		styledLine{text: " Раздельные длительности:", style: ansiBold},
		styledLine{text: fmt.Sprintf("  Разработка: %s · Лок. проверки: %s · Ревью: %s · CI: %s · Ожидание очереди: %s",
			FormatDurationMS(&t.DevMS), FormatDurationMS(&t.LocalChecksMS), FormatDurationMS(&t.ReviewMS),
			FormatDurationMS(&t.CIMS), FormatDurationMS(&t.QueueWaitMS))},
		styledLine{
			text: fmt.Sprintf(" Права Epic 8: publish=%v · create_mr=%v · merge=%v · внешняя поставка=%v",
				it.EffectivePermissions.PublishBranch, it.EffectivePermissions.CreatePullRequest,
				it.EffectivePermissions.MergeTargetBranch, it.RuntimeExternalDeliveryEnabled),
			style: ansiDim,
		},
	)
	return lines
}

func appendMergeTrainItemRecovery(lines []styledLine, rec *domain.MergeTrainRecoveryGuide, width int, secret string) []styledLine {
	if rec == nil {
		return lines
	}
	lines = append(lines,
		styledLine{},
		styledLine{text: " ! ТРЕБУЕТСЯ СВЕРКА ВНЕШНЕГО ИСХОДА:", style: ansiBoldRed},
		styledLine{text: fmt.Sprintf("  Интент %s (%s) · причина: %s · заморозка очереди: %v",
			ShortID(rec.IntentID), rec.Action, SanitizeInline(rec.UnknownReason), rec.FreezesQueue), style: ansiRed},
		styledLine{text: fmt.Sprintf("  Проверить: ветка=%s · база=%s · вершина=%s",
			SanitizeInline(rec.VerifyBranch), shortSHAOrDash(rec.VerifyBaseRevision), shortSHAOrDash(rec.VerifyHeadRevision)), style: ansiYellow},
	)
	for _, wl := range WrapText("Подсказка: "+RedactSecret(rec.ResolutionHint, secret), max(16, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl, style: ansiYellow})
	}
	return lines
}

func appendMergeTrainItemAttempts(lines []styledLine, attempts []domain.MergeTrainAttempt, secret string) []styledLine {
	if len(attempts) == 0 {
		return lines
	}
	lines = append(lines, styledLine{}, styledLine{text: fmt.Sprintf(" Попытки сборки и проверки (%d):", len(attempts)), style: ansiBold})
	for _, a := range attempts {
		line := fmt.Sprintf("  #%d (gen %d) [%s] база=%s · канд=%s · пров:%s рев:%s CI:%s",
			a.AttemptNumber, a.CandidateGen, a.Outcome,
			shortSHAOrDash(a.BaseRevision), shortSHAOrDash(a.AssembledRevision),
			boolMarkRU(a.ChecksPassed), boolMarkRU(a.ReviewPassed), mergeTrainCIStatusRU(a.CIStatus))
		if a.InvalidatedReason != "" {
			line += " · сброс: " + SanitizeInline(RedactSecret(a.InvalidatedReason, secret))
		}
		lines = append(lines, styledLine{text: line, style: ansiDim})
	}
	return lines
}

func appendMergeTrainItemIntents(lines []styledLine, intents []domain.MergeTrainIntent, secret string) []styledLine {
	if len(intents) == 0 {
		return lines
	}
	lines = append(lines, styledLine{}, styledLine{text: fmt.Sprintf(" Внешние операции / интенты (%d):", len(intents)), style: ansiBold})
	for _, in := range intents {
		line := fmt.Sprintf("  [%s] %s (gen %d) база=%s верш=%s",
			in.State, in.Action, in.CandidateGen,
			shortSHAOrDash(in.ExpectedBaseRevision), shortSHAOrDash(in.ExpectedHeadRevision))
		if in.MRIID != "" {
			line += " MR=" + SanitizeInline(in.MRIID)
		}
		if in.MergedRevision != "" {
			line += " merge=" + ShortID(in.MergedRevision)
		}
		if in.UnknownReason != "" {
			line += " unknown=" + SanitizeInline(RedactSecret(in.UnknownReason, secret))
		}
		style := ansiDim
		if in.State == domain.RevisionDeliveryStateUnknown {
			style = ansiRed
		}
		lines = append(lines, styledLine{text: line, style: style})
	}
	return lines
}

func appendMergeTrainItemRevisions(lines []styledLine, revs []domain.MergeTrainRevisionLink) []styledLine {
	if len(revs) == 0 {
		return lines
	}
	lines = append(lines, styledLine{}, styledLine{text: fmt.Sprintf(" Ревизии задачи в этом MR (%d):", len(revs)), style: ansiBold})
	for _, rv := range revs {
		lines = append(lines, styledLine{
			text:  fmt.Sprintf("  рев. #%d · запрос %s · прикреплён %s", rv.RevisionSeq, ShortID(rv.RequestID), shortFlowTS(rv.AttachedAt)),
			style: ansiDim,
		})
	}
	return lines
}

func mergeTrainStateStyle(st domain.MergeTrainItemState) string {
	switch st {
	case domain.MergeTrainStateMerged:
		return ansiGreen
	case domain.MergeTrainStateAssembling, domain.MergeTrainStateVerifying,
		domain.MergeTrainStatePublishing, domain.MergeTrainStateMROpenCIPending, domain.MergeTrainStateMerging:
		return ansiCyan
	case domain.MergeTrainStateReconcileRequired:
		return ansiBoldRed
	case domain.MergeTrainStateNeedsRework, domain.MergeTrainStateNeedsDecision,
		domain.MergeTrainStateAwaitingManualMerge, domain.MergeTrainStateWaitingDependency, domain.MergeTrainStateWaitingRequest:
		return ansiYellow
	default:
		return ansiDim
	}
}

func mergeTrainCIStatusRU(st domain.MergeTrainCIStatus) string {
	switch st {
	case domain.MergeTrainCIPassed:
		return "пройден"
	case domain.MergeTrainCIPending, domain.MergeTrainCIRunning:
		return "идёт"
	case domain.MergeTrainCIFailed:
		return "ошибка"
	case domain.MergeTrainCIStale:
		return "устарел"
	case domain.MergeTrainCIUnknown:
		return "неизвестно"
	default:
		return "—"
	}
}

func boolMarkRU(v bool) string {
	if v {
		return "да"
	}
	return "нет"
}

func shortSHAOrDash(sha string) string {
	if sha == "" {
		return "—"
	}
	return ShortID(sha)
}
