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

// DirectRequestState captures the durable snapshot needed by the deterministic
// Go orchestrator to choose the single next trusted step for one direct-mode
// request without ever running an LLM coordinator.
type DirectRequestState struct {
	Request                  domain.Request
	Workspace                *RequestWorkspace
	QueuedWorkspace          string
	Cards                    []domain.RequestCard
	HasOpenDecision          bool
	HasBlocked               bool
	HasActiveExecutor        bool
	HasOpenCandidate         bool
	HasActiveTechOp          bool
	HasActiveReview          bool
	HasActiveAcceptance      bool
	HasDirectedDeveloper     bool
	HasSetupRetryBackoff     bool
	LatestCheckOp            *domain.RequestTechOp
	LatestReviewOp           *domain.RequestTechOp
	UnresolvedTechOp         *domain.RequestTechOp
	PassedCheckDigests       map[string]string
	LatestReview             *domain.RequestReview
	ReviewPause              *domain.RequestReviewPause
	ReviewsCount             int
	UsedReviewRounds         int
	GrantedReviewRounds      int
	FailedAcceptanceAttempts int
	ReworkCount              int
	ReworksSinceLatestReview int
	FailedReviewRevisions    map[string]bool
}

// ListDirectRequests returns orchestrator-eligible open ('todo' or 'in_progress')
// direct-mode requests for projectID ordered by queue insertion order,
// excluding permanently frozen legacy merge-train todo requests.
func (s *Store) ListDirectRequests(ctx context.Context, projectID string) ([]DirectRequestState, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	hasMode, err := hasColumn(ctx, tx, "work_requests", "execution_mode")
	if err != nil || !hasMode {
		return nil, err
	}
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil {
		return nil, err
	}
	directQuery := `SELECT r.id, r.record FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 WHERE r.project_id=? AND p.archived=0
  AND r.execution_mode='direct'
  AND json_extract(r.record,'$.state') IN ('todo','in_progress')`
	if hasMT {
		directQuery += `
  AND NOT ` + legacyFrozenMergeTrainTodoSQL
	}
	directQuery += `
 ORDER BY r.rowid ASC`
	rows, err := tx.QueryContext(ctx, directQuery, projectID)
	if err != nil {
		return nil, err
	}
	var reqs []domain.Request
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
		var r domain.Request
		if err := json.Unmarshal(raw, &r); err != nil {
			_ = rows.Close()
			return nil, err
		}
		reqs = append(reqs, r)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	hasRetryAfter, err := hasColumn(ctx, tx, "acp_assignments", "setup_retry_after_ms")
	if err != nil {
		return nil, err
	}
	nowMS := s.acpNow().UnixMilli()
	out := make([]DirectRequestState, 0, len(reqs))
	for _, r := range reqs {
		st, err := loadDirectRequestStateTx(ctx, tx, r, hasRetryAfter, nowMS)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, tx.Commit()
}

func loadDirectRequestStateTx(ctx context.Context, tx *sql.Tx, r domain.Request, hasRetryAfter bool, nowMS int64) (DirectRequestState, error) {
	st := DirectRequestState{Request: r}
	wsPtr, queuedWS, err := loadDirectWorkspacesTx(ctx, tx, r.ID, r.ProjectID)
	if err != nil {
		return DirectRequestState{}, err
	}
	st.Workspace = wsPtr
	st.QueuedWorkspace = queuedWS
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: r.ID}, request: r}
	if r.State == "in_progress" {
		if revReq, err := t.resolvedReviewRequired(); err != nil {
			return DirectRequestState{}, err
		} else {
			st.Request.ReviewRequired = revReq
		}
	}
	cards, err := loadAllRequestCardsTx(ctx, tx, r.ID)
	if err != nil {
		return DirectRequestState{}, err
	}
	st.Cards = cards
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM request_decisions WHERE request_id=?1 AND json_extract(record,'$.choice')=''),
 EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=?1 AND phase='blocked'),
 EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=?1 AND phase IN ('setup','running')),
 EXISTS(SELECT 1 FROM candidate_commit_intents WHERE request_id=?1 AND status IN ('submitted','prepared')),
 EXISTS(SELECT 1 FROM request_tech_ops WHERE request_id=?1 AND status IN ('queued','running')),
 EXISTS(SELECT 1 FROM request_reviews WHERE request_id=?1 AND state IN ('pending','running')),
 EXISTS(SELECT 1 FROM request_acceptance_runs WHERE request_id=?1 AND state IN ('queued','running') AND superseded_by=''),
 EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=?1 AND participant!='coordinator' AND directed=1)`, r.ID).Scan(
		&st.HasOpenDecision,
		&st.HasBlocked,
		&st.HasActiveExecutor,
		&st.HasOpenCandidate,
		&st.HasActiveTechOp,
		&st.HasActiveReview,
		&st.HasActiveAcceptance,
		&st.HasDirectedDeveloper,
	); err != nil {
		return DirectRequestState{}, err
	}
	st.HasSetupRetryBackoff, err = hasDirectSetupRetryBackoffTx(ctx, tx, r.ID, hasRetryAfter, nowMS)
	if err != nil {
		return DirectRequestState{}, err
	}
	if len(cards) == 1 {
		if err := loadDirectCardTechOpsTx(ctx, tx, r.ID, cards[0], &st); err != nil {
			return DirectRequestState{}, err
		}
	}
	revs, err := t.loadRequestReviews()
	if err != nil {
		return DirectRequestState{}, err
	}
	st.ReviewsCount = len(revs)
	if len(revs) > 0 {
		rv := revs[len(revs)-1]
		st.LatestReview = &rv
		st.FailedReviewRevisions = collectFailedReviewRevisions(revs, st.Workspace)
	}
	usedRounds, err := countUsedReviewRoundsTx(ctx, tx, r.ID)
	if err != nil {
		return DirectRequestState{}, err
	}
	st.UsedReviewRounds = usedRounds
	grantedRounds, err := countReviewGrantRoundsTx(ctx, tx, r.ID)
	if err != nil {
		return DirectRequestState{}, err
	}
	st.GrantedReviewRounds = grantedRounds
	reviewPause, err := loadActiveRequestReviewPauseTx(ctx, tx, r.ID)
	if err != nil {
		return DirectRequestState{}, err
	}
	st.ReviewPause = reviewPause
	failedAccAttempts, err := countFailedAcceptanceAttemptsTx(ctx, tx, r.ID)
	if err != nil {
		return DirectRequestState{}, err
	}
	st.FailedAcceptanceAttempts = failedAccAttempts
	if len(cards) == 1 {
		reworks, err := countCardReworkTransitionsTx(ctx, tx, r.ID, cards[0].ID, "")
		if err != nil {
			return DirectRequestState{}, err
		}
		st.ReworkCount = reworks
		if st.LatestReview != nil {
			since := st.LatestReview.FinishedAt
			if since == "" {
				since = st.LatestReview.CreatedAt
			}
			sinceCount, err := countCardReworkTransitionsTx(ctx, tx, r.ID, cards[0].ID, since)
			if err != nil {
				return DirectRequestState{}, err
			}
			st.ReworksSinceLatestReview = sinceCount
		}
	}
	return st, nil
}

func loadDirectWorkspacesTx(ctx context.Context, tx *sql.Tx, requestID, projectID string) (*RequestWorkspace, string, error) {
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, requestID)
	if err != nil {
		return nil, "", err
	}
	var wsPtr *RequestWorkspace
	if hasWS {
		wsCopy := ws
		wsPtr = &wsCopy
	}
	queuedWS, qErr := queueWorkspaceForRequestTx(ctx, tx, requestID, projectID)
	if qErr != nil {
		var dErr *domain.Error
		if errors.Is(qErr, sql.ErrNoRows) || (errors.As(qErr, &dErr) && dErr.Code == "conflict") {
			return wsPtr, "", nil
		}
		return nil, "", qErr
	}
	return wsPtr, queuedWS, nil
}

func loadDirectCardTechOpsTx(ctx context.Context, tx *sql.Tx, requestID string, card domain.RequestCard, st *DirectRequestState) error {
	chkOp, err := loadLatestTechOpForCardTx(ctx, tx, requestID, card.ID, domain.TechOpKindCandidateCheck)
	if err != nil {
		return err
	}
	st.LatestCheckOp = chkOp
	revOp, err := loadLatestTechOpForCardTx(ctx, tx, requestID, card.ID, domain.TechOpKindCandidateReview)
	if err != nil {
		return err
	}
	st.LatestReviewOp = revOp
	unres, err := loadUnresolvedTechOpForCardTx(ctx, tx, requestID, card.ID, card.Version, card.Revision)
	if err != nil {
		return err
	}
	st.UnresolvedTechOp = unres
	passed, err := loadPassedCheckDigestsForCardTx(ctx, tx, requestID, card.ID, card.Version, card.Revision)
	if err != nil {
		return err
	}
	st.PassedCheckDigests = passed
	return nil
}

func hasDirectSetupRetryBackoffTx(ctx context.Context, tx *sql.Tx, requestID string, hasRetryAfter bool, nowMS int64) (bool, error) {
	if !hasRetryAfter {
		return false, nil
	}
	var backoff bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments
 WHERE request_id=?1 AND participant!='coordinator'
   AND phase='idle'
   AND (wake > consumed OR directed=1)
   AND setup_retry_after_ms IS NOT NULL
   AND setup_retry_after_ms > ?2)`, requestID, nowMS).Scan(&backoff)
	return backoff, err
}

