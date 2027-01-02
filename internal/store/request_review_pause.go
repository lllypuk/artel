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
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func loadRequestReviewPauseTx(ctx context.Context, tx *sql.Tx, requestID string) (*domain.RequestReviewPause, error) {
	hasTbl, err := hasTable(ctx, tx, "request_review_pauses")
	if err != nil || !hasTbl {
		return nil, err
	}
	var p domain.RequestReviewPause
	err = tx.QueryRowContext(ctx, `SELECT pause_id,request_id,review_id,mode,reason,paused_by,paused_at,updated_at
 FROM request_review_pauses WHERE request_id=?`, requestID).Scan(
		&p.PauseID, &p.RequestID, &p.ReviewID, &p.Mode, &p.Reason, &p.PausedBy, &p.PausedAt, &p.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// loadActiveRequestReviewPauseTx returns the durable review pause row only when
// it matches the request's latest non-passed review round and no review is
// currently pending/running.
func loadActiveRequestReviewPauseTx(ctx context.Context, tx *sql.Tx, requestID string) (*domain.RequestReviewPause, error) {
	pause, err := loadRequestReviewPauseTx(ctx, tx, requestID)
	if err != nil || pause == nil {
		return nil, err
	}
	var latestID, latestState string
	err = tx.QueryRowContext(ctx, `SELECT id, state FROM request_reviews WHERE request_id=? ORDER BY round DESC LIMIT 1`, requestID).Scan(&latestID, &latestState)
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

func hasActiveReviewPauseTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, string, error) {
	p, err := loadActiveRequestReviewPauseTx(ctx, tx, requestID)
	if err != nil || p == nil {
		return false, "", err
	}
	return true, p.Mode, nil
}

func clearRequestReviewPauseTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	if err := clearCardReviewRepeatStopsForRequestTx(ctx, tx, requestID, "system", "request closed or rejected"); err != nil {
		return err
	}
	hasReqTbl, err := hasTable(ctx, tx, "request_review_pauses")
	if err != nil {
		return err
	}
	if hasReqTbl {
		if _, err := tx.ExecContext(ctx, "DELETE FROM request_review_pauses WHERE request_id=?", requestID); err != nil {
			return err
		}
	}
	hasCardTbl, err := hasTable(ctx, tx, "card_review_pauses")
	if err != nil || !hasCardTbl {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM card_review_pauses WHERE request_id=?", requestID)
	return err
}

func (t *requestTx) hasOtherUnresolvedDecisionsTx(excludeDecisionID string) (bool, error) {
	if excludeDecisionID == "" {
		return t.hasUnresolvedDecisions()
	}
	var unresolved bool
	err := t.tx.QueryRowContext(t.ctx,
		"SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND id!=? AND json_extract(record,'$.choice')='')",
		t.RequestID, excludeDecisionID).Scan(&unresolved)
	return unresolved, err
}

type validatedAtomicDecisionAnswer struct {
	decision      domain.RequestDecision
	choice        string
	responderKind domain.ExternalAssistanceSource
}

func (t *requestTx) validateAtomicReviewDecisionAnswerTx(
	decisionID, choice, rawResponderKind, expectedReviewID string,
) (*validatedAtomicDecisionAnswer, error) {
	if decisionID == "" && choice == "" {
		if rawResponderKind != "" {
			return nil, domain.Invalid("responder_kind requires decision_id and choice")
		}
		return nil, nil
	}
	if !observerUUID(decisionID) || strings.TrimSpace(choice) == "" {
		return nil, domain.Invalid("both canonical decision_id and choice are required together")
	}
	if !observerUUID(expectedReviewID) {
		return nil, domain.Conflict("expected_review_id matching latest review is required to answer a review decision atomically")
	}
	var responderKind domain.ExternalAssistanceSource
	if rawResponderKind != "" {
		responderKind = domain.ExternalAssistanceSource(rawResponderKind)
		if !domain.ValidExternalAssistanceSource(responderKind) {
			return nil, domain.Invalid("responder_kind must be human, initiator_agent, or unknown")
		}
	}
	d, err := requestRecord[domain.RequestDecision](t.tx.QueryRowContext(
		t.ctx, "SELECT record FROM request_decisions WHERE request_id=? AND id=?", t.RequestID, decisionID,
	))
	if err != nil {
		return nil, err
	}
	if d.Choice != "" {
		return nil, domain.Conflict("decision already answered")
	}
	if d.Author != domain.Coordinator {
		return nil, domain.Conflict("only coordinator review-continuation decisions may be answered atomically here")
	}
	if d.ReviewID == "" || d.ReviewID != expectedReviewID {
		return nil, domain.Conflict("decision is not bound to expected_review_id; answer unrelated owner decisions explicitly via requests answer")
	}
	if !slices.Contains(d.Options, choice) {
		return nil, domain.Invalid("choice must be a proposed option")
	}
	return &validatedAtomicDecisionAnswer{
		decision:      d,
		choice:        choice,
		responderKind: responderKind,
	}, nil
}

// applyAtomicReviewDecisionAnswerTx persists the answer, emits decision_answered,
// and supersedes open decision notifications/callbacks WITHOUT scheduling a
// coordinator wakeup, preventing the answer->wake->active-turn race.
func (t *requestTx) applyAtomicReviewDecisionAnswerTx(ans *validatedAtomicDecisionAnswer) (*domain.RequestDecision, error) {
	if ans == nil {
		return nil, nil
	}
	d := ans.decision
	d.Choice = ans.choice
	d.AnsweredBy = t.Actor
	d.AnsweredAt = t.now
	d.ResponderKind = ans.responderKind
	if err := t.write("UPDATE request_decisions SET record=? WHERE id=?", d, d.ID); err != nil {
		return nil, err
	}
	if err := insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind:       domain.RequestEventDecisionAnswered,
		RequestID:  t.RequestID,
		ProjectID:  t.request.ProjectID,
		OccurredAt: t.now,
		DecisionID: d.ID,
	}); err != nil {
		return nil, err
	}
	if err := supersedeDecisionNotificationsTx(t.ctx, t.tx, t.RequestID, d.ID, t.now, domain.NotificationSupersededDecisionAnswered); err != nil {
		return nil, err
	}
	if err := supersedeDecisionCallbacksTx(t.ctx, t.tx, t.RequestID, d.ID, t.now, domain.CallbackSupersededDecisionAnswered); err != nil {
		return nil, err
	}
	return &d, nil
}

