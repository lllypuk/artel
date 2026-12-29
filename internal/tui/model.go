package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// ConnectionStatus tracks the live HTTP health state displayed in the header.
type ConnectionStatus string

const (
	StatusLoading      ConnectionStatus = "loading"
	StatusFresh        ConnectionStatus = "fresh"
	StatusDisconnected ConnectionStatus = "disconnected"
	StatusAuthError    ConnectionStatus = "auth_error"
)

// AttentionKind distinguishes unanswered owner decisions from active blockers.
type AttentionKind string

const (
	AttentionQuestion AttentionKind = "question"
	AttentionBlocker  AttentionKind = "blocker"
)

// ViewKind identifies the active screen in the navigation stack.
type ViewKind string

const (
	ViewMain              ViewKind = "main"
	ViewKanbanTasks       ViewKind = "kanban_tasks"
	ViewFlow              ViewKind = "flow"
	ViewMergeTrain        ViewKind = "merge_train"
	ViewInbox             ViewKind = "inbox"
	ViewConfirmWrite      ViewKind = "confirm_write"
	ViewAttention         ViewKind = "attention"
	ViewRequest           ViewKind = "request"
	ViewRequestDiff       ViewKind = "request_diff"
	ViewRequestReport     ViewKind = "request_report"
	ViewCardCompare       ViewKind = "card_compare"
	ViewCardHistory       ViewKind = "card_history"
	ViewAgentCompare      ViewKind = "agent_compare"
	ViewRequestAcceptance ViewKind = "request_acceptance"
	ViewHelp              ViewKind = "help"
)

// KeyCode represents a decoded terminal key press.
type KeyCode int

const (
	KeyNone KeyCode = iota
	KeyRune
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyPageUp
	KeyPageDown
	KeyHome
	KeyEnd
	KeyEnter
	KeyEsc
	KeyBackspace
	KeyTab
	KeyCtrlC
	KeyPaste
)

// Key holds one decoded keyboard or bracketed-paste event.
type Key struct {
	Code KeyCode
	Rune rune
	Text string
}

// ActionKind instructs the runner loop what side effect (if any) to perform after HandleKey.
type ActionKind int

const (
	ActionNone ActionKind = iota
	ActionQuit
	ActionRefresh
	ActionFetchDetail
	ActionLoadWriteTarget
	ActionSubmitWrite
	ActionCheckWriteReceipt
)

// Action describes the requested runner operation resulting from user input.
type Action struct {
	Kind             ActionKind
	View             ViewKind
	Attention        *AttentionItem
	RequestID        string
	CardID           string
	ProjectID        string
	After            string
	Limit            int
	Closed           string
	DiffScope        string
	FlowParams       *FlowFetchParams
	MergeTrainParams *MergeTrainFetchParams
	WriteOpSeq       uint64
	WriteLoadGen     uint64
}

// ProjectOverview summarizes one active project, including empty ones.
type ProjectOverview struct {
	ID            string
	Name          string
	ReviewMode    string
	OpenCount     int
	ActiveCount   int
	QueuedCount   int
	DoneCount     int
	QuestionCount int
	BlockerCount  int
	Empty         bool
}

// AttentionItem represents one open owner question or active blocker across all projects.
type AttentionItem struct {
	Key             string
	Kind            AttentionKind
	ProjectID       string
	ProjectName     string
	RequestID       string
	RequestGoal     string
	DecisionID      string
	Participant     string
	Role            string
	CardID          string
	CardTitle       string
	Author          string
	AuthorModel     *string
	QuestionPreview string
	Decision        *domain.RequestDecision
	BlockSource     string
	BlockerKind     string
	Blocker         *store.LiveBlocker
	Review          *store.OverviewReview
	ElapsedMS       *int64
	Since           string
}

// RequestRow represents one compact row in the unified cross-project request feed.
type RequestRow struct {
	Key                string
	ProjectID          string
	ProjectName        string
	RequestID          string
	Goal               string
	State              string // todo | in_progress | done
	DisplayState       string // Russian status label
	Priority           int    // ordering inside section
	CurrentTask        string
	AgentLabel         string
	ElapsedMS          *int64
	ActiveMS           *int64
	TokensTotal        *int64
	TokensKnown        bool
	TokensIncomplete   bool
	TokensOverflow     bool
	DurationIncomplete bool
	OpenQuestions      int
	ActiveBlockers     int
	ReviewRequired     bool
	CardVersionSum     int64
	CardsTotal         int
	CardsDone          int
	ACPTurns           int
	LatestReviewID     string
	LatestReviewState  string
	RunningElapsedMS   *int64
	ReviewActive       bool
	running            *store.OverviewRunning
	queued             *store.OverviewQueued
	activeReview       *store.OverviewReview
	HasSummary         bool
	SummaryPreview     string
	CreatedAt          string
	PlanApproval       *domain.RequestPlanApproval
}

// OverviewSnapshot holds the merged read-only overview across all active projects.
type OverviewSnapshot struct {
	FetchedAt          time.Time
	ClosedMode         string // "recent" or "all" when fetched via FetchOverviewWithClosed; empty in legacy direct fixtures
	activityFetchedAt  map[string]time.Time
	ServerAsOf         string
	Projects           []ProjectOverview
	Attention          []AttentionItem
	ActiveRequests     []RequestRow
	QueuedRequests     []RequestRow
	DoneRequests       []RequestRow
	TotalQuestions     int
	TotalBlockers      int
	IncompleteMetrics  bool
	OpenTruncated      bool
	ActiveTruncated    bool
	AttentionTruncated bool
	QueuedTruncated    bool
	DoneTruncated      bool
	HistoryTruncated   bool
	AttentionUncertain bool
	PartialWarnings    []string
}

// AttentionDetail holds full on-demand details for a selected question or blocker.
type AttentionDetail struct {
	Item                        AttentionItem
	Loaded                      bool
	LoadError                   string
	RefreshError                string
	Stale                       bool
	Decision                    *domain.RequestDecision
	Resolved                    bool
	requestClosedExternal       bool
	decisionCheckedAfterClosure bool
	blockerCleared              bool // Confirmed by request metrics, independent of overview visibility.
	ChannelNotice               string
	ChannelTruncated            bool
	ChannelFailed               bool
	ScanningHistory             bool
	LatestReview                *domain.RequestReview
	ReviewFailed                bool
	HistoryClipped              bool
}

// RequestBlockerNotice binds one active blocker in RequestDetail to its own
// participant- and source-matched channel notice.
type RequestBlockerNotice struct {
	Participant string
	Role        string
	CardTitle   string
	BlockSource string
	BlockerKind string
	Notice      string
}

// RequestDetail holds full on-demand details for one selected request.
type RequestDetail struct {
	RequestID        string
	ProjectName      string
	KnownState       string
	DeliveryStage    string
	Loaded           bool
	LoadError        string
	RefreshError     string
	Request          *domain.Request
	MetaFailed       bool
	Metrics          *store.RequestMetricsReport
	MetricsFailed    bool
	Cards            []domain.RequestCard
	CardsFailed      bool
	Decisions        []domain.RequestDecision
	DecisionsFailed  bool
	Reviews          []domain.RequestReview
	ReviewsFailed    bool
	BlockerNotices   []RequestBlockerNotice
	ChannelTruncated bool
	ChannelFailed    bool
	HistoryClipped   bool
	metricsStartedAt time.Time
	metricsOverview  string
	Files            *RequestFilesSnapshot
	FilesFetchedAt   time.Time
	FilesError       string
	FilesContext     string
}