func countCardReworkTransitionsTx(ctx context.Context, tx *sql.Tx, requestID, cardID, afterTime string) (int, error) {
	var n int
	query := `SELECT count(*) FROM request_transitions
 WHERE request_id=? AND card_id=?
   AND (coalesce(json_extract(record,'$.action'),'')='rework'
        OR (coalesce(json_extract(record,'$.from'),'')!='planned' AND coalesce(json_extract(record,'$.to'),'')='development'))`
	args := []any{requestID, cardID}
	if afterTime != "" {
		query += ` AND coalesce(json_extract(record,'$.created_at'),'') >= ?`
		args = append(args, afterTime)
	}
	err := tx.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

func directOrchestrationPausedTx(ctx context.Context, tx *sql.Tx, req domain.Request) (bool, error) {
	if !req.IsDirectMode() || req.State != "in_progress" || req.PlanApprovalPending() {
		return true, nil
	}
	if paused, mode, err := hasActiveReviewPauseTx(ctx, tx, req.ID); err != nil {
		return false, err
	} else if paused && mode == domain.ReviewPauseModePaused {
		return true, nil
	}
	var busy bool
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=?1 AND (directed=1 OR phase IN ('setup','running','blocked')))
 OR EXISTS(SELECT 1 FROM request_decisions WHERE request_id=?1 AND json_extract(record,'$.choice')='')`,
		req.ID).Scan(&busy); err != nil {
		return false, err
	}
	return busy, nil
}

func collectFailedReviewRevisions(revs []domain.RequestReview, _ *RequestWorkspace) map[string]bool {
	var out map[string]bool
	for _, item := range revs {
		if item.State != domain.RequestReviewFailed || item.HeadRevision == "" {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[item.HeadRevision] = true
	}
	return out
}

func countFailedAcceptanceAttemptsTx(ctx context.Context, tx *sql.Tx, requestID string) (int, error) {
	hasAccRuns, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !hasAccRuns {
		return 0, err
	}
	var n int
	err = tx.QueryRowContext(ctx, `SELECT count(DISTINCT run_group_id) FROM request_acceptance_runs
 WHERE request_id=? AND state IN ('failed','timed_out','error')`, requestID).Scan(&n)
	return n, err
}

func loadAllRequestCardsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.RequestCard, error) {
	rows, err := tx.QueryContext(ctx, `SELECT record FROM request_cards WHERE request_id=? ORDER BY rowid ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cards []domain.RequestCard
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var c domain.RequestCard
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		cards = append(cards, c)
	}
	return cards, rows.Err()
}

