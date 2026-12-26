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

// ErrAcceptanceCheckClaimMismatch reports that an in-flight acceptance check
// claim was already finished, recovered, or superseded before completion could
// be persisted.
var ErrAcceptanceCheckClaimMismatch = errors.New("acceptance check claim no longer active")

// ClaimedAcceptanceCheck holds all durable inputs needed by the daemon worker
// to execute one isolated trusted acceptance check against a pinned revision.
type ClaimedAcceptanceCheck struct {
	Run         domain.AcceptanceCheckRun
	ProjectID   string
	ProjectRoot string
	Workspace   RequestWorkspace
	Claim       string
}

// AcceptanceCheckFinish carries the parsed outcome of a claimed isolated check
// execution back into the store.
type AcceptanceCheckFinish struct {
	State    domain.AcceptanceCheckRunState
	ExitCode *int
	Summary  string
}

func migrateAcceptanceChecksV39(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 39 {
		if _, err := tx.ExecContext(ctx, acceptanceChecksSchema); err != nil {
			return fmt.Errorf("upgrade acceptance checks schema v39: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,project_id,version,criteria_json,created_at FROM request_acceptance_criteria LIMIT 0",
		"SELECT id,request_id,project_id,run_group_id,attempt,criteria_version,check_id,kind,source,profile,revision,cards_json,state,claim,superseded_by,record FROM request_acceptance_runs LIMIT 0",
		"SELECT id,request_id,project_id,criteria_version,check_id,revision,record FROM request_acceptance_waivers LIMIT 0",
	}, "invalid acceptance checks v39 schema")
}

func loadProjectAcceptanceChecksTx(ctx context.Context, tx *sql.Tx, projectID string) ([]domain.AcceptanceCheckSpec, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM projects WHERE id=?", projectID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err != nil {
		return nil, err
	}
	var proj domain.Project
	if err := json.Unmarshal(raw, &proj); err != nil {
		return nil, err
	}
	return proj.AcceptanceChecks, nil
}

func persistRequestAcceptanceCriteriaTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, projectID string,
	checks []domain.AcceptanceCheckSpec,
	now string,
) (*domain.RequestAcceptanceCriteria, error) {
	if len(checks) == 0 {
		return nil, nil
	}
	criteria := &domain.RequestAcceptanceCriteria{
		Version: 1,
		Checks:  append([]domain.AcceptanceCheckSpec(nil), checks...),
	}
	encoded, err := json.Marshal(criteria.Checks)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO request_acceptance_criteria(request_id,project_id,version,criteria_json,created_at)
 VALUES(?,?,?,?,?)`, requestID, projectID, criteria.Version, string(encoded), now); err != nil {
		return nil, err
	}
	return criteria, nil
}

func loadRequestAcceptanceCriteriaTx(ctx context.Context, tx *sql.Tx, requestID, projectID string) (*domain.RequestAcceptanceCriteria, error) {
	exists, err := hasTable(ctx, tx, "request_acceptance_criteria")
	if err != nil || !exists {
		return nil, err
	}
	var storedProjectID string
	var version int64
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT project_id, version, criteria_json
 FROM request_acceptance_criteria WHERE request_id=?`, requestID).Scan(&storedProjectID, &version, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if projectID != "" && storedProjectID != projectID {
		return nil, domain.Conflict("acceptance criteria belong to a different project")
	}
	var checks []domain.AcceptanceCheckSpec
	if err := json.Unmarshal(raw, &checks); err != nil {
		return nil, err
	}
	return &domain.RequestAcceptanceCriteria{Version: version, Checks: checks}, nil
}

func hasActiveAcceptanceChecksTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	exists, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !exists {
		return false, err
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_acceptance_runs
 WHERE request_id=? AND state IN ('queued','running') AND superseded_by=''
)`, requestID).Scan(&active)
	return active, err
}

func (t *requestTx) hasActiveAcceptanceChecks() (bool, error) {
	return hasActiveAcceptanceChecksTx(t.ctx, t.tx, t.RequestID)
}

func loadRequestAcceptanceRunsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.AcceptanceCheckRun, error) {
	exists, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !exists {
		return []domain.AcceptanceCheckRun{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT record FROM request_acceptance_runs
 WHERE request_id=? ORDER BY attempt ASC, rowid ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]domain.AcceptanceCheckRun, 0)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var run domain.AcceptanceCheckRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func loadRequestAcceptanceWaiversTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.AcceptanceCheckWaiver, error) {
	exists, err := hasTable(ctx, tx, "request_acceptance_waivers")
	if err != nil || !exists {
		return []domain.AcceptanceCheckWaiver{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT record FROM request_acceptance_waivers
 WHERE request_id=? ORDER BY rowid ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]domain.AcceptanceCheckWaiver, 0)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var w domain.AcceptanceCheckWaiver
		if err := json.Unmarshal(raw, &w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func shortRev(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

func indexAcceptanceEvidence(
	projectID, requestID string,
	criteriaVersion int64,
	targetRevision string,
	runs []domain.AcceptanceCheckRun,
	waivers []domain.AcceptanceCheckWaiver,
) (latestExact, latestAny map[string]domain.AcceptanceCheckRun, waiverByCheck map[string]domain.AcceptanceCheckWaiver) {
	latestExact = make(map[string]domain.AcceptanceCheckRun)
	latestAny = make(map[string]domain.AcceptanceCheckRun)
	for _, r := range runs {
		if r.ProjectID != projectID || r.RequestID != requestID || r.CriteriaVersion != criteriaVersion || r.SupersededBy != "" {
			continue
		}
		latestAny[r.CheckID] = r
		if targetRevision != "" && r.Revision == targetRevision {
			latestExact[r.CheckID] = r
		}
	}
	waiverByCheck = make(map[string]domain.AcceptanceCheckWaiver)
	for _, w := range waivers {
		if w.ProjectID == projectID && w.RequestID == requestID && w.CriteriaVersion == criteriaVersion && targetRevision != "" && w.Revision == targetRevision {
			waiverByCheck[w.CheckID] = w
		}
	}
	return latestExact, latestAny, waiverByCheck
}

func summarizeAcceptanceOutcomes(outcomes []domain.AcceptanceCheckOutcome) domain.RequestAcceptanceStatus {
	var hasRunning, hasFailed, hasUnavailable, hasMissingOrStale, hasWaived bool
	for _, outcome := range outcomes {
		switch outcome.Status {
		case string(domain.AcceptanceCheckQueued), string(domain.AcceptanceCheckRunning):
			hasRunning = true
		case string(domain.AcceptanceCheckFailed):
			hasFailed = true
		case string(domain.AcceptanceCheckUnavailable), string(domain.AcceptanceCheckTimedOut),
			string(domain.AcceptanceCheckError), string(domain.AcceptanceCheckInterrupted):
			hasUnavailable = true
		case "missing", "stale_revision":
			hasMissingOrStale = true
		case "waived":
			hasWaived = true
		}
	}
	return deriveAcceptanceStatus(hasRunning, hasUnavailable, hasFailed, hasMissingOrStale, hasWaived)
}

// evaluateAcceptanceChecksTx performs the shared read-only atomic evaluation
// used by planCloseAction, close, and read snapshots.
func evaluateAcceptanceChecksTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID, requestID, targetRevision string,
) (*domain.RequestAcceptanceCriteria, domain.RequestAcceptanceStatus, []domain.AcceptanceCheckOutcome, []string, error) {
	criteria, err := loadRequestAcceptanceCriteriaTx(ctx, tx, requestID, projectID)
	if err != nil || criteria == nil || len(criteria.Checks) == 0 {
		return nil, domain.AcceptanceStatusNotRequired, nil, nil, err
	}
	runs, err := loadRequestAcceptanceRunsTx(ctx, tx, requestID)
	if err != nil {
		return nil, "", nil, nil, err
	}
	waivers, err := loadRequestAcceptanceWaiversTx(ctx, tx, requestID)
	if err != nil {
		return nil, "", nil, nil, err
	}
	latestExact, latestAny, waiverByCheck := indexAcceptanceEvidence(projectID, requestID, criteria.Version, targetRevision, runs, waivers)
	outcomes := make([]domain.AcceptanceCheckOutcome, 0, len(criteria.Checks))
	var reasons []string
	for _, spec := range criteria.Checks {
		outcome, reason := evaluateSingleCheckOutcome(spec, targetRevision, latestExact, latestAny, waiverByCheck)
		outcomes = append(outcomes, outcome)
		if reason != "" {
			reasons = append(reasons, reason)
		}
	}
	return criteria, summarizeAcceptanceOutcomes(outcomes), outcomes, reasons, nil
}

func evaluateSingleCheckOutcome(
	spec domain.AcceptanceCheckSpec,
	targetRevision string,
	latestExact map[string]domain.AcceptanceCheckRun,
	latestAny map[string]domain.AcceptanceCheckRun,
	waivers map[string]domain.AcceptanceCheckWaiver,
) (domain.AcceptanceCheckOutcome, string) {
	base := domain.AcceptanceCheckOutcome{
		CheckID: spec.ID,
		Kind:    spec.Kind,
		Source:  spec.Source,
		Profile: spec.Profile,
	}
	if run, ok := latestExact[spec.ID]; ok && run.Source == spec.Source && run.Profile == spec.Profile && run.Kind == spec.Kind {
		if run.State == domain.AcceptanceCheckPassed {
			base.Status = string(domain.AcceptanceCheckPassed)
			base.RunID = run.ID
			base.Revision = run.Revision
			base.Summary = run.Summary
			return base, ""
		}
		if w, waived := waivers[spec.ID]; waived && !run.State.IsActive() {
			return waivedOutcome(base, w), ""
		}
		base.Status = string(run.State)
		base.RunID = run.ID
		base.Revision = run.Revision
		base.Summary = run.Summary
		if run.Summary != "" {
			return base, fmt.Sprintf("%s (%s) %s: %s", spec.ID, spec.Kind, run.State, run.Summary)
		}
		return base, fmt.Sprintf("%s (%s) is %s for %s", spec.ID, spec.Kind, run.State, shortRev(targetRevision))
	}
	if w, waived := waivers[spec.ID]; waived {
		return waivedOutcome(base, w), ""
	}
	if other, ok := latestAny[spec.ID]; ok && targetRevision != "" && other.Revision != targetRevision {
		base.Status = "stale_revision"
		base.RunID = other.ID
		base.Revision = other.Revision
		base.Summary = fmt.Sprintf("last %s on %s, re-run required for %s", other.State, shortRev(other.Revision), shortRev(targetRevision))
		return base, fmt.Sprintf("%s (%s) stale revision (%s != %s)", spec.ID, spec.Kind, shortRev(other.Revision), shortRev(targetRevision))
	}
	base.Status = "missing"
	if targetRevision != "" {
		return base, fmt.Sprintf("%s (%s) missing verified result for %s", spec.ID, spec.Kind, shortRev(targetRevision))
	}
	return base, fmt.Sprintf("%s (%s) missing verified result", spec.ID, spec.Kind)
}

func waivedOutcome(base domain.AcceptanceCheckOutcome, w domain.AcceptanceCheckWaiver) domain.AcceptanceCheckOutcome {
	base.Status = "waived"
	base.WaiverID = w.ID
	base.Revision = w.Revision
	base.WaiverScope = w.Scope
	base.WaiverReason = w.Reason
	base.Summary = fmt.Sprintf("waived by %s (%s): %s", w.WaivedBy, w.Scope, w.Reason)
	return base
}

func deriveAcceptanceStatus(hasRunning, hasUnavailable, hasFailed, hasMissingOrStale, hasWaived bool) domain.RequestAcceptanceStatus {
	switch {
	case hasRunning:
		return domain.AcceptanceStatusChecksRunning
	case hasUnavailable:
		return domain.AcceptanceStatusChecksUnavailable
	case hasFailed:
		return domain.AcceptanceStatusChecksFailed
	case hasMissingOrStale:
		return domain.AcceptanceStatusAwaitingChecks
	case hasWaived:
		return domain.AcceptanceStatusChecksWaived
	default:
		return domain.AcceptanceStatusChecksPassed
	}
}

func (t *requestTx) validateCloseAcceptanceChecks(revision string) (*domain.RequestAcceptanceCriteria, []domain.AcceptanceCheckOutcome, error) {
	if active, err := t.hasActiveAcceptanceChecks(); err != nil {
		return nil, nil, err
	} else if active {
		return nil, nil, domain.Conflict("request acceptance checks are still in progress")
	}
	criteria, _, outcomes, reasons, err := evaluateAcceptanceChecksTx(t.ctx, t.tx, t.request.ProjectID, t.RequestID, revision)
	if err != nil {
		return nil, nil, err
	}
	if criteria == nil {
		return nil, nil, nil
	}
	if len(reasons) > 0 {
		return nil, nil, domain.Conflict("required acceptance checks not satisfied: " + strings.Join(reasons, "; "))
	}
	return criteria, outcomes, nil
}

func (t *requestTx) effectiveInspectionRevision() (string, error) {
	if t.request.Result != nil && t.request.Result.Revision != "" {
		return t.request.Result.Revision, nil
	}
	runs, err := loadRequestAcceptanceRunsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return "", err
	}
	var latestRun *domain.AcceptanceCheckRun
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].SupersededBy == "" && runs[i].Revision != "" {
			latestRun = &runs[i]
			break
		}
	}
	cards, _, ready, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err == nil && ready && len(cards) > 0 {
		if latestRun != nil && slices.Equal(cards, latestRun.Cards) {
			return latestRun.Revision, nil
		}
		if len(cards) == 1 && cards[0].Revision != "" {
			return cards[0].Revision, nil
		}
	}
	if latestRun != nil {
		return latestRun.Revision, nil
	}
	return "", nil
}

func (t *requestTx) enrichRequestAcceptance(req *domain.Request) error {
	rev, err := t.effectiveInspectionRevision()
	if err != nil {
		return err
	}
	criteria, status, outcomes, _, err := evaluateAcceptanceChecksTx(t.ctx, t.tx, req.ProjectID, req.ID, rev)
	if err != nil {
		return err
	}
	if criteria == nil {
		return nil
	}
	req.AcceptanceCriteria = criteria
	req.AcceptanceStatus = status
	req.AcceptanceChecks = outcomes
	return nil
}

func (t *requestTx) loadAcceptanceSnapshot() (domain.RequestAcceptanceSnapshot, error) {
	rev, err := t.effectiveInspectionRevision()
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	criteria, status, outcomes, _, err := evaluateAcceptanceChecksTx(t.ctx, t.tx, t.request.ProjectID, t.RequestID, rev)
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	runs, err := loadRequestAcceptanceRunsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	waivers, err := loadRequestAcceptanceWaiversTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	if outcomes == nil {
		outcomes = []domain.AcceptanceCheckOutcome{}
	}
	return domain.RequestAcceptanceSnapshot{
		RequestID: t.RequestID,
		ProjectID: t.request.ProjectID,
		Criteria:  criteria,
		Status:    status,
		Revision:  rev,
		Checks:    outcomes,
		Runs:      runs,
		Waivers:   waivers,
	}, nil
}

func (t *requestTx) requireRunChecksReady() error {
	if t.Actor != domain.RequestOwner {
		return t.requireReviewFlowCloseReady()
	}
	if !t.request.UsesReviewFlow() {
		return nil
	}
	// Owner explicitly launching a fresh check run can recover a coordinator-only
	// block, but still never bypasses a blocked or active developer assignment.
	var devBusy bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments
 WHERE request_id=? AND participant!=? AND phase IN ('setup','running','blocked')
)`, t.RequestID, domain.Coordinator).Scan(&devBusy); err != nil {
		return err
	}
	if devBusy {
		return domain.Conflict("request has an active or blocked developer assignment")
	}
	return nil
}

