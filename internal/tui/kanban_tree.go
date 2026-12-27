package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type kanbanRequestGroup struct {
	RequestID      string
	ProjectID      string
	ProjectName    string
	RequestGoal    string
	RequestState   string
	PlanApproval   *domain.RequestPlanApproval
	OpenQuestions  int
	RequestBlocked bool
	RequestBlocker *store.KanbanBlocker
	ActiveReview   *store.OverviewReview
	LatestReview   *store.OverviewReview
	Cards          []store.KanbanTaskItem
	PrimaryTask    store.KanbanTaskItem
}

type kanbanTreeRow struct {
	Key       string
	Kind      string // "request" | "card"
	RequestID string
	Group     *kanbanRequestGroup
	Task      *store.KanbanTaskItem
	IsLast    bool
}

func buildKanbanRequestGroups(tasks []store.KanbanTaskItem) []kanbanRequestGroup {
	byID := make(map[string]int, len(tasks))
	groups := make([]kanbanRequestGroup, 0, len(tasks))
	for _, task := range tasks {
		idx, ok := byID[task.RequestID]
		if !ok {
			idx = len(groups)
			byID[task.RequestID] = idx
			groups = append(groups, kanbanRequestGroup{
				RequestID:      task.RequestID,
				ProjectID:      task.ProjectID,
				ProjectName:    task.ProjectName,
				RequestGoal:    task.RequestGoal,
				RequestState:   task.RequestState,
				PlanApproval:   task.PlanApproval,
				OpenQuestions:  task.OpenQuestions,
				RequestBlocked: task.RequestBlocked,
				RequestBlocker: task.RequestBlocker,
				ActiveReview:   task.ActiveReview,
				LatestReview:   task.LatestReview,
				PrimaryTask:    task,
			})
		}
		g := &groups[idx]
		if task.OpenQuestions > g.OpenQuestions {
			g.OpenQuestions = task.OpenQuestions
		}
		if task.RequestBlocked {
			g.RequestBlocked = true
			if g.RequestBlocker == nil {
				g.RequestBlocker = task.RequestBlocker
			}
		}
		if g.PlanApproval == nil && task.PlanApproval != nil {
			g.PlanApproval = task.PlanApproval
		}
		if g.ActiveReview == nil && task.ActiveReview != nil {
			g.ActiveReview = task.ActiveReview
		}
		if task.Kind == "card" && task.CardID != nil && *task.CardID != "" {
			g.Cards = append(g.Cards, task)
		}
	}
	return groups
}

func (t *KanbanTasksState) buildTreeRows() ([]kanbanRequestGroup, []kanbanTreeRow) {
	groups := buildKanbanRequestGroups(t.Tasks)
	rows := make([]kanbanTreeRow, 0, len(groups)+len(t.Tasks))
	for i := range groups {
		g := &groups[i]
		rows = append(rows, kanbanTreeRow{
			Key:       "req:" + g.RequestID,
			Kind:      "request",
			RequestID: g.RequestID,
			Group:     g,
		})
		if len(g.Cards) == 0 || (t.CollapsedRequests != nil && t.CollapsedRequests[g.RequestID]) {
			continue
		}
		for ci := range g.Cards {
			card := &g.Cards[ci]
			rows = append(rows, kanbanTreeRow{
				Key:       "card:" + card.ID,
				Kind:      "card",
				RequestID: g.RequestID,
				Group:     g,
				Task:      card,
				IsLast:    ci == len(g.Cards)-1,
			})
		}
	}
	return groups, rows
}

func (t *KanbanTasksState) toggleGroupByRequest() {
	if !t.GroupByRequest {
		if task, ok := t.selectedTask(); ok {
			if task.Kind == "card" && task.CardID != nil && *task.CardID != "" {
				t.TreeSelectedKey = "card:" + task.ID
			} else {
				t.TreeSelectedKey = "req:" + task.RequestID
			}
		}
		t.GroupByRequest = true
		t.reconcileTreeSelection()
		return
	}
	if task, ok := t.selectedTaskForAction(); ok {
		t.SelectedID = task.ID
	}
	t.GroupByRequest = false
	t.reconcileSelection()
}

func (t *KanbanTasksState) reconcileTreeSelection() {
	_, rows := t.buildTreeRows()
	if len(rows) == 0 {
		t.TreeSelectedKey = ""
		t.TreeScroll = 0
		t.TreeLastIdx = 0
		return
	}
	if t.TreeSelectedKey != "" {
		for i, r := range rows {
			if r.Key == t.TreeSelectedKey {
				t.TreeLastIdx = i
				t.clampTreeScroll(len(rows))
				return
			}
		}
	}
	idx := clampIndex(t.TreeLastIdx, len(rows))
	t.TreeLastIdx = idx
	t.TreeSelectedKey = rows[idx].Key
	t.clampTreeScroll(len(rows))
}

