package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func migrateFlowV37(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 37 {
		if _, err := tx.ExecContext(ctx, flowSchema); err != nil {
			return fmt.Errorf("upgrade flow schema v37: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT project_id,timezone,created_at FROM flow_project_calendars LIMIT 0",
		"SELECT id,project_id,boundary,target_branch,arrived_at,committed_at,current_attempt_seq,current_request_id,outcome,delivery_source,delivered_at,delivered_recorded_at,delivered_request_id,delivered_revision,delivered_target_branch,delivered_target_revision,cancelled_at,cancelled_request_id,cancelled_reason,created_at,updated_at FROM flow_units LIMIT 0",
		"SELECT unit_id,attempt_seq,request_id,previous_request_id,linked_at FROM flow_attempts LIMIT 0",
		"SELECT id,project_id,unit_id,request_id,kind,attempt,base_revision,head_revision,started_at,finished_at,outcome FROM flow_checks LIMIT 0",
	}, "invalid flow v37 schema")
}

type preparedFlowLink struct {
	unitID         string
	projectID      string
	boundary       domain.FlowBoundary
	targetBranch   string
	timezone       string
	insertCalendar bool
	isContinuation bool
	attemptSeq     int
}

func (t *requestTx) prepareCreateRequestFlow(in RequestInput) (preparedFlowLink, error) {
	if t.skipFlow {
		return preparedFlowLink{}, nil
	}
	if in.FlowPreviousRequest != "" {
		return t.prepareContinueRequestFlow(in)
	}
	boundary := domain.FlowBoundaryLocalAcceptance
	targetBranch := ""
	if in.FlowTargetBranch != "" {
		if !domain.ValidDeliveryBranchName(in.FlowTargetBranch) {
			return preparedFlowLink{}, domain.Invalid("invalid flow_target_branch")
		}
		boundary = domain.FlowBoundaryTargetBranch
		targetBranch = in.FlowTargetBranch
	}
	tz, insertCal, err := resolveProjectFlowTimezoneTx(t.ctx, t.tx, in.ProjectID, in.FlowTimezone)
	if err != nil {
		return preparedFlowLink{}, err
	}
	return preparedFlowLink{
		unitID:         uuid.NewV4().String(),
		projectID:      in.ProjectID,
		boundary:       boundary,
		targetBranch:   targetBranch,
		timezone:       tz,
		insertCalendar: insertCal,
		attemptSeq:     1,
	}, nil
}

func (t *requestTx) prepareContinueRequestFlow(in RequestInput) (preparedFlowLink, error) {
	if in.FlowTargetBranch != "" || in.FlowTimezone != "" {
		return preparedFlowLink{}, domain.Invalid("flow_target_branch and flow_timezone cannot be set when continuing a previous request")
	}
	if !observerUUID(in.FlowPreviousRequest) {
		return preparedFlowLink{}, domain.Invalid("canonical flow_previous_request UUID required")
	}
	return preparedFlowLink{}, domain.Invalid("flow_previous_request continuation not yet enabled")
}

func resolveProjectFlowTimezoneTx(ctx context.Context, tx *sql.Tx, projectID, requestedTZ string) (string, bool, error) {
	if requestedTZ != "" && !domain.ValidFlowTimezone(requestedTZ) {
		return "", false, domain.Invalid("invalid flow_timezone")
	}
	var existing string
	err := tx.QueryRowContext(ctx, "SELECT timezone FROM flow_project_calendars WHERE project_id=?", projectID).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		tz := requestedTZ
		if tz == "" {
			tz = "UTC"
		}
		return tz, true, nil
	}
	if err != nil {
		return "", false, err
	}
	if requestedTZ != "" && requestedTZ != existing {
		return "", false, domain.Conflict("flow_timezone conflicts with project calendar timezone")
	}
	return existing, false, nil
}

func (t *requestTx) persistCreateRequestFlow(link preparedFlowLink, requestID string) error {
	if t.skipFlow || link.unitID == "" {
		return nil
	}
	if link.insertCalendar {
		if _, err := t.tx.ExecContext(t.ctx,
			"INSERT INTO flow_project_calendars(project_id,timezone,created_at) VALUES(?,?,?)",
			link.projectID, link.timezone, t.now,
		); err != nil {
			return err
		}
	}
	if !link.isContinuation {
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO flow_units(
			id,project_id,boundary,target_branch,arrived_at,committed_at,
			current_attempt_seq,current_request_id,outcome,delivery_source,
			created_at,updated_at
		) VALUES(?,?,?,?,?,NULL,1,?,'','',?,?)`,
			link.unitID, link.projectID, string(link.boundary), link.targetBranch,
			t.now, requestID, t.now, t.now,
		); err != nil {
			return err
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO flow_attempts(
			unit_id,attempt_seq,request_id,previous_request_id,linked_at
		) VALUES(?,1,?,NULL,?)`,
			link.unitID, requestID, t.now,
		); err != nil {
			return err
		}
		return nil
	}
	return nil
}

