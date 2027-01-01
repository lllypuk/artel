package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func validateSubmitCandidatePreconditions(t *requestTx, target RequestTarget, expectedVersion int64) (domain.RequestCard, error) {
	if err := t.requireSupportedProtocol(); err != nil {
		return domain.RequestCard{}, err
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return domain.RequestCard{}, err
	}
	if t.request.State != "in_progress" {
		return domain.RequestCard{}, domain.Conflict("request must be in progress")
	}
	if t.request.PlanApprovalPending() {
		return domain.RequestCard{}, domain.Conflict("request plan approval is required before implementation")
	}
	card, err := t.card(target.CardID)
	if err != nil {
		return domain.RequestCard{}, err
	}
	if err := validateSubmitCandidateCardState(t, card, expectedVersion); err != nil {
		return domain.RequestCard{}, err
	}
	if t.request.UsesTaskResult() {
		if err := validateSubmitCandidateTaskResultFences(t, target); err != nil {
			return domain.RequestCard{}, err
		}
		return card, nil
	}
	if err := validateSubmitCandidateLegacyFences(t, target); err != nil {
		return domain.RequestCard{}, err
	}
	return card, nil
}

func validateSubmitCandidateTaskResultFences(t *requestTx, target RequestTarget) error {
	if active, err := hasActiveCardReviewTx(t.ctx, t.tx, target.CardID); err != nil {
		return err
	} else if active {
		return domain.Conflict("card review is in progress")
	}
	if activeChk, err := hasActiveCardAcceptanceChecksTx(t.ctx, t.tx, target.CardID); err != nil {
		return err
	} else if activeChk {
		return domain.Conflict("card acceptance checks are in progress")
	}
	if activeOp, err := hasActiveTechOpForCardTx(t.ctx, t.tx, target.RequestID, target.CardID); err != nil {
		return err
	} else if activeOp {
		return domain.Conflict("card technical operation is in progress")
	}
	if stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, target.CardID); err != nil {
		return err
	} else if stop != nil {
		return domain.Conflict("card review is stopped after repeated findings; clear repeat stop before submitting candidate")
	}
	cardWS, hasCardWS, wsErr := loadCardWorkspace(t.ctx, t.tx, target.CardID)
	if wsErr != nil {
		return wsErr
	}
	if !hasCardWS || cardWS.State != RequestWorkspaceReady {
		return domain.Conflict("card workspace is not ready")
	}
	return nil
}

func validateSubmitCandidateLegacyFences(t *requestTx, target RequestTarget) error {
	if active, err := t.hasActiveReview(); err != nil {
		return err
	} else if active {
		return domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return err
	} else if activeChk {
		return domain.Conflict("request acceptance checks are in progress")
	}
	if activeOp, err := hasActiveTechOpTx(t.ctx, t.tx, target.RequestID); err != nil {
		return err
	} else if activeOp {
		return domain.Conflict("request technical operation is in progress")
	}
	ws, hasWS, err := loadRequestWorkspace(t.ctx, t.tx, target.RequestID)
	if err != nil {
		return err
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return domain.Conflict("request workspace is not ready")
	}
	return nil
}

func isReviewFlowSubmissionStage(state string) bool {
	switch state {
	case "review", "testing", "pull_request", "release":
		return true
	default:
		return false
	}
}

func validateSubmitCandidateCardState(t *requestTx, card domain.RequestCard, expectedVersion int64) error {
	if card.Version != expectedVersion {
		return domain.Conflict("card version mismatch")
	}
	if t.request.UsesReviewFlow() {
		if card.State != "development" {
			if !isReviewFlowSubmissionStage(card.State) || card.ReviewStatus != domain.CardReviewStatusReworkRequested {
				return domain.Conflict("card must be in development or in a review-flow stage with review_status=rework_requested to submit a candidate")
			}
		}
		_, err := t.requireDependenciesAccepted(card.DependsOn)
		return err
	}
	if card.State != "development" {
		return domain.Conflict("legacy card must be in development to submit a candidate")
	}
	return t.requireDependenciesDone(card.DependsOn)
}

