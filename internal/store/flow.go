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

const flowCancelAccountingNote = "flow accounting cancelled only; request execution, blocks, and board state are unchanged"

type ConfirmFlowDeliveryInput struct {
	RequestID      string `json:"request_id"`
	Revision       string `json:"revision"`
	DeliveredAt    string `json:"delivered_at"`
	TargetBranch   string `json:"target_branch,omitempty"`
	TargetRevision string `json:"target_revision,omitempty"`
}

type CancelFlowUnitInput struct {
	RequestID string `json:"request_id"`
	Reason    string `json:"reason"`
}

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
	unitID            string
	projectID         string
	boundary          domain.FlowBoundary
	targetBranch      string
	timezone          string
	insertCalendar    bool
	isContinuation    bool
	attemptSeq        int
	previousRequestID string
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
	prevReq, err := loadWorkRequestTx(t.ctx, t.tx, in.FlowPreviousRequest)
	if err != nil {
		return preparedFlowLink{}, err
	}
	if prevReq.ProjectID != in.ProjectID {
		return preparedFlowLink{}, domain.Conflict("flow_previous_request belongs to a different project")
	}
	if !prevReq.HasSupportedProtocol() {
		return preparedFlowLink{}, domain.Conflict("unsupported request protocol version")
	}
	if !domain.IsRequestClosed(prevReq.State) {
		return preparedFlowLink{}, domain.Conflict("flow_previous_request must be terminal before creating a continuation attempt")
	}
	var unitID string
	err = t.tx.QueryRowContext(t.ctx, "SELECT unit_id FROM flow_attempts WHERE request_id=?", prevReq.ID).Scan(&unitID)
	if errors.Is(err, sql.ErrNoRows) {
		return preparedFlowLink{}, domain.Conflict("flow_previous_request is not linked to a flow unit")
	}
	if err != nil {
		return preparedFlowLink{}, err
	}
	unit, found, err := loadFlowUnitTx(t.ctx, t.tx, unitID)
	if err != nil {
		return preparedFlowLink{}, err
	}
	if !found || unit.ProjectID != in.ProjectID {
		return preparedFlowLink{}, domain.Conflict("flow unit mismatch for previous request")
	}
	if unit.Outcome != domain.FlowOutcomeOpen {
		return preparedFlowLink{}, domain.Conflict("flow unit already reached a terminal outcome")
	}
	if unit.CurrentRequestID != prevReq.ID {
		return preparedFlowLink{}, domain.Conflict("flow_previous_request is not the latest attempt of the flow unit")
	}
	return preparedFlowLink{
		unitID:            unit.ID,
		projectID:         unit.ProjectID,
		boundary:          unit.Boundary,
		targetBranch:      unit.TargetBranch,
		timezone:          unit.Timezone,
		isContinuation:    true,
		attemptSeq:        unit.CurrentAttemptSeq + 1,
		previousRequestID: prevReq.ID,
	}, nil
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
	res, err := t.tx.ExecContext(t.ctx, `UPDATE flow_units
		SET current_attempt_seq=?, current_request_id=?, updated_at=?
		WHERE id=? AND current_request_id=? AND outcome=''`,
		link.attemptSeq, requestID, t.now, link.unitID, link.previousRequestID,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return domain.Conflict("flow unit changed concurrently")
	}
	_, err = t.tx.ExecContext(t.ctx, `INSERT INTO flow_attempts(
		unit_id,attempt_seq,request_id,previous_request_id,linked_at
	) VALUES(?,?,?,?,?)`,
		link.unitID, link.attemptSeq, requestID, link.previousRequestID, t.now,
	)
	return err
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
		"UPDATE flow_units SET committed_at=?, updated_at=? WHERE id=? AND committed_at IS NULL AND outcome=''",
		t.now, t.now, unitID,
	)
	return err
}

