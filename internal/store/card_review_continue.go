package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func loadCardReviewPauseTx(ctx context.Context, tx *sql.Tx, cardID string) (*domain.CardReviewPause, error) {
	hasTbl, err := hasTable(ctx, tx, "card_review_pauses")
	if err != nil || !hasTbl {
		return nil, err
	}
	var p domain.CardReviewPause
	err = tx.QueryRowContext(ctx, `SELECT pause_id,request_id,card_id,review_id,mode,reason,paused_by,paused_at,updated_at
 FROM card_review_pauses WHERE card_id=?`, cardID).Scan(
		&p.PauseID, &p.RequestID, &p.CardID, &p.ReviewID, &p.Mode, &p.Reason, &p.PausedBy, &p.PausedAt, &p.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func loadActiveCardReviewPauseTx(ctx context.Context, tx *sql.Tx, cardID string) (*domain.CardReviewPause, error) {
	pause, err := loadCardReviewPauseTx(ctx, tx, cardID)
	if err != nil || pause == nil {
		return nil, err
	}
	var latestID, latestState string
	err = tx.QueryRowContext(ctx, `SELECT id, state FROM card_reviews WHERE card_id=? ORDER BY round DESC LIMIT 1`, cardID).Scan(&latestID, &latestState)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if latestID != pause.ReviewID ||
		latestState == string(domain.RequestReviewPassed) ||
		latestState == string(domain.RequestReviewPending) ||
		latestState == string(domain.RequestReviewRunning) {
		return nil, nil
	}
	return pause, nil
}

func cardReviewBlockSourceActiveByReviewIDTx(ctx context.Context, tx *sql.Tx, requestID, participant, reviewID, eventID string) (found, active bool, err error) {
	if reviewID == "" {
		return false, false, nil
	}
	hasTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasTbl {
		return false, false, err
	}
	var cardID string
	err = tx.QueryRowContext(ctx, "SELECT card_id FROM card_reviews WHERE request_id=? AND id=?", requestID, reviewID).Scan(&cardID)
	if errors.Is(err, sql.ErrNoRows) {
		return cardRepeatStopBlockSourceActiveByReviewIDTx(ctx, tx, requestID, participant, reviewID, eventID)
	}
	if err != nil {
		return false, false, err
	}
	var latestID, latestState string
	err = tx.QueryRowContext(ctx, "SELECT id, state FROM card_reviews WHERE request_id=? AND card_id=? ORDER BY round DESC LIMIT 1", requestID, cardID).Scan(&latestID, &latestState)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if latestID != reviewID || !domain.ValidRequestBlockReviewState(latestState) {
		return true, false, nil
	}
	// A degraded card review below round limit emits a participantless work_blocked
	// alert without blocking the card assignment; it stays active while that exact
	// round remains the card's latest round in degraded state.
	if participant == "" {
		return true, latestState == string(domain.RequestReviewDegraded), nil
	}
	if participant != cardID {
		return true, false, nil
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')", requestID, cardID).Scan(&blocked); err != nil || !blocked {
		return true, false, err
	}
	origin, err := lookupLatestParticipantBlockOriginTx(ctx, tx, requestID, cardID)
	if err != nil {
		return true, false, err
	}
	if origin.Known {
		return true, origin.BlockSource == domain.RequestBlockSourceReview && origin.ReviewID == reviewID && (eventID == "" || origin.EventID == eventID), nil
	}
	return true, true, nil
}

func cardRepeatStopBlockSourceActiveByReviewIDTx(ctx context.Context, tx *sql.Tx, requestID, participant, reviewID, eventID string) (found, active bool, err error) {
	hasStops, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil || !hasStops {
		return false, false, err
	}
	var cardID, stopState string
	err = tx.QueryRowContext(ctx, "SELECT card_id, state FROM card_review_repeat_stops WHERE request_id=? AND review_id=?", requestID, reviewID).Scan(&cardID, &stopState)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if stopState != domain.CardReviewRepeatStopActive || participant != cardID {
		return true, false, nil
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')", requestID, cardID).Scan(&blocked); err != nil || !blocked {
		return true, false, err
	}
	origin, err := lookupLatestParticipantBlockOriginTx(ctx, tx, requestID, cardID)
	if err != nil {
		return true, false, err
	}
	if origin.Known {
		return true, origin.BlockSource == domain.RequestBlockSourceReview && origin.ReviewID == reviewID && (eventID == "" || origin.EventID == eventID), nil
	}
	return true, true, nil
}

// lookupActiveCardReviewBlockTx inspects ONLY cardID's assignment block status
// so a sibling card's block never interferes with cardID's review budget or +1 grant.
func lookupActiveCardReviewBlockTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (blockEventID, reviewID string, hasNonReviewBlock bool, err error) {
	hasACP, err := hasTable(ctx, tx, "acp_assignments")
	if err != nil || !hasACP {
		return "", "", false, err
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')", requestID, cardID).Scan(&blocked); err != nil {
		return "", "", false, err
	}
	if !blocked {
		return "", "", false, nil
	}
	origin, err := lookupLatestParticipantBlockOriginTx(ctx, tx, requestID, cardID)
	if err != nil {
		return "", "", false, err
	}
	if !origin.Known || origin.EventID == "" {
		return "", "", true, nil
	}
	if origin.BlockSource == domain.RequestBlockSourceReview && origin.ReviewID != "" {
		found, active, err := cardReviewBlockSourceActiveByReviewIDTx(ctx, tx, requestID, cardID, origin.ReviewID, origin.EventID)
		if err != nil {
			return "", "", false, err
		}
		if !found || !active {
			return "", "", true, nil
		}
		return origin.EventID, origin.ReviewID, false, nil
	}
	if origin.BlockSource == domain.RequestBlockSourceACP && origin.ReasonCode == domain.RequestBlockReasonReviewRoundLimit {
		active, err := acpBlockReactionSourceActiveTx(ctx, tx, domain.BlockReaction{
			RequestID:   requestID,
			EventID:     origin.EventID,
			BlockSource: domain.RequestBlockSourceACP,
			Participant: cardID,
		})
		if err != nil {
			return "", "", false, err
		}
		if !active {
			return "", "", true, nil
		}
		return origin.EventID, "", false, nil
	}
	return "", "", true, nil
}

func resolveCardBudgetBaseMaxRoundsTx(history []domain.CardReview, policy *ReviewPolicy, grantedExtra int) int {
	if policy != nil && policy.MaxRounds > 0 {
		return normalizeReviewMaxRounds(policy.MaxRounds)
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].MaxRounds > 0 {
			base := history[i].MaxRounds - grantedExtra
			if base < 1 {
				base = history[i].MaxRounds
			}
			return normalizeReviewMaxRounds(base)
		}
	}
	return DefaultReviewMaxRounds
}

func populateCardBudgetCounters(b *domain.CardReviewBudget, history []domain.CardReview) {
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

func (t *requestTx) buildCardReviewBudget(cardID string, policy *ReviewPolicy) (domain.CardReviewBudget, error) {
	c, err := t.card(cardID)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	reviewRequired, err := t.resolvedReviewRequired()
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	history, err := loadCardReviewsTx(t.ctx, t.tx, t.RequestID, cardID)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID, cardID)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	candErrRounds, err := countCardConsumedCandidateReviewErrorRoundsTx(t.ctx, t.tx, t.RequestID, cardID)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	grants, err := loadCardReviewGrantsTx(t.ctx, t.tx, cardID)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	grantedExtra := 0
	for _, g := range grants {
		grantedExtra += g.ExtraRounds
	}
	baseMax := resolveCardBudgetBaseMaxRoundsTx(history, policy, grantedExtra)
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed := len(history) + candRounds
	remaining := max(0, effectiveMax-consumed)
	grantsRemaining := max(0, domain.MaxOwnerReviewExtraRounds-grantedExtra)

	activeBlockEventID, _, hasNonReviewBlock, err := lookupActiveCardReviewBlockTx(t.ctx, t.tx, t.RequestID, cardID)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	activePause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, cardID)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	activeRepeatStop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, cardID)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	var activeTurn bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase IN ('setup','running')
)`, t.RequestID, cardID).Scan(&activeTurn); err != nil {
		return domain.CardReviewBudget{}, err
	}

	b := domain.CardReviewBudget{
		RequestID:                  t.RequestID,
		CardID:                     cardID,
		ReviewRequired:             reviewRequired && c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindGit,
		BaseMaxRounds:              baseMax,
		OwnerGrantedRounds:         grantedExtra,
		MaxOwnerGrantRounds:        domain.MaxOwnerReviewExtraRounds,
		OwnerGrantsRemaining:       grantsRemaining,
		EffectiveMaxRounds:         effectiveMax,
		ConsumedRounds:             consumed,
		RemainingRounds:            remaining,
		CardReviewRounds:           len(history),
		CandidateReviewRounds:      candRounds,
		CandidateReviewErrorRounds: candErrRounds,
		Exhausted:                  consumed >= effectiveMax,
		Pause:                      activePause,
		RepeatStop:                 activeRepeatStop,
		ActiveTurn:                 activeTurn,
		CurrentReviewBlockEventID:  activeBlockEventID,
		Grants:                     grants,
	}
	populateCardBudgetCounters(&b, history)
	t.populateCardBudgetCandidateRangeTx(&b, cardID)
	candState, err := t.inspectCardBudgetCandidateReviewEligibilityTx(c, &b, history)
	if err != nil {
		return domain.CardReviewBudget{}, err
	}
	populateCardBudgetActions(&b, t.request, policy, hasNonReviewBlock, candState)
	return b, nil
}

type cardBudgetCandidateEligibility struct {
	alreadyAccepted  bool
	alreadyPassed    bool
	needsNewRevision bool
}

func (t *requestTx) inspectCardBudgetCandidateReviewEligibilityTx(c domain.RequestCard, b *domain.CardReviewBudget, history []domain.CardReview) (cardBudgetCandidateEligibility, error) {
	var out cardBudgetCandidateEligibility
	if c.State == "done" || c.State == "pull_request" {
		out.alreadyAccepted = true
	} else if st, hasSt, err := loadCardResultStateTx(t.ctx, t.tx, c.ID); err != nil {
		return out, err
	} else if hasSt && st.AcceptanceState == domain.CardAcceptanceStateAccepted {
		out.alreadyAccepted = true
	}
	if b.CandidateRevision == "" {
		return out, nil
	}
	if latestReviewPassedForCandidate(history, b.CandidateResultVersion, b.CandidateRevision) {
		out.alreadyPassed = true
	}
	if hasFailedCardReviewForHead(history, b.CandidateRevision) {
		out.needsNewRevision = true
		return out, nil
	}
	stoppedHead, err := hasRepeatStopForCardHeadTx(t.ctx, t.tx, c.ID, b.CandidateRevision)
	if err != nil {
		return out, err
	}
	out.needsNewRevision = stoppedHead
	return out, nil
}

func latestReviewPassedForCandidate(history []domain.CardReview, resultVersion int64, headRevision string) bool {
	if len(history) == 0 {
		return false
	}
	latest := history[len(history)-1]
	if latest.State != domain.RequestReviewPassed || latest.HeadRevision != headRevision {
		return false
	}
	return resultVersion == 0 || latest.ResultVersion == resultVersion
}

func (t *requestTx) populateCardBudgetCandidateRangeTx(b *domain.CardReviewBudget, cardID string) {
	if latestRes, hasRes, rErr := loadLatestCardResultTx(t.ctx, t.tx, t.RequestID, cardID); rErr == nil && hasRes {
		b.CandidateResultVersion = latestRes.ResultVersion
		b.CandidateRevision = latestRes.HeadRevision
		b.ReviewBaseRevision = latestRes.BaseRevision
	}
	if b.ReviewBaseRevision == "" {
		if ws, hasWS, wsErr := loadCardWorkspace(t.ctx, t.tx, cardID); wsErr == nil && hasWS {
			b.ReviewBaseRevision = ws.BaseRevision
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
}

func populateCardBudgetActions(b *domain.CardReviewBudget, req domain.Request, policy *ReviewPolicy, hasNonReviewBlock bool, cand cardBudgetCandidateEligibility) {
	if reason := cardBudgetEarlyUnavailableReason(b, req, cand); reason != "" {
		b.AvailableActions = []string{}
		b.UnavailableReasons = map[string]string{
			"request_review":  reason,
			"review_continue": reason,
			"review_pause":    reason,
		}
		return
	}
	actions := []string{}
	unavailable := map[string]string{}
	actions = appendCardReviewBudgetCoreActions(actions, unavailable, b, policy, hasNonReviewBlock, cand)
	actions = appendCardReviewBudgetPauseActions(actions, unavailable, b, hasNonReviewBlock)
	actions = appendCardReviewBudgetRepeatStopActions(actions, unavailable, b, hasNonReviewBlock)
	b.AvailableActions = actions
	if len(unavailable) > 0 {
		b.UnavailableReasons = unavailable
	}
}

func cardBudgetEarlyUnavailableReason(b *domain.CardReviewBudget, req domain.Request, cand cardBudgetCandidateEligibility) string {
	switch {
	case domain.IsRequestClosed(req.State):
		return "request is closed"
	case !b.ReviewRequired && b.RepeatStop == nil && (cand.alreadyAccepted || !cand.needsNewRevision):
		return "revmux review is not enabled for this card"
	case b.ActiveReviewID != "":
		return "card review is already pending or running"
	default:
		return ""
	}
}

func appendCardReviewBudgetCoreActions(actions []string, unavailable map[string]string, b *domain.CardReviewBudget, policy *ReviewPolicy, hasNonReviewBlock bool, cand cardBudgetCandidateEligibility) []string {
	switch {
	case !b.ReviewRequired:
		unavailable["request_review"] = "revmux review is not enabled for this card"
		unavailable["review_continue"] = "revmux review is not enabled for this card"
		if b.RepeatStop == nil && !b.ActiveTurn && !hasNonReviewBlock && b.CurrentReviewBlockEventID == "" && !cand.alreadyAccepted && cand.needsNewRevision {
			actions = append(actions, "rework_and_resubmit_new_revision")
		}
	case policy != nil && policy.Unavailable:
		unavailable["request_review"] = "trusted revmux review worker is not configured for project"
		unavailable["review_continue"] = "trusted revmux review worker is not configured for project"
	case !b.Exhausted:
		actions = appendNonExhaustedCardBudgetActions(actions, unavailable, b, hasNonReviewBlock, cand)
		unavailable["review_continue"] = "card review round budget is not exhausted"
	default:
		unavailable["request_review"] = fmt.Sprintf("card review round limit (%d) reached", b.EffectiveMaxRounds)
		actions = appendExhaustedCardBudgetActions(actions, unavailable, b, hasNonReviewBlock)
	}
	return actions
}

func appendNonExhaustedCardBudgetActions(actions []string, unavailable map[string]string, b *domain.CardReviewBudget, hasNonReviewBlock bool, cand cardBudgetCandidateEligibility) []string {
	switch {
	case b.RepeatStop != nil:
		unavailable["request_review"] = "card review stopped after repeated findings; clear repeat stop via review-repeat-clear before requesting review"
	case b.Pause != nil:
		unavailable["request_review"] = "card review is paused"
	case b.ActiveTurn:
		unavailable["request_review"] = "card has an active ACP turn in progress"
	case hasNonReviewBlock || b.CurrentReviewBlockEventID != "":
		unavailable["request_review"] = "card is blocked pending owner recovery"
	case cand.alreadyAccepted:
		unavailable["request_review"] = "card result is already accepted; request rework before requesting another review"
	case b.CandidateRevision == "":
		unavailable["request_review"] = "card has no submitted candidate revision"
	case cand.alreadyPassed:
		unavailable["request_review"] = "card review already passed for current candidate revision"
	case cand.needsNewRevision:
		unavailable["request_review"] = "blocking review findings require rework and resubmission on a new revision before requesting another card review"
		actions = append(actions, "rework_and_resubmit_new_revision")
	default:
		actions = append(actions, "request_review")
	}
	return actions
}

func appendExhaustedCardBudgetActions(actions []string, unavailable map[string]string, b *domain.CardReviewBudget, hasNonReviewBlock bool) []string {
	switch {
	case b.RepeatStop != nil:
		unavailable["review_continue"] = "card review repeat stop is active; clear repeat stop via review-repeat-clear first"
	case hasNonReviewBlock:
		unavailable["review_continue"] = "card is blocked for a non-review reason"
	case b.ActiveTurn:
		unavailable["review_continue"] = "card has an active ACP turn in progress"
	case b.ConsumedRounds > b.EffectiveMaxRounds:
		unavailable["review_continue"] = fmt.Sprintf("consumed rounds (%d) exceed effective limit (%d)", b.ConsumedRounds, b.EffectiveMaxRounds)
	case b.OwnerGrantsRemaining <= 0:
		unavailable["review_continue"] = fmt.Sprintf("owner review continuation grant cap (%d) reached", b.MaxOwnerGrantRounds)
	case isRetryableIncompleteReviewState(b.LatestReviewState):
		actions = append(actions, "owner_review_continue_on_new_revision", "owner_review_continue_retry_same_revision")
	default:
		actions = append(actions, "owner_review_continue_on_new_revision")
	}
	return actions
}

func appendCardReviewBudgetPauseActions(actions []string, unavailable map[string]string, b *domain.CardReviewBudget, hasNonReviewBlock bool) []string {
	switch {
	case !b.ReviewRequired:
		unavailable["review_pause"] = "revmux review is not enabled for this card"
	case b.RepeatStop != nil:
		unavailable["review_pause"] = "card review repeat stop is active; clear repeat stop via review-repeat-clear first"
	case b.Pause != nil && !b.ActiveTurn:
		actions = append(actions, "owner_review_resume")
		if b.Exhausted && !hasNonReviewBlock {
			actions = append(actions, "owner_review_pause")
		}
	case b.Pause != nil:
		unavailable["review_pause"] = "card has an active ACP turn in progress"
	case b.Exhausted && b.LatestReviewID != "" && b.LatestReviewState != domain.RequestReviewPassed && !hasNonReviewBlock && !b.ActiveTurn:
		actions = append(actions, "owner_review_pause")
	default:
		if _, set := unavailable["review_pause"]; !set {
			unavailable["review_pause"] = "card review pause unavailable"
		}
	}
	return actions
}

func appendCardReviewBudgetRepeatStopActions(actions []string, unavailable map[string]string, b *domain.CardReviewBudget, hasNonReviewBlock bool) []string {
	if b.RepeatStop == nil {
		return actions
	}
	switch {
	case b.ActiveTurn:
		unavailable["review_repeat_clear"] = "card has an active ACP turn in progress"
	case hasNonReviewBlock:
		unavailable["review_repeat_clear"] = "card is blocked for a non-review reason"
	default:
		actions = append(actions, "owner_review_repeat_clear")
	}
	return actions
}

type validatedCardReviewContinue struct {
	review         domain.CardReview
	grant          domain.CardReviewGrant
	cardWS         RequestWorkspace
	depRevs        []string
	blockEventID   string
	activePauseID  string
	decisionAnswer *validatedAtomicDecisionAnswer
}

func (t *requestTx) validateCardReviewContinueInputs(in RequestInput, policy ReviewPolicy) error {
	if t.Actor != domain.RequestOwner {
		return requestDenied()
	}
	if !t.request.UsesTaskResult() {
		return domain.Conflict("per-card review continuation requires task_result_v1 protocol")
	}
	if t.request.State != "in_progress" {
		return domain.Conflict("request must be in progress")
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
	if in.ExpectedResultVersion < 1 {
		return domain.Invalid("expected_result_version >= 1 required")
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
	return t.checkCardActiveWorkflowFencesTx(t.CardID)
}

func (t *requestTx) validateCardReviewBlockAndPauseCAS(cardID, expectedBlockEventID, expectedPauseID string) (activeBlockID, activePauseID string, err error) {
	activeBlockID, _, hasNonReviewBlock, err := lookupActiveCardReviewBlockTx(t.ctx, t.tx, t.RequestID, cardID)
	if err != nil {
		return "", "", err
	}
	if hasNonReviewBlock {
		return "", "", domain.Conflict("card is blocked for a non-review reason")
	}
	if activeBlockID != "" {
		if expectedBlockEventID == "" {
			return "", "", domain.Conflict("expected_block_event_id required while card is review-blocked")
		}
		if expectedBlockEventID != activeBlockID {
			return "", "", domain.Conflict("expected_block_event_id does not match current card review block")
		}
	} else if expectedBlockEventID != "" {
		return "", "", domain.Conflict("expected_block_event_id is stale or no longer active")
	}
	activePause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, cardID)
	if err != nil {
		return "", "", err
	}
	if activePause != nil {
		if expectedPauseID == "" {
			return "", "", domain.Conflict("expected_pause_id required while card review pause is active")
		}
		if expectedPauseID != activePause.PauseID {
			return "", "", domain.Conflict("expected_pause_id does not match current card review pause")
		}
		activePauseID = activePause.PauseID
	} else if expectedPauseID != "" {
		return "", "", domain.Conflict("expected_pause_id is stale or no active card review pause exists")
	}
	return activeBlockID, activePauseID, nil
}

type cardReviewContinueBudgetCheck struct {
	history      []domain.CardReview
	grants       []domain.CardReviewGrant
	effectiveMax int
	latestRevID  string
	retryOf      string
}

func (t *requestTx) validateCardReviewContinueBudget(c domain.RequestCard, in RequestInput, policy ReviewPolicy) (cardReviewContinueBudgetCheck, error) {
	history, err := loadCardReviewsTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return cardReviewContinueBudgetCheck{}, err
	}
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return cardReviewContinueBudgetCheck{}, err
	}
	grants, err := loadCardReviewGrantsTx(t.ctx, t.tx, c.ID)
	if err != nil {
		return cardReviewContinueBudgetCheck{}, err
	}
	grantedExtra := 0
	for _, g := range grants {
		grantedExtra += g.ExtraRounds
	}
	effectiveMax := min(policy.MaxRounds+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed := len(history) + candRounds
	if consumed < effectiveMax {
		return cardReviewContinueBudgetCheck{}, domain.Conflict("card review round budget is not exhausted; use normal card request-review")
	}
	if consumed > effectiveMax {
		return cardReviewContinueBudgetCheck{}, domain.Conflict("consumed card review rounds exceed effective limit")
	}
	if grantedExtra >= domain.MaxOwnerReviewExtraRounds || effectiveMax >= domain.MaxEffectiveReviewMaxRounds {
		return cardReviewContinueBudgetCheck{}, domain.Conflict("owner card review continuation grant limit reached")
	}
	if in.ExpectedReviewID != "" && (len(history) == 0 || history[len(history)-1].ID != in.ExpectedReviewID) {
		return cardReviewContinueBudgetCheck{}, domain.Conflict("expected_review_id does not match latest card review round")
	}
	retryOf := ""
	latestRevID := ""
	if len(history) > 0 {
		latest := history[len(history)-1]
		latestRevID = latest.ID
		if latest.HeadRevision == in.Revision && isRetryableIncompleteReviewState(latest.State) {
			if in.ExpectedReviewID != latest.ID {
				return cardReviewContinueBudgetCheck{}, domain.Conflict("expected_review_id matching latest incomplete card review is required to re-run the same revision")
			}
			retryOf = latest.ID
		}
	}
	return cardReviewContinueBudgetCheck{
		history:      history,
		grants:       grants,
		effectiveMax: effectiveMax,
		latestRevID:  latestRevID,
		retryOf:      retryOf,
	}, nil
}

func (t *requestTx) validateCardReviewContinue(in RequestInput, policy ReviewPolicy) (validatedCardReviewContinue, error) {
	policy = policy.normalized()
	if err := t.validateCardReviewContinueInputs(in, policy); err != nil {
		return validatedCardReviewContinue{}, err
	}
	c, err := t.card(t.CardID)
	if err != nil {
		return validatedCardReviewContinue{}, err
	}
	if c.Spec.EffectiveDeliverableKind() != domain.DeliverableKindGit {
		return validatedCardReviewContinue{}, domain.Conflict("card review continuation requires a git deliverable card")
	}
	if err := t.rejectAlreadyAcceptedCardReviewTx(c); err != nil {
		return validatedCardReviewContinue{}, err
	}
	if stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, c.ID); err != nil {
		return validatedCardReviewContinue{}, err
	} else if stop != nil {
		return validatedCardReviewContinue{}, domain.Conflict("card review repeat stop is active; clear repeat stop via review-repeat-clear before review-continue")
	}
	if stoppedHead, err := hasRepeatStopForCardHeadTx(t.ctx, t.tx, c.ID, in.Revision); err != nil {
		return validatedCardReviewContinue{}, err
	} else if stoppedHead {
		return validatedCardReviewContinue{}, domain.Conflict("repeat-stopped revision cannot be re-reviewed via review-continue; rework and submit a new revision")
	}
	latestRes, cardWS, err := t.loadVerifiedCardReviewTarget(c, in.Revision)
	if err != nil {
		return validatedCardReviewContinue{}, err
	}
	if latestRes.ResultVersion != in.ExpectedResultVersion {
		return validatedCardReviewContinue{}, domain.Conflict("expected_result_version does not match card's current candidate result version")
	}
	activeBlockID, activePauseID, err := t.validateCardReviewBlockAndPauseCAS(c.ID, in.ExpectedBlockEventID, in.ExpectedPauseID)
	if err != nil {
		return validatedCardReviewContinue{}, err
	}
	bc, err := t.validateCardReviewContinueBudget(c, in, policy)
	if err != nil {
		return validatedCardReviewContinue{}, err
	}
	decAns, err := t.validateAtomicReviewDecisionAnswerTx(in.DecisionID, in.Choice, in.ResponderKind, bc.latestRevID)
	if err != nil {
		return validatedCardReviewContinue{}, err
	}
	excludeDecID := ""
	if decAns != nil {
		excludeDecID = decAns.decision.ID
	}
	if unresolved, err := hasBlockingDecisionsForCardTx(t.ctx, t.tx, t.RequestID, c.ID, excludeDecID); err != nil {
		return validatedCardReviewContinue{}, err
	} else if unresolved {
		return validatedCardReviewContinue{}, domain.Conflict("owner decisions must be answered")
	}
	return t.buildValidatedCardReviewContinue(c, in, policy, latestRes, cardWS, bc, activeBlockID, activePauseID, decAns)
}

func (t *requestTx) buildValidatedCardReviewContinue(
	c domain.RequestCard,
	in RequestInput,
	policy ReviewPolicy,
	latestRes domain.CardResult,
	cardWS RequestWorkspace,
	bc cardReviewContinueBudgetCheck,
	activeBlockID, activePauseID string,
	decAns *validatedAtomicDecisionAnswer,
) (validatedCardReviewContinue, error) {
	scope, baseRev, err := resolveCardReviewBaseRevisionTx(t.ctx, t.tx, t.RequestID, latestRes, cardWS, in.ReviewScope, bc.retryOf, bc.history)
	if err != nil {
		return validatedCardReviewContinue{}, err
	}
	cycle, err := resolveCardReviewCycleAndRetry(baseRev, in.Revision, bc.retryOf, latestRes.ResultVersion, bc.history)
	if err != nil {
		return validatedCardReviewContinue{}, err
	}
	profile, task, run := selectCardReviewProfileAndName(c.ID, cycle, bc.retryOf, bc.history, policy)
	rvID := uuid.NewV4().String()
	rv := domain.CardReview{
		ID:            rvID,
		RequestID:     t.RequestID,
		CardID:        c.ID,
		ResultVersion: latestRes.ResultVersion,
		CardVersion:   c.Version,
		Round:         len(bc.history) + 1,
		Cycle:         cycle,
		Scope:         scope,
		RevmuxTask:    task,
		RevmuxRun:     run,
		Profile:       profile,
		State:         domain.RequestReviewPending,
		BaseRevision:  baseRev,
		HeadRevision:  in.Revision,
		Verification:  in.Verification,
		RequestedBy:   domain.RequestOwner,
		RetryOf:       bc.retryOf,
		MaxRounds:     bc.effectiveMax + 1,
		Findings:      []domain.RequestReviewFinding{},
		CreatedAt:     t.now,
	}
	grant := domain.CardReviewGrant{
		ID:                   uuid.NewV4().String(),
		RequestID:            t.RequestID,
		CardID:               c.ID,
		GrantNo:              len(bc.grants) + 1,
		ExtraRounds:          1,
		TargetResultVersion:  latestRes.ResultVersion,
		TargetRevision:       in.Revision,
		ExpectedBlockEventID: activeBlockID,
		ExpectedReviewID:     in.ExpectedReviewID,
		Reason:               strings.TrimSpace(in.Reason),
		GrantedBy:            domain.RequestOwner,
		ReviewID:             rvID,
		GrantedAt:            t.now,
	}
	depRevs, err := loadCardDepAcceptedGitRevsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
	if err != nil {
		return validatedCardReviewContinue{}, err
	}
	return validatedCardReviewContinue{
		review:         rv,
		grant:          grant,
		cardWS:         cardWS,
		depRevs:        depRevs,
		blockEventID:   activeBlockID,
		activePauseID:  activePauseID,
		decisionAnswer: decAns,
	}, nil
}

func (t *requestTx) planCardReviewContinueAction(in RequestInput, projectRoot string, policy *ReviewPolicy) (RequestMutationPlan, error) {
	var p ReviewPolicy
	if policy != nil {
		p = *policy
	}
	v, err := t.validateCardReviewContinue(in, p)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp:  true,
		Action:            "card-review-continue",
		ProjectID:         t.request.ProjectID,
		ProjectRoot:       projectRoot,
		CardID:            v.review.CardID,
		Workspace:         v.cardWS,
		EffectiveRevision: v.review.HeadRevision,
		DepRevisions:      v.depRevs,
		CloseCards:        []domain.VerifiedCard{{CardID: v.review.CardID, Version: v.review.CardVersion, Revision: v.review.HeadRevision}},
	}, nil
}

func (t *requestTx) releaseCardBlockAndPauseForContinueTx(v validatedCardReviewContinue) error {
	if v.blockEventID != "" {
		if err := t.releaseReviewBlockForContinueTx(v.review.CardID, v.blockEventID); err != nil {
			return err
		}
		if err := t.supersedeClearedCardReviewSignalsTx(v.review.CardID); err != nil {
			return err
		}
	}
	if v.activePauseID == "" {
		return nil
	}
	res, err := t.tx.ExecContext(t.ctx, "DELETE FROM card_review_pauses WHERE card_id=? AND pause_id=?", v.review.CardID, v.activePauseID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.Conflict("card review pause state changed concurrently")
	}
	return nil
}

func (t *requestTx) supersedeClearedCardReviewSignalsTx(cardID string) error {
	if err := supersedeCardReviewBlockSignalsTx(t.ctx, t.tx, t.RequestID, cardID, t.now, domain.NotificationSupersededReviewSuperseded); err != nil {
		return err
	}
	if err := supersedeParticipantBlockNotificationsTx(t.ctx, t.tx, t.RequestID, cardID, t.now, domain.NotificationSupersededBlockCleared); err != nil {
		return err
	}
	if err := supersedeParticipantBlockReactionsTx(t.ctx, t.tx, t.RequestID, cardID, t.now, domain.BlockReactionSupersededBlockCleared); err != nil {
		return err
	}
	return supersedeParticipantBlockCallbacksTx(t.ctx, t.tx, t.RequestID, cardID, t.now, domain.CallbackSupersededBlockCleared)
}

func (t *requestTx) persistCardReviewContinueGrantAndReviewTx(v validatedCardReviewContinue) error {
	if _, err := t.tx.ExecContext(t.ctx, "UPDATE work_requests SET review_required=1 WHERE id=?", t.RequestID); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_review_grants(
 id,request_id,card_id,grant_no,extra_rounds,target_result_version,target_revision,
 expected_block_event_id,expected_review_id,reason,granted_by,review_id,granted_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		v.grant.ID, v.grant.RequestID, v.grant.CardID, v.grant.GrantNo, v.grant.ExtraRounds,
		v.grant.TargetResultVersion, v.grant.TargetRevision,
		v.grant.ExpectedBlockEventID, v.grant.ExpectedReviewID, v.grant.Reason,
		v.grant.GrantedBy, v.grant.ReviewID, v.grant.GrantedAt); err != nil {
		return err
	}
	recJSON, err := json.Marshal(v.review)
	if err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_reviews(
 id,request_id,card_id,result_version,round,cycle,scope,revmux_task,revmux_run,profile,state,
 base_revision,head_revision,card_version,verification,retry_of,claim,record
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'',?)`,
		v.review.ID, v.review.RequestID, v.review.CardID, v.review.ResultVersion,
		v.review.Round, v.review.Cycle, v.review.Scope, v.review.RevmuxTask, v.review.RevmuxRun,
		v.review.Profile, string(v.review.State), v.review.BaseRevision, v.review.HeadRevision,
		v.review.CardVersion, v.review.Verification, v.review.RetryOf, string(recJSON)); err != nil {
		return err
	}
	return supersedeCardReviewBlockSignalsTx(t.ctx, t.tx, t.RequestID, v.review.CardID, t.now, domain.NotificationSupersededReviewSuperseded)
}

