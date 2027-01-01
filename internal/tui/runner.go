package tui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	maxAutoMetricsRetries  = 3
	baseMetricsRetryDelay  = 5 * time.Second
	baseReportLiveInterval = 10 * time.Second
	maxRunnerTrackEntries  = 256
)

// RunConfig tunes refresh cadence for the interactive TUI loop.
type RunConfig struct {
	RefreshInterval      time.Duration
	MetricsRetryDelay    time.Duration // optional override for tests; defaults to baseMetricsRetryDelay
	ReportLiveInterval   time.Duration // optional override for tests; defaults to baseReportLiveInterval
	FilesRefreshInterval time.Duration // optional override for tests; defaults to baseFilesRefreshInterval
	KanbanTasksLimit     int           // optional override for tests; defaults to store.DefaultKanbanTasksLimit
	WriteEnabled         bool          // explicit opt-in owner write mode (--write); default false (strictly read-only)
	StartOnKanban        bool          // open ViewKanbanTasks on top of ViewMain once at startup (Esc returns to overview)
	AppVersion           string        // optional display version shown in the TUI header and help screen (e.g. "v0.6.1")
}

type overviewResult struct {
	epoch      uint64
	closedMode string
	snap       OverviewSnapshot
	err        error
}

type detailResult struct {
	seq                  uint64
	fetchedMetrics       bool
	requestMetricsOnly   bool
	requestMetaOnly      bool
	fetchedRequestMeta   bool
	requestMetaErr       bool
	requestMeta          *domain.Request
	requestID            string
	requestMetrics       *store.RequestMetricsReport
	requestMetricsFailed bool
	requestMetricsStart  time.Time
	attention            *AttentionDetail
	request              *RequestDetail
	requestDiff          *RequestDiffUpdate
	kanbanTasks          *KanbanTasksUpdate
}

type pendingDetailAction struct {
	action             Action
	force              bool
	includeMetrics     bool
	metricsOnly        bool
	requestMetaOnly    bool
	includeRequestMeta bool
	prevMetrics        *store.RequestMetricsReport
	prevMetricsFailed  bool
}

type runner struct {
	ctx                    context.Context
	client                 *Client
	screen                 Screen
	state                  *State
	overviewCh             chan overviewResult
	detailCh               chan detailResult
	filesCh                chan requestFilesResult
	writeCh                chan writeEvent
	wakeCh                 chan struct{}
	authErrCh              chan struct{}
	fetchInFlight          bool
	pendingRefresh         bool
	overviewEpoch          uint64
	overviewInFlightClosed string
	overviewCancel         context.CancelFunc
	metricsRetryDelay      time.Duration
	reportLiveInterval     time.Duration
	filesRefreshInterval   time.Duration

	filesSeq      uint64
	filesInFlight bool
	filesTarget   string
	filesContext  string
	filesCancel   context.CancelFunc
	filesNextAt   map[string]time.Time

	detailSeq          uint64
	detailInFlight     bool
	detailTarget       string
	loadingFingerprint string
	loadingRequestLive string
	detailCancel       context.CancelFunc
	detailPending      *pendingDetailAction
	detailFingerprints map[string]string
	metricsRetryCount  map[string]int
	metricsRetryAfter  map[string]time.Time
	requestLiveAfter   map[string]time.Time
	requestMetaAfter   map[string]time.Time
}

// Run executes the read-only interactive TUI event loop until the user quits,
// the context is canceled, or stdin closes. Terminal state is always restored.
func Run(ctx context.Context, client *Client, screen Screen, keys <-chan Key, resize <-chan os.Signal, cfg RunConfig) error {
	defer func() {
		_ = screen.Restore()
	}()
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = 2 * time.Second
	}
	retryDelay := cfg.MetricsRetryDelay
	if retryDelay <= 0 {
		retryDelay = baseMetricsRetryDelay
	}
	reportLiveInterval := cfg.ReportLiveInterval
	if reportLiveInterval <= 0 {
		reportLiveInterval = baseReportLiveInterval
	}
	filesRefreshInterval := cfg.FilesRefreshInterval
	if filesRefreshInterval <= 0 {
		filesRefreshInterval = baseFilesRefreshInterval
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	st := NewState(client.Endpoint())
	st.AppVersion = cfg.AppVersion
	st.Secret = client.secret()
	st.KanbanTasksLimit = cfg.KanbanTasksLimit
	st.WriteEnabled = cfg.WriteEnabled && client.WriteEnabled()
	var initialKanban Action
	if cfg.StartOnKanban {
		initialKanban = st.openKanbanTasks("")
	}
	r := &runner{
		ctx:                  runCtx,
		client:               client,
		screen:               screen,
		state:                st,
		overviewCh:           make(chan overviewResult, 2),
		detailCh:             make(chan detailResult, 4),
		filesCh:              make(chan requestFilesResult, 2),
		writeCh:              make(chan writeEvent, 4),
		wakeCh:               make(chan struct{}, 1),
		authErrCh:            make(chan struct{}, 1),
		metricsRetryDelay:    retryDelay,
		reportLiveInterval:   reportLiveInterval,
		filesRefreshInterval: filesRefreshInterval,
		filesNextAt:          make(map[string]time.Time),
		detailFingerprints:   make(map[string]string),
		metricsRetryCount:    make(map[string]int),
		metricsRetryAfter:    make(map[string]time.Time),
		requestLiveAfter:     make(map[string]time.Time),
		requestMetaAfter:     make(map[string]time.Time),
	}
	defer r.cancelOverviewFetch()
	defer r.cancelDetailFetch()
	defer r.cancelFilesFetch()
	if err := r.renderNow(); err != nil {
		return err
	}
	r.startWatcher()
	r.startOverviewFetch()
	if initialKanban.Kind == ActionFetchDetail {
		r.startDetailFetch(pendingDetailAction{action: initialKanban, force: true})
	}
	return r.eventLoop(keys, resize, cfg.RefreshInterval)
}