func (t *requestTx) recordFlowLocalClose(revision string) error {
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
	unit, found, err := loadFlowUnitTx(t.ctx, t.tx, unitID)
	if err != nil || !found {
		return err
	}
	if unit.Outcome != domain.FlowOutcomeOpen || unit.CurrentRequestID != t.RequestID || unit.Boundary != domain.FlowBoundaryLocalAcceptance {
		return nil
	}
	_, err = t.tx.ExecContext(t.ctx, `UPDATE flow_units
		SET outcome='delivered', delivery_source='local_close',
			delivered_at=?, delivered_recorded_at=?, delivered_request_id=?,
			delivered_revision=?, updated_at=?
		WHERE id=? AND outcome='' AND current_request_id=?`,
		t.now, t.now, t.RequestID, revision, t.now, unit.ID, t.RequestID,
	)
	return err
}

type validatedConfirmFlow struct {
	requestID      string
	revision       string
	deliveredAt    time.Time
	deliveredAtStr string
	targetBranch   string
	targetRevision string
}

func validateConfirmFlowDeliveryInput(unitID, key string, in ConfirmFlowDeliveryInput) (validatedConfirmFlow, error) {
	if !observerUUID(unitID) || !observerUUID(key) || !observerUUID(in.RequestID) {
		return validatedConfirmFlow{}, domain.Invalid("canonical unit, request, and idempotency UUIDs required")
	}
	if !domain.ValidGitRevision(in.Revision) {
		return validatedConfirmFlow{}, domain.Invalid("canonical full Git revision required")
	}
	deliveredAt, err := parseRequiredRFC3339(in.DeliveredAt)
	if err != nil {
		return validatedConfirmFlow{}, domain.Invalid("valid RFC3339 delivered_at timestamp required")
	}
	if in.TargetBranch != "" && !domain.ValidDeliveryBranchName(in.TargetBranch) {
		return validatedConfirmFlow{}, domain.Invalid("invalid target_branch")
	}
	if in.TargetRevision != "" && !domain.ValidGitRevision(in.TargetRevision) {
		return validatedConfirmFlow{}, domain.Invalid("canonical full Git target_revision required")
	}
	return validatedConfirmFlow{
		requestID:      in.RequestID,
		revision:       in.Revision,
		deliveredAt:    deliveredAt,
		deliveredAtStr: deliveredAt.UTC().Format(time.RFC3339Nano),
		targetBranch:   in.TargetBranch,
		targetRevision: in.TargetRevision,
	}, nil
}

