package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func hasActiveCardAcceptanceChecksTx(ctx context.Context, tx *sql.Tx, cardID string) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasTbl {
		return false, err
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_acceptance_runs
 WHERE card_id=? AND state IN ('queued','running') AND superseded_by=''
)`, cardID).Scan(&active)
	return active, err
}

func scanCardAcceptanceRunColumns(scanner interface{ Scan(dest ...any) error }, prefix []any, suffix ...any) (domain.CardAcceptanceRun, error) {
	var r domain.CardAcceptanceRun
	var state string
	var exitCode sql.NullInt64
	dest := make([]any, 0, len(prefix)+19+len(suffix))
	dest = append(dest, prefix...)
	dest = append(dest,
		&r.ID, &r.RequestID, &r.CardID, &r.ResultVersion, &r.ProjectID,
		&r.CriteriaVersion, &r.CheckID, &r.VerifierProfile, &r.ConfigDigest,
		&r.Revision, &r.ArtifactDigest, &state, &r.Attempt, &r.Summary,
		&exitCode, &r.StartedAt, &r.FinishedAt, &r.SupersededBy, &r.CreatedAt,
	)
	dest = append(dest, suffix...)
	if err := scanner.Scan(dest...); err != nil {
		return domain.CardAcceptanceRun{}, err
	}
	r.State = domain.AcceptanceCheckRunState(state)
	if exitCode.Valid {
		ec := int(exitCode.Int64)
		r.ExitCode = &ec
	}
	return r, nil
}

func scanCardAcceptanceRunRow(scanner interface{ Scan(dest ...any) error }) (domain.CardAcceptanceRun, error) {
	return scanCardAcceptanceRunColumns(scanner, nil)
}

const cardAcceptanceRunCols = `id,request_id,card_id,result_version,project_id,criteria_version,check_id,
 verifier_profile,verifier_config_digest,revision,artifact_digest,state,attempt,summary,exit_code,
 started_at,finished_at,superseded_by,created_at`

func loadCardAcceptanceRunsTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) ([]domain.CardAcceptanceRun, error) {
	hasTbl, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasTbl {
		return []domain.CardAcceptanceRun{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+cardAcceptanceRunCols+`
 FROM card_acceptance_runs WHERE request_id=? AND card_id=? ORDER BY attempt ASC, rowid ASC`, requestID, cardID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.CardAcceptanceRun{}
	for rows.Next() {
		r, err := scanCardAcceptanceRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func applicableCardAcceptanceChecks(criteria *domain.RequestAcceptanceCriteria, deliverableKind string) []domain.AcceptanceCheckSpec {
	if criteria == nil || len(criteria.Checks) == 0 {
		return nil
	}
	if deliverableKind != domain.DeliverableKindArtifact {
		return criteria.Checks
	}
	out := make([]domain.AcceptanceCheckSpec, 0, len(criteria.Checks))
	for _, chk := range criteria.Checks {
		if chk.Kind == domain.AcceptanceCheckKindArtifact {
			out = append(out, chk)
		}
	}
	return out
}

func buildCardAcceptanceOutcomesWithMatch(
	criteria *domain.RequestAcceptanceCriteria,
	checks []domain.AcceptanceCheckSpec,
	runs []domain.CardAcceptanceRun,
	match func(domain.CardAcceptanceRun) bool,
) []domain.AcceptanceCheckOutcome {
	latestExact := make(map[string]domain.CardAcceptanceRun)
	latestAny := make(map[string]domain.CardAcceptanceRun)
	for _, r := range runs {
		if r.CriteriaVersion != criteria.Version || r.SupersededBy != "" {
			continue
		}
		latestAny[r.CheckID] = r
		if match(r) {
			latestExact[r.CheckID] = r
		}
	}
	outcomes := make([]domain.AcceptanceCheckOutcome, 0, len(checks))
	for _, spec := range checks {
		out := domain.AcceptanceCheckOutcome{
			CheckID: spec.ID,
			Kind:    spec.Kind,
			Source:  spec.Source,
			Profile: spec.Profile,
		}
		if r, ok := latestExact[spec.ID]; ok {
			out.Status = string(r.State)
			out.RunID = r.ID
			out.Revision = r.Revision
			out.Summary = r.Summary
		} else if other, ok := latestAny[spec.ID]; ok {
			out.Status = "stale_revision"
			out.RunID = other.ID
			out.Revision = other.Revision
			out.Summary = other.Summary
		} else {
			out.Status = "missing"
		}
		outcomes = append(outcomes, out)
	}
	return outcomes
}

func buildCardAcceptanceOutcomes(
	criteria *domain.RequestAcceptanceCriteria,
	checks []domain.AcceptanceCheckSpec,
	runs []domain.CardAcceptanceRun,
	latestRes domain.CardResult,
	hasRes, isArtifact bool,
) []domain.AcceptanceCheckOutcome {
	return buildCardAcceptanceOutcomesWithMatch(criteria, checks, runs, func(r domain.CardAcceptanceRun) bool {
		if !hasRes || r.ResultVersion != latestRes.ResultVersion {
			return false
		}
		if isArtifact {
			return r.ArtifactDigest != "" && r.ArtifactDigest == latestRes.ArtifactDigest
		}
		return r.Revision == latestRes.HeadRevision
	})
}

func loadCardAcceptanceRunsPageTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, after int64, limit int) (out []domain.CardAcceptanceRun, nextAfter int64, truncated bool, err error) {
	out = []domain.CardAcceptanceRun{}
	hasTbl, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasTbl {
		return out, 0, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid,`+cardAcceptanceRunCols+`
 FROM card_acceptance_runs WHERE request_id=? AND card_id=? AND rowid>? ORDER BY rowid ASC LIMIT ?`,
		requestID, cardID, after, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rows.Close() }()
	var cursor int64
	for rows.Next() {
		if len(out) == limit {
			nextAfter = cursor
			truncated = true
			break
		}
		var rowID int64
		r, scanErr := scanCardAcceptanceRunColumns(rows, []any{&rowID})
		if scanErr != nil {
			return nil, 0, false, scanErr
		}
		out = append(out, r)
		cursor = rowID
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	return out, nextAfter, truncated, nil
}

func lookupLatestCardResultVersionForRevisionTx(ctx context.Context, tx *sql.Tx, requestID, cardID, revision string) (int64, error) {
	var ver int64
	err := tx.QueryRowContext(ctx, `SELECT coalesce(max(result_version),0)
 FROM card_results WHERE request_id=? AND card_id=? AND head_revision=?`, requestID, cardID, revision).Scan(&ver)
	return ver, err
}

