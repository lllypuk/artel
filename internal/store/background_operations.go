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

// errBackgroundOperationStateMismatch reports that an expected background
// operation was not matched by a state transition, requiring the enclosing
// transaction to roll back.
var errBackgroundOperationStateMismatch = errors.New("background operation state mismatch")

const nextProjectQueueTurnSQL = `1 + max(
 coalesce((SELECT max(last_turn) FROM acp_request_queue WHERE project_id=?), 0),
 coalesce((SELECT max(queue_turn) FROM background_operations WHERE project_id=?), 0)
)`

func finishBackgroundOperationTx(
	ctx context.Context,
	tx *sql.Tx,
	opID string,
	kind domain.BackgroundOperationKind,
	fromState domain.BackgroundOperationState,
	toState domain.BackgroundOperationState,
	reasonCode, now string,
) error {
	if strings.TrimSpace(string(kind)) == "" ||
		!domain.ValidBackgroundOperationState(fromState) ||
		domain.TerminalBackgroundOperationState(fromState) ||
		!domain.TerminalBackgroundOperationState(toState) {
		return domain.Invalid("invalid background operation state transition")
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE background_operations
 SET state=?, claim='', reason_code=?, updated_at=?, finished_at=coalesce(finished_at, ?)
 WHERE id=? AND kind=? AND state=?`,
		string(toState), reasonCode, now, now, opID, string(kind), string(fromState))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: finish background operation %s (%s %s->%s) affected %d rows",
			errBackgroundOperationStateMismatch, opID, kind, fromState, toState, n)
	}
	return nil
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
// fail cleanly; running operations record unknown without automatic retries.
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
	var err error
	if op.state == domain.BackgroundOperationSetup {
		err = finishBackgroundOperationTx(ctx, tx, op.id, op.kind,
			domain.BackgroundOperationSetup,
			domain.BackgroundOperationFailed, "daemon_restart_before_prompt", now)
	} else {
		err = finishBackgroundOperationTx(ctx, tx, op.id, op.kind,
			domain.BackgroundOperationRunning,
			domain.BackgroundOperationUnknown, "daemon_restart_outcome_unknown", now)
	}
	if err != nil {
		return err
	}
	if op.kind == domain.BackgroundOperationRequestResearch {
		return recoverRequestResearchOpTx(ctx, tx, op.id, "daemon_restart", now)
	}
	return nil
}

// A project archive can remove the last worker that would check queued work.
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
		`SELECT bo.id, bo.kind
 FROM background_operations bo
 JOIN projects p ON p.id=bo.project_id
 WHERE bo.state='queued' AND p.archived=1
 ORDER BY bo.rowid`)
	if err != nil {
		return err
	}
	type staleOp struct {
		id   string
		kind domain.BackgroundOperationKind
	}
	var ops []staleOp
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			_ = rows.Close()
			return err
		}
		ops = append(ops, staleOp{id: id, kind: domain.BackgroundOperationKind(kind)})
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
			domain.BackgroundOperationFailed, "project_archived", now); err != nil {
			return err
		}
		if op.kind == domain.BackgroundOperationRequestResearch {
			if err := recoverRequestResearchOpTx(ctx, tx, op.id, "project_archived", now); err != nil {
				return err
			}
		}
	}
	return nil
}
