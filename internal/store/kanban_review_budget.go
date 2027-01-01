package store

import (
	"context"
	"database/sql"

	"github.com/lllypuk/artel/internal/domain"
)

type kanbanReviewMeta struct {
	count            int
	latestID         string
	latestState      string
	latestStoredMax  int
	candidateReviews int
	grantedExtra     int
	pause            *domain.RequestReviewPause
}

// loadKanbanReviewBudgetChunkTx loads compact review budget & pause summaries
// strictly for open in_progress requests with review_required=true whose budget
// is exhausted or owner-paused, using batch SQL queries and zero Git calls.
func loadKanbanReviewBudgetChunkTx(
	ctx context.Context,
	tx *sql.Tx,
	chunk []string,
	reqsByID map[string]domain.Request,
	projectMaxRounds map[string]int,
	dst map[string]*domain.KanbanReviewBudgetSummary,
) error {
	openIDs := make([]string, 0, len(chunk))
	for _, rid := range chunk {
		req, ok := reqsByID[rid]
		if ok && req.State == "in_progress" && req.ReviewRequired {
			openIDs = append(openIDs, rid)
		}
	}
	if len(openIDs) == 0 {
		return nil
	}
	meta := make(map[string]*kanbanReviewMeta, len(openIDs))
	for _, rid := range openIDs {
		meta[rid] = &kanbanReviewMeta{}
	}
	if err := loadKanbanReviewsBatchTx(ctx, tx, openIDs, meta); err != nil {
		return err
	}
	if err := loadKanbanCandidateReviewsBatchTx(ctx, tx, openIDs, meta); err != nil {
		return err
	}
	if err := loadKanbanReviewGrantsBatchTx(ctx, tx, openIDs, meta); err != nil {
		return err
	}
	if err := loadKanbanReviewPausesBatchTx(ctx, tx, openIDs, meta); err != nil {
		return err
	}
	for _, rid := range openIDs {
		if summary := buildKanbanReviewBudgetSummary(reqsByID[rid], meta[rid], projectMaxRounds); summary != nil {
			dst[rid] = summary
		}
	}
	return nil
}

func buildKanbanReviewBudgetSummary(req domain.Request, m *kanbanReviewMeta, projectMaxRounds map[string]int) *domain.KanbanReviewBudgetSummary {
	baseMax := resolveKanbanBaseMaxRounds(req.ProjectID, m, projectMaxRounds)
	effectiveMax := min(baseMax+m.grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed := m.count + m.candidateReviews
	exhausted := consumed >= effectiveMax
	var activePause *domain.RequestReviewPause
	if m.pause != nil &&
		m.latestID != "" &&
		m.pause.ReviewID == m.latestID &&
		m.latestState != string(domain.RequestReviewPassed) &&
		m.latestState != string(domain.RequestReviewPending) &&
		m.latestState != string(domain.RequestReviewRunning) {
		activePause = m.pause
	}
	if !exhausted && activePause == nil {
		return nil
	}
	reviewRequired := req.ReviewRequired
	summary := &domain.KanbanReviewBudgetSummary{
		ReviewRequired:       &reviewRequired,
		ConsumedRounds:       consumed,
		EffectiveMaxRounds:   effectiveMax,
		OwnerGrantsRemaining: max(0, domain.MaxOwnerReviewExtraRounds-m.grantedExtra),
		Exhausted:            exhausted,
	}
	if activePause != nil {
		summary.PauseMode = activePause.Mode
		summary.PausedReviewID = activePause.ReviewID
	}
	return summary
}

func resolveKanbanBaseMaxRounds(projectID string, m *kanbanReviewMeta, projectMaxRounds map[string]int) int {
	if projectMaxRounds != nil {
		if pm := projectMaxRounds[projectID]; pm > 0 {
			return normalizeReviewMaxRounds(pm)
		}
	}
	if m.latestStoredMax > 0 {
		base := m.latestStoredMax - m.grantedExtra
		if base < 1 {
			base = m.latestStoredMax
		}
		return normalizeReviewMaxRounds(base)
	}
	return DefaultReviewMaxRounds
}

func loadKanbanReviewsBatchTx(ctx context.Context, tx *sql.Tx, ids []string, meta map[string]*kanbanReviewMeta) error {
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return err
	}
	hasMaxCol, err := hasColumn(ctx, tx, "request_reviews", "max_rounds")
	if err != nil {
		return err
	}
	inSQL, args := sqlInClause(ids)
	maxExpr := "0"
	if hasMaxCol {
		maxExpr = "coalesce(max_rounds, 0)"
	}
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		`SELECT request_id, id, state, `+maxExpr+` FROM request_reviews WHERE request_id IN `+inSQL+` ORDER BY request_id, round ASC`,
		args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid, id, state string
		var storedMax int
		if err := rows.Scan(&rid, &id, &state, &storedMax); err != nil {
			return err
		}
		m := meta[rid]
		m.count++
		m.latestID = id
		m.latestState = state
		if storedMax > 0 {
			m.latestStoredMax = storedMax
		}
	}
	return rows.Err()
}

