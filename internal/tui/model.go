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
	ViewMain      ViewKind = "main"
	ViewAttention ViewKind = "attention"
	ViewRequest   ViewKind = "request"
	ViewHelp      ViewKind = "help"
)

// KeyCode represents a decoded terminal key press.
type KeyCode int

const (
	KeyNone KeyCode = iota
	KeyRune
	KeyUp
	KeyDown
	KeyPageUp
	KeyPageDown
	KeyHome
	KeyEnd
	KeyEnter
	KeyEsc
	KeyBackspace
	KeyTab
	KeyCtrlC
)

// Key holds one decoded keyboard event.
type Key struct {
	Code KeyCode
	Rune rune
}

// ActionKind instructs the runner loop what side effect (if any) to perform after HandleKey.
type ActionKind int

const (
	ActionNone ActionKind = iota
	ActionQuit
	ActionRefresh
	ActionFetchDetail
)

// Action describes the requested runner operation resulting from user input.
type Action struct {
	Kind      ActionKind
	View      ViewKind
	Attention *AttentionItem
	RequestID string
}

// ProjectOverview summarizes one active project, including empty ones.
type ProjectOverview struct {
	ID             string
	Name           string
	ReviewMode     string
	OpenCount      int
	ActiveCount    int
	QueuedCount    int
	DoneCount      int
	QuestionCount  int
	BlockerCount   int
	Empty          bool
	MetricsFailed  bool
	RequestsFailed bool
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
	Stale           bool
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
	CardsTotal         int
	CardsDone          int
	ACPTurns           int
	LatestReviewID     string
	LatestReviewState  string
	RunningElapsedMS   *int64
	ReviewActive       bool
	HasSummary         bool
	SummaryPreview     string
	CreatedAt          string
	Stale              bool
}

// OverviewSnapshot holds one coherent read-only snapshot across all active projects.
type OverviewSnapshot struct {
	FetchedAt                time.Time
	ServerAsOf               string
	Projects                 []ProjectOverview
	Attention                []AttentionItem
	ActiveRequests           []RequestRow
	QueuedRequests           []RequestRow
	DoneRequests             []RequestRow
	TotalQuestions           int
	TotalBlockers            int
	IncompleteMetrics        bool
	QueuedTruncated          bool
	DoneTruncated            bool
	HistoryTruncated         bool
	AttentionUncertain       bool
	MetricsSkippedCount      int
	FailedProjectIDs         map[string]bool
	RequestsFailedProjectIDs map[string]bool
	PartialWarnings          []string
}

// AttentionDetail holds full on-demand details for a selected question or blocker.
type AttentionDetail struct {
	Item             AttentionItem
	Loaded           bool
	LoadError        string
	RefreshError     string
	Stale            bool
	Decision         *domain.RequestDecision
	Resolved         bool
	blockerCleared   bool // Confirmed by request metrics, independent of overview visibility.
	ChannelNotice    string
	ChannelTruncated bool
	ChannelFailed    bool
	ScanningHistory  bool
	LatestReview     *domain.RequestReview
	ReviewFailed     bool
	HistoryClipped   bool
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
	Loaded           bool
	LoadError        string
	RefreshError     string
	Request          *domain.Request
	Metrics          *store.RequestMetricsReport
	MetricsFailed    bool
	Cards            []domain.RequestCard
	CardsFailed      bool
	Decisions        []domain.RequestDecision
	DecisionsFailed  bool
	Reviews          []domain.RequestReview
	ReviewsFailed    bool
	ChannelNotice    string
	BlockerNotices   []RequestBlockerNotice
	ChannelTruncated bool
	ChannelFailed    bool
	HistoryClipped   bool
}

// ViewFrame is one entry on the navigation stack, preserving return context.
type ViewFrame struct {
	Kind      ViewKind
	Scroll    int
	Attention *AttentionDetail
	Request   *RequestDetail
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
	Endpoint      string
	Secret        string // known owner token strictly for pre-render redaction; never displayed
	Status        ConnectionStatus
	LastError     string
	Snapshot      OverviewSnapshot
	HasSnapshot   bool
	DoneExpanded  bool
	SelectedKey   string
	LastMainIndex int
	Views         []ViewFrame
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
	if len(s.Snapshot.DoneRequests) > 0 {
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
		if err == ErrUnauthorized || strings.Contains(err.Error(), ErrUnauthorized.Error()) {
			s.Status = StatusAuthError
			s.LastError = "Ошибка авторизации (HTTP 401): проверьте --token-file"
		} else {
			s.Status = StatusDisconnected
			s.LastError = "Потеря связи с arteld — автоматическое переподключение…"
		}
		return
	}
	if s.HasSnapshot && (len(snap.FailedProjectIDs) > 0 || len(snap.RequestsFailedProjectIDs) > 0) {
		mergeFailedProjectContext(&snap, s.Snapshot)
	}
	s.Snapshot = snap
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.LastError = ""
	s.ReconcileSelection()
	s.syncOpenDetailsWithSnapshot()
}

