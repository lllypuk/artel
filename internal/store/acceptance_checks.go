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

// AcceptanceCheckPolicy describes whether the running daemon currently
// services acceptance checks for a project, which named check profiles are
// configured in the trusted runtime snapshot, and their resolved config digests.
type AcceptanceCheckPolicy struct {
	Unavailable    bool
	Profiles       map[string]bool
	ProfileDigests map[string]string
}

// ClaimedAcceptanceCheck holds all durable inputs needed by the daemon worker
// to execute one isolated trusted acceptance check against a pinned revision.
type ClaimedAcceptanceCheck struct {
	Run               domain.AcceptanceCheckRun
	CardID            string
	ResultVersion     int64
	ProjectID         string
	ProjectRoot       string
	Workspace         RequestWorkspace
	ArtifactID        string
	ArtifactDigest    string
	ArtifactMediaType string
	ArtifactContent   string
	Claim             string
}

// AcceptanceCheckFinish carries the parsed outcome of a claimed isolated check
// execution back into the store.
type AcceptanceCheckFinish struct {
	State    domain.AcceptanceCheckRunState
	ExitCode *int
	Summary  string
	Findings []domain.TechOpFinding
}

func migrateAcceptanceChecksV39(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 39 {
		if _, err := tx.ExecContext(ctx, acceptanceChecksSchema); err != nil {
			return fmt.Errorf("upgrade acceptance checks schema v39: %w", err)
		}
		if version >= 18 {
			if err := upgradeBlockReactionsForAcceptanceChecksV39(ctx, tx); err != nil {
				return err
			}
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,project_id,version,criteria_json,created_at FROM request_acceptance_criteria LIMIT 0",
		"SELECT id,request_id,project_id,run_group_id,attempt,criteria_version,check_id,kind,source,profile,revision,cards_json,state,claim,superseded_by,record FROM request_acceptance_runs LIMIT 0",
		"SELECT id,request_id,project_id,criteria_version,check_id,revision,record FROM request_acceptance_waivers LIMIT 0",
		"SELECT id,request_id,block_event_id,participant,resolved_at,resolved_by,reason FROM request_acceptance_block_resolutions LIMIT 0",
	}, "invalid acceptance checks v39 schema")
}

func upgradeBlockReactionsForAcceptanceChecksV39(ctx context.Context, tx *sql.Tx) error {
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	var ddl string
	err = tx.QueryRowContext(ctx, "SELECT coalesce(sql,'') FROM sqlite_master WHERE type='table' AND name='block_reactions'").Scan(&ddl)
	if err != nil {
		return fmt.Errorf("inspect block_reactions ddl for v39: %w", err)
	}
	if strings.Contains(ddl, "'acceptance_check'") {
		return nil
	}
	targetSeq, err := blockReactionsHighWaterSeqTx(ctx, tx)
	if err != nil {
		return err
	}
	// Never rename the existing block_reactions table (modern SQLite rewrites
	// child FK references on ALTER TABLE RENAME even with foreign_keys=OFF).
	// Instead, copy into a fresh table, DROP the old table, then RENAME the new
	// table into place so block_reaction_attempts keeps referencing block_reactions.
	const rebuildSQL = `
CREATE TABLE block_reactions_v39_new (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 binding_id TEXT NOT NULL REFERENCES block_reaction_bindings(id),
 recipient_id TEXT NOT NULL,
 source_id TEXT NOT NULL,
 block_source TEXT NOT NULL CHECK(block_source IN ('acp','review','acceptance_check')),
 participant TEXT NOT NULL DEFAULT '',
 review_id TEXT NOT NULL DEFAULT '',
 review_state TEXT NOT NULL DEFAULT '',
 event_id TEXT NOT NULL DEFAULT '',
 acp_claim_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('pending','received','analyzing','unknown','recommended','superseded','dismissed')),
 version INTEGER NOT NULL CHECK(version >= 1),
 attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(attempt_count >= 0),
 active_attempt_id TEXT NOT NULL DEFAULT '',
 received_by TEXT NOT NULL DEFAULT '',
 last_failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 resolution TEXT NOT NULL DEFAULT '',
 superseded_reason TEXT NOT NULL DEFAULT '',
 replacement_reaction_id TEXT NOT NULL DEFAULT '',
 recommendation_json TEXT CHECK(recommendation_json IS NULL OR json_valid(recommendation_json)),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 received_at TEXT,
 analysis_started_at TEXT,
 last_attempt_at TEXT,
 recommended_at TEXT,
 superseded_at TEXT,
 dismissed_at TEXT,
 resolved_at TEXT
);
INSERT INTO block_reactions_v39_new(
 seq,id,request_id,project_id,binding_id,recipient_id,source_id,block_source,
 participant,review_id,review_state,event_id,acp_claim_id,state,version,
 attempt_count,active_attempt_id,received_by,last_failure_reason,unknown_reason,
 resolution,superseded_reason,replacement_reaction_id,recommendation_json,
 created_at,updated_at,received_at,analysis_started_at,last_attempt_at,
 recommended_at,superseded_at,dismissed_at,resolved_at
) SELECT
 seq,id,request_id,project_id,binding_id,recipient_id,source_id,block_source,
 participant,review_id,review_state,event_id,acp_claim_id,state,version,
 attempt_count,active_attempt_id,received_by,last_failure_reason,unknown_reason,
 resolution,superseded_reason,replacement_reaction_id,recommendation_json,
 created_at,updated_at,received_at,analysis_started_at,last_attempt_at,
 recommended_at,superseded_at,dismissed_at,resolved_at
FROM block_reactions;
DROP TABLE block_reactions;
ALTER TABLE block_reactions_v39_new RENAME TO block_reactions;
CREATE UNIQUE INDEX block_reactions_dedupe_live
 ON block_reactions(request_id, recipient_id, source_id)
 WHERE state IN ('pending','received','analyzing','unknown','recommended','dismissed');
CREATE INDEX block_reactions_binding_seq ON block_reactions(binding_id, seq);
CREATE INDEX block_reactions_request_seq ON block_reactions(request_id, seq);
CREATE INDEX block_reactions_project_seq ON block_reactions(project_id, seq);
`
	if _, err := tx.ExecContext(ctx, rebuildSQL); err != nil {
		return fmt.Errorf("upgrade block_reactions table for v39: %w", err)
	}
	if err := restoreTableSequenceTx(ctx, tx, "block_reactions", targetSeq); err != nil {
		return err
	}
	return verifyForeignKeyCheckTx(ctx, tx)
}

func blockReactionsHighWaterSeqTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var targetSeq int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM block_reactions").Scan(&targetSeq); err != nil {
		return 0, err
	}
	var hasSeqTable int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sqlite_sequence'").Scan(&hasSeqTable); err != nil {
		return 0, err
	}
	if hasSeqTable > 0 {
		var seqVal int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='block_reactions'),0)").Scan(&seqVal); err != nil {
			return 0, err
		}
		if seqVal > targetSeq {
			targetSeq = seqVal
		}
	}
	return targetSeq, nil
}

func restoreTableSequenceTx(ctx context.Context, tx *sql.Tx, tableName string, targetSeq int64) error {
	if targetSeq <= 0 {
		return nil
	}
	var hasSeqTable int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sqlite_sequence'").Scan(&hasSeqTable); err != nil || hasSeqTable == 0 {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE sqlite_sequence SET seq=? WHERE name=? AND seq<?", targetSeq, tableName, targetSeq)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_sequence WHERE name=?", tableName).Scan(&exists); err != nil || exists > 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO sqlite_sequence(name, seq) VALUES(?, ?)", tableName, targetSeq)
	return err
}

func verifyForeignKeyCheckTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("foreign_key_check after v39 migration: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("foreign key integrity violation after v39 migration")
	}
	return rows.Err()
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
		case "missing", "stale_revision", string(domain.AcceptanceCheckCancelled):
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
	if other, ok := latestAny[spec.ID]; ok {
		if targetRevision == "" && other.State.IsActive() {
			base.Status = string(other.State)
			base.RunID = other.ID
			base.Revision = other.Revision
			base.Summary = other.Summary
			return base, fmt.Sprintf("%s (%s) is %s for %s", spec.ID, spec.Kind, other.State, shortRev(other.Revision))
		}
		if targetRevision == "" || other.Revision != targetRevision {
			base.Status = "stale_revision"
			base.RunID = other.ID
			base.Revision = other.Revision
			if targetRevision != "" {
				base.Summary = fmt.Sprintf("last %s on %s, re-run required for %s", other.State, shortRev(other.Revision), shortRev(targetRevision))
				return base, fmt.Sprintf("%s (%s) stale revision (%s != %s)", spec.ID, spec.Kind, shortRev(other.Revision), shortRev(targetRevision))
			}
			base.Summary = fmt.Sprintf("last %s on %s, re-run required for current cards", other.State, shortRev(other.Revision))
			return base, fmt.Sprintf("%s (%s) stale revision (%s)", spec.ID, spec.Kind, shortRev(other.Revision))
		}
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

func latestUnsupersededRun(runs []domain.AcceptanceCheckRun) *domain.AcceptanceCheckRun {
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].SupersededBy == "" && runs[i].Revision != "" {
			return &runs[i]
		}
	}
	return nil
}

func (t *requestTx) effectiveInspectionRevision(explicitRevision string) (string, error) {
	if explicitRevision != "" {
		if !validRevision(explicitRevision) {
			return "", domain.Invalid("exact revision required")
		}
		return explicitRevision, nil
	}
	if t.request.Result != nil && t.request.Result.Revision != "" {
		return t.request.Result.Revision, nil
	}
	criteria, err := loadRequestAcceptanceCriteriaTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID)
	if err != nil || criteria == nil || len(criteria.Checks) == 0 {
		return "", err
	}
	runs, err := loadRequestAcceptanceRunsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return "", err
	}
	latestRun := latestUnsupersededRun(runs)
	cards, _, ready, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) && domErr.Code == "conflict" {
			return "", nil
		}
		return "", err
	}
	if !ready || len(cards) == 0 {
		return "", nil
	}
	return t.resolveReadyInspectionRevision(criteria, latestRun, cards)
}

func (t *requestTx) resolveReadyInspectionRevision(
	criteria *domain.RequestAcceptanceCriteria,
	latestRun *domain.AcceptanceCheckRun,
	cards []domain.VerifiedCard,
) (string, error) {
	if latestRun != nil && slices.Equal(cards, latestRun.Cards) {
		return latestRun.Revision, nil
	}
	if reviewRev, err := t.latestReviewRevisionForCards(cards); err != nil {
		return "", err
	} else if reviewRev != "" {
		return reviewRev, nil
	}
	if shared := sharedCardRevision(cards); shared != "" {
		return shared, nil
	}
	return "", nil
}