func formatSortedCardVersionRefs(cards []domain.VerifiedCard) []string {
	refs := make([]string, len(cards))
	for i, c := range cards {
		refs[i] = c.CardID + "@" + strconv.FormatInt(c.Version, 10)
	}
	slices.Sort(refs)
	return refs
}

func (t *requestTx) maybeEmitReviewCandidateReadyTx(verifiedHead string, expectedAcceptedCards []domain.VerifiedCard, policy *ReviewPolicy) error {
	if t.request.State != "in_progress" || !validRevision(verifiedHead) || len(expectedAcceptedCards) == 0 {
		return nil
	}
	pause, cards, ok, err := t.loadLocalReworkReadyCardsTx(expectedAcceptedCards)
	if err != nil || !ok {
		return err
	}
	consumed, effectiveMax, eligible, err := t.checkCandidateReadyExhaustedBudgetTx(pause.ReviewID, verifiedHead, policy)
	if err != nil || !eligible {
		return err
	}
	refs := formatSortedCardVersionRefs(cards)
	exists, err := t.reviewCandidateReadyEventExistsTx(pause.ReviewID, verifiedHead, refs)
	if err != nil || exists {
		return err
	}
	return insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind:               domain.RequestEventReviewCandidateReady,
		RequestID:          t.RequestID,
		ProjectID:          t.request.ProjectID,
		OccurredAt:         t.now,
		Revision:           verifiedHead,
		CardVersions:       refs,
		ReviewID:           pause.ReviewID,
		ConsumedRounds:     consumed,
		EffectiveMaxRounds: effectiveMax,
	})
}

