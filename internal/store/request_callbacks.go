package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	callbackMethod               = "ACP_CALLBACK"
	defaultCallbackAttemptsLimit = 100
	maxCallbackAttemptsLimit     = 500
)

// PutCallbackBindingInput binds or updates an explicit initiator callback target.
type PutCallbackBindingInput struct {
	Client          string `json:"client"`
	ConversationID  string `json:"conversation_id"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

// CallbackQuery filters durable request callbacks after a sequence cursor.
type CallbackQuery struct {
	RequestID  string
	ProjectID  string
	BindingID  string
	State      string
	Kind       string
	ActiveOnly bool
	After      int64
	Limit      int
}

// CallbackDetailQuery configures bounded chronological attempt pagination for one callback.
type CallbackDetailQuery struct {
	AttemptsAfter    int
	AttemptsLimit    int
	HasAttemptsLimit bool
}

// CallbackPage is a bounded, chronologically ordered slice of request callbacks.
type CallbackPage struct {
	InstanceID string                   `json:"instance_id"`
	Callbacks  []domain.RequestCallback `json:"callbacks"`
	NextAfter  int64                    `json:"next_after"`
	HasMore    bool                     `json:"has_more"`
}

// ClaimCallbackInput atomically claims a pending callback for one dispatch attempt.
type ClaimCallbackInput struct {
	ExpectedVersion int64  `json:"expected_version"`
	BindingID       string `json:"binding_id"`
	ConversationID  string `json:"conversation_id"`
	ReceiverID      string `json:"receiver_id,omitempty"`
}

// RecordCallbackAttemptInput records the outcome of an active dispatching attempt.
type RecordCallbackAttemptInput struct {
	Outcome       string `json:"outcome"`
	ClientRef     string `json:"client_ref,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
	UnknownReason string `json:"unknown_reason,omitempty"`
}

// AckCallbackInput explicitly confirms that the initiator started processing an accepted callback.
type AckCallbackInput struct {
	ExpectedVersion int64 `json:"expected_version"`
}

// ConfirmCallbackReplyInput explicitly confirms that the initiator delivered one reply in the dialogue.
type ConfirmCallbackReplyInput struct {
	ExpectedVersion int64 `json:"expected_version"`
}

// ResolveCallbackInput explicitly recovers a dispatching or unknown callback.
type ResolveCallbackInput struct {
	Action          string `json:"action"`
	ExpectedVersion int64  `json:"expected_version"`
}

