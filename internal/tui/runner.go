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
	fetchedReviews       bool
	fetchedQuestions     bool
	fetchedCards         bool
	fetchedTask          bool
	fetchedTransitions   bool
	fetchedAgents        bool
	fetchedHistory       bool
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
	report               *RequestReportDetail
	cardCompare          *CardCompareDetail
	cardHistory          *CardHistoryDetail
	agentCompare         *AgentCompareDetail
	acceptance           *RequestAcceptanceDetail
	kanbanTasks          *KanbanTasksUpdate
	flow                 *FlowUpdate
	mergeTrain           *MergeTrainUpdate
}

type pendingDetailAction struct {
	action                     Action
	force                      bool
	includeMetrics             bool
	includeReviews             bool
	includeQuestions           bool
	includeCards               bool
	includeTask                bool
	includeTransitions         bool
	includeAgents              bool
	includeHistory             bool
	metricsOnly                bool
	requestMetaOnly            bool
	includeRequestMeta         bool
	prevAgents                 *store.AgentMetricsReport
	prevAgentsError            string
	prevAgentsStale            bool
	prevMetrics                *store.RequestMetricsReport
	prevMetricsFailed          bool
	prevMetricsError           string
	prevMetricsCardsError      string
	prevMetricsAcceptanceError string
	prevMetricsAgentsError     string
	prevMetricsStale           bool
	prevReviews                *store.RequestReviewsMetricsReport
	prevReviewsError           string
	prevReviewsStale           bool
	prevQuestions              []ReportQuestionMark
	prevQuestionsLoaded        bool
	prevQuestionsError         string
	prevQuestionsStale         bool
	prevQuestionsClipped       bool
	prevQuestionsAsOf          string
	prevProtocolVersion        string
	prevRequestCompletedAt     string
	prevRequestLoaded          bool
	prevRequestError           string
	prevRequestStale           bool
	prevCardTitles             map[string]string
	prevCards                  map[string]domain.RequestCard
	prevCardsLoaded            bool
	prevCardsError             string
	prevCardsStale             bool
	prevCardsClipped           bool
	prevCardReopens            map[string]CardReopenInfo
	prevTaskMetrics            *store.CardMetricsReport
	prevTaskError              string
	prevTaskStale              bool
	prevTransitions            []domain.CardTransition
	prevTransitionsLoaded      bool
	prevTransitionsError       string
	prevTransitionsStale       bool
	prevTransitionsClipped     bool
	prevTransitionsCapped      bool
	prevDecisions              []domain.RequestDecision
	prevDecisionsLoaded        bool
	prevDecisionsError         string
	prevDecisionsStale         bool
	prevDecisionsClipped       bool
	prevLatestReview           *domain.RequestReview
	prevLatestReviewLoaded     bool
	prevLatestReviewError      string
	prevLatestReviewStale      bool
	prevLatestReviewClipped    bool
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

	detailSeq                   uint64
	detailInFlight              bool
	detailTarget                string
	loadingFingerprint          string
	loadingRequestLive          string
	detailCancel                context.CancelFunc
	detailPending               *pendingDetailAction
	detailFingerprints          map[string]string
	metricsRetryCount           map[string]int
	metricsRetryAfter           map[string]time.Time
	requestLiveAfter            map[string]time.Time
	requestMetaAfter            map[string]time.Time
	reportMetricsErrCount       map[string]int
	reportMetricsErrAfter       map[string]time.Time
	reportReviewsErrCount       map[string]int
	reportReviewsErrAfter       map[string]time.Time
	reportQuestionsErrCount     map[string]int
	reportQuestionsErrAfter     map[string]time.Time
	reportLiveAfter             map[string]time.Time
	cardCompareMetricsErrCount  map[string]int
	cardCompareMetricsErrAfter  map[string]time.Time
	cardCompareCardsErrCount    map[string]int
	cardCompareCardsErrAfter    map[string]time.Time
	cardCompareLiveAfter        map[string]time.Time
	cardHistoryTaskErrCount     map[string]int
	cardHistoryTaskErrAfter     map[string]time.Time
	cardHistoryTransErrCount    map[string]int
	cardHistoryTransErrAfter    map[string]time.Time
	cardHistoryLiveAfter        map[string]time.Time
	agentCompareAgentsErrCount  map[string]int
	agentCompareAgentsErrAfter  map[string]time.Time
	agentCompareMetricsErrCount map[string]int
	agentCompareMetricsErrAfter map[string]time.Time
	agentCompareReviewsErrCount map[string]int
	agentCompareReviewsErrAfter map[string]time.Time
	agentCompareLiveAfter       map[string]time.Time
	acceptanceMetricsErrCount   map[string]int
	acceptanceMetricsErrAfter   map[string]time.Time
	acceptanceReviewsErrCount   map[string]int
	acceptanceReviewsErrAfter   map[string]time.Time
	acceptanceHistoryErrCount   map[string]int
	acceptanceHistoryErrAfter   map[string]time.Time
	acceptanceLiveAfter         map[string]time.Time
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
		ctx:                         runCtx,
		client:                      client,
		screen:                      screen,
		state:                       st,
		overviewCh:                  make(chan overviewResult, 2),
		detailCh:                    make(chan detailResult, 4),
		filesCh:                     make(chan requestFilesResult, 2),
		writeCh:                     make(chan writeEvent, 4),
		wakeCh:                      make(chan struct{}, 1),
		authErrCh:                   make(chan struct{}, 1),
		metricsRetryDelay:           retryDelay,
		reportLiveInterval:          reportLiveInterval,
		filesRefreshInterval:        filesRefreshInterval,
		filesNextAt:                 make(map[string]time.Time),
		detailFingerprints:          make(map[string]string),
		metricsRetryCount:           make(map[string]int),
		metricsRetryAfter:           make(map[string]time.Time),
		requestLiveAfter:            make(map[string]time.Time),
		requestMetaAfter:            make(map[string]time.Time),
		reportMetricsErrCount:       make(map[string]int),
		reportMetricsErrAfter:       make(map[string]time.Time),
		reportReviewsErrCount:       make(map[string]int),
		reportReviewsErrAfter:       make(map[string]time.Time),
		reportQuestionsErrCount:     make(map[string]int),
		reportQuestionsErrAfter:     make(map[string]time.Time),
		reportLiveAfter:             make(map[string]time.Time),
		cardCompareMetricsErrCount:  make(map[string]int),
		cardCompareMetricsErrAfter:  make(map[string]time.Time),
		cardCompareCardsErrCount:    make(map[string]int),
		cardCompareCardsErrAfter:    make(map[string]time.Time),
		cardCompareLiveAfter:        make(map[string]time.Time),
		cardHistoryTaskErrCount:     make(map[string]int),
		cardHistoryTaskErrAfter:     make(map[string]time.Time),
		cardHistoryTransErrCount:    make(map[string]int),
		cardHistoryTransErrAfter:    make(map[string]time.Time),
		cardHistoryLiveAfter:        make(map[string]time.Time),
		agentCompareAgentsErrCount:  make(map[string]int),
		agentCompareAgentsErrAfter:  make(map[string]time.Time),
		agentCompareMetricsErrCount: make(map[string]int),
		agentCompareMetricsErrAfter: make(map[string]time.Time),
		agentCompareReviewsErrCount: make(map[string]int),
		agentCompareReviewsErrAfter: make(map[string]time.Time),
		agentCompareLiveAfter:       make(map[string]time.Time),
		acceptanceMetricsErrCount:   make(map[string]int),
		acceptanceMetricsErrAfter:   make(map[string]time.Time),
		acceptanceReviewsErrCount:   make(map[string]int),
		acceptanceReviewsErrAfter:   make(map[string]time.Time),
		acceptanceHistoryErrCount:   make(map[string]int),
		acceptanceHistoryErrAfter:   make(map[string]time.Time),
		acceptanceLiveAfter:         make(map[string]time.Time),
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
	case ViewFlow:
		if action.FlowParams != nil {
			return flowParamsKey(*action.FlowParams)
		}
		return "flow:" + action.ProjectID
	case ViewMergeTrain:
		if action.MergeTrainParams != nil {
			return mergeTrainParamsKey(*action.MergeTrainParams)
		}
		return "mt:" + action.ProjectID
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
		return "diff:" + action.RequestID + ":" + action.DiffScope
	case ViewRequestReport:
		return "report:" + action.RequestID
	case ViewCardCompare:
		return "cardcmp:" + action.RequestID
	case ViewCardHistory:
		if action.CardID != "" {
			return "cardhist:" + action.RequestID + ":" + action.CardID
		}
	case ViewAgentCompare:
		return "agentcmp:" + action.RequestID
	case ViewRequestAcceptance:
		return "acceptance:" + action.RequestID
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
	case ViewFlow, ViewMergeTrain:
		if !r.state.Snapshot.FetchedAt.IsZero() {
			return r.state.Snapshot.FetchedAt.UTC().Format(time.RFC3339Nano)
		}
		return r.state.Snapshot.ServerAsOf
	case ViewAttention:
		if action.Attention != nil {
			return attentionMaterialFingerprint(r.state.Snapshot, *action.Attention)
		}
	case ViewRequest, ViewRequestReport, ViewCardCompare, ViewCardHistory, ViewAgentCompare, ViewRequestAcceptance:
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
	next.includeReviews = next.includeReviews || prev.includeReviews
	next.includeQuestions = next.includeQuestions || prev.includeQuestions
	next.includeCards = next.includeCards || prev.includeCards
	next.includeTask = next.includeTask || prev.includeTask
	next.includeTransitions = next.includeTransitions || prev.includeTransitions
	next.includeAgents = next.includeAgents || prev.includeAgents
	next.includeHistory = next.includeHistory || prev.includeHistory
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
	case ViewFlow:
		r.launchFlowFetch(detCtx, seq, next)
	case ViewMergeTrain:
		r.launchMergeTrainFetch(detCtx, seq, next)
	case ViewAttention:
		r.launchAttentionFetch(detCtx, seq, next)
	case ViewRequest:
		r.launchRequestDetailFetch(detCtx, seq, next)
	case ViewRequestDiff:
		r.launchRequestDiffFetch(detCtx, seq, next)
	case ViewRequestReport:
		r.launchRequestReportFetch(detCtx, seq, next)
	case ViewCardCompare:
		r.launchCardCompareFetch(detCtx, seq, next)
	case ViewCardHistory:
		r.launchCardHistoryFetch(detCtx, seq, next)
	case ViewAgentCompare:
		r.launchAgentCompareFetch(detCtx, seq, next)
	case ViewRequestAcceptance:
		r.launchRequestAcceptanceFetch(detCtx, seq, next)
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

func (r *runner) launchRequestReportFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	reqID := next.action.RequestID
	pName, goal := r.reportContextForRequest(reqID)
	opts := FetchRequestReportOptions{
		Force:                      next.force,
		IncludeMetrics:             next.includeMetrics,
		IncludeReviews:             next.includeReviews,
		IncludeQuestions:           next.includeQuestions,
		PrevMetrics:                cloneMetricsReport(next.prevMetrics),
		PrevMetricsError:           next.prevMetricsError,
		PrevMetricsCardsError:      next.prevMetricsCardsError,
		PrevMetricsAcceptanceError: next.prevMetricsAcceptanceError,
		PrevMetricsAgentsError:     next.prevMetricsAgentsError,
		PrevMetricsStale:           next.prevMetricsStale,
		PrevReviews:                cloneReviewsReport(next.prevReviews),
		PrevReviewsError:           next.prevReviewsError,
		PrevReviewsStale:           next.prevReviewsStale,
		PrevQuestions:              cloneQuestionMarks(next.prevQuestions),
		PrevQuestionsLoaded:        next.prevQuestionsLoaded,
		PrevQuestionsError:         next.prevQuestionsError,
		PrevQuestionsStale:         next.prevQuestionsStale,
		PrevQuestionsClipped:       next.prevQuestionsClipped,
		PrevQuestionsAsOf:          next.prevQuestionsAsOf,
	}
	go func() {
		det := r.client.FetchRequestReportWithOptions(detCtx, reqID, pName, goal, opts)
		select {
		case r.detailCh <- detailResult{
			seq:              seq,
			fetchedMetrics:   opts.IncludeMetrics,
			fetchedReviews:   opts.IncludeReviews,
			fetchedQuestions: opts.IncludeQuestions,
			report:           &det,
		}:
		case <-detCtx.Done():
		}
	}()
}

