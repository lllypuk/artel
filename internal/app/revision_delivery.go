package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// ErrDeliveryResponseLost indicates that a delivery target call was dispatched
// and its response was lost or interrupted, leaving external state uncertain.
var ErrDeliveryResponseLost = errors.New("delivery target response lost")

// DeliveryNotAppliedError marks a failure that a delivery target proved took
// place strictly before any external side effect occurred. All other errors
// transition the delivery to unknown and block blind retries.
type DeliveryNotAppliedError struct {
	Reason string
	Err    error
}

func (e *DeliveryNotAppliedError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "delivery rejected before external application"
}

func (e *DeliveryNotAppliedError) Unwrap() error { return e.Err }

// DeliveryUncertainError reports that a delivery invocation ended with an
// unknown external outcome and was durably fenced in state=unknown.
type DeliveryUncertainError struct {
	Delivery domain.RevisionDelivery
	Reason   string
}

func (e *DeliveryUncertainError) Error() string {
	return "delivery outcome is unknown (" + e.Reason + "); owner reconciliation required"
}

// DeliveryTargetRequest carries the verified, policy-approved payload passed
// to an external delivery target after write-ahead persistence.
type DeliveryTargetRequest struct {
	DeliveryID       string
	AttemptID        string
	ProjectID        string
	RequestID        string
	CardID           string
	ResultVersion    int64
	TargetBranch     string
	Action           domain.DeliveryAction
	BaseRevision     string
	VerifiedRevision string
	Branch           string
	WorktreePath     string
	VerifiedCards    []domain.VerifiedCard
	EffectivePolicy  domain.DeliveryPermissions
}

// DeliveryTargetReceipt holds optional sanitized metadata returned by a target
// after confirming external application.
type DeliveryTargetReceipt struct {
	ExternalRef string
	Summary     string
}

// DeliveryTarget executes one external delivery action for a verified request
// revision. Production arteld leaves this nil (local-only pilot); tests plug in
// a test-only recipient to exercise the real decision, persistence, and
// recovery pipeline.
type DeliveryTarget interface {
	Deliver(ctx context.Context, req DeliveryTargetRequest) (DeliveryTargetReceipt, error)
}

// DeliverRevisionInput specifies one owner-initiated delivery request for a
// closed request's verified revision.
type DeliverRevisionInput struct {
	Actor          string
	RequestID      string
	IdempotencyKey string
	Action         domain.DeliveryAction
	Revision       string
}

// RevisionDeliveryService enforces project/request delivery boundaries,
// verified-revision binding, live Git worktree integrity, write-ahead claim
// fencing, and uncertain-outcome durability immediately before target dispatch.
type RevisionDeliveryService struct {
	store      *store.Store
	workspaces *RequestWorkspaces
	target     DeliveryTarget
}

// NewRevisionDeliveryService constructs a RevisionDeliveryService. Passing a
// nil target enforces local-only runtime mode where no external delivery runs.
func NewRevisionDeliveryService(s *store.Store, w *RequestWorkspaces, target DeliveryTarget) *RevisionDeliveryService {
	if w == nil && s != nil {
		w = NewRequestWorkspaces(s, s.DataDir())
	}
	return &RevisionDeliveryService{
		store:      s,
		workspaces: w,
		target:     target,
	}
}

// HasExternalTarget reports whether an external delivery target is wired in.
// In production arteld this is always false.
func (s *RevisionDeliveryService) HasExternalTarget() bool {
	return s != nil && s.target != nil
}

// Deliver evaluates fresh permissions and verified-revision integrity, commits
// a write-ahead in_progress record under the project lock, Git tip lock, and
// per-project policy lock (with no SQLite transaction open during target work),
// invokes the configured target once while holding those locks, and persists
// the resulting durable outcome and idempotency receipt.
func (s *RevisionDeliveryService) Deliver(ctx context.Context, in DeliverRevisionInput) (domain.RevisionDelivery, error) {
	res, delivery, err := s.deliver(ctx, in)
	if res != nil {
		var replayed domain.RevisionDelivery
		if unmarshalErr := json.Unmarshal(res.Body, &replayed); unmarshalErr != nil {
			return domain.RevisionDelivery{}, unmarshalErr
		}
		return replayed, nil
	}
	return delivery, err
}

