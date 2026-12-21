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
// active ACP projects so shared pinned repository roots enforce the strictest
// active limit across projects regardless of claim order; active projects not
// present in ProjectLimits default to 1.
//
// If Profile is non-nil, it runs inside the claim write transaction while
// holding the store's sole SQLite connection; callers must resolve metadata
// without calling methods on the same Store.
type ProjectWorkClaimOptions struct {
	MaxConcurrent   int
	ProjectLimits   map[string]int
	ReviewMaxRounds int
	IncludeResearch bool
	Profile         func(participant, workspace string) ACPTurnProfile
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
		work, retryNext, err := s.claimProjectWorkOnce(ctx, projectID, limit, opts.ProjectLimits, maxRounds, supportedBgKinds, opts.Profile)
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
	session                  string
	profileKey               string
	setupMissingModelRetries int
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

func countWorkspaceActiveTx(ctx context.Context, tx *sql.Tx, workspace string) (int, error) {
	var active int
	err := tx.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM acp_assignments busy JOIN acp_request_queue bq ON bq.request_id=busy.request_id
   WHERE bq.workspace=? AND busy.phase IN ('setup','running'))
  +
  (SELECT count(*) FROM request_reviews rbusy JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
   WHERE bq.workspace=? AND rbusy.state='running')
  +
  (SELECT count(*) FROM background_operations obusy
   WHERE obusy.workspace=? AND obusy.state IN ('setup','running'))`, workspace, workspace, workspace).Scan(&active)
	return active, err
}

func listProjectOpenWorkspacesTx(ctx context.Context, tx *sql.Tx, projectID string, supportedBgKinds []string) ([]string, error) {
	bgKindsJSON, err := json.Marshal(supportedBgKinds)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT workspace FROM (
 SELECT q.workspace AS workspace
 FROM acp_request_queue q
 JOIN work_requests r ON r.id=q.request_id
 JOIN projects p ON p.id=r.project_id
 WHERE p.id=? AND p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')
 UNION
 SELECT bo.workspace AS workspace
 FROM background_operations bo
 JOIN projects p ON p.id=bo.project_id
 WHERE p.id=? AND p.archived=0 AND bo.state='queued'
  AND bo.kind IN (SELECT value FROM json_each(?))
)`, projectID, projectID, string(bgKindsJSON))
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

func resolveWorkspaceLimitTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	projectLimit int,
	projectLimits map[string]int,
	workspace string,
	supportedBgKinds []string,
) (int, error) {
	bgKindsJSON, err := json.Marshal(supportedBgKinds)
	if err != nil {
		return 0, err
	}
	wsLimit := projectLimit
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT op.id
 FROM projects op
 WHERE op.archived=0 AND op.id!=? AND (
  op.root_path=?
  OR EXISTS (
   SELECT 1 FROM acp_request_queue oq
   JOIN work_requests orq ON orq.id=oq.request_id
   WHERE oq.project_id=op.id AND oq.workspace=? AND json_extract(orq.record,'$.state') IN ('todo','in_progress')
  )
  OR EXISTS (
   SELECT 1 FROM acp_request_queue oq
   JOIN acp_assignments oa ON oa.request_id=oq.request_id
   WHERE oq.project_id=op.id AND oq.workspace=? AND oa.phase IN ('setup','running')
  )
  OR EXISTS (
   SELECT 1 FROM acp_request_queue oq
   JOIN request_reviews orv ON orv.request_id=oq.request_id
   WHERE oq.project_id=op.id AND oq.workspace=? AND orv.state='running'
  )
  OR EXISTS (
   SELECT 1 FROM background_operations obo
   WHERE obo.project_id=op.id AND obo.workspace=? AND obo.state IN ('setup','running')
  )
  OR EXISTS (
   SELECT 1 FROM background_operations obo
   WHERE obo.project_id=op.id AND obo.workspace=? AND obo.state='queued'
    AND obo.kind IN (SELECT value FROM json_each(?))
  )
 )`, projectID, workspace, workspace, workspace, workspace, workspace, workspace, string(bgKindsJSON))
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var otherID string
		if err := rows.Scan(&otherID); err != nil {
			return 0, err
		}
		otherLimit := normalizeConcurrencyLimit(projectLimits[otherID])
		if otherLimit < wsLimit {
			wsLimit = otherLimit
		}
	}
	return wsLimit, rows.Err()
}

func allowedProjectWorkspacesTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	limit int,
	projectLimits map[string]int,
	supportedBgKinds []string,
) ([]string, error) {
	projectActive, err := countProjectActiveTx(ctx, tx, projectID)
	if err != nil || projectActive >= limit {
		return nil, err
	}
	workspaces, err := listProjectOpenWorkspacesTx(ctx, tx, projectID, supportedBgKinds)
	if err != nil || len(workspaces) == 0 {
		return nil, err
	}
	allowed := make([]string, 0, len(workspaces))
	for _, ws := range workspaces {
		wsLimit, err := resolveWorkspaceLimitTx(ctx, tx, projectID, limit, projectLimits, ws, supportedBgKinds)
		if err != nil {
			return nil, err
		}
		wsActive, err := countWorkspaceActiveTx(ctx, tx, ws)
		if err != nil {
			return nil, err
		}
		if wsActive < wsLimit {
			allowed = append(allowed, ws)
		}
	}
	return allowed, nil
}

func selectNextProjectWorkTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	allowedWorkspaces []string,
	supportedBgKinds []string,
	nowMS int64,
) (workCandidate, bool, error) {
	allowedJSON, err := json.Marshal(allowedWorkspaces)
	if err != nil {
		return workCandidate{}, false, err
	}
	bgKindsJSON, err := json.Marshal(supportedBgKinds)
	if err != nil {
		return workCandidate{}, false, err
	}
	var c workCandidate
	err = tx.QueryRowContext(ctx, `WITH candidates AS (
 SELECT 'review' AS kind,
  r.id AS request_id,
  rv.id AS review_id,
  '' AS bg_op_id,
  '' AS bg_kind,
  '' AS participant,
  q.workspace AS workspace,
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
  AND q.workspace IN (SELECT value FROM json_each(?))
 UNION ALL
 SELECT 'acp' AS kind,
  r.id AS request_id,
  '' AS review_id,
  '' AS bg_op_id,
  '' AS bg_kind,
  a.participant AS participant,
  q.workspace AS workspace,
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
  AND q.workspace IN (SELECT value FROM json_each(?))
 UNION ALL
 SELECT 'background' AS kind,
  '' AS request_id,
  '' AS review_id,
  bo.id AS bg_op_id,
  bo.kind AS bg_kind,
  '' AS participant,
  bo.workspace AS workspace,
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
  AND bo.workspace IN (SELECT value FROM json_each(?))
)
SELECT kind, request_id, review_id, bg_op_id, bg_kind, participant, workspace, session, profile_key, setup_missing_model_retries
FROM candidates
ORDER BY last_turn, served, req_rowid, is_coord DESC, directed DESC, tie_order
LIMIT 1`, projectID, string(allowedJSON), projectID, nowMS, string(allowedJSON), projectID, string(bgKindsJSON), string(allowedJSON)).
		Scan(&c.kind, &c.reqID, &c.reviewID, &c.bgOpID, &c.bgKind, &c.participant, &c.workspace, &c.session, &c.profileKey, &c.setupMissingModelRetries)
	if errors.Is(err, sql.ErrNoRows) {
		return workCandidate{}, false, nil
	}
	if err != nil {
		return workCandidate{}, false, err
	}
	return c, true, nil
}

func (s *Store) claimProjectWorkOnce(
	ctx context.Context,
	projectID string,
	limit int,
	projectLimits map[string]int,
	maxRounds int,
	supportedBgKinds []string,
	profileFn func(participant, workspace string) ACPTurnProfile,
) (*ClaimedProjectWork, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	allowedWorkspaces, err := allowedProjectWorkspacesTx(ctx, tx, projectID, limit, projectLimits, supportedBgKinds)
	if err != nil || len(allowedWorkspaces) == 0 {
		return nil, false, err
	}

	now := s.acpNow()
	cand, ok, err := selectNextProjectWorkTx(ctx, tx, projectID, allowedWorkspaces, supportedBgKinds, now.UnixMilli())
	if err != nil || !ok {
		return nil, false, err
	}

	if cand.kind == "review" {
		rvCand, err := loadPendingReviewByIDTx(ctx, tx, cand.reviewID)
		if err != nil || rvCand == nil {
			return nil, false, err
		}
		claimed, staleStopped, err := claimReviewCandidateTx(ctx, tx, s.CallbackClients(), projectID, rvCand, maxRounds)
		if err != nil {
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		if staleStopped {
			return nil, true, nil
		}
		if claimed == nil {
			return nil, false, nil
		}
		return &ClaimedProjectWork{Review: claimed}, false, nil
	}

	if cand.kind == "background" {
		claimed, staleStopped, err := claimBackgroundOperationTx(ctx, tx, cand, now)
		if err != nil {
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		if staleStopped {
			return nil, true, nil
		}
		return claimed, false, nil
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
	if err := claimSelectedACPTx(ctx, tx, projectID, &a, now, profileFn); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return &ClaimedProjectWork{Assignment: &a}, false, nil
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
