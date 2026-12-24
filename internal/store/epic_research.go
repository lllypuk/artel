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

const epicGoalActionResearchEnqueue = "research-enqueue"

// ErrEpicResearchStale reports that an active research attempt's project, goal
// version, or owner decision changed before prompt start or result acceptance.
var ErrEpicResearchStale = errors.New("epic research attempt is stale")

// EpicResearchStaleError carries the terminal operation state and safe reason
// code for a stale epic research attempt.
type EpicResearchStaleError struct {
	State      domain.BackgroundOperationState
	ReasonCode string
}

func (e *EpicResearchStaleError) Error() string {
	return fmt.Sprintf("epic research stale (%s: %s)", e.State, e.ReasonCode)
}

func (e *EpicResearchStaleError) Unwrap() error { return ErrEpicResearchStale }

// EpicResearchPromptContext carries the durable goal brief, optional prior
// version, and optional changes_requested decision for building a research prompt.
type EpicResearchPromptContext struct {
	Goal          domain.EpicGoal
	LatestVersion *domain.EpicGoalVersion
	Decision      *domain.EpicGoalDecision
}

// EnqueueEpicResearchInput records an owner's explicit request for one
// isolated coordinator research attempt against a managed epic goal.
// ProjectRoot, RepoCommonDir, and BaseSHA are pinned by the daemon outside
// SQLite and excluded from idempotency hashing so replaying the same owner
// command after HEAD advances still returns the original receipt and BaseSHA.
type EnqueueEpicResearchInput struct {
	ProjectID       string              `json:"project_id"`
	ExpectedVersion int64               `json:"expected_version"`
	ProjectRoot     string              `json:"-"`
	RepoCommonDir   string              `json:"-"`
	ObjectFormat    string              `json:"-"`
	BaseSHA         string              `json:"-"`
	Binding         EpicResearchBinding `json:"-"`
}

// EpicResearchBinding pins the launch policy without storing its contents.
// An empty binding exists only on attempts migrated from schema v30.
type EpicResearchBinding struct {
	Mode        string
	Fingerprint string
}

