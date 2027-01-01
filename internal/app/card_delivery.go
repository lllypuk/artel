package app

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// DeliverCardInput specifies one owner-initiated external delivery request for
// a single task card's accepted Git CardResult in task_result_v1.
type DeliverCardInput struct {
	Actor                 string
	RequestID             string
	CardID                string
	IdempotencyKey        string
	Action                domain.DeliveryAction
	Revision              string
	TargetBranch          string
	ExpectedResultVersion int64
}

// CardDeliveryUncertainError reports that a per-card delivery invocation ended
// with an unknown external outcome and was durably fenced in state=unknown.
type CardDeliveryUncertainError struct {
	Delivery domain.CardDelivery
	Reason   string
}

func (e *CardDeliveryUncertainError) Error() string {
	return "card delivery outcome is unknown (" + e.Reason + "); owner reconciliation required"
}

// DeliverCard executes one policy-checked external delivery action for a single
// task card's accepted Git CardResult.
func (s *RevisionDeliveryService) DeliverCard(ctx context.Context, in DeliverCardInput) (domain.CardDelivery, error) {
	res, delivery, err := s.deliverCard(ctx, in)
	if res != nil {
		var replayed domain.CardDelivery
		if unmarshalErr := json.Unmarshal(res.Body, &replayed); unmarshalErr != nil {
			return domain.CardDelivery{}, unmarshalErr
		}
		return replayed, nil
	}
	return delivery, err
}

// DeliverCardResult executes DeliverCard and returns the wire HTTP receipt.
func (s *RevisionDeliveryService) DeliverCardResult(ctx context.Context, in DeliverCardInput) (store.Result, error) {
	replay, delivery, err := s.deliverCard(ctx, in)
	if replay != nil {
		return *replay, nil
	}
	if err != nil {
		var uncertain *CardDeliveryUncertainError
		var notApplied *DeliveryNotAppliedError
		if !errors.As(err, &uncertain) && !errors.As(err, &notApplied) {
			return store.Result{}, err
		}
	}
	body, marshalErr := json.Marshal(delivery)
	if marshalErr != nil {
		return store.Result{}, marshalErr
	}
	return store.Result{Status: 200, Body: body}, nil
}

func (s *RevisionDeliveryService) deliverCard(ctx context.Context, in DeliverCardInput) (*store.Result, domain.CardDelivery, error) {
	if in.Actor != domain.RequestOwner {
		return nil, domain.CardDelivery{}, &domain.Error{
			Code:    "forbidden",
			Message: "owner credential required for card delivery",
		}
	}
	plan, err := s.store.PrepareCardDelivery(ctx, store.PrepareCardDeliveryInput{
		RequestID:             in.RequestID,
		CardID:                in.CardID,
		IdempotencyKey:        in.IdempotencyKey,
		Action:                in.Action,
		ExpectedRevision:      in.Revision,
		TargetBranch:          in.TargetBranch,
		ExpectedResultVersion: in.ExpectedResultVersion,
	})
	if err != nil {
		return nil, domain.CardDelivery{}, err
	}
	if plan.Replay != nil {
		return plan.Replay, domain.CardDelivery{}, nil
	}
	if s.target == nil {
		return nil, domain.CardDelivery{}, domain.Conflict("external delivery is disabled in local-only mode")
	}
	return s.executeLockedCardDelivery(ctx, in, plan)
}

