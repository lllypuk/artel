package tui

import (
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type kanbanRequestGroup struct {
	RequestID       string
	RequestShortID  int64
	ProjectID       string
	ProjectName     string
	RequestGoal     string
	RequestState    string
	DeliveryStage   string
	UnknownProtocol bool
	PlanApproval    *domain.RequestPlanApproval
	OpenQuestions   int
	RequestBlocked  bool
	RequestBlocker  *store.KanbanBlocker
	ActiveReview    *store.OverviewReview
	LatestReview    *store.OverviewReview
	Cards           []store.KanbanTaskItem
	PrimaryTask     store.KanbanTaskItem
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
				RequestID:       task.RequestID,
				RequestShortID:  task.RequestShortID,
				ProjectID:       task.ProjectID,
				ProjectName:     task.ProjectName,
				RequestGoal:     task.RequestGoal,
				RequestState:    task.RequestState,
				DeliveryStage:   task.DeliveryStage,
				UnknownProtocol: task.UnknownProtocol,
				PlanApproval:    task.PlanApproval,
				OpenQuestions:   task.OpenQuestions,
				RequestBlocked:  task.RequestBlocked,
				RequestBlocker:  task.RequestBlocker,
				ActiveReview:    task.ActiveReview,
				LatestReview:    task.LatestReview,
				PrimaryTask:     task,
			})
		}
		g := &groups[idx]
		if task.UnknownProtocol {
			g.UnknownProtocol = true
		}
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

