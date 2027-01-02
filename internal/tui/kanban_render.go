package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	kanbanMultiColMinWidth = 84
	kanbanMinColCellWidth  = 20
	kanbanCardHeight       = 4 // 3 content lines + 1 thin separator line
)

type kanbanRenderedCard struct {
	lines [3]styledSpan
	sel   bool
}

type kanbanRenderedCol struct {
	title    string
	count    int
	active   bool
	scroll   int
	cards    []kanbanRenderedCard
	emptyMsg string
}

func renderKanbanTasksBody(s *State, cur *ViewFrame, width, bodyHeight int, now time.Time) []styledLine {
	t := cur.KanbanTasks
	if t == nil {
		return []styledLine{{text: "  Нет данных канбана задач.", style: ansiDim}}
	}
	headerLines := buildKanbanTasksHeader(s, t, width, bodyHeight)
	if !t.queryMatchesLoaded(s.KanbanTasksLimit) {
		if t.LoadError != "" {
			return append(headerLines,
				styledLine{},
				styledLine{text: "  Ошибка: " + t.LoadError, style: ansiBoldRed},
				styledLine{text: "  Нажмите Esc чтобы вернуться назад, или r для повтора.", style: ansiCyan},
			)
		}
		return append(headerLines,
			styledLine{},
			styledLine{text: "  Загрузка задач…", style: ansiYellow},
		)
	}
	if t.GroupByRequest {
		return renderKanbanRequestTreeBody(s, t, headerLines, width, bodyHeight)
	}
	cols := buildTaskColumns(t.Tasks)
	t.reconcileSelection()
	rCols := make([]kanbanRenderedCol, len(cols))
	for ci, col := range cols {
		rc := kanbanRenderedCol{
			title:    col.title,
			count:    len(col.items),
			active:   ci == t.ActiveCol,
			scroll:   t.ColScroll[ci],
			emptyMsg: "(пусто)",
		}
		for _, item := range col.items {
			rc.cards = append(rc.cards, formatTaskCard(item, item.ID == t.SelectedID, t.ProjectID == "", t.FetchedAt, now, s.Secret))
		}
		rCols[ci] = rc
	}
	preview := buildTaskSelectionPreview(t, width, now, s.Secret)
	emptyHint := "Задач по выбранному фильтру нет. Нажмите z (закрытые: 7д/все), f (проект) или Esc (обзор)."
	out := renderKanbanLayout(headerLines, rCols, t.ActiveCol, &t.ColScroll, &t.LastVisCards, preview, width, bodyHeight, len(t.Tasks) == 0, emptyHint)
	t.recordColumnsState(cols)
	return out
}

type kanbanRequestCounts struct {
	attention      int
	active         int
	done           int
	closedExternal int
	rejected       int
}

func kanbanSummaryCounts(tasks []store.KanbanTaskItem) kanbanRequestCounts {
	type reqSummary struct {
		attention   bool
		closedState string
	}
	byReq := make(map[string]reqSummary, len(tasks))
	for _, item := range tasks {
		key := item.RequestID
		if key == "" {
			key = item.ID
		}
		cur := byReq[key]
		if domain.IsRequestClosed(item.RequestState) {
			cur.closedState = item.RequestState
			cur.attention = false
		} else if cur.closedState == "" {
			if item.OpenQuestions > 0 || item.Blocked != nil || item.RequestBlocked || item.RequestBlocker != nil || item.UnknownProtocol ||
				(item.PlanApproval != nil && item.PlanApproval.Required && (item.PlanApproval.Status == domain.PlanApprovalAwaitingApproval || item.PlanApproval.Status == domain.PlanApprovalResearchBlocked)) {
				cur.attention = true
			}
		}
		byReq[key] = cur
	}
	var out kanbanRequestCounts
	for _, r := range byReq {
		switch r.closedState {
		case "done":
			out.done++
			continue
		case domain.RequestClosedExternal:
			out.closedExternal++
			continue
		case "rejected":
			out.rejected++
			continue
		}
		if r.attention {
			out.attention++
		}
		out.active++
	}
	return out
}

