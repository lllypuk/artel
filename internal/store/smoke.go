package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// SmokeReservation describes the pre-spawn reservation outcome for an opt-in
// live adapter smoke run.
type SmokeReservation struct {
	Replay *Result
}

func smokeRequestHash(projectID, role string) string {
	return observerHash(struct {
		ProjectID string `json:"project_id"`
		Role      string `json:"role"`
	}{
		ProjectID: projectID,
		Role:      role,
	})
}

// LookupProjectSmokeRun checks for an existing smoke reservation or completed
// report without modifying SQLite so completed replays remain available even
// if ACP configuration is later changed or disabled.
func (s *Store) LookupProjectSmokeRun(ctx context.Context, key, projectID, role string) (SmokeReservation, bool, error) {
	if !observerUUID(key) {
		return SmokeReservation{}, false, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(projectID) {
		return SmokeReservation{}, false, domain.Invalid("canonical project UUID required")
	}
	if role != "developer" && role != "coordinator" {
		return SmokeReservation{}, false, domain.Invalid("role must be developer or coordinator")
	}
	reqHash := smokeRequestHash(projectID, role)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SmokeReservation{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, found, err := lookupExistingSmokeRunTx(ctx, tx, key, reqHash)
	if err != nil {
		return SmokeReservation{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return SmokeReservation{}, false, err
	}
	return res, found, nil
}

// ReserveProjectSmokeRun atomically checks idempotent replay and reserves a
// single active smoke slot for (projectID, role) before any adapter subprocess
// is spawned. The SQLite write transaction commits immediately so no database
// lock is held while the adapter turn executes.
func (s *Store) ReserveProjectSmokeRun(ctx context.Context, key, projectID, role string) (SmokeReservation, error) {
	if !observerUUID(key) {
		return SmokeReservation{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(projectID) {
		return SmokeReservation{}, domain.Invalid("canonical project UUID required")
	}
	if role != "developer" && role != "coordinator" {
		return SmokeReservation{}, domain.Invalid("role must be developer or coordinator")
	}
	reqHash := smokeRequestHash(projectID, role)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SmokeReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if res, found, err := lookupExistingSmokeRunTx(ctx, tx, key, reqHash); err != nil {
		return SmokeReservation{}, err
	} else if found {
		return res, tx.Commit()
	}

	var archived bool
	if err := tx.QueryRowContext(ctx, "SELECT archived FROM projects WHERE id=?", projectID).Scan(&archived); errors.Is(err, sql.ErrNoRows) {
		return SmokeReservation{}, &domain.Error{Code: "not_found", Message: "project not found"}
	} else if err != nil {
		return SmokeReservation{}, err
	} else if archived {
		return SmokeReservation{}, domain.Conflict("project is archived")
	}

	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `INSERT INTO project_smoke_runs(
 idempotency_key,project_id,role,request_hash,state,status_code,result_json,started_at
) VALUES(?,?,?,?,'in_progress',0,'',?)`, key, projectID, role, reqHash, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return SmokeReservation{}, domain.Conflict("smoke check already in progress for this project and role")
		}
		return SmokeReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return SmokeReservation{}, err
	}
	return SmokeReservation{}, nil
}

func lookupExistingSmokeRunTx(ctx context.Context, tx *sql.Tx, key, reqHash string) (SmokeReservation, bool, error) {
	var storedHash, state, resultJSON string
	var statusCode int
	err := tx.QueryRowContext(ctx, `SELECT request_hash,state,status_code,result_json
 FROM project_smoke_runs WHERE idempotency_key=?`, key).Scan(&storedHash, &state, &statusCode, &resultJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return SmokeReservation{}, false, nil
	}
	if err != nil {
		return SmokeReservation{}, false, err
	}
	if storedHash != reqHash {
		return SmokeReservation{}, false, domain.Conflict("idempotency key already used with different smoke parameters")
	}
	switch state {
	case "completed":
		return SmokeReservation{Replay: &Result{Status: statusCode, Body: []byte(resultJSON)}}, true, nil
	case "in_progress":
		return SmokeReservation{}, false, domain.Conflict("smoke check with this idempotency key is already in progress")
	case "unknown":
		return SmokeReservation{}, false, domain.Conflict("smoke_outcome_unknown: previous smoke run outcome is unknown after restart; use a new idempotency key to re-run")
	default:
		return SmokeReservation{}, false, domain.Conflict("smoke run state is ambiguous")
	}
}

// CompleteProjectSmokeRun persists the final sanitized smoke report for an
// in-progress reservation so retries with the same idempotency key replay
// without spawning another adapter turn.
func (s *Store) CompleteProjectSmokeRun(ctx context.Context, key string, statusCode int, body []byte) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `UPDATE project_smoke_runs
 SET state='completed', status_code=?, result_json=?, finished_at=?
 WHERE idempotency_key=? AND state='in_progress'`, statusCode, string(body), now, key)
	return err
}

// MarkProjectSmokeRunUnknown records an unknown outcome when a spawned smoke
// run cannot be cleanly finalized, preventing automatic paid retries on the
// same idempotency key.
func (s *Store) MarkProjectSmokeRunUnknown(ctx context.Context, key string) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `UPDATE project_smoke_runs
 SET state='unknown', finished_at=?
 WHERE idempotency_key=? AND state='in_progress'`, now, key)
	return err
}

// RecoverProjectSmokeRuns transitions any smoke reservations left in_progress
// across a daemon crash or restart into unknown so callers never silently
// trigger duplicate paid adapter runs on replay.
func (s *Store) RecoverProjectSmokeRuns(ctx context.Context) error {
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `UPDATE project_smoke_runs
 SET state='unknown', finished_at=?
 WHERE state='in_progress'`, now)
	return err
}

// ProjectSmokeHistoryRecord is a sanitized read-only summary of the latest
// smoke run row for one (project, role) without idempotency keys or hashes.
type ProjectSmokeHistoryRecord struct {
	Role       string
	State      string
	StartedAt  string
	FinishedAt string
	Report     *domain.ProjectSmokeReport
}

// LatestProjectSmokeRuns reads the latest durable smoke run per role
// ('developer' / 'coordinator') for projectID without launching any adapter.
func (s *Store) LatestProjectSmokeRuns(ctx context.Context, projectID string) (map[string]ProjectSmokeHistoryRecord, error) {
	if !observerUUID(projectID) {
		return nil, domain.Invalid("canonical project UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	hasTbl, err := hasTable(ctx, tx, "project_smoke_runs")
	if err != nil || !hasTbl {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT role, state, result_json, started_at, coalesce(finished_at,'')
 FROM project_smoke_runs
 WHERE project_id=?
 ORDER BY rowid DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out map[string]ProjectSmokeHistoryRecord
	for rows.Next() {
		var role, state, resultJSON, startedAt, finishedAt string
		if err := rows.Scan(&role, &state, &resultJSON, &startedAt, &finishedAt); err != nil {
			return nil, err
		}
		if out != nil {
			if _, exists := out[role]; exists {
				continue
			}
		} else {
			out = make(map[string]ProjectSmokeHistoryRecord)
		}
		rec := ProjectSmokeHistoryRecord{
			Role:       role,
			State:      state,
			StartedAt:  startedAt,
			FinishedAt: finishedAt,
		}
		if state == "completed" && strings.TrimSpace(resultJSON) != "" {
			var rep domain.ProjectSmokeReport
			if json.Unmarshal([]byte(resultJSON), &rep) == nil {
				rec.Report = &rep
			}
		}
		out[role] = rec
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}
