package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// ErrBackgroundOperationStateMismatch reports that an expected background
// operation or its active kind-specific binding was not matched by a state
// transition, requiring the enclosing transaction to roll back.
var ErrBackgroundOperationStateMismatch = errors.New("background operation state mismatch")

type backgroundOperationInsert struct {
	ID        string
	Kind      domain.BackgroundOperationKind
	ProjectID string
	Workspace string
	Now       string
}

func supportedBackgroundOperationKinds(opts ProjectWorkClaimOptions) []string {
	if !opts.IncludeResearch {
		return []string{}
	}
	return []string{string(domain.BackgroundOperationEpicResearch)}
}

const nextProjectQueueTurnSQL = `1 + max(
 coalesce((SELECT max(last_turn) FROM acp_request_queue WHERE project_id=?), 0),
 coalesce((SELECT max(queue_turn) FROM background_operations WHERE project_id=?), 0)
)`

func insertBackgroundOperationTx(ctx context.Context, tx *sql.Tx, op backgroundOperationInsert) error {
	if !observerUUID(op.ID) || !domain.ValidBackgroundOperationKind(op.Kind) ||
		!observerUUID(op.ProjectID) || !validWorkspacePath(op.Workspace) {
		return domain.Invalid("invalid background operation metadata")
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO background_operations(id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at)
 VALUES(?,?,?,?,'queued','','',
  max(
   coalesce((SELECT max(last_turn) FROM acp_request_queue WHERE project_id=?), 0),
   coalesce((SELECT max(queue_turn) FROM background_operations WHERE project_id=?), 0)
  ),?,?)`,
		op.ID, string(op.Kind), op.ProjectID, op.Workspace, op.ProjectID, op.ProjectID, op.Now, op.Now)
	return err
}

func finishBackgroundOperationTx(
	ctx context.Context,
	tx *sql.Tx,
	opID string,
	kind domain.BackgroundOperationKind,
	fromState domain.BackgroundOperationState,
	toState domain.BackgroundOperationState,
	reasonCode, now string,
	producedVersion *int64,
) error {
	return finishBackgroundOperationWithClaimTx(ctx, tx, opID, kind, fromState, "", toState, reasonCode, now, producedVersion)
}

func finishBackgroundOperationWithClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	opID string,
	kind domain.BackgroundOperationKind,
	fromState domain.BackgroundOperationState,
	expectedClaim string,
	toState domain.BackgroundOperationState,
	reasonCode, now string,
	producedVersion *int64,
) error {
	if strings.TrimSpace(string(kind)) == "" ||
		!domain.ValidBackgroundOperationState(fromState) ||
		domain.TerminalBackgroundOperationState(fromState) ||
		!domain.TerminalBackgroundOperationState(toState) {
		return domain.Invalid("invalid background operation state transition")
	}
	var res sql.Result
	var err error
	if expectedClaim != "" {
		res, err = tx.ExecContext(ctx,
			`UPDATE background_operations
 SET state=?, claim='', reason_code=?, updated_at=?, finished_at=coalesce(finished_at, ?)
 WHERE id=? AND kind=? AND state=? AND claim=?`,
			string(toState), reasonCode, now, now, opID, string(kind), string(fromState), expectedClaim)
	} else {
		res, err = tx.ExecContext(ctx,
			`UPDATE background_operations
 SET state=?, claim='', reason_code=?, updated_at=?, finished_at=coalesce(finished_at, ?)
 WHERE id=? AND kind=? AND state=?`,
			string(toState), reasonCode, now, now, opID, string(kind), string(fromState))
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: finish background operation %s (%s %s->%s) affected %d rows",
			ErrBackgroundOperationStateMismatch, opID, kind, fromState, toState, n)
	}
	if kind == domain.BackgroundOperationEpicResearch {
		var attemptRes sql.Result
		if producedVersion != nil {
			attemptRes, err = tx.ExecContext(ctx,
				"UPDATE epic_research_attempts SET produced_version=?, active=0 WHERE operation_id=? AND active=1",
				*producedVersion, opID)
		} else {
			attemptRes, err = tx.ExecContext(ctx,
				"UPDATE epic_research_attempts SET active=0 WHERE operation_id=? AND active=1",
				opID)
		}
		if err != nil {
			return err
		}
		an, err := attemptRes.RowsAffected()
		if err != nil {
			return err
		}
		if an != 1 {
			return fmt.Errorf("%w: deactivate epic research attempt %s affected %d rows",
				ErrBackgroundOperationStateMismatch, opID, an)
		}
	}
	return nil
}

func claimBackgroundOperationTx(
	ctx context.Context,
	tx *sql.Tx,
	cand workCandidate,
	now time.Time,
) (*ClaimedProjectWork, bool, error) {
	switch domain.BackgroundOperationKind(cand.bgKind) {
	case domain.BackgroundOperationEpicResearch:
		claimed, staleStopped, err := claimEpicResearchCandidateTx(ctx, tx, cand.bgOpID, now)
		if err != nil || staleStopped || claimed == nil {
			return nil, staleStopped, err
		}
		return &ClaimedProjectWork{Research: claimed}, false, nil
	default:
		return nil, false, nil
	}
}

type activeBackgroundOpRow struct {
	id    string
	kind  domain.BackgroundOperationKind
	state domain.BackgroundOperationState
}

func loadActiveBackgroundOpsTx(ctx context.Context, tx *sql.Tx) ([]activeBackgroundOpRow, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT id, kind, state FROM background_operations WHERE state IN ('setup','running') ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ops []activeBackgroundOpRow
	for rows.Next() {
		var op activeBackgroundOpRow
		var kind, state string
		if err := rows.Scan(&op.id, &kind, &state); err != nil {
			return nil, err
		}
		op.kind = domain.BackgroundOperationKind(kind)
		op.state = domain.BackgroundOperationState(state)
		ops = append(ops, op)
	}
	return ops, rows.Err()
}

// RecoverBackgroundOperations reconciles background operations left in setup or
// running across a daemon crash or shutdown after CleanupLock confirms prior
// child processes exited. Queued operations stay in the queue; setup operations
// fail cleanly; running operations check durable completion evidence before
// recording unknown without automatic retries.
func (s *Store) RecoverBackgroundOperations(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasBG, err := hasTable(ctx, tx, "background_operations")
	if err != nil || !hasBG {
		return err
	}
	ops, err := loadActiveBackgroundOpsTx(ctx, tx)
	if err != nil {
		return err
	}
	if len(ops) == 0 {
		return nil
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	for _, op := range ops {
		if err := recoverBackgroundOpTx(ctx, tx, op, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func recoverBackgroundOpTx(ctx context.Context, tx *sql.Tx, op activeBackgroundOpRow, now string) error {
	if op.state == domain.BackgroundOperationSetup {
		return finishBackgroundOperationTx(ctx, tx, op.id, op.kind,
			domain.BackgroundOperationSetup,
			domain.BackgroundOperationFailed, "daemon_restart_before_prompt", now, nil)
	}
	if op.kind == domain.BackgroundOperationEpicResearch {
		ver, found, err := findEpicResearchProducedVersionTx(ctx, tx, op.id)
		if err != nil {
			return err
		}
		if found {
			return finishBackgroundOperationTx(ctx, tx, op.id, op.kind,
				domain.BackgroundOperationRunning,
				domain.BackgroundOperationSucceeded, "", now, &ver)
		}
	}
	return finishBackgroundOperationTx(ctx, tx, op.id, op.kind,
		domain.BackgroundOperationRunning,
		domain.BackgroundOperationUnknown, "daemon_restart_outcome_unknown", now, nil)
}

// A project edit can remove the last worker that would check queued work.
// Finish stale entries in the edit transaction. Setup and running operations
// retain their slots until cleanup finishes.
func failStaleQueuedBackgroundOperationsTx(ctx context.Context, tx *sql.Tx, now string) error {
	hasBG, err := hasTable(ctx, tx, "background_operations")
	if err != nil || !hasBG {
		return err
	}
	if strings.TrimSpace(now) == "" {
		now = time.Now().UTC().Format(time.RFC3339Nano)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT bo.id, bo.kind, p.archived
 FROM background_operations bo
 JOIN projects p ON p.id=bo.project_id
 WHERE bo.state='queued' AND (p.archived=1 OR (bo.kind=? AND bo.workspace<>p.root_path))
 ORDER BY bo.rowid`, string(domain.BackgroundOperationEpicResearch))
	if err != nil {
		return err
	}
	type staleOp struct {
		id     string
		kind   domain.BackgroundOperationKind
		reason string
	}
	var ops []staleOp
	for rows.Next() {
		var id, kind string
		var archived bool
		if err := rows.Scan(&id, &kind, &archived); err != nil {
			_ = rows.Close()
			return err
		}
		reason := "project_root_changed"
		if archived {
			reason = "project_archived"
		}
		ops = append(ops, staleOp{id: id, kind: domain.BackgroundOperationKind(kind), reason: reason})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, op := range ops {
		if err := finishBackgroundOperationTx(ctx, tx, op.id, op.kind,
			domain.BackgroundOperationQueued,
			domain.BackgroundOperationFailed, op.reason, now, nil); err != nil {
			return err
		}
	}
	return nil
}

// ReconcileUnservicedBackgroundOperations marks queued operations of kind whose
// projects are archived or absent from servicedProjects as failed with
// project_archived or reasonCode. Unknown or other kinds are untouched.
func (s *Store) ReconcileUnservicedBackgroundOperations(
	ctx context.Context,
	kind domain.BackgroundOperationKind,
	servicedProjects map[string]bool,
	reasonCode string,
) error {
	if !domain.ValidBackgroundOperationKind(kind) {
		return domain.Invalid("unsupported background operation kind")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasBG, err := hasTable(ctx, tx, "background_operations")
	if err != nil || !hasBG {
		return err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT bo.id, bo.project_id, p.archived
 FROM background_operations bo
 JOIN projects p ON p.id=bo.project_id
 WHERE bo.kind=? AND bo.state='queued'
 ORDER BY bo.rowid`,
		string(kind))
	if err != nil {
		return err
	}
	type reconcileOp struct {
		id     string
		reason string
	}
	var toFail []reconcileOp
	for rows.Next() {
		var id, projectID string
		var archived bool
		if err := rows.Scan(&id, &projectID, &archived); err != nil {
			_ = rows.Close()
			return err
		}
		if archived {
			toFail = append(toFail, reconcileOp{id: id, reason: "project_archived"})
			continue
		}
		if !servicedProjects[projectID] {
			toFail = append(toFail, reconcileOp{id: id, reason: reasonCode})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(toFail) == 0 {
		return nil
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	for _, op := range toFail {
		if err := finishBackgroundOperationTx(ctx, tx, op.id, kind,
			domain.BackgroundOperationQueued,
			domain.BackgroundOperationFailed, op.reason, now, nil); err != nil {
			return err
		}
	}
	return tx.Commit()
}
