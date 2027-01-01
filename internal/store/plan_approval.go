package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const requestEventsV41Schema = `CREATE TABLE IF NOT EXISTS request_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 event_id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 kind TEXT NOT NULL CHECK(kind IN (
  'decision_requested','decision_answered','work_blocked','request_completed','card_done','request_closed_external',
  'plan_proposal_ready','plan_approved','plan_revision_requested','plan_rejected','plan_research_blocked'
 )),
 occurred_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS request_events_request_seq ON request_events(request_id, seq);
CREATE INDEX IF NOT EXISTS request_events_project_seq ON request_events(project_id, seq);`

const doneRequestsIndexV41SQL = `DROP INDEX IF EXISTS work_requests_done_row;
CREATE INDEX IF NOT EXISTS work_requests_done_row
 ON work_requests((json_extract(record,'$.state') IN ('done','closed_external','rejected')))
 WHERE json_extract(record,'$.state') IN ('done','closed_external','rejected');`

// PlanDecisionInput is the owner payload for POST /acp/v1/requests/{request}/plan-decision.
type PlanDecisionInput struct {
	ExpectedVersion     int64  `json:"expected_version"`
	Decision            string `json:"decision"`
	Note                string `json:"note,omitempty"`
	ExpectedStatus      string `json:"expected_status,omitempty"`
	ExpectedBlockID     string `json:"expected_block_id,omitempty"`
	ResearchUnavailable bool   `json:"-"`
}

// RetryRequestResearchInput is the owner payload for POST /acp/v1/requests/{request}/research-retry.
type RetryRequestResearchInput struct {
	Note                string `json:"note,omitempty"`
	ExpectedVersion     *int64 `json:"expected_version,omitempty"`
	ExpectedBlockID     string `json:"expected_block_id,omitempty"`
	ResearchUnavailable bool   `json:"-"`
}

// ReopenPlanApprovalInput is the owner payload for POST /acp/v1/requests/{request}/plan-reapproval.
type ReopenPlanApprovalInput struct {
	Note                string `json:"note"`
	ResearchUnavailable bool   `json:"-"`
}

// ClaimedRequestResearch holds one claimed read-only research turn for a request
// awaiting owner plan approval.
type ClaimedRequestResearch struct {
	OperationID      string
	Claim            string
	RequestID        string
	ProjectID        string
	Workspace        string
	Goal             string
	ExpectedVersion  int64
	RevisionNote     string
	PreviousProposal string
	CreatedAt        string
}