// ConfirmFlowDelivery records an explicit owner attestation that a flow unit
// reached its delivery boundary. It never invokes Git or network checks.
func (s *Store) ConfirmFlowDelivery(ctx context.Context, unitID, key string, in ConfirmFlowDeliveryInput) (Result, error) {
	v, err := validateConfirmFlowDeliveryInput(unitID, key, in)
	if err != nil {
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
		Path:   "/v1/flow/" + unitID + "/confirm",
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
	source, err := validateFlowConfirmAgainstStateTx(ctx, tx, unit, v, s.acpNow().UTC())
	if err != nil {
		return Result{}, err
	}

	if unit.Outcome == domain.FlowOutcomeDelivered {
		if !flowDeliveryMatches(unit, v, source) {
			return Result{}, domain.Conflict("flow unit already delivered with different facts")
		}
		return commitFlowJSONReceiptTx(ctx, tx, m, http.StatusOK, unit)
	}
	if unit.Outcome != domain.FlowOutcomeOpen {
		return Result{}, domain.Conflict("flow unit already cancelled")
	}

	nowStr := s.acpNow().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE flow_units
		SET outcome='delivered', delivery_source=?,
			delivered_at=?, delivered_recorded_at=?, delivered_request_id=?,
			delivered_revision=?, delivered_target_branch=?, delivered_target_revision=?,
			updated_at=?
		WHERE id=? AND outcome='' AND current_request_id=?`,
		string(source), v.deliveredAtStr, nowStr, v.requestID,
		v.revision, v.targetBranch, v.targetRevision,
		nowStr, unit.ID, v.requestID,
	)
	if err != nil {
		return Result{}, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return Result{}, err
	}
	if rows != 1 {
		return Result{}, domain.Conflict("flow unit changed concurrently")
	}
	updated, found, err := loadFlowUnitTx(ctx, tx, unit.ID)
	if err != nil || !found {
		return Result{}, err
	}
	return commitFlowJSONReceiptTx(ctx, tx, m, http.StatusOK, updated)
}

func validateFlowConfirmAgainstStateTx(ctx context.Context, tx *sql.Tx, unit domain.FlowUnit, v validatedConfirmFlow, now time.Time) (domain.FlowDeliverySource, error) {
	if unit.CurrentRequestID != v.requestID {
		return "", domain.Conflict("confirm must reference the latest attempt request of the flow unit")
	}
	if err := validateFlowConfirmBoundary(unit, v); err != nil {
		return "", err
	}
	req, startedAt, err := loadWorkRequestWithStartedAtTx(ctx, tx, v.requestID)
	if err != nil {
		return "", err
	}
	if req.ProjectID != unit.ProjectID {
		return "", domain.Conflict("request belongs to a different project")
	}
	if !req.HasSupportedProtocol() {
		return "", domain.Conflict("unsupported request protocol version")
	}
	source, minTime, err := resolveConfirmDeliverySource(unit, req, v)
	if err != nil {
		return "", err
	}
	if err := validateConfirmTimestamps(unit, startedAt, minTime, v.deliveredAt, now); err != nil {
		return "", err
	}
	return source, nil
}

func validateFlowConfirmBoundary(unit domain.FlowUnit, v validatedConfirmFlow) error {
	switch unit.Boundary {
	case domain.FlowBoundaryTargetBranch:
		if v.targetBranch == "" || v.targetRevision == "" {
			return domain.Invalid("target_branch and target_revision required for target_branch boundary")
		}
		if v.targetBranch != unit.TargetBranch {
			return domain.Conflict("target_branch does not match flow unit target branch")
		}
	case domain.FlowBoundaryLocalAcceptance:
		if v.targetBranch != "" || v.targetRevision != "" {
			return domain.Conflict("target_branch and target_revision are not allowed for local_acceptance boundary")
		}
	default:
		return domain.Conflict("unsupported flow unit boundary")
	}
	return nil
}

func matchesTaskResultFlowRevision(cards []domain.VerifiedCard, v validatedConfirmFlow) bool {
	hasGitCard := false
	for _, c := range cards {
		if c.Revision == "" {
			continue
		}
		hasGitCard = true
		if c.Revision == v.revision {
			return true
		}
	}
	return !hasGitCard && v.targetRevision != "" && v.revision == v.targetRevision
}

func resolveConfirmDeliverySource(unit domain.FlowUnit, req domain.Request, v validatedConfirmFlow) (domain.FlowDeliverySource, *time.Time, error) {
	switch req.State {
	case "done":
		if unit.Boundary == domain.FlowBoundaryLocalAcceptance {
			return "", nil, domain.Conflict("local_acceptance unit is delivered automatically on close")
		}
		if req.Result == nil {
			return "", nil, domain.Conflict("revision must match the accepted request result revision")
		}
		if req.Result.Revision != "" {
			if req.Result.Revision != v.revision {
				return "", nil, domain.Conflict("revision must match the accepted request result revision")
			}
		} else if !req.UsesTaskResult() || !matchesTaskResultFlowRevision(req.Result.Cards, v) {
			return "", nil, domain.Conflict("revision must match an accepted card result revision")
		}
		acceptedAt, err := parseRequiredRFC3339(req.Result.CreatedAt)
		if err != nil {
			return "", nil, err
		}
		return domain.FlowDeliverySourceOwnerConfirmDone, &acceptedAt, nil
	case domain.RequestClosedExternal:
		if req.ExternalClosure == nil || req.ExternalClosure.Revision != v.revision {
			return "", nil, domain.Conflict("revision must match the confirmed external closure revision")
		}
		return domain.FlowDeliverySourceOwnerConfirmExternal, nil, nil
	default:
		return "", nil, domain.Conflict("request must be done or closed_external before confirming delivery")
	}
}

func validateConfirmTimestamps(unit domain.FlowUnit, attemptStartedAt *time.Time, minAcceptedAt *time.Time, deliveredAt, now time.Time) error {
	if deliveredAt.After(now) {
		return domain.Invalid("delivered_at cannot be in the future")
	}
	if unit.CommittedAt == nil {
		return domain.Conflict("flow unit has not reached commitment")
	}
	committedAt, err := parseRequiredRFC3339(*unit.CommittedAt)
	if err != nil {
		return err
	}
	if deliveredAt.Before(committedAt) {
		return domain.Conflict("delivered_at cannot precede commitment")
	}
	if attemptStartedAt != nil && deliveredAt.Before(*attemptStartedAt) {
		return domain.Conflict("delivered_at cannot precede attempt start")
	}
	if minAcceptedAt != nil && deliveredAt.Before(*minAcceptedAt) {
		return domain.Conflict("delivered_at cannot precede request acceptance")
	}
	return nil
}

func flowDeliveryMatches(unit domain.FlowUnit, v validatedConfirmFlow, source domain.FlowDeliverySource) bool {
	if unit.DeliveredRequestID == nil || *unit.DeliveredRequestID != v.requestID || unit.DeliveredAt == nil {
		return false
	}
	existingAt, err := parseRequiredRFC3339(*unit.DeliveredAt)
	if err != nil || !existingAt.Equal(v.deliveredAt) {
		return false
	}
	return unit.DeliverySource == source &&
		unit.DeliveredRevision == v.revision &&
		unit.DeliveredTargetBranch == v.targetBranch &&
		unit.DeliveredTargetRevision == v.targetRevision
}

// CancelFlowUnit cancels flow accounting for a unit without mutating request
// lifecycle, blocks, or scheduling.
func (s *Store) CancelFlowUnit(ctx context.Context, unitID, key string, in CancelFlowUnitInput) (Result, error) {
	in.Reason = strings.TrimSpace(in.Reason)
	if !observerUUID(unitID) || !observerUUID(key) || !observerUUID(in.RequestID) {
		return Result{}, domain.Invalid("canonical unit, request, and idempotency UUIDs required")
	}
	if !validResultText(in.Reason, 8192, true) {
		return Result{}, domain.Invalid("nonempty reason required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := Mutation{
		Key:    key,
		Method: http.MethodPost,
		Path:   "/v1/flow/" + unitID + "/cancel",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	unit, req, err := loadCancelFlowTargetTx(ctx, tx, unitID, in.RequestID)
	if err != nil {
		return Result{}, err
	}
	if unit.Outcome == domain.FlowOutcomeDelivered {
		return Result{}, domain.Conflict("flow unit already delivered")
	}
	if unit.Outcome == domain.FlowOutcomeCancelled {
		if unit.CancelledRequestID == nil || *unit.CancelledRequestID != in.RequestID || unit.CancelledReason != in.Reason {
			return Result{}, domain.Conflict("flow unit already cancelled with different facts")
		}
		return commitFlowJSONReceiptTx(ctx, tx, m, http.StatusOK, buildFlowCancelResult(unit, req))
	}
	updated, err := persistFlowCancelTx(ctx, tx, unit.ID, in.RequestID, in.Reason, s.acpNow().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return Result{}, err
	}
	return commitFlowJSONReceiptTx(ctx, tx, m, http.StatusOK, buildFlowCancelResult(updated, req))
}

func loadCancelFlowTargetTx(ctx context.Context, tx *sql.Tx, unitID, requestID string) (domain.FlowUnit, domain.Request, error) {
	unit, found, err := loadFlowUnitTx(ctx, tx, unitID)
	if err != nil {
		return domain.FlowUnit{}, domain.Request{}, err
	}
	if !found {
		return domain.FlowUnit{}, domain.Request{}, &domain.Error{Code: "not_found", Message: "flow unit not found"}
	}
	if err := writableProjectTx(ctx, tx, unit.ProjectID); err != nil {
		return domain.FlowUnit{}, domain.Request{}, err
	}
	if unit.CurrentRequestID != requestID {
		return domain.FlowUnit{}, domain.Request{}, domain.Conflict("cancel must reference the latest attempt request of the flow unit")
	}
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return domain.FlowUnit{}, domain.Request{}, err
	}
	if !req.HasSupportedProtocol() {
		return domain.FlowUnit{}, domain.Request{}, domain.Conflict("unsupported request protocol version")
	}
	return unit, req, nil
}

func persistFlowCancelTx(ctx context.Context, tx *sql.Tx, unitID, requestID, reason, nowStr string) (domain.FlowUnit, error) {
	res, err := tx.ExecContext(ctx, `UPDATE flow_units
		SET outcome='cancelled', cancelled_at=?, cancelled_request_id=?, cancelled_reason=?, updated_at=?
		WHERE id=? AND outcome='' AND current_request_id=?`,
		nowStr, requestID, reason, nowStr, unitID, requestID,
	)
	if err != nil {
		return domain.FlowUnit{}, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return domain.FlowUnit{}, err
	}
	if rows != 1 {
		return domain.FlowUnit{}, domain.Conflict("flow unit changed concurrently")
	}
	updated, found, err := loadFlowUnitTx(ctx, tx, unitID)
	if err != nil || !found {
		return domain.FlowUnit{}, err
	}
	return updated, nil
}

func buildFlowCancelResult(unit domain.FlowUnit, req domain.Request) domain.FlowCancelResult {
	return domain.FlowCancelResult{
		Unit:               unit,
		RequestStillOpen:   !domain.IsRequestClosed(req.State),
		RequestState:       req.State,
		AccountingOnlyNote: flowCancelAccountingNote,
	}
}

func writableProjectTx(ctx context.Context, tx *sql.Tx, projectID string) error {
	var archived bool
	err := tx.QueryRowContext(ctx, "SELECT archived FROM projects WHERE id=?", projectID).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err == nil && archived {
		return domain.Conflict("project is archived")
	}
	return err
}

func loadWorkRequestWithStartedAtTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.Request, *time.Time, error) {
	var raw []byte
	var startedAt sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT record, started_at FROM work_requests WHERE id=?", requestID).Scan(&raw, &startedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Request{}, nil, &domain.Error{Code: "not_found", Message: "request resource not found"}
	}
	if err != nil {
		return domain.Request{}, nil, err
	}
	var req domain.Request
	if err := json.Unmarshal(raw, &req); err != nil {
		return domain.Request{}, nil, err
	}
	if !startedAt.Valid || startedAt.String == "" {
		return req, nil, nil
	}
	ts, err := parseRequiredRFC3339(startedAt.String)
	if err != nil {
		return domain.Request{}, nil, err
	}
	return req, &ts, nil
}

func commitFlowJSONReceiptTx(ctx context.Context, tx *sql.Tx, m Mutation, status int, value any) (Result, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: status, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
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

func (s *Store) FlowAttempts(ctx context.Context, unitID string) ([]domain.FlowAttempt, error) {
	if !observerUUID(unitID) {
		return nil, domain.Invalid("canonical flow unit UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT unit_id,attempt_seq,request_id,previous_request_id,linked_at
		FROM flow_attempts WHERE unit_id=? ORDER BY attempt_seq ASC`, unitID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	attempts := []domain.FlowAttempt{}
	for rows.Next() {
		var a domain.FlowAttempt
		var prev sql.NullString
		if err := rows.Scan(&a.UnitID, &a.AttemptSeq, &a.RequestID, &prev, &a.LinkedAt); err != nil {
			return nil, err
		}
		a.PreviousRequestID = nullableStringPtr(prev)
		attempts = append(attempts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return attempts, tx.Commit()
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
