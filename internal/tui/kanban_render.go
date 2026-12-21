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

func renderKanbanGoalsBody(s *State, cur *ViewFrame, width, bodyHeight int, now time.Time) []styledLine {
	g := cur.KanbanGoals
	if g == nil {
		return []styledLine{{text: "  Нет данных канбана целей.", style: ansiDim}}
	}
	headerLines := buildKanbanGoalsHeader(s, g, width)
	if !g.queryMatchesLoaded(s.KanbanGoalsLimit) {
		if g.LoadError != "" {
			return append(headerLines,
				styledLine{},
				styledLine{text: "  Ошибка: " + g.LoadError, style: ansiBoldRed},
				styledLine{text: "  Нажмите Esc чтобы вернуться к обзору, или r для повтора.", style: ansiCyan},
			)
		}
		return append(headerLines,
			styledLine{},
			styledLine{text: "  Загрузка целей (Upstream)…", style: ansiYellow},
		)
	}
	cols := buildGoalColumns(g.Goals)
	g.reconcileSelection()
	rCols := make([]kanbanRenderedCol, len(cols))
	for ci, col := range cols {
		rc := kanbanRenderedCol{
			title:    col.title,
			count:    len(col.items),
			active:   ci == g.ActiveCol,
			scroll:   g.ColScroll[ci],
			emptyMsg: "(пусто)",
		}
		for _, item := range col.items {
			rc.cards = append(rc.cards, formatGoalCard(item, item.ID == g.SelectedID, g.ProjectID == "", g.FetchedAt, now, s.Secret))
		}
		rCols[ci] = rc
	}
	preview := buildGoalSelectionPreview(g, width, now, s.Secret)
	out := renderKanbanLayout(headerLines, rCols, g.ActiveCol, &g.ColScroll, &g.LastVisCards, preview, width, bodyHeight, len(g.Goals) == 0,
		"Целей по выбранному фильтру нет. Нажмите a для всех задач, f для смены проекта или Esc для обзора.")
	return out
}

func renderKanbanTasksBody(s *State, cur *ViewFrame, width, bodyHeight int, now time.Time) []styledLine {
	t := cur.KanbanTasks
	if t == nil {
		return []styledLine{{text: "  Нет данных канбана задач.", style: ansiDim}}
	}
	headerLines := buildKanbanTasksHeader(s, t, width)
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
			styledLine{text: "  Загрузка задач (Downstream)…", style: ansiYellow},
		)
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
	emptyHint := "Задач по выбранному фильтру нет. Нажмите f для смены проекта или Esc для возврата."
	if t.GoalID != "" {
		emptyHint = "Для выбранной цели пока нет работ на этой странице. Нажмите a чтобы показать все задачи, или Esc для возврата."
	}
	out := renderKanbanLayout(headerLines, rCols, t.ActiveCol, &t.ColScroll, &t.LastVisCards, preview, width, bodyHeight, len(t.Tasks) == 0, emptyHint)
	return out
}

func buildKanbanGoalsHeader(s *State, g *KanbanGoalsState, width int) []styledLine {
	projName := kanbanProjectName(s, g.Projects, g.ProjectID)
	countSuffix := fmt.Sprintf("%d", len(g.Goals))
	if g.Truncated {
		countSuffix += "+"
	}
	title := fmt.Sprintf(" КАНБАН ЦЕЛЕЙ (Upstream) · Проект: %s · Стр. %d · Загружено: %s",
		SanitizeInline(projName), g.pageNumber(), countSuffix)
	if width < kanbanMultiColMinWidth {
		title = fmt.Sprintf(" ЦЕЛИ · Пр.: %s · Стр.%d (%s)", SanitizeInline(projName), g.pageNumber(), countSuffix)
	}
	lines := []styledLine{{text: title, style: ansiBoldCyn}}
	lines = appendKanbanBanners(lines, g.Stale, g.RefreshError, g.Truncated || g.pageNumber() > 1, g.FetchedAt, width)
	return lines
}