type callbackCandidate struct {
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

var requestCallbackSchemaQueries = []string{
	"SELECT id,request_id,project_id,client,conversation_id,status,version,created_at,updated_at,revoked_at FROM request_callback_bindings LIMIT 0",
	"SELECT seq,id,request_id,project_id,binding_id,binding_version,client,conversation_id,kind,source_id,state,version,attempt_count,active_attempt_id,decision_id,block_source,participant,review_id,review_state,revision,event_id,event_seq,event_created_at,client_ref,last_failure_reason,unknown_reason,resolution,superseded_reason,replacement_callback_id,created_at,updated_at,last_attempt_at,accepted_at,processing_confirmed_at,replied_at,superseded_at,dismissed_at,resolved_at FROM request_callbacks LIMIT 0",
	"SELECT id,callback_id,binding_id,conversation_id,attempt_number,receiver_id,state,client_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at FROM request_callback_attempts LIMIT 0",
}

func migrateRequestCallbacks(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 19 {
		if _, err := tx.ExecContext(ctx, requestCallbacksSchema); err != nil {
			return fmt.Errorf("upgrade request callbacks schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, requestCallbackSchemaQueries, "invalid request callbacks schema")
}

func callbackMutation(action, key string, scope any) Mutation {
	return Mutation{
		Key:    key,
		Method: callbackMethod,
		Path:   action,
		Hash:   observerHash(scope),
	}
}

const callbackBindingCols = `id,request_id,project_id,client,conversation_id,status,version,created_at,updated_at,revoked_at`

func scanCallbackBinding(row rowScanner) (domain.CallbackBinding, bool, error) {
	var b domain.CallbackBinding
	var revokedAt sql.NullString
	err := row.Scan(
		&b.ID, &b.RequestID, &b.ProjectID, &b.Client, &b.ConversationID,
		&b.Status, &b.Version, &b.CreatedAt, &b.UpdatedAt, &revokedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CallbackBinding{}, false, nil
	}
	if err != nil {
		return domain.CallbackBinding{}, false, err
	}
	b.RevokedAt = nullStringPtr(revokedAt)
	return b, true, nil
}

func loadLatestCallbackBindingTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.CallbackBinding, bool, error) {
	return scanCallbackBinding(tx.QueryRowContext(ctx,
		"SELECT "+callbackBindingCols+" FROM request_callback_bindings WHERE request_id=? ORDER BY version DESC LIMIT 1",
		requestID))
}

func loadActiveCallbackBindingTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.CallbackBinding, bool, error) {
	return scanCallbackBinding(tx.QueryRowContext(ctx,
		"SELECT "+callbackBindingCols+" FROM request_callback_bindings WHERE request_id=? AND status='active' LIMIT 1",
		requestID))
}

func loadCallbackBindingByIDTx(ctx context.Context, tx *sql.Tx, bindingID string) (domain.CallbackBinding, bool, error) {
	return scanCallbackBinding(tx.QueryRowContext(ctx,
		"SELECT "+callbackBindingCols+" FROM request_callback_bindings WHERE id=?",
		bindingID))
}

const requestCallbackCols = `c.seq,c.id,c.request_id,c.project_id,c.binding_id,c.binding_version,
 c.client,c.conversation_id,c.kind,c.source_id,c.state,c.version,c.attempt_count,c.active_attempt_id,
 c.decision_id,c.block_source,c.participant,c.review_id,c.review_state,c.revision,
 c.event_id,c.event_seq,c.event_created_at,c.client_ref,
 c.last_failure_reason,c.unknown_reason,c.resolution,c.superseded_reason,c.replacement_callback_id,
 c.created_at,c.updated_at,c.last_attempt_at,c.accepted_at,c.processing_confirmed_at,c.replied_at,c.superseded_at,c.dismissed_at,c.resolved_at`

func scanRequestCallback(row rowScanner) (domain.RequestCallback, error) {
	var c domain.RequestCallback
	var lastAttemptAt, acceptedAt, processingAt, repliedAt, supersededAt, dismissedAt, resolvedAt sql.NullString
	err := row.Scan(
		&c.Seq, &c.ID, &c.RequestID, &c.ProjectID, &c.BindingID, &c.BindingVersion,
		&c.Client, &c.ConversationID, &c.Kind, &c.SourceID, &c.State, &c.Version, &c.AttemptCount, &c.ActiveAttemptID,
		&c.DecisionID, &c.BlockSource, &c.Participant, &c.ReviewID, &c.ReviewState, &c.Revision,
		&c.EventID, &c.EventSeq, &c.EventCreatedAt, &c.ClientRef,
		&c.LastFailureReason, &c.UnknownReason, &c.Resolution, &c.SupersededReason, &c.ReplacementCallbackID,
		&c.CreatedAt, &c.UpdatedAt, &lastAttemptAt, &acceptedAt, &processingAt, &repliedAt, &supersededAt, &dismissedAt, &resolvedAt,
	)
	if err != nil {
		return c, err
	}
	c.LastAttemptAt = nullStringPtr(lastAttemptAt)
	c.AcceptedAt = nullStringPtr(acceptedAt)
	c.ProcessingConfirmedAt = nullStringPtr(processingAt)
	c.RepliedAt = nullStringPtr(repliedAt)
	c.SupersededAt = nullStringPtr(supersededAt)
	c.DismissedAt = nullStringPtr(dismissedAt)
	c.ResolvedAt = nullStringPtr(resolvedAt)
	return c, nil
}

func loadCallbackByIDTx(ctx context.Context, tx *sql.Tx, callbackID string) (domain.RequestCallback, error) {
	c, err := scanRequestCallback(tx.QueryRowContext(ctx,
		"SELECT "+requestCallbackCols+" FROM request_callbacks c WHERE c.id=?",
		callbackID))
	if errors.Is(err, sql.ErrNoRows) {
		return c, &domain.Error{Code: "not_found", Message: "callback not found"}
	}
	return c, err
}

func scanCallbackAttempt(row rowScanner) (domain.CallbackAttempt, error) {
	var a domain.CallbackAttempt
	var finishedAt, resolvedAt sql.NullString
	err := row.Scan(
		&a.ID, &a.CallbackID, &a.BindingID, &a.ConversationID, &a.AttemptNumber,
		&a.ReceiverID, &a.State, &a.ClientRef, &a.FailureReason, &a.UnknownReason,
		&a.StartedAt, &finishedAt, &a.Resolution, &resolvedAt,
	)
	if err != nil {
		return a, err
	}
	a.FinishedAt = nullStringPtr(finishedAt)
	a.ResolvedAt = nullStringPtr(resolvedAt)
	return a, nil
}

// CallbackClients returns the store's active callback client registry,
// defaulting to the production registry when unset.
func (s *Store) CallbackClients() *domain.CallbackClientRegistry {
	s.callbackClientsMu.RLock()
	reg := s.callbackClients
	s.callbackClientsMu.RUnlock()
	if reg == nil {
		return domain.DefaultCallbackClientRegistry()
	}
	return reg
}

// SetCallbackClients sets the callback client registry used by this store.
// Passing nil restores the default production registry.
func (s *Store) SetCallbackClients(reg *domain.CallbackClientRegistry) {
	if reg == nil {
		reg = domain.DefaultCallbackClientRegistry()
	}
	s.callbackClientsMu.Lock()
	s.callbackClients = reg
	s.callbackClientsMu.Unlock()
}

func validatePutCallbackBinding(clients *domain.CallbackClientRegistry, requestID, key string, in *PutCallbackBindingInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(requestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if !clients.Supports(in.Client) {
		return domain.Invalid("unsupported callback client")
	}
	canonicalConv, ok := clients.NormalizeConversationID(in.Client, in.ConversationID)
	if !ok {
		return domain.Invalid("invalid conversation_id for callback client")
	}
	in.ConversationID = canonicalConv
	if in.ExpectedVersion != nil && *in.ExpectedVersion < 0 {
		return domain.Invalid("non-negative expected_version required")
	}
	return nil
}

func checkCallbackBindingPutVersion(hasLatest bool, latest domain.CallbackBinding, expected *int64) error {
	if expected == nil {
		return nil
	}
	if *expected == 0 {
		if hasLatest {
			return &domain.Error{Code: "conflict", Message: "callback binding already exists", CurrentVersion: latest.Version}
		}
		return nil
	}
	if !hasLatest {
		return &domain.Error{Code: "conflict", Message: "callback binding does not exist", CurrentVersion: 0}
	}
	if *expected != latest.Version {
		return &domain.Error{Code: "conflict", Message: "version conflict", CurrentVersion: latest.Version}
	}
	return nil
}

func insertCallbackBindingTx(ctx context.Context, tx *sql.Tx, req domain.Request, in PutCallbackBindingInput, version int64, now string) (domain.CallbackBinding, error) {
	b := domain.CallbackBinding{
		ID:             uuid.NewV4().String(),
		RequestID:      req.ID,
		ProjectID:      req.ProjectID,
		Client:         in.Client,
		ConversationID: in.ConversationID,
		Status:         domain.CallbackBindingActive,
		Version:        version,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO request_callback_bindings(
 id,request_id,project_id,client,conversation_id,status,version,created_at,updated_at,revoked_at
) VALUES(?,?,?,?,?,?,?,?,?,NULL)`,
		b.ID, b.RequestID, b.ProjectID, b.Client, b.ConversationID, b.Status, b.Version, b.CreatedAt, b.UpdatedAt)
	return b, err
}

func hasDispatchingCallbackForRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM request_callbacks WHERE request_id=? AND state='dispatching')",
		requestID).Scan(&exists)
	return exists, err
}

func linkSupersededCallbacksToReplacementTx(ctx context.Context, tx *sql.Tx, oldBindingID, newBindingID string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks
 SET replacement_callback_id = (
  SELECT r.id FROM request_callbacks r
  WHERE r.binding_id=? AND r.kind=request_callbacks.kind AND r.source_id=request_callbacks.source_id AND r.state='pending'
  LIMIT 1
 )
 WHERE binding_id=? AND state='superseded' AND replacement_callback_id=''
   AND EXISTS (
    SELECT 1 FROM request_callbacks r
    WHERE r.binding_id=? AND r.kind=request_callbacks.kind AND r.source_id=request_callbacks.source_id AND r.state='pending'
   )`,
		newBindingID, oldBindingID, newBindingID)
	return err
}

func replaceCallbackBindingTargetTx(ctx context.Context, tx *sql.Tx, req domain.Request, latest domain.CallbackBinding, in PutCallbackBindingInput, now string) (domain.CallbackBinding, error) {
	dispatching, err := hasDispatchingCallbackForRequestTx(ctx, tx, req.ID)
	if err != nil {
		return domain.CallbackBinding{}, err
	}
	if dispatching {
		return domain.CallbackBinding{}, domain.Conflict("cannot change callback binding while a callback attempt is dispatching; wait for the attempt to finish or resolve it to unknown first")
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_callback_bindings SET status='revoked', revoked_at=?, updated_at=? WHERE id=? AND status='active'",
		now, now, latest.ID); err != nil {
		return domain.CallbackBinding{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks
 SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE binding_id=? AND state IN ('pending','accepted')`,
		now, domain.CallbackSupersededBindingChanged, now, latest.ID); err != nil {
		return domain.CallbackBinding{}, err
	}
	return insertCallbackBindingTx(ctx, tx, req, in, latest.Version+1, now)
}

func applyCallbackBindingPutTx(ctx context.Context, tx *sql.Tx, req domain.Request, latest domain.CallbackBinding, hasLatest bool, in PutCallbackBindingInput, now string) (domain.CallbackBinding, error) {
	if hasLatest && latest.Status == domain.CallbackBindingActive {
		if latest.Client == in.Client && latest.ConversationID == in.ConversationID {
			return latest, nil
		}
		if in.ExpectedVersion == nil {
			return domain.CallbackBinding{}, &domain.Error{
				Code:           "conflict",
				Message:        "active callback binding exists for another target; provide expected_version or delete first",
				CurrentVersion: latest.Version,
			}
		}
		return replaceCallbackBindingTargetTx(ctx, tx, req, latest, in, now)
	}
	dispatching, err := hasDispatchingCallbackForRequestTx(ctx, tx, req.ID)
	if err != nil {
		return domain.CallbackBinding{}, err
	}
	if dispatching {
		return domain.CallbackBinding{}, domain.Conflict("cannot change callback binding while a callback attempt is dispatching; wait for the attempt to finish or resolve it to unknown first")
	}
	nextVersion := int64(1)
	if hasLatest {
		nextVersion = latest.Version + 1
	}
	return insertCallbackBindingTx(ctx, tx, req, in, nextVersion, now)
}

// PutCallbackBinding creates or updates an explicit post-turn callback binding
// from requestID to a concrete external conversation address validated by the
// registered client and atomically materializes any currently open attention
// items (or completion) without duplicates.
func (s *Store) PutCallbackBinding(ctx context.Context, requestID, key string, in PutCallbackBindingInput) (Result, error) {
	clients := s.CallbackClients()
	if err := validatePutCallbackBinding(clients, requestID, key, &in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := callbackMutation("put_binding", key, struct {
		RequestID string
		Input     PutCallbackBindingInput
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
	latest, hasLatest, err := loadLatestCallbackBindingTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	if err := checkCallbackBindingPutVersion(hasLatest, latest, in.ExpectedVersion); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	binding, err := applyCallbackBindingPutTx(ctx, tx, req, latest, hasLatest, in, now)
	if err != nil {
		return Result{}, err
	}
	if err := materializeLateCallbackBindingTx(ctx, tx, clients, req, binding, now); err != nil {
		return Result{}, err
	}
	if hasLatest && latest.ID != binding.ID {
		if err := linkSupersededCallbacksToReplacementTx(ctx, tx, latest.ID, binding.ID); err != nil {
			return Result{}, err
		}
	}
	return commitNotificationResult(ctx, tx, m, 200, binding)
}

// GetCallbackBinding returns the latest callback binding (active or revoked) for requestID.
func (s *Store) GetCallbackBinding(ctx context.Context, requestID string) (domain.CallbackBinding, error) {
	if !observerUUID(requestID) {
		return domain.CallbackBinding{}, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.CallbackBinding{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := loadWorkRequestTx(ctx, tx, requestID); err != nil {
		return domain.CallbackBinding{}, err
	}
	b, found, err := loadLatestCallbackBindingTx(ctx, tx, requestID)
	if err != nil {
		return domain.CallbackBinding{}, err
	}
	if !found {
		return domain.CallbackBinding{}, &domain.Error{Code: "not_found", Message: "callback binding not found"}
	}
	return b, nil
}

// DeleteCallbackBinding revokes the active callback binding for requestID
// (rejecting with 409 while a callback attempt is dispatching) and supersedes
// pending and unacknowledged accepted callbacks while preserving
// processing/replied/unknown history.
func (s *Store) DeleteCallbackBinding(ctx context.Context, requestID, key string, expectedVersion *int64) (Result, error) {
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
	m := callbackMutation("delete_binding", key, struct {
		RequestID       string
		ExpectedVersion *int64
	}{requestID, expectedVersion})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if _, err := loadWorkRequestTx(ctx, tx, requestID); err != nil {
		return Result{}, err
	}
	latest, found, err := loadLatestCallbackBindingTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, &domain.Error{Code: "not_found", Message: "callback binding not found"}
	}
	if expectedVersion != nil && *expectedVersion != latest.Version {
		return Result{}, &domain.Error{Code: "conflict", Message: "version conflict", CurrentVersion: latest.Version}
	}
	if latest.Status != domain.CallbackBindingActive {
		return Result{}, domain.Conflict("callback binding already revoked")
	}
	dispatching, err := hasDispatchingCallbackForRequestTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	if dispatching {
		return Result{}, domain.Conflict("cannot revoke callback binding while a callback attempt is dispatching; wait for the attempt to finish or resolve it to unknown first")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	latest.Status = domain.CallbackBindingRevoked
	latest.Version++
	latest.UpdatedAt = now
	latest.RevokedAt = &now
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_callback_bindings SET status=?, version=?, updated_at=?, revoked_at=? WHERE id=? AND status='active'",
		latest.Status, latest.Version, latest.UpdatedAt, now, latest.ID); err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks
 SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE binding_id=? AND state IN ('pending','accepted')`,
		now, domain.CallbackSupersededBindingRevoked, now, latest.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, latest)
}

func lookupEventMetaTx(ctx context.Context, tx *sql.Tx, eventID, fallbackAt string) (int64, string, error) {
	if eventID == "" {
		return 0, fallbackAt, nil
	}
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return 0, fallbackAt, err
	}
	var seq int64
	var occurredAt string
	err = tx.QueryRowContext(ctx, "SELECT seq, occurred_at FROM request_events WHERE event_id=?", eventID).Scan(&seq, &occurredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fallbackAt, nil
	}
	if err != nil {
		return 0, "", err
	}
	return seq, occurredAt, nil
}

func candidateFromCallback(c domain.RequestCallback) callbackCandidate {
	return callbackCandidate{
		Kind:        c.Kind,
		SourceID:    c.SourceID,
		DecisionID:  c.DecisionID,
		BlockSource: c.BlockSource,
		Participant: c.Participant,
		ReviewID:    c.ReviewID,
		ReviewState: c.ReviewState,
		Revision:    c.Revision,
		EventID:     c.EventID,
	}
}

func insertCallbackIfAbsentReturningIDTx(ctx context.Context, tx *sql.Tx, b domain.CallbackBinding, cand callbackCandidate, now string) (string, bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
 SELECT 1 FROM request_callbacks
 WHERE request_id=? AND kind=? AND source_id=?
   AND state IN ('pending','dispatching','unknown','accepted','processing','replied','dismissed')
)`, b.RequestID, cand.Kind, cand.SourceID).Scan(&exists); err != nil {
		return "", false, err
	}
	if exists {
		return "", false, nil
	}
	evSeq, evAt, err := lookupEventMetaTx(ctx, tx, cand.EventID, now)
	if err != nil {
		return "", false, err
	}
	id := uuid.NewV4().String()
	_, err = tx.ExecContext(ctx,
		`INSERT INTO request_callbacks(
 id,request_id,project_id,binding_id,binding_version,client,conversation_id,
 kind,source_id,state,version,attempt_count,
 decision_id,block_source,participant,review_id,review_state,revision,
 event_id,event_seq,event_created_at,
 created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,'pending',1,0,?,?,?,?,?,?,?,?,?,?,?)`,
		id, b.RequestID, b.ProjectID, b.ID, b.Version, b.Client, b.ConversationID,
		cand.Kind, cand.SourceID,
		cand.DecisionID, cand.BlockSource, cand.Participant, cand.ReviewID, cand.ReviewState, cand.Revision,
		cand.EventID, evSeq, evAt,
		now, now)
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

func insertCallbackIfAbsentTx(ctx context.Context, tx *sql.Tx, b domain.CallbackBinding, cand callbackCandidate, now string) error {
	_, _, err := insertCallbackIfAbsentReturningIDTx(ctx, tx, b, cand, now)
	return err
}

func materializeCallbackForActiveBindingTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, requestID, now string, cand callbackCandidate) error {
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	b, found, err := loadActiveCallbackBindingTx(ctx, tx, requestID)
	if err != nil || !found || !clients.IsCanonicalConversationID(b.Client, b.ConversationID) {
		return err
	}
	return insertCallbackIfAbsentTx(ctx, tx, b, cand, now)
}

func materializeLateCallbackCompletedTx(ctx context.Context, tx *sql.Tx, req domain.Request, b domain.CallbackBinding, now string) error {
	evID, err := lookupLatestCompletedEventIDTx(ctx, tx, req.ID)
	if err != nil {
		return err
	}
	rev := ""
	if req.Result != nil {
		rev = req.Result.Revision
	}
	return insertCallbackIfAbsentTx(ctx, tx, b, callbackCandidate{
		Kind:     domain.CallbackKindRequestCompleted,
		SourceID: "request:" + req.ID,
		Revision: rev,
		EventID:  evID,
	}, now)
}

func materializeLateCallbackDecisionsTx(ctx context.Context, tx *sql.Tx, requestID string, b domain.CallbackBinding, now string) error {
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
		if err := insertCallbackIfAbsentTx(ctx, tx, b, callbackCandidate{
			Kind:       domain.CallbackKindDecisionRequested,
			SourceID:   "decision:" + decID,
			DecisionID: decID,
			EventID:    evID,
		}, now); err != nil {
			return err
		}
	}
	return nil
}

func materializeLateCallbackBlocksTx(ctx context.Context, tx *sql.Tx, requestID string, b domain.CallbackBinding, now string) error {
	blockedList, blockedSet, err := loadBlockedParticipantsTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	rvCand, rvActive, reviewCoversCoord, err := resolveActiveReviewBlockCandidateTx(ctx, tx, requestID, blockedSet)
	if err != nil {
		return err
	}
	if rvActive {
		if err := insertCallbackIfAbsentTx(ctx, tx, b, callbackCandidate{
			Kind:        domain.CallbackKindWorkBlocked,
			SourceID:    rvCand.SourceID,
			BlockSource: rvCand.BlockSource,
			Participant: rvCand.Participant,
			ReviewID:    rvCand.ReviewID,
			ReviewState: rvCand.ReviewState,
			EventID:     rvCand.EventID,
		}, now); err != nil {
			return err
		}
	}
	acCand, acActive, acceptanceCoversCoord, err := resolveActiveAcceptanceBlockCandidateTx(ctx, tx, requestID, blockedSet)
	if err != nil {
		return err
	}
	if acActive {
		if err := insertCallbackIfAbsentTx(ctx, tx, b, callbackCandidate{
			Kind:        domain.CallbackKindWorkBlocked,
			SourceID:    acCand.SourceID,
			BlockSource: acCand.BlockSource,
			Participant: acCand.Participant,
			EventID:     acCand.EventID,
		}, now); err != nil {
			return err
		}
	}
	for _, participant := range blockedList {
		if participant == domain.Coordinator && (reviewCoversCoord || acceptanceCoversCoord) {
			continue
		}
		sourceID, evID, err := resolveACPBlockSourceTx(ctx, tx, requestID, participant)
		if err != nil {
			return err
		}
		if err := insertCallbackIfAbsentTx(ctx, tx, b, callbackCandidate{
			Kind:        domain.CallbackKindWorkBlocked,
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

func materializeLateCallbackBindingTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, req domain.Request, b domain.CallbackBinding, now string) error {
	if !clients.IsCanonicalConversationID(b.Client, b.ConversationID) {
		return nil
	}
	switch req.State {
	case domain.RequestClosedExternal, domain.RequestPlanRejected:
		return nil
	case "done":
		return materializeLateCallbackCompletedTx(ctx, tx, req, b, now)
	}
	if err := materializeLateCallbackDecisionsTx(ctx, tx, req.ID, b, now); err != nil {
		return err
	}
	return materializeLateCallbackBlocksTx(ctx, tx, req.ID, b, now)
}

func supersedeDecisionCallbacksTx(ctx context.Context, tx *sql.Tx, requestID, decisionID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND decision_id=? AND state='pending'`,
		now, reason, now, requestID, domain.CallbackKindDecisionRequested, decisionID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_callbacks SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND decision_id=? AND state IN ('dispatching','unknown','accepted','processing') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.CallbackKindDecisionRequested, decisionID)
	return err
}

func supersedeParticipantBlockCallbacksTx(ctx context.Context, tx *sql.Tx, requestID, participant, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND participant=? AND state='pending'`,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, participant); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_callbacks SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND participant=? AND state IN ('dispatching','unknown','accepted','processing') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, participant)
	return err
}

func supersedeReviewBlockCallbacksTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND state='pending'`,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceReview); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_callbacks SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND state IN ('dispatching','unknown','accepted','processing') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceReview)
	return err
}

func supersedeAcceptanceBlockCallbacksTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string, participantlessOnly bool) error {
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	partClause := ""
	if participantlessOnly {
		partClause = " AND participant=''"
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND state='pending'`+partClause,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceAcceptanceCheck); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_callbacks SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND state IN ('dispatching','unknown','accepted','processing') AND superseded_at IS NULL`+partClause,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceAcceptanceCheck)
	return err
}

func supersedeRequestOpenCallbacksTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind IN (?,?) AND state='pending'`,
		now, reason, now, requestID, domain.CallbackKindDecisionRequested, domain.CallbackKindWorkBlocked); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_callbacks SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind IN (?,?) AND state IN ('dispatching','unknown','accepted','processing') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.CallbackKindDecisionRequested, domain.CallbackKindWorkBlocked)
	return err
}

func callbackSourceActiveTx(ctx context.Context, tx *sql.Tx, c domain.RequestCallback) (bool, error) {
	return notificationSourceActiveTx(ctx, tx, domain.RequestNotification{
		RequestID:   c.RequestID,
		Kind:        c.Kind,
		SourceID:    c.SourceID,
		DecisionID:  c.DecisionID,
		BlockSource: c.BlockSource,
		Participant: c.Participant,
		ReviewID:    c.ReviewID,
	})
}

func validateCallbackQuery(q *CallbackQuery) error {
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 500 {
		return domain.Invalid("invalid callback cursor or limit")
	}
	if q.RequestID != "" && !observerUUID(q.RequestID) {
		return domain.Invalid("canonical request_id UUID required")
	}
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return domain.Invalid("canonical project_id UUID required")
	}
	if q.BindingID != "" && !observerUUID(q.BindingID) {
		return domain.Invalid("canonical binding_id UUID required")
	}
	if q.State != "" && !domain.ValidCallbackState(q.State) {
		return domain.Invalid("invalid callback state")
	}
	if q.Kind != "" && !domain.ValidCallbackKind(q.Kind) {
		return domain.Invalid("invalid callback kind")
	}
	return nil
}

// ListCallbacks returns a bounded chronological page of durable request callbacks.
func (s *Store) ListCallbacks(ctx context.Context, q CallbackQuery) (CallbackPage, error) {
	page := CallbackPage{Callbacks: []domain.RequestCallback{}, NextAfter: q.After}
	if err := validateCallbackQuery(&q); err != nil {
		return page, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM metadata WHERE id=1").Scan(&page.InstanceID); err != nil {
		return page, err
	}
	query := "SELECT " + requestCallbackCols + " FROM request_callbacks c"
	args := []any{}
	if q.ActiveOnly {
		query += " JOIN request_callback_bindings b ON b.id = c.binding_id AND b.status = 'active'"
	}
	query += " WHERE c.seq > ?"
	args = append(args, q.After)
	if q.RequestID != "" {
		query += " AND c.request_id = ?"
		args = append(args, q.RequestID)
	}
	if q.ProjectID != "" {
		query += " AND c.project_id = ?"
		args = append(args, q.ProjectID)
	}
	if q.BindingID != "" {
		query += " AND c.binding_id = ?"
		args = append(args, q.BindingID)
	}
	if q.State != "" {
		query += " AND c.state = ?"
		args = append(args, q.State)
	}
	if q.Kind != "" {
		query += " AND c.kind = ?"
		args = append(args, q.Kind)
	}
	if q.ActiveOnly {
		query += " AND c.superseded_at IS NULL AND c.state NOT IN ('superseded','dismissed')"
	}
	query += " ORDER BY c.seq ASC LIMIT ?"
	args = append(args, q.Limit+1)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(page.Callbacks) == q.Limit {
			page.HasMore = true
			break
		}
		c, err := scanRequestCallback(rows)
		if err != nil {
			return page, err
		}
		page.Callbacks = append(page.Callbacks, c)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Callbacks) > 0 {
		page.NextAfter = page.Callbacks[len(page.Callbacks)-1].Seq
	}
	return page, nil
}

// GetCallbackPage returns one callback with bounded chronological attempt pagination and computed timing.
func (s *Store) GetCallbackPage(ctx context.Context, callbackID string, q CallbackDetailQuery) (domain.RequestCallbackDetail, error) {
	var detail domain.RequestCallbackDetail
	if !observerUUID(callbackID) {
		return detail, domain.Invalid("canonical callback UUID required")
	}
	if q.AttemptsAfter < 0 {
		return detail, domain.Invalid("non-negative attempts_after cursor required")
	}
	limit := q.AttemptsLimit
	if !q.HasAttemptsLimit && limit == 0 {
		limit = defaultCallbackAttemptsLimit
	}
	if limit < 0 || limit > maxCallbackAttemptsLimit {
		return detail, domain.Invalid("attempts_limit must be between 0 and 500")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return detail, err
	}
	defer func() { _ = tx.Rollback() }()
	cb, err := loadCallbackByIDTx(ctx, tx, callbackID)
	if err != nil {
		return detail, err
	}
	detail.Callback = cb
	detail.Timing = domain.ComputeCallbackTiming(cb)
	detail.Attempts = []domain.CallbackAttempt{}
	detail.NextAttemptsAfter = q.AttemptsAfter
	if limit == 0 {
		var hasMore bool
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM request_callback_attempts WHERE callback_id=? AND attempt_number>?)",
			callbackID, q.AttemptsAfter).Scan(&hasMore); err != nil {
			return detail, err
		}
		detail.HasMoreAttempts = hasMore
		return detail, nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id,callback_id,binding_id,conversation_id,attempt_number,receiver_id,state,client_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM request_callback_attempts WHERE callback_id=? AND attempt_number>? ORDER BY attempt_number ASC LIMIT ?`,
		callbackID, q.AttemptsAfter, limit+1)
	if err != nil {
		return detail, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(detail.Attempts) == limit {
			detail.HasMoreAttempts = true
			break
		}
		a, err := scanCallbackAttempt(rows)
		if err != nil {
			return detail, err
		}
		detail.Attempts = append(detail.Attempts, a)
	}
	if err := rows.Err(); err != nil {
		return detail, err
	}
	if len(detail.Attempts) > 0 {
		detail.NextAttemptsAfter = detail.Attempts[len(detail.Attempts)-1].AttemptNumber
	}
	return detail, nil
}