func (t *requestTx) planRunChecksAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool) (RequestMutationPlan, error) {
	if t.request.State != "in_progress" {
		return RequestMutationPlan{}, domain.Conflict("request must be in progress")
	}
	if !validRevision(in.Revision) {
		return RequestMutationPlan{}, domain.Invalid("exact revision required")
	}
	criteria, err := loadRequestAcceptanceCriteriaTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if criteria == nil || len(criteria.Checks) == 0 {
		return RequestMutationPlan{}, domain.Conflict("request has no required acceptance checks")
	}
	if err := t.requireRunChecksReady(); err != nil {
		return RequestMutationPlan{}, err
	}
	cards, err := t.verifiedCards(in)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	unresolved, err := t.hasUnresolvedDecisions()
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if unresolved {
		return RequestMutationPlan{}, domain.Conflict("owner decisions must be answered")
	}
	if activeRev, err := t.hasActiveReview(); err != nil {
		return RequestMutationPlan{}, err
	} else if activeRev {
		return RequestMutationPlan{}, domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return RequestMutationPlan{}, err
	} else if activeChk {
		return RequestMutationPlan{}, domain.Conflict("request acceptance checks are already in progress")
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return RequestMutationPlan{}, domain.Conflict("request workspace is not ready")
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp: true,
		Action:           "run-checks",
		ProjectID:        t.request.ProjectID,
		ProjectRoot:      projectRoot,
		Workspace:        ws,
		CloseCards:       cards,
	}, nil
}