func (r *runner) eventLoop(keys <-chan Key, resize <-chan os.Signal, refreshInterval time.Duration) error {
	refreshTicker := time.NewTicker(refreshInterval)
	defer refreshTicker.Stop()
	clockTicker := time.NewTicker(time.Second)
	defer clockTicker.Stop()

	for {
		var (
			quit bool
			err  error
		)
		select {
		case <-r.ctx.Done():
			return nil
		case <-resize:
			err = r.renderNow()
		case <-clockTicker.C:
			err = r.handleClockTick()
		case <-refreshTicker.C:
			r.startOverviewFetch()
		case <-r.wakeCh:
			r.startOverviewFetch()
		case <-r.authErrCh:
			err = r.handleAuthErr()
		case res := <-r.overviewCh:
			err = r.handleOverviewResult(res)
		case det := <-r.detailCh:
			err = r.handleDetailResult(det)
		case fRes := <-r.filesCh:
			err = r.handleFilesResult(fRes)
		case wEv := <-r.writeCh:
			err = r.handleWriteEvent(wEv)
		case k, ok := <-keys:
			if !ok {
				return nil
			}
			quit, err = r.handleKeyEvent(k)
		}
		if err != nil || quit {
			return err
		}
	}
}

func (r *runner) handleClockTick() error {
	r.maybeStartRequestFilesFetch(false)
	r.maybeStartRequestMetaPoll()
	return r.renderNow()
}

func (r *runner) maybeStartRequestMetaPoll() {
	cur := r.state.CurrentView()
	if cur.Kind != ViewRequest || cur.Request == nil || r.state.Status != StatusFresh {
		return
	}
	req := cur.Request
	act := Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: req.RequestID}
	target := actionTargetKey(act)
	now := time.Now()
	if !r.isRequestMetaPollDue(target, req, now) {
		return
	}
	if requestChildNeedsRetry(req, false) || r.wantRequestMetricsRefresh(target, req, false, now) {
		return
	}
	if r.detailInFlight && r.detailTarget == target {
		return
	}
	r.startDetailFetch(pendingDetailAction{action: act, requestMetaOnly: true, includeRequestMeta: true})
}

func (r *runner) handleAuthErr() error {
	r.applyOverviewFailure(ErrUnauthorized)
	return r.renderNow()
}

func (r *runner) renderNow() error {
	w, h := r.screen.Size()
	return r.screen.WriteFrame(Render(r.state, w, h, time.Now()))
}

func (r *runner) startWatcher() {
	go r.client.WatchEvents(r.ctx, func() {
		select {
		case r.wakeCh <- struct{}{}:
		default:
		}
	}, func() {
		select {
		case r.authErrCh <- struct{}{}:
		default:
		}
	})
}

func (r *runner) cancelOverviewFetch() {
	if r.overviewCancel != nil {
		r.overviewCancel()
		r.overviewCancel = nil
	}
	r.fetchInFlight = false
	r.overviewInFlightClosed = ""
	r.overviewEpoch++
}

func (r *runner) startOverviewFetch() {
	closedMode := r.state.closedFilterParam()
	if r.fetchInFlight {
		if r.overviewInFlightClosed == closedMode {
			r.pendingRefresh = true
			return
		}
		r.cancelOverviewFetch()
	}
	r.overviewEpoch++
	epoch := r.overviewEpoch
	ovCtx, cancel := context.WithCancel(r.ctx)
	r.overviewCancel = cancel
	r.overviewInFlightClosed = closedMode
	r.fetchInFlight = true
	r.pendingRefresh = false
	go func() {
		snap, err := r.client.FetchOverviewWithClosed(ovCtx, closedMode)
		select {
		case r.overviewCh <- overviewResult{epoch: epoch, closedMode: closedMode, snap: snap, err: err}:
		case <-ovCtx.Done():
		}
	}()
}

func actionTargetKey(action Action) string {
	switch action.View {
	case ViewKanbanTasks:
		return fmt.Sprintf("kanban:tasks:%s:%s:%d:%s", action.ProjectID, action.After, action.Limit, action.Closed)
	case ViewAttention:
		if action.Attention != nil {
			return "attn:" + action.Attention.Key
		}
	default:
		return requestViewTargetKey(action)
	}
	return ""
}

func requestViewTargetKey(action Action) string {
	if action.RequestID == "" {
		return ""
	}
	switch action.View {
	case ViewRequest:
		return "req:" + action.RequestID
	case ViewRequestDiff:
		return "diff:" + action.RequestID + ":" + action.CardID + ":" + action.DiffScope
	}
	return ""
}

func (r *runner) cancelDetailFetch() {
	if r.detailCancel != nil {
		r.detailCancel()
		r.detailCancel = nil
	}
	r.detailInFlight = false
	r.detailPending = nil
	r.detailTarget = ""
	r.detailSeq++
}

