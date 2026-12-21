package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/store"
)

// KanbanGoalsState holds the read-only Upstream goals Kanban screen state.
type KanbanGoalsState struct {
	ProjectID      string
	Limit          int
	After          string
	PageCursors    []string
	Loaded         bool
	LoadedQueryKey string
	ColInitialized bool
	Stale          bool
	LoadError      string
	RefreshError   string
	FetchedAt      time.Time
	AsOf           string
	Projects       []store.KanbanProject
	Goals          []store.KanbanGoalItem
	Truncated      bool
	NextAfter      string
	ActiveCol      int
	SelectedID     string
	ColScroll      []int
	ColLastIdx     []int
	LastVisCards   int
}

// KanbanTasksState holds the read-only Downstream tasks Kanban screen state.
type KanbanTasksState struct {
	ProjectID      string
	GoalID         string
	GoalTitle      string
	GoalProjectID  string
	Limit          int
	After          string
	PageCursors    []string
	Loaded         bool
	LoadedQueryKey string
	ColInitialized bool
	Stale          bool
	LoadError      string
	RefreshError   string
	FetchedAt      time.Time
	AsOf           string
	Projects       []store.KanbanProject
	Tasks          []store.KanbanTaskItem
	Truncated      bool
	NextAfter      string
	ActiveCol      int
	SelectedID     string
	ColScroll      []int
	ColLastIdx     []int
	LastVisCards   int
}

// KanbanGoalsUpdate carries one completed GET /v1/kanban/goals response.
type KanbanGoalsUpdate struct {
	QueryKey  string
	Report    store.KanbanGoalsReport
	FetchedAt time.Time
	Err       error
}

// KanbanTasksUpdate carries one completed GET /v1/kanban/tasks response.
type KanbanTasksUpdate struct {
	QueryKey  string
	Report    store.KanbanTasksReport
	FetchedAt time.Time
	Err       error
}

type kanbanGoalColumn struct {
	id    string
	title string
	items []store.KanbanGoalItem
}

type kanbanTaskColumn struct {
	id    string
	title string
	items []store.KanbanTaskItem
}

func (g *KanbanGoalsState) pageNumber() int {
	return len(g.PageCursors) + 1
}

func (g *KanbanGoalsState) effectiveLimit(defaultLimit int) int {
	if g.Limit > 0 {
		return g.Limit
	}
	if defaultLimit > 0 {
		return defaultLimit
	}
	return store.DefaultKanbanGoalsLimit
}

func (g *KanbanGoalsState) queryKey(defaultLimit int) string {
	return fmt.Sprintf("goals|%s|%s|%d", g.ProjectID, g.After, g.effectiveLimit(defaultLimit))
}

func (g *KanbanGoalsState) queryMatchesLoaded(defaultLimit int) bool {
	return g.Loaded && g.LoadedQueryKey == g.queryKey(defaultLimit)
}

func (g *KanbanGoalsState) beginQueryTransition() {
	g.LoadedQueryKey = ""
	g.SelectedID = ""
	g.ColScroll = nil
	g.ColLastIdx = nil
	g.ColInitialized = false
	g.Truncated = false
	g.NextAfter = ""
	g.LoadError = ""
	g.RefreshError = ""
	g.Stale = false
}

func (g *KanbanGoalsState) fetchAction(defaultLimit int) Action {
	return Action{
		Kind:      ActionFetchDetail,
		View:      ViewKanbanGoals,
		ProjectID: g.ProjectID,
		After:     g.After,
		Limit:     g.effectiveLimit(defaultLimit),
	}
}

func (t *KanbanTasksState) pageNumber() int {
	return len(t.PageCursors) + 1
}

func (t *KanbanTasksState) effectiveLimit(defaultLimit int) int {
	if t.Limit > 0 {
		return t.Limit
	}
	if defaultLimit > 0 {
		return defaultLimit
	}
	return store.DefaultKanbanTasksLimit
}