// StartDirectRequest atomically starts one 'todo' direct-mode request, creates
// its single hidden internal RequestCard titled with req.Goal, and wakes the
// developer participant without ever creating or waking a coordinator assignment.
func (s *Store) StartDirectRequest(ctx context.Context, requestID string) (domain.RequestCard, bool, error) {
	if !observerUUID(requestID) {
		return domain.RequestCard{}, false, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.RequestCard{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return domain.RequestCard{}, false, err
	}
	if !req.IsDirectMode() {
		return domain.RequestCard{}, false, domain.Conflict("StartDirectRequest requires execution_mode=direct")
	}
	if req.State != "todo" || req.PlanApprovalPending() {
		return domain.RequestCard{}, false, tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t := requestTx{
		ctx: ctx,
		tx:  tx,
		RequestTarget: RequestTarget{
			Action:    "start",
			Actor:     domain.Coordinator,
			RequestID: requestID,
		},
		now:             now,
		request:         req,
		callbackClients: s.CallbackClients(),
	}
	if _, err := t.mutateWithGuard(RequestInput{}, nil); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return domain.RequestCard{}, false, nil
		}
		return domain.RequestCard{}, false, err
	}
	// Reload started request and create exactly one internal card matching req.Goal.
	cards, err := loadAllRequestCardsTx(ctx, tx, requestID)
	if err != nil {
		return domain.RequestCard{}, false, err
	}
	var card domain.RequestCard
	if len(cards) == 0 {
		title := truncateUTF8Bytes(strings.TrimSpace(req.Goal), 1024)
		t.Action = "add-card"
		cardAny, err := t.addCard(RequestInput{Title: title})
		if err != nil {
			return domain.RequestCard{}, false, err
		}
		card = cardAny.(domain.RequestCard)
	} else {
		card = cards[0]
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,1,'idle')
 ON CONFLICT(request_id,participant) DO UPDATE SET wake=max(wake,1)`, requestID, card.ID); err != nil {
		return domain.RequestCard{}, false, err
	}
	return card, true, tx.Commit()
}

// DirectEnqueueCandidateCheck queues a candidate_check tech op for one direct
// request's card at its exact current version and revision if none is active.
func (s *Store) DirectEnqueueCandidateCheck(ctx context.Context, requestID, cardID string, expectedVersion int64, revision string) (domain.RequestTechOp, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.RequestTechOp{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return domain.RequestTechOp{}, false, err
	}
	if paused, pErr := directOrchestrationPausedTx(ctx, tx, req); pErr != nil {
		return domain.RequestTechOp{}, false, pErr
	} else if paused {
		return domain.RequestTechOp{}, false, tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: requestID, CardID: cardID, Actor: domain.Coordinator}, now: now, request: req, callbackClients: s.CallbackClients()}
	card, err := validateTechOpCreationPreconditionsTx(&t, cardID, expectedVersion, revision, domain.TechOpKindCandidateCheck, "", TechOpPolicy{}, "")
	if err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return domain.RequestTechOp{}, false, nil
		}
		return domain.RequestTechOp{}, false, err
	}
	op, err := insertQueuedTechOpTx(ctx, tx, requestID, card.ID, card.Version, revision, domain.TechOpKindCandidateCheck, now)
	if err != nil {
		return domain.RequestTechOp{}, false, err
	}
	return op, true, tx.Commit()
}

func (t *requestTx) checkDirectWriteWorkspace(projectID string, guard *RequestCommitGuard) error {
	if err := t.writableProject(projectID); err != nil {
		return err
	}
	return t.checkWorkspaceGuard(guard)
}

func cardReadyForDirectAccept(req domain.Request, card domain.RequestCard, expectedVersion int64, expectedRevision string) bool {
	if card.Version != expectedVersion || card.Revision != expectedRevision {
		return false
	}
	return req.UsesReviewFlow() && isReviewFlowSubmissionStage(card.State) &&
		(card.ReviewStatus == domain.CardReviewStatusPendingReview || card.ReviewStatus == domain.CardReviewStatusReverifyRequired)
}

// DirectAcceptCard performs trusted intermediate acceptance of a direct
// request's internal card on its exact current version and candidate revision.
func (s *Store) DirectAcceptCard(ctx context.Context, requestID, cardID string, expectedVersion int64, expectedRevision string, expectedWS *RequestWorkspace) (bool, error) {
	return s.DirectAcceptCardWithPolicy(ctx, requestID, cardID, expectedVersion, expectedRevision, expectedWS, nil)
}

// DirectAcceptCardWithPolicy performs trusted intermediate acceptance of a
// direct request's internal card using the live project review policy so
// review_candidate_ready emission reflects current project max_rounds.
func (s *Store) DirectAcceptCardWithPolicy(ctx context.Context, requestID, cardID string, expectedVersion int64, expectedRevision string, expectedWS *RequestWorkspace, policy *ReviewPolicy) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return false, err
	}
	if paused, pErr := directOrchestrationPausedTx(ctx, tx, req); pErr != nil {
		return false, pErr
	} else if paused {
		return false, tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t := requestTx{
		ctx: ctx,
		tx:  tx,
		RequestTarget: RequestTarget{
			Action:    "move",
			Actor:     domain.Coordinator,
			RequestID: requestID,
			CardID:    cardID,
		},
		now:             now,
		request:         req,
		callbackClients: s.CallbackClients(),
	}
	guard := &RequestCommitGuard{
		RequireReadyWorkspace: expectedWS != nil,
		ExpectedWorkspace:     expectedWS,
		ExpectedMoveRevision:  expectedRevision,
		ReviewPolicy:          policy,
	}
	if expectedWS != nil && validRevision(expectedRevision) {
		guard.VerifiedCandidateHead = expectedRevision
		guard.ExpectedAcceptedCards = []domain.VerifiedCard{{
			CardID:   cardID,
			Version:  expectedVersion + 1,
			Revision: expectedRevision,
		}}
	}
	if err := t.checkDirectWriteWorkspace(req.ProjectID, guard); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return false, nil
		}
		return false, err
	}
	card, err := t.card(cardID)
	if err != nil {
		return false, err
	}
	if !cardReadyForDirectAccept(req, card, expectedVersion, expectedRevision) {
		return false, tx.Commit()
	}
	if unresolved, uErr := hasUnresolvedTechOpForCardTx(ctx, tx, req.ID, card.ID, card.Version, card.Revision); uErr != nil {
		return false, uErr
	} else if unresolved {
		return false, tx.Commit()
	}
	in := RequestInput{
		State:           card.State,
		ExpectedVersion: card.Version,
		ReviewAction:    domain.CardReviewActionAccept,
		Revision:        expectedRevision,
		Reason:          "trusted direct-mode candidate acceptance",
	}
	if _, err := t.mutateInProgressRequest(in, guard); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return false, nil
		}
		return false, err
	}
	return true, tx.Commit()
}

// DirectGateReworkGuard carries snapshot-time gate identifiers and retry caps
// re-verified inside the write transaction before performing automatic rework.
type DirectGateReworkGuard struct {
	ExpectedAcceptanceRunIDs []string
	ExpectedReviewID         string
	MaxReviewRounds          int
	MaxAutoReworks           int
}

// DirectReworkCard sends a direct request's internal card back to the developer
// with structured feedback and wakes the developer participant (never resets
// review round budgets).
func (s *Store) DirectReworkCard(ctx context.Context, requestID, cardID string, expectedVersion int64, reason string) (bool, error) {
	return s.DirectReworkCardForGateGuarded(ctx, requestID, cardID, expectedVersion, "", "", DirectGateReworkGuard{}, reason)
}

// DirectReworkCardForGate sends a direct request's internal card back to the
// developer after re-verifying inside the transaction that any escalated
// review or acceptance-check failure is still effective (not waived or
// superseded since the orchestrator read its snapshot).
func (s *Store) DirectReworkCardForGate(ctx context.Context, requestID, cardID string, expectedVersion int64, expectedRevision, gateSource, reason string) (bool, error) {
	return s.DirectReworkCardForGateGuarded(ctx, requestID, cardID, expectedVersion, expectedRevision, gateSource, DirectGateReworkGuard{}, reason)
}

// DirectReworkCardForGateGuarded re-verifies gate freshness, exact failed run
// or review identity, and retry limits atomically inside the write transaction
// before returning a direct card to rework.
func (s *Store) DirectReworkCardForGateGuarded(
	ctx context.Context,
	requestID, cardID string,
	expectedVersion int64,
	expectedRevision, gateSource string,
	guard DirectGateReworkGuard,
	reason string,
) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return false, err
	}
	if paused, pErr := directOrchestrationPausedTx(ctx, tx, req); pErr != nil {
		return false, pErr
	} else if paused {
		return false, tx.Commit()
	}
	if stillEffective, gErr := directReworkGateStillEffectiveTx(ctx, tx, req, cardID, expectedRevision, gateSource, guard); gErr != nil {
		return false, gErr
	} else if !stillEffective {
		return false, tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t := requestTx{
		ctx: ctx,
		tx:  tx,
		RequestTarget: RequestTarget{
			Action:    "move",
			Actor:     domain.Coordinator,
			RequestID: requestID,
			CardID:    cardID,
		},
		now:             now,
		request:         req,
		callbackClients: s.CallbackClients(),
	}
	card, err := t.card(cardID)
	if err != nil {
		return false, err
	}
	if card.Version != expectedVersion {
		return false, tx.Commit()
	}
	if strings.TrimSpace(reason) == "" {
		reason = "rework required after gate failure"
	}
	if err := postTechOpChannelNoticeTx(ctx, tx, req.ID, card.ID, reason, now); err != nil {
		return false, err
	}
	in := RequestInput{
		State:           "development",
		ExpectedVersion: card.Version,
		Reason:          reason,
	}
	if req.UsesReviewFlow() && isReviewFlowSubmissionStage(card.State) {
		in.State = card.State
		in.ReviewAction = domain.CardReviewActionRework
	}
	if _, err := t.mutateInProgressRequest(in, nil); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return false, nil
		}
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,1,'idle')
 ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+1, phase=CASE WHEN phase='idle' THEN 'idle' ELSE phase END`, req.ID, card.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func directReworkGateStillEffectiveTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	cardID, expectedRevision, gateSource string,
	guard DirectGateReworkGuard,
) (bool, error) {
	switch gateSource {
	case domain.RequestBlockSourceAcceptanceCheck:
		return directAcceptanceReworkStillEffectiveTx(ctx, tx, req, cardID, expectedRevision, guard)
	case domain.RequestBlockSourceReview:
		return directReviewReworkStillEffectiveTx(ctx, tx, req, expectedRevision, guard)
	default:
		return true, nil
	}
}

func directAcceptanceReworkStillEffectiveTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	cardID, expectedRevision string,
	guard DirectGateReworkGuard,
) (bool, error) {
	criteria, status, _, remainingReasons, evalErr := evaluateAcceptanceChecksTx(ctx, tx, req.ProjectID, req.ID, expectedRevision)
	if evalErr != nil || criteria == nil || status != domain.AcceptanceStatusChecksFailed || len(remainingReasons) == 0 {
		return false, evalErr
	}
	if withinCap, err := directAcceptanceWithinAutoReworkCapTx(ctx, tx, req.ID, cardID, guard.MaxAutoReworks); err != nil || !withinCap {
		return false, err
	}
	groupID, revision, _, ok, err := loadLatestUnsupersededRunGroupMetaTx(ctx, tx, req.ID)
	if err != nil || !ok || (expectedRevision != "" && revision != expectedRevision) {
		return false, err
	}
	runs, err := loadActiveRunGroupTx(ctx, tx, req.ID, groupID)
	if err != nil || len(runs) == 0 {
		return false, err
	}
	waivers, err := loadRequestAcceptanceWaiversTx(ctx, tx, req.ID)
	if err != nil {
		return false, err
	}
	waiverByCheck := indexWaiversForRevision(req.ProjectID, req.ID, runs[0].CriteriaVersion, revision, waivers)
	hardBlock, codeFail, _ := classifyEffectiveRunGroupFailures(runs, waiverByCheck)
	if hardBlock != nil || codeFail == nil {
		return false, nil
	}
	if len(guard.ExpectedAcceptanceRunIDs) > 0 {
		actual := collectUnwaivedFailedRunIDs(runs, waiverByCheck)
		expected := slices.Clone(guard.ExpectedAcceptanceRunIDs)
		slices.Sort(expected)
		if !slices.Equal(actual, expected) {
			return false, nil
		}
	}
	return true, nil
}

func directAcceptanceWithinAutoReworkCapTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, maxAutoReworks int) (bool, error) {
	if maxAutoReworks <= 0 {
		return true, nil
	}
	failedAttempts, err := countFailedAcceptanceAttemptsTx(ctx, tx, requestID)
	if err != nil || failedAttempts >= maxAutoReworks {
		return false, err
	}
	reworks, err := countCardReworkTransitionsTx(ctx, tx, requestID, cardID, "")
	if err != nil || reworks >= maxAutoReworks {
		return false, err
	}
	return true, nil
}