func (t *requestTx) validateRunChecksPreconditions(in RequestInput, guard *RequestCommitGuard) (*domain.RequestAcceptanceCriteria, []domain.VerifiedCard, error) {
	if !validRevision(in.Revision) {
		return nil, nil, domain.Invalid("exact revision required")
	}
	criteria, err := loadRequestAcceptanceCriteriaTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	if criteria == nil || len(criteria.Checks) == 0 {
		return nil, nil, domain.Conflict("request has no required acceptance checks")
	}
	if err := t.requireRunChecksReady(); err != nil {
		return nil, nil, err
	}
	cards, err := t.verifiedCards(in)
	if err != nil {
		return nil, nil, err
	}
	if guard != nil && len(guard.ExpectedCloseCards) > 0 && !slices.Equal(cards, guard.ExpectedCloseCards) {
		return nil, nil, domain.Conflict("request cards changed during revision verification")
	}
	if unresolved, err := t.hasUnresolvedDecisions(); err != nil {
		return nil, nil, err
	} else if unresolved {
		return nil, nil, domain.Conflict("owner decisions must be answered")
	}
	if activeRev, err := t.hasActiveReview(); err != nil {
		return nil, nil, err
	} else if activeRev {
		return nil, nil, domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return nil, nil, err
	} else if activeChk {
		return nil, nil, domain.Conflict("request acceptance checks are already in progress")
	}
	return criteria, cards, nil
}

func (t *requestTx) runChecks(in RequestInput, guard *RequestCommitGuard) (any, error) {
	criteria, cards, err := t.validateRunChecksPreconditions(in, guard)
	if err != nil {
		return nil, err
	}
	var maxAttempt int
	if err := t.tx.QueryRowContext(t.ctx, "SELECT coalesce(max(attempt), 0) FROM request_acceptance_runs WHERE request_id=?", t.RequestID).Scan(&maxAttempt); err != nil {
		return nil, err
	}
	nextAttempt := maxAttempt + 1
	runGroupID := uuid.NewV4().String()
	if err := supersedePriorAcceptanceRunsTx(t.ctx, t.tx, t.RequestID, runGroupID); err != nil {
		return nil, err
	}
	created, err := t.insertQueuedAcceptanceRuns(criteria, cards, runGroupID, nextAttempt, in.Revision)
	if err != nil {
		return nil, err
	}
	if err := releaseAcceptanceCheckBlockIfOwnerTx(t.ctx, t.tx, t.RequestID, t.Actor); err != nil {
		return nil, err
	}
	return created, nil
}