func (t *KanbanTasksState) queryKey(defaultLimit int) string {
	return fmt.Sprintf("tasks|%s|%s|%s|%d", t.ProjectID, t.GoalID, t.After, t.effectiveLimit(defaultLimit))
}

func (t *KanbanTasksState) queryMatchesLoaded(defaultLimit int) bool {
	return t.Loaded && t.LoadedQueryKey == t.queryKey(defaultLimit)
}

func (t *KanbanTasksState) beginQueryTransition() {
	t.LoadedQueryKey = ""
	t.SelectedID = ""
	t.ColScroll = nil
	t.ColLastIdx = nil
	t.ColInitialized = false
	t.Truncated = false
	t.NextAfter = ""
	t.LoadError = ""
	t.RefreshError = ""
	t.Stale = false
}

func (t *KanbanTasksState) fetchAction(defaultLimit int) Action {
	return Action{
		Kind:      ActionFetchDetail,
		View:      ViewKanbanTasks,
		ProjectID: t.ProjectID,
		GoalID:    t.GoalID,
		After:     t.After,
		Limit:     t.effectiveLimit(defaultLimit),
	}
}

func buildGoalColumns(goals []store.KanbanGoalItem) []kanbanGoalColumn {
	cols := []kanbanGoalColumn{
		{id: "idea", title: "Идеи"},
		{id: "research", title: "Исследование"},
		{id: "approval", title: "Согласование"},
		{id: "in_progress", title: "В работе"},
		{id: "done", title: "Завершено / Архив"},
	}
	for _, g := range goals {
		idx := goalColumnIndex(g.Stage)
		cols[idx].items = append(cols[idx].items, g)
	}
	return cols
}

func goalColumnIndex(stage string) int {
	switch stage {
	case "idea":
		return 0
	case "research":
		return 1
	case "awaiting_decision", "changes_requested":
		return 2
	case "in_progress":
		return 3
	default:
		return 4
	}
}

func buildTaskColumns(tasks []store.KanbanTaskItem) []kanbanTaskColumn {
	cols := []kanbanTaskColumn{
		{id: "waiting", title: "Ожидание"},
		{id: "development", title: "Разработка"},
		{id: "review", title: "Ревью"},
		{id: "testing", title: "Проверка"},
		{id: "delivery", title: "Поставка"},
		{id: "done", title: "Готово"},
	}
	var unknown []store.KanbanTaskItem
	for _, task := range tasks {
		if task.UnknownStage {
			unknown = append(unknown, task)
			continue
		}
		switch task.BoardStage {
		case "waiting":
			cols[0].items = append(cols[0].items, task)
		case "development":
			cols[1].items = append(cols[1].items, task)
		case "review":
			cols[2].items = append(cols[2].items, task)
		case "testing":
			cols[3].items = append(cols[3].items, task)
		case "delivery":
			cols[4].items = append(cols[4].items, task)
		case "done", "closed_external":
			cols[5].items = append(cols[5].items, task)
		default:
			unknown = append(unknown, task)
		}
	}
	if len(unknown) > 0 {
		cols = append(cols, kanbanTaskColumn{
			id:    "unknown",
			title: "Неизв. стадия",
			items: unknown,
		})
	}
	return cols
}

func ensureIntSliceLen(s []int, n int) []int {
	if len(s) >= n {
		return s[:n]
	}
	out := make([]int, n)
	copy(out, s)
	return out
}

