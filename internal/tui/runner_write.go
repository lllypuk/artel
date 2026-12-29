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

func (r *runner) startWriteLoad(opSeq, loadGen uint64) {
	m := r.state.findWriteModal(opSeq)
	if m == nil {
		return
	}
	snap := *m
	if loadGen == 0 {
		loadGen = snap.LoadGen
	}
	go func() {
		res := r.loadWriteTarget(r.ctx, opSeq, loadGen, snap)
		select {
		case r.writeCh <- writeEvent{load: &res}:
		case <-r.ctx.Done():
		}
	}()
}

// loadWriteTarget fetches the authoritative live request state alongside the
// targeted decision, latest proposal, or follow-up/switch-executor metadata.
func (r *runner) loadWriteTarget(ctx context.Context, opSeq, loadGen uint64, m WriteModalState) WriteLoadResult {
	req, reqErr := r.client.GetRequest(ctx, m.RequestID)
	if reqErr != nil {
		return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: reqErr}
	}
	if m.Kind == WriteKindFollowUp || m.Kind == WriteKindSwitchExecutor {
		return r.loadFollowUpOrSwitchTarget(ctx, opSeq, loadGen, m, req)
	}
	if m.Kind == WriteKindAnswerDecision {
		found, clipped, err := r.client.FindDecisionBounded(ctx, m.RequestID, m.DecisionID)
		if err != nil {
			return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: err}
		}
		return WriteLoadResult{
			OpSeq:          opSeq,
			LoadGen:        loadGen,
			Decision:       found,
			PlanApproval:   req.PlanApproval,
			RequestState:   req.State,
			RequestGoal:    req.Goal,
			HistoryClipped: clipped,
		}
	}
	list, err := r.client.GetRequestProposals(ctx, m.RequestID, true)
	if err != nil {
		return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: err}
	}
	var prop *domain.RequestProposal
	if len(list.Proposals) > 0 {
		pCopy := list.Proposals[len(list.Proposals)-1]
		prop = &pCopy
	}
	pa := list.PlanApproval
	if pa == nil {
		pa = req.PlanApproval
	}
	return WriteLoadResult{
		OpSeq:        opSeq,
		LoadGen:      loadGen,
		PlanApproval: pa,
		Proposal:     prop,
		RequestState: req.State,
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
		case snap.Kind == WriteKindFollowUp:
			_, err = r.client.CreateFollowUp(r.ctx, snap.RequestID, snap.IdempotencyKey, snap.FrozenNote)
		case snap.Kind == WriteKindSwitchExecutor:
			_, err = r.client.SwitchRequestExecutor(r.ctx, snap.RequestID, snap.IdempotencyKey, domain.SwitchExecutorInput{
				Profile:              snap.FrozenProfile,
				Version:              snap.FrozenProfileDigest,
				CardID:               snap.FrozenCardID,
				Role:                 snap.FrozenRole,
				ExpectedBlockEventID: snap.FrozenBlockEventID,
			})
		case snap.Kind == WriteKindResearchRetry && snap.FrozenPath == "/acp/v1/requests/"+snap.RequestID+"/research-retry":
			_, err = r.client.RetryRequestResearch(r.ctx, snap.RequestID, snap.IdempotencyKey, snap.FrozenVersion, snap.FrozenBlockID, snap.FrozenNote)
		default:
			_, err = r.client.DecideRequestPlan(r.ctx, snap.RequestID, snap.IdempotencyKey, snap.FrozenVersion, snap.FrozenPlanDecision, snap.FrozenNote, snap.FrozenStatus, snap.FrozenBlockID)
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