func migrateRequestPlanApprovalV41(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 41 {
		if _, err := tx.ExecContext(ctx, v41Schema); err != nil {
			return fmt.Errorf("upgrade v41 plan approval tables: %w", err)
		}
		if err := upgradeRequestEventsForPlanApprovalV41(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, doneRequestsIndexV41SQL); err != nil {
			return fmt.Errorf("upgrade v41 done request index: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=41;"); err != nil {
			return fmt.Errorf("set schema version 41: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,project_id,version,base_revision,proposal_text,operation_id,decision,decision_note,decided_at,created_at FROM request_plan_proposals LIMIT 0",
		"SELECT operation_id,request_id,project_id,expected_version,revision_note,repo_common_dir,base_sha,produced_version,active FROM request_research_attempts LIMIT 0",
	}, "invalid v41 plan approval schema")
}

func upgradeRequestEventsForPlanApprovalV41(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
ALTER TABLE request_events RENAME TO request_events_v40;
DROP INDEX IF EXISTS request_events_request_seq;
DROP INDEX IF EXISTS request_events_project_seq;
`+requestEventsV41Schema+`
INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events_v40 ORDER BY seq;
DELETE FROM sqlite_sequence WHERE name='request_events';
INSERT INTO sqlite_sequence(name,seq)
 SELECT 'request_events',seq FROM sqlite_sequence WHERE name='request_events_v40';
DROP TABLE request_events_v40;`)
	if err != nil {
		return fmt.Errorf("upgrade v41 request_events schema: %w", err)
	}
	return nil
}

func enqueueRequestResearchWithIDTx(
	ctx context.Context,
	tx *sql.Tx,
	opID, projectID, requestID, workspace string,
	expectedVersion int64,
	revisionNote, now string,
) error {
	if frozen, err := isFrozenLegacyMergeTrainTodoTx(ctx, tx, requestID); err != nil {
		return err
	} else if frozen {
		return domain.Conflict(legacyFrozenMergeTrainConflictMessage)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO background_operations(
 id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at
) VALUES(?,?,?,?,'queued','','',`+nextProjectQueueTurnSQL+`,?,?)`,
		opID, string(domain.BackgroundOperationRequestResearch), projectID, workspace,
		projectID, projectID, now, now,
	); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO request_research_attempts(
 operation_id,request_id,project_id,expected_version,revision_note,repo_common_dir,base_sha,produced_version,active
) VALUES(?,?,?,?,?,'','',NULL,1)`,
		opID, requestID, projectID, expectedVersion, revisionNote,
	)
	return err
}

func claimRequestResearchCandidateTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID, opID, requestID string,
	now time.Time,
) (*ClaimedRequestResearch, error) {
	if frozen, err := isFrozenLegacyMergeTrainTodoTx(ctx, tx, requestID); err != nil {
		return nil, err
	} else if frozen {
		return nil, nil
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	claim := uuid.NewV4().String()
	res, err := tx.ExecContext(ctx, `UPDATE background_operations
 SET state='setup', claim=?, updated_at=?, queue_turn=`+nextProjectQueueTurnSQL+`
 WHERE id=? AND kind=? AND project_id=? AND state='queued'`,
		claim, nowStr, projectID, projectID, opID, string(domain.BackgroundOperationRequestResearch), projectID,
	)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_request_queue
 SET last_turn=1+coalesce((SELECT max(last_turn) FROM acp_request_queue WHERE project_id=?),0), served=served+1
 WHERE request_id=?`, projectID, requestID); err != nil {
		return nil, err
	}
	var out ClaimedRequestResearch
	out.OperationID = opID
	out.Claim = claim
	out.RequestID = requestID
	out.ProjectID = projectID
	if err := tx.QueryRowContext(ctx, `SELECT bo.workspace, bo.created_at, ra.expected_version, ra.revision_note
 FROM background_operations bo
 JOIN request_research_attempts ra ON ra.operation_id=bo.id
 WHERE bo.id=? AND ra.request_id=? AND ra.active=1`,
		opID, requestID,
	).Scan(&out.Workspace, &out.CreatedAt, &out.ExpectedVersion, &out.RevisionNote); err != nil {
		return nil, err
	}
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	out.Goal = req.Goal
	if out.ExpectedVersion > 0 {
		var prev string
		err := tx.QueryRowContext(ctx,
			"SELECT proposal_text FROM request_plan_proposals WHERE request_id=? AND version=?",
			requestID, out.ExpectedVersion,
		).Scan(&prev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		out.PreviousProposal = prev
	}
	return &out, nil
}

// StartRequestResearchPrompt transitions a claimed request_research operation
// from setup to running after revalidating active project registration, request
// eligibility, and optional durable project ACP binding, and pins the verified
// Git base revision and common dir.
func (s *Store) StartRequestResearchPrompt(ctx context.Context, opID, claim, baseSHA, repoCommonDir string, expectedBinding *domain.ProjectACPBinding) error {
	if !observerUUID(opID) || !observerUUID(claim) || !domain.ValidGitRevision(baseSHA) || strings.TrimSpace(repoCommonDir) == "" {
		return domain.Invalid("canonical operation, claim, base_sha, and repo_common_dir required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyResearchStartEligibilityTx(ctx, tx, opID, claim, expectedBinding); err != nil {
		return err
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE background_operations
 SET state='running', started_at=?, updated_at=?
 WHERE id=? AND kind=? AND state='setup' AND claim=?`,
		now, now, opID, string(domain.BackgroundOperationRequestResearch), claim,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrACPNoLongerReady
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_research_attempts
 SET base_sha=?, repo_common_dir=?
 WHERE operation_id=? AND active=1`,
		baseSHA, repoCommonDir, opID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func verifyResearchStartEligibilityTx(ctx context.Context, tx *sql.Tx, opID, claim string, expectedBinding *domain.ProjectACPBinding) error {
	var reqID, projectID, workspace string
	err := tx.QueryRowContext(ctx, `SELECT ra.request_id, ra.project_id, bo.workspace
 FROM request_research_attempts ra
 JOIN background_operations bo ON bo.id=ra.operation_id
 WHERE ra.operation_id=? AND ra.active=1 AND bo.kind=? AND bo.state='setup' AND bo.claim=?`,
		opID, string(domain.BackgroundOperationRequestResearch), claim,
	).Scan(&reqID, &projectID, &workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrACPNoLongerReady
	}
	if err != nil {
		return err
	}
	var rootPath string
	var archived int
	if err := tx.QueryRowContext(ctx, "SELECT root_path, archived FROM projects WHERE id=?", projectID).Scan(&rootPath, &archived); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrACPNoLongerReady
		}
		return err
	}
	if archived != 0 || rootPath != workspace {
		return ErrACPNoLongerReady
	}
	if expectedBinding != nil {
		if err := verifyResearchBindingTx(ctx, tx, projectID, *expectedBinding); err != nil {
			return err
		}
	}
	req, err := loadWorkRequestTx(ctx, tx, reqID)
	if err != nil {
		return err
	}
	if domain.IsRequestClosed(req.State) || req.PlanApproval == nil || !req.PlanApproval.Required ||
		req.PlanApproval.Status != domain.PlanApprovalPendingProposal ||
		req.PlanApproval.ActiveOperationID != opID {
		return ErrACPNoLongerReady
	}
	return nil
}

func verifyResearchBindingTx(ctx context.Context, tx *sql.Tx, projectID string, expected domain.ProjectACPBinding) error {
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil {
		return err
	}
	if !hasBindings {
		return ErrACPNoLongerReady
	}
	actual, err := scanProjectACPBinding(tx.QueryRowContext(ctx, selectProjectACPBindingColumns+" WHERE project_id=?", projectID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrACPNoLongerReady
	}
	if err != nil {
		return err
	}
	if actual.CanonicalRoot != expected.CanonicalRoot || actual.RepoCommonDir != expected.RepoCommonDir ||
		actual.UpdatedAt != expected.UpdatedAt || !sameOptProfileRef(actual.Research, expected.Research) {
		return ErrACPNoLongerReady
	}
	return nil
}

func sameOptProfileRef(a, b *domain.ProfileRef) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func loadActiveResearchCommitTargetTx(ctx context.Context, tx *sql.Tx, opID, claim string) (domain.Request, string, int64, error) {
	var reqID, projectID string
	var expectedVersion int64
	err := tx.QueryRowContext(ctx, `SELECT ra.request_id, ra.project_id, ra.expected_version
 FROM request_research_attempts ra
 JOIN background_operations bo ON bo.id=ra.operation_id
 WHERE ra.operation_id=? AND ra.active=1 AND bo.kind=? AND bo.state='running' AND bo.claim=?`,
		opID, string(domain.BackgroundOperationRequestResearch), claim,
	).Scan(&reqID, &projectID, &expectedVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Request{}, "", 0, domain.Conflict("research operation is no longer active")
	}
	if err != nil {
		return domain.Request{}, "", 0, err
	}
	if err := writableProjectTx(ctx, tx, projectID); err != nil {
		return domain.Request{}, "", 0, err
	}
	req, err := loadWorkRequestTx(ctx, tx, reqID)
	if err != nil {
		return domain.Request{}, "", 0, err
	}
	if domain.IsRequestClosed(req.State) || req.PlanApproval == nil || !req.PlanApproval.Required ||
		req.PlanApproval.Status != domain.PlanApprovalPendingProposal ||
		req.PlanApproval.CurrentProposalVersion != expectedVersion ||
		req.PlanApproval.ActiveOperationID != opID {
		return domain.Request{}, "", 0, domain.Conflict("request plan approval state changed concurrently")
	}
	return req, projectID, expectedVersion, nil
}

// CompleteRequestResearch commits a verified read-only research proposal version
// and transitions the request to awaiting_approval in one immediate transaction.
func (s *Store) CompleteRequestResearch(ctx context.Context, opID, claim, baseSHA, repoCommonDir, proposalText string) (domain.RequestProposal, error) {
	proposalText = strings.TrimSpace(proposalText)
	if !observerUUID(opID) || !observerUUID(claim) || !domain.ValidGitRevision(baseSHA) || strings.TrimSpace(repoCommonDir) == "" {
		return domain.RequestProposal{}, domain.Invalid("canonical operation, claim, base_sha, and repo_common_dir required")
	}
	if !validResultText(proposalText, domain.RequestProposalMaxTextBytes, true) {
		return domain.RequestProposal{}, domain.Invalid("nonempty UTF-8 proposal_text within 64 KiB required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.RequestProposal{}, err
	}
	defer func() { _ = tx.Rollback() }()

	req, projectID, expectedVersion, err := loadActiveResearchCommitTargetTx(ctx, tx, opID, claim)
	if err != nil {
		return domain.RequestProposal{}, err
	}
	reqID := req.ID
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	nextVersion := expectedVersion + 1
	prop := domain.RequestProposal{
		RequestID:    reqID,
		Version:      nextVersion,
		BaseRevision: baseSHA,
		ProposalText: proposalText,
		OperationID:  opID,
		CreatedAt:    now,
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO request_plan_proposals(
 request_id,project_id,version,base_revision,proposal_text,operation_id,decision,decision_note,decided_at,created_at
) VALUES(?,?,?,?,?,?,'','',NULL,?)`,
		reqID, projectID, nextVersion, baseSHA, proposalText, opID, now,
	); err != nil {
		return domain.RequestProposal{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_research_attempts
 SET active=0, base_sha=?, repo_common_dir=?, produced_version=?
 WHERE operation_id=? AND active=1`,
		baseSHA, repoCommonDir, nextVersion, opID,
	); err != nil {
		return domain.RequestProposal{}, err
	}
	if err := finishBackgroundOperationTx(ctx, tx, opID, domain.BackgroundOperationRequestResearch,
		domain.BackgroundOperationRunning, domain.BackgroundOperationSucceeded, "", now); err != nil {
		return domain.RequestProposal{}, err
	}
	req.PlanApproval.Status = domain.PlanApprovalAwaitingApproval
	req.PlanApproval.CurrentProposalVersion = nextVersion
	req.PlanApproval.BlockReasonCode = ""
	req.PlanApproval.BlockID = ""
	req.PlanApproval.ActiveOperationID = ""
	if err := writeWorkRequestRecordTx(ctx, tx, req); err != nil {
		return domain.RequestProposal{}, err
	}
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		Kind:            domain.RequestEventPlanProposalReady,
		RequestID:       reqID,
		ProjectID:       projectID,
		OccurredAt:      now,
		ProposalVersion: nextVersion,
	}); err != nil {
		return domain.RequestProposal{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.RequestProposal{}, err
	}
	s.deleteClaimRepo(claim)
	return prop, nil
}

// FailRequestResearch finishes a claimed request_research operation with a
// privacy-safe reason code and moves plan approval to research_blocked without
// automatic blind retries.
func (s *Store) FailRequestResearch(
	ctx context.Context,
	opID, claim string,
	fromState, toState domain.BackgroundOperationState,
	reasonCode string,
) error {
	reasonCode = strings.TrimSpace(reasonCode)
	if !observerUUID(opID) || !observerUUID(claim) || reasonCode == "" {
		return domain.Invalid("canonical operation, claim, and reason_code required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var reqID, projectID string
	err = tx.QueryRowContext(ctx, `SELECT ra.request_id, ra.project_id
 FROM request_research_attempts ra
 JOIN background_operations bo ON bo.id=ra.operation_id
 WHERE ra.operation_id=? AND ra.active=1 AND bo.kind=? AND bo.state=? AND bo.claim=?`,
		opID, string(domain.BackgroundOperationRequestResearch), string(fromState), claim,
	).Scan(&reqID, &projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	if err := finishBackgroundOperationTx(ctx, tx, opID, domain.BackgroundOperationRequestResearch,
		fromState, toState, reasonCode, now); err != nil {
		return err
	}
	if err := markRequestResearchBlockedTx(ctx, tx, opID, reqID, projectID, reasonCode, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.deleteClaimRepo(claim)
	return nil
}

func markRequestResearchBlockedTx(ctx context.Context, tx *sql.Tx, opID, reqID, projectID, reasonCode, now string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE request_research_attempts SET active=0 WHERE operation_id=?", opID); err != nil {
		return err
	}
	req, err := loadWorkRequestTx(ctx, tx, reqID)
	if err != nil {
		return err
	}
	if domain.IsRequestClosed(req.State) || req.PlanApproval == nil || !req.PlanApproval.Required ||
		req.PlanApproval.Status != domain.PlanApprovalPendingProposal ||
		req.PlanApproval.ActiveOperationID != opID {
		return nil
	}
	req.PlanApproval.Status = domain.PlanApprovalResearchBlocked
	req.PlanApproval.BlockReasonCode = reasonCode
	req.PlanApproval.BlockID = uuid.NewV4().String()
	req.PlanApproval.ActiveOperationID = ""
	if err := writeWorkRequestRecordTx(ctx, tx, req); err != nil {
		return err
	}
	return insertRequestEventTx(ctx, tx, domain.RequestEvent{
		Kind:       domain.RequestEventPlanResearchBlocked,
		RequestID:  reqID,
		ProjectID:  projectID,
		OccurredAt: now,
		ReasonCode: reasonCode,
	})
}

func recoverRequestResearchOpTx(ctx context.Context, tx *sql.Tx, opID, reasonCode, now string) error {
	hasTableOK, err := hasTable(ctx, tx, "request_research_attempts")
	if err != nil || !hasTableOK {
		return err
	}
	var reqID, projectID string
	err = tx.QueryRowContext(ctx, "SELECT request_id, project_id FROM request_research_attempts WHERE operation_id=?", opID).Scan(&reqID, &projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return markRequestResearchBlockedTx(ctx, tx, opID, reqID, projectID, reasonCode, now)
}

func resolveOpenRequestReviewFlagTx(ctx context.Context, tx *sql.Tx, req *domain.Request) error {
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: req.ID}, request: *req}
	resolved, err := t.resolvedReviewRequired()
	if err != nil {
		return err
	}
	req.ReviewRequired = resolved
	return nil
}

func writeWorkRequestRecordTx(ctx context.Context, tx *sql.Tx, req domain.Request) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE work_requests SET record=? WHERE id=?", string(raw), req.ID)
	return err
}

// RequestProposalListOptions optionally narrows proposal listing to a single
// immutable version or the latest proposal so long revision histories stay well
// within bounded API/CLI response limits.
type RequestProposalListOptions struct {
	Version int64
	Latest  bool
}

// ListRequestProposals returns the request's plan approval status and
// immutable proposal versions (all ascending by default, or filtered by
// opts.Version / opts.Latest).
func (s *Store) ListRequestProposals(ctx context.Context, target RequestTarget, opts ...RequestProposalListOptions) (domain.RequestProposalList, error) {
	if !observerUUID(target.RequestID) {
		return domain.RequestProposalList{}, domain.Invalid("canonical request UUID required")
	}
	var opt RequestProposalListOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.Version < 0 || (opt.Version > 0 && opt.Latest) {
		return domain.RequestProposalList{}, domain.Invalid("invalid proposal filter options")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RequestProposalList{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target}
	if err := t.authorizeClaim(); err != nil {
		return domain.RequestProposalList{}, err
	}
	if err := t.participant(t.Actor); err != nil {
		return domain.RequestProposalList{}, err
	}
	req, err := loadWorkRequestTx(ctx, tx, target.RequestID)
	if err != nil {
		return domain.RequestProposalList{}, err
	}
	proposals, err := loadFilteredRequestProposalsTx(ctx, tx, target.RequestID, opt)
	if err != nil {
		return domain.RequestProposalList{}, err
	}
	if err := tx.Commit(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return domain.RequestProposalList{}, err
	}
	return domain.RequestProposalList{
		RequestID:    req.ID,
		PlanApproval: req.PlanApproval,
		Proposals:    proposals,
	}, nil
}

func loadFilteredRequestProposalsTx(ctx context.Context, tx *sql.Tx, requestID string, opt RequestProposalListOptions) ([]domain.RequestProposal, error) {
	if opt.Version > 0 {
		p, found, err := loadRequestProposalVersionTx(ctx, tx, requestID, opt.Version)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, &domain.Error{Code: "not_found", Message: "proposal version not found"}
		}
		return []domain.RequestProposal{p}, nil
	}
	if opt.Latest {
		var p domain.RequestProposal
		err := tx.QueryRowContext(ctx, `SELECT request_id,version,base_revision,proposal_text,operation_id,decision,decision_note,coalesce(decided_at,''),created_at
 FROM request_plan_proposals WHERE request_id=? ORDER BY version DESC LIMIT 1`, requestID).
			Scan(&p.RequestID, &p.Version, &p.BaseRevision, &p.ProposalText, &p.OperationID, &p.Decision, &p.DecisionNote, &p.DecidedAt, &p.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return []domain.RequestProposal{}, nil
		}
		if err != nil {
			return nil, err
		}
		return []domain.RequestProposal{p}, nil
	}
	return loadRequestProposalsTx(ctx, tx, requestID)
}

// ApprovedRequestProposal returns the owner-approved proposal for a request.
// For ungated requests it returns (zero, false, nil). For plan-approval-gated
// requests it fails closed with an error if the request is not approved or the
// approved proposal record is missing.
func (s *Store) ApprovedRequestProposal(ctx context.Context, requestID string) (domain.RequestProposal, bool, error) {
	if !observerUUID(requestID) {
		return domain.RequestProposal{}, false, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RequestProposal{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return domain.RequestProposal{}, false, err
	}
	if req.PlanApproval == nil || !req.PlanApproval.Required {
		return domain.RequestProposal{}, false, nil
	}
	if req.PlanApproval.Status != domain.PlanApprovalApproved || req.PlanApproval.ApprovedVersion < 1 {
		return domain.RequestProposal{}, false, domain.Conflict("request plan approval is required before implementation")
	}
	prop, found, err := loadRequestProposalVersionTx(ctx, tx, requestID, req.PlanApproval.ApprovedVersion)
	if err != nil {
		return domain.RequestProposal{}, false, err
	}
	if !found {
		return domain.RequestProposal{}, false, domain.Conflict("approved request proposal record is missing")
	}
	return prop, true, nil
}

func loadRequestProposalsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.RequestProposal, error) {
	rows, err := tx.QueryContext(ctx, `SELECT request_id,version,base_revision,proposal_text,operation_id,decision,decision_note,coalesce(decided_at,''),created_at
 FROM request_plan_proposals WHERE request_id=? ORDER BY version ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]domain.RequestProposal, 0)
	for rows.Next() {
		var p domain.RequestProposal
		if err := rows.Scan(&p.RequestID, &p.Version, &p.BaseRevision, &p.ProposalText, &p.OperationID, &p.Decision, &p.DecisionNote, &p.DecidedAt, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func loadRequestProposalVersionTx(ctx context.Context, tx *sql.Tx, requestID string, version int64) (domain.RequestProposal, bool, error) {
	var p domain.RequestProposal
	err := tx.QueryRowContext(ctx, `SELECT request_id,version,base_revision,proposal_text,operation_id,decision,decision_note,coalesce(decided_at,''),created_at
 FROM request_plan_proposals WHERE request_id=? AND version=?`, requestID, version).
		Scan(&p.RequestID, &p.Version, &p.BaseRevision, &p.ProposalText, &p.OperationID, &p.Decision, &p.DecisionNote, &p.DecidedAt, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestProposal{}, false, nil
	}
	if err != nil {
		return domain.RequestProposal{}, false, err
	}
	return p, true, nil
}

func validatePlanDecisionInput(requestID, key string, in PlanDecisionInput) error {
	if !observerUUID(requestID) || !observerUUID(key) {
		return domain.Invalid("canonical request and idempotency UUIDs required")
	}
	if !domain.ValidPlanDecision(in.Decision) || in.ExpectedVersion < 0 || (in.ExpectedVersion == 0 && in.Decision != domain.PlanDecisionReject) {
		return domain.Invalid("valid decision (approve|revise|reject) and positive expected_version (or 0 to reject research_blocked without proposals) required")
	}
	needNote := in.Decision == domain.PlanDecisionRevise || in.Decision == domain.PlanDecisionReject
	if !validResultText(in.Note, domain.RequestPlanDecisionMaxNoteBytes, needNote) {
		return domain.Invalid("valid UTF-8 note within 8192 bytes required for revise/reject")
	}
	return validatePlanDecisionFences(in)
}

func validatePlanDecisionFences(in PlanDecisionInput) error {
	if in.ExpectedStatus != "" {
		if in.ExpectedStatus != domain.PlanApprovalAwaitingApproval && in.ExpectedStatus != domain.PlanApprovalResearchBlocked {
			return domain.Invalid("expected_status must be awaiting_approval or research_blocked")
		}
		if in.ExpectedStatus == domain.PlanApprovalResearchBlocked && in.Decision != domain.PlanDecisionReject {
			return domain.Invalid("expected_status=research_blocked is only valid for reject")
		}
		if in.ExpectedStatus == domain.PlanApprovalAwaitingApproval && in.ExpectedVersion == 0 {
			return domain.Invalid("positive expected_version required for awaiting_approval")
		}
		if in.ExpectedStatus == domain.PlanApprovalAwaitingApproval && in.ExpectedBlockID != "" {
			return domain.Invalid("expected_block_id is only valid for research_blocked reject")
		}
	}
	if in.ExpectedBlockID != "" {
		if in.Decision != domain.PlanDecisionReject {
			return domain.Invalid("expected_block_id is only valid for reject")
		}
		if !observerUUID(in.ExpectedBlockID) {
			return domain.Invalid("canonical expected_block_id UUID required")
		}
	}
	return nil
}

// DecideRequestPlan records an owner's version-pinned approve/revise/reject
// decision on a request's current research proposal in one immediate transaction.
// Reject with expected_version=0 is also permitted when plan_approval is in
// research_blocked state with no proposals yet so unconfigured requests never
// wedge project attachment or queues.
func (s *Store) DecideRequestPlan(ctx context.Context, requestID, key string, in PlanDecisionInput) (Result, error) {
	in.Note = strings.TrimSpace(in.Note)
	if err := validatePlanDecisionInput(requestID, key, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := Mutation{
		Key:    key,
		Method: http.MethodPost,
		Path:   "/acp/v1/requests/" + requestID + "/plan-decision",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return replay, err
	}
	if in.Decision == domain.PlanDecisionRevise && in.ResearchUnavailable {
		return Result{}, domain.Conflict("trusted native research profile is not configured for project")
	}
	req, prop, err := loadAwaitingPlanDecisionTx(ctx, tx, requestID, in.Decision, in.ExpectedVersion, in.ExpectedBlockID, in.ExpectedStatus)
	if err != nil {
		return Result{}, err
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{Actor: domain.RequestOwner, RequestID: requestID}, request: req, now: now, callbackClients: s.CallbackClients()}
	out, err := t.applyPlanDecisionTx(prop, in)
	if err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(out)
	if err != nil {
		return Result{}, err
	}
	result := Result{Status: http.StatusOK, Body: body}
	if err := resultReceipt(ctx, tx, m, result); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

func loadAwaitingPlanDecisionTx(ctx context.Context, tx *sql.Tx, requestID, decision string, expectedVersion int64, expectedBlockID, expectedStatus string) (domain.Request, *domain.RequestProposal, error) {
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return domain.Request{}, nil, err
	}
	if !req.HasSupportedProtocol() {
		return domain.Request{}, nil, domain.Conflict("unsupported request protocol version")
	}
	if err := writableProjectTx(ctx, tx, req.ProjectID); err != nil {
		return domain.Request{}, nil, err
	}
	if domain.IsRequestClosed(req.State) {
		return domain.Request{}, nil, domain.Conflict("request is closed")
	}
	if req.PlanApproval == nil || !req.PlanApproval.Required {
		return domain.Request{}, nil, domain.Conflict("request does not require plan approval")
	}
	if expectedStatus != "" && req.PlanApproval.Status != expectedStatus {
		return domain.Request{}, nil, domain.Conflict("plan approval status changed; refresh before deciding")
	}
	if decision == domain.PlanDecisionReject && req.PlanApproval.Status == domain.PlanApprovalResearchBlocked &&
		req.PlanApproval.CurrentProposalVersion == expectedVersion {
		if err := verifyBlockedPlanRejectTx(ctx, tx, req, expectedBlockID); err != nil {
			return domain.Request{}, nil, err
		}
		return req, nil, nil
	}
	if expectedBlockID != "" {
		return domain.Request{}, nil, domain.Conflict("research block changed; refresh before deciding")
	}
	if req.PlanApproval.Status != domain.PlanApprovalAwaitingApproval {
		return domain.Request{}, nil, domain.Conflict("request is not awaiting plan approval")
	}
	if req.PlanApproval.CurrentProposalVersion != expectedVersion {
		return domain.Request{}, nil, domain.Conflict("expected_version does not match current proposal version")
	}
	prop, found, err := loadRequestProposalVersionTx(ctx, tx, requestID, expectedVersion)
	if err != nil {
		return domain.Request{}, nil, err
	}
	if !found || prop.Decision != "" {
		return domain.Request{}, nil, domain.Conflict("proposal version already decided")
	}
	return req, &prop, nil
}

func verifyBlockedPlanRejectTx(ctx context.Context, tx *sql.Tx, req domain.Request, expectedBlockID string) error {
	if expectedBlockID != "" && req.PlanApproval.BlockID != expectedBlockID {
		return domain.Conflict("research block changed; refresh before deciding")
	}
	return ensureNoActiveExecutionForPlanChangeTx(ctx, tx, req.ID)
}

func (t *requestTx) applyPlanDecisionTx(prop *domain.RequestProposal, in PlanDecisionInput) (domain.RequestPlanDecisionResult, error) {
	if prop != nil {
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE request_plan_proposals
 SET decision=?, decision_note=?, decided_at=?
 WHERE request_id=? AND version=? AND decision=''`,
			in.Decision, in.Note, t.now, t.RequestID, prop.Version,
		); err != nil {
			return domain.RequestPlanDecisionResult{}, err
		}
		prop.Decision = in.Decision
		prop.DecisionNote = in.Note
		prop.DecidedAt = t.now
	}

	switch in.Decision {
	case domain.PlanDecisionApprove:
		if err := t.applyPlanApproveTx(*prop); err != nil {
			return domain.RequestPlanDecisionResult{}, err
		}
	case domain.PlanDecisionRevise:
		if err := t.applyPlanReviseTx(*prop, in.Note); err != nil {
			return domain.RequestPlanDecisionResult{}, err
		}
	case domain.PlanDecisionReject:
		if err := t.applyPlanRejectTx(prop, in.Note); err != nil {
			return domain.RequestPlanDecisionResult{}, err
		}
		return domain.RequestPlanDecisionResult{Request: t.request, Proposal: prop}, nil
	}
	if err := writeWorkRequestRecordTx(t.ctx, t.tx, t.request); err != nil {
		return domain.RequestPlanDecisionResult{}, err
	}
	if err := resolveOpenRequestReviewFlagTx(t.ctx, t.tx, &t.request); err != nil {
		return domain.RequestPlanDecisionResult{}, err
	}
	return domain.RequestPlanDecisionResult{Request: t.request, Proposal: prop}, nil
}

func (t *requestTx) applyPlanApproveTx(prop domain.RequestProposal) error {
	t.request.PlanApproval.Status = domain.PlanApprovalApproved
	t.request.PlanApproval.ApprovedVersion = prop.Version
	t.request.PlanApproval.ApprovedBaseRevision = prop.BaseRevision
	t.request.PlanApproval.ApprovedAt = t.now
	t.request.PlanApproval.BlockReasonCode = ""
	t.request.PlanApproval.BlockID = ""
	t.request.PlanApproval.ActiveOperationID = ""
	if t.request.IsDirectMode() {
		if err := t.handleDirectPlanApproveTx(prop); err != nil {
			return err
		}
	} else {
		if _, err := t.tx.ExecContext(t.ctx,
			`INSERT INTO acp_assignments(request_id,participant,wake,consumed) VALUES(?,?,1,0)
 ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+1`,
			t.RequestID, domain.Coordinator,
		); err != nil {
			return err
		}
	}
	return insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind:            domain.RequestEventPlanApproved,
		RequestID:       t.RequestID,
		ProjectID:       t.request.ProjectID,
		OccurredAt:      t.now,
		ProposalVersion: prop.Version,
	})
}

func (t *requestTx) handleDirectPlanApproveTx(prop domain.RequestProposal) error {
	if t.request.State != "in_progress" {
		// Direct todo request will be started cleanly by the Go orchestrator.
		return nil
	}
	cards, err := loadAllRequestCardsTx(t.ctx, t.tx, t.RequestID)
	if err != nil || len(cards) != 1 {
		return err
	}
	card := cards[0]
	notice := fmt.Sprintf("Owner approved replacement plan proposal v%d; align implementation with the updated plan.", prop.Version)
	if err := postTechOpChannelNoticeTx(t.ctx, t.tx, t.RequestID, card.ID, notice, t.now); err != nil {
		return err
	}
	// If the direct card was blocked by an obsolete candidate gate (tech-op,
	// final review, or acceptance check) on the invalidated previous plan,
	// release that block and supersede its signals cleanly while preserving
	// unrelated ACP blocks and consumed review round budgets.
	if err := clearStaleGateBlockForDirectPlanTx(t.ctx, t.tx, t.RequestID, card.ID, t.now, t.Actor); err != nil {
		return err
	}
	if card.State != "planned" && card.State != "development" && card.State != "done" && card.ReviewStatus != domain.CardReviewStatusReworkRequested {
		reworkTx := requestTx{
			ctx:             t.ctx,
			tx:              t.tx,
			RequestTarget:   RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: t.RequestID, CardID: card.ID},
			now:             t.now,
			request:         t.request,
			callbackClients: t.callbackClients,
		}
		in := RequestInput{State: "development", ExpectedVersion: card.Version, Reason: notice}
		if t.request.UsesReviewFlow() && isReviewFlowSubmissionStage(card.State) {
			in.State = card.State
			in.ReviewAction = domain.CardReviewActionRework
		}
		if _, err := reworkTx.move(in, nil); err != nil {
			return err
		}
	}
	_, err = t.tx.ExecContext(t.ctx,
		`INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,1,'idle')
 ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+1`,
		t.RequestID, card.ID,
	)
	return err
}

