package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

func validatePinCardWorkspaceInput(in RequestWorkspace) error {
	if !observerUUID(in.RequestID) || !observerUUID(in.CardID) {
		return domain.Invalid("canonical request and card UUIDs required")
	}
	if !validWorkspacePath(in.ProjectRoot) || !validWorkspacePath(in.RepoCommonDir) || !validWorkspacePath(in.WorktreePath) {
		return domain.Invalid("canonical workspace paths required")
	}
	if !validRevision(in.BaseRevision) {
		return domain.Invalid("canonical base revision required")
	}
	if in.Branch != CardWorkspaceBranchPrefix+in.CardID {
		return domain.Invalid("canonical task branch required")
	}
	if in.State != "" && in.State != RequestWorkspaceBinding {
		return domain.Invalid("initial card workspace binding state must be binding")
	}
	return nil
}

func scanCardWorkspaceRow(scanner interface{ Scan(dest ...any) error }) (RequestWorkspace, error) {
	var ws RequestWorkspace
	var readyAt, cleanedAt, cleanedBranch, cleanedRev, cleanupKey sql.NullString
	var wtDev, wtIno, gfDev, gfIno, adminDir, adminMarker sql.NullString
	if err := scanner.Scan(
		&ws.CardID, &ws.RequestID, &ws.ProjectRoot, &ws.RepoCommonDir, &ws.BaseRevision,
		&ws.Branch, &ws.WorktreePath, &ws.State, &ws.CreatedAt, &readyAt,
		&cleanedAt, &cleanedBranch, &cleanedRev, &cleanupKey,
		&wtDev, &wtIno, &gfDev, &gfIno, &adminDir, &adminMarker,
	); err != nil {
		return RequestWorkspace{}, err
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
	return ws, nil
}

func loadCardWorkspace(ctx context.Context, tx *sql.Tx, cardID string) (RequestWorkspace, bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_workspaces")
	if err != nil || !hasTbl {
		return RequestWorkspace{}, false, err
	}
	ws, err := scanCardWorkspaceRow(tx.QueryRowContext(ctx, `SELECT card_id,request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,
 cleaned_at,cleaned_target_branch,cleaned_target_revision,cleanup_key,
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
 FROM card_workspaces WHERE card_id=?`, cardID))
	if errors.Is(err, sql.ErrNoRows) {
		return RequestWorkspace{}, false, nil
	}
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	return ws, true, nil
}

func loadCardWorkspacesByRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (map[string]RequestWorkspace, error) {
	out := make(map[string]RequestWorkspace)
	hasTbl, err := hasTable(ctx, tx, "card_workspaces")
	if err != nil || !hasTbl {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT card_id,request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,
 cleaned_at,cleaned_target_branch,cleaned_target_revision,cleanup_key,
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
 FROM card_workspaces WHERE request_id=?`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		ws, err := scanCardWorkspaceRow(rows)
		if err != nil {
			return nil, err
		}
		out[ws.CardID] = ws
	}
	return out, rows.Err()
}

// CardWorkspace reads the durable per-card workspace binding for cardID if one exists.
func (s *Store) CardWorkspace(ctx context.Context, cardID string) (RequestWorkspace, bool, error) {
	if !observerUUID(cardID) {
		return RequestWorkspace{}, false, domain.Invalid("canonical card UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	ws, found, err := loadCardWorkspace(ctx, tx, cardID)
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return RequestWorkspace{}, false, err
	}
	return ws, found, nil
}

// ListCardWorkspaces reads all durable per-card workspace bindings for
// requestID in deterministic card_id order.
func (s *Store) ListCardWorkspaces(ctx context.Context, requestID string) ([]RequestWorkspace, error) {
	if !observerUUID(requestID) {
		return nil, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	byCard, err := loadCardWorkspacesByRequestTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	out := make([]RequestWorkspace, 0, len(byCard))
	for _, ws := range byCard {
		out = append(out, ws)
	}
	slices.SortFunc(out, func(a, b RequestWorkspace) int {
		return strings.Compare(a.CardID, b.CardID)
	})
	return out, nil
}

func loadCardDepAcceptedGitRevsTx(ctx context.Context, tx *sql.Tx, requestID string, dependsOn []string) ([]string, error) {
	if len(dependsOn) == 0 {
		return nil, nil
	}
	sortedDeps := slices.Clone(dependsOn)
	slices.Sort(sortedDeps)
	seen := make(map[string]bool, len(sortedDeps))
	var depRevs []string
	for _, depID := range sortedDeps {
		depState, hasState, stErr := loadCardResultStateTx(ctx, tx, depID)
		if stErr != nil {
			return nil, stErr
		}
		if !hasState || depState.AcceptanceState != domain.CardAcceptanceStateAccepted || depState.AcceptedResultVersion < 1 {
			return nil, domain.Conflict("unaccepted dependency")
		}
		depRes, hasRes, resErr := loadCardResultByVersionTx(ctx, tx, requestID, depID, depState.AcceptedResultVersion)
		if resErr != nil {
			return nil, resErr
		}
		if !hasRes {
			return nil, domain.Conflict("unaccepted dependency")
		}
		if depRes.DeliverableKind == domain.DeliverableKindGit && depRes.HeadRevision != "" && !seen[depRes.HeadRevision] {
			seen[depRes.HeadRevision] = true
			depRevs = append(depRevs, depRes.HeadRevision)
		}
	}
	return depRevs, nil
}

// CardWorkspaceBaseCandidates resolves the candidate base revision(s) for a
// task_result_v1 card before pinning its per-card workspace:
//   - Independent cards inherit the request's pinned base revision (or
//     request_workspaces.base_revision if pinned).
//   - Cards with Git dependencies collect each dependency's verified accepted
//     head_revision so worktree.Manager.PrepareCard can verify containment and
//     fail closed on divergent multi-parent Git dependencies.
func (s *Store) CardWorkspaceBaseCandidates(ctx context.Context, requestID, cardID string) (pinnedBase, pinnedCommonDir string, depRevs []string, err error) {
	if !observerUUID(requestID) || !observerUUID(cardID) {
		return "", "", nil, domain.Invalid("canonical request and card UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", "", nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var rawCard []byte
	if err := tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", requestID, cardID).Scan(&rawCard); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", nil, &domain.Error{Code: "not_found", Message: "request card not found"}
		}
		return "", "", nil, err
	}
	var card domain.RequestCard
	if err := json.Unmarshal(rawCard, &card); err != nil {
		return "", "", nil, err
	}

	pinnedBase, pinnedCommonDir, _, err = loadRequestPinnedBaseTx(ctx, tx, requestID)
	if err != nil {
		return "", "", nil, err
	}
	if pinnedBase == "" {
		if reqWS, found, wsErr := loadRequestWorkspace(ctx, tx, requestID); wsErr != nil {
			return "", "", nil, wsErr
		} else if found {
			pinnedBase = reqWS.BaseRevision
			pinnedCommonDir = reqWS.RepoCommonDir
		}
	}
	depRevs, err = loadCardDepAcceptedGitRevsTx(ctx, tx, requestID, card.DependsOn)
	if err != nil {
		return "", "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", "", nil, err
	}
	return pinnedBase, pinnedCommonDir, depRevs, nil
}

// PinCardWorkspace atomically records an immutable initial per-card workspace
// binding in state "binding" before Git or filesystem side effects occur.
// Repeat calls for the same cardID return the existing binding with created=false.
func (s *Store) PinCardWorkspace(ctx context.Context, in RequestWorkspace) (RequestWorkspace, bool, error) {
	if err := validatePinCardWorkspaceInput(in); err != nil {
		return RequestWorkspace{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, found, err := loadCardWorkspace(ctx, tx, in.CardID); err != nil {
		return RequestWorkspace{}, false, err
	} else if found {
		if err := tx.Commit(); err != nil {
			return RequestWorkspace{}, false, err
		}
		return existing, false, nil
	}

	if err := verifyPinCardEligible(ctx, tx, in); err != nil {
		return RequestWorkspace{}, false, err
	}
	pinned := RequestWorkspace{
		RequestID:     in.RequestID,
		CardID:        in.CardID,
		ProjectRoot:   in.ProjectRoot,
		RepoCommonDir: in.RepoCommonDir,
		BaseRevision:  in.BaseRevision,
		Branch:        in.Branch,
		WorktreePath:  in.WorktreePath,
		State:         RequestWorkspaceBinding,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339Nano),
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO card_workspaces(
 card_id,request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
) VALUES(?,?,?,?,?,?,?,?,?,NULL,NULL,NULL,NULL,NULL,NULL,NULL)`,
		pinned.CardID, pinned.RequestID, pinned.ProjectRoot, pinned.RepoCommonDir, pinned.BaseRevision,
		pinned.Branch, pinned.WorktreePath, pinned.State, pinned.CreatedAt); err != nil {
		return RequestWorkspace{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return RequestWorkspace{}, false, err
	}
	return pinned, true, nil
}

func verifyPinCardEligible(ctx context.Context, tx *sql.Tx, in RequestWorkspace) error {
	var cardExists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_cards WHERE request_id=? AND id=?)", in.RequestID, in.CardID).Scan(&cardExists); err != nil {
		return err
	}
	if !cardExists {
		return &domain.Error{Code: "not_found", Message: "request card not found"}
	}
	if err := verifyPinRequestEligible(ctx, tx, in); err != nil {
		return err
	}
	var collision bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_workspaces WHERE worktree_path=? OR (repo_common_dir=? AND branch=?)
)`, in.WorktreePath, in.RepoCommonDir, in.Branch).Scan(&collision)
	if err != nil {
		return err
	}
	if collision {
		return domain.Conflict("card workspace binding collides with another task")
	}
	return nil
}

// MarkCardWorkspaceReady transitions a pinned per-card workspace binding from
// "binding" to "ready" and records ready_at alongside the verified checkout
// identity. Repeat calls with the identical identity are idempotent.
func (s *Store) MarkCardWorkspaceReady(ctx context.Context, cardID string, id RequestWorkspaceIdentity) (RequestWorkspace, error) {
	if !observerUUID(cardID) {
		return RequestWorkspace{}, domain.Invalid("canonical card UUID required")
	}
	if err := validateWorkspaceIdentity(id); err != nil {
		return RequestWorkspace{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RequestWorkspace{}, err
	}
	defer func() { _ = tx.Rollback() }()

	ws, found, err := loadCardWorkspace(ctx, tx, cardID)
	if err != nil {
		return RequestWorkspace{}, err
	}
	if !found {
		return RequestWorkspace{}, &domain.Error{Code: "not_found", Message: "card workspace binding not found"}
	}
	if ws.State == RequestWorkspaceReady {
		if ws.Identity != id {
			return RequestWorkspace{}, domain.Conflict("ready card workspace checkout identity already pinned")
		}
		if err := tx.Commit(); err != nil {
			return RequestWorkspace{}, err
		}
		return ws, nil
	}
	if ws.State != RequestWorkspaceBinding {
		return RequestWorkspace{}, domain.Conflict("card workspace is not binding")
	}
	var markerCollision bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_workspaces WHERE admin_marker=? AND card_id!=?
 UNION ALL
 SELECT 1 FROM request_workspaces WHERE admin_marker=?
)`, id.AdminMarker, cardID, id.AdminMarker).Scan(&markerCollision); err != nil {
		return RequestWorkspace{}, err
	}
	if markerCollision {
		return RequestWorkspace{}, domain.Conflict("workspace admin marker already bound")
	}
	readyAt := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE card_workspaces
 SET state=?, ready_at=?, worktree_dev=?, worktree_ino=?, git_file_dev=?, git_file_ino=?, admin_git_dir=?, admin_marker=?
 WHERE card_id=? AND state=?`,
		RequestWorkspaceReady, readyAt,
		id.WorktreeDev, id.WorktreeIno, id.GitFileDev, id.GitFileIno, id.AdminGitDir, id.AdminMarker,
		cardID, RequestWorkspaceBinding); err != nil {
		return RequestWorkspace{}, err
	}
	ws.State = RequestWorkspaceReady
	ws.ReadyAt = readyAt
	ws.Identity = id
	if err := tx.Commit(); err != nil {
		return RequestWorkspace{}, err
	}
	return ws, nil
}