func buildCardAcceptanceOutcomesForRevision(
	criteria *domain.RequestAcceptanceCriteria,
	checks []domain.AcceptanceCheckSpec,
	runs []domain.CardAcceptanceRun,
	revision string,
	resultVersion int64,
) []domain.AcceptanceCheckOutcome {
	return buildCardAcceptanceOutcomesWithMatch(criteria, checks, runs, func(r domain.CardAcceptanceRun) bool {
		if r.Revision != revision {
			return false
		}
		if resultVersion > 0 {
			return r.ResultVersion == resultVersion
		}
		return true
	})
}

func (t *requestTx) readCardAcceptanceSnapshot(q RequestQuery) (domain.CardAcceptanceSnapshot, error) {
	if !t.request.UsesTaskResult() {
		return domain.CardAcceptanceSnapshot{}, domain.Conflict("per-card acceptance checks require task_result_v1 protocol")
	}
	if q.After < 0 {
		return domain.CardAcceptanceSnapshot{}, domain.Invalid("invalid request page")
	}
	c, err := t.card(t.CardID)
	if err != nil {
		return domain.CardAcceptanceSnapshot{}, err
	}
	isArtifact := c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact
	if q.Revision != "" {
		if isArtifact {
			return domain.CardAcceptanceSnapshot{}, domain.Invalid("revision filter is not supported for artifact cards")
		}
		if !validRevision(q.Revision) {
			return domain.CardAcceptanceSnapshot{}, domain.Invalid("canonical commit SHA required")
		}
	}
	criteria, err := loadRequestAcceptanceCriteriaTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID)
	if err != nil {
		return domain.CardAcceptanceSnapshot{}, err
	}
	allRuns, err := loadCardAcceptanceRunsTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return domain.CardAcceptanceSnapshot{}, err
	}
	runsLimit := normalizeChecksPageLimit(q.Limit)
	pagedRuns, nextAfter, truncated, err := loadCardAcceptanceRunsPageTx(t.ctx, t.tx, t.RequestID, c.ID, q.After, runsLimit)
	if err != nil {
		return domain.CardAcceptanceSnapshot{}, err
	}
	latestRes, hasRes, err := loadLatestCardResultTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return domain.CardAcceptanceSnapshot{}, err
	}
	snap := domain.CardAcceptanceSnapshot{
		RequestID:        t.RequestID,
		CardID:           c.ID,
		Criteria:         criteria,
		AcceptanceStatus: domain.AcceptanceStatusNotRequired,
		Outcomes:         []domain.AcceptanceCheckOutcome{},
		Runs:             pagedRuns,
		RunsNextAfter:    nextAfter,
		Truncated:        truncated,
	}
	var filteredResultVer int64
	if q.Revision != "" {
		snap.Revision = q.Revision
		if hasRes && latestRes.HeadRevision == q.Revision {
			filteredResultVer = latestRes.ResultVersion
		} else {
			filteredResultVer, err = lookupLatestCardResultVersionForRevisionTx(t.ctx, t.tx, t.RequestID, c.ID, q.Revision)
			if err != nil {
				return domain.CardAcceptanceSnapshot{}, err
			}
		}
		snap.ResultVersion = filteredResultVer
	} else if hasRes {
		snap.ResultVersion = latestRes.ResultVersion
		snap.Revision = latestRes.HeadRevision
	}
	checks := applicableCardAcceptanceChecks(criteria, c.Spec.EffectiveDeliverableKind())
	if len(checks) == 0 {
		return snap, nil
	}
	if q.Revision != "" {
		snap.Outcomes = buildCardAcceptanceOutcomesForRevision(criteria, checks, allRuns, q.Revision, filteredResultVer)
	} else {
		st, hasState, stErr := loadCardResultStateTx(t.ctx, t.tx, c.ID)
		if stErr != nil {
			return domain.CardAcceptanceSnapshot{}, stErr
		}
		eligible, elErr := cardResultEligibleForCurrentChecksTx(t.ctx, t.tx, c, st, hasState, latestRes, hasRes)
		if elErr != nil {
			return domain.CardAcceptanceSnapshot{}, elErr
		}
		snap.Outcomes = buildCardAcceptanceOutcomes(criteria, checks, allRuns, latestRes, eligible, isArtifact)
	}
	snap.AcceptanceStatus = summarizeAcceptanceOutcomes(snap.Outcomes)
	return snap, nil
}

func latestCardBlockIsAcceptanceCheckTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (eventID, checkState string, isAcc bool, err error) {
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return "", "", false, err
	}
	var blockSource string
	err = tx.QueryRowContext(ctx, `SELECT event_id, coalesce(json_extract(record,'$.block_source'),''), coalesce(json_extract(record,'$.check_state'),'')
 FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND coalesce(json_extract(record,'$.participant'),'')=?
 ORDER BY seq DESC LIMIT 1`, requestID, cardID).Scan(&eventID, &blockSource, &checkState)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return eventID, checkState, blockSource == domain.RequestBlockSourceAcceptanceCheck, nil
}

func (t *requestTx) validateCardRunChecksBlockFenceTx(cardID string) error {
	var blocked bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked'
)`, t.RequestID, cardID).Scan(&blocked); err != nil || !blocked {
		return err
	}
	_, _, isAcc, err := latestCardBlockIsAcceptanceCheckTx(t.ctx, t.tx, t.RequestID, cardID)
	if err != nil {
		return err
	}
	if !isAcc {
		return domain.Conflict("card is blocked for another workflow stage")
	}
	if t.Actor != domain.RequestOwner {
		return domain.Conflict("card is blocked by acceptance checks pending owner retry")
	}
	return nil
}

func releaseCardAcceptanceCheckBlockIfOwnerTx(ctx context.Context, tx *sql.Tx, requestID, cardID, actor, now, reason string) error {
	if actor != domain.RequestOwner {
		return nil
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked'
)`, requestID, cardID).Scan(&blocked); err != nil || !blocked {
		return err
	}
	evID, _, isAcc, err := latestCardBlockIsAcceptanceCheckTx(ctx, tx, requestID, cardID)
	if err != nil || !isAcc {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle'
 WHERE request_id=? AND participant=? AND phase='blocked'`, requestID, cardID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if err := supersedeCardAcceptanceBlockSignalsTx(ctx, tx, requestID, cardID, now, domain.NotificationSupersededBlockCleared); err != nil {
		return err
	}
	return recordAcceptanceBlockResolutionTx(ctx, tx, requestID, evID, cardID, now, actor, reason)
}

func supersedeCardAcceptanceBlockSignalsTx(ctx context.Context, tx *sql.Tx, requestID, cardID, now, reason string) error {
	prefix := "card_acceptance:" + cardID + ":%"
	if err := supersedeCardAcceptanceNotificationsTx(ctx, tx, requestID, cardID, prefix, now, reason); err != nil {
		return err
	}
	if err := supersedeCardAcceptanceCallbacksTx(ctx, tx, requestID, cardID, prefix, now, reason); err != nil {
		return err
	}
	return supersedeCardAcceptanceReactionsTx(ctx, tx, requestID, cardID, prefix, now, reason)
}

func supersedeCardAcceptanceNotificationsTx(ctx context.Context, tx *sql.Tx, requestID, cardID, prefix, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND (participant=? OR source_id LIKE ?) AND state='pending'`,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceAcceptanceCheck, cardID, prefix); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_notifications SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND (participant=? OR source_id LIKE ?)
   AND state IN ('delivering','unknown','queued') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceAcceptanceCheck, cardID, prefix)
	return err
}