func (s *RevisionDeliveryService) executeLockedCardDelivery(
	ctx context.Context,
	in DeliverCardInput,
	plan store.CardDeliveryPlan,
) (*store.Result, domain.CardDelivery, error) {
	var (
		replayed *store.Result
		outcome  domain.CardDelivery
		outErr   error
	)
	lockErr := s.workspaces.WithVerifiedDeliveryTarget(ctx, plan.Workspace, plan.VerifiedRevision, []domain.VerifiedCard{plan.Card}, func(verified worktree.VerifiedWorkspace) error {
		return s.store.WithDeliveryPolicyLock(ctx, plan.ProjectID, func() error {
			claimed, beginErr := s.store.BeginCardDelivery(ctx, store.BeginCardDeliveryInput{
				RequestID:             in.RequestID,
				CardID:                in.CardID,
				IdempotencyKey:        in.IdempotencyKey,
				Action:                in.Action,
				ExpectedRevision:      in.Revision,
				TargetBranch:          in.TargetBranch,
				ExpectedResultVersion: in.ExpectedResultVersion,
				ExpectedWorkspace:     verified.Binding,
			})
			if beginErr != nil {
				return beginErr
			}
			if claimed.Replay != nil {
				replayed = claimed.Replay
				return nil
			}
			if ctx.Err() != nil {
				updated, finErr := s.finishCardPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
					State:         domain.RevisionDeliveryStateNotApplied,
					FailureReason: "cancelled_before_dispatch",
				})
				if finErr != nil {
					outcome, outErr = claimed.Delivery, finErr
					return nil
				}
				outcome, outErr = updated, &DeliveryNotAppliedError{Reason: "cancelled_before_dispatch", Err: ctx.Err()}
				return nil
			}
			targetReq := DeliveryTargetRequest{
				DeliveryID:       claimed.Delivery.ID,
				AttemptID:        claimed.Attempt.ID,
				ProjectID:        claimed.Delivery.ProjectID,
				RequestID:        claimed.Delivery.RequestID,
				CardID:           claimed.Delivery.CardID,
				ResultVersion:    claimed.Delivery.ResultVersion,
				TargetBranch:     claimed.Delivery.TargetBranch,
				Action:           claimed.Delivery.Action,
				BaseRevision:     claimed.Delivery.BaseRevision,
				VerifiedRevision: claimed.Delivery.VerifiedRevision,
				Branch:           claimed.Delivery.Branch,
				WorktreePath:     plan.Workspace.WorktreePath,
				VerifiedCards:    []domain.VerifiedCard{claimed.Card},
				EffectivePolicy:  claimed.Policy.Effective,
			}
			receipt, callErr := s.target.Deliver(ctx, targetReq)
			outcome, outErr = s.recordCardTargetOutcome(claimed, receipt, callErr)
			return nil
		})
	})
	if lockErr != nil {
		return nil, domain.CardDelivery{}, lockErr
	}
	if replayed != nil {
		return replayed, domain.CardDelivery{}, nil
	}
	return nil, outcome, outErr
}

func (s *RevisionDeliveryService) recordCardTargetOutcome(
	claimed store.ClaimedCardDelivery,
	receipt DeliveryTargetReceipt,
	callErr error,
) (domain.CardDelivery, error) {
	if callErr == nil {
		extRef := sanitizeDeliveryRef(receipt.ExternalRef)
		if claimed.Delivery.Action == domain.DeliveryActionCreatePullRequest && extRef == "" {
			updated, finErr := s.finishCardPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
				State:         domain.RevisionDeliveryStateUnknown,
				UnknownReason: domain.RevisionDeliveryUnknownAmbiguousError,
			})
			if finErr != nil {
				return claimed.Delivery, finErr
			}
			return updated, &CardDeliveryUncertainError{
				Delivery: updated,
				Reason:   domain.RevisionDeliveryUnknownAmbiguousError,
			}
		}
		updated, finErr := s.finishCardPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
			State:          domain.RevisionDeliveryStateSucceeded,
			ExternalRef:    extRef,
			OutcomeSummary: sanitizeDeliveryText(receipt.Summary, 1024),
		})
		if finErr != nil {
			return claimed.Delivery, finErr
		}
		return updated, nil
	}
	var notApplied *DeliveryNotAppliedError
	if errors.As(callErr, &notApplied) {
		updated, finErr := s.finishCardPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: sanitizeDeliveryText(notApplied.Error(), 512),
		})
		if finErr != nil {
			return claimed.Delivery, finErr
		}
		return updated, notApplied
	}
	unknownReason := classifyDeliveryUnknownReason(callErr)
	updated, finErr := s.finishCardPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
		State:         domain.RevisionDeliveryStateUnknown,
		UnknownReason: unknownReason,
	})
	if finErr != nil {
		return claimed.Delivery, finErr
	}
	return updated, &CardDeliveryUncertainError{
		Delivery: updated,
		Reason:   unknownReason,
	}
}

func (s *RevisionDeliveryService) finishCardPersist(deliveryID, attemptID string, in store.FinishRevisionDeliveryInput) (domain.CardDelivery, error) {
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.store.FinishCardDelivery(persistCtx, deliveryID, attemptID, in)
}
