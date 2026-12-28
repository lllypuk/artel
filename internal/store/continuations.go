package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// VerifiedFollowUpParent captures the Git-verified parent request identity
// checked under the per-project lock before creating a follow-up request.
type VerifiedFollowUpParent struct {
	ParentRequestID string
	ProjectID       string
	ResultRevision  string
	BaseRevision    string
	RepoCommonDir   string
	ProjectRoot     string
}

// FollowUpParentMeta holds the read-only durable parent metadata needed before
// verifying parent.Result.Revision in Git.
type FollowUpParentMeta struct {
	Request   domain.Request
	Workspace RequestWorkspace
	HasWS     bool
}

// RequestChainData bundles the durable continuation chain alongside repo
// coordinates and per-node workspace bindings so app layers can compute live
// Git diffs outside SQLite transactions.
type RequestChainData struct {
	Chain         domain.RequestChain
	ProjectRoot   string
	RepoCommonDir string
	Workspaces    map[string]RequestWorkspace
	TargetParent  *domain.ContinuationTeamSnapshot
}

func migrateContinuationsAndCleanupV40(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 40 {
		if _, err := tx.ExecContext(ctx, v40Schema); err != nil {
			return fmt.Errorf("upgrade v40 schema: %w", err)
		}
		if err := upgradeRequestWorkspacesForCleanupV40(ctx, tx); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,parent_request_id,root_request_id,project_id,chain_depth,pinned_base_revision,pinned_repo_common_dir,carried_unmet_checks_json,carried_notes_json,parent_team_json,created_at FROM request_continuations LIMIT 0",
		"SELECT project_id,key,payload_hash,status,body,created_at FROM worktree_cleanup_receipts LIMIT 0",
		"SELECT project_id,key,payload_hash,target_branch,target_revision,preview_digest,items_json,created_at FROM worktree_cleanup_intents LIMIT 0",
		"SELECT request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,cleaned_at,cleaned_target_branch,cleaned_target_revision,cleanup_key,worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker FROM request_workspaces LIMIT 0",
	}, "invalid v40 continuations/cleanup schema")
}

func upgradeRequestWorkspacesForCleanupV40(ctx context.Context, tx *sql.Tx) error {
	exists, err := hasTable(ctx, tx, "request_workspaces")
	if err != nil || !exists {
		return err
	}
	var ddl string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(sql,'') FROM sqlite_master WHERE type='table' AND name='request_workspaces'").Scan(&ddl); err != nil {
		return fmt.Errorf("inspect request_workspaces ddl for v40: %w", err)
	}
	if strings.Contains(ddl, "'cleaned'") && strings.Contains(ddl, "cleanup_key") {
		return nil
	}
	// Never rename the existing table before creating the replacement (modern
	// SQLite rewrites child FK references on ALTER TABLE RENAME even with
	// foreign_keys=OFF). Copy into *_v40_new, DROP old, RENAME new into place.
	const rebuildSQL = `
CREATE TABLE request_workspaces_v40_new (
 request_id TEXT PRIMARY KEY NOT NULL REFERENCES work_requests(id),
 project_root TEXT NOT NULL,
 repo_common_dir TEXT NOT NULL,
 base_revision TEXT NOT NULL,
 branch TEXT NOT NULL,
 worktree_path TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('binding','ready','cleaning','cleaned')),
 created_at TEXT NOT NULL,
 ready_at TEXT,
 cleaned_at TEXT,
 cleaned_target_branch TEXT NOT NULL DEFAULT '',
 cleaned_target_revision TEXT NOT NULL DEFAULT '',
 cleanup_key TEXT NOT NULL DEFAULT '',
 worktree_dev TEXT,
 worktree_ino TEXT,
 git_file_dev TEXT,
 git_file_ino TEXT,
 admin_git_dir TEXT,
 admin_marker TEXT,
 UNIQUE(repo_common_dir, branch),
 UNIQUE(worktree_path),
 UNIQUE(admin_marker),
 CHECK(
  (state = 'binding' AND ready_at IS NULL AND cleaned_at IS NULL AND cleaned_target_branch = '' AND cleaned_target_revision = '' AND cleanup_key = '' AND worktree_dev IS NULL AND worktree_ino IS NULL AND git_file_dev IS NULL AND git_file_ino IS NULL AND admin_git_dir IS NULL AND admin_marker IS NULL)
  OR
  (state = 'ready' AND ready_at IS NOT NULL AND cleaned_at IS NULL AND cleaned_target_branch = '' AND cleaned_target_revision = '' AND cleanup_key = '' AND worktree_dev IS NOT NULL AND worktree_ino IS NOT NULL AND git_file_dev IS NOT NULL AND git_file_ino IS NOT NULL AND admin_git_dir IS NOT NULL AND admin_marker IS NOT NULL)
  OR
  (state = 'cleaning' AND ready_at IS NOT NULL AND cleaned_at IS NULL AND cleaned_target_branch = '' AND cleaned_target_revision = '' AND length(cleanup_key) > 0 AND worktree_dev IS NOT NULL AND worktree_ino IS NOT NULL AND git_file_dev IS NOT NULL AND git_file_ino IS NOT NULL AND admin_git_dir IS NOT NULL AND admin_marker IS NOT NULL)
  OR
  (state = 'cleaned' AND ready_at IS NOT NULL AND cleaned_at IS NOT NULL AND length(cleaned_target_branch) > 0 AND length(cleaned_target_revision) IN (40, 64) AND length(cleanup_key) > 0 AND worktree_dev IS NOT NULL AND worktree_ino IS NOT NULL AND git_file_dev IS NOT NULL AND git_file_ino IS NOT NULL AND admin_git_dir IS NOT NULL AND admin_marker IS NOT NULL)
 )
);
INSERT INTO request_workspaces_v40_new(
 request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,
 created_at,ready_at,cleaned_at,cleaned_target_branch,cleaned_target_revision,cleanup_key,
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
) SELECT
 request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,
 created_at,ready_at,NULL,'','','',
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
FROM request_workspaces;
DROP TABLE request_workspaces;
ALTER TABLE request_workspaces_v40_new RENAME TO request_workspaces;
`
	if _, err := tx.ExecContext(ctx, rebuildSQL); err != nil {
		return fmt.Errorf("upgrade request_workspaces table for v40: %w", err)
	}
	return verifyForeignKeyCheckTx(ctx, tx)
}

