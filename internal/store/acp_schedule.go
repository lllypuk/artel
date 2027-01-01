package store

import (
	"context"
	"database/sql"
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
// VerifiedProjectRepo binds a verified Git common directory to the exact
// project root_path it was verified against.
type VerifiedProjectRepo struct {
	RootPath  string
	CommonDir string
}

// ErrClaimRepoStateStale reports that live SQLite project roots, limits, or
// unpinned queue workspaces diverged from the verified pre-claim snapshot
// before reservation, so ClaimProjectWork made no state change and the caller
// should re-run bounded outside-transaction Git discovery before retrying.
var ErrClaimRepoStateStale = errors.New("project repository snapshot changed before claim")

type ProjectWorkClaimOptions struct {
	MaxConcurrent        int
	ProjectLimits        map[string]int
	ProjectRepoDirs      map[string]string
	WorkspaceRepoDirs    map[string]string
	VerifyRepoSnapshot   bool
	VerifiedProjectRepos map[string]VerifiedProjectRepo
	// CheckedUnresolvedRoots records attempted discovery, not independence.
	CheckedUnresolvedRoots map[string]bool
	// Indexed by candidate common directory, then by unresolved peer path.
	DisjointRootsByRepo map[string]map[string]bool
	// CheckSnapshotFresh, when non-nil, is called inside the claim write
	// transaction after SQLite acquires the transaction lock and again before
	// committing to verify the caller's runtime snapshot generation did not
	// advance while waiting on SQLite. Callers must keep this callback
	// lock-free (e.g. an atomic snapshot pointer load) with no Store calls or
	// blocking I/O. Returning false aborts with ErrClaimRepoStateStale.
	CheckSnapshotFresh     func() bool
	ExpectedBindingVersion int64
	ReviewMaxRounds        int
	Profile                func(requestID, participant, workspace string, override *domain.RequestProfileOverride) ACPTurnProfile
}

// ClaimedProjectWork holds at most one claimed unit of work (an ACP turn, a
// revmux review, a queued acceptance check, or a read-only request research turn)
// for a single project slot.
type ClaimedProjectWork struct {
	Assignment      *ACPAssignment
	Review          *ClaimedReview
	AcceptanceCheck *ClaimedAcceptanceCheck
	RequestResearch *ClaimedRequestResearch
	TechOp          *ClaimedTechOp
	RepoDir         string
}

const (
	requestNoActiveExecutor = `NOT EXISTS (SELECT 1 FROM acp_assignments req_busy WHERE req_busy.request_id=r.id AND req_busy.phase IN ('setup','running'))
 AND NOT EXISTS (SELECT 1 FROM request_reviews req_rv WHERE req_rv.request_id=r.id AND req_rv.state='running')
 AND NOT EXISTS (SELECT 1 FROM request_acceptance_runs req_ac WHERE req_ac.request_id=r.id AND req_ac.state='running')
 AND NOT EXISTS (SELECT 1 FROM request_tech_ops req_to WHERE req_to.request_id=r.id AND req_to.status='running')
 AND NOT EXISTS (SELECT 1 FROM request_research_attempts req_rr JOIN background_operations req_bo ON req_bo.id=req_rr.operation_id WHERE req_rr.request_id=r.id AND req_rr.active=1 AND req_bo.state IN ('setup','running'))
 AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents req_ci WHERE req_ci.request_id=r.id AND req_ci.status IN ('submitted','prepared'))`

	// acpAssignmentNoActiveExecutor fences legacy/review_flow_v1 across the
	// entire request while allowing task_result_v1 independent cards to run
	// concurrently on isolated card_workspaces without colliding on one card.
	acpAssignmentNoActiveExecutor = `(
 (NOT (` + requestUsesTaskResultSQL + `) AND ` + requestNoActiveExecutor + `)
 OR
 (` + requestUsesTaskResultSQL + `
  AND NOT EXISTS (SELECT 1 FROM request_reviews req_rv WHERE req_rv.request_id=r.id AND req_rv.state='running')
  AND NOT EXISTS (SELECT 1 FROM request_research_attempts req_rr JOIN background_operations req_bo ON req_bo.id=req_rr.operation_id WHERE req_rr.request_id=r.id AND req_rr.active=1 AND req_bo.state IN ('setup','running'))
  AND NOT EXISTS (SELECT 1 FROM acp_assignments req_busy WHERE req_busy.request_id=r.id AND req_busy.participant=a.participant AND req_busy.phase IN ('setup','running'))
  AND (a.participant='coordinator' OR (
   NOT EXISTS (SELECT 1 FROM card_reviews cr_busy WHERE cr_busy.card_id=a.participant AND cr_busy.state='running')
   AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac_busy WHERE cac_busy.card_id=a.participant AND cac_busy.state='running')
   AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto_busy WHERE cto_busy.request_id=r.id AND cto_busy.card_id=a.participant AND cto_busy.status='running')
   AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents cci_busy WHERE cci_busy.request_id=r.id AND cci_busy.card_id=a.participant AND cci_busy.status IN ('submitted','prepared'))
  ))
 )
)`

	// cardUnitNoActiveExecutor fences per-card background work (card_reviews,
	// card_acceptance_runs, task_result_v1 tech_ops) strictly against the same
	// card_id and request-level reviews/research so independent cards never block each other.
	cardUnitNoActiveExecutorPrefix = `NOT EXISTS (SELECT 1 FROM request_reviews req_rv WHERE req_rv.request_id=r.id AND req_rv.state='running')
 AND NOT EXISTS (SELECT 1 FROM request_research_attempts req_rr JOIN background_operations req_bo ON req_bo.id=req_rr.operation_id WHERE req_rr.request_id=r.id AND req_rr.active=1 AND req_bo.state IN ('setup','running'))`

	// projectActiveSlotsCount is used by the legacy single-slot ClaimACPWithProfile
	// and ClaimReview wrappers (limit=1), where (projectActive + rootActive) < 1
	// is equivalent to projectActive == 0 AND rootActive == 0.
	projectActiveSlotsCount = `(
  (SELECT count(*) FROM acp_assignments busy
   JOIN acp_request_queue bq ON bq.request_id=busy.request_id
   JOIN work_requests r ON r.id=busy.request_id
   WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND busy.phase IN ('setup','running')
    AND ` + requestSupportedProtocolSQL + `)
  +
  (SELECT count(*) FROM request_reviews rbusy
   JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
   JOIN work_requests r ON r.id=rbusy.request_id
   WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND rbusy.state='running'
    AND ` + requestSupportedProtocolSQL + `)
  +
  (SELECT count(*) FROM card_reviews crbusy
   JOIN acp_request_queue bq ON bq.request_id=crbusy.request_id
   JOIN work_requests r ON r.id=crbusy.request_id
   WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND crbusy.state='running'
    AND ` + requestUsesTaskResultSQL + `)
  +
  (SELECT count(*) FROM request_acceptance_runs acbusy
   JOIN acp_request_queue bq ON bq.request_id=acbusy.request_id
   JOIN work_requests r ON r.id=acbusy.request_id
   WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND acbusy.state='running'
    AND ` + requestSupportedProtocolSQL + `)
  +
  (SELECT count(*) FROM card_acceptance_runs cacbusy
   JOIN acp_request_queue bq ON bq.request_id=cacbusy.request_id
   JOIN work_requests r ON r.id=cacbusy.request_id
   WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND cacbusy.state='running'
    AND ` + requestUsesTaskResultSQL + `)
  +
  (SELECT count(*) FROM request_tech_ops tobusy
   JOIN acp_request_queue bq ON bq.request_id=tobusy.request_id
   JOIN work_requests r ON r.id=tobusy.request_id
   WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND tobusy.status='running'
    AND ` + requestSupportedProtocolSQL + `)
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
// active) and the distinct candidate workspaces of ready pending revmux reviews,
// queued acceptance checks, queued request research, and eligible ACP assignments, plus active root_path
// entries for any extraProjectIDs/stricter neighbors and distinct unpinned
// open/active queue and active background-operation workspaces of other
// projects so callers can refresh missing live Git repository identities before
// claiming shared-repository capacity without overwriting current project roots
// or persisted workspace pins.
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
	openWorkspaces, err = listProjectOpenWorkspacesTx(ctx, tx, projectID, s.acpNow().UnixMilli())
	if err != nil {
		return "", nil, nil, nil, err
	}
	if len(openWorkspaces) == 0 {
		return projectRoot, openWorkspaces, nil, nil, tx.Commit()
	}
	bindingLimits, err := loadProjectBindingLimitsTx(ctx, tx)
	if err != nil {
		return "", nil, nil, nil, err
	}
	limit := normalizeConcurrencyLimit(opts.MaxConcurrent)
	if bl := bindingLimits[projectID]; bl > 0 && bl < limit {
		limit = bl
	}
	wantExtra := make(map[string]bool, len(extraProjectIDs))
	for _, id := range extraProjectIDs {
		if id != "" && id != projectID {
			wantExtra[id] = true
		}
	}
	if len(wantExtra) > 0 || limit > 1 {
		extraRoots, err = listExtraProjectRootsTx(ctx, tx, projectID, limit, wantExtra, opts.ProjectLimits, bindingLimits)
		if err != nil {
			return "", nil, nil, nil, err
		}
	}
	extraWorkspaces, err = listUnpinnedOtherProjectWorkspacesTx(ctx, tx, projectID, limit, wantExtra, opts.ProjectLimits, bindingLimits)
	if err != nil {
		return "", nil, nil, nil, err
	}
	return projectRoot, openWorkspaces, extraRoots, extraWorkspaces, tx.Commit()
}

func effectiveProjectLimit(projectID string, projectLimits, bindingLimits map[string]int) int {
	limit := normalizeConcurrencyLimit(projectLimits[projectID])
	if bl := bindingLimits[projectID]; bl > 0 && bl < limit {
		limit = bl
	}
	return limit
}

func loadProjectBindingLimitsTx(ctx context.Context, tx *sql.Tx) (map[string]int, error) {
	ok, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !ok {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT project_id, max_concurrent_requests FROM project_acp_bindings")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	limits := make(map[string]int)
	for rows.Next() {
		var pid string
		var maxConc int
		if err := rows.Scan(&pid, &maxConc); err != nil {
			return nil, err
		}
		if pid != "" && maxConc > 0 {
			limits[pid] = maxConc
		}
	}
	return limits, rows.Err()
}

func listExtraProjectRootsTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	limit int,
	wantExtra map[string]bool,
	projectLimits map[string]int,
	bindingLimits map[string]int,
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
		if wantExtra[id] || (limit > 1 && effectiveProjectLimit(id, projectLimits, bindingLimits) < limit) {
			extraRoots[id] = root
		}
	}
	return extraRoots, rows.Err()
}

// Discovery and capacity must agree on which peer requests can still run
// on a former project root, even when a workspace is not pinned yet.
const openPeerRequestsSQL = `
 FROM acp_request_queue oq
 JOIN work_requests r ON r.id=oq.request_id
 JOIN projects op ON op.id=oq.project_id
 LEFT JOIN request_workspaces rw ON rw.request_id=oq.request_id
 WHERE op.archived=0 AND op.id!=?
  AND json_extract(r.record,'$.state') IN ('todo','in_progress')
  AND ` + requestSupportedProtocolSQL + `
  AND NOT ` + legacyFrozenMergeTrainTodoSQL

func listUnpinnedOtherProjectWorkspacesTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	limit int,
	wantExtra map[string]bool,
	projectLimits map[string]int,
	bindingLimits map[string]int,
) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT project_id, workspace, MAX(is_active) AS is_active FROM (
 SELECT bq.project_id AS project_id, bq.workspace AS workspace, 1 AS is_active
 FROM acp_assignments busy
 JOIN acp_request_queue bq ON bq.request_id=busy.request_id
 JOIN work_requests r ON r.id=busy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=busy.request_id
 WHERE bq.project_id!=? AND busy.phase IN ('setup','running')
  AND `+requestSupportedProtocolSQL+`
  AND COALESCE(rw.repo_common_dir, '') = ''
 UNION ALL
 SELECT bq.project_id AS project_id, bq.workspace AS workspace, 1 AS is_active
 FROM request_reviews rbusy
 JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
 JOIN work_requests r ON r.id=rbusy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=rbusy.request_id
 WHERE bq.project_id!=? AND rbusy.state='running'
  AND `+requestSupportedProtocolSQL+`
  AND COALESCE(rw.repo_common_dir, '') = ''
 UNION ALL
 SELECT bq.project_id AS project_id, bq.workspace AS workspace, 1 AS is_active
 FROM request_acceptance_runs acbusy
 JOIN acp_request_queue bq ON bq.request_id=acbusy.request_id
 JOIN work_requests r ON r.id=acbusy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=acbusy.request_id
 WHERE bq.project_id!=? AND acbusy.state='running'
  AND `+requestSupportedProtocolSQL+`
  AND COALESCE(rw.repo_common_dir, '') = ''
 UNION ALL
 SELECT bq.project_id AS project_id, bq.workspace AS workspace, 1 AS is_active
 FROM card_reviews crbusy
 JOIN acp_request_queue bq ON bq.request_id=crbusy.request_id
 JOIN work_requests r ON r.id=crbusy.request_id
 LEFT JOIN card_workspaces cw ON cw.card_id=crbusy.card_id
 LEFT JOIN request_workspaces rw ON rw.request_id=crbusy.request_id
 WHERE bq.project_id!=? AND crbusy.state='running'
  AND `+requestUsesTaskResultSQL+`
  AND COALESCE(cw.repo_common_dir, rw.repo_common_dir, '') = ''
 UNION ALL
 SELECT bq.project_id AS project_id, bq.workspace AS workspace, 1 AS is_active
 FROM card_acceptance_runs cacbusy
 JOIN acp_request_queue bq ON bq.request_id=cacbusy.request_id
 JOIN work_requests r ON r.id=cacbusy.request_id
 LEFT JOIN card_workspaces cw ON cw.card_id=cacbusy.card_id
 LEFT JOIN request_workspaces rw ON rw.request_id=cacbusy.request_id
 WHERE bq.project_id!=? AND cacbusy.state='running'
  AND `+requestUsesTaskResultSQL+`
  AND COALESCE(cw.repo_common_dir, rw.repo_common_dir, '') = ''
 UNION ALL
 SELECT obusy.project_id AS project_id, obusy.workspace AS workspace, 1 AS is_active
 FROM background_operations obusy
 WHERE obusy.project_id!=? AND obusy.state IN ('setup','running')
 UNION ALL
 SELECT oq.project_id AS project_id, oq.workspace AS workspace, 0 AS is_active`+openPeerRequestsSQL+`
  AND COALESCE(rw.repo_common_dir, '') = ''
)
GROUP BY project_id, workspace`,
		projectID, projectID, projectID, projectID, projectID, projectID, projectID)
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
		if isActive == 1 || wantExtra[otherID] || (limit > 1 && effectiveProjectLimit(otherID, projectLimits, bindingLimits) < limit) {
			seen[ws] = true
			workspaces = append(workspaces, ws)
		}
	}
	return workspaces, rows.Err()
}