func (t *requestTx) insertQueuedAcceptanceRuns(criteria *domain.RequestAcceptanceCriteria, cards []domain.VerifiedCard, runGroupID string, nextAttempt int, revision string) ([]domain.AcceptanceCheckRun, error) {
	cardsJSON, err := json.Marshal(cards)
	if err != nil {
		return nil, err
	}
	created := make([]domain.AcceptanceCheckRun, 0, len(criteria.Checks))
	for _, spec := range criteria.Checks {
		run := domain.AcceptanceCheckRun{
			ID:              uuid.NewV4().String(),
			RequestID:       t.RequestID,
			ProjectID:       t.request.ProjectID,
			RunGroupID:      runGroupID,
			Attempt:         nextAttempt,
			CriteriaVersion: criteria.Version,
			CheckID:         spec.ID,
			Kind:            spec.Kind,
			Source:          spec.Source,
			Profile:         spec.Profile,
			Revision:        revision,
			Cards:           cards,
			State:           domain.AcceptanceCheckQueued,
			RequestedBy:     t.Actor,
			CreatedAt:       t.now,
		}
		rec, err := json.Marshal(run)
		if err != nil {
			return nil, err
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO request_acceptance_runs(
 id,request_id,project_id,run_group_id,attempt,criteria_version,check_id,kind,source,profile,revision,cards_json,state,claim,superseded_by,record
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			run.ID, run.RequestID, run.ProjectID, run.RunGroupID, run.Attempt, run.CriteriaVersion,
			run.CheckID, string(run.Kind), string(run.Source), run.Profile, run.Revision,
			string(cardsJSON), string(run.State), "", "", string(rec),
		); err != nil {
			return nil, err
		}
		created = append(created, run)
	}
	return created, nil
}

func supersedePriorAcceptanceRunsTx(ctx context.Context, tx *sql.Tx, requestID, runGroupID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, record FROM request_acceptance_runs WHERE request_id=? AND superseded_by=''`, requestID)
	if err != nil {
		return err
	}
	type item struct {
		id  string
		run domain.AcceptanceCheckRun
	}
	var items []item
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		var run domain.AcceptanceCheckRun
		if err := json.Unmarshal(raw, &run); err != nil {
			_ = rows.Close()
			return err
		}
		items = append(items, item{id: id, run: run})
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, it := range items {
		it.run.SupersededBy = runGroupID
		rec, err := json.Marshal(it.run)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE request_acceptance_runs SET superseded_by=?, record=? WHERE id=?`, runGroupID, string(rec), it.id); err != nil {
			return err
		}
	}
	return nil
}

func latestBlockSourceIsAcceptanceCheckTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	exists, err := hasTable(ctx, tx, "request_events")
	if err != nil || !exists {
		return false, err
	}
	var blockSource string
	err = tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(record,'$.block_source'),'')
 FROM request_events WHERE request_id=? AND kind='work_blocked' ORDER BY seq DESC LIMIT 1`, requestID).Scan(&blockSource)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return blockSource == domain.RequestBlockSourceAcceptanceCheck, nil
}

func releaseAcceptanceCheckBlockIfOwnerTx(ctx context.Context, tx *sql.Tx, requestID, actor string) error {
	if actor != domain.RequestOwner {
		return nil
	}
	isCheckBlock, err := latestBlockSourceIsAcceptanceCheckTx(ctx, tx, requestID)
	if err != nil || !isCheckBlock {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle'
 WHERE request_id=? AND participant=? AND phase='blocked'`, requestID, domain.Coordinator)
	return err
}

func acceptanceCheckNotificationSourceActiveTx(ctx context.Context, tx *sql.Tx, n domain.RequestNotification) (bool, error) {
	exists, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !exists {
		return false, err
	}
	runGroupID := strings.TrimPrefix(n.SourceID, "acceptance_check:")
	if runGroupID == "" || runGroupID == n.SourceID {
		return false, nil
	}
	var revision, projectID string
	err = tx.QueryRowContext(ctx, `SELECT revision, project_id FROM request_acceptance_runs
 WHERE request_id=? AND run_group_id=? AND superseded_by='' LIMIT 1`, n.RequestID, runGroupID).Scan(&revision, &projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, _, _, reasons, err := evaluateAcceptanceChecksTx(ctx, tx, projectID, n.RequestID, revision)
	if err != nil || len(reasons) == 0 {
		return false, err
	}
	if n.Participant == domain.Coordinator {
		var blocked bool
		err = tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
			n.RequestID, domain.Coordinator).Scan(&blocked)
		return blocked, err
	}
	return true, nil
}

func (t *requestTx) validateWaiveInput(in RequestInput) (*domain.RequestAcceptanceCriteria, error) {
	if t.Actor != domain.RequestOwner || t.Claim != "" {
		return nil, requestDenied()
	}
	criteria, err := loadRequestAcceptanceCriteriaTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID)
	if err != nil {
		return nil, err
	}
	if criteria == nil || len(criteria.Checks) == 0 {
		return nil, domain.Conflict("request has no required acceptance checks")
	}
	if in.CriteriaVersion != criteria.Version {
		return nil, domain.Conflict(fmt.Sprintf("criteria_version mismatch (current=%d)", criteria.Version))
	}
	if !validRevision(in.Revision) {
		return nil, domain.Invalid("exact revision required")
	}
	if !validResultText(in.Scope, 512, true) || !validResultText(in.Reason, 2048, true) {
		return nil, domain.Invalid("waiver scope and reason required")
	}
	for _, spec := range criteria.Checks {
		if spec.ID == t.CheckID {
			return criteria, nil
		}
	}
	return nil, &domain.Error{Code: "not_found", Message: "acceptance check not found in request criteria"}
}