func (t *requestTx) continueCardReview(in RequestInput, guard *RequestCommitGuard) (domain.CardReviewContinueResult, error) {
	var policy ReviewPolicy
	if guard != nil && guard.ReviewPolicy != nil {
		policy = *guard.ReviewPolicy
	}
	v, err := t.validateCardReviewContinue(in, policy)
	if err != nil {
		return domain.CardReviewContinueResult{}, err
	}
	if guard != nil && len(guard.ExpectedCloseCards) > 0 {
		exp := []domain.VerifiedCard{{CardID: v.review.CardID, Version: v.review.CardVersion, Revision: v.review.HeadRevision}}
		if !slices.Equal(exp, guard.ExpectedCloseCards) {
			return domain.CardReviewContinueResult{}, domain.Conflict("card changed during revision verification")
		}
	}
	var answeredDec *domain.RequestDecision
	if v.decisionAnswer != nil {
		answeredDec, err = t.applyAtomicReviewDecisionAnswerTx(v.decisionAnswer)
		if err != nil {
			return domain.CardReviewContinueResult{}, err
		}
	}
	if err := t.releaseCardBlockAndPauseForContinueTx(v); err != nil {
		return domain.CardReviewContinueResult{}, err
	}
	if err := t.persistCardReviewContinueGrantAndReviewTx(v); err != nil {
		return domain.CardReviewContinueResult{}, err
	}
	notice := fmt.Sprintf("Owner granted +1 mandatory review round for card %s (grant #%d, result v%d, rev %s, review %s): %s",
		v.review.CardID, v.grant.GrantNo, v.review.ResultVersion, shortRev(v.review.HeadRevision), v.review.ID, v.grant.Reason)
	if err := postReviewContinueNotice(t.ctx, t.tx, t.RequestID, t.now, notice, v.blockEventID != ""); err != nil {
		return domain.CardReviewContinueResult{}, err
	}
	budget, err := t.buildCardReviewBudget(v.review.CardID, &policy)
	if err != nil {
		return domain.CardReviewContinueResult{}, err
	}
	return domain.CardReviewContinueResult{
		Grant:    v.grant,
		Review:   v.review,
		Budget:   budget,
		Decision: answeredDec,
	}, nil
}