func (r *runner) currentFingerprintForAction(action Action) string {
	switch action.View {
	case ViewKanbanTasks:
		if !r.state.Snapshot.FetchedAt.IsZero() {
			return r.state.Snapshot.FetchedAt.UTC().Format(time.RFC3339Nano)
		}
		return r.state.Snapshot.ServerAsOf
	case ViewAttention:
		if action.Attention != nil {
			return attentionMaterialFingerprint(r.state.Snapshot, *action.Attention)
		}
	case ViewRequest:
		if action.RequestID != "" {
			return requestMaterialFingerprint(r.state.Snapshot, action.RequestID)
		}
	}
	return ""
}

// An in-flight read suppresses duplicate work, but only an accepted response
// advances the loaded fingerprint. Cancellation leaves the old view retryable.
func (r *runner) detailFingerprint(target string) string {
	if r.detailInFlight && r.detailTarget == target {
		return r.loadingFingerprint
	}
	return r.detailFingerprints[target]
}

func mergePendingDetailAction(prev, next pendingDetailAction) pendingDetailAction {
	next.force = next.force || prev.force
	next.includeMetrics = next.includeMetrics || prev.includeMetrics
	next.includeRequestMeta = next.includeRequestMeta || prev.includeRequestMeta
	next.metricsOnly = next.metricsOnly && prev.metricsOnly && !next.force && !next.requestMetaOnly
	next.requestMetaOnly = next.requestMetaOnly && prev.requestMetaOnly && !next.force && !next.includeMetrics
	return next
}

func (r *runner) startDetailFetch(next pendingDetailAction) {
	action := next.action
	target := actionTargetKey(action)
	if target == "" {
		return
	}
	fp := r.currentFingerprintForAction(action)
	if r.detailInFlight && r.detailTarget == target {
		if !next.force && r.loadingFingerprint == fp {
			return
		}
		if r.detailPending != nil {
			next = mergePendingDetailAction(*r.detailPending, next)
		}
		r.detailPending = &next
		return
	}
	if r.detailCancel != nil {
		r.detailCancel()
	}
	r.detailSeq++
	seq := r.detailSeq
	r.detailTarget = target
	r.detailInFlight = true
	r.detailPending = nil
	r.loadingFingerprint = fp
	if action.View == ViewRequest {
		r.loadingRequestLive = requestLiveKey(r.state.Snapshot, action.RequestID)
	}
	detCtx, cancel := context.WithCancel(r.ctx)
	r.detailCancel = cancel
	r.launchDetailFetch(detCtx, seq, next)
}

func (r *runner) launchDetailFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	action := next.action
	switch action.View {
	case ViewKanbanTasks:
		r.launchKanbanTasksFetch(detCtx, seq, next)
	case ViewAttention:
		r.launchAttentionFetch(detCtx, seq, next)
	case ViewRequest:
		r.launchRequestDetailFetch(detCtx, seq, next)
	case ViewRequestDiff:
		r.launchRequestDiffFetch(detCtx, seq, next)
	}
}

func (r *runner) launchRequestDetailFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	reqID := next.action.RequestID
	if next.requestMetaOnly {
		go func() {
			reqObj, err := r.client.GetRequest(detCtx, reqID)
			var reqPtr *domain.Request
			if err == nil {
				reqPtr = &reqObj
			}
			select {
			case r.detailCh <- detailResult{
				seq:                seq,
				requestMetaOnly:    true,
				fetchedRequestMeta: true,
				requestMetaErr:     err != nil,
				requestID:          reqID,
				requestMeta:        reqPtr,
			}:
			case <-detCtx.Done():
			}
		}()
		return
	}
	if next.metricsOnly {
		includeMeta := next.includeRequestMeta
		go func() {
			startedAt := time.Now()
			rep, err := r.client.RequestMetrics(detCtx, reqID)
			var repPtr *store.RequestMetricsReport
			if err == nil {
				repPtr = &rep
			}
			var reqPtr *domain.Request
			var metaErr bool
			if includeMeta {
				if reqObj, rErr := r.client.GetRequest(detCtx, reqID); rErr == nil {
					reqPtr = &reqObj
				} else {
					metaErr = true
				}
			}
			select {
			case r.detailCh <- detailResult{
				seq:                  seq,
				fetchedMetrics:       true,
				requestMetricsOnly:   true,
				fetchedRequestMeta:   includeMeta,
				requestMetaErr:       metaErr,
				requestMeta:          reqPtr,
				requestID:            reqID,
				requestMetrics:       repPtr,
				requestMetricsFailed: err != nil,
				requestMetricsStart:  startedAt,
			}:
			case <-detCtx.Done():
			}
		}()
		return
	}
	pName := r.state.findProjectNameByRequest(reqID)
	opts := FetchRequestDetailOptions{
		Force:             next.force,
		IncludeMetrics:    next.includeMetrics,
		PrevMetrics:       cloneMetricsReport(next.prevMetrics),
		PrevMetricsFailed: next.prevMetricsFailed,
	}
	go func() {
		det := r.client.FetchRequestDetailWithOptions(detCtx, reqID, pName, opts)
		select {
		case r.detailCh <- detailResult{seq: seq, fetchedMetrics: opts.shouldFetchMetrics(det.Request), request: &det}:
		case <-detCtx.Done():
		}
	}()
}