// SubmitCandidateCommitIntent records a durable 'submitted' candidate commit
// intent during an active developer turn and returns HTTP 202 immediately
// without waiting for the writer process to exit. It enforces single-submit
// per claim (rejecting a second key for the same claim with 409) and one open
// intent per request.
func (s *Store) SubmitCandidateCommitIntent(
	ctx context.Context,
	target RequestTarget,
	key string,
	expectedVersion int64,
	summary string,
) (Result, error) {
	if err := validateSubmitCandidateArgs(target, key, expectedVersion, summary); err != nil {
		return Result{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: s.acpNow().UTC().Format(time.RFC3339Nano), callbackClients: s.CallbackClients()}
	if err = t.authorize(); err != nil {
		return Result{}, err
	}
	m := requestMutation(target, key, RequestInput{ExpectedVersion: expectedVersion, Summary: summary})
	if replay, found, rErr := resultReplay(ctx, tx, m, false); rErr != nil {
		return Result{}, rErr
	} else if found {
		return replay, nil
	}
	card, err := validateSubmitCandidatePreconditions(&t, target, expectedVersion)
	if err != nil {
		return Result{}, err
	}

	var expectedTip string
	if tipErr := tx.QueryRowContext(ctx, `SELECT coalesce(
 (SELECT start_head FROM acp_turn_starts WHERE claim_id=?),
 (SELECT start_head FROM acp_turns WHERE claim_id=?),
 ''
)`, target.Claim, target.Claim).Scan(&expectedTip); tipErr != nil && !errors.Is(tipErr, sql.ErrNoRows) {
		return Result{}, tipErr
	}
	if !validRevision(expectedTip) {
		return Result{}, domain.Conflict("turn start branch head was not verified; cannot safely pin candidate commit")
	}
	attemptNo := 1
	if aErr := tx.QueryRowContext(ctx, `SELECT coalesce(attempt_no,1) FROM acp_turns WHERE claim_id=?`, target.Claim).Scan(&attemptNo); aErr != nil && !errors.Is(aErr, sql.ErrNoRows) {
		return Result{}, aErr
	}
	if attemptNo < 1 {
		attemptNo = 1
	}
	intent := domain.CandidateCommitIntent{
		ID:          uuid.NewV4().String(),
		RequestID:   target.RequestID,
		CardID:      target.CardID,
		CardVersion: card.Version,
		Claim:       target.Claim,
		AttemptNo:   attemptNo,
		Summary:     summary,
		ExpectedTip: expectedTip,
		Status:      domain.CandidateCommitSubmitted,
		CreatedAt:   t.now,
		UpdatedAt:   t.now,
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO candidate_commit_intents(
 id,request_id,card_id,card_version,claim,attempt_no,idempotency_key,summary,expected_tip,status,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		intent.ID, intent.RequestID, intent.CardID, intent.CardVersion, intent.Claim,
		intent.AttemptNo, key, intent.Summary, intent.ExpectedTip, string(intent.Status), intent.CreatedAt, intent.UpdatedAt,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return Result{}, domain.Conflict("a candidate commit submission is already recorded for this claim or request")
		}
		return Result{}, err
	}
	body, err := json.Marshal(intent)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: http.StatusAccepted, Body: body}
	if err = resultReceiptWithClaim(ctx, tx, m, res, target); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

func validateSubmitCandidateArgs(target RequestTarget, key string, expectedVersion int64, summary string) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(target.RequestID) || !observerUUID(target.CardID) {
		return domain.Invalid("canonical request and card UUID required")
	}
	if expectedVersion < 1 || !validResultText(summary, 4096, true) {
		return domain.Invalid("expected_version and non-empty summary (<= 4096 bytes) required")
	}
	if target.Actor != target.CardID || !observerUUID(target.Claim) {
		return requestDenied()
	}
	return nil
}

