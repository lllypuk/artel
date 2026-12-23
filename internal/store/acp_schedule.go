package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// ProjectWorkClaimOptions controls unified claiming of ready ACP turns and
// revmux reviews for one project under a shared concurrency limit.
//
// ProjectLimits optionally supplies the configured concurrency limits for all
// active ACP projects so shared pinned repositories enforce the strictest
// active limit across projects regardless of claim order; active projects not
// present in ProjectLimits default to 1.
//
// ProjectRepoDirs and WorkspaceRepoDirs optionally map active project IDs and
// canonical root paths to their verified Git common directories so linked Git
// worktrees of the same repository share one concurrency pool across static
// and bound projects, ACP turns, revmux reviews, and background operations.
//
// If Profile is non-nil, it runs inside the claim write transaction while
// holding the store's sole SQLite connection; callers must resolve metadata
// without calling methods on the same Store.
type ProjectWorkClaimOptions struct {
	MaxConcurrent     int
	ProjectLimits     map[string]int
	ProjectRepoDirs   map[string]string
	WorkspaceRepoDirs map[string]string
	ReviewMaxRounds   int
	IncludeResearch   bool
	Profile           func(participant, workspace string) ACPTurnProfile
}

// ClaimedEpicResearch holds one claimed isolated coordinator research attempt
// fenced in state=setup for execution outside SQLite.
type ClaimedEpicResearch struct {
	AttemptID       string
	Claim           string
	ProjectID       string
	GoalID          string
	ExpectedVersion int64
	DecisionID      string
	ProjectRoot     string
	RepoCommonDir   string
	BaseSHA         string
	Binding         EpicResearchBinding
	ClaimedAt       time.Time
}

// ClaimedProjectWork holds at most one claimed unit of work (an ACP turn, a
// revmux review, or an enabled background operation) for a single project slot.
type ClaimedProjectWork struct {
	Assignment *ACPAssignment
	Review     *ClaimedReview
	Research   *ClaimedEpicResearch
	RepoDir    string
}

// BackgroundKind returns the background operation kind claimed in w, or empty
// when w is nil or carries an ACP assignment or revmux review.
func (w *ClaimedProjectWork) BackgroundKind() domain.BackgroundOperationKind {
	if w != nil && w.Research != nil {
		return domain.BackgroundOperationEpicResearch
	}
	return ""
}

const (
	requestNoActiveExecutor = `NOT EXISTS (SELECT 1 FROM acp_assignments req_busy WHERE req_busy.request_id=r.id AND req_busy.phase IN ('setup','running'))
 AND NOT EXISTS (SELECT 1 FROM request_reviews req_rv WHERE req_rv.request_id=r.id AND req_rv.state='running')`

	// projectActiveSlotsCount is used by the legacy single-slot ClaimACPWithProfile
	// and ClaimReview wrappers (limit=1), where (projectActive + rootActive) < 1
	// is equivalent to projectActive == 0 AND rootActive == 0.
	projectActiveSlotsCount = `(
  (SELECT count(*) FROM acp_assignments busy JOIN acp_request_queue bq ON bq.request_id=busy.request_id
   WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND busy.phase IN ('setup','running'))
  +
  (SELECT count(*) FROM request_reviews rbusy JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
   WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND rbusy.state='running')
  +
  (SELECT count(*) FROM background_operations obusy
   WHERE (obusy.project_id=p.id OR obusy.workspace=q.workspace) AND obusy.state IN ('setup','running'))
 )`
)

func normalizeConcurrencyLimit(limit int) int {
	if limit <= 0 {
		return 1
	}
	return limit
}

