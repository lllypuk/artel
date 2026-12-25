package store

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type StartFlowCheckInput struct {
	RequestID    string               `json:"request_id"`
	Kind         domain.FlowCheckKind `json:"kind"`
	Attempt      int                  `json:"attempt"`
	BaseRevision string               `json:"base_revision"`
	HeadRevision string               `json:"head_revision"`
}

type FinishFlowCheckInput struct {
	Outcome domain.FlowCheckOutcome `json:"outcome"`
}

// StartFlowCheck registers the start of an external verification attempt
// (pre_mr, ci, other) on the current attempt of an open flow unit. It never
// executes commands, mutates request state, or wakes ACP agents.
func (s *Store) StartFlowCheck(ctx context.Context, unitID, key string, in StartFlowCheckInput) (Result, error) {
	if err := validateStartFlowCheckInput(unitID, key, in); err != nil {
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
		Path:   "/v1/flow/" + unitID + "/checks",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	unit, err := loadFlowCheckStartTargetTx(ctx, tx, unitID, in.RequestID)
	if err != nil {
		return Result{}, err
	}
	existing, found, err := loadFlowCheckByTupleTx(ctx, tx, in.RequestID, in.Kind, in.Attempt)
	if err != nil {
		return Result{}, err
	}
	if found {
		if existing.UnitID != unit.ID || existing.BaseRevision != in.BaseRevision || existing.HeadRevision != in.HeadRevision {
			return Result{}, domain.Conflict("check attempt already recorded with different revisions")
		}
		return commitFlowJSONReceiptTx(ctx, tx, m, http.StatusOK, existing)
	}

	check := domain.FlowCheck{
		ID:           uuid.NewV4().String(),
		ProjectID:    unit.ProjectID,
		UnitID:       unit.ID,
		RequestID:    in.RequestID,
		Kind:         in.Kind,
		Attempt:      in.Attempt,
		BaseRevision: in.BaseRevision,
		HeadRevision: in.HeadRevision,
		StartedAt:    s.acpNow().UTC().Format(time.RFC3339Nano),
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO flow_checks(
		id,project_id,unit_id,request_id,kind,attempt,base_revision,head_revision,started_at,finished_at,outcome
	) VALUES(?,?,?,?,?,?,?,?,?,NULL,'')`,
		check.ID, check.ProjectID, check.UnitID, check.RequestID,
		string(check.Kind), check.Attempt, check.BaseRevision, check.HeadRevision, check.StartedAt,
	); err != nil {
		return Result{}, err
	}
	return commitFlowJSONReceiptTx(ctx, tx, m, http.StatusCreated, check)
}

func validateStartFlowCheckInput(unitID, key string, in StartFlowCheckInput) error {
	if !observerUUID(unitID) || !observerUUID(key) || !observerUUID(in.RequestID) {
		return domain.Invalid("canonical unit, request, and idempotency UUIDs required")
	}
	if !domain.ValidFlowCheckKind(in.Kind) {
		return domain.Invalid("kind must be pre_mr, ci, or other")
	}
	if in.Attempt < 1 {
		return domain.Invalid("attempt must be at least 1")
	}
	if !domain.ValidGitRevision(in.BaseRevision) || !domain.ValidGitRevision(in.HeadRevision) {
		return domain.Invalid("canonical full Git base_revision and head_revision required")
	}
	return nil
}

func loadFlowCheckStartTargetTx(ctx context.Context, tx *sql.Tx, unitID, requestID string) (domain.FlowUnit, error) {
	unit, found, err := loadFlowUnitTx(ctx, tx, unitID)
	if err != nil {
		return domain.FlowUnit{}, err
	}
	if !found {
		return domain.FlowUnit{}, &domain.Error{Code: "not_found", Message: "flow unit not found"}
	}
	if err := writableProjectTx(ctx, tx, unit.ProjectID); err != nil {
		return domain.FlowUnit{}, err
	}
	if unit.Outcome != domain.FlowOutcomeOpen {
		return domain.FlowUnit{}, domain.Conflict("cannot start check on a completed or cancelled flow unit")
	}
	if unit.CurrentRequestID != requestID {
		return domain.FlowUnit{}, domain.Conflict("cannot start check on a superseded or unrelated attempt")
	}
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return domain.FlowUnit{}, err
	}
	if req.ProjectID != unit.ProjectID {
		return domain.FlowUnit{}, domain.Conflict("request belongs to a different project")
	}
	if !req.HasSupportedProtocol() {
		return domain.FlowUnit{}, domain.Conflict("unsupported request protocol version")
	}
	return unit, nil
}

// FinishFlowCheck records the finish time and outcome of an already started
// flow check. Finishing is permitted even after the unit reaches a terminal
// state or advances to a later attempt; reporting clips any tail outside the
// attempt observation window.
func (s *Store) FinishFlowCheck(ctx context.Context, unitID, checkID, key string, in FinishFlowCheckInput) (Result, error) {
	if !observerUUID(unitID) || !observerUUID(checkID) || !observerUUID(key) {
		return Result{}, domain.Invalid("canonical unit, check, and idempotency UUIDs required")
	}
	if !domain.ValidFlowCheckOutcome(in.Outcome) {
		return Result{}, domain.Invalid("outcome must be passed, failed, cancelled, or unknown")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := Mutation{
		Key:    key,
		Method: http.MethodPost,
		Path:   "/v1/flow/" + unitID + "/checks/" + checkID + "/finish",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	unit, found, err := loadFlowUnitTx(ctx, tx, unitID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, &domain.Error{Code: "not_found", Message: "flow unit not found"}
	}
	if err := writableProjectTx(ctx, tx, unit.ProjectID); err != nil {
		return Result{}, err
	}
	check, found, err := loadFlowCheckByIDTx(ctx, tx, unitID, checkID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, &domain.Error{Code: "not_found", Message: "flow check not found"}
	}
	if check.FinishedAt != nil {
		if check.Outcome != in.Outcome {
			return Result{}, domain.Conflict("flow check already finished with a different outcome")
		}
		return commitFlowJSONReceiptTx(ctx, tx, m, http.StatusOK, check)
	}

	finishedAt := s.acpNow().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx,
		"UPDATE flow_checks SET finished_at=?, outcome=? WHERE id=? AND unit_id=? AND finished_at IS NULL",
		finishedAt, string(in.Outcome), check.ID, unit.ID,
	)
	if err != nil {
		return Result{}, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return Result{}, err
	}
	if rows != 1 {
		return Result{}, domain.Conflict("flow check changed concurrently")
	}
	check.FinishedAt = &finishedAt
	check.Outcome = in.Outcome
	return commitFlowJSONReceiptTx(ctx, tx, m, http.StatusOK, check)
}

func (s *Store) FlowChecks(ctx context.Context, unitID string) ([]domain.FlowCheck, error) {
	if !observerUUID(unitID) {
		return nil, domain.Invalid("canonical flow unit UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id,project_id,unit_id,request_id,kind,attempt,base_revision,head_revision,started_at,finished_at,outcome
		FROM flow_checks WHERE unit_id=? ORDER BY started_at ASC, id ASC`, unitID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.FlowCheck{}
	for rows.Next() {
		c, err := scanFlowCheck(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func loadFlowCheckByTupleTx(ctx context.Context, tx *sql.Tx, requestID string, kind domain.FlowCheckKind, attempt int) (domain.FlowCheck, bool, error) {
	row := tx.QueryRowContext(ctx, `SELECT id,project_id,unit_id,request_id,kind,attempt,base_revision,head_revision,started_at,finished_at,outcome
		FROM flow_checks WHERE request_id=? AND kind=? AND attempt=?`, requestID, string(kind), attempt)
	c, err := scanFlowCheck(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.FlowCheck{}, false, nil
	}
	if err != nil {
		return domain.FlowCheck{}, false, err
	}
	return c, true, nil
}

func loadFlowCheckByIDTx(ctx context.Context, tx *sql.Tx, unitID, checkID string) (domain.FlowCheck, bool, error) {
	row := tx.QueryRowContext(ctx, `SELECT id,project_id,unit_id,request_id,kind,attempt,base_revision,head_revision,started_at,finished_at,outcome
		FROM flow_checks WHERE id=? AND unit_id=?`, checkID, unitID)
	c, err := scanFlowCheck(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.FlowCheck{}, false, nil
	}
	if err != nil {
		return domain.FlowCheck{}, false, err
	}
	return c, true, nil
}

func scanFlowCheck(row rowScanner) (domain.FlowCheck, error) {
	var c domain.FlowCheck
	var kind, outcome string
	var finishedAt sql.NullString
	err := row.Scan(
		&c.ID, &c.ProjectID, &c.UnitID, &c.RequestID,
		&kind, &c.Attempt, &c.BaseRevision, &c.HeadRevision,
		&c.StartedAt, &finishedAt, &outcome,
	)
	if err != nil {
		return domain.FlowCheck{}, err
	}
	c.Kind = domain.FlowCheckKind(kind)
	c.Outcome = domain.FlowCheckOutcome(outcome)
	c.FinishedAt = nullableStringPtr(finishedAt)
	return c, nil
}