func (t *KanbanTasksState) clampTreeScroll(total int) {
	vis := max(1, t.TreeLastVisRows)
	if t.TreeLastIdx < t.TreeScroll {
		t.TreeScroll = t.TreeLastIdx
	}
	if t.TreeLastIdx >= t.TreeScroll+vis {
		t.TreeScroll = t.TreeLastIdx - vis + 1
	}
	maxStart := max(0, total-vis)
	if t.TreeScroll > maxStart {
		t.TreeScroll = maxStart
	}
	if t.TreeScroll < 0 {
		t.TreeScroll = 0
	}
}

func (t *KanbanTasksState) selectedTreeRow() (kanbanTreeRow, int, []kanbanTreeRow, bool) {
	_, rows := t.buildTreeRows()
	if len(rows) == 0 {
		return kanbanTreeRow{}, -1, rows, false
	}
	t.reconcileTreeSelection()
	for i, r := range rows {
		if r.Key == t.TreeSelectedKey {
			return r, i, rows, true
		}
	}
	return rows[0], 0, rows, true
}

func (t *KanbanTasksState) selectedTaskForAction() (store.KanbanTaskItem, bool) {
	if !t.GroupByRequest {
		return t.selectedTask()
	}
	row, _, _, ok := t.selectedTreeRow()
	if !ok {
		return store.KanbanTaskItem{}, false
	}
	if row.Task != nil {
		return *row.Task, true
	}
	if row.Group != nil {
		return row.Group.PrimaryTask, true
	}
	return store.KanbanTaskItem{}, false
}

func (t *KanbanTasksState) applyKanbanTreeNavKey(k Key, pageHeight int) {
	row, idx, rows, ok := t.selectedTreeRow()
	if !ok {
		return
	}
	step := max(1, t.TreeLastVisRows)
	if step == 1 && pageHeight > 8 {
		step = max(1, pageHeight-6)
	}
	switch {
	case k.Code == KeyUp || matchRune(k, "kKлЛ"):
		idx = max(0, idx-1)
		t.selectTreeIndex(rows, idx)
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		idx = min(len(rows)-1, idx+1)
		t.selectTreeIndex(rows, idx)
	case k.Code == KeyPageUp:
		idx = max(0, idx-step)
		t.selectTreeIndex(rows, idx)
	case k.Code == KeyPageDown:
		idx = min(len(rows)-1, idx+step)
		t.selectTreeIndex(rows, idx)
	case k.Code == KeyHome || matchRune(k, "gп"):
		t.selectTreeIndex(rows, 0)
	case k.Code == KeyEnd || matchRune(k, "GП"):
		t.selectTreeIndex(rows, len(rows)-1)
	case k.Code == KeyLeft || matchRune(k, "hHрР"):
		t.collapseOrParentTreeRow(row)
	case k.Code == KeyRight || matchRune(k, "lLдД"):
		t.expandTreeRow(row)
	case k.Code == KeyRune && k.Rune == ' ':
		t.toggleTreeRowCollapse(row)
	}
}

func (t *KanbanTasksState) selectTreeIndex(rows []kanbanTreeRow, idx int) {
	if len(rows) == 0 {
		return
	}
	idx = clampIndex(idx, len(rows))
	t.TreeLastIdx = idx
	t.TreeSelectedKey = rows[idx].Key
	t.clampTreeScroll(len(rows))
}

func (t *KanbanTasksState) collapseOrParentTreeRow(row kanbanTreeRow) {
	if row.Kind == "card" {
		t.TreeSelectedKey = "req:" + row.RequestID
		t.reconcileTreeSelection()
		return
	}
	if row.Group == nil || len(row.Group.Cards) == 0 {
		return
	}
	if t.CollapsedRequests == nil {
		t.CollapsedRequests = make(map[string]bool)
	}
	t.CollapsedRequests[row.RequestID] = true
	t.reconcileTreeSelection()
}

func (t *KanbanTasksState) expandTreeRow(row kanbanTreeRow) {
	if row.Group == nil || len(row.Group.Cards) == 0 {
		return
	}
	if t.CollapsedRequests != nil {
		delete(t.CollapsedRequests, row.RequestID)
	}
	t.reconcileTreeSelection()
}