func (t *requestTx) validateCardReviewPauseRequest(in RequestInput, policy *ReviewPolicy) (domain.CardReview, string, string, *validatedAtomicDecisionAnswer, error) {
	if t.Actor != domain.RequestOwner {
		return domain.CardReview{}, "", "", nil, requestDenied()
	}
	if !t.request.UsesTaskResult() {
		return domain.CardReview{}, "", "", nil, domain.Conflict("per-card review pause requires task_result_v1 protocol")
	}
	if t.request.State != "in_progress" {
		return domain.CardReview{}, "", "", nil, domain.Conflict("request must be in progress")
	}
	if !domain.ValidReviewPauseMode(in.Mode) || !observerUUID(in.ExpectedReviewID) || !validResultText(in.Reason, 4096, true) {
		return domain.CardReview{}, "", "", nil, domain.Invalid("valid mode, expected_review_id, and reason required")
	}
	if err := t.checkCardActiveWorkflowFencesTx(t.CardID); err != nil {
		return domain.CardReview{}, "", "", nil, err
	}
	if stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, t.CardID); err != nil {
		return domain.CardReview{}, "", "", nil, err
	} else if stop != nil {
		return domain.CardReview{}, "", "", nil, domain.Conflict("card review repeat stop is active; clear repeat stop via review-repeat-clear instead of review-pause")
	}
	latest, err := t.loadExhaustedCardReviewForPauseTx(in.ExpectedReviewID, policy)
	if err != nil {
		return domain.CardReview{}, "", "", nil, err
	}
	activeBlockID, activePauseID, err := t.validateCardReviewBlockAndPauseCAS(t.CardID, in.ExpectedBlockEventID, in.ExpectedPauseID)
	if err != nil {
		return domain.CardReview{}, "", "", nil, err
	}
	decAns, err := t.validateAtomicReviewDecisionAnswerTx(in.DecisionID, in.Choice, in.ResponderKind, latest.ID)
	if err != nil {
		return domain.CardReview{}, "", "", nil, err
	}
	return latest, activeBlockID, activePauseID, decAns, nil
}

