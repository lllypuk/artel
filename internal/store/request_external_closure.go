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

	"github.com/lllypuk/artel/internal/domain"
)

type CloseExternalRequestInput struct {
	Reason       string `json:"reason"`
	Revision     string `json:"revision"`
	BlockEventID string `json:"block_event_id"`
	CancelFlow   bool   `json:"cancel_flow,omitempty"`
}

func migrateExternalRequestClosure(ctx context.Context, tx *sql.Tx, version int) error {
	if version >= 29 {
		return nil
	}
	if version >= 14 {
		// Copy explicit sequences and preserve the high-water mark, including for
		// a database whose highest event was removed.
		_, err := tx.ExecContext(ctx, `
ALTER TABLE request_events RENAME TO request_events_v28;
DROP INDEX IF EXISTS request_events_request_seq;
DROP INDEX IF EXISTS request_events_project_seq;
`+requestEventsSchema+`
INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events_v28 ORDER BY seq;
DELETE FROM sqlite_sequence WHERE name='request_events';
INSERT INTO sqlite_sequence(name,seq)
 SELECT 'request_events',seq FROM sqlite_sequence WHERE name='request_events_v28';
DROP TABLE request_events_v28;`)
		if err != nil {
			return fmt.Errorf("upgrade request event kinds: %w", err)
		}
	}
	if version >= 21 {
		_, err := tx.ExecContext(ctx, `
DROP INDEX IF EXISTS work_requests_open_row;
DROP INDEX IF EXISTS work_requests_open_project;
DROP INDEX IF EXISTS work_requests_done_row;
`+overviewIndexesSchema)
		if err != nil {
			return fmt.Errorf("upgrade request lifecycle indexes: %w", err)
		}
	}
	_, err := tx.ExecContext(ctx, "PRAGMA user_version=29")
	return err
}

// CloseExternalRequest records an owner closure against an observed block.
// The write transaction fences executor claims and owner wake-ups.
func (s *Store) CloseExternalRequest(ctx context.Context, requestID, key string, in CloseExternalRequestInput) (Result, error) {
	in.Reason = strings.TrimSpace(in.Reason)
	if !observerUUID(requestID) || !observerUUID(key) || !observerUUID(in.BlockEventID) {
		return Result{}, domain.Invalid("canonical request, block event and idempotency UUIDs required")
	}
	if !domain.ValidGitRevision(in.Revision) || !validResultText(in.Reason, 8192, true) {
		return Result{}, domain.Invalid("full Git revision and nonempty reason required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := Mutation{
		Key: key, Method: http.MethodPut,
		Path: "/acp/v1/requests/" + requestID + "/close-external",
		Hash: observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return replay, err
	}
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: requestID}, request: req}
	if err := t.validateExternalClosurePreconditions(in); err != nil {
		return Result{}, err
	}
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return Result{}, err
	}
	t.now = s.acpNow().UTC().Format(time.RFC3339Nano)
	closure := domain.ExternalRequestClosure{
		RequestID: requestID, Reason: in.Reason, ClosedAt: t.now, Revision: in.Revision, BlockEventID: in.BlockEventID,
	}
	if err := applyExternalClosureFlowTx(ctx, tx, requestID, in, t.now, &closure); err != nil {
		return Result{}, err
	}
	if err := t.persistExternalClosure(closure, required); err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(closure)
	if err != nil {
		return Result{}, err
	}
	result := Result{Status: http.StatusOK, Body: body}
	if err := resultReceipt(ctx, tx, m, result); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

func (t *requestTx) validateExternalClosurePreconditions(in CloseExternalRequestInput) error {
	if err := t.requireSupportedProtocol(); err != nil {
		return err
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return err
	}
	if t.request.State != "in_progress" {
		return domain.Conflict("request must be in progress")
	}
	evidence, found, err := loadExternalCompletionRowTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if !found || evidence.Claimed.Revision != in.Revision {
		return domain.Conflict("recorded external completion must match the confirmed revision")
	}
	return confirmExternalClosureBlockTx(t.ctx, t.tx, t.RequestID, in.BlockEventID)
}

func (t *requestTx) persistExternalClosure(closure domain.ExternalRequestClosure, reviewRequired bool) error {
	t.request.State = domain.RequestClosedExternal
	t.request.ExternalClosure = &closure
	t.request.Result = nil
	t.request.ReviewRequired = reviewRequired
	hasClosedAt, err := hasColumn(t.ctx, t.tx, "work_requests", "closed_at")
	if err != nil {
		return err
	}
	if hasClosedAt {
		if err := t.write("UPDATE work_requests SET record=?,review_required=?,closed_at=? WHERE id=?", t.request, reviewRequired, normalizeClosedAtUTC(closure.ClosedAt), t.RequestID); err != nil {
			return err
		}
	} else {
		if err := t.write("UPDATE work_requests SET record=?,review_required=? WHERE id=?", t.request, reviewRequired, t.RequestID); err != nil {
			return err
		}
	}
	if err := t.supersedeRequestSignals(); err != nil {
		return err
	}
	return insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind: domain.RequestEventClosedExternal, RequestID: t.RequestID, ProjectID: t.request.ProjectID, OccurredAt: t.now,
	})
}

