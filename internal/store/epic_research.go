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

// EnqueueEpicResearchInput records an owner's explicit request for one
// isolated coordinator research attempt against a managed epic goal.
// ProjectRoot, RepoCommonDir, and BaseSHA are pinned by the daemon outside
// SQLite and excluded from idempotency hashing so replaying the same owner
// command after HEAD advances still returns the original receipt and BaseSHA.
type EnqueueEpicResearchInput struct {
	ProjectID       string `json:"project_id"`
	ExpectedVersion int64  `json:"expected_version"`
	ProjectRoot     string `json:"-"`
	RepoCommonDir   string `json:"-"`
	BaseSHA         string `json:"-"`
}

type backgroundOperationInsert struct {
	ID        string
	Kind      domain.BackgroundOperationKind
	ProjectID string
	Workspace string
	Now       string
}

func migrateEpicResearch(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 30 {
		if _, err := tx.ExecContext(ctx, epicResearchSchema); err != nil {
			return fmt.Errorf("upgrade epic research schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT id,kind,project_id,workspace,state,claim,reason_code,created_at,updated_at,started_at,finished_at FROM background_operations LIMIT 0",
		"SELECT operation_id,goal_id,project_id,expected_version,decision_id,repo_common_dir,base_sha,produced_version,active FROM epic_research_attempts LIMIT 0",
	}, "invalid epic research schema")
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

func insertBackgroundOperationTx(ctx context.Context, tx *sql.Tx, op backgroundOperationInsert) error {
	if !observerUUID(op.ID) || !domain.ValidBackgroundOperationKind(op.Kind) ||
		!observerUUID(op.ProjectID) || !validWorkspacePath(op.Workspace) {
		return domain.Invalid("invalid background operation metadata")
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO background_operations(id,kind,project_id,workspace,state,claim,reason_code,created_at,updated_at)
 VALUES(?,?,?,?,'queued','','',?,?)`,
		op.ID, string(op.Kind), op.ProjectID, op.Workspace, op.Now, op.Now)
	return err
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

func enqueueEpicResearchTx(ctx context.Context, tx *sql.Tx, goalID, key string, in EnqueueEpicResearchInput, now string) ([]byte, error) {
	if err := validateEnqueueEpicResearchPinnedGit(in); err != nil {
		return nil, err
	}
	if err := writableProjectTx(ctx, tx, in.ProjectID); err != nil {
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
		`INSERT INTO epic_research_attempts(operation_id,goal_id,project_id,expected_version,decision_id,repo_common_dir,base_sha,active)
 VALUES(?,?,?,?,?,?,?,1)`,
		attemptID, goal.ID, in.ProjectID, actualVersion, decisionID, in.RepoCommonDir, in.BaseSHA); err != nil {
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