func (r *runner) launchAttentionFetch(ctx context.Context, seq uint64, next pendingDetailAction) {
	item := *next.action.Attention
	row, parentVisible := r.state.findRequestRow(item.RequestID)
	closedExternal := row.State == domain.RequestClosedExternal || row.State == domain.RequestPlanRejected
	if att := r.state.CurrentView().Attention; att != nil && att.Item.Key == item.Key {
		closedExternal = closedExternal || att.requestClosedExternal
	}
	lookupParent := !closedExternal && !parentVisible &&
		!strings.HasPrefix(r.currentFingerprintForAction(next.action), "present|")
	go func() {
		var det AttentionDetail
		switch {
		case item.Kind == AttentionQuestion:
			det = r.client.fetchQuestionDetail(ctx, item, closedExternal, lookupParent)
		case next.includeMetrics:
			det = r.client.FetchAttentionDetail(ctx, item)
		default:
			det = r.client.FetchAttentionDetailAuto(ctx, item)
		}
		select {
		case r.detailCh <- detailResult{seq: seq, attention: &det}:
		case <-ctx.Done():
		}
	}()
}

func (r *runner) refreshOpenDetail(manual bool) {
	cur := r.state.CurrentView()
	switch cur.Kind {
	case ViewKanbanTasks:
		r.cancelFilesFetch()
		r.refreshOpenKanbanTasks(cur.KanbanTasks, manual)
	case ViewAttention:
		r.cancelFilesFetch()
		r.refreshOpenAttentionDetail(cur.Attention, manual)
	case ViewRequest:
		r.refreshOpenRequestDetail(cur.Request, manual)
		r.maybeStartRequestFilesFetch(manual)
	case ViewRequestDiff:
		r.cancelFilesFetch()
		r.refreshOpenRequestDiff(cur.RequestDiff, manual)
	default:
		r.cancelFilesFetch()
		if r.detailInFlight {
			r.cancelDetailFetch()
		}
	}
}

func questionNeedsAutoRefresh(att *AttentionDetail, fpChanged, missing bool) bool {
	if att.decisionCheckedAfterClosure {
		return false
	}
	return fpChanged || !att.Loaded || att.LoadError != "" || att.RefreshError != "" ||
		att.ScanningHistory || att.Decision == nil || att.requestClosedExternal || (missing && !att.Resolved)
}

func blockerNeedsAutoRecovery(att *AttentionDetail) bool {
	return !att.Loaded || att.LoadError != "" || att.RefreshError != "" ||
		att.ChannelFailed || att.ReviewFailed || att.ChannelTruncated
}

func (r *runner) refreshOpenAttentionDetail(att *AttentionDetail, manual bool) {
	if att == nil {
		return
	}
	item := att.Item
	act := Action{Kind: ActionFetchDetail, View: ViewAttention, Attention: &item}
	if manual {
		r.startDetailFetch(pendingDetailAction{action: act, force: true, includeMetrics: true})
		return
	}
	target := actionTargetKey(act)
	fp := attentionMaterialFingerprint(r.state.Snapshot, item)
	fpChanged := r.detailFingerprint(target) != fp
	if !att.Loaded && r.detailInFlight && r.detailTarget == target && !fpChanged {
		return
	}
	if item.Kind == AttentionQuestion {
		if questionNeedsAutoRefresh(att, fpChanged, !strings.HasPrefix(fp, "present|")) {
			r.startDetailFetch(pendingDetailAction{action: act})
		}
		return
	}
	if att.Resolved && strings.HasPrefix(fp, "missing|") && (att.Loaded || (r.detailInFlight && r.detailTarget == target)) {
		// Confirmed cleared in overview; do not re-fetch or overwrite resolved state.
		r.detailFingerprints[target] = fp
		return
	}
	if blockerNeedsAutoRecovery(att) || fpChanged {
		r.startDetailFetch(pendingDetailAction{action: act, includeMetrics: item.BlockSource == "" || !r.state.Snapshot.hasProject(item.ProjectID)})
	}
}

func requestChildNeedsRetry(req *RequestDetail, fpChanged bool) bool {
	return !req.Loaded || req.LoadError != "" || fpChanged ||
		req.CardsFailed || req.DecisionsFailed || req.ReviewsFailed || req.ChannelFailed || req.ChannelTruncated
}

func requestDetailNeedsLivePoll(req *RequestDetail) bool {
	return req != nil && req.Loaded && req.LoadError == "" && !req.MetricsFailed &&
		req.Metrics != nil && (requestDetailHasOpenTurn(req.Metrics) || req.finalMetricsPending() ||
		len(req.Metrics.Live.Queued) > 0 || len(req.Metrics.Live.DependencyWaiting) > 0)
}

func (r *runner) requestOverviewInvalidated(req *RequestDetail) bool {
	if req == nil || !req.Loaded || req.MetricsFailed {
		return false
	}
	key := requestLiveKey(r.state.Snapshot, req.RequestID)
	return key != "" && req.metricsOverview != key
}

func requestDetailStatesDisagree(req *RequestDetail) bool {
	return req != nil && req.Request != nil && req.Metrics != nil && req.Metrics.Flow.State != req.Request.State
}

