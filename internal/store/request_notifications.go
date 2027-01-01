package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	notificationMethod = "ACP_NOTIFY"
)

// PutNotificationBindingInput binds or updates an explicit notify-only external client target.
type PutNotificationBindingInput struct {
	Client          string `json:"client"`
	SessionID       string `json:"session_id"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

// NotificationQuery filters durable request notifications after a sequence cursor.
type NotificationQuery struct {
	RequestID  string
	ProjectID  string
	BindingID  string
	State      string
	Kind       string
	ActiveOnly bool
	After      int64
	Limit      int
}

// NotificationPage is a bounded, chronologically ordered slice of notifications.
type NotificationPage struct {
	InstanceID    string                       `json:"instance_id"`
	Notifications []domain.RequestNotification `json:"notifications"`
	NextAfter     int64                        `json:"next_after"`
	HasMore       bool                         `json:"has_more"`
}

// ClaimNotificationInput atomically claims a pending notification for one attempt.
type ClaimNotificationInput struct {
	ExpectedVersion int64  `json:"expected_version"`
	BindingID       string `json:"binding_id"`
	SessionID       string `json:"session_id"`
	ReceiverID      string `json:"receiver_id,omitempty"`
}

// RecordNotificationAttemptInput records the outcome of an active delivering attempt.
type RecordNotificationAttemptInput struct {
	Outcome       string `json:"outcome"`
	FailureReason string `json:"failure_reason,omitempty"`
	UnknownReason string `json:"unknown_reason,omitempty"`
}

// ConfirmNotificationInput explicitly confirms display/acknowledgment of a queued notification.
type ConfirmNotificationInput struct {
	ExpectedVersion int64 `json:"expected_version"`
}

// ResolveNotificationInput resolves a stuck delivering or unknown notification explicitly.
type ResolveNotificationInput struct {
	Action          string `json:"action"`
	ExpectedVersion int64  `json:"expected_version"`
}

type notificationCandidate struct {
	Kind        string
	SourceID    string
	DecisionID  string
	BlockSource string
	Participant string
	ReviewID    string
	ReviewState string
	Revision    string
	EventID     string
}

var requestNotificationSchemaQueries = []string{
	"SELECT id,request_id,project_id,client,session_id,delivery_mode,status,version,created_at,updated_at,revoked_at FROM request_notification_bindings LIMIT 0",
	"SELECT seq,id,request_id,project_id,binding_id,binding_version,client,session_id,delivery_mode,kind,source_id,state,version,attempt_count,active_attempt_id,decision_id,block_source,participant,review_id,review_state,revision,event_id,last_failure_reason,unknown_reason,confirmed_by,resolution,superseded_reason,replacement_notification_id,created_at,updated_at,last_attempt_at,queued_at,confirmed_at,superseded_at,dismissed_at,resolved_at FROM request_notifications LIMIT 0",
	"SELECT id,notification_id,binding_id,session_id,attempt_number,receiver_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at FROM request_notification_attempts LIMIT 0",
}

func migrateRequestNotifications(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 15 {
		if _, err := tx.ExecContext(ctx, requestNotificationsSchema); err != nil {
			return fmt.Errorf("upgrade request notifications schema: %w", err)
		}
	} else if version == 15 {
		if err := requireSchemaQueries(ctx, tx, requestNotificationSchemaQueries, "invalid request notifications schema"); err != nil {
			return err
		}
		if err := upgradeRequestNotificationsV15ToV16(ctx, tx); err != nil {
			return fmt.Errorf("upgrade request notifications schema v16: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, requestNotificationSchemaQueries, "invalid request notifications schema")
}

func upgradeRequestNotificationsV15ToV16(ctx context.Context, tx *sql.Tx) error {
	var targetSeq int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM request_notifications").Scan(&targetSeq); err != nil {
		return err
	}
	var seqTableExists int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sqlite_sequence'").Scan(&seqTableExists); err != nil {
		return err
	}
	if seqTableExists != 0 {
		var seqVal int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='request_notifications'),0)").Scan(&seqVal); err != nil {
			return err
		}
		if seqVal > targetSeq {
			targetSeq = seqVal
		}
	}
	const rebuildPrep = `
ALTER TABLE request_notification_attempts RENAME TO request_notification_attempts_v15;
ALTER TABLE request_notifications RENAME TO request_notifications_v15;
ALTER TABLE request_notification_bindings RENAME TO request_notification_bindings_v15;
DROP INDEX IF EXISTS request_notification_bindings_one_active;
DROP INDEX IF EXISTS request_notification_bindings_request_ver;
DROP INDEX IF EXISTS request_notifications_dedupe_live;
DROP INDEX IF EXISTS request_notifications_request_seq;
DROP INDEX IF EXISTS request_notifications_project_seq;
DROP INDEX IF EXISTS request_notifications_decision;
DROP INDEX IF EXISTS request_notifications_binding_state;
DROP INDEX IF EXISTS request_notifications_one_session_reservation;
DROP INDEX IF EXISTS request_notification_attempts_one_delivering;
DROP INDEX IF EXISTS request_notification_attempts_notification;
`
	if _, err := tx.ExecContext(ctx, rebuildPrep); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, requestNotificationsSchema); err != nil {
		return err
	}
	const copyRows = `
INSERT INTO request_notification_bindings(
 id,request_id,project_id,client,session_id,delivery_mode,status,version,created_at,updated_at,revoked_at
) SELECT id,request_id,project_id,client,session_id,delivery_mode,status,version,created_at,updated_at,revoked_at
FROM request_notification_bindings_v15;

INSERT INTO request_notifications(
 seq,id,request_id,project_id,binding_id,binding_version,client,session_id,delivery_mode,
 kind,source_id,state,version,attempt_count,active_attempt_id,
 decision_id,block_source,participant,review_id,review_state,revision,event_id,
 last_failure_reason,unknown_reason,confirmed_by,resolution,superseded_reason,replacement_notification_id,
 created_at,updated_at,last_attempt_at,queued_at,confirmed_at,superseded_at,dismissed_at,resolved_at
) SELECT seq,id,request_id,project_id,binding_id,binding_version,client,session_id,delivery_mode,
 kind,source_id,state,version,attempt_count,active_attempt_id,
 decision_id,block_source,participant,review_id,review_state,revision,event_id,
 last_failure_reason,unknown_reason,confirmed_by,resolution,superseded_reason,replacement_notification_id,
 created_at,updated_at,last_attempt_at,queued_at,confirmed_at,superseded_at,dismissed_at,resolved_at
FROM request_notifications_v15;

INSERT INTO request_notification_attempts(
 id,notification_id,binding_id,session_id,attempt_number,receiver_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
) SELECT id,notification_id,binding_id,session_id,attempt_number,receiver_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
FROM request_notification_attempts_v15;
`
	if _, err := tx.ExecContext(ctx, copyRows); err != nil {
		return err
	}
	if targetSeq > 0 {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_sequence WHERE name='request_notifications'"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO sqlite_sequence(name,seq) VALUES('request_notifications',?)", targetSeq); err != nil {
			return err
		}
	}
	const dropTemp = `
DROP TABLE request_notification_attempts_v15;
DROP TABLE request_notifications_v15;
DROP TABLE request_notification_bindings_v15;
`
	if _, err := tx.ExecContext(ctx, dropTemp); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	hasViolation := rows.Next()
	if err := rows.Close(); err != nil {
		return err
	}
	if hasViolation {
		return errors.New("foreign key check failed after v16 upgrade")
	}
	return nil
}

func notificationMutation(action, key string, scope any) Mutation {
	return Mutation{
		Key:    key,
		Method: notificationMethod,
		Path:   action,
		Hash:   observerHash(scope),
	}
}

func nullStringPtr(v sql.NullString) *string {
	if !v.Valid || v.String == "" {
		return nil
	}
	s := v.String
	return &s
}

func scanNotificationBinding(row rowScanner) (domain.NotificationBinding, bool, error) {
	var b domain.NotificationBinding
	var revokedAt sql.NullString
	err := row.Scan(
		&b.ID, &b.RequestID, &b.ProjectID, &b.Client, &b.SessionID,
		&b.DeliveryMode, &b.Status, &b.Version, &b.CreatedAt, &b.UpdatedAt, &revokedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NotificationBinding{}, false, nil
	}
	if err != nil {
		return domain.NotificationBinding{}, false, err
	}
	b.RevokedAt = nullStringPtr(revokedAt)
	return b, true, nil
}

const notificationBindingCols = `id,request_id,project_id,client,session_id,delivery_mode,status,version,created_at,updated_at,revoked_at`

func loadLatestBindingTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.NotificationBinding, bool, error) {
	return scanNotificationBinding(tx.QueryRowContext(ctx,
		"SELECT "+notificationBindingCols+" FROM request_notification_bindings WHERE request_id=? ORDER BY version DESC LIMIT 1",
		requestID))
}

func loadActiveBindingTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.NotificationBinding, bool, error) {
	return scanNotificationBinding(tx.QueryRowContext(ctx,
		"SELECT "+notificationBindingCols+" FROM request_notification_bindings WHERE request_id=? AND status='active' LIMIT 1",
		requestID))
}

func loadBindingByIDTx(ctx context.Context, tx *sql.Tx, bindingID string) (domain.NotificationBinding, bool, error) {
	return scanNotificationBinding(tx.QueryRowContext(ctx,
		"SELECT "+notificationBindingCols+" FROM request_notification_bindings WHERE id=?",
		bindingID))
}

const requestNotificationCols = `n.seq,n.id,n.request_id,n.project_id,n.binding_id,n.binding_version,
 n.client,n.session_id,n.delivery_mode,n.kind,n.source_id,n.state,n.version,n.attempt_count,n.active_attempt_id,
 n.decision_id,n.block_source,n.participant,n.review_id,n.review_state,n.revision,n.event_id,
 n.last_failure_reason,n.unknown_reason,n.confirmed_by,n.resolution,n.superseded_reason,n.replacement_notification_id,
 n.created_at,n.updated_at,n.last_attempt_at,n.queued_at,n.confirmed_at,n.superseded_at,n.dismissed_at,n.resolved_at`

func scanRequestNotification(row rowScanner) (domain.RequestNotification, error) {
	var n domain.RequestNotification
	var lastAttemptAt, queuedAt, confirmedAt, supersededAt, dismissedAt, resolvedAt sql.NullString
	err := row.Scan(
		&n.Seq, &n.ID, &n.RequestID, &n.ProjectID, &n.BindingID, &n.BindingVersion,
		&n.Client, &n.SessionID, &n.DeliveryMode, &n.Kind, &n.SourceID, &n.State, &n.Version, &n.AttemptCount, &n.ActiveAttemptID,
		&n.DecisionID, &n.BlockSource, &n.Participant, &n.ReviewID, &n.ReviewState, &n.Revision, &n.EventID,
		&n.LastFailureReason, &n.UnknownReason, &n.ConfirmedBy, &n.Resolution, &n.SupersededReason, &n.ReplacementNotificationID,
		&n.CreatedAt, &n.UpdatedAt, &lastAttemptAt, &queuedAt, &confirmedAt, &supersededAt, &dismissedAt, &resolvedAt,
	)
	if err != nil {
		return n, err
	}
	n.LastAttemptAt = nullStringPtr(lastAttemptAt)
	n.QueuedAt = nullStringPtr(queuedAt)
	n.ConfirmedAt = nullStringPtr(confirmedAt)
	n.SupersededAt = nullStringPtr(supersededAt)
	n.DismissedAt = nullStringPtr(dismissedAt)
	n.ResolvedAt = nullStringPtr(resolvedAt)
	return n, nil
}

func loadNotificationByIDTx(ctx context.Context, tx *sql.Tx, notificationID string) (domain.RequestNotification, error) {
	n, err := scanRequestNotification(tx.QueryRowContext(ctx,
		"SELECT "+requestNotificationCols+" FROM request_notifications n WHERE n.id=?",
		notificationID))
	if errors.Is(err, sql.ErrNoRows) {
		return n, &domain.Error{Code: "not_found", Message: "notification not found"}
	}
	return n, err
}

func scanNotificationAttempt(row rowScanner) (domain.NotificationAttempt, error) {
	var a domain.NotificationAttempt
	var finishedAt, resolvedAt sql.NullString
	err := row.Scan(
		&a.ID, &a.NotificationID, &a.BindingID, &a.SessionID, &a.AttemptNumber,
		&a.ReceiverID, &a.State, &a.FailureReason, &a.UnknownReason, &a.StartedAt, &finishedAt,
		&a.Resolution, &resolvedAt,
	)
	if err != nil {
		return a, err
	}
	a.FinishedAt = nullStringPtr(finishedAt)
	a.ResolvedAt = nullStringPtr(resolvedAt)
	return a, nil
}

func loadAttemptByIDTx(ctx context.Context, tx *sql.Tx, notificationID, attemptID string) (domain.NotificationAttempt, error) {
	a, err := scanNotificationAttempt(tx.QueryRowContext(ctx,
		`SELECT id,notification_id,binding_id,session_id,attempt_number,receiver_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM request_notification_attempts WHERE notification_id=? AND id=?`,
		notificationID, attemptID))
	if errors.Is(err, sql.ErrNoRows) {
		return a, &domain.Error{Code: "not_found", Message: "notification attempt not found"}
	}
	return a, err
}

const (
	defaultNotificationAttemptsLimit = 100
	maxNotificationAttemptsLimit     = 500
)

// NotificationDetailQuery configures bounded chronological attempt pagination on
// notification detail reads. Set HasAttemptsLimit=true and AttemptsLimit=0 to
// omit attempt rows and check only notification state and HasMoreAttempts.
type NotificationDetailQuery struct {
	AttemptsAfter    int
	AttemptsLimit    int
	HasAttemptsLimit bool
}

func normalizeNotificationDetailQuery(q NotificationDetailQuery) (int, int, error) {
	if q.AttemptsAfter < 0 {
		return 0, 0, domain.Invalid("non-negative attempts_after required")
	}
	limit := q.AttemptsLimit
	if !q.HasAttemptsLimit && limit == 0 {
		limit = defaultNotificationAttemptsLimit
	}
	if limit < 0 || limit > maxNotificationAttemptsLimit {
		return 0, 0, domain.Invalid("attempts_limit must be between 0 and 500")
	}
	return q.AttemptsAfter, limit, nil
}

func loadAttemptsPageForNotificationTx(ctx context.Context, tx *sql.Tx, notificationID string, after, limit int) ([]domain.NotificationAttempt, int, bool, error) {
	out := []domain.NotificationAttempt{}
	if limit == 0 {
		var exists int
		err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM request_notification_attempts WHERE notification_id=? AND attempt_number>?)`,
			notificationID, after).Scan(&exists)
		if err != nil {
			return nil, 0, false, err
		}
		return out, after, exists != 0, nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id,notification_id,binding_id,session_id,attempt_number,receiver_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM request_notification_attempts WHERE notification_id=? AND attempt_number>? ORDER BY attempt_number LIMIT ?`,
		notificationID, after, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rows.Close() }()
	hasMore := false
	for rows.Next() {
		if len(out) == limit {
			hasMore = true
			break
		}
		a, err := scanNotificationAttempt(rows)
		if err != nil {
			return nil, 0, false, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	nextAfter := after
	if len(out) > 0 {
		nextAfter = out[len(out)-1].AttemptNumber
	}
	return out, nextAfter, hasMore, nil
}

func loadWorkRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.Request, error) {
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		var de *domain.Error
		if errors.As(err, &de) && de.Code == "not_found" {
			return req, &domain.Error{Code: "not_found", Message: "request not found"}
		}
	}
	return req, err
}

func validatePutNotificationBinding(requestID, key string, in *PutNotificationBindingInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(requestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if !domain.ValidNotificationClient(in.Client) {
		return domain.Invalid("unsupported notification client")
	}
	canonicalSessionID, ok := domain.NormalizeNotificationSessionID(in.SessionID)
	if !ok {
		return domain.Invalid("canonical session UUID required")
	}
	in.SessionID = canonicalSessionID
	if in.ExpectedVersion != nil && *in.ExpectedVersion < 0 {
		return domain.Invalid("non-negative expected_version required")
	}
	return nil
}

func checkBindingPutVersion(hasLatest bool, latest domain.NotificationBinding, expected *int64) error {
	if expected == nil {
		return nil
	}
	if !hasLatest {
		if *expected != 0 {
			return domain.Conflict("version conflict")
		}
		return nil
	}
	if *expected != latest.Version {
		return &domain.Error{Code: "conflict", Message: "version conflict", CurrentVersion: latest.Version}
	}
	return nil
}

func insertNotificationBindingTx(ctx context.Context, tx *sql.Tx, req domain.Request, in PutNotificationBindingInput, version int64, now string) (domain.NotificationBinding, error) {
	b := domain.NotificationBinding{
		ID:           uuid.NewV4().String(),
		RequestID:    req.ID,
		ProjectID:    req.ProjectID,
		Client:       in.Client,
		SessionID:    in.SessionID,
		DeliveryMode: domain.NotificationModeNotifyOnly,
		Status:       domain.NotificationBindingActive,
		Version:      version,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO request_notification_bindings(
 id,request_id,project_id,client,session_id,delivery_mode,status,version,created_at,updated_at,revoked_at
) VALUES(?,?,?,?,?,?,?,?,?,?,NULL)`,
		b.ID, b.RequestID, b.ProjectID, b.Client, b.SessionID, b.DeliveryMode, b.Status, b.Version, b.CreatedAt, b.UpdatedAt)
	return b, err
}

