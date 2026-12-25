package tui

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lllypuk/artel/internal/store"
)

type FlowViewMode string

const (
	FlowModeSummary FlowViewMode = "summary"
	FlowModeList    FlowViewMode = "list"
	FlowModeUnit    FlowViewMode = "unit"
)

type flowIndicatorOption struct {
	Kind  string
	Label string
}

var flowIndicatorOptions = []flowIndicatorOption{
	{Kind: store.FlowListWIP, Label: "WIP (в работе и ждёт поставки)"},
	{Kind: store.FlowListAwaitingDelivery, Label: "Ждёт подтверждения поставки"},
	{Kind: store.FlowListDelivered, Label: "Поставлено за период"},
	{Kind: store.FlowListIncoming, Label: "Входящие (до старта)"},
	{Kind: store.FlowListCancelled, Label: "Учёт отменён"},
	{Kind: store.FlowListUnlinked, Label: "Запросы без связи"},
	{Kind: store.FlowListAll, Label: "Все единицы потока"},
}

// FlowViewState tracks the read-only Project Flow view, drill-down stack,
// filters, cursor history, and single-snapshot identity.
type FlowViewState struct {
	ProjectID      string
	ProjectName    string
	Mode           FlowViewMode
	Bucket         string // day | week
	IndicatorIdx   int
	ListKind       string
	CursorStack    []string // previous cursors for back pagination
	CurrentCursor  string
	PageLimit      int
	SelectedUnitID string
	SelectedIdx    int
	AttemptIdx     int

	SnapshotID  string
	Report      *store.ProjectFlowMetricsReport
	Loading     bool
	Stale       bool
	StaleNotice string
	LoadError   string
	FetchedAt   time.Time
	ActiveQuery string
	LoadedQuery string
}

func (f *FlowViewState) hasFreshLoadedData() bool {
	return !f.Loading && !f.Stale && f.LoadError == "" && f.Report != nil &&
		f.Report.ProjectID == f.ProjectID && f.LoadedQuery != "" && f.LoadedQuery == f.queryKey()
}

func (f *FlowViewState) canDrillDownFromSummary() bool {
	return !f.Stale && f.Report != nil && f.Report.ProjectID == f.ProjectID &&
		f.Report.Window.Bucket == f.Bucket &&
		f.SnapshotID != "" && f.Report.SnapshotID == f.SnapshotID
}

func flowParamsKey(p FlowFetchParams) string {
	return fmt.Sprintf("flow:%s:%s:%s:%s:%s:%s:%d",
		p.ProjectID, p.Bucket, p.List, p.UnitID, p.SnapshotID, p.After, p.Limit)
}

type FlowUpdate struct {
	QueryKey  string
	Report    store.ProjectFlowMetricsReport
	FetchedAt time.Time
	Err       error
}

func (f *FlowViewState) fetchParams() FlowFetchParams {
	limit := f.PageLimit
	if limit <= 0 {
		limit = 25
	}
	p := FlowFetchParams{
		ProjectID: f.ProjectID,
		Bucket:    f.Bucket,
	}
	switch f.Mode {
	case FlowModeList:
		p.List = f.ListKind
		p.SnapshotID = f.SnapshotID
		p.After = f.CurrentCursor
		p.Limit = limit
	case FlowModeUnit:
		p.UnitID = f.SelectedUnitID
		p.SnapshotID = f.SnapshotID
	}
	return p
}

func (f *FlowViewState) queryKey() string {
	return flowParamsKey(f.fetchParams())
}

func (f *FlowViewState) prepareManualRefresh(cur *ViewFrame) Action {
	f.SnapshotID = ""
	f.LoadedQuery = ""
	f.Stale = false
	f.StaleNotice = ""
	f.LoadError = ""
	f.CurrentCursor = ""
	f.CursorStack = nil
	if f.Mode != FlowModeSummary {
		f.Mode = FlowModeSummary
	}
	if cur != nil {
		cur.Scroll = 0
	}
	f.Loading = true
	f.ActiveQuery = f.queryKey()
	return f.fetchAction()
}

func (f *FlowViewState) fetchAction() Action {
	p := f.fetchParams()
	return Action{
		Kind:       ActionFetchDetail,
		View:       ViewFlow,
		ProjectID:  p.ProjectID,
		FlowParams: &p,
	}
}