func (r *runner) unlistedRequestNeedsPoll(req *RequestDetail) bool {
	snap := r.state.Snapshot
	if req.Request == nil {
		return false
	}
	if !domain.IsRequestClosed(req.Request.State) {
		if (snap.OpenTruncated || snap.QueuedTruncated) && snap.hasProject(req.Request.ProjectID) {
			return true
		}
		if snap.DoneTruncated {
			return snap.hasProject(req.Request.ProjectID) ||
				r.requestOverviewInvalidated(req) ||
				requestDetailStatesDisagree(req)
		}
		return false
	}
	return requestDetailStatesDisagree(req)
}

func (r *runner) requestLivePoll(req *RequestDetail) bool {
	if req == nil || !req.Loaded || req.MetricsFailed {
		return false
	}
	row, ok := r.state.findRequestRow(req.RequestID)
	if !ok {
		return r.unlistedRequestNeedsPoll(req) || requestDetailNeedsLivePoll(req)
	}
	if requestDetailNeedsLivePoll(req) {
		return true
	}
	return !domain.IsRequestClosed(row.State) &&
		(req.metricsOverview == "" || row.queued != nil || (row.running != nil && row.running.ClaimID != ""))
}

func (r *runner) clearRequestSchedule(target string) {
	delete(r.metricsRetryCount, target)
	delete(r.metricsRetryAfter, target)
	delete(r.requestLiveAfter, target)
	delete(r.requestMetaAfter, target)
}

func (r *runner) requestMetaNeedsPoll(req *RequestDetail) bool {
	if req == nil || !req.Loaded || req.LoadError != "" || req.Request == nil {
		return false
	}
	state := req.Request.State
	r.state.syncRequestStateFromSnapshot(req.RequestID, &state)
	if !domain.IsRequestClosed(state) {
		return true
	}
	return state == "done" && req.DeliveryStage != domain.KanbanDeliveryStageDelivered
}

func (r *runner) refreshOpenRequestDiff(diff *RequestDiffDetail, manual bool) {
	if diff == nil || diff.RequestID == "" {
		return
	}
	scope := diff.Scope
	if scope == "" {
		if diff.CardID != "" {
			scope = "task"
		} else {
			scope = "local"
		}
	}
	act := Action{Kind: ActionFetchDetail, View: ViewRequestDiff, RequestID: diff.RequestID, CardID: diff.CardID, DiffScope: scope}
	target := actionTargetKey(act)
	if !manual && !diff.Loaded && r.detailInFlight && r.detailTarget == target {
		return
	}
	if manual || (!diff.Loaded && diff.LoadError == "") {
		r.startDetailFetch(pendingDetailAction{action: act, force: manual})
	}
}

func (r *runner) wantRequestMetricsRefresh(target string, req *RequestDetail, fpChanged bool, now time.Time) bool {
	if !req.Loaded || req.LoadError != "" || fpChanged {
		return true
	}
	if req.MetricsFailed {
		return r.metricsRetryCount[target] < maxAutoMetricsRetries && !now.Before(r.metricsRetryAfter[target])
	}
	if r.requestLivePoll(req) {
		if r.requestOverviewInvalidated(req) {
			return true
		}
		return !now.Before(r.requestLiveAfter[target])
	}
	return false
}

func (r *runner) isRequestMetaPollDue(target string, req *RequestDetail, now time.Time) bool {
	return r.requestMetaNeedsPoll(req) && !now.Before(r.requestMetaAfter[target])
}

func (r *runner) canFetchRequestMetricsOnly(req *RequestDetail, wantMetrics, childNeedsRetry, fpChanged bool) bool {
	return wantMetrics && !childNeedsRetry && !fpChanged && !req.MetricsFailed && req.Loaded && req.LoadError == "" && r.canRefreshRequestMetricsAlone(req)
}

func (r *runner) refreshOpenRequestDetail(req *RequestDetail, manual bool) {
	if req == nil {
		return
	}
	act := Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: req.RequestID}
	target := actionTargetKey(act)
	if manual {
		r.clearRequestSchedule(target)
		r.startDetailFetch(pendingDetailAction{action: act, force: true, includeMetrics: true})
		return
	}
	if r.state.Status != StatusFresh {
		return
	}
	fp := requestMaterialFingerprint(r.state.Snapshot, req.RequestID)
	fpChanged := r.detailFingerprint(target) != fp
	if fpChanged {
		r.clearRequestSchedule(target)
	}
	if !req.Loaded && r.detailInFlight && r.detailTarget == target && !fpChanged {
		return
	}
	now := time.Now()
	childNeedsRetry := requestChildNeedsRetry(req, fpChanged)
	livePoll := r.requestLivePoll(req)
	metaDue := r.isRequestMetaPollDue(target, req, now)
	wantMetrics := (childNeedsRetry || req.MetricsFailed || livePoll) && r.wantRequestMetricsRefresh(target, req, fpChanged, now)
	if !wantMetrics && !childNeedsRetry {
		if metaDue {
			r.startDetailFetch(pendingDetailAction{action: act, requestMetaOnly: true, includeRequestMeta: true})
		}
		return
	}
	r.startDetailFetch(pendingDetailAction{
		action: act, includeMetrics: wantMetrics, metricsOnly: r.canFetchRequestMetricsOnly(req, wantMetrics, childNeedsRetry, fpChanged),
		includeRequestMeta: metaDue,
		prevMetrics:        req.Metrics, prevMetricsFailed: req.MetricsFailed,
	})
}

