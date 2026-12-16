package tui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/store"
)

const (
	maxAutoMetricsRetries = 3
	baseMetricsRetryDelay = 5 * time.Second
)

// RunConfig tunes refresh cadence for the interactive TUI loop.
type RunConfig struct {
	RefreshInterval   time.Duration
	MetricsRetryDelay time.Duration // optional override for tests; defaults to baseMetricsRetryDelay
}

type overviewResult struct {
	snap OverviewSnapshot
	err  error
}

type detailResult struct {
	seq            uint64
	fetchedMetrics bool
	attention      *AttentionDetail
	request        *RequestDetail
}

type pendingDetailAction struct {
	action            Action
	force             bool
	includeMetrics    bool
	prevMetrics       *store.RequestMetricsReport
	prevMetricsFailed bool
}

type runner struct {
	ctx               context.Context
	client            *Client
	screen            Screen
	state             *State
	overviewCh        chan overviewResult
	detailCh          chan detailResult
	wakeCh            chan struct{}
	authErrCh         chan struct{}
	fetchInFlight     bool
	pendingRefresh    bool
	metricsRetryDelay time.Duration

	detailSeq          uint64
	detailInFlight     bool
	detailTarget       string
	loadingFingerprint string
	detailCancel       context.CancelFunc
	detailPending      *pendingDetailAction
	detailFingerprints map[string]string
	metricsRetryCount  map[string]int
	metricsRetryAfter  map[string]time.Time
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
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	st := NewState(client.Endpoint())
	st.Secret = client.secret()
	r := &runner{
		ctx:                runCtx,
		client:             client,
		screen:             screen,
		state:              st,
		overviewCh:         make(chan overviewResult, 2),
		detailCh:           make(chan detailResult, 4),
		wakeCh:             make(chan struct{}, 1),
		authErrCh:          make(chan struct{}, 1),
		metricsRetryDelay:  retryDelay,
		detailFingerprints: make(map[string]string),
		metricsRetryCount:  make(map[string]int),
		metricsRetryAfter:  make(map[string]time.Time),
	}
	defer r.cancelDetailFetch()
	if err := r.renderNow(); err != nil {
		return err
	}
	r.startWatcher()
	r.startOverviewFetch()
	return r.eventLoop(keys, resize, cfg.RefreshInterval)
}

