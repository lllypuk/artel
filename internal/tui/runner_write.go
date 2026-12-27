package tui

import (
	"context"
	"errors"

	"github.com/lllypuk/artel/internal/domain"
)

type writeEvent struct {
	load    *WriteLoadResult
	submit  *WriteSubmitResult
	receipt *WriteReceiptResult
}

func (r *runner) startWriteLoad(opSeq, loadGen uint64) {
	m := r.state.findWriteModal(opSeq)
	if m == nil {
		return
	}
	kind := m.Kind
	reqID := m.RequestID
	decID := m.DecisionID
	existingGoal := m.RequestGoal
	if loadGen == 0 {
		loadGen = m.LoadGen
	}
	go func() {
		res := r.loadWriteTarget(r.ctx, opSeq, loadGen, kind, reqID, decID, existingGoal)
		select {
		case r.writeCh <- writeEvent{load: &res}:
		case <-r.ctx.Done():
		}
	}()
}

// loadWriteTarget fetches the authoritative live decision or latest proposal
// for the modal. Goal enrichment via GetRequest is skipped when the opening
// view already supplied a goal; auth and cancellation errors always propagate,
// while transient enrichment errors are nonfatal when the primary target loaded.
func (r *runner) loadWriteTarget(ctx context.Context, opSeq, loadGen uint64, kind WriteActionKind, reqID, decID, existingGoal string) WriteLoadResult {
	if kind == WriteKindAnswerDecision {
		found, clipped, err := r.client.FindDecisionBounded(ctx, reqID, decID)
		if err != nil {
			return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: err}
		}
		goal := existingGoal
		if goal == "" {
			req, reqErr := r.client.GetRequest(ctx, reqID)
			if errors.Is(reqErr, ErrUnauthorized) || errors.Is(reqErr, context.Canceled) {
				return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: reqErr}
			}
			if reqErr == nil {
				goal = req.Goal
			}
		}
		return WriteLoadResult{
			OpSeq:          opSeq,
			LoadGen:        loadGen,
			Decision:       found,
			RequestGoal:    goal,
			HistoryClipped: clipped,
		}
	}
	list, err := r.client.GetRequestProposals(ctx, reqID, true)
	if err != nil {
		return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: err}
	}
	var prop *domain.RequestProposal
	if len(list.Proposals) > 0 {
		pCopy := list.Proposals[len(list.Proposals)-1]
		prop = &pCopy
	}
	goal := existingGoal
	if goal == "" {
		req, reqErr := r.client.GetRequest(ctx, reqID)
		if errors.Is(reqErr, ErrUnauthorized) || errors.Is(reqErr, context.Canceled) {
			return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: reqErr}
		}
		if reqErr == nil {
			goal = req.Goal
		}
	}
	return WriteLoadResult{
		OpSeq:        opSeq,
		LoadGen:      loadGen,
		PlanApproval: list.PlanApproval,
		Proposal:     prop,
		RequestGoal:  goal,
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
			_, err = r.client.DecideRequestPlan(r.ctx, snap.RequestID, snap.IdempotencyKey, snap.FrozenVersion, snap.FrozenPlanDecision, snap.FrozenNote, snap.FrozenBlockID)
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
		r.startWriteLoad(act.WriteOpSeq, act.WriteLoadGen)
	}
}