// VerifyCandidateCommitIntentActiveForGit re-verifies inside SQLite that the
// intent's claim is still the active running assignment and that the card
// state, version, and dependencies still match before any Git mutation runs.
func (s *Store) VerifyCandidateCommitIntentActiveForGit(ctx context.Context, intentID string) (domain.CandidateCommitIntent, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, selectCandidateCommitIntentCols+` WHERE id=?`, intentID)
	intent, err := scanCandidateCommitIntent(row.Scan)
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	if intent.Status != domain.CandidateCommitSubmitted && intent.Status != domain.CandidateCommitPrepared {
		return domain.CandidateCommitIntent{}, domain.Conflict("candidate commit intent is no longer open")
	}
	var phase, claim string
	if err := tx.QueryRowContext(ctx, `SELECT phase, claim FROM acp_assignments WHERE request_id=? AND participant=?`, intent.RequestID, intent.CardID).Scan(&phase, &claim); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.CandidateCommitIntent{}, domain.Conflict("candidate commit assignment no longer exists")
		}
		return domain.CandidateCommitIntent{}, err
	}
	if phase != "running" || claim != intent.Claim {
		return domain.CandidateCommitIntent{}, domain.Conflict("candidate commit claim is no longer active")
	}
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", intent.RequestID))
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{Action: "submit-candidate", Actor: intent.CardID, RequestID: intent.RequestID, CardID: intent.CardID, Claim: intent.Claim}, request: req}
	if _, err := validateSubmitCandidatePreconditions(&t, t.RequestTarget, intent.CardVersion); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	return intent, tx.Commit()
}

func scanCandidateCommitIntent(scan func(dest ...any) error) (domain.CandidateCommitIntent, error) {
	var out domain.CandidateCommitIntent
	var status string
	err := scan(
		&out.ID, &out.RequestID, &out.CardID, &out.CardVersion, &out.Claim,
		&out.AttemptNo, &out.Summary, &out.ExpectedTip, &out.IndexTreeOID, &out.TreeOID, &out.TargetSHA,
		&status, &out.FailureReason, &out.CreatedAt, &out.UpdatedAt,
	)
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	out.Status = domain.CandidateCommitStatus(status)
	return out, nil
}

const selectCandidateCommitIntentCols = `SELECT id,request_id,card_id,card_version,claim,attempt_no,summary,expected_tip,index_tree_oid,tree_oid,target_sha,status,failure_reason,created_at,updated_at FROM candidate_commit_intents`

func hasOpenCandidateCommitIntentTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	exists, err := hasTable(ctx, tx, "candidate_commit_intents")
	if err != nil || !exists {
		return false, err
	}
	var open bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM candidate_commit_intents
 WHERE request_id=? AND status IN ('submitted','prepared')
)`, requestID).Scan(&open)
	return open, err
}

func hasOpenCandidateCommitIntentForCardTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (bool, error) {
	exists, err := hasTable(ctx, tx, "candidate_commit_intents")
	if err != nil || !exists {
		return false, err
	}
	var open bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM candidate_commit_intents
 WHERE request_id=? AND card_id=? AND status IN ('submitted','prepared')
)`, requestID, cardID).Scan(&open)
	return open, err
}