func reconcileKanbanSelection(colCounts []int, activeCol *int, selectedID *string, colInitialized *bool, colLastIdx, colScroll *[]int, findSelected func() (int, int, bool), itemIDAt func(col, idx int) string) {
	nCols := len(colCounts)
	if nCols == 0 {
		*activeCol = 0
		*selectedID = ""
		return
	}
	*colLastIdx = ensureIntSliceLen(*colLastIdx, nCols)
	*colScroll = ensureIntSliceLen(*colScroll, nCols)
	if *activeCol < 0 || *activeCol >= nCols {
		*activeCol = 0
	}
	if *selectedID != "" {
		if col, idx, ok := findSelected(); ok {
			*activeCol = col
			(*colLastIdx)[col] = idx
			*colInitialized = true
			clampColScroll(*colScroll, col, idx, colCounts[col])
			return
		}
	}
	if colCounts[*activeCol] > 0 {
		idx := clampIndex((*colLastIdx)[*activeCol], colCounts[*activeCol])
		(*colLastIdx)[*activeCol] = idx
		*selectedID = itemIDAt(*activeCol, idx)
		*colInitialized = true
		clampColScroll(*colScroll, *activeCol, idx, colCounts[*activeCol])
		return
	}
	if !*colInitialized {
		for col, cnt := range colCounts {
			if cnt > 0 {
				*activeCol = col
				(*colLastIdx)[col] = 0
				*selectedID = itemIDAt(col, 0)
				*colInitialized = true
				clampColScroll(*colScroll, col, 0, cnt)
				return
			}
		}
	}
	// Active column is intentionally empty (or entire page is empty); keep activeCol and clear selection.
	*selectedID = ""
	(*colScroll)[*activeCol] = 0
}

func clampIndex(idx, total int) int {
	if total <= 0 {
		return 0
	}
	if idx < 0 {
		return 0
	}
	if idx >= total {
		return total - 1
	}
	return idx
}

func clampColScroll(colScroll []int, col, idx, total int) {
	if col < 0 || col >= len(colScroll) {
		return
	}
	if total <= 0 {
		colScroll[col] = 0
		return
	}
	if colScroll[col] < 0 {
		colScroll[col] = 0
	}
	if colScroll[col] > idx {
		colScroll[col] = idx
	}
	if colScroll[col] >= total {
		colScroll[col] = max(0, total-1)
	}
}

func (g *KanbanGoalsState) reconcileSelection() {
	cols := buildGoalColumns(g.Goals)
	counts := make([]int, len(cols))
	for i, c := range cols {
		counts[i] = len(c.items)
	}
	reconcileKanbanSelection(
		counts, &g.ActiveCol, &g.SelectedID, &g.ColInitialized, &g.ColLastIdx, &g.ColScroll,
		func() (int, int, bool) {
			for ci, c := range cols {
				for ii, item := range c.items {
					if item.ID == g.SelectedID {
						return ci, ii, true
					}
				}
			}
			return -1, -1, false
		},
		func(col, idx int) string {
			return cols[col].items[idx].ID
		},
	)
}

func (g *KanbanGoalsState) selectedGoal() (store.KanbanGoalItem, bool) {
	if g.SelectedID == "" {
		return store.KanbanGoalItem{}, false
	}
	for _, item := range g.Goals {
		if item.ID == g.SelectedID {
			return item, true
		}
	}
	return store.KanbanGoalItem{}, false
}

func (t *KanbanTasksState) reconcileSelection() {
	cols := buildTaskColumns(t.Tasks)
	counts := make([]int, len(cols))
	for i, c := range cols {
		counts[i] = len(c.items)
	}
	reconcileKanbanSelection(
		counts, &t.ActiveCol, &t.SelectedID, &t.ColInitialized, &t.ColLastIdx, &t.ColScroll,
		func() (int, int, bool) {
			for ci, c := range cols {
				for ii, item := range c.items {
					if item.ID == t.SelectedID {
						return ci, ii, true
					}
				}
			}
			return -1, -1, false
		},
		func(col, idx int) string {
			return cols[col].items[idx].ID
		},
	)
}

func (t *KanbanTasksState) selectedTask() (store.KanbanTaskItem, bool) {
	if t.SelectedID == "" {
		return store.KanbanTaskItem{}, false
	}
	for _, item := range t.Tasks {
		if item.ID == t.SelectedID {
			return item, true
		}
	}
	return store.KanbanTaskItem{}, false
}