func (t *requestTx) loadLocalReworkReadyCardsTx(expectedAcceptedCards []domain.VerifiedCard) (*domain.RequestReviewPause, []domain.VerifiedCard, bool, error) {
	required, err := t.resolvedReviewRequired()
	if err != nil || !required {
		return nil, nil, false, err
	}
	pause, err := loadActiveRequestReviewPauseTx(t.ctx, t.tx, t.RequestID)
	if err != nil || pause == nil || pause.Mode != domain.ReviewPauseModeLocalRework {
		return nil, nil, false, err
	}
	cards, _, allReady, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err != nil || !allReady || len(cards) == 0 || !slices.Equal(cards, expectedAcceptedCards) {
		return nil, nil, false, err
	}
	return pause, cards, true, nil
}

func (t *requestTx) checkCandidateReadyExhaustedBudgetTx(pauseReviewID, verifiedHead string, policy *ReviewPolicy) (consumed, effectiveMax int, eligible bool, err error) {
	history, err := t.loadRequestReviews()
	if err != nil || len(history) == 0 {
		return 0, 0, false, err
	}
	latest := history[len(history)-1]
	if latest.ID != pauseReviewID || latest.State == domain.RequestReviewPassed || hasFailedReviewForHead(history, verifiedHead) {
		return 0, 0, false, nil
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return 0, 0, false, err
	}
	grantedExtra, err := countReviewGrantRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return 0, 0, false, err
	}
	baseMax, err := resolveBudgetBaseMaxRoundsTx(t.ctx, t.tx, t.RequestID, policy, grantedExtra)
	if err != nil {
		return 0, 0, false, err
	}
	effectiveMax = min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed = len(history) + candRounds
	return consumed, effectiveMax, consumed >= effectiveMax, nil
}