func supersedeCardAcceptanceCallbacksTx(ctx context.Context, tx *sql.Tx, requestID, cardID, prefix, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND (participant=? OR source_id LIKE ?) AND state='pending'`,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceAcceptanceCheck, cardID, prefix); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_callbacks SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=? AND (participant=? OR source_id LIKE ?)
   AND state IN ('dispatching','unknown','accepted','processing') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceAcceptanceCheck, cardID, prefix)
	return err
}

func supersedeCardAcceptanceReactionsTx(ctx context.Context, tx *sql.Tx, requestID, cardID, prefix, now, reason string) error {
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=? AND (participant=? OR source_id LIKE ?) AND state IN ('pending','received')`,
		now, reason, now, requestID, domain.RequestBlockSourceAcceptanceCheck, cardID, prefix); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE block_reactions SET superseded_at=COALESCE(superseded_at,?), superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=? AND (participant=? OR source_id LIKE ?)
   AND state IN ('analyzing','unknown','recommended')
   AND (superseded_at IS NULL OR superseded_reason=?)`,
		now, reason, now, requestID, domain.RequestBlockSourceAcceptanceCheck, cardID, prefix, domain.BlockReactionSupersededBindingRevoked)
	return err
}

func cardHasActiveSubmittedArtifactCandidate(c domain.RequestCard) bool {
	return domain.CardReviewStage(c.State) &&
		(c.ReviewStatus == domain.CardReviewStatusPendingReview || c.ReviewStatus == domain.CardReviewStatusReverifyRequired)
}

func (t *requestTx) rejectAlreadyAcceptedCardRunChecksTx(c domain.RequestCard) error {
	if c.State == "done" {
		return domain.Conflict("card result is already accepted; request rework before re-running acceptance checks")
	}
	if st, hasSt, err := loadCardResultStateTx(t.ctx, t.tx, c.ID); err != nil {
		return err
	} else if hasSt && st.AcceptanceState == domain.CardAcceptanceStateAccepted {
		return domain.Conflict("card result is already accepted; request rework before re-running acceptance checks")
	}
	return nil
}

func (t *requestTx) validateCardRunChecks(in RequestInput, checksPolicy *AcceptanceCheckPolicy) (domain.RequestCard, domain.CardResult, RequestWorkspace, *domain.RequestAcceptanceCriteria, []domain.AcceptanceCheckSpec, error) {
	c, err := t.card(t.CardID)
	if err != nil {
		return domain.RequestCard{}, domain.CardResult{}, RequestWorkspace{}, nil, nil, err
	}
	kind := c.Spec.EffectiveDeliverableKind()
	criteria, checks, err := t.validateCardRunChecksCriteria(in, kind, checksPolicy)
	if err != nil {
		return domain.RequestCard{}, domain.CardResult{}, RequestWorkspace{}, nil, nil, err
	}
	if err := t.validateCardRunChecksFences(c); err != nil {
		return domain.RequestCard{}, domain.CardResult{}, RequestWorkspace{}, nil, nil, err
	}
	latest, cardWS, err := t.validateCardRunChecksCandidate(c, kind, in)
	if err != nil {
		return domain.RequestCard{}, domain.CardResult{}, RequestWorkspace{}, nil, nil, err
	}
	return c, latest, cardWS, criteria, checks, nil
}

func (t *requestTx) validateCardRunChecksFences(c domain.RequestCard) error {
	if err := t.checkCardActiveWorkflowFencesTx(c.ID); err != nil {
		return err
	}
	if err := t.validateCardRunChecksBlockFenceTx(c.ID); err != nil {
		return err
	}
	return t.rejectAlreadyAcceptedCardRunChecksTx(c)
}

func (t *requestTx) validateCardRunChecksCandidate(c domain.RequestCard, kind string, in RequestInput) (domain.CardResult, RequestWorkspace, error) {
	latest, hasRes, err := loadLatestCardResultTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return domain.CardResult{}, RequestWorkspace{}, err
	}
	if in.ExpectedResultVersion < 0 {
		return domain.CardResult{}, RequestWorkspace{}, domain.Invalid("expected_result_version must be a positive integer")
	}
	if in.ExpectedResultVersion > 0 && (!hasRes || latest.ResultVersion != in.ExpectedResultVersion) {
		return domain.CardResult{}, RequestWorkspace{}, domain.Conflict("expected_result_version does not match card's current candidate result version")
	}
	if kind == domain.DeliverableKindArtifact {
		if !hasRes || latest.DeliverableKind != domain.DeliverableKindArtifact || latest.ArtifactDigest == "" || !cardHasActiveSubmittedArtifactCandidate(c) {
			return domain.CardResult{}, RequestWorkspace{}, domain.Conflict("card has no active submitted artifact candidate result")
		}
		if err := t.verifyCardCheckDependencyPinsTx(c, latest); err != nil {
			return domain.CardResult{}, RequestWorkspace{}, err
		}
		return latest, RequestWorkspace{}, nil
	}
	cardWS, hasWS, err := loadCardWorkspace(t.ctx, t.tx, c.ID)
	if err != nil {
		return domain.CardResult{}, RequestWorkspace{}, err
	}
	if !hasWS || cardWS.State != RequestWorkspaceReady {
		return domain.CardResult{}, RequestWorkspace{}, domain.Conflict("card workspace is not ready")
	}
	if !hasRes || latest.HeadRevision != in.Revision || c.Revision != in.Revision {
		return domain.CardResult{}, RequestWorkspace{}, domain.Conflict("card revision must match latest submitted candidate result")
	}
	if err := t.verifyCardCheckDependencyPinsTx(c, latest); err != nil {
		return domain.CardResult{}, RequestWorkspace{}, err
	}
	return latest, cardWS, nil
}

func (t *requestTx) verifyCardCheckDependencyPinsTx(c domain.RequestCard, latest domain.CardResult) error {
	if len(c.DependsOn) == 0 {
		return nil
	}
	curDeps, err := snapshotAcceptedDependencyResultsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
	if err != nil {
		return err
	}
	if !slices.Equal(latest.Dependencies, curDeps) {
		return domain.Conflict("card dependencies changed since candidate submission; request rework before running checks")
	}
	return nil
}

func (t *requestTx) validateCardRunChecksCriteria(in RequestInput, deliverableKind string, checksPolicy *AcceptanceCheckPolicy) (*domain.RequestAcceptanceCriteria, []domain.AcceptanceCheckSpec, error) {
	if !t.request.UsesTaskResult() {
		return nil, nil, domain.Conflict("per-card acceptance checks require task_result_v1 protocol")
	}
	if t.request.State != "in_progress" {
		return nil, nil, domain.Conflict("request must be in progress")
	}
	if deliverableKind == domain.DeliverableKindArtifact {
		if in.Revision != "" {
			return nil, nil, domain.Invalid("artifact card acceptance checks must omit git revision")
		}
	} else if !validRevision(in.Revision) {
		return nil, nil, domain.Invalid("exact revision required")
	}
	if checksPolicy != nil && checksPolicy.Unavailable {
		return nil, nil, domain.Conflict("trusted delivery_checks worker is not configured for project")
	}
	criteria, err := loadRequestAcceptanceCriteriaTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	checks := applicableCardAcceptanceChecks(criteria, deliverableKind)
	if len(checks) == 0 {
		if deliverableKind == domain.DeliverableKindArtifact {
			return nil, nil, domain.Conflict("request has no configured artifact acceptance checks")
		}
		return nil, nil, domain.Conflict("request has no configured acceptance checks")
	}
	if checksPolicy != nil {
		for _, chk := range checks {
			if !checksPolicy.Profiles[chk.Profile] {
				return nil, nil, domain.Conflict(fmt.Sprintf("acceptance check profile %q is not configured for project", chk.Profile))
			}
		}
	}
	return criteria, checks, nil
}

func (t *requestTx) planCardRunChecksAction(in RequestInput, projectRoot string, checksPolicy *AcceptanceCheckPolicy) (RequestMutationPlan, error) {
	c, _, cardWS, _, _, err := t.validateCardRunChecks(in, checksPolicy)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact {
		return RequestMutationPlan{
			NeedsWorkspaceOp: false,
			Action:           "card-run-checks",
			ProjectID:        t.request.ProjectID,
			ProjectRoot:      projectRoot,
			CardID:           c.ID,
		}, nil
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp:  true,
		Action:            "card-run-checks",
		ProjectID:         t.request.ProjectID,
		ProjectRoot:       projectRoot,
		CardID:            c.ID,
		Workspace:         cardWS,
		EffectiveRevision: in.Revision,
		CloseCards:        []domain.VerifiedCard{{CardID: c.ID, Version: c.Version, Revision: in.Revision}},
	}, nil
}

func (t *requestTx) runCardChecks(in RequestInput, guard *RequestCommitGuard) ([]domain.CardAcceptanceRun, error) {
	var checksPolicy *AcceptanceCheckPolicy
	if guard != nil {
		checksPolicy = guard.AcceptancePolicy
	}
	c, latest, _, criteria, checks, err := t.validateCardRunChecks(in, checksPolicy)
	if err != nil {
		return nil, err
	}
	isArtifact := c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact
	if !isArtifact && guard != nil && len(guard.ExpectedCloseCards) > 0 {
		exp := []domain.VerifiedCard{{CardID: c.ID, Version: c.Version, Revision: in.Revision}}
		if !slices.Equal(exp, guard.ExpectedCloseCards) {
			return nil, domain.Conflict("card changed during revision verification")
		}
	}
	out := make([]domain.CardAcceptanceRun, 0, len(checks))
	for _, chk := range checks {
		var maxAttempt int
		if err := t.tx.QueryRowContext(t.ctx, `SELECT coalesce(max(attempt),0)
 FROM card_acceptance_runs WHERE card_id=? AND result_version=? AND check_id=?`, c.ID, latest.ResultVersion, chk.ID).Scan(&maxAttempt); err != nil {
			return nil, err
		}
		digest := ""
		if checksPolicy != nil {
			digest = checksPolicy.ProfileDigests[chk.Profile]
		}
		runRev := in.Revision
		runArtDigest := ""
		if isArtifact {
			runRev = ""
			runArtDigest = latest.ArtifactDigest
		}
		run := domain.CardAcceptanceRun{
			ID:              uuid.NewV4().String(),
			RequestID:       t.RequestID,
			CardID:          c.ID,
			ResultVersion:   latest.ResultVersion,
			ProjectID:       t.request.ProjectID,
			CriteriaVersion: criteria.Version,
			CheckID:         chk.ID,
			VerifierProfile: chk.Profile,
			ConfigDigest:    digest,
			Revision:        runRev,
			ArtifactDigest:  runArtDigest,
			State:           domain.AcceptanceCheckQueued,
			Attempt:         maxAttempt + 1,
			CreatedAt:       t.now,
		}
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE card_acceptance_runs
 SET superseded_by=?
 WHERE card_id=? AND check_id=? AND superseded_by=''`, run.ID, c.ID, chk.ID); err != nil {
			return nil, err
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_acceptance_runs(
 id,request_id,card_id,result_version,project_id,criteria_version,check_id,verifier_profile,verifier_config_digest,
 revision,artifact_digest,state,attempt,claim,summary,exit_code,started_at,finished_at,superseded_by,created_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,'queued',?,'','',NULL,'','','',?)`,
			run.ID, run.RequestID, run.CardID, run.ResultVersion, run.ProjectID, run.CriteriaVersion,
			run.CheckID, run.VerifierProfile, run.ConfigDigest, run.Revision, run.ArtifactDigest, run.Attempt, run.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	if err := supersedeCardAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, c.ID, t.now, "acceptance_checks_superseded"); err != nil {
		return nil, err
	}
	if err := releaseCardAcceptanceCheckBlockIfOwnerTx(t.ctx, t.tx, t.RequestID, c.ID, t.Actor, t.now, "owner_card_run_checks"); err != nil {
		return nil, err
	}
	return out, nil
}

type cardAcceptanceCandidate struct {
	run         domain.CardAcceptanceRun
	checkKind   domain.AcceptanceCheckKind
	checkSource domain.AcceptanceCheckSource
	projectRoot string
}

func loadQueuedCardAcceptanceCheckByIDTx(ctx context.Context, tx *sql.Tx, runID string) (*cardAcceptanceCandidate, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+cardAcceptanceRunCols+` FROM card_acceptance_runs WHERE id=? AND state='queued' AND superseded_by=''`, runID)
	run, err := scanCardAcceptanceRunRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var projRoot string
	if err := tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", run.ProjectID).Scan(&projRoot); err != nil {
		return nil, err
	}
	kind := domain.AcceptanceCheckKindIntegration
	source := domain.AcceptanceCheckSourceTrustedVerifier
	criteria, cErr := loadRequestAcceptanceCriteriaTx(ctx, tx, run.RequestID, run.ProjectID)
	if cErr != nil {
		return nil, cErr
	}
	if criteria != nil {
		for _, chk := range criteria.Checks {
			if chk.ID == run.CheckID {
				kind = chk.Kind
				source = chk.Source
				break
			}
		}
	}
	return &cardAcceptanceCandidate{
		run:         run,
		checkKind:   kind,
		checkSource: source,
		projectRoot: projRoot,
	}, nil
}

func isExpectedStaleConflict(err error) bool {
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	var dErr *domain.Error
	return errors.As(err, &dErr) && (dErr.Code == "conflict" || dErr.Code == "not_found")
}

func validateCardCheckCandidateFreshTx(
	ctx context.Context,
	tx *sql.Tx,
	cand *cardAcceptanceCandidate,
) (domain.CardResult, RequestWorkspace, bool, error) {
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", cand.run.RequestID, cand.run.CardID))
	if err != nil {
		if isExpectedStaleConflict(err) {
			return domain.CardResult{}, RequestWorkspace{}, false, nil
		}
		return domain.CardResult{}, RequestWorkspace{}, false, err
	}
	latest, hasRes, err := loadLatestCardResultTx(ctx, tx, cand.run.RequestID, cand.run.CardID)
	if err != nil {
		return domain.CardResult{}, RequestWorkspace{}, false, err
	}
	if !hasRes {
		return domain.CardResult{}, RequestWorkspace{}, false, nil
	}
	curDeps, depErr := snapshotAcceptedDependencyResultsTx(ctx, tx, cand.run.RequestID, card.DependsOn)
	if depErr != nil {
		if isExpectedStaleConflict(depErr) {
			return domain.CardResult{}, RequestWorkspace{}, false, nil
		}
		return domain.CardResult{}, RequestWorkspace{}, false, depErr
	}
	if !slices.Equal(latest.Dependencies, curDeps) {
		return domain.CardResult{}, RequestWorkspace{}, false, nil
	}
	if cand.run.ArtifactDigest != "" {
		if !cardHasActiveSubmittedArtifactCandidate(card) || latest.DeliverableKind != domain.DeliverableKindArtifact || latest.ResultVersion != cand.run.ResultVersion || latest.ArtifactDigest != cand.run.ArtifactDigest {
			return domain.CardResult{}, RequestWorkspace{}, false, nil
		}
		reqWS, hasReqWS, wsErr := loadRequestWorkspace(ctx, tx, cand.run.RequestID)
		if wsErr != nil {
			return domain.CardResult{}, RequestWorkspace{}, false, wsErr
		}
		if !hasReqWS {
			reqWS = RequestWorkspace{}
		}
		return latest, reqWS, true, nil
	}
	cardWS, hasWS, err := loadCardWorkspace(ctx, tx, cand.run.CardID)
	if err != nil {
		return domain.CardResult{}, RequestWorkspace{}, false, err
	}
	fresh := hasWS && cardWS.State == RequestWorkspaceReady && latest.ResultVersion == cand.run.ResultVersion && latest.HeadRevision == cand.run.Revision && card.Revision == cand.run.Revision
	return latest, cardWS, fresh, nil
}

func claimCardAcceptanceCheckCandidateTx(ctx context.Context, tx *sql.Tx, projectID string, cand *cardAcceptanceCandidate, now string) (*ClaimedAcceptanceCheck, bool, error) {
	latest, cardWS, fresh, err := validateCardCheckCandidateFreshTx(ctx, tx, cand)
	if err != nil {
		return nil, false, err
	}
	if !fresh {
		if _, err := tx.ExecContext(ctx, `UPDATE card_acceptance_runs
 SET state='cancelled', summary='card candidate changed before check execution', finished_at=?
 WHERE id=? AND state='queued'`, now, cand.run.ID); err != nil {
			return nil, false, err
		}
		if stillActive, aErr := hasActiveCardAcceptanceChecksTx(ctx, tx, cand.run.CardID); aErr != nil {
			return nil, false, aErr
		} else if !stillActive {
			fs, fErr := inspectHandoffStateTx(ctx, tx, cand.run.RequestID)
			if fErr != nil {
				return nil, false, fErr
			}
			if fs.needsDoneWake() {
				if err := wakeCoordinatorForCardReviewTx(ctx, tx, cand.run.RequestID); err != nil {
					return nil, false, err
				}
			}
		}
		return nil, true, nil
	}
	claim := uuid.NewV4().String()
	res, err := tx.ExecContext(ctx, `UPDATE card_acceptance_runs
 SET state='running', claim=?, started_at=?
 WHERE id=? AND state='queued' AND superseded_by=''`, claim, now, cand.run.ID)
	if err != nil {
		return nil, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE acp_request_queue SET served=1,last_turn="+nextProjectQueueTurnSQL+" WHERE request_id=?", projectID, projectID, cand.run.RequestID); err != nil {
		return nil, false, err
	}
	claimed := &ClaimedAcceptanceCheck{
		Run: domain.AcceptanceCheckRun{
			ID:              cand.run.ID,
			RequestID:       cand.run.RequestID,
			ProjectID:       cand.run.ProjectID,
			Attempt:         cand.run.Attempt,
			CriteriaVersion: cand.run.CriteriaVersion,
			CheckID:         cand.run.CheckID,
			Kind:            cand.checkKind,
			Source:          cand.checkSource,
			Profile:         cand.run.VerifierProfile,
			ConfigDigest:    cand.run.ConfigDigest,
			Revision:        cand.run.Revision,
			State:           domain.AcceptanceCheckRunning,
			CreatedAt:       cand.run.CreatedAt,
			StartedAt:       now,
		},
		CardID:        cand.run.CardID,
		ResultVersion: cand.run.ResultVersion,
		ProjectID:     cand.run.ProjectID,
		ProjectRoot:   cand.projectRoot,
		Workspace:     cardWS,
		Claim:         claim,
	}
	if cand.run.ArtifactDigest != "" {
		claimed.ArtifactID = latest.ArtifactID
		claimed.ArtifactDigest = latest.ArtifactDigest
		claimed.ArtifactMediaType = latest.ArtifactMediaType
		claimed.ArtifactContent = latest.ArtifactContent
	}
	return claimed, false, nil
}

func verifyPassedCardCheckInputsStillValidTx(ctx context.Context, tx *sql.Tx, run domain.CardAcceptanceRun) (bool, error) {
	var reqState string
	var archived bool
	if err := tx.QueryRowContext(ctx, `SELECT json_extract(r.record,'$.state'), p.archived
 FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id=?`, run.RequestID).Scan(&reqState, &archived); err != nil {
		return false, err
	}
	if archived || reqState != "in_progress" {
		return false, nil
	}
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", run.RequestID, run.CardID))
	if err != nil {
		if isExpectedStaleConflict(err) {
			return false, nil
		}
		return false, err
	}
	latest, ok, err := cardCheckCandidateStillMatchesTx(ctx, tx, run, card)
	if err != nil || !ok {
		return false, err
	}
	curDeps, depErr := snapshotAcceptedDependencyResultsTx(ctx, tx, run.RequestID, card.DependsOn)
	if depErr != nil {
		if isExpectedStaleConflict(depErr) {
			return false, nil
		}
		return false, depErr
	}
	return slices.Equal(latest.Dependencies, curDeps), nil
}

func cardCheckCandidateStillMatchesTx(ctx context.Context, tx *sql.Tx, run domain.CardAcceptanceRun, card domain.RequestCard) (domain.CardResult, bool, error) {
	latest, hasRes, err := loadLatestCardResultTx(ctx, tx, run.RequestID, run.CardID)
	if err != nil || !hasRes {
		return domain.CardResult{}, false, err
	}
	if run.ArtifactDigest != "" {
		ok := cardHasActiveSubmittedArtifactCandidate(card) &&
			latest.DeliverableKind == domain.DeliverableKindArtifact &&
			latest.ResultVersion == run.ResultVersion &&
			latest.ArtifactDigest == run.ArtifactDigest
		return latest, ok, nil
	}
	cardWS, hasWS, err := loadCardWorkspace(ctx, tx, run.CardID)
	if err != nil || !hasWS || cardWS.State != RequestWorkspaceReady {
		return domain.CardResult{}, false, err
	}
	ok := latest.ResultVersion == run.ResultVersion && latest.HeadRevision == run.Revision && card.Revision == run.Revision
	return latest, ok, nil
}

func cancelCardQueuedSiblingChecksTx(ctx context.Context, tx *sql.Tx, cardID string, resultVersion int64, reason, now string) error {
	_, err := tx.ExecContext(ctx, `UPDATE card_acceptance_runs
 SET state='cancelled', claim='', summary=?, finished_at=?
 WHERE card_id=? AND result_version=? AND state='queued' AND superseded_by=''`,
		reason, now, cardID, resultVersion)
	return err
}

func insertCardAcceptanceBlockedEventTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	run domain.CardAcceptanceRun,
	state domain.AcceptanceCheckRunState,
	now string,
) error {
	eventID := uuid.NewV4().String()
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		EventID:       eventID,
		Kind:          domain.RequestEventWorkBlocked,
		RequestID:     run.RequestID,
		ProjectID:     run.ProjectID,
		OccurredAt:    now,
		CardID:        run.CardID,
		ResultVersion: run.ResultVersion,
		BlockSource:   domain.RequestBlockSourceAcceptanceCheck,
		Participant:   run.CardID,
		CheckRunID:    run.ID,
		CheckState:    string(state),
	}); err != nil {
		return err
	}
	sourceID := cardAcceptanceSourceID(run.CardID, run.ID, string(state))
	if err := materializeNotificationForActiveBindingTx(ctx, tx, run.RequestID, now, notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: run.CardID,
		EventID:     eventID,
	}); err != nil {
		return err
	}
	if err := materializeCallbackForActiveBindingTx(ctx, tx, clients, run.RequestID, now, callbackCandidate{
		Kind:        domain.CallbackKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: run.CardID,
		EventID:     eventID,
	}); err != nil {
		return err
	}
	return materializeBlockReactionsForActiveBindingsTx(ctx, tx, run.RequestID, now, blockReactionCandidate{
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: run.CardID,
		EventID:     eventID,
	})
}

func applyCardCheckOutcomeSideEffectsTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, run domain.CardAcceptanceRun, now string) error {
	if run.State == domain.AcceptanceCheckFailed {
		cancelReason := fmt.Sprintf("cancelled because required check %s failed", run.CheckID)
		if err := cancelCardQueuedSiblingChecksTx(ctx, tx, run.CardID, run.ResultVersion, cancelReason, now); err != nil {
			return err
		}
		notice := fmt.Sprintf("Card %s acceptance check %s (%s) failed: %s", run.CardID, run.CheckID, run.ID, run.Summary)
		if err := postReviewOwnerNotice(ctx, tx, run.RequestID, now, notice); err != nil {
			return err
		}
		return wakeCoordinatorForCardReviewTx(ctx, tx, run.RequestID)
	}
	if run.State.IsBlocking() {
		cancelReason := fmt.Sprintf("cancelled because required check %s stopped (%s)", run.CheckID, run.State)
		if err := cancelCardQueuedSiblingChecksTx(ctx, tx, run.CardID, run.ResultVersion, cancelReason, now); err != nil {
			return err
		}
		if err := blockCardReviewAssignmentTx(ctx, tx, run.RequestID, run.CardID); err != nil {
			return err
		}
		notice := fmt.Sprintf("Card %s acceptance check %s (%s) stopped (%s): %s", run.CardID, run.CheckID, run.ID, run.State, run.Summary)
		if err := postReviewOwnerNotice(ctx, tx, run.RequestID, now, notice); err != nil {
			return err
		}
		return insertCardAcceptanceBlockedEventTx(ctx, tx, clients, run, run.State, now)
	}
	if run.State == domain.AcceptanceCheckPassed {
		stillActive, err := hasActiveCardAcceptanceChecksTx(ctx, tx, run.CardID)
		if err != nil {
			return err
		}
		if !stillActive {
			return wakeCoordinatorForCardReviewTx(ctx, tx, run.RequestID)
		}
	}
	return nil
}

func resolveCardCheckEffectiveFinishTx(ctx context.Context, tx *sql.Tx, run domain.CardAcceptanceRun, finish AcceptanceCheckFinish) (domain.AcceptanceCheckRunState, string, error) {
	valid, err := verifyPassedCardCheckInputsStillValidTx(ctx, tx, run)
	if err != nil {
		return "", "", err
	}
	if !valid {
		return domain.CardAcceptanceCheckCancelled, "card candidate or dependency inputs changed during check execution", nil
	}
	return finish.State, finish.Summary, nil
}

// FinishCardAcceptanceCheck atomically commits the outcome of one running
// per-card acceptance check under strict claim + superseded fencing, cancels
// remaining queued sibling checks on blocking failure so no check hangs in
// queued, blocks ONLY that card, and wakes the coordinator once all checks pass.
func (s *Store) FinishCardAcceptanceCheck(ctx context.Context, claimed *ClaimedAcceptanceCheck, finish AcceptanceCheckFinish) (domain.CardAcceptanceRun, error) {
	if claimed == nil || claimed.CardID == "" || claimed.Claim == "" {
		return domain.CardAcceptanceRun{}, ErrAcceptanceCheckClaimMismatch
	}
	if !domain.ValidAcceptanceCheckRunState(finish.State) || finish.State.IsActive() {
		return domain.CardAcceptanceRun{}, domain.Invalid("terminal acceptance check state required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.CardAcceptanceRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var storedClaim string
	row := tx.QueryRowContext(ctx, `SELECT `+cardAcceptanceRunCols+`, claim FROM card_acceptance_runs WHERE id=?`, claimed.Run.ID)
	run, err := scanCardAcceptanceRunRowWithClaim(row, &storedClaim)
	if errors.Is(err, sql.ErrNoRows) || run.State != domain.AcceptanceCheckRunning || storedClaim != claimed.Claim || run.SupersededBy != "" {
		return domain.CardAcceptanceRun{}, ErrAcceptanceCheckClaimMismatch
	}
	if err != nil {
		return domain.CardAcceptanceRun{}, err
	}
	effectiveState, effectiveSummary, err := resolveCardCheckEffectiveFinishTx(ctx, tx, run, finish)
	if err != nil {
		return domain.CardAcceptanceRun{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var exitCode any
	if finish.ExitCode != nil {
		exitCode = *finish.ExitCode
	}
	res, err := tx.ExecContext(ctx, `UPDATE card_acceptance_runs
 SET state=?, claim='', summary=?, exit_code=?, finished_at=?
 WHERE id=? AND claim=? AND state='running' AND superseded_by=''`,
		string(effectiveState), effectiveSummary, exitCode, now, run.ID, claimed.Claim)
	if err != nil {
		return domain.CardAcceptanceRun{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.CardAcceptanceRun{}, ErrAcceptanceCheckClaimMismatch
	}
	run.State = effectiveState
	run.Summary = effectiveSummary
	run.ExitCode = finish.ExitCode
	run.FinishedAt = now

	if err := applyCardCheckOutcomeSideEffectsTx(ctx, tx, s.callbackClients, run, now); err != nil {
		return domain.CardAcceptanceRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.CardAcceptanceRun{}, err
	}
	s.deleteClaimRepo(claimed.Claim)
	return run, nil
}

func scanCardAcceptanceRunRowWithClaim(scanner interface{ Scan(dest ...any) error }, claimOut *string) (domain.CardAcceptanceRun, error) {
	return scanCardAcceptanceRunColumns(scanner, nil, claimOut)
}

func recoverCardAcceptanceChecksTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry) error {
	hasTbl, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasTbl {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+cardAcceptanceRunCols+` FROM card_acceptance_runs WHERE state='running' ORDER BY rowid`)
	if err != nil {
		return err
	}
	var running []domain.CardAcceptanceRun
	for rows.Next() {
		r, err := scanCardAcceptanceRunRow(rows)
		if err != nil {
			_ = rows.Close()
			return err
		}
		running = append(running, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, r := range running {
		if _, err := tx.ExecContext(ctx, `UPDATE card_acceptance_runs
 SET state='interrupted', claim='', summary='card acceptance check interrupted by daemon restart', finished_at=?
 WHERE id=? AND state='running'`, now, r.ID); err != nil {
			return err
		}
		if err := cancelCardQueuedSiblingChecksTx(ctx, tx, r.CardID, r.ResultVersion, "cancelled after daemon restart interrupted sibling check "+r.CheckID, now); err != nil {
			return err
		}
		if err := blockCardReviewAssignmentTx(ctx, tx, r.RequestID, r.CardID); err != nil {
			return err
		}
		if err := insertCardAcceptanceBlockedEventTx(ctx, tx, clients, r, domain.AcceptanceCheckInterrupted, now); err != nil {
			return err
		}
	}
	return nil
}

func reconcileUnservicedCardAcceptanceChecksTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, servicedProjects map[string]bool) error {
	hasTbl, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasTbl {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+cardAcceptanceRunCols+` FROM card_acceptance_runs WHERE state='queued' AND superseded_by='' ORDER BY rowid`)
	if err != nil {
		return err
	}
	var queued []domain.CardAcceptanceRun
	for rows.Next() {
		r, err := scanCardAcceptanceRunRow(rows)
		if err != nil {
			_ = rows.Close()
			return err
		}
		if servicedProjects[r.ProjectID] {
			continue
		}
		queued = append(queued, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	type cardVerKey struct {
		cardID        string
		resultVersion int64
	}
	var groupOrder []cardVerKey
	groups := make(map[cardVerKey][]domain.CardAcceptanceRun)
	for _, r := range queued {
		k := cardVerKey{cardID: r.CardID, resultVersion: r.ResultVersion}
		if _, seen := groups[k]; !seen {
			groupOrder = append(groupOrder, k)
		}
		groups[k] = append(groups[k], r)
	}
	for _, k := range groupOrder {
		runs := groups[k]
		for _, r := range runs {
			if _, err := tx.ExecContext(ctx, `UPDATE card_acceptance_runs
 SET state='unavailable', summary='trusted delivery_checks worker is not configured for project on daemon startup', finished_at=?
 WHERE id=? AND state='queued'`, now, r.ID); err != nil {
				return err
			}
		}
		// Emit exactly one authoritative block event and alert set per (card_id, result_version)
		// after all queued sibling runs for that result version have settled.
		auth := runs[len(runs)-1]
		if err := blockCardReviewAssignmentTx(ctx, tx, auth.RequestID, auth.CardID); err != nil {
			return err
		}
		if err := insertCardAcceptanceBlockedEventTx(ctx, tx, clients, auth, domain.AcceptanceCheckUnavailable, now); err != nil {
			return err
		}
	}
	return nil
}

func taskResultOutcomeSeverityRank(status string) int {
	switch status {
	case string(domain.AcceptanceCheckPassed):
		return 1
	case "missing", "stale_revision", string(domain.AcceptanceCheckCancelled):
		return 2
	case string(domain.AcceptanceCheckFailed):
		return 3
	case string(domain.AcceptanceCheckQueued), string(domain.AcceptanceCheckRunning):
		return 5
	default:
		return 4
	}
}

func cardResultEligibleForCurrentChecksTx(
	ctx context.Context,
	tx *sql.Tx,
	c domain.RequestCard,
	st domain.CardResultState,
	hasState bool,
	res domain.CardResult,
	hasRes bool,
) (bool, error) {
	if !hasRes {
		return false, nil
	}
	if c.State == "done" {
		return true, nil
	}
	if c.State == "planned" || c.State == "development" {
		return false, nil
	}
	if c.ReviewStatus == domain.CardReviewStatusReworkRequested || c.ReviewStatus == domain.CardReviewStatusReverifyRequired {
		return false, nil
	}
	if hasState && (st.AcceptanceState == domain.CardAcceptanceStateReworkRequested || st.AcceptanceState == domain.CardAcceptanceStateReverifyRequired) {
		return false, nil
	}
	if len(c.DependsOn) > 0 {
		curDeps, err := snapshotAcceptedDependencyResultsTx(ctx, tx, c.RequestID, c.DependsOn)
		if err != nil {
			if isExpectedStaleConflict(err) {
				return false, nil
			}
			return false, err
		}
		if !slices.Equal(res.Dependencies, curDeps) {
			return false, nil
		}
	}
	return true, nil
}

func cardAcceptanceOutcomesForEvalTx(
	ctx context.Context,
	tx *sql.Tx,
	criteria *domain.RequestAcceptanceCriteria,
	card domain.RequestCard,
	revisionFilter string,
) ([]domain.AcceptanceCheckOutcome, error) {
	isArtifact := card.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact
	checks := applicableCardAcceptanceChecks(criteria, card.Spec.EffectiveDeliverableKind())
	if len(checks) == 0 {
		return nil, nil
	}
	if revisionFilter != "" && isArtifact {
		return nil, nil
	}
	runs, err := loadCardAcceptanceRunsTx(ctx, tx, card.RequestID, card.ID)
	if err != nil {
		return nil, err
	}
	if revisionFilter != "" {
		ver, err := lookupLatestCardResultVersionForRevisionTx(ctx, tx, card.RequestID, card.ID, revisionFilter)
		if err != nil || ver == 0 {
			return nil, err
		}
		return buildCardAcceptanceOutcomesForRevision(criteria, checks, runs, revisionFilter, ver), nil
	}
	state, hasState, err := loadCardResultStateTx(ctx, tx, card.ID)
	if err != nil {
		return nil, err
	}
	targetVer := int64(0)
	if hasState {
		if state.AcceptedResultVersion > 0 {
			targetVer = state.AcceptedResultVersion
		} else {
			targetVer = state.LatestResultVersion
		}
	}
	var targetRes domain.CardResult
	var hasRes bool
	if targetVer > 0 {
		targetRes, hasRes, err = loadCardResultByVersionTx(ctx, tx, card.RequestID, card.ID, targetVer)
		if err != nil {
			return nil, err
		}
	}
	eligible, err := cardResultEligibleForCurrentChecksTx(ctx, tx, card, state, hasState, targetRes, hasRes)
	if err != nil {
		return nil, err
	}
	return buildCardAcceptanceOutcomes(criteria, checks, runs, targetRes, eligible, isArtifact), nil
}

func loadRequestCardsOrderedTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.RequestCard, error) {
	rows, err := tx.QueryContext(ctx, "SELECT record FROM request_cards WHERE request_id=? ORDER BY id ASC", requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cards []domain.RequestCard
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var c domain.RequestCard
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		cards = append(cards, c)
	}
	return cards, rows.Err()
}

func missingOutcomesForCriteria(criteria *domain.RequestAcceptanceCriteria) []domain.AcceptanceCheckOutcome {
	outcomes := make([]domain.AcceptanceCheckOutcome, 0, len(criteria.Checks))
	for _, spec := range criteria.Checks {
		outcomes = append(outcomes, domain.AcceptanceCheckOutcome{
			CheckID: spec.ID, Kind: spec.Kind, Source: spec.Source, Profile: spec.Profile, Status: "missing",
		})
	}
	return outcomes
}

func evaluateTaskResultRequestAcceptanceTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	revisionFilter string,
) (*domain.RequestAcceptanceCriteria, domain.RequestAcceptanceStatus, []domain.AcceptanceCheckOutcome, error) {
	criteria, err := loadRequestAcceptanceCriteriaTx(ctx, tx, req.ID, req.ProjectID)
	if err != nil {
		return nil, "", nil, err
	}
	if criteria == nil || len(criteria.Checks) == 0 {
		return nil, domain.AcceptanceStatusNotRequired, []domain.AcceptanceCheckOutcome{}, nil
	}
	cards, err := loadRequestCardsOrderedTx(ctx, tx, req.ID)
	if err != nil {
		return nil, "", nil, err
	}
	if len(cards) == 0 {
		outcomes := missingOutcomesForCriteria(criteria)
		return criteria, summarizeAcceptanceOutcomes(outcomes), outcomes, nil
	}
	byCheck := make(map[string]domain.AcceptanceCheckOutcome, len(criteria.Checks))
	for _, c := range cards {
		cardOuts, err := cardAcceptanceOutcomesForEvalTx(ctx, tx, criteria, c, revisionFilter)
		if err != nil {
			return nil, "", nil, err
		}
		for _, out := range cardOuts {
			cur, exists := byCheck[out.CheckID]
			if !exists || taskResultOutcomeSeverityRank(out.Status) >= taskResultOutcomeSeverityRank(cur.Status) {
				byCheck[out.CheckID] = out
			}
		}
	}
	outcomes := make([]domain.AcceptanceCheckOutcome, 0, len(byCheck))
	for _, spec := range criteria.Checks {
		if out, ok := byCheck[spec.ID]; ok {
			outcomes = append(outcomes, out)
		}
	}
	if len(outcomes) == 0 {
		if revisionFilter != "" {
			outcomes = missingOutcomesForCriteria(criteria)
			return criteria, summarizeAcceptanceOutcomes(outcomes), outcomes, nil
		}
		return criteria, domain.AcceptanceStatusNotRequired, outcomes, nil
	}
	return criteria, summarizeAcceptanceOutcomes(outcomes), outcomes, nil
}