func (r *runner) canRefreshRequestMetricsAlone(req *RequestDetail) bool {
	snap := r.state.Snapshot
	if _, visible := snap.findRequestRow(req.RequestID); visible {
		return true
	}
	// For an absent request, only an already-done request whose metrics agree
	// and whose overview context is unchanged may refresh metrics alone (e.g.
	// polling a closing coordinator turn). All other absent requests fetch
	// detail and metrics together so truncated-list transitions stay coherent.
	if req == nil || req.Request == nil || req.Metrics == nil {
		return false
	}
	if req.Request.State != "done" || req.Metrics.Flow.State != "done" {
		return false
	}
	key := requestLiveKey(snap, req.RequestID)
	return key != "" && req.metricsOverview == key
}

func requestMaterialFingerprint(snap OverviewSnapshot, requestID string) string {
	var b strings.Builder
	found := false
	for _, list := range [][]RequestRow{snap.ActiveRequests, snap.QueuedRequests, snap.DoneRequests} {
		for _, row := range list {
			if row.RequestID != requestID {
				continue
			}
			found = true
			tokVal := int64(-1)
			if row.TokensTotal != nil {
				tokVal = *row.TokensTotal
			}
			fmt.Fprintf(&b, "%s|%s|%s|%s|%d|%d|%d|%t|%d|%t|%t|%t|%d|%d|%t|%s|%s|%t",
				row.State, row.DisplayState, row.CurrentTask, row.AgentLabel,
				row.CardsTotal, row.CardsDone, row.ACPTurns,
				row.TokensKnown, tokVal, row.TokensIncomplete, row.TokensOverflow, row.DurationIncomplete,
				row.OpenQuestions, row.ActiveBlockers, row.ReviewActive,
				row.LatestReviewID, row.LatestReviewState, row.HasSummary,
			)
			if pa := row.PlanApproval; pa != nil && pa.Required {
				fmt.Fprintf(&b, "|plan:%q:%d:%q", pa.Status, pa.CurrentProposalVersion, pa.BlockID)
			}
			fmt.Fprintf(&b, "|%t|%d", row.ReviewRequired, row.CardVersionSum)
			row.appendOperationalKey(&b)
			break
		}
		if found {
			break
		}
	}
	if !found {
		b.WriteString("missing")
	}
	for _, a := range snap.Attention {
		if a.RequestID == requestID {
			fmt.Fprintf(&b, ";%s:%s:%s:%s", a.Key, a.BlockSource, a.BlockerKind, a.Since)
			if a.Review != nil {
				fmt.Fprintf(&b, ":%q:%q", a.Review.ID, a.Review.State)
			}
		}
	}
	return b.String()
}

func attentionMaterialFingerprint(snap OverviewSnapshot, item AttentionItem) string {
	for _, a := range snap.Attention {
		if a.Key != item.Key {
			continue
		}
		var revID, revState, revStop string
		if a.Review != nil {
			revID, revState, revStop = a.Review.ID, string(a.Review.State), a.Review.StopReason
		}
		var blkKind, blkOut, blkFail, blkStop, blkPhase string
		if a.Blocker != nil {
			blkKind = a.Blocker.Kind
			blkOut = derefString(a.Blocker.Outcome)
			blkFail = derefString(a.Blocker.FailureKind)
			blkStop = derefString(a.Blocker.StopReason)
			blkPhase = derefString(a.Blocker.TurnPhase)
		}
		return fmt.Sprintf("present|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s",
			a.Key, a.BlockSource, a.BlockerKind, a.Since,
			a.QuestionPreview, a.CardTitle,
			revID, revState, revStop,
			blkKind, blkOut, blkFail, blkStop, blkPhase,
		)
	}
	if !snap.hasProject(item.ProjectID) {
		return "project-missing"
	}
	return fmt.Sprintf("missing|%t", snap.AttentionUncertain)
}

func (r *runner) isStaleOverviewResult(res overviewResult) bool {
	if (res.epoch != 0 || r.overviewEpoch != 0) && res.epoch != r.overviewEpoch {
		return true
	}
	return res.closedMode != "" && res.closedMode != r.state.closedFilterParam()
}

func (r *runner) handleOverviewResult(res overviewResult) error {
	if r.isStaleOverviewResult(res) {
		if !r.fetchInFlight && r.pendingRefresh {
			r.startOverviewFetch()
		}
		return nil
	}
	r.fetchInFlight = false
	if r.overviewCancel != nil {
		r.overviewCancel()
		r.overviewCancel = nil
	}
	r.overviewInFlightClosed = ""
	wasFresh := r.state.Status == StatusFresh
	if res.err != nil {
		r.applyOverviewFailure(res.err)
	} else {
		r.state.ApplySnapshot(res.snap, nil)
		if id, ok := strings.CutPrefix(r.detailTarget, "req:"); ok && r.detailInFlight &&
			(!wasFresh || r.loadingRequestLive != requestLiveKey(res.snap, id)) {
			r.cancelDetailFetch()
		}
		if !wasFresh {
			for i := range r.state.Views {
				if req := r.state.Views[i].Request; req != nil {
					r.clearRequestSchedule("req:" + req.RequestID)
				}
			}
		}
		r.refreshOpenDetail(false)
	}
	if err := r.renderNow(); err != nil {
		return err
	}
	if r.pendingRefresh {
		r.startOverviewFetch()
	}
	return nil
}

