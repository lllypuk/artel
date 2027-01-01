package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	RequestWorkspaceBinding      = "binding"
	RequestWorkspaceReady        = "ready"
	RequestWorkspaceCleaning     = "cleaning"
	RequestWorkspaceCleaned      = "cleaned"
	RequestWorkspaceBranchPrefix = "artel/request/"
	CardWorkspaceBranchPrefix    = "artel/task/"
)

// RequestWorkspaceIdentity records the durable filesystem and Git admin
// identity of a verified ready linked worktree checkout.
type RequestWorkspaceIdentity struct {
	WorktreeDev string
	WorktreeIno string
	GitFileDev  string
	GitFileIno  string
	AdminGitDir string
	AdminMarker string
}

// RequestWorkspace records the durable local Git branch and linked worktree
// binding for one autonomous work request.
type RequestWorkspace struct {
	RequestID             string                   `json:"request_id"`
	CardID                string                   `json:"card_id,omitempty"`
	ProjectRoot           string                   `json:"project_root"`
	RepoCommonDir         string                   `json:"repo_common_dir"`
	BaseRevision          string                   `json:"base_revision"`
	Branch                string                   `json:"branch"`
	WorktreePath          string                   `json:"worktree_path"`
	State                 string                   `json:"state"`
	CreatedAt             string                   `json:"created_at"`
	ReadyAt               string                   `json:"ready_at,omitempty"`
	CleanedAt             string                   `json:"cleaned_at,omitempty"`
	CleanedTargetBranch   string                   `json:"cleaned_target_branch,omitempty"`
	CleanedTargetRevision string                   `json:"cleaned_target_revision,omitempty"`
	CleanupKey            string                   `json:"-"`
	Identity              RequestWorkspaceIdentity `json:"-"`
}

// IsCardWorkspace reports whether w binds an isolated per-task card worktree.
func (w RequestWorkspace) IsCardWorkspace() bool {
	return w.CardID != ""
}

// ExpectedBranch returns the canonical local Git branch name for w.
func (w RequestWorkspace) ExpectedBranch() string {
	if w.CardID != "" {
		return CardWorkspaceBranchPrefix + w.CardID
	}
	return RequestWorkspaceBranchPrefix + w.RequestID
}

// ExpectedWorktreeDirName returns the canonical leaf directory name under
// <dataDir>.worktrees for w.
func (w RequestWorkspace) ExpectedWorktreeDirName() string {
	if w.CardID != "" {
		return "task-" + w.CardID
	}
	return w.RequestID
}