// ViewFrame is one entry on the navigation stack, preserving return context.
type ViewFrame struct {
	Kind         ViewKind
	Scroll       int
	scrollToEnd  bool
	KanbanTasks  *KanbanTasksState
	Flow         *FlowViewState
	MergeTrain   *MergeTrainViewState
	Inbox        *InboxState
	WriteModal   *WriteModalState
	Attention    *AttentionDetail
	Request      *RequestDetail
	RequestDiff  *RequestDiffDetail
	Report       *RequestReportDetail
	CardCompare  *CardCompareDetail
	CardHistory  *CardHistoryDetail
	AgentCompare *AgentCompareDetail
	Acceptance   *RequestAcceptanceDetail
}

// SelectableRow maps a visible cursor position in ViewMain to a stable identity.
type SelectableRow struct {
	Key       string
	Kind      string // "attention" | "request" | "toggle_done"
	Attention *AttentionItem
	Request   *RequestRow
}

// State holds the entire pure UI state machine for arteltui.
type State struct {
	Endpoint         string
	AppVersion       string
	Secret           string // known owner token strictly for pre-render redaction; never displayed
	Status           ConnectionStatus
	LastError        string
	Snapshot         OverviewSnapshot
	HasSnapshot      bool
	DoneExpanded     bool
	ShowAllClosed    bool
	SelectedKey      string
	LastMainIndex    int
	KanbanTasksLimit int
	WriteEnabled     bool
	writeOpSeq       uint64
	Views            []ViewFrame
}

// NewState constructs the initial loading UI state.
func NewState(endpoint string) *State {
	return &State{
		Endpoint: endpoint,
		Status:   StatusLoading,
		Views:    []ViewFrame{{Kind: ViewMain}},
	}
}

// CurrentView returns the top view frame on the navigation stack.
func (s *State) CurrentView() *ViewFrame {
	if len(s.Views) == 0 {
		s.Views = []ViewFrame{{Kind: ViewMain}}
	}
	return &s.Views[len(s.Views)-1]
}

func (s *State) closedFilterParam() string {
	if s.ShowAllClosed {
		return store.ClosedFilterAll
	}
	return store.ClosedFilterRecent
}

func (s *State) closedFilterLabel() string {
	if s.ShowAllClosed {
		return "все"
	}
	return "7д"
}

func (s *State) overviewClosedModeMatches() bool {
	if s.Snapshot.ClosedMode == "" {
		return true
	}
	return s.Snapshot.ClosedMode == s.closedFilterParam()
}

// SelectableRows returns the ordered selectable rows currently visible on ViewMain.
func (s *State) SelectableRows() []SelectableRow {
	rows := make([]SelectableRow, 0, len(s.Snapshot.Attention)+len(s.Snapshot.ActiveRequests)+len(s.Snapshot.QueuedRequests)+len(s.Snapshot.DoneRequests)+1)
	for i := range s.Snapshot.Attention {
		item := s.Snapshot.Attention[i]
		rows = append(rows, SelectableRow{
			Key:       item.Key,
			Kind:      "attention",
			Attention: &item,
		})
	}
	for i := range s.Snapshot.ActiveRequests {
		req := s.Snapshot.ActiveRequests[i]
		rows = append(rows, SelectableRow{
			Key:     req.Key,
			Kind:    "request",
			Request: &req,
		})
	}
	for i := range s.Snapshot.QueuedRequests {
		req := s.Snapshot.QueuedRequests[i]
		rows = append(rows, SelectableRow{
			Key:     req.Key,
			Kind:    "request",
			Request: &req,
		})
	}
	if len(s.Snapshot.DoneRequests) > 0 && s.overviewClosedModeMatches() {
		rows = append(rows, SelectableRow{
			Key:  "toggle:done",
			Kind: "toggle_done",
		})
		if s.DoneExpanded {
			for i := range s.Snapshot.DoneRequests {
				req := s.Snapshot.DoneRequests[i]
				rows = append(rows, SelectableRow{
					Key:     req.Key,
					Kind:    "request",
					Request: &req,
				})
			}
		}
	}
	return rows
}

// SelectedRowIndex finds the current SelectedKey in rows, or -1 if empty.
func (s *State) SelectedRowIndex(rows []SelectableRow) int {
	if len(rows) == 0 {
		return -1
	}
	for i, r := range rows {
		if r.Key == s.SelectedKey {
			return i
		}
	}
	return -1
}

// ReconcileSelection preserves SelectedKey without jumping when data refreshes.
func (s *State) ReconcileSelection() {
	rows := s.SelectableRows()
	if len(rows) == 0 {
		s.SelectedKey = ""
		s.LastMainIndex = 0
		return
	}
	if idx := s.SelectedRowIndex(rows); idx >= 0 {
		s.LastMainIndex = idx
		return
	}
	idx := s.LastMainIndex
	if idx < 0 {
		idx = 0
	}
	if idx >= len(rows) {
		idx = len(rows) - 1
	}
	s.SelectedKey = rows[idx].Key
	s.LastMainIndex = idx
}

// ApplySnapshot updates the overview snapshot while preserving selection,
// open details, and last known data for any project that suffered a partial HTTP failure.
func (s *State) ApplySnapshot(snap OverviewSnapshot, err error) {
	if err != nil {
		for i := range s.Views {
			if d := s.Views[i].Request; d != nil {
				d.metricsOverview = ""
				clearRequestFiles(d)
			}
			if t := s.Views[i].KanbanTasks; t != nil && t.Loaded {
				t.Stale = true
			}
			if mt := s.Views[i].MergeTrain; mt != nil && (mt.Queue != nil || mt.Detail != nil) {
				mt.Stale = true
			}
		}
		if err == ErrUnauthorized || strings.Contains(err.Error(), ErrUnauthorized.Error()) {
			s.Status = StatusAuthError
			s.LastError = "Ошибка авторизации (HTTP 401): проверьте --token-file"
		} else {
			s.Status = StatusDisconnected
			s.LastError = "Потеря связи с arteld — автоматическое переподключение…"
		}
		return
	}
	s.Snapshot = snap
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.LastError = ""
	s.ReconcileSelection()
	s.syncOpenDetailsWithSnapshot()
}

func (s *State) syncRequestContextFromSnapshot(requestID string, projectName, goal *string) {
	if row, ok := s.findRequestRow(requestID); ok {
		if row.ProjectName != "" {
			*projectName = row.ProjectName
		}
		if goal != nil && *goal == "" && row.Goal != "" {
			*goal = row.Goal
		}
	} else if pname := s.findProjectNameByRequest(requestID); pname != "" {
		*projectName = pname
	}
}

func (s *State) syncOpenAttentionFrame(att *AttentionDetail) {
	if att.Item.Kind == AttentionQuestion {
		reconcileAttentionDetailWithSnapshot(att, s.Snapshot)
		return
	}
	for _, item := range s.Snapshot.Attention {
		if item.Key == att.Item.Key {
			att.Item = item
			att.Stale = false
			att.Resolved = false
			att.blockerCleared = false
			return
		}
	}
	reconcileMissingAttention(att, s.Snapshot)
}

func (s *State) syncOpenRequestFrame(req *RequestDetail) {
	if req.metricsOverview != requestLiveKey(s.Snapshot, req.RequestID) {
		req.metricsOverview = ""
	}
	if row, ok := s.findRequestRow(req.RequestID); ok {
		if row.ProjectName != "" {
			req.ProjectName = row.ProjectName
		}
		syncRequestDetailLiveTimers(req, row)
		syncRequestFilesContext(s, req)
		return
	}
	if pname := s.findProjectNameByRequest(req.RequestID); pname != "" {
		req.ProjectName = pname
	}
	syncRequestFilesContext(s, req)
}

func (s *State) syncRequestStateFromSnapshot(requestID string, state *string) {
	if row, ok := s.findRequestRow(requestID); ok && row.State != "" {
		*state = row.State
	}
}

