package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	projectDeliveryPolicyMethod  = "PROJECT_DELIVERY_POLICY"
	requestDeliveryPolicyMethod  = "REQUEST_DELIVERY_POLICY"
	revisionDeliveryMethod       = "REQUEST_DELIVERY"
	deliveryReceiptPendingStatus = 0
)

// SetProjectDeliveryPolicyInput updates owner-configured project delivery permissions.
type SetProjectDeliveryPolicyInput struct {
	ExpectedVersion   int64 `json:"expected_version"`
	PublishBranch     *bool `json:"publish_branch,omitempty"`
	CreatePullRequest *bool `json:"create_pull_request,omitempty"`
	MergeTargetBranch *bool `json:"merge_target_branch,omitempty"`
	Release           *bool `json:"release,omitempty"`
}

// Patch converts the input into a domain permission patch.
func (in SetProjectDeliveryPolicyInput) Patch() domain.DeliveryPermissionsPatch {
	return domain.DeliveryPermissionsPatch{
		PublishBranch:     in.PublishBranch,
		CreatePullRequest: in.CreatePullRequest,
		MergeTargetBranch: in.MergeTargetBranch,
		Release:           in.Release,
	}
}

// SetRequestDeliveryPolicyInput updates owner-configured per-request delivery narrowing.
type SetRequestDeliveryPolicyInput struct {
	ExpectedVersion   int64 `json:"expected_version"`
	PublishBranch     *bool `json:"publish_branch,omitempty"`
	CreatePullRequest *bool `json:"create_pull_request,omitempty"`
	MergeTargetBranch *bool `json:"merge_target_branch,omitempty"`
	Release           *bool `json:"release,omitempty"`
}

// Patch converts the input into a domain permission patch.
func (in SetRequestDeliveryPolicyInput) Patch() domain.DeliveryPermissionsPatch {
	return domain.DeliveryPermissionsPatch{
		PublishBranch:     in.PublishBranch,
		CreatePullRequest: in.CreatePullRequest,
		MergeTargetBranch: in.MergeTargetBranch,
		Release:           in.Release,
	}
}

// PrepareRevisionDeliveryInput validates delivery preconditions before live Git verification.
type PrepareRevisionDeliveryInput struct {
	RequestID        string
	IdempotencyKey   string
	Action           domain.DeliveryAction
	ExpectedRevision string
}

// RevisionDeliveryPlan carries verified database preconditions into live Git verification.
type RevisionDeliveryPlan struct {
	Replay           *Result
	RequestID        string
	ProjectID        string
	ProjectRoot      string
	Action           domain.DeliveryAction
	VerifiedRevision string
	Workspace        RequestWorkspace
	Cards            []domain.VerifiedCard
	Policy           domain.RequestDeliveryPolicy
}

// BeginRevisionDeliveryInput rechecks preconditions and writes an in_progress
// delivery claim atomically before invoking any external target.
type BeginRevisionDeliveryInput struct {
	RequestID         string
	IdempotencyKey    string
	Action            domain.DeliveryAction
	ExpectedRevision  string
	ExpectedWorkspace RequestWorkspace
}

// ClaimedRevisionDelivery is the committed write-ahead claim returned before target invocation.
type ClaimedRevisionDelivery struct {
	Replay   *Result
	Delivery domain.RevisionDelivery
	Attempt  domain.RevisionDeliveryAttempt
	Cards    []domain.VerifiedCard
	Policy   domain.RequestDeliveryPolicy
}

// FinishRevisionDeliveryInput records the observed result of an in_progress attempt.
type FinishRevisionDeliveryInput struct {
	State          string
	ExternalRef    string
	OutcomeSummary string
	FailureReason  string
	UnknownReason  string
}

// ResolveRevisionDeliveryInput records an owner's manual reconciliation of an unknown outcome.
type ResolveRevisionDeliveryInput struct {
	ExpectedVersion int64  `json:"expected_version"`
	Resolution      string `json:"resolution"`
	Reason          string `json:"reason"`
	ExternalRef     string `json:"external_ref,omitempty"`
}

// RevisionDeliveryPage is a paginated chronological slice of durable delivery records.
type RevisionDeliveryPage struct {
	InstanceID string                    `json:"instance_id"`
	Deliveries []domain.RevisionDelivery `json:"deliveries"`
	NextAfter  int64                     `json:"next_after"`
	HasMore    bool                      `json:"has_more"`
}

var deliveryPolicySchemaQueries = []string{
	"SELECT project_id,publish_branch,create_pull_request,merge_target_branch,allow_release,version,updated_at FROM project_delivery_policies LIMIT 0",
	"SELECT request_id,project_id,publish_branch,create_pull_request,merge_target_branch,allow_release,version,updated_at FROM request_delivery_policies LIMIT 0",
	"SELECT seq,id,request_id,project_id,idempotency_key,request_path,request_hash,action,verified_revision,base_revision,branch,state,version,attempt_count,active_attempt_id,project_policy_version,request_limit_version,external_ref,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,created_at,updated_at,finished_at,resolved_at FROM request_deliveries LIMIT 0",
	"SELECT id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at FROM request_delivery_attempts LIMIT 0",
}

