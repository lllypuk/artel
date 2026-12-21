package tui

import (
	"context"
	"time"
)

const baseFilesRefreshInterval = 5 * time.Second

type requestFilesResult struct {
	seq        uint64
	requestID  string
	contextKey string
	snap       *RequestFilesSnapshot
	fetchedAt  time.Time
	err        error
}

func (r *runner) cancelFilesFetch() {
	if r.filesCancel != nil {
		r.filesCancel()
		r.filesCancel = nil
	}
	r.filesInFlight = false
	r.filesTarget = ""
	r.filesContext = ""
	r.filesSeq++
}

func (r *runner) launchKanbanGoalsFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	act := next.action
	params := KanbanGoalsFetchParams{
		ProjectID: act.ProjectID,
		Limit:     act.Limit,
		After:     act.After,
	}
	gTmp := KanbanGoalsState{ProjectID: act.ProjectID, After: act.After, Limit: act.Limit}
	qKey := gTmp.queryKey(r.state.KanbanGoalsLimit)
	go func() {
		rep, err := r.client.GetKanbanGoals(detCtx, params)
		upd := &KanbanGoalsUpdate{
			QueryKey:  qKey,
			Report:    rep,
			FetchedAt: time.Now(),
			Err:       err,
		}
		select {
		case r.detailCh <- detailResult{seq: seq, kanbanGoals: upd}:
		case <-detCtx.Done():
		}
	}()
}

func (r *runner) launchKanbanTasksFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	act := next.action
	params := KanbanTasksFetchParams{
		ProjectID: act.ProjectID,
		GoalID:    act.GoalID,
		Limit:     act.Limit,
		After:     act.After,
	}
	tTmp := KanbanTasksState{ProjectID: act.ProjectID, GoalID: act.GoalID, After: act.After, Limit: act.Limit}
	qKey := tTmp.queryKey(r.state.KanbanTasksLimit)
	go func() {
		rep, err := r.client.GetKanbanTasks(detCtx, params)
		upd := &KanbanTasksUpdate{
			QueryKey:  qKey,
			Report:    rep,
			FetchedAt: time.Now(),
			Err:       err,
		}
		select {
		case r.detailCh <- detailResult{seq: seq, kanbanTasks: upd}:
		case <-detCtx.Done():
		}
	}()
}

func (r *runner) refreshOpenKanbanGoals(g *KanbanGoalsState, manual bool) {
	if g == nil {
		return
	}
	if !manual && r.state.Status != StatusFresh {
		return
	}
	act := g.fetchAction(r.state.KanbanGoalsLimit)
	r.startDetailFetch(pendingDetailAction{action: act, force: manual})
}

func (r *runner) refreshOpenKanbanTasks(t *KanbanTasksState, manual bool) {
	if t == nil {
		return
	}
	if !manual && r.state.Status != StatusFresh {
		return
	}
	act := t.fetchAction(r.state.KanbanTasksLimit)
	r.startDetailFetch(pendingDetailAction{action: act, force: manual})
}

func (r *runner) maybeStartRequestFilesFetch(manual bool) {
	cur := r.state.CurrentView()
	if cur.Kind != ViewRequest || cur.Request == nil || r.state.Status != StatusFresh {
		r.cancelFilesFetch()
		return
	}
	req := cur.Request
	ctxKey := requestFilesContextKey(r.state, req)
	if ctxKey == "" {
		clearRequestFiles(req)
		r.cancelFilesFetch()
		return
	}
	if req.FilesContext != "" && req.FilesContext != ctxKey {
		clearRequestFiles(req)
	}
	if r.filesInFlight {
		if r.filesTarget == req.RequestID && r.filesContext == ctxKey {
			return
		}
		r.cancelFilesFetch()
	}
	now := time.Now()
	needInitial := req.Files == nil && req.FilesError == ""
	if !manual && !needInitial && now.Before(r.filesNextAt[req.RequestID]) {
		return
	}
	r.filesSeq++
	seq := r.filesSeq
	r.filesInFlight = true
	r.filesTarget = req.RequestID
	r.filesContext = ctxKey
	fCtx, cancel := context.WithCancel(r.ctx)
	r.filesCancel = cancel
	reqID := req.RequestID
	go func() {
		snap, err := r.client.GetRequestFiles(fCtx, reqID)
		var snapPtr *RequestFilesSnapshot
		if err == nil {
			snapPtr = &snap
		}
		select {
		case r.filesCh <- requestFilesResult{
			seq:        seq,
			requestID:  reqID,
			contextKey: ctxKey,
			snap:       snapPtr,
			fetchedAt:  time.Now(),
			err:        err,
		}:
		case <-fCtx.Done():
		}
	}()
}

func (r *runner) handleFilesResult(res requestFilesResult) error {
	if res.seq != r.filesSeq {
		return nil
	}
	r.filesInFlight = false
	if r.filesCancel != nil {
		r.filesCancel()
		r.filesCancel = nil
	}
	cur := r.state.CurrentView()
	if cur.Kind != ViewRequest || cur.Request == nil || cur.Request.RequestID != res.requestID || r.state.Status != StatusFresh {
		return nil
	}
	curKey := requestFilesContextKey(r.state, cur.Request)
	if curKey == "" || curKey != res.contextKey {
		clearRequestFiles(cur.Request)
		return r.renderNow()
	}
	r.state.ApplyRequestFiles(res.requestID, res.contextKey, res.snap, res.fetchedAt, res.err)
	if r.filesNextAt == nil {
		r.filesNextAt = make(map[string]time.Time)
	}
	r.filesNextAt[res.requestID] = time.Now().Add(r.filesRefreshInterval)
	return r.renderNow()
}