func collectUnwaivedFailedRunIDs(runs []domain.AcceptanceCheckRun, waiverByCheck map[string]domain.AcceptanceCheckWaiver) []string {
	var ids []string
	for _, r := range runs {
		if _, waived := waiverByCheck[r.CheckID]; waived {
			continue
		}
		if r.State == domain.AcceptanceCheckFailed {
			ids = append(ids, r.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

func directReviewReworkStillEffectiveTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	expectedRevision string,
	guard DirectGateReworkGuard,
) (bool, error) {
	var revID, revState, headRev string
	err := tx.QueryRowContext(ctx, `SELECT id, state, head_revision FROM request_reviews WHERE request_id=? ORDER BY rowid DESC LIMIT 1`, req.ID).Scan(&revID, &revState, &headRev)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if revState != string(domain.RequestReviewFailed) {
		return false, nil
	}
	if expectedRevision != "" && headRev != expectedRevision {
		return false, nil
	}
	if guard.ExpectedReviewID != "" && revID != guard.ExpectedReviewID {
		return false, nil
	}
	if guard.MaxReviewRounds > 0 {
		used, err := countUsedReviewRoundsTx(ctx, tx, req.ID)
		if err != nil || used >= guard.MaxReviewRounds {
			return false, err
		}
	}
	return true, nil
}

func hasUnresolvedTechOpForCardTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, cardVersion int64, revision string) (bool, error) {
	unres, err := loadUnresolvedTechOpForCardTx(ctx, tx, requestID, cardID, cardVersion, revision)
	return unres != nil, err
}

func hasUnresolvedTechOpForDirectRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	cards, err := loadAllRequestCardsTx(ctx, tx, requestID)
	if err != nil {
		return false, err
	}
	for _, c := range cards {
		unresolved, err := hasUnresolvedTechOpForCardTx(ctx, tx, requestID, c.ID, c.Version, c.Revision)
		if err != nil || unresolved {
			return unresolved, err
		}
	}
	return false, nil
}

// DirectStartFinalReview triggers the standard mandatory pre-close revmux
// review (request_reviews) inside requestTx for one direct-mode request.
func (s *Store) DirectStartFinalReview(ctx context.Context, requestID, revision string, cards []domain.VerifiedCard, policy ReviewPolicy, expectedWS *RequestWorkspace) (domain.RequestReview, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.RequestReview{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return domain.RequestReview{}, false, err
	}
	if paused, pErr := directOrchestrationPausedTx(ctx, tx, req); pErr != nil {
		return domain.RequestReview{}, false, pErr
	} else if paused {
		return domain.RequestReview{}, false, tx.Commit()
	}
	if revPaused, _, pErr := hasActiveReviewPauseTx(ctx, tx, req.ID); pErr != nil {
		return domain.RequestReview{}, false, pErr
	} else if revPaused {
		return domain.RequestReview{}, false, tx.Commit()
	}
	if unresolved, uErr := hasUnresolvedTechOpForDirectRequestTx(ctx, tx, req.ID); uErr != nil {
		return domain.RequestReview{}, false, uErr
	} else if unresolved {
		return domain.RequestReview{}, false, tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t := requestTx{
		ctx: ctx,
		tx:  tx,
		RequestTarget: RequestTarget{
			Action:    "request-review",
			Actor:     domain.Coordinator,
			RequestID: requestID,
		},
		now:             now,
		request:         req,
		callbackClients: s.CallbackClients(),
	}
	if err := t.writableProject(req.ProjectID); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return domain.RequestReview{}, false, nil
		}
		return domain.RequestReview{}, false, err
	}
	guard := &RequestCommitGuard{
		RequireReadyWorkspace: expectedWS != nil,
		ExpectedWorkspace:     expectedWS,
		ExpectedCloseCards:    slices.Clone(cards),
		ReviewPolicy:          &policy,
	}
	if err := t.checkWorkspaceGuard(guard); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return domain.RequestReview{}, false, nil
		}
		return domain.RequestReview{}, false, err
	}
	cardRefs := make([]string, len(cards))
	for i, vc := range cards {
		cardRefs[i] = fmt.Sprintf("%s@%d", vc.CardID, vc.Version)
	}
	in := RequestInput{
		Revision:     revision,
		Verification: "direct-mode candidate verified",
		CardVersions: cardRefs,
	}
	rvAny, err := t.mutateInProgressRequest(in, guard)
	if err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return domain.RequestReview{}, false, nil
		}
		return domain.RequestReview{}, false, err
	}
	return rvAny.(domain.RequestReview), true, tx.Commit()
}

// DirectStartAcceptanceChecks queues pre-close mandatory acceptance checks
// (request_acceptance_runs) inside requestTx for one direct-mode request.
func (s *Store) DirectStartAcceptanceChecks(ctx context.Context, requestID, revision string, policy *AcceptanceCheckPolicy, expectedWS *RequestWorkspace) ([]domain.AcceptanceCheckRun, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return nil, false, err
	}
	if paused, pErr := directOrchestrationPausedTx(ctx, tx, req); pErr != nil {
		return nil, false, pErr
	} else if paused {
		return nil, false, tx.Commit()
	}
	if unresolved, uErr := hasUnresolvedTechOpForDirectRequestTx(ctx, tx, req.ID); uErr != nil {
		return nil, false, uErr
	} else if unresolved {
		return nil, false, tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t := requestTx{
		ctx: ctx,
		tx:  tx,
		RequestTarget: RequestTarget{
			Action:    "run-checks",
			Actor:     domain.Coordinator,
			RequestID: requestID,
		},
		now:             now,
		request:         req,
		callbackClients: s.CallbackClients(),
	}
	if err := t.writableProject(req.ProjectID); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return nil, false, nil
		}
		return nil, false, err
	}
	guard := &RequestCommitGuard{
		RequireReadyWorkspace: expectedWS != nil,
		ExpectedWorkspace:     expectedWS,
		AcceptancePolicy:      policy,
	}
	if err := t.checkWorkspaceGuard(guard); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return nil, false, nil
		}
		return nil, false, err
	}
	runsAny, err := t.mutateInProgressRequest(RequestInput{Revision: revision}, guard)
	if err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return nil, false, nil
		}
		return nil, false, err
	}
	return runsAny.([]domain.AcceptanceCheckRun), true, tx.Commit()
}

