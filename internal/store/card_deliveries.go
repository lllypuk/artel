package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func hasUnresolvedCardDeliveryTx(ctx context.Context, tx *sql.Tx, cardID string) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_deliveries")
	if err != nil || !hasTbl {
		return false, err
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_deliveries WHERE card_id=? AND state IN ('in_progress','unknown')
)`, cardID).Scan(&active)
	return active, err
}

func hasSucceededCardMergeToTargetTx(ctx context.Context, tx *sql.Tx, cardID string, resultVersion int64, headRevision, targetBranch string) (bool, error) {
	var merged bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_deliveries
 WHERE card_id=? AND result_version=? AND verified_revision=?
   AND action='merge_target_branch' AND state='succeeded' AND target_branch=?
)`, cardID, resultVersion, headRevision, targetBranch).Scan(&merged)
	return merged, err
}

// effectiveCardDeliveryReviewRequiredTx reports whether mandatory revmux review
// applies when gating per-card delivery.

func effectiveCardDeliveryReviewRequiredTx(ctx context.Context, tx *sql.Tx, req domain.Request) (bool, error) {
	rt := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: req.ID}, request: req}
	return rt.resolvedReviewRequired()
}

func verifyCardDeliveryGatesTx(ctx context.Context, tx *sql.Tx, req domain.Request, card domain.RequestCard, res domain.CardResult) error {
	reviewRequired, err := effectiveCardDeliveryReviewRequiredTx(ctx, tx, req)
	if err != nil {
		return err
	}
	if reviewRequired {
		if err := verifyCardLatestReviewPassedTx(ctx, tx, card.ID, res, "delivery"); err != nil {
			return err
		}
	}
	return verifyCardAcceptanceChecksPassedTx(ctx, tx, req.ID, req.ProjectID, card.ID, res, "delivery")
}

// PrepareCardDeliveryInput validates policy and verified-result preconditions
// for one per-card external delivery action before taking workspace locks.
type PrepareCardDeliveryInput struct {
	RequestID             string
	CardID                string
	IdempotencyKey        string
	Action                domain.DeliveryAction
	ExpectedRevision      string
	ExpectedResultVersion int64
	TargetBranch          string
}

// CardDeliveryPlan describes a verified per-card delivery ready for target execution.
type CardDeliveryPlan struct {
	Replay           *Result
	ProjectID        string
	RequestID        string
	CardID           string
	ResultVersion    int64
	Action           domain.DeliveryAction
	TargetBranch     string
	VerifiedRevision string
	BaseRevision     string
	Branch           string
	Workspace        RequestWorkspace
	Card             domain.VerifiedCard
	Policy           domain.RequestDeliveryPolicy
}

// BeginCardDeliveryInput records a write-ahead in_progress per-card delivery.
type BeginCardDeliveryInput struct {
	RequestID             string
	CardID                string
	IdempotencyKey        string
	Action                domain.DeliveryAction
	ExpectedRevision      string
	ExpectedResultVersion int64
	TargetBranch          string
	ExpectedWorkspace     RequestWorkspace
}

// ClaimedCardDelivery holds the durable in_progress per-card delivery and attempt.
type ClaimedCardDelivery struct {
	Replay   *Result
	Delivery domain.CardDelivery
	Attempt  domain.RevisionDeliveryAttempt
	Policy   domain.RequestDeliveryPolicy
	Card     domain.VerifiedCard
}

// CardDeliveryPage returns a paginated slice of per-card deliveries.
type CardDeliveryPage struct {
	Items     []domain.CardDelivery `json:"items"`
	NextAfter int64                 `json:"next_after"`
}

func cardDeliveryMutation(requestID, cardID, key string, action domain.DeliveryAction, revision, targetBranch string, expectedResultVersion int64) Mutation {
	return Mutation{
		Key:    key,
		Method: revisionDeliveryMethod,
		Path:   "/acp/v1/requests/" + requestID + "/cards/" + cardID + "/deliveries",
		Hash: observerHash(struct {
			RequestID             string                `json:"request_id"`
			CardID                string                `json:"card_id"`
			Action                domain.DeliveryAction `json:"action"`
			Revision              string                `json:"revision"`
			TargetBranch          string                `json:"target_branch,omitempty"`
			ExpectedResultVersion int64                 `json:"expected_result_version,omitempty"`
		}{
			RequestID:             requestID,
			CardID:                cardID,
			Action:                action,
			Revision:              revision,
			TargetBranch:          targetBranch,
			ExpectedResultVersion: expectedResultVersion,
		}),
	}
}

func checkCardDeliveryIdempotencyTx(ctx context.Context, tx *sql.Tx, m Mutation) (Result, bool, error) {
	replay, found, err := resultReplay(ctx, tx, m, false)
	if err != nil || found {
		return replay, found, err
	}
	var reqPath, reqHash, state string
	err = tx.QueryRowContext(ctx, "SELECT request_path,request_hash,state FROM card_deliveries WHERE idempotency_key=?", m.Key).Scan(&reqPath, &reqHash, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, err
	}
	if reqPath != m.Path || reqHash != m.Hash {
		return Result{}, false, domain.Conflict("idempotency key reused for a different request")
	}
	if state == domain.RevisionDeliveryStateInProgress {
		return Result{}, false, domain.Conflict("card delivery action is already in progress")
	}
	return Result{}, false, domain.Conflict("idempotency key already used")
}

func collectUnmergedGitDepBranchesTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID string,
	dependsOn []string,
	requestedTarget string,
) ([]string, error) {
	sortedDeps := slices.Clone(dependsOn)
	slices.Sort(sortedDeps)
	var unmergedBranches []string
	for _, depID := range sortedDeps {
		depState, hasSt, err := loadCardResultStateTx(ctx, tx, depID)
		if err != nil {
			return nil, err
		}
		if !hasSt || depState.AcceptanceState != domain.CardAcceptanceStateAccepted || depState.AcceptedResultVersion < 1 {
			return nil, domain.Conflict("upstream dependency result is not accepted")
		}
		depRes, hasRes, err := loadCardResultByVersionTx(ctx, tx, requestID, depID, depState.AcceptedResultVersion)
		if err != nil {
			return nil, err
		}
		if !hasRes || depRes.DeliverableKind != domain.DeliverableKindGit {
			continue
		}
		if requestedTarget != "" && depRes.Branch != "" && requestedTarget == depRes.Branch {
			continue
		}
		merged, err := hasSucceededCardMergeToTargetTx(ctx, tx, depID, depState.AcceptedResultVersion, depRes.HeadRevision, requestedTarget)
		if err != nil {
			return nil, err
		}
		if !merged {
			unmergedBranches = append(unmergedBranches, depRes.Branch)
		}
	}
	return unmergedBranches, nil
}

func validateCardDeliveryTargetBranchTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	card domain.RequestCard,
	action domain.DeliveryAction,
	requestedTarget string,
) (string, error) {
	requestedTarget = strings.TrimSpace(requestedTarget)
	if requestedTarget != "" && !domain.ValidDeliveryBranchName(requestedTarget) {
		return "", domain.Invalid("invalid target_branch")
	}
	if action == domain.DeliveryActionPublishBranch {
		return requestedTarget, nil
	}
	unmergedBranches, err := collectUnmergedGitDepBranchesTx(ctx, tx, req.ID, card.DependsOn, requestedTarget)
	if err != nil {
		return "", err
	}
	if requestedTarget != "" {
		if len(unmergedBranches) > 0 {
			return "", domain.Conflict("upstream git dependency is not merged into target_branch; target its branch or merge upstream first")
		}
		return requestedTarget, nil
	}
	if len(unmergedBranches) == 1 && unmergedBranches[0] != "" {
		return unmergedBranches[0], nil
	}
	if len(unmergedBranches) > 1 {
		return "", domain.Conflict("multiple unmerged upstream git dependencies; merge upstream first or specify target_branch")
	}
	return "", nil
}

func validateCardDeliveryPreconditionsTx(
	ctx context.Context,
	tx *sql.Tx,
	in PrepareCardDeliveryInput,
	expectedWS *RequestWorkspace,
) (CardDeliveryPlan, error) {
	if !observerUUID(in.CardID) {
		return CardDeliveryPlan{}, domain.Invalid("canonical card UUID required")
	}
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", in.RequestID))
	if errors.Is(err, sql.ErrNoRows) {
		return CardDeliveryPlan{}, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return CardDeliveryPlan{}, err
	}
	if !req.UsesTaskResult() {
		return CardDeliveryPlan{}, domain.Conflict("per-card deliveries require task_result_v1 protocol")
	}
	if req.State != "in_progress" && req.State != "done" {
		return CardDeliveryPlan{}, domain.Conflict("request must be in progress or done to publish a card result")
	}
	var archived bool
	if err := tx.QueryRowContext(ctx, "SELECT archived FROM projects WHERE id=?", req.ProjectID).Scan(&archived); err != nil {
		return CardDeliveryPlan{}, err
	}
	if archived {
		return CardDeliveryPlan{}, domain.Conflict("project is archived")
	}
	policy, err := loadRequestDeliveryPolicyTx(ctx, tx, req.ID, req.ProjectID)
	if err != nil {
		return CardDeliveryPlan{}, err
	}
	if !policy.Effective.Allows(in.Action) {
		return CardDeliveryPlan{}, domain.Conflict(fmt.Sprintf("delivery action %q is not allowed by effective delivery policy", in.Action))
	}
	return validateCardDeliveryResultAndWorkspaceTx(ctx, tx, req, policy, in, expectedWS)
}

func validateCardDeliveryResultAndWorkspaceTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	policy domain.RequestDeliveryPolicy,
	in PrepareCardDeliveryInput,
	expectedWS *RequestWorkspace,
) (CardDeliveryPlan, error) {
	card, res, err := loadAcceptedGitCardResultTx(ctx, tx, req.ID, in.CardID, in.ExpectedRevision)
	if err != nil {
		return CardDeliveryPlan{}, err
	}
	if in.ExpectedResultVersion < 0 {
		return CardDeliveryPlan{}, domain.Invalid("expected_result_version must be a positive integer")
	}
	if in.ExpectedResultVersion > 0 && res.ResultVersion != in.ExpectedResultVersion {
		return CardDeliveryPlan{}, domain.Conflict("expected_result_version does not match card's accepted result version")
	}
	if err := verifyCardDeliveryGatesTx(ctx, tx, req, card, res); err != nil {
		return CardDeliveryPlan{}, err
	}
	cardWS, err := validateCardDeliveryWorkspaceAndActiveTx(ctx, tx, card.ID, res.ResultVersion, res.Branch, in.Action, expectedWS)
	if err != nil {
		return CardDeliveryPlan{}, err
	}
	targetBranch, err := validateCardDeliveryTargetBranchTx(ctx, tx, req, card, in.Action, in.TargetBranch)
	if err != nil {
		return CardDeliveryPlan{}, err
	}
	return CardDeliveryPlan{
		ProjectID:        req.ProjectID,
		RequestID:        req.ID,
		CardID:           card.ID,
		ResultVersion:    res.ResultVersion,
		Action:           in.Action,
		TargetBranch:     targetBranch,
		VerifiedRevision: res.HeadRevision,
		BaseRevision:     res.BaseRevision,
		Branch:           res.Branch,
		Workspace:        cardWS,
		Card:             domain.VerifiedCard{CardID: card.ID, Version: card.Version, Revision: res.HeadRevision},
		Policy:           policy,
	}, nil
}

func loadAcceptedGitCardResultTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID, expectedRevision string,
) (domain.RequestCard, domain.CardResult, error) {
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", requestID, cardID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestCard{}, domain.CardResult{}, &domain.Error{Code: "not_found", Message: "card not found"}
	}
	if err != nil {
		return domain.RequestCard{}, domain.CardResult{}, err
	}
	if card.Spec.EffectiveDeliverableKind() != domain.DeliverableKindGit {
		return domain.RequestCard{}, domain.CardResult{}, domain.Conflict("git delivery requires a git deliverable card")
	}
	st, hasSt, err := loadCardResultStateTx(ctx, tx, card.ID)
	if err != nil {
		return domain.RequestCard{}, domain.CardResult{}, err
	}
	if !hasSt || st.AcceptanceState != domain.CardAcceptanceStateAccepted || st.AcceptedResultVersion < 1 {
		return domain.RequestCard{}, domain.CardResult{}, domain.Conflict("card result must be accepted before external delivery")
	}
	res, hasRes, err := loadCardResultByVersionTx(ctx, tx, requestID, card.ID, st.AcceptedResultVersion)
	if err != nil {
		return domain.RequestCard{}, domain.CardResult{}, err
	}
	if !hasRes || res.HeadRevision != expectedRevision {
		return domain.RequestCard{}, domain.CardResult{}, domain.Conflict("revision does not match card's accepted result")
	}
	return card, res, nil
}