func migrateRequestWorkspaces(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 12 {
		if _, err := tx.ExecContext(ctx, requestWorkspacesSchema); err != nil {
			return fmt.Errorf("upgrade request workspaces schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker FROM request_workspaces LIMIT 0",
	}, "invalid request workspaces schema")
}

func validWorkspacePath(p string) bool {
	return validResultText(p, 4096, true) && filepath.IsAbs(p) && filepath.Clean(p) == p
}

func validDecimalUint64(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && strconv.FormatUint(n, 10) == s
}

func validateWorkspaceIdentity(id RequestWorkspaceIdentity) error {
	if !validDecimalUint64(id.WorktreeDev) || !validDecimalUint64(id.WorktreeIno) ||
		!validDecimalUint64(id.GitFileDev) || !validDecimalUint64(id.GitFileIno) {
		return domain.Invalid("canonical checkout device and inode required")
	}
	if !validWorkspacePath(id.AdminGitDir) {
		return domain.Invalid("canonical worktree admin directory required")
	}
	if !observerUUID(id.AdminMarker) {
		return domain.Invalid("canonical admin marker UUID required")
	}
	return nil
}

func validatePinWorkspaceInput(in RequestWorkspace) error {
	if !observerUUID(in.RequestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if !validWorkspacePath(in.ProjectRoot) || !validWorkspacePath(in.RepoCommonDir) || !validWorkspacePath(in.WorktreePath) {
		return domain.Invalid("canonical workspace paths required")
	}
	if !validRevision(in.BaseRevision) {
		return domain.Invalid("canonical base revision required")
	}
	if in.Branch != RequestWorkspaceBranchPrefix+in.RequestID {
		return domain.Invalid("canonical request branch required")
	}
	if in.State != "" && in.State != RequestWorkspaceBinding {
		return domain.Invalid("initial workspace binding state must be binding")
	}
	return nil
}

func domainRequestWorkspace(ws RequestWorkspace, found bool) *domain.RequestWorkspace {
	if !found {
		return nil
	}
	return &domain.RequestWorkspace{
		BaseRevision:          ws.BaseRevision,
		Branch:                ws.Branch,
		Path:                  ws.WorktreePath,
		State:                 ws.State,
		CleanedAt:             ws.CleanedAt,
		CleanedTargetBranch:   ws.CleanedTargetBranch,
		CleanedTargetRevision: ws.CleanedTargetRevision,
	}
}

func loadRequestWorkspace(ctx context.Context, tx *sql.Tx, requestID string) (RequestWorkspace, bool, error) {
	var ws RequestWorkspace
	var readyAt, cleanedAt, wtDev, wtIno, gfDev, gfIno, adminDir, adminMarker sql.NullString
	var cleanedBranch, cleanedRev, cleanupKey sql.NullString
	hasCleaned, err := hasColumn(ctx, tx, "request_workspaces", "cleanup_key")
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	if hasCleaned {
		err = tx.QueryRowContext(ctx, `SELECT request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,
 cleaned_at,cleaned_target_branch,cleaned_target_revision,cleanup_key,
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
 FROM request_workspaces WHERE request_id=?`, requestID).Scan(
			&ws.RequestID, &ws.ProjectRoot, &ws.RepoCommonDir, &ws.BaseRevision,
			&ws.Branch, &ws.WorktreePath, &ws.State, &ws.CreatedAt, &readyAt,
			&cleanedAt, &cleanedBranch, &cleanedRev, &cleanupKey,
			&wtDev, &wtIno, &gfDev, &gfIno, &adminDir, &adminMarker)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
 FROM request_workspaces WHERE request_id=?`, requestID).Scan(
			&ws.RequestID, &ws.ProjectRoot, &ws.RepoCommonDir, &ws.BaseRevision,
			&ws.Branch, &ws.WorktreePath, &ws.State, &ws.CreatedAt, &readyAt,
			&wtDev, &wtIno, &gfDev, &gfIno, &adminDir, &adminMarker)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return RequestWorkspace{}, false, nil
	}
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	if readyAt.Valid {
		ws.ReadyAt = readyAt.String
	}
	if cleanedAt.Valid {
		ws.CleanedAt = cleanedAt.String
	}
	if cleanedBranch.Valid {
		ws.CleanedTargetBranch = cleanedBranch.String
	}
	if cleanedRev.Valid {
		ws.CleanedTargetRevision = cleanedRev.String
	}
	if cleanupKey.Valid {
		ws.CleanupKey = cleanupKey.String
	}
	ws.Identity = RequestWorkspaceIdentity{
		WorktreeDev: wtDev.String,
		WorktreeIno: wtIno.String,
		GitFileDev:  gfDev.String,
		GitFileIno:  gfIno.String,
		AdminGitDir: adminDir.String,
		AdminMarker: adminMarker.String,
	}
	return ws, true, nil
}

// ActiveSiblingWorkspace summarizes another active in_progress request sharing
// the same Git repository common directory in a non-archived project.
type ActiveSiblingWorkspace struct {
	RequestID       string
	ProtocolVersion string
	ProjectID       string
	ProjectName     string
	RequestGoal     string
	ProjectRoot     string
	Workspace       RequestWorkspace
	HasWorkspace    bool
}

// ListActiveSiblingWorkspaces returns up to limit active in_progress requests
// with ready request or card workspaces in the same Git repository (excluding
// excludeRequestID), ordered deterministically by request creation rowid and request_id.
func (s *Store) ListActiveSiblingWorkspaces(ctx context.Context, repoCommonDir, excludeRequestID string, limit int) ([]ActiveSiblingWorkspace, bool, error) {
	if !validWorkspacePath(repoCommonDir) || !observerUUID(excludeRequestID) {
		return nil, false, domain.Invalid("canonical repository path and request UUID required")
	}
	if limit <= 0 {
		limit = 20
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	hasCardWS, err := hasTable(ctx, tx, "card_workspaces")
	if err != nil {
		return nil, false, err
	}
	query := `SELECT wr.id, coalesce(json_extract(wr.record,'$.protocol_version'),''),
 wr.project_id, coalesce(json_extract(p.record,'$.name'),''), p.root_path, coalesce(json_extract(wr.record,'$.goal'),''),
 rw.request_id IS NOT NULL,
 coalesce(rw.project_root,''), coalesce(rw.repo_common_dir,''), coalesce(rw.base_revision,''),
 coalesce(rw.branch,''), coalesce(rw.worktree_path,''), coalesce(rw.state,''), coalesce(rw.created_at,''),
 rw.ready_at, rw.worktree_dev, rw.worktree_ino, rw.git_file_dev, rw.git_file_ino, rw.admin_git_dir, rw.admin_marker
 FROM work_requests wr
 JOIN projects p ON p.id = wr.project_id
 LEFT JOIN request_workspaces rw ON rw.request_id = wr.id AND rw.repo_common_dir = ? AND rw.state = ?
 WHERE wr.id != ? AND json_extract(wr.record,'$.state') = 'in_progress' AND p.archived = 0
   AND rw.request_id IS NOT NULL
 ORDER BY wr.rowid ASC, wr.id ASC
 LIMIT ?`
	args := []any{repoCommonDir, RequestWorkspaceReady, excludeRequestID, limit + 1}
	if hasCardWS {
		query = `SELECT wr.id, coalesce(json_extract(wr.record,'$.protocol_version'),''),
 wr.project_id, coalesce(json_extract(p.record,'$.name'),''), p.root_path, coalesce(json_extract(wr.record,'$.goal'),''),
 rw.request_id IS NOT NULL,
 coalesce(rw.project_root,''), coalesce(rw.repo_common_dir,''), coalesce(rw.base_revision,''),
 coalesce(rw.branch,''), coalesce(rw.worktree_path,''), coalesce(rw.state,''), coalesce(rw.created_at,''),
 rw.ready_at, rw.worktree_dev, rw.worktree_ino, rw.git_file_dev, rw.git_file_ino, rw.admin_git_dir, rw.admin_marker
 FROM work_requests wr
 JOIN projects p ON p.id = wr.project_id
 LEFT JOIN request_workspaces rw ON rw.request_id = wr.id AND rw.repo_common_dir = ? AND rw.state = ?
 WHERE wr.id != ? AND json_extract(wr.record,'$.state') = 'in_progress' AND p.archived = 0
   AND (rw.request_id IS NOT NULL OR EXISTS (
     SELECT 1 FROM card_workspaces cw WHERE cw.request_id = wr.id AND cw.repo_common_dir = ? AND cw.state = ?
   ))
 ORDER BY wr.rowid ASC, wr.id ASC
 LIMIT ?`
		args = []any{repoCommonDir, RequestWorkspaceReady, excludeRequestID, repoCommonDir, RequestWorkspaceReady, limit + 1}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var peers []ActiveSiblingWorkspace
	truncated := false
	for rows.Next() {
		if len(peers) >= limit {
			truncated = true
			break
		}
		var peer ActiveSiblingWorkspace
		var readyAt, wtDev, wtIno, gfDev, gfIno, adminDir, adminMarker sql.NullString
		if err := rows.Scan(
			&peer.RequestID, &peer.ProtocolVersion,
			&peer.ProjectID, &peer.ProjectName, &peer.ProjectRoot, &peer.RequestGoal,
			&peer.HasWorkspace,
			&peer.Workspace.ProjectRoot, &peer.Workspace.RepoCommonDir, &peer.Workspace.BaseRevision,
			&peer.Workspace.Branch, &peer.Workspace.WorktreePath, &peer.Workspace.State,
			&peer.Workspace.CreatedAt, &readyAt,
			&wtDev, &wtIno, &gfDev, &gfIno, &adminDir, &adminMarker,
		); err != nil {
			return nil, false, err
		}
		if peer.HasWorkspace {
			peer.Workspace.RequestID = peer.RequestID
			if readyAt.Valid {
				peer.Workspace.ReadyAt = readyAt.String
			}
			peer.Workspace.Identity = RequestWorkspaceIdentity{
				WorktreeDev: wtDev.String,
				WorktreeIno: wtIno.String,
				GitFileDev:  gfDev.String,
				GitFileIno:  gfIno.String,
				AdminGitDir: adminDir.String,
				AdminMarker: adminMarker.String,
			}
		}
		peers = append(peers, peer)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return peers, truncated, nil
}

// RequestWorkspace reads the durable workspace binding for requestID if one exists.
func (s *Store) RequestWorkspace(ctx context.Context, requestID string) (RequestWorkspace, bool, error) {
	if !observerUUID(requestID) {
		return RequestWorkspace{}, false, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	ws, found, err := loadRequestWorkspace(ctx, tx, requestID)
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return RequestWorkspace{}, false, err
	}
	return ws, found, nil
}

// PinRequestWorkspace atomically records an immutable initial workspace binding
// in state "binding" before Git or filesystem side effects occur. If a binding
// already exists for requestID, it returns the existing record unchanged with
// created=false.
func (s *Store) PinRequestWorkspace(ctx context.Context, in RequestWorkspace) (RequestWorkspace, bool, error) {
	if err := validatePinWorkspaceInput(in); err != nil {
		return RequestWorkspace{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, found, err := loadRequestWorkspace(ctx, tx, in.RequestID); err != nil {
		return RequestWorkspace{}, false, err
	} else if found {
		if err := tx.Commit(); err != nil {
			return RequestWorkspace{}, false, err
		}
		return existing, false, nil
	}

	if err := verifyPinRequestEligible(ctx, tx, in); err != nil {
		return RequestWorkspace{}, false, err
	}
	if blockedByMT, mtErr := hasUnmergedMergeTrainDependenciesTx(ctx, tx, in.RequestID); mtErr != nil {
		return RequestWorkspace{}, false, mtErr
	} else if blockedByMT {
		return RequestWorkspace{}, false, domain.Conflict(legacyFrozenMergeTrainConflictMessage)
	}
	pinned := RequestWorkspace{
		RequestID:     in.RequestID,
		ProjectRoot:   in.ProjectRoot,
		RepoCommonDir: in.RepoCommonDir,
		BaseRevision:  in.BaseRevision,
		Branch:        in.Branch,
		WorktreePath:  in.WorktreePath,
		State:         RequestWorkspaceBinding,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339Nano),
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO request_workspaces(
 request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
) VALUES(?,?,?,?,?,?,?,?,NULL,NULL,NULL,NULL,NULL,NULL,NULL)`,
		pinned.RequestID, pinned.ProjectRoot, pinned.RepoCommonDir, pinned.BaseRevision,
		pinned.Branch, pinned.WorktreePath, pinned.State, pinned.CreatedAt); err != nil {
		return RequestWorkspace{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return RequestWorkspace{}, false, err
	}
	return pinned, true, nil
}

func verifyPinRequestEligible(ctx context.Context, tx *sql.Tx, in RequestWorkspace) error {
	var reqState, pinnedRoot, planStatus string
	var archived, planRequired bool
	err := tx.QueryRowContext(ctx, `SELECT json_extract(r.record,'$.state'), p.archived, coalesce(q.workspace, p.root_path),
 coalesce(json_extract(r.record,'$.plan_approval.required'),0), coalesce(json_extract(r.record,'$.plan_approval.status'),'')
 FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE r.id=?`, in.RequestID).Scan(&reqState, &archived, &pinnedRoot, &planRequired, &planStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return err
	}
	if archived {
		return domain.Conflict("project is archived")
	}
	if domain.IsRequestClosed(reqState) {
		return domain.Conflict("request is closed")
	}
	if planRequired && planStatus != domain.PlanApprovalApproved {
		return domain.Conflict("request plan approval is required before implementation")
	}
	if pinnedRoot != in.ProjectRoot {
		return domain.Conflict("project root does not match registered request workspace")
	}
	var collision bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_workspaces WHERE worktree_path=? OR (repo_common_dir=? AND branch=?)
)`, in.WorktreePath, in.RepoCommonDir, in.Branch).Scan(&collision)
	if err != nil {
		return err
	}
	if collision {
		return domain.Conflict("request workspace binding collides with another request")
	}
	return nil
}

// MarkRequestWorkspaceReady transitions a pinned workspace binding from "binding"
// to "ready" and records ready_at alongside the verified checkout identity.
// Repeat calls with the identical identity are idempotent and preserve ready_at;
// a mismatched identity returns conflict.
func (s *Store) MarkRequestWorkspaceReady(ctx context.Context, requestID string, id RequestWorkspaceIdentity) (RequestWorkspace, error) {
	if !observerUUID(requestID) {
		return RequestWorkspace{}, domain.Invalid("canonical request UUID required")
	}
	if err := validateWorkspaceIdentity(id); err != nil {
		return RequestWorkspace{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RequestWorkspace{}, err
	}
	defer func() { _ = tx.Rollback() }()

	ws, found, err := loadRequestWorkspace(ctx, tx, requestID)
	if err != nil {
		return RequestWorkspace{}, err
	}
	if !found {
		return RequestWorkspace{}, &domain.Error{Code: "not_found", Message: "request workspace binding not found"}
	}
	if ws.State == RequestWorkspaceReady {
		if ws.Identity != id {
			return RequestWorkspace{}, domain.Conflict("ready workspace checkout identity already pinned")
		}
		if err := tx.Commit(); err != nil {
			return RequestWorkspace{}, err
		}
		return ws, nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE request_workspaces SET
 state=?, ready_at=?, worktree_dev=?, worktree_ino=?, git_file_dev=?, git_file_ino=?, admin_git_dir=?, admin_marker=?
 WHERE request_id=? AND state=?`,
		RequestWorkspaceReady, now, id.WorktreeDev, id.WorktreeIno, id.GitFileDev, id.GitFileIno, id.AdminGitDir, id.AdminMarker,
		requestID, RequestWorkspaceBinding)
	if err != nil {
		return RequestWorkspace{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return RequestWorkspace{}, err
	}
	if n != 1 {
		return RequestWorkspace{}, domain.Conflict("request workspace state changed unexpectedly")
	}
	ws.State = RequestWorkspaceReady
	ws.ReadyAt = now
	ws.Identity = id
	if err := tx.Commit(); err != nil {
		return RequestWorkspace{}, err
	}
	return ws, nil
}
