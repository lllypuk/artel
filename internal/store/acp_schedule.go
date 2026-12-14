package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"uuid"
)

// ProjectWorkClaimOptions controls unified claiming of ready ACP turns and
// revmux reviews for one project under a shared concurrency limit.
type ProjectWorkClaimOptions struct {
	MaxConcurrent   int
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
// projectID while enforcing both the shared project/root concurrency limit and
// strict single-executor exclusivity per request.
func (s *Store) ClaimProjectWork(ctx context.Context, projectID string, opts ProjectWorkClaimOptions) (*ClaimedProjectWork, error) {
	limit := normalizeConcurrencyLimit(opts.MaxConcurrent)
	maxRounds := normalizeReviewMaxRounds(opts.ReviewMaxRounds)
	for {
		work, retryNext, err := s.claimProjectWorkOnce(ctx, projectID, limit, maxRounds, opts.Profile)
		if err != nil {
			return nil, err
		}
		if retryNext {
			continue
		}
		return work, nil
	}
}

func (s *Store) claimProjectWorkOnce(
	ctx context.Context,
	projectID string,
	limit, maxRounds int,
	profileFn func(participant, workspace string) ACPTurnProfile,
) (*ClaimedProjectWork, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	now := s.acpNow()
	var kind, reqID, reviewID, participant, workspace, session, profileKey string
	err = tx.QueryRowContext(ctx, `WITH candidates AS (
 SELECT 'review' AS kind,
  r.id AS request_id,
  rv.id AS review_id,
  '' AS participant,
  q.workspace AS workspace,
  '' AS session,
  '' AS profile_key,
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
  AND `+requestNoActiveExecutor+`
  AND `+projectActiveSlotsCount+` < ?
 UNION ALL
 SELECT 'acp' AS kind,
  r.id AS request_id,
  '' AS review_id,
  a.participant AS participant,
  q.workspace AS workspace,
  a.session AS session,
  a.profile_key AS profile_key,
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
  AND `+projectActiveSlotsCount+` < ?
)
SELECT kind, request_id, review_id, participant, workspace, session, profile_key
FROM candidates
ORDER BY last_turn, served, req_rowid, is_coord DESC, directed DESC, tie_order
LIMIT 1`, projectID, limit, projectID, now.UnixMilli(), limit).
		Scan(&kind, &reqID, &reviewID, &participant, &workspace, &session, &profileKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	if kind == "review" {
		cand, err := loadPendingReviewByIDTx(ctx, tx, reviewID)
		if err != nil || cand == nil {
			return nil, false, err
		}
		claimed, staleStopped, err := claimReviewCandidateTx(ctx, tx, projectID, cand, maxRounds)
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
		ProjectID:   projectID,
		RequestID:   reqID,
		Participant: participant,
		Workspace:   workspace,
		Claim:       uuid.NewV4().String(),
		Session:     session,
		ProfileKey:  profileKey,
		ClaimedAt:   now,
	}
	if err := claimSelectedACPTx(ctx, tx, projectID, a, now, profileFn); err != nil {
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
	a ACPAssignment,
	now time.Time,
	profileFn func(participant, workspace string) ACPTurnProfile,
) error {
	if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='setup',claim=?,handed_off=0,setup_retry_after_ms=NULL WHERE request_id=? AND participant=?`, a.Claim, a.RequestID, a.Participant); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_request_queue SET served=1,last_turn=1+(SELECT max(last_turn) FROM acp_request_queue WHERE project_id=?) WHERE request_id=?`, projectID, a.RequestID); err != nil {
		return err
	}
	var profile ACPTurnProfile
	if profileFn != nil {
		profile = profileFn(a.Participant, a.Workspace)
	}
	return insertOpenACPTurn(ctx, tx, a, profile, now.Format(time.RFC3339Nano))
}