// ClaimProjectWork atomically selects and claims the next fair ready unit of
// work (a pending request or per-card revmux review, a queued request or
// per-card acceptance check, a queued request research attempt, or an eligible
// ACP assignment) for projectID while enforcing the project concurrency limit,
// the strictest active limit per pinned repository root, strict single-executor
// exclusivity per request under legacy/review_flow_v1, and isolated per-card
// concurrency (with single-executor exclusivity per card) under task_result_v1.
func (s *Store) ClaimProjectWork(ctx context.Context, projectID string, opts ProjectWorkClaimOptions) (*ClaimedProjectWork, error) {
	limit := normalizeConcurrencyLimit(opts.MaxConcurrent)
	maxRounds := normalizeReviewMaxRounds(opts.ReviewMaxRounds)
	for {
		work, retryNext, err := s.claimProjectWorkOnce(ctx, projectID, limit, opts, maxRounds)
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
	participant              string
	workspace                string
	pinnedRepoDir            string
	session                  string
	profileKey               string
	protocolVersion          string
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
  (SELECT count(*) FROM acp_assignments busy
   JOIN acp_request_queue bq ON bq.request_id=busy.request_id
   JOIN work_requests r ON r.id=busy.request_id
   WHERE bq.project_id=? AND busy.phase IN ('setup','running')
    AND `+requestSupportedProtocolSQL+`)
  +
  (SELECT count(*) FROM request_reviews rbusy
   JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
   JOIN work_requests r ON r.id=rbusy.request_id
   WHERE bq.project_id=? AND rbusy.state='running'
    AND `+requestSupportedProtocolSQL+`)
  +
  (SELECT count(*) FROM card_reviews crbusy
   JOIN acp_request_queue bq ON bq.request_id=crbusy.request_id
   JOIN work_requests r ON r.id=crbusy.request_id
   WHERE bq.project_id=? AND crbusy.state='running'
    AND `+requestUsesTaskResultSQL+`)
  +
  (SELECT count(*) FROM request_acceptance_runs acbusy
   JOIN acp_request_queue bq ON bq.request_id=acbusy.request_id
   JOIN work_requests r ON r.id=acbusy.request_id
   WHERE bq.project_id=? AND acbusy.state='running'
    AND `+requestSupportedProtocolSQL+`)
  +
  (SELECT count(*) FROM card_acceptance_runs cacbusy
   JOIN acp_request_queue bq ON bq.request_id=cacbusy.request_id
   JOIN work_requests r ON r.id=cacbusy.request_id
   WHERE bq.project_id=? AND cacbusy.state='running'
    AND `+requestUsesTaskResultSQL+`)
  +
  (SELECT count(*) FROM request_tech_ops tobusy
   JOIN acp_request_queue bq ON bq.request_id=tobusy.request_id
   JOIN work_requests r ON r.id=tobusy.request_id
   WHERE bq.project_id=? AND tobusy.status='running'
    AND `+requestSupportedProtocolSQL+`)
  +
  (SELECT count(*) FROM background_operations obusy
   WHERE obusy.project_id=? AND obusy.state IN ('setup','running'))`, projectID, projectID, projectID, projectID, projectID, projectID, projectID).Scan(&active)
	return active, err
}

type projectRepoRow struct {
	id       string
	rootPath string
	archived bool
}

type repoGroupIndex struct {
	projects     []projectRepoRow
	projectRoot  map[string]string
	archived     map[string]bool
	wsToRepo     map[string]string
	projToRepo   map[string]string
	bindingLimit map[string]int
	unresolved   map[string]bool
	disjoint     map[string]map[string]bool
}

func loadRepoGroupIndexTx(ctx context.Context, tx *sql.Tx, opts ProjectWorkClaimOptions) (repoGroupIndex, error) {
	idx := repoGroupIndex{
		projectRoot:  make(map[string]string),
		archived:     make(map[string]bool),
		wsToRepo:     make(map[string]string, len(opts.WorkspaceRepoDirs)),
		projToRepo:   make(map[string]string, len(opts.ProjectRepoDirs)+len(opts.VerifiedProjectRepos)),
		bindingLimit: make(map[string]int),
		unresolved:   opts.CheckedUnresolvedRoots, disjoint: opts.DisjointRootsByRepo,
	}
	for ws, repo := range opts.WorkspaceRepoDirs {
		if ws != "" && repo != "" {
			idx.wsToRepo[ws] = repo
		}
	}
	if !opts.VerifyRepoSnapshot {
		for pid, repo := range opts.ProjectRepoDirs {
			if pid != "" && repo != "" {
				idx.projToRepo[pid] = repo
			}
		}
	}
	if err := loadProjectsForRepoIndexTx(ctx, tx, &idx, opts); err != nil {
		return repoGroupIndex{}, err
	}
	if err := loadBindingsForRepoIndexTx(ctx, tx, &idx, opts.VerifyRepoSnapshot); err != nil {
		return repoGroupIndex{}, err
	}
	for _, p := range idx.projects {
		if idx.projToRepo[p.id] == "" && p.rootPath != "" && idx.wsToRepo[p.rootPath] != "" {
			idx.projToRepo[p.id] = idx.wsToRepo[p.rootPath]
		}
		if !opts.VerifyRepoSnapshot && p.rootPath != "" && idx.wsToRepo[p.rootPath] == "" && idx.projToRepo[p.id] != "" {
			idx.wsToRepo[p.rootPath] = idx.projToRepo[p.id]
		}
	}
	return idx, nil
}

func loadProjectsForRepoIndexTx(ctx context.Context, tx *sql.Tx, idx *repoGroupIndex, opts ProjectWorkClaimOptions) error {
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
		if opts.VerifyRepoSnapshot {
			if v, ok := opts.VerifiedProjectRepos[p.id]; ok && v.RootPath != "" && v.RootPath == p.rootPath && v.CommonDir != "" {
				idx.projToRepo[p.id] = v.CommonDir
				if idx.wsToRepo[p.rootPath] == "" {
					idx.wsToRepo[p.rootPath] = v.CommonDir
				}
			}
			continue
		}
		if repo := idx.projToRepo[p.id]; repo != "" && p.rootPath != "" && idx.wsToRepo[p.rootPath] == "" {
			idx.wsToRepo[p.rootPath] = repo
		}
	}
	return rows.Err()
}

func loadBindingsForRepoIndexTx(ctx context.Context, tx *sql.Tx, idx *repoGroupIndex, verifySnapshot bool) error {
	ok, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !ok {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT project_id, canonical_root, repo_common_dir, max_concurrent_requests FROM project_acp_bindings WHERE repo_common_dir != ''")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid, canonRoot, commonDir string
		var maxConc int
		if err := rows.Scan(&pid, &canonRoot, &commonDir, &maxConc); err != nil {
			return err
		}
		if maxConc > 0 {
			idx.bindingLimit[pid] = maxConc
		}
		if verifySnapshot {
			// In verified-snapshot mode, never let an archived or foreign
			// project's binding populate idx.wsToRepo or idx.projToRepo; only
			// live-verified paths from this claim pass (and durable request /
			// research attempt pins) satisfy path verification.
			continue
		}
		if idx.projToRepo[pid] == "" && canonRoot != "" && idx.projectRoot[pid] == canonRoot {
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

// When discovery failed, include a peer in the capacity calculation unless
// the specific candidate repository ruled it out. A durable pin still takes
// precedence over the current identity of a moved checkout.
func (idx repoGroupIndex) workMatchesCandidateRepo(workRepoDir, workWorkspace, candRepoDir, candWorkspace string) bool {
	if candRepoDir != "" && workRepoDir != "" {
		return workRepoDir == candRepoDir
	}
	if workWorkspace == candWorkspace {
		return true
	}
	return workRepoDir == "" && idx.unresolved[workWorkspace] && !idx.disjoint[candRepoDir][workWorkspace]
}

func projectMatchesCandidateRepo(idx repoGroupIndex, p projectRepoRow, candRepoDir, candWorkspace string) bool {
	if candRepoDir != "" && (idx.projToRepo[p.id] == candRepoDir || idx.wsToRepo[p.rootPath] == candRepoDir) {
		return true
	}
	return idx.workMatchesCandidateRepo(idx.resolvedRepoForWorkspace(p.id, p.rootPath), p.rootPath, candRepoDir, candWorkspace)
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
 JOIN work_requests r ON r.id=busy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=busy.request_id
 WHERE busy.phase IN ('setup','running')
  AND `+requestSupportedProtocolSQL+`
UNION ALL
SELECT rbusy.claim, bq.project_id, bq.workspace, COALESCE(rw.repo_common_dir, '')
 FROM request_reviews rbusy
 JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
 JOIN work_requests r ON r.id=rbusy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=rbusy.request_id
 WHERE rbusy.state='running'
  AND `+requestSupportedProtocolSQL+`
UNION ALL
SELECT acbusy.claim, bq.project_id, bq.workspace, COALESCE(rw.repo_common_dir, '')
 FROM request_acceptance_runs acbusy
 JOIN acp_request_queue bq ON bq.request_id=acbusy.request_id
 JOIN work_requests r ON r.id=acbusy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=acbusy.request_id
 WHERE acbusy.state='running'
  AND `+requestSupportedProtocolSQL+`
UNION ALL
SELECT tobusy.claim, bq.project_id, bq.workspace, COALESCE(rw.repo_common_dir, '')
 FROM request_tech_ops tobusy
 JOIN acp_request_queue bq ON bq.request_id=tobusy.request_id
 JOIN work_requests r ON r.id=tobusy.request_id
 LEFT JOIN request_workspaces rw ON rw.request_id=tobusy.request_id
 WHERE tobusy.status='running'
  AND `+requestSupportedProtocolSQL+`
UNION ALL
SELECT crbusy.claim, bq.project_id, bq.workspace, COALESCE(cw.repo_common_dir, rw.repo_common_dir, '')
 FROM card_reviews crbusy
 JOIN acp_request_queue bq ON bq.request_id=crbusy.request_id
 JOIN work_requests r ON r.id=crbusy.request_id
 LEFT JOIN card_workspaces cw ON cw.card_id=crbusy.card_id
 LEFT JOIN request_workspaces rw ON rw.request_id=crbusy.request_id
 WHERE crbusy.state='running'
  AND `+requestUsesTaskResultSQL+`
UNION ALL
SELECT cacbusy.claim, bq.project_id, bq.workspace, COALESCE(cw.repo_common_dir, rw.repo_common_dir, '')
 FROM card_acceptance_runs cacbusy
 JOIN acp_request_queue bq ON bq.request_id=cacbusy.request_id
 JOIN work_requests r ON r.id=cacbusy.request_id
 LEFT JOIN card_workspaces cw ON cw.card_id=cacbusy.card_id
 LEFT JOIN request_workspaces rw ON rw.request_id=cacbusy.request_id
 WHERE cacbusy.state='running'
  AND `+requestUsesTaskResultSQL+`
UNION ALL
SELECT obusy.claim, obusy.project_id, obusy.workspace, ''
 FROM background_operations obusy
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
	idx repoGroupIndex,
) ([]openRepoWork, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT
 oq.project_id AS project_id, oq.workspace AS workspace,
 COALESCE(rw.repo_common_dir, '') AS pinned_repo_dir`+openPeerRequestsSQL, projectID)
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

func listProjectOpenWorkspacesTx(ctx context.Context, tx *sql.Tx, projectID string, nowMS int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT workspace FROM (
 SELECT q.workspace AS workspace
 FROM request_reviews rv
 JOIN work_requests r ON r.id=rv.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestSupportedProtocolSQL+`
  AND rv.state='pending'
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
  AND `+requestNoActiveExecutor+`
 UNION
 SELECT q.workspace AS workspace
 FROM request_acceptance_runs ac
 JOIN work_requests r ON r.id=ac.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestSupportedProtocolSQL+`
  AND ac.state='queued' AND ac.superseded_by=''
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
  AND `+requestNoActiveExecutor+`
 UNION
 SELECT q.workspace AS workspace
 FROM card_reviews cr
 JOIN work_requests r ON r.id=cr.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestUsesTaskResultSQL+`
  AND cr.state='pending'
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.participant IN (cr.card_id,'coordinator') AND blocked.phase='blocked')
  AND `+cardUnitNoActiveExecutorPrefix+`
  AND NOT EXISTS (SELECT 1 FROM acp_assignments busy WHERE busy.request_id=r.id AND busy.participant=cr.card_id AND busy.phase IN ('setup','running'))
  AND NOT EXISTS (SELECT 1 FROM card_reviews cr_busy WHERE cr_busy.card_id=cr.card_id AND cr_busy.state='running')
  AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac_busy WHERE cac_busy.card_id=cr.card_id AND cac_busy.state='running')
  AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto_busy WHERE cto_busy.request_id=r.id AND cto_busy.card_id=cr.card_id AND cto_busy.status='running')
  AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents cci_busy WHERE cci_busy.request_id=r.id AND cci_busy.card_id=cr.card_id AND cci_busy.status IN ('submitted','prepared'))
 UNION
 SELECT q.workspace AS workspace
 FROM card_acceptance_runs cac
 JOIN work_requests r ON r.id=cac.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestUsesTaskResultSQL+`
  AND cac.state='queued' AND cac.superseded_by=''
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.participant IN (cac.card_id,'coordinator') AND blocked.phase='blocked')
  AND `+cardUnitNoActiveExecutorPrefix+`
  AND NOT EXISTS (SELECT 1 FROM acp_assignments busy WHERE busy.request_id=r.id AND busy.participant=cac.card_id AND busy.phase IN ('setup','running'))
  AND NOT EXISTS (SELECT 1 FROM card_reviews cr_busy WHERE cr_busy.card_id=cac.card_id AND cr_busy.state='running')
  AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac_busy WHERE cac_busy.card_id=cac.card_id AND cac_busy.state='running')
  AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto_busy WHERE cto_busy.request_id=r.id AND cto_busy.card_id=cac.card_id AND cto_busy.status='running')
  AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents cci_busy WHERE cci_busy.request_id=r.id AND cci_busy.card_id=cac.card_id AND cci_busy.status IN ('submitted','prepared'))
 UNION
 SELECT q.workspace AS workspace
 FROM request_tech_ops to_q
 JOIN work_requests r ON r.id=to_q.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestSupportedProtocolSQL+`
  AND to_q.status='queued'
  AND (
   (NOT (`+requestUsesTaskResultSQL+`)
    AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
    AND `+requestNoActiveExecutor+`)
   OR
   (`+requestUsesTaskResultSQL+`
    AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.participant IN (to_q.card_id,'coordinator') AND blocked.phase='blocked')
    AND `+cardUnitNoActiveExecutorPrefix+`
    AND NOT EXISTS (SELECT 1 FROM acp_assignments busy WHERE busy.request_id=r.id AND busy.participant=to_q.card_id AND busy.phase IN ('setup','running'))
    AND NOT EXISTS (SELECT 1 FROM card_reviews cr_busy WHERE cr_busy.card_id=to_q.card_id AND cr_busy.state='running')
    AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac_busy WHERE cac_busy.card_id=to_q.card_id AND cac_busy.state='running')
    AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto_busy WHERE cto_busy.request_id=r.id AND cto_busy.card_id=to_q.card_id AND cto_busy.status='running')
    AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents cci_busy WHERE cci_busy.request_id=r.id AND cci_busy.card_id=to_q.card_id AND cci_busy.status IN ('submitted','prepared')))
  )
 UNION
 SELECT bo.workspace AS workspace
 FROM background_operations bo
 JOIN request_research_attempts ra ON ra.operation_id=bo.id
 JOIN work_requests r ON r.id=ra.request_id
 JOIN projects p ON p.id=r.project_id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state') IN ('todo','in_progress')
  AND `+requestSupportedProtocolSQL+`
  AND NOT `+legacyFrozenMergeTrainTodoSQL+`
  AND bo.kind='request_research' AND bo.state='queued' AND ra.active=1
  AND coalesce(json_extract(r.record,'$.plan_approval.required'),0)=1
  AND coalesce(json_extract(r.record,'$.plan_approval.status'),'')='pending_proposal'
  AND `+requestNoActiveExecutor+`
 UNION
 SELECT q.workspace AS workspace
 `+eligibleACP+`
  AND a.phase='idle'
  AND (a.setup_retry_after_ms IS NULL OR a.setup_retry_after_ms <= ?)
  AND `+acpAssignmentNoActiveExecutor+`
)`, projectID, projectID, projectID, projectID, projectID, projectID, projectID, nowMS)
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
		if !idx.workMatchesCandidateRepo(slot.repoDir, slot.workspace, candRepoDir, candWorkspace) {
			continue
		}
		active++
		if slot.projectID != projectID && !idx.archived[slot.projectID] {
			if otherLimit := effectiveProjectLimit(slot.projectID, projectLimits, idx.bindingLimit); otherLimit < wsLimit {
				wsLimit = otherLimit
			}
		}
	}
	for _, p := range idx.projects {
		if p.archived || p.id == projectID {
			continue
		}
		if projectMatchesCandidateRepo(idx, p, candRepoDir, candWorkspace) {
			if otherLimit := effectiveProjectLimit(p.id, projectLimits, idx.bindingLimit); otherLimit < wsLimit {
				wsLimit = otherLimit
			}
		}
	}
	for _, item := range openOther {
		if idx.workMatchesCandidateRepo(item.repoDir, item.workspace, candRepoDir, candWorkspace) {
			if otherLimit := effectiveProjectLimit(item.projectID, projectLimits, idx.bindingLimit); otherLimit < wsLimit {
				wsLimit = otherLimit
			}
		}
	}
	return active, wsLimit
}