func (r *runner) applyOverviewFailure(err error) {
	r.cancelFilesFetch()
	if r.detailInFlight && (strings.HasPrefix(r.detailTarget, "req:") || (err == ErrUnauthorized && strings.HasPrefix(r.detailTarget, "kanban:"))) {
		r.cancelDetailFetch()
	}
	r.state.ApplySnapshot(OverviewSnapshot{}, err)
}

func (r *runner) recordMetricsRetryResult(req *RequestDetail, fetchedMetrics bool) {
	if req == nil || !fetchedMetrics || req.LoadError != "" {
		return
	}
	target := "req:" + req.RequestID
	now := time.Now()
	if req.MetricsFailed {
		delete(r.requestLiveAfter, target)
		if r.metricsRetryCount == nil {
			r.metricsRetryCount = make(map[string]int)
		}
		if r.metricsRetryAfter == nil {
			r.metricsRetryAfter = make(map[string]time.Time)
		}
		cnt := r.metricsRetryCount[target] + 1
		r.metricsRetryCount[target] = cnt
		delay := r.metricsRetryDelay
		for i := 1; i < cnt; i++ {
			delay *= 3
		}
		r.metricsRetryAfter[target] = now.Add(delay)
		return
	}
	delete(r.metricsRetryCount, target)
	delete(r.metricsRetryAfter, target)
	if r.requestLivePoll(req) {
		if r.requestLiveAfter == nil {
			r.requestLiveAfter = make(map[string]time.Time)
		}
		next := now.Add(r.reportLiveInterval)
		r.requestLiveAfter[target] = r.nextRequestQueueRefresh(req, now, next)
	} else {
		delete(r.requestLiveAfter, target)
	}
}

func (r *runner) nextRequestQueueRefresh(req *RequestDetail, now, next time.Time) time.Time {
	row, ok := r.state.findRequestRow(req.RequestID)
	if !ok {
		if q := req.confirmedUnlistedQueue(r.state); q != nil {
			return earlierQueueRefresh(req, *q, now, next)
		}
		if detail, current := req.confirmedUnlistedInProgress(r.state); current && detail.review == nil {
			for _, q := range req.Metrics.Live.Queued {
				next = earlierQueueRefresh(req, q, now, next)
			}
		}
		return next
	}
	if !req.hasCurrentLive(r.state, row) {
		return next
	}
	for _, q := range confirmedRequestQueues(row, req.Metrics.Live) {
		next = earlierQueueRefresh(req, q, now, next)
	}
	return next
}

func earlierQueueRefresh(req *RequestDetail, q store.LiveQueuedItem, now, next time.Time) time.Time {
	if retry, ok := requestRetryDeadline(req, q); ok && retry.After(now) && retry.Before(next) {
		return retry
	}
	return next
}

func pruneMap[V any](m map[string]V, keep string) map[string]V {
	next := make(map[string]V, 1)
	if keep != "" {
		if v, ok := m[keep]; ok {
			next[keep] = v
		}
	}
	return next
}

func (r *runner) needsTrackingPrune() bool {
	sizes := []int{
		len(r.detailFingerprints),
		len(r.metricsRetryCount),
		len(r.metricsRetryAfter),
		len(r.requestLiveAfter),
		len(r.requestMetaAfter),
		len(r.filesNextAt),
	}
	for _, n := range sizes {
		if n > maxRunnerTrackEntries {
			return true
		}
	}
	return false
}

func (r *runner) pruneTrackingMaps(keepTarget string) {
	if !r.needsTrackingPrune() {
		return
	}
	r.detailFingerprints = pruneMap(r.detailFingerprints, keepTarget)
	r.metricsRetryCount = pruneMap(r.metricsRetryCount, keepTarget)
	r.metricsRetryAfter = pruneMap(r.metricsRetryAfter, keepTarget)
	r.requestLiveAfter = pruneMap(r.requestLiveAfter, keepTarget)
	r.requestMetaAfter = pruneMap(r.requestMetaAfter, keepTarget)
	r.filesNextAt = pruneMap(r.filesNextAt, r.filesTarget)
}

func (r *runner) handleDetailResult(det detailResult) error {
	if det.seq != r.detailSeq {
		return nil
	}
	r.detailInFlight = false
	if r.detailCancel != nil {
		r.detailCancel()
		r.detailCancel = nil
	}
	r.applyDetailResultPayload(det)
	r.pruneTrackingMaps(r.detailTarget)
	if err := r.renderNow(); err != nil {
		return err
	}
	if r.detailPending != nil {
		next := *r.detailPending
		r.detailPending = nil
		r.startDetailFetch(next)
	}
	return nil
}

func (r *runner) applyDetailResultPayload(det detailResult) {
	if det.attention != nil {
		if det.attention.LoadError == "" {
			r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		}
		r.state.ApplyAttentionDetail(*det.attention)
	}
	if det.request != nil {
		r.applyRequestDetailResult(det)
	}
	if det.requestMetricsOnly {
		r.applyRequestMetricsOnlyResult(det)
	}
	if det.requestMetaOnly {
		r.applyRequestMetaOnlyResult(det)
	}
	if det.requestDiff != nil {
		r.state.ApplyRequestDiff(*det.requestDiff)
	}
	if det.kanbanTasks != nil {
		r.applyKanbanTasksDetailResult(det.kanbanTasks)
	}
	if det.request != nil || det.requestMetricsOnly || det.requestMetaOnly {
		r.maybeStartRequestFilesFetch(false)
	}
}