func validateCardDeliveryWorkspaceAndActiveTx(
	ctx context.Context,
	tx *sql.Tx,
	cardID string,
	resultVersion int64,
	branch string,
	action domain.DeliveryAction,
	expectedWS *RequestWorkspace,
) (RequestWorkspace, error) {
	cardWS, hasWS, err := loadCardWorkspace(ctx, tx, cardID)
	if err != nil {
		return RequestWorkspace{}, err
	}
	if !hasWS || cardWS.State != RequestWorkspaceReady || cardWS.Branch != branch {
		return RequestWorkspace{}, domain.Conflict("card workspace is not ready for delivery")
	}
	if expectedWS != nil && !sameCardDeliveryWorkspace(cardWS, *expectedWS) {
		return RequestWorkspace{}, domain.Conflict("card workspace changed before delivery")
	}
	var openState string
	err = tx.QueryRowContext(ctx, `SELECT state FROM card_deliveries
 WHERE card_id=? AND state IN ('in_progress','unknown') LIMIT 1`, cardID).Scan(&openState)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return RequestWorkspace{}, err
	}
	if err == nil {
		return RequestWorkspace{}, domain.Conflict(fmt.Sprintf("card delivery already exists in state %s", openState))
	}
	var dupSucceeded bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_deliveries WHERE card_id=? AND result_version=? AND action=? AND state='succeeded'
)`, cardID, resultVersion, string(action)).Scan(&dupSucceeded); err != nil {
		return RequestWorkspace{}, err
	}
	if dupSucceeded {
		return RequestWorkspace{}, domain.Conflict(fmt.Sprintf("card delivery action %q already succeeded for result version %d", action, resultVersion))
	}
	return cardWS, nil
}

// PrepareCardDelivery validates idempotency, delivery policy, accepted result,
// target branch, and deduplication before acquiring workspace locks.
func (s *Store) PrepareCardDelivery(ctx context.Context, in PrepareCardDeliveryInput) (CardDeliveryPlan, error) {
	if err := validateDeliveryInputIDs(in.RequestID, in.IdempotencyKey, in.Action, in.ExpectedRevision); err != nil {
		return CardDeliveryPlan{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return CardDeliveryPlan{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := cardDeliveryMutation(in.RequestID, in.CardID, in.IdempotencyKey, in.Action, in.ExpectedRevision, strings.TrimSpace(in.TargetBranch), in.ExpectedResultVersion)
	if replay, found, err := checkCardDeliveryIdempotencyTx(ctx, tx, m); err != nil {
		return CardDeliveryPlan{}, err
	} else if found {
		return CardDeliveryPlan{Replay: &replay}, tx.Commit()
	}
	plan, err := validateCardDeliveryPreconditionsTx(ctx, tx, in, nil)
	if err != nil {
		return CardDeliveryPlan{}, err
	}
	return plan, tx.Commit()
}

// BeginCardDelivery commits a write-ahead in_progress per-card delivery and
// attempt inside an immediate SQLite transaction before calling external I/O.
func (s *Store) BeginCardDelivery(ctx context.Context, in BeginCardDeliveryInput) (ClaimedCardDelivery, error) {
	if err := validateDeliveryInputIDs(in.RequestID, in.IdempotencyKey, in.Action, in.ExpectedRevision); err != nil {
		return ClaimedCardDelivery{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ClaimedCardDelivery{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := cardDeliveryMutation(in.RequestID, in.CardID, in.IdempotencyKey, in.Action, in.ExpectedRevision, strings.TrimSpace(in.TargetBranch), in.ExpectedResultVersion)
	if replay, found, err := checkCardDeliveryIdempotencyTx(ctx, tx, m); err != nil {
		return ClaimedCardDelivery{}, err
	} else if found {
		return ClaimedCardDelivery{Replay: &replay}, tx.Commit()
	}
	prepIn := PrepareCardDeliveryInput{
		RequestID:             in.RequestID,
		CardID:                in.CardID,
		IdempotencyKey:        in.IdempotencyKey,
		Action:                in.Action,
		ExpectedRevision:      in.ExpectedRevision,
		ExpectedResultVersion: in.ExpectedResultVersion,
		TargetBranch:          in.TargetBranch,
	}
	plan, err := validateCardDeliveryPreconditionsTx(ctx, tx, prepIn, &in.ExpectedWorkspace)
	if err != nil {
		return ClaimedCardDelivery{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	delID := uuid.NewV4().String()
	attID := uuid.NewV4().String()

	if _, err := tx.ExecContext(ctx, `INSERT INTO card_deliveries(
 id,request_id,card_id,result_version,project_id,idempotency_key,request_path,request_hash,
 action,target_branch,verified_revision,base_revision,branch,state,version,attempt_count,
 active_attempt_id,project_policy_version,request_limit_version,external_ref,outcome_summary,
 unknown_reason,failure_reason,resolution,resolution_reason,created_at,updated_at,finished_at,resolved_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,'in_progress',1,1,?,?,?,'','','','','','',?,?,NULL,NULL)`,
		delID, plan.RequestID, plan.CardID, plan.ResultVersion, plan.ProjectID,
		m.Key, m.Path, m.Hash, string(plan.Action), plan.TargetBranch,
		plan.VerifiedRevision, plan.BaseRevision, plan.Branch,
		attID, plan.Policy.ProjectPolicyVersion, plan.Policy.RequestLimitVersion, now, now,
	); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ClaimedCardDelivery{}, domain.Conflict("card delivery action already active, unknown, or completed for this result version")
		}
		return ClaimedCardDelivery{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO card_delivery_attempts(
 id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
) VALUES(?,?,1,'in_progress','','','',?,NULL,'',NULL)`, attID, delID, now); err != nil {
		return ClaimedCardDelivery{}, err
	}
	if err := reserveDeliveryOutcomeReceiptTx(ctx, tx, m, delID); err != nil {
		return ClaimedCardDelivery{}, err
	}
	if plan.Action == domain.DeliveryActionCreatePullRequest {
		resSt, err := tx.ExecContext(ctx, `UPDATE card_result_state
 SET publication_state=?, updated_at=?
 WHERE card_id=? AND acceptance_state='accepted' AND accepted_result_version=?`,
			domain.CardPublicationStatePublishing, now, plan.CardID, plan.ResultVersion)
		if err != nil {
			return ClaimedCardDelivery{}, err
		}
		if n, err := resSt.RowsAffected(); err != nil || n != 1 {
			return ClaimedCardDelivery{}, domain.Conflict("card accepted result changed before delivery")
		}
	}
	delivery, err := loadCardDeliveryByIDTx(ctx, tx, delID)
	if err != nil {
		return ClaimedCardDelivery{}, err
	}
	return ClaimedCardDelivery{
		Delivery: delivery,
		Attempt: domain.RevisionDeliveryAttempt{
			ID: attID, DeliveryID: delID, AttemptNumber: 1,
			State: domain.RevisionDeliveryStateInProgress, StartedAt: now,
		},
		Policy: plan.Policy,
		Card:   plan.Card,
	}, tx.Commit()
}

