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

	r := &runner{
		ctx:        runCtx,
		client:     client,
		screen:     screen,
		state:      NewState(client.Endpoint()),
		overviewCh: make(chan overviewResult, 2),
		detailCh:   make(chan detailResult, 4),
		wakeCh:     make(chan struct{}, 1),
		authErrCh:  make(chan struct{}, 1),
	}
	r.renderNow()
	r.startWatcher()
	r.startOverviewFetch()

	refreshTicker := time.NewTicker(cfg.RefreshInterval)
	defer refreshTicker.Stop()
	clockTicker := time.NewTicker(time.Second)
	defer clockTicker.Stop()

	for {
		select {
		case <-runCtx.Done():
			return nil
		case <-resize:
			r.renderNow()
		case <-clockTicker.C:
			r.renderNow()
		case <-refreshTicker.C:
			r.startOverviewFetch()
		case <-r.wakeCh:
			r.startOverviewFetch()
		case <-r.authErrCh:
			r.state.ApplySnapshot(OverviewSnapshot{}, ErrUnauthorized)
			r.renderNow()
		case res := <-r.overviewCh:
			r.handleOverviewResult(res)
		case det := <-r.detailCh:
			r.handleDetailResult(det)
		case k, ok := <-keys:
			if !ok || r.handleKeyEvent(k) {
				return nil
			}
		}
	}
}

func (r *runner) renderNow() {
	w, h := r.screen.Size()
	_ = r.screen.WriteFrame(Render(r.state, w, h, time.Now()))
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

func (r *runner) startDetailFetch(action Action) {
	switch action.View {
	case ViewAttention:
		if action.Attention == nil {
			return
		}
		item := *action.Attention
		go func() {
			det := r.client.FetchAttentionDetail(r.ctx, item)
			select {
			case r.detailCh <- detailResult{attention: &det}:
			case <-r.ctx.Done():
			}
		}()
	case ViewRequest:
		if action.RequestID == "" {
			return
		}
		reqID := action.RequestID
		pName := r.state.findProjectNameByRequest(reqID)
		go func() {
			det := r.client.FetchRequestDetail(r.ctx, reqID, pName)
			select {
			case r.detailCh <- detailResult{request: &det}:
			case <-r.ctx.Done():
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
	}
}

func (r *runner) handleOverviewResult(res overviewResult) {
	r.fetchInFlight = false
	r.state.ApplySnapshot(res.snap, res.err)
	if res.err == nil {
		r.refreshOpenDetail()
	}
	r.renderNow()
	if r.pendingRefresh {
		r.startOverviewFetch()
	}
}

func (r *runner) handleDetailResult(det detailResult) {
	if det.attention != nil {
		r.state.ApplyAttentionDetail(*det.attention)
	}
	if det.request != nil {
		r.state.ApplyRequestDetail(*det.request)
	}
	r.renderNow()
}

func (r *runner) handleKeyEvent(k Key) (quit bool) {
	_, h := r.screen.Size()
	action := r.state.HandleKey(k, h)
	switch action.Kind {
	case ActionQuit:
		return true
	case ActionRefresh:
		r.startOverviewFetch()
		r.refreshOpenDetail()
	case ActionFetchDetail:
		r.startDetailFetch(action)
	}
	r.renderNow()
	return false
}