func (t *requestTx) loadExhaustedCardReviewForPauseTx(expectedReviewID string, policy *ReviewPolicy) (domain.CardReview, error) {
	history, err := loadCardReviewsTx(t.ctx, t.tx, t.RequestID, t.CardID)
	if err != nil {
		return domain.CardReview{}, err
	}
	if len(history) == 0 || history[len(history)-1].ID != expectedReviewID {
		return domain.CardReview{}, domain.Conflict("expected_review_id does not match latest card review round")
	}
	latest := history[len(history)-1]
	if latest.State == domain.RequestReviewPassed {
		return domain.CardReview{}, domain.Conflict("latest card review passed")
	}
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID, t.CardID)
	if err != nil {
		return domain.CardReview{}, err
	}
	grants, err := loadCardReviewGrantsTx(t.ctx, t.tx, t.CardID)
	if err != nil {
		return domain.CardReview{}, err
	}
	grantedExtra := 0
	for _, g := range grants {
		grantedExtra += g.ExtraRounds
	}
	baseMax := resolveCardBudgetBaseMaxRoundsTx(history, policy, grantedExtra)
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	if len(history)+candRounds < effectiveMax {
		return domain.CardReview{}, domain.Conflict("card review round budget is not exhausted")
	}
	return latest, nil
}