func (s *State) openFlowView() Action {
	projectID, projectName := s.defaultFlowProject()
	bucket := store.FlowBucketDay
	fs := &FlowViewState{
		ProjectID:   projectID,
		ProjectName: projectName,
		Mode:        FlowModeSummary,
		Bucket:      bucket,
		PageLimit:   25,
	}
	s.Views = append(s.Views, ViewFrame{Kind: ViewFlow, Flow: fs})
	if projectID == "" {
		return Action{Kind: ActionNone}
	}
	fs.Loading = true
	fs.ActiveQuery = fs.queryKey()
	return fs.fetchAction()
}

func (s *State) defaultFlowProject() (string, string) {
	rows := s.SelectableRows()
	if idx := s.SelectedRowIndex(rows); idx >= 0 && idx < len(rows) {
		r := rows[idx]
		if r.Request != nil && r.Request.ProjectID != "" {
			return r.Request.ProjectID, r.Request.ProjectName
		}
		if r.Attention != nil && r.Attention.ProjectID != "" {
			return r.Attention.ProjectID, r.Attention.ProjectName
		}
	}
	if len(s.Snapshot.Projects) > 0 {
		p := s.Snapshot.Projects[0]
		return p.ID, p.Name
	}
	return "", ""
}

func (s *State) handleFlowKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	f := cur.Flow
	if f == nil {
		s.popView()
		return Action{Kind: ActionNone}
	}
	if k.Code == KeyEsc || k.Code == KeyBackspace {
		return s.handleFlowBack(cur, f)
	}
	if matchRune(k, "pPзЗ]") {
		return s.cycleFlowProject(cur, f, 1)
	}
	if matchRune(k, "[") {
		return s.cycleFlowProject(cur, f, -1)
	}
	if matchRune(k, "dDвВ") && f.Bucket != store.FlowBucketDay {
		return f.resetToSummaryWithBucket(cur, store.FlowBucketDay)
	}
	if matchRune(k, "wWцЦ") && f.Bucket != store.FlowBucketWeek {
		return f.resetToSummaryWithBucket(cur, store.FlowBucketWeek)
	}
	switch f.Mode {
	case FlowModeSummary:
		return s.handleFlowSummaryKey(cur, f, k, pageHeight)
	case FlowModeList:
		return s.handleFlowListKey(cur, f, k, pageHeight)
	case FlowModeUnit:
		return s.handleFlowUnitKey(cur, f, k, pageHeight)
	default:
		return Action{Kind: ActionNone}
	}
}

func (f *FlowViewState) resetToSummaryWithBucket(cur *ViewFrame, bucket string) Action {
	f.Bucket = bucket
	f.Mode = FlowModeSummary
	f.SnapshotID = ""
	f.Report = nil
	f.LoadedQuery = ""
	f.CurrentCursor = ""
	f.CursorStack = nil
	f.Stale = false
	f.StaleNotice = ""
	f.LoadError = ""
	cur.Scroll = 0
	if f.ProjectID == "" {
		return Action{Kind: ActionNone}
	}
	f.Loading = true
	f.ActiveQuery = f.queryKey()
	return f.fetchAction()
}

func (s *State) cycleFlowProject(cur *ViewFrame, f *FlowViewState, delta int) Action {
	projects := s.Snapshot.Projects
	if len(projects) <= 1 {
		return Action{Kind: ActionNone}
	}
	idx := 0
	for i, p := range projects {
		if p.ID == f.ProjectID {
			idx = i
			break
		}
	}
	next := (idx + delta + len(projects)) % len(projects)
	f.ProjectID = projects[next].ID
	f.ProjectName = projects[next].Name
	f.Mode = FlowModeSummary
	f.SnapshotID = ""
	f.CurrentCursor = ""
	f.CursorStack = nil
	f.SelectedUnitID = ""
	f.SelectedIdx = 0
	f.AttemptIdx = 0
	f.Report = nil
	f.LoadedQuery = ""
	f.Stale = false
	f.StaleNotice = ""
	f.LoadError = ""
	cur.Scroll = 0
	f.Loading = true
	f.ActiveQuery = f.queryKey()
	return f.fetchAction()
}