func migrateEpicResearch(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 30 {
		if _, err := tx.ExecContext(ctx, epicResearchSchema); err != nil {
			return fmt.Errorf("upgrade epic research schema: %w", err)
		}
	}
	if version < 31 {
		if err := migrateEpicResearchBinding(ctx, tx); err != nil {
			return fmt.Errorf("upgrade epic research policy binding: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at,started_at,finished_at FROM background_operations LIMIT 0",
		"SELECT operation_id,goal_id,project_id,expected_version,decision_id,repo_common_dir,base_sha,produced_version,active,research_mode,profile_fingerprint FROM epic_research_attempts LIMIT 0",
	}, "invalid epic research schema")
}

func migrateEpicResearchBinding(ctx context.Context, tx *sql.Tx) error {
	var columns int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('epic_research_attempts')
 WHERE name IN ('research_mode','profile_fingerprint')`).Scan(&columns); err != nil {
		return err
	}
	switch columns {
	case 0:
		if _, err := tx.ExecContext(ctx, `
ALTER TABLE epic_research_attempts ADD COLUMN research_mode TEXT NOT NULL DEFAULT '' CHECK(research_mode IN ('','native','landlock'));
ALTER TABLE epic_research_attempts ADD COLUMN profile_fingerprint TEXT NOT NULL DEFAULT '' CHECK(
 (research_mode = '' AND profile_fingerprint = '') OR
 (research_mode != '' AND length(profile_fingerprint) = 64 AND profile_fingerprint NOT GLOB '*[^0-9a-f]*')
);`); err != nil {
			return err
		}
	case 2:
	default:
		return errors.New("incomplete epic research binding columns")
	}
	_, err := tx.ExecContext(ctx, "PRAGMA user_version=31")
	return err
}

func epicResearchEnqueueMutation(actor, goalID, key, projectID string, expectedVersion int64) Mutation {
	return epicGoalMutation(epicGoalActionResearchEnqueue, actor, goalID, key, struct {
		ProjectID       string
		ExpectedVersion int64
	}{
		ProjectID:       projectID,
		ExpectedVersion: expectedVersion,
	})
}

func writableProjectRootTx(ctx context.Context, tx *sql.Tx, projectID string) (string, error) {
	var archived bool
	var rootPath string
	err := tx.QueryRowContext(ctx, "SELECT archived, root_path FROM projects WHERE id=?", projectID).Scan(&archived, &rootPath)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err != nil {
		return "", err
	}
	if archived {
		return "", domain.Conflict("project is archived")
	}
	return rootPath, nil
}

func validateEnqueueEpicResearchOwnerInput(actor, goalID, key string, in EnqueueEpicResearchInput) error {
	if err := domain.ValidateEpicGoalDecisionActor(actor); err != nil {
		return err
	}
	if !observerUUID(key) || !observerUUID(goalID) || !observerUUID(in.ProjectID) {
		return domain.Invalid("canonical idempotency, goal and project UUIDs required")
	}
	if in.ExpectedVersion < 0 {
		return domain.Invalid("non-negative expected version required")
	}
	return nil
}

func validateEnqueueEpicResearchPinnedGit(in EnqueueEpicResearchInput) error {
	if !validWorkspacePath(in.ProjectRoot) || !validWorkspacePath(in.RepoCommonDir) {
		return domain.Invalid("canonical project root and git common dir required")
	}
	if !validRevision(in.BaseSHA) || strings.Trim(in.BaseSHA, "0") == "" {
		return domain.Invalid("canonical full commit SHA required")
	}
	return nil
}

func checkEpicResearchDecisionTx(ctx context.Context, tx *sql.Tx, goal domain.EpicGoal, actualVersion int64) (string, error) {
	if actualVersion == 0 {
		return "", nil
	}
	var decisionID, decision string
	err := tx.QueryRowContext(ctx,
		"SELECT id, decision FROM epic_goal_decisions WHERE goal_id=? AND goal_version=?",
		goal.ID, actualVersion).Scan(&decisionID, &decision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", domain.Conflict("epic goal version is awaiting owner decision")
	}
	if err != nil {
		return "", err
	}
	if decision != string(domain.EpicGoalDecisionChangesRequested) {
		return "", domain.Conflict("epic research requires changes_requested decision on current version")
	}
	return decisionID, nil
}

func checkEpicResearchSlotFreeTx(ctx context.Context, tx *sql.Tx, goalID string, expectedVersion int64) error {
	var hasActive bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM epic_research_attempts WHERE goal_id=? AND active=1)",
		goalID).Scan(&hasActive); err != nil {
		return err
	}
	if hasActive {
		return domain.Conflict("epic goal already has an active research attempt")
	}
	var hasUnknown bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
  SELECT 1 FROM epic_research_attempts a
  JOIN background_operations o ON o.id = a.operation_id
  WHERE a.goal_id=? AND a.expected_version=? AND o.state='unknown'
 )`, goalID, expectedVersion).Scan(&hasUnknown); err != nil {
		return err
	}
	if hasUnknown {
		return domain.Conflict("previous research attempt outcome is unknown; inspect goal or submit proposal manually")
	}
	return nil
}

