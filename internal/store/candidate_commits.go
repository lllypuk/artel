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
	if card.Version != expectedVersion {
		return domain.RequestCard{}, domain.Conflict("card version mismatch")
	}
	if card.State != "development" && card.State != "review" {
		return domain.RequestCard{}, domain.Conflict("card must be in development or review to submit a candidate")
	}
	if active, err := t.hasActiveReview(); err != nil {
		return domain.RequestCard{}, err
	} else if active {
		return domain.RequestCard{}, domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return domain.RequestCard{}, err
	} else if activeChk {
		return domain.RequestCard{}, domain.Conflict("request acceptance checks are in progress")
	}
	ws, hasWS, err := loadRequestWorkspace(t.ctx, t.tx, target.RequestID)
	if err != nil {
		return domain.RequestCard{}, err
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return domain.RequestCard{}, domain.Conflict("request workspace is not ready")
	}
	return card, nil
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

	intent := domain.CandidateCommitIntent{
		ID:          uuid.NewV4().String(),
		RequestID:   target.RequestID,
		CardID:      target.CardID,
		CardVersion: card.Version,
		Claim:       target.Claim,
		AttemptNo:   1,
		Summary:     summary,
		Status:      domain.CandidateCommitSubmitted,
		CreatedAt:   t.now,
		UpdatedAt:   t.now,
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO candidate_commit_intents(
 id,request_id,card_id,card_version,claim,attempt_no,idempotency_key,summary,status,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		intent.ID, intent.RequestID, intent.CardID, intent.CardVersion, intent.Claim,
		intent.AttemptNo, key, intent.Summary, string(intent.Status), intent.CreatedAt, intent.UpdatedAt,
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
	if expectedVersion < 1 || !validResultText(summary, 8192, true) {
		return domain.Invalid("expected_version and non-empty summary required")
	}
	if target.Actor != target.CardID || !observerUUID(target.Claim) {
		return requestDenied()
	}
	return nil
}

func scanCandidateCommitIntent(scan func(dest ...any) error) (domain.CandidateCommitIntent, error) {
	var out domain.CandidateCommitIntent
	var status string
	err := scan(
		&out.ID, &out.RequestID, &out.CardID, &out.CardVersion, &out.Claim,
		&out.AttemptNo, &out.Summary, &out.ExpectedTip, &out.TreeOID, &out.TargetSHA,
		&status, &out.FailureReason, &out.CreatedAt, &out.UpdatedAt,
	)
	if err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	out.Status = domain.CandidateCommitStatus(status)
	return out, nil
}

const selectCandidateCommitIntentCols = `SELECT id,request_id,card_id,card_version,claim,attempt_no,summary,expected_tip,tree_oid,target_sha,status,failure_reason,created_at,updated_at FROM candidate_commit_intents`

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

// MarkCandidateCommitIntentPrepared durably persists expected_tip, tree_oid,
// and target_sha BEFORE the daemon executes the atomic Git branch CAS.
func (s *Store) MarkCandidateCommitIntentPrepared(ctx context.Context, id, expectedTip, treeOID, targetSHA string) error {
	if !observerUUID(id) || !validRevision(expectedTip) || !validRevision(treeOID) || !validRevision(targetSHA) {
		return domain.Invalid("valid intent id, expected_tip, tree_oid, and target_sha required")
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE candidate_commit_intents
 SET expected_tip=?, tree_oid=?, target_sha=?, status='prepared', updated_at=?
 WHERE id=? AND status='submitted'`, expectedTip, treeOID, targetSHA, now, id)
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
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE candidate_commit_intents
 SET status=?, updated_at=? WHERE id=? AND status='prepared'`, string(finalStatus), now, intent.ID); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	intent.Status = finalStatus
	intent.UpdatedAt = now

	if err := finalizeCardSubmissionForIntentTx(ctx, tx, s.CallbackClients(), intent, now); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	if err := closeClaimedAssignmentForIntentTx(ctx, tx, intent, obs, "", now); err != nil {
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
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE candidate_commit_intents
 SET status='aborted', failure_reason=?, updated_at=?
 WHERE id=? AND status IN ('submitted','prepared')`, reason, now, intent.ID); err != nil {
		return domain.CandidateCommitIntent{}, err
	}
	intent.Status = domain.CandidateCommitAborted
	intent.FailureReason = reason
	intent.UpdatedAt = now

	if err := closeClaimedAssignmentForIntentTx(ctx, tx, intent, obs, reason, now); err != nil {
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
	if req.UsesReviewFlow() && card.State == "review" {
		in.ReviewAction = domain.CardReviewActionResubmit
	}
	if _, err := t.move(in, &RequestCommitGuard{ExpectedMoveRevision: intent.TargetSHA}); err != nil {
		return err
	}
	// Wake coordinator cleanly with the committed candidate revision.
	_, err = tx.ExecContext(ctx, `UPDATE acp_assignments
 SET directed=1 WHERE request_id=? AND participant=? AND phase='idle'`, intent.RequestID, domain.Coordinator)
	return err
}

func closeClaimedAssignmentForIntentTx(
	ctx context.Context,
	tx *sql.Tx,
	intent domain.CandidateCommitIntent,
	obs ACPTurnFinish,
	blockReason string,
	now string,
) error {
	var projectID string
	if err := tx.QueryRowContext(ctx, "SELECT project_id FROM work_requests WHERE id=?", intent.RequestID).Scan(&projectID); err != nil {
		return err
	}
	var currentClaim, currentPhase string
	err := tx.QueryRowContext(ctx, `SELECT claim, phase FROM acp_assignments WHERE request_id=? AND participant=?`, intent.RequestID, intent.CardID).Scan(&currentClaim, &currentPhase)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if currentClaim != intent.Claim {
		return nil
	}
	nextPhase := "idle"
	handedOff := 1
	outcome := "completed"
	blocked := 0
	if blockReason != "" {
		nextPhase = "blocked"
		handedOff = 0
		outcome = "stalled"
		blocked = 1
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments
 SET phase=?, claim='', handed_off=?, directed=0
 WHERE request_id=? AND participant=? AND claim=?`, nextPhase, handedOff, intent.RequestID, intent.CardID, intent.Claim); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_turns
 SET status='closed', outcome=?, handed_off=?, blocked=?, ended_at=?
 WHERE claim_id=? AND status='open'`, outcome, handedOff, blocked, now, intent.Claim); err != nil {
		return err
	}
	if blockReason != "" {
		msg := domain.ChannelMessage{
			ID:        uuid.NewV4().String(),
			RequestID: intent.RequestID,
			Author:    domain.Coordinator,
			Recipient: domain.RequestOwner,
			Text:      "Candidate commit aborted: " + blockReason,
			CreatedAt: now,
		}
		raw, mErr := json.Marshal(msg)
		if mErr != nil {
			return mErr
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO request_channel(request_id,id,record) VALUES(?,?,?)`, intent.RequestID, msg.ID, string(raw)); err != nil {
			return err
		}
	}
	_ = obs
	_ = projectID
	return nil
}
