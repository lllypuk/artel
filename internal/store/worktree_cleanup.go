package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// CleanupWorkspaceCandidate combines durable workspace metadata with SQLite
// eligibility checks so worktree cleanup preview and execution stay fail-closed.
type CleanupWorkspaceCandidate struct {
	RequestID      string
	ProjectID      string
	RequestState   string
	ResultRevision string
	Workspace      RequestWorkspace
	StoreReasons   []string
}

// ListProjectWorkspacesForCleanup returns durable workspace candidates for
// projectID (optionally restricted to requestIDs) along with any SQLite-side
// blockers preventing cleanup.
func (s *Store) ListProjectWorkspacesForCleanup(ctx context.Context, projectID string, requestIDs []string) ([]CleanupWorkspaceCandidate, string, error) {
	if !observerUUID(projectID) {
		return nil, "", domain.Invalid("canonical project UUID required")
	}
	var filter map[string]bool
	if len(requestIDs) > 0 {
		filter = make(map[string]bool, len(requestIDs))
		for _, id := range requestIDs {
			if !observerUUID(id) {
				return nil, "", domain.Invalid("canonical request UUID required")
			}
			filter[id] = true
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback() }()

	var projectRoot string
	err = tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", projectID).Scan(&projectRoot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err != nil {
		return nil, "", err
	}

	rows, err := tx.QueryContext(ctx, `SELECT w.request_id,
 json_extract(r.record,'$.state'),
 coalesce(json_extract(r.record,'$.result.revision'),'')
 FROM request_workspaces w
 JOIN work_requests r ON r.id=w.request_id
 WHERE r.project_id=?
 ORDER BY w.created_at ASC, w.request_id ASC`, projectID)
	if err != nil {
		return nil, "", err
	}
	type rawRow struct {
		requestID, state, resultRev string
	}
	var rawRows []rawRow
	for rows.Next() {
		var rr rawRow
		if err := rows.Scan(&rr.requestID, &rr.state, &rr.resultRev); err != nil {
			_ = rows.Close()
			return nil, "", err
		}
		if filter != nil && !filter[rr.requestID] {
			continue
		}
		rawRows = append(rawRows, rr)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, "", err
	}
	if err := rows.Close(); err != nil {
		return nil, "", err
	}

	out := make([]CleanupWorkspaceCandidate, 0, len(rawRows))
	for _, rr := range rawRows {
		ws, found, err := loadRequestWorkspace(ctx, tx, rr.requestID)
		if err != nil || !found {
			if err != nil {
				return nil, "", err
			}
			continue
		}
		reasons, err := evaluateWorkspaceStoreCleanupBlockersTx(ctx, tx, rr.requestID, rr.state, rr.resultRev, ws)
		if err != nil {
			return nil, "", err
		}
		out = append(out, CleanupWorkspaceCandidate{
			RequestID:      rr.requestID,
			ProjectID:      projectID,
			RequestState:   rr.state,
			ResultRevision: rr.resultRev,
			Workspace:      ws,
			StoreReasons:   reasons,
		})
	}
	return out, projectRoot, tx.Commit()
}

func evaluateWorkspaceStoreCleanupBlockersTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, reqState, resultRev string,
	ws RequestWorkspace,
) ([]string, error) {
	var reasons []string
	switch ws.State {
	case RequestWorkspaceCleaned:
		reasons = append(reasons, "already_cleaned")
	case RequestWorkspaceCleaning:
		reasons = append(reasons, "cleanup_in_progress")
	case RequestWorkspaceReady:
		// Eligible for further checks.
	default:
		reasons = append(reasons, "workspace_not_ready")
	}
	if reqState != "done" || !validRevision(resultRev) {
		reasons = append(reasons, "request_not_closed")
	}
	activeExec, err := requestHasActiveExecutionForCleanupTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	if activeExec {
		reasons = append(reasons, "active_execution")
	}
	inDeliveryGroup, err := requestReferencedByOpenDeliveryGroupTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	if inDeliveryGroup {
		reasons = append(reasons, "referenced_by_delivery_group")
	}
	inMergeTrain, err := requestReferencedByActiveMergeTrainTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	if inMergeTrain {
		reasons = append(reasons, "referenced_by_merge_train")
	}
	slices.Sort(reasons)
	return slices.Compact(reasons), nil
}

func requestHasActiveExecutionForCleanupTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	queries := []struct {
		table string
		sql   string
	}{
		{"acp_assignments", "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))"},
		{"request_reviews", "SELECT EXISTS(SELECT 1 FROM request_reviews WHERE request_id=? AND state IN ('pending','running'))"},
		{"request_acceptance_runs", "SELECT EXISTS(SELECT 1 FROM request_acceptance_runs WHERE request_id=? AND state IN ('queued','running'))"},
		{"request_deliveries", "SELECT EXISTS(SELECT 1 FROM request_deliveries WHERE request_id=? AND state IN ('in_progress','unknown'))"},
	}
	for _, q := range queries {
		exists, err := hasTable(ctx, tx, q.table)
		if err != nil {
			return false, err
		}
		if !exists {
			continue
		}
		var busy bool
		if err := tx.QueryRowContext(ctx, q.sql, requestID).Scan(&busy); err != nil {
			return false, err
		}
		if busy {
			return true, nil
		}
	}
	return false, nil
}

func requestReferencedByActiveMergeTrainTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	exists, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !exists {
		return false, err
	}
	var busy bool
	err = tx.QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM merge_train_items m
			WHERE m.state NOT IN ('merged','cancelled')
			  AND (m.current_request_id=?
			       OR EXISTS(SELECT 1 FROM merge_train_revisions r WHERE r.item_id=m.id AND r.request_id=?))
		)`,
		requestID, requestID,
	).Scan(&busy)
	return busy, err
}

func requestReferencedByOpenDeliveryGroupTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	exists, err := hasTable(ctx, tx, "delivery_group_members")
	if err != nil || !exists {
		return false, err
	}
	var count int
	// A delivery unit is settled only when merge_target_branch succeeded AND no
	// delivery action on that unit remains in_progress or unknown.
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM delivery_group_members m
 JOIN delivery_groups g ON g.id=m.group_id
 WHERE m.request_id=?
 AND EXISTS(
  SELECT 1 FROM delivery_units u WHERE u.group_id=g.id
  AND (
   NOT EXISTS(
    SELECT 1 FROM delivery_unit_deliveries d
    WHERE d.unit_id=u.id AND d.action='merge_target_branch' AND d.state='succeeded'
   )
   OR EXISTS(
    SELECT 1 FROM delivery_unit_deliveries d
    WHERE d.unit_id=u.id AND d.state IN ('in_progress','unknown')
   )
  )
 )`, requestID).Scan(&count)
	if err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	// Also treat a group that has not yet been partitioned into units as active.
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM delivery_group_members m
 JOIN delivery_groups g ON g.id=m.group_id
 WHERE m.request_id=?
 AND NOT EXISTS(SELECT 1 FROM delivery_units u WHERE u.group_id=g.id)`, requestID).Scan(&count)
	return count > 0, err
}

// BeginWorktreeCleanup durably marks a ready worktree as 'cleaning' bound to
// cleanupKey before removing the directory so a crash mid-remove is uniquely
// owned by the cleanup operation that initiated it.
func (s *Store) BeginWorktreeCleanup(ctx context.Context, projectID, requestID, cleanupKey string, expected RequestWorkspace) error {
	if !observerUUID(cleanupKey) {
		return domain.Invalid("canonical cleanup idempotency UUID required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var reqProject, reqState, resultRev string
	err = tx.QueryRowContext(ctx, `SELECT project_id, json_extract(record,'$.state'),
 coalesce(json_extract(record,'$.result.revision'),'')
 FROM work_requests WHERE id=?`, requestID).Scan(&reqProject, &reqState, &resultRev)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return err
	}
	if reqProject != projectID {
		return domain.Conflict("request does not belong to project")
	}
	ws, found, err := loadRequestWorkspace(ctx, tx, requestID)
	if err != nil {
		return err
	}
	if !found || ws != expected || ws.State != RequestWorkspaceReady {
		return domain.Conflict("request workspace state changed since cleanup preview")
	}
	reasons, err := evaluateWorkspaceStoreCleanupBlockersTx(ctx, tx, requestID, reqState, resultRev, ws)
	if err != nil {
		return err
	}
	if len(reasons) > 0 {
		return domain.Conflict("request workspace is no longer eligible for cleanup: " + reasons[0])
	}
	res, err := tx.ExecContext(ctx, "UPDATE request_workspaces SET state=?, cleanup_key=? WHERE request_id=? AND state=?",
		RequestWorkspaceCleaning, cleanupKey, requestID, RequestWorkspaceReady)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return domain.Conflict("request workspace cleanup state transition failed")
	}
	return tx.Commit()
}

// FinishWorktreeCleanup transitions a cleaning worktree owned by cleanupKey to
// 'cleaned', retaining its historical branch, base_revision, cleanup_key, and
// checkout identity metadata.
func (s *Store) FinishWorktreeCleanup(ctx context.Context, requestID, cleanupKey, targetBranch, targetRev string) (RequestWorkspace, error) {
	if !observerUUID(cleanupKey) || !domain.ValidDeliveryBranchName(targetBranch) || !validRevision(targetRev) {
		return RequestWorkspace{}, domain.Invalid("canonical cleanup key, target branch and revision required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RequestWorkspace{}, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE request_workspaces
 SET state=?, cleaned_at=?, cleaned_target_branch=?, cleaned_target_revision=?
 WHERE request_id=? AND state=? AND cleanup_key=?`,
		RequestWorkspaceCleaned, now, targetBranch, targetRev, requestID, RequestWorkspaceCleaning, cleanupKey)
	if err != nil {
		return RequestWorkspace{}, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return RequestWorkspace{}, domain.Conflict("request workspace is not in cleaning state for this cleanup key")
	}
	ws, _, err := loadRequestWorkspace(ctx, tx, requestID)
	if err != nil {
		return RequestWorkspace{}, err
	}
	return ws, tx.Commit()
}