// ListProjectOpenWorkspaces returns the registered root_path for projectID (if
// active) and the distinct candidate workspaces of open requests and enabled
// queued background operations, plus active root_path entries for any
// extraProjectIDs/stricter neighbors and distinct unpinned open/active queue
// workspaces of other projects so callers can refresh missing live Git
// repository identities before claiming shared-repository capacity without
// overwriting current project roots or persisted workspace pins.
func (s *Store) ListProjectOpenWorkspaces(
	ctx context.Context,
	projectID string,
	opts ProjectWorkClaimOptions,
	extraProjectIDs []string,
) (projectRoot string, openWorkspaces []string, extraRoots map[string]string, extraWorkspaces []string, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", nil, nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var archived int
	err = tx.QueryRowContext(ctx, "SELECT root_path, archived FROM projects WHERE id=?", projectID).Scan(&projectRoot, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil, nil, tx.Commit()
	}
	if err != nil {
		return "", nil, nil, nil, err
	}
	if archived != 0 {
		return "", nil, nil, nil, tx.Commit()
	}
	supportedBgKinds := supportedBackgroundOperationKinds(opts)
	openWorkspaces, err = listProjectOpenWorkspacesTx(ctx, tx, projectID, supportedBgKinds, s.acpNow().UnixMilli())
	if err != nil {
		return "", nil, nil, nil, err
	}
	if len(openWorkspaces) == 0 {
		return projectRoot, openWorkspaces, nil, nil, tx.Commit()
	}
	limit := normalizeConcurrencyLimit(opts.MaxConcurrent)
	wantExtra := make(map[string]bool, len(extraProjectIDs))
	for _, id := range extraProjectIDs {
		if id != "" && id != projectID {
			wantExtra[id] = true
		}
	}
	if len(wantExtra) > 0 || limit > 1 {
		extraRoots, err = listExtraProjectRootsTx(ctx, tx, projectID, limit, wantExtra, opts.ProjectLimits)
		if err != nil {
			return "", nil, nil, nil, err
		}
	}
	extraWorkspaces, err = listUnpinnedOtherProjectWorkspacesTx(ctx, tx, projectID, supportedBgKinds, limit, wantExtra, opts.ProjectLimits)
	if err != nil {
		return "", nil, nil, nil, err
	}
	return projectRoot, openWorkspaces, extraRoots, extraWorkspaces, tx.Commit()
}

func listExtraProjectRootsTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	limit int,
	wantExtra map[string]bool,
	projectLimits map[string]int,
) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, root_path FROM projects WHERE archived=0 AND id!=?", projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	extraRoots := make(map[string]string)
	for rows.Next() {
		var id, root string
		if err := rows.Scan(&id, &root); err != nil {
			return nil, err
		}
		if root == "" {
			continue
		}
		if wantExtra[id] || (limit > 1 && normalizeConcurrencyLimit(projectLimits[id]) < limit) {
			extraRoots[id] = root
		}
	}
	return extraRoots, rows.Err()
}

func listUnpinnedOtherProjectWorkspacesTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	supportedBgKinds []string,
	limit int,
	wantExtra map[string]bool,
	projectLimits map[string]int,
) ([]string, error) {
	bgKindsJSON, err := json.Marshal(supportedBgKinds)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT project_id, workspace, MAX(is_active) AS is_active FROM (
 SELECT bq.project_id AS project_id, bq.workspace AS workspace, 1 AS is_active
 FROM acp_assignments busy
 JOIN acp_request_queue bq ON bq.request_id=busy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=busy.request_id
 WHERE bq.project_id!=? AND busy.phase IN ('setup','running')
  AND COALESCE(rw.repo_common_dir, '') = ''
 UNION ALL
 SELECT bq.project_id AS project_id, bq.workspace AS workspace, 1 AS is_active
 FROM request_reviews rbusy
 JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=rbusy.request_id
 WHERE bq.project_id!=? AND rbusy.state='running'
  AND COALESCE(rw.repo_common_dir, '') = ''
 UNION ALL
 SELECT obusy.project_id AS project_id, obusy.workspace AS workspace, 1 AS is_active
 FROM background_operations obusy
 LEFT JOIN epic_research_attempts era ON era.operation_id=obusy.id
 WHERE obusy.project_id!=? AND obusy.state IN ('setup','running')
  AND COALESCE(era.repo_common_dir, '') = ''
 UNION ALL
 SELECT oq.project_id AS project_id, oq.workspace AS workspace, 0 AS is_active
 FROM acp_request_queue oq
 JOIN work_requests orq ON orq.id=oq.request_id
 JOIN projects op ON op.id=oq.project_id
 LEFT JOIN request_workspaces rw ON rw.request_id=oq.request_id
 WHERE op.archived=0 AND op.id!=?
  AND json_extract(orq.record,'$.state') IN ('todo','in_progress')
  AND COALESCE(rw.repo_common_dir, '') = ''
 UNION ALL
 SELECT obo.project_id AS project_id, obo.workspace AS workspace, 0 AS is_active
 FROM background_operations obo
 JOIN projects op ON op.id=obo.project_id
 LEFT JOIN epic_research_attempts era ON era.operation_id=obo.id
 WHERE op.archived=0 AND op.id!=?
  AND obo.state='queued'
  AND obo.kind IN (SELECT value FROM json_each(?))
  AND COALESCE(era.repo_common_dir, '') = ''
)
GROUP BY project_id, workspace`,
		projectID, projectID, projectID, projectID, projectID, string(bgKindsJSON))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var workspaces []string
	seen := make(map[string]bool)
	for rows.Next() {
		var otherID, ws string
		var isActive int
		if err := rows.Scan(&otherID, &ws, &isActive); err != nil {
			return nil, err
		}
		if ws == "" || seen[ws] {
			continue
		}
		if isActive == 1 || wantExtra[otherID] || (limit > 1 && normalizeConcurrencyLimit(projectLimits[otherID]) < limit) {
			seen[ws] = true
			workspaces = append(workspaces, ws)
		}
	}
	return workspaces, rows.Err()
}

// ClaimProjectWork atomically selects and claims the next fair ready unit of
// work (a pending revmux review, an eligible ACP assignment, or—when
// opts.IncludeResearch is true—a queued background operation returned in
// ClaimedProjectWork.Research in setup state) for projectID while enforcing
// both the project concurrency limit, the strictest active limit per pinned
// repository root, and strict single-executor exclusivity per request.
// Callers enabling IncludeResearch must handle a non-nil Research result so
// claimed attempts do not remain stuck in setup.
func (s *Store) ClaimProjectWork(ctx context.Context, projectID string, opts ProjectWorkClaimOptions) (*ClaimedProjectWork, error) {
	limit := normalizeConcurrencyLimit(opts.MaxConcurrent)
	maxRounds := normalizeReviewMaxRounds(opts.ReviewMaxRounds)
	supportedBgKinds := supportedBackgroundOperationKinds(opts)
	for {
		work, retryNext, err := s.claimProjectWorkOnce(ctx, projectID, limit, opts, maxRounds, supportedBgKinds)
		if err != nil {
			return nil, err
		}
		if retryNext {
			continue
		}
		return work, nil
	}
}

type workCandidate struct {
	kind                     string
	reqID                    string
	reviewID                 string
	bgOpID                   string
	bgKind                   string
	participant              string
	workspace                string
	pinnedRepoDir            string
	session                  string
	profileKey               string
	setupMissingModelRetries int
}

func (s *Store) recordClaimRepo(claim, repoDir string) {
	if claim == "" || repoDir == "" {
		return
	}
	s.acpMu.Lock()
	if s.acpClaimRepos == nil {
		s.acpClaimRepos = make(map[string]string)
	}
	s.acpClaimRepos[claim] = repoDir
	s.acpMu.Unlock()
}

func (s *Store) deleteClaimRepo(claim string) {
	if claim == "" {
		return
	}
	s.acpMu.Lock()
	delete(s.acpClaimRepos, claim)
	s.acpMu.Unlock()
}

func (s *Store) snapshotAndPruneClaimRepos(activeClaims map[string]bool) map[string]string {
	s.acpMu.Lock()
	defer s.acpMu.Unlock()
	if len(s.acpClaimRepos) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.acpClaimRepos))
	for claim, repoDir := range s.acpClaimRepos {
		if !activeClaims[claim] {
			delete(s.acpClaimRepos, claim)
			continue
		}
		out[claim] = repoDir
	}
	return out
}

func countProjectActiveTx(ctx context.Context, tx *sql.Tx, projectID string) (int, error) {
	var active int
	err := tx.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM acp_assignments busy JOIN acp_request_queue bq ON bq.request_id=busy.request_id
   WHERE bq.project_id=? AND busy.phase IN ('setup','running'))
  +
  (SELECT count(*) FROM request_reviews rbusy JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
   WHERE bq.project_id=? AND rbusy.state='running')
  +
  (SELECT count(*) FROM background_operations obusy
   WHERE obusy.project_id=? AND obusy.state IN ('setup','running'))`, projectID, projectID, projectID).Scan(&active)
	return active, err
}

