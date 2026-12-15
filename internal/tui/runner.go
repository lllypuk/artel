package tui

import (
	"context"
	"os"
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

	detailSeq      uint64
	detailInFlight bool
	detailTarget   string
	detailCancel   context.CancelFunc
	detailPending  *Action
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
		ctx:        runCtx,
		client:     client,
		screen:     screen,
		state:      st,
		overviewCh: make(chan overviewResult, 2),
		detailCh:   make(chan detailResult, 4),
		wakeCh:     make(chan struct{}, 1),
		authErrCh:  make(chan struct{}, 1),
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

func (r *runner) startDetailFetch(action Action) {
	target := actionTargetKey(action)
	if target == "" {
		return
	}
	if r.detailInFlight && r.detailTarget == target {
		copyAct := action
		r.detailPending = &copyAct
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
		go func() {
			det := r.client.FetchAttentionDetail(detCtx, item)
			select {
			case r.detailCh <- detailResult{seq: seq, attention: &det}:
			case <-detCtx.Done():
			}
		}()
	case ViewRequest:
		reqID := action.RequestID
		pName := r.state.findProjectNameByRequest(reqID)
		go func() {
			det := r.client.FetchRequestDetail(detCtx, reqID, pName)
			select {
			case r.detailCh <- detailResult{seq: seq, request: &det}:
			case <-detCtx.Done():
			}
		}()
	}
}

func (r *runner) refreshOpenDetail() {
	cur := r.state.CurrentView()
	switch cur.Kind {
	case ViewAttention:
		if cur.Attention != nil {
			item := cur.Attention.Item
			r.startDetailFetch(Action{Kind: ActionFetchDetail, View: ViewAttention, Attention: &item})
		}
	case ViewRequest:
		if cur.Request != nil {
			r.startDetailFetch(Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: cur.Request.RequestID})
		}
	default:
		if r.detailInFlight {
			r.cancelDetailFetch()
		}
	}
}

func (r *runner) handleOverviewResult(res overviewResult) error {
	r.fetchInFlight = false
	r.state.ApplySnapshot(res.snap, res.err)
	if res.err == nil {
		r.refreshOpenDetail()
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
		r.refreshOpenDetail()
	case ActionFetchDetail:
		r.startDetailFetch(action)
	default:
		if r.state.CurrentView().Kind == ViewMain && prevView != ViewMain {
			r.cancelDetailFetch()
		}
	}
	return false, r.renderNow()
}