func isRepoSnapshotStaleForClaim(
	projectID string,
	limit int,
	candidates []workCandidate,
	idx repoGroupIndex,
	activeSlots []activeRepoSlot,
	openOther []openRepoWork,
	opts ProjectWorkClaimOptions,
) bool {
	if !opts.VerifyRepoSnapshot {
		return false
	}
	if hasUnverifiedCandidateOrActiveSlot(projectID, candidates, idx, activeSlots, opts.CheckedUnresolvedRoots) {
		return true
	}
	if limit <= 1 {
		return false
	}
	return hasUnverifiedStricterNeighbor(projectID, limit, idx, openOther, opts)
}

func hasUnverifiedCandidateOrActiveSlot(
	projectID string,
	candidates []workCandidate,
	idx repoGroupIndex,
	activeSlots []activeRepoSlot,
	checked map[string]bool,
) bool {
	for _, cand := range candidates {
		if cand.pinnedRepoDir != "" || cand.workspace == "" {
			continue
		}
		if idx.resolvedRepoForWorkspace(projectID, cand.workspace) == "" && !checked[cand.workspace] {
			return true
		}
	}
	for _, slot := range activeSlots {
		if slot.projectID == projectID || slot.repoDir != "" || slot.workspace == "" {
			continue
		}
		if !checked[slot.workspace] {
			return true
		}
	}
	return false
}