func (t *requestTx) reviewCandidateReadyEventExistsTx(reviewID, verifiedHead string, refs []string) (bool, error) {
	refsJSON, err := json.Marshal(refs)
	if err != nil {
		return false, err
	}
	var exists bool
	err = t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM request_events
 WHERE request_id=? AND kind=?
  AND json_extract(record,'$.review_id')=?
  AND json_extract(record,'$.revision')=?
  AND json_extract(record,'$.card_versions')=json(?)
)`, t.RequestID, domain.RequestEventReviewCandidateReady, reviewID, verifiedHead, string(refsJSON)).Scan(&exists)
	return exists, err
}

type validatedReviewPause struct {
	existingPause    *domain.RequestReviewPause
	latestReview     domain.RequestReview
	blockParticipant string
	blockEventID     string
	decisionAnswer   *validatedAtomicDecisionAnswer
}

func (t *requestTx) validateReviewPauseInputs(in RequestInput) error {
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
	if !domain.ValidReviewPauseMode(in.Mode) {
		return domain.Invalid("mode must be local_rework or paused")
	}
	if !observerUUID(in.ExpectedReviewID) {
		return domain.Invalid("canonical expected_review_id UUID required")
	}
	if !validResultText(in.Reason, 4096, true) {
		return domain.Invalid("nonempty pause reason required")
	}
	if in.ExpectedBlockEventID != "" && !observerUUID(in.ExpectedBlockEventID) {
		return domain.Invalid("canonical expected_block_event_id UUID required")
	}
	if in.ExpectedPauseID != "" && !observerUUID(in.ExpectedPauseID) {
		return domain.Invalid("canonical expected_pause_id UUID required")
	}
	return t.checkNoActiveWorkForReviewContinue()
}

func (t *requestTx) validateReviewPause(in RequestInput, policy *ReviewPolicy) (validatedReviewPause, error) {
	if err := t.validateReviewPauseInputs(in); err != nil {
		return validatedReviewPause{}, err
	}
	history, err := t.loadRequestReviews()
	if err != nil {
		return validatedReviewPause{}, err
	}
	if len(history) == 0 || history[len(history)-1].ID != in.ExpectedReviewID {
		return validatedReviewPause{}, domain.Conflict("expected_review_id does not match latest review round")
	}
	latest := history[len(history)-1]
	if latest.State == domain.RequestReviewPassed {
		return validatedReviewPause{}, domain.Conflict("latest review round passed; close normally instead of pausing review")
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return validatedReviewPause{}, err
	}
	grantedExtra, err := countReviewGrantRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return validatedReviewPause{}, err
	}
	baseMax, err := resolveBudgetBaseMaxRoundsTx(t.ctx, t.tx, t.RequestID, policy, grantedExtra)
	if err != nil {
		return validatedReviewPause{}, err
	}
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	if len(history)+candRounds < effectiveMax {
		return validatedReviewPause{}, domain.Conflict("review round budget is not exhausted")
	}
	existingPause, err := loadActiveRequestReviewPauseTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return validatedReviewPause{}, err
	}
	if existingPause != nil {
		if in.ExpectedPauseID == "" {
			return validatedReviewPause{}, domain.Conflict("expected_pause_id required to update existing review pause")
		}
		if in.ExpectedPauseID != existingPause.PauseID {
			return validatedReviewPause{}, domain.Conflict("expected_pause_id does not match current review pause")
		}
	} else if in.ExpectedPauseID != "" {
		return validatedReviewPause{}, domain.Conflict("expected_pause_id is stale or no active review pause exists")
	}
	blockParticipant, activeBlockID, err := t.validateReviewContinueBlockCAS(in.ExpectedBlockEventID)
	if err != nil {
		return validatedReviewPause{}, err
	}
	decAns, err := t.validateAtomicReviewDecisionAnswerTx(in.DecisionID, in.Choice, in.ResponderKind, latest.ID)
	if err != nil {
		return validatedReviewPause{}, err
	}
	excludeDecID := ""
	if decAns != nil {
		excludeDecID = decAns.decision.ID
	}
	if otherOpen, err := t.hasOtherUnresolvedDecisionsTx(excludeDecID); err != nil {
		return validatedReviewPause{}, err
	} else if otherOpen {
		return validatedReviewPause{}, domain.Conflict("owner decisions must be answered")
	}
	return validatedReviewPause{
		existingPause:    existingPause,
		latestReview:     latest,
		blockParticipant: blockParticipant,
		blockEventID:     activeBlockID,
		decisionAnswer:   decAns,
	}, nil
}

func (t *requestTx) planReviewPauseAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool, policy *ReviewPolicy) (RequestMutationPlan, error) {
	if _, err := t.validateReviewPause(in, policy); err != nil {
		return RequestMutationPlan{}, err
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return RequestMutationPlan{}, nil
	}
	cards, _, allReady, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if !allReady {
		cards = nil
	}
	// Always serialize pause commits under the project workspace lock whenever
	// the workspace is ready (even if a final card is still pending_review at
	// preflight) so local_rework creation cannot race with DirectAcceptCard or
	// coordinator accept and miss review_candidate_ready emission.
	return RequestMutationPlan{
		NeedsWorkspaceOp:   true,
		VerifyCandidateTip: true,
		Action:             "review-pause",
		ProjectID:          t.request.ProjectID,
		ProjectRoot:        projectRoot,
		Workspace:          ws,
		CloseCards:         cards,
	}, nil
}

// ReadyCandidateCardsForPause re-reads accepted candidate cards inside the
// serialized project workspace lock before committing a review-pause or
// review-pause-clear mutation so concurrent card acceptance is never missed.
func (s *Store) ReadyCandidateCardsForPause(ctx context.Context, requestID string) ([]domain.VerifiedCard, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var proto string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(record,'$.protocol_version'),'') FROM work_requests WHERE id=?", requestID).Scan(&proto); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	cards, _, allReady, err := loadReadyCandidateCardsTx(ctx, tx, requestID, proto)
	if err != nil || !allReady || len(cards) == 0 {
		return nil, false, err
	}
	return cards, true, nil
}

func (t *requestTx) releaseReviewBlockForPauseTx(participant, blockEventID, excludedDecisionID string) error {
	preserveWake := false
	if participant == domain.Coordinator {
		hasWakeSrc, err := hasPostTurnCoordinatorWakeSourceTx(t.ctx, t.tx, t.RequestID, excludedDecisionID)
		if err != nil {
			return err
		}
		preserveWake = hasWakeSrc
	}
	var res sql.Result
	var err error
	if preserveWake {
		res, err = t.tx.ExecContext(t.ctx, `UPDATE acp_assignments
 SET phase='idle', claim='', handed_off=0,
     setup_retry_count=0, setup_retry_after_ms=NULL, setup_missing_model_retries=0
 WHERE request_id=? AND participant=? AND phase='blocked'`, t.RequestID, participant)
	} else {
		res, err = t.tx.ExecContext(t.ctx, `UPDATE acp_assignments
 SET phase='idle', claim='', handed_off=0,
     consumed=CASE WHEN directed=1 THEN consumed ELSE max(consumed, wake) END,
     setup_retry_count=0, setup_retry_after_ms=NULL, setup_missing_model_retries=0
 WHERE request_id=? AND participant=? AND phase='blocked'`, t.RequestID, participant)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.Conflict("review block state changed concurrently")
	}
	if err := recordRequestBlockResolutionTx(t.ctx, t.tx, t.RequestID, blockEventID, participant, t.now, domain.RequestOwner, "review_pause"); err != nil {
		return err
	}
	return clearParticipantBlockBookkeepingTx(t.ctx, t.tx, t.RequestID, participant, t.now)
}

func (t *requestTx) pauseRequestReview(in RequestInput, guard *RequestCommitGuard) (domain.RequestReviewPauseResult, error) {
	var policy *ReviewPolicy
	if guard != nil {
		policy = guard.ReviewPolicy
	}
	v, err := t.validateReviewPause(in, policy)
	if err != nil {
		return domain.RequestReviewPauseResult{}, err
	}
	var answeredDec *domain.RequestDecision
	excludedDecisionID := ""
	if v.decisionAnswer != nil {
		excludedDecisionID = v.decisionAnswer.decision.ID
		answeredDec, err = t.applyAtomicReviewDecisionAnswerTx(v.decisionAnswer)
		if err != nil {
			return domain.RequestReviewPauseResult{}, err
		}
	}
	if v.blockEventID != "" && v.blockParticipant != "" {
		if err := t.releaseReviewBlockForPauseTx(v.blockParticipant, v.blockEventID, excludedDecisionID); err != nil {
			return domain.RequestReviewPauseResult{}, err
		}
		if err := t.supersedeReviewBlockSignalsForContinue(v.blockParticipant); err != nil {
			return domain.RequestReviewPauseResult{}, err
		}
	}
	pausedAt := t.now
	if v.existingPause != nil && v.existingPause.PausedAt != "" {
		pausedAt = v.existingPause.PausedAt
	}
	pause := domain.RequestReviewPause{
		PauseID:   uuid.NewV4().String(),
		RequestID: t.RequestID,
		ReviewID:  v.latestReview.ID,
		Mode:      in.Mode,
		Reason:    strings.TrimSpace(in.Reason),
		PausedBy:  domain.RequestOwner,
		PausedAt:  pausedAt,
		UpdatedAt: t.now,
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO request_review_pauses(
 request_id,pause_id,review_id,mode,reason,paused_by,paused_at,updated_at
) VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(request_id) DO UPDATE SET
 pause_id=excluded.pause_id,
 review_id=excluded.review_id,
 mode=excluded.mode,
 reason=excluded.reason,
 paused_by=excluded.paused_by,
 paused_at=excluded.paused_at,
 updated_at=excluded.updated_at`,
		pause.RequestID, pause.PauseID, pause.ReviewID, pause.Mode, pause.Reason, pause.PausedBy, pause.PausedAt, pause.UpdatedAt); err != nil {
		return domain.RequestReviewPauseResult{}, err
	}
	if err := t.clearStaleIdleCoordinatorAutoRewakeOnCreateTx(v.existingPause == nil, excludedDecisionID); err != nil {
		return domain.RequestReviewPauseResult{}, err
	}
	notice := fmt.Sprintf("Owner set mandatory review pause mode=%s (pause_id=%s, review_id=%s): %s",
		pause.Mode, pause.PauseID, pause.ReviewID, pause.Reason)
	if err := postReviewContinueNotice(t.ctx, t.tx, t.RequestID, t.now, notice, v.blockEventID != ""); err != nil {
		return domain.RequestReviewPauseResult{}, err
	}
	var hint CandidateRevisionHint
	if guard != nil {
		hint = CandidateRevisionHint{
			Revision: guard.VerifiedCandidateHead,
			Invalid:  guard.VerifiedCandidateHeadInvalid,
		}
		if pause.Mode == domain.ReviewPauseModeLocalRework && guard.VerifiedCandidateHead != "" && len(guard.ExpectedAcceptedCards) > 0 {
			if err := t.maybeEmitReviewCandidateReadyTx(guard.VerifiedCandidateHead, guard.ExpectedAcceptedCards, policy); err != nil {
				return domain.RequestReviewPauseResult{}, err
			}
		}
	}
	budget, err := t.buildRequestReviewBudget(hint, policy)
	if err != nil {
		return domain.RequestReviewPauseResult{}, err
	}
	return domain.RequestReviewPauseResult{
		Pause:    pause,
		Budget:   budget,
		Decision: answeredDec,
	}, nil
}