type projectRepoRow struct {
	id       string
	rootPath string
	archived bool
}

type repoGroupIndex struct {
	projects    []projectRepoRow
	projectRoot map[string]string
	archived    map[string]bool
	wsToRepo    map[string]string
	projToRepo  map[string]string
}

func loadRepoGroupIndexTx(ctx context.Context, tx *sql.Tx, opts ProjectWorkClaimOptions) (repoGroupIndex, error) {
	idx := repoGroupIndex{
		projectRoot: make(map[string]string),
		archived:    make(map[string]bool),
		wsToRepo:    make(map[string]string, len(opts.WorkspaceRepoDirs)),
		projToRepo:  make(map[string]string, len(opts.ProjectRepoDirs)),
	}
	for ws, repo := range opts.WorkspaceRepoDirs {
		if ws != "" && repo != "" {
			idx.wsToRepo[ws] = repo
		}
	}
	for pid, repo := range opts.ProjectRepoDirs {
		if pid != "" && repo != "" {
			idx.projToRepo[pid] = repo
		}
	}
	if err := loadProjectsForRepoIndexTx(ctx, tx, &idx); err != nil {
		return repoGroupIndex{}, err
	}
	if err := loadBindingsForRepoIndexTx(ctx, tx, &idx); err != nil {
		return repoGroupIndex{}, err
	}
	for _, p := range idx.projects {
		if idx.projToRepo[p.id] == "" && p.rootPath != "" && idx.wsToRepo[p.rootPath] != "" {
			idx.projToRepo[p.id] = idx.wsToRepo[p.rootPath]
		}
		if p.rootPath != "" && idx.wsToRepo[p.rootPath] == "" && idx.projToRepo[p.id] != "" {
			idx.wsToRepo[p.rootPath] = idx.projToRepo[p.id]
		}
	}
	return idx, nil
}

func loadProjectsForRepoIndexTx(ctx context.Context, tx *sql.Tx, idx *repoGroupIndex) error {
	rows, err := tx.QueryContext(ctx, "SELECT id, root_path, archived FROM projects")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p projectRepoRow
		var archived int
		if err := rows.Scan(&p.id, &p.rootPath, &archived); err != nil {
			return err
		}
		p.archived = archived != 0
		idx.projects = append(idx.projects, p)
		idx.projectRoot[p.id] = p.rootPath
		idx.archived[p.id] = p.archived
		if repo := idx.projToRepo[p.id]; repo != "" && p.rootPath != "" && idx.wsToRepo[p.rootPath] == "" {
			idx.wsToRepo[p.rootPath] = repo
		}
	}
	return rows.Err()
}

func loadBindingsForRepoIndexTx(ctx context.Context, tx *sql.Tx, idx *repoGroupIndex) error {
	ok, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !ok {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT project_id, canonical_root, repo_common_dir FROM project_acp_bindings WHERE repo_common_dir != ''")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid, canonRoot, commonDir string
		if err := rows.Scan(&pid, &canonRoot, &commonDir); err != nil {
			return err
		}
		if idx.projToRepo[pid] == "" {
			idx.projToRepo[pid] = commonDir
		}
		if canonRoot != "" && idx.wsToRepo[canonRoot] == "" {
			idx.wsToRepo[canonRoot] = commonDir
		}
	}
	return rows.Err()
}

func (idx repoGroupIndex) resolvedRepoForWorkspace(projectID, ws string) string {
	if repo := idx.wsToRepo[ws]; repo != "" {
		return repo
	}
	if ws != "" && ws == idx.projectRoot[projectID] {
		return idx.projToRepo[projectID]
	}
	return ""
}

func workMatchesCandidateRepo(workRepoDir, workWorkspace, candRepoDir, candWorkspace string) bool {
	if candRepoDir != "" && workRepoDir != "" {
		return workRepoDir == candRepoDir
	}
	return workWorkspace == candWorkspace
}

func projectMatchesCandidateRepo(idx repoGroupIndex, p projectRepoRow, candRepoDir, candWorkspace string) bool {
	if candRepoDir != "" {
		if idx.projToRepo[p.id] == candRepoDir {
			return true
		}
		if p.rootPath != "" && idx.wsToRepo[p.rootPath] == candRepoDir {
			return true
		}
		return p.rootPath == candWorkspace && idx.projToRepo[p.id] == "" && idx.wsToRepo[p.rootPath] == ""
	}
	return p.rootPath == candWorkspace
}