func replaceBindingTargetTx(ctx context.Context, tx *sql.Tx, req domain.Request, latest domain.NotificationBinding, in PutNotificationBindingInput, now string) (domain.NotificationBinding, error) {
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_notification_bindings SET status='revoked', revoked_at=?, updated_at=? WHERE id=? AND status='active'",
		now, now, latest.ID); err != nil {
		return domain.NotificationBinding{}, err
	}
	// Never redirect in-flight, unknown, queued, confirmed, or dismissed notifications;
	// only pending rows on the superseded binding become superseded.
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications
 SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE binding_id=? AND state='pending'`,
		now, domain.NotificationSupersededBindingChanged, now, latest.ID); err != nil {
		return domain.NotificationBinding{}, err
	}
	return insertNotificationBindingTx(ctx, tx, req, in, latest.Version+1, now)
}

// PutNotificationBinding creates or updates an explicit notify-only binding from
// requestID to an external client session UUID and atomically materializes currently
// open items without duplicates. Late binding materializes request_completed
// for requests in done and creates no notification for requests in closed_external.
func (s *Store) PutNotificationBinding(ctx context.Context, requestID, key string, in PutNotificationBindingInput) (Result, error) {
	if err := validatePutNotificationBinding(requestID, key, &in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := notificationMutation("put_binding", key, struct {
		RequestID string
		Input     PutNotificationBindingInput
	}{requestID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	t := requestTx{ctx: ctx, tx: tx}
	if err := t.writableProject(req.ProjectID); err != nil {
		return Result{}, err
	}
	latest, hasLatest, err := loadLatestBindingTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	if err := checkBindingPutVersion(hasLatest, latest, in.ExpectedVersion); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	binding, err := applyNotificationBindingPutTx(ctx, tx, req, latest, hasLatest, in, now)
	if err != nil {
		return Result{}, err
	}
	if err := materializeLateBindingTx(ctx, tx, req, binding, now); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, binding)
}

func applyNotificationBindingPutTx(ctx context.Context, tx *sql.Tx, req domain.Request, latest domain.NotificationBinding, hasLatest bool, in PutNotificationBindingInput, now string) (domain.NotificationBinding, error) {
	if hasLatest && latest.Status == domain.NotificationBindingActive {
		if latest.Client == in.Client && latest.SessionID == in.SessionID {
			return latest, nil
		}
		if in.ExpectedVersion == nil {
			return domain.NotificationBinding{}, &domain.Error{
				Code:           "conflict",
				Message:        "active binding exists for another target; provide expected_version or delete first",
				CurrentVersion: latest.Version,
			}
		}
		return replaceBindingTargetTx(ctx, tx, req, latest, in, now)
	}
	nextVersion := int64(1)
	if hasLatest {
		nextVersion = latest.Version + 1
	}
	return insertNotificationBindingTx(ctx, tx, req, in, nextVersion, now)
}

// GetNotificationBinding returns the latest binding (active or revoked) for requestID.
func (s *Store) GetNotificationBinding(ctx context.Context, requestID string) (domain.NotificationBinding, error) {
	if !observerUUID(requestID) {
		return domain.NotificationBinding{}, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.NotificationBinding{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := loadWorkRequestTx(ctx, tx, requestID); err != nil {
		return domain.NotificationBinding{}, err
	}
	b, found, err := loadLatestBindingTx(ctx, tx, requestID)
	if err != nil {
		return domain.NotificationBinding{}, err
	}
	if !found {
		return domain.NotificationBinding{}, &domain.Error{Code: "not_found", Message: "notification binding not found"}
	}
	return b, nil
}

// DeleteNotificationBinding revokes the active notification binding for requestID
// and supersedes unstarted pending notifications while preserving attempt/unknown state.
func (s *Store) DeleteNotificationBinding(ctx context.Context, requestID, key string, expectedVersion *int64) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(requestID) {
		return Result{}, domain.Invalid("canonical request UUID required")
	}
	if expectedVersion != nil && *expectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := notificationMutation("delete_binding", key, struct {
		RequestID       string
		ExpectedVersion *int64
	}{requestID, expectedVersion})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if _, err := loadWorkRequestTx(ctx, tx, requestID); err != nil {
		return Result{}, err
	}
	latest, found, err := loadLatestBindingTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, &domain.Error{Code: "not_found", Message: "notification binding not found"}
	}
	if expectedVersion != nil && *expectedVersion != latest.Version {
		return Result{}, &domain.Error{Code: "conflict", Message: "version conflict", CurrentVersion: latest.Version}
	}
	if latest.Status != domain.NotificationBindingActive {
		return Result{}, domain.Conflict("notification binding already revoked")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	latest.Status = domain.NotificationBindingRevoked
	latest.Version++
	latest.UpdatedAt = now
	latest.RevokedAt = &now
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_notification_bindings SET status=?, version=?, updated_at=?, revoked_at=? WHERE id=? AND status='active'",
		latest.Status, latest.Version, latest.UpdatedAt, now, latest.ID); err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications
 SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE binding_id=? AND state='pending'`,
		now, domain.NotificationSupersededBindingRevoked, now, latest.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, latest)
}