// RequestPinnedBase returns the pinned base revision and canonical Git common
// directory for a follow-up request so worktree preparation branches strictly
// from the parent's verified result.revision instead of current project HEAD.
func (s *Store) RequestPinnedBase(ctx context.Context, requestID string) (baseRev, repoCommonDir string, pinned bool, err error) {
	if !observerUUID(requestID) {
		return "", "", false, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	hasTableFlag, err := hasTable(ctx, tx, "request_continuations")
	if err != nil || !hasTableFlag {
		return "", "", false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT pinned_base_revision, pinned_repo_common_dir
 FROM request_continuations WHERE request_id=?`, requestID).Scan(&baseRev, &repoCommonDir)
	if err == nil {
		return baseRev, repoCommonDir, true, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", false, err
	}
	// Fallback 1: if this request is queued on a task merge train with
	// confirmed merged predecessors, never override predecessor ancestry with a
	// create-time pin. Single predecessor returns directly; multiple distinct
	// predecessors return pinned=false so callers resolve the containing base
	// commit via RequestMergeTrainPredecessors.
	revs, _, err := mergeTrainPredecessorRevisionsTx(ctx, tx, requestID)
	if err != nil {
		return "", "", false, err
	}
	if len(revs) == 1 {
		return revs[0], "", true, tx.Commit()
	}
	if len(revs) > 1 {
		return "", "", false, tx.Commit()
	}
	// Fallback 2: ordinary request base revision pinned at creation time
	// (only when no continuation and no merged merge-train predecessors exist).
	pinnedRev, pinnedCommonDir, found, err := loadRequestPinnedBaseTx(ctx, tx, requestID)
	if err != nil {
		return "", "", false, err
	}
	if found {
		return pinnedRev, pinnedCommonDir, true, tx.Commit()
	}
	return "", "", false, tx.Commit()
}

// RequestMergeTrainPredecessorRevisions returns every distinct confirmed merged
// predecessor revision for a merge-train dependent request (empty when the
// request has a continuation parent or no merged merge-train dependencies).
func (s *Store) RequestMergeTrainPredecessorRevisions(ctx context.Context, requestID string) ([]string, error) {
	revs, _, err := s.RequestMergeTrainPredecessors(ctx, requestID)
	return revs, err
}

// RequestMergeTrainPredecessors returns every distinct confirmed merged
// predecessor revision and the queued merge-train target branch for a
// merge-train dependent request.
func (s *Store) RequestMergeTrainPredecessors(ctx context.Context, requestID string) ([]string, string, error) {
	if !observerUUID(requestID) {
		return nil, "", domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback() }()
	cont, _, err := loadRequestContinuationTx(ctx, tx, requestID)
	if err != nil {
		return nil, "", err
	}
	if cont != nil {
		return nil, "", tx.Commit()
	}
	revs, targetBranch, err := mergeTrainPredecessorRevisionsTx(ctx, tx, requestID)
	if err != nil {
		return nil, "", err
	}
	return revs, targetBranch, tx.Commit()
}

func mergeTrainPredecessorRevisionsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]string, string, error) {
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !hasMT {
		return nil, "", err
	}
	var targetBranch, depsJSON string
	err = tx.QueryRowContext(ctx,
		"SELECT target_branch, depends_on_json FROM merge_train_items WHERE current_request_id=? AND state!='cancelled' ORDER BY seq DESC LIMIT 1",
		requestID,
	).Scan(&targetBranch, &depsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var deps []string
	if err := json.Unmarshal([]byte(depsJSON), &deps); err != nil || len(deps) == 0 {
		return nil, "", nil
	}
	revs := make([]string, 0, len(deps))
	for _, depID := range deps {
		var depState, mergedRev string
		if qErr := tx.QueryRowContext(ctx,
			"SELECT state, merged_revision FROM merge_train_items WHERE id=?",
			depID,
		).Scan(&depState, &mergedRev); qErr != nil {
			return nil, "", qErr
		}
		if depState != string(domain.MergeTrainStateMerged) || !validRevision(mergedRev) {
			return nil, "", nil
		}
		if !slices.Contains(revs, mergedRev) {
			revs = append(revs, mergedRev)
		}
	}
	return revs, targetBranch, nil
}

// LoadFollowUpParent reads the durable parent request and its workspace binding
// (which may be ready or already cleaned) so app layers can verify the parent's
// result.revision in Git under the per-project workspace lock.
func (s *Store) LoadFollowUpParent(ctx context.Context, parentRequestID string) (FollowUpParentMeta, error) {
	if !observerUUID(parentRequestID) {
		return FollowUpParentMeta{}, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return FollowUpParentMeta{}, err
	}
	defer func() { _ = tx.Rollback() }()
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", parentRequestID))
	if err != nil {
		return FollowUpParentMeta{}, err
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, parentRequestID)
	if err != nil {
		return FollowUpParentMeta{}, err
	}
	if err := tx.Commit(); err != nil {
		return FollowUpParentMeta{}, err
	}
	return FollowUpParentMeta{Request: req, Workspace: ws, HasWS: hasWS}, nil
}

func loadRequestContinuationTx(ctx context.Context, tx *sql.Tx, requestID string) (*domain.RequestContinuation, string, error) {
	hasTableFlag, err := hasTable(ctx, tx, "request_continuations")
	if err != nil || !hasTableFlag {
		return nil, "", err
	}
	var c domain.RequestContinuation
	var repoCommonDir string
	var unmetJSON, notesJSON, teamJSON string
	err = tx.QueryRowContext(ctx, `SELECT parent_request_id,root_request_id,chain_depth,pinned_base_revision,
 pinned_repo_common_dir,carried_unmet_checks_json,carried_notes_json,parent_team_json,created_at
 FROM request_continuations WHERE request_id=?`, requestID).Scan(
		&c.ParentRequestID, &c.RootRequestID, &c.ChainDepth, &c.PinnedBaseRevision,
		&repoCommonDir, &unmetJSON, &notesJSON, &teamJSON, &c.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if err := json.Unmarshal([]byte(unmetJSON), &c.CarriedUnmetChecks); err != nil {
		return nil, "", err
	}
	if err := json.Unmarshal([]byte(notesJSON), &c.CarriedNotes); err != nil {
		return nil, "", err
	}
	var team domain.ContinuationTeamSnapshot
	if err := json.Unmarshal([]byte(teamJSON), &team); err != nil {
		return nil, "", err
	}
	if team.Coordinator.Role != "" || team.Developer.Role != "" {
		c.ParentTeam = &team
	}
	return &c, repoCommonDir, nil
}

func (t *requestTx) validateFollowUpParent(in RequestInput, guard *RequestCommitGuard) (RequestWorkspace, []string, string, int, error) {
	if t.Actor != domain.RequestOwner {
		return RequestWorkspace{}, nil, "", 0, requestDenied()
	}
	if !validResultText(in.Goal, 16384, true) {
		return RequestWorkspace{}, nil, "", 0, domain.Invalid("goal required")
	}
	if in.DeliveryGoalID != "" && !domain.ValidDeliveryGoalID(in.DeliveryGoalID) {
		return RequestWorkspace{}, nil, "", 0, domain.Invalid("invalid delivery_goal_id")
	}
	if in.DeliveryLimit != nil && !in.DeliveryLimit.IsEmpty() {
		return RequestWorkspace{}, nil, "", 0, domain.Conflict("follow-up requests do not inherit or accept remote delivery permissions at creation")
	}
	ownerNotes, err := domain.ValidateFollowUpNotes(in.Notes)
	if err != nil {
		return RequestWorkspace{}, nil, "", 0, err
	}
	parent := t.request
	if !parent.HasSupportedProtocol() {
		return RequestWorkspace{}, nil, "", 0, domain.Conflict("unsupported request protocol version")
	}
	if parent.State != "done" || parent.Result == nil || !validRevision(parent.Result.Revision) {
		return RequestWorkspace{}, nil, "", 0, domain.Conflict("follow-up requires a completed parent request with a verified result revision")
	}
	if err := t.writableProject(parent.ProjectID); err != nil {
		return RequestWorkspace{}, nil, "", 0, err
	}
	if err := t.checkNewRequestRoot(parent.ProjectID); err != nil {
		return RequestWorkspace{}, nil, "", 0, err
	}
	parentWS, err := t.verifyFollowUpParentWorkspace(parent, guard)
	if err != nil {
		return RequestWorkspace{}, nil, "", 0, err
	}
	rootID, chainDepth, err := t.resolveFollowUpLineage(parent.ID)
	if err != nil {
		return RequestWorkspace{}, nil, "", 0, err
	}
	return parentWS, ownerNotes, rootID, chainDepth, nil
}

func (t *requestTx) verifyFollowUpParentWorkspace(parent domain.Request, guard *RequestCommitGuard) (RequestWorkspace, error) {
	parentWS, hasParentWS, err := loadRequestWorkspace(t.ctx, t.tx, parent.ID)
	if err != nil {
		return RequestWorkspace{}, err
	}
	if !hasParentWS || (parentWS.State != RequestWorkspaceReady && parentWS.State != RequestWorkspaceCleaned) {
		return RequestWorkspace{}, domain.Conflict("parent request workspace provenance is unavailable")
	}
	var currentRoot string
	if err := t.tx.QueryRowContext(t.ctx, "SELECT root_path FROM projects WHERE id=?", parent.ProjectID).Scan(&currentRoot); err != nil {
		return RequestWorkspace{}, err
	}
	if currentRoot != parentWS.ProjectRoot {
		return RequestWorkspace{}, domain.Conflict("project root changed since parent request; restore matching repository root before creating follow-up")
	}
	if guard != nil && guard.VerifiedFollowUpParent != nil {
		vp := guard.VerifiedFollowUpParent
		if vp.ParentRequestID != parent.ID || vp.ProjectID != parent.ProjectID ||
			vp.ResultRevision != parent.Result.Revision || vp.RepoCommonDir != parentWS.RepoCommonDir ||
			vp.ProjectRoot != currentRoot {
			return RequestWorkspace{}, domain.Conflict("parent request revision or repository binding changed before follow-up commit")
		}
	}
	return parentWS, nil
}

func (t *requestTx) resolveFollowUpLineage(parentID string) (string, int, error) {
	rootID := parentID
	chainDepth := 1
	parentCont, _, err := loadRequestContinuationTx(t.ctx, t.tx, parentID)
	if err != nil {
		return "", 0, err
	}
	if parentCont != nil {
		rootID = parentCont.RootRequestID
		chainDepth = parentCont.ChainDepth + 1
	}
	if chainDepth > domain.MaxFollowUpChainDepth {
		return "", 0, domain.Conflict("follow-up continuation chain depth limit exceeded")
	}
	return rootID, chainDepth, nil
}

func (t *requestTx) createFollowUpRequest(in RequestInput, guard *RequestCommitGuard) (any, error) {
	parentWS, ownerNotes, rootID, chainDepth, err := t.validateFollowUpParent(in, guard)
	if err != nil {
		return nil, err
	}
	parent := t.request

	mode, err := projectReviewModeTx(t.ctx, t.tx, parent.ProjectID)
	if err != nil {
		return nil, err
	}
	mergedChecks, err := t.mergeFollowUpAcceptanceChecks(parent.ProjectID, parent.ID, in.AcceptanceChecks)
	if err != nil {
		return nil, err
	}
	unmetChecks := extractParentWaivedCheckIDs(parent.Result)
	carriedNotes, err := t.buildFollowUpCarriedNotes(parent, unmetChecks, ownerNotes)
	if err != nil {
		return nil, err
	}
	parentTeam, err := loadObservedParentTeamTx(t.ctx, t.tx, parent.ProjectID, parent.ID)
	if err != nil {
		return nil, err
	}

	flowInput := in
	flowInput.ProjectID = parent.ProjectID
	flowLink, err := t.prepareCreateRequestFlow(flowInput)
	if err != nil {
		return nil, err
	}

	cont := domain.RequestContinuation{
		ParentRequestID:    parent.ID,
		RootRequestID:      rootID,
		ChainDepth:         chainDepth,
		PinnedBaseRevision: parent.Result.Revision,
		CarriedUnmetChecks: unmetChecks,
		CarriedNotes:       carriedNotes,
		ParentTeam:         &parentTeam,
		CreatedAt:          t.now,
	}
	return t.persistFollowUpChild(in, parent.ProjectID, parent.ExecutionMode, parentWS.RepoCommonDir, mode, mergedChecks, flowLink, cont, guard)
}

func (t *requestTx) validateFollowUpExecutionModeTx(projectID, execMode string, guard *RequestCommitGuard) error {
	if execMode == domain.ExecutionModeDirect && guard != nil && guard.ProjectHasACPDeveloper != nil && !*guard.ProjectHasACPDeveloper {
		return domain.Conflict("direct execution mode requires a configured ACP developer profile for the project")
	}
	if execMode != domain.ExecutionModeCoordinator {
		return nil
	}
	if guard != nil && guard.ProjectDirectOnly {
		return domain.Conflict("project is configured for direct mode only (no coordinator profile); coordinator follow-up is unsupported")
	}
	hasBindings, err := hasTable(t.ctx, t.tx, "project_acp_bindings")
	if err != nil || !hasBindings {
		return err
	}
	var coordProf string
	err = t.tx.QueryRowContext(t.ctx, "SELECT coordinator_profile FROM project_acp_bindings WHERE project_id=?", projectID).Scan(&coordProf)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(coordProf) == "" {
		return domain.Conflict("project is bound for direct mode only (no coordinator profile); coordinator follow-up is unsupported")
	}
	return nil
}

func (t *requestTx) persistFollowUpChild(
	in RequestInput,
	projectID, parentExecutionMode, repoCommonDir string,
	mode domain.ReviewMode,
	mergedChecks []domain.AcceptanceCheckSpec,
	flowLink preparedFlowLink,
	cont domain.RequestContinuation,
	guard *RequestCommitGuard,
) (domain.FollowUpCreateResult, error) {
	execMode := domain.NormalizeExecutionMode(parentExecutionMode)
	if err := t.validateFollowUpExecutionModeTx(projectID, execMode, guard); err != nil {
		return domain.FollowUpCreateResult{}, err
	}
	child := domain.Request{
		ID:              uuid.NewV4().String(),
		ProjectID:       projectID,
		Goal:            in.Goal,
		DeliveryGoalID:  in.DeliveryGoalID,
		FlowUnitID:      flowLink.unitID,
		ProtocolVersion: domain.RequestProtocolReviewFlow,
		State:           "todo",
		Coordinator:     domain.Coordinator,
		ReviewRequired:  mode == domain.ReviewModeRevmux,
		CreatedAt:       t.now,
	}
	if execMode == domain.ExecutionModeDirect {
		child.ExecutionMode = domain.ExecutionModeDirect
	}
	hasExecModeCol, err := hasColumn(t.ctx, t.tx, "work_requests", "execution_mode")
	if err != nil {
		return domain.FollowUpCreateResult{}, err
	}
	if hasExecModeCol {
		if err := t.write("INSERT INTO work_requests(record,id,project_id,execution_mode) VALUES(?,?,?,?)", child, child.ID, child.ProjectID, execMode); err != nil {
			return domain.FollowUpCreateResult{}, err
		}
	} else {
		if err := t.write("INSERT INTO work_requests(record,id,project_id) VALUES(?,?,?)", child, child.ID, child.ProjectID); err != nil {
			return domain.FollowUpCreateResult{}, err
		}
	}
	if err := persistRequestContinuationTx(t.ctx, t.tx, child.ID, projectID, repoCommonDir, cont); err != nil {
		return domain.FollowUpCreateResult{}, err
	}
	child.Continuation = &cont

	if len(mergedChecks) > 0 {
		criteria, err := persistRequestAcceptanceCriteriaTx(t.ctx, t.tx, child.ID, child.ProjectID, mergedChecks, t.now)
		if err != nil {
			return domain.FollowUpCreateResult{}, err
		}
		child.AcceptanceCriteria = criteria
		child.AcceptanceStatus = domain.AcceptanceStatusAwaitingChecks
	}
	if err := t.persistCreateRequestFlow(flowLink, child.ID); err != nil {
		return domain.FollowUpCreateResult{}, err
	}
	// Explicitly deny all 4 remote delivery permissions in the same transaction
	// so the follow-up neither inherits parent permissions nor silently picks up
	// future project delivery policy expansions.
	if err := upsertRequestDeliveryLimitTx(t.ctx, t.tx, child.ID, child.ProjectID, domain.DenyAllDeliveryLimit(), 1, t.now); err != nil {
		return domain.FollowUpCreateResult{}, err
	}
	prog, err := buildRequestProgressTx(t.ctx, t.tx, child, child.AcceptanceCriteria, child.AcceptanceChecks, "")
	if err != nil {
		return domain.FollowUpCreateResult{}, err
	}
	child.Progress = &prog
	return domain.FollowUpCreateResult{
		Request:                      child,
		Continuation:                 cont,
		DeliveryPermissionsInherited: false,
	}, nil
}

func (t *requestTx) mergeFollowUpAcceptanceChecks(projectID, parentID string, extra []domain.AcceptanceCheckSpec) ([]domain.AcceptanceCheckSpec, error) {
	projectChecks, err := loadProjectAcceptanceChecksTx(t.ctx, t.tx, projectID)
	if err != nil {
		return nil, err
	}
	parentCriteria, err := loadRequestAcceptanceCriteriaTx(t.ctx, t.tx, parentID, projectID)
	if err != nil {
		return nil, err
	}
	// Current project baseline wins on overlapping check IDs so updating a
	// project baseline profile never permanently blocks follow-ups to older
	// completed requests; parent-only checks are preserved, and caller extras
	// are still strictly validated against the combined baseline.
	combined := append([]domain.AcceptanceCheckSpec(nil), projectChecks...)
	seen := make(map[string]struct{}, len(combined))
	for _, b := range combined {
		seen[b.ID] = struct{}{}
	}
	if parentCriteria != nil {
		for _, ps := range parentCriteria.Checks {
			if _, exists := seen[ps.ID]; exists {
				continue
			}
			seen[ps.ID] = struct{}{}
			combined = append(combined, ps)
		}
	}
	if len(combined) > domain.MaxAcceptanceChecksPerRequest {
		return nil, domain.Invalid(fmt.Sprintf("combined project baseline and parent acceptance checks exceed limit %d", domain.MaxAcceptanceChecksPerRequest))
	}
	return domain.MergeProjectAndRequestAcceptanceChecks(combined, extra)
}

func extractParentWaivedCheckIDs(res *domain.RequestResult) []string {
	if res == nil || len(res.AcceptanceChecks) == 0 {
		return nil
	}
	var unmet []string
	for _, oc := range res.AcceptanceChecks {
		if oc.Status == "waived" && oc.CheckID != "" {
			unmet = append(unmet, oc.CheckID)
		}
	}
	slices.Sort(unmet)
	return slices.Compact(unmet)
}

func truncateCarryNote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= domain.MaxFollowUpNoteBytes {
		return s
	}
	return strings.TrimSpace(s[:domain.MaxFollowUpNoteBytes-3]) + "..."
}

func (t *requestTx) buildFollowUpCarriedNotes(parent domain.Request, unmetChecks, ownerNotes []string) ([]string, error) {
	var notes []string
	addNote := func(n string) {
		n = truncateCarryNote(n)
		if n == "" || slices.Contains(notes, n) || len(notes) >= domain.MaxFollowUpCarriedNotes {
			return
		}
		notes = append(notes, n)
	}

	if len(unmetChecks) > 0 && parent.Result != nil {
		waivers, err := loadRequestAcceptanceWaiversTx(t.ctx, t.tx, parent.ID)
		if err != nil {
			return nil, err
		}
		waiverReason := make(map[string]string, len(waivers))
		for _, w := range waivers {
			if w.Revision == parent.Result.Revision && w.CriteriaVersion == parent.Result.CriteriaVersion {
				waiverReason[w.CheckID] = w.Reason
			}
		}
		for _, id := range unmetChecks {
			if reason := strings.TrimSpace(waiverReason[id]); reason != "" {
				addNote(fmt.Sprintf("waived check %s must now pass: %s", id, reason))
			} else {
				addNote(fmt.Sprintf("waived check %s must now pass on new revision", id))
			}
		}
	}
	if parent.Result != nil && strings.TrimSpace(parent.Result.Verification) != "" {
		addNote("parent verification: " + parent.Result.Verification)
	}
	if reviewNote, err := loadParentLatestReviewNoteTx(t.ctx, t.tx, parent.ID); err != nil {
		return nil, err
	} else if reviewNote != "" {
		addNote(reviewNote)
	}
	for _, n := range ownerNotes {
		trimmed := truncateCarryNote(n)
		if trimmed == "" || slices.Contains(notes, trimmed) {
			continue
		}
		if len(notes) >= domain.MaxFollowUpCarriedNotes {
			return nil, domain.Invalid(fmt.Sprintf("combined carried parent notes and owner notes exceed limit %d", domain.MaxFollowUpCarriedNotes))
		}
		notes = append(notes, trimmed)
	}
	return notes, nil
}

func loadParentLatestReviewNoteTx(ctx context.Context, tx *sql.Tx, parentID string) (string, error) {
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return "", err
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY rowid DESC LIMIT 1", parentID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var rev domain.RequestReview
	if err := json.Unmarshal(raw, &rev); err != nil {
		return "", err
	}
	if len(rev.Findings) == 0 && len(rev.OpenQuestions) == 0 && strings.TrimSpace(rev.StopReason) == "" {
		return "", nil
	}
	if len(rev.Findings) > 0 {
		var parts []string
		for _, f := range rev.Findings {
			if len(parts) >= 3 {
				break
			}
			msg := strings.TrimSpace(f.Title)
			if msg == "" {
				msg = strings.TrimSpace(f.Body)
			}
			if msg == "" {
				continue
			}
			parts = append(parts, fmt.Sprintf("[%s] %s", f.Severity, msg))
		}
		if len(parts) > 0 {
			return "parent review remarks: " + strings.Join(parts, "; "), nil
		}
	}
	if len(rev.OpenQuestions) > 0 {
		q := strings.TrimSpace(rev.OpenQuestions[0].Question)
		if q == "" {
			q = strings.TrimSpace(rev.OpenQuestions[0].Title)
		}
		if q != "" {
			return "parent review open question: " + q, nil
		}
	}
	if reason := strings.TrimSpace(rev.StopReason); reason != "" {
		return "parent review note: " + reason, nil
	}
	return "", nil
}

func loadObservedParentTeamTx(ctx context.Context, tx *sql.Tx, projectID, parentID string) (domain.ContinuationTeamSnapshot, error) {
	team := domain.ContinuationTeamSnapshot{
		Coordinator: domain.ContinuationTeamRole{Role: "coordinator"},
		Developer:   domain.ContinuationTeamRole{Role: "developer"},
	}
	if hasBindings, err := hasTable(ctx, tx, "project_acp_bindings"); err == nil && hasBindings {
		var cName, cVer, dName, dVer string
		err := tx.QueryRowContext(ctx, `SELECT coordinator_profile,coordinator_profile_version,
 developer_profile,developer_profile_version
 FROM project_acp_bindings WHERE project_id=?`, projectID).Scan(&cName, &cVer, &dName, &dVer)
		if err == nil {
			if cName != "" {
				team.Coordinator.SuggestedProfile = &domain.ProfileRef{Name: cName, Version: cVer}
			}
			if dName != "" {
				team.Developer.SuggestedProfile = &domain.ProfileRef{Name: dName, Version: dVer}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return team, err
		}
	}
	if hasTurns, err := hasTable(ctx, tx, "acp_turns"); err == nil && hasTurns {
		loadRole := func(role string, dst *domain.ContinuationTeamRole) error {
			var adapter, model string
			err := tx.QueryRowContext(ctx, `SELECT coalesce(adapter,''), coalesce(configured_model,'')
 FROM acp_turns WHERE request_id=? AND role=? ORDER BY rowid DESC LIMIT 1`, parentID, role).Scan(&adapter, &model)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			dst.ObservedAdapter = adapter
			dst.ObservedModel = model
			return nil
		}
		if err := loadRole("coordinator", &team.Coordinator); err != nil {
			return team, err
		}
		if err := loadRole("developer", &team.Developer); err != nil {
			return team, err
		}
	}
	return team, nil
}

func persistRequestContinuationTx(ctx context.Context, tx *sql.Tx, requestID, projectID, repoCommonDir string, c domain.RequestContinuation) error {
	unmet := c.CarriedUnmetChecks
	if unmet == nil {
		unmet = []string{}
	}
	notes := c.CarriedNotes
	if notes == nil {
		notes = []string{}
	}
	unmetJSON, err := json.Marshal(unmet)
	if err != nil {
		return err
	}
	notesJSON, err := json.Marshal(notes)
	if err != nil {
		return err
	}
	teamVal := domain.ContinuationTeamSnapshot{}
	if c.ParentTeam != nil {
		teamVal = *c.ParentTeam
	}
	teamJSON, err := json.Marshal(teamVal)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO request_continuations(
 request_id,parent_request_id,root_request_id,project_id,chain_depth,
 pinned_base_revision,pinned_repo_common_dir,carried_unmet_checks_json,
 carried_notes_json,parent_team_json,created_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		requestID, c.ParentRequestID, c.RootRequestID, projectID, c.ChainDepth,
		c.PinnedBaseRevision, repoCommonDir, string(unmetJSON), string(notesJSON),
		string(teamJSON), c.CreatedAt,
	)
	return err
}

// LoadRequestChainData reads the ordered continuation lineage containing
// requestID alongside durable workspace coordinates for Git diff evaluation.
func (s *Store) LoadRequestChainData(ctx context.Context, requestID string) (RequestChainData, error) {
	if !observerUUID(requestID) {
		return RequestChainData{}, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RequestChainData{}, err
	}
	defer func() { _ = tx.Rollback() }()

	targetReq, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return RequestChainData{}, err
	}
	var projectRoot string
	if err := tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", targetReq.ProjectID).Scan(&projectRoot); err != nil {
		return RequestChainData{}, err
	}

	rootID := targetReq.ID
	var targetTeam *domain.ContinuationTeamSnapshot
	if cont, _, err := loadRequestContinuationTx(ctx, tx, targetReq.ID); err != nil {
		return RequestChainData{}, err
	} else if cont != nil {
		rootID = cont.RootRequestID
		targetTeam = cont.ParentTeam
	}
	if targetTeam == nil {
		observed, err := loadObservedParentTeamTx(ctx, tx, targetReq.ProjectID, targetReq.ID)
		if err != nil {
			return RequestChainData{}, err
		}
		targetTeam = &observed
	}

	nodeIDs, err := loadChainNodeIDsTx(ctx, tx, rootID)
	if err != nil {
		return RequestChainData{}, err
	}

	data := RequestChainData{
		Chain: domain.RequestChain{
			RootRequestID:   rootID,
			TargetRequestID: targetReq.ID,
			ProjectID:       targetReq.ProjectID,
			Nodes:           make([]domain.RequestChainNode, 0, len(nodeIDs)),
		},
		ProjectRoot:  projectRoot,
		Workspaces:   make(map[string]RequestWorkspace, len(nodeIDs)),
		TargetParent: targetTeam,
	}

	for _, id := range nodeIDs {
		node, ws, hasWS, repoCommonDir, err := loadChainNodeTx(ctx, tx, id)
		if err != nil {
			return RequestChainData{}, err
		}
		if hasWS {
			data.Workspaces[id] = ws
			if data.RepoCommonDir == "" {
				data.RepoCommonDir = ws.RepoCommonDir
			}
		}
		if data.RepoCommonDir == "" && repoCommonDir != "" {
			data.RepoCommonDir = repoCommonDir
		}
		data.Chain.Nodes = append(data.Chain.Nodes, node)
	}

	return data, tx.Commit()
}

func loadChainNodeTx(ctx context.Context, tx *sql.Tx, id string) (domain.RequestChainNode, RequestWorkspace, bool, string, error) {
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", id))
	if err != nil {
		return domain.RequestChainNode{}, RequestWorkspace{}, false, "", err
	}
	rt := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: id}, request: req}
	reviewReq, err := rt.resolvedReviewRequired()
	if err != nil {
		return domain.RequestChainNode{}, RequestWorkspace{}, false, "", err
	}
	req.ReviewRequired = reviewReq
	if err := rt.enrichRequestAcceptance(&req); err != nil {
		return domain.RequestChainNode{}, RequestWorkspace{}, false, "", err
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, id)
	if err != nil {
		return domain.RequestChainNode{}, RequestWorkspace{}, false, "", err
	}
	cont, repoCommonDir, err := loadRequestContinuationTx(ctx, tx, id)
	if err != nil {
		return domain.RequestChainNode{}, RequestWorkspace{}, false, "", err
	}
	candidateRev, err := rt.effectiveInspectionRevision("")
	if err != nil {
		return domain.RequestChainNode{}, RequestWorkspace{}, false, "", err
	}
	prog, err := buildRequestProgressTx(ctx, tx, req, req.AcceptanceCriteria, req.AcceptanceChecks, candidateRev)
	if err != nil {
		return domain.RequestChainNode{}, RequestWorkspace{}, false, "", err
	}

	node := domain.RequestChainNode{
		RequestID:        req.ID,
		State:            req.State,
		Goal:             req.Goal,
		AcceptanceStatus: req.AcceptanceStatus,
		Progress:         &prog,
		CreatedAt:        req.CreatedAt,
	}
	if cont != nil {
		node.ParentRequestID = cont.ParentRequestID
		node.ChainDepth = cont.ChainDepth
		node.BaseRevision = cont.PinnedBaseRevision
		node.CarriedUnmetChecks = cont.CarriedUnmetChecks
		node.CarriedNotes = cont.CarriedNotes
	}
	if hasWS {
		node.BaseRevision = ws.BaseRevision
		node.WorkspaceState = ws.State
	}
	if req.Result != nil && validRevision(req.Result.Revision) {
		node.ResultRevision = req.Result.Revision
		node.HeadRevision = req.Result.Revision
	} else if candidateRev != "" {
		node.HeadRevision = candidateRev
	}
	if node.BaseRevision != "" && node.HeadRevision != "" {
		node.LocalDiffRange = node.BaseRevision + ".." + node.HeadRevision
	}
	return node, ws, hasWS, repoCommonDir, nil
}

func loadChainNodeIDsTx(ctx context.Context, tx *sql.Tx, rootID string) ([]string, error) {
	nodeIDs := []string{rootID}
	hasCont, err := hasTable(ctx, tx, "request_continuations")
	if err != nil || !hasCont {
		return nodeIDs, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT request_id FROM request_continuations
 WHERE root_request_id=? ORDER BY chain_depth ASC, created_at ASC, request_id ASC`, rootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		nodeIDs = append(nodeIDs, id)
	}
	return nodeIDs, rows.Err()
}