func formatKanbanSummaryLine(c kanbanRequestCounts, pageScoped bool) string {
	prefix := " "
	if pageScoped {
		prefix = " На стр.: "
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%sВнимание: %d · В работе: %d · Выполнено: %d", prefix, c.attention, c.active, c.done)
	if c.closedExternal > 0 {
		fmt.Fprintf(&b, " · Закрыто извне: %d", c.closedExternal)
	}
	if c.rejected > 0 {
		fmt.Fprintf(&b, " · Отклонено: %d", c.rejected)
	}
	return b.String()
}

func buildKanbanTasksHeader(s *State, t *KanbanTasksState, width, bodyHeight int) []styledLine {
	projName := kanbanProjectName(s, t.Projects, t.ProjectID)
	countSuffix := fmt.Sprintf("%d", len(t.Tasks))
	if t.Truncated {
		countSuffix += "+"
	}
	closedLbl := "7д"
	if t.effectiveClosed() == store.ClosedFilterAll {
		closedLbl = "все"
	}
	title := fmt.Sprintf(" КАНБАН ЗАДАЧ · Проект: %s · Закрытые: %s · Стр. %d · Загружено: %s",
		SanitizeInline(projName), closedLbl, t.pageNumber(), countSuffix)
	if t.GroupByRequest {
		title = fmt.Sprintf(" КАНБАН ЗАДАЧ (Запросы → Карточки) · Проект: %s · Закрытые: %s · Стр. %d · Загружено: %s",
			SanitizeInline(projName), closedLbl, t.pageNumber(), countSuffix)
	}
	if width < kanbanMultiColMinWidth {
		if t.GroupByRequest {
			title = fmt.Sprintf(" ЗАПР.→КАРТ. · Пр.: %s · Закр.:%s · Стр.%d (%s)", SanitizeInline(projName), closedLbl, t.pageNumber(), countSuffix)
		} else {
			title = fmt.Sprintf(" ЗАДАЧИ · Пр.: %s · Закр.:%s · Стр.%d (%s)", SanitizeInline(projName), closedLbl, t.pageNumber(), countSuffix)
		}
	}
	lines := []styledLine{{text: title, style: ansiBoldCyn}}
	if bodyHeight >= 9 && t.queryMatchesLoaded(s.KanbanTasksLimit) && len(t.Tasks) > 0 {
		counts := kanbanSummaryCounts(t.Tasks)
		summary := formatKanbanSummaryLine(counts, t.Truncated || t.pageNumber() > 1)
		style := ansiDim
		if counts.attention > 0 {
			style = ansiBoldYel
		}
		lines = append(lines, styledLine{text: summary, style: style})
	}
	lines = appendKanbanBanners(lines, t.Stale, t.RefreshError, t.Truncated || t.pageNumber() > 1, t.FetchedAt, width)
	return lines
}

func appendKanbanBanners(lines []styledLine, stale bool, refreshErr string, partialPage bool, fetchedAt time.Time, width int) []styledLine {
	if refreshErr != "" {
		lines = append(lines, styledLine{
			text:  " ! " + refreshErr + " (показаны прежние данные)",
			style: ansiBoldYel,
		})
	} else if stale {
		ts := ""
		if !fetchedAt.IsZero() {
			ts = " от " + fetchedAt.Format("15:04:05")
		}
		lines = append(lines, styledLine{
			text:  " ! Показаны прежние данные доски" + ts + " — ожидание обновления…",
			style: ansiYellow,
		})
	}
	if partialPage {
		msg := " Счётчики и карточки относятся только к загруженной странице (навигация: [ пред. · ] след.)."
		if width < kanbanMultiColMinWidth {
			msg = " Данные текущей загруженной страницы ([ пред. · ] след.)."
		}
		lines = append(lines, styledLine{
			text:  msg,
			style: ansiDim,
		})
	}
	return lines
}

func renderKanbanLayout(headerLines []styledLine, cols []kanbanRenderedCol, activeCol int, colScroll *[]int, lastVisCards *int, preview []styledLine, width, bodyHeight int, allEmpty bool, emptyHint string) []styledLine {
	out := make([]styledLine, 0, bodyHeight)
	out = append(out, headerLines...)
	if allEmpty {
		if width < kanbanMultiColMinWidth {
			out = append(out, renderNarrowColStrip(cols, activeCol, width))
			out = append(out, styledLine{text: strings.Repeat("─", width), style: ansiDim})
		} else {
			out = append(out, renderMultiColHeaders(cols, 0, min(len(cols), maxVisibleCols(width, len(cols))), colWidthsFor(width, min(len(cols), maxVisibleCols(width, len(cols)))))...)
		}
		out = append(out, styledLine{})
		for _, wl := range WrapText(emptyHint, max(12, width-2)) {
			out = append(out, styledLine{text: "  " + wl, style: ansiDim})
		}
		return out
	}

	previewBlock := make([]styledLine, 0, len(preview)+1)
	if len(preview) > 0 {
		previewBlock = append(previewBlock, styledLine{text: strings.Repeat("─", width), style: ansiDim})
		previewBlock = append(previewBlock, preview...)
	}

	// Reserve space for headerLines, column header (2 lines), and previewBlock.
	availRows := bodyHeight - len(out) - 2 - len(previewBlock)
	if availRows < 3 {
		previewBlock = nil
		availRows = bodyHeight - len(out) - 2
	}
	if availRows < 1 {
		availRows = 1
	}

	visCards := max(1, availRows/kanbanCardHeight)
	*lastVisCards = visCards
	*colScroll = ensureIntSliceLen(*colScroll, len(cols))
	for ci, rc := range cols {
		selIdx := -1
		for ii, c := range rc.cards {
			if c.sel {
				selIdx = ii
				break
			}
		}
		if selIdx >= 0 {
			adjustColumnScroll(*colScroll, ci, selIdx, len(rc.cards), visCards)
		}
		cols[ci].scroll = (*colScroll)[ci]
	}

	if width < kanbanMultiColMinWidth {
		out = append(out, renderNarrowKanban(cols, activeCol, width, availRows, visCards)...)
	} else {
		out = append(out, renderMultiColKanban(cols, activeCol, width, availRows, visCards)...)
	}
	out = append(out, previewBlock...)
	return out
}

func maxVisibleCols(width, totalCols int) int {
	if totalCols <= 1 {
		return 1
	}
	// Each divider takes 1 cell.
	n := (width + 1) / (kanbanMinColCellWidth + 1)
	if n < 2 {
		n = 2
	}
	if n > totalCols {
		n = totalCols
	}
	return n
}

func colWidthsFor(totalWidth, count int) []int {
	if count <= 0 {
		return nil
	}
	usable := totalWidth - (count - 1)
	if usable < count {
		usable = count
	}
	base := usable / count
	rem := usable % count
	widths := make([]int, count)
	for i := range count {
		widths[i] = base
		if i < rem {
			widths[i]++
		}
	}
	return widths
}

func visibleColWindow(activeCol, totalCols, visCount int) (int, int) {
	if visCount >= totalCols {
		return 0, totalCols
	}
	start := activeCol - visCount/2
	if start < 0 {
		start = 0
	}
	if start+visCount > totalCols {
		start = totalCols - visCount
	}
	return start, start + visCount
}

func renderMultiColHeaders(cols []kanbanRenderedCol, start, end int, widths []int) []styledLine {
	hdrSpans := make([]styledSpan, 0, (end-start)*2)
	sepParts := make([]string, 0, (end-start)*2)
	for i := start; i < end; i++ {
		w := widths[i-start]
		col := cols[i]
		prefix := " "
		if i == start && start > 0 {
			prefix = "◀"
		}
		suffix := ""
		if i == end-1 && end < len(cols) {
			suffix = "▶"
		}
		label := fmt.Sprintf("%s%s (%d)", prefix, col.title, col.count)
		if col.active {
			label = fmt.Sprintf("%s[%s (%d)]", prefix, col.title, col.count)
		}
		if suffix != "" {
			label = Truncate(label, max(1, w-1)) + suffix
		}
		style := ansiBold
		switch {
		case col.active:
			style = ansiBoldCyn
		case col.count == 0:
			style = ansiDim
		}
		hdrSpans = append(hdrSpans, styledSpan{text: PadRight(label, w), style: style})
		sepParts = append(sepParts, strings.Repeat("─", w))
		if i < end-1 {
			hdrSpans = append(hdrSpans, styledSpan{text: "│", style: ansiDim})
			sepParts = append(sepParts, "┼")
		}
	}
	return []styledLine{
		{spans: hdrSpans},
		{text: strings.Join(sepParts, ""), style: ansiDim},
	}
}

func renderMultiColKanban(cols []kanbanRenderedCol, activeCol, width, availRows, visCards int) []styledLine {
	visCount := maxVisibleCols(width, len(cols))
	start, end := visibleColWindow(activeCol, len(cols), visCount)
	widths := colWidthsFor(width, end-start)
	lines := renderMultiColHeaders(cols, start, end, widths)

	colCells := make([][]styledSpan, end-start)
	for i := start; i < end; i++ {
		colCells[i-start] = buildColumnCells(cols[i], widths[i-start], availRows, visCards)
	}
	for row := range availRows {
		spans := make([]styledSpan, 0, (end-start)*2)
		for ci := range end - start {
			cell := styledSpan{text: strings.Repeat(" ", widths[ci])}
			if row < len(colCells[ci]) {
				cell = colCells[ci][row]
			}
			spans = append(spans, cell)
			if ci < end-start-1 {
				spans = append(spans, styledSpan{text: "│", style: ansiDim})
			}
		}
		lines = append(lines, styledLine{spans: spans})
	}
	return lines
}

func renderNarrowColStrip(cols []kanbanRenderedCol, activeCol, width int) styledLine {
	if len(cols) == 0 {
		return styledLine{}
	}
	var spans []styledSpan
	if activeCol > 0 {
		prev := cols[activeCol-1]
		spans = append(spans, styledSpan{
			text:  fmt.Sprintf(" ◀ %s (%d) │ ", prev.title, prev.count),
			style: ansiDim,
		})
	} else {
		spans = append(spans, styledSpan{text: " ", style: ansiDim})
	}
	cur := cols[activeCol]
	spans = append(spans, styledSpan{
		text:  fmt.Sprintf("[%s (%d)]", cur.title, cur.count),
		style: ansiBoldCyn,
	})
	if activeCol < len(cols)-1 {
		next := cols[activeCol+1]
		spans = append(spans, styledSpan{
			text:  fmt.Sprintf(" │ %s (%d) ▶", next.title, next.count),
			style: ansiDim,
		})
	}
	spans = append(spans, styledSpan{
		text:  fmt.Sprintf("  (%d/%d)", activeCol+1, len(cols)),
		style: ansiDim,
	})
	_ = width
	return styledLine{spans: spans}
}

func renderNarrowKanban(cols []kanbanRenderedCol, activeCol, width, availRows, visCards int) []styledLine {
	lines := []styledLine{
		renderNarrowColStrip(cols, activeCol, width),
		{text: strings.Repeat("─", width), style: ansiDim},
	}
	if activeCol < 0 || activeCol >= len(cols) {
		return lines
	}
	cells := buildColumnCells(cols[activeCol], width, availRows, visCards)
	for _, cell := range cells {
		lines = append(lines, styledLine{spans: []styledSpan{cell}})
	}
	return lines
}

func buildColumnCells(col kanbanRenderedCol, colWidth, availRows, visCards int) []styledSpan {
	cells := make([]styledSpan, 0, availRows)
	if len(col.cards) == 0 {
		cells = append(cells, styledSpan{
			text:  PadRight("  "+col.emptyMsg, colWidth),
			style: ansiDim,
		})
		return padColumnCells(cells, colWidth, availRows)
	}
	startIdx := clampIndex(col.scroll, len(col.cards))
	hasAbove := startIdx > 0
	if hasAbove && availRows >= 4 {
		cells = append(cells, styledSpan{
			text:  PadRight(fmt.Sprintf("  ▲ ещё %d", startIdx), colWidth),
			style: ansiDim,
		})
	}
	maxCards := max(1, visCards)
	endIdx := min(len(col.cards), startIdx+maxCards)
	for idx := startIdx; idx < endIdx; idx++ {
		card := col.cards[idx]
		for _, ln := range card.lines {
			if len(cells) >= availRows {
				break
			}
			cells = append(cells, styledSpan{
				text:  PadRight(Truncate(ln.text, colWidth), colWidth),
				style: ln.style,
			})
		}
		if idx < endIdx-1 && len(cells) < availRows {
			sep := " " + strings.Repeat("─", max(1, colWidth-2)) + " "
			cells = append(cells, styledSpan{text: PadRight(sep, colWidth), style: ansiDim})
		}
	}
	if endIdx < len(col.cards) {
		moreText := fmt.Sprintf("  ▼ ещё %d", len(col.cards)-endIdx)
		if len(cells) < availRows {
			cells = append(cells, styledSpan{text: PadRight(moreText, colWidth), style: ansiDim})
		} else if len(cells) > 1 {
			cells[len(cells)-1] = styledSpan{text: PadRight(moreText, colWidth), style: ansiDim}
		}
	}
	return padColumnCells(cells, colWidth, availRows)
}

func padColumnCells(cells []styledSpan, colWidth, availRows int) []styledSpan {
	blank := styledSpan{text: strings.Repeat(" ", colWidth)}
	for len(cells) < availRows {
		cells = append(cells, blank)
	}
	if len(cells) > availRows {
		cells = cells[:availRows]
	}
	return cells
}

func formatTaskCard(item store.KanbanTaskItem, selected, showProject bool, fetchedAt, now time.Time, secret string) kanbanRenderedCard {
	prefix := "  "
	if selected {
		prefix = "▸ "
	}
	title := SanitizeInline(RedactSecret(item.Title, secret))
	if displayID := item.DisplayShortID(); displayID > 0 {
		title = fmt.Sprintf("#%d %s", displayID, title)
	}
	if item.Kind == "request" {
		title += " (запрос)"
	}
	line1Style := taskTitleStyle(item)
	if selected {
		line1Style = ansiReverse
	}
	line2, line2Style := formatTaskPrimaryLine(item, fetchedAt, now)
	line3, line3Style := formatTaskSecondaryLine(item, showProject)

	return kanbanRenderedCard{
		sel: selected,
		lines: [3]styledSpan{
			{text: prefix + title, style: line1Style},
			{text: "  " + line2, style: line2Style},
			{text: "  " + line3, style: line3Style},
		},
	}
}

func taskTitleStyle(item store.KanbanTaskItem) string {
	if item.UnknownProtocol {
		return ansiYellow
	}
	if item.ClosedExternal || domain.IsRequestClosed(item.RequestState) {
		return ansiDim
	}
	switch {
	case item.Blocked != nil || item.RequestBlocked:
		return ansiBoldRed
	case item.OpenQuestions > 0 || item.UnknownStage || item.Queued != nil:
		return ansiYellow
	case item.Running != nil:
		return ansiGreen
	case item.CardReviewStatus == domain.CardReviewStatusReworkRequested || item.CardReviewStatus == domain.CardReviewStatusReverifyRequired:
		return ansiYellow
	case item.ActiveReview != nil || item.ActiveTechOp != nil || item.BoardStage == "delivery" || item.CardReviewStatus == domain.CardReviewStatusPendingReview || item.CardReviewStatus == domain.CardReviewStatusAccepted:
		return ansiCyan
	case item.BoardStage == "done":
		return ansiDim
	default:
		return ansiBold
	}
}

func formatClosedKanbanDeliveryLine(stage string) (string, string) {
	switch stage {
	case domain.KanbanDeliveryStageDelivered:
		return "Поставлено", ansiBoldGrn
	case domain.KanbanDeliveryStageVerified:
		return "Проверено (локально)", ansiCyan
	case domain.KanbanDeliveryStageLocal:
		return "Готово (локально)", ansiDim
	default:
		return "Готово", ansiDim
	}
}

func formatTaskTerminalPrimaryLine(item store.KanbanTaskItem, fetchedAt, now time.Time) (string, string, bool) {
	switch {
	case item.UnknownProtocol:
		return "Неподдерж. протокол", ansiYellow, true
	case item.ClosedExternal:
		return "Закрыт извне", ansiDim, true
	case item.RequestState == domain.RequestPlanRejected:
		return "Отклонён", ansiDim, true
	case domain.IsRequestClosed(item.RequestState):
		if item.Running != nil {
			return formatCompactRunning(item.Running, fetchedAt, now), ansiGreen, true
		}
		line, style := formatClosedKanbanDeliveryLine(item.DeliveryStage)
		return line, style, true
	default:
		return "", "", false
	}
}

func formatTaskBlockedPrimaryLine(item store.KanbanTaskItem) (string, string) {
	if item.ReviewBudget != nil && item.ReviewBudget.RepeatStopActive {
		rem := max(0, item.ReviewBudget.EffectiveMaxRounds-item.ReviewBudget.ConsumedRounds)
		return fmt.Sprintf("Остановка ревью (повтор %d/%d · ост. %d)", item.ReviewBudget.ConsumedRounds, item.ReviewBudget.EffectiveMaxRounds, rem), ansiRed
	}
	if item.ReviewBudget != nil && item.ReviewBudget.Exhausted && item.Blocked.BlockSource == domain.RequestBlockSourceReview {
		return fmt.Sprintf("Лимит ревью (%d/%d · владелец)", item.ReviewBudget.ConsumedRounds, item.ReviewBudget.EffectiveMaxRounds), ansiRed
	}
	return fmt.Sprintf("Блок (%s): %s", shortRoleRU(item.Blocked.Role), blockerKindRU(item.Blocked.BlockerKind)), ansiRed
}

func formatTaskAcceptedPrimaryLine(item store.KanbanTaskItem) (string, string, bool) {
	st := item.CardResultState
	if st == nil || st.AcceptanceState != domain.CardAcceptanceStateAccepted {
		return "", "", false
	}
	if st.DeliveryTarget == domain.DeliveryTargetMR && st.PublicationState != domain.CardPublicationStatePublished {
		return fmt.Sprintf("Принято (v%d) · ждёт MR", st.AcceptedResultVersion), ansiCyan, true
	}
	if item.BoardStage == "done" && st.AcceptedResultVersion > 0 {
		return fmt.Sprintf("Принято (v%d) · локально", st.AcceptedResultVersion), ansiBoldGrn, true
	}
	return "", "", false
}

func isActiveKanbanTechOp(op *domain.KanbanTechOpSummary) bool {
	return op != nil && (op.Status == domain.TechOpStatusQueued || op.Status == domain.TechOpStatusRunning)
}

func isActiveKanbanCandidateReviewOp(op *domain.KanbanTechOpSummary) bool {
	return isActiveKanbanTechOp(op) && op.Kind == domain.TechOpKindCandidateReview
}

func isItemChecking(item store.KanbanTaskItem) bool {
	return !domain.IsRequestClosed(item.RequestState) &&
		(item.ActiveReview != nil || isActiveKanbanTechOp(item.ActiveTechOp) || item.ActiveAcceptanceChecks || item.StageDetail == "card_check" || item.StageDetail == "final_check")
}

func isReviewBudgetMandatory(rb *domain.KanbanReviewBudgetSummary) bool {
	return rb != nil && (rb.ReviewRequired == nil || *rb.ReviewRequired)
}

func isLatestReviewPassedForCurrentCandidate(item store.KanbanTaskItem) bool {
	if item.ReviewBudget != nil && item.ReviewBudget.CurrentCandidatePassed != nil {
		return *item.ReviewBudget.CurrentCandidatePassed
	}
	if item.LatestReview == nil || item.LatestReview.State != domain.RequestReviewPassed {
		return false
	}
	if domain.ProtocolUsesTaskResult(item.ProtocolVersion) &&
		item.LatestReview.Revision != "" && item.CardRevision != "" &&
		item.LatestReview.Revision != item.CardRevision {
		return false
	}
	return true
}

func isItemReviewBudgetAwaitingOwner(item store.KanbanTaskItem) bool {
	rb := item.ReviewBudget
	if rb == nil {
		return false
	}
	if rb.RepeatStopActive || rb.PauseMode != "" {
		return true
	}
	return rb.Exhausted &&
		isReviewBudgetMandatory(rb) &&
		item.ActiveReview == nil &&
		!isActiveKanbanCandidateReviewOp(item.ActiveTechOp) &&
		!isLatestReviewPassedForCurrentCandidate(item)
}

func formatTaskPrimaryLine(item store.KanbanTaskItem, fetchedAt, now time.Time) (string, string) {
	if line, style, ok := formatTaskTerminalPrimaryLine(item, fetchedAt, now); ok {
		return line, style
	}
	if item.Running != nil {
		return formatCompactRunning(item.Running, fetchedAt, now), ansiGreen
	}
	if item.Blocked != nil {
		return formatTaskBlockedPrimaryLine(item)
	}
	if item.ExternalCompletionRecorded && !item.ClosedExternal && !domain.IsRequestClosed(item.RequestState) {
		return "Внешн. итог · ждёт закрытия", ansiYellow
	}
	if item.ReviewBudget != nil && item.ReviewBudget.RepeatStopActive {
		rem := max(0, item.ReviewBudget.EffectiveMaxRounds-item.ReviewBudget.ConsumedRounds)
		return fmt.Sprintf("Остановка ревью (повтор %d/%d · ост. %d)", item.ReviewBudget.ConsumedRounds, item.ReviewBudget.EffectiveMaxRounds, rem), ansiRed
	}
	if line, style, ok := formatTaskAcceptedPrimaryLine(item); ok {
		return line, style
	}
	if item.ActiveReview != nil {
		return fmt.Sprintf("Ревью r%d: %s", item.ActiveReview.Round, compactReviewStateRU(item.ActiveReview.State)), ansiCyan
	}
	if isActiveKanbanTechOp(item.ActiveTechOp) {
		return fmt.Sprintf("%s a%d: %s", techOpKindRU(item.ActiveTechOp.Kind), item.ActiveTechOp.AttemptNo, techOpStatusRU(item.ActiveTechOp.Status)), ansiCyan
	}
	if item.OpenQuestions > 0 {
		return fmt.Sprintf("Вопрос владельцу (%d)", item.OpenQuestions), ansiYellow
	}
	return formatTaskIdlePrimaryLine(item, fetchedAt, now)
}

func formatTaskIdlePrimaryLine(item store.KanbanTaskItem, fetchedAt, now time.Time) (string, string) {
	switch {
	case item.ActiveTechOp != nil:
		return fmt.Sprintf("%s a%d: %s", techOpKindRU(item.ActiveTechOp.Kind), item.ActiveTechOp.AttemptNo, techOpStatusRU(item.ActiveTechOp.Status)), ansiYellow
	case item.Queued != nil:
		return fmt.Sprintf("Очередь (%s) · %s", shortRoleRU(item.Queued.Role), compactQueueReasonRU(item.Queued.QueueReason)), ansiYellow
	case item.UnknownStage:
		return "Неизвестная стадия", ansiYellow
	case item.CardReviewStatus != "":
		return formatCardReviewPrimaryLine(item)
	case item.BoardStage == "delivery":
		return "Поставка: " + stageDetailRU(item.StageDetail), ansiCyan
	case item.InConsultation:
		return "Консультация до старта", ansiCyan
	case item.RequestRunning != nil:
		return "Запрос: " + formatCompactRunning(item.RequestRunning, fetchedAt, now), ansiDim
	default:
		return kanbanBoardStageRU(item.BoardStage), ansiDim
	}
}

func formatCardReviewPrimaryLine(item store.KanbanTaskItem) (string, string) {
	roundSuffix := ""
	if item.CardReviewRound > 0 {
		roundSuffix = fmt.Sprintf(" r%d", item.CardReviewRound)
	}
	respSuffix := ""
	if item.ResponsibleRole != "" {
		respSuffix = " (" + shortRoleRU(item.ResponsibleRole) + ")"
	}
	switch item.CardReviewStatus {
	case domain.CardReviewStatusPendingReview:
		return "На проверке" + roundSuffix + respSuffix, ansiCyan
	case domain.CardReviewStatusReworkRequested:
		return "Исправление" + roundSuffix + respSuffix, ansiYellow
	case domain.CardReviewStatusAccepted:
		if !domain.ProtocolUsesTaskResult(item.ProtocolVersion) && isItemAwaitingOwnerReviewDecision(item) {
			return "Принято · ждёт ревью (Влад.)", ansiYellow
		}
		return "Принята" + roundSuffix + respSuffix, ansiCyan
	case domain.CardReviewStatusReverifyRequired:
		return "Перепроверка" + roundSuffix + respSuffix, ansiYellow
	default:
		return "Статус ревью?", ansiYellow
	}
}

func compactCardReviewStatusRU(status string, round int) string {
	var label string
	switch status {
	case domain.CardReviewStatusPendingReview:
		label = "Проверка"
	case domain.CardReviewStatusReworkRequested:
		label = "Исправл."
	case domain.CardReviewStatusAccepted:
		label = "Принята"
	case domain.CardReviewStatusReverifyRequired:
		label = "Перепров."
	default:
		label = "Статус?"
	}
	if round > 0 {
		return fmt.Sprintf("[%s r%d]", label, round)
	}
	return "[" + label + "]"
}

func cardReviewStatusDetailRU(status string) string {
	switch status {
	case domain.CardReviewStatusPendingReview:
		return "на проверке"
	case domain.CardReviewStatusReworkRequested:
		return "исправление"
	case domain.CardReviewStatusAccepted:
		return "промежуточно принята"
	case domain.CardReviewStatusReverifyRequired:
		return "требуется повторная проверка"
	default:
		return "неизвестный статус (" + SanitizeInline(status) + ")"
	}
}

func shouldShowTaskWaitReason(item store.KanbanTaskItem) bool {
	return item.WaitReason != ""
}

func shouldShowSecondaryCardReviewBadge(item store.KanbanTaskItem) bool {
	if item.CardReviewStatus == "" || domain.IsRequestClosed(item.RequestState) || item.UnknownProtocol {
		return false
	}
	return item.Running != nil || item.Queued != nil || item.ActiveReview != nil || item.Blocked != nil || item.OpenQuestions > 0
}

func formatTaskSecondaryLine(item store.KanbanTaskItem, showProject bool) (string, string) {
	var parts []string
	style := ansiDim
	setWarn := func(st string) {
		if style == ansiDim {
			style = st
		}
	}
	if item.UnknownProtocol {
		parts = append(parts, "[Неизв. прот.]")
		style = ansiYellow
	}
	if item.Blocked != nil {
		parts = append(parts, "[Блок]")
		style = ansiRed
	} else if item.RequestBlocked {
		parts = append(parts, "[Блок запроса]")
		style = ansiRed
	}
	if item.OpenQuestions > 0 {
		parts = append(parts, fmt.Sprintf("[Вопр:%d]", item.OpenQuestions))
		setWarn(ansiYellow)
	}
	parts = appendTaskSecondaryReviewBadge(item, parts, setWarn)
	if item.ExecutionMode == domain.ExecutionModeDirect {
		parts = append(parts, "[direct]")
	}
	if shouldShowSecondaryCardReviewBadge(item) {
		parts = append(parts, compactCardReviewStatusRU(item.CardReviewStatus, item.CardReviewRound))
		if item.CardReviewStatus == domain.CardReviewStatusReworkRequested || item.CardReviewStatus == domain.CardReviewStatusReverifyRequired {
			setWarn(ansiYellow)
		}
	}
	if shouldShowTaskWaitReason(item) {
		parts = append(parts, kanbanWaitReasonRU(item.WaitReason))
		setWarn(ansiYellow)
	}
	if cardDeps := countUnsatisfiedCardDeps(item.CardDependencies); cardDeps > 0 {
		parts = append(parts, fmt.Sprintf("ждёт карт.:%d", cardDeps))
		setWarn(ansiYellow)
	}
	if item.CardRevision != "" && !item.UnknownProtocol {
		parts = append(parts, "карт."+ShortID(item.CardRevision))
	}
	if showProject && item.ProjectName != "" {
		parts = append(parts, "["+SanitizeInline(item.ProjectName)+"]")
	}
	if len(parts) == 0 {
		if item.RequestGoal != "" {
			return SanitizeInline(item.RequestGoal), ansiDim
		}
		return "Запрос " + ShortID(item.RequestID), ansiDim
	}
	return strings.Join(parts, " · "), style
}

func appendTaskSecondaryReviewBadge(item store.KanbanTaskItem, parts []string, setWarn func(string)) []string {
	if item.ExternalCompletionRecorded && !item.ClosedExternal && !domain.IsRequestClosed(item.RequestState) {
		parts = append(parts, "[Внешн. итог]")
		setWarn(ansiYellow)
	}
	if item.ActiveReview != nil && item.Running != nil {
		return append(parts, fmt.Sprintf("[Проверяется r%d]", item.ActiveReview.Round))
	}
	rb := item.ReviewBudget
	if rb == nil || (!rb.Exhausted && rb.PauseMode == "" && !rb.RepeatStopActive) {
		return parts
	}
	switch {
	case rb.RepeatStopActive:
		parts = append(parts, fmt.Sprintf("[Ревью %d/%d · повтор]", rb.ConsumedRounds, rb.EffectiveMaxRounds))
	case rb.PauseMode == domain.ReviewPauseModePaused:
		parts = append(parts, fmt.Sprintf("[Ревью %d/%d · пауза]", rb.ConsumedRounds, rb.EffectiveMaxRounds))
	case rb.PauseMode == domain.ReviewPauseModeLocalRework:
		parts = append(parts, fmt.Sprintf("[Ревью %d/%d · лок.]", rb.ConsumedRounds, rb.EffectiveMaxRounds))
	default:
		if !isReviewBudgetMandatory(rb) || item.ActiveReview != nil || isActiveKanbanCandidateReviewOp(item.ActiveTechOp) || isLatestReviewPassedForCurrentCandidate(item) {
			return parts
		}
		parts = append(parts, fmt.Sprintf("[Ревью %d/%d · лимит]", rb.ConsumedRounds, rb.EffectiveMaxRounds))
	}
	setWarn(ansiYellow)
	return parts
}

func isItemAwaitingOwnerReviewDecision(item store.KanbanTaskItem) bool {
	if item.ClosedExternal || domain.IsRequestClosed(item.RequestState) || item.ActiveReview != nil || isActiveKanbanCandidateReviewOp(item.ActiveTechOp) {
		return false
	}
	if isItemReviewBudgetAwaitingOwner(item) {
		return true
	}
	if item.RequestBlocker != nil && item.RequestBlocker.BlockSource == domain.RequestBlockSourceReview {
		return true
	}
	return false
}

func honestMRPublicationAddresseeRU(pubState string) string {
	switch pubState {
	case domain.CardPublicationStatePendingPublish, domain.CardPublicationStatePublishing:
		return "система"
	default:
		return "владелец"
	}
}

func buildTaskSelectionPreview(t *KanbanTasksState, width int, now time.Time, secret string) []styledLine {
	item, ok := t.selectedTask()
	if !ok {
		return nil
	}
	stage := formatTaskPreviewStage(item)
	reqBadge := ShortID(item.RequestID)
	if item.RequestShortID > 0 {
		reqBadge = fmt.Sprintf("#%d (%s)", item.RequestShortID, reqBadge)
	}
	if item.Kind == "card" && item.RequestState != "" {
		reqBadge += " (" + requestStateRU(item.RequestState) + ")"
	}
	head := formatTaskPreviewHead(item, stage, reqBadge, width, secret)
	details := formatTaskPreviewDetails(item, t.FetchedAt, now, secret)
	lines := []styledLine{{text: head, style: ansiBold}}
	for _, dl := range packTaskPreviewDetailLines(details, width) {
		lines = append(lines, styledLine{text: dl, style: ansiCyan})
	}
	return lines
}

func formatTaskPreviewHead(item store.KanbanTaskItem, stage, reqBadge string, width int, secret string) string {
	title := SanitizeInline(RedactSecret(item.Title, secret))
	minTitle := 12
	if displayID := item.DisplayShortID(); displayID > 0 {
		prefixNum := fmt.Sprintf("#%d ", displayID)
		title = prefixNum + title
		minTitle = max(minTitle, len(prefixNum)+6)
	}
	proj := SanitizeInline(item.ProjectName)
	const lead = " Выбрано: "
	suffix := fmt.Sprintf(" · %s · [%s] · запрос %s", stage, proj, reqBadge)
	full := lead + title + suffix
	if width <= 0 || DisplayWidth(full) <= width {
		return full
	}
	// Reserve room for the trailing parent request badge so long card titles or
	// project names never clip #N / запрос #M off narrow terminals.
	availTitle := width - DisplayWidth(lead) - DisplayWidth(suffix)
	if availTitle < minTitle && DisplayWidth(proj) > 10 {
		proj = Truncate(proj, 10)
		suffix = fmt.Sprintf(" · %s · [%s] · запрос %s", stage, proj, reqBadge)
		availTitle = width - DisplayWidth(lead) - DisplayWidth(suffix)
	}
	if availTitle < minTitle {
		compactSuffix := " · запрос " + reqBadge
		availCompact := width - DisplayWidth(lead) - DisplayWidth(compactSuffix)
		if availCompact >= 6 {
			return lead + Truncate(title, availCompact) + compactSuffix
		}
		return lead + title + compactSuffix
	}
	return lead + Truncate(title, availTitle) + suffix
}

func packTaskPreviewDetailLines(details []string, width int) []string {
	if len(details) == 0 {
		return nil
	}
	if width <= 0 {
		return []string{" " + strings.Join(details, " · ")}
	}
	maxLines := 2
	if width < kanbanMultiColMinWidth {
		maxLines = 3
	}
	lines := make([]string, 0, maxLines)
	cur := " " + details[0]
	for _, part := range details[1:] {
		cand := cur + " · " + part
		if DisplayWidth(cand) <= width || len(lines)+1 >= maxLines {
			cur = cand
			continue
		}
		lines = append(lines, cur)
		cur = " " + part
	}
	lines = append(lines, cur)
	return lines
}

func formatTaskPreviewStage(item store.KanbanTaskItem) string {
	if item.ClosedExternal {
		return "Закрыт извне (закрыто внешне)"
	}
	if item.UnknownStage {
		return "Неизвестная стадия"
	}
	stage := kanbanBoardStageRU(item.BoardStage)
	if item.BoardStage == "delivery" && item.StageDetail != "" {
		return stage + " (" + stageDetailRU(item.StageDetail) + ")"
	}
	return stage
}

func appendTaskPreviewReviewFlowDetails(details []string, item store.KanbanTaskItem, secret string) []string {
	if item.UnknownProtocol {
		proto := SanitizeInline(RedactSecret(item.ProtocolVersion, secret))
		if proto == "" {
			proto = "неизвестен"
		}
		return append(details, fmt.Sprintf("неподдерживаемый протокол (%s)", proto))
	}
	if item.CardReviewStatus != "" {
		st := cardReviewStatusDetailRU(item.CardReviewStatus)
		if item.CardReviewRound > 0 {
			st += fmt.Sprintf(" (r%d)", item.CardReviewRound)
		}
		details = append(details, "карт.: "+st)
	}
	if item.ResponsibleRole != "" {
		resp := roleLabelRU(item.ResponsibleRole)
		if item.ResponsibleActor != "" && item.ResponsibleActor != item.ResponsibleRole {
			actor := SanitizeInline(RedactSecret(item.ResponsibleActor, secret))
			if isCanonicalUUID(actor) {
				actor = ShortID(actor)
			}
			resp += " (" + actor + ")"
		}
		details = append(details, "отв.: "+resp)
	}
	if item.CardRevision != "" {
		details = append(details, "SHA карт.: "+ShortID(SanitizeInline(RedactSecret(item.CardRevision, secret))))
	}
	return details
}

func appendTaskResultPreviewHonestStatus(details []string, item store.KanbanTaskItem) []string {
	if item.ReviewBudget != nil && item.ReviewBudget.RepeatStopActive {
		rem := max(0, item.ReviewBudget.EffectiveMaxRounds-item.ReviewBudget.ConsumedRounds)
		return append(details, fmt.Sprintf("остановка ревью задачи: повтор причины (%d/%d · ост. %d · не принята · адресат: владелец · review-repeat-clear)",
			item.ReviewBudget.ConsumedRounds, item.ReviewBudget.EffectiveMaxRounds, rem))
	}
	st := item.CardResultState
	if st != nil && st.AcceptanceState == domain.CardAcceptanceStateAccepted &&
		st.DeliveryTarget == domain.DeliveryTargetMR &&
		st.PublicationState != domain.CardPublicationStatePublished {
		addr := honestMRPublicationAddresseeRU(st.PublicationState)
		return append(details, fmt.Sprintf("принято локально (v%d), ждёт публикации MR (%s · адресат: %s)",
			st.AcceptedResultVersion, SanitizeInline(st.PublicationState), addr))
	}
	accepted := st != nil && st.AcceptanceState == domain.CardAcceptanceStateAccepted
	if !accepted && isItemReviewBudgetAwaitingOwner(item) {
		if item.ReviewBudget != nil && item.ReviewBudget.Exhausted && item.ReviewBudget.PauseMode == "" {
			return append(details, fmt.Sprintf("лимит ревью исчерпан (%d/%d · задача не принята · ждёт решения по ревью · адресат: владелец)",
				item.ReviewBudget.ConsumedRounds, item.ReviewBudget.EffectiveMaxRounds))
		}
		return append(details, "ждёт решения по ревью (задача не принята · адресат: владелец)")
	}
	return details
}

func appendTaskPreviewHonestStatusDetails(details []string, item store.KanbanTaskItem, secret string) []string {
	if item.ClosedExternal {
		return append(details, "статус: закрыто внешне (не done)")
	}
	if item.ExternalCompletionRecorded && !domain.IsRequestClosed(item.RequestState) {
		rev := ShortID(SanitizeInline(RedactSecret(item.ExternalCompletionRevision, secret)))
		details = append(details, fmt.Sprintf("внешний результат записан (%s) · ждёт закрытия извне (адресат: владелец)", rev))
	}
	if isItemChecking(item) {
		details = append(details, "проверяется (адресат: система)")
	}
	if domain.ProtocolUsesTaskResult(item.ProtocolVersion) {
		return appendTaskResultPreviewHonestStatus(details, item)
	}
	if item.CardReviewStatus == domain.CardReviewStatusAccepted && isItemAwaitingOwnerReviewDecision(item) {
		return append(details, "принято, ждёт решения по ревью (адресат: владелец; при внешней сдаче нужна фиксация внешнего результата)")
	}
	return details
}

func formatTaskPreviewIntegratedReview(label string, rv *store.OverviewReview, cardRevision string, singleCardDirect bool, secret string) string {
	revInfo := fmt.Sprintf("%s r%d (%s)", label, rv.Round, reviewStateRU(rv.State))
	if rv.Revision != "" {
		revInfo += ", SHA пров.: " + ShortID(SanitizeInline(RedactSecret(rv.Revision, secret)))
		if singleCardDirect && cardRevision != "" && rv.Revision != cardRevision {
			revInfo += " (другой SHA)"
		}
	}
	return revInfo
}

func formatTaskPreviewDetails(item store.KanbanTaskItem, fetchedAt, now time.Time, secret string) []string {
	var details []string
	isDirect := item.ExecutionMode == domain.ExecutionModeDirect
	if isDirect {
		details = append(details, "режим: direct (без координатора)")
	}
	details = appendTaskPreviewReviewFlowDetails(details, item, secret)
	details = appendTaskPreviewHonestStatusDetails(details, item, secret)
	if item.ActiveTechOp != nil {
		details = append(details, fmt.Sprintf("тех. операция: %s a%d (%s)", techOpKindRU(item.ActiveTechOp.Kind), item.ActiveTechOp.AttemptNo, techOpStatusRU(item.ActiveTechOp.Status)))
	}
	switch {
	case item.ActiveReview != nil:
		details = append(details, formatTaskPreviewIntegratedReview("общее ревью", item.ActiveReview, item.CardRevision, isDirect, secret))
	case item.LatestReview != nil:
		details = append(details, formatTaskPreviewIntegratedReview("посл. общее ревью", item.LatestReview, item.CardRevision, isDirect, secret))
	case item.RequestState == "done":
		details = append(details, "итог: завершён локально (без встроенного revmux)")
	}
	switch {
	case item.Running != nil:
		details = append(details, formatDetailedRunning(item.Running, fetchedAt, now))
	case item.Blocked != nil:
		details = append(details, fmt.Sprintf("блок %s: %s", roleLabelRU(item.Blocked.Role), blockerKindRU(item.Blocked.BlockerKind)))
	case item.Queued != nil:
		details = append(details, fmt.Sprintf("очередь %s: %s", roleLabelRU(item.Queued.Role), compactQueueReasonRU(item.Queued.QueueReason)))
	}
	if item.RequestBlocked && item.Blocked == nil {
		if item.RequestBlocker != nil {
			details = append(details, fmt.Sprintf("блок запроса (%s): %s", roleLabelRU(item.RequestBlocker.Role), blockerKindRU(item.RequestBlocker.BlockerKind)))
		} else {
			details = append(details, "запрос заблокирован")
		}
	}
	if item.WaitReason != "" {
		details = append(details, "ожидание: "+kanbanWaitReasonRU(item.WaitReason))
	}
	if item.OpenQuestions > 0 {
		details = append(details, fmt.Sprintf("вопросов: %d", item.OpenQuestions))
	}
	if cd := countUnsatisfiedCardDeps(item.CardDependencies); cd > 0 {
		details = append(details, fmt.Sprintf("завис. карточек: %d", cd))
	}
	if item.Kind == "card" && item.RequestGoal != "" {
		details = append(details, "запрос: "+SanitizeInline(RedactSecret(item.RequestGoal, secret)))
	}
	if len(details) == 0 {
		details = append(details, "нажмите Enter для деталей запроса")
	}
	return details
}

func formatCompactRunning(r *store.OverviewRunning, fetchedAt, now time.Time) string {
	who := shortRoleRU(r.Role)
	if r.TurnPhase == "setup" {
		return who + ": подгот."
	}
	if act, ok := compactActivityText(r.LastActivity, fetchedAt, now); ok {
		return who + ": " + act
	}
	return who + ": ход " + FormatDurationMS(r.ElapsedMS)
}

func formatDetailedRunning(r *store.OverviewRunning, fetchedAt, now time.Time) string {
	agent := formatAgentSpec(r.Role, r.Adapter, r.ConfiguredModel)
	if r.TurnPhase == "setup" {
		return agent + " · подготовка · " + FormatDurationMS(r.ElapsedMS)
	}
	return agent + " · " + requestActivityText(r.LastActivity, fetchedAt, now)
}

func compactActivityText(fact *store.OverviewActivity, fetchedAt, now time.Time) (string, bool) {
	if fact == nil || !(domain.ACPActivity{Kind: fact.Kind, Status: fact.Status}).Valid() {
		return "", false
	}
	if _, ok := parseRFC3339Time(fact.ObservedAt); !ok || fact.AgeMS < 0 {
		return "", false
	}
	kinds := map[string]string{
		"read":    "Чтен.",
		"edit":    "Правка",
		"delete":  "Удал.",
		"move":    "Перем.",
		"search":  "Поиск",
		"execute": "Запуск",
		"fetch":   "Запрос",
	}
	age := fact.AgeMS + max(0, now.Sub(fetchedAt).Milliseconds())
	suffix := FormatDurationMS(&age)
	if fact.Status == "failed" {
		return kinds[fact.Kind] + "! " + suffix, true
	}
	return kinds[fact.Kind] + " " + suffix, true
}

func compactReviewStateRU(st domain.RequestReviewState) string {
	switch st {
	case domain.RequestReviewPending:
		return "ожид."
	case domain.RequestReviewRunning:
		return "идёт"
	case domain.RequestReviewPassed:
		return "пройдено"
	case domain.RequestReviewFailed:
		return "возврат"
	default:
		return reviewStateRU(st)
	}
}

func shortRoleRU(role string) string {
	switch role {
	case domain.Coordinator:
		return "Коорд."
	case "developer":
		return "Разраб."
	case "orchestrator":
		return "Система"
	case "researcher":
		return "Исслед."
	default:
		if role == "" {
			return "Агент"
		}
		return SanitizeInline(role)
	}
}

func techOpKindRU(kind domain.TechOpKind) string {
	switch kind {
	case domain.TechOpKindCandidateCheck:
		return "Проверка кандидата"
	case domain.TechOpKindCandidateReview:
		return "Ревью кандидата"
	default:
		return SanitizeInline(string(kind))
	}
}

func techOpStatusRU(st domain.TechOpStatus) string {
	switch st {
	case domain.TechOpStatusQueued:
		return "ожид."
	case domain.TechOpStatusRunning:
		return "идёт"
	case domain.TechOpStatusPassed:
		return "пройдено"
	case domain.TechOpStatusFailed:
		return "ошибка"
	case domain.TechOpStatusUnavailable:
		return "недоступно"
	case domain.TechOpStatusInterrupted:
		return "прервано"
	case domain.TechOpStatusSuperseded:
		return "заменено"
	default:
		return SanitizeInline(string(st))
	}
}

func kanbanBoardStageRU(stage string) string {
	switch stage {
	case "waiting":
		return "Ожидание"
	case "development":
		return "Разработка"
	case "review":
		return "Ревью"
	case "testing":
		return "Проверка"
	case "delivery":
		return "Поставка"
	case "done":
		return "Готово"
	case "closed_external":
		return "Закрыт извне"
	case "rejected":
		return "Отклонён"
	case "unknown":
		return "Неизв. стадия"
	default:
		return SanitizeInline(stage)
	}
}

func stageDetailRU(detail string) string {
	switch detail {
	case "pull_request":
		return "PR"
	case "release":
		return "Релиз"
	case "candidate_check":
		return "Проверка кандидата"
	case "candidate_review":
		return "Ревью кандидата"
	case "final_review":
		return "Итоговое ревью"
	case "final_check":
		return "Итоговая проверка"
	case "":
		return "—"
	default:
		return SanitizeInline(detail)
	}
}

func compactQueueReasonRU(reason string) string {
	switch reason {
	case "ready_for_slot":
		return "ждёт слот"
	case "directed_message":
		return "сообщение"
	case "setup_retry_backoff":
		return "пауза повтора"
	default:
		return "причина неизв."
	}
}

func kanbanWaitReasonRU(reason string) string {
	switch reason {
	case "consultation":
		return "Ждёт соглас. плана"
	case "card_dependency":
		return "Ждёт карточки"
	case "reverify_required":
		return "Ждёт повторной проверки"
	case "unsupported_protocol":
		return "Неподдерживаемый протокол"
	case "owner_question":
		return "Ждёт ответа владельца"
	case "ready_for_slot":
		return "Ждёт слот"
	case "directed_message":
		return "Ждёт запуска (сообщ.)"
	case "setup_retry_backoff":
		return "Пауза повтора подг."
	default:
		return SanitizeInline(reason)
	}
}

func countUnsatisfiedCardDeps(deps []store.KanbanCardDependency) int {
	n := 0
	for _, d := range deps {
		if !d.Satisfied {
			n++
		}
	}
	return n
}

func formatKanbanTasksFooter(t *KanbanTasksState, writeEnabled bool, width int) string {
	writeHint := ""
	if writeEnabled {
		writeHint = " · w/s/a запись"
	}
	closedHint := "z закр:7д"
	if t != nil && t.effectiveClosed() == store.ClosedFilterAll {
		closedHint = "z закр:все"
	}
	var candidates []string
	if t != nil && t.GroupByRequest {
		candidates = []string{
			" ↑/↓ выбор · ←/→ свернуть · v колонки · d diff · Enter детали" + writeHint + " · " + closedHint + " · i вход. · f проект · [/] стр. · Esc · q",
			" ↑/↓ · ←/→ · v кол. · d diff · Enter" + writeHint + " · " + closedHint + " · i · f пр. · [/] · Esc · q",
		}
	} else {
		candidates = []string{
			" ←/→ колонки · ↑/↓ выбор · v дерево · d diff · Enter детали" + writeHint + " · " + closedHint + " · i вход. · f проект · [/] стр. · Esc · q",
			" ←/→ кол. · ↑/↓ · v дерево · d diff · Enter" + writeHint + " · " + closedHint + " · i · f пр. · [/] · Esc · q",
			" ←/→ · ↑/↓ · v · d · Enter · " + closedHint + " · i · f · [/] · Esc · q",
		}
	}
	for _, c := range candidates {
		if DisplayWidth(c) <= width {
			return c
		}
	}
	return candidates[len(candidates)-1]
}

func formatMainFooter(closedLabel string, width int) string {
	zHint := "z закр:" + closedLabel
	candidates := []string{
		" ↑/↓ выбор · b/t канбан · i входящие · Enter открыть · c завершённые · " + zHint + " · r обновить · ? справка · q выход",
		" ↑/↓ выбор · b/t канбан · i вход. · Enter открыть · c заверш. · " + zHint + " · r обновить · ? справка · q выход",
		" ↑/↓ выбор · b/t канбан · i · Enter · c заверш. · " + zHint + " · r · ? · q",
		" ↑/↓ · b/t канбан · Enter · c · " + zHint + " · r · ? · q",
	}
	for _, c := range candidates {
		if DisplayWidth(c) <= width {
			return c
		}
	}
	return candidates[len(candidates)-1]
}

// appendRequestFilesLines renders the bounded read-only changed files section
// inside ViewRequest strictly for active (in_progress) requests.
func appendRequestFilesLines(lines []styledLine, s *State, d *RequestDetail, width int, now time.Time) []styledLine {
	if d == nil || d.Request == nil {
		return lines
	}
	state := d.Request.State
	s.syncRequestStateFromSnapshot(d.RequestID, &state)
	if state != "in_progress" {
		return lines
	}
	lines = append(lines, styledLine{}, styledLine{
		text:  " Изменённые файлы рабочей копии:",
		style: ansiBoldCyn,
	})
	if s.Status != StatusFresh {
		return append(lines, styledLine{
			text:  "  Снимок файлов скрыт до восстановления свежей связи с arteld.",
			style: ansiYellow,
		})
	}
	if d.FilesError != "" {
		return append(lines, styledLine{
			text:  "  Снимок файлов недоступен: " + SanitizeInline(d.FilesError),
			style: ansiYellow,
		})
	}
	if d.Files == nil {
		return append(lines, styledLine{
			text:  "  Загрузка снимка файлов рабочей копии…",
			style: ansiDim,
		})
	}
	snap := d.Files
	obsTime, ageText := formatFilesSnapshotAge(snap.ObservedAt, d.FilesFetchedAt, now)
	if !snap.Available {
		reason := workspaceFilesUnavailableRU(snap.UnavailableReason)
		msg := fmt.Sprintf("Недоступно (%s) · снимок %s (%s)", reason, obsTime, ageText)
		for _, wl := range WrapText(msg, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiYellow})
		}
		return lines
	}
	meta := fmt.Sprintf("Снимок %s (%s) · путей: %d", obsTime, ageText, len(snap.Files))
	if snap.BaseRevision != "" && snap.HeadRevision != "" {
		meta += fmt.Sprintf(" · база %s → HEAD %s", ShortID(snap.BaseRevision), ShortID(snap.HeadRevision))
	}
	for _, wl := range WrapText(meta, max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl, style: ansiDim})
	}
	if snap.Incomplete {
		notice := filesIncompleteNotice(snap.Truncated, snap.Hidden)
		for _, wl := range WrapText("! "+notice, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiYellow})
		}
	}
	if len(snap.Files) == 0 {
		emptyMsg := "Изменений относительно базы нет (отсутствие изменений не означает остановку или прогресс)."
		emptyStyle := ansiDim
		if snap.Incomplete {
			emptyMsg = "Безопасных путей для показа нет (все изменения скрыты или усечены)."
			emptyStyle = ansiYellow
		}
		for _, wl := range WrapText(emptyMsg, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: emptyStyle})
		}
		return lines
	}
	lines = append(lines, styledLine{
		text:  "  Относятся к запросу целиком (без привязки к автору или текущей операции):",
		style: ansiDim,
	})
	for _, p := range snap.Files {
		safePath := formatActivityFilePath(p, s.Secret)
		for _, wl := range WrapPreservingSpaces("• "+safePath, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl})
		}
	}
	lines = appendRequestSharedFilesLines(lines, s, d, snap, width, now)
	return lines
}