// DeliverResult executes Deliver and returns the wire HTTP receipt (preserving
// verbatim bytes on idempotent replay and returning HTTP 200 with the durable
// RevisionDelivery record on succeeded, unknown, or not_applied outcomes).
func (s *RevisionDeliveryService) DeliverResult(ctx context.Context, in DeliverRevisionInput) (store.Result, error) {
	replay, delivery, err := s.deliver(ctx, in)
	if replay != nil {
		return *replay, nil
	}
	if err != nil {
		var uncertain *DeliveryUncertainError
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

func (s *RevisionDeliveryService) deliver(ctx context.Context, in DeliverRevisionInput) (*store.Result, domain.RevisionDelivery, error) {
	if in.Actor != domain.RequestOwner {
		return nil, domain.RevisionDelivery{}, &domain.Error{
			Code:    "forbidden",
			Message: "owner credential required for revision delivery",
		}
	}
	plan, err := s.store.PrepareRevisionDelivery(ctx, store.PrepareRevisionDeliveryInput{
		RequestID:        in.RequestID,
		IdempotencyKey:   in.IdempotencyKey,
		Action:           in.Action,
		ExpectedRevision: in.Revision,
	})
	if err != nil {
		return nil, domain.RevisionDelivery{}, err
	}
	if plan.Replay != nil {
		return plan.Replay, domain.RevisionDelivery{}, nil
	}
	if s.target == nil {
		return nil, domain.RevisionDelivery{}, domain.Conflict("external delivery is disabled in local-only mode")
	}

	return s.executeLockedDelivery(ctx, in, plan)
}

func (s *RevisionDeliveryService) executeLockedDelivery(
	ctx context.Context,
	in DeliverRevisionInput,
	plan store.RevisionDeliveryPlan,
) (*store.Result, domain.RevisionDelivery, error) {
	var (
		replayed *store.Result
		outcome  domain.RevisionDelivery
		outErr   error
	)

	// Hold the project workspace lock, Git ref tip lock, and per-project policy
	// mutation lock through BeginRevisionDelivery, target dispatch, and outcome
	// persistence so neither a concurrent policy revocation nor a branch move
	// can race with delivery, and concurrent same-key callers see the committed
	// receipt. BeginRevisionDelivery commits and closes its SQLite transaction
	// before s.target.Deliver runs, avoiding any open SQLite transaction during I/O.
	lockErr := s.workspaces.WithVerifiedDeliveryTarget(ctx, plan.Workspace, plan.VerifiedRevision, plan.Cards, func(verified worktree.VerifiedWorkspace) error {
		return s.store.WithDeliveryPolicyLock(ctx, plan.ProjectID, func() error {
			claimed, beginErr := s.store.BeginRevisionDelivery(ctx, store.BeginRevisionDeliveryInput{
				RequestID:         in.RequestID,
				IdempotencyKey:    in.IdempotencyKey,
				Action:            in.Action,
				ExpectedRevision:  in.Revision,
				ExpectedWorkspace: verified.Binding,
			})
			if beginErr != nil {
				return beginErr
			}
			if claimed.Replay != nil {
				replayed = claimed.Replay
				return nil
			}
			if ctx.Err() != nil {
				updated, finErr := s.finishPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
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
				Action:           claimed.Delivery.Action,
				BaseRevision:     claimed.Delivery.BaseRevision,
				VerifiedRevision: claimed.Delivery.VerifiedRevision,
				Branch:           claimed.Delivery.Branch,
				WorktreePath:     plan.Workspace.WorktreePath,
				VerifiedCards:    claimed.Cards,
				EffectivePolicy:  claimed.Policy.Effective,
			}
			receipt, callErr := s.target.Deliver(ctx, targetReq)
			outcome, outErr = s.recordTargetOutcome(claimed, receipt, callErr)
			return nil
		})
	})
	if lockErr != nil {
		return nil, domain.RevisionDelivery{}, lockErr
	}
	if replayed != nil {
		return replayed, domain.RevisionDelivery{}, nil
	}
	return nil, outcome, outErr
}

func (s *RevisionDeliveryService) recordTargetOutcome(
	claimed store.ClaimedRevisionDelivery,
	receipt DeliveryTargetReceipt,
	callErr error,
) (domain.RevisionDelivery, error) {
	if callErr == nil {
		updated, finErr := s.finishPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
			State:          domain.RevisionDeliveryStateSucceeded,
			ExternalRef:    sanitizeDeliveryRef(receipt.ExternalRef),
			OutcomeSummary: sanitizeDeliveryText(receipt.Summary, 1024),
		})
		if finErr != nil {
			return claimed.Delivery, finErr
		}
		return updated, nil
	}

	var notApplied *DeliveryNotAppliedError
	if errors.As(callErr, &notApplied) {
		updated, finErr := s.finishPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: sanitizeDeliveryText(notApplied.Error(), 512),
		})
		if finErr != nil {
			return claimed.Delivery, finErr
		}
		return updated, notApplied
	}

	unknownReason := classifyDeliveryUnknownReason(callErr)
	updated, finErr := s.finishPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
		State:         domain.RevisionDeliveryStateUnknown,
		UnknownReason: unknownReason,
	})
	if finErr != nil {
		return claimed.Delivery, finErr
	}
	return updated, &DeliveryUncertainError{
		Delivery: updated,
		Reason:   unknownReason,
	}
}

func (s *RevisionDeliveryService) finishPersist(deliveryID, attemptID string, in store.FinishRevisionDeliveryInput) (domain.RevisionDelivery, error) {
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.store.FinishRevisionDelivery(persistCtx, deliveryID, attemptID, in)
}

func classifyDeliveryUnknownReason(err error) string {
	switch {
	case errors.Is(err, ErrDeliveryResponseLost):
		return domain.RevisionDeliveryUnknownResponseLost
	case errors.Is(err, context.DeadlineExceeded):
		return domain.RevisionDeliveryUnknownTimeout
	case errors.Is(err, context.Canceled):
		return domain.RevisionDeliveryUnknownInterrupted
	default:
		return domain.RevisionDeliveryUnknownAmbiguousError
	}
}

func sanitizeDeliveryRef(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !domain.ValidDeliveryExternalRef(trimmed) {
		return ""
	}
	return trimmed
}

func sanitizeDeliveryText(raw string, maxBytes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !utf8.ValidString(trimmed) {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