func (t *requestTx) clearExpectedReviewPauseTx(expectedPauseID string) error {
	if expectedPauseID == "" {
		return nil
	}
	res, err := t.tx.ExecContext(t.ctx, "DELETE FROM request_review_pauses WHERE request_id=? AND pause_id=?", t.RequestID, expectedPauseID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.Conflict("review pause state changed concurrently")
	}
	return nil
}

func (t *requestTx) clearStaleIdleCoordinatorAutoRewakeOnCreateTx(isCreate bool, excludedDecisionID string) error {
	if !isCreate {
		return nil
	}
	// Clear a stale non-directed idle coordinator auto-rewake (from pre-pause
	// needsDoneWake) only when there is no genuine pending coordinator work
	// (pending_review/reverify_required card, consultation, deferred dependent,
	// or a decision answer / completed check / tech-op recorded since the
	// coordinator's last turn started), and never swallow an explicit directed message.
	hs, err := inspectHandoffStateTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if hs.hasReviewStageCard || hs.hasUnfinishedPending || hs.hasDeferredDependent {
		return nil
	}
	hasWakeSrc, err := hasPostTurnCoordinatorWakeSourceTx(t.ctx, t.tx, t.RequestID, excludedDecisionID)
	if err != nil || hasWakeSrc {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, `UPDATE acp_assignments
 SET consumed=max(consumed, wake)
 WHERE request_id=? AND participant='coordinator' AND phase='idle' AND directed=0 AND wake>consumed`, t.RequestID)
	return err
}