func commitNotificationResult(ctx context.Context, tx *sql.Tx, m Mutation, status int, value any) (Result, error) {
	res, err := resultResponse(status, value)
	if err != nil {
		return Result{}, err
	}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	return res, nil
}

func candidateFromNotification(n domain.RequestNotification) notificationCandidate {
	return notificationCandidate{
		Kind:        n.Kind,
		SourceID:    n.SourceID,
		DecisionID:  n.DecisionID,
		BlockSource: n.BlockSource,
		Participant: n.Participant,
		ReviewID:    n.ReviewID,
		ReviewState: n.ReviewState,
		Revision:    n.Revision,
		EventID:     n.EventID,
	}
}

func insertNotificationIfAbsentReturningIDTx(ctx context.Context, tx *sql.Tx, b domain.NotificationBinding, cand notificationCandidate, now string) (string, bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
 SELECT 1 FROM request_notifications
 WHERE request_id=? AND kind=? AND source_id=?
   AND state IN ('pending','delivering','unknown','queued','confirmed','dismissed')
)`, b.RequestID, cand.Kind, cand.SourceID).Scan(&exists); err != nil {
		return "", false, err
	}
	if exists {
		return "", false, nil
	}
	id := uuid.NewV4().String()
	_, err := tx.ExecContext(ctx,
		`INSERT INTO request_notifications(
 id,request_id,project_id,binding_id,binding_version,client,session_id,delivery_mode,
 kind,source_id,state,version,attempt_count,
 decision_id,block_source,participant,review_id,review_state,revision,event_id,
 created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,'pending',1,0,?,?,?,?,?,?,?,?,?)`,
		id, b.RequestID, b.ProjectID, b.ID, b.Version, b.Client, b.SessionID, b.DeliveryMode,
		cand.Kind, cand.SourceID,
		cand.DecisionID, cand.BlockSource, cand.Participant, cand.ReviewID, cand.ReviewState, cand.Revision, cand.EventID,
		now, now)
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

func insertNotificationIfAbsentTx(ctx context.Context, tx *sql.Tx, b domain.NotificationBinding, cand notificationCandidate, now string) error {
	_, _, err := insertNotificationIfAbsentReturningIDTx(ctx, tx, b, cand, now)
	return err
}

func materializeNotificationForActiveBindingTx(ctx context.Context, tx *sql.Tx, requestID, now string, cand notificationCandidate) error {
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	b, found, err := loadActiveBindingTx(ctx, tx, requestID)
	if err != nil || !found || !domain.ValidNotificationClient(b.Client) {
		return err
	}
	return insertNotificationIfAbsentTx(ctx, tx, b, cand, now)
}

func lookupLatestDecisionEventIDTx(ctx context.Context, tx *sql.Tx, requestID, decisionID string) (string, error) {
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return "", err
	}
	var evID string
	err = tx.QueryRowContext(ctx,
		`SELECT event_id FROM request_events
 WHERE request_id=? AND kind='decision_requested' AND json_extract(record,'$.decision_id')=?
 ORDER BY seq DESC LIMIT 1`, requestID, decisionID).Scan(&evID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return evID, err
}

func lookupLatestCompletedEventIDTx(ctx context.Context, tx *sql.Tx, requestID string) (string, error) {
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return "", err
	}
	var evID string
	err = tx.QueryRowContext(ctx,
		`SELECT event_id FROM request_events WHERE request_id=? AND kind='request_completed' ORDER BY seq DESC LIMIT 1`,
		requestID).Scan(&evID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return evID, err
}

func materializeLateCompletedTx(ctx context.Context, tx *sql.Tx, req domain.Request, b domain.NotificationBinding, now string) error {
	evID, err := lookupLatestCompletedEventIDTx(ctx, tx, req.ID)
	if err != nil {
		return err
	}
	rev := ""
	if req.Result != nil {
		rev = req.Result.Revision
	}
	return insertNotificationIfAbsentTx(ctx, tx, b, notificationCandidate{
		Kind:     domain.NotificationKindRequestCompleted,
		SourceID: "request:" + req.ID,
		Revision: rev,
		EventID:  evID,
	}, now)
}

func materializeLateDecisionsTx(ctx context.Context, tx *sql.Tx, requestID string, b domain.NotificationBinding, now string) error {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='' ORDER BY rowid", requestID)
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
	for _, decID := range ids {
		evID, err := lookupLatestDecisionEventIDTx(ctx, tx, requestID, decID)
		if err != nil {
			return err
		}
		if err := insertNotificationIfAbsentTx(ctx, tx, b, notificationCandidate{
			Kind:       domain.NotificationKindDecisionRequested,
			SourceID:   "decision:" + decID,
			DecisionID: decID,
			EventID:    evID,
		}, now); err != nil {
			return err
		}
	}
	return nil
}

func loadBlockedParticipantsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]string, map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT participant FROM acp_assignments WHERE request_id=? AND phase='blocked' ORDER BY rowid", requestID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []string
	set := make(map[string]bool)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, nil, err
		}
		list = append(list, p)
		set[p] = true
	}
	return list, set, rows.Err()
}

func resolveActiveReviewBlockCandidateTx(ctx context.Context, tx *sql.Tx, requestID string, blockedSet map[string]bool) (notificationCandidate, bool, string, error) {
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return notificationCandidate{}, false, "", err
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY round DESC LIMIT 1", requestID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return notificationCandidate{}, false, "", nil
	}
	if err != nil {
		return notificationCandidate{}, false, "", err
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(raw, &rv); err != nil {
		return notificationCandidate{}, false, "", err
	}
	return evaluateReviewBlockCandidateTx(ctx, tx, requestID, rv, blockedSet)
}

func evaluateReviewBlockCandidateTx(ctx context.Context, tx *sql.Tx, requestID string, rv domain.RequestReview, blockedSet map[string]bool) (notificationCandidate, bool, string, error) {
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil {
		return notificationCandidate{}, false, "", err
	}
	var evID, evPart, evState string
	var evFound bool
	if hasEv {
		err = tx.QueryRowContext(ctx,
			`SELECT event_id, coalesce(json_extract(record,'$.participant'),''), coalesce(json_extract(record,'$.review_state'),'')
 FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.block_source')='review' AND json_extract(record,'$.review_id')=?
 ORDER BY seq DESC LIMIT 1`,
			requestID, rv.ID).Scan(&evID, &evPart, &evState)
		if err == nil {
			evFound = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return notificationCandidate{}, false, "", err
		}
	}
	targetPart := evPart
	if targetPart == "" {
		targetPart = domain.Coordinator
	}
	partOrigin, err := lookupLatestParticipantBlockOriginTx(ctx, tx, requestID, targetPart)
	if err != nil {
		return notificationCandidate{}, false, "", err
	}
	coveredParticipant := ""
	if blockedSet[targetPart] && partOrigin.Known &&
		partOrigin.BlockSource == domain.RequestBlockSourceReview && partOrigin.ReviewID == rv.ID {
		coveredParticipant = targetPart
	}
	if !evFound {
		covered := ""
		if blockedSet[domain.Coordinator] && isPreV14ReviewCoordBlock(rv) {
			covered = domain.Coordinator
		}
		return fallbackPreV14ReviewCandidate(rv, blockedSet), isPreV14ReviewActive(rv, blockedSet), covered, nil
	}
	if evState == "" {
		evState = string(rv.State)
	}
	active := false
	if evPart == "" {
		active = true
	} else {
		active = blockedSet[evPart] && (!partOrigin.Known || partOrigin.BlockSource == domain.RequestBlockSourceReview && partOrigin.ReviewID == rv.ID)
	}
	if !active {
		return notificationCandidate{}, false, coveredParticipant, nil
	}
	return notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    "review:" + rv.ID,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: evPart,
		ReviewID:    rv.ID,
		ReviewState: evState,
		EventID:     evID,
	}, true, coveredParticipant, nil
}

func isPreV14ReviewCoordBlock(rv domain.RequestReview) bool {
	return rv.State == domain.RequestReviewError ||
		rv.State == domain.RequestReviewInterrupted ||
		(rv.State == domain.RequestReviewFailed && rv.StopReason != "") ||
		(rv.State == domain.RequestReviewDegraded && rv.StopReason != "")
}

func isPreV14ReviewActive(rv domain.RequestReview, blockedSet map[string]bool) bool {
	if isPreV14ReviewCoordBlock(rv) {
		return blockedSet[domain.Coordinator]
	}
	return rv.State == domain.RequestReviewDegraded
}

func fallbackPreV14ReviewCandidate(rv domain.RequestReview, blockedSet map[string]bool) notificationCandidate {
	participant := ""
	if isPreV14ReviewCoordBlock(rv) && blockedSet[domain.Coordinator] {
		participant = domain.Coordinator
	}
	return notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    "review:" + rv.ID,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: participant,
		ReviewID:    rv.ID,
		ReviewState: string(rv.State),
	}
}

func resolveACPBlockSourceTx(ctx context.Context, tx *sql.Tx, requestID, participant string) (sourceID, eventID string, err error) {
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil {
		return "", "", err
	}
	if hasEv {
		err = tx.QueryRowContext(ctx,
			`SELECT event_id FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.block_source')='acp' AND json_extract(record,'$.participant')=?
 ORDER BY seq DESC LIMIT 1`,
			requestID, participant).Scan(&eventID)
		if err == nil && eventID != "" {
			if opID, ok, tErr := techOpIDForBlockEventTx(ctx, tx, requestID, eventID); tErr != nil {
				return "", "", tErr
			} else if ok {
				return "techop:" + opID, eventID, nil
			}
			return "acp:" + eventID, eventID, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
	}
	hasTurns, err := hasTable(ctx, tx, "acp_turns")
	if err != nil {
		return "", "", err
	}
	if hasTurns {
		var claimID string
		err = tx.QueryRowContext(ctx,
			`SELECT claim_id FROM acp_turns
 WHERE request_id=? AND participant=? AND blocked=1 AND unblocked_at IS NULL
 ORDER BY rowid DESC LIMIT 1`,
			requestID, participant).Scan(&claimID)
		if err == nil && claimID != "" {
			return "acp:" + participant + ":" + claimID, "", nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
	}
	return "acp:" + participant, "", nil
}

type latestBlockedCardRevRef struct {
	cardID, reviewID, state string
}

func loadLatestBlockedCardReviewsForNotifyTx(ctx context.Context, tx *sql.Tx, requestID string) ([]latestBlockedCardRevRef, error) {
	rows, err := tx.QueryContext(ctx, `SELECT cr.card_id, cr.id, cr.state
 FROM card_reviews cr
 WHERE cr.request_id=?
   AND cr.round=(SELECT MAX(cr2.round) FROM card_reviews cr2 WHERE cr2.card_id=cr.card_id)
 ORDER BY cr.card_id ASC`, requestID)
	if err != nil {
		return nil, err
	}
	var latest []latestBlockedCardRevRef
	seenRevIDs := make(map[string]bool)
	for rows.Next() {
		var item latestBlockedCardRevRef
		if err := rows.Scan(&item.cardID, &item.reviewID, &item.state); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if domain.ValidRequestBlockReviewState(item.state) {
			latest = append(latest, item)
			seenRevIDs[item.reviewID] = true
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	extra, err := loadActiveRepeatStopReviewRefsTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	for _, item := range extra {
		if !seenRevIDs[item.reviewID] {
			latest = append(latest, latestBlockedCardRevRef{cardID: item.cardID, reviewID: item.reviewID, state: string(domain.RequestReviewFailed)})
			seenRevIDs[item.reviewID] = true
		}
	}
	return latest, nil
}

func resolveActiveCardReviewBlockCandidatesTx(ctx context.Context, tx *sql.Tx, requestID string) ([]notificationCandidate, map[string]bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasTbl {
		return nil, nil, err
	}
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return nil, nil, err
	}
	latest, err := loadLatestBlockedCardReviewsForNotifyTx(ctx, tx, requestID)
	if err != nil {
		return nil, nil, err
	}
	var cands []notificationCandidate
	covered := make(map[string]bool)
	for _, item := range latest {
		var evID, evPart, evState string
		err := tx.QueryRowContext(ctx,
			`SELECT event_id, coalesce(json_extract(record,'$.participant'),''), coalesce(json_extract(record,'$.review_state'),'')
 FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.block_source')='review' AND json_extract(record,'$.review_id')=?
 ORDER BY seq DESC LIMIT 1`,
			requestID, item.reviewID).Scan(&evID, &evPart, &evState)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		found, active, err := cardReviewBlockSourceActiveByReviewIDTx(ctx, tx, requestID, evPart, item.reviewID, evID)
		if err != nil {
			return nil, nil, err
		}
		if !found || !active {
			continue
		}
		if evState == "" {
			evState = item.state
		}
		cands = append(cands, notificationCandidate{
			Kind:        domain.NotificationKindWorkBlocked,
			SourceID:    domain.CardReviewSourceID(item.cardID, item.reviewID),
			BlockSource: domain.RequestBlockSourceReview,
			Participant: evPart,
			ReviewID:    item.reviewID,
			ReviewState: evState,
			EventID:     evID,
		})
		if evPart != "" {
			covered[evPart] = true
		}
	}
	return cands, covered, nil
}

func resolveActiveCardAcceptanceBlockCandidatesTx(ctx context.Context, tx *sql.Tx, requestID string, blockedList []string) ([]notificationCandidate, map[string]bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasTbl {
		return nil, nil, err
	}
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return nil, nil, err
	}
	var cands []notificationCandidate
	covered := make(map[string]bool)
	for _, participant := range blockedList {
		if participant == "" || participant == domain.Coordinator {
			continue
		}
		var evID, blockSrc, cardID, checkRunID, checkState string
		err := tx.QueryRowContext(ctx,
			`SELECT event_id,
 coalesce(json_extract(record,'$.block_source'),''),
 coalesce(json_extract(record,'$.card_id'),''),
 coalesce(json_extract(record,'$.check_run_id'),''),
 coalesce(json_extract(record,'$.check_state'),'')
 FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.participant')=?
 ORDER BY seq DESC LIMIT 1`,
			requestID, participant).Scan(&evID, &blockSrc, &cardID, &checkRunID, &checkState)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if blockSrc != domain.RequestBlockSourceAcceptanceCheck || cardID != participant || checkRunID == "" || checkState == "" {
			continue
		}
		sourceID := cardAcceptanceSourceID(cardID, checkRunID, checkState)
		cand := notificationCandidate{
			Kind:        domain.NotificationKindWorkBlocked,
			SourceID:    sourceID,
			BlockSource: domain.RequestBlockSourceAcceptanceCheck,
			Participant: participant,
			EventID:     evID,
		}
		active, err := cardAcceptanceNotificationSourceActiveTx(ctx, tx, domain.RequestNotification{
			RequestID:   requestID,
			Kind:        cand.Kind,
			SourceID:    cand.SourceID,
			BlockSource: cand.BlockSource,
			Participant: cand.Participant,
			EventID:     cand.EventID,
		}, cardID, checkRunID)
		if err != nil {
			return nil, nil, err
		}
		if !active {
			continue
		}
		cands = append(cands, cand)
		covered[participant] = true
	}
	return cands, covered, nil
}

func resolveAllActiveBlockCandidatesTx(ctx context.Context, tx *sql.Tx, requestID string) (reviewCands, acceptanceCands []notificationCandidate, uncoveredBlocked []string, err error) {
	blockedList, blockedSet, err := loadBlockedParticipantsTx(ctx, tx, requestID)
	if err != nil {
		return nil, nil, nil, err
	}
	covered := make(map[string]bool)
	rvCand, rvActive, reviewCoveredPart, err := resolveActiveReviewBlockCandidateTx(ctx, tx, requestID, blockedSet)
	if err != nil {
		return nil, nil, nil, err
	}
	if rvActive {
		reviewCands = append(reviewCands, rvCand)
	}
	if reviewCoveredPart != "" {
		covered[reviewCoveredPart] = true
	}
	cardRvCands, cardRvCovered, err := resolveActiveCardReviewBlockCandidatesTx(ctx, tx, requestID)
	if err != nil {
		return nil, nil, nil, err
	}
	reviewCands = append(reviewCands, cardRvCands...)
	for p := range cardRvCovered {
		covered[p] = true
	}
	acCand, acActive, acceptanceCoveredPart, err := resolveActiveAcceptanceBlockCandidateTx(ctx, tx, requestID, blockedSet)
	if err != nil {
		return nil, nil, nil, err
	}
	if acActive {
		acceptanceCands = append(acceptanceCands, acCand)
	}
	if acceptanceCoveredPart != "" {
		covered[acceptanceCoveredPart] = true
	}
	cardAcCands, cardAcCovered, err := resolveActiveCardAcceptanceBlockCandidatesTx(ctx, tx, requestID, blockedList)
	if err != nil {
		return nil, nil, nil, err
	}
	acceptanceCands = append(acceptanceCands, cardAcCands...)
	for p := range cardAcCovered {
		covered[p] = true
	}
	for _, participant := range blockedList {
		if !covered[participant] {
			uncoveredBlocked = append(uncoveredBlocked, participant)
		}
	}
	return reviewCands, acceptanceCands, uncoveredBlocked, nil
}

func materializeLateBlocksTx(ctx context.Context, tx *sql.Tx, requestID string, b domain.NotificationBinding, now string) error {
	reviewCands, acceptanceCands, uncoveredBlocked, err := resolveAllActiveBlockCandidatesTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	for _, rvCand := range reviewCands {
		if err := insertNotificationIfAbsentTx(ctx, tx, b, rvCand, now); err != nil {
			return err
		}
	}
	for _, acCand := range acceptanceCands {
		if err := insertNotificationIfAbsentTx(ctx, tx, b, acCand, now); err != nil {
			return err
		}
	}
	for _, participant := range uncoveredBlocked {
		sourceID, evID, err := resolveACPBlockSourceTx(ctx, tx, requestID, participant)
		if err != nil {
			return err
		}
		if err := insertNotificationIfAbsentTx(ctx, tx, b, notificationCandidate{
			Kind:        domain.NotificationKindWorkBlocked,
			SourceID:    sourceID,
			BlockSource: domain.RequestBlockSourceACP,
			Participant: participant,
			EventID:     evID,
		}, now); err != nil {
			return err
		}
	}
	return nil
}

func materializeLateBindingTx(ctx context.Context, tx *sql.Tx, req domain.Request, b domain.NotificationBinding, now string) error {
	if !domain.ValidNotificationClient(b.Client) {
		return nil
	}
	if domain.IsRequestClosed(req.State) {
		if req.State == domain.RequestClosedExternal || req.State == domain.RequestPlanRejected {
			return nil
		}
		return materializeLateCompletedTx(ctx, tx, req, b, now)
	}
	if err := materializeLateDecisionsTx(ctx, tx, req.ID, b, now); err != nil {
		return err
	}
	return materializeLateBlocksTx(ctx, tx, req.ID, b, now)
}

func supersedeDecisionNotificationsTx(ctx context.Context, tx *sql.Tx, requestID, decisionID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND decision_id=? AND state='pending'`,
		now, reason, now, requestID, domain.NotificationKindDecisionRequested, decisionID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_notifications SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND decision_id=? AND state IN ('delivering','unknown','queued') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.NotificationKindDecisionRequested, decisionID)
	return err
}

