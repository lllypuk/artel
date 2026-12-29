package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

func buildWorkflowOperationsTx(
	ctx context.Context,
	tx *sql.Tx,
	ds metricsDataset,
	requestID string,
	w resolvedWindow,
) (WorkflowOperationsMetrics, error) {
	reqIDs := scopedMetricRequestIDs(ds, requestID)
	var out WorkflowOperationsMetrics
	out.Interventions = buildInterventionBreakdown(ds, reqIDs, w)
	if len(reqIDs) == 0 {
		return out, nil
	}
	cc, err := loadCandidateCommitMetricsTx(ctx, tx, reqIDs, w)
	if err != nil {
		return WorkflowOperationsMetrics{}, err
	}
	out.CandidateCommits = cc

	to, err := loadTechOpMetricsTx(ctx, tx, reqIDs, w)
	if err != nil {
		return WorkflowOperationsMetrics{}, err
	}
	out.TechOps = to

	sw, err := loadExecutorSwitchMetricsTx(ctx, tx, reqIDs, w)
	if err != nil {
		return WorkflowOperationsMetrics{}, err
	}
	out.ExecutorSwitches = sw
	return out, nil
}

func scopedMetricRequestIDs(ds metricsDataset, requestID string) []string {
	if requestID != "" {
		return []string{requestID}
	}
	ids := make([]string, 0, len(ds.requests))
	for _, r := range ds.requests {
		ids = append(ids, r.ID)
	}
	return ids
}

func parseRFC3339MetricTime(ts string) (time.Time, bool) {
	if ts == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func metricTimeInWindow(t time.Time, w resolvedWindow) bool {
	if t.IsZero() {
		return false
	}
	if w.from != nil && t.Before(*w.from) {
		return false
	}
	if w.to != nil && t.After(*w.to) {
		return false
	}
	return !t.After(w.asOf)
}

func timeInMetricWindow(ts string, w resolvedWindow) bool {
	t, ok := parseRFC3339MetricTime(ts)
	if !ok {
		return false
	}
	return metricTimeInWindow(t, w)
}

func loadCandidateCommitMetricsTx(ctx context.Context, tx *sql.Tx, reqIDs []string, w resolvedWindow) (CandidateCommitMetrics, error) {
	hasTbl, err := hasTable(ctx, tx, "candidate_commit_intents")
	if err != nil || !hasTbl {
		return CandidateCommitMetrics{}, err
	}
	inSQL, args := sqlInClause(reqIDs)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx, "SELECT status, created_at FROM candidate_commit_intents WHERE request_id IN "+inSQL, args...)
	if err != nil {
		return CandidateCommitMetrics{}, err
	}
	defer func() { _ = rows.Close() }()
	var out CandidateCommitMetrics
	for rows.Next() {
		var status, createdAt string
		if err := rows.Scan(&status, &createdAt); err != nil {
			return CandidateCommitMetrics{}, err
		}
		if !timeInMetricWindow(createdAt, w) {
			continue
		}
		out.Submitted++
		switch domain.CandidateCommitStatus(status) {
		case domain.CandidateCommitApplied, domain.CandidateCommitReconciled:
			out.Applied++
		case domain.CandidateCommitAborted:
			out.Aborted++
		case domain.CandidateCommitSubmitted, domain.CandidateCommitPrepared:
			out.Pending++
		}
	}
	return out, rows.Err()
}

func loadTechOpMetricsTx(ctx context.Context, tx *sql.Tx, reqIDs []string, w resolvedWindow) (TechOpMetrics, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return TechOpMetrics{}, err
	}
	inSQL, args := sqlInClause(reqIDs)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx, "SELECT kind, status, created_at, started_at, finished_at FROM request_tech_ops WHERE request_id IN "+inSQL, args...)
	if err != nil {
		return TechOpMetrics{}, err
	}
	defer func() { _ = rows.Close() }()
	var out TechOpMetrics
	var durSum int64
	var durCount int
	for rows.Next() {
		var kind, status, createdAt, startedAt, finishedAt string
		if err := rows.Scan(&kind, &status, &createdAt, &startedAt, &finishedAt); err != nil {
			return TechOpMetrics{}, err
		}
		if !timeInMetricWindow(createdAt, w) {
			continue
		}
		out.Total++
		if domain.TechOpKind(kind) == domain.TechOpKindCandidateCheck {
			out.CandidateChecks++
		} else if domain.TechOpKind(kind) == domain.TechOpKindCandidateReview {
			out.CandidateReviews++
		}
		classifyTechOpMetricStatus(&out, domain.TechOpStatus(status))
		if ms, ok := elapsedTechOpMS(startedAt, finishedAt); ok {
			durSum += ms
			durCount++
		}
	}
	if err := rows.Err(); err != nil {
		return TechOpMetrics{}, err
	}
	if durCount > 0 {
		avg := durSum / int64(durCount)
		out.AvgDurationMS = &avg
	}
	return out, nil
}