func (t *KanbanTasksState) toggleTreeRowCollapse(row kanbanTreeRow) {
	if row.Group == nil || len(row.Group.Cards) == 0 {
		return
	}
	if t.CollapsedRequests == nil {
		t.CollapsedRequests = make(map[string]bool)
	}
	if t.CollapsedRequests[row.RequestID] {
		delete(t.CollapsedRequests, row.RequestID)
	} else {
		t.CollapsedRequests[row.RequestID] = true
		if row.Kind == "card" {
			t.TreeSelectedKey = "req:" + row.RequestID
		}
	}
	t.reconcileTreeSelection()
}

func renderKanbanRequestTreeBody(s *State, t *KanbanTasksState, headerLines []styledLine, width, bodyHeight int, now time.Time) []styledLine {
	out := make([]styledLine, 0, bodyHeight)
	out = append(out, headerLines...)
	if len(t.Tasks) == 0 {
		out = append(out, styledLine{})
		for _, wl := range WrapText("Задач по выбранному фильтру нет. Нажмите f для смены проекта или Esc для возврата.", max(10, width-2)) {
			out = append(out, styledLine{text: "  " + wl, style: ansiDim})
		}
		return padLinesToHeight(out, bodyHeight)
	}
	_, rows := t.buildTreeRows()
	t.reconcileTreeSelection()

	preview := buildTreeSelectionPreview(t, width, now, s.Secret)
	used := len(out) + len(preview)
	visRows := max(1, bodyHeight-used)
	t.TreeLastVisRows = visRows
	t.clampTreeScroll(len(rows))

	end := min(len(rows), t.TreeScroll+visRows)
	for i := t.TreeScroll; i < end; i++ {
		r := rows[i]
		selected := r.Key == t.TreeSelectedKey
		if r.Kind == "request" {
			out = append(out, formatKanbanTreeRequestLine(r.Group, t.CollapsedRequests[r.RequestID], selected, t.ProjectID == "", width, s.Secret))
		} else {
			out = append(out, formatKanbanTreeCardLine(*r.Task, r.IsLast, selected, t.FetchedAt, now, width, s.Secret))
		}
	}
	for len(out)+len(preview) < bodyHeight {
		out = append(out, styledLine{})
	}
	out = append(out, preview...)
	if len(out) > bodyHeight {
		out = out[:bodyHeight]
	}
	return out
}

func formatKanbanTreeRequestLine(g *kanbanRequestGroup, collapsed, selected, showProject bool, width int, secret string) styledLine {
	marker := "·"
	if len(g.Cards) > 0 {
		if collapsed {
			marker = "▸"
		} else {
			marker = "▾"
		}
	}
	prefix := "  "
	if selected {
		prefix = "> "
	}
	var head strings.Builder
	head.WriteString(prefix)
	head.WriteString(marker)
	head.WriteString(" ")
	if showProject && g.ProjectName != "" {
		head.WriteString("[")
		head.WriteString(SanitizeInline(RedactSecret(g.ProjectName, secret)))
		head.WriteString("] ")
	}
	head.WriteString(ShortID(g.RequestID))
	head.WriteString(" ")
	head.WriteString(SanitizeInline(RedactSecret(g.RequestGoal, secret)))

	tags := kanbanTreeRequestTags(g)
	right := ""
	if len(tags) > 0 {
		right = " [" + strings.Join(tags, " · ") + "]"
	}
	avail := max(12, width-DisplayWidth(right))
	text := Truncate(head.String(), avail) + right
	style := ansiBoldCyn
	switch {
	case g.RequestBlocked || (g.PlanApproval != nil && g.PlanApproval.Status == domain.PlanApprovalResearchBlocked):
		style = ansiBoldRed
	case g.OpenQuestions > 0 || (g.PlanApproval != nil && g.PlanApproval.Status == domain.PlanApprovalAwaitingApproval):
		style = ansiBoldYel
	case g.RequestState == "done" || g.RequestState == domain.RequestClosedExternal || g.RequestState == domain.RequestPlanRejected:
		style = ansiDim
	}
	if selected {
		style = ansiReverse
	}
	return styledLine{text: text, style: style}
}

func kanbanTreeRequestTags(g *kanbanRequestGroup) []string {
	var tags []string
	if g.PlanApproval != nil && g.PlanApproval.Required {
		switch g.PlanApproval.Status {
		case domain.PlanApprovalPendingProposal:
			tags = append(tags, "исследование плана")
		case domain.PlanApprovalAwaitingApproval:
			tags = append(tags, fmt.Sprintf("◆ план v%d", g.PlanApproval.CurrentProposalVersion))
		case domain.PlanApprovalResearchBlocked:
			tags = append(tags, "! план заблок.")
		case domain.PlanApprovalRejected:
			tags = append(tags, "план отклонён")
		}
	}
	if g.OpenQuestions > 0 {
		tags = append(tags, fmt.Sprintf("◆ вопр:%d", g.OpenQuestions))
	}
	if g.RequestBlocked {
		tags = append(tags, "! блок")
	}
	if len(g.Cards) > 0 {
		done := 0
		for _, c := range g.Cards {
			if c.BoardStage == "done" || c.BoardStage == "closed_external" || c.BoardStage == "rejected" {
				done++
			}
		}
		tags = append(tags, fmt.Sprintf("карт:%d/%d", done, len(g.Cards)))
	} else {
		tags = append(tags, kanbanStageTitleRU(g.PrimaryTask.BoardStage, g.PrimaryTask.ClosedExternal))
	}
	return tags
}