func (r *runner) launchCardCompareFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	reqID := next.action.RequestID
	pName, goal := r.reportContextForRequest(reqID)
	opts := FetchCardCompareOptions{
		Force:                 next.force,
		IncludeMetrics:        next.includeMetrics,
		IncludeCards:          next.includeCards,
		PrevMetrics:           cloneMetricsReport(next.prevMetrics),
		PrevMetricsError:      next.prevMetricsError,
		PrevMetricsCardsError: next.prevMetricsCardsError,
		PrevMetricsStale:      next.prevMetricsStale,
		PrevCardTitles:        cloneCardTitles(next.prevCardTitles),
		PrevCardsLoaded:       next.prevCardsLoaded,
		PrevCardsError:        next.prevCardsError,
		PrevCardsStale:        next.prevCardsStale,
		PrevCardsClipped:      next.prevCardsClipped,
	}
	go func() {
		det := r.client.FetchCardCompareWithOptions(detCtx, reqID, pName, goal, opts)
		select {
		case r.detailCh <- detailResult{
			seq:            seq,
			fetchedMetrics: opts.IncludeMetrics,
			fetchedCards:   opts.IncludeCards,
			cardCompare:    &det,
		}:
		case <-detCtx.Done():
		}
	}()
}

func (r *runner) launchRequestAcceptanceFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	reqID := next.action.RequestID
	pName, goal := r.reportContextForRequest(reqID)
	reqState := ""
	if row, ok := r.state.findRequestRow(reqID); ok && row.State != "" {
		reqState = row.State
	}
	prevProto, prevCompletedAt, prevReqLoaded := next.prevProtocolVersion, next.prevRequestCompletedAt, next.prevRequestLoaded
	if !prevReqLoaded && !next.force {
		prevProto, prevCompletedAt, prevReqLoaded = r.state.seededRequestMetaFromStack(reqID)
	}
	opts := FetchRequestAcceptanceOptions{
		Force:                      next.force,
		IncludeMetrics:             next.includeMetrics,
		IncludeReviews:             next.includeReviews,
		IncludeHistory:             next.includeHistory,
		RequestState:               reqState,
		PrevProtocolVersion:        prevProto,
		PrevRequestCompletedAt:     prevCompletedAt,
		PrevRequestLoaded:          prevReqLoaded,
		PrevRequestError:           next.prevRequestError,
		PrevRequestStale:           next.prevRequestStale,
		PrevMetrics:                cloneMetricsReport(next.prevMetrics),
		PrevMetricsError:           next.prevMetricsError,
		PrevMetricsCardsError:      next.prevMetricsCardsError,
		PrevMetricsAcceptanceError: next.prevMetricsAcceptanceError,
		PrevMetricsAgentsError:     next.prevMetricsAgentsError,
		PrevMetricsStale:           next.prevMetricsStale,
		PrevReviews:                cloneReviewsReport(next.prevReviews),
		PrevReviewsError:           next.prevReviewsError,
		PrevReviewsStale:           next.prevReviewsStale,
		PrevCardTitles:             cloneCardTitles(next.prevCardTitles),
		PrevCards:                  cloneRequestCardsMap(next.prevCards),
		PrevCardsLoaded:            next.prevCardsLoaded,
		PrevCardsError:             next.prevCardsError,
		PrevCardsStale:             next.prevCardsStale,
		PrevCardsClipped:           next.prevCardsClipped,
		PrevCardReopens:            cloneCardReopens(next.prevCardReopens),
		PrevTransitionsLoaded:      next.prevTransitionsLoaded,
		PrevTransitionsError:       next.prevTransitionsError,
		PrevTransitionsStale:       next.prevTransitionsStale,
		PrevTransitionsClipped:     next.prevTransitionsClipped,
		PrevTransitionsCapped:      next.prevTransitionsCapped,
		PrevDecisions:              cloneDecisions(next.prevDecisions),
		PrevDecisionsLoaded:        next.prevDecisionsLoaded,
		PrevDecisionsError:         next.prevDecisionsError,
		PrevDecisionsStale:         next.prevDecisionsStale,
		PrevDecisionsClipped:       next.prevDecisionsClipped,
		PrevLatestReview:           cloneRequestReview(next.prevLatestReview),
		PrevLatestReviewLoaded:     next.prevLatestReviewLoaded,
		PrevLatestReviewError:      next.prevLatestReviewError,
		PrevLatestReviewStale:      next.prevLatestReviewStale,
		PrevLatestReviewClipped:    next.prevLatestReviewClipped,
	}
	go func() {
		det := r.client.FetchRequestAcceptanceWithOptions(detCtx, reqID, pName, goal, opts)
		select {
		case r.detailCh <- detailResult{
			seq:            seq,
			fetchedMetrics: opts.IncludeMetrics,
			fetchedReviews: opts.IncludeReviews,
			fetchedHistory: opts.IncludeHistory,
			acceptance:     &det,
		}:
		case <-detCtx.Done():
		}
	}()
}