func (t *requestTx) latestReviewRevisionForCards(cards []domain.VerifiedCard) (string, error) {
	hasReviews, err := hasTable(t.ctx, t.tx, "request_reviews")
	if err != nil || !hasReviews {
		return "", err
	}
	var raw []byte
	err = t.tx.QueryRowContext(t.ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY rowid DESC LIMIT 1", t.RequestID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var rev domain.RequestReview
	if err := json.Unmarshal(raw, &rev); err != nil {
		return "", err
	}
	if rev.HeadRevision != "" && slices.Equal(cards, rev.Cards) {
		return rev.HeadRevision, nil
	}
	return "", nil
}

func sharedCardRevision(cards []domain.VerifiedCard) string {
	if len(cards) == 0 || cards[0].Revision == "" {
		return ""
	}
	first := cards[0].Revision
	for _, c := range cards[1:] {
		if c.Revision != first {
			return ""
		}
	}
	return first
}

// CandidateRevisionHint carries an optional Git-verified bound branch tip
// (or explicit invalid-tip verdict) from app.RequestWorkspaces into store reads.
type CandidateRevisionHint struct {
	Revision string
	Invalid  bool
}

func (t *requestTx) effectiveInspectionRevisionWithHint(explicitRevision string, hint CandidateRevisionHint) (string, error) {
	if explicitRevision != "" {
		if !validRevision(explicitRevision) {
			return "", domain.Invalid("exact revision required")
		}
		return explicitRevision, nil
	}
	if t.request.Result != nil && t.request.Result.Revision != "" {
		return t.request.Result.Revision, nil
	}
	if hint.Invalid {
		return "", nil
	}
	// When the app layer verified the live bound branch tip for an open
	// all-cards-accepted request, it strictly supersedes any stale SQLite
	// run/review/card revision so close readiness matches ValidateCloseRevisions.
	if validRevision(hint.Revision) {
		return hint.Revision, nil
	}
	return t.effectiveInspectionRevision("")
}

func (t *requestTx) enrichRequestAcceptance(req *domain.Request) error {
	return t.enrichRequestAcceptanceWithHint(req, CandidateRevisionHint{})
}

func (t *requestTx) enrichRequestAcceptanceWithHint(req *domain.Request, hint CandidateRevisionHint) error {
	if req.UsesTaskResult() {
		criteria, status, outcomes, err := evaluateTaskResultRequestAcceptanceTx(t.ctx, t.tx, *req, "")
		if err != nil || criteria == nil {
			return err
		}
		req.AcceptanceCriteria = criteria
		req.AcceptanceStatus = status
		req.AcceptanceChecks = outcomes
		return nil
	}
	criteria, err := loadRequestAcceptanceCriteriaTx(t.ctx, t.tx, req.ID, req.ProjectID)
	if err != nil || criteria == nil || len(criteria.Checks) == 0 {
		return err
	}
	rev, err := t.effectiveInspectionRevisionWithHint("", hint)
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

// CandidateRevisionProbe holds the bound workspace and accepted card revisions
// needed to verify an integrated candidate tip in Git for an open request whose
// cards are all accepted.
type CandidateRevisionProbe struct {
	RequestID string
	Workspace RequestWorkspace
	CardRevs  []string
}

// CandidateRevisionProbeInput reports whether requestID needs a read-only Git
// bound-branch tip verification to anchor close readiness to the live branch tip.
func (s *Store) CandidateRevisionProbeInput(ctx context.Context, requestID string) (CandidateRevisionProbe, bool, error) {
	if !observerUUID(requestID) {
		return CandidateRevisionProbe{}, false, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return CandidateRevisionProbe{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	probe, needed, err := candidateRevisionProbeTx(ctx, tx, requestID)
	if err != nil {
		return CandidateRevisionProbe{}, false, err
	}
	return probe, needed, tx.Commit()
}

// ListCandidateRevisionProbeInputs returns the in-progress ready-workspace
// requests in projectID whose cards are all accepted and thus need live Git
// tip verification for accurate close readiness.
func (s *Store) ListCandidateRevisionProbeInputs(ctx context.Context, projectID string) ([]CandidateRevisionProbe, error) {
	if !observerUUID(projectID) {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT r.id
 FROM work_requests r
 JOIN request_workspaces w ON w.request_id = r.id
 WHERE r.project_id=? AND json_extract(r.record,'$.state')='in_progress' AND w.state=?`,
		projectID, RequestWorkspaceReady)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []CandidateRevisionProbe
	for _, id := range ids {
		probe, needed, pErr := candidateRevisionProbeTx(ctx, tx, id)
		if pErr != nil {
			return nil, pErr
		}
		if needed {
			out = append(out, probe)
		}
	}
	return out, tx.Commit()
}

func candidateRevisionProbeTx(ctx context.Context, tx *sql.Tx, requestID string) (CandidateRevisionProbe, bool, error) {
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return CandidateRevisionProbe{}, false, nil
	}
	if req.State != "in_progress" || req.Result != nil || !req.HasSupportedProtocol() || req.UsesTaskResult() {
		return CandidateRevisionProbe{}, false, nil
	}
	cards, _, ready, err := loadReadyCandidateCardsTx(ctx, tx, requestID, req.ProtocolVersion)
	if err != nil || !ready || len(cards) == 0 {
		return CandidateRevisionProbe{}, false, nil
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, requestID)
	if err != nil || !hasWS || ws.State != RequestWorkspaceReady {
		return CandidateRevisionProbe{}, false, err
	}
	cardRevs := make([]string, 0, len(cards))
	for _, c := range cards {
		if c.Revision != "" {
			cardRevs = append(cardRevs, c.Revision)
		}
	}
	if len(cardRevs) != len(cards) {
		return CandidateRevisionProbe{}, false, nil
	}
	return CandidateRevisionProbe{RequestID: requestID, Workspace: ws, CardRevs: cardRevs}, true, nil
}

func filterRunCardsForActor(cards []domain.VerifiedCard, actor string) []domain.VerifiedCard {
	if actor == domain.RequestOwner || actor == domain.Coordinator {
		return cards
	}
	if len(cards) == 0 {
		return nil
	}
	var own []domain.VerifiedCard
	for _, c := range cards {
		if c.CardID == actor {
			own = append(own, c)
		}
	}
	return own
}

func normalizeChecksPageLimit(limit int) int {
	if limit == 0 {
		return 100
	}
	if limit > 500 {
		return 500
	}
	return limit
}

func (t *requestTx) loadAcceptanceSnapshot(q RequestQuery) (domain.RequestAcceptanceSnapshot, error) {
	if q.After < 0 || q.WaiversAfter < 0 {
		return domain.RequestAcceptanceSnapshot{}, domain.Invalid("invalid request page")
	}
	runsLimit := normalizeChecksPageLimit(q.Limit)
	waiversLimit := normalizeChecksPageLimit(q.WaiversLimit)
	rev, err := t.effectiveInspectionRevisionWithHint(q.Revision, q.ResolvedCandidate)
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	var (
		criteria *domain.RequestAcceptanceCriteria
		status   domain.RequestAcceptanceStatus
		outcomes []domain.AcceptanceCheckOutcome
	)
	if t.request.UsesTaskResult() {
		criteria, status, outcomes, err = evaluateTaskResultRequestAcceptanceTx(t.ctx, t.tx, t.request, q.Revision)
	} else {
		criteria, status, outcomes, _, err = evaluateAcceptanceChecksTx(t.ctx, t.tx, t.request.ProjectID, t.RequestID, rev)
	}
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	if outcomes == nil {
		outcomes = []domain.AcceptanceCheckOutcome{}
	}
	reviewRequired, err := t.resolvedReviewRequired()
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	reqForProgress := t.request
	reqForProgress.ReviewRequired = reviewRequired
	// Request-wide progress always reflects the request's CURRENT candidate/result
	// revision (anchored to the Git-verified bound-branch tip when available),
	// never an arbitrary historical ?revision=... query filter.
	progressRev := rev
	progressOutcomes := outcomes
	if q.Revision != "" {
		currentRev, curErr := t.effectiveInspectionRevisionWithHint("", q.ResolvedCandidate)
		if curErr != nil {
			return domain.RequestAcceptanceSnapshot{}, curErr
		}
		progressRev = currentRev
		if t.request.UsesTaskResult() {
			_, _, curOutcomes, evalErr := evaluateTaskResultRequestAcceptanceTx(t.ctx, t.tx, t.request, "")
			if evalErr != nil {
				return domain.RequestAcceptanceSnapshot{}, evalErr
			}
			progressOutcomes = curOutcomes
		} else if currentRev != rev {
			_, _, curOutcomes, _, evalErr := evaluateAcceptanceChecksTx(t.ctx, t.tx, t.request.ProjectID, t.RequestID, currentRev)
			if evalErr != nil {
				return domain.RequestAcceptanceSnapshot{}, evalErr
			}
			progressOutcomes = curOutcomes
		}
	}
	prog, err := buildRequestProgressTxWithOpts(t.ctx, t.tx, reqForProgress, criteria, progressOutcomes, progressRev, progressReadOpts{
		CandidateInvalid: q.ResolvedCandidate.Invalid,
		AcceptancePolicy: q.AcceptancePolicy,
		CallerClaim:      t.Claim,
	})
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	snap := domain.RequestAcceptanceSnapshot{
		RequestID: t.RequestID,
		ProjectID: t.request.ProjectID,
		Criteria:  criteria,
		Status:    status,
		Progress:  &prog,
		Revision:  rev,
		Checks:    outcomes,
		Runs:      []domain.AcceptanceCheckRun{},
		Waivers:   []domain.AcceptanceCheckWaiver{},
	}
	baseEncoded, err := json.Marshal(snap)
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	remaining := max(requestResponseBytes-len(baseEncoded)-1024, 0)
	// Reserve at least 25% of the remaining budget so run history never starves
	// waiver pagination from making forward progress.
	runsBudget := (remaining * 3) / 4
	runs, runsNext, runsTrunc, usedRuns, err := t.loadAcceptanceRunsPage(q.After, runsLimit, runsBudget)
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	waiversBudget := max(remaining-usedRuns, 0)
	waivers, waiversNext, waiversTrunc, err := t.loadAcceptanceWaiversPage(q.WaiversAfter, waiversLimit, waiversBudget)
	if err != nil {
		return domain.RequestAcceptanceSnapshot{}, err
	}
	snap.Runs = runs
	snap.RunsNextAfter = runsNext
	snap.Waivers = waivers
	snap.WaiversNextAfter = waiversNext
	snap.Truncated = runsTrunc || waiversTrunc
	return snap, nil
}

func (t *requestTx) loadAcceptanceRunsPage(after int64, limit, budget int) (out []domain.AcceptanceCheckRun, nextAfter int64, truncated bool, usedBytes int, err error) {
	out = []domain.AcceptanceCheckRun{}
	exists, err := hasTable(t.ctx, t.tx, "request_acceptance_runs")
	if err != nil || !exists {
		return out, 0, false, 0, err
	}
	rows, err := t.tx.QueryContext(t.ctx, `SELECT rowid, record FROM request_acceptance_runs
 WHERE request_id=? AND rowid>? ORDER BY rowid ASC LIMIT ?`, t.RequestID, after, limit+1)
	if err != nil {
		return nil, 0, false, 0, err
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
		var raw []byte
		if err := rows.Scan(&rowID, &raw); err != nil {
			return nil, 0, false, 0, err
		}
		var run domain.AcceptanceCheckRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return nil, 0, false, 0, err
		}
		run.Cards = filterRunCardsForActor(run.Cards, t.Actor)
		encoded, err := json.Marshal(run)
		if err != nil {
			return nil, 0, false, 0, err
		}
		if usedBytes+len(encoded)+1 > budget {
			if len(out) == 0 {
				run.Cards = nil
				encoded, err = json.Marshal(run)
				if err != nil {
					return nil, 0, false, 0, err
				}
			} else {
				nextAfter = cursor
				truncated = true
				break
			}
		}
		usedBytes += len(encoded) + 1
		cursor = rowID
		out = append(out, run)
	}
	return out, nextAfter, truncated, usedBytes, rows.Err()
}

func (t *requestTx) loadAcceptanceWaiversPage(after int64, limit, budget int) (out []domain.AcceptanceCheckWaiver, nextAfter int64, truncated bool, err error) {
	out = []domain.AcceptanceCheckWaiver{}
	exists, err := hasTable(t.ctx, t.tx, "request_acceptance_waivers")
	if err != nil || !exists {
		return out, 0, false, err
	}
	rows, err := t.tx.QueryContext(t.ctx, `SELECT rowid, record FROM request_acceptance_waivers
 WHERE request_id=? AND rowid>? ORDER BY rowid ASC LIMIT ?`, t.RequestID, after, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rows.Close() }()
	var cursor int64
	used := 0
	for rows.Next() {
		if len(out) == limit {
			nextAfter = cursor
			truncated = true
			break
		}
		var rowID int64
		var raw []byte
		if err := rows.Scan(&rowID, &raw); err != nil {
			return nil, 0, false, err
		}
		var w domain.AcceptanceCheckWaiver
		if err := json.Unmarshal(raw, &w); err != nil {
			return nil, 0, false, err
		}
		encoded, err := json.Marshal(w)
		if err != nil {
			return nil, 0, false, err
		}
		if used+len(encoded)+1 > budget {
			if len(out) > 0 {
				nextAfter = cursor
				truncated = true
				break
			}
		}
		used += len(encoded) + 1
		cursor = rowID
		out = append(out, w)
	}
	return out, nextAfter, truncated, rows.Err()
}

func (t *requestTx) requireRunChecksReady() error {
	if t.Actor != domain.RequestOwner {
		return t.requireReviewFlowCloseReady()
	}
	if !t.request.UsesReviewFlow() {
		return nil
	}
	targetParticipant, err := acceptanceBlockParticipantTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	var devBusy bool
	if t.request.IsDirectMode() {
		// In direct mode, allow owner run-checks retry when the primary card is
		// blocked strictly by an acceptance check (reject setup/running or other blocks).
		if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments
 WHERE request_id=? AND participant!=? AND (phase IN ('setup','running') OR (phase='blocked' AND participant!=?))
)`, t.RequestID, domain.Coordinator, targetParticipant).Scan(&devBusy); err != nil {
			return err
		}
	} else {
		if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments
 WHERE request_id=? AND participant!=? AND phase IN ('setup','running','blocked')
)`, t.RequestID, domain.Coordinator).Scan(&devBusy); err != nil {
			return err
		}
	}
	if devBusy {
		return domain.Conflict("request has an active or blocked developer assignment")
	}
	var targetPhase string
	err = t.tx.QueryRowContext(t.ctx, `SELECT phase FROM acp_assignments
 WHERE request_id=? AND participant=?`, t.RequestID, targetParticipant).Scan(&targetPhase)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch targetPhase {
	case "setup", "running":
		if targetParticipant == domain.Coordinator {
			return domain.Conflict("coordinator turn is active")
		}
		return domain.Conflict("assignment turn is active")
	case "blocked":
		_, isCheckBlock, err := latestCoordinatorBlockIsAcceptanceCheckTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return err
		}
		if !isCheckBlock {
			return domain.Conflict("request is blocked pending owner recovery for another workflow stage")
		}
	}
	return nil
}

func runnableAcceptanceSpecs(checks []domain.AcceptanceCheckSpec, policy *AcceptanceCheckPolicy, waived map[string]domain.AcceptanceCheckWaiver) []domain.AcceptanceCheckSpec {
	var out []domain.AcceptanceCheckSpec
	for _, spec := range checks {
		if _, isWaived := waived[spec.ID]; isWaived && policy != nil && !policy.Profiles[spec.Profile] {
			continue
		}
		out = append(out, spec)
	}
	return out
}

func validateRunChecksPolicy(criteria *domain.RequestAcceptanceCriteria, policy *AcceptanceCheckPolicy, waived map[string]domain.AcceptanceCheckWaiver) error {
	if policy == nil {
		return nil
	}
	if policy.Unavailable {
		return domain.Conflict("trusted acceptance check worker is not configured for project")
	}
	for _, spec := range criteria.Checks {
		if _, isWaived := waived[spec.ID]; isWaived {
			continue
		}
		if !policy.Profiles[spec.Profile] {
			return domain.Conflict(fmt.Sprintf("trusted acceptance check profile %q is not configured for project", spec.Profile))
		}
	}
	if len(runnableAcceptanceSpecs(criteria.Checks, policy, waived)) == 0 {
		return domain.Conflict("all required acceptance checks are already waived for this revision")
	}
	return nil
}

func (t *requestTx) planRunChecksAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool, policy *AcceptanceCheckPolicy) (RequestMutationPlan, error) {
	if t.request.State != "in_progress" {
		return RequestMutationPlan{}, domain.Conflict("request must be in progress")
	}
	_, cards, err := t.validateRunChecksPreconditions(in, nil, policy)
	if err != nil {
		return RequestMutationPlan{}, err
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

func (t *requestTx) validateRunChecksPreconditions(in RequestInput, guard *RequestCommitGuard, policy *AcceptanceCheckPolicy) (*domain.RequestAcceptanceCriteria, []domain.VerifiedCard, error) {
	if t.request.UsesTaskResult() {
		return nil, nil, domain.Conflict("task_result_v1 requests run acceptance checks per card via card-run-checks")
	}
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
	waivers, err := loadRequestAcceptanceWaiversTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return nil, nil, err
	}
	waiverByCheck := indexWaiversForRevision(t.request.ProjectID, t.RequestID, criteria.Version, in.Revision, waivers)
	if err := validateRunChecksPolicy(criteria, policy, waiverByCheck); err != nil {
		return nil, nil, err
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
	var policy *AcceptanceCheckPolicy
	if guard != nil {
		policy = guard.AcceptancePolicy
	}
	criteria, cards, err := t.validateRunChecksPreconditions(in, guard, policy)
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
	if err := supersedeAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_superseded"); err != nil {
		return nil, err
	}
	created, err := t.insertQueuedAcceptanceRuns(criteria, cards, runGroupID, nextAttempt, in.Revision, policy)
	if err != nil {
		return nil, err
	}
	if err := releaseAcceptanceCheckBlockIfOwnerTx(t.ctx, t.tx, t.RequestID, t.Actor, t.now, "owner_run_checks"); err != nil {
		return nil, err
	}
	// Omit repeated full card snapshots from the POST receipt so large
	// multi-card requests stay well within the 4 MiB CLI response budget while
	// durable run rows retain their complete verified card snapshots.
	receipt := make([]domain.AcceptanceCheckRun, len(created))
	for i := range created {
		receipt[i] = created[i]
		receipt[i].Cards = nil
	}
	return receipt, nil
}

func (t *requestTx) insertQueuedAcceptanceRuns(criteria *domain.RequestAcceptanceCriteria, cards []domain.VerifiedCard, runGroupID string, nextAttempt int, revision string, policy *AcceptanceCheckPolicy) ([]domain.AcceptanceCheckRun, error) {
	cardsJSON, err := json.Marshal(cards)
	if err != nil {
		return nil, err
	}
	created := make([]domain.AcceptanceCheckRun, 0, len(criteria.Checks))
	waivers, err := loadRequestAcceptanceWaiversTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return nil, err
	}
	waiverByCheck := indexWaiversForRevision(t.request.ProjectID, t.RequestID, criteria.Version, revision, waivers)
	runnable := runnableAcceptanceSpecs(criteria.Checks, policy, waiverByCheck)
	if len(runnable) == 0 {
		return nil, domain.Conflict("all required acceptance checks are already waived for this revision")
	}
	for _, spec := range runnable {
		var digest string
		if policy != nil && policy.ProfileDigests != nil {
			digest = policy.ProfileDigests[spec.Profile]
		}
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
			ConfigDigest:    digest,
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

func acceptanceCheckSourceID(runGroupID, checkRunID, participant string) string {
	mode := "failed"
	if participant != "" {
		mode = "blocked"
	}
	if checkRunID != "" {
		return "acceptance_check:" + runGroupID + ":" + checkRunID + ":" + mode
	}
	return "acceptance_check:" + runGroupID + ":" + mode
}

func parseAcceptanceCheckSourceID(sourceID string) (runGroupID, checkRunID string, blockedMode, ok bool) {
	rest := strings.TrimPrefix(sourceID, "acceptance_check:")
	if rest == "" || rest == sourceID {
		return "", "", false, false
	}
	if before, found := strings.CutSuffix(rest, ":blocked"); found && before != "" {
		blockedMode = true
		rest = before
	} else if before, found := strings.CutSuffix(rest, ":failed"); found && before != "" {
		rest = before
	}
	if g, r, hasRun := strings.Cut(rest, ":"); hasRun && g != "" && r != "" {
		return g, r, blockedMode, true
	}
	return rest, "", blockedMode, true
}

func supersedeAcceptanceBlockSignalsTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string) error {
	if err := supersedeAcceptanceBlockNotificationsTx(ctx, tx, requestID, now, reason, false); err != nil {
		return err
	}
	if err := supersedeAcceptanceBlockCallbacksTx(ctx, tx, requestID, now, reason, false); err != nil {
		return err
	}
	return supersedeAcceptanceBlockReactionsTx(ctx, tx, requestID, now, reason, false)
}

func supersedeParticipantlessAcceptanceBlockSignalsTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string) error {
	if err := supersedeAcceptanceBlockNotificationsTx(ctx, tx, requestID, now, reason, true); err != nil {
		return err
	}
	if err := supersedeAcceptanceBlockCallbacksTx(ctx, tx, requestID, now, reason, true); err != nil {
		return err
	}
	return supersedeAcceptanceBlockReactionsTx(ctx, tx, requestID, now, reason, true)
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

func acceptanceBlockParticipantTx(ctx context.Context, tx *sql.Tx, requestID string) (string, error) {
	directMode, err := isDirectRequestTx(ctx, tx, requestID)
	if err != nil || !directMode {
		return domain.Coordinator, err
	}
	var cardID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM request_cards WHERE request_id=? ORDER BY rowid ASC LIMIT 1`, requestID).Scan(&cardID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return cardID, err
}

func latestCoordinatorBlockIsAcceptanceCheckTx(ctx context.Context, tx *sql.Tx, requestID string) (string, bool, error) {
	exists, err := hasTable(ctx, tx, "request_events")
	if err != nil || !exists {
		return "", false, err
	}
	participant, err := acceptanceBlockParticipantTx(ctx, tx, requestID)
	if err != nil || participant == "" {
		return "", false, err
	}
	var eventID, blockSource string
	err = tx.QueryRowContext(ctx, `SELECT event_id, coalesce(json_extract(record,'$.block_source'),'')
 FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.participant')=?
 ORDER BY seq DESC LIMIT 1`, requestID, participant).Scan(&eventID, &blockSource)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return eventID, blockSource == domain.RequestBlockSourceAcceptanceCheck, nil
}

func coordinatorBlockedByAcceptanceEventTx(ctx context.Context, tx *sql.Tx, requestID, expectedEventID string) (string, bool, error) {
	participant, err := acceptanceBlockParticipantTx(ctx, tx, requestID)
	if err != nil || participant == "" {
		return "", false, err
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
		requestID, participant).Scan(&blocked); err != nil || !blocked {
		return "", false, err
	}
	evID, isAccCoordBlock, err := latestCoordinatorBlockIsAcceptanceCheckTx(ctx, tx, requestID)
	if err != nil || !isAccCoordBlock || evID == "" {
		return "", false, err
	}
	if expectedEventID != "" && evID != expectedEventID {
		return "", false, nil
	}
	return evID, true, nil
}

func recordAcceptanceBlockResolutionTx(ctx context.Context, tx *sql.Tx, requestID, eventID, participant, now, resolvedBy, reason string) error {
	if eventID == "" {
		return nil
	}
	hasResTable, err := hasTable(ctx, tx, "request_acceptance_block_resolutions")
	if err != nil || !hasResTable {
		return err
	}
	if participant == "" {
		participant = domain.Coordinator
	}
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO request_acceptance_block_resolutions(
 id,request_id,block_event_id,participant,resolved_at,resolved_by,reason
) VALUES(?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), requestID, eventID, participant, now, resolvedBy, reason)
	return err
}

func releaseAcceptanceCheckBlockIfOwnerTx(ctx context.Context, tx *sql.Tx, requestID, actor, now, reason string) error {
	if actor != domain.RequestOwner {
		return nil
	}
	return releaseAcceptanceCheckCoordBlockTx(ctx, tx, requestID, now, actor, reason)
}

func releaseAcceptanceCheckCoordBlockTx(ctx context.Context, tx *sql.Tx, requestID, now, resolvedBy, reason string) error {
	return releaseAcceptanceCheckCoordBlockForEventTx(ctx, tx, requestID, "", now, resolvedBy, reason)
}

func releaseAcceptanceCheckCoordBlockForEventTx(ctx context.Context, tx *sql.Tx, requestID, expectedEventID, now, resolvedBy, reason string) error {
	evID, owned, err := coordinatorBlockedByAcceptanceEventTx(ctx, tx, requestID, expectedEventID)
	if err != nil || !owned {
		return err
	}
	participant, err := acceptanceBlockParticipantTx(ctx, tx, requestID)
	if err != nil || participant == "" {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle'
 WHERE request_id=? AND participant=? AND phase='blocked'`, requestID, participant)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	return recordAcceptanceBlockResolutionTx(ctx, tx, requestID, evID, participant, now, resolvedBy, reason)
}

func acceptanceRunGroupMatchesCurrentCandidateTx(ctx context.Context, tx *sql.Tx, requestID, runGroupID string) (bool, error) {
	var reqRaw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID).Scan(&reqRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var req domain.Request
	if err := json.Unmarshal(reqRaw, &req); err != nil {
		return false, err
	}
	if domain.IsRequestClosed(req.State) {
		return false, nil
	}
	var runRaw []byte
	err = tx.QueryRowContext(ctx, `SELECT record FROM request_acceptance_runs
 WHERE request_id=? AND run_group_id=? AND superseded_by='' LIMIT 1`, requestID, runGroupID).Scan(&runRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var run domain.AcceptanceCheckRun
	if err := json.Unmarshal(runRaw, &run); err != nil {
		return false, err
	}
	cards, _, ready, err := loadReadyCandidateCardsTx(ctx, tx, requestID, req.ProtocolVersion)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) && domErr.Code == "conflict" {
			return false, nil
		}
		return false, err
	}
	if !ready || len(cards) == 0 {
		return false, nil
	}
	if len(run.Cards) > 0 {
		return slices.Equal(cards, run.Cards), nil
	}
	if len(cards) == 1 && cards[0].Revision != "" {
		return cards[0].Revision == run.Revision, nil
	}
	return true, nil
}

func parseCardAcceptanceSourceID(sourceID string) (cardID, runID, state string, ok bool) {
	rest, found := strings.CutPrefix(sourceID, "card_acceptance:")
	if !found || rest == "" {
		return "", "", "", false
	}
	cardID, afterCard, ok1 := strings.Cut(rest, ":")
	if !ok1 || !observerUUID(cardID) {
		return "", "", "", false
	}
	runID, state, ok2 := strings.Cut(afterCard, ":")
	if !ok2 || !observerUUID(runID) || state == "" {
		return "", "", "", false
	}
	return cardID, runID, state, true
}

func cardAcceptanceNotificationSourceActiveTx(ctx context.Context, tx *sql.Tx, n domain.RequestNotification, cardID, runID string) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasTbl {
		return false, err
	}
	row := tx.QueryRowContext(ctx, `SELECT `+cardAcceptanceRunCols+`
 FROM card_acceptance_runs
 WHERE request_id=? AND card_id=? AND id=? AND superseded_by=''`, n.RequestID, cardID, runID)
	run, err := scanCardAcceptanceRunRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !run.State.IsBlocking() || run.State == domain.AcceptanceCheckFailed {
		return false, nil
	}
	if active, err := hasActiveCardAcceptanceChecksTx(ctx, tx, cardID); err != nil || active {
		return false, err
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
		n.RequestID, cardID).Scan(&blocked); err != nil || !blocked {
		return false, err
	}
	evID, _, isAcc, err := latestCardBlockIsAcceptanceCheckTx(ctx, tx, n.RequestID, cardID)
	if err != nil || !isAcc {
		return false, err
	}
	if n.EventID != "" && evID != n.EventID {
		return false, nil
	}
	return true, nil
}

func acceptanceCheckNotificationSourceActiveTx(ctx context.Context, tx *sql.Tx, n domain.RequestNotification) (bool, error) {
	if cardID, runID, _, ok := parseCardAcceptanceSourceID(n.SourceID); ok {
		return cardAcceptanceNotificationSourceActiveTx(ctx, tx, n, cardID, runID)
	}
	exists, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !exists {
		return false, err
	}
	runGroupID, checkRunID, blockedMode, ok := parseAcceptanceCheckSourceID(n.SourceID)
	if !ok {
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
	if active, err := hasActiveAcceptanceChecksTx(ctx, tx, n.RequestID); err != nil || active {
		return false, err
	}
	if checkRunID != "" {
		if latestCheckRunID, _, _, found, lErr := lookupLatestAcceptanceBlockEventForGroupTx(ctx, tx, n.RequestID, runGroupID); lErr != nil {
			return false, lErr
		} else if found && latestCheckRunID != "" && latestCheckRunID != checkRunID {
			return false, nil
		}
	}
	_, _, _, reasons, err := evaluateAcceptanceChecksTx(ctx, tx, projectID, n.RequestID, revision)
	if err != nil || len(reasons) == 0 {
		return false, err
	}
	if blockedMode || n.Participant != "" {
		return acceptanceCheckBlockedParticipantActiveTx(ctx, tx, n.RequestID, n.Participant)
	}
	return acceptanceRunGroupMatchesCurrentCandidateTx(ctx, tx, n.RequestID, runGroupID)
}

func acceptanceCheckBlockedParticipantActiveTx(ctx context.Context, tx *sql.Tx, requestID, participant string) (bool, error) {
	if participant == "" {
		var err error
		participant, err = acceptanceBlockParticipantTx(ctx, tx, requestID)
		if err != nil || participant == "" {
			return false, err
		}
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
		requestID, participant).Scan(&blocked); err != nil || !blocked {
		return false, err
	}
	_, isAcc, err := latestCoordinatorBlockIsAcceptanceCheckTx(ctx, tx, requestID)
	return isAcc, err
}

func cardAcceptanceSourceID(cardID, runID, state string) string {
	return fmt.Sprintf("card_acceptance:%s:%s:%s", cardID, runID, state)
}

func cardAcceptanceSourceIDFromEventTx(ctx context.Context, tx *sql.Tx, requestID, eventID string) (string, bool, error) {
	if eventID == "" {
		return "", false, nil
	}
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return "", false, err
	}
	var cardID, runID, state string
	err = tx.QueryRowContext(ctx, `SELECT
 coalesce(json_extract(record,'$.card_id'),''),
 coalesce(json_extract(record,'$.check_run_id'),''),
 coalesce(json_extract(record,'$.check_state'),'')
 FROM request_events
 WHERE event_id=? AND request_id=? AND kind='work_blocked' AND json_extract(record,'$.block_source')='acceptance_check'`,
		eventID, requestID).Scan(&cardID, &runID, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if cardID == "" || runID == "" || state == "" {
		return "", false, nil
	}
	return cardAcceptanceSourceID(cardID, runID, state), true, nil
}

func resolveBlockReactionAcceptanceSourceIDTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (string, error) {
	if r.SourceID != "" || r.EventID == "" {
		return r.SourceID, nil
	}
	cardSrc, ok, err := cardAcceptanceSourceIDFromEventTx(ctx, tx, r.RequestID, r.EventID)
	if err != nil || !ok {
		return "", err
	}
	return cardSrc, nil
}

func acceptanceCheckBlockReactionSourceActiveTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (bool, error) {
	sourceID, err := resolveBlockReactionAcceptanceSourceIDTx(ctx, tx, r)
	if err != nil {
		return false, err
	}
	if sourceID != "" {
		return acceptanceCheckNotificationSourceActiveTx(ctx, tx, domain.RequestNotification{
			RequestID:   r.RequestID,
			Kind:        domain.NotificationKindWorkBlocked,
			SourceID:    sourceID,
			BlockSource: r.BlockSource,
			Participant: r.Participant,
			EventID:     r.EventID,
		})
	}
	expectedParticipant, err := acceptanceBlockParticipantTx(ctx, tx, r.RequestID)
	if err != nil || expectedParticipant == "" || r.Participant != expectedParticipant {
		return false, err
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
		r.RequestID, r.Participant).Scan(&blocked); err != nil || !blocked {
		return false, err
	}
	evID, isAcc, err := latestCoordinatorBlockIsAcceptanceCheckTx(ctx, tx, r.RequestID)
	if err != nil || !isAcc {
		return false, err
	}
	if r.EventID != "" && evID != r.EventID {
		return false, nil
	}
	groupID, revision, projectID, ok, err := loadLatestUnsupersededRunGroupMetaTx(ctx, tx, r.RequestID)
	if err != nil || !ok || groupID == "" {
		return false, err
	}
	if active, err := hasActiveAcceptanceChecksTx(ctx, tx, r.RequestID); err != nil || active {
		return false, err
	}
	_, _, _, reasons, err := evaluateAcceptanceChecksTx(ctx, tx, projectID, r.RequestID, revision)
	if err != nil {
		return false, err
	}
	return len(reasons) > 0, nil
}

func loadLatestUnsupersededRunGroupMetaTx(ctx context.Context, tx *sql.Tx, requestID string) (groupID, revision, projectID string, ok bool, err error) {
	exists, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !exists {
		return "", "", "", false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT run_group_id, revision, project_id FROM request_acceptance_runs
 WHERE request_id=? AND superseded_by='' ORDER BY attempt DESC, rowid DESC LIMIT 1`, requestID).Scan(&groupID, &revision, &projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	return groupID, revision, projectID, true, nil
}

func resolveActiveAcceptanceBlockCandidateTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID string,
	blockedSet map[string]bool,
) (cand notificationCandidate, active bool, coveredParticipant string, err error) {
	groupID, revision, projectID, ok, err := loadLatestUnsupersededRunGroupMetaTx(ctx, tx, requestID)
	if err != nil || !ok {
		return notificationCandidate{}, false, "", err
	}
	if isActive, err := hasActiveAcceptanceChecksTx(ctx, tx, requestID); err != nil || isActive {
		return notificationCandidate{}, false, "", err
	}
	_, _, _, reasons, err := evaluateAcceptanceChecksTx(ctx, tx, projectID, requestID, revision)
	if err != nil || len(reasons) == 0 {
		return notificationCandidate{}, false, "", err
	}
	checkRunID, evID, participant, found, err := lookupLatestAcceptanceBlockEventForGroupTx(ctx, tx, requestID, groupID)
	if err != nil || !found {
		return notificationCandidate{}, false, "", err
	}
	if participant != "" {
		if !blockedSet[participant] {
			return notificationCandidate{}, false, "", nil
		}
		_, isAcc, err := latestCoordinatorBlockIsAcceptanceCheckTx(ctx, tx, requestID)
		if err != nil || !isAcc {
			return notificationCandidate{}, false, "", err
		}
		coveredParticipant = participant
	} else {
		matches, err := acceptanceRunGroupMatchesCurrentCandidateTx(ctx, tx, requestID, groupID)
		if err != nil || !matches {
			return notificationCandidate{}, false, "", err
		}
	}
	return notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    acceptanceCheckSourceID(groupID, checkRunID, participant),
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: participant,
		EventID:     evID,
	}, true, coveredParticipant, nil
}

func lookupLatestAcceptanceBlockEventForGroupTx(ctx context.Context, tx *sql.Tx, requestID, runGroupID string) (checkRunID, eventID, participant string, found bool, err error) {
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return "", "", "", false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(e.record,'$.check_run_id'),''), e.event_id, coalesce(json_extract(e.record,'$.participant'),'')
 FROM request_events e
 WHERE e.request_id=? AND e.kind='work_blocked'
   AND json_extract(e.record,'$.block_source')='acceptance_check'
   AND EXISTS(
     SELECT 1 FROM request_acceptance_runs r
     WHERE r.request_id=e.request_id AND r.run_group_id=? AND r.id=json_extract(e.record,'$.check_run_id')
   )
 ORDER BY e.seq DESC LIMIT 1`, requestID, runGroupID).Scan(&checkRunID, &eventID, &participant)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	return checkRunID, eventID, participant, true, nil
}

func (t *requestTx) validateWaiveInput(in RequestInput) (*domain.RequestAcceptanceCriteria, error) {
	if t.Actor != domain.RequestOwner || t.Claim != "" {
		return nil, requestDenied()
	}
	if t.request.UsesTaskResult() {
		return nil, domain.Conflict("request-level acceptance check waivers are not supported for task_result_v1")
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
	inspectedRev, err := t.effectiveInspectionRevision("")
	if err != nil || (inspectedRev != "" && inspectedRev != waivedRev) {
		return err
	}
	groupID, groupRev, _, hasGroup, err := loadLatestUnsupersededRunGroupMetaTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if hasGroup && groupRev != waivedRev {
		if inspectedRev != waivedRev {
			return nil
		}
		return t.handleWaiverOnReplacementCandidate(waivedRev)
	}
	criteria, _, _, remainingReasons, evalErr := evaluateAcceptanceChecksTx(t.ctx, t.tx, t.request.ProjectID, t.RequestID, waivedRev)
	if evalErr != nil || criteria == nil {
		return evalErr
	}
	if len(remainingReasons) == 0 {
		return t.wakeCoordinatorWhenChecksClear(groupID, hasGroup)
	}
	if !hasGroup {
		return nil
	}
	return t.reconcileRemainingFailuresAfterWaiver(criteria.Version, groupID, waivedRev)
}

func (t *requestTx) handleWaiverOnReplacementCandidate(waivedRev string) error {
	criteria, _, _, remainingReasons, evalErr := evaluateAcceptanceChecksTx(t.ctx, t.tx, t.request.ProjectID, t.RequestID, waivedRev)
	if evalErr != nil || criteria == nil || len(remainingReasons) > 0 {
		return evalErr
	}
	participant, err := acceptanceBlockParticipantTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	var targetBlocked bool
	if participant != "" {
		if err := t.tx.QueryRowContext(t.ctx,
			"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
			t.RequestID, participant).Scan(&targetBlocked); err != nil {
			return err
		}
	}
	if targetBlocked {
		return nil
	}
	if err := supersedeAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_waived"); err != nil {
		return err
	}
	return setCoordinatorReviewAssignment(t.ctx, t.tx, t.RequestID, false)
}

func (t *requestTx) wakeCoordinatorWhenChecksClear(groupID string, hasGroup bool) error {
	if err := supersedeAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_waived"); err != nil {
		return err
	}
	var prevEventID string
	var hadGroupEvent bool
	if hasGroup {
		var err error
		_, prevEventID, _, hadGroupEvent, err = lookupLatestAcceptanceBlockEventForGroupTx(t.ctx, t.tx, t.RequestID, groupID)
		if err != nil {
			return err
		}
	}
	participant, err := acceptanceBlockParticipantTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	var targetBlocked bool
	if participant != "" {
		if err := t.tx.QueryRowContext(t.ctx,
			"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
			t.RequestID, participant).Scan(&targetBlocked); err != nil {
			return err
		}
	}
	if targetBlocked {
		expectedEv := ""
		if hasGroup {
			if !hadGroupEvent || prevEventID == "" {
				return nil
			}
			expectedEv = prevEventID
		}
		if _, owned, err := coordinatorBlockedByAcceptanceEventTx(t.ctx, t.tx, t.RequestID, expectedEv); err != nil || !owned {
			return err
		}
		if err := releaseAcceptanceCheckCoordBlockForEventTx(t.ctx, t.tx, t.RequestID, expectedEv, t.now, t.Actor, "owner_waiver"); err != nil {
			return err
		}
		return setCoordinatorReviewAssignment(t.ctx, t.tx, t.RequestID, false)
	}
	if hadGroupEvent {
		return setCoordinatorReviewAssignment(t.ctx, t.tx, t.RequestID, false)
	}
	isCheckBlock, err := latestBlockSourceIsAcceptanceCheckTx(t.ctx, t.tx, t.RequestID)
	if err != nil || !isCheckBlock {
		return err
	}
	return setCoordinatorReviewAssignment(t.ctx, t.tx, t.RequestID, false)
}

func (t *requestTx) reconcileRemainingFailuresAfterWaiver(criteriaVersion int64, groupID, waivedRev string) error {
	if active, err := hasActiveAcceptanceChecksTx(t.ctx, t.tx, t.RequestID); err != nil || active {
		return err
	}
	runs, err := loadActiveRunGroupTx(t.ctx, t.tx, t.RequestID, groupID)
	if err != nil || len(runs) == 0 {
		return err
	}
	waivers, err := loadRequestAcceptanceWaiversTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	waiverByCheck := indexWaiversForRevision(t.request.ProjectID, t.RequestID, criteriaVersion, waivedRev, waivers)
	hardBlock, codeFail, details := classifyEffectiveRunGroupFailures(runs, waiverByCheck)
	if hardBlock == nil && codeFail == nil {
		return t.releaseResolvedGroupBlockAfterWaiver(groupID, runs, waiverByCheck)
	}
	if hardBlock == nil && codeFail != nil {
		transitioned, err := t.transitionHardBlockToReworkAfterWaiver(groupID, waivedRev, codeFail, details)
		if err != nil || transitioned {
			return err
		}
	}
	return t.replaceWaivedRepresentativeBlockSignal(groupID, runs, waiverByCheck, hardBlock, codeFail)
}

func (t *requestTx) releaseResolvedGroupBlockAfterWaiver(groupID string, runs []domain.AcceptanceCheckRun, waiverByCheck map[string]domain.AcceptanceCheckWaiver) error {
	prevRunID, prevEventID, _, found, err := lookupLatestAcceptanceBlockEventForGroupTx(t.ctx, t.tx, t.RequestID, groupID)
	if err != nil || !found || prevRunID == "" || prevEventID == "" {
		return err
	}
	prevWaived := false
	for _, r := range runs {
		if r.ID == prevRunID {
			_, prevWaived = waiverByCheck[r.CheckID]
			break
		}
	}
	if !prevWaived {
		return nil
	}
	if _, owned, err := coordinatorBlockedByAcceptanceEventTx(t.ctx, t.tx, t.RequestID, prevEventID); err != nil || !owned {
		return err
	}
	if err := supersedeAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_waived"); err != nil {
		return err
	}
	if err := releaseAcceptanceCheckCoordBlockForEventTx(t.ctx, t.tx, t.RequestID, prevEventID, t.now, t.Actor, "owner_waiver"); err != nil {
		return err
	}
	return setCoordinatorReviewAssignment(t.ctx, t.tx, t.RequestID, false)
}

func (t *requestTx) transitionHardBlockToReworkAfterWaiver(groupID, waivedRev string, codeFail *domain.AcceptanceCheckRun, details []string) (bool, error) {
	_, prevEventID, _, found, err := lookupLatestAcceptanceBlockEventForGroupTx(t.ctx, t.tx, t.RequestID, groupID)
	if err != nil || !found || prevEventID == "" {
		return false, err
	}
	if _, owned, err := coordinatorBlockedByAcceptanceEventTx(t.ctx, t.tx, t.RequestID, prevEventID); err != nil || !owned {
		return false, err
	}
	if err := supersedeAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_waived"); err != nil {
		return false, err
	}
	if err := releaseAcceptanceCheckCoordBlockForEventTx(t.ctx, t.tx, t.RequestID, prevEventID, t.now, t.Actor, "owner_waiver_rework"); err != nil {
		return false, err
	}
	if err := setCoordinatorReviewAssignment(t.ctx, t.tx, t.RequestID, false); err != nil {
		return false, err
	}
	notice := fmt.Sprintf("Owner waived blocking infrastructure checks on %s; remaining failures require rework: %s. Coordinator has been woken.", shortRev(waivedRev), strings.Join(details, "; "))
	if err := postReviewOwnerNotice(t.ctx, t.tx, t.RequestID, t.now, notice); err != nil {
		return false, err
	}
	return true, insertAcceptanceCheckBlockedEventTx(t.ctx, t.tx, t.callbackClients, t.RequestID, t.request.ProjectID, t.now, groupID, codeFail.ID, codeFail.State, "")
}

func (t *requestTx) replaceWaivedRepresentativeBlockSignal(groupID string, runs []domain.AcceptanceCheckRun, waiverByCheck map[string]domain.AcceptanceCheckWaiver, hardBlock, codeFail *domain.AcceptanceCheckRun) error {
	prevRunID, prevEventID, _, found, err := lookupLatestAcceptanceBlockEventForGroupTx(t.ctx, t.tx, t.RequestID, groupID)
	if err != nil || !found || prevRunID == "" {
		return err
	}
	prevWaived := false
	for _, r := range runs {
		if r.ID == prevRunID {
			_, prevWaived = waiverByCheck[r.CheckID]
			break
		}
	}
	if !prevWaived {
		return nil
	}
	if hardBlock != nil {
		_, owned, err := coordinatorBlockedByAcceptanceEventTx(t.ctx, t.tx, t.RequestID, prevEventID)
		if err != nil {
			return err
		}
		if err := supersedeAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_waived"); err != nil {
			return err
		}
		if !owned {
			return nil
		}
		participant, err := acceptanceBlockParticipantTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return err
		}
		if err := recordAcceptanceBlockResolutionTx(t.ctx, t.tx, t.RequestID, prevEventID, participant, t.now, t.Actor, "acceptance_check_waiver_replaced"); err != nil {
			return err
		}
		return insertAcceptanceCheckBlockedEventTx(t.ctx, t.tx, t.callbackClients, t.RequestID, t.request.ProjectID, t.now, groupID, hardBlock.ID, hardBlock.State, participant)
	}
	matches, err := acceptanceRunGroupMatchesCurrentCandidateTx(t.ctx, t.tx, t.RequestID, groupID)
	if err != nil {
		return err
	}
	if err := supersedeParticipantlessAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_waived"); err != nil {
		return err
	}
	if !matches {
		return nil
	}
	return insertAcceptanceCheckBlockedEventTx(t.ctx, t.tx, t.callbackClients, t.RequestID, t.request.ProjectID, t.now, groupID, codeFail.ID, codeFail.State, "")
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
	if _, err := tx.ExecContext(ctx, "UPDATE acp_request_queue SET served=1,last_turn="+nextProjectQueueTurnSQL+" WHERE request_id=?", projectID, projectID, run.RequestID); err != nil {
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

func indexWaiversForRevision(projectID, requestID string, criteriaVersion int64, revision string, waivers []domain.AcceptanceCheckWaiver) map[string]domain.AcceptanceCheckWaiver {
	out := make(map[string]domain.AcceptanceCheckWaiver)
	for _, w := range waivers {
		if w.ProjectID == projectID && w.RequestID == requestID && w.CriteriaVersion == criteriaVersion && revision != "" && w.Revision == revision {
			out[w.CheckID] = w
		}
	}
	return out
}

func classifyEffectiveRunGroupFailures(runs []domain.AcceptanceCheckRun, waivers map[string]domain.AcceptanceCheckWaiver) (hardBlock, codeFail *domain.AcceptanceCheckRun, details []string) {
	for i := range runs {
		r := &runs[i]
		if r.State == domain.AcceptanceCheckPassed {
			continue
		}
		if !r.State.IsActive() {
			if _, waived := waivers[r.CheckID]; waived {
				continue
			}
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
	waivers, err := loadRequestAcceptanceWaiversTx(ctx, tx, finished.RequestID)
	if err != nil {
		return err
	}
	waiverByCheck := indexWaiversForRevision(finished.ProjectID, finished.RequestID, finished.CriteriaVersion, finished.Revision, waivers)
	hardBlock, codeFail, details := classifyEffectiveRunGroupFailures(runs, waiverByCheck)
	_, _, _, remainingReasons, evalErr := evaluateAcceptanceChecksTx(ctx, tx, finished.ProjectID, finished.RequestID, finished.Revision)
	if evalErr != nil {
		return evalErr
	}
	if (hardBlock == nil && codeFail == nil) || len(remainingReasons) == 0 {
		if err := supersedeAcceptanceBlockSignalsTx(ctx, tx, finished.RequestID, now, "acceptance_checks_resolved"); err != nil {
			return err
		}
		if err := releaseAcceptanceCheckCoordBlockTx(ctx, tx, finished.RequestID, now, "system", "acceptance_checks_resolved"); err != nil {
			return err
		}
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
		blockParticipant, err := acceptanceBlockParticipantTx(ctx, tx, finished.RequestID)
		if err != nil {
			return err
		}
		return insertAcceptanceCheckBlockedEventTx(ctx, tx, clients, finished.RequestID, finished.ProjectID, now, finished.RunGroupID, hardBlock.ID, hardBlock.State, blockParticipant)
	}
	notice := fmt.Sprintf("Required acceptance checks failed on %s (attempt %d): %s. Close remains blocked; coordinator has been woken to inspect findings and request developer fixes.", shortRev(finished.Revision), finished.Attempt, strings.Join(details, "; "))
	if err := releaseAcceptanceCheckCoordBlockTx(ctx, tx, finished.RequestID, now, "system", "acceptance_checks_rework"); err != nil {
		return err
	}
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
	if participant == "" {
		matches, err := acceptanceRunGroupMatchesCurrentCandidateTx(ctx, tx, requestID, runGroupID)
		if err != nil || !matches {
			return err
		}
	}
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
	sourceID := acceptanceCheckSourceID(runGroupID, checkRunID, participant)
	if err := materializeNotificationForActiveBindingTx(ctx, tx, requestID, now, notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: participant,
		EventID:     eventID,
	}); err != nil {
		return err
	}
	if err := materializeCallbackForActiveBindingTx(ctx, tx, clients, requestID, now, callbackCandidate{
		Kind:        domain.CallbackKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: participant,
		EventID:     eventID,
	}); err != nil {
		return err
	}
	return materializeBlockReactionsForActiveBindingsTx(ctx, tx, requestID, now, blockReactionCandidate{
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		Participant: participant,
		EventID:     eventID,
	})
}

// ProjectAcceptanceChecks returns the project-level baseline required
// acceptance check specifications (or empty slice when none are configured).
func (s *Store) ProjectAcceptanceChecks(ctx context.Context, projectID string) ([]domain.AcceptanceCheckSpec, error) {
	if !observerUUID(projectID) {
		return nil, domain.Invalid("canonical project UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	checks, err := loadProjectAcceptanceChecksTx(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	return checks, tx.Commit()
}

// RecoverAcceptanceChecks runs during daemon startup recovery. Any check left
// running across a crash/restart is recorded as interrupted immediately (never
// passed) and blocks close unless covered by a matching owner waiver; the group
// is evaluated once no sibling checks remain queued or running, emitting
// work_blocked and any bound deliveries only if an unwaived failure remains.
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
	if err := recoverCardAcceptanceChecksTx(ctx, tx, s.callbackClients); err != nil {
		return err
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
	if err := reconcileUnservicedCardAcceptanceChecksTx(ctx, tx, s.callbackClients, servicedProjects); err != nil {
		return err
	}
	return tx.Commit()
}