func mergeFailedProjectContext(next *OverviewSnapshot, prev OverviewSnapshot) {
	if len(next.FailedProjectIDs) > 0 {
		retainFailedAttention(next, prev)
		retainFailedActiveRows(next, prev)
	}
	if len(next.RequestsFailedProjectIDs) > 0 {
		next.ActiveRequests = retainFailedRequests(next.ActiveRequests, prev.ActiveRequests, next.RequestsFailedProjectIDs)
		next.QueuedRequests = retainFailedRequests(next.QueuedRequests, prev.QueuedRequests, next.RequestsFailedProjectIDs)
		next.DoneRequests = retainFailedRequests(next.DoneRequests, prev.DoneRequests, next.RequestsFailedProjectIDs)
	}
	if len(next.FailedProjectIDs) > 0 || len(next.RequestsFailedProjectIDs) > 0 {
		recountProjectOverviewCounts(next)
	}
	sortOverview(next)
}

func retainFailedAttention(next *OverviewSnapshot, prev OverviewSnapshot) {
	haveAttn := make(map[string]bool, len(next.Attention))
	for _, a := range next.Attention {
		haveAttn[a.Key] = true
	}
	for _, old := range prev.Attention {
		if next.FailedProjectIDs[old.ProjectID] && !haveAttn[old.Key] {
			retained := old
			retained.Stale = true
			next.Attention = append(next.Attention, retained)
			haveAttn[retained.Key] = true
		}
	}
	next.TotalQuestions = 0
	next.TotalBlockers = 0
	for _, a := range next.Attention {
		if a.Kind == AttentionQuestion {
			next.TotalQuestions++
		} else {
			next.TotalBlockers++
		}
	}
}

// retainFailedActiveRows ensures that when a project's stats fail while its request
// list succeeded, previously active/blocked/waiting requests (including blocked todo
// rows and previously rescued active rows beyond page caps) remain in ActiveRequests
// marked Stale rather than being dropped or demoted to QueuedRequests.
func retainFailedActiveRows(next *OverviewSnapshot, prev OverviewSnapshot) {
	activeByID := make(map[string]int, len(next.ActiveRequests))
	for i, r := range next.ActiveRequests {
		activeByID[r.RequestID] = i
	}
	doneIDs := make(map[string]bool, len(next.DoneRequests))
	for _, r := range next.DoneRequests {
		doneIDs[r.RequestID] = true
	}
	retainedIDs := make(map[string]bool)
	for _, old := range prev.ActiveRequests {
		if !next.FailedProjectIDs[old.ProjectID] || doneIDs[old.RequestID] {
			continue
		}
		retained := old
		retained.Stale = true
		if idx, exists := activeByID[old.RequestID]; exists {
			// Preserve prior active live classification/metrics when new row lost stats.
			next.ActiveRequests[idx] = retained
		} else {
			activeByID[old.RequestID] = len(next.ActiveRequests)
			next.ActiveRequests = append(next.ActiveRequests, retained)
		}
		retainedIDs[old.RequestID] = true
	}
	if len(retainedIDs) == 0 {
		return
	}
	filteredQueued := next.QueuedRequests[:0]
	for _, q := range next.QueuedRequests {
		if !retainedIDs[q.RequestID] {
			filteredQueued = append(filteredQueued, q)
		}
	}
	next.QueuedRequests = filteredQueued
}

func retainFailedRequests(cur, prev []RequestRow, failed map[string]bool) []RequestRow {
	have := make(map[string]bool, len(cur))
	for _, r := range cur {
		have[r.RequestID] = true
	}
	for _, old := range prev {
		if failed[old.ProjectID] && !have[old.RequestID] {
			retained := old
			retained.Stale = true
			cur = append(cur, retained)
			have[old.RequestID] = true
		}
	}
	return cur
}

func isFailedProject(snap *OverviewSnapshot, projectID string) bool {
	return snap.FailedProjectIDs[projectID] || snap.RequestsFailedProjectIDs[projectID]
}