func (s *Store) lockDeliveryPolicy(ctx context.Context, projectID string) (func(), error) {
	s.deliveryPolicyMu.Lock()
	if s.deliveryPolicyLocks == nil {
		s.deliveryPolicyLocks = make(map[string]chan struct{})
	}
	slot := s.deliveryPolicyLocks[projectID]
	if slot == nil {
		slot = make(chan struct{}, 1)
		s.deliveryPolicyLocks[projectID] = slot
	}
	s.deliveryPolicyMu.Unlock()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// WithDeliveryPolicyLock serializes final delivery authorization and target
// dispatch with project and request delivery-policy mutations for projectID
// without holding an open SQLite transaction while fn runs.
func (s *Store) WithDeliveryPolicyLock(ctx context.Context, projectID string, fn func() error) error {
	unlock, err := s.lockDeliveryPolicy(ctx, projectID)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

func migrateDeliveryPolicy(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 19 {
		if _, err := tx.ExecContext(ctx, deliveryPolicySchema); err != nil {
			return fmt.Errorf("upgrade delivery policy schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, deliveryPolicySchemaQueries, "invalid delivery policy schema")
}

// ProjectDeliveryPolicy returns the current owner-configured delivery policy
// for projectID, defaulting to all-false (local-only) when unset.
func (s *Store) ProjectDeliveryPolicy(ctx context.Context, projectID string) (domain.ProjectDeliveryPolicy, error) {
	if !observerUUID(projectID) {
		return domain.ProjectDeliveryPolicy{}, domain.Invalid("canonical project UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.ProjectDeliveryPolicy{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureProjectExistsTx(ctx, tx, projectID); err != nil {
		return domain.ProjectDeliveryPolicy{}, err
	}
	policy, err := loadProjectDeliveryPolicyTx(ctx, tx, projectID)
	if err != nil {
		return domain.ProjectDeliveryPolicy{}, err
	}
	return policy, tx.Commit()
}

// SetProjectDeliveryPolicy atomically updates a project's owner-configured
// delivery permissions with optimistic concurrency and idempotency.
func (s *Store) SetProjectDeliveryPolicy(ctx context.Context, projectID, key string, in SetProjectDeliveryPolicyInput) (Result, error) {
	if !observerUUID(projectID) {
		return Result{}, domain.Invalid("canonical project UUID required")
	}
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if in.ExpectedVersion < 0 {
		return Result{}, domain.Invalid("non-negative expected_version required")
	}
	patch := in.Patch()
	if patch.IsEmpty() {
		return Result{}, domain.Invalid("at least one delivery permission field required")
	}

	unlock, err := s.lockDeliveryPolicy(ctx, projectID)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := Mutation{
		Key:    key,
		Method: projectDeliveryPolicyMethod,
		Path:   "/v1/projects/" + projectID + "/delivery-policy",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	if err := ensureWritableProjectTx(ctx, tx, projectID); err != nil {
		return Result{}, err
	}
	current, err := loadProjectDeliveryPolicyTx(ctx, tx, projectID)
	if err != nil {
		return Result{}, err
	}
	if err := checkPolicyVersion(in.ExpectedVersion, current.Version); err != nil {
		return Result{}, err
	}

	nextPerms := patch.ApplyToProject(current.Permissions)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	nextVersion := current.Version
	nextUpdated := current.UpdatedAt
	if current.Version == 0 || nextPerms != current.Permissions {
		nextVersion = current.Version + 1
		nextUpdated = now
		if err := upsertProjectDeliveryPolicyTx(ctx, tx, projectID, nextPerms, nextVersion, nextUpdated); err != nil {
			return Result{}, err
		}
	}

	out := domain.ProjectDeliveryPolicy{
		ProjectID:                      projectID,
		Permissions:                    nextPerms,
		Version:                        nextVersion,
		UpdatedAt:                      nextUpdated,
		RuntimeExternalDeliveryEnabled: false,
		RuntimeDeliveryScope:           domain.RuntimeDeliveryScopeLocal,
	}
	body, err := json.Marshal(out)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

// RequestDeliveryPolicy returns the current effective delivery policy for
// requestID, combining the project's live policy with any request narrowing.
func (s *Store) RequestDeliveryPolicy(ctx context.Context, requestID string) (domain.RequestDeliveryPolicy, error) {
	if !observerUUID(requestID) {
		return domain.RequestDeliveryPolicy{}, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RequestDeliveryPolicy{}, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return domain.RequestDeliveryPolicy{}, err
	}
	policy, err := loadRequestDeliveryPolicyTx(ctx, tx, req.ID, req.ProjectID)
	if err != nil {
		return domain.RequestDeliveryPolicy{}, err
	}
	return policy, tx.Commit()
}

func validateSetRequestDeliveryPolicyInput(requestID, key string, in SetRequestDeliveryPolicyInput) (domain.DeliveryPermissionsPatch, error) {
	if !observerUUID(requestID) {
		return domain.DeliveryPermissionsPatch{}, domain.Invalid("canonical request UUID required")
	}
	if !observerUUID(key) {
		return domain.DeliveryPermissionsPatch{}, domain.Invalid("canonical idempotency UUID required")
	}
	if in.ExpectedVersion < 0 {
		return domain.DeliveryPermissionsPatch{}, domain.Invalid("non-negative expected_version required")
	}
	patch := in.Patch()
	if patch.IsEmpty() {
		return domain.DeliveryPermissionsPatch{}, domain.Invalid("at least one delivery permission field required")
	}
	return patch, nil
}

// SetRequestDeliveryPolicy updates per-request delivery narrowing. Any attempt
// to allow an action currently disallowed by the project is rejected.
func (s *Store) SetRequestDeliveryPolicy(ctx context.Context, requestID, key string, in SetRequestDeliveryPolicyInput) (Result, error) {
	patch, err := validateSetRequestDeliveryPolicyInput(requestID, key, in)
	if err != nil {
		return Result{}, err
	}

	var projectID string
	if err := s.db.QueryRowContext(ctx, "SELECT project_id FROM work_requests WHERE id=?", requestID).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Result{}, &domain.Error{Code: "not_found", Message: "request resource not found"}
		}
		return Result{}, err
	}
	unlock, err := s.lockDeliveryPolicy(ctx, projectID)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := Mutation{
		Key:    key,
		Method: requestDeliveryPolicyMethod,
		Path:   "/acp/v1/requests/" + requestID + "/delivery-policy",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return Result{}, err
	}
	if err := ensureWritableProjectTx(ctx, tx, req.ProjectID); err != nil {
		return Result{}, err
	}
	current, err := loadRequestDeliveryPolicyTx(ctx, tx, req.ID, req.ProjectID)
	if err != nil {
		return Result{}, err
	}
	if err := checkPolicyVersion(in.ExpectedVersion, current.RequestLimitVersion); err != nil {
		return Result{}, err
	}

	// Reject any explicitly requested true value that exceeds current project policy.
	requestedPatchLimit := domain.RequestDeliveryLimit(patch)
	if len(requestedPatchLimit.ExceedsProject(current.ProjectPolicy)) > 0 {
		return Result{}, domain.Conflict("request delivery policy cannot expand project permissions")
	}

	nextLimit := current.RequestLimit.Merge(patch)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	nextVersion := current.RequestLimitVersion
	nextUpdated := current.UpdatedAt
	if current.RequestLimitVersion == 0 || !equalRequestDeliveryLimit(nextLimit, current.RequestLimit) {
		nextVersion = current.RequestLimitVersion + 1
		nextUpdated = now
		if err := upsertRequestDeliveryLimitTx(ctx, tx, req.ID, req.ProjectID, nextLimit, nextVersion, nextUpdated); err != nil {
			return Result{}, err
		}
	}

	effective, clamped := nextLimit.Apply(current.ProjectPolicy)
	out := domain.RequestDeliveryPolicy{
		RequestID:                      req.ID,
		ProjectID:                      req.ProjectID,
		ProjectPolicy:                  current.ProjectPolicy,
		ProjectPolicyVersion:           current.ProjectPolicyVersion,
		RequestLimit:                   nextLimit,
		RequestLimitVersion:            nextVersion,
		Effective:                      effective,
		ClampedByProject:               clamped,
		UpdatedAt:                      nextUpdated,
		RuntimeExternalDeliveryEnabled: false,
		RuntimeDeliveryScope:           domain.RuntimeDeliveryScopeLocal,
	}
	body, err := json.Marshal(out)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

func revisionDeliveryMutation(requestID, key string, action domain.DeliveryAction, revision string) Mutation {
	return Mutation{
		Key:    key,
		Method: revisionDeliveryMethod,
		Path:   "/acp/v1/requests/" + requestID + "/deliveries",
		Hash: observerHash(struct {
			RequestID string                `json:"request_id"`
			Action    domain.DeliveryAction `json:"action"`
			Revision  string                `json:"revision"`
		}{RequestID: requestID, Action: action, Revision: revision}),
	}
}

func checkDeliveryIdempotencyTx(ctx context.Context, tx *sql.Tx, m Mutation) (Result, bool, error) {
	replay, found, err := resultReplay(ctx, tx, m, false)
	if err != nil || found {
		return replay, found, err
	}
	var reqPath, reqHash, state string
	err = tx.QueryRowContext(ctx, "SELECT request_path,request_hash,state FROM request_deliveries WHERE idempotency_key=?", m.Key).Scan(&reqPath, &reqHash, &state)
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
		return Result{}, false, domain.Conflict("delivery action is already in progress")
	}
	return Result{}, false, domain.Conflict("idempotency key already used")
}

// PrepareRevisionDelivery validates idempotency, policy, verified-result
// binding, review satisfaction, and absence of active/unknown/completed
// delivery records before acquiring Git locks or calling any target.
func (s *Store) PrepareRevisionDelivery(ctx context.Context, in PrepareRevisionDeliveryInput) (RevisionDeliveryPlan, error) {
	if err := validateDeliveryInputIDs(in.RequestID, in.IdempotencyKey, in.Action, in.ExpectedRevision); err != nil {
		return RevisionDeliveryPlan{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RevisionDeliveryPlan{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := revisionDeliveryMutation(in.RequestID, in.IdempotencyKey, in.Action, in.ExpectedRevision)
	if replay, found, err := checkDeliveryIdempotencyTx(ctx, tx, m); err != nil {
		return RevisionDeliveryPlan{}, err
	} else if found {
		return RevisionDeliveryPlan{Replay: &replay}, tx.Commit()
	}

	plan, err := validateRevisionDeliveryPreconditionsTx(ctx, tx, in.RequestID, in.Action, in.ExpectedRevision, nil)
	if err != nil {
		return RevisionDeliveryPlan{}, err
	}
	return plan, tx.Commit()
}

// BeginRevisionDelivery re-verifies idempotency and all delivery policy,
// verified-revision, workspace, review, and deduplication invariants inside one
// immediate SQLite transaction and durably commits an in_progress delivery,
// request identity, and attempt before any external target is invoked.
func (s *Store) BeginRevisionDelivery(ctx context.Context, in BeginRevisionDeliveryInput) (ClaimedRevisionDelivery, error) {
	if err := validateDeliveryInputIDs(in.RequestID, in.IdempotencyKey, in.Action, in.ExpectedRevision); err != nil {
		return ClaimedRevisionDelivery{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ClaimedRevisionDelivery{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := revisionDeliveryMutation(in.RequestID, in.IdempotencyKey, in.Action, in.ExpectedRevision)
	if replay, found, err := checkDeliveryIdempotencyTx(ctx, tx, m); err != nil {
		return ClaimedRevisionDelivery{}, err
	} else if found {
		return ClaimedRevisionDelivery{Replay: &replay}, tx.Commit()
	}

	plan, err := validateRevisionDeliveryPreconditionsTx(ctx, tx, in.RequestID, in.Action, in.ExpectedRevision, &in.ExpectedWorkspace)
	if err != nil {
		return ClaimedRevisionDelivery{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	deliveryID := uuid.NewV4().String()
	attemptID := uuid.NewV4().String()

	res, err := tx.ExecContext(ctx, `INSERT INTO request_deliveries(
 id,request_id,project_id,idempotency_key,request_path,request_hash,action,verified_revision,base_revision,branch,
 state,version,attempt_count,active_attempt_id,project_policy_version,request_limit_version,
 created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,'in_progress',1,1,?,?,?,?,?)`,
		deliveryID, plan.RequestID, plan.ProjectID, m.Key, m.Path, m.Hash, string(plan.Action),
		plan.VerifiedRevision, plan.Workspace.BaseRevision, plan.Workspace.Branch,
		attemptID, plan.Policy.ProjectPolicyVersion, plan.Policy.RequestLimitVersion,
		now, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ClaimedRevisionDelivery{}, domain.Conflict("delivery action already active, unknown, or completed for this request")
		}
		return ClaimedRevisionDelivery{}, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return ClaimedRevisionDelivery{}, err
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO request_delivery_attempts(
 id,delivery_id,attempt_number,state,started_at
) VALUES(?,?,1,'in_progress',?)`, attemptID, deliveryID, now); err != nil {
		return ClaimedRevisionDelivery{}, err
	}
	if err := reserveDeliveryOutcomeReceiptTx(ctx, tx, m, deliveryID); err != nil {
		return ClaimedRevisionDelivery{}, err
	}

	delivery := domain.RevisionDelivery{
		Seq:                  seq,
		ID:                   deliveryID,
		RequestID:            plan.RequestID,
		ProjectID:            plan.ProjectID,
		Action:               plan.Action,
		VerifiedRevision:     plan.VerifiedRevision,
		BaseRevision:         plan.Workspace.BaseRevision,
		Branch:               plan.Workspace.Branch,
		State:                domain.RevisionDeliveryStateInProgress,
		Version:              1,
		AttemptCount:         1,
		ActiveAttemptID:      attemptID,
		ProjectPolicyVersion: plan.Policy.ProjectPolicyVersion,
		RequestLimitVersion:  plan.Policy.RequestLimitVersion,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	attempt := domain.RevisionDeliveryAttempt{
		ID:            attemptID,
		DeliveryID:    deliveryID,
		AttemptNumber: 1,
		State:         domain.RevisionDeliveryStateInProgress,
		StartedAt:     now,
	}
	if err := tx.Commit(); err != nil {
		return ClaimedRevisionDelivery{}, err
	}
	return ClaimedRevisionDelivery{
		Delivery: delivery,
		Attempt:  attempt,
		Cards:    plan.Cards,
		Policy:   plan.Policy,
	}, nil
}

// FinishRevisionDelivery records the outcome of a fenced in_progress attempt
// and atomically persists its idempotency receipt.
func (s *Store) FinishRevisionDelivery(ctx context.Context, deliveryID, attemptID string, in FinishRevisionDeliveryInput) (domain.RevisionDelivery, error) {
	if !observerUUID(deliveryID) || !observerUUID(attemptID) {
		return domain.RevisionDelivery{}, domain.Invalid("canonical delivery and attempt UUIDs required")
	}
	if in.State != domain.RevisionDeliveryStateSucceeded &&
		in.State != domain.RevisionDeliveryStateUnknown &&
		in.State != domain.RevisionDeliveryStateNotApplied {
		return domain.RevisionDelivery{}, domain.Invalid("invalid delivery finish state")
	}
	if !domain.ValidDeliveryExternalRef(in.ExternalRef) {
		return domain.RevisionDelivery{}, domain.Invalid("invalid external reference")
	}
	if !validResultText(in.OutcomeSummary, 1024, false) || !validResultText(in.FailureReason, 512, false) || !validResultText(in.UnknownReason, 128, false) {
		return domain.RevisionDelivery{}, domain.Invalid("invalid delivery outcome metadata")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.RevisionDelivery{}, err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := loadRevisionDeliveryByIDTx(ctx, tx, deliveryID)
	if err != nil {
		return domain.RevisionDelivery{}, err
	}
	if current.State != domain.RevisionDeliveryStateInProgress || current.ActiveAttemptID != attemptID {
		return domain.RevisionDelivery{}, domain.Conflict("delivery attempt is no longer active")
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE request_delivery_attempts
 SET state=?, external_ref=?, failure_reason=?, unknown_reason=?, finished_at=?
 WHERE id=? AND delivery_id=? AND state='in_progress'`,
		in.State, in.ExternalRef, in.FailureReason, in.UnknownReason, now, attemptID, deliveryID); err != nil {
		return domain.RevisionDelivery{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_deliveries
 SET state=?, active_attempt_id='', external_ref=?, outcome_summary=?, failure_reason=?, unknown_reason=?,
     version=version+1, updated_at=?, finished_at=?
 WHERE id=? AND state='in_progress' AND active_attempt_id=?`,
		in.State, in.ExternalRef, in.OutcomeSummary, in.FailureReason, in.UnknownReason,
		now, now, deliveryID, attemptID); err != nil {
		return domain.RevisionDelivery{}, err
	}

	updated, err := loadRevisionDeliveryByIDTx(ctx, tx, deliveryID)
	if err != nil {
		return domain.RevisionDelivery{}, err
	}
	if err := saveDeliveryOutcomeReceiptTx(ctx, tx, deliveryID, updated); err != nil {
		return domain.RevisionDelivery{}, err
	}
	return updated, tx.Commit()
}

func reserveDeliveryOutcomeReceiptTx(ctx context.Context, tx *sql.Tx, m Mutation, deliveryID string) error {
	body, err := json.Marshal(struct {
		DeliveryID string `json:"delivery_id"`
		State      string `json:"state"`
	}{
		DeliveryID: deliveryID,
		State:      domain.RevisionDeliveryStateInProgress,
	})
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, revisionDeliveryMethod, m.Path, m.Hash, deliveryReceiptPendingStatus, body,
	); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return domain.Conflict("idempotency key reused for a different request")
		}
		return err
	}
	return nil
}

func saveDeliveryOutcomeReceiptTx(ctx context.Context, tx *sql.Tx, deliveryID string, delivery domain.RevisionDelivery) error {
	var key, reqPath, reqHash string
	if err := tx.QueryRowContext(ctx, "SELECT idempotency_key,request_path,request_hash FROM request_deliveries WHERE id=?", deliveryID).Scan(&key, &reqPath, &reqHash); err != nil {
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

func loadInProgressDeliveryIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM request_deliveries WHERE state='in_progress' ORDER BY seq ASC")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// RecoverRevisionDeliveries reconciles any in_progress revision delivery
// attempts left open across a daemon crash or restart into unknown without
// ever performing blind retries, and persists their idempotency receipts.
func (s *Store) RecoverRevisionDeliveries(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := hasTable(ctx, tx, "request_deliveries")
	if err != nil || !exists {
		return err
	}
	ids, err := loadInProgressDeliveryIDsTx(ctx, tx)
	if err != nil || len(ids) == 0 {
		if err != nil {
			return err
		}
		return tx.Commit()
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE request_delivery_attempts
 SET state='unknown', unknown_reason=?, finished_at=?
 WHERE state='in_progress'`, domain.RevisionDeliveryUnknownDaemonRestart, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_deliveries
 SET state='unknown', active_attempt_id='', unknown_reason=?, version=version+1, updated_at=?, finished_at=?
 WHERE state='in_progress'`, domain.RevisionDeliveryUnknownDaemonRestart, now, now); err != nil {
		return err
	}
	for _, id := range ids {
		updated, err := loadRevisionDeliveryByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := saveDeliveryOutcomeReceiptTx(ctx, tx, id, updated); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListRevisionDeliveries returns a chronological page of durable delivery
// records for requestID.
func (s *Store) ListRevisionDeliveries(ctx context.Context, requestID string, after int64, limit int) (RevisionDeliveryPage, error) {
	if !observerUUID(requestID) {
		return RevisionDeliveryPage{}, domain.Invalid("canonical request UUID required")
	}
	if limit == 0 {
		limit = 20
	}
	if after < 0 || limit < 1 || limit > 100 {
		return RevisionDeliveryPage{}, domain.Invalid("invalid delivery page")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RevisionDeliveryPage{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID)); err != nil {
		return RevisionDeliveryPage{}, err
	}
	var instanceID string
	if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM metadata WHERE id=1").Scan(&instanceID); err != nil {
		return RevisionDeliveryPage{}, err
	}

	rows, err := tx.QueryContext(ctx, `SELECT seq,id,request_id,project_id,action,verified_revision,base_revision,branch,
 state,version,attempt_count,active_attempt_id,project_policy_version,request_limit_version,
 external_ref,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,
 created_at,updated_at,finished_at,resolved_at
 FROM request_deliveries
 WHERE request_id=? AND seq>?
 ORDER BY seq ASC LIMIT ?`, requestID, after, limit+1)
	if err != nil {
		return RevisionDeliveryPage{}, err
	}
	defer func() { _ = rows.Close() }()

	page := RevisionDeliveryPage{
		InstanceID: instanceID,
		Deliveries: []domain.RevisionDelivery{},
		NextAfter:  after,
	}
	for rows.Next() {
		d, err := scanRevisionDelivery(rows)
		if err != nil {
			return RevisionDeliveryPage{}, err
		}
		if len(page.Deliveries) == limit {
			page.HasMore = true
			break
		}
		page.Deliveries = append(page.Deliveries, d)
		page.NextAfter = d.Seq
	}
	if err := rows.Err(); err != nil {
		return RevisionDeliveryPage{}, err
	}
	return page, tx.Commit()
}

// RevisionDeliveryDetail returns one delivery record with its attempts and
// optional recovery instructions.
func (s *Store) RevisionDeliveryDetail(ctx context.Context, requestID, deliveryID string) (domain.RevisionDeliveryDetail, error) {
	if !observerUUID(requestID) || !observerUUID(deliveryID) {
		return domain.RevisionDeliveryDetail{}, domain.Invalid("canonical request and delivery UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RevisionDeliveryDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()

	d, err := loadRevisionDeliveryTx(ctx, tx, requestID, deliveryID)
	if err != nil {
		return domain.RevisionDeliveryDetail{}, err
	}
	attempts, err := loadRevisionDeliveryAttemptsTx(ctx, tx, deliveryID)
	if err != nil {
		return domain.RevisionDeliveryDetail{}, err
	}
	return domain.RevisionDeliveryDetail{
		Delivery: d,
		Attempts: attempts,
		Recovery: domain.BuildRevisionDeliveryRecoveryGuide(d),
	}, tx.Commit()
}

func validateResolveRevisionDeliveryInput(requestID, deliveryID, key string, in ResolveRevisionDeliveryInput) error {
	if !observerUUID(requestID) || !observerUUID(deliveryID) || !observerUUID(key) {
		return domain.Invalid("canonical request, delivery, and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if !domain.ValidRevisionDeliveryResolution(in.Resolution) {
		return domain.Invalid("invalid delivery resolution action")
	}
	if !validResultText(in.Reason, 1024, true) {
		return domain.Invalid("non-empty resolution reason required")
	}
	if !domain.ValidDeliveryExternalRef(in.ExternalRef) {
		return domain.Invalid("invalid external reference")
	}
	if in.Resolution == domain.RevisionDeliveryResolveConfirmNotApplied && in.ExternalRef != "" {
		return domain.Invalid("external_ref is only allowed for confirm_succeeded")
	}
	return nil
}

// ResolveRevisionDelivery records an owner's explicit reconciliation of an
// unknown delivery outcome after external verification.
func (s *Store) ResolveRevisionDelivery(ctx context.Context, requestID, deliveryID, key string, in ResolveRevisionDeliveryInput) (Result, error) {
	if err := validateResolveRevisionDeliveryInput(requestID, deliveryID, key, in); err != nil {
		return Result{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := Mutation{
		Key:    key,
		Method: revisionDeliveryMethod,
		Path:   "/acp/v1/requests/" + requestID + "/deliveries/" + deliveryID + "/resolve",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	current, err := loadRevisionDeliveryTx(ctx, tx, requestID, deliveryID)
	if err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, current.Version); err != nil {
		return Result{}, err
	}
	if current.State != domain.RevisionDeliveryStateUnknown {
		return Result{}, domain.Conflict("only unknown deliveries can be reconciled")
	}

	nextState := domain.RevisionDeliveryStateSucceeded
	extRef := current.ExternalRef
	if in.ExternalRef != "" {
		extRef = in.ExternalRef
	}
	if in.Resolution == domain.RevisionDeliveryResolveConfirmNotApplied {
		nextState = domain.RevisionDeliveryStateNotApplied
		extRef = ""
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	if _, err := tx.ExecContext(ctx, `UPDATE request_delivery_attempts
 SET state=?, external_ref=?, resolution=?, resolved_at=?
 WHERE delivery_id=? AND state='unknown'`, nextState, extRef, in.Resolution, now, deliveryID); err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_deliveries
 SET state=?, external_ref=?, resolution=?, resolution_reason=?, resolved_at=?, version=version+1, updated_at=?
 WHERE id=? AND version=?`,
		nextState, extRef, in.Resolution, in.Reason, now, now, deliveryID, current.Version); err != nil {
		return Result{}, err
	}

	updated, err := loadRevisionDeliveryTx(ctx, tx, requestID, deliveryID)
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

func validateDeliveryInputIDs(requestID, idempotencyKey string, action domain.DeliveryAction, expectedRevision string) error {
	if !observerUUID(requestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if !observerUUID(idempotencyKey) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !domain.ValidDeliveryAction(action) {
		return domain.Invalid("unsupported delivery action")
	}
	if !validRevision(expectedRevision) {
		return domain.Invalid("canonical verified revision SHA required")
	}
	return nil
}

func validateRevisionDeliveryPreconditionsTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID string,
	action domain.DeliveryAction,
	expectedRevision string,
	expectedWorkspace *RequestWorkspace,
) (RevisionDeliveryPlan, error) {
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return RevisionDeliveryPlan{}, err
	}
	if err := ensureWritableProjectTx(ctx, tx, req.ProjectID); err != nil {
		return RevisionDeliveryPlan{}, err
	}
	policy, err := loadRequestDeliveryPolicyTx(ctx, tx, req.ID, req.ProjectID)
	if err != nil {
		return RevisionDeliveryPlan{}, err
	}
	if !policy.Effective.Allows(action) {
		return RevisionDeliveryPlan{}, &domain.Error{
			Code:    "forbidden",
			Message: "delivery action is disallowed by current effective policy",
		}
	}
	if req.State != "done" || req.Result == nil || !validRevision(req.Result.Revision) {
		return RevisionDeliveryPlan{}, domain.Conflict("request has no closed verified result")
	}
	if req.EpicWork != nil {
		if _, err := checkRequestEpicGoalApprovedTx(ctx, tx, req.ID); err != nil {
			return RevisionDeliveryPlan{}, err
		}
	}
	if req.Result.Revision != expectedRevision {
		return RevisionDeliveryPlan{}, domain.Conflict("requested revision does not match closed verified result")
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, req.ID)
	if err != nil {
		return RevisionDeliveryPlan{}, err
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return RevisionDeliveryPlan{}, domain.Conflict("request workspace is not ready")
	}
	if expectedWorkspace != nil && !equalWorkspaceBinding(ws, *expectedWorkspace) {
		return RevisionDeliveryPlan{}, domain.Conflict("request workspace state changed")
	}
	if req.ReviewRequired {
		if err := validateClosedRequestReviewTx(ctx, tx, req.ID, ws.BaseRevision, req.Result.Revision, req.Result.Cards); err != nil {
			return RevisionDeliveryPlan{}, err
		}
	}
	if err := ensureNoBlockingDeliveryTx(ctx, tx, req.ID, action); err != nil {
		return RevisionDeliveryPlan{}, err
	}
	var projectRoot string
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(q.workspace, p.root_path)
 FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE r.id=?`, req.ID).Scan(&projectRoot); err != nil {
		return RevisionDeliveryPlan{}, err
	}
	return RevisionDeliveryPlan{
		RequestID:        req.ID,
		ProjectID:        req.ProjectID,
		ProjectRoot:      projectRoot,
		Action:           action,
		VerifiedRevision: req.Result.Revision,
		Workspace:        ws,
		Cards:            req.Result.Cards,
		Policy:           policy,
	}, nil
}

func validateClosedRequestReviewTx(ctx context.Context, tx *sql.Tx, requestID, baseRev, headRev string, cards []domain.VerifiedCard) error {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY round DESC LIMIT 1", requestID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Conflict("mandatory revmux review required before delivery")
	}
	if err != nil {
		return err
	}
	var latest domain.RequestReview
	if err := json.Unmarshal(raw, &latest); err != nil {
		return err
	}
	return reviewMatchesCloseTarget(latest, requestID, baseRev, headRev, cards)
}

func ensureNoBlockingDeliveryTx(ctx context.Context, tx *sql.Tx, requestID string, action domain.DeliveryAction) error {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM request_deliveries
 WHERE request_id=? AND action=? AND state IN ('in_progress','unknown','succeeded')
 LIMIT 1`, requestID, string(action)).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch state {
	case domain.RevisionDeliveryStateSucceeded:
		return domain.Conflict("delivery action already completed for this request")
	case domain.RevisionDeliveryStateUnknown:
		return domain.Conflict("delivery outcome is unknown and requires owner reconciliation before any retry")
	default:
		return domain.Conflict("delivery action is already in progress")
	}
}

func equalWorkspaceBinding(a, b RequestWorkspace) bool {
	return a.RequestID == b.RequestID &&
		a.ProjectRoot == b.ProjectRoot &&
		a.RepoCommonDir == b.RepoCommonDir &&
		a.BaseRevision == b.BaseRevision &&
		a.Branch == b.Branch &&
		a.WorktreePath == b.WorktreePath &&
		a.State == b.State &&
		a.Identity == b.Identity
}

func ensureProjectExistsTx(ctx context.Context, tx *sql.Tx, projectID string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE id=?)", projectID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return &domain.Error{Code: "not_found", Message: "project not found"}
	}
	return nil
}

func ensureWritableProjectTx(ctx context.Context, tx *sql.Tx, projectID string) error {
	var archived bool
	err := tx.QueryRowContext(ctx, "SELECT archived FROM projects WHERE id=?", projectID).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err != nil {
		return err
	}
	if archived {
		return domain.Conflict("project is archived")
	}
	return nil
}

func checkPolicyVersion(expected, actual int64) error {
	if expected != actual {
		return &domain.Error{Code: "conflict", Message: "version conflict", CurrentVersion: actual}
	}
	return nil
}

func loadProjectDeliveryPolicyTx(ctx context.Context, tx *sql.Tx, projectID string) (domain.ProjectDeliveryPolicy, error) {
	out := domain.ProjectDeliveryPolicy{
		ProjectID:                      projectID,
		RuntimeExternalDeliveryEnabled: false,
		RuntimeDeliveryScope:           domain.RuntimeDeliveryScopeLocal,
	}
	hasPolicies, err := hasTable(ctx, tx, "project_delivery_policies")
	if err != nil || !hasPolicies {
		return out, err
	}
	var pub, pr, merge, rel int
	err = tx.QueryRowContext(ctx, `SELECT publish_branch,create_pull_request,merge_target_branch,allow_release,version,updated_at
 FROM project_delivery_policies WHERE project_id=?`, projectID).Scan(&pub, &pr, &merge, &rel, &out.Version, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return domain.ProjectDeliveryPolicy{}, err
	}
	out.Permissions = domain.DeliveryPermissions{
		PublishBranch:     pub == 1,
		CreatePullRequest: pr == 1,
		MergeTargetBranch: merge == 1,
		Release:           rel == 1,
	}
	return out, nil
}

func upsertProjectDeliveryPolicyTx(ctx context.Context, tx *sql.Tx, projectID string, perms domain.DeliveryPermissions, version int64, updatedAt string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO project_delivery_policies(
 project_id,publish_branch,create_pull_request,merge_target_branch,allow_release,version,updated_at
) VALUES(?,?,?,?,?,?,?)
ON CONFLICT(project_id) DO UPDATE SET
 publish_branch=excluded.publish_branch,
 create_pull_request=excluded.create_pull_request,
 merge_target_branch=excluded.merge_target_branch,
 allow_release=excluded.allow_release,
 version=excluded.version,
 updated_at=excluded.updated_at`,
		projectID, boolToInt(perms.PublishBranch), boolToInt(perms.CreatePullRequest),
		boolToInt(perms.MergeTargetBranch), boolToInt(perms.Release), version, updatedAt)
	return err
}

func loadRequestDeliveryPolicyTx(ctx context.Context, tx *sql.Tx, requestID, projectID string) (domain.RequestDeliveryPolicy, error) {
	projPolicy, err := loadProjectDeliveryPolicyTx(ctx, tx, projectID)
	if err != nil {
		return domain.RequestDeliveryPolicy{}, err
	}
	var limit domain.RequestDeliveryLimit
	var limitVer int64
	var updatedAt string
	hasReqTable, err := hasTable(ctx, tx, "request_delivery_policies")
	if err != nil {
		return domain.RequestDeliveryPolicy{}, err
	}
	if hasReqTable {
		var pub, pr, merge, rel sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT publish_branch,create_pull_request,merge_target_branch,allow_release,version,updated_at
 FROM request_delivery_policies WHERE request_id=?`, requestID).Scan(&pub, &pr, &merge, &rel, &limitVer, &updatedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return domain.RequestDeliveryPolicy{}, err
		}
		if err == nil {
			limit = domain.RequestDeliveryLimit{
				PublishBranch:     nullIntToBoolPtr(pub),
				CreatePullRequest: nullIntToBoolPtr(pr),
				MergeTargetBranch: nullIntToBoolPtr(merge),
				Release:           nullIntToBoolPtr(rel),
			}
		}
	}
	effective, clamped := limit.Apply(projPolicy.Permissions)
	return domain.RequestDeliveryPolicy{
		RequestID:                      requestID,
		ProjectID:                      projectID,
		ProjectPolicy:                  projPolicy.Permissions,
		ProjectPolicyVersion:           projPolicy.Version,
		RequestLimit:                   limit,
		RequestLimitVersion:            limitVer,
		Effective:                      effective,
		ClampedByProject:               clamped,
		UpdatedAt:                      updatedAt,
		RuntimeExternalDeliveryEnabled: false,
		RuntimeDeliveryScope:           domain.RuntimeDeliveryScopeLocal,
	}, nil
}

func upsertRequestDeliveryLimitTx(ctx context.Context, tx *sql.Tx, requestID, projectID string, limit domain.RequestDeliveryLimit, version int64, updatedAt string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO request_delivery_policies(
 request_id,project_id,publish_branch,create_pull_request,merge_target_branch,allow_release,version,updated_at
) VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(request_id) DO UPDATE SET
 publish_branch=excluded.publish_branch,
 create_pull_request=excluded.create_pull_request,
 merge_target_branch=excluded.merge_target_branch,
 allow_release=excluded.allow_release,
 version=excluded.version,
 updated_at=excluded.updated_at`,
		requestID, projectID,
		boolPtrToSQL(limit.PublishBranch),
		boolPtrToSQL(limit.CreatePullRequest),
		boolPtrToSQL(limit.MergeTargetBranch),
		boolPtrToSQL(limit.Release),
		version, updatedAt)
	return err
}

func applyCreateRequestDeliveryLimitTx(ctx context.Context, tx *sql.Tx, requestID, projectID string, limit *domain.RequestDeliveryLimit, now string) error {
	if limit == nil || limit.IsEmpty() {
		return nil
	}
	projPolicy, err := loadProjectDeliveryPolicyTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if len(limit.ExceedsProject(projPolicy.Permissions)) > 0 {
		return domain.Conflict("request delivery policy cannot expand project permissions")
	}
	return upsertRequestDeliveryLimitTx(ctx, tx, requestID, projectID, *limit, 1, now)
}

func loadRevisionDeliveryByIDTx(ctx context.Context, tx *sql.Tx, deliveryID string) (domain.RevisionDelivery, error) {
	row := tx.QueryRowContext(ctx, `SELECT seq,id,request_id,project_id,action,verified_revision,base_revision,branch,
 state,version,attempt_count,active_attempt_id,project_policy_version,request_limit_version,
 external_ref,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,
 created_at,updated_at,finished_at,resolved_at
 FROM request_deliveries WHERE id=?`, deliveryID)
	d, err := scanRevisionDelivery(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RevisionDelivery{}, &domain.Error{Code: "not_found", Message: "revision delivery not found"}
	}
	return d, err
}

func loadRevisionDeliveryTx(ctx context.Context, tx *sql.Tx, requestID, deliveryID string) (domain.RevisionDelivery, error) {
	row := tx.QueryRowContext(ctx, `SELECT seq,id,request_id,project_id,action,verified_revision,base_revision,branch,
 state,version,attempt_count,active_attempt_id,project_policy_version,request_limit_version,
 external_ref,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,
 created_at,updated_at,finished_at,resolved_at
 FROM request_deliveries WHERE request_id=? AND id=?`, requestID, deliveryID)
	d, err := scanRevisionDelivery(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RevisionDelivery{}, &domain.Error{Code: "not_found", Message: "revision delivery not found"}
	}
	return d, err
}

func loadRevisionDeliveryAttemptsTx(ctx context.Context, tx *sql.Tx, deliveryID string) ([]domain.RevisionDeliveryAttempt, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM request_delivery_attempts WHERE delivery_id=? ORDER BY attempt_number ASC`, deliveryID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	attempts := []domain.RevisionDeliveryAttempt{}
	for rows.Next() {
		var a domain.RevisionDeliveryAttempt
		var finishedAt, resolvedAt sql.NullString
		if err := rows.Scan(&a.ID, &a.DeliveryID, &a.AttemptNumber, &a.State, &a.ExternalRef, &a.FailureReason, &a.UnknownReason, &a.StartedAt, &finishedAt, &a.Resolution, &resolvedAt); err != nil {
			return nil, err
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
	return attempts, rows.Err()
}

func scanRevisionDelivery(r rowScanner) (domain.RevisionDelivery, error) {
	var d domain.RevisionDelivery
	var action string
	var finishedAt, resolvedAt sql.NullString
	err := r.Scan(
		&d.Seq, &d.ID, &d.RequestID, &d.ProjectID, &action,
		&d.VerifiedRevision, &d.BaseRevision, &d.Branch,
		&d.State, &d.Version, &d.AttemptCount, &d.ActiveAttemptID,
		&d.ProjectPolicyVersion, &d.RequestLimitVersion,
		&d.ExternalRef, &d.OutcomeSummary, &d.UnknownReason, &d.FailureReason,
		&d.Resolution, &d.ResolutionReason,
		&d.CreatedAt, &d.UpdatedAt, &finishedAt, &resolvedAt,
	)
	if err != nil {
		return domain.RevisionDelivery{}, err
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

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func boolPtrToSQL(p *bool) any {
	if p == nil {
		return nil
	}
	return boolToInt(*p)
}

func nullIntToBoolPtr(v sql.NullInt64) *bool {
	if !v.Valid {
		return nil
	}
	b := v.Int64 == 1
	return &b
}

func equalBoolPtr(a, b *bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func equalRequestDeliveryLimit(a, b domain.RequestDeliveryLimit) bool {
	return equalBoolPtr(a.PublishBranch, b.PublishBranch) &&
		equalBoolPtr(a.CreatePullRequest, b.CreatePullRequest) &&
		equalBoolPtr(a.MergeTargetBranch, b.MergeTargetBranch) &&
		equalBoolPtr(a.Release, b.Release)
}