func clearStaleGateBlockForDirectPlanTx(ctx context.Context, tx *sql.Tx, requestID, cardID, now, actor string) error {
	var phase string
	err := tx.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, requestID, cardID).Scan(&phase)
	if errors.Is(err, sql.ErrNoRows) || phase != "blocked" {
		return nil
	}
	if err != nil {
		return err
	}
	origin, err := lookupLatestParticipantBlockOriginTx(ctx, tx, requestID, cardID)
	if err != nil || !origin.Known {
		return err
	}
	switch origin.BlockSource {
	case domain.RequestBlockSourceReview:
		if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle' WHERE request_id=? AND participant=? AND phase='blocked'`, requestID, cardID); err != nil {
			return err
		}
		if err := supersedeReviewBlockNotificationsTx(ctx, tx, requestID, now, domain.NotificationSupersededBlockCleared); err != nil {
			return err
		}
		if err := supersedeReviewBlockCallbacksTx(ctx, tx, requestID, now, domain.CallbackSupersededBlockCleared); err != nil {
			return err
		}
		return supersedeReviewBlockReactionsTx(ctx, tx, requestID, now, domain.BlockReactionSupersededBlockCleared)
	case domain.RequestBlockSourceAcceptanceCheck:
		if err := releaseAcceptanceCheckCoordBlockForEventTx(ctx, tx, requestID, origin.EventID, now, actor, "plan_reapproved"); err != nil {
			return err
		}
		return supersedeAcceptanceBlockSignalsTx(ctx, tx, requestID, now, "acceptance_checks_superseded")
	case domain.RequestBlockSourceACP:
		return clearStaleDirectACPBlockForPlanTx(ctx, tx, requestID, cardID, now, actor, origin)
	default:
		return nil
	}
}