func (r *runner) launchAgentCompareFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	reqID := next.action.RequestID
	pName, goal := r.reportContextForRequest(reqID)
	opts := FetchAgentCompareOptions{
		Force:            next.force,
		IncludeAgents:    next.includeAgents,
		IncludeMetrics:   next.includeMetrics,
		IncludeReviews:   next.includeReviews,
		PrevAgents:       cloneAgentMetricsReport(next.prevAgents),
		PrevAgentsError:  next.prevAgentsError,
		PrevAgentsStale:  next.prevAgentsStale,
		PrevMetrics:      cloneMetricsReport(next.prevMetrics),
		PrevMetricsError: next.prevMetricsError,
		PrevMetricsStale: next.prevMetricsStale,
		PrevReviews:      cloneReviewsReport(next.prevReviews),
		PrevReviewsError: next.prevReviewsError,
		PrevReviewsStale: next.prevReviewsStale,
	}
	go func() {
		det := r.client.FetchAgentCompareWithOptions(detCtx, reqID, pName, goal, opts)
		select {
		case r.detailCh <- detailResult{
			seq:            seq,
			fetchedAgents:  opts.IncludeAgents,
			fetchedMetrics: opts.IncludeMetrics,
			fetchedReviews: opts.IncludeReviews,
			agentCompare:   &det,
		}:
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

func (r *runner) launchCardHistoryFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	reqID := next.action.RequestID
	cardID := next.action.CardID
	hc := r.cardHistoryContext(reqID, cardID)
	opts := FetchCardHistoryOptions{
		Force:                  next.force,
		IncludeTask:            next.includeTask,
		IncludeTransitions:     next.includeTransitions,
		RequestState:           hc.reqState,
		ExternalClosedAt:       hc.externalClosedAt,
		RequestRowMissing:      hc.requestRowMissing,
		CardTitle:              hc.cardTitle,
		CardTitles:             cloneCardTitles(hc.cardTitles),
		PrevTaskMetrics:        cloneCardMetricsReport(next.prevTaskMetrics),
		PrevTaskError:          next.prevTaskError,
		PrevTaskStale:          next.prevTaskStale,
		PrevTransitions:        cloneCardTransitions(next.prevTransitions),
		PrevTransitionsLoaded:  next.prevTransitionsLoaded,
		PrevTransitionsError:   next.prevTransitionsError,
		PrevTransitionsStale:   next.prevTransitionsStale,
		PrevTransitionsClipped: next.prevTransitionsClipped,
	}
	go func() {
		det := r.client.FetchCardHistoryWithOptions(detCtx, reqID, cardID, hc.projectName, hc.goal, opts)
		select {
		case r.detailCh <- detailResult{
			seq:                seq,
			fetchedTask:        opts.IncludeTask,
			fetchedTransitions: opts.IncludeTransitions,
			cardHistory:        &det,
		}:
		case <-detCtx.Done():
		}
	}()
}

type cardHistoryContextInfo struct {
	projectName       string
	goal              string
	cardTitle         string
	reqState          string
	externalClosedAt  string
	requestRowMissing bool
	cardTitles        map[string]string
}

func firstNonEmpty(cur, fallback string) string {
	if cur != "" {
		return cur
	}
	return fallback
}

func (r *runner) cardHistoryContext(requestID, cardID string) cardHistoryContextInfo {
	pName, goal := r.reportContextForRequest(requestID)
	info := cardHistoryContextInfo{projectName: pName, goal: goal}
	for i := len(r.state.Views) - 1; i >= 0; i-- {
		frame := r.state.Views[i]
		info.mergeFrame(frame, requestID, cardID)
	}
	row, ok := r.state.findRequestRow(requestID)
	info.requestRowMissing = !ok
	if row.State != "" && info.reqState != domain.RequestClosedExternal && info.reqState != domain.RequestPlanRejected {
		info.reqState = row.State
	}
	return info
}

func (info *cardHistoryContextInfo) mergeFrame(frame ViewFrame, requestID, cardID string) {
	if frame.Kind == ViewCardHistory && frame.CardHistory != nil &&
		frame.CardHistory.RequestID == requestID && frame.CardHistory.CardID == cardID {
		ch := frame.CardHistory
		info.cardTitle = firstNonEmpty(info.cardTitle, ch.CardTitle)
		info.projectName = firstNonEmpty(info.projectName, ch.ProjectName)
		info.goal = firstNonEmpty(info.goal, ch.RequestGoal)
		info.reqState = firstNonEmpty(info.reqState, ch.RequestState)
		info.externalClosedAt = firstNonEmpty(info.externalClosedAt, ch.ExternalClosedAt)
		if len(info.cardTitles) == 0 && len(ch.CardTitles) > 0 {
			info.cardTitles = ch.CardTitles
		}
		return
	}
	if frame.Kind == ViewCardCompare && frame.CardCompare != nil && frame.CardCompare.RequestID == requestID {
		cc := frame.CardCompare
		if len(info.cardTitles) == 0 && len(cc.CardTitles) > 0 {
			info.cardTitles = cc.CardTitles
		}
		if cc.CardTitles != nil {
			info.cardTitle = firstNonEmpty(info.cardTitle, cc.CardTitles[cardID])
		}
		if cc.hasUsableMetrics() {
			info.reqState = firstNonEmpty(info.reqState, cc.Metrics.Flow.State)
			info.externalClosedAt = firstNonEmpty(info.externalClosedAt, derefString(cc.Metrics.Flow.ExternalClosedAt))
		}
	}
	if frame.Kind == ViewRequest && frame.Request != nil && frame.Request.RequestID == requestID {
		info.mergeRequestClosure(frame.Request.Request)
	}
	if info.externalClosedAt != "" && info.reqState != domain.RequestPlanRejected {
		info.reqState = domain.RequestClosedExternal
	}
}

func (info *cardHistoryContextInfo) mergeRequestClosure(req *domain.Request) {
	if req == nil {
		return
	}
	if req.ExternalClosure != nil {
		info.externalClosedAt = firstNonEmpty(info.externalClosedAt, req.ExternalClosure.ClosedAt)
	}
	if req.State == domain.RequestPlanRejected && req.PlanApproval != nil && req.PlanApproval.RejectedAt != "" {
		info.externalClosedAt = firstNonEmpty(info.externalClosedAt, req.PlanApproval.RejectedAt)
		info.reqState = domain.RequestPlanRejected
	}
}

func (r *runner) reportContextForRequest(requestID string) (projectName, goal string) {
	cur := r.state.CurrentView()
	switch {
	case cur.Kind == ViewRequestReport && cur.Report != nil && cur.Report.RequestID == requestID:
		projectName = cur.Report.ProjectName
		goal = cur.Report.RequestGoal
	case cur.Kind == ViewCardCompare && cur.CardCompare != nil && cur.CardCompare.RequestID == requestID:
		projectName = cur.CardCompare.ProjectName
		goal = cur.CardCompare.RequestGoal
	case cur.Kind == ViewAgentCompare && cur.AgentCompare != nil && cur.AgentCompare.RequestID == requestID:
		projectName = cur.AgentCompare.ProjectName
		goal = cur.AgentCompare.RequestGoal
	case cur.Kind == ViewRequestAcceptance && cur.Acceptance != nil && cur.Acceptance.RequestID == requestID:
		projectName = cur.Acceptance.ProjectName
		goal = cur.Acceptance.RequestGoal
	}
	if row, ok := r.state.findRequestRow(requestID); ok {
		if projectName == "" {
			projectName = row.ProjectName
		}
		if goal == "" {
			goal = row.Goal
		}
	}
	if projectName == "" {
		projectName = r.state.findProjectNameByRequest(requestID)
	}
	return projectName, goal
}

func (r *runner) refreshOpenDetail(manual bool) {
	cur := r.state.CurrentView()
	switch cur.Kind {
	case ViewKanbanTasks:
		r.cancelFilesFetch()
		r.refreshOpenKanbanTasks(cur.KanbanTasks, manual)
	case ViewFlow:
		r.cancelFilesFetch()
		r.refreshOpenFlow(cur, manual)
	case ViewMergeTrain:
		r.cancelFilesFetch()
		r.refreshOpenMergeTrain(cur, manual)
	case ViewAttention:
		r.cancelFilesFetch()
		r.refreshOpenAttentionDetail(cur.Attention, manual)
	case ViewRequest:
		r.refreshOpenRequestDetail(cur.Request, manual)
		r.maybeStartRequestFilesFetch(manual)
	case ViewRequestDiff:
		r.cancelFilesFetch()
		r.refreshOpenRequestDiff(cur.RequestDiff, manual)
	case ViewRequestReport:
		r.cancelFilesFetch()
		r.refreshOpenRequestReport(cur.Report, manual)
	case ViewCardCompare:
		r.cancelFilesFetch()
		r.refreshOpenCardCompare(cur.CardCompare, manual)
	case ViewCardHistory:
		r.cancelFilesFetch()
		r.refreshOpenCardHistory(cur.CardHistory, manual)
	case ViewAgentCompare:
		r.cancelFilesFetch()
		r.refreshOpenAgentCompare(cur.AgentCompare, manual)
	case ViewRequestAcceptance:
		r.cancelFilesFetch()
		r.refreshOpenRequestAcceptance(cur.Acceptance, manual)
	case ViewHelp:
		r.cancelFilesFetch()
		r.refreshHelpOverlayDetail()
	default:
		r.cancelFilesFetch()
		if r.detailInFlight {
			r.cancelDetailFetch()
		}
	}
}

func (r *runner) refreshHelpOverlayDetail() {
	if !r.detailInFlight {
		return
	}
	if f := r.state.underlyingFlowState(); f != nil && r.detailTarget == f.ActiveQuery {
		return
	}
	if mt := r.state.underlyingMergeTrainState(); mt != nil && r.detailTarget == mt.ActiveQuery {
		return
	}
	r.cancelDetailFetch()
}

func (r *runner) refreshOpenFlow(cur *ViewFrame, manual bool) {
	if cur.Flow == nil || cur.Flow.ProjectID == "" {
		return
	}
	if manual {
		act := cur.Flow.prepareManualRefresh(cur)
		r.startDetailFetch(pendingDetailAction{action: act, force: true})
		return
	}
	// Suspend background polling while stale or pinned to paginated drill-down
	// so overview polls never overwrite stale notices or issue unpinned cursors.
	// Keep displayed SnapshotID intact while summary refresh is in flight.
	if cur.Flow.Stale || cur.Flow.Mode != FlowModeSummary || r.state.Status != StatusFresh {
		return
	}
	cur.Flow.Loading = true
	cur.Flow.ActiveQuery = cur.Flow.queryKey()
	r.startDetailFetch(pendingDetailAction{action: cur.Flow.fetchAction(), force: false})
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
	if domain.IsRequestClosed(req.Request.State) {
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
		scope = "local"
	}
	act := Action{Kind: ActionFetchDetail, View: ViewRequestDiff, RequestID: diff.RequestID, DiffScope: scope}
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

func metricsNeedsLivePoll(rep *RequestReportDetail) bool {
	return rep != nil && rep.Metrics != nil && rep.MetricsError == "" &&
		(!domain.IsRequestClosed(rep.Metrics.Flow.State) || rep.finalMetricsPending())
}

func reviewsNeedsLivePoll(rep *RequestReportDetail) bool {
	return rep != nil && rep.Reviews != nil && rep.ReviewsError == "" &&
		(!domain.IsRequestClosed(rep.Reviews.RequestState) || rep.finalReviewsPending())
}

// questionsNeedLivePoll reports whether the question history has to be read
// again. Decisions can only be asked or answered while the request is not
// done. While a done request still settles, its stats request snapshot keeps
// moving, so the questions follow it in the same read and never lag a tick
// behind the summary. Once the report has settled they are re-read only until
// they are bound to the same snapshot as stats request.
func questionsNeedLivePoll(rep *RequestReportDetail) bool {
	if rep == nil || !rep.QuestionsLoaded || rep.QuestionsError != "" {
		return false
	}
	if rep.Metrics != nil {
		return !domain.IsRequestClosed(rep.Metrics.Flow.State) || rep.finalMetricsPending() || rep.QuestionsAsOf != rep.Metrics.Window.AsOf
	}
	return rep.Reviews != nil && (!domain.IsRequestClosed(rep.Reviews.RequestState) || rep.finalReviewsPending())
}

func (r *runner) clearReportSchedule(target string) {
	delete(r.reportMetricsErrCount, target)
	delete(r.reportMetricsErrAfter, target)
	delete(r.reportReviewsErrCount, target)
	delete(r.reportReviewsErrAfter, target)
	delete(r.reportQuestionsErrCount, target)
	delete(r.reportQuestionsErrAfter, target)
	delete(r.reportLiveAfter, target)
}

func (r *runner) wantReportSectionRefresh(target string, loaded, fpChanged, hasErr, livePoll, liveDue bool, errCount map[string]int, errAfter map[string]time.Time, now time.Time) bool {
	if !loaded || fpChanged {
		return true
	}
	if hasErr {
		return errCount[target] < maxAutoMetricsRetries && !now.Before(errAfter[target])
	}
	return livePoll && liveDue
}

func (r *runner) refreshOpenRequestReport(rep *RequestReportDetail, manual bool) {
	if rep == nil {
		return
	}
	act := Action{Kind: ActionFetchDetail, View: ViewRequestReport, RequestID: rep.RequestID}
	target := actionTargetKey(act)
	if manual {
		r.clearReportSchedule(target)
		r.startDetailFetch(pendingDetailAction{
			action:           act,
			force:            true,
			includeMetrics:   true,
			includeReviews:   true,
			includeQuestions: true,
		})
		return
	}
	fp := requestMaterialFingerprint(r.state.Snapshot, rep.RequestID)
	fpChanged := r.detailFingerprint(target) != fp
	if fpChanged {
		r.clearReportSchedule(target)
	}
	if !rep.Loaded && r.detailInFlight && r.detailTarget == target && !fpChanged {
		return
	}
	now := time.Now()
	liveDue := !now.Before(r.reportLiveAfter[target])
	wantMetrics := r.wantReportSectionRefresh(
		target, rep.Loaded, fpChanged,
		rep.Metrics == nil || rep.MetricsError != "",
		metricsNeedsLivePoll(rep), liveDue,
		r.reportMetricsErrCount, r.reportMetricsErrAfter, now,
	)
	wantReviews := r.wantReportSectionRefresh(
		target, rep.Loaded, fpChanged,
		rep.Reviews == nil || rep.ReviewsError != "",
		reviewsNeedsLivePoll(rep), liveDue,
		r.reportReviewsErrCount, r.reportReviewsErrAfter, now,
	)
	// Questions explain the decision wait of stats request and follow the same
	// live cadence while the request is unfinished, but keep their own error
	// budget so a failing endpoint never rides on another section's retries.
	wantQuestions := r.wantReportSectionRefresh(
		target, rep.Loaded, fpChanged,
		!rep.QuestionsLoaded || rep.QuestionsError != "",
		questionsNeedLivePoll(rep), liveDue,
		r.reportQuestionsErrCount, r.reportQuestionsErrAfter, now,
	)
	if !wantMetrics && !wantReviews && !wantQuestions {
		return
	}
	r.startDetailFetch(pendingDetailAction{
		action:                     act,
		includeMetrics:             wantMetrics,
		includeReviews:             wantReviews,
		includeQuestions:           wantQuestions,
		prevMetrics:                rep.Metrics,
		prevMetricsError:           rep.MetricsError,
		prevMetricsCardsError:      rep.MetricsCardsError,
		prevMetricsAcceptanceError: rep.MetricsAcceptanceError,
		prevMetricsAgentsError:     rep.MetricsAgentsError,
		prevMetricsStale:           rep.MetricsStale,
		prevReviews:                rep.Reviews,
		prevReviewsError:           rep.ReviewsError,
		prevReviewsStale:           rep.ReviewsStale,
		prevQuestions:              rep.Questions,
		prevQuestionsLoaded:        rep.QuestionsLoaded,
		prevQuestionsError:         rep.QuestionsError,
		prevQuestionsStale:         rep.QuestionsStale,
		prevQuestionsClipped:       rep.QuestionsClipped,
		prevQuestionsAsOf:          rep.QuestionsAsOf,
	})
}

func cardCompareMetricsNeedsLivePoll(cc *CardCompareDetail) bool {
	return cc != nil && cc.hasUsableMetrics() && cc.MetricsError == "" &&
		(!domain.IsRequestClosed(cc.Metrics.Flow.State) || cc.finalMetricsPending())
}

func (r *runner) clearCardCompareSchedule(target string) {
	delete(r.cardCompareMetricsErrCount, target)
	delete(r.cardCompareMetricsErrAfter, target)
	delete(r.cardCompareCardsErrCount, target)
	delete(r.cardCompareCardsErrAfter, target)
	delete(r.cardCompareLiveAfter, target)
}

func (r *runner) refreshOpenCardCompare(cc *CardCompareDetail, manual bool) {
	if cc == nil {
		return
	}
	act := Action{Kind: ActionFetchDetail, View: ViewCardCompare, RequestID: cc.RequestID}
	target := actionTargetKey(act)
	if manual {
		r.clearCardCompareSchedule(target)
		r.startDetailFetch(pendingDetailAction{
			action:         act,
			force:          true,
			includeMetrics: true,
			includeCards:   true,
		})
		return
	}
	fp := requestMaterialFingerprint(r.state.Snapshot, cc.RequestID)
	fpChanged := r.detailFingerprint(target) != fp
	if fpChanged {
		r.clearCardCompareSchedule(target)
	}
	if !cc.Loaded && r.detailInFlight && r.detailTarget == target && !fpChanged {
		return
	}
	now := time.Now()
	liveDue := !now.Before(r.cardCompareLiveAfter[target])
	wantMetrics := r.wantReportSectionRefresh(
		target, cc.Loaded, fpChanged,
		!cc.hasUsableMetrics() || cc.MetricsError != "",
		cardCompareMetricsNeedsLivePoll(cc), liveDue,
		r.cardCompareMetricsErrCount, r.cardCompareMetricsErrAfter, now,
	)
	wantCards := r.wantReportSectionRefresh(
		target, cc.Loaded, fpChanged,
		!cc.CardsLoaded || cc.CardsError != "",
		false, false,
		r.cardCompareCardsErrCount, r.cardCompareCardsErrAfter, now,
	)
	if !wantMetrics && !wantCards {
		return
	}
	r.startDetailFetch(pendingDetailAction{
		action:                act,
		includeMetrics:        wantMetrics,
		includeCards:          wantCards,
		prevMetrics:           cc.Metrics,
		prevMetricsError:      cc.MetricsError,
		prevMetricsCardsError: cc.MetricsCardsError,
		prevMetricsStale:      cc.MetricsStale,
		prevCardTitles:        cc.CardTitles,
		prevCardsLoaded:       cc.CardsLoaded,
		prevCardsError:        cc.CardsError,
		prevCardsStale:        cc.CardsStale,
		prevCardsClipped:      cc.CardsClipped,
	})
}

func cardHistoryTaskNeedsLivePoll(ch *CardHistoryDetail) bool {
	if ch == nil || ch.TaskMetrics == nil || ch.TaskError != "" || ch.TaskStale {
		return false
	}
	if ch.RequestError != "" || ch.finalMetricsPending() ||
		(!domain.IsRequestClosed(ch.RequestState) && ch.TaskMetrics.Flow.State != "done") {
		return true
	}
	return ch.TransitionsLoaded && !ch.TransitionsStale && ch.TransitionsError == "" && cardHistorySnapshotsDisagree(ch)
}

func cardHistoryTransitionsNeedsLivePoll(ch *CardHistoryDetail) bool {
	if ch == nil || !ch.TransitionsLoaded || ch.TransitionsError != "" || ch.TransitionsStale {
		return false
	}
	if ch.TaskMetrics != nil && !ch.TaskStale && ch.TaskError == "" {
		return (!domain.IsRequestClosed(ch.RequestState) && ch.TaskMetrics.Flow.State != "done") ||
			ch.finalMetricsPending() || cardHistorySnapshotsDisagree(ch)
	}
	if !ch.TransitionsClipped && len(ch.Transitions) > 0 && ch.Transitions[len(ch.Transitions)-1].To == "done" {
		return false
	}
	return !domain.IsRequestClosed(ch.RequestState)
}

func (r *runner) clearCardHistorySchedule(target string) {
	delete(r.cardHistoryTaskErrCount, target)
	delete(r.cardHistoryTaskErrAfter, target)
	delete(r.cardHistoryTransErrCount, target)
	delete(r.cardHistoryTransErrAfter, target)
	delete(r.cardHistoryLiveAfter, target)
}

func (r *runner) refreshOpenCardHistory(ch *CardHistoryDetail, manual bool) {
	if ch == nil || ch.RequestID == "" || ch.CardID == "" {
		return
	}
	act := Action{Kind: ActionFetchDetail, View: ViewCardHistory, RequestID: ch.RequestID, CardID: ch.CardID}
	target := actionTargetKey(act)
	if manual {
		r.clearCardHistorySchedule(target)
		r.startDetailFetch(pendingDetailAction{
			action:             act,
			force:              true,
			includeTask:        true,
			includeTransitions: true,
		})
		return
	}
	fp := requestMaterialFingerprint(r.state.Snapshot, ch.RequestID)
	fpChanged := r.detailFingerprint(target) != fp
	if fpChanged {
		r.clearCardHistorySchedule(target)
	}
	if !ch.Loaded && r.detailInFlight && r.detailTarget == target && !fpChanged {
		return
	}
	now := time.Now()
	liveDue := !now.Before(r.cardHistoryLiveAfter[target])
	wantTask := r.wantReportSectionRefresh(
		target, ch.Loaded, fpChanged,
		ch.TaskMetrics == nil || ch.TaskError != "",
		cardHistoryTaskNeedsLivePoll(ch), liveDue,
		r.cardHistoryTaskErrCount, r.cardHistoryTaskErrAfter, now,
	)
	wantTransitions := r.wantReportSectionRefresh(
		target, ch.Loaded, fpChanged,
		!ch.TransitionsLoaded || ch.TransitionsError != "",
		cardHistoryTransitionsNeedsLivePoll(ch), liveDue,
		r.cardHistoryTransErrCount, r.cardHistoryTransErrAfter, now,
	)
	if !wantTask && !wantTransitions {
		return
	}
	r.startDetailFetch(pendingDetailAction{
		action:                 act,
		includeTask:            wantTask,
		includeTransitions:     wantTransitions,
		prevTaskMetrics:        ch.TaskMetrics,
		prevTaskError:          ch.TaskError,
		prevTaskStale:          ch.TaskStale,
		prevTransitions:        ch.Transitions,
		prevTransitionsLoaded:  ch.TransitionsLoaded,
		prevTransitionsError:   ch.TransitionsError,
		prevTransitionsStale:   ch.TransitionsStale,
		prevTransitionsClipped: ch.TransitionsClipped,
	})
}

func agentCompareAgentsNeedsLivePoll(ac *AgentCompareDetail) bool {
	if !ac.hasFreshAgents() {
		return false
	}
	if ac.Agents.Totals.Effort.OpenTurns > 0 ||
		ac.Agents.Totals.Reliability.OpenTurns > 0 ||
		hasAgentGroupOpenTurns(ac.Agents.Groups) {
		return true
	}
	if agentCompareSnapshotsDisagree(ac) {
		return true
	}
	return !ac.effectiveDoneForAgents()
}

func agentCompareMetricsNeedsLivePoll(ac *AgentCompareDetail) bool {
	if !ac.hasFreshMetrics() {
		return false
	}
	return !domain.IsRequestClosed(ac.Metrics.Flow.State) || ac.finalMetricsPending() || agentCompareSnapshotsDisagree(ac)
}

func agentCompareReviewsNeedsLivePoll(ac *AgentCompareDetail) bool {
	if !ac.hasFreshReviews() {
		return false
	}
	return !domain.IsRequestClosed(ac.Reviews.RequestState) || ac.finalReviewsPending()
}

func (r *runner) clearAgentCompareSchedule(target string) {
	delete(r.agentCompareAgentsErrCount, target)
	delete(r.agentCompareAgentsErrAfter, target)
	delete(r.agentCompareMetricsErrCount, target)
	delete(r.agentCompareMetricsErrAfter, target)
	delete(r.agentCompareReviewsErrCount, target)
	delete(r.agentCompareReviewsErrAfter, target)
	delete(r.agentCompareLiveAfter, target)
}

func (r *runner) refreshOpenAgentCompare(ac *AgentCompareDetail, manual bool) {
	if ac == nil || ac.RequestID == "" {
		return
	}
	act := Action{Kind: ActionFetchDetail, View: ViewAgentCompare, RequestID: ac.RequestID}
	target := actionTargetKey(act)
	if manual {
		r.clearAgentCompareSchedule(target)
		r.startDetailFetch(pendingDetailAction{
			action:         act,
			force:          true,
			includeAgents:  true,
			includeMetrics: true,
			includeReviews: true,
		})
		return
	}
	fp := requestMaterialFingerprint(r.state.Snapshot, ac.RequestID)
	fpChanged := r.detailFingerprint(target) != fp
	if fpChanged {
		r.clearAgentCompareSchedule(target)
	}
	if !ac.Loaded && r.detailInFlight && r.detailTarget == target && !fpChanged {
		return
	}
	now := time.Now()
	liveDue := !now.Before(r.agentCompareLiveAfter[target])
	wantAgents := r.wantReportSectionRefresh(
		target, ac.Loaded, fpChanged,
		ac.Agents == nil || ac.AgentsError != "",
		agentCompareAgentsNeedsLivePoll(ac), liveDue,
		r.agentCompareAgentsErrCount, r.agentCompareAgentsErrAfter, now,
	)
	wantMetrics := r.wantReportSectionRefresh(
		target, ac.Loaded, fpChanged,
		ac.Metrics == nil || ac.MetricsError != "",
		agentCompareMetricsNeedsLivePoll(ac), liveDue,
		r.agentCompareMetricsErrCount, r.agentCompareMetricsErrAfter, now,
	)
	wantReviews := r.wantReportSectionRefresh(
		target, ac.Loaded, fpChanged,
		ac.Reviews == nil || ac.ReviewsError != "",
		agentCompareReviewsNeedsLivePoll(ac), liveDue,
		r.agentCompareReviewsErrCount, r.agentCompareReviewsErrAfter, now,
	)
	if !wantAgents && !wantMetrics && !wantReviews {
		return
	}
	r.startDetailFetch(pendingDetailAction{
		action:           act,
		includeAgents:    wantAgents,
		includeMetrics:   wantMetrics,
		includeReviews:   wantReviews,
		prevAgents:       ac.Agents,
		prevAgentsError:  ac.AgentsError,
		prevAgentsStale:  ac.AgentsStale,
		prevMetrics:      ac.Metrics,
		prevMetricsError: ac.MetricsError,
		prevMetricsStale: ac.MetricsStale,
		prevReviews:      ac.Reviews,
		prevReviewsError: ac.ReviewsError,
		prevReviewsStale: ac.ReviewsStale,
	})
}

func acceptanceMetricsNeedsLivePoll(acc *RequestAcceptanceDetail) bool {
	if !acc.hasFreshMetrics() {
		return false
	}
	return !domain.IsRequestClosed(acc.Metrics.Flow.State) || acc.finalMetricsPending() || acceptanceSnapshotsDisagree(acc)
}

func acceptanceReviewsNeedsLivePoll(acc *RequestAcceptanceDetail) bool {
	if !acc.hasFreshReviews() {
		return false
	}
	return !domain.IsRequestClosed(acc.Reviews.RequestState) || acc.finalReviewsPending() || acceptanceSnapshotsDisagree(acc)
}

func (r *runner) clearAcceptanceSchedule(target string) {
	delete(r.acceptanceMetricsErrCount, target)
	delete(r.acceptanceMetricsErrAfter, target)
	delete(r.acceptanceReviewsErrCount, target)
	delete(r.acceptanceReviewsErrAfter, target)
	delete(r.acceptanceHistoryErrCount, target)
	delete(r.acceptanceHistoryErrAfter, target)
	delete(r.acceptanceLiveAfter, target)
}

func pendingAcceptanceAction(act Action, acc *RequestAcceptanceDetail, force, wantMetrics, wantReviews, wantHistory bool) pendingDetailAction {
	return pendingDetailAction{
		action:                     act,
		force:                      force,
		includeMetrics:             wantMetrics,
		includeReviews:             wantReviews,
		includeHistory:             wantHistory,
		prevMetrics:                acc.Metrics,
		prevMetricsError:           acc.MetricsError,
		prevMetricsCardsError:      acc.MetricsCardsError,
		prevMetricsAcceptanceError: acc.MetricsAcceptanceError,
		prevMetricsAgentsError:     acc.MetricsAgentsError,
		prevMetricsStale:           acc.MetricsStale,
		prevReviews:                acc.Reviews,
		prevReviewsError:           acc.ReviewsError,
		prevReviewsStale:           acc.ReviewsStale,
		prevProtocolVersion:        acc.ProtocolVersion,
		prevRequestCompletedAt:     acc.RequestCompletedAt,
		prevRequestLoaded:          acc.RequestLoaded,
		prevRequestError:           acc.RequestError,
		prevRequestStale:           acc.RequestStale,
		prevCardTitles:             acc.CardTitles,
		prevCards:                  acc.Cards,
		prevCardsLoaded:            acc.CardsLoaded,
		prevCardsError:             acc.CardsError,
		prevCardsStale:             acc.CardsStale,
		prevCardsClipped:           acc.CardsClipped,
		prevCardReopens:            acc.CardReopens,
		prevTransitionsLoaded:      acc.TransitionsLoaded,
		prevTransitionsError:       acc.TransitionsError,
		prevTransitionsStale:       acc.TransitionsStale,
		prevTransitionsClipped:     acc.TransitionsClipped,
		prevTransitionsCapped:      acc.TransitionsCapped,
		prevDecisions:              acc.Decisions,
		prevDecisionsLoaded:        acc.DecisionsLoaded,
		prevDecisionsError:         acc.DecisionsError,
		prevDecisionsStale:         acc.DecisionsStale,
		prevDecisionsClipped:       acc.DecisionsClipped,
		prevLatestReview:           acc.LatestReview,
		prevLatestReviewLoaded:     acc.LatestReviewLoaded,
		prevLatestReviewError:      acc.LatestReviewError,
		prevLatestReviewStale:      acc.LatestReviewStale,
		prevLatestReviewClipped:    acc.LatestReviewClipped,
	}
}

func (r *runner) wantAcceptanceHistoryRefresh(target string, acc *RequestAcceptanceDetail, fpChanged, wantMetrics bool, now time.Time) bool {
	switch {
	case !acc.Loaded || fpChanged:
		return true
	case !acc.hasUsableMetrics() || acc.MetricsStale:
		// Never poll dependent history against missing or stale metrics;
		// only refresh history once metrics retry runs and succeeds.
		return wantMetrics
	case acceptanceHistoryHasError(acc):
		// Enforce independent 3-attempt error cap + backoff even during live metrics polls.
		return r.acceptanceHistoryErrCount[target] < maxAutoMetricsRetries && !now.Before(r.acceptanceHistoryErrAfter[target])
	default:
		return wantMetrics
	}
}

func (r *runner) refreshOpenRequestAcceptance(acc *RequestAcceptanceDetail, manual bool) {
	if acc == nil || acc.RequestID == "" {
		return
	}
	act := Action{Kind: ActionFetchDetail, View: ViewRequestAcceptance, RequestID: acc.RequestID}
	target := actionTargetKey(act)
	if manual {
		r.clearAcceptanceSchedule(target)
		r.startDetailFetch(pendingAcceptanceAction(act, acc, true, true, true, true))
		return
	}
	fp := requestMaterialFingerprint(r.state.Snapshot, acc.RequestID)
	fpChanged := r.detailFingerprint(target) != fp
	if fpChanged {
		r.clearAcceptanceSchedule(target)
	}
	if !acc.Loaded && r.detailInFlight && r.detailTarget == target && !fpChanged {
		return
	}
	now := time.Now()
	liveDue := !now.Before(r.acceptanceLiveAfter[target])
	wantMetrics := r.wantReportSectionRefresh(
		target, acc.Loaded, fpChanged,
		!acc.hasUsableMetrics() || acc.MetricsError != "",
		acceptanceMetricsNeedsLivePoll(acc), liveDue,
		r.acceptanceMetricsErrCount, r.acceptanceMetricsErrAfter, now,
	)
	wantReviews := r.wantReportSectionRefresh(
		target, acc.Loaded, fpChanged,
		acc.Reviews == nil || acc.ReviewsError != "",
		acceptanceReviewsNeedsLivePoll(acc), liveDue,
		r.acceptanceReviewsErrCount, r.acceptanceReviewsErrAfter, now,
	)
	wantHistory := r.wantAcceptanceHistoryRefresh(target, acc, fpChanged, wantMetrics, now)
	if !wantMetrics && !wantReviews && !wantHistory {
		return
	}
	r.startDetailFetch(pendingAcceptanceAction(act, acc, false, wantMetrics, wantReviews, wantHistory))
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

func (r *runner) recordReportSectionErr(target string, hasErr bool, errCount map[string]int, errAfter map[string]time.Time, now time.Time) {
	if !hasErr {
		delete(errCount, target)
		delete(errAfter, target)
		return
	}
	cnt := errCount[target] + 1
	errCount[target] = cnt
	delay := r.metricsRetryDelay
	for i := 1; i < cnt; i++ {
		delay *= 3
	}
	errAfter[target] = now.Add(delay)
}

func (r *runner) recordReportRetryResult(rep *RequestReportDetail, fetchedMetrics, fetchedReviews, fetchedQuestions bool) {
	if rep == nil || (!fetchedMetrics && !fetchedReviews && !fetchedQuestions) {
		return
	}
	target := "report:" + rep.RequestID
	now := time.Now()
	if fetchedMetrics {
		r.recordReportSectionErr(target, rep.Metrics == nil || rep.MetricsError != "", r.reportMetricsErrCount, r.reportMetricsErrAfter, now)
	}
	if fetchedReviews {
		r.recordReportSectionErr(target, rep.Reviews == nil || rep.ReviewsError != "", r.reportReviewsErrCount, r.reportReviewsErrAfter, now)
	}
	if fetchedQuestions {
		r.recordReportSectionErr(target, !rep.QuestionsLoaded || rep.QuestionsError != "", r.reportQuestionsErrCount, r.reportQuestionsErrAfter, now)
	}
	r.updateReportLiveTimer(target, rep, fetchedMetrics, fetchedReviews, fetchedQuestions, now)
}

// updateReportLiveTimer schedules the next bounded live refresh of a report
// while any time-dependent section still changes, and stops it once all of
// them are settled.
func (r *runner) updateReportLiveTimer(target string, rep *RequestReportDetail, fetchedMetrics, fetchedReviews, fetchedQuestions bool, now time.Time) {
	liveFetched := (fetchedMetrics && metricsNeedsLivePoll(rep)) ||
		(fetchedReviews && reviewsNeedsLivePoll(rep)) ||
		(fetchedQuestions && questionsNeedLivePoll(rep))
	switch {
	case !metricsNeedsLivePoll(rep) && !reviewsNeedsLivePoll(rep) && !questionsNeedLivePoll(rep):
		delete(r.reportLiveAfter, target)
	case liveFetched || r.reportLiveAfter[target].IsZero():
		r.reportLiveAfter[target] = now.Add(r.reportLiveInterval)
	}
}

func (r *runner) recordCardCompareRetryResult(cc *CardCompareDetail, fetchedMetrics, fetchedCards bool) {
	if cc == nil || (!fetchedMetrics && !fetchedCards) {
		return
	}
	target := "cardcmp:" + cc.RequestID
	now := time.Now()
	if fetchedMetrics {
		r.recordReportSectionErr(target, !cc.hasUsableMetrics() || cc.MetricsError != "", r.cardCompareMetricsErrCount, r.cardCompareMetricsErrAfter, now)
	}
	if fetchedCards {
		r.recordReportSectionErr(target, !cc.CardsLoaded || cc.CardsError != "", r.cardCompareCardsErrCount, r.cardCompareCardsErrAfter, now)
	}
	livePoll := cardCompareMetricsNeedsLivePoll(cc)
	switch {
	case !livePoll:
		delete(r.cardCompareLiveAfter, target)
	case fetchedMetrics || r.cardCompareLiveAfter[target].IsZero():
		r.cardCompareLiveAfter[target] = now.Add(r.reportLiveInterval)
	}
}

func (r *runner) recordCardHistoryRetryResult(ch *CardHistoryDetail, fetchedTask, fetchedTransitions bool) {
	if ch == nil || (!fetchedTask && !fetchedTransitions) {
		return
	}
	target := "cardhist:" + ch.RequestID + ":" + ch.CardID
	now := time.Now()
	if fetchedTask {
		r.recordReportSectionErr(target, ch.TaskMetrics == nil || ch.TaskError != "", r.cardHistoryTaskErrCount, r.cardHistoryTaskErrAfter, now)
	}
	if fetchedTransitions {
		r.recordReportSectionErr(target, !ch.TransitionsLoaded || ch.TransitionsError != "", r.cardHistoryTransErrCount, r.cardHistoryTransErrAfter, now)
	}
	taskLive := cardHistoryTaskNeedsLivePoll(ch)
	transLive := cardHistoryTransitionsNeedsLivePoll(ch)
	liveFetched := (fetchedTask && taskLive) || (fetchedTransitions && transLive)
	switch {
	case !taskLive && !transLive:
		delete(r.cardHistoryLiveAfter, target)
	case liveFetched || r.cardHistoryLiveAfter[target].IsZero():
		r.cardHistoryLiveAfter[target] = now.Add(r.reportLiveInterval)
	}
}

func (r *runner) updateAgentCompareLiveTimer(target string, ac *AgentCompareDetail, fetchedAgents, fetchedMetrics, fetchedReviews bool, now time.Time) {
	agentsLive := agentCompareAgentsNeedsLivePoll(ac)
	metricsLive := agentCompareMetricsNeedsLivePoll(ac)
	reviewsLive := agentCompareReviewsNeedsLivePoll(ac)
	if !agentsLive && !metricsLive && !reviewsLive {
		delete(r.agentCompareLiveAfter, target)
		return
	}
	liveFetched := (fetchedAgents && agentsLive) || (fetchedMetrics && metricsLive) || (fetchedReviews && reviewsLive)
	if liveFetched || r.agentCompareLiveAfter[target].IsZero() {
		r.agentCompareLiveAfter[target] = now.Add(r.reportLiveInterval)
	}
}

func (r *runner) recordAgentCompareRetryResult(ac *AgentCompareDetail, fetchedAgents, fetchedMetrics, fetchedReviews bool) {
	if ac == nil || (!fetchedAgents && !fetchedMetrics && !fetchedReviews) {
		return
	}
	target := "agentcmp:" + ac.RequestID
	now := time.Now()
	if fetchedAgents {
		r.recordReportSectionErr(target, ac.Agents == nil || ac.AgentsError != "", r.agentCompareAgentsErrCount, r.agentCompareAgentsErrAfter, now)
	}
	if fetchedMetrics {
		r.recordReportSectionErr(target, ac.Metrics == nil || ac.MetricsError != "", r.agentCompareMetricsErrCount, r.agentCompareMetricsErrAfter, now)
	}
	if fetchedReviews {
		r.recordReportSectionErr(target, ac.Reviews == nil || ac.ReviewsError != "", r.agentCompareReviewsErrCount, r.agentCompareReviewsErrAfter, now)
	}
	r.updateAgentCompareLiveTimer(target, ac, fetchedAgents, fetchedMetrics, fetchedReviews, now)
}

func (r *runner) recordAcceptanceRetryResult(acc *RequestAcceptanceDetail, fetchedMetrics, fetchedReviews, fetchedHistory bool) {
	if acc == nil || (!fetchedMetrics && !fetchedReviews && !fetchedHistory) {
		return
	}
	target := "acceptance:" + acc.RequestID
	now := time.Now()
	if fetchedMetrics {
		r.recordReportSectionErr(target, !acc.hasUsableMetrics() || acc.MetricsError != "", r.acceptanceMetricsErrCount, r.acceptanceMetricsErrAfter, now)
	}
	if fetchedReviews {
		r.recordReportSectionErr(target, acc.Reviews == nil || acc.ReviewsError != "", r.acceptanceReviewsErrCount, r.acceptanceReviewsErrAfter, now)
	}
	if fetchedHistory && acc.hasUsableMetrics() {
		r.recordReportSectionErr(target, acceptanceHistoryHasError(acc), r.acceptanceHistoryErrCount, r.acceptanceHistoryErrAfter, now)
	}
	metricsLive := acceptanceMetricsNeedsLivePoll(acc)
	reviewsLive := acceptanceReviewsNeedsLivePoll(acc)
	liveFetched := (fetchedMetrics && metricsLive) || (fetchedReviews && reviewsLive)
	switch {
	case !metricsLive && !reviewsLive:
		delete(r.acceptanceLiveAfter, target)
	case liveFetched || r.acceptanceLiveAfter[target].IsZero():
		r.acceptanceLiveAfter[target] = now.Add(r.reportLiveInterval)
	}
}

func (r *runner) needsTrackingPrune() bool {
	sizes := []int{
		len(r.detailFingerprints),
		len(r.metricsRetryCount),
		len(r.metricsRetryAfter),
		len(r.requestLiveAfter),
		len(r.reportMetricsErrCount),
		len(r.reportReviewsErrCount),
		len(r.reportQuestionsErrCount),
		len(r.reportLiveAfter),
		len(r.cardCompareMetricsErrCount),
		len(r.cardCompareCardsErrCount),
		len(r.cardCompareLiveAfter),
		len(r.cardHistoryTaskErrCount),
		len(r.cardHistoryTransErrCount),
		len(r.cardHistoryLiveAfter),
		len(r.agentCompareAgentsErrCount),
		len(r.agentCompareMetricsErrCount),
		len(r.agentCompareReviewsErrCount),
		len(r.agentCompareLiveAfter),
		len(r.acceptanceMetricsErrCount),
		len(r.acceptanceReviewsErrCount),
		len(r.acceptanceHistoryErrCount),
		len(r.acceptanceLiveAfter),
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

func pruneMap[V any](m map[string]V, keep string) map[string]V {
	next := make(map[string]V, 1)
	if keep != "" {
		if v, ok := m[keep]; ok {
			next[keep] = v
		}
	}
	return next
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
	r.reportMetricsErrCount = pruneMap(r.reportMetricsErrCount, keepTarget)
	r.reportMetricsErrAfter = pruneMap(r.reportMetricsErrAfter, keepTarget)
	r.reportReviewsErrCount = pruneMap(r.reportReviewsErrCount, keepTarget)
	r.reportReviewsErrAfter = pruneMap(r.reportReviewsErrAfter, keepTarget)
	r.reportQuestionsErrCount = pruneMap(r.reportQuestionsErrCount, keepTarget)
	r.reportQuestionsErrAfter = pruneMap(r.reportQuestionsErrAfter, keepTarget)
	r.reportLiveAfter = pruneMap(r.reportLiveAfter, keepTarget)
	r.cardCompareMetricsErrCount = pruneMap(r.cardCompareMetricsErrCount, keepTarget)
	r.cardCompareMetricsErrAfter = pruneMap(r.cardCompareMetricsErrAfter, keepTarget)
	r.cardCompareCardsErrCount = pruneMap(r.cardCompareCardsErrCount, keepTarget)
	r.cardCompareCardsErrAfter = pruneMap(r.cardCompareCardsErrAfter, keepTarget)
	r.cardCompareLiveAfter = pruneMap(r.cardCompareLiveAfter, keepTarget)
	r.cardHistoryTaskErrCount = pruneMap(r.cardHistoryTaskErrCount, keepTarget)
	r.cardHistoryTaskErrAfter = pruneMap(r.cardHistoryTaskErrAfter, keepTarget)
	r.cardHistoryTransErrCount = pruneMap(r.cardHistoryTransErrCount, keepTarget)
	r.cardHistoryTransErrAfter = pruneMap(r.cardHistoryTransErrAfter, keepTarget)
	r.cardHistoryLiveAfter = pruneMap(r.cardHistoryLiveAfter, keepTarget)
	r.agentCompareAgentsErrCount = pruneMap(r.agentCompareAgentsErrCount, keepTarget)
	r.agentCompareAgentsErrAfter = pruneMap(r.agentCompareAgentsErrAfter, keepTarget)
	r.agentCompareMetricsErrCount = pruneMap(r.agentCompareMetricsErrCount, keepTarget)
	r.agentCompareMetricsErrAfter = pruneMap(r.agentCompareMetricsErrAfter, keepTarget)
	r.agentCompareReviewsErrCount = pruneMap(r.agentCompareReviewsErrCount, keepTarget)
	r.agentCompareReviewsErrAfter = pruneMap(r.agentCompareReviewsErrAfter, keepTarget)
	r.agentCompareLiveAfter = pruneMap(r.agentCompareLiveAfter, keepTarget)
	r.acceptanceMetricsErrCount = pruneMap(r.acceptanceMetricsErrCount, keepTarget)
	r.acceptanceMetricsErrAfter = pruneMap(r.acceptanceMetricsErrAfter, keepTarget)
	r.acceptanceReviewsErrCount = pruneMap(r.acceptanceReviewsErrCount, keepTarget)
	r.acceptanceReviewsErrAfter = pruneMap(r.acceptanceReviewsErrAfter, keepTarget)
	r.acceptanceHistoryErrCount = pruneMap(r.acceptanceHistoryErrCount, keepTarget)
	r.acceptanceHistoryErrAfter = pruneMap(r.acceptanceHistoryErrAfter, keepTarget)
	r.acceptanceLiveAfter = pruneMap(r.acceptanceLiveAfter, keepTarget)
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
	if det.report != nil {
		r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		r.recordReportRetryResult(det.report, det.fetchedMetrics, det.fetchedReviews, det.fetchedQuestions)
		r.state.ApplyRequestReport(*det.report)
	}
	if det.cardCompare != nil {
		r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		r.recordCardCompareRetryResult(det.cardCompare, det.fetchedMetrics, det.fetchedCards)
		r.state.ApplyCardCompare(*det.cardCompare)
	}
	if det.cardHistory != nil {
		r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		r.recordCardHistoryRetryResult(det.cardHistory, det.fetchedTask, det.fetchedTransitions)
		r.state.ApplyCardHistory(*det.cardHistory)
	}
	if det.agentCompare != nil {
		r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		r.recordAgentCompareRetryResult(det.agentCompare, det.fetchedAgents, det.fetchedMetrics, det.fetchedReviews)
		r.state.ApplyAgentCompare(*det.agentCompare)
	}
	if det.acceptance != nil {
		r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		r.recordAcceptanceRetryResult(det.acceptance, det.fetchedMetrics, det.fetchedReviews, det.fetchedHistory)
		r.state.ApplyRequestAcceptance(*det.acceptance)
	}
	if det.requestDiff != nil {
		r.state.ApplyRequestDiff(*det.requestDiff)
	}
	if det.kanbanTasks != nil {
		r.applyKanbanTasksDetailResult(det.kanbanTasks)
	}
	if det.flow != nil {
		if det.flow.Err == nil {
			r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		}
		r.state.ApplyFlow(*det.flow)
	}
	if det.mergeTrain != nil {
		if det.mergeTrain.Err == nil {
			r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		}
		r.state.ApplyMergeTrain(*det.mergeTrain)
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
	if domain.IsRequestClosed(fresh.State) {
		return true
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
	switch action.View {
	case ViewRequest:
		r.clearRequestSchedule(actionTargetKey(action))
	case ViewRequestReport:
		r.clearReportSchedule(actionTargetKey(action))
	case ViewCardCompare:
		r.clearCardCompareSchedule(actionTargetKey(action))
	case ViewCardHistory:
		r.clearCardHistorySchedule(actionTargetKey(action))
	case ViewAgentCompare:
		r.clearAgentCompareSchedule(actionTargetKey(action))
	case ViewRequestAcceptance:
		r.clearAcceptanceSchedule(actionTargetKey(action))
	}
	r.startDetailFetch(pendingDetailAction{
		action:             action,
		force:              action.View == ViewAttention || action.View == ViewKanbanTasks || action.View == ViewMergeTrain,
		includeMetrics:     action.View != ViewCardHistory && action.View != ViewKanbanTasks && action.View != ViewMergeTrain,
		includeReviews:     action.View == ViewRequestReport || action.View == ViewAgentCompare || action.View == ViewRequestAcceptance,
		includeQuestions:   action.View == ViewRequestReport,
		includeCards:       action.View == ViewCardCompare,
		includeTask:        action.View == ViewCardHistory,
		includeTransitions: action.View == ViewCardHistory,
		includeAgents:      action.View == ViewAgentCompare,
		includeHistory:     action.View == ViewRequestAcceptance,
	})
}