// A root edit can commit before the corresponding runtime refresh. Recheck
// the binding alongside the project path under the enqueue write lock.
func checkResearchRepositoryTx(ctx context.Context, tx *sql.Tx, in EnqueueEpicResearchInput) error {
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !hasBindings {
		return err
	}
	// The pinned full revision is authoritative even for callers without
	// an explicit inspection result. Only 40 and 64 hex digits are valid.
	format := "sha1"
	if len(in.BaseSHA) == 64 {
		format = "sha256"
	}
	if in.ObjectFormat != "" && in.ObjectFormat != format {
		return domain.Conflict("research revision does not match repository object format")
	}
	var mismatch bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM project_acp_bindings WHERE project_id=? AND (canonical_root<>? OR repo_common_dir<>? OR (object_format<>'' AND object_format<>?))
 )`, in.ProjectID, in.ProjectRoot, in.RepoCommonDir, format).Scan(&mismatch)
	if err != nil {
		return err
	}
	if mismatch {
		return domain.Conflict("research target does not match the bound repository")
	}
	return nil
}

func enqueueEpicResearchTx(ctx context.Context, tx *sql.Tx, goalID, key string, in EnqueueEpicResearchInput, now string) ([]byte, error) {
	if err := validateEnqueueEpicResearchPinnedGit(in); err != nil {
		return nil, err
	}
	projectRoot, err := writableProjectRootTx(ctx, tx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	if in.ProjectRoot != projectRoot {
		return nil, domain.Conflict("project root mismatch")
	}
	if err := checkResearchRepositoryTx(ctx, tx, in); err != nil {
		return nil, err
	}
	goal, err := loadEpicGoalRowTx(ctx, tx, goalID)
	if err != nil {
		return nil, err
	}
	if goal.ProjectID != in.ProjectID {
		return nil, &domain.Error{Code: "forbidden", Message: "epic goal belongs to a different project"}
	}
	if strings.TrimSpace(goal.Brief) == "" {
		return nil, domain.Conflict("epic research requires a managed goal with brief")
	}
	var actualVersion int64
	if goal.CurrentVersion > 0 {
		latest, err := loadLatestEpicGoalVersionTx(ctx, tx, goal.ID)
		if err != nil {
			return nil, err
		}
		actualVersion = latest.Version
	}
	if err := domain.CheckEpicGoalVersion(in.ExpectedVersion, actualVersion); err != nil {
		return nil, err
	}
	decisionID, err := checkEpicResearchDecisionTx(ctx, tx, goal, actualVersion)
	if err != nil {
		return nil, err
	}
	if err := checkEpicResearchSlotFreeTx(ctx, tx, goal.ID, actualVersion); err != nil {
		return nil, err
	}
	if in.Binding.Mode != "native" ||
		len(in.Binding.Fingerprint) != 64 || !validRevision(in.Binding.Fingerprint) {
		return nil, domain.Invalid("invalid epic research policy binding")
	}
	attemptID := uuid.NewV4().String()
	for attemptID == key {
		attemptID = uuid.NewV4().String()
	}
	if err := insertBackgroundOperationTx(ctx, tx, backgroundOperationInsert{
		ID:        attemptID,
		Kind:      domain.BackgroundOperationEpicResearch,
		ProjectID: in.ProjectID,
		Workspace: in.ProjectRoot,
		Now:       now,
	}); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO epic_research_attempts(operation_id,goal_id,project_id,expected_version,decision_id,repo_common_dir,base_sha,active,research_mode,profile_fingerprint)
 VALUES(?,?,?,?,?,?,?,1,?,?)`,
		attemptID, goal.ID, in.ProjectID, actualVersion, decisionID, in.RepoCommonDir, in.BaseSHA, in.Binding.Mode, in.Binding.Fingerprint); err != nil {
		return nil, err
	}
	attempt := domain.EpicResearchAttempt{
		AttemptID:       attemptID,
		GoalID:          goal.ID,
		ProjectID:       in.ProjectID,
		State:           domain.EpicResearchQueued,
		ExpectedVersion: actualVersion,
		DecisionID:      decisionID,
		BaseSHA:         in.BaseSHA,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	return json.Marshal(attempt)
}