func (s *State) syncOpenDetailsWithSnapshot() {
	for i := range s.Views {
		frame := &s.Views[i]
		switch {
		case frame.Kind == ViewAttention && frame.Attention != nil:
			s.syncOpenAttentionFrame(frame.Attention)
		case frame.Kind == ViewRequest && frame.Request != nil:
			s.syncOpenRequestFrame(frame.Request)
		case frame.Kind == ViewRequestReport && frame.Report != nil:
			s.syncRequestContextFromSnapshot(frame.Report.RequestID, &frame.Report.ProjectName, &frame.Report.RequestGoal)
		case frame.Kind == ViewCardCompare && frame.CardCompare != nil:
			s.syncRequestContextFromSnapshot(frame.CardCompare.RequestID, &frame.CardCompare.ProjectName, &frame.CardCompare.RequestGoal)
		case frame.Kind == ViewCardHistory && frame.CardHistory != nil:
			s.syncRequestContextFromSnapshot(frame.CardHistory.RequestID, &frame.CardHistory.ProjectName, &frame.CardHistory.RequestGoal)
			if frame.CardHistory.RequestState != domain.RequestClosedExternal && frame.CardHistory.RequestState != domain.RequestPlanRejected {
				s.syncRequestStateFromSnapshot(frame.CardHistory.RequestID, &frame.CardHistory.RequestState)
			}
		case frame.Kind == ViewAgentCompare && frame.AgentCompare != nil:
			s.syncRequestContextFromSnapshot(frame.AgentCompare.RequestID, &frame.AgentCompare.ProjectName, &frame.AgentCompare.RequestGoal)
			s.syncRequestStateFromSnapshot(frame.AgentCompare.RequestID, &frame.AgentCompare.RequestState)
		case frame.Kind == ViewRequestAcceptance && frame.Acceptance != nil:
			s.syncRequestContextFromSnapshot(frame.Acceptance.RequestID, &frame.Acceptance.ProjectName, &frame.Acceptance.RequestGoal)
			s.syncRequestStateFromSnapshot(frame.Acceptance.RequestID, &frame.Acceptance.RequestState)
		}
	}
}

func (s *State) findRequestRow(requestID string) (RequestRow, bool) {
	return s.Snapshot.findRequestRow(requestID)
}

func (snap *OverviewSnapshot) findRequestRow(requestID string) (RequestRow, bool) {
	for _, list := range [][]RequestRow{snap.ActiveRequests, snap.QueuedRequests, snap.DoneRequests} {
		for _, r := range list {
			if r.RequestID == requestID {
				return r, true
			}
		}
	}
	return RequestRow{}, false
}

func syncRequestDetailLiveTimers(d *RequestDetail, row RequestRow) {
	if d == nil || !d.Loaded || d.Metrics == nil || d.MetricsFailed {
		return
	}
	// Do not overwrite Effort.Total.TotalMS or WallClockActiveMS from overview
	// row.ActiveMS because overview sums turn durations without de-overlapping,
	// and while an ACP turn is open keep OpenElapsedMS, WallClockActiveMS, and
	// Live.Running coherent from periodic stats request refreshes instead of
	// advancing only subset timers from overview ticks.
	if requestDetailHasOpenTurn(d.Metrics) {
		return
	}
	if !domain.IsRequestClosed(row.State) && !domain.IsRequestClosed(d.Metrics.Flow.State) && row.ElapsedMS != nil {
		v := *row.ElapsedMS
		d.Metrics.Flow.OpenElapsedMS = &v
	}
}

func (s *State) findProjectNameByRequest(requestID string) string {
	for _, list := range [][]RequestRow{s.Snapshot.ActiveRequests, s.Snapshot.QueuedRequests, s.Snapshot.DoneRequests} {
		for _, r := range list {
			if r.RequestID == requestID {
				return r.ProjectName
			}
		}
	}
	for _, a := range s.Snapshot.Attention {
		if a.RequestID == requestID {
			return a.ProjectName
		}
	}
	return ""
}

// ApplyAttentionDetail updates any matching open ViewAttention frame in place
// without wiping already-loaded content on transient child fetch errors, and
// reconciles resolution/uncertainty state against the latest overview snapshot.
func (s *State) ApplyAttentionDetail(detail AttentionDetail) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewAttention || frame.Attention == nil || frame.Attention.Item.Key != detail.Item.Key {
			continue
		}
		merged := mergeAttentionDetailFrame(frame.Attention, detail)
		if s.HasSnapshot {
			reconcileAttentionDetailWithSnapshot(merged, s.Snapshot)
		}
		frame.Attention = merged
	}
}

func reconcileAttentionDetailWithSnapshot(d *AttentionDetail, snap OverviewSnapshot) {
	if d == nil {
		return
	}
	if d.Item.Kind == AttentionQuestion {
		row, _ := snap.findRequestRow(d.Item.RequestID)
		d.requestClosedExternal = d.requestClosedExternal || row.State == domain.RequestClosedExternal || row.State == domain.RequestPlanRejected
		if d.requestClosedExternal {
			d.Item.ElapsedMS = nil
			d.Stale = d.RefreshError != ""
			return
		}
	}
	for _, item := range snap.Attention {
		if item.Key != d.Item.Key {
			continue
		}
		d.Item.ElapsedMS = item.ElapsedMS
		if d.Item.Kind == AttentionQuestion && d.RefreshError == "" {
			d.Stale = false
		}
		if d.Item.Kind == AttentionBlocker {
			sameBlocker := d.Item.Since == item.Since && d.Item.BlockSource == item.BlockSource && d.Item.BlockerKind == item.BlockerKind
			if !sameBlocker {
				d.Item.BlockSource = item.BlockSource
				d.Item.BlockerKind = item.BlockerKind
				d.Item.Since = item.Since
				d.Item.CardTitle = item.CardTitle
				d.Item.QuestionPreview = item.QuestionPreview
			}
			d.Resolved = false
			d.blockerCleared = false
			if item.Blocker != nil {
				d.Item.Blocker = item.Blocker
			}
			if item.Review != nil {
				d.Item.Review = item.Review
			}
			d.Stale = false
		}
		return
	}
	reconcileMissingAttention(d, snap)
}

func (snap *OverviewSnapshot) hasProject(id string) bool {
	for _, p := range snap.Projects {
		if p.ID == id {
			return true
		}
	}
	return false
}

// A complete active-project overview can omit an entire archived project.
// Only request-level evidence confirms resolution in that case.
func reconcileMissingAttention(d *AttentionDetail, snap OverviewSnapshot) {
	id := d.Item.ProjectID
	if d.Item.Kind == AttentionQuestion {
		d.Resolved = d.Decision != nil && strings.TrimSpace(d.Decision.Choice) != ""
		d.Stale = !d.Resolved && (snap.AttentionUncertain || !snap.hasProject(id) || d.RefreshError != "")
		return
	}
	if snap.AttentionUncertain || !snap.hasProject(id) {
		d.Resolved = d.Decision != nil && strings.TrimSpace(d.Decision.Choice) != ""
		if d.Item.Kind == AttentionBlocker {
			d.Resolved = d.blockerCleared && !snap.AttentionUncertain
		}
		d.Stale = !d.Resolved
		return
	}
	d.Resolved = true
	d.Stale = false
}