// OpenCandidateCommitIntentForClaim loads the open ('submitted' or 'prepared')
// candidate commit intent for claim, if any.
func (s *Store) OpenCandidateCommitIntentForClaim(ctx context.Context, claim string) (*domain.CandidateCommitIntent, error) {
	if !observerUUID(claim) {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx, selectCandidateCommitIntentCols+` WHERE claim=? AND status IN ('submitted','prepared')`, claim)
	intent, err := scanCandidateCommitIntent(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &intent, nil
}

// ListOpenCandidateCommitIntents returns every open ('submitted' or 'prepared')
// candidate commit intent ordered by creation time for startup reconciliation.
func (s *Store) ListOpenCandidateCommitIntents(ctx context.Context) ([]domain.CandidateCommitIntent, error) {
	rows, err := s.db.QueryContext(ctx, selectCandidateCommitIntentCols+` WHERE status IN ('submitted','prepared') ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.CandidateCommitIntent
	for rows.Next() {
		intent, err := scanCandidateCommitIntent(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, intent)
	}
	return out, rows.Err()
}

// MarkCandidateCommitIntentPrepared durably persists expected_tip,
// index_tree_oid, tree_oid, and target_sha BEFORE the daemon executes the
// atomic Git branch CAS.
func (s *Store) MarkCandidateCommitIntentPrepared(ctx context.Context, id, expectedTip, indexTreeOID, treeOID, targetSHA string) error {
	if !observerUUID(id) || !validRevision(expectedTip) || !validRevision(indexTreeOID) || !validRevision(treeOID) || !validRevision(targetSHA) {
		return domain.Invalid("valid intent id, expected_tip, index_tree_oid, tree_oid, and target_sha required")
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE candidate_commit_intents
 SET expected_tip=?, index_tree_oid=?, tree_oid=?, target_sha=?, status='prepared', updated_at=?
 WHERE id=? AND status='submitted'`, expectedTip, indexTreeOID, treeOID, targetSHA, now, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return domain.Conflict("candidate commit intent is no longer in submitted state")
	}
	return nil
}

// CompleteCandidateCommitIntent atomically transitions an open candidate commit
// intent into applied or reconciled, submits/resubmits the card onto the exact
// verified target_sha, wakes coordinator, and closes the developer's active
// ACP claim cleanly without triggering no_handoff.
func (s *Store) CompleteCandidateCommitIntent(
	ctx context.Context,
	intentID string,
	finalStatus domain.CandidateCommitStatus,
	obs ACPTurnFinish,
) (domain.CandidateCommitIntent, error) {
	return s.CompleteCandidateCommitIntentWithVerifier(ctx, intentID, finalStatus, obs, false)
}

// CompleteCandidateCommitIntentWithVerifier atomically transitions an open
// candidate commit intent into applied or reconciled, submits/resubmits the
// card onto target_sha, auto-queues candidate_check when either a durable
// binding or a static runtime delivery_checks verifier is configured, and
// closes the developer's active ACP claim cleanly without triggering no_handoff.
func (s *Store) CompleteCandidateCommitIntentWithVerifier(
	ctx context.Context,
	intentID string,
	finalStatus domain.CandidateCommitStatus,
	obs ACPTurnFinish,
	hasRuntimeDeliveryChecks bool,
) (domain.CandidateCommitIntent, error) {
	if !observerUUID(intentID) {
		return domain.CandidateCommitIntent{}, domain.Invalid("canonical intent UUID required")
	}
	if finalStatus != domain.CandidateCommitApplied && finalStatus != domain.CandidateCommitReconciled {
		return domain.CandidateCommitIntent{}, domain.Invalid("finalStatus must be applied or reconciled")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, selectCandidateCommitIntentCols+` WHERE id=?`, intentID)
	intent, err := scanCandidateCommitIntent(row.Scan)
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	if intent.Status == domain.CandidateCommitApplied || intent.Status == domain.CandidateCommitReconciled {
		return intent, tx.Commit()
	}
	if intent.Status != domain.CandidateCommitPrepared || !validRevision(intent.TargetSHA) {
		return domain.CandidateCommitIntent{}, domain.Conflict("candidate commit intent must be prepared with target_sha before completion")
	}
	nowTime := s.acpNow()
	now := nowTime.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE candidate_commit_intents
 SET status=?, updated_at=? WHERE id=? AND status='prepared'`, string(finalStatus), now, intent.ID); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	intent.Status = finalStatus
	intent.UpdatedAt = now

	if err := finalizeCardSubmissionForIntentTx(ctx, tx, s.CallbackClients(), intent, now, hasRuntimeDeliveryChecks); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	if err := closeClaimedAssignmentForIntentTx(ctx, tx, s.CallbackClients(), intent, obs, "", nowTime, now); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	return intent, tx.Commit()
}

// AbortCandidateCommitIntent marks an open intent aborted fail-closed and
// blocks the associated assignment so no writer is orphaned and no branch ref
// is overwritten.
func (s *Store) AbortCandidateCommitIntent(
	ctx context.Context,
	intentID, reason string,
	obs ACPTurnFinish,
) (domain.CandidateCommitIntent, error) {
	if !observerUUID(intentID) {
		return domain.CandidateCommitIntent{}, domain.Invalid("canonical intent UUID required")
	}
	if strings.TrimSpace(reason) == "" {
		reason = "candidate commit verification failed"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, selectCandidateCommitIntentCols+` WHERE id=?`, intentID)
	intent, err := scanCandidateCommitIntent(row.Scan)
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	if intent.Status != domain.CandidateCommitSubmitted && intent.Status != domain.CandidateCommitPrepared {
		return intent, tx.Commit()
	}
	nowTime := s.acpNow()
	now := nowTime.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE candidate_commit_intents
 SET status='aborted', failure_reason=?, updated_at=?
 WHERE id=? AND status IN ('submitted','prepared')`, reason, now, intent.ID); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	intent.Status = domain.CandidateCommitAborted
	intent.FailureReason = reason
	intent.UpdatedAt = now

	if err := closeClaimedAssignmentForIntentTx(ctx, tx, s.CallbackClients(), intent, obs, reason, nowTime, now); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	return intent, tx.Commit()
}

func finalizeCardSubmissionForIntentTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	intent domain.CandidateCommitIntent,
	now string,
	hasRuntimeDeliveryChecks bool,
) error {
	t := requestTx{
		ctx: ctx,
		tx:  tx,
		RequestTarget: RequestTarget{
			Action:    "move",
			Actor:     intent.CardID,
			RequestID: intent.RequestID,
			CardID:    intent.CardID,
		},
		now:             now,
		callbackClients: clients,
	}
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", intent.RequestID))
	if err != nil {
		return err
	}
	t.request = req
	card, err := t.card(intent.CardID)
	if err != nil {
		return err
	}
	if card.Version != intent.CardVersion {
		return domain.Conflict("card version changed while finalizing candidate commit intent")
	}
	in := RequestInput{
		State:           "review",
		ExpectedVersion: card.Version,
		Revision:        intent.TargetSHA,
		Reason:          intent.Summary,
	}
	if req.UsesReviewFlow() && isReviewFlowSubmissionStage(card.State) {
		in.State = card.State
		in.ReviewAction = domain.CardReviewActionResubmit
	}
	if _, err := t.move(in, &RequestCommitGuard{ExpectedMoveRevision: intent.TargetSHA}); err != nil {
		return err
	}
	// Reload post-move card version so any auto-queued candidate_check binds to
	// the exact post-move version + TargetSHA inside the same transaction.
	postCard, err := t.card(intent.CardID)
	if err != nil {
		return err
	}
	hasDeliveryChecks := hasRuntimeDeliveryChecks
	if !hasDeliveryChecks {
		var err error
		hasDeliveryChecks, err = hasProjectDeliveryCheckBindingTx(ctx, tx, req.ProjectID)
		if err != nil {
			return err
		}
	}
	if hasDeliveryChecks {
		var activeOp bool
		var activeErr error
		if req.UsesTaskResult() {
			activeOp, activeErr = hasActiveTechOpForCardTx(ctx, tx, intent.RequestID, postCard.ID)
		} else {
			activeOp, activeErr = hasActiveTechOpTx(ctx, tx, intent.RequestID)
		}
		if activeErr != nil {
			return activeErr
		}
		if !activeOp {
			if _, err := insertQueuedTechOpTx(ctx, tx, intent.RequestID, postCard.ID, postCard.Version, intent.TargetSHA, domain.TechOpKindCandidateCheck, now); err != nil {
				return err
			}
		}
		// Do not wake coordinator (or re-claim developer) until the queued candidate_check completes.
		return nil
	}
	if req.IsDirectMode() {
		// Direct-mode requests never create or wake a coordinator assignment.
		return nil
	}
	if req.UsesTaskResult() {
		if pause, pErr := loadActiveCardReviewPauseTx(ctx, tx, postCard.ID); pErr != nil {
			return pErr
		} else if pause != nil && pause.Mode == domain.ReviewPauseModeLocalRework {
			// Under per-card local_rework pause, review_candidate_ready notifies
			// the owner without waking the coordinator unsolicitedly.
			return nil
		}
		// Under task_result_v1 concurrency, the coordinator may still be running
		// another turn when this card submits; persist the wake regardless of phase
		// so the coordinator immediately re-claims once its current turn finishes.
		return wakeCoordinatorForCardReviewTx(ctx, tx, intent.RequestID)
	}
	// Wake coordinator cleanly with a normal wake (not a directed message).
	_, err = tx.ExecContext(ctx, `UPDATE acp_assignments
 SET wake=wake+1 WHERE request_id=? AND participant=? AND phase='idle'`, intent.RequestID, domain.Coordinator)
	return err
}

func closeClaimedAssignmentForIntentTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	intent domain.CandidateCommitIntent,
	obs ACPTurnFinish,
	blockReason string,
	nowTime time.Time,
	now string,
) error {
	var projectID string
	if err := tx.QueryRowContext(ctx, "SELECT project_id FROM work_requests WHERE id=?", intent.RequestID).Scan(&projectID); err != nil {
		return err
	}
	var currentClaim, currentPhase, currentSession string
	err := tx.QueryRowContext(ctx, `SELECT claim, phase, session FROM acp_assignments WHERE request_id=? AND participant=?`, intent.RequestID, intent.CardID).Scan(&currentClaim, &currentPhase, &currentSession)
	if errors.Is(err, sql.ErrNoRows) {
		if blockReason == "" {
			return domain.Conflict("candidate commit assignment no longer exists")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if currentClaim != intent.Claim || currentPhase != "running" {
		if blockReason == "" {
			return domain.Conflict("candidate commit assignment claim is no longer active")
		}
		return nil
	}
	nextPhase := "idle"
	handedOff := 1
	if blockReason != "" {
		nextPhase = "blocked"
		handedOff = 0
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments
 SET phase=?, claim='', handed_off=?
 WHERE request_id=? AND participant=? AND claim=?`, nextPhase, handedOff, intent.RequestID, intent.CardID, intent.Claim); err != nil {
		return err
	}
	assign := &ACPAssignment{
		ProjectID:   projectID,
		RequestID:   intent.RequestID,
		Participant: intent.CardID,
		Claim:       intent.Claim,
		Session:     currentSession,
	}
	if err := finishACPTurn(ctx, tx, assign, "running", handedOff, currentSession, blockReason, nextPhase, "", obs, nowTime, now); err != nil {
		return err
	}
	if blockReason != "" {
		if err := recordACPBlockTx(ctx, tx, clients, assign, "candidate commit aborted: "+blockReason, now); err != nil {
			return err
		}
	}
	return nil
}

// loadOwnerCandidateCommitSummaryTx returns an owner-only projection of an
// open (submitted/prepared) candidate commit intent, or the latest aborted
// intent while the request is still open. It returns nil when the latest intent
// already succeeded or no intent exists, and never exposes claim/idempotency
// keys or developer summaries.
func loadOwnerCandidateCommitSummaryTx(ctx context.Context, tx *sql.Tx, requestID string, requestClosed bool) (*domain.RequestCandidateCommitSummary, error) {
	hasTbl, err := hasTable(ctx, tx, "candidate_commit_intents")
	if err != nil || !hasTbl {
		return nil, err
	}
	var out domain.RequestCandidateCommitSummary
	var status string
	err = tx.QueryRowContext(ctx, `SELECT id,card_id,card_version,attempt_no,status,coalesce(expected_tip,''),coalesce(target_sha,''),coalesce(failure_reason,''),updated_at
 FROM candidate_commit_intents
 WHERE request_id=? AND status IN ('submitted','prepared')
 ORDER BY rowid DESC LIMIT 1`, requestID).Scan(
		&out.ID, &out.CardID, &out.CardVersion, &out.AttemptNo, &status,
		&out.ExpectedTip, &out.TargetSHA, &out.FailureReason, &out.UpdatedAt,
	)
	if err == nil {
		out.Status = domain.CandidateCommitStatus(status)
		return &out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if requestClosed {
		return nil, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT id,card_id,card_version,attempt_no,status,coalesce(expected_tip,''),coalesce(target_sha,''),coalesce(failure_reason,''),updated_at
 FROM candidate_commit_intents
 WHERE request_id=?
 ORDER BY rowid DESC LIMIT 1`, requestID).Scan(
		&out.ID, &out.CardID, &out.CardVersion, &out.AttemptNo, &status,
		&out.ExpectedTip, &out.TargetSHA, &out.FailureReason, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.Status = domain.CandidateCommitStatus(status)
	if out.Status != domain.CandidateCommitAborted {
		return nil, nil
	}
	return &out, nil
}