// DirectCloseRequest performs the single atomic close of a direct-mode request
// through the exact same requestTx.close gate (enforcing validateCloseReview
// and validateCloseAcceptanceChecks on the final verified SHA and card version).
func (s *Store) DirectCloseRequest(ctx context.Context, requestID, revision string, cards []domain.VerifiedCard, summary, verification string, policy *AcceptanceCheckPolicy, expectedWS *RequestWorkspace) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return false, err
	}
	if paused, pErr := directOrchestrationPausedTx(ctx, tx, req); pErr != nil {
		return false, pErr
	} else if paused {
		return false, tx.Commit()
	}
	if unresolved, uErr := hasUnresolvedTechOpForDirectRequestTx(ctx, tx, req.ID); uErr != nil {
		return false, uErr
	} else if unresolved {
		return false, tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t := requestTx{
		ctx: ctx,
		tx:  tx,
		RequestTarget: RequestTarget{
			Action:    "close",
			Actor:     domain.Coordinator,
			RequestID: requestID,
		},
		now:             now,
		request:         req,
		callbackClients: s.CallbackClients(),
	}
	if err := t.writableProject(req.ProjectID); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return false, nil
		}
		return false, err
	}
	guard := &RequestCommitGuard{
		RequireReadyWorkspace: expectedWS != nil,
		ExpectedWorkspace:     expectedWS,
		ExpectedCloseCards:    slices.Clone(cards),
		AcceptancePolicy:      policy,
	}
	if err := t.checkWorkspaceGuard(guard); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return false, nil
		}
		return false, err
	}
	if strings.TrimSpace(summary) == "" {
		summary = truncateUTF8Bytes("Direct-mode request completed and verified: "+strings.TrimSpace(req.Goal), 8192)
	} else {
		summary = truncateUTF8Bytes(summary, 8192)
	}
	if strings.TrimSpace(verification) == "" {
		verification = "verified by arteld direct orchestrator on " + shortRev(revision)
	}
	cardRefs := make([]string, len(cards))
	for i, vc := range cards {
		cardRefs[i] = fmt.Sprintf("%s@%d", vc.CardID, vc.Version)
	}
	in := RequestInput{
		Summary:      summary,
		Revision:     revision,
		Verification: verification,
		CardVersions: cardRefs,
	}
	if _, err := t.mutateInProgressRequest(in, guard); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return false, nil
		}
		return false, err
	}
	return true, tx.Commit()
}

// DirectBlockReviewLimit records a fail-closed review-limit block on a direct
// request's accepted card (including an accepted fix revision after rework when
// the shared review limit was lowered) so owner review-budget and
// review-continue recognize it via expected_block_event_id.
func (s *Store) DirectBlockReviewLimit(ctx context.Context, requestID, cardID string, expectedCardVersion int64, expectedRevision string, effectiveMaxRounds int, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return err
	}
	okToBlock, err := directBlockPreconditionsOKTx(ctx, tx, req, cardID, expectedCardVersion, expectedRevision)
	if err != nil || !okToBlock {
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if revPaused, _, pErr := hasActiveReviewPauseTx(ctx, tx, req.ID); pErr != nil {
		return pErr
	} else if revPaused {
		return tx.Commit()
	}
	used, err := countUsedReviewRoundsTx(ctx, tx, req.ID)
	if err != nil {
		return err
	}
	if used < effectiveMaxRounds {
		return tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	ev, sourceID := buildDirectReviewLimitBlockEvent(req, cardID, now)
	if err := postReviewOwnerNotice(ctx, tx, req.ID, now, reason); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,0,'blocked')
 ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, req.ID, cardID); err != nil {
		return err
	}
	if err := insertRequestEventTx(ctx, tx, ev); err != nil {
		return err
	}
	if err := materializeBoundWorkBlockSignalsTx(ctx, tx, s.CallbackClients(), req.ID, now, sourceID, ev); err != nil {
		return err
	}
	return tx.Commit()
}

func buildDirectReviewLimitBlockEvent(req domain.Request, cardID, now string) (domain.RequestEvent, string) {
	ev := domain.RequestEvent{
		EventID:     uuid.NewV4().String(),
		Kind:        domain.RequestEventWorkBlocked,
		RequestID:   req.ID,
		ProjectID:   req.ProjectID,
		OccurredAt:  now,
		BlockSource: domain.RequestBlockSourceACP,
		Participant: cardID,
		ReasonCode:  domain.RequestBlockReasonReviewRoundLimit,
	}
	return ev, "acp:" + ev.EventID
}

// DirectBlockRequest fails closed on a direct-mode request (blocking its
// developer card without creating any coordinator assignment), posts an owner
// notice, and materializes all active notification, callback, and block-reaction
// bindings. It enforces CAS against expectedCardVersion/expectedRevision and
// refuses to overwrite an active ('setup'/'running') or already-blocked
// assignment.
func (s *Store) DirectBlockRequest(ctx context.Context, requestID, cardID string, expectedCardVersion int64, expectedRevision, blockSource, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return err
	}
	okToBlock, err := directBlockPreconditionsOKTx(ctx, tx, req, cardID, expectedCardVersion, expectedRevision)
	if err != nil || !okToBlock {
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if blockSource == domain.RequestBlockSourceReview {
		if revPaused, _, pErr := hasActiveReviewPauseTx(ctx, tx, req.ID); pErr != nil {
			return pErr
		} else if revPaused {
			return tx.Commit()
		}
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	ev, sourceID, stillEffective, err := buildDirectBlockEventTx(ctx, tx, req, cardID, expectedRevision, blockSource, now)
	if err != nil {
		return err
	}
	if !stillEffective {
		// Escalated gate failure was already resolved (waived/passed/superseded)
		// between snapshot read and write transaction; do not write a stale block.
		return tx.Commit()
	}
	if err := postReviewOwnerNotice(ctx, tx, req.ID, now, reason); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,0,'blocked')
 ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, req.ID, cardID); err != nil {
		return err
	}
	if ev.BlockSource == domain.RequestBlockSourceAcceptanceCheck {
		if err := supersedeParticipantlessAcceptanceBlockSignalsTx(ctx, tx, req.ID, now, "acceptance_checks_superseded"); err != nil {
			return err
		}
	}
	if err := insertRequestEventTx(ctx, tx, ev); err != nil {
		return err
	}
	if err := materializeBoundWorkBlockSignalsTx(ctx, tx, s.CallbackClients(), req.ID, now, sourceID, ev); err != nil {
		return err
	}
	return tx.Commit()
}