func supersedeParticipantBlockNotificationsTx(ctx context.Context, tx *sql.Tx, requestID, participant, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND participant=? AND state='pending'`,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, participant); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_notifications SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND participant=? AND state IN ('delivering','unknown','queued') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, participant)
	return err
}

func supersedeReviewBlockNotificationsTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND state='pending'`,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceReview); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_notifications SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND state IN ('delivering','unknown','queued') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceReview)
	return err
}

func supersedeAcceptanceBlockNotificationsTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string, participantlessOnly bool) error {
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	partClause := ""
	if participantlessOnly {
		partClause = " AND participant=''"
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND state='pending'`+partClause,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceAcceptanceCheck); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_notifications SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND state IN ('delivering','unknown','queued') AND superseded_at IS NULL`+partClause,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceAcceptanceCheck)
	return err
}

func supersedeRequestOpenNotificationsTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind IN (?,?) AND state='pending'`,
		now, reason, now, requestID, domain.NotificationKindDecisionRequested, domain.NotificationKindWorkBlocked); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_notifications SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind IN (?,?) AND state IN ('delivering','unknown','queued') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.NotificationKindDecisionRequested, domain.NotificationKindWorkBlocked)
	return err
}

func notificationSourceActiveTx(ctx context.Context, tx *sql.Tx, n domain.RequestNotification) (bool, error) {
	req, err := loadWorkRequestTx(ctx, tx, n.RequestID)
	if err != nil {
		return false, err
	}
	switch n.Kind {
	case domain.NotificationKindDecisionRequested:
		if domain.IsRequestClosed(req.State) {
			return false, nil
		}
		var active bool
		err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND id=? AND json_extract(record,'$.choice')='')",
			n.RequestID, n.DecisionID).Scan(&active)
		return active, err
	case domain.NotificationKindWorkBlocked:
		if domain.IsRequestClosed(req.State) {
			return false, nil
		}
		return workBlockNotificationSourceActiveTx(ctx, tx, n)
	case domain.NotificationKindRequestCompleted:
		return req.State == "done", nil
	default:
		return false, nil
	}
}

func workBlockNotificationSourceActiveTx(ctx context.Context, tx *sql.Tx, n domain.RequestNotification) (bool, error) {
	switch n.BlockSource {
	case domain.RequestBlockSourceACP:
		var active bool
		err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
			n.RequestID, n.Participant).Scan(&active)
		return active, err
	case domain.RequestBlockSourceReview:
		if found, active, err := cardReviewBlockSourceActiveByReviewIDTx(ctx, tx, n.RequestID, n.Participant, n.ReviewID, n.EventID); err != nil {
			return false, err
		} else if found {
			return active, nil
		}
		hasReviews, err := hasTable(ctx, tx, "request_reviews")
		if err != nil || !hasReviews {
			return false, err
		}
		var latestID string
		err = tx.QueryRowContext(ctx, "SELECT id FROM request_reviews WHERE request_id=? ORDER BY round DESC LIMIT 1", n.RequestID).Scan(&latestID)
		if errors.Is(err, sql.ErrNoRows) || latestID != n.ReviewID {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if n.Participant != "" {
			var blocked bool
			err = tx.QueryRowContext(ctx,
				"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
				n.RequestID, n.Participant).Scan(&blocked)
			return blocked, err
		}
		return true, nil
	case domain.RequestBlockSourceAcceptanceCheck:
		return acceptanceCheckNotificationSourceActiveTx(ctx, tx, n)
	default:
		return false, nil
	}
}

func validateNotificationQuery(q *NotificationQuery) error {
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 500 {
		return domain.Invalid("invalid notification cursor or limit")
	}
	if q.RequestID != "" && !observerUUID(q.RequestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return domain.Invalid("canonical project UUID required")
	}
	if q.BindingID != "" && !observerUUID(q.BindingID) {
		return domain.Invalid("canonical binding UUID required")
	}
	if q.State != "" && !domain.ValidNotificationState(q.State) {
		return domain.Invalid("invalid notification state filter")
	}
	if q.Kind != "" && !domain.ValidNotificationKind(q.Kind) {
		return domain.Invalid("invalid notification kind filter")
	}
	return nil
}

func selectNotificationsTx(ctx context.Context, tx *sql.Tx, q NotificationQuery) (*sql.Rows, error) {
	activeOnly := 0
	if q.ActiveOnly {
		activeOnly = 1
	}
	return tx.QueryContext(ctx,
		`SELECT `+requestNotificationCols+` FROM request_notifications n
 LEFT JOIN request_notification_bindings b ON b.id=n.binding_id
 WHERE n.seq > ?
   AND (? = '' OR n.request_id = ?)
   AND (? = '' OR n.project_id = ?)
   AND (? = '' OR n.binding_id = ?)
   AND (? = '' OR n.state = ?)
   AND (? = '' OR n.kind = ?)
   AND (? = 0 OR (b.status = 'active' AND n.superseded_at IS NULL AND n.state NOT IN ('superseded','dismissed')))
 ORDER BY n.seq LIMIT ?`,
		q.After,
		q.RequestID, q.RequestID,
		q.ProjectID, q.ProjectID,
		q.BindingID, q.BindingID,
		q.State, q.State,
		q.Kind, q.Kind,
		activeOnly,
		q.Limit+1)
}

// ListNotifications returns a bounded, chronologically ordered page of
// notifications strictly after q.After, filtered optionally by request,
// project, binding, state, kind, or active_only.
func (s *Store) ListNotifications(ctx context.Context, q NotificationQuery) (NotificationPage, error) {
	page := NotificationPage{Notifications: []domain.RequestNotification{}, NextAfter: q.After}
	if err := validateNotificationQuery(&q); err != nil {
		return page, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()

	var high int64
	if err := tx.QueryRowContext(ctx, "SELECT instance_id,(SELECT coalesce(max(seq),0) FROM request_notifications) FROM metadata WHERE id=1").Scan(&page.InstanceID, &high); err != nil {
		return page, err
	}
	if q.After > high {
		return page, &domain.Error{Code: "reset_required", Message: "notification cursor ahead of server"}
	}
	rows, err := selectNotificationsTx(ctx, tx, q)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(page.Notifications) == q.Limit {
			page.HasMore = true
			break
		}
		n, err := scanRequestNotification(rows)
		if err != nil {
			return page, err
		}
		page.Notifications = append(page.Notifications, n)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if err := rows.Close(); err != nil {
		return page, err
	}
	if page.HasMore {
		page.NextAfter = page.Notifications[len(page.Notifications)-1].Seq
	} else {
		page.NextAfter = max(q.After, high)
	}
	return page, nil
}

// GetNotification returns one notification and the first bounded page of its recorded delivery attempts.
func (s *Store) GetNotification(ctx context.Context, notificationID string) (domain.RequestNotificationDetail, error) {
	return s.GetNotificationPage(ctx, notificationID, NotificationDetailQuery{})
}

// GetNotificationPage returns one notification together with a bounded
// chronological page of delivery attempts strictly after q.AttemptsAfter.
func (s *Store) GetNotificationPage(ctx context.Context, notificationID string, q NotificationDetailQuery) (domain.RequestNotificationDetail, error) {
	if !observerUUID(notificationID) {
		return domain.RequestNotificationDetail{}, domain.Invalid("canonical notification UUID required")
	}
	after, limit, err := normalizeNotificationDetailQuery(q)
	if err != nil {
		return domain.RequestNotificationDetail{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RequestNotificationDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	n, err := loadNotificationByIDTx(ctx, tx, notificationID)
	if err != nil {
		return domain.RequestNotificationDetail{}, err
	}
	attempts, nextAfter, hasMore, err := loadAttemptsPageForNotificationTx(ctx, tx, notificationID, after, limit)
	if err != nil {
		return domain.RequestNotificationDetail{}, err
	}
	return domain.RequestNotificationDetail{
		Notification:      n,
		Attempts:          attempts,
		NextAttemptsAfter: nextAfter,
		HasMoreAttempts:   hasMore,
	}, nil
}

func validateClaimNotificationInput(notificationID, key string, in *ClaimNotificationInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(notificationID) {
		return domain.Invalid("canonical notification UUID required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if !observerUUID(in.BindingID) {
		return domain.Invalid("canonical binding_id UUID required")
	}
	canonicalSessionID, ok := domain.NormalizeNotificationSessionID(in.SessionID)
	if !ok {
		return domain.Invalid("canonical session_id UUID required")
	}
	in.SessionID = canonicalSessionID
	if !domain.ValidReceiverID(in.ReceiverID) {
		return domain.Invalid("invalid receiver_id")
	}
	return nil
}

// ClaimNotification atomically claims a pending notification after verifying
// expected_version, active binding/session identity, supported client, and live source freshness.
func (s *Store) ClaimNotification(ctx context.Context, notificationID, key string, in ClaimNotificationInput) (Result, error) {
	if err := validateClaimNotificationInput(notificationID, key, &in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := notificationMutation("claim", key, struct {
		NotificationID string
		Input          ClaimNotificationInput
	}{notificationID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	n, err := loadNotificationByIDTx(ctx, tx, notificationID)
	if err != nil {
		return Result{}, err
	}
	if err := checkNotificationClaimPreconditionsTx(ctx, tx, n, in); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	attempt := domain.NotificationAttempt{
		ID:             uuid.NewV4().String(),
		NotificationID: n.ID,
		BindingID:      n.BindingID,
		SessionID:      n.SessionID,
		AttemptNumber:  n.AttemptCount + 1,
		ReceiverID:     in.ReceiverID,
		State:          domain.NotificationAttemptDelivering,
		StartedAt:      now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO request_notification_attempts(
 id,notification_id,binding_id,session_id,attempt_number,receiver_id,state,started_at
) VALUES(?,?,?,?,?,?,?,?)`,
		attempt.ID, attempt.NotificationID, attempt.BindingID, attempt.SessionID,
		attempt.AttemptNumber, attempt.ReceiverID, attempt.State, attempt.StartedAt); err != nil {
		return Result{}, err
	}
	n.State = domain.NotificationStateDelivering
	n.Version++
	n.AttemptCount = attempt.AttemptNumber
	n.ActiveAttemptID = attempt.ID
	n.UpdatedAt = now
	n.LastAttemptAt = &now
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications
 SET state=?, version=?, attempt_count=?, active_attempt_id=?, updated_at=?, last_attempt_at=?
 WHERE id=? AND state='pending'`,
		n.State, n.Version, n.AttemptCount, n.ActiveAttemptID, n.UpdatedAt, now, n.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, domain.NotificationClaimResult{Notification: n, Attempt: attempt})
}

func checkNotificationClaimPreconditionsTx(ctx context.Context, tx *sql.Tx, n domain.RequestNotification, in ClaimNotificationInput) error {
	if err := domain.CheckVersion(in.ExpectedVersion, n.Version); err != nil {
		return err
	}
	if n.BindingID != in.BindingID || n.SessionID != in.SessionID {
		return domain.Conflict("notification binding or session mismatch")
	}
	b, found, err := loadBindingByIDTx(ctx, tx, n.BindingID)
	if err != nil {
		return err
	}
	if !found || b.Status != domain.NotificationBindingActive || b.SessionID != in.SessionID {
		return domain.Conflict("notification binding is no longer active")
	}
	if !domain.ValidNotificationClient(n.Client) || !domain.ValidNotificationClient(b.Client) || b.Client != n.Client {
		return domain.Conflict("unsupported notification client")
	}
	if n.State != domain.NotificationStatePending || n.SupersededAt != nil {
		return domain.Conflict("notification is not pending")
	}
	active, err := notificationSourceActiveTx(ctx, tx, n)
	if err != nil {
		return err
	}
	if !active {
		return domain.Conflict("notification source is no longer active")
	}
	return checkNotificationSessionReservationTx(ctx, tx, n.Client, n.SessionID)
}

func checkNotificationSessionReservationTx(ctx context.Context, tx *sql.Tx, client, sessionID string) error {
	var blockingID, blockingState string
	err := tx.QueryRowContext(ctx,
		`SELECT id, state FROM request_notifications
 WHERE client=? AND session_id=?
   AND (state='delivering' OR (state='unknown' AND unknown_reason='daemon_restart'))
 ORDER BY seq ASC LIMIT 1`,
		client, sessionID).Scan(&blockingID, &blockingState)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	msg := "another delivery is already in progress for this session"
	if blockingState == domain.NotificationStateUnknown {
		msg = "another delivery for this session requires explicit resolution after daemon restart"
	}
	return &domain.Error{
		Code:                   "conflict",
		Message:                msg,
		BlockingNotificationID: blockingID,
	}
}

func validateRecordAttemptInput(notificationID, attemptID, key string, in *RecordNotificationAttemptInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(notificationID) || !observerUUID(attemptID) {
		return domain.Invalid("canonical notification and attempt UUIDs required")
	}
	if !domain.ValidNotificationAttemptOutcome(in.Outcome) {
		return domain.Invalid("invalid attempt outcome")
	}
	switch in.Outcome {
	case domain.NotificationAttemptRetryableFailure:
		if !domain.ValidNotificationFailureReason(in.FailureReason) || in.UnknownReason != "" {
			return domain.Invalid("valid failure_reason required for retryable_failure")
		}
	case domain.NotificationAttemptUnknown:
		if in.FailureReason != "" {
			return domain.Invalid("failure_reason is only valid for retryable_failure")
		}
		if in.UnknownReason == "" {
			in.UnknownReason = domain.NotificationUnknownAmbiguousExit
		} else if !domain.ValidNotificationUnknownReason(in.UnknownReason) {
			return domain.Invalid("invalid unknown_reason")
		}
	default:
		if in.FailureReason != "" || in.UnknownReason != "" {
			return domain.Invalid("failure_reason and unknown_reason are invalid for this outcome")
		}
	}
	return nil
}

// RecordNotificationAttempt closes an active delivering attempt and updates the
// notification state while rejecting stale attempts and preventing retries on
// superseded or revoked items.
func (s *Store) RecordNotificationAttempt(ctx context.Context, notificationID, attemptID, key string, in RecordNotificationAttemptInput) (Result, error) {
	if err := validateRecordAttemptInput(notificationID, attemptID, key, &in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := notificationMutation("record_attempt", key, struct {
		NotificationID string
		AttemptID      string
		Input          RecordNotificationAttemptInput
	}{notificationID, attemptID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	n, err := loadNotificationByIDTx(ctx, tx, notificationID)
	if err != nil {
		return Result{}, err
	}
	a, err := loadAttemptByIDTx(ctx, tx, notificationID, attemptID)
	if err != nil {
		return Result{}, err
	}
	if n.State != domain.NotificationStateDelivering || n.ActiveAttemptID != attemptID || a.State != domain.NotificationAttemptDelivering {
		return Result{}, domain.Conflict("notification attempt is no longer active")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := applyAttemptOutcomeTx(ctx, tx, &n, &a, in, now); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, domain.NotificationClaimResult{Notification: n, Attempt: a})
}

func applyAttemptOutcomeTx(ctx context.Context, tx *sql.Tx, n *domain.RequestNotification, a *domain.NotificationAttempt, in RecordNotificationAttemptInput, now string) error {
	a.State = in.Outcome
	a.FailureReason = in.FailureReason
	a.UnknownReason = in.UnknownReason
	a.FinishedAt = &now
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_notification_attempts SET state=?, failure_reason=?, unknown_reason=?, finished_at=? WHERE id=? AND state='delivering'",
		a.State, a.FailureReason, a.UnknownReason, now, a.ID); err != nil {
		return err
	}
	n.ActiveAttemptID = ""
	n.Version++
	n.UpdatedAt = now
	var handoffToActive bool
	switch in.Outcome {
	case domain.NotificationAttemptRetryableFailure:
		var err error
		handoffToActive, err = transitionNotificationRetryableFailureTx(ctx, tx, n, in.FailureReason, now)
		if err != nil {
			return err
		}
	case domain.NotificationAttemptUnknown:
		n.State = domain.NotificationStateUnknown
		n.UnknownReason = in.UnknownReason
	case domain.NotificationAttemptQueued:
		n.State = domain.NotificationStateQueued
		n.QueuedAt = &now
		n.LastFailureReason = ""
		n.UnknownReason = ""
	case domain.NotificationAttemptConfirmed:
		n.State = domain.NotificationStateConfirmed
		n.ConfirmedAt = &now
		n.ConfirmedBy = "attempt"
		n.LastFailureReason = ""
		n.UnknownReason = ""
	}
	// Update n before creating any replacement so the old row exits request_notifications_dedupe_live first.
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications
 SET state=?, version=?, active_attempt_id='', last_failure_reason=?, unknown_reason=?, confirmed_by=?,
     updated_at=?, queued_at=?, confirmed_at=?, superseded_at=?, superseded_reason=?
 WHERE id=?`,
		n.State, n.Version, n.LastFailureReason, n.UnknownReason, n.ConfirmedBy,
		n.UpdatedAt, n.QueuedAt, n.ConfirmedAt, n.SupersededAt, n.SupersededReason, n.ID); err != nil {
		return err
	}
	if !handoffToActive {
		return nil
	}
	return handoffSupersededNotificationToActiveTx(ctx, tx, n, now)
}