func hasPostTurnCoordinatorWakeSourceTx(ctx context.Context, tx *sql.Tx, requestID, excludedDecisionID string) (bool, error) {
	hasTurns, err := hasTable(ctx, tx, "acp_turns")
	if err != nil {
		return false, err
	}
	if !hasTurns {
		return true, nil
	}
	var startedRaw sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT prompt_started_at
 FROM acp_turns
 WHERE request_id=? AND participant='coordinator' AND status='closed'
  AND prompt_started_at IS NOT NULL AND ended_at IS NOT NULL
 ORDER BY rowid DESC LIMIT 1`, requestID).Scan(&startedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		// No prior closed coordinator turn exists, so any pending wake cannot be a stale needsDoneWake.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !startedRaw.Valid || startedRaw.String == "" {
		return true, nil
	}
	turnStart, err := time.Parse(time.RFC3339Nano, startedRaw.String)
	if err != nil {
		return true, nil
	}
	if hasAns, err := hasTimestampAtOrAfterTx(ctx, tx, `SELECT coalesce(json_extract(record,'$.answered_at'),'')
 FROM request_decisions
 WHERE request_id=? AND id!=? AND json_extract(record,'$.choice')!=''`, turnStart, requestID, excludedDecisionID); err != nil || hasAns {
		return hasAns, err
	}
	if hasChk, err := hasTableTimestampAtOrAfterTx(ctx, tx, "request_acceptance_runs",
		`SELECT coalesce(json_extract(record,'$.finished_at'),'') FROM request_acceptance_runs WHERE request_id=? AND state IN ('passed','failed','unavailable','timed_out','error','interrupted') AND coalesce(json_extract(record,'$.finished_at'),'')!=''`,
		turnStart, requestID); err != nil || hasChk {
		return hasChk, err
	}
	return hasTableTimestampAtOrAfterTx(ctx, tx, "request_tech_ops",
		`SELECT coalesce(finished_at,'') FROM request_tech_ops WHERE request_id=? AND status IN ('passed','failed','unavailable','interrupted') AND finished_at!=''`,
		turnStart, requestID)
}

func hasTableTimestampAtOrAfterTx(ctx context.Context, tx *sql.Tx, table, query string, cutoff time.Time, args ...any) (bool, error) {
	ok, err := hasTable(ctx, tx, table)
	if err != nil || !ok {
		return false, err
	}
	return hasTimestampAtOrAfterTx(ctx, tx, query, cutoff, args...)
}

func hasTimestampAtOrAfterTx(ctx context.Context, tx *sql.Tx, query string, cutoff time.Time, args ...any) (bool, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		if raw == "" {
			continue
		}
		ts, parseErr := time.Parse(time.RFC3339Nano, raw)
		if parseErr != nil || !ts.Before(cutoff) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (t *requestTx) validateAskCardReviewIDTx(raw string) (bool, error) {
	hasCardRev, err := hasTable(t.ctx, t.tx, "card_reviews")
	if err != nil || !hasCardRev {
		return false, err
	}
	var cardID string
	err = t.tx.QueryRowContext(t.ctx, "SELECT card_id FROM card_reviews WHERE request_id=? AND id=?", t.RequestID, raw).Scan(&cardID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	activePause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, cardID)
	if err != nil {
		return true, err
	}
	if activePause != nil {
		return true, domain.Conflict("review-bound decisions are disabled while card review pause is active")
	}
	var latestID, latestState string
	err = t.tx.QueryRowContext(t.ctx, "SELECT id, state FROM card_reviews WHERE request_id=? AND card_id=? ORDER BY round DESC LIMIT 1", t.RequestID, cardID).Scan(&latestID, &latestState)
	if err != nil {
		return true, err
	}
	if latestID != raw {
		return true, domain.Conflict("review_id must match the latest review round for this card")
	}
	if latestState == string(domain.RequestReviewPassed) {
		return true, domain.Conflict("review_id cannot reference a passed review round")
	}
	return true, nil
}

func (t *requestTx) validateAskReviewIDTx(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if t.Actor != domain.Coordinator {
		return "", requestDenied()
	}
	if !observerUUID(raw) {
		return "", domain.Invalid("canonical review_id UUID required")
	}
	matchedCardReview := false
	if t.request.UsesTaskResult() {
		var err error
		matchedCardReview, err = t.validateAskCardReviewIDTx(raw)
		if err != nil {
			return "", err
		}
	}
	if !matchedCardReview {
		activePause, err := loadActiveRequestReviewPauseTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return "", err
		}
		if activePause != nil {
			return "", domain.Conflict("review-bound decisions are disabled while review pause is active")
		}
		var latestID, latestState string
		err = t.tx.QueryRowContext(t.ctx, "SELECT id, state FROM request_reviews WHERE request_id=? ORDER BY round DESC LIMIT 1", t.RequestID).Scan(&latestID, &latestState)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && latestID != raw) {
			return "", domain.Conflict("review_id must match the latest review round for this request")
		}
		if err != nil {
			return "", err
		}
		if latestState == string(domain.RequestReviewPassed) {
			return "", domain.Conflict("review_id cannot reference a passed review round")
		}
	}
	var openDup bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM request_decisions
 WHERE request_id=? AND json_extract(record,'$.choice')=''
  AND coalesce(json_extract(record,'$.author'),'')='coordinator'
  AND coalesce(json_extract(record,'$.review_id'),'')=?
)`, t.RequestID, raw).Scan(&openDup); err != nil {
		return "", err
	}
	if openDup {
		return "", domain.Conflict("an unresolved review-bound decision already exists for this review")
	}
	return raw, nil
}