func confirmExternalClosureBlockTx(ctx context.Context, tx *sql.Tx, requestID, eventID string) error {
	if open, err := hasOpenCandidateCommitIntentTx(ctx, tx, requestID); err != nil {
		return err
	} else if open {
		return domain.Conflict("request has an open candidate commit submission pending finalization")
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))
 OR EXISTS(SELECT 1 FROM request_reviews WHERE request_id=? AND state IN ('pending','running'))`,
		requestID, requestID).Scan(&active); err != nil {
		return err
	}
	if active {
		return domain.Conflict("request has active ACP work or a pending or running review")
	}
	if activeChecks, err := hasActiveAcceptanceChecksTx(ctx, tx, requestID); err != nil {
		return err
	} else if activeChecks {
		return domain.Conflict("request has active acceptance checks")
	}
	if activeTechOp, err := hasActiveTechOpTx(ctx, tx, requestID); err != nil {
		return err
	} else if activeTechOp {
		return domain.Conflict("request has an active technical operation")
	}
	if hasResearchTbl, err := hasTable(ctx, tx, "request_research_attempts"); err != nil {
		return err
	} else if hasResearchTbl {
		var activeResearch bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_research_attempts WHERE request_id=? AND active=1)", requestID).Scan(&activeResearch); err != nil {
			return err
		}
		if activeResearch {
			return domain.Conflict("request has active plan research")
		}
	}
	block := domain.BlockReaction{RequestID: requestID, EventID: eventID}
	err := tx.QueryRowContext(ctx, `SELECT
 coalesce(json_extract(record,'$.block_source'),''),
 coalesce(json_extract(record,'$.participant'),''),
 coalesce(json_extract(record,'$.review_id'),'')
 FROM request_events WHERE event_id=? AND request_id=? AND kind='work_blocked'`,
		eventID, requestID).Scan(&block.BlockSource, &block.Participant, &block.ReviewID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && block.Participant == "") {
		return domain.Conflict("confirmed event must identify a current blocked assignment")
	}
	if err != nil {
		return err
	}
	current, err := workBlockReactionSourceActiveTx(ctx, tx, block)
	if err != nil {
		return err
	}
	if !current {
		return domain.Conflict("confirmed block is no longer current")
	}
	return nil
}

func loadFlowUnitByRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.FlowUnit, bool, error) {
	var unitID string
	err := tx.QueryRowContext(ctx, "SELECT unit_id FROM flow_attempts WHERE request_id=?", requestID).Scan(&unitID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.FlowUnit{}, false, nil
	}
	if err != nil {
		return domain.FlowUnit{}, false, err
	}
	return loadFlowUnitTx(ctx, tx, unitID)
}

func applyExternalClosureFlowTx(ctx context.Context, tx *sql.Tx, requestID string, in CloseExternalRequestInput, nowStr string, closure *domain.ExternalRequestClosure) error {
	flowUnit, hasFlowUnit, err := loadFlowUnitByRequestTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	if !hasFlowUnit {
		if in.CancelFlow {
			return domain.Conflict("request is not linked to a flow unit")
		}
		return nil
	}
	closure.FlowUnitID = flowUnit.ID
	if !in.CancelFlow {
		closure.FlowOutcomeAtClose = externalClosureFlowOutcome(flowUnit.Outcome)
		return nil
	}
	if err := validateExternalClosureFlowCancel(flowUnit, requestID); err != nil {
		return err
	}
	if _, err := persistFlowCancelTx(ctx, tx, flowUnit.ID, requestID, in.Reason, nowStr); err != nil {
		return err
	}
	closure.FlowCancelled = true
	closure.FlowOutcomeAtClose = string(domain.FlowOutcomeCancelled)
	return nil
}

func validateExternalClosureFlowCancel(unit domain.FlowUnit, requestID string) error {
	if unit.CurrentRequestID != requestID {
		return domain.Conflict("cancel must reference the latest attempt request of the flow unit")
	}
	switch unit.Outcome {
	case domain.FlowOutcomeDelivered:
		return domain.Conflict("flow unit already delivered")
	case domain.FlowOutcomeCancelled:
		return domain.Conflict("flow unit already cancelled")
	default:
		return nil
	}
}

func externalClosureFlowOutcome(outcome domain.FlowOutcome) string {
	switch outcome {
	case domain.FlowOutcomeDelivered:
		return string(domain.FlowOutcomeDelivered)
	case domain.FlowOutcomeCancelled:
		return string(domain.FlowOutcomeCancelled)
	default:
		return "open"
	}
}