func handoffSupersededNotificationToActiveTx(ctx context.Context, tx *sql.Tx, n *domain.RequestNotification, now string) error {
	activeB, hasActive, err := loadActiveBindingTx(ctx, tx, n.RequestID)
	if err != nil || !hasActive || !domain.ValidNotificationClient(activeB.Client) {
		return err
	}
	repID, inserted, err := insertNotificationIfAbsentReturningIDTx(ctx, tx, activeB, candidateFromNotification(*n), now)
	if err != nil || !inserted || repID == "" {
		return err
	}
	n.ReplacementNotificationID = repID
	_, err = tx.ExecContext(ctx, "UPDATE request_notifications SET replacement_notification_id=? WHERE id=?", repID, n.ID)
	return err
}

func transitionNotificationRetryableFailureTx(ctx context.Context, tx *sql.Tx, n *domain.RequestNotification, failureReason, now string) (bool, error) {
	n.LastFailureReason = failureReason
	b, found, err := loadBindingByIDTx(ctx, tx, n.BindingID)
	if err != nil {
		return false, err
	}
	bindingActive := found && b.Status == domain.NotificationBindingActive && b.SessionID == n.SessionID &&
		domain.ValidNotificationClient(n.Client) && domain.ValidNotificationClient(b.Client) && b.Client == n.Client
	sourceActive, err := notificationSourceActiveTx(ctx, tx, *n)
	if err != nil {
		return false, err
	}
	if n.SupersededAt != nil || !sourceActive {
		n.State = domain.NotificationStateSuperseded
		if n.SupersededAt == nil {
			n.SupersededAt = &now
		}
		if n.SupersededReason == "" {
			n.SupersededReason = domain.NotificationSupersededSourceInactive
		}
		return false, nil
	}
	if bindingActive {
		n.State = domain.NotificationStatePending
		return false, nil
	}
	activeB, hasActive, err := loadActiveBindingTx(ctx, tx, n.RequestID)
	if err != nil {
		return false, err
	}
	n.State = domain.NotificationStateSuperseded
	n.SupersededAt = &now
	if hasActive && activeB.SessionID != n.SessionID {
		n.SupersededReason = domain.NotificationSupersededBindingChanged
	} else {
		n.SupersededReason = domain.NotificationSupersededBindingRevoked
	}
	return hasActive && domain.ValidNotificationClient(activeB.Client), nil
}