func classifyTechOpMetricStatus(out *TechOpMetrics, st domain.TechOpStatus) {
	switch st {
	case domain.TechOpStatusPassed:
		out.Passed++
	case domain.TechOpStatusFailed:
		out.Failed++
	case domain.TechOpStatusUnavailable:
		out.Unavailable++
	case domain.TechOpStatusInterrupted:
		out.Interrupted++
	case domain.TechOpStatusSuperseded:
		out.Superseded++
	case domain.TechOpStatusQueued, domain.TechOpStatusRunning:
		out.Active++
	}
}

func elapsedTechOpMS(startedAt, finishedAt string) (int64, bool) {
	st, ok1 := parseRFC3339MetricTime(startedAt)
	fn, ok2 := parseRFC3339MetricTime(finishedAt)
	if !ok1 || !ok2 || fn.Before(st) {
		return 0, false
	}
	return fn.Sub(st).Milliseconds(), true
}

func loadExecutorSwitchMetricsTx(ctx context.Context, tx *sql.Tx, reqIDs []string, w resolvedWindow) (ExecutorSwitchMetrics, error) {
	var out ExecutorSwitchMetrics
	inSQL, args := sqlInClause(reqIDs)
	if hasOvr, err := hasTable(ctx, tx, "request_profile_overrides"); err != nil {
		return ExecutorSwitchMetrics{}, err
	} else if hasOvr {
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM request_profile_overrides WHERE request_id IN "+inSQL, args...).Scan(&out.ActiveOverrides); err != nil {
			return ExecutorSwitchMetrics{}, err
		}
	}
	hasRec, err := hasTable(ctx, tx, "mutation_receipts")
	if err != nil || !hasRec {
		return out, err
	}
	reqSet := make(map[string]bool, len(reqIDs))
	for _, id := range reqIDs {
		reqSet[id] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT coalesce(json_extract(body,'$.override.request_id'),''), coalesce(json_extract(body,'$.override.updated_at'),'')
 FROM mutation_receipts
 WHERE method='ACP' AND path='switch-executor' AND status=200`)
	if err != nil {
		return ExecutorSwitchMetrics{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reqID, updatedAt string
		if err := rows.Scan(&reqID, &updatedAt); err != nil {
			return ExecutorSwitchMetrics{}, err
		}
		if !reqSet[reqID] {
			continue
		}
		if updatedAt != "" && !timeInMetricWindow(updatedAt, w) {
			continue
		}
		out.Applied++
	}
	return out, rows.Err()
}

func buildInterventionBreakdown(ds metricsDataset, reqIDs []string, w resolvedWindow) InterventionBreakdownMetrics {
	var out InterventionBreakdownMetrics
	var humanIvs, initIvs, unkIvs []timeInterval
	for _, reqID := range reqIDs {
		for _, d := range ds.decisions[reqID] {
			end := w.asOf
			if d.Answered && d.AnsweredAt != nil && !d.AnsweredAt.IsZero() {
				end = *d.AnsweredAt
				if metricTimeInWindow(*d.AnsweredAt, w) {
					recordInterventionAnswer(&out, d.ResponderKind)
				}
			}
			if iv, ok := clipTimeInterval(d.CreatedAt, end, w); ok {
				switch d.ResponderKind {
				case domain.ExternalAssistanceHuman:
					humanIvs = append(humanIvs, iv)
				case domain.ExternalAssistanceInitiatorAgent:
					initIvs = append(initIvs, iv)
				default:
					unkIvs = append(unkIvs, iv)
				}
			}
		}
		for _, m := range ds.messages[reqID] {
			if !m.ReleasedBlock || m.Author != domain.RequestOwner {
				continue
			}
			if metricTimeInWindow(m.CreatedAt, w) {
				out.OwnerUnblocks++
			}
		}
	}
	out.HumanWaitMS = unionDurationMS(humanIvs)
	out.InitiatorAgentWaitMS = unionDurationMS(initIvs)
	out.UnknownWaitMS = unionDurationMS(unkIvs)
	return out
}

func recordInterventionAnswer(out *InterventionBreakdownMetrics, kind domain.ExternalAssistanceSource) {
	switch kind {
	case domain.ExternalAssistanceHuman:
		out.HumanAnswers++
	case domain.ExternalAssistanceInitiatorAgent:
		out.InitiatorAgentAnswers++
	default:
		out.UnknownAnswers++
	}
}

func clipTimeInterval(start, end time.Time, w resolvedWindow) (timeInterval, bool) {
	if start.IsZero() || end.Before(start) {
		return timeInterval{}, false
	}
	if w.from != nil && start.Before(*w.from) {
		start = *w.from
	}
	upper := w.asOf
	if w.to != nil && w.to.Before(upper) {
		upper = *w.to
	}
	if end.After(upper) {
		end = upper
	}
	if !end.After(start) {
		return timeInterval{}, false
	}
	return timeInterval{start: start, end: end}, true
}