// ApplyKanbanGoals updates any matching open ViewKanbanGoals frame in place,
// ignoring late responses for another page or project filter.
func (s *State) ApplyKanbanGoals(upd KanbanGoalsUpdate) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewKanbanGoals || frame.KanbanGoals == nil {
			continue
		}
		g := frame.KanbanGoals
		curKey := g.queryKey(s.KanbanGoalsLimit)
		if upd.QueryKey != "" && upd.QueryKey != curKey {
			continue
		}
		if upd.Err != nil {
			msg := kanbanErrText(upd.Err)
			if g.queryMatchesLoaded(s.KanbanGoalsLimit) {
				g.RefreshError = msg
				g.Stale = true
			} else {
				g.LoadError = msg
				g.RefreshError = ""
				g.Stale = false
				g.Truncated = false
				g.NextAfter = ""
				g.SelectedID = ""
			}
			continue
		}
		g.Loaded = true
		g.LoadedQueryKey = curKey
		g.Stale = false
		g.LoadError = ""
		g.RefreshError = ""
		g.FetchedAt = upd.FetchedAt
		g.AsOf = upd.Report.AsOf
		g.Projects = slices.Clone(upd.Report.Projects)
		g.Goals = slices.Clone(upd.Report.Goals)
		g.Truncated = upd.Report.Truncated
		g.NextAfter = upd.Report.NextAfter
		g.reconcileSelection()
	}
}

// ApplyKanbanTasks updates any matching open ViewKanbanTasks frame in place,
// ignoring late responses for another goal, page, or project filter.
func (s *State) ApplyKanbanTasks(upd KanbanTasksUpdate) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewKanbanTasks || frame.KanbanTasks == nil {
			continue
		}
		t := frame.KanbanTasks
		curKey := t.queryKey(s.KanbanTasksLimit)
		if upd.QueryKey != "" && upd.QueryKey != curKey {
			continue
		}
		if upd.Err != nil {
			msg := kanbanErrText(upd.Err)
			if t.queryMatchesLoaded(s.KanbanTasksLimit) {
				t.RefreshError = msg
				t.Stale = true
			} else {
				t.LoadError = msg
				t.RefreshError = ""
				t.Stale = false
				t.Truncated = false
				t.NextAfter = ""
				t.SelectedID = ""
			}
			continue
		}
		t.Loaded = true
		t.LoadedQueryKey = curKey
		t.Stale = false
		t.LoadError = ""
		t.RefreshError = ""
		t.FetchedAt = upd.FetchedAt
		t.AsOf = upd.Report.AsOf
		t.Projects = slices.Clone(upd.Report.Projects)
		t.Tasks = slices.Clone(upd.Report.Tasks)
		t.Truncated = upd.Report.Truncated
		t.NextAfter = upd.Report.NextAfter
		if t.GoalID != "" {
			for _, task := range t.Tasks {
				if task.GoalID != nil && *task.GoalID == t.GoalID && task.GoalTitle != nil && *task.GoalTitle != "" {
					t.GoalTitle = *task.GoalTitle
					break
				}
			}
		}
		t.reconcileSelection()
	}
}

func kanbanErrText(err error) string {
	switch err {
	case ErrUnauthorized:
		return "Ошибка авторизации (HTTP 401): проверьте --token-file"
	case ErrResponseTooLarge:
		return "Ответ доски превысил допустимый размер (HTTP 413)"
	case ErrNotFound:
		return "Данные доски не найдены (HTTP 404)"
	default:
		return "Не удалось загрузить данные доски с arteld (нажмите Esc для возврата к обзору)"
	}
}