// ConfirmNotification explicitly confirms a queued notification and records
// confirmed_at for delivery-latency metrics.
func (s *Store) ConfirmNotification(ctx context.Context, notificationID, key string, in ConfirmNotificationInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(notificationID) {
		return Result{}, domain.Invalid("canonical notification UUID required")
	}
	if in.ExpectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := notificationMutation("confirm", key, struct {
		NotificationID string
		Input          ConfirmNotificationInput
	}{notificationID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	n, err := loadNotificationByIDTx(ctx, tx, notificationID)
	if err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, n.Version); err != nil {
		return Result{}, err
	}
	if n.State != domain.NotificationStateQueued {
		return Result{}, domain.Conflict("only queued notifications can be confirmed")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	n.State = domain.NotificationStateConfirmed
	n.Version++
	n.ConfirmedAt = &now
	n.ConfirmedBy = "explicit_confirm"
	n.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_notifications SET state=?, version=?, confirmed_at=?, confirmed_by=?, updated_at=? WHERE id=? AND state='queued'",
		n.State, n.Version, now, n.ConfirmedBy, now, n.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, n)
}

// ResolveNotification explicitly moves a stuck delivering notification to
// unknown (fencing zombie attempt completions) or resolves an unknown
// notification to pending (only when still relevant), queued, confirmed, or dismissed.
func (s *Store) ResolveNotification(ctx context.Context, notificationID, key string, in ResolveNotificationInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(notificationID) {
		return Result{}, domain.Invalid("canonical notification UUID required")
	}
	if !domain.ValidNotificationResolveAction(in.Action) {
		return Result{}, domain.Invalid("invalid resolve action")
	}
	if in.ExpectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := notificationMutation("resolve", key, struct {
		NotificationID string
		Input          ResolveNotificationInput
	}{notificationID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	n, err := loadNotificationByIDTx(ctx, tx, notificationID)
	if err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, n.Version); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	switch n.State {
	case domain.NotificationStateDelivering:
		if err := resolveDeliveringNotificationTx(ctx, tx, &n, in.Action, now); err != nil {
			return Result{}, err
		}
	case domain.NotificationStateUnknown:
		if err := resolveUnknownNotificationTx(ctx, tx, &n, in.Action, now); err != nil {
			return Result{}, err
		}
	default:
		return Result{}, domain.Conflict("notification cannot be resolved from current state")
	}
	return commitNotificationResult(ctx, tx, m, 200, n)
}

func resolveDeliveringNotificationTx(ctx context.Context, tx *sql.Tx, n *domain.RequestNotification, action, now string) error {
	if action != domain.NotificationResolveUnknown {
		return domain.Conflict("delivering notification must transition to unknown first")
	}
	if n.ActiveAttemptID != "" {
		if _, err := tx.ExecContext(ctx,
			"UPDATE request_notification_attempts SET state='unknown', unknown_reason=?, finished_at=? WHERE id=? AND notification_id=? AND state='delivering'",
			domain.NotificationUnknownAbandonedAttempt, now, n.ActiveAttemptID, n.ID); err != nil {
			return err
		}
	}
	n.State = domain.NotificationStateUnknown
	n.ActiveAttemptID = ""
	n.UnknownReason = domain.NotificationUnknownAbandonedAttempt
	n.Version++
	n.UpdatedAt = now
	_, err := tx.ExecContext(ctx,
		"UPDATE request_notifications SET state=?, active_attempt_id='', unknown_reason=?, version=?, updated_at=? WHERE id=? AND state='delivering'",
		n.State, n.UnknownReason, n.Version, now, n.ID)
	return err
}

func markUnknownAttemptsResolvedTx(ctx context.Context, tx *sql.Tx, notificationID, action, now string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE request_notification_attempts
 SET resolution=?, resolved_at=?
 WHERE notification_id=? AND state='unknown' AND resolved_at IS NULL`,
		action, now, notificationID)
	return err
}

func resolveUnknownNotificationTx(ctx context.Context, tx *sql.Tx, n *domain.RequestNotification, action, now string) error {
	switch action {
	case domain.NotificationResolveUnknown:
		return domain.Conflict("notification is already in unknown state")
	case domain.NotificationResolvePending:
		return resolveUnknownPendingTx(ctx, tx, n, now)
	case domain.NotificationResolveQueued:
		n.State = domain.NotificationStateQueued
		if n.QueuedAt == nil {
			n.QueuedAt = &now
		}
	case domain.NotificationResolveConfirmed:
		n.State = domain.NotificationStateConfirmed
		if n.ConfirmedAt == nil {
			n.ConfirmedAt = &now
		}
		n.ConfirmedBy = "owner_resolve"
	case domain.NotificationResolveDismissed:
		n.State = domain.NotificationStateDismissed
		n.DismissedAt = &now
	default:
		return domain.Invalid("invalid resolve action")
	}
	n.UnknownReason = ""
	n.Resolution = action
	n.ResolvedAt = &now
	n.Version++
	n.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, queued_at=?, confirmed_at=?, confirmed_by=?, dismissed_at=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
		n.State, n.Resolution, now, n.QueuedAt, n.ConfirmedAt, n.ConfirmedBy, n.DismissedAt, n.Version, now, n.ID); err != nil {
		return err
	}
	return markUnknownAttemptsResolvedTx(ctx, tx, n.ID, action, now)
}

func resolveUnknownPendingTx(ctx context.Context, tx *sql.Tx, n *domain.RequestNotification, now string) error {
	if n.SupersededAt != nil {
		return domain.Conflict("cannot requeue obsolete notification")
	}
	active, err := notificationSourceActiveTx(ctx, tx, *n)
	if err != nil {
		return err
	}
	if !active {
		return domain.Conflict("notification source is no longer active")
	}
	origB, found, err := loadBindingByIDTx(ctx, tx, n.BindingID)
	if err != nil {
		return err
	}
	if found && origB.Status == domain.NotificationBindingActive && origB.SessionID == n.SessionID {
		if !domain.ValidNotificationClient(n.Client) || !domain.ValidNotificationClient(origB.Client) || origB.Client != n.Client {
			return domain.Conflict("unsupported notification client; rebind to a supported client first")
		}
		n.State = domain.NotificationStatePending
		n.UnknownReason = ""
		n.Resolution = domain.NotificationResolvePending
		n.ResolvedAt = &now
		n.Version++
		n.UpdatedAt = now
		if _, err := tx.ExecContext(ctx,
			`UPDATE request_notifications
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
			n.State, n.Resolution, now, n.Version, now, n.ID); err != nil {
			return err
		}
		return markUnknownAttemptsResolvedTx(ctx, tx, n.ID, domain.NotificationResolvePending, now)
	}
	return resolveUnknownOnRevokedBindingTx(ctx, tx, n, now)
}