func (t *requestTx) recordFlowCommitment() error {
	if t.skipFlow {
		return nil
	}
	var unitID string
	err := t.tx.QueryRowContext(t.ctx, "SELECT unit_id FROM flow_attempts WHERE request_id=?", t.RequestID).Scan(&unitID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx,
		"UPDATE flow_units SET committed_at=?, updated_at=? WHERE id=? AND committed_at IS NULL",
		t.now, t.now, unitID,
	)
	return err
}

func (s *Store) FlowProjectCalendar(ctx context.Context, projectID string) (domain.FlowProjectCalendar, bool, error) {
	if !observerUUID(projectID) {
		return domain.FlowProjectCalendar{}, false, domain.Invalid("canonical project UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.FlowProjectCalendar{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var cal domain.FlowProjectCalendar
	err = tx.QueryRowContext(ctx,
		"SELECT project_id,timezone,created_at FROM flow_project_calendars WHERE project_id=?",
		projectID,
	).Scan(&cal.ProjectID, &cal.Timezone, &cal.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.FlowProjectCalendar{}, false, tx.Commit()
	}
	if err != nil {
		return domain.FlowProjectCalendar{}, false, err
	}
	return cal, true, tx.Commit()
}

func (s *Store) FlowUnit(ctx context.Context, unitID string) (domain.FlowUnit, bool, error) {
	if !observerUUID(unitID) {
		return domain.FlowUnit{}, false, domain.Invalid("canonical flow unit UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.FlowUnit{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	u, found, err := loadFlowUnitTx(ctx, tx, unitID)
	if err != nil || !found {
		return domain.FlowUnit{}, false, err
	}
	return u, true, tx.Commit()
}

func (s *Store) FlowUnitForRequest(ctx context.Context, requestID string) (domain.FlowUnit, bool, error) {
	if !observerUUID(requestID) {
		return domain.FlowUnit{}, false, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.FlowUnit{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var unitID string
	err = tx.QueryRowContext(ctx, "SELECT unit_id FROM flow_attempts WHERE request_id=?", requestID).Scan(&unitID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.FlowUnit{}, false, tx.Commit()
	}
	if err != nil {
		return domain.FlowUnit{}, false, err
	}
	u, found, err := loadFlowUnitTx(ctx, tx, unitID)
	if err != nil || !found {
		return domain.FlowUnit{}, false, err
	}
	return u, true, tx.Commit()
}

func loadFlowUnitTx(ctx context.Context, tx *sql.Tx, unitID string) (domain.FlowUnit, bool, error) {
	var u domain.FlowUnit
	var boundary, outcome, deliverySource string
	var committedAt, deliveredAt, deliveredRecordedAt, deliveredReqID, cancelledAt, cancelledReqID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT
		u.id, u.project_id, u.boundary, u.target_branch, coalesce(c.timezone,'UTC'),
		u.arrived_at, u.committed_at, u.current_attempt_seq, u.current_request_id,
		u.outcome, u.delivery_source, u.delivered_at, u.delivered_recorded_at, u.delivered_request_id,
		u.delivered_revision, u.delivered_target_branch, u.delivered_target_revision,
		u.cancelled_at, u.cancelled_request_id, u.cancelled_reason,
		u.created_at, u.updated_at
	FROM flow_units u
	LEFT JOIN flow_project_calendars c ON c.project_id = u.project_id
	WHERE u.id=?`, unitID).Scan(
		&u.ID, &u.ProjectID, &boundary, &u.TargetBranch, &u.Timezone,
		&u.ArrivedAt, &committedAt, &u.CurrentAttemptSeq, &u.CurrentRequestID,
		&outcome, &deliverySource, &deliveredAt, &deliveredRecordedAt, &deliveredReqID,
		&u.DeliveredRevision, &u.DeliveredTargetBranch, &u.DeliveredTargetRevision,
		&cancelledAt, &cancelledReqID, &u.CancelledReason,
		&u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.FlowUnit{}, false, nil
	}
	if err != nil {
		return domain.FlowUnit{}, false, err
	}
	u.Boundary = domain.FlowBoundary(boundary)
	u.Outcome = domain.FlowOutcome(outcome)
	u.DeliverySource = domain.FlowDeliverySource(deliverySource)
	u.CommittedAt = nullableStringPtr(committedAt)
	u.DeliveredAt = nullableStringPtr(deliveredAt)
	u.DeliveredRecordedAt = nullableStringPtr(deliveredRecordedAt)
	u.DeliveredRequestID = nullableStringPtr(deliveredReqID)
	u.CancelledAt = nullableStringPtr(cancelledAt)
	u.CancelledRequestID = nullableStringPtr(cancelledReqID)
	return u, true, nil
}

func nullableStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}