func formatKanbanTreeCardLine(item store.KanbanTaskItem, isLast, selected bool, fetchedAt, now time.Time, width int, secret string) styledLine {
	branch := "├─ "
	if isLast {
		branch = "└─ "
	}
	prefix := "    "
	if selected {
		prefix = "  > "
	}
	stage := kanbanStageTitleRU(item.BoardStage, item.ClosedExternal)
	title := SanitizeInline(RedactSecret(item.Title, secret))
	var parts []string
	parts = append(parts, fmt.Sprintf("%s%s[%s] %s", prefix, branch, stage, title))
	if item.CardReviewStatus != "" {
		revLabel := item.CardReviewStatus
		if item.CardReviewRound > 0 {
			revLabel += fmt.Sprintf(" r%d", item.CardReviewRound)
		}
		parts = append(parts, revLabel)
	}
	if item.Running != nil {
		parts = append(parts, "работает "+SanitizeInline(item.Running.Participant))
	} else if item.ResponsibleActor != "" {
		parts = append(parts, "отв:"+SanitizeInline(item.ResponsibleActor))
	}
	if item.CardRevision != "" {
		parts = append(parts, "карт."+ShortID(item.CardRevision))
	}
	if item.Blocked != nil {
		parts = append(parts, "! блок")
	}
	_ = fetchedAt
	_ = now
	text := Truncate(strings.Join(parts, " · "), width)
	style := ""
	switch {
	case item.Blocked != nil:
		style = ansiRed
	case item.Running != nil:
		style = ansiGreen
	case item.BoardStage == "done" || item.BoardStage == "closed_external" || item.BoardStage == "rejected":
		style = ansiDim
	}
	if selected {
		style = ansiReverse
	}
	return styledLine{text: text, style: style}
}

func kanbanStageTitleRU(stage string, closedExternal bool) string {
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
		if closedExternal {
			return "Закрыт извне"
		}
		return "Готово"
	case "rejected":
		return "Отклонён"
	default:
		return "Неизв. стадия"
	}
}

func buildTreeSelectionPreview(t *KanbanTasksState, width int, now time.Time, secret string) []styledLine {
	row, _, _, ok := t.selectedTreeRow()
	if !ok || row.Group == nil {
		return nil
	}
	g := row.Group
	sep := styledLine{text: strings.Repeat("─", width), style: ansiDim}
	line1 := fmt.Sprintf(" Запрос %s · [%s] %s",
		ShortID(g.RequestID),
		SanitizeInline(RedactSecret(g.ProjectName, secret)),
		SanitizeInline(RedactSecret(g.RequestGoal, secret)),
	)
	var details []string
	if row.Kind == "card" && row.Task != nil {
		task := *row.Task
		details = append(details, "Карточка: "+SanitizeInline(RedactSecret(task.Title, secret)))
		details = append(details, "Стадия: "+kanbanStageTitleRU(task.BoardStage, task.ClosedExternal))
		if task.WaitReason != "" {
			details = append(details, "Ожидание: "+task.WaitReason)
		}
	} else {
		details = append(details, fmt.Sprintf("Карточек: %d", len(g.Cards)))
		details = append(details, "Состояние: "+SanitizeInline(g.RequestState))
	}
	if g.OpenQuestions > 0 {
		details = append(details, fmt.Sprintf("Вопросов владельцу: %d", g.OpenQuestions))
	}
	if g.PlanApproval != nil && g.PlanApproval.Required {
		details = append(details, fmt.Sprintf("План: %s (v%d)", g.PlanApproval.Status, g.PlanApproval.CurrentProposalVersion))
	}
	_ = now
	return []styledLine{
		sep,
		{text: Truncate(line1, width), style: ansiBoldCyn},
		{text: Truncate(" "+strings.Join(details, " · "), width), style: ansiDim},
	}
}

func padLinesToHeight(lines []styledLine, height int) []styledLine {
	for len(lines) < height {
		lines = append(lines, styledLine{})
	}
	if len(lines) > height {
		return lines[:height]
	}
	return lines
}