func clearStaleDirectACPBlockForPlanTx(ctx context.Context, tx *sql.Tx, requestID, cardID, now, actor string, origin participantBlockOrigin) error {
	ownedByTechOp, err := eventOwnedByTechOpTx(ctx, tx, requestID, origin.EventID)
	if err != nil {
		return err
	}
	if !ownedByTechOp && origin.ReasonCode != domain.RequestBlockReasonReviewRoundLimit {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle' WHERE request_id=? AND participant=? AND phase='blocked'`, requestID, cardID); err != nil {
		return err
	}
	if origin.ReasonCode == domain.RequestBlockReasonReviewRoundLimit {
		if err := recordRequestBlockResolutionTx(ctx, tx, requestID, origin.EventID, cardID, now, actor, "plan_reapproved"); err != nil {
			return err
		}
		if err := clearParticipantBlockBookkeepingTx(ctx, tx, requestID, cardID, now); err != nil {
			return err
		}
	}
	if err := supersedeParticipantBlockNotificationsTx(ctx, tx, requestID, cardID, now, domain.NotificationSupersededBlockCleared); err != nil {
		return err
	}
	if err := supersedeParticipantBlockCallbacksTx(ctx, tx, requestID, cardID, now, domain.CallbackSupersededBlockCleared); err != nil {
		return err
	}
	return supersedeParticipantBlockReactionsTx(ctx, tx, requestID, cardID, now, domain.BlockReactionSupersededBlockCleared)
}