// DirectRestoreTechOpBlock restores a direct card's tech-op block when an
// owner-directed message cleared the earlier block and the directed turn
// finished while the same terminal non-passing tech op remains unresolved.
func (s *Store) DirectRestoreTechOpBlock(ctx context.Context, requestID, opID string, expectedCardVersion int64, expectedRevision string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return false, err
	}
	op, found, err := loadTechOpByIDTx(ctx, tx, requestID, opID)
	if err != nil || !found {
		return false, err
	}
	if op.Status == domain.TechOpStatusPassed || op.Status == domain.TechOpStatusSuperseded ||
		op.Status == domain.TechOpStatusQueued || op.Status == domain.TechOpStatusRunning {
		return false, tx.Commit()
	}
	if op.CardVersion != expectedCardVersion || op.Revision != expectedRevision {
		return false, tx.Commit()
	}
	latest, err := loadLatestTechOpForCardScopeTx(ctx, tx, req.ID, op.CardID, op.Kind, op.ProfileName)
	if err != nil {
		return false, err
	}
	if latest == nil || latest.ID != op.ID {
		return false, tx.Commit()
	}
	okToBlock, err := directBlockPreconditionsOKTx(ctx, tx, req, op.CardID, expectedCardVersion, expectedRevision)
	if err != nil || !okToBlock {
		if err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	reason := fmt.Sprintf("Technical operation %s (%s) remains unresolved (%s); retry explicitly to continue.", op.Kind, op.ID, op.Status)
	if err := blockTechOpParticipantTx(ctx, tx, s.CallbackClients(), req, op, reason, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// DirectRecordPreRunAcceptanceUnavailable records a durable 'unavailable'
// acceptance check run group when a required verifier profile is missing or
// unavailable before execution, blocking the direct card via the standard
// acceptance_check block path so either owner run-checks (after fixing config)
// or owner waive-check can cleanly unblock and advance the request.
func (s *Store) DirectRecordPreRunAcceptanceUnavailable(
	ctx context.Context,
	requestID, cardID string,
	expectedCardVersion int64,
	expectedRevision, missingProfile, reason string,
) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return false, err
	}
	okToBlock, err := directBlockPreconditionsOKTx(ctx, tx, req, cardID, expectedCardVersion, expectedRevision)
	if err != nil || !okToBlock {
		if err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	criteria, _, _, remainingReasons, evalErr := evaluateAcceptanceChecksTx(ctx, tx, req.ProjectID, req.ID, expectedRevision)
	if evalErr != nil {
		return false, evalErr
	}
	if criteria == nil || len(remainingReasons) == 0 {
		return false, tx.Commit()
	}
	waivers, err := loadRequestAcceptanceWaiversTx(ctx, tx, req.ID)
	if err != nil {
		return false, err
	}
	waiverByCheck := indexWaiversForRevision(req.ProjectID, req.ID, criteria.Version, expectedRevision, waivers)
	targetSpecs := filterUnwaivedMissingAcceptanceSpecs(criteria.Checks, waiverByCheck, missingProfile)
	if len(targetSpecs) == 0 {
		return false, tx.Commit()
	}
	var maxAttempt int
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(attempt), 0) FROM request_acceptance_runs WHERE request_id=?", req.ID).Scan(&maxAttempt); err != nil {
		return false, err
	}
	nextAttempt := maxAttempt + 1
	runGroupID := uuid.NewV4().String()
	if err := supersedePriorAcceptanceRunsTx(ctx, tx, req.ID, runGroupID); err != nil {
		return false, err
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	cards := []domain.VerifiedCard{{CardID: cardID, Version: expectedCardVersion, Revision: expectedRevision}}
	cardsJSON, err := json.Marshal(cards)
	if err != nil {
		return false, err
	}
	var lastRun domain.AcceptanceCheckRun
	for _, spec := range targetSpecs {
		run := domain.AcceptanceCheckRun{
			ID:              uuid.NewV4().String(),
			RequestID:       req.ID,
			ProjectID:       req.ProjectID,
			RunGroupID:      runGroupID,
			CriteriaVersion: criteria.Version,
			CheckID:         spec.ID,
			Kind:            spec.Kind,
			Source:          spec.Source,
			Profile:         spec.Profile,
			Revision:        expectedRevision,
			Cards:           cards,
			Attempt:         nextAttempt,
			State:           domain.AcceptanceCheckUnavailable,
			Summary:         reason,
			RequestedBy:     "arteld",
			CreatedAt:       now,
			FinishedAt:      now,
		}
		rec, mErr := json.Marshal(run)
		if mErr != nil {
			return false, mErr
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO request_acceptance_runs(
 id,request_id,project_id,run_group_id,attempt,criteria_version,check_id,kind,source,profile,revision,cards_json,state,claim,superseded_by,record
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			run.ID, run.RequestID, run.ProjectID, run.RunGroupID, run.Attempt, run.CriteriaVersion,
			run.CheckID, string(run.Kind), string(run.Source), run.Profile, run.Revision,
			string(cardsJSON), string(run.State), "", "", string(rec)); err != nil {
			return false, err
		}
		lastRun = run
	}
	if err := reconcileAcceptanceRunGroupFinishTx(ctx, tx, s.CallbackClients(), lastRun, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func filterUnwaivedMissingAcceptanceSpecs(checks []domain.AcceptanceCheckSpec, waived map[string]domain.AcceptanceCheckWaiver, missingProfile string) []domain.AcceptanceCheckSpec {
	var out []domain.AcceptanceCheckSpec
	for _, spec := range checks {
		if _, isWaived := waived[spec.ID]; isWaived {
			continue
		}
		if missingProfile != "" && spec.Profile != missingProfile {
			continue
		}
		out = append(out, spec)
	}
	return out
}

func directBlockPreconditionsOKTx(ctx context.Context, tx *sql.Tx, req domain.Request, cardID string, expectedCardVersion int64, expectedRevision string) (bool, error) {
	paused, err := directOrchestrationPausedTx(ctx, tx, req)
	if err != nil || paused {
		return false, err
	}
	if hasActiveGate, err := directHasActiveWorkflowWorkTx(ctx, tx, req.ID); err != nil || hasActiveGate {
		return false, err
	}
	if expectedCardVersion > 0 || expectedRevision != "" {
		t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: req.ID}, request: req}
		card, cErr := t.card(cardID)
		if cErr != nil {
			return false, nil
		}
		if (expectedCardVersion > 0 && card.Version != expectedCardVersion) ||
			(expectedRevision != "" && card.Revision != expectedRevision) {
			return false, nil
		}
	}
	var currentPhase string
	if err := tx.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, cardID).Scan(&currentPhase); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if currentPhase == "setup" || currentPhase == "running" || currentPhase == "blocked" {
		return false, nil
	}
	return true, nil
}

func directHasActiveWorkflowWorkTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	if open, err := hasOpenCandidateCommitIntentTx(ctx, tx, requestID); err != nil || open {
		return open, err
	}
	if activeOp, err := hasActiveTechOpTx(ctx, tx, requestID); err != nil || activeOp {
		return activeOp, err
	}
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM request_decisions WHERE request_id=?1 AND json_extract(record,'$.choice')='')
 OR EXISTS(SELECT 1 FROM request_reviews WHERE request_id=?1 AND state IN ('pending','running'))
 OR EXISTS(SELECT 1 FROM request_acceptance_runs WHERE request_id=?1 AND state IN ('queued','running') AND superseded_by='')`,
		requestID).Scan(&active)
	return active, err
}

func buildDirectBlockEventTx(ctx context.Context, tx *sql.Tx, req domain.Request, cardID, expectedRevision, blockSource, now string) (domain.RequestEvent, string, bool, error) {
	ev := domain.RequestEvent{
		EventID:     uuid.NewV4().String(),
		Kind:        domain.RequestEventWorkBlocked,
		RequestID:   req.ID,
		ProjectID:   req.ProjectID,
		OccurredAt:  now,
		BlockSource: domain.RequestBlockSourceACP,
		Participant: cardID,
	}
	sourceID := "acp:" + ev.EventID
	switch blockSource {
	case domain.RequestBlockSourceReview:
		var revID, revState, headRev string
		err := tx.QueryRowContext(ctx, `SELECT id, state, head_revision FROM request_reviews WHERE request_id=? ORDER BY rowid DESC LIMIT 1`, req.ID).Scan(&revID, &revState, &headRev)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.RequestEvent{}, "", false, nil
		}
		if err != nil {
			return domain.RequestEvent{}, "", false, err
		}
		if !domain.ValidRequestBlockReviewState(revState) || (expectedRevision != "" && headRev != expectedRevision) {
			return domain.RequestEvent{}, "", false, nil
		}
		ev.BlockSource = domain.RequestBlockSourceReview
		ev.ReviewID = revID
		ev.ReviewState = revState
		sourceID = "review:" + revID
	case domain.RequestBlockSourceAcceptanceCheck:
		run, groupID, found, err := lookupEffectiveDirectAcceptanceFailureTx(ctx, tx, req, expectedRevision)
		if err != nil {
			return domain.RequestEvent{}, "", false, err
		}
		if !found || !domain.ValidRequestBlockCheckState(string(run.State)) {
			return domain.RequestEvent{}, "", false, nil
		}
		ev.BlockSource = domain.RequestBlockSourceAcceptanceCheck
		ev.CheckRunID = run.ID
		ev.CheckState = string(run.State)
		sourceID = acceptanceCheckSourceID(groupID, run.ID, cardID)
	}
	return ev, sourceID, true, nil
}

func lookupEffectiveDirectAcceptanceFailureTx(ctx context.Context, tx *sql.Tx, req domain.Request, expectedRevision string) (domain.AcceptanceCheckRun, string, bool, error) {
	groupID, revision, _, ok, err := loadLatestUnsupersededRunGroupMetaTx(ctx, tx, req.ID)
	if err != nil || !ok {
		return domain.AcceptanceCheckRun{}, "", false, err
	}
	if expectedRevision != "" && revision != expectedRevision {
		return domain.AcceptanceCheckRun{}, "", false, nil
	}
	runs, err := loadActiveRunGroupTx(ctx, tx, req.ID, groupID)
	if err != nil || len(runs) == 0 {
		return domain.AcceptanceCheckRun{}, "", false, err
	}
	waivers, err := loadRequestAcceptanceWaiversTx(ctx, tx, req.ID)
	if err != nil {
		return domain.AcceptanceCheckRun{}, "", false, err
	}
	waiverByCheck := indexWaiversForRevision(req.ProjectID, req.ID, runs[0].CriteriaVersion, revision, waivers)
	hardBlock, codeFail, _ := classifyEffectiveRunGroupFailures(runs, waiverByCheck)
	if hardBlock != nil {
		return *hardBlock, groupID, true, nil
	}
	if codeFail != nil {
		return *codeFail, groupID, true, nil
	}
	return domain.AcceptanceCheckRun{}, "", false, nil
}

func materializeBoundWorkBlockSignalsTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	requestID, now, sourceID string,
	ev domain.RequestEvent,
) error {
	if err := materializeNotificationForActiveBindingTx(ctx, tx, requestID, now, notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: ev.BlockSource,
		Participant: ev.Participant,
		ReviewID:    ev.ReviewID,
		ReviewState: ev.ReviewState,
		EventID:     ev.EventID,
	}); err != nil {
		return err
	}
	if err := materializeCallbackForActiveBindingTx(ctx, tx, clients, requestID, now, callbackCandidate{
		Kind:        domain.CallbackKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: ev.BlockSource,
		Participant: ev.Participant,
		ReviewID:    ev.ReviewID,
		ReviewState: ev.ReviewState,
		EventID:     ev.EventID,
	}); err != nil {
		return err
	}
	return materializeBlockReactionsForActiveBindingsTx(ctx, tx, requestID, now, blockReactionCandidate{
		SourceID:    sourceID,
		BlockSource: ev.BlockSource,
		Participant: ev.Participant,
		ReviewID:    ev.ReviewID,
		ReviewState: ev.ReviewState,
		EventID:     ev.EventID,
	})
}

// DirectRecordTodoPrepareError records a single deduplicated owner-visible
// channel diagnostic when workspace preparation fails for a direct-mode todo
// request, avoiding repeated spam on subsequent retry ticks.
func (s *Store) DirectRecordTodoPrepareError(ctx context.Context, requestID, reason string) error {
	reason = strings.TrimSpace(reason)
	if !observerUUID(requestID) || reason == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var lastText string
	err = tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(record,'$.text'),'')
 FROM request_channel WHERE request_id=? ORDER BY rowid DESC LIMIT 1`, requestID).Scan(&lastText)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if lastText == reason {
		return tx.Commit()
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	if err := postReviewOwnerNotice(ctx, tx, requestID, now, reason); err != nil {
		return err
	}
	return tx.Commit()
}

// FormatReviewFindingsForRework creates a compact structured message from
// gating findings in a failed final revmux round for direct-mode auto-rework.
func FormatReviewFindingsForRework(rv domain.RequestReview) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Final revmux review round %d found %d gating finding(s); please fix and resubmit:", rv.Round, rv.GatingCount)
	shown := 0
	for _, f := range rv.Findings {
		if f.Severity != "major" && f.Severity != "critical" {
			continue
		}
		if shown >= 8 {
			fmt.Fprintf(&b, "\n... and %d more gating finding(s)", rv.GatingCount-shown)
			break
		}
		shown++
		loc := f.File
		if loc != "" && f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		if loc != "" {
			loc += " "
		}
		loc = strings.ReplaceAll(loc, "\x00", "")
		sev := strings.ReplaceAll(f.Severity, "\x00", "")
		title := strings.TrimSpace(strings.ReplaceAll(f.Title, "\x00", ""))
		body := strings.TrimSpace(strings.ReplaceAll(f.Body, "\x00", ""))
		fmt.Fprintf(&b, "\n- [%s] %s%s: %s", sev, loc, title, body)
	}
	return truncateUTF8Bytes(strings.ReplaceAll(b.String(), "\x00", ""), 4000)
}