func (t *requestTx) waiveAcceptanceCheck(in RequestInput) (any, error) {
	criteria, err := t.validateWaiveInput(in)
	if err != nil {
		return nil, err
	}
	var exists bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM request_acceptance_waivers
 WHERE request_id=? AND criteria_version=? AND check_id=? AND revision=?
)`, t.RequestID, criteria.Version, t.CheckID, in.Revision).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		return nil, domain.Conflict("acceptance check waiver already recorded for this revision")
	}
	w := domain.AcceptanceCheckWaiver{
		ID:              uuid.NewV4().String(),
		RequestID:       t.RequestID,
		ProjectID:       t.request.ProjectID,
		CriteriaVersion: criteria.Version,
		CheckID:         t.CheckID,
		Revision:        in.Revision,
		Scope:           in.Scope,
		Reason:          in.Reason,
		WaivedBy:        t.Actor,
		CreatedAt:       t.now,
	}
	rec, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO request_acceptance_waivers(
 id,request_id,project_id,criteria_version,check_id,revision,record
) VALUES(?,?,?,?,?,?,?)`,
		w.ID, w.RequestID, w.ProjectID, w.CriteriaVersion, w.CheckID, w.Revision, string(rec),
	); err != nil {
		return nil, err
	}
	if err := t.maybeWakeCoordinatorAfterWaiver(in.Revision); err != nil {
		return nil, err
	}
	return w, nil
}

func (t *requestTx) maybeWakeCoordinatorAfterWaiver(waivedRev string) error {
	inspectedRev, err := t.effectiveInspectionRevision()
	if err != nil || (inspectedRev != "" && inspectedRev != waivedRev) {
		return err
	}
	_, _, _, remainingReasons, evalErr := evaluateAcceptanceChecksTx(t.ctx, t.tx, t.request.ProjectID, t.RequestID, waivedRev)
	if evalErr != nil || len(remainingReasons) > 0 {
		return evalErr
	}
	isCheckBlock, err := latestBlockSourceIsAcceptanceCheckTx(t.ctx, t.tx, t.RequestID)
	if err != nil || !isCheckBlock {
		return err
	}
	if err := releaseAcceptanceCheckBlockIfOwnerTx(t.ctx, t.tx, t.RequestID, t.Actor); err != nil {
		return err
	}
	return setCoordinatorReviewAssignment(t.ctx, t.tx, t.RequestID, false)
}

type queuedAcceptanceCheckCandidate struct {
	run         domain.AcceptanceCheckRun
	projectRoot string
	ws          RequestWorkspace
	hasWS       bool
}

func loadQueuedAcceptanceCheckByIDTx(ctx context.Context, tx *sql.Tx, runID string) (*queuedAcceptanceCheckCandidate, error) {
	var raw []byte
	var projectRoot string
	err := tx.QueryRowContext(ctx, `SELECT ac.record, coalesce(q.workspace, p.root_path)
 FROM request_acceptance_runs ac
 JOIN work_requests r ON r.id=ac.request_id
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE ac.id=? AND ac.state='queued' AND ac.superseded_by=''`, runID).Scan(&raw, &projectRoot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var run domain.AcceptanceCheckRun
	if err := json.Unmarshal(raw, &run); err != nil {
		return nil, err
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, run.RequestID)
	if err != nil {
		return nil, err
	}
	return &queuedAcceptanceCheckCandidate{
		run:         run,
		projectRoot: projectRoot,
		ws:          ws,
		hasWS:       hasWS,
	}, nil
}

func acceptanceCheckCandidateStillValidTx(ctx context.Context, tx *sql.Tx, cand *queuedAcceptanceCheckCandidate) (bool, error) {
	if !cand.hasWS || cand.ws.State != RequestWorkspaceReady {
		return false, nil
	}
	var reqState, protocol string
	err := tx.QueryRowContext(ctx, `SELECT json_extract(record,'$.state'), coalesce(json_extract(record,'$.protocol_version'),'')
 FROM work_requests WHERE id=?`, cand.run.RequestID).Scan(&reqState, &protocol)
	if err != nil || reqState != "in_progress" {
		return false, err
	}
	cards, _, ready, err := loadReadyCandidateCardsTx(ctx, tx, cand.run.RequestID, protocol)
	if err != nil {
		return false, err
	}
	if !ready || !slices.Equal(cards, cand.run.Cards) {
		return false, nil
	}
	var unresolved bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='')", cand.run.RequestID).Scan(&unresolved); err != nil {
		return false, err
	}
	return !unresolved, nil
}

func claimAcceptanceCheckCandidateTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	projectID string,
	cand *queuedAcceptanceCheckCandidate,
	now string,
) (*ClaimedAcceptanceCheck, bool, error) {
	valid, err := acceptanceCheckCandidateStillValidTx(ctx, tx, cand)
	if err != nil {
		return nil, false, err
	}
	if !valid {
		run := cand.run
		run.State = domain.AcceptanceCheckError
		run.Summary = "request state, cards, or workspace changed before acceptance check started"
		run.FinishedAt = now
		rec, err := json.Marshal(run)
		if err != nil {
			return nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE request_acceptance_runs SET state=?, claim='', record=? WHERE id=? AND state='queued'`,
			string(run.State), string(rec), run.ID); err != nil {
			return nil, false, err
		}
		if err := reconcileAcceptanceRunGroupFinishTx(ctx, tx, clients, run, now); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}

	claim := uuid.NewV4().String()
	run := cand.run
	run.State = domain.AcceptanceCheckRunning
	run.StartedAt = now
	rec, err := json.Marshal(run)
	if err != nil {
		return nil, false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE request_acceptance_runs SET state='running', claim=?, record=?
 WHERE id=? AND state='queued' AND superseded_by=''`, claim, string(rec), run.ID)
	if err != nil {
		return nil, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, false, err
	}
	return &ClaimedAcceptanceCheck{
		Run:         run,
		ProjectID:   projectID,
		ProjectRoot: cand.projectRoot,
		Workspace:   cand.ws,
		Claim:       claim,
	}, false, nil
}

// FinishAcceptanceCheck atomically persists the terminal outcome of a running
// acceptance check under strict claim + superseded fencing and applies group
// completion side effects (coordinator wakeup or work_blocked notice/event).
func (s *Store) FinishAcceptanceCheck(ctx context.Context, claimed *ClaimedAcceptanceCheck, finish AcceptanceCheckFinish) (domain.AcceptanceCheckRun, error) {
	if claimed == nil || claimed.Claim == "" {
		return domain.AcceptanceCheckRun{}, ErrAcceptanceCheckClaimMismatch
	}
	if !domain.ValidAcceptanceCheckRunState(finish.State) || finish.State.IsActive() {
		return domain.AcceptanceCheckRun{}, domain.Invalid("terminal acceptance check state required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.AcceptanceCheckRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var raw []byte
	var claim, state, supersededBy string
	err = tx.QueryRowContext(ctx, `SELECT record, claim, state, superseded_by
 FROM request_acceptance_runs WHERE id=?`, claimed.Run.ID).Scan(&raw, &claim, &state, &supersededBy)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AcceptanceCheckRun{}, ErrAcceptanceCheckClaimMismatch
	}
	if err != nil {
		return domain.AcceptanceCheckRun{}, err
	}
	if claim != claimed.Claim || state != string(domain.AcceptanceCheckRunning) || supersededBy != "" {
		return domain.AcceptanceCheckRun{}, ErrAcceptanceCheckClaimMismatch
	}
	var run domain.AcceptanceCheckRun
	if err := json.Unmarshal(raw, &run); err != nil {
		return domain.AcceptanceCheckRun{}, err
	}
	now := s.acpNow().UTC().Format("2006-01-02T15:04:05.999999999Z")
	run.State = finish.State
	run.ExitCode = finish.ExitCode
	run.Summary = strings.TrimSpace(finish.Summary)
	if len(run.Summary) > 1024 {
		run.Summary = run.Summary[:1024]
	}
	run.FinishedAt = now

	rec, err := json.Marshal(run)
	if err != nil {
		return domain.AcceptanceCheckRun{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_acceptance_runs SET state=?, claim='', record=?
 WHERE id=? AND claim=? AND state='running' AND superseded_by=''`,
		string(run.State), string(rec), run.ID, claimed.Claim); err != nil {
		return domain.AcceptanceCheckRun{}, err
	}
	if err := reconcileAcceptanceRunGroupFinishTx(ctx, tx, s.CallbackClients(), run, now); err != nil {
		return domain.AcceptanceCheckRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.AcceptanceCheckRun{}, err
	}
	s.deleteClaimRepo(claimed.Claim)
	return run, nil
}

func loadActiveRunGroupTx(ctx context.Context, tx *sql.Tx, requestID, runGroupID string) ([]domain.AcceptanceCheckRun, error) {
	rows, err := tx.QueryContext(ctx, `SELECT record FROM request_acceptance_runs
 WHERE request_id=? AND run_group_id=? AND superseded_by='' ORDER BY rowid ASC`,
		requestID, runGroupID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var runs []domain.AcceptanceCheckRun
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var r domain.AcceptanceCheckRun
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

func classifyRunGroupFailures(runs []domain.AcceptanceCheckRun) (hardBlock, codeFail *domain.AcceptanceCheckRun, details []string) {
	for i := range runs {
		r := &runs[i]
		if r.State == domain.AcceptanceCheckPassed {
			continue
		}
		detail := fmt.Sprintf("%s (%s): %s", r.CheckID, r.Kind, r.State)
		if r.Summary != "" {
			detail += " — " + r.Summary
		}
		details = append(details, detail)
		if r.State == domain.AcceptanceCheckFailed {
			if codeFail == nil {
				codeFail = r
			}
		} else if hardBlock == nil {
			hardBlock = r
		}
	}
	return hardBlock, codeFail, details
}

func reconcileAcceptanceRunGroupFinishTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	finished domain.AcceptanceCheckRun,
	now string,
) error {
	var remaining int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM request_acceptance_runs
 WHERE request_id=? AND run_group_id=? AND state IN ('queued','running') AND superseded_by=''`,
		finished.RequestID, finished.RunGroupID).Scan(&remaining); err != nil {
		return err
	}
	if remaining > 0 {
		return nil
	}
	runs, err := loadActiveRunGroupTx(ctx, tx, finished.RequestID, finished.RunGroupID)
	if err != nil || len(runs) == 0 {
		return err
	}
	hardBlock, codeFail, details := classifyRunGroupFailures(runs)
	if hardBlock == nil && codeFail == nil {
		return setCoordinatorReviewAssignment(ctx, tx, finished.RequestID, false)
	}
	// If explicit owner waivers already satisfy every remaining check on this
	// exact revision, do not re-block the coordinator.
	if _, _, _, remainingReasons, evalErr := evaluateAcceptanceChecksTx(ctx, tx, finished.ProjectID, finished.RequestID, finished.Revision); evalErr == nil && len(remainingReasons) == 0 {
		return setCoordinatorReviewAssignment(ctx, tx, finished.RequestID, false)
	}
	if hardBlock != nil {
		notice := fmt.Sprintf("Required acceptance checks blocked on %s (attempt %d): %s. Close remains blocked until checks pass on the target revision or the owner records an explicit waiver.", shortRev(finished.Revision), finished.Attempt, strings.Join(details, "; "))
		if err := setCoordinatorReviewAssignment(ctx, tx, finished.RequestID, true); err != nil {
			return err
		}
		if err := postReviewOwnerNotice(ctx, tx, finished.RequestID, now, notice); err != nil {
			return err
		}
		return insertAcceptanceCheckBlockedEventTx(ctx, tx, clients, finished.RequestID, finished.ProjectID, now, finished.RunGroupID, hardBlock.ID, hardBlock.State, domain.Coordinator)
	}
	notice := fmt.Sprintf("Required acceptance checks failed on %s (attempt %d): %s. Close remains blocked; coordinator has been woken to inspect findings and request developer fixes.", shortRev(finished.Revision), finished.Attempt, strings.Join(details, "; "))
	if err := postReviewOwnerNotice(ctx, tx, finished.RequestID, now, notice); err != nil {
		return err
	}
	if err := setCoordinatorReviewAssignment(ctx, tx, finished.RequestID, false); err != nil {
		return err
	}
	return insertAcceptanceCheckBlockedEventTx(ctx, tx, clients, finished.RequestID, finished.ProjectID, now, finished.RunGroupID, codeFail.ID, codeFail.State, "")
}

func insertAcceptanceCheckBlockedEventTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	requestID, projectID, now, runGroupID, checkRunID string,
	checkState domain.AcceptanceCheckRunState,
	participant string,
) error {
	if projectID == "" {
		if err := tx.QueryRowContext(ctx, "SELECT project_id FROM work_requests WHERE id=?", requestID).Scan(&projectID); err != nil {
			return err
		}
	}
	eventID := uuid.NewV4().String()
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		EventID:     eventID,
		Kind:        domain.RequestEventWorkBlocked,
		RequestID:   requestID,
		ProjectID:   projectID,
		OccurredAt:  now,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: participant,
		CheckRunID:  checkRunID,
		CheckState:  string(checkState),
	}); err != nil {
		return err
	}
	sourceID := "acceptance_check:" + runGroupID
	if err := materializeNotificationForActiveBindingTx(ctx, tx, requestID, now, notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: participant,
		EventID:     eventID,
	}); err != nil {
		return err
	}
	return materializeCallbackForActiveBindingTx(ctx, tx, clients, requestID, now, callbackCandidate{
		Kind:        domain.CallbackKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: participant,
		EventID:     eventID,
	})
}