func mergeAttentionDetailFrame(prev *AttentionDetail, detail AttentionDetail) *AttentionDetail {
	if detail.Item.Kind == AttentionQuestion {
		return mergeQuestionDetailFrame(prev, detail)
	}
	if prev.Loaded && detail.LoadError != "" && hasLoadedAttentionContent(prev) {
		prev.RefreshError = detail.LoadError
		prev.Stale = true
		return prev
	}
	if detail.Item.ProjectName == "" {
		detail.Item.ProjectName = prev.Item.ProjectName
	}
	if detail.Item.RequestGoal == "" {
		detail.Item.RequestGoal = prev.Item.RequestGoal
	}
	var partialErrs []string
	if detail.ChannelFailed && prev.ChannelNotice != "" {
		detail.ChannelNotice = prev.ChannelNotice
		detail.ChannelTruncated = prev.ChannelTruncated
		partialErrs = append(partialErrs, "канал")
	}
	if detail.ReviewFailed && prev.LatestReview != nil {
		detail.LatestReview = prev.LatestReview
		partialErrs = append(partialErrs, "ревью")
	}
	if len(partialErrs) > 0 && detail.RefreshError == "" {
		detail.RefreshError = "не удалось обновить: " + strings.Join(partialErrs, ", ") + " (показаны прежние данные)"
	}
	copyDetail := detail
	return &copyDetail
}

func mergeQuestionDetailFrame(prev *AttentionDetail, detail AttentionDetail) *AttentionDetail {
	if prev.decisionCheckedAfterClosure && !detail.decisionCheckedAfterClosure && detail.LoadError == "" {
		return prev
	}
	detail.requestClosedExternal = prev.requestClosedExternal || detail.requestClosedExternal
	if prev.Decision != nil && detail.LoadError != "" {
		prev.requestClosedExternal = detail.requestClosedExternal
		prev.RefreshError = detail.LoadError
		prev.Stale = true
		return prev
	}
	detail.Item.ProjectName = firstNonEmpty(detail.Item.ProjectName, prev.Item.ProjectName)
	detail.Item.RequestGoal = firstNonEmpty(detail.Item.RequestGoal, prev.Item.RequestGoal)
	if detail.Decision != nil && detail.Decision.Choice != "" {
		detail.Resolved = true
	} else if prev.Resolved && prev.Decision != nil && prev.Decision.Choice != "" {
		detail.Decision = prev.Decision
		detail.Resolved = true
	}
	return &detail
}

func hasLoadedAttentionContent(d *AttentionDetail) bool {
	return d.Item.Blocker != nil || d.ChannelNotice != "" || d.LatestReview != nil
}

// ApplyRequestDetail updates any matching open ViewRequest frame in place
// without wiping already-loaded request, cards, decisions, or metrics on transient errors.
func (s *State) ApplyRequestDetail(detail RequestDetail) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequest || frame.Request == nil || frame.Request.RequestID != detail.RequestID {
			continue
		}
		merged := mergeRequestDetailFrame(frame.Request, detail)
		if detail.Request != nil && detail.Request.DeliveryStage != "" {
			merged.DeliveryStage = detail.Request.DeliveryStage
		}
		if merged.DeliveryStage == "" {
			merged.DeliveryStage = frame.Request.DeliveryStage
		}
		if detail.metricsStartedAt.IsZero() && (requestMayBeOmitted(s.Snapshot, merged.Request) ||
			requestDetailStatesDisagree(merged) ||
			(merged.Request != nil && !domain.IsRequestClosed(merged.Request.State) && (s.Snapshot.OpenTruncated || s.Snapshot.QueuedTruncated || s.Snapshot.DoneTruncated))) {
			if _, visible := s.findRequestRow(detail.RequestID); !visible {
				// A child-only retry can confirm the cards while still
				// carrying metrics taken before the request left the list
				// or transitioned across truncated lists.
				merged.metricsOverview = ""
			}
		}
		syncRequestFilesContext(s, merged)
		frame.Request = merged
	}
}

// ApplyRequestDetailMeta updates the core Request object of any matching open
// ViewRequest frame (e.g. profile_overrides, active_candidate_commit, or
// workspace binding) without wiping loaded cards, decisions, reviews, or
// metrics. When the workspace binding signature or active files context
// changes, it also clears the cached changed-files snapshot and observation
// timestamp. It reports whether the workspace binding signature changed.
func (s *State) ApplyRequestDetailMeta(requestID string, fresh *domain.Request) (bindingChanged bool) {
	if fresh == nil {
		return false
	}
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequest || frame.Request == nil || frame.Request.RequestID != requestID {
			continue
		}
		d := frame.Request
		if requestFilesBindingSignature(d.Request) != requestFilesBindingSignature(fresh) {
			bindingChanged = true
			clearRequestFiles(d)
		}
		reqCopy := *fresh
		d.Request = &reqCopy
		d.KnownState = reqCopy.State
		if reqCopy.DeliveryStage != "" {
			d.DeliveryStage = reqCopy.DeliveryStage
		}
		d.MetaFailed = false
		if !d.MetricsFailed && !d.CardsFailed && !d.DecisionsFailed && !d.ReviewsFailed && !d.ChannelFailed {
			d.RefreshError = ""
		}
		syncRequestFilesContext(s, d)
	}
	return bindingChanged
}

// MarkRequestMetaRefreshError marks any matching open ViewRequest frame with a
// non-destructive refresh warning when periodic GET /acp/v1/requests/{id}
// metadata polling fails, keeping previously loaded data visible.
func (s *State) MarkRequestMetaRefreshError(requestID string) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequest || frame.Request == nil || frame.Request.RequestID != requestID {
			continue
		}
		d := frame.Request
		if d.Request != nil {
			d.MetaFailed = true
			d.RefreshError = "не удалось обновить: метаданные запроса (показаны прежние данные)"
		}
	}
}

// ApplyRequestDetailMetrics updates only the stats request metrics of any matching
// open ViewRequest frame, preserving previous metrics on transient refresh failure.
func (s *State) ApplyRequestDetailMetrics(requestID string, metrics *store.RequestMetricsReport, failed bool, startedAt time.Time, overview string) *RequestDetail {
	var updated *RequestDetail
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequest || frame.Request == nil || frame.Request.RequestID != requestID {
			continue
		}
		d := frame.Request
		if failed {
			d.MetricsFailed = true
			if d.Metrics != nil {
				d.RefreshError = "не удалось обновить: метрики (показаны прежние данные)"
			}
		} else {
			d.Metrics = cloneMetricsReport(metrics)
			d.MetricsFailed = false
			d.metricsStartedAt = startedAt
			d.metricsOverview = overview
			if !d.MetaFailed && !d.CardsFailed && !d.DecisionsFailed && !d.ReviewsFailed && !d.ChannelFailed {
				d.RefreshError = ""
			}
		}
		syncRequestFilesContext(s, d)
		updated = d
	}
	return updated
}

// ApplyRequestReport updates any matching open ViewRequestReport frame in place,
// preserving stats request and stats reviews independently on partial errors.
func (s *State) ApplyRequestReport(detail RequestReportDetail) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequestReport || frame.Report == nil || frame.Report.RequestID != detail.RequestID {
			continue
		}
		frame.Report = mergeRequestReportFrame(frame.Report, detail)
	}
}

// ApplyCardCompare updates any matching open ViewCardCompare frame in place,
// preserving metrics, card titles, selection by CardID, and scroll on partial errors.
func (s *State) ApplyCardCompare(detail CardCompareDetail) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewCardCompare || frame.CardCompare == nil || frame.CardCompare.RequestID != detail.RequestID {
			continue
		}
		frame.CardCompare = mergeCardCompareFrame(frame.CardCompare, detail)
	}
}

// ApplyCardHistory updates any matching open ViewCardHistory frame in place,
// matching both RequestID and CardID so stale responses from another card are
// ignored and task metrics/transitions stay isolated on partial errors.
func (s *State) ApplyCardHistory(detail CardHistoryDetail) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewCardHistory || frame.CardHistory == nil ||
			frame.CardHistory.RequestID != detail.RequestID || frame.CardHistory.CardID != detail.CardID {
			continue
		}
		frame.CardHistory = mergeCardHistoryFrame(frame.CardHistory, detail)
	}
}