// RollbackWorktreeCleanup restores a cleaning worktree owned by cleanupKey back
// to 'ready' if removal failed cleanly while the worktree remained intact on disk.
func (s *Store) RollbackWorktreeCleanup(ctx context.Context, requestID, cleanupKey string) error {
	if !observerUUID(cleanupKey) {
		return domain.Invalid("canonical cleanup idempotency UUID required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "UPDATE request_workspaces SET state=?, cleanup_key='' WHERE request_id=? AND state=? AND cleanup_key=?",
		RequestWorkspaceReady, requestID, RequestWorkspaceCleaning, cleanupKey)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// LookupWorktreeCleanupReceipt checks for a prior idempotent cleanup receipt.
func (s *Store) LookupWorktreeCleanupReceipt(ctx context.Context, projectID, key, payloadHash string) (Result, bool, error) {
	if !observerUUID(projectID) || !observerUUID(key) {
		return Result{}, false, domain.Invalid("canonical project and idempotency UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Result{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var storedHash string
	var status int
	var body []byte
	err = tx.QueryRowContext(ctx, `SELECT payload_hash, status, body
 FROM worktree_cleanup_receipts WHERE project_id=? AND key=?`, projectID, key).Scan(&storedHash, &status, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, tx.Commit()
	}
	if err != nil {
		return Result{}, false, err
	}
	if storedHash != payloadHash {
		return Result{}, false, domain.Conflict("idempotency key already used with a different cleanup payload")
	}
	return Result{Status: status, Body: body}, true, tx.Commit()
}

// SaveWorktreeCleanupReceipt stores an idempotent cleanup response for (projectID, key)
// and deletes any matching in-progress cleanup intent in the same transaction.
func (s *Store) SaveWorktreeCleanupReceipt(ctx context.Context, projectID, key, payloadHash string, res Result) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO worktree_cleanup_receipts(
 project_id,key,payload_hash,status,body,created_at
) VALUES(?,?,?,?,?,?)`, projectID, key, payloadHash, res.Status, res.Body, now)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM worktree_cleanup_intents WHERE project_id=? AND key=?", projectID, key); err != nil {
		return err
	}
	return tx.Commit()
}

// WorktreeCleanupIntent persists the accepted cleanup operation before removing
// any directories so retries after a crash between FinishWorktreeCleanup and
// SaveWorktreeCleanupReceipt can resume or reconstruct the receipt deterministically.
type WorktreeCleanupIntent struct {
	ProjectID      string
	Key            string
	PayloadHash    string
	TargetBranch   string
	TargetRevision string
	PreviewDigest  string
	ItemsJSON      string
	CreatedAt      string
}

// SaveWorktreeCleanupIntent durably records an accepted cleanup intent.
func (s *Store) SaveWorktreeCleanupIntent(ctx context.Context, intent WorktreeCleanupIntent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := intent.CreatedAt
	if now == "" {
		now = time.Now().UTC().Format(time.RFC3339Nano)
	}
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO worktree_cleanup_intents(
 project_id,key,payload_hash,target_branch,target_revision,preview_digest,items_json,created_at
) VALUES(?,?,?,?,?,?,?,?)`,
		intent.ProjectID, intent.Key, intent.PayloadHash, intent.TargetBranch,
		intent.TargetRevision, intent.PreviewDigest, intent.ItemsJSON, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// LookupWorktreeCleanupIntent returns an unfinished cleanup intent for (projectID, key).
func (s *Store) LookupWorktreeCleanupIntent(ctx context.Context, projectID, key, payloadHash string) (WorktreeCleanupIntent, bool, error) {
	if !observerUUID(projectID) || !observerUUID(key) {
		return WorktreeCleanupIntent{}, false, domain.Invalid("canonical project and idempotency UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WorktreeCleanupIntent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var out WorktreeCleanupIntent
	err = tx.QueryRowContext(ctx, `SELECT project_id,key,payload_hash,target_branch,target_revision,preview_digest,items_json,created_at
 FROM worktree_cleanup_intents WHERE project_id=? AND key=?`, projectID, key).Scan(
		&out.ProjectID, &out.Key, &out.PayloadHash, &out.TargetBranch,
		&out.TargetRevision, &out.PreviewDigest, &out.ItemsJSON, &out.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return WorktreeCleanupIntent{}, false, tx.Commit()
	}
	if err != nil {
		return WorktreeCleanupIntent{}, false, err
	}
	if out.PayloadHash != payloadHash {
		return WorktreeCleanupIntent{}, false, domain.Conflict("idempotency key already used with a different cleanup payload")
	}
	return out, true, tx.Commit()
}

// CleaningWorkspace pairs a workspace left in 'cleaning' state with its owning
// project_id so startup recovery looks up the exact (project_id, cleanup_key)
// intent without cross-project collisions.
type CleaningWorkspace struct {
	ProjectID string
	Workspace RequestWorkspace
}

// ListCleaningWorkspaces returns every workspace currently left in 'cleaning'
// state alongside its owning project_id (for startup recovery).
func (s *Store) ListCleaningWorkspaces(ctx context.Context) ([]CleaningWorkspace, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT w.request_id, r.project_id
 FROM request_workspaces w
 JOIN work_requests r ON r.id = w.request_id
 WHERE w.state=?`, RequestWorkspaceCleaning)
	if err != nil {
		return nil, err
	}
	type pair struct {
		reqID, projID string
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.reqID, &p.projID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		pairs = append(pairs, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := make([]CleaningWorkspace, 0, len(pairs))
	for _, p := range pairs {
		ws, found, err := loadRequestWorkspace(ctx, tx, p.reqID)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, CleaningWorkspace{ProjectID: p.projID, Workspace: ws})
		}
	}
	return out, tx.Commit()
}

// LookupWorktreeCleanupIntentByKey returns the unfinished cleanup intent owned
// by (projectID, cleanupKey) matched directly against request_workspaces.cleanup_key.
func (s *Store) LookupWorktreeCleanupIntentByKey(ctx context.Context, projectID, cleanupKey string) (WorktreeCleanupIntent, bool, error) {
	if !observerUUID(projectID) || !observerUUID(cleanupKey) {
		return WorktreeCleanupIntent{}, false, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WorktreeCleanupIntent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var out WorktreeCleanupIntent
	err = tx.QueryRowContext(ctx, `SELECT project_id,key,payload_hash,target_branch,target_revision,preview_digest,items_json,created_at
 FROM worktree_cleanup_intents WHERE project_id=? AND key=?`, projectID, cleanupKey).Scan(
		&out.ProjectID, &out.Key, &out.PayloadHash, &out.TargetBranch,
		&out.TargetRevision, &out.PreviewDigest, &out.ItemsJSON, &out.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return WorktreeCleanupIntent{}, false, tx.Commit()
	}
	if err != nil {
		return WorktreeCleanupIntent{}, false, err
	}
	return out, true, tx.Commit()
}