func (t *requestTx) pauseCardReview(in RequestInput, guard *RequestCommitGuard) (domain.CardReviewPauseResult, error) {
	var policy *ReviewPolicy
	if guard != nil {
		policy = guard.ReviewPolicy
	}
	latest, activeBlockID, activePauseID, decAns, err := t.validateCardReviewPauseRequest(in, policy)
	if err != nil {
		return domain.CardReviewPauseResult{}, err
	}
	var answeredDec *domain.RequestDecision
	if decAns != nil {
		answeredDec, err = t.applyAtomicReviewDecisionAnswerTx(decAns)
		if err != nil {
			return domain.CardReviewPauseResult{}, err
		}
	}
	if activeBlockID != "" {
		if err := t.releaseReviewBlockForContinueTx(t.CardID, activeBlockID); err != nil {
			return domain.CardReviewPauseResult{}, err
		}
		if err := t.supersedeClearedCardReviewSignalsTx(t.CardID); err != nil {
			return domain.CardReviewPauseResult{}, err
		}
	}
	pausedAt := t.now
	if activePauseID != "" {
		if existing, _ := loadCardReviewPauseTx(t.ctx, t.tx, t.CardID); existing != nil && existing.PausedAt != "" {
			pausedAt = existing.PausedAt
		}
	}
	pause := domain.CardReviewPause{
		PauseID:   uuid.NewV4().String(),
		RequestID: t.RequestID,
		CardID:    t.CardID,
		ReviewID:  latest.ID,
		Mode:      in.Mode,
		Reason:    strings.TrimSpace(in.Reason),
		PausedBy:  domain.RequestOwner,
		PausedAt:  pausedAt,
		UpdatedAt: t.now,
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_review_pauses(
 card_id,request_id,pause_id,review_id,mode,reason,paused_by,paused_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?)
ON CONFLICT(card_id) DO UPDATE SET
 pause_id=excluded.pause_id,
 review_id=excluded.review_id,
 mode=excluded.mode,
 reason=excluded.reason,
 paused_by=excluded.paused_by,
 paused_at=excluded.paused_at,
 updated_at=excluded.updated_at`,
		pause.CardID, pause.RequestID, pause.PauseID, pause.ReviewID, pause.Mode, pause.Reason, pause.PausedBy, pause.PausedAt, pause.UpdatedAt); err != nil {
		return domain.CardReviewPauseResult{}, err
	}
	notice := fmt.Sprintf("Owner set card %s review pause mode=%s (pause_id=%s, review_id=%s): %s",
		t.CardID, pause.Mode, pause.PauseID, pause.ReviewID, pause.Reason)
	if err := postReviewContinueNotice(t.ctx, t.tx, t.RequestID, t.now, notice, activeBlockID != ""); err != nil {
		return domain.CardReviewPauseResult{}, err
	}
	if pause.Mode == domain.ReviewPauseModeLocalRework {
		if card, cErr := t.card(t.CardID); cErr == nil {
			if latestRes, hasRes, rErr := loadLatestCardResultTx(t.ctx, t.tx, t.RequestID, t.CardID); rErr == nil && hasRes {
				if err := t.maybeEmitCardReviewCandidateReadyTx(card, latestRes, policy); err != nil {
					return domain.CardReviewPauseResult{}, err
				}
			}
		}
	}
	budget, err := t.buildCardReviewBudget(t.CardID, policy)
	if err != nil {
		return domain.CardReviewPauseResult{}, err
	}
	return domain.CardReviewPauseResult{
		Pause:    pause,
		Budget:   budget,
		Decision: answeredDec,
	}, nil
}

func (t *requestTx) clearCardReviewPause(in RequestInput, guard *RequestCommitGuard) (domain.CardReviewPauseClearResult, error) {
	if t.Actor != domain.RequestOwner {
		return domain.CardReviewPauseClearResult{}, requestDenied()
	}
	if !t.request.UsesTaskResult() {
		return domain.CardReviewPauseClearResult{}, domain.Conflict("per-card review pause requires task_result_v1 protocol")
	}
	if t.request.State != "in_progress" {
		return domain.CardReviewPauseClearResult{}, domain.Conflict("request must be in progress")
	}
	if !observerUUID(in.ExpectedPauseID) {
		return domain.CardReviewPauseClearResult{}, domain.Invalid("canonical expected_pause_id UUID required")
	}
	if err := t.checkCardActiveWorkflowFencesTx(t.CardID); err != nil {
		return domain.CardReviewPauseClearResult{}, err
	}
	pause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, t.CardID)
	if err != nil {
		return domain.CardReviewPauseClearResult{}, err
	}
	if pause == nil {
		return domain.CardReviewPauseClearResult{}, domain.Conflict("no active card review pause exists")
	}
	if pause.PauseID != in.ExpectedPauseID {
		return domain.CardReviewPauseClearResult{}, domain.Conflict("expected_pause_id does not match current card review pause")
	}
	res, err := t.tx.ExecContext(t.ctx, "DELETE FROM card_review_pauses WHERE card_id=? AND pause_id=?", t.CardID, pause.PauseID)
	if err != nil {
		return domain.CardReviewPauseClearResult{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.CardReviewPauseClearResult{}, domain.Conflict("card review pause state changed concurrently")
	}
	notice := fmt.Sprintf("Owner cleared card %s review pause (pause_id=%s, previous mode=%s).", t.CardID, pause.PauseID, pause.Mode)
	if err := postReviewContinueNotice(t.ctx, t.tx, t.RequestID, t.now, notice, false); err != nil {
		return domain.CardReviewPauseClearResult{}, err
	}
	var policy *ReviewPolicy
	if guard != nil {
		policy = guard.ReviewPolicy
	}
	budget, err := t.buildCardReviewBudget(t.CardID, policy)
	if err != nil {
		return domain.CardReviewPauseClearResult{}, err
	}
	return domain.CardReviewPauseClearResult{
		Cleared: true,
		PauseID: pause.PauseID,
		Budget:  budget,
	}, nil
}

func (t *requestTx) maybeEmitCardReviewCandidateReadyTx(c domain.RequestCard, res domain.CardResult, policy *ReviewPolicy) error {
	if !t.request.UsesTaskResult() || t.request.State != "in_progress" || res.DeliverableKind != domain.DeliverableKindGit || !validRevision(res.HeadRevision) {
		return nil
	}
	pause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, c.ID)
	if err != nil || pause == nil || pause.Mode != domain.ReviewPauseModeLocalRework {
		return err
	}
	history, err := loadCardReviewsTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil || len(history) == 0 {
		return err
	}
	latest := history[len(history)-1]
	if latest.ID != pause.ReviewID || latest.State == domain.RequestReviewPassed || hasFailedCardReviewForHead(history, res.HeadRevision) {
		return nil
	}
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return err
	}
	grantedExtra, err := countCardReviewGrantRoundsTx(t.ctx, t.tx, c.ID)
	if err != nil {
		return err
	}
	baseMax := resolveCardBudgetBaseMaxRoundsTx(history, policy, grantedExtra)
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed := len(history) + candRounds
	if consumed < effectiveMax {
		return nil
	}
	refs := []string{c.ID + "@" + strconv.FormatInt(c.Version, 10)}
	return insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind:               domain.RequestEventReviewCandidateReady,
		RequestID:          t.RequestID,
		ProjectID:          t.request.ProjectID,
		OccurredAt:         t.now,
		CardID:             c.ID,
		ResultVersion:      res.ResultVersion,
		Revision:           res.HeadRevision,
		CardVersions:       refs,
		ReviewID:           pause.ReviewID,
		ConsumedRounds:     consumed,
		EffectiveMaxRounds: effectiveMax,
	})
}
