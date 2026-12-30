package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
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

	to, err := loadTechOpMetricsTx(ctx, tx, ds, reqIDs, w)
	if err != nil {
		return WorkflowOperationsMetrics{}, err
	}
	out.TechOps = to

	sw, switchUnblocks, err := loadExecutorSwitchMetricsTx(ctx, tx, reqIDs, w)
	if err != nil {
		return WorkflowOperationsMetrics{}, err
	}
	out.ExecutorSwitches = sw
	out.Interventions.OwnerUnblocks += switchUnblocks

	accUnblocks, err := loadOwnerAcceptanceBlockResolutionsTx(ctx, tx, reqIDs, w)
	if err != nil {
		return WorkflowOperationsMetrics{}, err
	}
	out.Interventions.OwnerUnblocks += accUnblocks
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

func parseOptionalMetricTime(ts string) (time.Time, bool, error) {
	if ts == "" {
		return time.Time{}, false, nil
	}
	t, err := parseRequiredRFC3339(ts)
	if err != nil {
		return time.Time{}, false, err
	}
	return t, true, nil
}

func loadCandidateCommitMetricsTx(ctx context.Context, tx *sql.Tx, reqIDs []string, w resolvedWindow) (CandidateCommitMetrics, error) {
	hasTbl, err := hasTable(ctx, tx, "candidate_commit_intents")
	if err != nil || !hasTbl {
		return CandidateCommitMetrics{}, err
	}
	inSQL, args := sqlInClause(reqIDs)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx, "SELECT status, created_at, updated_at FROM candidate_commit_intents WHERE request_id IN "+inSQL, args...)
	if err != nil {
		return CandidateCommitMetrics{}, err
	}
	defer func() { _ = rows.Close() }()
	var out CandidateCommitMetrics
	for rows.Next() {
		var status, createdRaw, updatedRaw string
		if err := rows.Scan(&status, &createdRaw, &updatedRaw); err != nil {
			return CandidateCommitMetrics{}, err
		}
		createdAt, err := parseRequiredRFC3339(createdRaw)
		if err != nil {
			return CandidateCommitMetrics{}, fmt.Errorf("candidate_commit_intents.created_at: %w", err)
		}
		if !w.containsTime(createdAt) {
			continue
		}
		updatedAt, hasUpdated, err := parseOptionalMetricTime(updatedRaw)
		if err != nil {
			return CandidateCommitMetrics{}, fmt.Errorf("candidate_commit_intents.updated_at: %w", err)
		}
		out.Submitted++
		terminalByCutoff := hasUpdated && w.beforeEnd(updatedAt)
		switch domain.CandidateCommitStatus(status) {
		case domain.CandidateCommitApplied, domain.CandidateCommitReconciled:
			if terminalByCutoff {
				out.Applied++
			} else {
				out.Pending++
			}
		case domain.CandidateCommitAborted:
			if terminalByCutoff {
				out.Aborted++
			} else {
				out.Pending++
			}
		case domain.CandidateCommitSubmitted, domain.CandidateCommitPrepared:
			out.Pending++
		}
	}
	return out, rows.Err()
}

type techOpMetricRow struct {
	id           string
	requestID    string
	kind         string
	status       string
	errorCode    string
	findingsJSON string
	createdRaw   string
	startedRaw   string
	finishedRaw  string
	updatedRaw   string
}

func inferPreRetryTechOpStatus(ds metricsDataset, r techOpMetricRow) domain.TechOpStatus {
	switch r.errorCode {
	case "daemon_restarted":
		return domain.TechOpStatusInterrupted
	case "check_failed", "review_failed", "review_degraded", "review_synthesis_failed", "review_error":
		return domain.TechOpStatusFailed
	}
	if r.findingsJSON != "" && r.findingsJSON != "[]" {
		return domain.TechOpStatusFailed
	}
	if r.errorCode != "" && r.errorCode != "target_changed" {
		return domain.TechOpStatusUnavailable
	}
	if r.id != "" {
		for _, m := range ds.messages[r.requestID] {
			if m.Author != "arteld" || !strings.Contains(m.Text, r.id) {
				continue
			}
			if strings.Contains(m.Text, "stopped (unavailable)") {
				return domain.TechOpStatusUnavailable
			}
			if strings.Contains(m.Text, "stopped (interrupted)") || strings.Contains(m.Text, "interrupted by daemon restart") {
				return domain.TechOpStatusInterrupted
			}
		}
	}
	return domain.TechOpStatusFailed
}