// ReplayEpicResearchEnqueue checks mutation_receipts for an already-committed
// owner research-enqueue command before inspecting live Git state, coordinator
// profiles, or host isolation.
func (s *Store) ReplayEpicResearchEnqueue(
	ctx context.Context,
	actor, goalID, key, projectID string,
	expectedVersion int64,
) (Result, bool, error) {
	if err := validateEnqueueEpicResearchOwnerInput(actor, goalID, key, EnqueueEpicResearchInput{
		ProjectID:       projectID,
		ExpectedVersion: expectedVersion,
	}); err != nil {
		return Result{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Result{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	m := epicResearchEnqueueMutation(actor, goalID, key, projectID, expectedVersion)
	return resultReplay(ctx, tx, m, false)
}

// CheckEpicResearchTarget verifies that projectID is an active project, goalID
// belongs to projectID, and the goal carries a managed brief, returning the
// registered project root path for read-only repository inspection.
func (s *Store) CheckEpicResearchTarget(ctx context.Context, projectID, goalID string) (string, error) {
	if !observerUUID(projectID) || !observerUUID(goalID) {
		return "", domain.Invalid("canonical project and goal UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	projectRoot, err := writableProjectRootTx(ctx, tx, projectID)
	if err != nil {
		return "", err
	}
	goal, err := loadEpicGoalRowTx(ctx, tx, goalID)
	if err != nil {
		return "", err
	}
	if goal.ProjectID != projectID {
		return "", &domain.Error{Code: "forbidden", Message: "epic goal belongs to a different project"}
	}
	if strings.TrimSpace(goal.Brief) == "" {
		return "", domain.Conflict("epic goal brief required for research")
	}
	return projectRoot, nil
}

// EnqueueEpicResearch atomically queues one isolated research attempt for a
// managed epic goal and saves the owner's idempotency receipt. Owner authority
// is verified before receipt replay so no agent may enqueue or replay research.
// Replaying the same key with the same (actor, project, goal, expected_version)
// returns the original receipt verbatim regardless of live HEAD changes.
func (s *Store) EnqueueEpicResearch(ctx context.Context, actor, goalID, key string, in EnqueueEpicResearchInput) (Result, error) {
	if err := validateEnqueueEpicResearchOwnerInput(actor, goalID, key, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := epicResearchEnqueueMutation(actor, goalID, key, in.ProjectID, in.ExpectedVersion)
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	body, err := enqueueEpicResearchTx(ctx, tx, goalID, key, in, now)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

func loadLatestEpicResearchAttemptTx(ctx context.Context, tx *sql.Tx, goalID string) (*domain.EpicResearchAttempt, error) {
	var a domain.EpicResearchAttempt
	var opState string
	var producedVersion sql.NullInt64
	var startedAt, finishedAt sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT a.operation_id, a.goal_id, a.project_id, o.state, a.expected_version, a.decision_id,
 a.base_sha, o.reason_code, a.produced_version, o.created_at, o.updated_at, o.started_at, o.finished_at
 FROM epic_research_attempts a
 JOIN background_operations o ON o.id = a.operation_id
 WHERE a.goal_id = ?
 ORDER BY a.rowid DESC
 LIMIT 1`, goalID).Scan(
		&a.AttemptID, &a.GoalID, &a.ProjectID, &opState, &a.ExpectedVersion, &a.DecisionID,
		&a.BaseSHA, &a.ReasonCode, &producedVersion, &a.CreatedAt, &a.UpdatedAt, &startedAt, &finishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.State = domain.EpicResearchStateFromOperation(domain.BackgroundOperationState(opState))
	if producedVersion.Valid {
		a.ProducedVersion = producedVersion.Int64
	}
	if startedAt.Valid {
		a.StartedAt = startedAt.String
	}
	if finishedAt.Valid {
		a.FinishedAt = finishedAt.String
	}
	return &a, nil
}

type queuedEpicResearchRow struct {
	operationID     string
	projectID       string
	goalID          string
	workspace       string
	repoCommonDir   string
	baseSHA         string
	expectedVersion int64
	decisionID      string
	active          bool
	projectArchived bool
	projectRoot     string
	binding         EpicResearchBinding
}

func loadEpicResearchRowTx(ctx context.Context, tx *sql.Tx, opID string, state domain.BackgroundOperationState, expectedClaim string) (*queuedEpicResearchRow, error) {
	var row queuedEpicResearchRow
	var err error
	if expectedClaim != "" {
		err = tx.QueryRowContext(ctx,
			`SELECT o.id, o.project_id, a.goal_id, o.workspace, a.repo_common_dir, a.base_sha,
 a.expected_version, a.decision_id, a.active, p.archived, p.root_path, a.research_mode, a.profile_fingerprint
 FROM background_operations o
 JOIN epic_research_attempts a ON a.operation_id = o.id
 JOIN projects p ON p.id = o.project_id
 WHERE o.id = ? AND o.kind = ? AND o.state = ? AND o.claim = ?`,
			opID, string(domain.BackgroundOperationEpicResearch), string(state), expectedClaim).Scan(
			&row.operationID, &row.projectID, &row.goalID, &row.workspace, &row.repoCommonDir,
			&row.baseSHA, &row.expectedVersion, &row.decisionID, &row.active, &row.projectArchived, &row.projectRoot, &row.binding.Mode, &row.binding.Fingerprint)
	} else {
		err = tx.QueryRowContext(ctx,
			`SELECT o.id, o.project_id, a.goal_id, o.workspace, a.repo_common_dir, a.base_sha,
 a.expected_version, a.decision_id, a.active, p.archived, p.root_path, a.research_mode, a.profile_fingerprint
 FROM background_operations o
 JOIN epic_research_attempts a ON a.operation_id = o.id
 JOIN projects p ON p.id = o.project_id
 WHERE o.id = ? AND o.kind = ? AND o.state = ?`,
			opID, string(domain.BackgroundOperationEpicResearch), string(state)).Scan(
			&row.operationID, &row.projectID, &row.goalID, &row.workspace, &row.repoCommonDir,
			&row.baseSHA, &row.expectedVersion, &row.decisionID, &row.active, &row.projectArchived, &row.projectRoot, &row.binding.Mode, &row.binding.Fingerprint)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func loadQueuedEpicResearchTx(ctx context.Context, tx *sql.Tx, opID string) (*queuedEpicResearchRow, error) {
	return loadEpicResearchRowTx(ctx, tx, opID, domain.BackgroundOperationQueued, "")
}

func checkQueuedEpicResearchFreshTx(ctx context.Context, tx *sql.Tx, row *queuedEpicResearchRow) (domain.BackgroundOperationState, string, error) {
	if row.projectArchived {
		return domain.BackgroundOperationFailed, "project_archived", nil
	}
	if row.workspace != row.projectRoot {
		return domain.BackgroundOperationFailed, "project_root_changed", nil
	}
	if row.binding.Mode != "native" || len(row.binding.Fingerprint) != 64 || !validRevision(row.binding.Fingerprint) {
		return domain.BackgroundOperationFailed, "research_policy_changed", nil
	}
	goal, err := loadEpicGoalRowTx(ctx, tx, row.goalID)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) && domErr.Code == "not_found" {
			return domain.BackgroundOperationSuperseded, "goal_not_found", nil
		}
		return "", "", err
	}
	if goal.ProjectID != row.projectID {
		return domain.BackgroundOperationFailed, "goal_project_mismatch", nil
	}
	if strings.TrimSpace(goal.Brief) == "" {
		return domain.BackgroundOperationSuperseded, "goal_brief_missing", nil
	}
	var actualVersion int64
	if goal.CurrentVersion > 0 {
		latest, err := loadLatestEpicGoalVersionTx(ctx, tx, goal.ID)
		if err != nil {
			return "", "", err
		}
		actualVersion = latest.Version
	}
	if actualVersion != row.expectedVersion {
		return domain.BackgroundOperationSuperseded, "goal_version_changed", nil
	}
	decisionID, err := checkEpicResearchDecisionTx(ctx, tx, goal, actualVersion)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) && domErr.Code == "conflict" {
			return domain.BackgroundOperationSuperseded, "goal_decision_changed", nil
		}
		return "", "", err
	}
	if decisionID != row.decisionID {
		return domain.BackgroundOperationSuperseded, "goal_decision_changed", nil
	}
	return "", "", nil
}

func claimEpicResearchCandidateTx(ctx context.Context, tx *sql.Tx, opID string, now time.Time) (*ClaimedEpicResearch, bool, error) {
	row, err := loadQueuedEpicResearchTx(ctx, tx, opID)
	if err != nil {
		return nil, false, err
	}
	if row == nil || !row.active {
		return nil, false, fmt.Errorf("%w: epic research attempt %s missing active queued binding",
			ErrBackgroundOperationStateMismatch, opID)
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	staleState, staleReason, err := checkQueuedEpicResearchFreshTx(ctx, tx, row)
	if err != nil {
		return nil, false, err
	}
	if staleState != "" {
		if err := finishBackgroundOperationTx(ctx, tx, row.operationID, domain.BackgroundOperationEpicResearch,
			domain.BackgroundOperationQueued,
			staleState, staleReason, nowStr, nil); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	claim := uuid.NewV4().String()
	res, err := tx.ExecContext(ctx,
		`UPDATE background_operations
 SET state='setup', claim=?, queue_turn=`+nextProjectQueueTurnSQL+`, updated_at=?, started_at=?
 WHERE id=? AND kind=? AND state='queued' AND claim=''
  AND EXISTS (SELECT 1 FROM epic_research_attempts a WHERE a.operation_id=background_operations.id AND a.active=1)`,
		claim, row.projectID, row.projectID, nowStr, nowStr, row.operationID, string(domain.BackgroundOperationEpicResearch))
	if err != nil {
		return nil, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if n != 1 {
		return nil, false, fmt.Errorf("%w: claim epic research %s affected %d rows",
			ErrBackgroundOperationStateMismatch, row.operationID, n)
	}
	return &ClaimedEpicResearch{
		AttemptID:       row.operationID,
		Claim:           claim,
		ProjectID:       row.projectID,
		GoalID:          row.goalID,
		ExpectedVersion: row.expectedVersion,
		DecisionID:      row.decisionID,
		ProjectRoot:     row.workspace,
		RepoCommonDir:   row.repoCommonDir,
		BaseSHA:         row.baseSHA,
		Binding:         row.binding,
		ClaimedAt:       now,
	}, false, nil
}

func findEpicResearchProducedVersionTx(ctx context.Context, tx *sql.Tx, opID string) (int64, bool, error) {
	var goalID string
	err := tx.QueryRowContext(ctx, "SELECT goal_id FROM epic_research_attempts WHERE operation_id=?", opID).Scan(&goalID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var ver int64
	err = tx.QueryRowContext(ctx,
		`SELECT version FROM epic_goal_versions
 WHERE goal_id=? AND json_extract(record,'$.research_turn_id')=?
 ORDER BY version DESC LIMIT 1`, goalID, opID).Scan(&ver)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return ver, true, nil
}

// ReconcileUnservicedEpicResearch fails closed any queued epic research
// attempts whose project lacks a configured coordinator profile on startup.
func (s *Store) ReconcileUnservicedEpicResearch(ctx context.Context, servicedCoordinatorProjects map[string]bool) error {
	reasonCode := "coordinator_profile_not_configured"
	if servicedCoordinatorProjects == nil {
		reasonCode = "acp_not_configured"
	}
	return s.ReconcileUnservicedBackgroundOperations(ctx, domain.BackgroundOperationEpicResearch, servicedCoordinatorProjects, reasonCode)
}

func verifyClaimedEpicResearchRow(row *queuedEpicResearchRow, opID, projectID, goalID string, expectedVersion int64, decisionID, baseSHA string, binding EpicResearchBinding) error {
	if row == nil || !row.active ||
		row.projectID != projectID ||
		row.goalID != goalID ||
		row.expectedVersion != expectedVersion ||
		row.decisionID != decisionID || row.binding != binding ||
		(baseSHA != "" && row.baseSHA != baseSHA) {
		return fmt.Errorf("%w: epic research attempt %s claim mismatch", ErrBackgroundOperationStateMismatch, opID)
	}
	return nil
}

// LoadEpicResearchPromptContext loads the goal brief, optional prior version,
// and optional changes_requested decision for a setup-claimed research attempt,
// returning *EpicResearchStaleError if the goal or project is already stale.
func (s *Store) LoadEpicResearchPromptContext(ctx context.Context, claimed *ClaimedEpicResearch) (EpicResearchPromptContext, error) {
	if claimed == nil || !observerUUID(claimed.AttemptID) || !observerUUID(claimed.Claim) {
		return EpicResearchPromptContext{}, domain.Invalid("invalid claimed epic research")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return EpicResearchPromptContext{}, err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := loadEpicResearchRowTx(ctx, tx, claimed.AttemptID, domain.BackgroundOperationSetup, claimed.Claim)
	if err != nil {
		return EpicResearchPromptContext{}, err
	}
	if err := verifyClaimedEpicResearchRow(row, claimed.AttemptID, claimed.ProjectID, claimed.GoalID, claimed.ExpectedVersion, claimed.DecisionID, claimed.BaseSHA, claimed.Binding); err != nil {
		return EpicResearchPromptContext{}, err
	}
	staleState, staleReason, err := checkQueuedEpicResearchFreshTx(ctx, tx, row)
	if err != nil {
		return EpicResearchPromptContext{}, err
	}
	if staleState != "" {
		return EpicResearchPromptContext{}, &EpicResearchStaleError{State: staleState, ReasonCode: staleReason}
	}
	goal, err := loadEpicGoalRowTx(ctx, tx, claimed.GoalID)
	if err != nil {
		return EpicResearchPromptContext{}, err
	}
	out := EpicResearchPromptContext{Goal: goal}
	if claimed.ExpectedVersion > 0 {
		ver, err := loadLatestEpicGoalVersionTx(ctx, tx, claimed.GoalID)
		if err != nil {
			return EpicResearchPromptContext{}, err
		}
		out.LatestVersion = &ver
	}
	if claimed.DecisionID != "" {
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT record FROM epic_goal_decisions WHERE id=? AND goal_id=?",
			claimed.DecisionID, claimed.GoalID).Scan(&raw); err != nil {
			return EpicResearchPromptContext{}, err
		}
		var dec domain.EpicGoalDecision
		if err := json.Unmarshal(raw, &dec); err != nil {
			return EpicResearchPromptContext{}, err
		}
		out.Decision = &dec
	}
	return out, nil
}

// StartEpicResearchPrompt atomically verifies claim, project, goal version, and
// decision freshness before transitioning a setup research attempt to running.
// If stale, it returns *EpicResearchStaleError without releasing the setup slot
// so the caller can finish process and worktree cleanup first.
func (s *Store) StartEpicResearchPrompt(ctx context.Context, claimed *ClaimedEpicResearch) error {
	if claimed == nil || !observerUUID(claimed.AttemptID) || !observerUUID(claimed.Claim) {
		return domain.Invalid("invalid claimed epic research")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := loadEpicResearchRowTx(ctx, tx, claimed.AttemptID, domain.BackgroundOperationSetup, claimed.Claim)
	if err != nil {
		return err
	}
	if err := verifyClaimedEpicResearchRow(row, claimed.AttemptID, claimed.ProjectID, claimed.GoalID, claimed.ExpectedVersion, claimed.DecisionID, claimed.BaseSHA, claimed.Binding); err != nil {
		return err
	}
	staleState, staleReason, err := checkQueuedEpicResearchFreshTx(ctx, tx, row)
	if err != nil {
		return err
	}
	if staleState != "" {
		return &EpicResearchStaleError{State: staleState, ReasonCode: staleReason}
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx,
		`UPDATE background_operations
 SET state='running', updated_at=?
 WHERE id=? AND kind=? AND state='setup' AND claim=?
  AND EXISTS (SELECT 1 FROM epic_research_attempts a WHERE a.operation_id=background_operations.id AND a.active=1)`,
		now, claimed.AttemptID, string(domain.BackgroundOperationEpicResearch), claimed.Claim)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: start epic research prompt %s affected %d rows",
			ErrBackgroundOperationStateMismatch, claimed.AttemptID, n)
	}
	return tx.Commit()
}

// FinishEpicResearch transitions a claimed setup or running research attempt to
// a non-succeeded terminal state (failed, superseded, or unknown) after process
// and worktree cleanup has been confirmed.
func (s *Store) FinishEpicResearch(
	ctx context.Context,
	claimed *ClaimedEpicResearch,
	fromState domain.BackgroundOperationState,
	toState domain.BackgroundOperationState,
	reasonCode string,
) error {
	if claimed == nil || !observerUUID(claimed.AttemptID) || !observerUUID(claimed.Claim) ||
		(fromState != domain.BackgroundOperationSetup && fromState != domain.BackgroundOperationRunning) ||
		!domain.TerminalBackgroundOperationState(toState) || toState == domain.BackgroundOperationSucceeded {
		return domain.Invalid("invalid epic research finish transition")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	if err := finishBackgroundOperationWithClaimTx(ctx, tx, claimed.AttemptID, domain.BackgroundOperationEpicResearch,
		fromState, claimed.Claim, toState, reasonCode, now, nil); err != nil {
		return err
	}
	return tx.Commit()
}

func verifyRunningEpicResearchAttemptTx(ctx context.Context, tx *sql.Tx, turn EpicResearchTurn) error {
	row, err := loadEpicResearchRowTx(ctx, tx, turn.TurnID, domain.BackgroundOperationRunning, turn.Claim)
	if err != nil {
		return err
	}
	if err := verifyClaimedEpicResearchRow(row, turn.TurnID, turn.ProjectID, turn.GoalID, turn.ExpectedVersion, turn.DecisionID, turn.BaseSHA, turn.Binding); err != nil {
		return err
	}
	staleState, staleReason, err := checkQueuedEpicResearchFreshTx(ctx, tx, row)
	if err != nil {
		return err
	}
	if staleState != "" {
		return &EpicResearchStaleError{State: staleState, ReasonCode: staleReason}
	}
	return nil
}