// ApplyAgentCompare updates any matching open ViewAgentCompare frame in place,
// preserving stats agents, stats request, and stats reviews independently on
// partial errors while ignoring responses for other requests.
func (s *State) ApplyAgentCompare(detail AgentCompareDetail) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewAgentCompare || frame.AgentCompare == nil || frame.AgentCompare.RequestID != detail.RequestID {
			continue
		}
		frame.AgentCompare = mergeAgentCompareFrame(frame.AgentCompare, detail)
	}
}

// ApplyRequestAcceptance updates any matching open ViewRequestAcceptance frame
// in place, preserving stats request, stats reviews, and bounded history
// independently on partial errors while ignoring responses for other requests.
func (s *State) ApplyRequestAcceptance(detail RequestAcceptanceDetail) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequestAcceptance || frame.Acceptance == nil || frame.Acceptance.RequestID != detail.RequestID {
			continue
		}
		frame.Acceptance = mergeRequestAcceptanceFrame(frame.Acceptance, detail)
	}
}

func mergeRequestDetailFrame(prev *RequestDetail, detail RequestDetail) *RequestDetail {
	if prev.Loaded && prev.Request != nil && detail.LoadError != "" {
		prev.RefreshError = detail.LoadError
		prev.metricsOverview = ""
		return prev
	}
	if detail.ProjectName == "" {
		detail.ProjectName = prev.ProjectName
	}
	var partialErrs []string
	if detail.MetricsFailed && prev.Metrics != nil {
		detail.Metrics = prev.Metrics
		partialErrs = append(partialErrs, "метрики")
	}
	if detail.metricsStartedAt.IsZero() {
		detail.metricsStartedAt = prev.metricsStartedAt
		detail.metricsOverview = prev.metricsOverview
	}
	if detail.CardsFailed && len(prev.Cards) > 0 {
		detail.Cards = prev.Cards
		partialErrs = append(partialErrs, "карточки")
	}
	if detail.DecisionsFailed && len(prev.Decisions) > 0 {
		detail.Decisions = prev.Decisions
		partialErrs = append(partialErrs, "решения")
	}
	if detail.ReviewsFailed && len(prev.Reviews) > 0 {
		detail.Reviews = prev.Reviews
		partialErrs = append(partialErrs, "ревью")
	}
	if detail.ChannelFailed && len(prev.BlockerNotices) > 0 {
		detail.BlockerNotices = prev.BlockerNotices
		detail.ChannelTruncated = prev.ChannelTruncated
		partialErrs = append(partialErrs, "канал")
	}
	if len(partialErrs) > 0 {
		detail.RefreshError = "не удалось обновить: " + strings.Join(partialErrs, ", ") + " (показаны прежние данные)"
	}
	if detail.Files == nil && detail.FilesError == "" && detail.FilesContext == "" {
		detail.Files = prev.Files
		detail.FilesFetchedAt = prev.FilesFetchedAt
		detail.FilesError = prev.FilesError
		detail.FilesContext = prev.FilesContext
	}
	copyDetail := detail
	return &copyDetail
}

func matchRune(k Key, runes string) bool {
	return k.Code == KeyRune && strings.ContainsRune(runes, k.Rune)
}

func isBackKey(k Key) bool {
	return k.Code == KeyEsc || k.Code == KeyBackspace
}

func applyDetailScrollKey(cur *ViewFrame, k Key, pageHeight int) bool {
	switch {
	case k.Code == KeyUp || matchRune(k, "k"):
		cur.scrollToEnd = false
		if cur.Scroll > 0 {
			cur.Scroll--
		}
		return true
	case k.Code == KeyDown || matchRune(k, "j"):
		if !cur.scrollToEnd {
			cur.Scroll++
		}
		return true
	case k.Code == KeyPageUp:
		cur.scrollToEnd = false
		cur.Scroll = max(0, cur.Scroll-max(1, pageHeight/2))
		return true
	case k.Code == KeyPageDown:
		if !cur.scrollToEnd {
			cur.Scroll += max(1, pageHeight/2)
		}
		return true
	case k.Code == KeyHome || matchRune(k, "g"):
		cur.scrollToEnd = false
		cur.Scroll = 0
		return true
	case k.Code == KeyEnd || matchRune(k, "G"):
		cur.scrollToEnd = true
		return true
	default:
		return false
	}
}

// HandleKey processes one key press and returns any side-effect Action.
func (s *State) HandleKey(k Key, pageHeight int) Action {
	if pageHeight < 4 {
		pageHeight = 4
	}
	if k.Code == KeyCtrlC {
		return Action{Kind: ActionQuit}
	}
	cur := s.CurrentView()
	if cur.Kind == ViewConfirmWrite {
		return s.handleWriteModalKey(k, pageHeight)
	}
	if matchRune(k, "qQйЙ") {
		return Action{Kind: ActionQuit}
	}
	if matchRune(k, "rRкК") {
		return Action{Kind: ActionRefresh}
	}
	if cur.Kind == ViewHelp {
		if isBackKey(k) || k.Code == KeyEnter || matchRune(k, "?h") {
			s.popView()
			return Action{Kind: ActionNone}
		}
		applyDetailScrollKey(cur, k, pageHeight)
		return Action{Kind: ActionNone}
	}
	if matchRune(k, "?") {
		s.Views = append(s.Views, ViewFrame{Kind: ViewHelp})
		return Action{Kind: ActionNone}
	}
	return s.dispatchViewKey(cur.Kind, k, pageHeight)
}

func (s *State) dispatchViewKey(kind ViewKind, k Key, pageHeight int) Action {
	switch kind {
	case ViewMain:
		return s.handleMainKey(k, pageHeight)
	case ViewKanbanTasks:
		return s.handleKanbanTasksKey(k, pageHeight)
	case ViewFlow:
		return s.handleFlowKey(k, pageHeight)
	case ViewMergeTrain:
		return s.handleMergeTrainKey(k, pageHeight)
	case ViewInbox:
		return s.handleInboxKey(k, pageHeight)
	case ViewAttention:
		return s.handleAttentionKey(k, pageHeight)
	case ViewRequest:
		return s.handleRequestKey(k, pageHeight)
	case ViewRequestDiff:
		return s.handleRequestDiffKey(k, pageHeight)
	case ViewRequestReport:
		return s.handleRequestReportKey(k, pageHeight)
	case ViewCardCompare:
		return s.handleCardCompareKey(k, pageHeight)
	case ViewCardHistory:
		return s.handleCardHistoryKey(k, pageHeight)
	case ViewAgentCompare:
		return s.handleAgentCompareKey(k, pageHeight)
	case ViewRequestAcceptance:
		return s.handleRequestAcceptanceKey(k, pageHeight)
	default:
		return Action{Kind: ActionNone}
	}
}

func (s *State) popView() {
	if len(s.Views) > 1 {
		s.Views = s.Views[:len(s.Views)-1]
	}
}

func (s *State) handleMainKey(k Key, pageHeight int) Action {
	if matchRune(k, "bBиИtTеЕ") {
		return s.openKanbanTasks("")
	}
	if matchRune(k, "fFаА") {
		return s.openFlowView()
	}
	if matchRune(k, "mMьЬ") {
		return s.openMergeTrainView("")
	}
	if matchRune(k, "iIшШ") {
		return s.openInboxView()
	}
	if matchRune(k, "zZяЯ") {
		s.ShowAllClosed = !s.ShowAllClosed
		s.ReconcileSelection()
		return Action{Kind: ActionRefresh}
	}
	if matchRune(k, "cCсС") {
		if len(s.Snapshot.DoneRequests) > 0 && s.overviewClosedModeMatches() {
			s.DoneExpanded = !s.DoneExpanded
			s.ReconcileSelection()
		}
		return Action{Kind: ActionNone}
	}
	rows := s.SelectableRows()
	if len(rows) == 0 {
		return Action{Kind: ActionNone}
	}
	idx := max(0, s.SelectedRowIndex(rows))
	if nextIdx, moved := moveMainIndex(k, idx, len(rows), pageHeight); moved {
		s.setMainSelection(rows, nextIdx)
		return Action{Kind: ActionNone}
	}
	if k.Code == KeyTab {
		s.toggleMainZone(rows, idx)
		return Action{Kind: ActionNone}
	}
	if k.Code == KeyEnter || matchRune(k, " ") {
		return s.activateMainRow(rows[idx])
	}
	return Action{Kind: ActionNone}
}