func accumulateTechOpMetricRow(ds metricsDataset, out *TechOpMetrics, durSum *int64, durCount *int, r techOpMetricRow, w resolvedWindow) error {
	createdAt, err := parseRequiredRFC3339(r.createdRaw)
	if err != nil {
		return fmt.Errorf("request_tech_ops.created_at: %w", err)
	}
	if !w.containsTime(createdAt) {
		return nil
	}
	startedAt, hasStarted, err := parseOptionalMetricTime(r.startedRaw)
	if err != nil {
		return fmt.Errorf("request_tech_ops.started_at: %w", err)
	}
	finishedAt, hasFinished, err := parseOptionalMetricTime(r.finishedRaw)
	if err != nil {
		return fmt.Errorf("request_tech_ops.finished_at: %w", err)
	}
	updatedAt, hasUpdated, err := parseOptionalMetricTime(r.updatedRaw)
	if err != nil {
		return fmt.Errorf("request_tech_ops.updated_at: %w", err)
	}
	out.Total++
	switch domain.TechOpKind(r.kind) {
	case domain.TechOpKindCandidateCheck:
		out.CandidateChecks++
	case domain.TechOpKindCandidateReview:
		out.CandidateReviews++
	}
	effectiveStatus := effectiveTechOpStatusAtCutoff(ds, r, finishedAt, hasFinished, updatedAt, hasUpdated, w)
	classifyTechOpMetricStatus(out, effectiveStatus)
	if effectiveStatus != domain.TechOpStatusQueued && effectiveStatus != domain.TechOpStatusRunning &&
		hasStarted && hasFinished && w.beforeEnd(finishedAt) && !finishedAt.Before(startedAt) {
		*durSum += finishedAt.Sub(startedAt).Milliseconds()
		*durCount++
	}
	return nil
}