type activeRepoSlot struct {
	claim     string
	projectID string
	workspace string
	repoDir   string
}

func listActiveRepoWorkTx(ctx context.Context, tx *sql.Tx, s *Store, idx repoGroupIndex) ([]activeRepoSlot, error) {
	rows, err := tx.QueryContext(ctx, `SELECT busy.claim, bq.project_id, bq.workspace, COALESCE(rw.repo_common_dir, '')
 FROM acp_assignments busy
 JOIN acp_request_queue bq ON bq.request_id=busy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=busy.request_id
 WHERE busy.phase IN ('setup','running')
UNION ALL
SELECT rbusy.claim, bq.project_id, bq.workspace, COALESCE(rw.repo_common_dir, '')
 FROM request_reviews rbusy
 JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=rbusy.request_id
 WHERE rbusy.state='running'
UNION ALL
SELECT obusy.claim, obusy.project_id, obusy.workspace, COALESCE(era.repo_common_dir, '')
 FROM background_operations obusy
 LEFT JOIN epic_research_attempts era ON era.operation_id=obusy.id
 WHERE obusy.state IN ('setup','running')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var slots []activeRepoSlot
	activeClaims := make(map[string]bool)
	for rows.Next() {
		var slot activeRepoSlot
		if err := rows.Scan(&slot.claim, &slot.projectID, &slot.workspace, &slot.repoDir); err != nil {
			return nil, err
		}
		if slot.claim != "" {
			activeClaims[slot.claim] = true
		}
		slots = append(slots, slot)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	claimRepos := s.snapshotAndPruneClaimRepos(activeClaims)
	for i := range slots {
		if slots[i].repoDir != "" {
			continue
		}
		if repo := claimRepos[slots[i].claim]; repo != "" {
			slots[i].repoDir = repo
			continue
		}
		slots[i].repoDir = idx.resolvedRepoForWorkspace(slots[i].projectID, slots[i].workspace)
	}
	return slots, nil
}

type openRepoWork struct {
	projectID string
	workspace string
	repoDir   string
}

func listOpenOtherProjectWorkTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	supportedBgKinds []string,
	idx repoGroupIndex,
) ([]openRepoWork, error) {
	bgKindsJSON, err := json.Marshal(supportedBgKinds)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT project_id, workspace, pinned_repo_dir FROM (
 SELECT oq.project_id AS project_id, oq.workspace AS workspace,
  COALESCE(rw.repo_common_dir, '') AS pinned_repo_dir
 FROM acp_request_queue oq
 JOIN work_requests orq ON orq.id=oq.request_id
 JOIN projects op ON op.id=oq.project_id
 LEFT JOIN request_workspaces rw ON rw.request_id=oq.request_id
 WHERE op.archived=0 AND op.id!=?
  AND json_extract(orq.record,'$.state') IN ('todo','in_progress')
 UNION
 SELECT obo.project_id AS project_id, obo.workspace AS workspace,
  COALESCE(era.repo_common_dir, '') AS pinned_repo_dir
 FROM background_operations obo
 JOIN projects op ON op.id=obo.project_id
 LEFT JOIN epic_research_attempts era ON era.operation_id=obo.id
 WHERE op.archived=0 AND op.id!=?
  AND obo.state='queued'
  AND obo.kind IN (SELECT value FROM json_each(?))
)`, projectID, projectID, string(bgKindsJSON))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var items []openRepoWork
	for rows.Next() {
		var item openRepoWork
		if err := rows.Scan(&item.projectID, &item.workspace, &item.repoDir); err != nil {
			return nil, err
		}
		if item.repoDir == "" {
			item.repoDir = idx.resolvedRepoForWorkspace(item.projectID, item.workspace)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func listProjectOpenWorkspacesTx(ctx context.Context, tx *sql.Tx, projectID string, supportedBgKinds []string, nowMS int64) ([]string, error) {
	bgKindsJSON, err := json.Marshal(supportedBgKinds)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT workspace FROM (
 SELECT q.workspace AS workspace
 FROM request_reviews rv
 JOIN work_requests r ON r.id=rv.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND rv.state='pending'
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
  AND `+requestEpicGoalApproved+`
  AND `+requestNoActiveExecutor+`
 UNION
 SELECT q.workspace AS workspace
 `+eligibleACP+`
  AND a.phase='idle'
  AND (a.setup_retry_after_ms IS NULL OR a.setup_retry_after_ms <= ?)
  AND `+requestNoActiveExecutor+`
 UNION
 SELECT bo.workspace AS workspace
 FROM background_operations bo
 JOIN projects p ON p.id=bo.project_id
 WHERE p.id=? AND p.archived=0
  AND bo.state='queued'
  AND bo.kind IN (SELECT value FROM json_each(?))
)`, projectID, projectID, nowMS, projectID, string(bgKindsJSON))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var workspaces []string
	for rows.Next() {
		var ws string
		if err := rows.Scan(&ws); err != nil {
			return nil, err
		}
		workspaces = append(workspaces, ws)
	}
	return workspaces, rows.Err()
}

func candidateRepoCapacity(
	projectID string,
	projectLimit int,
	candRepoDir string,
	candWorkspace string,
	idx repoGroupIndex,
	activeSlots []activeRepoSlot,
	openOther []openRepoWork,
	projectLimits map[string]int,
) (int, int) {
	wsLimit := projectLimit
	active := 0
	for _, slot := range activeSlots {
		if !workMatchesCandidateRepo(slot.repoDir, slot.workspace, candRepoDir, candWorkspace) {
			continue
		}
		active++
		if slot.projectID != projectID && !idx.archived[slot.projectID] {
			if otherLimit := normalizeConcurrencyLimit(projectLimits[slot.projectID]); otherLimit < wsLimit {
				wsLimit = otherLimit
			}
		}
	}
	for _, p := range idx.projects {
		if p.archived || p.id == projectID {
			continue
		}
		if projectMatchesCandidateRepo(idx, p, candRepoDir, candWorkspace) {
			if otherLimit := normalizeConcurrencyLimit(projectLimits[p.id]); otherLimit < wsLimit {
				wsLimit = otherLimit
			}
		}
	}
	for _, item := range openOther {
		if workMatchesCandidateRepo(item.repoDir, item.workspace, candRepoDir, candWorkspace) {
			if otherLimit := normalizeConcurrencyLimit(projectLimits[item.projectID]); otherLimit < wsLimit {
				wsLimit = otherLimit
			}
		}
	}
	return active, wsLimit
}

func listProjectCandidatesTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	supportedBgKinds []string,
	nowMS int64,
) ([]workCandidate, error) {
	bgKindsJSON, err := json.Marshal(supportedBgKinds)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `WITH candidates AS (
 SELECT 'review' AS kind,
  r.id AS request_id,
  rv.id AS review_id,
  '' AS bg_op_id,
  '' AS bg_kind,
  '' AS participant,
  q.workspace AS workspace,
  COALESCE((SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  '' AS session,
  '' AS profile_key,
  0 AS setup_missing_model_retries,
  q.last_turn AS last_turn,
  q.served AS served,
  r.rowid AS req_rowid,
  1 AS is_coord,
  1 AS directed,
  rv.round AS tie_order
 FROM request_reviews rv
 JOIN work_requests r ON r.id=rv.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND rv.state='pending'
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
  AND `+requestEpicGoalApproved+`
  AND `+requestNoActiveExecutor+`
 UNION ALL
 SELECT 'acp' AS kind,
  r.id AS request_id,
  '' AS review_id,
  '' AS bg_op_id,
  '' AS bg_kind,
  a.participant AS participant,
  q.workspace AS workspace,
  COALESCE((SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  a.session AS session,
  a.profile_key AS profile_key,
  a.setup_missing_model_retries AS setup_missing_model_retries,
  q.last_turn AS last_turn,
  q.served AS served,
  r.rowid AS req_rowid,
  (a.participant='coordinator') AS is_coord,
  a.directed AS directed,
  a.rowid AS tie_order
 `+eligibleACP+`
  AND a.phase='idle'
  AND (a.setup_retry_after_ms IS NULL OR a.setup_retry_after_ms <= ?)
  AND `+requestNoActiveExecutor+`
 UNION ALL
 SELECT 'background' AS kind,
  '' AS request_id,
  '' AS review_id,
  bo.id AS bg_op_id,
  bo.kind AS bg_kind,
  '' AS participant,
  bo.workspace AS workspace,
  COALESCE((SELECT era.repo_common_dir FROM epic_research_attempts era WHERE era.operation_id=bo.id), '') AS pinned_repo_dir,
  '' AS session,
  '' AS profile_key,
  0 AS setup_missing_model_retries,
  bo.queue_turn AS last_turn,
  0 AS served,
  bo.rowid AS req_rowid,
  0 AS is_coord,
  0 AS directed,
  bo.rowid AS tie_order
 FROM background_operations bo
 JOIN projects p ON p.id=bo.project_id
 WHERE p.id=? AND p.archived=0
  AND bo.state='queued'
  AND bo.kind IN (SELECT value FROM json_each(?))
)
SELECT kind, request_id, review_id, bg_op_id, bg_kind, participant, workspace, pinned_repo_dir, session, profile_key, setup_missing_model_retries
FROM candidates
ORDER BY last_turn, served, req_rowid, is_coord DESC, directed DESC, tie_order`,
		projectID,
		projectID, nowMS,
		projectID, string(bgKindsJSON))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var candidates []workCandidate
	for rows.Next() {
		var c workCandidate
		if err := rows.Scan(
			&c.kind,
			&c.reqID,
			&c.reviewID,
			&c.bgOpID,
			&c.bgKind,
			&c.participant,
			&c.workspace,
			&c.pinnedRepoDir,
			&c.session,
			&c.profileKey,
			&c.setupMissingModelRetries,
		); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

func selectClaimableCandidate(
	projectID string,
	projectLimit int,
	candidates []workCandidate,
	idx repoGroupIndex,
	activeSlots []activeRepoSlot,
	openOther []openRepoWork,
	projectLimits map[string]int,
) (workCandidate, string, bool) {
	type capKey struct {
		repoDir   string
		workspace string
	}
	checked := make(map[capKey]bool)
	for _, cand := range candidates {
		candRepoDir := cand.pinnedRepoDir
		if candRepoDir == "" {
			candRepoDir = idx.resolvedRepoForWorkspace(projectID, cand.workspace)
		}
		key := capKey{repoDir: candRepoDir, workspace: cand.workspace}
		if candRepoDir != "" {
			key.workspace = ""
		}
		allowed, ok := checked[key]
		if !ok {
			active, wsLimit := candidateRepoCapacity(projectID, projectLimit, candRepoDir, cand.workspace, idx, activeSlots, openOther, projectLimits)
			allowed = active < wsLimit
			checked[key] = allowed
		}
		if allowed {
			return cand, candRepoDir, true
		}
	}
	return workCandidate{}, "", false
}

func (s *Store) commitClaimWithRepo(tx *sql.Tx, claim, repoDir string) error {
	s.recordClaimRepo(claim, repoDir)
	if err := tx.Commit(); err != nil {
		s.deleteClaimRepo(claim)
		return err
	}
	return nil
}

func (s *Store) commitReviewClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cand workCandidate,
	candRepoDir string,
	maxRounds int,
) (*ClaimedProjectWork, bool, error) {
	rvCand, err := loadPendingReviewByIDTx(ctx, tx, cand.reviewID)
	if err != nil || rvCand == nil {
		return nil, false, err
	}
	claimed, staleStopped, err := claimReviewCandidateTx(ctx, tx, s.CallbackClients(), projectID, rvCand, maxRounds)
	if err != nil {
		return nil, false, err
	}
	claimID := ""
	if !staleStopped && claimed != nil {
		claimID = claimed.Claim
	}
	if err := s.commitClaimWithRepo(tx, claimID, candRepoDir); err != nil {
		return nil, false, err
	}
	if staleStopped {
		return nil, true, nil
	}
	if claimed == nil {
		return nil, false, nil
	}
	return &ClaimedProjectWork{Review: claimed, RepoDir: candRepoDir}, false, nil
}

func (s *Store) commitBackgroundClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	cand workCandidate,
	candRepoDir string,
	now time.Time,
) (*ClaimedProjectWork, bool, error) {
	claimed, staleStopped, err := claimBackgroundOperationTx(ctx, tx, cand, now)
	if err != nil {
		return nil, false, err
	}
	claimID := ""
	if !staleStopped && claimed != nil && claimed.Research != nil {
		claimID = claimed.Research.Claim
	}
	if err := s.commitClaimWithRepo(tx, claimID, candRepoDir); err != nil {
		return nil, false, err
	}
	if staleStopped {
		return nil, true, nil
	}
	if claimed != nil {
		claimed.RepoDir = candRepoDir
	}
	return claimed, false, nil
}

func (s *Store) claimProjectWorkOnce(
	ctx context.Context,
	projectID string,
	limit int,
	opts ProjectWorkClaimOptions,
	maxRounds int,
	supportedBgKinds []string,
) (*ClaimedProjectWork, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	projectActive, err := countProjectActiveTx(ctx, tx, projectID)
	if err != nil || projectActive >= limit {
		return nil, false, err
	}
	now := s.acpNow()
	candidates, err := listProjectCandidatesTx(ctx, tx, projectID, supportedBgKinds, now.UnixMilli())
	if err != nil || len(candidates) == 0 {
		return nil, false, err
	}
	repoIdx, err := loadRepoGroupIndexTx(ctx, tx, opts)
	if err != nil {
		return nil, false, err
	}
	activeSlots, err := listActiveRepoWorkTx(ctx, tx, s, repoIdx)
	if err != nil {
		return nil, false, err
	}
	openOther, err := listOpenOtherProjectWorkTx(ctx, tx, projectID, supportedBgKinds, repoIdx)
	if err != nil {
		return nil, false, err
	}
	cand, candRepoDir, ok := selectClaimableCandidate(projectID, limit, candidates, repoIdx, activeSlots, openOther, opts.ProjectLimits)
	if !ok {
		return nil, false, nil
	}
	switch cand.kind {
	case "review":
		return s.commitReviewClaimTx(ctx, tx, projectID, cand, candRepoDir, maxRounds)
	case "background":
		return s.commitBackgroundClaimTx(ctx, tx, cand, candRepoDir, now)
	}
	a := ACPAssignment{
		ProjectID:                projectID,
		RequestID:                cand.reqID,
		Participant:              cand.participant,
		Workspace:                cand.workspace,
		Claim:                    uuid.NewV4().String(),
		Session:                  cand.session,
		ProfileKey:               cand.profileKey,
		SetupMissingModelRetries: cand.setupMissingModelRetries,
		ClaimedAt:                now,
	}
	if err := claimSelectedACPTx(ctx, tx, projectID, &a, now, opts.Profile); err != nil {
		return nil, false, err
	}
	if err := s.commitClaimWithRepo(tx, a.Claim, candRepoDir); err != nil {
		return nil, false, err
	}
	return &ClaimedProjectWork{Assignment: &a, RepoDir: candRepoDir}, false, nil
}

func claimSelectedACPTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	a *ACPAssignment,
	now time.Time,
	profileFn func(participant, workspace string) ACPTurnProfile,
) error {
	st, err := checkRequestEpicGoalApprovedTx(ctx, tx, a.RequestID)
	if err != nil {
		return err
	}
	var goalID any
	var goalVersion any
	if st.Linked {
		a.ApprovedGoalID = st.GoalID
		a.ApprovedGoalVersion = st.ApprovedVersion
		goalID = st.GoalID
		goalVersion = st.ApprovedVersion
	} else {
		a.ApprovedGoalID = ""
		a.ApprovedGoalVersion = 0
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='setup',claim=?,handed_off=0,setup_retry_after_ms=NULL,approved_goal_id=?,approved_goal_version=? WHERE request_id=? AND participant=?`, a.Claim, goalID, goalVersion, a.RequestID, a.Participant); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_request_queue SET served=1,last_turn=`+nextProjectQueueTurnSQL+` WHERE request_id=?`, projectID, projectID, a.RequestID); err != nil {
		return err
	}
	var profile ACPTurnProfile
	if profileFn != nil {
		profile = profileFn(a.Participant, a.Workspace)
	}
	return insertOpenACPTurn(ctx, tx, *a, profile, now.Format(time.RFC3339Nano))
}