func (r *runner) eventLoop(keys <-chan Key, resize <-chan os.Signal, refreshInterval time.Duration) error {
	refreshTicker := time.NewTicker(refreshInterval)
	defer refreshTicker.Stop()
	clockTicker := time.NewTicker(time.Second)
	defer clockTicker.Stop()

	for {
		select {
		case <-r.ctx.Done():
			return nil
		case <-resize:
			if err := r.renderNow(); err != nil {
				return err
			}
		case <-clockTicker.C:
			if err := r.renderNow(); err != nil {
				return err
			}
		case <-refreshTicker.C:
			r.startOverviewFetch()
		case <-r.wakeCh:
			r.startOverviewFetch()
		case <-r.authErrCh:
			r.state.ApplySnapshot(OverviewSnapshot{}, ErrUnauthorized)
			if err := r.renderNow(); err != nil {
				return err
			}
		case res := <-r.overviewCh:
			if err := r.handleOverviewResult(res); err != nil {
				return err
			}
		case det := <-r.detailCh:
			if err := r.handleDetailResult(det); err != nil {
				return err
			}
		case k, ok := <-keys:
			if !ok {
				return nil
			}
			quit, err := r.handleKeyEvent(k)
			if err != nil || quit {
				return err
			}
		}
	}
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

func (r *runner) startOverviewFetch() {
	if r.fetchInFlight {
		r.pendingRefresh = true
		return
	}
	r.fetchInFlight = true
	r.pendingRefresh = false
	go func() {
		snap, err := r.client.FetchOverview(r.ctx)
		select {
		case r.overviewCh <- overviewResult{snap: snap, err: err}:
		case <-r.ctx.Done():
		}
	}()
}

func actionTargetKey(action Action) string {
	switch action.View {
	case ViewAttention:
		if action.Attention != nil {
			return "attn:" + action.Attention.Key
		}
	case ViewRequest:
		if action.RequestID != "" {
			return "req:" + action.RequestID
		}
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
			next.force = next.force || r.detailPending.force
			next.includeMetrics = next.includeMetrics || r.detailPending.includeMetrics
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
	detCtx, cancel := context.WithCancel(r.ctx)
	r.detailCancel = cancel

	switch action.View {
	case ViewAttention:
		item := *action.Attention
		go func() {
			var det AttentionDetail
			if next.includeMetrics {
				det = r.client.FetchAttentionDetail(detCtx, item)
			} else {
				det = r.client.FetchAttentionDetailAuto(detCtx, item)
			}
			select {
			case r.detailCh <- detailResult{seq: seq, attention: &det}:
			case <-detCtx.Done():
			}
		}()
	case ViewRequest:
		reqID := action.RequestID
		pName := r.state.findProjectNameByRequest(reqID)
		var prevCopy *store.RequestMetricsReport
		if next.prevMetrics != nil {
			m := *next.prevMetrics
			prevCopy = &m
		}
		opts := FetchRequestDetailOptions{
			Force:             next.force,
			IncludeMetrics:    next.includeMetrics,
			PrevMetrics:       prevCopy,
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
}

func (r *runner) refreshOpenDetail(manual bool) {
	cur := r.state.CurrentView()
	switch cur.Kind {
	case ViewAttention:
		r.refreshOpenAttentionDetail(cur.Attention, manual)
	case ViewRequest:
		r.refreshOpenRequestDetail(cur.Request, manual)
	default:
		if r.detailInFlight {
			r.cancelDetailFetch()
		}
	}
}

func questionNeedsAutoRefresh(att *AttentionDetail, fpChanged bool) bool {
	if fpChanged || !att.Loaded || att.LoadError != "" || att.RefreshError != "" || att.ScanningHistory || att.Decision == nil {
		return true
	}
	return att.Resolved && strings.TrimSpace(att.Decision.Choice) == ""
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
		if questionNeedsAutoRefresh(att, fpChanged) {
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

func (r *runner) wantRequestMetricsRefresh(target string, req *RequestDetail, fpChanged bool) bool {
	if !req.Loaded || req.LoadError != "" || fpChanged {
		return true
	}
	if !req.MetricsFailed && !req.finalMetricsPending() {
		return false
	}
	return r.metricsRetryCount[target] < maxAutoMetricsRetries && !time.Now().Before(r.metricsRetryAfter[target])
}

func (r *runner) refreshOpenRequestDetail(req *RequestDetail, manual bool) {
	if req == nil {
		return
	}
	act := Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: req.RequestID}
	target := actionTargetKey(act)
	if manual {
		delete(r.metricsRetryCount, target)
		delete(r.metricsRetryAfter, target)
		r.startDetailFetch(pendingDetailAction{action: act, force: true, includeMetrics: true})
		return
	}
	fp := requestMaterialFingerprint(r.state.Snapshot, req.RequestID)
	fpChanged := r.detailFingerprint(target) != fp
	if fpChanged {
		delete(r.metricsRetryCount, target)
		delete(r.metricsRetryAfter, target)
	}
	if !req.Loaded && r.detailInFlight && r.detailTarget == target && !fpChanged {
		return
	}
	childNeedsRetry := requestChildNeedsRetry(req, fpChanged)
	if !childNeedsRetry && !req.MetricsFailed && !req.finalMetricsPending() {
		// Cleanly loaded (including immutable done requests): skip unchanged auto ticks.
		return
	}
	wantMetrics := r.wantRequestMetricsRefresh(target, req, fpChanged)
	if !wantMetrics && !childNeedsRetry {
		// Metrics retry is backed off or exhausted and all bounded child endpoints are healthy.
		return
	}
	r.startDetailFetch(pendingDetailAction{
		action: act, includeMetrics: wantMetrics, prevMetrics: req.Metrics, prevMetricsFailed: req.MetricsFailed,
	})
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
			fmt.Fprintf(&b, "|%t|%d", row.ReviewRequired, row.CardVersionSum)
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

func (r *runner) handleOverviewResult(res overviewResult) error {
	r.fetchInFlight = false
	r.state.ApplySnapshot(res.snap, res.err)
	if res.err == nil {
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

func (r *runner) recordMetricsRetryResult(req *RequestDetail, fetchedMetrics bool) {
	if req == nil || !fetchedMetrics {
		return
	}
	target := "req:" + req.RequestID
	if !req.MetricsFailed && !req.finalMetricsPending() && req.Metrics != nil {
		delete(r.metricsRetryCount, target)
		delete(r.metricsRetryAfter, target)
		return
	}
	if req.LoadError == "" && (req.MetricsFailed || req.finalMetricsPending()) {
		cnt := r.metricsRetryCount[target] + 1
		r.metricsRetryCount[target] = cnt
		delay := r.metricsRetryDelay
		for i := 1; i < cnt; i++ {
			delay *= 3
		}
		r.metricsRetryAfter[target] = time.Now().Add(delay)
	}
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
	if det.attention != nil {
		if det.attention.LoadError == "" {
			r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		}
		r.state.ApplyAttentionDetail(*det.attention)
	}
	if det.request != nil {
		if det.request.LoadError == "" {
			r.detailFingerprints[r.detailTarget] = r.loadingFingerprint
		} else if det.fetchedMetrics {
			// A full read failed before metrics could be fetched. Retry even
			// on an unchanged overview. Child-only retries keep their backoff.
			delete(r.detailFingerprints, r.detailTarget)
		}
		r.recordMetricsRetryResult(det.request, det.fetchedMetrics)
		r.state.ApplyRequestDetail(*det.request)
	}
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

func (r *runner) handleKeyEvent(k Key) (quit bool, err error) {
	_, h := r.screen.Size()
	prevView := r.state.CurrentView().Kind
	action := r.state.HandleKey(k, h)
	switch action.Kind {
	case ActionQuit:
		return true, nil
	case ActionRefresh:
		r.startOverviewFetch()
		r.refreshOpenDetail(true)
	case ActionFetchDetail:
		r.startDetailFetch(pendingDetailAction{action: action, force: action.View == ViewAttention, includeMetrics: true})
	default:
		if r.state.CurrentView().Kind == ViewMain && prevView != ViewMain {
			r.cancelDetailFetch()
		}
	}
	return false, r.renderNow()
}