func loadTechOpMetricsTx(ctx context.Context, tx *sql.Tx, ds metricsDataset, reqIDs []string, w resolvedWindow) (TechOpMetrics, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return TechOpMetrics{}, err
	}
	inSQL, args := sqlInClause(reqIDs)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx, `SELECT id, request_id, kind, status, error_code, findings_json, created_at, started_at, finished_at, updated_at
 FROM request_tech_ops WHERE request_id IN `+inSQL, args...)
	if err != nil {
		return TechOpMetrics{}, err
	}
	defer func() { _ = rows.Close() }()
	var out TechOpMetrics
	var durSum int64
	var durCount int
	for rows.Next() {
		var r techOpMetricRow
		if err := rows.Scan(&r.id, &r.requestID, &r.kind, &r.status, &r.errorCode, &r.findingsJSON, &r.createdRaw, &r.startedRaw, &r.finishedRaw, &r.updatedRaw); err != nil {
			return TechOpMetrics{}, err
		}
		if err := accumulateTechOpMetricRow(ds, &out, &durSum, &durCount, r, w); err != nil {
			return TechOpMetrics{}, err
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

func effectiveTechOpStatusAtCutoff(
	ds metricsDataset,
	r techOpMetricRow,
	finishedAt time.Time,
	hasFinished bool,
	updatedAt time.Time,
	hasUpdated bool,
	w resolvedWindow,
) domain.TechOpStatus {
	st := domain.TechOpStatus(r.status)
	if st == domain.TechOpStatusQueued || st == domain.TechOpStatusRunning {
		return st
	}
	if st == domain.TechOpStatusSuperseded {
		if hasUpdated && w.beforeEnd(updatedAt) {
			return st
		}
		if hasFinished && w.beforeEnd(finishedAt) {
			// Row had already reached a terminal state before cutoff and was
			// only superseded later by an explicit retry; preserve its exact
			// historical outcome so past reports remain immutable.
			return inferPreRetryTechOpStatus(ds, r)
		}
		return domain.TechOpStatusRunning
	}
	if hasFinished {
		if w.beforeEnd(finishedAt) {
			return st
		}
		return domain.TechOpStatusRunning
	}
	if hasUpdated && w.beforeEnd(updatedAt) {
		return st
	}
	return domain.TechOpStatusRunning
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

func loadOverrideTableKeysBeforeCutoffTx(ctx context.Context, tx *sql.Tx, reqIDs []string, w resolvedWindow, activeKeys map[string]struct{}) error {
	hasOvr, err := hasTable(ctx, tx, "request_profile_overrides")
	if err != nil || !hasOvr {
		return err
	}
	inSQL, args := sqlInClause(reqIDs)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx, "SELECT request_id, scope_kind, scope_value, updated_at FROM request_profile_overrides WHERE request_id IN "+inSQL, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reqID, scopeKind, scopeValue, updatedRaw string
		if err := rows.Scan(&reqID, &scopeKind, &scopeValue, &updatedRaw); err != nil {
			return err
		}
		updatedAt, err := parseRequiredRFC3339(updatedRaw)
		if err != nil {
			return fmt.Errorf("request_profile_overrides.updated_at: %w", err)
		}
		if w.beforeEnd(updatedAt) {
			activeKeys[reqID+"\x00"+scopeKind+"\x00"+scopeValue] = struct{}{}
		}
	}
	return rows.Err()
}

func loadExecutorSwitchMetricsTx(ctx context.Context, tx *sql.Tx, reqIDs []string, w resolvedWindow) (ExecutorSwitchMetrics, int, error) {
	var out ExecutorSwitchMetrics
	activeKeys := make(map[string]struct{})
	if err := loadOverrideTableKeysBeforeCutoffTx(ctx, tx, reqIDs, w, activeKeys); err != nil {
		return ExecutorSwitchMetrics{}, 0, err
	}
	hasRec, err := hasTable(ctx, tx, "mutation_receipts")
	if err != nil || !hasRec {
		out.ActiveOverrides = len(activeKeys)
		return out, 0, err
	}
	reqSet := make(map[string]bool, len(reqIDs))
	for _, id := range reqIDs {
		reqSet[id] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT
 coalesce(json_extract(body,'$.override.request_id'),''),
 coalesce(json_extract(body,'$.override.scope_kind'),''),
 coalesce(json_extract(body,'$.override.scope_value'),''),
 coalesce(json_extract(body,'$.override.updated_at'),''),
 coalesce(json_array_length(body,'$.unblocked_participants'),0)
 FROM mutation_receipts
 WHERE method='ACP' AND path='switch-executor' AND status=200`)
	if err != nil {
		return ExecutorSwitchMetrics{}, 0, err
	}
	defer func() { _ = rows.Close() }()
	switchUnblocks := 0
	for rows.Next() {
		var reqID, scopeKind, scopeValue, updatedRaw string
		var unblockedCount int
		if err := rows.Scan(&reqID, &scopeKind, &scopeValue, &updatedRaw, &unblockedCount); err != nil {
			return ExecutorSwitchMetrics{}, 0, err
		}
		if !reqSet[reqID] {
			continue
		}
		updatedAt, err := parseRequiredRFC3339(updatedRaw)
		if err != nil {
			return ExecutorSwitchMetrics{}, 0, fmt.Errorf("switch-executor receipt updated_at: %w", err)
		}
		if w.beforeEnd(updatedAt) && scopeKind != "" && scopeValue != "" {
			activeKeys[reqID+"\x00"+scopeKind+"\x00"+scopeValue] = struct{}{}
		}
		if !w.containsTime(updatedAt) {
			continue
		}
		out.Applied++
		if unblockedCount > 0 {
			switchUnblocks += unblockedCount
		}
	}
	if err := rows.Err(); err != nil {
		return ExecutorSwitchMetrics{}, 0, err
	}
	out.ActiveOverrides = len(activeKeys)
	return out, switchUnblocks, nil
}

func loadOwnerAcceptanceBlockResolutionsTx(ctx context.Context, tx *sql.Tx, reqIDs []string, w resolvedWindow) (int, error) {
	hasTbl, err := hasTable(ctx, tx, "request_acceptance_block_resolutions")
	if err != nil || !hasTbl {
		return 0, err
	}
	inSQL, args := sqlInClause(reqIDs)
	args = append(args, domain.RequestOwner)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx, `SELECT resolved_at FROM request_acceptance_block_resolutions
 WHERE request_id IN `+inSQL+` AND resolved_by=? AND reason != 'acceptance_check_waiver_replaced'`, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var resolvedRaw string
		if err := rows.Scan(&resolvedRaw); err != nil {
			return 0, err
		}
		resolvedAt, err := parseRequiredRFC3339(resolvedRaw)
		if err != nil {
			return 0, fmt.Errorf("request_acceptance_block_resolutions.resolved_at: %w", err)
		}
		if w.containsTime(resolvedAt) {
			count++
		}
	}
	return count, rows.Err()
}

type interventionWaitBuckets struct {
	human []timeInterval
	init  []timeInterval
	unk   []timeInterval
}

func requestInterventionWindow(ds metricsDataset, reqID string, w resolvedWindow) (resolvedWindow, bool) {
	rw := w
	req, hasReq := ds.requestByID[reqID]
	if !hasReq {
		return rw, false
	}
	if rw.startsAtOrAfter(req.terminalNonDoneAt()) {
		return rw, true
	}
	horizon := req.externalClosureHorizon(rw.endAt)
	if horizon.Before(rw.endAt) {
		rw.endAt = horizon
		rw.strictEnd = false
	}
	rw.asOf = req.externalClosureHorizon(rw.asOf)
	return rw, false
}

func appendInterventionDecision(out *InterventionBreakdownMetrics, buckets *interventionWaitBuckets, d loadedDecision, w, rw resolvedWindow, skipWaits bool) {
	answeredByCutoff := d.Answered && d.AnsweredAt != nil && !d.AnsweredAt.IsZero() && w.beforeEnd(*d.AnsweredAt)
	if answeredByCutoff && w.containsTime(*d.AnsweredAt) {
		recordInterventionAnswer(out, d.ResponderKind)
	}
	if skipWaits {
		return
	}
	end := rw.endAt
	if d.Answered && d.AnsweredAt != nil && !d.AnsweredAt.IsZero() && d.AnsweredAt.Before(end) {
		end = *d.AnsweredAt
	}
	if end.Before(d.CreatedAt) {
		end = d.CreatedAt
	}
	iv, ok := clipInterval(timeInterval{start: d.CreatedAt, end: end}, rw)
	if !ok {
		return
	}
	if !answeredByCutoff {
		buckets.unk = append(buckets.unk, iv)
		return
	}
	switch d.ResponderKind {
	case domain.ExternalAssistanceHuman:
		buckets.human = append(buckets.human, iv)
	case domain.ExternalAssistanceInitiatorAgent:
		buckets.init = append(buckets.init, iv)
	default:
		buckets.unk = append(buckets.unk, iv)
	}
}

func buildInterventionBreakdown(ds metricsDataset, reqIDs []string, w resolvedWindow) InterventionBreakdownMetrics {
	var out InterventionBreakdownMetrics
	var buckets interventionWaitBuckets
	for _, reqID := range reqIDs {
		rw, skipWaits := requestInterventionWindow(ds, reqID, w)
		for _, d := range ds.decisions[reqID] {
			appendInterventionDecision(&out, &buckets, d, w, rw, skipWaits)
		}
		for _, m := range ds.messages[reqID] {
			if m.ReleasedBlock && (m.Author == domain.RequestOwner || m.Author == "arteld") && w.containsTime(m.CreatedAt) {
				out.OwnerUnblocks++
			}
		}
	}
	out.HumanWaitMS = unionDurationMS(buckets.human)
	out.InitiatorAgentWaitMS = unionDurationMS(buckets.init)
	out.UnknownWaitMS = unionDurationMS(buckets.unk)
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