func (t *requestTx) applyPlanReviseTx(prop domain.RequestProposal, note string) error {
	workspace, err := queueWorkspaceForRequestTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID)
	if err != nil {
		return err
	}
	opID := uuid.NewV4().String()
	if err := enqueueRequestResearchWithIDTx(t.ctx, t.tx, opID, t.request.ProjectID, t.RequestID, workspace, prop.Version, note, t.now); err != nil {
		return err
	}
	t.request.PlanApproval.Status = domain.PlanApprovalPendingProposal
	t.request.PlanApproval.LastRevisionNote = note
	t.request.PlanApproval.BlockReasonCode = ""
	t.request.PlanApproval.BlockID = ""
	t.request.PlanApproval.ActiveOperationID = opID
	return insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind:            domain.RequestEventPlanRevisionRequested,
		RequestID:       t.RequestID,
		ProjectID:       t.request.ProjectID,
		OccurredAt:      t.now,
		ProposalVersion: prop.Version,
	})
}

func (t *requestTx) applyPlanRejectTx(prop *domain.RequestProposal, note string) error {
	var latchedReq bool
	var reviewMode string
	if err := t.tx.QueryRowContext(t.ctx,
		`SELECT r.review_required, p.review_mode FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id=?`,
		t.RequestID,
	).Scan(&latchedReq, &reviewMode); err != nil {
		return err
	}
	effectiveReviewRequired := latchedReq || reviewMode == string(domain.ReviewModeRevmux)
	var rejectedVer int64
	if prop != nil {
		rejectedVer = prop.Version
	}
	t.request.State = domain.RequestPlanRejected
	t.request.ReviewRequired = effectiveReviewRequired
	t.request.PlanApproval.Status = domain.PlanApprovalRejected
	t.request.PlanApproval.RejectedVersion = rejectedVer
	t.request.PlanApproval.RejectedAt = t.now
	t.request.PlanApproval.RejectedReason = note
	t.request.PlanApproval.BlockReasonCode = ""
	t.request.PlanApproval.BlockID = ""
	t.request.PlanApproval.ActiveOperationID = ""
	hasClosedAt, err := hasColumn(t.ctx, t.tx, "work_requests", "closed_at")
	if err != nil {
		return err
	}
	if hasClosedAt {
		if err := t.write("UPDATE work_requests SET record=?, review_required=?, closed_at=? WHERE id=?", t.request, effectiveReviewRequired, normalizeClosedAtUTC(t.now), t.RequestID); err != nil {
			return err
		}
	} else {
		if err := t.write("UPDATE work_requests SET record=?, review_required=? WHERE id=?", t.request, effectiveReviewRequired, t.RequestID); err != nil {
			return err
		}
	}
	if err := t.supersedeRequestSignals(); err != nil {
		return err
	}
	// Cancel linked open flow unit on the latest attempt, preserving any prior
	// cancellation or delivery without blocking rejection.
	flowUnit, hasFlowUnit, err := loadFlowUnitByRequestTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if hasFlowUnit && flowUnit.Outcome == domain.FlowOutcomeOpen && flowUnit.CurrentRequestID == t.RequestID {
		if _, err := persistFlowCancelTx(t.ctx, t.tx, flowUnit.ID, t.RequestID, note, t.now); err != nil {
			return err
		}
	}
	return insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind:            domain.RequestEventPlanRejected,
		RequestID:       t.RequestID,
		ProjectID:       t.request.ProjectID,
		OccurredAt:      t.now,
		ProposalVersion: rejectedVer,
	})
}