func (s *State) handleFlowBack(cur *ViewFrame, f *FlowViewState) Action {
	switch f.Mode {
	case FlowModeUnit:
		if f.Stale || f.SnapshotID == "" {
			f.Mode = FlowModeSummary
			f.CurrentCursor = ""
			f.CursorStack = nil
			cur.Scroll = 0
			return Action{Kind: ActionNone}
		}
		if f.ListKind != "" {
			f.Mode = FlowModeList
			f.LoadedQuery = ""
			f.StaleNotice = ""
			cur.Scroll = 0
			f.Loading = true
			f.ActiveQuery = f.queryKey()
			return f.fetchAction()
		}
		f.Mode = FlowModeSummary
		cur.Scroll = 0
		return Action{Kind: ActionNone}
	case FlowModeList:
		f.Mode = FlowModeSummary
		if f.Stale {
			f.CurrentCursor = ""
			f.CursorStack = nil
		} else {
			f.StaleNotice = ""
		}
		cur.Scroll = 0
		return Action{Kind: ActionNone}
	default:
		s.popView()
		return Action{Kind: ActionNone}
	}
}

func (s *State) handleFlowSummaryKey(cur *ViewFrame, f *FlowViewState, k Key, pageHeight int) Action {
	switch {
	case k.Code == KeyUp || matchRune(k, "kKлЛ"):
		if f.IndicatorIdx > 0 {
			f.IndicatorIdx--
		}
		return Action{Kind: ActionNone}
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		if f.IndicatorIdx < len(flowIndicatorOptions)-1 {
			f.IndicatorIdx++
		}
		return Action{Kind: ActionNone}
	case k.Code == KeyEnter:
		if f.ProjectID == "" || !f.canDrillDownFromSummary() {
			return Action{Kind: ActionNone}
		}
		f.ListKind = flowIndicatorOptions[f.IndicatorIdx].Kind
		f.Mode = FlowModeList
		f.CurrentCursor = ""
		f.CursorStack = nil
		f.SelectedIdx = 0
		f.LoadedQuery = ""
		f.StaleNotice = ""
		cur.Scroll = 0
		f.Loading = true
		f.ActiveQuery = f.queryKey()
		return f.fetchAction()
	default:
		applyDetailScrollKey(cur, k, pageHeight)
		return Action{Kind: ActionNone}
	}
}

func (s *State) handleFlowListKey(cur *ViewFrame, f *FlowViewState, k Key, pageHeight int) Action {
	if !f.hasFreshLoadedData() {
		return Action{Kind: ActionNone}
	}
	if moveFlowListSelection(f, k, max(1, pageHeight-3)) {
		return Action{Kind: ActionNone}
	}
	switch {
	case matchRune(k, "nNтТ"):
		return f.advanceFlowListPage(cur)
	case matchRune(k, "bBиИ"):
		return f.retreatFlowListPage(cur)
	case k.Code == KeyEnter:
		return s.openSelectedFlowRow(cur, f)
	default:
		return Action{Kind: ActionNone}
	}
}

func moveFlowListSelection(f *FlowViewState, k Key, step int) bool {
	count := f.currentListRowCount()
	switch {
	case k.Code == KeyUp || matchRune(k, "kKлЛ"):
		if f.SelectedIdx > 0 {
			f.SelectedIdx--
			f.syncSelectedUnitID()
		}
		return true
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		if count > 0 && f.SelectedIdx < count-1 {
			f.SelectedIdx++
			f.syncSelectedUnitID()
		}
		return true
	case k.Code == KeyPageUp:
		if count > 0 {
			f.SelectedIdx = max(0, f.SelectedIdx-step)
			f.syncSelectedUnitID()
		}
		return true
	case k.Code == KeyPageDown:
		if count > 0 {
			f.SelectedIdx = min(count-1, f.SelectedIdx+step)
			f.syncSelectedUnitID()
		}
		return true
	case k.Code == KeyHome:
		if count > 0 {
			f.SelectedIdx = 0
			f.syncSelectedUnitID()
		}
		return true
	case k.Code == KeyEnd:
		if count > 0 {
			f.SelectedIdx = count - 1
			f.syncSelectedUnitID()
		}
		return true
	default:
		return false
	}
}