func kanbanGroupShowsChildCards(g *kanbanRequestGroup) bool {
	return len(g.Cards) > 0 && (g.PrimaryTask.ExecutionMode != domain.ExecutionModeDirect || len(g.Cards) != 1)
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
		if !kanbanGroupShowsChildCards(g) || (t.CollapsedRequests != nil && t.CollapsedRequests[g.RequestID]) {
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
			isHiddenDirectChild := task.ExecutionMode == domain.ExecutionModeDirect
			if !isHiddenDirectChild && task.Kind == "card" && task.CardID != nil && *task.CardID != "" &&
				(t.CollapsedRequests == nil || !t.CollapsedRequests[task.RequestID]) {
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

func (t *KanbanTasksState) selectedKanbanActionTarget() (task store.KanbanTaskItem, isTreeParent bool, ok bool) {
	if !t.GroupByRequest {
		item, found := t.selectedTask()
		return item, false, found
	}
	row, _, _, found := t.selectedTreeRow()
	if !found {
		return store.KanbanTaskItem{}, false, false
	}
	if row.Task != nil {
		return *row.Task, false, true
	}
	if row.Group != nil {
		// Parent request row with child cards (whether expanded or collapsed) is
		// ambiguous for card-scoped mutations and MUST NOT fall back to PrimaryTask.
		return row.Group.PrimaryTask, kanbanGroupShowsChildCards(row.Group), true
	}
	return store.KanbanTaskItem{}, false, false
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

func renderKanbanRequestTreeBody(s *State, t *KanbanTasksState, headerLines []styledLine, width, bodyHeight int) []styledLine {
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

	preview := buildTreeSelectionPreview(t, width, s.Secret)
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
			out = append(out, formatKanbanTreeCardLine(*r.Task, r.IsLast, selected, width, s.Secret))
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
	if kanbanGroupShowsChildCards(g) {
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
	if g.RequestShortID > 0 {
		fmt.Fprintf(&head, "#%d ", g.RequestShortID)
	} else {
		head.WriteString(ShortID(g.RequestID))
		head.WriteString(" ")
	}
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
	case g.UnknownProtocol:
		style = ansiBoldYel
	case g.RequestBlocked || (g.PlanApproval != nil && g.PlanApproval.Status == domain.PlanApprovalResearchBlocked):
		style = ansiBoldRed
	case g.OpenQuestions > 0 || (g.PlanApproval != nil && g.PlanApproval.Status == domain.PlanApprovalAwaitingApproval):
		style = ansiBoldYel
	case domain.IsRequestClosed(g.RequestState):
		style = ansiDim
	}
	if selected {
		style = ansiReverse
	}
	return styledLine{text: text, style: style}
}

func kanbanTreePlanApprovalTag(pa *domain.RequestPlanApproval, closed bool) string {
	if pa == nil || !pa.Required {
		return ""
	}
	if closed {
		if pa.Status == domain.PlanApprovalRejected {
			return "план отклонён"
		}
		return ""
	}
	switch pa.Status {
	case domain.PlanApprovalPendingProposal:
		return "исследование плана"
	case domain.PlanApprovalAwaitingApproval:
		return fmt.Sprintf("◆ план v%d", pa.CurrentProposalVersion)
	case domain.PlanApprovalResearchBlocked:
		return "! план заблок."
	case domain.PlanApprovalRejected:
		return "план отклонён"
	default:
		return ""
	}
}

func kanbanTreeRequestStageTag(g *kanbanRequestGroup, fallbackStage string) string {
	switch {
	case g.PrimaryTask.ClosedExternal || g.RequestState == domain.RequestClosedExternal:
		return "закрыто внешне"
	case g.RequestState == "done" && g.DeliveryStage != "":
		stageLabel, _ := formatClosedKanbanDeliveryLine(g.DeliveryStage)
		return stageLabel
	default:
		return fallbackStage
	}
}

func kanbanTreeRequestTags(g *kanbanRequestGroup) []string {
	var tags []string
	if g.UnknownProtocol {
		tags = append(tags, "! Неизв. прот.")
	}
	closed := domain.IsRequestClosed(g.RequestState)
	if paTag := kanbanTreePlanApprovalTag(g.PlanApproval, closed); paTag != "" {
		tags = append(tags, paTag)
	}
	if !closed && g.OpenQuestions > 0 {
		tags = append(tags, fmt.Sprintf("◆ вопр:%d", g.OpenQuestions))
	}
	if !closed && g.PrimaryTask.ExternalCompletionRecorded {
		tags = append(tags, "внешн. итог → закрыть")
	}
	if !closed && g.RequestBlocked {
		tags = append(tags, "! блок")
	}
	if g.PrimaryTask.ExecutionMode == domain.ExecutionModeDirect {
		tags = append(tags, "direct")
	}
	if kanbanGroupShowsChildCards(g) {
		done := 0
		for _, c := range g.Cards {
			if !c.UnknownProtocol && c.CardStage != nil && *c.CardStage == "done" {
				done++
			}
		}
		tags = append(tags, fmt.Sprintf("карт:%d/%d", done, len(g.Cards)))
		if stTag := kanbanTreeRequestStageTag(g, ""); stTag != "" {
			tags = append(tags, stTag)
		}
		return tags
	}
	return append(tags, kanbanTreeRequestStageTag(g, kanbanBoardStageRU(g.PrimaryTask.BoardStage)))
}

func kanbanTreeCardStageLabel(item store.KanbanTaskItem) string {
	switch {
	case item.UnknownProtocol:
		return "Неизв. прот."
	case item.ClosedExternal:
		return "закрыто внешне"
	case isItemChecking(item):
		return "проверяется"
	case item.CardResultState != nil &&
		item.CardResultState.AcceptanceState == domain.CardAcceptanceStateAccepted &&
		item.CardResultState.DeliveryTarget == domain.DeliveryTargetMR &&
		item.CardResultState.PublicationState != domain.CardPublicationStatePublished:
		return "ждёт MR"
	default:
		return kanbanBoardStageRU(item.BoardStage)
	}
}

func kanbanTreeCardStyle(item store.KanbanTaskItem, selected bool) string {
	if selected {
		return ansiReverse
	}
	switch {
	case item.UnknownProtocol:
		return ansiYellow
	case item.Blocked != nil || (item.ReviewBudget != nil && item.ReviewBudget.RepeatStopActive):
		return ansiRed
	case item.Running != nil:
		return ansiGreen
	case domain.IsRequestClosed(item.BoardStage):
		return ansiDim
	default:
		return ""
	}
}

func formatKanbanTreeCardLine(item store.KanbanTaskItem, isLast, selected bool, width int, secret string) styledLine {
	branch := "├─ "
	if isLast {
		branch = "└─ "
	}
	prefix := "    "
	if selected {
		prefix = "  > "
	}
	stage := kanbanTreeCardStageLabel(item)
	title := SanitizeInline(RedactSecret(item.Title, secret))
	if item.CardShortID > 0 {
		title = fmt.Sprintf("#%d %s", item.CardShortID, title)
	}
	parts := []string{fmt.Sprintf("%s%s[%s] %s", prefix, branch, stage, title)}
	if item.CardReviewStatus != "" {
		parts = append(parts, compactCardReviewStatusRU(item.CardReviewStatus, item.CardReviewRound))
	}
	if item.Running != nil {
		parts = append(parts, "работает "+formatKanbanTreeActor(item.Running.Role, item.Running.Participant, secret))
	} else if item.ResponsibleActor != "" {
		parts = append(parts, "отв: "+formatKanbanTreeActor(item.ResponsibleRole, item.ResponsibleActor, secret))
	}
	if item.CardRevision != "" {
		parts = append(parts, "карт."+ShortID(item.CardRevision))
	}
	switch {
	case item.ReviewBudget != nil && item.ReviewBudget.RepeatStopActive:
		rem := max(0, item.ReviewBudget.EffectiveMaxRounds-item.ReviewBudget.ConsumedRounds)
		parts = append(parts, fmt.Sprintf("! повтор ревью (%d/%d · ост. %d · владелец)", item.ReviewBudget.ConsumedRounds, item.ReviewBudget.EffectiveMaxRounds, rem))
	case isItemReviewBudgetAwaitingOwner(item) && item.ReviewBudget != nil && item.ReviewBudget.Exhausted && item.ReviewBudget.PauseMode == "":
		parts = append(parts, fmt.Sprintf("! лимит ревью (%d/%d · владелец)", item.ReviewBudget.ConsumedRounds, item.ReviewBudget.EffectiveMaxRounds))
	case item.Blocked != nil:
		parts = append(parts, "! блок")
	}
	return styledLine{text: Truncate(strings.Join(parts, " · "), width), style: kanbanTreeCardStyle(item, selected)}
}

func formatKanbanTreeActor(role, actor, secret string) string {
	safeActor := SanitizeInline(RedactSecret(actor, secret))
	if isCanonicalUUID(actor) {
		safeActor = ShortID(actor)
	}
	roleRU := kanbanActorRoleRU(role)
	if roleRU == "" {
		return safeActor
	}
	if safeActor == "" || strings.EqualFold(actor, role) || actor == domain.Coordinator {
		return roleRU
	}
	return roleRU + " " + safeActor
}

func kanbanActorRoleRU(role string) string {
	switch role {
	case domain.Coordinator:
		return "координатор"
	case "developer":
		return "разработчик"
	case "orchestrator":
		return "система"
	default:
		return SanitizeInline(role)
	}
}

func planApprovalStatusRU(status string) string {
	switch status {
	case domain.PlanApprovalPendingProposal:
		return "исследование плана"
	case domain.PlanApprovalAwaitingApproval:
		return "ожидает согласования"
	case domain.PlanApprovalResearchBlocked:
		return "исследование заблокировано"
	case domain.PlanApprovalApproved:
		return "план одобрен"
	case domain.PlanApprovalRejected:
		return "план отклонён"
	default:
		return SanitizeInline(status)
	}
}

func buildTreeSelectionPreview(t *KanbanTasksState, width int, secret string) []styledLine {
	row, _, _, ok := t.selectedTreeRow()
	if !ok || row.Group == nil {
		return nil
	}
	g := row.Group
	sep := styledLine{text: strings.Repeat("─", width), style: ansiDim}
	reqLabel := ShortID(g.RequestID)
	if g.RequestShortID > 0 {
		reqLabel = fmt.Sprintf("#%d (%s)", g.RequestShortID, reqLabel)
	}
	line1 := fmt.Sprintf(" Запрос %s · [%s] %s",
		reqLabel,
		SanitizeInline(RedactSecret(g.ProjectName, secret)),
		SanitizeInline(RedactSecret(g.RequestGoal, secret)),
	)
	var details []string
	if g.UnknownProtocol || (row.Task != nil && row.Task.UnknownProtocol) {
		details = append(details, "Неподдерживаемый протокол")
	}
	if row.Kind == "card" && row.Task != nil {
		task := *row.Task
		cardLabel := SanitizeInline(RedactSecret(task.Title, secret))
		if task.CardShortID > 0 {
			cardLabel = fmt.Sprintf("#%d %s", task.CardShortID, cardLabel)
		}
		details = append(details, "Карточка: "+cardLabel)
		details = append(details, "Стадия: "+kanbanBoardStageRU(task.BoardStage))
		if task.CardResultState != nil && task.CardResultState.LatestResultVersion > 0 {
			details = append(details, fmt.Sprintf("Результат: v%d (%s)", task.CardResultState.LatestResultVersion, SanitizeInline(task.CardResultState.AcceptanceState)))
		}
		if task.ReviewBudget != nil && (task.ReviewBudget.ConsumedRounds > 0 || task.ReviewBudget.Exhausted) {
			details = append(details, fmt.Sprintf("Ревью: %d/%d", task.ReviewBudget.ConsumedRounds, task.ReviewBudget.EffectiveMaxRounds))
		}
		if task.WaitReason != "" {
			details = append(details, "Ожидание: "+kanbanWaitReasonRU(task.WaitReason))
		}
	} else {
		details = append(details, fmt.Sprintf("Карточек: %d", len(g.Cards)))
		details = append(details, "Состояние: "+requestStateRU(g.RequestState))
	}
	if g.OpenQuestions > 0 {
		details = append(details, fmt.Sprintf("Вопросов владельцу: %d", g.OpenQuestions))
	}
	if g.PlanApproval != nil && g.PlanApproval.Required {
		details = append(details, fmt.Sprintf("План: %s (v%d)", planApprovalStatusRU(g.PlanApproval.Status), g.PlanApproval.CurrentProposalVersion))
	}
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