func validateClaimCallbackInput(callbackID, key string, in *ClaimCallbackInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(callbackID) {
		return domain.Invalid("canonical callback UUID required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if !observerUUID(in.BindingID) {
		return domain.Invalid("canonical binding_id UUID required")
	}
	if !domain.ValidCallbackConversationID(in.ConversationID) {
		return domain.Invalid("invalid conversation_id")
	}
	if !domain.ValidReceiverID(in.ReceiverID) {
		return domain.Invalid("invalid receiver_id")
	}
	return nil
}

func checkCallbackClaimEligibilityTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c domain.RequestCallback, in ClaimCallbackInput) error {
	if err := domain.CheckVersion(in.ExpectedVersion, c.Version); err != nil {
		return err
	}
	if c.State != domain.CallbackStatePending {
		return domain.Conflict("callback is not pending")
	}
	if c.SupersededAt != nil {
		return domain.Conflict("callback is already superseded")
	}
	if !clients.Supports(c.Client) {
		return domain.Conflict("unsupported callback client")
	}
	if !clients.IsCanonicalConversationID(c.Client, c.ConversationID) {
		return domain.Conflict("invalid conversation_id for callback client")
	}
	if c.BindingID != in.BindingID || c.ConversationID != in.ConversationID {
		return domain.Conflict("callback binding target mismatch")
	}
	b, found, err := loadCallbackBindingByIDTx(ctx, tx, c.BindingID)
	if err != nil {
		return err
	}
	if !found || b.Status != domain.CallbackBindingActive || b.Client != c.Client || b.ConversationID != c.ConversationID || !clients.IsCanonicalConversationID(b.Client, b.ConversationID) {
		return domain.Conflict("callback binding is no longer active")
	}
	active, err := callbackSourceActiveTx(ctx, tx, c)
	if err != nil {
		return err
	}
	if !active {
		return domain.Conflict("callback source is no longer active")
	}
	var blockingID string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM request_callbacks
 WHERE client=? AND conversation_id=?
   AND (state='dispatching' OR (state='unknown' AND unknown_reason='daemon_restart'))
 LIMIT 1`, c.Client, c.ConversationID).Scan(&blockingID)
	if err == nil && blockingID != "" {
		return &domain.Error{
			Code:               "conflict",
			Message:            "target conversation is reserved by another callback",
			BlockingCallbackID: blockingID,
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// ClaimCallback atomically reserves a pending callback and its target conversation
// for a single dispatch attempt.
func (s *Store) ClaimCallback(ctx context.Context, callbackID, key string, in ClaimCallbackInput) (Result, error) {
	if err := validateClaimCallbackInput(callbackID, key, &in); err != nil {
		return Result{}, err
	}
	clients := s.CallbackClients()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	c, loadErr := loadCallbackByIDTx(ctx, tx, callbackID)
	if loadErr == nil && clients.Supports(c.Client) {
		canonicalConv, ok := clients.NormalizeConversationID(c.Client, in.ConversationID)
		if !ok {
			return Result{}, domain.Invalid("invalid conversation_id for callback client")
		}
		in.ConversationID = canonicalConv
	}
	m := callbackMutation("claim", key, struct {
		CallbackID string
		Input      ClaimCallbackInput
	}{callbackID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if loadErr != nil {
		return Result{}, loadErr
	}
	if err := checkCallbackClaimEligibilityTx(ctx, tx, clients, c, in); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	attempt := domain.CallbackAttempt{
		ID:             uuid.NewV4().String(),
		CallbackID:     c.ID,
		BindingID:      c.BindingID,
		ConversationID: c.ConversationID,
		AttemptNumber:  c.AttemptCount + 1,
		ReceiverID:     in.ReceiverID,
		State:          domain.CallbackAttemptDispatching,
		StartedAt:      now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO request_callback_attempts(
 id,callback_id,binding_id,conversation_id,attempt_number,receiver_id,state,started_at
) VALUES(?,?,?,?,?,?,?,?)`,
		attempt.ID, attempt.CallbackID, attempt.BindingID, attempt.ConversationID,
		attempt.AttemptNumber, attempt.ReceiverID, attempt.State, attempt.StartedAt); err != nil {
		return Result{}, err
	}
	c.State = domain.CallbackStateDispatching
	c.Version++
	c.AttemptCount = attempt.AttemptNumber
	c.ActiveAttemptID = attempt.ID
	c.LastAttemptAt = &now
	c.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks
 SET state=?, version=?, attempt_count=?, active_attempt_id=?, last_attempt_at=?, updated_at=?
 WHERE id=? AND state='pending'`,
		c.State, c.Version, c.AttemptCount, c.ActiveAttemptID, now, now, c.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, domain.CallbackClaimResult{Callback: c, Attempt: attempt})
}

func validateRecordCallbackAttemptInput(callbackID, attemptID, key string, in *RecordCallbackAttemptInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(callbackID) || !observerUUID(attemptID) {
		return domain.Invalid("canonical callback and attempt UUIDs required")
	}
	if !domain.ValidCallbackAttemptOutcome(in.Outcome) {
		return domain.Invalid("invalid attempt outcome")
	}
	if !domain.ValidCallbackClientRef(in.ClientRef) {
		return domain.Invalid("invalid client_ref")
	}
	return validateRecordCallbackAttemptOutcome(in)
}

func validateRecordCallbackAttemptOutcome(in *RecordCallbackAttemptInput) error {
	switch in.Outcome {
	case domain.CallbackAttemptRetryableFailure:
		if !domain.ValidCallbackFailureReason(in.FailureReason) || in.UnknownReason != "" || in.ClientRef != "" {
			return domain.Invalid("valid failure_reason required for retryable_failure")
		}
	case domain.CallbackAttemptUnsupportedClient:
		if in.FailureReason == "" {
			in.FailureReason = domain.CallbackFailureUnsupportedClient
		}
		if in.FailureReason != domain.CallbackFailureUnsupportedClient || in.UnknownReason != "" || in.ClientRef != "" {
			return domain.Invalid("unsupported_client outcome requires failure_reason unsupported_client")
		}
	case domain.CallbackAttemptUnknown:
		if in.FailureReason != "" || in.ClientRef != "" {
			return domain.Invalid("failure_reason and client_ref are invalid for unknown outcome")
		}
		if in.UnknownReason == "" {
			in.UnknownReason = domain.CallbackUnknownAmbiguousResponse
		}
		if !domain.ValidCallbackUnknownReason(in.UnknownReason) {
			return domain.Invalid("invalid unknown_reason")
		}
	case domain.CallbackAttemptAccepted:
		if in.FailureReason != "" || in.UnknownReason != "" {
			return domain.Invalid("failure_reason and unknown_reason are invalid for accepted outcome")
		}
	}
	return nil
}

// RecordCallbackAttempt closes an active dispatching attempt into accepted,
// retryable_failure, unsupported_client, or unknown.
func (s *Store) RecordCallbackAttempt(ctx context.Context, callbackID, attemptID, key string, in RecordCallbackAttemptInput) (Result, error) {
	if err := validateRecordCallbackAttemptInput(callbackID, attemptID, key, &in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := callbackMutation("record_attempt", key, struct {
		CallbackID string
		AttemptID  string
		Input      RecordCallbackAttemptInput
	}{callbackID, attemptID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	c, err := loadCallbackByIDTx(ctx, tx, callbackID)
	if err != nil {
		return Result{}, err
	}
	if c.State != domain.CallbackStateDispatching || c.ActiveAttemptID != attemptID {
		return Result{}, domain.Conflict("callback attempt is not active")
	}
	attempt, err := scanCallbackAttempt(tx.QueryRowContext(ctx,
		`SELECT id,callback_id,binding_id,conversation_id,attempt_number,receiver_id,state,client_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM request_callback_attempts WHERE id=? AND callback_id=?`, attemptID, callbackID))
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, &domain.Error{Code: "not_found", Message: "callback attempt not found"}
	}
	if err != nil {
		return Result{}, err
	}
	if attempt.State != domain.CallbackAttemptDispatching {
		return Result{}, domain.Conflict("callback attempt already finished")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	attempt.State = in.Outcome
	attempt.ClientRef = in.ClientRef
	attempt.FailureReason = in.FailureReason
	attempt.UnknownReason = in.UnknownReason
	attempt.FinishedAt = &now
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callback_attempts
 SET state=?, client_ref=?, failure_reason=?, unknown_reason=?, finished_at=?
 WHERE id=? AND callback_id=? AND state='dispatching'`,
		attempt.State, attempt.ClientRef, attempt.FailureReason, attempt.UnknownReason, now, attempt.ID, c.ID); err != nil {
		return Result{}, err
	}
	if err := applyCallbackAttemptOutcomeTx(ctx, tx, s.CallbackClients(), &c, in, now); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, domain.CallbackClaimResult{Callback: c, Attempt: attempt})
}

func applyCallbackAttemptOutcomeTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c *domain.RequestCallback, in RecordCallbackAttemptInput, now string) error {
	c.ActiveAttemptID = ""
	c.Version++
	c.UpdatedAt = now
	handoffToActive := false
	switch in.Outcome {
	case domain.CallbackAttemptAccepted:
		c.State = domain.CallbackStateAccepted
		c.AcceptedAt = &now
		c.ClientRef = in.ClientRef
		c.LastFailureReason = ""
		c.UnknownReason = ""
	case domain.CallbackAttemptUnknown:
		c.State = domain.CallbackStateUnknown
		c.UnknownReason = in.UnknownReason
	case domain.CallbackAttemptRetryableFailure, domain.CallbackAttemptUnsupportedClient:
		var err error
		handoffToActive, err = transitionCallbackRetryableFailureTx(ctx, tx, clients, c, in.FailureReason, now)
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks
 SET state=?, version=?, active_attempt_id='', client_ref=?, last_failure_reason=?, unknown_reason=?,
     accepted_at=?, superseded_at=?, superseded_reason=?, updated_at=?
 WHERE id=? AND state='dispatching'`,
		c.State, c.Version, c.ClientRef, c.LastFailureReason, c.UnknownReason,
		c.AcceptedAt, c.SupersededAt, c.SupersededReason, now, c.ID); err != nil {
		return err
	}
	if !handoffToActive {
		return nil
	}
	return handoffSupersededCallbackToActiveTx(ctx, tx, clients, c, now)
}

func transitionCallbackRetryableFailureTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c *domain.RequestCallback, failureReason, now string) (bool, error) {
	c.LastFailureReason = failureReason
	b, found, err := loadCallbackBindingByIDTx(ctx, tx, c.BindingID)
	if err != nil {
		return false, err
	}
	bindingActive := found && b.Status == domain.CallbackBindingActive &&
		b.Client == c.Client && b.ConversationID == c.ConversationID &&
		clients.IsCanonicalConversationID(c.Client, c.ConversationID)
	sourceActive, err := callbackSourceActiveTx(ctx, tx, *c)
	if err != nil {
		return false, err
	}
	if c.SupersededAt != nil || !sourceActive {
		c.State = domain.CallbackStateSuperseded
		if c.SupersededAt == nil {
			c.SupersededAt = &now
		}
		if c.SupersededReason == "" {
			c.SupersededReason = domain.CallbackSupersededSourceInactive
		}
		return false, nil
	}
	if bindingActive {
		c.State = domain.CallbackStatePending
		return false, nil
	}
	activeB, hasActive, err := loadActiveCallbackBindingTx(ctx, tx, c.RequestID)
	if err != nil {
		return false, err
	}
	c.State = domain.CallbackStateSuperseded
	c.SupersededAt = &now
	if hasActive && (activeB.Client != c.Client || activeB.ConversationID != c.ConversationID) {
		c.SupersededReason = domain.CallbackSupersededBindingChanged
	} else {
		c.SupersededReason = domain.CallbackSupersededBindingRevoked
	}
	return hasActive && clients.IsCanonicalConversationID(activeB.Client, activeB.ConversationID), nil
}

func handoffSupersededCallbackToActiveTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c *domain.RequestCallback, now string) error {
	activeB, hasActive, err := loadActiveCallbackBindingTx(ctx, tx, c.RequestID)
	if err != nil || !hasActive || !clients.IsCanonicalConversationID(activeB.Client, activeB.ConversationID) {
		return err
	}
	repID, inserted, err := insertCallbackIfAbsentReturningIDTx(ctx, tx, activeB, candidateFromCallback(*c), now)
	if err != nil || !inserted || repID == "" {
		return err
	}
	c.ReplacementCallbackID = repID
	_, err = tx.ExecContext(ctx, "UPDATE request_callbacks SET replacement_callback_id=? WHERE id=?", repID, c.ID)
	return err
}

func checkCallbackBindingStillActiveTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c domain.RequestCallback) error {
	b, found, err := loadCallbackBindingByIDTx(ctx, tx, c.BindingID)
	if err != nil {
		return err
	}
	if !found || b.Status != domain.CallbackBindingActive || b.Client != c.Client || b.ConversationID != c.ConversationID || !clients.IsCanonicalConversationID(b.Client, b.ConversationID) {
		return domain.Conflict("callback binding is no longer active")
	}
	return nil
}

// AckCallbackProcessing explicitly records that the initiator confirmed starting
// to process an accepted callback (accepted -> processing, setting processing_confirmed_at).
func (s *Store) AckCallbackProcessing(ctx context.Context, callbackID, key string, in AckCallbackInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(callbackID) {
		return Result{}, domain.Invalid("canonical callback UUID required")
	}
	if in.ExpectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := callbackMutation("ack", key, struct {
		CallbackID string
		Input      AckCallbackInput
	}{callbackID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	c, err := loadCallbackByIDTx(ctx, tx, callbackID)
	if err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, c.Version); err != nil {
		return Result{}, err
	}
	if c.State != domain.CallbackStateAccepted {
		return Result{}, domain.Conflict("only accepted callbacks can be acknowledged for processing")
	}
	if c.SupersededAt != nil {
		return Result{}, domain.Conflict("callback is already superseded")
	}
	if err := checkCallbackBindingStillActiveTx(ctx, tx, s.CallbackClients(), c); err != nil {
		return Result{}, err
	}
	active, err := callbackSourceActiveTx(ctx, tx, c)
	if err != nil {
		return Result{}, err
	}
	if !active {
		return Result{}, domain.Conflict("callback source is no longer active")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	c.State = domain.CallbackStateProcessing
	c.Version++
	c.ProcessingConfirmedAt = &now
	c.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_callbacks SET state=?, version=?, processing_confirmed_at=?, updated_at=? WHERE id=? AND state='accepted'",
		c.State, c.Version, now, now, c.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, c)
}

// ConfirmCallbackReply explicitly records that the initiator delivered the one
// reply in the original dialogue (processing or accepted -> replied, setting replied_at
// without fabricating processing_confirmed_at if ack was skipped).
func (s *Store) ConfirmCallbackReply(ctx context.Context, callbackID, key string, in ConfirmCallbackReplyInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(callbackID) {
		return Result{}, domain.Invalid("canonical callback UUID required")
	}
	if in.ExpectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := callbackMutation("confirm_reply", key, struct {
		CallbackID string
		Input      ConfirmCallbackReplyInput
	}{callbackID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	c, err := loadCallbackByIDTx(ctx, tx, callbackID)
	if err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, c.Version); err != nil {
		return Result{}, err
	}
	if c.State != domain.CallbackStateProcessing && c.State != domain.CallbackStateAccepted {
		return Result{}, domain.Conflict("only accepted or processing callbacks can confirm reply")
	}
	if c.State == domain.CallbackStateAccepted {
		if c.SupersededAt != nil {
			return Result{}, domain.Conflict("callback is already superseded")
		}
		if err := checkCallbackBindingStillActiveTx(ctx, tx, s.CallbackClients(), c); err != nil {
			return Result{}, err
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	c.State = domain.CallbackStateReplied
	c.Version++
	c.RepliedAt = &now
	c.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_callbacks SET state=?, version=?, replied_at=?, updated_at=? WHERE id=? AND state IN ('accepted','processing')",
		c.State, c.Version, now, now, c.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, c)
}

// ResolveCallback explicitly fences a stuck dispatching callback to unknown or
// resolves an unknown callback to pending, accepted, processing, replied, or dismissed.
func (s *Store) ResolveCallback(ctx context.Context, callbackID, key string, in ResolveCallbackInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(callbackID) {
		return Result{}, domain.Invalid("canonical callback UUID required")
	}
	if !domain.ValidCallbackResolveAction(in.Action) {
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
	m := callbackMutation("resolve", key, struct {
		CallbackID string
		Input      ResolveCallbackInput
	}{callbackID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	c, err := loadCallbackByIDTx(ctx, tx, callbackID)
	if err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, c.Version); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	switch c.State {
	case domain.CallbackStateDispatching:
		if err := resolveDispatchingCallbackTx(ctx, tx, &c, in.Action, now); err != nil {
			return Result{}, err
		}
	case domain.CallbackStateUnknown:
		if err := resolveUnknownCallbackTx(ctx, tx, s.CallbackClients(), &c, in.Action, now); err != nil {
			return Result{}, err
		}
	default:
		return Result{}, domain.Conflict("callback cannot be resolved from current state")
	}
	return commitNotificationResult(ctx, tx, m, 200, c)
}

func resolveDispatchingCallbackTx(ctx context.Context, tx *sql.Tx, c *domain.RequestCallback, action, now string) error {
	if action != domain.CallbackResolveUnknown {
		return domain.Conflict("dispatching callback must transition to unknown first")
	}
	if c.ActiveAttemptID != "" {
		if _, err := tx.ExecContext(ctx,
			"UPDATE request_callback_attempts SET state='unknown', unknown_reason=?, finished_at=? WHERE id=? AND callback_id=? AND state='dispatching'",
			domain.CallbackUnknownAbandonedAttempt, now, c.ActiveAttemptID, c.ID); err != nil {
			return err
		}
	}
	c.State = domain.CallbackStateUnknown
	c.ActiveAttemptID = ""
	c.UnknownReason = domain.CallbackUnknownAbandonedAttempt
	c.Version++
	c.UpdatedAt = now
	_, err := tx.ExecContext(ctx,
		"UPDATE request_callbacks SET state=?, active_attempt_id='', unknown_reason=?, version=?, updated_at=? WHERE id=? AND state='dispatching'",
		c.State, c.UnknownReason, c.Version, now, c.ID)
	return err
}

func markUnknownCallbackAttemptsResolvedTx(ctx context.Context, tx *sql.Tx, callbackID, action, now string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE request_callback_attempts
 SET resolution=?, resolved_at=?
 WHERE callback_id=? AND state='unknown' AND resolved_at IS NULL`,
		action, now, callbackID)
	return err
}

func checkCallbackResolvableToAcceptedTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c domain.RequestCallback) error {
	if c.SupersededAt != nil {
		return domain.Conflict("cannot resolve obsolete callback to accepted")
	}
	if err := checkCallbackBindingStillActiveTx(ctx, tx, clients, c); err != nil {
		return err
	}
	active, err := callbackSourceActiveTx(ctx, tx, c)
	if err != nil {
		return err
	}
	if !active {
		return domain.Conflict("callback source is no longer active")
	}
	return nil
}

func resolveUnknownCallbackTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c *domain.RequestCallback, action, now string) error {
	switch action {
	case domain.CallbackResolveUnknown:
		return domain.Conflict("callback is already in unknown state")
	case domain.CallbackResolvePending:
		return resolveUnknownCallbackPendingTx(ctx, tx, clients, c, now)
	case domain.CallbackResolveAccepted:
		if err := checkCallbackResolvableToAcceptedTx(ctx, tx, clients, *c); err != nil {
			return err
		}
		c.State = domain.CallbackStateAccepted
		if c.AcceptedAt == nil {
			c.AcceptedAt = &now
		}
	case domain.CallbackResolveProcessing:
		c.State = domain.CallbackStateProcessing
		if c.ProcessingConfirmedAt == nil {
			c.ProcessingConfirmedAt = &now
		}
	case domain.CallbackResolveReplied:
		c.State = domain.CallbackStateReplied
		if c.RepliedAt == nil {
			c.RepliedAt = &now
		}
	case domain.CallbackResolveDismissed:
		c.State = domain.CallbackStateDismissed
		c.DismissedAt = &now
	default:
		return domain.Invalid("invalid resolve action")
	}
	c.UnknownReason = ""
	c.Resolution = action
	c.ResolvedAt = &now
	c.Version++
	c.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, accepted_at=?, processing_confirmed_at=?, replied_at=?, dismissed_at=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
		c.State, c.Resolution, now, c.AcceptedAt, c.ProcessingConfirmedAt, c.RepliedAt, c.DismissedAt, c.Version, now, c.ID); err != nil {
		return err
	}
	return markUnknownCallbackAttemptsResolvedTx(ctx, tx, c.ID, action, now)
}

func resolveUnknownCallbackPendingTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c *domain.RequestCallback, now string) error {
	if c.SupersededAt != nil {
		return domain.Conflict("cannot requeue obsolete callback")
	}
	active, err := callbackSourceActiveTx(ctx, tx, *c)
	if err != nil {
		return err
	}
	if !active {
		return domain.Conflict("callback source is no longer active")
	}
	origB, found, err := loadCallbackBindingByIDTx(ctx, tx, c.BindingID)
	if err != nil {
		return err
	}
	if found && origB.Status == domain.CallbackBindingActive && origB.Client == c.Client && origB.ConversationID == c.ConversationID {
		if !clients.IsCanonicalConversationID(c.Client, c.ConversationID) {
			return domain.Conflict("unsupported callback client or invalid conversation_id; rebind to a supported client first")
		}
		c.State = domain.CallbackStatePending
		c.UnknownReason = ""
		c.Resolution = domain.CallbackResolvePending
		c.ResolvedAt = &now
		c.Version++
		c.UpdatedAt = now
		if _, err := tx.ExecContext(ctx,
			`UPDATE request_callbacks
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
			c.State, c.Resolution, now, c.Version, now, c.ID); err != nil {
			return err
		}
		return markUnknownCallbackAttemptsResolvedTx(ctx, tx, c.ID, domain.CallbackResolvePending, now)
	}
	return resolveUnknownCallbackOnRevokedBindingTx(ctx, tx, clients, c, now)
}

func resolveUnknownCallbackOnRevokedBindingTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, c *domain.RequestCallback, now string) error {
	activeB, hasActive, err := loadActiveCallbackBindingTx(ctx, tx, c.RequestID)
	if err != nil {
		return err
	}
	if !hasActive {
		return domain.Conflict("no active callback binding for request")
	}
	if !clients.Supports(activeB.Client) {
		return domain.Conflict("active callback binding uses unsupported client")
	}
	if !clients.IsCanonicalConversationID(activeB.Client, activeB.ConversationID) {
		return domain.Conflict("active callback binding has invalid conversation_id")
	}
	var dupExists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
 SELECT 1 FROM request_callbacks
 WHERE request_id=? AND kind=? AND source_id=? AND id!=?
   AND state IN ('pending','dispatching','unknown','accepted','processing','replied','dismissed')
)`, c.RequestID, c.Kind, c.SourceID, c.ID).Scan(&dupExists); err != nil {
		return err
	}
	if dupExists {
		return domain.Conflict("another callback already exists for this source")
	}
	reason := domain.CallbackSupersededBindingRevoked
	if activeB.Client != c.Client || activeB.ConversationID != c.ConversationID {
		reason = domain.CallbackSupersededBindingChanged
	}
	c.State = domain.CallbackStateSuperseded
	c.UnknownReason = ""
	c.Resolution = domain.CallbackResolvePending
	c.ResolvedAt = &now
	c.SupersededAt = &now
	c.SupersededReason = reason
	c.Version++
	c.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, superseded_at=?, superseded_reason=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
		c.State, c.Resolution, now, now, c.SupersededReason, c.Version, now, c.ID); err != nil {
		return err
	}
	if err := markUnknownCallbackAttemptsResolvedTx(ctx, tx, c.ID, domain.CallbackResolvePending, now); err != nil {
		return err
	}
	repID, inserted, err := insertCallbackIfAbsentReturningIDTx(ctx, tx, activeB, candidateFromCallback(*c), now)
	if err != nil {
		return err
	}
	if !inserted || repID == "" {
		return domain.Conflict("another callback already exists for this source")
	}
	c.ReplacementCallbackID = repID
	_, err = tx.ExecContext(ctx, "UPDATE request_callbacks SET replacement_callback_id=? WHERE id=?", repID, c.ID)
	return err
}

// RecoverCallbacks reconciles any dispatching callback attempts left open across
// a daemon crash or restart into unknown (daemon_restart) without blind retries.
func (s *Store) RecoverCallbacks(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_callback_attempts SET state='unknown', unknown_reason=?, finished_at=? WHERE state='dispatching'",
		domain.CallbackUnknownDaemonRestart, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE request_callbacks SET state='unknown', active_attempt_id='', unknown_reason=?, version=version+1, updated_at=? WHERE state='dispatching'",
		domain.CallbackUnknownDaemonRestart, now); err != nil {
		return err
	}
	return tx.Commit()
}