func moveMainIndex(k Key, idx, total, pageHeight int) (int, bool) {
	switch {
	case k.Code == KeyUp || matchRune(k, "k"):
		return max(0, idx-1), true
	case k.Code == KeyDown || matchRune(k, "j"):
		return min(total-1, idx+1), true
	case k.Code == KeyPageUp:
		return max(0, idx-max(1, pageHeight/2)), true
	case k.Code == KeyPageDown:
		return min(total-1, idx+max(1, pageHeight/2)), true
	case k.Code == KeyHome || matchRune(k, "g"):
		return 0, true
	case k.Code == KeyEnd || matchRune(k, "G"):
		return total - 1, true
	default:
		return idx, false
	}
}

func (s *State) setMainSelection(rows []SelectableRow, idx int) {
	if idx < 0 || idx >= len(rows) {
		return
	}
	s.SelectedKey = rows[idx].Key
	s.LastMainIndex = idx
}

func (s *State) toggleMainZone(rows []SelectableRow, idx int) {
	firstAttn := -1
	firstFeed := -1
	for i, r := range rows {
		if r.Kind == "attention" && firstAttn == -1 {
			firstAttn = i
		}
		if r.Kind != "attention" && firstFeed == -1 {
			firstFeed = i
		}
	}
	if firstAttn == -1 || firstFeed == -1 {
		return
	}
	if rows[idx].Kind == "attention" {
		s.setMainSelection(rows, firstFeed)
	} else {
		s.setMainSelection(rows, firstAttn)
	}
}

func (s *State) activateMainRow(row SelectableRow) Action {
	switch row.Kind {
	case "toggle_done":
		s.DoneExpanded = !s.DoneExpanded
		s.ReconcileSelection()
		return Action{Kind: ActionNone}
	case "attention":
		if row.Attention == nil {
			return Action{Kind: ActionNone}
		}
		item := *row.Attention
		det := &AttentionDetail{Item: item}
		if item.Kind == AttentionQuestion && item.Decision != nil {
			dCopy := *item.Decision
			det.Decision = &dCopy
			det.Loaded = true
			det.Resolved = strings.TrimSpace(dCopy.Choice) != ""
		}
		s.Views = append(s.Views, ViewFrame{
			Kind:      ViewAttention,
			Attention: det,
		})
		return Action{Kind: ActionFetchDetail, View: ViewAttention, Attention: &item}
	case "request":
		if row.Request == nil {
			return Action{Kind: ActionNone}
		}
		reqID := row.Request.RequestID
		s.Views = append(s.Views, ViewFrame{
			Kind: ViewRequest,
			Request: &RequestDetail{
				RequestID:   reqID,
				ProjectName: row.Request.ProjectName,
			},
		})
		return Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: reqID}
	default:
		return Action{Kind: ActionNone}
	}
}

func requestIDForViewFrame(cur *ViewFrame) string {
	switch cur.Kind {
	case ViewRequest:
		if cur.Request != nil {
			return cur.Request.RequestID
		}
	case ViewRequestReport:
		if cur.Report != nil {
			return cur.Report.RequestID
		}
	case ViewCardCompare:
		if cur.CardCompare != nil {
			return cur.CardCompare.RequestID
		}
	case ViewAgentCompare:
		if cur.AgentCompare != nil {
			return cur.AgentCompare.RequestID
		}
	case ViewRequestAcceptance:
		if cur.Acceptance != nil {
			return cur.Acceptance.RequestID
		}
	}
	return ""
}

func (s *State) refreshActionForCurrentView() Action {
	cur := s.CurrentView()
	switch cur.Kind {
	case ViewKanbanTasks:
		if cur.KanbanTasks != nil {
			return cur.KanbanTasks.fetchAction(s.KanbanTasksLimit)
		}
	case ViewFlow:
		if cur.Flow != nil && cur.Flow.ProjectID != "" {
			if cur.Flow.Stale {
				return Action{Kind: ActionNone}
			}
			cur.Flow.Loading = true
			cur.Flow.ActiveQuery = cur.Flow.queryKey()
			return cur.Flow.fetchAction()
		}
	case ViewMergeTrain:
		if cur.MergeTrain != nil {
			cur.MergeTrain.Loading = true
			cur.MergeTrain.ActiveQuery = cur.MergeTrain.queryKey()
			return cur.MergeTrain.fetchAction()
		}
	case ViewAttention:
		if cur.Attention != nil {
			item := cur.Attention.Item
			return Action{Kind: ActionFetchDetail, View: ViewAttention, Attention: &item}
		}
	case ViewCardHistory:
		if cur.CardHistory != nil && cur.CardHistory.RequestID != "" && cur.CardHistory.CardID != "" {
			return Action{
				Kind:      ActionFetchDetail,
				View:      ViewCardHistory,
				RequestID: cur.CardHistory.RequestID,
				CardID:    cur.CardHistory.CardID,
			}
		}
	default:
		if reqID := requestIDForViewFrame(cur); reqID != "" {
			return Action{Kind: ActionFetchDetail, View: cur.Kind, RequestID: reqID}
		}
	}
	return Action{Kind: ActionNone}
}

func (s *State) handleAttentionKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	if applyDetailScrollKey(cur, k, pageHeight) {
		return Action{Kind: ActionNone}
	}
	if k.Code == KeyEnter || matchRune(k, "dDвВ") {
		return s.openLinkedRequestFromAttention(cur)
	}
	if matchRune(k, "aAфФ") && s.canWriteAttention(cur.Attention) {
		return s.openWriteModalForDecision(
			cur.Attention.Item.RequestID,
			cur.Attention.Item.ProjectName,
			cur.Attention.Item.RequestGoal,
			cur.Attention.Item.DecisionID,
		)
	}
	return Action{Kind: ActionNone}
}

func (s *State) openLinkedRequestFromAttention(cur *ViewFrame) Action {
	if cur.Attention == nil || cur.Attention.Item.RequestID == "" {
		return Action{Kind: ActionNone}
	}
	reqID := cur.Attention.Item.RequestID
	if len(s.Views) >= 2 {
		prev := s.Views[len(s.Views)-2]
		if prev.Kind == ViewRequest && prev.Request != nil && prev.Request.RequestID == reqID {
			s.popView()
			return Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: reqID}
		}
	}
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID:   reqID,
			ProjectName: cur.Attention.Item.ProjectName,
		},
	})
	return Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: reqID}
}

func (s *State) handleRequestKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	if applyDetailScrollKey(cur, k, pageHeight) {
		return Action{Kind: ActionNone}
	}
	if k.Code == KeyEnter || matchRune(k, "tTеЕ") {
		return s.openRequestReport(cur)
	}
	if matchRune(k, "dDвВ") && cur.Request != nil {
		var shortID int64
		if cur.Request.Request != nil {
			shortID = cur.Request.Request.ShortID
		}
		return s.openRequestDiff(cur.Request.RequestID, shortID, cur.Request.ProjectName)
	}
	if matchRune(k, "oOщЩ") {
		return s.openAttentionFromRequest(cur)
	}
	if matchRune(k, "aAфФ") && s.canWriteRequest(cur.Request) {
		goal := ""
		var pa *domain.RequestPlanApproval
		if cur.Request.Request != nil {
			goal = cur.Request.Request.Goal
			pa = cur.Request.Request.PlanApproval
		}
		return s.openWriteModalForRequest(cur.Request.RequestID, cur.Request.ProjectName, goal, pa)
	}
	return Action{Kind: ActionNone}
}

