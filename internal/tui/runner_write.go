package tui

import (
	"context"

	"github.com/lllypuk/artel/internal/domain"
)

type writeEvent struct {
	load    *WriteLoadResult
	submit  *WriteSubmitResult
	receipt *WriteReceiptResult
}

func (r *runner) startWriteLoad(opSeq uint64) {
	m := r.state.findWriteModal(opSeq)
	if m == nil {
		return
	}
	kind := m.Kind
	reqID := m.RequestID
	decID := m.DecisionID
	go func() {
		res := r.loadWriteTarget(r.ctx, opSeq, kind, reqID, decID)
		select {
		case r.writeCh <- writeEvent{load: &res}:
		case <-r.ctx.Done():
		}
	}()
}

func (r *runner) loadWriteTarget(ctx context.Context, opSeq uint64, kind WriteActionKind, reqID, decID string) WriteLoadResult {
	if kind == WriteKindAnswerDecision {
		found, _, err := r.client.FindDecisionBounded(ctx, reqID, decID)
		if err != nil {
			return WriteLoadResult{OpSeq: opSeq, Err: err}
		}
		req, _ := r.client.GetRequest(ctx, reqID)
		return WriteLoadResult{
			OpSeq:       opSeq,
			Decision:    found,
			RequestGoal: req.Goal,
		}
	}
	list, err := r.client.GetRequestProposals(ctx, reqID, true)
	if err != nil {
		return WriteLoadResult{OpSeq: opSeq, Err: err}
	}
	var prop *domain.RequestProposal
	if len(list.Proposals) > 0 {
		pCopy := list.Proposals[len(list.Proposals)-1]
		prop = &pCopy
	}
	req, _ := r.client.GetRequest(ctx, reqID)
	return WriteLoadResult{
		OpSeq:        opSeq,
		PlanApproval: list.PlanApproval,
		Proposal:     prop,
		RequestGoal:  req.Goal,
	}
}

func (r *runner) startWriteSubmit(opSeq uint64) {
	m := r.state.findWriteModal(opSeq)
	if m == nil {
		return
	}
	// Snapshot all frozen submission fields on the runner goroutine before spawning HTTP call.
	snap := *m
	go func() {
		var err error
		switch {
		case snap.Kind == WriteKindAnswerDecision:
			_, err = r.client.AnswerDecision(r.ctx, snap.RequestID, snap.DecisionID, snap.IdempotencyKey, snap.FrozenChoice)
		case snap.Kind == WriteKindResearchRetry && snap.FrozenPath == "/acp/v1/requests/"+snap.RequestID+"/research-retry":
			_, err = r.client.RetryRequestResearch(r.ctx, snap.RequestID, snap.IdempotencyKey, snap.FrozenVersion, snap.FrozenBlockID, snap.FrozenNote)
		default:
			_, err = r.client.DecideRequestPlan(r.ctx, snap.RequestID, snap.IdempotencyKey, snap.FrozenVersion, snap.FrozenPlanDecision, snap.FrozenNote)
		}
		select {
		case r.writeCh <- writeEvent{submit: &WriteSubmitResult{OpSeq: opSeq, Err: err}}:
		case <-r.ctx.Done():
		}
	}()
}

func (r *runner) startWriteReceiptCheck(opSeq uint64) {
	m := r.state.findWriteModal(opSeq)
	if m == nil || m.IdempotencyKey == "" {
		return
	}
	key := m.IdempotencyKey
	go func() {
		receipt, err := r.client.GetMutationReceipt(r.ctx, key)
		select {
		case r.writeCh <- writeEvent{receipt: &WriteReceiptResult{OpSeq: opSeq, Receipt: receipt, Err: err}}:
		case <-r.ctx.Done():
		}
	}()
}

func (r *runner) handleWriteEvent(ev writeEvent) error {
	switch {
	case ev.load != nil:
		r.state.ApplyWriteLoadResult(*ev.load)
	case ev.submit != nil:
		act := r.state.ApplyWriteSubmitResult(*ev.submit)
		r.dispatchWriteFollowup(act)
	case ev.receipt != nil:
		act := r.state.ApplyWriteReceiptResult(*ev.receipt)
		r.dispatchWriteFollowup(act)
	}
	return r.renderNow()
}

func (r *runner) dispatchWriteFollowup(act Action) {
	switch act.Kind {
	case ActionRefresh:
		r.startOverviewFetch()
		for i := len(r.state.Views) - 1; i >= 0; i-- {
			if r.state.Views[i].Kind == ViewKanbanTasks && r.state.Views[i].KanbanTasks != nil {
				r.refreshOpenKanbanTasks(r.state.Views[i].KanbanTasks, true)
				break
			}
		}
	case ActionLoadWriteTarget:
		r.startWriteLoad(act.WriteOpSeq)
	}
}