func loadPlanTransitionRequestTx(ctx context.Context, tx *sql.Tx, requestID, wantStatus, statusConflictMsg string) (domain.Request, string, error) {
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return domain.Request{}, "", err
	}
	if !req.HasSupportedProtocol() {
		return domain.Request{}, "", domain.Conflict("unsupported request protocol version")
	}
	if err := writableProjectTx(ctx, tx, req.ProjectID); err != nil {
		return domain.Request{}, "", err
	}
	if domain.IsRequestClosed(req.State) || req.PlanApproval == nil || !req.PlanApproval.Required || req.PlanApproval.Status != wantStatus {
		return domain.Request{}, "", domain.Conflict(statusConflictMsg)
	}
	if err := ensureNoActiveExecutionForPlanChangeTx(ctx, tx, requestID); err != nil {
		return domain.Request{}, "", err
	}
	workspace, err := queueWorkspaceForRequestTx(ctx, tx, requestID, req.ProjectID)
	if err != nil {
		return domain.Request{}, "", err
	}
	return req, workspace, nil
}

func validateRetryRequestResearchInput(requestID, key string, in RetryRequestResearchInput) error {
	if !observerUUID(requestID) || !observerUUID(key) {
		return domain.Invalid("canonical request and idempotency UUIDs required")
	}
	if !validResultText(in.Note, domain.RequestPlanDecisionMaxNoteBytes, false) {
		return domain.Invalid("valid UTF-8 note within 8192 bytes required")
	}
	if in.ExpectedVersion != nil && *in.ExpectedVersion < 0 {
		return domain.Invalid("non-negative expected_version required")
	}
	if in.ExpectedBlockID != "" && !observerUUID(in.ExpectedBlockID) {
		return domain.Invalid("canonical expected_block_id UUID required")
	}
	return nil
}