// RecoverAcceptanceChecks runs during daemon startup recovery. Any check left
// running across a crash/restart transitions to interrupted (never passed),
// blocks close, and notifies the owner/subscriber.
func (s *Store) RecoverAcceptanceChecks(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !exists {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT record FROM request_acceptance_runs WHERE state='running'`)
	if err != nil {
		return err
	}
	var running []domain.AcceptanceCheckRun
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return err
		}
		var run domain.AcceptanceCheckRun
		if err := json.Unmarshal(raw, &run); err != nil {
			_ = rows.Close()
			return err
		}
		running = append(running, run)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(running) == 0 {
		return nil
	}
	now := s.acpNow().UTC().Format("2006-01-02T15:04:05.999999999Z")
	for _, run := range running {
		run.State = domain.AcceptanceCheckInterrupted
		run.Summary = "acceptance check interrupted by daemon restart; outcome unknown"
		run.FinishedAt = now
		rec, err := json.Marshal(run)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE request_acceptance_runs SET state='interrupted', claim='', record=? WHERE id=? AND state='running'`,
			string(rec), run.ID); err != nil {
			return err
		}
		if run.SupersededBy == "" {
			if err := reconcileAcceptanceRunGroupFinishTx(ctx, tx, s.CallbackClients(), run, now); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// ReconcileUnservicedAcceptanceChecks runs on daemon startup and fails closed
// any queued acceptance checks whose project has no active trusted verifier
// worker/config, preventing requests from remaining stuck queued forever.
func (s *Store) ReconcileUnservicedAcceptanceChecks(ctx context.Context, servicedProjects map[string]bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !exists {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT record FROM request_acceptance_runs WHERE state='queued' AND superseded_by='' ORDER BY attempt ASC, rowid ASC`)
	if err != nil {
		return err
	}
	var unserviced []domain.AcceptanceCheckRun
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return err
		}
		var run domain.AcceptanceCheckRun
		if err := json.Unmarshal(raw, &run); err != nil {
			_ = rows.Close()
			return err
		}
		if !servicedProjects[run.ProjectID] {
			unserviced = append(unserviced, run)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(unserviced) == 0 {
		return nil
	}
	now := s.acpNow().UTC().Format("2006-01-02T15:04:05.999999999Z")
	for _, run := range unserviced {
		run.State = domain.AcceptanceCheckUnavailable
		run.Summary = "trusted acceptance check verifier is not configured for project on daemon startup"
		run.FinishedAt = now
		rec, err := json.Marshal(run)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE request_acceptance_runs SET state='unavailable', claim='', record=? WHERE id=? AND state='queued'`,
			string(rec), run.ID); err != nil {
			return err
		}
		if err := reconcileAcceptanceRunGroupFinishTx(ctx, tx, s.CallbackClients(), run, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