func saveCardDeliveryOutcomeReceiptTx(ctx context.Context, tx *sql.Tx, deliveryID string, delivery domain.CardDelivery) error {
	var key, reqPath, reqHash string
	if err := tx.QueryRowContext(ctx, "SELECT idempotency_key,request_path,request_hash FROM card_deliveries WHERE id=?", deliveryID).Scan(&key, &reqPath, &reqHash); err != nil {
		return err
	}
	body, err := json.Marshal(delivery)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE mutation_receipts
 SET status=?, body=?
 WHERE key=? AND method=? AND path=? AND payload_hash=? AND status=? AND json_extract(body,'$.delivery_id')=?`,
		200, body, key, revisionDeliveryMethod, reqPath, reqHash, deliveryReceiptPendingStatus, deliveryID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return domain.Conflict("delivery idempotency reservation missing or owned by another operation")
	}
	return nil
}

func cardDeliveryMatchesCurrentAcceptedTx(ctx context.Context, tx *sql.Tx, d domain.CardDelivery) (bool, error) {
	st, hasSt, err := loadCardResultStateTx(ctx, tx, d.CardID)
	if err != nil {
		return false, err
	}
	if !hasSt || st.AcceptanceState != domain.CardAcceptanceStateAccepted || st.AcceptedResultVersion != d.ResultVersion {
		return false, nil
	}
	res, hasRes, err := loadCardResultByVersionTx(ctx, tx, d.RequestID, d.CardID, d.ResultVersion)
	if err != nil {
		return false, err
	}
	return hasRes && res.HeadRevision == d.VerifiedRevision, nil
}

func currentCardPublicationStateTx(ctx context.Context, tx *sql.Tx, cardID string) (string, error) {
	st, hasSt, err := loadCardResultStateTx(ctx, tx, cardID)
	if err != nil {
		return "", err
	}
	if hasSt && domain.ValidCardPublicationState(st.PublicationState) {
		return st.PublicationState, nil
	}
	return domain.CardPublicationStateNone, nil
}

func applyCardPublishedSideEffectsTx(ctx context.Context, tx *sql.Tx, d domain.CardDelivery, now string) error {
	matchesCurrent, err := cardDeliveryMatchesCurrentAcceptedTx(ctx, tx, d)
	if err != nil || !matchesCurrent {
		return err
	}
	// Only create_pull_request owns card_result_state.publication_state transitions;
	// publish_branch, merge_target_branch, and release preserve the card's existing
	// publication state (awaiting_publish_approval, pending_publish, published, or none)
	// and emit a valid card_delivery_updated event carrying that actual state.
	if d.Action != domain.DeliveryActionCreatePullRequest {
		pubState, err := currentCardPublicationStateTx(ctx, tx, d.CardID)
		if err != nil {
			return err
		}
		return insertRequestEventTx(ctx, tx, domain.RequestEvent{
			Kind:             domain.RequestEventCardDeliveryUpdated,
			RequestID:        d.RequestID,
			ProjectID:        d.ProjectID,
			OccurredAt:       now,
			CardID:           d.CardID,
			ResultVersion:    d.ResultVersion,
			DeliverableKind:  domain.DeliverableKindGit,
			DeliveryTarget:   domain.DeliveryTargetMR,
			PublicationState: pubState,
			Revision:         d.VerifiedRevision,
		})
	}
	resSt, err := tx.ExecContext(ctx, `UPDATE card_result_state
 SET publication_state=?, publication_ref=CASE WHEN ?!='' THEN ? ELSE publication_ref END, updated_at=?
 WHERE card_id=? AND acceptance_state='accepted' AND accepted_result_version=?`,
		domain.CardPublicationStatePublished, d.ExternalRef, d.ExternalRef, now, d.CardID, d.ResultVersion)
	if err != nil {
		return err
	}
	if n, err := resSt.RowsAffected(); err != nil || n != 1 {
		return err
	}
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		Kind:             domain.RequestEventCardDeliveryUpdated,
		RequestID:        d.RequestID,
		ProjectID:        d.ProjectID,
		OccurredAt:       now,
		CardID:           d.CardID,
		ResultVersion:    d.ResultVersion,
		DeliverableKind:  domain.DeliverableKindGit,
		DeliveryTarget:   domain.DeliveryTargetMR,
		PublicationState: domain.CardPublicationStatePublished,
		Revision:         d.VerifiedRevision,
	}); err != nil {
		return err
	}
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", d.RequestID, d.CardID))
	if err != nil || card.State != "pull_request" || card.Revision != d.VerifiedRevision {
		return err
	}
	fromState := card.State
	card.State = "done"
	card.Version++
	rec, err := json.Marshal(card)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE request_cards SET record=? WHERE request_id=? AND id=?", string(rec), d.RequestID, d.CardID); err != nil {
		return err
	}
	tr := domain.CardTransition{
		RequestID: d.RequestID, CardID: d.CardID,
		From: fromState, To: "done", Author: domain.RequestOwner,
		Reason: "MR published: " + d.ExternalRef, Revision: d.VerifiedRevision,
		Version: card.Version, CreatedAt: now,
	}
	trJSON, err := json.Marshal(tr)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)", string(trJSON), d.RequestID, d.CardID); err != nil {
		return err
	}
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		Kind:             domain.RequestEventCardDone,
		RequestID:        d.RequestID,
		ProjectID:        d.ProjectID,
		OccurredAt:       now,
		CardID:           d.CardID,
		CardVersion:      card.Version,
		ResultVersion:    d.ResultVersion,
		DeliverableKind:  domain.DeliverableKindGit,
		DeliveryTarget:   domain.DeliveryTargetMR,
		PublicationState: domain.CardPublicationStatePublished,
		Revision:         d.VerifiedRevision,
	}); err != nil {
		return err
	}
	return wakeCoordinatorForCardReviewTx(ctx, tx, d.RequestID)
}

func applyCardNonSucceededDeliveryStateTx(ctx context.Context, tx *sql.Tx, d domain.CardDelivery, now string) error {
	matchesCurrent, err := cardDeliveryMatchesCurrentAcceptedTx(ctx, tx, d)
	if err != nil || !matchesCurrent {
		return err
	}
	if d.Action != domain.DeliveryActionCreatePullRequest {
		pubState, err := currentCardPublicationStateTx(ctx, tx, d.CardID)
		if err != nil {
			return err
		}
		return insertRequestEventTx(ctx, tx, domain.RequestEvent{
			Kind:             domain.RequestEventCardDeliveryUpdated,
			RequestID:        d.RequestID,
			ProjectID:        d.ProjectID,
			OccurredAt:       now,
			CardID:           d.CardID,
			ResultVersion:    d.ResultVersion,
			DeliverableKind:  domain.DeliverableKindGit,
			DeliveryTarget:   domain.DeliveryTargetMR,
			PublicationState: pubState,
			Revision:         d.VerifiedRevision,
		})
	}
	pubState := domain.CardPublicationStateUnknown
	if d.State == domain.RevisionDeliveryStateNotApplied {
		pubState = domain.CardPublicationStateNotApplied
	}
	resSt, err := tx.ExecContext(ctx, `UPDATE card_result_state
 SET publication_state=?, updated_at=?
 WHERE card_id=? AND acceptance_state='accepted' AND accepted_result_version=?`,
		pubState, now, d.CardID, d.ResultVersion)
	if err != nil {
		return err
	}
	if n, err := resSt.RowsAffected(); err != nil || n != 1 {
		return err
	}
	return insertRequestEventTx(ctx, tx, domain.RequestEvent{
		Kind:             domain.RequestEventCardDeliveryUpdated,
		RequestID:        d.RequestID,
		ProjectID:        d.ProjectID,
		OccurredAt:       now,
		CardID:           d.CardID,
		ResultVersion:    d.ResultVersion,
		DeliverableKind:  domain.DeliverableKindGit,
		DeliveryTarget:   domain.DeliveryTargetMR,
		PublicationState: pubState,
		Revision:         d.VerifiedRevision,
	})
}

// FinishCardDelivery persists the durable outcome of one in_progress per-card
// delivery attempt, updates card_result_state & card lifecycle on MR publish,
// and saves its idempotency receipt.
func (s *Store) FinishCardDelivery(ctx context.Context, deliveryID, attemptID string, in FinishRevisionDeliveryInput) (domain.CardDelivery, error) {
	if !observerUUID(deliveryID) || !observerUUID(attemptID) {
		return domain.CardDelivery{}, domain.Invalid("canonical delivery and attempt UUIDs required")
	}
	if in.State != domain.RevisionDeliveryStateSucceeded &&
		in.State != domain.RevisionDeliveryStateUnknown &&
		in.State != domain.RevisionDeliveryStateNotApplied {
		return domain.CardDelivery{}, domain.Invalid("terminal delivery state required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.CardDelivery{}, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE card_delivery_attempts
 SET state=?, external_ref=?, failure_reason=?, unknown_reason=?, finished_at=?
 WHERE id=? AND delivery_id=? AND state='in_progress'`,
		in.State, in.ExternalRef, in.FailureReason, in.UnknownReason, now, attemptID, deliveryID)
	if err != nil {
		return domain.CardDelivery{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.CardDelivery{}, domain.Conflict("card delivery attempt is no longer active")
	}
	res, err = tx.ExecContext(ctx, `UPDATE card_deliveries
 SET state=?, active_attempt_id='', external_ref=?, outcome_summary=?, unknown_reason=?, failure_reason=?,
     version=version+1, updated_at=?, finished_at=?
 WHERE id=? AND active_attempt_id=? AND state='in_progress'`,
		in.State, in.ExternalRef, in.OutcomeSummary, in.UnknownReason, in.FailureReason, now, now, deliveryID, attemptID)
	if err != nil {
		return domain.CardDelivery{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.CardDelivery{}, domain.Conflict("card delivery is no longer in progress")
	}
	updated, err := loadCardDeliveryByIDTx(ctx, tx, deliveryID)
	if err != nil {
		return domain.CardDelivery{}, err
	}
	if updated.State == domain.RevisionDeliveryStateSucceeded {
		if err := applyCardPublishedSideEffectsTx(ctx, tx, updated, now); err != nil {
			return domain.CardDelivery{}, err
		}
	} else {
		if err := applyCardNonSucceededDeliveryStateTx(ctx, tx, updated, now); err != nil {
			return domain.CardDelivery{}, err
		}
	}
	if err := saveCardDeliveryOutcomeReceiptTx(ctx, tx, deliveryID, updated); err != nil {
		return domain.CardDelivery{}, err
	}
	return updated, tx.Commit()
}

func recoverCardDeliveriesTx(ctx context.Context, tx *sql.Tx) error {
	exists, err := hasTable(ctx, tx, "card_deliveries")
	if err != nil || !exists {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM card_deliveries WHERE state='in_progress' ORDER BY seq")
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE card_delivery_attempts
 SET state='unknown', unknown_reason=?, finished_at=? WHERE state='in_progress'`,
		domain.RevisionDeliveryUnknownDaemonRestart, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE card_deliveries
 SET state='unknown', active_attempt_id='', unknown_reason=?, version=version+1, updated_at=?, finished_at=?
 WHERE state='in_progress'`, domain.RevisionDeliveryUnknownDaemonRestart, now, now); err != nil {
		return err
	}
	for _, id := range ids {
		updated, err := loadCardDeliveryByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := applyCardNonSucceededDeliveryStateTx(ctx, tx, updated, now); err != nil {
			return err
		}
		if err := saveCardDeliveryOutcomeReceiptTx(ctx, tx, id, updated); err != nil {
			return err
		}
	}
	return nil
}

func validateResolveCardDeliveryInput(requestID, cardID, deliveryID, key string, in ResolveRevisionDeliveryInput) error {
	if !observerUUID(requestID) || !observerUUID(cardID) || !observerUUID(deliveryID) || !observerUUID(key) {
		return domain.Invalid("canonical request, card, delivery, and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 || !domain.ValidRevisionDeliveryResolution(in.Resolution) || !validResultText(in.Reason, 4096, true) || !domain.ValidDeliveryExternalRef(strings.TrimSpace(in.ExternalRef)) {
		return domain.Invalid("valid expected_version, resolution, reason, and external_ref required")
	}
	return nil
}

func applyResolveCardDeliveryTx(ctx context.Context, tx *sql.Tx, requestID, cardID, deliveryID string, in ResolveRevisionDeliveryInput) (domain.CardDelivery, error) {
	cur, err := loadCardDeliveryByIDTx(ctx, tx, deliveryID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (cur.RequestID != requestID || cur.CardID != cardID)) {
		return domain.CardDelivery{}, &domain.Error{Code: "not_found", Message: "card delivery not found"}
	}
	if err != nil {
		return domain.CardDelivery{}, err
	}
	if cur.State != domain.RevisionDeliveryStateUnknown {
		return domain.CardDelivery{}, domain.Conflict("only unknown card deliveries may be resolved")
	}
	if cur.Version != in.ExpectedVersion {
		return domain.CardDelivery{}, domain.Conflict("card delivery version mismatch")
	}
	nextState := domain.RevisionDeliveryStateNotApplied
	if in.Resolution == domain.RevisionDeliveryResolveConfirmSucceeded {
		nextState = domain.RevisionDeliveryStateSucceeded
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	extRef := strings.TrimSpace(in.ExternalRef)
	if extRef == "" {
		extRef = cur.ExternalRef
	}
	if nextState == domain.RevisionDeliveryStateSucceeded && cur.Action == domain.DeliveryActionCreatePullRequest && extRef == "" {
		return domain.CardDelivery{}, domain.Invalid("external_ref is required to confirm create_pull_request succeeded")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE card_deliveries
 SET state=?, external_ref=?, resolution=?, resolution_reason=?, version=version+1, updated_at=?, resolved_at=?
 WHERE id=? AND version=? AND state='unknown'`,
		nextState, extRef, in.Resolution, strings.TrimSpace(in.Reason), now, now, cur.ID, cur.Version); err != nil {
		return domain.CardDelivery{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE card_delivery_attempts
 SET state=?, external_ref=?, resolution=?, resolved_at=?
 WHERE delivery_id=? AND state='unknown'`,
		nextState, extRef, in.Resolution, now, cur.ID); err != nil {
		return domain.CardDelivery{}, err
	}
	updated, err := loadCardDeliveryByIDTx(ctx, tx, cur.ID)
	if err != nil {
		return domain.CardDelivery{}, err
	}
	if nextState == domain.RevisionDeliveryStateSucceeded {
		if err := applyCardPublishedSideEffectsTx(ctx, tx, updated, now); err != nil {
			return domain.CardDelivery{}, err
		}
	} else {
		if err := applyCardNonSucceededDeliveryStateTx(ctx, tx, updated, now); err != nil {
			return domain.CardDelivery{}, err
		}
	}
	return updated, nil
}

// ResolveCardDelivery reconciles an unknown per-card delivery record explicitly
// by owner decision (confirm_succeeded or confirm_not_applied) with idempotency.
func (s *Store) ResolveCardDelivery(ctx context.Context, requestID, cardID, deliveryID, key string, in ResolveRevisionDeliveryInput) (Result, error) {
	if err := validateResolveCardDeliveryInput(requestID, cardID, deliveryID, key, in); err != nil {
		return Result{}, err
	}
	m := Mutation{
		Key:    key,
		Method: "POST",
		Path:   "/acp/v1/requests/" + requestID + "/cards/" + cardID + "/deliveries/" + deliveryID + "/resolve",
		Hash:   observerHash(in),
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return replay, err
	}
	updated, err := applyResolveCardDeliveryTx(ctx, tx, requestID, cardID, deliveryID, in)
	if err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(updated)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

// ListCardDeliveries returns a chronological page of durable per-card deliveries.
func (s *Store) ListCardDeliveries(ctx context.Context, requestID, cardID string, after int64, limit int) (CardDeliveryPage, error) {
	if !observerUUID(requestID) || !observerUUID(cardID) {
		return CardDeliveryPage{}, domain.Invalid("canonical request and card UUIDs required")
	}
	if limit == 0 {
		limit = 20
	}
	if after < 0 || limit < 1 || limit > 100 {
		return CardDeliveryPage{}, domain.Invalid("invalid delivery page")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return CardDeliveryPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT `+cardDeliveryCols+` FROM card_deliveries
 WHERE request_id=? AND card_id=? AND seq>? ORDER BY seq ASC LIMIT ?`, requestID, cardID, after, limit+1)
	if err != nil {
		return CardDeliveryPage{}, err
	}
	defer func() { _ = rows.Close() }()
	items := []domain.CardDelivery{}
	for rows.Next() {
		d, err := scanCardDeliveryRow(rows)
		if err != nil {
			return CardDeliveryPage{}, err
		}
		items = append(items, d)
	}
	if err := rows.Err(); err != nil {
		return CardDeliveryPage{}, err
	}
	var nextAfter int64
	if len(items) > limit {
		items = items[:limit]
		nextAfter = items[len(items)-1].Seq
	}
	return CardDeliveryPage{Items: items, NextAfter: nextAfter}, nil
}

// CardDeliveryDetail loads one per-card delivery record, its attempts, and recovery guide.
func (s *Store) CardDeliveryDetail(ctx context.Context, requestID, cardID, deliveryID string) (domain.CardDeliveryDetail, error) {
	if !observerUUID(requestID) || !observerUUID(cardID) || !observerUUID(deliveryID) {
		return domain.CardDeliveryDetail{}, domain.Invalid("canonical request, card, and delivery UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.CardDeliveryDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	d, err := loadCardDeliveryByIDTx(ctx, tx, deliveryID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (d.RequestID != requestID || d.CardID != cardID)) {
		return domain.CardDeliveryDetail{}, &domain.Error{Code: "not_found", Message: "card delivery not found"}
	}
	if err != nil {
		return domain.CardDeliveryDetail{}, err
	}
	return loadCardDeliveryDetailTx(ctx, tx, d)
}

const cardDeliveryCols = `seq,id,request_id,card_id,result_version,project_id,action,target_branch,
 verified_revision,base_revision,branch,state,version,attempt_count,active_attempt_id,
 project_policy_version,request_limit_version,external_ref,outcome_summary,unknown_reason,
 failure_reason,resolution,resolution_reason,created_at,updated_at,finished_at,resolved_at`

func scanCardDeliveryRow(scanner interface{ Scan(dest ...any) error }) (domain.CardDelivery, error) {
	var d domain.CardDelivery
	var action string
	var finishedAt, resolvedAt sql.NullString
	if err := scanner.Scan(
		&d.Seq, &d.ID, &d.RequestID, &d.CardID, &d.ResultVersion, &d.ProjectID,
		&action, &d.TargetBranch, &d.VerifiedRevision, &d.BaseRevision, &d.Branch,
		&d.State, &d.Version, &d.AttemptCount, &d.ActiveAttemptID,
		&d.ProjectPolicyVersion, &d.RequestLimitVersion, &d.ExternalRef,
		&d.OutcomeSummary, &d.UnknownReason, &d.FailureReason, &d.Resolution,
		&d.ResolutionReason, &d.CreatedAt, &d.UpdatedAt, &finishedAt, &resolvedAt,
	); err != nil {
		return domain.CardDelivery{}, err
	}
	d.Action = domain.DeliveryAction(action)
	if finishedAt.Valid {
		v := finishedAt.String
		d.FinishedAt = &v
	}
	if resolvedAt.Valid {
		v := resolvedAt.String
		d.ResolvedAt = &v
	}
	return d, nil
}

func sameCardDeliveryWorkspace(a, b RequestWorkspace) bool {
	return a.ProjectRoot == b.ProjectRoot &&
		a.RepoCommonDir == b.RepoCommonDir &&
		a.BaseRevision == b.BaseRevision &&
		a.Branch == b.Branch &&
		a.WorktreePath == b.WorktreePath &&
		a.Identity == b.Identity
}

func loadCardDeliveryByIDTx(ctx context.Context, tx *sql.Tx, id string) (domain.CardDelivery, error) {
	return scanCardDeliveryRow(tx.QueryRowContext(ctx, `SELECT `+cardDeliveryCols+` FROM card_deliveries WHERE id=?`, id))
}

func loadCardDeliveryDetailTx(ctx context.Context, tx *sql.Tx, d domain.CardDelivery) (domain.CardDeliveryDetail, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM card_delivery_attempts WHERE delivery_id=? ORDER BY attempt_number ASC`, d.ID)
	if err != nil {
		return domain.CardDeliveryDetail{}, err
	}
	defer func() { _ = rows.Close() }()
	attempts := []domain.RevisionDeliveryAttempt{}
	for rows.Next() {
		var a domain.RevisionDeliveryAttempt
		var finishedAt, resolvedAt sql.NullString
		if err := rows.Scan(
			&a.ID, &a.DeliveryID, &a.AttemptNumber, &a.State, &a.ExternalRef,
			&a.FailureReason, &a.UnknownReason, &a.StartedAt, &finishedAt, &a.Resolution, &resolvedAt,
		); err != nil {
			return domain.CardDeliveryDetail{}, err
		}
		if finishedAt.Valid {
			v := finishedAt.String
			a.FinishedAt = &v
		}
		if resolvedAt.Valid {
			v := resolvedAt.String
			a.ResolvedAt = &v
		}
		attempts = append(attempts, a)
	}
	if err := rows.Err(); err != nil {
		return domain.CardDeliveryDetail{}, err
	}
	return domain.CardDeliveryDetail{
		Delivery: d,
		Attempts: attempts,
		Recovery: domain.BuildCardDeliveryRecoveryGuide(d),
	}, nil
}