func (t *requestTx) validateReviewPauseClear(in RequestInput) (*domain.RequestReviewPause, error) {
	if t.Actor != domain.RequestOwner {
		return nil, requestDenied()
	}
	if t.request.State != "in_progress" {
		return nil, domain.Conflict("request must be in progress")
	}
	if t.request.PlanApprovalPending() {
		return nil, domain.Conflict("request plan approval is required before implementation")
	}
	if !observerUUID(in.ExpectedPauseID) {
		return nil, domain.Invalid("canonical expected_pause_id UUID required")
	}
	if err := t.checkNoActiveWorkForReviewContinue(); err != nil {
		return nil, err
	}
	pause, err := loadActiveRequestReviewPauseTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return nil, err
	}
	if pause == nil {
		return nil, domain.Conflict("no active review pause exists")
	}
	if pause.PauseID != in.ExpectedPauseID {
		return nil, domain.Conflict("expected_pause_id does not match current review pause")
	}
	return pause, nil
}

func (t *requestTx) clearReviewPause(in RequestInput, guard *RequestCommitGuard) (domain.RequestReviewPauseClearResult, error) {
	pause, err := t.validateReviewPauseClear(in)
	if err != nil {
		return domain.RequestReviewPauseClearResult{}, err
	}
	if err := t.clearExpectedReviewPauseTx(pause.PauseID); err != nil {
		return domain.RequestReviewPauseClearResult{}, err
	}
	notice := fmt.Sprintf("Owner cleared mandatory review pause (pause_id=%s, previous mode=%s).", pause.PauseID, pause.Mode)
	if err := postReviewContinueNotice(t.ctx, t.tx, t.RequestID, t.now, notice, false); err != nil {
		return domain.RequestReviewPauseClearResult{}, err
	}
	var policy *ReviewPolicy
	var hint CandidateRevisionHint
	if guard != nil {
		policy = guard.ReviewPolicy
		hint = CandidateRevisionHint{
			Revision: guard.VerifiedCandidateHead,
			Invalid:  guard.VerifiedCandidateHeadInvalid,
		}
	}
	budget, err := t.buildRequestReviewBudget(hint, policy)
	if err != nil {
		return domain.RequestReviewPauseClearResult{}, err
	}
	return domain.RequestReviewPauseClearResult{
		Cleared: true,
		PauseID: pause.PauseID,
		Budget:  budget,
	}, nil
}

func (t *requestTx) planReviewPauseClearAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool) (RequestMutationPlan, error) {
	if _, err := t.validateReviewPauseClear(in); err != nil {
		return RequestMutationPlan{}, err
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return RequestMutationPlan{}, nil
	}
	cards, _, allReady, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err != nil || !allReady || len(cards) == 0 {
		return RequestMutationPlan{}, err
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp:   true,
		VerifyCandidateTip: true,
		Action:             "review-pause-clear",
		ProjectID:          t.request.ProjectID,
		ProjectRoot:        projectRoot,
		Workspace:          ws,
		CloseCards:         cards,
	}, nil
}