func (s *State) openRequestReport(cur *ViewFrame) Action {
	if cur.Request == nil || cur.Request.RequestID == "" {
		return Action{Kind: ActionNone}
	}
	reqID := cur.Request.RequestID
	goal := ""
	if cur.Request.Request != nil {
		goal = cur.Request.Request.Goal
	} else if row, ok := s.findRequestRow(reqID); ok {
		goal = row.Goal
	}
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequestReport,
		Report: &RequestReportDetail{
			RequestID:   reqID,
			ProjectName: cur.Request.ProjectName,
			RequestGoal: goal,
		},
	})
	return Action{Kind: ActionFetchDetail, View: ViewRequestReport, RequestID: reqID}
}

func (s *State) handleRequestReportKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	if applyDetailScrollKey(cur, k, pageHeight) {
		return Action{Kind: ActionNone}
	}
	if k.Code == KeyEnter || matchRune(k, "cCсС") {
		return s.openCardCompareFromReport(cur)
	}
	if matchRune(k, "aAфФ") {
		return s.openAgentCompareFromReport(cur)
	}
	if matchRune(k, "pPзЗ") {
		return s.openRequestAcceptanceFromReport(cur)
	}
	return Action{Kind: ActionNone}
}

func (s *State) openRequestAcceptanceFromReport(cur *ViewFrame) Action {
	if cur.Report == nil || cur.Report.RequestID == "" {
		return Action{Kind: ActionNone}
	}
	rep := cur.Report
	reqState := ""
	if row, ok := s.findRequestRow(rep.RequestID); ok && row.State != "" {
		reqState = row.State
	}
	proto, completedAt, reqLoaded := s.seededRequestMetaFromStack(rep.RequestID)
	acc := &RequestAcceptanceDetail{
		RequestID:          rep.RequestID,
		ProjectName:        rep.ProjectName,
		RequestGoal:        rep.RequestGoal,
		RequestState:       reqState,
		ProtocolVersion:    proto,
		RequestCompletedAt: completedAt,
		RequestLoaded:      reqLoaded,
		CardTitles:         s.seededCardTitlesFromStack(rep.RequestID),
	}
	if rep.Loaded {
		if rep.Metrics != nil && rep.MetricsAcceptanceError == "" {
			acc.Metrics = cloneMetricsReport(rep.Metrics)
			acc.MetricsCardsError = rep.MetricsCardsError
			acc.MetricsAgentsError = rep.MetricsAgentsError
			acc.MetricsStale = rep.MetricsStale
			acc.MetricsError = rep.MetricsError
		}
		if rep.Reviews != nil {
			acc.Reviews = cloneReviewsReport(rep.Reviews)
			acc.ReviewsStale = rep.ReviewsStale
			acc.ReviewsError = rep.ReviewsError
		}
	}
	s.Views = append(s.Views, ViewFrame{
		Kind:       ViewRequestAcceptance,
		Acceptance: acc,
	})
	return Action{Kind: ActionFetchDetail, View: ViewRequestAcceptance, RequestID: rep.RequestID}
}

func (s *State) handleRequestAcceptanceKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	applyDetailScrollKey(cur, k, pageHeight)
	return Action{Kind: ActionNone}
}

func (s *State) openAgentCompareFromReport(cur *ViewFrame) Action {
	if cur.Report == nil || cur.Report.RequestID == "" {
		return Action{Kind: ActionNone}
	}
	rep := cur.Report
	reqState := ""
	if row, ok := s.findRequestRow(rep.RequestID); ok && row.State != "" {
		reqState = row.State
	}
	ac := &AgentCompareDetail{
		RequestID:    rep.RequestID,
		ProjectName:  rep.ProjectName,
		RequestGoal:  rep.RequestGoal,
		RequestState: reqState,
	}
	if rep.Loaded {
		if rep.Metrics != nil {
			ac.Metrics = cloneMetricsReport(rep.Metrics)
			ac.MetricsStale = rep.MetricsStale
			ac.MetricsError = rep.MetricsError
		}
		if rep.Reviews != nil {
			ac.Reviews = cloneReviewsReport(rep.Reviews)
			ac.ReviewsStale = rep.ReviewsStale
			ac.ReviewsError = rep.ReviewsError
		}
	}
	s.Views = append(s.Views, ViewFrame{
		Kind:         ViewAgentCompare,
		AgentCompare: ac,
	})
	return Action{Kind: ActionFetchDetail, View: ViewAgentCompare, RequestID: rep.RequestID}
}

func (s *State) handleAgentCompareKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	applyDetailScrollKey(cur, k, pageHeight)
	return Action{Kind: ActionNone}
}

func (s *State) seededRequestMetaFromStack(requestID string) (protocolVersion, completedAt string, loaded bool) {
	for i := len(s.Views) - 1; i >= 0; i-- {
		frame := s.Views[i]
		if frame.Kind == ViewRequest && frame.Request != nil && frame.Request.RequestID == requestID && frame.Request.Request != nil {
			req := frame.Request.Request
			if req.State == "done" && req.Result != nil && req.Result.CreatedAt != "" {
				completedAt = req.Result.CreatedAt
			}
			return req.ProtocolVersion, completedAt, true
		}
	}
	return "", "", false
}

func (s *State) seededCardTitlesFromStack(requestID string) map[string]string {
	for i := len(s.Views) - 1; i >= 0; i-- {
		frame := s.Views[i]
		if frame.Kind == ViewRequest && frame.Request != nil && frame.Request.RequestID == requestID && len(frame.Request.Cards) > 0 {
			titles := make(map[string]string, len(frame.Request.Cards))
			for _, card := range frame.Request.Cards {
				titles[card.ID] = SanitizeInline(RedactSecret(card.Title, s.Secret))
			}
			return titles
		}
	}
	return nil
}

func (s *State) openCardCompareFromReport(cur *ViewFrame) Action {
	if cur.Report == nil || cur.Report.RequestID == "" {
		return Action{Kind: ActionNone}
	}
	rep := cur.Report
	cc := &CardCompareDetail{
		RequestID:   rep.RequestID,
		ProjectName: rep.ProjectName,
		RequestGoal: rep.RequestGoal,
		CardTitles:  s.seededCardTitlesFromStack(rep.RequestID),
	}
	if rep.Loaded && rep.Metrics != nil && rep.MetricsCardsError == "" {
		cc.Metrics = cloneMetricsReport(rep.Metrics)
		cc.MetricsStale = rep.MetricsStale
		cc.MetricsError = rep.MetricsError
		cc.Loaded = true
		reconcileCardCompareSelection(cc)
	}
	s.Views = append(s.Views, ViewFrame{
		Kind:        ViewCardCompare,
		CardCompare: cc,
	})
	return Action{Kind: ActionFetchDetail, View: ViewCardCompare, RequestID: rep.RequestID}
}

func (s *State) handleCardCompareKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	cc := cur.CardCompare
	if k.Code == KeyEnter {
		if cc != nil && cc.hasUsableMetrics() && len(cc.Metrics.Cards) > 0 {
			return s.openCardHistoryFromCompare(cur)
		}
		return Action{Kind: ActionNone}
	}
	if cc == nil || !cc.hasUsableMetrics() || len(cc.Metrics.Cards) <= 1 {
		applyDetailScrollKey(cur, k, pageHeight)
		return Action{Kind: ActionNone}
	}
	moveCardCompareSelection(cur, cc, k, pageHeight)
	return Action{Kind: ActionNone}
}

