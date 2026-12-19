package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
	"uuid"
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
	Profile         func(participant, workspace string) ACPTurnProfile
}

// ClaimedProjectWork holds at most one claimed unit of work (either an ACP
// turn or a revmux review) for a single request.
type ClaimedProjectWork struct {
	Assignment *ACPAssignment
	Review     *ClaimedReview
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
 )`
)

func normalizeConcurrencyLimit(limit int) int {
	if limit <= 0 {
		return 1
	}
	return limit
}

// ClaimProjectWork atomically selects and claims the next fair ready unit of
// work (either a pending revmux review or an eligible ACP assignment) for
// projectID while enforcing both the project concurrency limit, the strictest
// active limit per pinned repository root, and strict single-executor
// exclusivity per request.
func (s *Store) ClaimProjectWork(ctx context.Context, projectID string, opts ProjectWorkClaimOptions) (*ClaimedProjectWork, error) {
	limit := normalizeConcurrencyLimit(opts.MaxConcurrent)
	maxRounds := normalizeReviewMaxRounds(opts.ReviewMaxRounds)
	for {
		work, retryNext, err := s.claimProjectWorkOnce(ctx, projectID, limit, opts.ProjectLimits, maxRounds, opts.Profile)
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
   WHERE bq.project_id=? AND rbusy.state='running')`, projectID, projectID).Scan(&active)
	return active, err
}

func countWorkspaceActiveTx(ctx context.Context, tx *sql.Tx, workspace string) (int, error) {
	var active int
	err := tx.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM acp_assignments busy JOIN acp_request_queue bq ON bq.request_id=busy.request_id
   WHERE bq.workspace=? AND busy.phase IN ('setup','running'))
  +
  (SELECT count(*) FROM request_reviews rbusy JOIN acp_request_queue bq ON bq.request_id=rbusy.request_id
   WHERE bq.workspace=? AND rbusy.state='running')`, workspace, workspace).Scan(&active)
	return active, err
}

func listProjectOpenWorkspacesTx(ctx context.Context, tx *sql.Tx, projectID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT q.workspace
 FROM acp_request_queue q
 JOIN work_requests r ON r.id=q.request_id
 JOIN projects p ON p.id=r.project_id
 WHERE p.id=? AND p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')`, projectID)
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
) (int, error) {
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
 )`, projectID, workspace, workspace, workspace, workspace)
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
) ([]string, error) {
	projectActive, err := countProjectActiveTx(ctx, tx, projectID)
	if err != nil || projectActive >= limit {
		return nil, err
	}
	workspaces, err := listProjectOpenWorkspacesTx(ctx, tx, projectID)
	if err != nil || len(workspaces) == 0 {
		return nil, err
	}
	allowed := make([]string, 0, len(workspaces))
	for _, ws := range workspaces {
		wsLimit, err := resolveWorkspaceLimitTx(ctx, tx, projectID, limit, projectLimits, ws)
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
	nowMS int64,
) (workCandidate, bool, error) {
	allowedJSON, err := json.Marshal(allowedWorkspaces)
	if err != nil {
		return workCandidate{}, false, err
	}
	var c workCandidate
	err = tx.QueryRowContext(ctx, `WITH candidates AS (
 SELECT 'review' AS kind,
  r.id AS request_id,
  rv.id AS review_id,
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
)
SELECT kind, request_id, review_id, participant, workspace, session, profile_key, setup_missing_model_retries
FROM candidates
ORDER BY last_turn, served, req_rowid, is_coord DESC, directed DESC, tie_order
LIMIT 1`, projectID, string(allowedJSON), projectID, nowMS, string(allowedJSON)).
		Scan(&c.kind, &c.reqID, &c.reviewID, &c.participant, &c.workspace, &c.session, &c.profileKey, &c.setupMissingModelRetries)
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
	profileFn func(participant, workspace string) ACPTurnProfile,
) (*ClaimedProjectWork, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	allowedWorkspaces, err := allowedProjectWorkspacesTx(ctx, tx, projectID, limit, projectLimits)
	if err != nil || len(allowedWorkspaces) == 0 {
		return nil, false, err
	}

	now := s.acpNow()
	cand, ok, err := selectNextProjectWorkTx(ctx, tx, projectID, allowedWorkspaces, now.UnixMilli())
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
	if _, err := tx.ExecContext(ctx, `UPDATE acp_request_queue SET served=1,last_turn=1+(SELECT max(last_turn) FROM acp_request_queue WHERE project_id=?) WHERE request_id=?`, projectID, a.RequestID); err != nil {
		return err
	}
	var profile ACPTurnProfile
	if profileFn != nil {
		profile = profileFn(a.Participant, a.Workspace)
	}
	return insertOpenACPTurn(ctx, tx, *a, profile, now.Format(time.RFC3339Nano))
}