// RetryRequestResearch queues a fresh read-only research attempt after
// plan_approval entered research_blocked (for example after configuring a
// native research profile or after a daemon restart).
func (s *Store) RetryRequestResearch(ctx context.Context, requestID, key string, in RetryRequestResearchInput) (Result, error) {
	in.Note = strings.TrimSpace(in.Note)
	if err := validateRetryRequestResearchInput(requestID, key, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := Mutation{
		Key:    key,
		Method: http.MethodPost,
		Path:   "/acp/v1/requests/" + requestID + "/research-retry",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return replay, err
	}
	if in.ResearchUnavailable {
		return Result{}, domain.Conflict("trusted native research profile is not configured for project")
	}
	req, workspace, err := loadPlanTransitionRequestTx(ctx, tx, requestID, domain.PlanApprovalResearchBlocked, "request is not in research_blocked state")
	if err != nil {
		return Result{}, err
	}
	if in.ExpectedVersion != nil && req.PlanApproval.CurrentProposalVersion != *in.ExpectedVersion {
		return Result{}, domain.Conflict("proposal version mismatch")
	}
	if in.ExpectedBlockID != "" && req.PlanApproval.BlockID != in.ExpectedBlockID {
		return Result{}, domain.Conflict("research block changed; refresh before retrying")
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	note := req.PlanApproval.LastRevisionNote
	if in.Note != "" {
		note = in.Note
	}
	opID := uuid.NewV4().String()
	if err := enqueueRequestResearchWithIDTx(ctx, tx, opID, req.ProjectID, requestID, workspace, req.PlanApproval.CurrentProposalVersion, note, now); err != nil {
		return Result{}, err
	}
	req.PlanApproval.Status = domain.PlanApprovalPendingProposal
	req.PlanApproval.LastRevisionNote = note
	req.PlanApproval.BlockReasonCode = ""
	req.PlanApproval.BlockID = ""
	req.PlanApproval.ActiveOperationID = opID
	if err := writeWorkRequestRecordTx(ctx, tx, req); err != nil {
		return Result{}, err
	}
	if err := resolveOpenRequestReviewFlagTx(ctx, tx, &req); err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Result{}, err
	}
	result := Result{Status: http.StatusOK, Body: body}
	if err := resultReceipt(ctx, tx, m, result); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

// ReopenRequestPlanApproval re-enters owner plan approval when the agreed
// outcome changes after initial approval, failing closed while any ACP,
// review, acceptance check, or research execution is active.
func (s *Store) ReopenRequestPlanApproval(ctx context.Context, requestID, key string, in ReopenPlanApprovalInput) (Result, error) {
	in.Note = strings.TrimSpace(in.Note)
	if !observerUUID(requestID) || !observerUUID(key) {
		return Result{}, domain.Invalid("canonical request and idempotency UUIDs required")
	}
	if !validResultText(in.Note, domain.RequestPlanDecisionMaxNoteBytes, true) {
		return Result{}, domain.Invalid("nonempty UTF-8 note within 8192 bytes required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := Mutation{
		Key:    key,
		Method: http.MethodPost,
		Path:   "/acp/v1/requests/" + requestID + "/plan-reapproval",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return replay, err
	}
	if in.ResearchUnavailable {
		return Result{}, domain.Conflict("trusted native research profile is not configured for project")
	}
	if paused, mode, err := hasActiveReviewPauseTx(ctx, tx, requestID); err != nil {
		return Result{}, err
	} else if paused && mode == domain.ReviewPauseModePaused {
		return Result{}, domain.Conflict("request review is paused (mode=paused); resume or switch to local_rework before reopening plan approval")
	}
	req, workspace, err := loadPlanTransitionRequestTx(ctx, tx, requestID, domain.PlanApprovalApproved, "request is not in approved plan state")
	if err != nil {
		return Result{}, err
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	opID := uuid.NewV4().String()
	if err := enqueueRequestResearchWithIDTx(ctx, tx, opID, req.ProjectID, requestID, workspace, req.PlanApproval.CurrentProposalVersion, in.Note, now); err != nil {
		return Result{}, err
	}
	req.PlanApproval.Status = domain.PlanApprovalPendingProposal
	req.PlanApproval.LastRevisionNote = in.Note
	req.PlanApproval.BlockReasonCode = ""
	req.PlanApproval.BlockID = ""
	req.PlanApproval.ActiveOperationID = opID
	if err := writeWorkRequestRecordTx(ctx, tx, req); err != nil {
		return Result{}, err
	}
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		Kind:            domain.RequestEventPlanRevisionRequested,
		RequestID:       requestID,
		ProjectID:       req.ProjectID,
		OccurredAt:      now,
		ProposalVersion: req.PlanApproval.CurrentProposalVersion,
	}); err != nil {
		return Result{}, err
	}
	if err := resolveOpenRequestReviewFlagTx(ctx, tx, &req); err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Result{}, err
	}
	result := Result{Status: http.StatusOK, Body: body}
	if err := resultReceipt(ctx, tx, m, result); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

func ensureNoActiveExecutionForPlanChangeTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	if open, err := hasOpenCandidateCommitIntentTx(ctx, tx, requestID); err != nil {
		return err
	} else if open {
		return domain.Conflict("request has an open candidate commit submission pending finalization")
	}
	if activeOp, err := hasActiveTechOpTx(ctx, tx, requestID); err != nil {
		return err
	} else if activeOp {
		return domain.Conflict("request has an active technical operation in progress")
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))
 OR EXISTS(SELECT 1 FROM request_reviews WHERE request_id=? AND state IN ('pending','running'))
 OR EXISTS(SELECT 1 FROM request_acceptance_runs WHERE request_id=? AND state IN ('queued','running') AND superseded_by='')
 OR EXISTS(SELECT 1 FROM request_research_attempts WHERE request_id=? AND active=1)`,
		requestID, requestID, requestID, requestID,
	).Scan(&active); err != nil {
		return err
	}
	if active {
		return domain.Conflict("request has active ACP, review, acceptance check, or research execution")
	}
	for _, check := range []struct{ table, query string }{
		{"card_reviews", `SELECT EXISTS(SELECT 1 FROM card_reviews WHERE request_id=? AND state IN ('pending','running'))`},
		{"card_acceptance_runs", `SELECT EXISTS(SELECT 1 FROM card_acceptance_runs WHERE request_id=? AND state IN ('queued','running') AND superseded_by='')`},
	} {
		exists, err := hasTable(ctx, tx, check.table)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		var cardActive bool
		if err := tx.QueryRowContext(ctx, check.query, requestID).Scan(&cardActive); err != nil {
			return err
		}
		if cardActive {
			return domain.Conflict("request has active ACP, review, acceptance check, or research execution")
		}
	}
	return nil
}

func queueWorkspaceForRequestTx(ctx context.Context, tx *sql.Tx, requestID, projectID string) (string, error) {
	var ws string
	err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT workspace FROM acp_request_queue WHERE request_id=?), (SELECT root_path FROM projects WHERE id=?))",
		requestID, projectID,
	).Scan(&ws)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(ws) == "" {
		return "", domain.Conflict("request workspace root unavailable")
	}
	return ws, nil
}

// ReconcileUnservicedRequestResearch transitions any queued request_research
// operations whose project has no configured native research worker at daemon
// startup into research_blocked(research_profile_missing) so they do not stay
// stranded across restarts or block project attachment.
func (s *Store) ReconcileUnservicedRequestResearch(ctx context.Context, serviced map[string]bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasBG, err := hasTable(ctx, tx, "background_operations")
	if err != nil || !hasBG {
		return err
	}
	hasAtt, err := hasTable(ctx, tx, "request_research_attempts")
	if err != nil || !hasAtt {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT bo.id, bo.project_id, ra.request_id
 FROM background_operations bo
 JOIN request_research_attempts ra ON ra.operation_id=bo.id
 WHERE bo.kind=? AND bo.state='queued' AND ra.active=1
 ORDER BY bo.rowid`, string(domain.BackgroundOperationRequestResearch))
	if err != nil {
		return err
	}
	type unservicedOp struct {
		opID, projectID, reqID string
	}
	var ops []unservicedOp
	for rows.Next() {
		var o unservicedOp
		if err := rows.Scan(&o.opID, &o.projectID, &o.reqID); err != nil {
			_ = rows.Close()
			return err
		}
		if !serviced[o.projectID] {
			ops = append(ops, o)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(ops) == 0 {
		return nil
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	for _, o := range ops {
		if err := finishBackgroundOperationTx(ctx, tx, o.opID, domain.BackgroundOperationRequestResearch,
			domain.BackgroundOperationQueued, domain.BackgroundOperationFailed, "research_profile_missing", now); err != nil {
			return err
		}
		if err := markRequestResearchBlockedTx(ctx, tx, o.opID, o.reqID, o.projectID, "research_profile_missing", now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