func appendRequestSharedFilesLines(lines []styledLine, s *State, d *RequestDetail, snap *RequestFilesSnapshot, width int, now time.Time) []styledLine {
	if snap == nil || (len(snap.SharedFiles) == 0 && !snap.SharedFilesIncomplete) {
		return lines
	}
	lines = append(lines, styledLine{}, styledLine{
		text:  " Общие файлы с другими активными запросами в том же репозитории:",
		style: ansiBoldYel,
	})
	if snap.SharedFilesIncomplete {
		for _, wl := range WrapText("! Список пересечений может быть неполным (часть соседних запросов недоступна, усечена или скрыта).", max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiYellow})
		}
	}
	for _, peer := range snap.SharedFiles {
		obsTime, ageText := formatFilesSnapshotAge(peer.ObservedAt, d.FilesFetchedAt, now)
		header := fmt.Sprintf("Запрос %s", ShortID(peer.RequestID))
		safeProj := SanitizeInline(RedactSecret(peer.ProjectName, s.Secret))
		safeGoal := SanitizeInline(RedactSecret(peer.RequestGoal, s.Secret))
		if peer.ProjectID != snap.ProjectID && safeProj != "" {
			header += " [" + safeProj + "]"
		}
		if safeGoal != "" {
			header += ": " + safeGoal
		}
		header += fmt.Sprintf(" (набл. %s, %s)", obsTime, ageText)
		if peer.Incomplete {
			header += " [неполн.]"
		}
		for _, wl := range WrapText("• "+header, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiYellow})
		}
		pathList := make([]string, 0, len(peer.Files))
		for _, p := range peer.Files {
			pathList = append(pathList, formatActivityFilePath(p, s.Secret))
		}
		for _, wl := range WrapPreservingSpaces("Пути: "+strings.Join(pathList, ", "), max(10, width-4)) {
			lines = append(lines, styledLine{text: "    " + wl, style: ansiDim})
		}
	}
	for _, wl := range WrapText("Совпадение путей носит справочный характер, не означает конфликт слияния и не создаёт сообщений или блокировок.", max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl, style: ansiDim})
	}
	return lines
}

