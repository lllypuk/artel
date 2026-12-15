package tui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

// RunConfig tunes refresh cadence for the interactive TUI loop.
type RunConfig struct {
	RefreshInterval time.Duration
}

type overviewResult struct {
	snap OverviewSnapshot
	err  error
}

type detailResult struct {
	seq       uint64
	attention *AttentionDetail
	request   *RequestDetail
}

type pendingDetailAction struct {
	action Action
	force  bool
}

type runner struct {
	ctx            context.Context
	client         *Client
	screen         Screen
	state          *State
	overviewCh     chan overviewResult
	detailCh       chan detailResult
	wakeCh         chan struct{}
	authErrCh      chan struct{}
	fetchInFlight  bool
	pendingRefresh bool

	detailSeq          uint64
	detailInFlight     bool
	detailTarget       string
	detailCancel       context.CancelFunc
	detailPending      *pendingDetailAction
	detailFingerprints map[string]string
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
		detailFingerprints: make(map[string]string),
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

func (r *runner) startDetailFetch(action Action, force bool) {
	target := actionTargetKey(action)
	if target == "" {
		return
	}
	if r.detailInFlight && r.detailTarget == target {
		copyAct := action
		prevForce := r.detailPending != nil && r.detailPending.force
		r.detailPending = &pendingDetailAction{action: copyAct, force: force || prevForce}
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
	detCtx, cancel := context.WithCancel(r.ctx)
	r.detailCancel = cancel

	switch action.View {
	case ViewAttention:
		item := *action.Attention
		r.detailFingerprints[target] = attentionMaterialFingerprint(r.state.Snapshot, item)
		go func() {
			var det AttentionDetail
			if force {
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
		r.detailFingerprints[target] = requestMaterialFingerprint(r.state.Snapshot, reqID)
		go func() {
			var det RequestDetail
			if force {
				det = r.client.FetchRequestDetailForce(detCtx, reqID, pName)
			} else {
				det = r.client.FetchRequestDetail(detCtx, reqID, pName)
			}
			select {
			case r.detailCh <- detailResult{seq: seq, request: &det}:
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

func (r *runner) refreshOpenAttentionDetail(att *AttentionDetail, manual bool) {
	if att == nil {
		return
	}
	item := att.Item
	act := Action{Kind: ActionFetchDetail, View: ViewAttention, Attention: &item}
	if manual {
		r.startDetailFetch(act, true)
		return
	}
	target := actionTargetKey(act)
	fp := attentionMaterialFingerprint(r.state.Snapshot, item)
	if item.Kind == AttentionQuestion {
		needsRecovery := !att.Loaded || att.LoadError != "" || att.RefreshError != "" || att.ScanningHistory || att.Decision == nil
		needsAnswer := att.Resolved && (att.Decision == nil || strings.TrimSpace(att.Decision.Choice) == "")
		if !needsRecovery && !needsAnswer && r.detailFingerprints[target] == fp {
			return
		}
		r.startDetailFetch(act, false)
		return
	}
	needsRecovery := !att.Loaded || att.LoadError != "" || att.RefreshError != "" || att.ChannelFailed || att.ReviewFailed || att.ChannelTruncated
	if !needsRecovery && r.detailFingerprints[target] == fp {
		return
	}
	r.startDetailFetch(act, false)
}

func (r *runner) refreshOpenRequestDetail(req *RequestDetail, manual bool) {
	if req == nil {
		return
	}
	act := Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: req.RequestID}
	if manual {
		r.startDetailFetch(act, true)
		return
	}
	needsRecovery := !req.Loaded || req.LoadError != "" || req.RefreshError != "" ||
		req.MetricsFailed || req.CardsFailed || req.DecisionsFailed || req.ReviewsFailed || req.ChannelFailed
	if !needsRecovery && req.Request != nil && req.Request.State == "done" {
		// Immutable completed request details never re-scan history on automatic ticks.
		return
	}
	target := actionTargetKey(act)
	fp := requestMaterialFingerprint(r.state.Snapshot, req.RequestID)
	if !needsRecovery && r.detailFingerprints[target] == fp {
		return
	}
	r.startDetailFetch(act, false)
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
			fmt.Fprintf(&b, ";%s:%s:%s:%s:%t", a.Key, a.BlockSource, a.BlockerKind, a.Since, a.Stale)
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
		return fmt.Sprintf("present|%s|%s|%s|%s|%t|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s",
			a.Key, a.BlockSource, a.BlockerKind, a.Since, a.Stale,
			a.QuestionPreview, a.CardTitle,
			revID, revState, revStop,
			blkKind, blkOut, blkFail, blkStop, blkPhase,
		)
	}
	return fmt.Sprintf("missing|%t|%t", snap.AttentionUncertain, snap.FailedProjectIDs[item.ProjectID])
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
		r.state.ApplyAttentionDetail(*det.attention)
	}
	if det.request != nil {
		r.state.ApplyRequestDetail(*det.request)
	}
	if err := r.renderNow(); err != nil {
		return err
	}
	if r.detailPending != nil {
		next := *r.detailPending
		r.detailPending = nil
		r.startDetailFetch(next.action, next.force)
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
		r.startDetailFetch(action, action.View == ViewAttention)
	default:
		if r.state.CurrentView().Kind == ViewMain && prevView != ViewMain {
			r.cancelDetailFetch()
		}
	}
	return false, r.renderNow()
}