func loadKanbanCandidateReviewsBatchTx(ctx context.Context, tx *sql.Tx, ids []string, meta map[string]*kanbanReviewMeta) error {
	hasOps, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasOps {
		return err
	}
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		`SELECT request_id, count(*) FROM request_tech_ops WHERE request_id IN `+inSQL+` AND kind='candidate_review' AND budget_consumed=1 GROUP BY request_id`,
		args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid string
		var cnt int
		if err := rows.Scan(&rid, &cnt); err != nil {
			return err
		}
		meta[rid].candidateReviews = cnt
	}
	return rows.Err()
}

func loadKanbanReviewGrantsBatchTx(ctx context.Context, tx *sql.Tx, ids []string, meta map[string]*kanbanReviewMeta) error {
	hasGrants, err := hasTable(ctx, tx, "request_review_grants")
	if err != nil || !hasGrants {
		return err
	}
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		`SELECT request_id, coalesce(sum(extra_rounds), 0) FROM request_review_grants WHERE request_id IN `+inSQL+` GROUP BY request_id`,
		args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid string
		var extra int
		if err := rows.Scan(&rid, &extra); err != nil {
			return err
		}
		if extra > 0 {
			meta[rid].grantedExtra = extra
		}
	}
	return rows.Err()
}

func loadKanbanReviewPausesBatchTx(ctx context.Context, tx *sql.Tx, ids []string, meta map[string]*kanbanReviewMeta) error {
	hasPauses, err := hasTable(ctx, tx, "request_review_pauses")
	if err != nil || !hasPauses {
		return err
	}
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		`SELECT pause_id,request_id,review_id,mode,reason,paused_by,paused_at,updated_at FROM request_review_pauses WHERE request_id IN `+inSQL,
		args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p domain.RequestReviewPause
		if err := rows.Scan(&p.PauseID, &p.RequestID, &p.ReviewID, &p.Mode, &p.Reason, &p.PausedBy, &p.PausedAt, &p.UpdatedAt); err != nil {
			return err
		}
		cp := p
		meta[p.RequestID].pause = &cp
	}
	return rows.Err()
}

// loadHardPausedRequestIDsTx returns request IDs that currently have an active
// hard review pause (mode='paused' pinned to the latest non-passed,
// non-active review), matching the exact exclusion predicate in eligibleACP.
func loadHardPausedRequestIDsTx(ctx context.Context, tx *sql.Tx, ids []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(ids) == 0 {
		return out, nil
	}
	hasPauses, err := hasTable(ctx, tx, "request_review_pauses")
	if err != nil || !hasPauses {
		return out, err
	}
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return out, err
	}
	const chunkSize = 200
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		inSQL, args := sqlInClause(ids[start:end])
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		rows, err := tx.QueryContext(ctx, `SELECT rp.request_id
 FROM request_review_pauses rp
 WHERE rp.request_id IN `+inSQL+`
  AND rp.mode='paused'
  AND rp.review_id=(SELECT rv.id FROM request_reviews rv WHERE rv.request_id=rp.request_id ORDER BY rv.round DESC LIMIT 1)
  AND coalesce((SELECT rv.state FROM request_reviews rv WHERE rv.request_id=rp.request_id ORDER BY rv.round DESC LIMIT 1),'') NOT IN ('passed','pending','running')`,
			args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rid string
			if err := rows.Scan(&rid); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[rid] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}