func formatActivityFilePath(raw, secret string) string {
	redacted := RedactSecret(raw, secret)
	if activityPathNeedsExactRepr(redacted) {
		return FormatExactRepr(raw, secret)
	}
	return SanitizePreservingSpaces(redacted)
}

func activityPathNeedsExactRepr(s string) bool {
	if s == "" {
		return true
	}
	runes := []rune(s)
	if runes[0] == ' ' || runes[len(runes)-1] == ' ' {
		return true
	}
	prevSpace := false
	for _, r := range runes {
		if r == ' ' {
			if prevSpace {
				return true
			}
			prevSpace = true
			continue
		}
		prevSpace = false
		if r == '\t' || r == '\n' || r == '\r' || r < 0x20 || isStrippedRune(r) || (r > 0x7f && strings.TrimSpace(string(r)) == "") {
			return true
		}
	}
	return false
}

func formatFilesSnapshotAge(observedAt string, fetchedAt, now time.Time) (string, string) {
	obs, hasObs := parseRFC3339Time(observedAt)
	if hasObs {
		obsDisplay := obs
		if !now.IsZero() {
			obsDisplay = obs.In(now.Location())
		}
		obsStr := obsDisplay.Format("15:04:05")
		if now.IsZero() {
			return obsStr, "давность н/д"
		}
		var ageMS int64
		if !fetchedAt.IsZero() {
			ageMS = max(int64(0), fetchedAt.Sub(obs).Milliseconds()) + max(int64(0), now.Sub(fetchedAt).Milliseconds())
		} else {
			ageMS = max(int64(0), now.Sub(obs).Milliseconds())
		}
		return obsStr, FormatDurationMS(&ageMS) + " назад"
	}
	if fetchedAt.IsZero() {
		return "н/д", "давность н/д"
	}
	obsStr := fetchedAt.Format("15:04:05")
	if now.IsZero() {
		return obsStr, "давность н/д"
	}
	ageMS := max(int64(0), now.Sub(fetchedAt).Milliseconds())
	return obsStr, FormatDurationMS(&ageMS) + " назад"
}

func filesIncompleteNotice(truncated, hidden bool) string {
	switch {
	case truncated && hidden:
		return "Снимок неполный: часть путей усечена лимитом и часть скрыта правилами безопасности."
	case truncated:
		return "Снимок неполный: показана часть путей из-за ограничения списка."
	case hidden:
		return "Снимок неполный: часть чувствительных или небезопасных путей скрыта."
	default:
		return "Снимок неполный (возможны ненаблюдаемые вложенные изменения)."
	}
}

func workspaceFilesUnavailableRU(reason string) string {
	switch reason {
	case "project_archived":
		return "проект в архиве"
	case "request_not_active":
		return "запрос не активен"
	case "workspace_not_ready":
		return "рабочая копия ещё не готова"
	case "binding_changed":
		return "привязка рабочей копии или версии изменилась"
	case "workspace_invalid":
		return "рабочая копия не прошла проверку"
	case "timeout":
		return "превышен таймаут чтения Git"
	case "output_limit_exceeded":
		return "вывод Git превысил лимит"
	case "inspection_failed":
		return "сбой проверки рабочей копии"
	default:
		if reason == "" {
			return "причина не указана"
		}
		return SanitizeInline(reason)
	}
}