func resolveUnknownOnRevokedBindingTx(ctx context.Context, tx *sql.Tx, n *domain.RequestNotification, now string) error {
	activeB, hasActive, err := loadActiveBindingTx(ctx, tx, n.RequestID)
	if err != nil {
		return err
	}
	if !hasActive {
		return domain.Conflict("no active notification binding for request")
	}
	if !domain.ValidNotificationClient(activeB.Client) {
		return domain.Conflict("active notification binding uses unsupported client")
	}
	var dupExists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
 SELECT 1 FROM request_notifications
 WHERE request_id=? AND kind=? AND source_id=? AND id!=?
   AND state IN ('pending','delivering','unknown','queued','confirmed','dismissed')
)`, n.RequestID, n.Kind, n.SourceID, n.ID).Scan(&dupExists); err != nil {
		return err
	}
	if dupExists {
		return domain.Conflict("another notification already exists for this source")
	}
	reason := domain.NotificationSupersededBindingRevoked
	if activeB.SessionID != n.SessionID {
		reason = domain.NotificationSupersededBindingChanged
	}
	n.State = domain.NotificationStateSuperseded
	n.UnknownReason = ""
	n.Resolution = domain.NotificationResolvePending
	n.ResolvedAt = &now
	n.SupersededAt = &now
	n.SupersededReason = reason
	n.Version++
	n.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, superseded_at=?, superseded_reason=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
		n.State, n.Resolution, now, now, n.SupersededReason, n.Version, now, n.ID); err != nil {
		return err
	}
	if err := markUnknownAttemptsResolvedTx(ctx, tx, n.ID, domain.NotificationResolvePending, now); err != nil {
		return err
	}
	repID, inserted, err := insertNotificationIfAbsentReturningIDTx(ctx, tx, activeB, candidateFromNotification(*n), now)
	if err != nil {
		return err
	}
	if !inserted || repID == "" {
		return domain.Conflict("another notification already exists for this source")
	}
	n.ReplacementNotificationID = repID
	_, err = tx.ExecContext(ctx, "UPDATE request_notifications SET replacement_notification_id=? WHERE id=?", repID, n.ID)
	return err
}

// RecoverNotifications reconciles any delivering notification attempts left
// open across a daemon crash or restart into unknown without blind retries.
func (s *Store) RecoverNotifications(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_notification_attempts SET state='unknown', unknown_reason=?, finished_at=? WHERE state='delivering'",
		domain.NotificationUnknownDaemonRestart, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_notifications SET state='unknown', active_attempt_id='', unknown_reason=?, version=version+1, updated_at=? WHERE state='delivering'",
		domain.NotificationUnknownDaemonRestart, now); err != nil {
		return err
	}
	return tx.Commit()
}
