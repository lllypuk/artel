package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func countReviewGrantRoundsTx(ctx context.Context, tx *sql.Tx, requestID string) (int, error) {
	hasTbl, err := hasTable(ctx, tx, "request_review_grants")
	if err != nil || !hasTbl {
		return 0, err
	}
	var extra int
	err = tx.QueryRowContext(ctx, "SELECT coalesce(sum(extra_rounds), 0) FROM request_review_grants WHERE request_id=?", requestID).Scan(&extra)
	if err != nil {
		return 0, err
	}
	if extra < 0 {
		return 0, nil
	}
	return extra, nil
}

func loadRequestReviewGrantsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.RequestReviewGrant, error) {
	hasTbl, err := hasTable(ctx, tx, "request_review_grants")
	if err != nil || !hasTbl {
		return []domain.RequestReviewGrant{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,request_id,grant_no,extra_rounds,target_revision,expected_block_event_id,expected_review_id,reason,granted_by,review_id,granted_at
 FROM request_review_grants WHERE request_id=? ORDER BY grant_no ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.RequestReviewGrant{}
	for rows.Next() {
		var g domain.RequestReviewGrant
		if err := rows.Scan(
			&g.ID, &g.RequestID, &g.GrantNo, &g.ExtraRounds, &g.TargetRevision,
			&g.ExpectedBlockEventID, &g.ExpectedReviewID, &g.Reason, &g.GrantedBy,
			&g.ReviewID, &g.GrantedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func effectiveReviewMaxRoundsTx(ctx context.Context, tx *sql.Tx, requestID string, baseMaxRounds int) (int, error) {
	base := normalizeReviewMaxRounds(baseMaxRounds)
	extra, err := countReviewGrantRoundsTx(ctx, tx, requestID)
	if err != nil {
		return 0, err
	}
	eff := base + extra
	if eff > domain.MaxEffectiveReviewMaxRounds {
		eff = domain.MaxEffectiveReviewMaxRounds
	}
	return eff, nil
}

func countConsumedCandidateReviewErrorRoundsTx(ctx context.Context, tx *sql.Tx, requestID string) (int, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return 0, err
	}
	var n int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM request_tech_ops
 WHERE request_id=? AND kind='candidate_review' AND budget_consumed=1
 AND (
  status='interrupted'
  OR (status IN ('failed','superseded') AND error_code IN ('review_error','review_synthesis_failed','review_degraded','daemon_restarted'))
 )`, requestID).Scan(&n)
	return n, err
}

func latestPersistedReviewBaseMaxRoundsTx(ctx context.Context, tx *sql.Tx, requestID string, grantedExtra int) (int, error) {
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return 0, err
	}
	hasCol, err := hasColumn(ctx, tx, "request_reviews", "max_rounds")
	if err != nil || !hasCol {
		return 0, err
	}
	var stored int
	err = tx.QueryRowContext(ctx, "SELECT max_rounds FROM request_reviews WHERE request_id=? AND max_rounds>0 ORDER BY round DESC LIMIT 1", requestID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	base := stored - grantedExtra
	if base < 1 {
		base = stored
	}
	return normalizeReviewMaxRounds(base), nil
}

func lookupActiveReviewBlockTx(ctx context.Context, tx *sql.Tx, requestID string) (participant, blockEventID, reviewID string, hasNonReviewBlock bool, err error) {
	hasACP, err := hasTable(ctx, tx, "acp_assignments")
	if err != nil || !hasACP {
		return "", "", "", false, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT participant FROM acp_assignments WHERE request_id=? AND phase='blocked' ORDER BY rowid ASC", requestID)
	if err != nil {
		return "", "", "", false, err
	}
	var blocked []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return "", "", "", false, err
		}
		blocked = append(blocked, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", "", "", false, err
	}
	_ = rows.Close()
	if len(blocked) == 0 {
		return "", "", "", false, nil
	}
	reviewParticipant, _, err := reviewBlockParticipantAndDirectTx(ctx, tx, requestID)
	if err != nil {
		return "", "", "", false, err
	}
	for _, p := range blocked {
		if p != reviewParticipant {
			return "", "", "", true, nil
		}
	}
	origin, err := lookupLatestParticipantBlockOriginTx(ctx, tx, requestID, reviewParticipant)
	if err != nil {
		return "", "", "", false, err
	}
	return classifyReviewBlockOriginTx(ctx, tx, requestID, reviewParticipant, origin)
}

func classifyReviewBlockOriginTx(ctx context.Context, tx *sql.Tx, requestID, reviewParticipant string, origin participantBlockOrigin) (participant, blockEventID, reviewID string, hasNonReviewBlock bool, err error) {
	if !origin.Known || origin.EventID == "" {
		return "", "", "", true, nil
	}
	if origin.BlockSource == domain.RequestBlockSourceReview && origin.ReviewID != "" {
		active, err := reviewBlockReactionSourceActiveTx(ctx, tx, domain.BlockReaction{
			RequestID:   requestID,
			EventID:     origin.EventID,
			BlockSource: domain.RequestBlockSourceReview,
			Participant: reviewParticipant,
			ReviewID:    origin.ReviewID,
		})
		if err != nil {
			return "", "", "", false, err
		}
		if !active {
			return "", "", "", true, nil
		}
		return reviewParticipant, origin.EventID, origin.ReviewID, false, nil
	}
	if origin.BlockSource == domain.RequestBlockSourceACP && origin.ReasonCode == domain.RequestBlockReasonReviewRoundLimit {
		active, err := acpBlockReactionSourceActiveTx(ctx, tx, domain.BlockReaction{
			RequestID:   requestID,
			EventID:     origin.EventID,
			BlockSource: domain.RequestBlockSourceACP,
			Participant: reviewParticipant,
		})
		if err != nil {
			return "", "", "", false, err
		}
		if !active {
			return "", "", "", true, nil
		}
		return reviewParticipant, origin.EventID, "", false, nil
	}
	return "", "", "", true, nil
}

func resolveBudgetBaseMaxRoundsTx(ctx context.Context, tx *sql.Tx, requestID string, policy *ReviewPolicy, grantedExtra int) (int, error) {
	if policy != nil && policy.MaxRounds > 0 {
		return normalizeReviewMaxRounds(policy.MaxRounds), nil
	}
	storedBase, err := latestPersistedReviewBaseMaxRoundsTx(ctx, tx, requestID, grantedExtra)
	if err != nil {
		return 0, err
	}
	if storedBase > 0 {
		return storedBase, nil
	}
	return DefaultReviewMaxRounds, nil
}

func populateBudgetReviewCounters(b *domain.RequestReviewBudget, history []domain.RequestReview) {
	for _, rv := range history {
		switch rv.State {
		case domain.RequestReviewPending, domain.RequestReviewRunning:
			b.ActiveReviewID = rv.ID
		case domain.RequestReviewPassed:
			b.VerifiedPassedRounds++
			gating := rv.GatingCount
			b.LatestVerifiedRound = rv.Round
			b.LatestVerifiedReviewID = rv.ID
			b.LatestVerifiedState = rv.State
			b.LatestVerifiedHeadRevision = rv.HeadRevision
			b.LatestVerifiedGatingCount = &gating
		case domain.RequestReviewFailed:
			b.VerifiedFailedRounds++
			gating := rv.GatingCount
			b.LatestVerifiedRound = rv.Round
			b.LatestVerifiedReviewID = rv.ID
			b.LatestVerifiedState = rv.State
			b.LatestVerifiedHeadRevision = rv.HeadRevision
			b.LatestVerifiedGatingCount = &gating
		case domain.RequestReviewDegraded:
			b.IncompleteRosterRounds++
		case domain.RequestReviewError:
			b.TechnicalErrorRounds++
		case domain.RequestReviewInterrupted:
			b.InterruptedRounds++
		}
	}
	if len(history) > 0 {
		latest := history[len(history)-1]
		b.LatestRound = latest.Round
		b.LatestReviewID = latest.ID
		b.LatestReviewState = latest.State
		b.LatestHeadRevision = latest.HeadRevision
		b.LatestStopReason = latest.StopReason
	}
}

type budgetCloseExternalState struct {
	projectArchived                       bool
	hasNonReviewBlock                     bool
	hasExternalCompletion                 bool
	hasUnresolvedDecisions                bool
	hasNonReviewDecisions                 bool
	workspaceReady                        bool
	activeBackgroundWorkErr               string
	activeTurnErr                         string
	anyActiveTurn                         bool
	directUnresolvedTechOp                bool
	blockedExternalClosureReason          string
	blockedExternalClosureReasonAfterTurn string
	idleUnblockedReason                   string
	idleUnblockedReasonAfterTurn          string
	coordinatorRequestReviewErr           string
	targetAlreadyPassedReview             bool
	canCloseWithPassedReview              bool
	canRetrySameRevision                  bool
	candidateTipInvalid                   bool
	directCardState                       directBudgetCardState
}

type directBudgetCardState int

const (
	directBudgetCardReadyForNewReview directBudgetCardState = iota
	directBudgetCardAcceptedAtFailedRev
	directBudgetCardAcceptedAtPassedRev
	directBudgetCardAwaitingResubmit
)

func populateBudgetActions(b *domain.RequestReviewBudget, req domain.Request, policy *ReviewPolicy, ext budgetCloseExternalState) {
	actions := []string{}
	unavailable := map[string]string{}

	if domain.IsRequestClosed(req.State) {
		if req.State == "done" {
			if ext.projectArchived {
				unavailable["follow_up"] = "project is archived"
			} else {
				actions = append(actions, "follow_up")
			}
		} else {
			unavailable["follow_up"] = "request must be done"
		}
		unavailable["request_review"] = "request is closed"
		unavailable["review_continue"] = "request is closed"
		unavailable["review_pause"] = "request is closed"
		unavailable["close_external"] = "request is closed"
		b.AvailableActions = actions
		b.UnavailableReasons = unavailable
		return
	}

	unavailable["follow_up"] = "request must be done"
	actions = appendCloseExternalBudgetAction(b, req, ext, actions, unavailable)
	actions = populateOpenBudgetReviewActions(b, req, policy, ext, actions, unavailable)
	b.AvailableActions = actions
	if len(unavailable) > 0 {
		b.UnavailableReasons = unavailable
	}
	if b.ActiveTurn && req.State == "in_progress" {
		b.AvailableActionsAfterTurn = computeAfterTurnBudgetActions(b, req, policy, ext)
	}
}

func computeAfterTurnBudgetActions(b *domain.RequestReviewBudget, req domain.Request, policy *ReviewPolicy, ext budgetCloseExternalState) []string {
	afterExt := ext
	afterExt.activeTurnErr = ""
	afterExt.blockedExternalClosureReason = ext.blockedExternalClosureReasonAfterTurn
	afterExt.idleUnblockedReason = ext.idleUnblockedReasonAfterTurn
	shadow := *b
	shadow.ActiveTurn = false
	shadow.AvailableActions = nil
	shadow.AvailableActionsAfterTurn = nil
	shadow.UnavailableReasons = nil
	populateBudgetActions(&shadow, req, policy, afterExt)
	return shadow.AvailableActions
}

func appendCloseExternalBudgetAction(
	b *domain.RequestReviewBudget,
	req domain.Request,
	ext budgetCloseExternalState,
	actions []string,
	unavailable map[string]string,
) []string {
	if req.State != "in_progress" {
		unavailable["close_external"] = "request must be in_progress"
		return actions
	}
	if ext.projectArchived {
		unavailable["close_external"] = "project is archived"
		return actions
	}
	if b.CurrentReviewBlockEventID != "" || ext.hasNonReviewBlock {
		if ext.blockedExternalClosureReason != "" {
			unavailable["close_external"] = ext.blockedExternalClosureReason
			return actions
		}
		if !ext.hasExternalCompletion {
			unavailable["close_external"] = "record external-completion first"
			return actions
		}
		return append(actions, "owner_close_external")
	}
	canExhaustedReviewClose := b.ReviewRequired &&
		b.Exhausted &&
		b.ActiveReviewID == "" &&
		b.LatestReviewID != "" &&
		b.LatestReviewState != domain.RequestReviewPassed
	if !canExhaustedReviewClose {
		unavailable["close_external"] = "no active work_blocked assignment"
		return actions
	}
	if ext.idleUnblockedReason != "" {
		unavailable["close_external"] = ext.idleUnblockedReason
		return actions
	}
	if !ext.hasExternalCompletion {
		unavailable["close_external"] = "record external-completion first to close exhausted unblocked request via expected_review_id"
		return actions
	}
	return append(actions, "owner_close_external")
}

func populateOpenBudgetReviewActions(
	b *domain.RequestReviewBudget,
	req domain.Request,
	policy *ReviewPolicy,
	ext budgetCloseExternalState,
	actions []string,
	unavailable map[string]string,
) []string {
	if req.State != "in_progress" {
		unavailable["request_review"] = "request must be in_progress"
		unavailable["review_continue"] = "request must be in_progress"
		unavailable["review_pause"] = "request must be in_progress"
		return actions
	}
	if ext.projectArchived {
		unavailable["request_review"] = "project is archived"
		unavailable["review_continue"] = "project is archived"
		unavailable["review_pause"] = "project is archived"
		return actions
	}
	if ext.canCloseWithPassedReview {
		actions = append(actions, "close")
	}
	switch {
	case req.PlanApprovalPending():
		unavailable["request_review"] = "request plan approval is required before implementation"
		unavailable["review_continue"] = "request plan approval is required before implementation"
		unavailable["review_pause"] = "request plan approval is required before implementation"
	case !b.ReviewRequired:
		unavailable["request_review"] = "revmux review is not enabled for this request"
		unavailable["review_continue"] = "revmux review is not enabled for this request"
		unavailable["review_pause"] = "revmux review is not enabled for this request"
	case b.ActiveReviewID != "":
		unavailable["request_review"] = "request review is already pending or running"
		unavailable["review_continue"] = "request review is already pending or running"
		unavailable["review_pause"] = "request review is already pending or running"
	case !ext.workspaceReady:
		unavailable["request_review"] = "request workspace is not ready"
		unavailable["review_continue"] = "request workspace is not ready"
		actions = appendReviewPauseBudgetActions(b, ext, actions, unavailable)
	case policy != nil && policy.Unavailable:
		unavailable["request_review"] = "trusted revmux review worker is not configured for project"
		unavailable["review_continue"] = "trusted revmux review worker is not configured for project"
		actions = appendReviewPauseBudgetActions(b, ext, actions, unavailable)
	case !b.Exhausted:
		actions = appendNonExhaustedRequestReviewAction(b, req, ext, actions, unavailable)
		unavailable["review_continue"] = "review round budget is not exhausted"
		if b.Pause != nil {
			actions = appendReviewPauseBudgetActions(b, ext, actions, unavailable)
		} else {
			unavailable["review_pause"] = "review round budget is not exhausted"
		}
	default:
		unavailable["request_review"] = fmt.Sprintf("review round limit (%d) reached", b.EffectiveMaxRounds)
		actions = appendExhaustedReviewContinueActions(b, req, ext, actions, unavailable)
		actions = appendReviewPauseBudgetActions(b, ext, actions, unavailable)
	}
	return actions
}

func appendReviewPauseBudgetActions(b *domain.RequestReviewBudget, ext budgetCloseExternalState, actions []string, unavailable map[string]string) []string {
	if b.Pause != nil {
		switch {
		case ext.activeBackgroundWorkErr != "":
			unavailable["review_pause"] = ext.activeBackgroundWorkErr
		case ext.activeTurnErr != "":
			unavailable["review_pause"] = ext.activeTurnErr
		default:
			actions = append(actions, "owner_review_resume")
			if b.Exhausted && !ext.hasNonReviewBlock && !ext.hasNonReviewDecisions {
				actions = append(actions, "owner_review_pause")
			}
		}
		return actions
	}
	switch {
	case !b.Exhausted:
		unavailable["review_pause"] = "review round budget is not exhausted"
	case b.LatestReviewID == "" || b.LatestReviewState == domain.RequestReviewPassed:
		unavailable["review_pause"] = "no non-passed latest review round to pause"
	case ext.hasNonReviewBlock:
		unavailable["review_pause"] = "request is blocked for a non-review reason"
	case ext.hasNonReviewDecisions:
		unavailable["review_pause"] = "owner decisions must be answered"
	case ext.activeBackgroundWorkErr != "":
		unavailable["review_pause"] = ext.activeBackgroundWorkErr
	case ext.activeTurnErr != "":
		unavailable["review_pause"] = ext.activeTurnErr
	default:
		actions = append(actions, "owner_review_pause")
	}
	return actions
}

func appendNonExhaustedRequestReviewAction(b *domain.RequestReviewBudget, req domain.Request, ext budgetCloseExternalState, actions []string, unavailable map[string]string) []string {
	switch {
	case b.Pause != nil:
		unavailable["request_review"] = "request review is paused; resume review pause before requesting a new review"
	case ext.targetAlreadyPassedReview:
		unavailable["request_review"] = "review already passed for current revision and cards"
	case ext.hasUnresolvedDecisions:
		unavailable["request_review"] = "owner decisions must be answered"
	case ext.activeBackgroundWorkErr != "":
		unavailable["request_review"] = ext.activeBackgroundWorkErr
	case ext.hasNonReviewBlock:
		unavailable["request_review"] = "request is blocked pending owner recovery"
	case req.IsDirectMode():
		switch {
		case ext.activeTurnErr != "":
			unavailable["request_review"] = ext.activeTurnErr
		case ext.directUnresolvedTechOp:
			unavailable["request_review"] = "request has an unresolved technical operation on the current card snapshot"
		case !ext.canRetrySameRevision:
			unavailable["request_review"] = "direct-mode owner request-review is only available to retry an incomplete review on the current revision"
		default:
			actions = append(actions, "request_review")
		}
	case b.CurrentReviewBlockEventID != "":
		unavailable["request_review"] = "request is blocked pending owner recovery"
	case ext.coordinatorRequestReviewErr != "":
		unavailable["request_review"] = ext.coordinatorRequestReviewErr
	default:
		actions = append(actions, "request_review")
	}
	return actions
}

func isRetryableIncompleteReviewState(state domain.RequestReviewState) bool {
	return state == domain.RequestReviewError || state == domain.RequestReviewDegraded || state == domain.RequestReviewInterrupted
}

func appendExhaustedReviewContinueActions(b *domain.RequestReviewBudget, req domain.Request, ext budgetCloseExternalState, actions []string, unavailable map[string]string) []string {
	switch {
	case ext.hasNonReviewBlock:
		unavailable["review_continue"] = "request is blocked for a non-review reason"
	case ext.hasNonReviewDecisions:
		unavailable["review_continue"] = "owner decisions must be answered"
	case ext.activeBackgroundWorkErr != "":
		unavailable["review_continue"] = ext.activeBackgroundWorkErr
	case ext.activeTurnErr != "":
		unavailable["review_continue"] = ext.activeTurnErr
	case b.ConsumedRounds > b.EffectiveMaxRounds:
		unavailable["review_continue"] = fmt.Sprintf("consumed rounds (%d) exceed effective limit (%d); raise project max_rounds to continue", b.ConsumedRounds, b.EffectiveMaxRounds)
	case b.OwnerGrantsRemaining <= 0:
		unavailable["review_continue"] = fmt.Sprintf("owner review continuation grant cap (%d) reached", b.MaxOwnerGrantRounds)
	case req.IsDirectMode():
		actions = appendDirectExhaustedReviewContinueActions(b, ext, actions, unavailable)
	case ext.targetAlreadyPassedReview:
		unavailable["review_continue"] = "review already passed for current revision and cards"
	case ext.canRetrySameRevision:
		actions = append(actions, "owner_review_continue_on_new_revision", "owner_review_continue_retry_same_revision")
	default:
		actions = append(actions, "owner_review_continue_on_new_revision")
	}
	return actions
}

func appendDirectExhaustedReviewContinueActions(b *domain.RequestReviewBudget, ext budgetCloseExternalState, actions []string, unavailable map[string]string) []string {
	hardPaused := b.Pause != nil && b.Pause.Mode == domain.ReviewPauseModePaused
	switch ext.directCardState {
	case directBudgetCardAwaitingResubmit:
		unavailable["review_continue"] = "waiting for direct-mode card to be accepted on a new revision"
	case directBudgetCardAcceptedAtPassedRev:
		unavailable["review_continue"] = "latest review already passed on the card's current accepted revision"
	case directBudgetCardAcceptedAtFailedRev:
		if ext.canRetrySameRevision && !ext.directUnresolvedTechOp {
			if hardPaused {
				return append(actions, "owner_review_continue_retry_same_revision")
			}
			return append(actions, "owner_review_continue_retry_same_revision", "owner_rework_card_before_review_continue")
		}
		switch {
		case ext.directUnresolvedTechOp:
			unavailable["review_continue"] = "request has an unresolved technical operation on the current card snapshot"
		case hardPaused:
			unavailable["review_continue"] = "request review is paused (mode=paused); resume or switch to local_rework before reworking the direct-mode card"
			return actions
		case isRetryableIncompleteReviewState(b.LatestReviewState):
			unavailable["review_continue"] = "bound branch tip no longer matches the incomplete review revision; run owner rework (requests move --review-action rework) before review-continue"
		default:
			unavailable["review_continue"] = "direct-mode card is still accepted at failed revision; run owner rework (requests move --review-action rework) so the developer commits a new SHA before review-continue"
		}
		if hardPaused {
			return actions
		}
		return append(actions, "owner_rework_card_before_review_continue")
	default:
		if ext.directUnresolvedTechOp {
			unavailable["review_continue"] = "request has an unresolved technical operation on the current card snapshot"
			return actions
		}
		if ext.candidateTipInvalid {
			unavailable["review_continue"] = "request workspace candidate tip does not match the accepted direct-mode card revision"
			return actions
		}
		return append(actions, "owner_review_continue_on_new_revision")
	}
	return actions
}

func (t *requestTx) buildRequestReviewBudget(hint CandidateRevisionHint, policy *ReviewPolicy) (domain.RequestReviewBudget, error) {
	reviewRequired, err := t.resolvedReviewRequired()
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}
	history, err := t.loadRequestReviews()
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}
	candErrRounds, err := countConsumedCandidateReviewErrorRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}
	grants, err := loadRequestReviewGrantsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}
	grantedExtra := 0
	for _, g := range grants {
		grantedExtra += g.ExtraRounds
	}
	baseMax, err := resolveBudgetBaseMaxRoundsTx(t.ctx, t.tx, t.RequestID, policy, grantedExtra)
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed := len(history) + candRounds
	remaining := max(0, effectiveMax-consumed)
	grantsRemaining := max(0, domain.MaxOwnerReviewExtraRounds-grantedExtra)

	_, activeBlockEventID, _, hasNonReviewBlock, err := lookupActiveReviewBlockTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}
	activePause, err := loadActiveRequestReviewPauseTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}

	budget := domain.RequestReviewBudget{
		RequestID:                  t.RequestID,
		ReviewRequired:             reviewRequired,
		BaseMaxRounds:              baseMax,
		OwnerGrantedRounds:         grantedExtra,
		MaxOwnerGrantRounds:        domain.MaxOwnerReviewExtraRounds,
		OwnerGrantsRemaining:       grantsRemaining,
		EffectiveMaxRounds:         effectiveMax,
		ConsumedRounds:             consumed,
		RemainingRounds:            remaining,
		RequestReviewRounds:        len(history),
		CandidateReviewRounds:      candRounds,
		CandidateReviewErrorRounds: candErrRounds,
		Exhausted:                  consumed >= effectiveMax,
		Pause:                      activePause,
		CurrentReviewBlockEventID:  activeBlockEventID,
		Grants:                     grants,
	}
	populateBudgetReviewCounters(&budget, history)
	if err := t.populateBudgetCandidateAndRangeTx(&budget, history, hint); err != nil {
		return domain.RequestReviewBudget{}, err
	}
	extState, err := t.resolveBudgetCloseExternalState(budget, history, activeBlockEventID, hasNonReviewBlock, hint)
	if err != nil {
		return domain.RequestReviewBudget{}, err
	}
	budget.ActiveTurn = extState.anyActiveTurn
	populateBudgetActions(&budget, t.request, policy, extState)
	return budget, nil
}

func (t *requestTx) populateBudgetCandidateAndRangeTx(b *domain.RequestReviewBudget, history []domain.RequestReview, hint CandidateRevisionHint) error {
	ws, hasWS, err := loadOptionalStoreWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if hasWS && ws.BaseRevision != "" {
		baseRev := ws.BaseRevision
		for _, rv := range history {
			if rv.BaseRevision != "" && rv.BaseRevision != ws.BaseRevision {
				baseRev = rv.BaseRevision
			}
		}
		b.ReviewBaseRevision = baseRev
	}
	if t.request.State == "in_progress" {
		cards, _, allReady, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
		if err != nil {
			return ignoreDomainErr(err)
		}
		if allReady && len(cards) > 0 {
			b.CandidateCardVersions = formatSortedCardVersionRefs(cards)
			if validRevision(hint.Revision) && !hint.Invalid {
				b.CandidateRevision = hint.Revision
			}
		}
	}
	if b.ReviewBaseRevision != "" {
		target := b.CandidateRevision
		if target == "" {
			target = b.LatestHeadRevision
		}
		if target != "" {
			b.ReviewRange = b.ReviewBaseRevision + ".." + target
		}
	}
	return nil
}

func (t *requestTx) resolveBudgetCloseExternalState(budget domain.RequestReviewBudget, history []domain.RequestReview, activeBlockEventID string, hasNonReviewBlock bool, hint CandidateRevisionHint) (budgetCloseExternalState, error) {
	extState := budgetCloseExternalState{
		hasNonReviewBlock:   hasNonReviewBlock,
		candidateTipInvalid: hint.Invalid,
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			extState.projectArchived = true
		} else {
			return budgetCloseExternalState{}, err
		}
	}
	if t.request.State != "in_progress" {
		return extState, nil
	}
	if err := t.populateBudgetRuntimePrerequisitesTx(&extState, budget.LatestReviewID); err != nil {
		return budgetCloseExternalState{}, err
	}
	ws, hasWS, err := loadOptionalStoreWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return budgetCloseExternalState{}, err
	}
	extState.workspaceReady = hasWS && ws.State == RequestWorkspaceReady
	targetPassed, canClose, err := t.evaluatePassedReviewTargetTx(budget, history, activeBlockEventID, extState, ws, hasWS, hint)
	if err != nil {
		return budgetCloseExternalState{}, err
	}
	extState.targetAlreadyPassedReview = targetPassed
	extState.canCloseWithPassedReview = canClose
	if budget.ReviewRequired && budget.ActiveReviewID == "" {
		canRetrySame, retryErr := t.canRetrySameRevisionTx(budget, history, hint)
		if retryErr != nil {
			return budgetCloseExternalState{}, retryErr
		}
		extState.canRetrySameRevision = canRetrySame
		if !t.request.IsDirectMode() && !budget.Exhausted {
			coordErr, cErr := t.coordinatorRequestReviewCandidateErrTx(history, hint)
			if cErr != nil {
				return budgetCloseExternalState{}, cErr
			}
			extState.coordinatorRequestReviewErr = coordErr
		}
	}
	if t.request.IsDirectMode() && budget.Exhausted {
		ds, dsErr := t.resolveDirectBudgetCardState(history, budget.LatestReviewState, budget.LatestHeadRevision)
		if dsErr != nil {
			return budgetCloseExternalState{}, dsErr
		}
		extState.directCardState = ds
	}
	if err := t.populateBudgetExternalClosureReasonsTx(&extState, budget, activeBlockEventID, hasNonReviewBlock); err != nil {
		return budgetCloseExternalState{}, err
	}
	return extState, nil
}

func (t *requestTx) populateBudgetRuntimePrerequisitesTx(extState *budgetCloseExternalState, latestReviewID string) error {
	_, hasExt, err := loadExternalCompletionRowTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	extState.hasExternalCompletion = hasExt
	unresolved, err := t.hasUnresolvedDecisions()
	if err != nil {
		return err
	}
	extState.hasUnresolvedDecisions = unresolved
	if unresolved {
		hasNonReview, err := t.hasOpenNonReviewDecisionsTx(latestReviewID)
		if err != nil {
			return err
		}
		extState.hasNonReviewDecisions = hasNonReview
	}
	bgErr, err := t.budgetActiveBackgroundWorkErrTx()
	if err != nil {
		return err
	}
	extState.activeBackgroundWorkErr = bgErr
	var anyTurn bool
	if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))", t.RequestID).Scan(&anyTurn); err != nil {
		return err
	}
	extState.anyActiveTurn = anyTurn
	turnErr, err := t.budgetActiveTurnErrTx()
	if err != nil {
		return err
	}
	extState.activeTurnErr = turnErr
	if t.request.IsDirectMode() {
		unresolvedOp, err := hasUnresolvedTechOpForDirectRequestTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return err
		}
		extState.directUnresolvedTechOp = unresolvedOp
	}
	return nil
}

func (t *requestTx) hasOpenNonReviewDecisionsTx(latestReviewID string) (bool, error) {
	if !observerUUID(latestReviewID) {
		return t.hasUnresolvedDecisions()
	}
	var totalOpen, matchingReviewOpen int
	err := t.tx.QueryRowContext(t.ctx, `SELECT
 count(*),
 coalesce(sum(CASE WHEN coalesce(json_extract(record,'$.author'),'')='coordinator'
  AND coalesce(json_extract(record,'$.review_id'),'')=? THEN 1 ELSE 0 END), 0)
 FROM request_decisions
 WHERE request_id=? AND json_extract(record,'$.choice')=''`, latestReviewID, t.RequestID).Scan(&totalOpen, &matchingReviewOpen)
	if err != nil {
		return false, err
	}
	// Atomic review-pause / review-continue can resolve at most one pending
	// coordinator decision bound to latestReviewID. Any non-review decision or
	// more than one open review-bound decision blocks atomic resolution.
	return totalOpen > matchingReviewOpen || matchingReviewOpen > 1, nil
}

func (t *requestTx) budgetActiveBackgroundWorkErrTx() (string, error) {
	if open, err := hasOpenCandidateCommitIntentTx(t.ctx, t.tx, t.RequestID); err != nil {
		return "", err
	} else if open {
		return "request has an open candidate commit submission pending finalization", nil
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return "", err
	} else if activeChk {
		return "request acceptance checks are in progress", nil
	}
	if activeOp, err := hasActiveTechOpTx(t.ctx, t.tx, t.RequestID); err != nil {
		return "", err
	} else if activeOp {
		return "request has an active technical operation in progress", nil
	}
	if hasResearchTbl, err := hasTable(t.ctx, t.tx, "request_research_attempts"); err != nil {
		return "", err
	} else if hasResearchTbl {
		var activeResearch bool
		if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_research_attempts WHERE request_id=? AND active=1)", t.RequestID).Scan(&activeResearch); err != nil {
			return "", err
		}
		if activeResearch {
			return "request has active plan research", nil
		}
	}
	return "", nil
}

func (t *requestTx) budgetActiveTurnErrTx() (string, error) {
	query := "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))"
	if !t.request.IsDirectMode() && t.Actor == domain.Coordinator {
		// Coordinator reads show/review-budget during its own running turn to decide
		// whether owner continuation will be available after handing off.
		query = "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant!='coordinator' AND phase IN ('setup','running'))"
	}
	var activeTurn bool
	if err := t.tx.QueryRowContext(t.ctx, query, t.RequestID).Scan(&activeTurn); err != nil {
		return "", err
	}
	if activeTurn {
		return "request has an active ACP turn in progress", nil
	}
	return "", nil
}

func (t *requestTx) populateBudgetExternalClosureReasonsTx(extState *budgetCloseExternalState, budget domain.RequestReviewBudget, activeBlockEventID string, hasNonReviewBlock bool) error {
	if activeBlockEventID != "" || hasNonReviewBlock {
		msg, err := budgetDomainErrMsg(confirmExternalClosureNoActiveWorkTx(t.ctx, t.tx, t.RequestID))
		if err != nil {
			return err
		}
		extState.blockedExternalClosureReason = msg
		if extState.anyActiveTurn {
			afterMsg, err := budgetDomainErrMsg(confirmExternalClosureNoActiveWorkWithOptTx(t.ctx, t.tx, t.RequestID, true))
			if err != nil {
				return err
			}
			extState.blockedExternalClosureReasonAfterTurn = afterMsg
		}
		return nil
	}
	canCheckUnblocked := budget.ReviewRequired &&
		budget.Exhausted &&
		budget.ActiveReviewID == "" &&
		budget.LatestReviewID != "" &&
		budget.LatestReviewState != domain.RequestReviewPassed
	if !canCheckUnblocked {
		return nil
	}
	msg, err := budgetDomainErrMsg(t.checkIdleForUnblockedExternalClosureTx())
	if err != nil {
		return err
	}
	extState.idleUnblockedReason = msg
	if extState.anyActiveTurn {
		afterMsg, err := budgetDomainErrMsg(t.checkIdleForUnblockedExternalClosureWithOptTx(true))
		if err != nil {
			return err
		}
		extState.idleUnblockedReasonAfterTurn = afterMsg
	}
	return nil
}

func budgetDomainErrMsg(err error) (string, error) {
	if err == nil {
		return "", nil
	}
	var dErr *domain.Error
	if errors.As(err, &dErr) {
		return dErr.Message, nil
	}
	return "", err
}

func (t *requestTx) coordinatorRequestReviewCandidateErrTx(history []domain.RequestReview, hint CandidateRevisionHint) (string, error) {
	cards, _, allReady, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err != nil {
		return "", ignoreDomainErr(err)
	}
	if !allReady || len(cards) == 0 {
		return "all cards must be accepted before requesting review", nil
	}
	if hint.Invalid {
		return "request workspace candidate tip is invalid", nil
	}
	candidateRev := resolveCandidateRevisionForBudget(cards, history, hint)
	if candidateRev != "" && hasFailedReviewForHead(history, candidateRev) {
		return "blocking review findings require a new revision before another review", nil
	}
	return "", nil
}

func resolveCandidateRevisionForBudget(cards []domain.VerifiedCard, history []domain.RequestReview, hint CandidateRevisionHint) string {
	if validRevision(hint.Revision) {
		return hint.Revision
	}
	if len(cards) == 1 {
		return cards[0].Revision
	}
	if uniform := uniformVerifiedCardRevision(cards); uniform != "" {
		return uniform
	}
	if len(history) > 0 && slices.Equal(history[len(history)-1].Cards, cards) {
		return history[len(history)-1].HeadRevision
	}
	return ""
}

func uniformVerifiedCardRevision(cards []domain.VerifiedCard) string {
	if len(cards) == 0 || cards[0].Revision == "" {
		return ""
	}
	first := cards[0].Revision
	for _, c := range cards[1:] {
		if c.Revision != first {
			return ""
		}
	}
	return first
}

func (t *requestTx) evaluatePassedReviewTargetTx(
	budget domain.RequestReviewBudget,
	history []domain.RequestReview,
	activeBlockEventID string,
	ext budgetCloseExternalState,
	ws RequestWorkspace,
	hasWS bool,
	hint CandidateRevisionHint,
) (targetPassed, canClose bool, err error) {
	if budget.ActiveReviewID != "" || len(history) == 0 || history[len(history)-1].State != domain.RequestReviewPassed || hint.Invalid || !hasWS || ws.State != RequestWorkspaceReady {
		return false, false, nil
	}
	cards, _, allReady, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err != nil {
		return false, false, ignoreDomainErr(err)
	}
	if !allReady || len(cards) == 0 {
		return false, false, nil
	}
	latest := history[len(history)-1]
	targetRev := latest.HeadRevision
	if validRevision(hint.Revision) {
		targetRev = hint.Revision
	}
	if err := reviewMatchesClosedRequestTx(t.ctx, t.tx, latest, t.RequestID, ws.BaseRevision, targetRev, cards); err != nil {
		return false, false, ignoreDomainErr(err)
	}
	if t.request.IsDirectMode() || t.request.PlanApprovalPending() || activeBlockEventID != "" || ext.hasNonReviewBlock || ext.hasUnresolvedDecisions || ext.activeBackgroundWorkErr != "" {
		return true, false, nil
	}
	if err := t.requireReviewFlowCloseReady(); err != nil {
		return true, false, ignoreDomainErr(err)
	}
	if _, _, err := t.validateCloseAcceptanceChecks(targetRev); err != nil {
		return true, false, ignoreDomainErr(err)
	}
	return true, true, nil
}

func ignoreDomainErr(err error) error {
	var dErr *domain.Error
	if errors.As(err, &dErr) {
		return nil
	}
	return err
}

func (t *requestTx) canRetrySameRevisionTx(budget domain.RequestReviewBudget, history []domain.RequestReview, hint CandidateRevisionHint) (bool, error) {
	if !isRetryableIncompleteReviewState(budget.LatestReviewState) || len(history) == 0 || hint.Invalid {
		return false, nil
	}
	if validRevision(hint.Revision) && hint.Revision != budget.LatestHeadRevision {
		return false, nil
	}
	cards, _, allReady, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err != nil {
		return false, ignoreDomainErr(err)
	}
	if !allReady || len(cards) == 0 {
		return false, nil
	}
	latest := history[len(history)-1]
	if t.request.IsDirectMode() && !slices.Equal(latest.Cards, cards) {
		return false, nil
	}
	if len(cards) == 1 && cards[0].Revision != budget.LatestHeadRevision {
		return false, nil
	}
	return true, nil
}

func (t *requestTx) resolveDirectBudgetCardState(history []domain.RequestReview, latestState domain.RequestReviewState, latestHead string) (directBudgetCardState, error) {
	cards, err := loadAllRequestCardsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return directBudgetCardAwaitingResubmit, err
	}
	if len(cards) != 1 {
		return directBudgetCardAwaitingResubmit, nil
	}
	c := cards[0]
	if c.ReviewStatus != domain.CardReviewStatusAccepted || c.Revision == "" {
		return directBudgetCardAwaitingResubmit, nil
	}
	if hasFailedReviewForHead(history, c.Revision) {
		return directBudgetCardAcceptedAtFailedRev, nil
	}
	if latestHead != "" && latestState != "" && c.Revision == latestHead {
		if latestState == domain.RequestReviewPassed {
			cur := []domain.VerifiedCard{{CardID: c.ID, Version: c.Version, Revision: c.Revision}}
			if len(history) > 0 && slices.Equal(history[len(history)-1].Cards, cur) {
				return directBudgetCardAcceptedAtPassedRev, nil
			}
			return directBudgetCardReadyForNewReview, nil
		}
		return directBudgetCardAcceptedAtFailedRev, nil
	}
	return directBudgetCardReadyForNewReview, nil
}

func (t *requestTx) validateDirectOwnerReviewReworkTx(c domain.RequestCard, in RequestInput, policy *ReviewPolicy) (string, error) {
	if in.ReviewAction != domain.CardReviewActionRework || !domain.CardReviewStage(c.State) {
		return "", requestDenied()
	}
	if !validResultText(in.Reason, 4096, true) {
		return "", domain.Invalid("owner direct rework requires a reason")
	}
	if c.ReviewStatus != domain.CardReviewStatusAccepted || c.Revision == "" {
		return "", domain.Conflict("direct-mode owner rework requires an accepted card at the failed review revision")
	}
	if err := t.checkNoActiveWorkForReviewContinue(); err != nil {
		return "", err
	}
	if unresolved, err := t.hasUnresolvedDecisions(); err != nil {
		return "", err
	} else if unresolved {
		return "", domain.Conflict("owner decisions must be answered")
	}
	blockParticipant, activeBlockID, _, hasNonReviewBlock, err := lookupActiveReviewBlockTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return "", err
	}
	if hasNonReviewBlock {
		return "", domain.Conflict("request is blocked for a non-review reason")
	}
	if activeBlockID != "" && blockParticipant != c.ID {
		return "", domain.Conflict("request is blocked on a different participant")
	}
	if err := t.validateDirectOwnerReworkReviewBudgetTx(c.Revision, policy); err != nil {
		return "", err
	}
	return activeBlockID, nil
}

func (t *requestTx) validateDirectOwnerReworkPauseAndTargetTx(history []domain.RequestReview, cardRevision string) (bool, error) {
	if len(history) == 0 {
		return false, domain.Conflict("no failed review round exists for direct-mode owner rework")
	}
	activePause, err := loadActiveRequestReviewPauseTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return false, err
	}
	if activePause != nil && activePause.Mode == domain.ReviewPauseModePaused {
		return false, domain.Conflict("request review is paused; switch to local_rework or clear pause before requesting rework")
	}
	latest := history[len(history)-1]
	canReworkInLocalPause := activePause != nil &&
		activePause.Mode == domain.ReviewPauseModeLocalRework &&
		latest.State != domain.RequestReviewPassed
	canReworkCard := hasFailedReviewForHead(history, cardRevision) ||
		(isRetryableIncompleteReviewState(latest.State) && latest.HeadRevision == cardRevision) ||
		canReworkInLocalPause
	if !canReworkCard {
		return false, domain.Conflict("direct-mode owner rework is only available when the card's current accepted revision failed a review, stopped incomplete on the latest review, or review pause mode is local_rework")
	}
	return canReworkInLocalPause, nil
}

func (t *requestTx) validateDirectOwnerReworkReviewBudgetTx(cardRevision string, policy *ReviewPolicy) error {
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return err
	}
	if !required {
		return domain.Conflict("revmux review is not enabled for this request")
	}
	history, err := t.loadRequestReviews()
	if err != nil {
		return err
	}
	inLocalRework, err := t.validateDirectOwnerReworkPauseAndTargetTx(history, cardRevision)
	if err != nil {
		return err
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	grantedExtra, err := countReviewGrantRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	baseMax, err := resolveBudgetBaseMaxRoundsTx(t.ctx, t.tx, t.RequestID, policy, grantedExtra)
	if err != nil {
		return err
	}
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed := len(history) + candRounds
	if consumed < effectiveMax {
		return domain.Conflict("review round budget is not exhausted")
	}
	if !inLocalRework {
		if consumed > effectiveMax {
			return domain.Conflict("consumed review rounds exceed effective limit; raise project max_rounds to continue")
		}
		if grantedExtra >= domain.MaxOwnerReviewExtraRounds || effectiveMax >= domain.MaxEffectiveReviewMaxRounds {
			return domain.Conflict("owner review continuation grant limit reached")
		}
	}
	return nil
}

func (t *requestTx) releaseDirectReviewBlockForOwnerReworkTx(cardID, blockEventID, reason string) error {
	if blockEventID != "" {
		res, err := t.tx.ExecContext(t.ctx, `UPDATE acp_assignments
 SET phase='idle', claim='', handed_off=0,
     setup_retry_count=0, setup_retry_after_ms=NULL, setup_missing_model_retries=0
 WHERE request_id=? AND participant=? AND phase='blocked'`, t.RequestID, cardID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return domain.Conflict("review block state changed concurrently")
		}
		if err := recordRequestBlockResolutionTx(t.ctx, t.tx, t.RequestID, blockEventID, cardID, t.now, domain.RequestOwner, "owner_direct_rework"); err != nil {
			return err
		}
		if err := clearParticipantBlockBookkeepingTx(t.ctx, t.tx, t.RequestID, cardID, t.now); err != nil {
			return err
		}
		if err := t.supersedeReviewBlockSignalsForContinue(cardID); err != nil {
			return err
		}
		notice := fmt.Sprintf("Owner authorized direct-mode rework for card %s after exhausted failed review: %s", cardID, strings.TrimSpace(reason))
		if err := postReviewContinueNotice(t.ctx, t.tx, t.RequestID, t.now, notice, true); err != nil {
			return err
		}
	}
	return nil
}

func (t *requestTx) readRequestReviewBudget(hint CandidateRevisionHint, policy *ReviewPolicy) (domain.RequestReviewBudget, error) {
	return t.buildRequestReviewBudget(hint, policy)
}

type validatedReviewContinue struct {
	review            domain.RequestReview
	grant             domain.RequestReviewGrant
	effectiveMaxAfter int
	blockParticipant  string
	blockEventID      string
	activePauseID     string
	decisionAnswer    *validatedAtomicDecisionAnswer
}

func (t *requestTx) checkNoActiveWorkForReviewContinue() error {
	if open, err := hasOpenCandidateCommitIntentTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	} else if open {
		return domain.Conflict("request has an open candidate commit submission pending finalization")
	}
	var activeTurn bool
	if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))", t.RequestID).Scan(&activeTurn); err != nil {
		return err
	}
	if activeTurn {
		return domain.Conflict("request has an active ACP turn in progress")
	}
	if activeRev, err := t.hasActiveReview(); err != nil {
		return err
	} else if activeRev {
		return domain.Conflict("request review is already pending or running")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return err
	} else if activeChk {
		return domain.Conflict("request acceptance checks are in progress")
	}
	if activeOp, err := hasActiveTechOpTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	} else if activeOp {
		return domain.Conflict("request has an active technical operation in progress")
	}
	if hasResearchTbl, err := hasTable(t.ctx, t.tx, "request_research_attempts"); err != nil {
		return err
	} else if hasResearchTbl {
		var activeResearch bool
		if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_research_attempts WHERE request_id=? AND active=1)", t.RequestID).Scan(&activeResearch); err != nil {
			return err
		}
		if activeResearch {
			return domain.Conflict("request has active plan research")
		}
	}
	return nil
}

func (t *requestTx) validateReviewContinueInputs(in RequestInput, policy ReviewPolicy) error {
	if t.Actor != domain.RequestOwner {
		return requestDenied()
	}
	if t.request.State != "in_progress" {
		return domain.Conflict("request must be in progress")
	}
	if t.request.PlanApprovalPending() {
		return domain.Conflict("request plan approval is required before implementation")
	}
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return err
	}
	if !required {
		return domain.Conflict("revmux review is not enabled for this request")
	}
	if !validRevision(in.Revision) || !validResultText(in.Verification, 8192, true) || !validResultText(in.Reason, 8192, true) {
		return domain.Invalid("exact revision, verification and nonempty reason required")
	}
	if in.ExpectedBlockEventID != "" && !observerUUID(in.ExpectedBlockEventID) {
		return domain.Invalid("canonical expected_block_event_id UUID required")
	}
	if in.ExpectedReviewID != "" && !observerUUID(in.ExpectedReviewID) {
		return domain.Invalid("canonical expected_review_id UUID required")
	}
	if in.ExpectedPauseID != "" && !observerUUID(in.ExpectedPauseID) {
		return domain.Invalid("canonical expected_pause_id UUID required")
	}
	if policy.Unavailable {
		return domain.Conflict("trusted revmux review worker is not configured for project")
	}
	if err := t.checkNoActiveWorkForReviewContinue(); err != nil {
		return err
	}
	if t.request.IsDirectMode() {
		if unresolvedOp, err := hasUnresolvedTechOpForDirectRequestTx(t.ctx, t.tx, t.RequestID); err != nil {
			return err
		} else if unresolvedOp {
			return domain.Conflict("request has an unresolved technical operation on the current card snapshot")
		}
	}
	return nil
}

func (t *requestTx) validateReviewContinueBlockCAS(expectedBlockEventID string) (participant, blockEventID string, err error) {
	participant, activeBlockID, _, hasNonReviewBlock, err := lookupActiveReviewBlockTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return "", "", err
	}
	if hasNonReviewBlock {
		return "", "", domain.Conflict("request is blocked for a non-review reason")
	}
	if activeBlockID != "" {
		if expectedBlockEventID == "" {
			return "", "", domain.Conflict("expected_block_event_id required while request is review-blocked")
		}
		if expectedBlockEventID != activeBlockID {
			return "", "", domain.Conflict("expected_block_event_id does not match current review block")
		}
		return participant, activeBlockID, nil
	}
	if expectedBlockEventID != "" {
		return "", "", domain.Conflict("expected_block_event_id is stale or no longer active")
	}
	return "", "", nil
}

type reviewContinueBudgetCheck struct {
	history      []domain.RequestReview
	grants       []domain.RequestReviewGrant
	effectiveMax int
	effectiveIn  RequestInput
}

func (t *requestTx) validateReviewContinueBudgetAndTarget(in RequestInput, policy ReviewPolicy) (reviewContinueBudgetCheck, error) {
	history, err := t.loadRequestReviews()
	if err != nil {
		return reviewContinueBudgetCheck{}, err
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return reviewContinueBudgetCheck{}, err
	}
	grants, err := loadRequestReviewGrantsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return reviewContinueBudgetCheck{}, err
	}
	grantedExtra := 0
	for _, g := range grants {
		grantedExtra += g.ExtraRounds
	}
	effectiveMax := min(policy.MaxRounds+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed := len(history) + candRounds
	if consumed < effectiveMax {
		return reviewContinueBudgetCheck{}, domain.Conflict("review round budget is not exhausted; use normal request-review")
	}
	if consumed > effectiveMax {
		return reviewContinueBudgetCheck{}, domain.Conflict("consumed review rounds exceed effective limit; raise project max_rounds to continue")
	}
	if grantedExtra >= domain.MaxOwnerReviewExtraRounds || effectiveMax >= domain.MaxEffectiveReviewMaxRounds {
		return reviewContinueBudgetCheck{}, domain.Conflict("owner review continuation grant limit reached")
	}
	if in.ExpectedReviewID != "" && (len(history) == 0 || history[len(history)-1].ID != in.ExpectedReviewID) {
		return reviewContinueBudgetCheck{}, domain.Conflict("expected_review_id does not match latest review round")
	}
	effectiveIn := in
	if len(history) > 0 {
		latest := history[len(history)-1]
		if latest.HeadRevision == in.Revision &&
			(latest.State == domain.RequestReviewDegraded || latest.State == domain.RequestReviewError || latest.State == domain.RequestReviewInterrupted) {
			if in.ExpectedReviewID != latest.ID {
				return reviewContinueBudgetCheck{}, domain.Conflict("expected_review_id matching latest incomplete review is required to re-run the same revision")
			}
			effectiveIn.RetryOf = latest.ID
		}
	}
	return reviewContinueBudgetCheck{
		history:      history,
		grants:       grants,
		effectiveMax: effectiveMax,
		effectiveIn:  effectiveIn,
	}, nil
}

func (t *requestTx) validateReviewContinue(in RequestInput, ws RequestWorkspace, hasWS bool, policy ReviewPolicy) (validatedReviewContinue, error) {
	policy = policy.normalized()
	if err := t.validateReviewContinueInputs(in, policy); err != nil {
		return validatedReviewContinue{}, err
	}
	cards, err := t.verifiedCards(in)
	if err != nil {
		return validatedReviewContinue{}, err
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return validatedReviewContinue{}, domain.Conflict("request workspace is not ready")
	}
	blockParticipant, activeBlockID, err := t.validateReviewContinueBlockCAS(in.ExpectedBlockEventID)
	if err != nil {
		return validatedReviewContinue{}, err
	}
	activePauseID, err := t.validateReviewContinuePauseCAS(in.ExpectedPauseID)
	if err != nil {
		return validatedReviewContinue{}, err
	}
	chk, err := t.validateReviewContinueBudgetAndTarget(in, policy)
	if err != nil {
		return validatedReviewContinue{}, err
	}
	latestRevID := ""
	if len(chk.history) > 0 {
		latestRevID = chk.history[len(chk.history)-1].ID
	}
	decAns, err := t.validateAtomicReviewDecisionAnswerTx(in.DecisionID, in.Choice, in.ResponderKind, latestRevID)
	if err != nil {
		return validatedReviewContinue{}, err
	}
	excludeDecID := ""
	if decAns != nil {
		excludeDecID = decAns.decision.ID
	}
	unresolved, err := t.hasOtherUnresolvedDecisionsTx(excludeDecID)
	if err != nil {
		return validatedReviewContinue{}, err
	}
	if unresolved {
		return validatedReviewContinue{}, domain.Conflict("owner decisions must be answered")
	}
	baseRev, err := resolveReviewBaseRevisionTx(t.ctx, t.tx, t.RequestID, ws, chk.effectiveIn, chk.history)
	if err != nil {
		return validatedReviewContinue{}, err
	}
	cycle, err := resolveReviewCycleAndRetry(baseRev, chk.effectiveIn, cards, chk.history, t.request.IsDirectMode())
	if err != nil {
		return validatedReviewContinue{}, err
	}
	profile, task, run := selectReviewProfileAndName(t.RequestID, cycle, chk.effectiveIn.RetryOf, chk.history, policy)
	rvID := uuid.NewV4().String()
	rv := domain.RequestReview{
		ID:           rvID,
		RequestID:    t.RequestID,
		Round:        len(chk.history) + 1,
		Cycle:        cycle,
		RevmuxTask:   task,
		RevmuxRun:    run,
		Profile:      profile,
		State:        domain.RequestReviewPending,
		BaseRevision: baseRev,
		HeadRevision: in.Revision,
		Cards:        cards,
		Verification: in.Verification,
		RequestedBy:  domain.RequestOwner,
		RetryOf:      chk.effectiveIn.RetryOf,
		Findings:     []domain.RequestReviewFinding{},
		CreatedAt:    t.now,
	}
	grant := domain.RequestReviewGrant{
		ID:                   uuid.NewV4().String(),
		RequestID:            t.RequestID,
		GrantNo:              len(chk.grants) + 1,
		ExtraRounds:          1,
		TargetRevision:       in.Revision,
		ExpectedBlockEventID: activeBlockID,
		ExpectedReviewID:     in.ExpectedReviewID,
		Reason:               strings.TrimSpace(in.Reason),
		GrantedBy:            domain.RequestOwner,
		ReviewID:             rvID,
		GrantedAt:            t.now,
	}
	return validatedReviewContinue{
		review:            rv,
		grant:             grant,
		effectiveMaxAfter: chk.effectiveMax + 1,
		blockParticipant:  blockParticipant,
		blockEventID:      activeBlockID,
		activePauseID:     activePauseID,
		decisionAnswer:    decAns,
	}, nil
}

func (t *requestTx) validateReviewContinuePauseCAS(expectedPauseID string) (string, error) {
	activePause, err := loadActiveRequestReviewPauseTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return "", err
	}
	if activePause != nil {
		if expectedPauseID == "" {
			return "", domain.Conflict("expected_pause_id required while request review pause is active")
		}
		if expectedPauseID != activePause.PauseID {
			return "", domain.Conflict("expected_pause_id does not match current review pause")
		}
		return activePause.PauseID, nil
	}
	if expectedPauseID != "" {
		return "", domain.Conflict("expected_pause_id is stale or no active review pause exists")
	}
	return "", nil
}

func (t *requestTx) planReviewContinueAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool, policy *ReviewPolicy) (RequestMutationPlan, error) {
	var p ReviewPolicy
	if policy != nil {
		p = *policy
	}
	v, err := t.validateReviewContinue(in, ws, hasWS, p)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp: true,
		Action:           "review-continue",
		ProjectID:        t.request.ProjectID,
		ProjectRoot:      projectRoot,
		Workspace:        ws,
		CloseCards:       v.review.Cards,
	}, nil
}

func (t *requestTx) releaseReviewBlockForContinueTx(participant, blockEventID string) error {
	res, err := t.tx.ExecContext(t.ctx, `UPDATE acp_assignments
 SET phase='idle', claim='', handed_off=0,
     setup_retry_count=0, setup_retry_after_ms=NULL, setup_missing_model_retries=0
 WHERE request_id=? AND participant=? AND phase='blocked'`, t.RequestID, participant)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.Conflict("review block state changed concurrently")
	}
	if err := recordRequestBlockResolutionTx(t.ctx, t.tx, t.RequestID, blockEventID, participant, t.now, domain.RequestOwner, "review_continue"); err != nil {
		return err
	}
	return clearParticipantBlockBookkeepingTx(t.ctx, t.tx, t.RequestID, participant, t.now)
}

func (t *requestTx) persistReviewGrantAndRound(v validatedReviewContinue) error {
	if _, err := t.tx.ExecContext(t.ctx, "UPDATE work_requests SET review_required=1 WHERE id=?", t.RequestID); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO request_review_grants(
 id,request_id,grant_no,extra_rounds,target_revision,expected_block_event_id,expected_review_id,reason,granted_by,review_id,granted_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		v.grant.ID, v.grant.RequestID, v.grant.GrantNo, v.grant.ExtraRounds, v.grant.TargetRevision,
		v.grant.ExpectedBlockEventID, v.grant.ExpectedReviewID, v.grant.Reason, v.grant.GrantedBy,
		v.grant.ReviewID, v.grant.GrantedAt); err != nil {
		return err
	}
	cardsJSON, err := json.Marshal(v.review.Cards)
	if err != nil {
		return err
	}
	recordJSON, err := json.Marshal(v.review)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,retry_of,claim,max_rounds,record
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,'',?,?)`,
		v.review.ID, v.review.RequestID, v.review.Round, v.review.Cycle, v.review.RevmuxTask, v.review.RevmuxRun,
		v.review.Profile, string(v.review.State), v.review.BaseRevision, v.review.HeadRevision, string(cardsJSON),
		v.review.Verification, v.review.RetryOf, v.effectiveMaxAfter, string(recordJSON))
	return err
}

func (t *requestTx) supersedeReviewBlockSignalsForContinue(blockParticipant string) error {
	if err := supersedeReviewBlockNotificationsTx(t.ctx, t.tx, t.RequestID, t.now, domain.NotificationSupersededReviewSuperseded); err != nil {
		return err
	}
	if err := supersedeReviewBlockReactionsTx(t.ctx, t.tx, t.RequestID, t.now, domain.BlockReactionSupersededReviewSuperseded); err != nil {
		return err
	}
	if err := supersedeReviewBlockCallbacksTx(t.ctx, t.tx, t.RequestID, t.now, domain.CallbackSupersededReviewSuperseded); err != nil {
		return err
	}
	if blockParticipant == "" {
		return nil
	}
	if err := supersedeParticipantBlockNotificationsTx(t.ctx, t.tx, t.RequestID, blockParticipant, t.now, domain.NotificationSupersededBlockCleared); err != nil {
		return err
	}
	if err := supersedeParticipantBlockReactionsTx(t.ctx, t.tx, t.RequestID, blockParticipant, t.now, domain.BlockReactionSupersededBlockCleared); err != nil {
		return err
	}
	return supersedeParticipantBlockCallbacksTx(t.ctx, t.tx, t.RequestID, blockParticipant, t.now, domain.CallbackSupersededBlockCleared)
}

func postReviewContinueNotice(ctx context.Context, tx *sql.Tx, requestID, now, text string, releasedBlock bool) error {
	note := domain.ChannelMessage{
		ID:        uuid.NewV4().String(),
		RequestID: requestID,
		Author:    "arteld",
		Recipient: domain.RequestOwner,
		Text:      text,
		CreatedAt: now,
	}
	t := requestTx{ctx: ctx, tx: tx}
	if releasedBlock {
		return t.write("INSERT INTO request_channel(record,id,request_id,released_block) VALUES(?,?,?,1)", note, note.ID, requestID)
	}
	return t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", note, note.ID, requestID)
}

func (t *requestTx) continueRequestReview(in RequestInput, guard *RequestCommitGuard) (domain.RequestReviewContinueResult, error) {
	var policy ReviewPolicy
	if guard != nil && guard.ReviewPolicy != nil {
		policy = *guard.ReviewPolicy
	}
	ws, hasWS, err := loadOptionalStoreWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestReviewContinueResult{}, err
	}
	v, err := t.validateReviewContinue(in, ws, hasWS, policy)
	if err != nil {
		return domain.RequestReviewContinueResult{}, err
	}
	if guard != nil && len(guard.ExpectedCloseCards) > 0 && !slices.Equal(v.review.Cards, guard.ExpectedCloseCards) {
		return domain.RequestReviewContinueResult{}, domain.Conflict("request cards changed during revision verification")
	}
	var answeredDec *domain.RequestDecision
	if v.decisionAnswer != nil {
		answeredDec, err = t.applyAtomicReviewDecisionAnswerTx(v.decisionAnswer)
		if err != nil {
			return domain.RequestReviewContinueResult{}, err
		}
	}
	if v.blockEventID != "" && v.blockParticipant != "" {
		if err := t.releaseReviewBlockForContinueTx(v.blockParticipant, v.blockEventID); err != nil {
			return domain.RequestReviewContinueResult{}, err
		}
	}
	if err := t.clearExpectedReviewPauseTx(v.activePauseID); err != nil {
		return domain.RequestReviewContinueResult{}, err
	}
	if err := t.persistReviewGrantAndRound(v); err != nil {
		return domain.RequestReviewContinueResult{}, err
	}
	if err := t.supersedeReviewBlockSignalsForContinue(v.blockParticipant); err != nil {
		return domain.RequestReviewContinueResult{}, err
	}
	notice := fmt.Sprintf(
		"Owner granted review continuation #%d (+1 round; effective limit %d) for revision %s (round %d, review %s).",
		v.grant.GrantNo, v.effectiveMaxAfter, v.grant.TargetRevision, v.review.Round, v.review.ID,
	)
	if err := postReviewContinueNotice(t.ctx, t.tx, t.RequestID, t.now, notice, v.blockEventID != ""); err != nil {
		return domain.RequestReviewContinueResult{}, err
	}
	pCopy := policy.normalized()
	budget, err := t.buildRequestReviewBudget(CandidateRevisionHint{Revision: v.review.HeadRevision}, &pCopy)
	if err != nil {
		return domain.RequestReviewContinueResult{}, err
	}
	return domain.RequestReviewContinueResult{
		Grant:    v.grant,
		Review:   v.review,
		Budget:   budget,
		Decision: answeredDec,
	}, nil
}