func recountProjectOverviewCounts(snap *OverviewSnapshot) {
	idxByProj := make(map[string]int, len(snap.Projects))
	for i := range snap.Projects {
		p := &snap.Projects[i]
		idxByProj[p.ID] = i
		if isFailedProject(snap, p.ID) {
			p.ActiveCount, p.QueuedCount, p.DoneCount, p.QuestionCount, p.BlockerCount = 0, 0, 0, 0, 0
		}
	}
	bump := func(projectID string, apply func(*ProjectOverview)) {
		if i, ok := idxByProj[projectID]; ok && isFailedProject(snap, projectID) {
			apply(&snap.Projects[i])
		}
	}
	for _, r := range snap.ActiveRequests {
		bump(r.ProjectID, func(p *ProjectOverview) { p.ActiveCount++ })
	}
	for _, r := range snap.QueuedRequests {
		bump(r.ProjectID, func(p *ProjectOverview) { p.QueuedCount++ })
	}
	for _, r := range snap.DoneRequests {
		bump(r.ProjectID, func(p *ProjectOverview) { p.DoneCount++ })
	}
	for _, a := range snap.Attention {
		bump(a.ProjectID, func(p *ProjectOverview) {
			if a.Kind == AttentionQuestion {
				p.QuestionCount++
			} else {
				p.BlockerCount++
			}
		})
	}
	for i := range snap.Projects {
		p := &snap.Projects[i]
		if isFailedProject(snap, p.ID) {
			p.Empty = p.ActiveCount == 0 && p.QueuedCount == 0 && p.DoneCount == 0 && !p.RequestsFailed
		}
	}
}

func (s *State) syncOpenDetailsWithSnapshot() {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind == ViewAttention && frame.Attention != nil {
			projFailed := s.Snapshot.FailedProjectIDs[frame.Attention.Item.ProjectID]
			found := false
			for _, item := range s.Snapshot.Attention {
				if item.Key == frame.Attention.Item.Key {
					frame.Attention.Item = item
					frame.Attention.Stale = item.Stale || projFailed
					if !item.Stale && !projFailed {
						frame.Attention.Resolved = false
						frame.Attention.blockerCleared = false
					}
					found = true
					break
				}
			}
			if !found {
				reconcileMissingAttention(frame.Attention, s.Snapshot)
			}
		}
		if frame.Kind == ViewRequest && frame.Request != nil {
			if row, ok := s.findRequestRow(frame.Request.RequestID); ok {
				if row.ProjectName != "" {
					frame.Request.ProjectName = row.ProjectName
				}
				syncRequestDetailLiveTimers(frame.Request, row)
			} else if pname := s.findProjectNameByRequest(frame.Request.RequestID); pname != "" {
				frame.Request.ProjectName = pname
			}
		}
	}
}

func (s *State) findRequestRow(requestID string) (RequestRow, bool) {
	for _, list := range [][]RequestRow{s.Snapshot.ActiveRequests, s.Snapshot.QueuedRequests, s.Snapshot.DoneRequests} {
		for _, r := range list {
			if r.RequestID == requestID {
				return r, true
			}
		}
	}
	return RequestRow{}, false
}