func buildKanbanTasksHeader(s *State, t *KanbanTasksState, width int) []styledLine {
	projName := kanbanProjectName(s, t.Projects, t.ProjectID)
	scope := "Все задачи"
	if t.GoalID != "" {
		gt := t.GoalTitle
		if gt == "" {
			gt = ShortID(t.GoalID)
		}
		scope = "Цель: " + SanitizeInline(RedactSecret(gt, s.Secret))
	}
	countSuffix := fmt.Sprintf("%d", len(t.Tasks))
	if t.Truncated {
		countSuffix += "+"
	}
	title := fmt.Sprintf(" КАНБАН ЗАДАЧ (Downstream) · %s · Проект: %s · Стр. %d · Загружено: %s",
		scope, SanitizeInline(projName), t.pageNumber(), countSuffix)
	if width < kanbanMultiColMinWidth {
		title = fmt.Sprintf(" ЗАДАЧИ · %s · Стр.%d (%s)", scope, t.pageNumber(), countSuffix)
	}
	lines := []styledLine{{text: title, style: ansiBoldCyn}}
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
		} else if len(cells) > 0 {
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

func formatGoalCard(item store.KanbanGoalItem, selected, showProject bool, fetchedAt, now time.Time, secret string) kanbanRenderedCard {
	prefix := "  "
	if selected {
		prefix = "▸ "
	}
	title := SanitizeInline(RedactSecret(item.Title, secret))
	if showProject && item.ProjectName != "" {
		title = "[" + SanitizeInline(item.ProjectName) + "] " + title
	}
	line1Style := goalTitleStyle(item)
	if selected {
		line1Style = ansiReverse
	}

	line2, line2Style := formatGoalStatusLine(item)
	line3, line3Style := formatGoalActivityOrAttentionLine(item, fetchedAt, now, secret)

	return kanbanRenderedCard{
		sel: selected,
		lines: [3]styledSpan{
			{text: prefix + title, style: line1Style},
			{text: "  " + line2, style: line2Style},
			{text: "  " + line3, style: line3Style},
		},
	}
}

func goalTitleStyle(item store.KanbanGoalItem) string {
	switch {
	case item.WorksSummary.Blocked > 0:
		return ansiBoldRed
	case item.WorksSummary.OpenQuestions > 0 || item.Stage == "awaiting_decision" || item.Stage == "changes_requested":
		return ansiYellow
	case item.Stage == "in_progress":
		return ansiGreen
	case item.Stage == "deferred" || item.Stage == "rejected":
		return ansiDim
	default:
		return ansiBold
	}
}

func formatGoalStatusLine(item store.KanbanGoalItem) (string, string) {
	ws := item.WorksSummary
	switch item.Stage {
	case "idea":
		return "v0 · без предложения", ansiDim
	case "research":
		if item.Research != nil {
			stateRU, stStyle := researchStateRU(item.Research.State)
			txt := "Исслед.: " + stateRU
			if item.Research.ReasonCode != "" {
				txt += " (" + SanitizeInline(item.Research.ReasonCode) + ")"
			}
			return txt, stStyle
		}
		return "Исследование", ansiCyan
	case "awaiting_decision":
		txt := fmt.Sprintf("v%d · ждёт решения", item.CurrentVersion)
		if item.ApprovedVersion > 0 && item.ApprovedVersion != item.CurrentVersion {
			txt += fmt.Sprintf(" (в раб. v%d)", item.ApprovedVersion)
		}
		return txt, ansiYellow
	case "changes_requested":
		return fmt.Sprintf("v%d · доработка", item.CurrentVersion), ansiYellow
	case "in_progress":
		txt := fmt.Sprintf("v%d · раб:%d/%d", item.ApprovedVersion, ws.FreshDone, ws.ScopeTotal)
		if ws.InProgress > 0 {
			txt += fmt.Sprintf(" · акт:%d", ws.InProgress)
		}
		return txt, ansiGreen
	case "works_completed":
		return fmt.Sprintf("v%d · раб:%d/%d · без приёмки", item.ApprovedVersion, ws.FreshDone, ws.ScopeTotal), ansiCyan
	case "deferred":
		return fmt.Sprintf("v%d · отложена", item.CurrentVersion), ansiDim
	case "rejected":
		return fmt.Sprintf("v%d · отклонена", item.CurrentVersion), ansiDim
	default:
		return "Стадия: " + SanitizeInline(item.Stage), ansiYellow
	}
}

func formatGoalActivityOrAttentionLine(item store.KanbanGoalItem, fetchedAt, now time.Time, secret string) (string, string) {
	ws := item.WorksSummary
	if item.Stage == "works_completed" && item.CompletionNotice != "" {
		return SanitizeInline(item.CompletionNotice), ansiYellow
	}
	if ws.Blocked > 0 {
		return fmt.Sprintf("[Блок:%d] · вопр:%d", ws.Blocked, ws.OpenQuestions), ansiRed
	}
	if ws.OpenQuestions > 0 {
		return fmt.Sprintf("[Вопр:%d] · раб:%d", ws.OpenQuestions, ws.InProgress), ansiYellow
	}
	for _, w := range item.Works {
		if w.Running != nil {
			return formatCompactRunning(w.Running, fetchedAt, now), ansiGreen
		}
	}
	if ws.Suspended > 0 {
		return fmt.Sprintf("Приост.: %d (смена версии)", ws.Suspended), ansiYellow
	}
	if ws.WaitingDependencies > 0 {
		return fmt.Sprintf("Ждёт завис.: %d", ws.WaitingDependencies), ansiYellow
	}
	if item.Research != nil && !item.Research.Current && item.Research.State != "" {
		st, stStyle := researchStateRU(item.Research.State)
		return "Посл. исслед.: " + st, stStyle
	}
	if item.CurrentDecisionComment != "" {
		return SanitizeInline(RedactSecret(item.CurrentDecisionComment, secret)), ansiDim
	}
	if ws.ClosedExternal > 0 {
		return fmt.Sprintf("Закрыто извне: %d", ws.ClosedExternal), ansiDim
	}
	return fmt.Sprintf("Работ: %d (связ.: %d)", ws.ScopeTotal, ws.LinkedTotal), ansiDim
}

func formatTaskCard(item store.KanbanTaskItem, selected, showProject bool, fetchedAt, now time.Time, secret string) kanbanRenderedCard {
	prefix := "  "
	if selected {
		prefix = "▸ "
	}
	title := SanitizeInline(RedactSecret(item.Title, secret))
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
	if item.ClosedExternal || domain.IsRequestClosed(item.RequestState) {
		return ansiDim
	}
	switch {
	case item.Blocked != nil || item.RequestBlocked:
		return ansiBoldRed
	case item.OpenQuestions > 0 || item.UnknownStage || item.VersionSuspended || item.Queued != nil:
		return ansiYellow
	case item.Running != nil:
		return ansiGreen
	case item.ActiveReview != nil || item.BoardStage == "delivery":
		return ansiCyan
	case item.BoardStage == "done":
		return ansiDim
	default:
		return ansiBold
	}
}

func formatTaskPrimaryLine(item store.KanbanTaskItem, fetchedAt, now time.Time) (string, string) {
	if item.ClosedExternal {
		return "Закрыт извне", ansiDim
	}
	if domain.IsRequestClosed(item.RequestState) {
		if item.Running != nil {
			return formatCompactRunning(item.Running, fetchedAt, now), ansiGreen
		}
		return "Готово", ansiDim
	}
	if item.Running != nil {
		return formatCompactRunning(item.Running, fetchedAt, now), ansiGreen
	}
	if item.Blocked != nil {
		return fmt.Sprintf("Блок (%s): %s", shortRoleRU(item.Blocked.Role), blockerKindRU(item.Blocked.BlockerKind)), ansiRed
	}
	if item.ActiveReview != nil {
		return fmt.Sprintf("Ревью r%d: %s", item.ActiveReview.Round, compactReviewStateRU(item.ActiveReview.State)), ansiCyan
	}
	if item.OpenQuestions > 0 {
		return fmt.Sprintf("Вопрос владельцу (%d)", item.OpenQuestions), ansiYellow
	}
	if item.Queued != nil {
		return fmt.Sprintf("Очередь (%s) · %s", shortRoleRU(item.Queued.Role), compactQueueReasonRU(item.Queued.QueueReason)), ansiYellow
	}
	if item.UnknownStage {
		return "Неизвестная стадия", ansiYellow
	}
	if item.BoardStage == "delivery" {
		return "Поставка: " + stageDetailRU(item.StageDetail), ansiCyan
	}
	if item.InConsultation {
		return "Консультация до старта", ansiCyan
	}
	if item.RequestRunning != nil {
		return "Запрос: " + formatCompactRunning(item.RequestRunning, fetchedAt, now), ansiDim
	}
	return kanbanBoardStageRU(item.BoardStage), ansiDim
}

func shouldShowTaskWaitReason(item store.KanbanTaskItem) bool {
	return item.WaitReason != ""
}

func formatTaskSecondaryLine(item store.KanbanTaskItem, showProject bool) (string, string) {
	var parts []string
	style := ansiDim
	setWarn := func(st string) {
		if style == ansiDim {
			style = st
		}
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
	if item.ActiveReview != nil && item.Running != nil {
		parts = append(parts, fmt.Sprintf("[Ревью r%d]", item.ActiveReview.Round))
	}
	if item.VersionSuspended {
		parts = append(parts, fmt.Sprintf("Приост. v%d→v%d", item.EffectiveGoalVersion, item.GoalCurrentVersion))
		setWarn(ansiYellow)
	} else if shouldShowTaskWaitReason(item) {
		parts = append(parts, kanbanWaitReasonRU(item.WaitReason))
		setWarn(ansiYellow)
	}
	if cardDeps := countUnsatisfiedCardDeps(item.CardDependencies); cardDeps > 0 {
		parts = append(parts, fmt.Sprintf("ждёт карт.:%d", cardDeps))
		setWarn(ansiYellow)
	}
	if epicDeps := countUnsatisfiedEpicDeps(item.EpicDependencies); epicDeps > 0 {
		parts = append(parts, fmt.Sprintf("ждёт раб.:%d", epicDeps))
		setWarn(ansiYellow)
	}
	if showProject && item.ProjectName != "" {
		parts = append(parts, "["+SanitizeInline(item.ProjectName)+"]")
	}
	if len(parts) == 0 {
		if item.GoalTitle != nil && *item.GoalTitle != "" {
			return SanitizeInline(*item.GoalTitle), ansiDim
		}
		return "Запрос " + ShortID(item.RequestID), ansiDim
	}
	return strings.Join(parts, " · "), style
}

func buildGoalSelectionPreview(g *KanbanGoalsState, width int, now time.Time, secret string) []styledLine {
	item, ok := g.selectedGoal()
	if !ok {
		return nil
	}
	stage := goalStageRU(item.Stage)
	head := fmt.Sprintf(" Выбрано: [%s] %s · %s · v%d",
		SanitizeInline(item.ProjectName), SanitizeInline(RedactSecret(item.Title, secret)), stage, item.CurrentVersion)
	if item.ApprovedVersion > 0 {
		head += fmt.Sprintf(" (утв. v%d)", item.ApprovedVersion)
	}
	var details []string
	if item.CompletionNotice != "" {
		details = append(details, item.CompletionNotice)
	}
	if item.Research != nil {
		st, _ := researchStateRU(item.Research.State)
		details = append(details, "исслед.: "+st)
	}
	ws := item.WorksSummary
	details = append(details, fmt.Sprintf("работ: %d/%d (акт:%d, блок:%d, вопр:%d)",
		ws.FreshDone, ws.ScopeTotal, ws.InProgress, ws.Blocked, ws.OpenQuestions))
	for _, w := range item.Works {
		if w.Running != nil {
			details = append(details, formatDetailedRunning(w.Running, g.FetchedAt, now))
			break
		}
	}
	line2 := " " + strings.Join(details, " · ")
	_ = width
	return []styledLine{
		{text: head, style: ansiBold},
		{text: line2, style: ansiCyan},
	}
}

func buildTaskSelectionPreview(t *KanbanTasksState, width int, now time.Time, secret string) []styledLine {
	item, ok := t.selectedTask()
	if !ok {
		return nil
	}
	stage := formatTaskPreviewStage(item)
	reqBadge := ShortID(item.RequestID)
	if item.Kind == "card" && item.RequestState != "" {
		reqBadge += " (" + requestStateRU(item.RequestState) + ")"
	}
	head := fmt.Sprintf(" Выбрано: %s · %s · [%s] · запрос %s",
		SanitizeInline(RedactSecret(item.Title, secret)), stage, SanitizeInline(item.ProjectName), reqBadge)
	details := formatTaskPreviewDetails(item, t.FetchedAt, now, secret)
	_ = width
	return []styledLine{
		{text: head, style: ansiBold},
		{text: " " + strings.Join(details, " · "), style: ansiCyan},
	}
}

func formatTaskPreviewStage(item store.KanbanTaskItem) string {
	if item.ClosedExternal {
		return "Закрыт извне"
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

func formatTaskPreviewDetails(item store.KanbanTaskItem, fetchedAt, now time.Time, secret string) []string {
	var details []string
	if item.GoalTitle != nil && *item.GoalTitle != "" {
		goalPart := "цель: " + SanitizeInline(RedactSecret(*item.GoalTitle, secret))
		if item.EffectiveGoalVersion > 0 {
			goalPart += fmt.Sprintf(" (v%d", item.EffectiveGoalVersion)
			if item.GoalCurrentVersion > item.EffectiveGoalVersion {
				goalPart += fmt.Sprintf("/v%d", item.GoalCurrentVersion)
			}
			goalPart += ")"
		}
		details = append(details, goalPart)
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
	if item.ActiveReview != nil {
		details = append(details, fmt.Sprintf("ревью r%d (%s)", item.ActiveReview.Round, reviewStateRU(item.ActiveReview.State)))
	}
	if item.OpenQuestions > 0 {
		details = append(details, fmt.Sprintf("вопросов: %d", item.OpenQuestions))
	}
	if cd := countUnsatisfiedCardDeps(item.CardDependencies); cd > 0 {
		details = append(details, fmt.Sprintf("завис. карточек: %d", cd))
	}
	if ed := countUnsatisfiedEpicDeps(item.EpicDependencies); ed > 0 {
		details = append(details, fmt.Sprintf("завис. работ: %d", ed))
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
	case "researcher":
		return "Исслед."
	default:
		if role == "" {
			return "Агент"
		}
		return SanitizeInline(role)
	}
}

func goalStageRU(stage string) string {
	switch stage {
	case "idea":
		return "Идея"
	case "research":
		return "Исследование"
	case "awaiting_decision":
		return "Согласование"
	case "changes_requested":
		return "На доработке"
	case "in_progress":
		return "В работе"
	case "works_completed":
		return "Работы завершены"
	case "deferred":
		return "Отложена"
	case "rejected":
		return "Отклонена"
	default:
		return SanitizeInline(stage)
	}
}

func researchStateRU(state domain.EpicResearchState) (string, string) {
	switch state {
	case domain.EpicResearchQueued:
		return "в очереди", ansiYellow
	case domain.EpicResearchSetup:
		return "подготовка", ansiYellow
	case domain.EpicResearchRunning:
		return "выполняется", ansiGreen
	case domain.EpicResearchProposed:
		return "предложено", ansiCyan
	case domain.EpicResearchFailed:
		return "ошибка", ansiRed
	case domain.EpicResearchSuperseded:
		return "заменено", ansiDim
	case domain.EpicResearchUnknown:
		return "исход неизвестен", ansiYellow
	default:
		return SanitizeInline(string(state)), ansiDim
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
	case "version_suspended":
		return "Приост. сменой версии"
	case "goal_unapproved":
		return "Цель не утверждена"
	case "epic_dependency":
		return "Ждёт зависимости цели"
	case "consultation":
		return "Ждёт соглас. плана"
	case "card_dependency":
		return "Ждёт карточки"
	case "owner_question":
		return "Ждёт ответа владельца"
	case "ready_for_slot":
		return "Ждёт слот"
	case "directed_message":
		return "Ждёт запуска (сообщ.)"
	case "setup_retry_backoff":
		return "Пауза повтора подг."
	case "not_materialized":
		return "Запрос ещё не создан"
	case "missing_request":
		return "Связанный запрос отсутствует"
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

func countUnsatisfiedEpicDeps(deps []store.KanbanEpicDependency) int {
	n := 0
	for _, d := range deps {
		if !d.Satisfied {
			n++
		}
	}
	return n
}

func formatKanbanGoalsFooter(width int) string {
	candidates := []string{
		" ←/→ колонки · ↑/↓ выбор · Enter задачи цели · a все задачи · f проект · [/] стр. · Esc обзор · r · ? · q",
		" ←/→ кол. · ↑/↓ · Enter задачи · a все · f проект · [/] стр. · Esc обзор · r · ? · q",
		" ←/→ · ↑/↓ · Enter · a все · f пр. · [/] · Esc · q",
	}
	for _, c := range candidates {
		if DisplayWidth(c) <= width {
			return c
		}
	}
	return candidates[len(candidates)-1]
}

func formatKanbanTasksFooter(width int, filteredByGoal bool) string {
	candidates := []string{
		" ←/→ колонки · ↑/↓ выбор · Enter детали · f проект · [/] стр. · Esc назад · r обновить · ? · q",
		" ←/→ кол. · ↑/↓ · Enter детали · f проект · [/] стр. · Esc назад · r · ? · q",
		" ←/→ · ↑/↓ · Enter · f пр. · [/] · Esc · q",
	}
	if filteredByGoal {
		candidates = []string{
			" ←/→ колонки · ↑/↓ выбор · Enter детали · a все задачи · f проект · [/] стр. · Esc назад · r · ? · q",
			" ←/→ кол. · ↑/↓ · Enter детали · a все · f пр. · [/] стр. · Esc назад · r · q",
			" ←/→ · ↑/↓ · Enter · a все · [/] · Esc · q",
		}
	}
	for _, c := range candidates {
		if DisplayWidth(c) <= width {
			return c
		}
	}
	return candidates[len(candidates)-1]
}

func formatMainFooter(width int) string {
	candidates := []string{
		" ↑/↓ выбор · b цели · t задачи · Tab внимание/лента · Enter открыть · c завершённые · r обновить · ? справка · q выход",
		" ↑/↓ выбор · b цели · t задачи · Tab · Enter · c завершённые · r обновить · ? справка · q выход",
		" ↑/↓ · b цели · t задачи · Enter · c заверш. · r · ? · q",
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