func selectCardCompareIndex(cur *ViewFrame, cc *CardCompareDetail, nextIdx int) {
	cc.SelectedCardID = cc.Metrics.Cards[nextIdx].CardID
	cc.LastSelectedIndex = nextIdx
	cc.ensureSelectedVisible = true
	cc.hasSelBounds = false
	cur.scrollToEnd = false
}

func stepCardCompareUp(cur *ViewFrame, cc *CardCompareDetail, k Key, idx, scrollDelta, cardDelta, pageHeight int) {
	switch {
	case cc.hasSelBounds && cur.Scroll > cc.selFirstLine:
		cur.scrollToEnd = false
		cur.Scroll = max(cc.selFirstLine, cur.Scroll-scrollDelta)
	case idx > 0:
		selectCardCompareIndex(cur, cc, max(0, idx-cardDelta))
	default:
		applyDetailScrollKey(cur, k, pageHeight)
	}
}

func stepCardCompareDown(cur *ViewFrame, cc *CardCompareDetail, k Key, idx, total, bodyH, scrollDelta, cardDelta, pageHeight int) {
	switch {
	case cc.hasSelBounds && cc.selLastLine >= cur.Scroll+bodyH:
		cur.scrollToEnd = false
		maxSelTop := max(0, cc.selLastLine-bodyH+1)
		cur.Scroll = min(maxSelTop, cur.Scroll+scrollDelta)
	case idx < total-1:
		selectCardCompareIndex(cur, cc, min(total-1, idx+cardDelta))
	default:
		applyDetailScrollKey(cur, k, pageHeight)
	}
}

func moveCardCompareSelection(cur *ViewFrame, cc *CardCompareDetail, k Key, pageHeight int) {
	cards := cc.Metrics.Cards
	idx := cc.selectedCardIndex()
	bodyH := cc.lastBodyHeight
	if bodyH < 1 {
		bodyH = max(1, pageHeight-3)
	}
	pageScrollStep := max(1, bodyH/2)
	cardStep := max(1, pageHeight/4)
	switch {
	case k.Code == KeyUp || matchRune(k, "k"):
		stepCardCompareUp(cur, cc, k, idx, 1, 1, pageHeight)
	case k.Code == KeyDown || matchRune(k, "j"):
		stepCardCompareDown(cur, cc, k, idx, len(cards), bodyH, 1, 1, pageHeight)
	case k.Code == KeyPageUp:
		stepCardCompareUp(cur, cc, k, idx, pageScrollStep, cardStep, pageHeight)
	case k.Code == KeyPageDown:
		stepCardCompareDown(cur, cc, k, idx, len(cards), bodyH, pageScrollStep, cardStep, pageHeight)
	case k.Code == KeyHome || matchRune(k, "g"):
		cc.SelectedCardID = cards[0].CardID
		cc.LastSelectedIndex = 0
		cur.Scroll = 0
		cur.scrollToEnd = false
		cc.ensureSelectedVisible = false
		cc.hasSelBounds = false
	case k.Code == KeyEnd || matchRune(k, "G"):
		cc.SelectedCardID = cards[len(cards)-1].CardID
		cc.LastSelectedIndex = len(cards) - 1
		cur.scrollToEnd = true
		cc.ensureSelectedVisible = false
		cc.hasSelBounds = false
	}
}

func (s *State) openCardHistoryFromCompare(cur *ViewFrame) Action {
	cc := cur.CardCompare
	if cc == nil || !cc.hasUsableMetrics() || len(cc.Metrics.Cards) == 0 {
		return Action{Kind: ActionNone}
	}
	idx := cc.selectedCardIndex()
	if idx < 0 || idx >= len(cc.Metrics.Cards) {
		return Action{Kind: ActionNone}
	}
	card := cc.Metrics.Cards[idx]
	cardTitle := ""
	if cc.CardTitles != nil {
		cardTitle = cc.CardTitles[card.CardID]
	}
	reqState := cc.Metrics.Flow.State
	if row, ok := s.findRequestRow(cc.RequestID); ok && row.State != "" {
		reqState = row.State
	}
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardHistory,
		CardHistory: &CardHistoryDetail{
			RequestID:    cc.RequestID,
			CardID:       card.CardID,
			CardTitle:    cardTitle,
			ProjectName:  cc.ProjectName,
			RequestGoal:  cc.RequestGoal,
			RequestState: reqState,
			CardTitles:   cloneCardTitles(cc.CardTitles),
		},
	})
	return Action{
		Kind:      ActionFetchDetail,
		View:      ViewCardHistory,
		RequestID: cc.RequestID,
		CardID:    card.CardID,
	}
}

func (s *State) handleCardHistoryKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	applyDetailScrollKey(cur, k, pageHeight)
	return Action{Kind: ActionNone}
}

func (s *State) openAttentionFromRequest(cur *ViewFrame) Action {
	if cur.Request == nil {
		return Action{Kind: ActionNone}
	}
	item, ok := s.findAttentionForRequest(cur.Request.RequestID)
	if !ok {
		return Action{Kind: ActionNone}
	}
	if len(s.Views) >= 2 {
		prev := s.Views[len(s.Views)-2]
		if prev.Kind == ViewAttention && prev.Attention != nil && prev.Attention.Item.Key == item.Key {
			s.popView()
			return Action{Kind: ActionFetchDetail, View: ViewAttention, Attention: &item}
		}
	}
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewAttention,
		Attention: &AttentionDetail{
			Item: item,
		},
	})
	return Action{Kind: ActionFetchDetail, View: ViewAttention, Attention: &item}
}

func (s *State) findAttentionForRequest(requestID string) (AttentionItem, bool) {
	for _, a := range s.Snapshot.Attention {
		if a.RequestID == requestID {
			return a, true
		}
	}
	return AttentionItem{}, false
}

// FormatDurationMS formats a millisecond duration into compact Russian units.
func FormatDurationMS(ms *int64) string {
	if ms == nil {
		return "н/д"
	}
	v := *ms
	if v < 0 {
		v = 0
	}
	totalSec := v / 1000
	if totalSec < 60 {
		return fmt.Sprintf("%dс", totalSec)
	}
	mins := totalSec / 60
	secs := totalSec % 60
	if mins < 60 {
		return fmt.Sprintf("%dм %02dс", mins, secs)
	}
	hours := mins / 60
	remMins := mins % 60
	if hours < 24 {
		return fmt.Sprintf("%dч %02dм", hours, remMins)
	}
	days := hours / 24
	remHours := hours % 24
	return fmt.Sprintf("%dд %dч", days, remHours)
}

// FormatTokens formats a token total while explicitly distinguishing missing,
// incomplete, and overflow states.
func FormatTokens(total *int64, known, incomplete, overflow bool) string {
	if overflow {
		return "переполн."
	}
	if !known || total == nil {
		if incomplete {
			return "н/д (неполн.)"
		}
		return "н/д"
	}
	v := *total
	var num string
	switch {
	case v >= 1_000_000:
		num = fmt.Sprintf("%.1fM", float64(v)/1_000_000.0)
	case v >= 1_000:
		num = fmt.Sprintf("%.1fk", float64(v)/1_000.0)
	default:
		num = fmt.Sprintf("%d", v)
	}
	if incomplete {
		return num + " (неполн.)"
	}
	return num
}

// ShortID returns a compact 8-rune prefix of a UUID or SHA without splitting
// multi-byte UTF-8 characters or truncating a secret redaction marker.
func ShortID(id string) string {
	clean := SanitizeInline(id)
	if strings.Contains(clean, "[СКРЫТО]") {
		return clean
	}
	runes := []rune(clean)
	if len(runes) <= 8 {
		return clean
	}
	return string(runes[:8])
}