func (f *FlowViewState) advanceFlowListPage(cur *ViewFrame) Action {
	if f.SnapshotID == "" || f.Report == nil || f.Report.List == nil || f.Report.List.NextCursor == nil || *f.Report.List.NextCursor == "" {
		return Action{Kind: ActionNone}
	}
	f.CursorStack = append(f.CursorStack, f.CurrentCursor)
	f.CurrentCursor = *f.Report.List.NextCursor
	f.SelectedIdx = 0
	f.LoadedQuery = ""
	cur.Scroll = 0
	f.Loading = true
	f.ActiveQuery = f.queryKey()
	return f.fetchAction()
}

func (f *FlowViewState) retreatFlowListPage(cur *ViewFrame) Action {
	if f.SnapshotID == "" || len(f.CursorStack) == 0 {
		return Action{Kind: ActionNone}
	}
	f.CurrentCursor = f.CursorStack[len(f.CursorStack)-1]
	f.CursorStack = f.CursorStack[:len(f.CursorStack)-1]
	f.SelectedIdx = 0
	f.LoadedQuery = ""
	cur.Scroll = 0
	f.Loading = true
	f.ActiveQuery = f.queryKey()
	return f.fetchAction()
}

func (s *State) openSelectedFlowRow(cur *ViewFrame, f *FlowViewState) Action {
	if !f.hasFreshLoadedData() || f.Report.List == nil {
		return Action{Kind: ActionNone}
	}
	if f.ListKind == store.FlowListUnlinked {
		reqs := f.Report.List.UnlinkedRequests
		if f.SelectedIdx < 0 || f.SelectedIdx >= len(reqs) {
			return Action{Kind: ActionNone}
		}
		return s.openFlowRequestReport(f.ProjectID, reqs[f.SelectedIdx].RequestID)
	}
	items := f.Report.List.Items
	if f.SelectedIdx < 0 || f.SelectedIdx >= len(items) {
		return Action{Kind: ActionNone}
	}
	f.SelectedUnitID = items[f.SelectedIdx].UnitID
	f.Mode = FlowModeUnit
	f.AttemptIdx = 0
	f.LoadedQuery = ""
	cur.Scroll = 0
	f.Loading = true
	f.ActiveQuery = f.queryKey()
	return f.fetchAction()
}

func (s *State) handleFlowUnitKey(cur *ViewFrame, f *FlowViewState, k Key, pageHeight int) Action {
	if !f.hasFreshLoadedData() {
		return Action{Kind: ActionNone}
	}
	attempts := f.currentAttempts()
	switch {
	case k.Code == KeyUp || matchRune(k, "kKлЛ"):
		if f.AttemptIdx > 0 {
			f.AttemptIdx--
		}
		return Action{Kind: ActionNone}
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		if len(attempts) > 0 && f.AttemptIdx < len(attempts)-1 {
			f.AttemptIdx++
		}
		return Action{Kind: ActionNone}
	case k.Code == KeyEnter:
		if f.Report == nil || f.Report.Unit == nil || f.Report.ProjectID != f.ProjectID {
			return Action{Kind: ActionNone}
		}
		if f.AttemptIdx < 0 || f.AttemptIdx >= len(attempts) {
			return Action{Kind: ActionNone}
		}
		return s.openFlowRequestReport(f.ProjectID, attempts[f.AttemptIdx].RequestID)
	default:
		applyDetailScrollKey(cur, k, pageHeight)
		return Action{Kind: ActionNone}
	}
}

// openFlowRequestReport transitions from a project-scoped flow attempt to the
// existing RequestReport view only when the request belongs to the active project.
func (s *State) openFlowRequestReport(projectID, requestID string) Action {
	if projectID == "" || requestID == "" {
		return Action{Kind: ActionNone}
	}
	if existing := s.findProjectIDByRequest(requestID); existing != "" && existing != projectID {
		return Action{Kind: ActionNone}
	}
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequestReport,
		Report: &RequestReportDetail{
			RequestID:   requestID,
			ProjectName: s.findProjectName(projectID),
		},
	})
	return Action{Kind: ActionFetchDetail, View: ViewRequestReport, RequestID: requestID}
}

func (s *State) findProjectIDByRequest(requestID string) string {
	for _, r := range s.Snapshot.ActiveRequests {
		if r.RequestID == requestID {
			return r.ProjectID
		}
	}
	for _, r := range s.Snapshot.DoneRequests {
		if r.RequestID == requestID {
			return r.ProjectID
		}
	}
	return ""
}