func syncRequestDetailLiveTimers(d *RequestDetail, row RequestRow) {
	if d == nil || !d.Loaded || d.Metrics == nil {
		return
	}
	if row.State != "done" && row.ElapsedMS != nil {
		v := *row.ElapsedMS
		d.Metrics.Flow.OpenElapsedMS = &v
	}
	if row.ActiveMS != nil {
		v := *row.ActiveMS
		d.Metrics.Effort.Total.TotalMS = &v
	}
	if row.RunningElapsedMS != nil && len(d.Metrics.Live.Running) > 0 {
		v := *row.RunningElapsedMS
		d.Metrics.Live.Running[0].ElapsedMS = &v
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
	projFailed := snap.FailedProjectIDs[d.Item.ProjectID]
	for _, item := range snap.Attention {
		if item.Key != d.Item.Key {
			continue
		}
		d.Item.ElapsedMS = item.ElapsedMS
		if d.Item.Kind == AttentionBlocker {
			sameBlocker := d.Item.Since == item.Since && d.Item.BlockSource == item.BlockSource && d.Item.BlockerKind == item.BlockerKind
			if !sameBlocker {
				d.Item.BlockSource = item.BlockSource
				d.Item.BlockerKind = item.BlockerKind
				d.Item.Since = item.Since
				d.Item.CardTitle = item.CardTitle
				d.Item.QuestionPreview = item.QuestionPreview
			}
			if !item.Stale && !projFailed {
				d.Resolved = false
				d.blockerCleared = false
			}
			if item.Blocker != nil {
				d.Item.Blocker = item.Blocker
			}
			if item.Review != nil {
				d.Item.Review = item.Review
			}
			d.Stale = item.Stale || projFailed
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
	if isFailedProject(&snap, id) || snap.AttentionUncertain || !snap.hasProject(id) {
		d.Resolved = d.Decision != nil && strings.TrimSpace(d.Decision.Choice) != ""
		if d.Item.Kind == AttentionBlocker {
			d.Resolved = d.blockerCleared && !isFailedProject(&snap, id) && !snap.AttentionUncertain
		}
		d.Stale = !d.Resolved
		return
	}
	d.Resolved = true
	d.Stale = false
}

func mergeAttentionDetailFrame(prev *AttentionDetail, detail AttentionDetail) *AttentionDetail {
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
	if detail.Decision != nil && detail.Decision.Choice != "" {
		detail.Resolved = true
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
	if detail.ChannelTruncated && !detail.ChannelFailed && detail.ChannelNotice == "" && prev.ChannelNotice != "" {
		detail.ChannelNotice = ""
	}
	copyDetail := detail
	return &copyDetail
}

func hasLoadedAttentionContent(d *AttentionDetail) bool {
	if d.Item.Kind == AttentionQuestion {
		return d.Decision != nil
	}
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
		frame.Request = mergeRequestDetailFrame(frame.Request, detail)
	}
}

func mergeRequestDetailFrame(prev *RequestDetail, detail RequestDetail) *RequestDetail {
	if prev.Loaded && prev.Request != nil && detail.LoadError != "" {
		prev.RefreshError = detail.LoadError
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
	if detail.ChannelFailed && (prev.ChannelNotice != "" || len(prev.BlockerNotices) > 0) {
		detail.ChannelNotice = prev.ChannelNotice
		detail.BlockerNotices = prev.BlockerNotices
		detail.ChannelTruncated = prev.ChannelTruncated
		partialErrs = append(partialErrs, "канал")
	}
	if len(partialErrs) > 0 {
		detail.RefreshError = "не удалось обновить: " + strings.Join(partialErrs, ", ") + " (показаны прежние данные)"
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
		if cur.Scroll > 0 {
			cur.Scroll--
		}
		return true
	case k.Code == KeyDown || matchRune(k, "j"):
		cur.Scroll++
		return true
	case k.Code == KeyPageUp:
		cur.Scroll = max(0, cur.Scroll-max(1, pageHeight/2))
		return true
	case k.Code == KeyPageDown:
		cur.Scroll += max(1, pageHeight/2)
		return true
	case k.Code == KeyHome:
		cur.Scroll = 0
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
	if k.Code == KeyCtrlC || matchRune(k, "qQйЙ") {
		return Action{Kind: ActionQuit}
	}
	if matchRune(k, "rRкК") {
		return Action{Kind: ActionRefresh}
	}
	cur := s.CurrentView()
	if cur.Kind == ViewHelp {
		if isBackKey(k) || k.Code == KeyEnter || matchRune(k, "?h") {
			s.popView()
		}
		return Action{Kind: ActionNone}
	}
	if matchRune(k, "?") {
		s.Views = append(s.Views, ViewFrame{Kind: ViewHelp})
		return Action{Kind: ActionNone}
	}
	switch cur.Kind {
	case ViewMain:
		return s.handleMainKey(k, pageHeight)
	case ViewAttention:
		return s.handleAttentionKey(k, pageHeight)
	case ViewRequest:
		return s.handleRequestKey(k, pageHeight)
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
	if matchRune(k, "cCсС") {
		if len(s.Snapshot.DoneRequests) > 0 {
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

func (s *State) refreshActionForCurrentView() Action {
	cur := s.CurrentView()
	switch cur.Kind {
	case ViewAttention:
		if cur.Attention != nil {
			item := cur.Attention.Item
			return Action{Kind: ActionFetchDetail, View: ViewAttention, Attention: &item}
		}
	case ViewRequest:
		if cur.Request != nil && cur.Request.RequestID != "" {
			return Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: cur.Request.RequestID}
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
	if matchRune(k, "oOщЩ") {
		return s.openAttentionFromRequest(cur)
	}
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

// ShortID returns a compact 8-character prefix of a UUID or SHA.
func ShortID(id string) string {
	clean := SanitizeInline(id)
	if len(clean) <= 8 {
		return clean
	}
	return clean[:8]
}