func (s *State) openKanbanGoals() Action {
	g := &KanbanGoalsState{
		Limit: s.KanbanGoalsLimit,
	}
	s.Views = append(s.Views, ViewFrame{
		Kind:        ViewKanbanGoals,
		KanbanGoals: g,
	})
	return g.fetchAction(s.KanbanGoalsLimit)
}

func (s *State) openKanbanTasks(projectID, goalID, goalTitle, goalProjectID string) Action {
	t := &KanbanTasksState{
		ProjectID:     projectID,
		GoalID:        goalID,
		GoalTitle:     goalTitle,
		GoalProjectID: goalProjectID,
		Limit:         s.KanbanTasksLimit,
	}
	s.Views = append(s.Views, ViewFrame{
		Kind:        ViewKanbanTasks,
		KanbanTasks: t,
	})
	return t.fetchAction(s.KanbanTasksLimit)
}

func (s *State) openRequestFromKanbanTask(task store.KanbanTaskItem) Action {
	if task.RequestID == "" {
		return Action{Kind: ActionNone}
	}
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID:   task.RequestID,
			ProjectName: task.ProjectName,
		},
	})
	return Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: task.RequestID}
}

func (s *State) handleKanbanGoalsKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	g := cur.KanbanGoals
	if g == nil {
		return Action{Kind: ActionNone}
	}
	if matchRune(k, "aAфФtTеЕ") {
		return s.openKanbanTasks(g.ProjectID, "", "", "")
	}
	if matchRune(k, "fFаА") {
		g.ProjectID = s.nextKanbanProjectID(g.Projects, g.ProjectID)
		g.PageCursors = nil
		g.After = ""
		g.beginQueryTransition()
		return g.fetchAction(s.KanbanGoalsLimit)
	}
	if matchRune(k, "]nNтТ") {
		if g.queryMatchesLoaded(s.KanbanGoalsLimit) && g.Truncated && g.NextAfter != "" {
			g.PageCursors = append(g.PageCursors, g.After)
			g.After = g.NextAfter
			g.beginQueryTransition()
			return g.fetchAction(s.KanbanGoalsLimit)
		}
		return Action{Kind: ActionNone}
	}
	if matchRune(k, "[pPзЗ") {
		if len(g.PageCursors) > 0 {
			g.After = g.PageCursors[len(g.PageCursors)-1]
			g.PageCursors = g.PageCursors[:len(g.PageCursors)-1]
			g.beginQueryTransition()
			return g.fetchAction(s.KanbanGoalsLimit)
		}
		return Action{Kind: ActionNone}
	}
	if k.Code == KeyEnter {
		if g.queryMatchesLoaded(s.KanbanGoalsLimit) {
			if goal, ok := g.selectedGoal(); ok {
				return s.openKanbanTasks(g.ProjectID, goal.ID, goal.Title, goal.ProjectID)
			}
		}
		return Action{Kind: ActionNone}
	}
	if !g.queryMatchesLoaded(s.KanbanGoalsLimit) {
		return Action{Kind: ActionNone}
	}
	cols := buildGoalColumns(g.Goals)
	counts := make([]int, len(cols))
	for i, c := range cols {
		counts[i] = len(c.items)
	}
	applyKanbanNavKey(k, counts, &g.ActiveCol, &g.SelectedID, &g.ColInitialized, &g.ColLastIdx, &g.ColScroll, max(1, g.LastVisCards), pageHeight, func(col, idx int) string {
		return cols[col].items[idx].ID
	})
	return Action{Kind: ActionNone}
}