func (s *State) findProjectName(projectID string) string {
	for _, p := range s.Snapshot.Projects {
		if p.ID == projectID {
			return p.Name
		}
	}
	return ""
}

func (f *FlowViewState) currentListRowCount() int {
	if f.Report == nil || f.Report.List == nil {
		return 0
	}
	if f.ListKind == store.FlowListUnlinked {
		return len(f.Report.List.UnlinkedRequests)
	}
	return len(f.Report.List.Items)
}

func (f *FlowViewState) currentAttempts() []store.FlowAttemptHistory {
	if f.Report == nil || f.Report.Unit == nil {
		return nil
	}
	return f.Report.Unit.Attempts
}

func (f *FlowViewState) syncSelectedUnitID() {
	if f.Report == nil || f.Report.List == nil || f.ListKind == store.FlowListUnlinked {
		return
	}
	if f.SelectedIdx >= 0 && f.SelectedIdx < len(f.Report.List.Items) {
		f.SelectedUnitID = f.Report.List.Items[f.SelectedIdx].UnitID
	}
}

func (s *State) underlyingFlowState() *FlowViewState {
	for i := len(s.Views) - 1; i >= 0; i-- {
		if s.Views[i].Kind == ViewFlow && s.Views[i].Flow != nil {
			return s.Views[i].Flow
		}
		if s.Views[i].Kind != ViewHelp {
			return nil
		}
	}
	return nil
}

// ApplyFlow updates the active FlowViewState (including when ViewHelp is
// overlaid on top of ViewFlow) while discarding stale responses belonging to a
// superseded project/period/page query.
func (s *State) ApplyFlow(upd FlowUpdate) {
	f := s.underlyingFlowState()
	if f == nil {
		return
	}
	if f.ActiveQuery != "" && upd.QueryKey != "" && f.ActiveQuery != upd.QueryKey {
		return
	}
	f.Loading = false
	if upd.Err != nil {
		f.LoadedQuery = ""
		if errors.Is(upd.Err, ErrFlowStaleSnapshot) {
			f.Stale = true
			f.StaleNotice = "Снимок устарел после новых фактов — нажмите r для обновления сводки"
			f.SnapshotID = ""
			f.CurrentCursor = ""
			f.CursorStack = nil
			f.LoadError = ""
			return
		}
		f.LoadError = fmt.Sprintf("Ошибка загрузки потока: %v", upd.Err)
		return
	}
	if upd.Report.ProjectID != f.ProjectID {
		return
	}
	rep := upd.Report
	f.Report = &rep
	f.SnapshotID = rep.SnapshotID
	f.FetchedAt = upd.FetchedAt
	f.LoadedQuery = upd.QueryKey
	f.Stale = false
	f.LoadError = ""
	f.StaleNotice = ""

	// Restore selection to previously viewed unit ID when returning to list.
	if f.Mode == FlowModeList && rep.List != nil && f.ListKind != store.FlowListUnlinked {
		f.reconcileListSelection(rep.List.Items)
	}
	if f.Mode == FlowModeUnit && rep.Unit != nil {
		if f.AttemptIdx >= len(rep.Unit.Attempts) {
			f.AttemptIdx = max(0, len(rep.Unit.Attempts)-1)
		}
	}
}

func (f *FlowViewState) reconcileListSelection(items []store.FlowUnitListItem) {
	if len(items) == 0 {
		f.SelectedIdx = 0
		return
	}
	if f.SelectedUnitID != "" {
		for i, it := range items {
			if it.UnitID == f.SelectedUnitID {
				f.SelectedIdx = i
				return
			}
		}
	}
	if f.SelectedIdx >= len(items) {
		f.SelectedIdx = len(items) - 1
	}
	f.SelectedUnitID = items[f.SelectedIdx].UnitID
}

func (r *runner) launchFlowFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	act := next.action
	if act.FlowParams == nil {
		return
	}
	params := *act.FlowParams
	qKey := flowParamsKey(params)
	go func() {
		rep, err := r.client.GetProjectFlow(detCtx, params)
		upd := &FlowUpdate{
			QueryKey:  qKey,
			Report:    rep,
			FetchedAt: time.Now(),
			Err:       err,
		}
		select {
		case r.detailCh <- detailResult{seq: seq, flow: upd}:
		case <-detCtx.Done():
		}
	}()
}
