package app

import (
	"context"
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
	Actor     string
	RequestID string
	Action    domain.DeliveryAction
	Revision  string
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
// a write-ahead in_progress record under the verified Git tip lock, invokes the
// configured target once, and persists the resulting durable outcome.
func (s *RevisionDeliveryService) Deliver(ctx context.Context, in DeliverRevisionInput) (domain.RevisionDelivery, error) {
	if in.Actor != domain.RequestOwner {
		return domain.RevisionDelivery{}, &domain.Error{
			Code:    "forbidden",
			Message: "owner credential required for revision delivery",
		}
	}
	plan, err := s.store.PrepareRevisionDelivery(ctx, store.PrepareRevisionDeliveryInput{
		RequestID:        in.RequestID,
		Action:           in.Action,
		ExpectedRevision: in.Revision,
	})
	if err != nil {
		return domain.RevisionDelivery{}, err
	}
	if s.target == nil {
		return domain.RevisionDelivery{}, domain.Conflict("external delivery is disabled in local-only mode")
	}

	var claimed store.ClaimedRevisionDelivery
	err = s.workspaces.WithVerifiedDeliveryTarget(ctx, plan.Workspace, plan.VerifiedRevision, plan.Cards, func(verified worktree.VerifiedWorkspace) error {
		var beginErr error
		claimed, beginErr = s.store.BeginRevisionDelivery(ctx, store.BeginRevisionDeliveryInput{
			RequestID:         in.RequestID,
			Action:            in.Action,
			ExpectedRevision:  in.Revision,
			ExpectedWorkspace: verified.Binding,
		})
		return beginErr
	})
	if err != nil {
		return domain.RevisionDelivery{}, err
	}

	if ctx.Err() != nil {
		updated, finErr := s.finishPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: "cancelled_before_dispatch",
		})
		if finErr != nil {
			return claimed.Delivery, finErr
		}
		return updated, ctx.Err()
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