func (s *State) handleKanbanTasksKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	t := cur.KanbanTasks
	if t == nil {
		return Action{Kind: ActionNone}
	}
	if act, handled := s.handleKanbanTasksQueryKey(t, k); handled {
		return act
	}
	if k.Code == KeyEnter {
		if t.queryMatchesLoaded(s.KanbanTasksLimit) {
			if task, ok := t.selectedTask(); ok {
				return s.openRequestFromKanbanTask(task)
			}
		}
		return Action{Kind: ActionNone}
	}
	if !t.queryMatchesLoaded(s.KanbanTasksLimit) {
		return Action{Kind: ActionNone}
	}
	cols := buildTaskColumns(t.Tasks)
	counts := make([]int, len(cols))
	for i, c := range cols {
		counts[i] = len(c.items)
	}
	applyKanbanNavKey(k, counts, &t.ActiveCol, &t.SelectedID, &t.ColInitialized, &t.ColLastIdx, &t.ColScroll, max(1, t.LastVisCards), pageHeight, func(col, idx int) string {
		return cols[col].items[idx].ID
	})
	return Action{Kind: ActionNone}
}

func (s *State) handleKanbanTasksQueryKey(t *KanbanTasksState, k Key) (Action, bool) {
	if matchRune(k, "aAфФ") {
		if t.GoalID != "" {
			t.GoalID = ""
			t.GoalTitle = ""
			t.GoalProjectID = ""
			t.PageCursors = nil
			t.After = ""
			t.beginQueryTransition()
			return t.fetchAction(s.KanbanTasksLimit), true
		}
		return Action{Kind: ActionNone}, true
	}
	if matchRune(k, "fFаА") {
		nextProj := s.nextKanbanProjectID(t.Projects, t.ProjectID)
		t.ProjectID = nextProj
		if t.GoalID != "" && nextProj != "" && t.GoalProjectID != "" && nextProj != t.GoalProjectID {
			t.GoalID = ""
			t.GoalTitle = ""
			t.GoalProjectID = ""
		}
		t.PageCursors = nil
		t.After = ""
		t.beginQueryTransition()
		return t.fetchAction(s.KanbanTasksLimit), true
	}
	if matchRune(k, "]nNтТ") {
		if t.queryMatchesLoaded(s.KanbanTasksLimit) && t.Truncated && t.NextAfter != "" {
			t.PageCursors = append(t.PageCursors, t.After)
			t.After = t.NextAfter
			t.beginQueryTransition()
			return t.fetchAction(s.KanbanTasksLimit), true
		}
		return Action{Kind: ActionNone}, true
	}
	if matchRune(k, "[pPзЗ") {
		if len(t.PageCursors) > 0 {
			t.After = t.PageCursors[len(t.PageCursors)-1]
			t.PageCursors = t.PageCursors[:len(t.PageCursors)-1]
			t.beginQueryTransition()
			return t.fetchAction(s.KanbanTasksLimit), true
		}
		return Action{Kind: ActionNone}, true
	}
	return Action{Kind: ActionNone}, false
}

func applyKanbanNavKey(k Key, counts []int, activeCol *int, selectedID *string, colInitialized *bool, colLastIdx, colScroll *[]int, visCards, pageHeight int, itemIDAt func(col, idx int) string) {
	nCols := len(counts)
	if nCols == 0 {
		return
	}
	*colLastIdx = ensureIntSliceLen(*colLastIdx, nCols)
	*colScroll = ensureIntSliceLen(*colScroll, nCols)
	if *activeCol < 0 || *activeCol >= nCols {
		*activeCol = 0
	}
	switch {
	case k.Code == KeyLeft || matchRune(k, "hHрР"):
		if *activeCol > 0 {
			*activeCol--
			*colInitialized = true
			selectActiveColumnCard(counts, *activeCol, selectedID, *colLastIdx, *colScroll, visCards, itemIDAt)
		}
	case k.Code == KeyRight || matchRune(k, "lLдД"):
		if *activeCol < nCols-1 {
			*activeCol++
			*colInitialized = true
			selectActiveColumnCard(counts, *activeCol, selectedID, *colLastIdx, *colScroll, visCards, itemIDAt)
		}
	case k.Code == KeyTab:
		for step := 1; step <= nCols; step++ {
			cand := (*activeCol + step) % nCols
			if counts[cand] > 0 {
				*activeCol = cand
				*colInitialized = true
				selectActiveColumnCard(counts, *activeCol, selectedID, *colLastIdx, *colScroll, visCards, itemIDAt)
				break
			}
		}
	default:
		moveKanbanCardInColumn(k, counts[*activeCol], *activeCol, selectedID, *colLastIdx, *colScroll, visCards, pageHeight, itemIDAt)
	}
}