func (r *runner) scheduleNextRequestMeta(target string) {
	if r.requestMetaAfter == nil {
		r.requestMetaAfter = make(map[string]time.Time)
	}
	r.requestMetaAfter[target] = time.Now().Add(r.reportLiveInterval)
}

func (r *runner) requestMetaRequiresFullRefresh(requestID string, fresh *domain.Request) bool {
	if fresh == nil {
		return false
	}
	for i := range r.state.Views {
		frame := &r.state.Views[i]
		if frame.Kind != ViewRequest || frame.Request == nil || frame.Request.RequestID != requestID || frame.Request.Request == nil {
			continue
		}
		if frame.Request.Request.State != fresh.State {
			return true
		}
	}
	return false
}

func (r *runner) enqueueFullRequestRefresh(requestID string) {
	next := pendingDetailAction{
		action:         Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: requestID},
		force:          true,
		includeMetrics: true,
	}
	if r.detailPending != nil {
		next = mergePendingDetailAction(*r.detailPending, next)
	}
	r.detailPending = &next
}

func (r *runner) applyRequestDetailResult(det detailResult) {
	if det.fetchedMetrics && r.state.Status == StatusFresh {
		det.request.metricsOverview = r.loadingRequestLive
	}
	if det.request.LoadError == "" {
		r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		r.scheduleNextRequestMeta(r.detailTarget)
	} else if det.fetchedMetrics {
		// A child-only failure must keep the existing metrics retry schedule.
		delete(r.detailFingerprints, r.detailTarget)
	}
	r.recordMetricsRetryResult(det.request, det.fetchedMetrics)
	r.state.ApplyRequestDetail(*det.request)
}

func (r *runner) applyRequestMetaOnlyResult(det detailResult) {
	r.scheduleNextRequestMeta(r.detailTarget)
	if det.requestMetaErr || det.requestMeta == nil {
		r.state.MarkRequestMetaRefreshError(det.requestID)
		return
	}
	if r.requestMetaRequiresFullRefresh(det.requestID, det.requestMeta) {
		// State transition (especially closure) must reload cards/reviews/decisions
		// together instead of mixing a closed Request with pre-closure child lists.
		r.enqueueFullRequestRefresh(det.requestID)
		return
	}
	if r.state.ApplyRequestDetailMeta(det.requestID, det.requestMeta) {
		delete(r.filesNextAt, det.requestID)
	}
}

func (r *runner) applyRequestMetricsOnlyResult(det detailResult) {
	r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
	overview := ""
	if r.state.Status == StatusFresh {
		overview = r.loadingRequestLive
	}
	if det.fetchedRequestMeta {
		r.scheduleNextRequestMeta(r.detailTarget)
		if !det.requestMetaErr && det.requestMeta != nil && r.requestMetaRequiresFullRefresh(det.requestID, det.requestMeta) {
			// Do not promote or cache a mixed done snapshot; reload Request and children together.
			r.enqueueFullRequestRefresh(det.requestID)
			return
		}
		if !det.requestMetaErr && det.requestMeta != nil && r.state.ApplyRequestDetailMeta(det.requestID, det.requestMeta) {
			delete(r.filesNextAt, det.requestID)
		}
	}
	if updated := r.state.ApplyRequestDetailMetrics(det.requestID, det.requestMetrics, det.requestMetricsFailed,
		det.requestMetricsStart, overview); updated != nil {
		dCopy := *updated
		dCopy.Metrics = cloneMetricsReport(updated.Metrics)
		r.client.storeDoneRequestDetail(dCopy)
		r.recordMetricsRetryResult(updated, true)
	}
	if det.fetchedRequestMeta && det.requestMetaErr {
		r.state.MarkRequestMetaRefreshError(det.requestID)
	}
}

func (r *runner) handleKeyEvent(k Key) (quit bool, err error) {
	_, h := r.screen.Size()
	prevView := r.state.CurrentView().Kind
	prevClosed := r.state.closedFilterParam()
	action := r.state.HandleKey(k, h)
	switch action.Kind {
	case ActionQuit:
		return true, nil
	case ActionRefresh:
		r.startOverviewFetch()
		r.refreshOpenDetail(true)
	case ActionFetchDetail:
		if prevClosed != r.state.closedFilterParam() {
			r.startOverviewFetch()
		}
		r.dispatchFetchDetailAction(action)
	case ActionLoadWriteTarget:
		r.startWriteLoad(action.WriteOpSeq, action.WriteLoadGen)
	case ActionSubmitWrite:
		r.startWriteSubmit(action.WriteOpSeq)
	case ActionCheckWriteReceipt:
		r.startWriteReceiptCheck(action.WriteOpSeq)
	default:
		cur := r.state.CurrentView()
		if cur.Kind != ViewRequest {
			r.cancelFilesFetch()
		}
		if cur.Kind == ViewMain && prevView != ViewMain {
			r.cancelDetailFetch()
		} else if prevView == ViewHelp {
			r.refreshOpenDetail(false)
		}
	}
	return false, r.renderNow()
}

func (r *runner) dispatchFetchDetailAction(action Action) {
	if action.View != ViewRequest {
		r.cancelFilesFetch()
	}
	if action.View == ViewRequest {
		r.clearRequestSchedule(actionTargetKey(action))
	}
	r.startDetailFetch(pendingDetailAction{
		action:         action,
		force:          action.View == ViewAttention || action.View == ViewKanbanTasks,
		includeMetrics: action.View != ViewKanbanTasks,
	})
}