func hasUnverifiedStricterNeighbor(
	projectID string,
	limit int,
	idx repoGroupIndex,
	openOther []openRepoWork,
	opts ProjectWorkClaimOptions,
) bool {
	for _, p := range idx.projects {
		if p.archived || p.id == projectID || p.rootPath == "" {
			continue
		}
		if effectiveProjectLimit(p.id, opts.ProjectLimits, idx.bindingLimit) >= limit {
			continue
		}
		if idx.projToRepo[p.id] == "" && idx.wsToRepo[p.rootPath] == "" && !opts.CheckedUnresolvedRoots[p.rootPath] {
			return true
		}
	}
	for _, item := range openOther {
		if item.repoDir != "" || item.workspace == "" {
			continue
		}
		if effectiveProjectLimit(item.projectID, opts.ProjectLimits, idx.bindingLimit) >= limit {
			continue
		}
		if !opts.CheckedUnresolvedRoots[item.workspace] {
			return true
		}
	}
	return false
}

func listProjectCandidatesTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	nowMS int64,
) ([]workCandidate, error) {
	if mismatch, err := bindingRootMismatchTx(ctx, tx, projectID); err != nil || mismatch {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `WITH candidates AS (
 SELECT 'review' AS kind,
  r.id AS request_id,
  rv.id AS review_id,
  '' AS participant,
  q.workspace AS workspace,
  COALESCE((SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  '' AS session,
  '' AS profile_key,
  coalesce(json_extract(r.record,'$.protocol_version'),'') AS protocol_version,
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
  AND `+requestSupportedProtocolSQL+`
  AND rv.state='pending'
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
  AND `+requestNoActiveExecutor+`
 UNION ALL
 SELECT 'acceptance_check' AS kind,
  r.id AS request_id,
  ac.id AS review_id,
  '' AS participant,
  q.workspace AS workspace,
  COALESCE((SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  '' AS session,
  '' AS profile_key,
  coalesce(json_extract(r.record,'$.protocol_version'),'') AS protocol_version,
  0 AS setup_missing_model_retries,
  q.last_turn AS last_turn,
  q.served AS served,
  r.rowid AS req_rowid,
  1 AS is_coord,
  1 AS directed,
  ac.rowid AS tie_order
 FROM request_acceptance_runs ac
 JOIN work_requests r ON r.id=ac.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestSupportedProtocolSQL+`
  AND ac.state='queued' AND ac.superseded_by=''
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
  AND `+requestNoActiveExecutor+`
 UNION ALL
 SELECT 'card_review' AS kind,
  r.id AS request_id,
  cr.id AS review_id,
  cr.card_id AS participant,
  q.workspace AS workspace,
  COALESCE((SELECT cw.repo_common_dir FROM card_workspaces cw WHERE cw.card_id=cr.card_id), (SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  '' AS session,
  '' AS profile_key,
  coalesce(json_extract(r.record,'$.protocol_version'),'') AS protocol_version,
  0 AS setup_missing_model_retries,
  q.last_turn AS last_turn,
  q.served AS served,
  r.rowid AS req_rowid,
  1 AS is_coord,
  1 AS directed,
  cr.round AS tie_order
 FROM card_reviews cr
 JOIN work_requests r ON r.id=cr.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestUsesTaskResultSQL+`
  AND cr.state='pending'
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.participant IN (cr.card_id,'coordinator') AND blocked.phase='blocked')
  AND `+cardUnitNoActiveExecutorPrefix+`
  AND NOT EXISTS (SELECT 1 FROM acp_assignments busy WHERE busy.request_id=r.id AND busy.participant=cr.card_id AND busy.phase IN ('setup','running'))
  AND NOT EXISTS (SELECT 1 FROM card_reviews cr_busy WHERE cr_busy.card_id=cr.card_id AND cr_busy.state='running')
  AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac_busy WHERE cac_busy.card_id=cr.card_id AND cac_busy.state='running')
  AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto_busy WHERE cto_busy.request_id=r.id AND cto_busy.card_id=cr.card_id AND cto_busy.status='running')
  AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents cci_busy WHERE cci_busy.request_id=r.id AND cci_busy.card_id=cr.card_id AND cci_busy.status IN ('submitted','prepared'))
 UNION ALL
 SELECT 'card_acceptance_check' AS kind,
  r.id AS request_id,
  cac.id AS review_id,
  cac.card_id AS participant,
  q.workspace AS workspace,
  COALESCE((SELECT cw.repo_common_dir FROM card_workspaces cw WHERE cw.card_id=cac.card_id), (SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  '' AS session,
  '' AS profile_key,
  coalesce(json_extract(r.record,'$.protocol_version'),'') AS protocol_version,
  0 AS setup_missing_model_retries,
  q.last_turn AS last_turn,
  q.served AS served,
  r.rowid AS req_rowid,
  1 AS is_coord,
  1 AS directed,
  cac.rowid AS tie_order
 FROM card_acceptance_runs cac
 JOIN work_requests r ON r.id=cac.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestUsesTaskResultSQL+`
  AND cac.state='queued' AND cac.superseded_by=''
  AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.participant IN (cac.card_id,'coordinator') AND blocked.phase='blocked')
  AND `+cardUnitNoActiveExecutorPrefix+`
  AND NOT EXISTS (SELECT 1 FROM acp_assignments busy WHERE busy.request_id=r.id AND busy.participant=cac.card_id AND busy.phase IN ('setup','running'))
  AND NOT EXISTS (SELECT 1 FROM card_reviews cr_busy WHERE cr_busy.card_id=cac.card_id AND cr_busy.state='running')
  AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac_busy WHERE cac_busy.card_id=cac.card_id AND cac_busy.state='running')
  AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto_busy WHERE cto_busy.request_id=r.id AND cto_busy.card_id=cac.card_id AND cto_busy.status='running')
  AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents cci_busy WHERE cci_busy.request_id=r.id AND cci_busy.card_id=cac.card_id AND cci_busy.status IN ('submitted','prepared'))
 UNION ALL
 SELECT 'tech_op' AS kind,
  r.id AS request_id,
  to_q.id AS review_id,
  to_q.card_id AS participant,
  q.workspace AS workspace,
  COALESCE((SELECT cw.repo_common_dir FROM card_workspaces cw WHERE cw.card_id=to_q.card_id), (SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  '' AS session,
  '' AS profile_key,
  coalesce(json_extract(r.record,'$.protocol_version'),'') AS protocol_version,
  0 AS setup_missing_model_retries,
  q.last_turn AS last_turn,
  q.served AS served,
  r.rowid AS req_rowid,
  1 AS is_coord,
  1 AS directed,
  to_q.rowid AS tie_order
 FROM request_tech_ops to_q
 JOIN work_requests r ON r.id=to_q.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state')='in_progress'
  AND `+requestSupportedProtocolSQL+`
  AND to_q.status='queued'
  AND (
   (NOT (`+requestUsesTaskResultSQL+`)
    AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
    AND `+requestNoActiveExecutor+`)
   OR
   (`+requestUsesTaskResultSQL+`
    AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.participant IN (to_q.card_id,'coordinator') AND blocked.phase='blocked')
    AND `+cardUnitNoActiveExecutorPrefix+`
    AND NOT EXISTS (SELECT 1 FROM acp_assignments busy WHERE busy.request_id=r.id AND busy.participant=to_q.card_id AND busy.phase IN ('setup','running'))
    AND NOT EXISTS (SELECT 1 FROM card_reviews cr_busy WHERE cr_busy.card_id=to_q.card_id AND cr_busy.state='running')
    AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac_busy WHERE cac_busy.card_id=to_q.card_id AND cac_busy.state='running')
    AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto_busy WHERE cto_busy.request_id=r.id AND cto_busy.card_id=to_q.card_id AND cto_busy.status='running')
    AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents cci_busy WHERE cci_busy.request_id=r.id AND cci_busy.card_id=to_q.card_id AND cci_busy.status IN ('submitted','prepared')))
  )
 UNION ALL
 SELECT 'request_research' AS kind,
  r.id AS request_id,
  bo.id AS review_id,
  '' AS participant,
  bo.workspace AS workspace,
  COALESCE((SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  '' AS session,
  '' AS profile_key,
  coalesce(json_extract(r.record,'$.protocol_version'),'') AS protocol_version,
  0 AS setup_missing_model_retries,
  coalesce(q.last_turn, bo.queue_turn) AS last_turn,
  coalesce(q.served, 0) AS served,
  r.rowid AS req_rowid,
  1 AS is_coord,
  1 AS directed,
  bo.rowid AS tie_order
 FROM background_operations bo
 JOIN request_research_attempts ra ON ra.operation_id=bo.id
 JOIN work_requests r ON r.id=ra.request_id
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
  AND json_extract(r.record,'$.state') IN ('todo','in_progress')
  AND `+requestSupportedProtocolSQL+`
  AND NOT `+legacyFrozenMergeTrainTodoSQL+`
  AND bo.kind='request_research' AND bo.state='queued' AND ra.active=1
  AND coalesce(json_extract(r.record,'$.plan_approval.required'),0)=1
  AND coalesce(json_extract(r.record,'$.plan_approval.status'),'')='pending_proposal'
  AND `+requestNoActiveExecutor+`
 UNION ALL
 SELECT 'acp' AS kind,
  r.id AS request_id,
  '' AS review_id,
  a.participant AS participant,
  q.workspace AS workspace,
  COALESCE((SELECT cw.repo_common_dir FROM card_workspaces cw WHERE cw.card_id=a.participant), (SELECT rw.repo_common_dir FROM request_workspaces rw WHERE rw.request_id=r.id), '') AS pinned_repo_dir,
  a.session AS session,
  a.profile_key AS profile_key,
  coalesce(json_extract(r.record,'$.protocol_version'),'') AS protocol_version,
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
  AND `+acpAssignmentNoActiveExecutor+`
)
SELECT kind, request_id, review_id, participant, workspace, pinned_repo_dir, session, profile_key, protocol_version, setup_missing_model_retries
FROM candidates
ORDER BY last_turn, served, req_rowid, is_coord DESC, directed DESC, tie_order`,
		projectID,
		projectID,
		projectID,
		projectID,
		projectID,
		projectID,
		projectID, nowMS)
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
			&c.participant,
			&c.workspace,
			&c.pinnedRepoDir,
			&c.session,
			&c.profileKey,
			&c.protocolVersion,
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

func (s *Store) commitAcceptanceCheckClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cand workCandidate,
	candRepoDir string,
	now time.Time,
) (*ClaimedProjectWork, bool, error) {
	acCand, err := loadQueuedAcceptanceCheckByIDTx(ctx, tx, cand.reviewID)
	if err != nil || acCand == nil {
		return nil, false, err
	}
	claimed, staleStopped, err := claimAcceptanceCheckCandidateTx(ctx, tx, s.CallbackClients(), projectID, acCand, now.UTC().Format("2006-01-02T15:04:05.999999999Z"))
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
	return &ClaimedProjectWork{AcceptanceCheck: claimed, RepoDir: candRepoDir}, false, nil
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

func (s *Store) commitACPAssignmentClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cand workCandidate,
	candRepoDir string,
	now time.Time,
	profile func(requestID, participant, workspace string, override *domain.RequestProfileOverride) ACPTurnProfile,
) (*ClaimedProjectWork, error) {
	a := ACPAssignment{
		ProjectID:                projectID,
		RequestID:                cand.reqID,
		Participant:              cand.participant,
		Workspace:                cand.workspace,
		Claim:                    uuid.NewV4().String(),
		Session:                  cand.session,
		ProfileKey:               cand.profileKey,
		ProtocolVersion:          cand.protocolVersion,
		SetupMissingModelRetries: cand.setupMissingModelRetries,
		ClaimedAt:                now,
	}
	if err := claimSelectedACPTx(ctx, tx, projectID, &a, now, profile); err != nil {
		return nil, err
	}
	if err := s.commitClaimWithRepo(tx, a.Claim, candRepoDir); err != nil {
		return nil, err
	}
	return &ClaimedProjectWork{Assignment: &a, RepoDir: candRepoDir}, nil
}

func (s *Store) claimProjectWorkOnce(
	ctx context.Context,
	projectID string,
	limit int,
	opts ProjectWorkClaimOptions,
	maxRounds int,
) (*ClaimedProjectWork, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if ok, err := verifyClaimPreconditionsTx(ctx, tx, projectID, opts); err != nil || !ok {
		return nil, false, err
	}
	projectActive, err := countProjectActiveTx(ctx, tx, projectID)
	if err != nil || projectActive >= limit {
		return nil, false, err
	}
	now := s.acpNow()
	candidates, err := listProjectCandidatesTx(ctx, tx, projectID, now.UnixMilli())
	if err != nil || len(candidates) == 0 {
		return nil, false, err
	}
	repoIdx, err := loadRepoGroupIndexTx(ctx, tx, opts)
	if err != nil {
		return nil, false, err
	}
	if bl := repoIdx.bindingLimit[projectID]; bl > 0 && bl < limit {
		limit = bl
		if projectActive >= limit {
			return nil, false, nil
		}
	}
	activeSlots, err := listActiveRepoWorkTx(ctx, tx, s, repoIdx)
	if err != nil {
		return nil, false, err
	}
	openOther, err := listOpenOtherProjectWorkTx(ctx, tx, projectID, repoIdx)
	if err != nil {
		return nil, false, err
	}
	if isRepoSnapshotStaleForClaim(projectID, limit, candidates, repoIdx, activeSlots, openOther, opts) {
		return nil, false, ErrClaimRepoStateStale
	}
	cand, candRepoDir, ok := selectClaimableCandidate(projectID, limit, candidates, repoIdx, activeSlots, openOther, opts.ProjectLimits)
	if !ok {
		return nil, false, nil
	}
	if ok, err := verifyClaimPreconditionsTx(ctx, tx, projectID, opts); err != nil || !ok {
		return nil, false, err
	}
	return s.commitSelectedCandidateTx(ctx, tx, projectID, cand, candRepoDir, now, maxRounds, opts.Profile)
}

func (s *Store) commitCardReviewClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cand workCandidate,
	candRepoDir string,
	maxRounds int,
) (*ClaimedProjectWork, bool, error) {
	rvCand, err := loadPendingCardReviewByIDTx(ctx, tx, cand.reviewID)
	if err != nil || rvCand == nil {
		return nil, false, err
	}
	claimed, staleStopped, err := claimCardReviewCandidateTx(ctx, tx, s.CallbackClients(), projectID, rvCand, maxRounds)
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

func (s *Store) commitCardAcceptanceCheckClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cand workCandidate,
	candRepoDir string,
	now time.Time,
) (*ClaimedProjectWork, bool, error) {
	acCand, err := loadQueuedCardAcceptanceCheckByIDTx(ctx, tx, cand.reviewID)
	if err != nil || acCand == nil {
		return nil, false, err
	}
	claimed, staleStopped, err := claimCardAcceptanceCheckCandidateTx(ctx, tx, projectID, acCand, now.UTC().Format("2006-01-02T15:04:05.999999999Z"))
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
	return &ClaimedProjectWork{AcceptanceCheck: claimed, RepoDir: candRepoDir}, false, nil
}

func (s *Store) commitSelectedCandidateTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cand workCandidate,
	candRepoDir string,
	now time.Time,
	maxRounds int,
	profile func(requestID, participant, workspace string, override *domain.RequestProfileOverride) ACPTurnProfile,
) (*ClaimedProjectWork, bool, error) {
	switch cand.kind {
	case "review":
		return s.commitReviewClaimTx(ctx, tx, projectID, cand, candRepoDir, maxRounds)
	case "card_review":
		return s.commitCardReviewClaimTx(ctx, tx, projectID, cand, candRepoDir, maxRounds)
	case "acceptance_check":
		return s.commitAcceptanceCheckClaimTx(ctx, tx, projectID, cand, candRepoDir, now)
	case "card_acceptance_check":
		return s.commitCardAcceptanceCheckClaimTx(ctx, tx, projectID, cand, candRepoDir, now)
	case "tech_op":
		return s.commitTechOpClaimTx(ctx, tx, projectID, cand, candRepoDir, now, maxRounds)
	case "request_research":
		return s.commitRequestResearchClaimTx(ctx, tx, projectID, cand, candRepoDir, now)
	default:
		work, err := s.commitACPAssignmentClaimTx(ctx, tx, projectID, cand, candRepoDir, now, profile)
		return work, false, err
	}
}

func (s *Store) commitTechOpClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cand workCandidate,
	candRepoDir string,
	now time.Time,
	maxRounds int,
) (*ClaimedProjectWork, bool, error) {
	claimed, retryNext, err := claimTechOpCandidateTx(ctx, tx, s.CallbackClients(), projectID, cand.reviewID, cand.reqID, now, maxRounds)
	if err != nil {
		return nil, false, err
	}
	if retryNext {
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	if claimed == nil {
		return nil, false, nil
	}
	if err := s.commitClaimWithRepo(tx, claimed.Op.Claim, candRepoDir); err != nil {
		return nil, false, err
	}
	return &ClaimedProjectWork{TechOp: claimed, RepoDir: candRepoDir}, false, nil
}

func (s *Store) commitRequestResearchClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cand workCandidate,
	candRepoDir string,
	now time.Time,
) (*ClaimedProjectWork, bool, error) {
	claimed, err := claimRequestResearchCandidateTx(ctx, tx, projectID, cand.reviewID, cand.reqID, now)
	if err != nil {
		return nil, false, err
	}
	if claimed == nil {
		return nil, false, nil
	}
	if err := s.commitClaimWithRepo(tx, claimed.Claim, candRepoDir); err != nil {
		return nil, false, err
	}
	return &ClaimedProjectWork{RequestResearch: claimed, RepoDir: candRepoDir}, false, nil
}

func claimSelectedACPTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	a *ACPAssignment,
	now time.Time,
	profileFn func(requestID, participant, workspace string, override *domain.RequestProfileOverride) ACPTurnProfile,
) error {
	if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='setup',claim=?,handed_off=0,setup_retry_after_ms=NULL WHERE request_id=? AND participant=?`, a.Claim, a.RequestID, a.Participant); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_request_queue SET served=1,last_turn=`+nextProjectQueueTurnSQL+` WHERE request_id=?`, projectID, projectID, a.RequestID); err != nil {
		return err
	}
	if isDirect, mErr := isDirectRequestTx(ctx, tx, a.RequestID); mErr == nil && isDirect {
		a.ExecutionMode = domain.ExecutionModeDirect
	} else {
		a.ExecutionMode = domain.ExecutionModeCoordinator
	}
	override, err := resolveEffectiveProfileOverrideTx(ctx, tx, a.RequestID, a.Participant)
	if err != nil {
		return err
	}
	a.AttemptNo = 1
	a.ClaimedFromOverride = false
	if override != nil {
		a.ClaimedFromOverride = true
		a.ClaimedProfileName = override.ProfileName
		a.ClaimedProfileVersion = override.ProfileVersion
		a.AttemptNo = override.AttemptNo
	}
	var profile ACPTurnProfile
	if profileFn != nil {
		profile = profileFn(a.RequestID, a.Participant, a.Workspace, override)
	}
	if profile.Name != "" {
		a.ClaimedProfileName = profile.Name
	}
	if profile.Version != "" {
		a.ClaimedProfileVersion = profile.Version
	}
	if profile.Key != "" {
		a.ClaimedProfileKey = profile.Key
	}
	if profile.AttemptNo > 0 {
		a.AttemptNo = profile.AttemptNo
	}
	if profile.Name == "" {
		profile.Name = a.ClaimedProfileName
	}
	if profile.Version == "" {
		profile.Version = a.ClaimedProfileVersion
	}
	if profile.AttemptNo <= 0 {
		profile.AttemptNo = a.AttemptNo
	}
	return insertOpenACPTurn(ctx, tx, *a, profile, now.Format(time.RFC3339Nano))
}

func verifyClaimPreconditionsTx(ctx context.Context, tx *sql.Tx, projectID string, opts ProjectWorkClaimOptions) (bool, error) {
	if opts.CheckSnapshotFresh != nil && !opts.CheckSnapshotFresh() {
		return false, ErrClaimRepoStateStale
	}
	return claimBindingVersionMatchesTx(ctx, tx, projectID, opts.ExpectedBindingVersion)
}

func claimBindingVersionMatchesTx(ctx context.Context, tx *sql.Tx, projectID string, expectedVersion int64) (bool, error) {
	if expectedVersion <= 0 {
		return true, nil
	}
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !hasBindings {
		return false, err
	}
	var curVer int64
	err = tx.QueryRowContext(ctx, "SELECT version FROM project_acp_bindings WHERE project_id=?", projectID).Scan(&curVer)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return curVer == expectedVersion, nil
}