func selectActiveColumnCard(counts []int, col int, selectedID *string, colLastIdx, colScroll []int, visCards int, itemIDAt func(col, idx int) string) {
	total := counts[col]
	if total == 0 {
		*selectedID = ""
		colScroll[col] = 0
		return
	}
	idx := clampIndex(colLastIdx[col], total)
	colLastIdx[col] = idx
	*selectedID = itemIDAt(col, idx)
	adjustColumnScroll(colScroll, col, idx, total, visCards)
}

func moveKanbanCardInColumn(k Key, total, col int, selectedID *string, colLastIdx, colScroll []int, visCards, pageHeight int, itemIDAt func(col, idx int) string) {
	if total <= 0 {
		return
	}
	idx := clampIndex(colLastIdx[col], total)
	step := max(1, visCards)
	if step == 1 && pageHeight > 8 {
		step = max(1, pageHeight/6)
	}
	moved := false
	switch {
	case k.Code == KeyUp || matchRune(k, "kKлЛ"):
		idx = max(0, idx-1)
		moved = true
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		idx = min(total-1, idx+1)
		moved = true
	case k.Code == KeyPageUp:
		idx = max(0, idx-step)
		moved = true
	case k.Code == KeyPageDown:
		idx = min(total-1, idx+step)
		moved = true
	case k.Code == KeyHome || matchRune(k, "gп"):
		idx = 0
		moved = true
	case k.Code == KeyEnd || matchRune(k, "GП"):
		idx = total - 1
		moved = true
	}
	if !moved {
		return
	}
	colLastIdx[col] = idx
	*selectedID = itemIDAt(col, idx)
	adjustColumnScroll(colScroll, col, idx, total, visCards)
}

func adjustColumnScroll(colScroll []int, col, idx, total, visCards int) {
	if col < 0 || col >= len(colScroll) {
		return
	}
	if visCards < 1 {
		visCards = 1
	}
	if idx < colScroll[col] {
		colScroll[col] = idx
	}
	if idx >= colScroll[col]+visCards {
		colScroll[col] = idx - visCards + 1
	}
	maxStart := max(0, total-visCards)
	if colScroll[col] > maxStart {
		colScroll[col] = maxStart
	}
	if colScroll[col] < 0 {
		colScroll[col] = 0
	}
}

func (s *State) nextKanbanProjectID(boardProjects []store.KanbanProject, currentID string) string {
	ids := make([]string, 0, len(boardProjects)+len(s.Snapshot.Projects)+1)
	ids = append(ids, "")
	seen := map[string]struct{}{"": {}}
	for _, p := range boardProjects {
		if _, dup := seen[p.ID]; !dup && p.ID != "" {
			seen[p.ID] = struct{}{}
			ids = append(ids, p.ID)
		}
	}
	if len(ids) == 1 {
		for _, p := range s.Snapshot.Projects {
			if _, dup := seen[p.ID]; !dup && p.ID != "" {
				seen[p.ID] = struct{}{}
				ids = append(ids, p.ID)
			}
		}
	}
	if len(ids) <= 1 {
		return ""
	}
	for i, id := range ids {
		if id == currentID {
			return ids[(i+1)%len(ids)]
		}
	}
	return ids[0]
}

func kanbanProjectName(s *State, boardProjects []store.KanbanProject, projectID string) string {
	if projectID == "" {
		return "Все"
	}
	for _, p := range boardProjects {
		if p.ID == projectID {
			return p.Name
		}
	}
	for _, p := range s.Snapshot.Projects {
		if p.ID == projectID {
			return p.Name
		}
	}
	return ShortID(projectID)
}

func clearRequestFiles(d *RequestDetail) {
	if d == nil {
		return
	}
	d.Files = nil
	d.FilesFetchedAt = time.Time{}
	d.FilesError = ""
	d.FilesContext = ""
}

// requestFilesContextKey binds a cached RequestFilesSnapshot strictly to the
// active request's identity, state, version, workspace binding, and running
// attempt(s). Returns "" whenever the request is not confirmed active
// (in_progress), ensuring stale files are cleared immediately.
func requestFilesContextKey(s *State, d *RequestDetail) string {
	if d == nil || !d.Loaded || d.Request == nil {
		return ""
	}
	state := d.Request.State
	row, visible := s.findRequestRow(d.RequestID)
	if visible && row.State != "" {
		state = row.State
	}
	if state != "in_progress" {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s", d.RequestID, state)
	if d.Request.EpicWork != nil {
		fmt.Fprintf(&b, "|ew:%s:%d", d.Request.EpicWork.GoalID, d.Request.EpicWork.Version)
	}
	if d.Request.Workspace != nil {
		ws := d.Request.Workspace
		fmt.Fprintf(&b, "|ws:%s:%s:%s", ws.Branch, ws.BaseRevision, ws.State)
	}
	var cardSum int64
	for _, c := range d.Cards {
		cardSum += c.Version
	}
	fmt.Fprintf(&b, "|cv:%d", cardSum)
	if visible {
		fmt.Fprintf(&b, "|ov:%d", row.CardVersionSum)
		if row.running != nil {
			fmt.Fprintf(&b, "|or:%s:%s:%s", row.running.Participant, row.running.ClaimID, row.running.TurnPhase)
		}
	}
	if d.Metrics != nil && !d.MetricsFailed {
		for _, item := range d.Metrics.Live.Running {
			if item.RequestID == d.RequestID {
				fmt.Fprintf(&b, "|lr:%s:%s:%s", item.Participant, item.ClaimID, item.TurnPhase)
			}
		}
	}
	return b.String()
}

func syncRequestFilesContext(s *State, d *RequestDetail) {
	if d == nil {
		return
	}
	ctxKey := requestFilesContextKey(s, d)
	if ctxKey == "" || (d.FilesContext != "" && d.FilesContext != ctxKey) {
		clearRequestFiles(d)
	}
}

// ApplyRequestFiles updates any matching open ViewRequest frame with a fresh
// worktree files snapshot only if connection is fresh and context still matches.
func (s *State) ApplyRequestFiles(requestID, contextKey string, snap *RequestFilesSnapshot, fetchedAt time.Time, err error) {
	if s.Status != StatusFresh {
		return
	}
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequest || frame.Request == nil || frame.Request.RequestID != requestID {
			continue
		}
		d := frame.Request
		curKey := requestFilesContextKey(s, d)
		if curKey == "" || curKey != contextKey {
			clearRequestFiles(d)
			continue
		}
		if err != nil {
			d.Files = nil
			d.FilesFetchedAt = time.Time{}
			d.FilesContext = curKey
			d.FilesError = requestFilesErrText(err)
			continue
		}
		if snap == nil {
			clearRequestFiles(d)
			continue
		}
		copySnap := *snap
		copySnap.Files = slices.Clone(snap.Files)
		d.Files = &copySnap
		d.FilesFetchedAt = fetchedAt
		d.FilesError = ""
		d.FilesContext = curKey
	}
}

func requestFilesErrText(err error) string {
	switch err {
	case ErrUnauthorized:
		return "ошибка авторизации (HTTP 401)"
	case ErrResponseTooLarge:
		return "снимок превысил лимит размера (HTTP 413)"
	case ErrNotFound:
		return "запрос не найден (HTTP 404)"
	default:
		return "не удалось получить снимок файлов с arteld"
	}
}
