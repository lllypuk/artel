package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	// DefaultTechOpMaxAutoReworks bounds automatic candidate_check /
	// candidate_review rework returns to the developer per card & op kind.
	DefaultTechOpMaxAutoReworks = 5
)

var v44SchemaQueries = []string{
	"SELECT id,request_id,card_id,card_version,revision,kind,attempt_no,profile_name,profile_version,claim,status,budget_consumed,summary,findings_json,error_code,block_event_id,blocked_participant,created_at,started_at,finished_at,updated_at FROM request_tech_ops LIMIT 0",
	"SELECT execution_mode FROM work_requests LIMIT 0",
	"SELECT project_id,coordinator_profile,coordinator_profile_version,developer_profile,developer_profile_version FROM project_acp_bindings LIMIT 0",
}

const rebuildProjectACPBindingsV44SQL = `
CREATE TABLE project_acp_bindings_v44 (
 project_id TEXT PRIMARY KEY REFERENCES projects(id),
 version INTEGER NOT NULL CHECK(version >= 1),
 canonical_root TEXT NOT NULL CHECK(canonical_root != ''),
 repo_common_dir TEXT NOT NULL CHECK(repo_common_dir != ''),
 object_format TEXT NOT NULL DEFAULT '' CHECK(object_format IN ('','sha1','sha256')),
 coordinator_profile TEXT NOT NULL DEFAULT '',
 coordinator_profile_version TEXT NOT NULL DEFAULT '' CHECK((coordinator_profile = '' AND coordinator_profile_version = '') OR (coordinator_profile != '' AND length(coordinator_profile_version) = 64)),
 developer_profile TEXT NOT NULL CHECK(developer_profile != ''),
 developer_profile_version TEXT NOT NULL CHECK(length(developer_profile_version) = 64),
 review_profile TEXT NOT NULL DEFAULT '',
 review_profile_version TEXT NOT NULL DEFAULT '' CHECK((review_profile = '' AND review_profile_version = '') OR (review_profile != '' AND length(review_profile_version) = 64)),
 research_profile TEXT NOT NULL DEFAULT '',
 research_profile_version TEXT NOT NULL DEFAULT '' CHECK((research_profile = '' AND research_profile_version = '') OR (research_profile != '' AND length(research_profile_version) = 64)),
 delivery_check_profile TEXT NOT NULL DEFAULT '',
 delivery_check_profile_version TEXT NOT NULL DEFAULT '' CHECK((delivery_check_profile = '' AND delivery_check_profile_version = '') OR (delivery_check_profile != '' AND length(delivery_check_profile_version) = 64)),
 max_concurrent_requests INTEGER NOT NULL DEFAULT 1 CHECK(max_concurrent_requests >= 1 AND max_concurrent_requests <= 8),
 created_at TEXT NOT NULL CHECK(created_at != ''),
 updated_at TEXT NOT NULL CHECK(updated_at != '')
);
INSERT INTO project_acp_bindings_v44(
 project_id,version,canonical_root,repo_common_dir,object_format,
 coordinator_profile,coordinator_profile_version,developer_profile,developer_profile_version,
 review_profile,review_profile_version,research_profile,research_profile_version,
 delivery_check_profile,delivery_check_profile_version,max_concurrent_requests,created_at,updated_at
)
SELECT
 project_id,version,canonical_root,repo_common_dir,object_format,
 coordinator_profile,coordinator_profile_version,developer_profile,developer_profile_version,
 review_profile,review_profile_version,research_profile,research_profile_version,
 delivery_check_profile,delivery_check_profile_version,max_concurrent_requests,created_at,updated_at
FROM project_acp_bindings;
DROP TABLE project_acp_bindings;
ALTER TABLE project_acp_bindings_v44 RENAME TO project_acp_bindings;
CREATE INDEX IF NOT EXISTS project_acp_bindings_repo_common_dir ON project_acp_bindings(repo_common_dir);
`

func migrateV44(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 44 {
		hasMode, err := hasColumn(ctx, tx, "work_requests", "execution_mode")
		if err != nil {
			return err
		}
		if !hasMode {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE work_requests ADD COLUMN execution_mode TEXT NOT NULL DEFAULT 'coordinator' CHECK(execution_mode IN ('coordinator','direct'))`); err != nil {
				return fmt.Errorf("upgrade work_requests v44 execution_mode: %w", err)
			}
		}
		hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
		if err != nil {
			return err
		}
		if hasBindings {
			if _, err := tx.ExecContext(ctx, rebuildProjectACPBindingsV44SQL); err != nil {
				return fmt.Errorf("rebuild project_acp_bindings for v44 optional coordinator: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, v44Schema); err != nil {
			return fmt.Errorf("upgrade v44 tech ops schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, v44SchemaQueries, "invalid v44 tech ops and direct mode schema")
}

// TechOpPolicy configures review-round, auto-rework, and worker-availability
// rules for request_tech_ops.
type TechOpPolicy struct {
	MaxReviewRounds       int
	MaxAutoReworkAttempts int
	CheckUnavailable      bool
	ReviewUnavailable     bool
	DefaultCheckProfile   string
	AllowedCheckProfiles  map[string]bool
	CheckProfileDigests   map[string]string
}

func normalizeTechOpPolicy(p TechOpPolicy) TechOpPolicy {
	if p.MaxReviewRounds <= 0 {
		p.MaxReviewRounds = DefaultReviewMaxRounds
	}
	if p.MaxAutoReworkAttempts <= 0 {
		p.MaxAutoReworkAttempts = DefaultTechOpMaxAutoReworks
	}
	return p
}

// ClaimedTechOp carries one claimed queued request_tech_ops row for execution
// by the isolated daemon runner (delivery checks or revmux).
type ClaimedTechOp struct {
	ProjectID                string
	Op                       domain.RequestTechOp
	Workspace                RequestWorkspace
	BaseRevision             string
	Request                  domain.Request
	TaskContract             *domain.ReviewTaskContract
	UsedReviewRounds         int
	EffectiveMaxReviewRounds int
}

// TechOpFinish carries the outcome of one isolated candidate_check or
// candidate_review execution back to Store.FinishTechOp.
type TechOpFinish struct {
	Status                 domain.TechOpStatus
	BudgetConsumed         bool
	Degraded               bool
	Summary                string
	Findings               []domain.TechOpFinding
	GatingCount            int
	FindingsTruncated      bool
	ErrorCode              string
	ExpectedProfileName    string
	ExpectedProfileVersion string
	Policy                 TechOpPolicy
}

func hasActiveTechOpTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return false, err
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_tech_ops WHERE request_id=? AND status IN ('queued','running')
)`, requestID).Scan(&exists)
	return exists, err
}

func hasActiveTechOpForCardTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return false, err
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_tech_ops WHERE request_id=? AND card_id=? AND status IN ('queued','running')
)`, requestID, cardID).Scan(&exists)
	return exists, err
}

// countConsumedCandidateReviewRoundsTx returns how many review budget rounds
// have been consumed by launched candidate_review tech ops on requestID.
// Pre-spawn unavailable ops have budget_consumed=0 and never spend a round.
func countConsumedCandidateReviewRoundsTx(ctx context.Context, tx *sql.Tx, requestID string) (int, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return 0, err
	}
	var n int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM request_tech_ops
 WHERE request_id=? AND kind='candidate_review' AND budget_consumed=1`, requestID).Scan(&n)
	return n, err
}

func scanRequestTechOp(scan func(dest ...any) error) (domain.RequestTechOp, error) {
	var op domain.RequestTechOp
	var kind, status, findingsRaw string
	var consumed int
	err := scan(
		&op.ID, &op.RequestID, &op.CardID, &op.CardVersion, &op.Revision,
		&kind, &op.AttemptNo, &op.ProfileName, &op.ProfileVersion, &op.Claim,
		&status, &consumed, &op.Summary, &findingsRaw, &op.ErrorCode,
		&op.BlockEventID, &op.BlockedParticipant,
		&op.CreatedAt, &op.StartedAt, &op.FinishedAt, &op.UpdatedAt,
	)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	op.Kind = domain.TechOpKind(kind)
	op.Status = domain.TechOpStatus(status)
	op.BudgetConsumed = consumed == 1
	if strings.TrimSpace(findingsRaw) != "" && findingsRaw != "[]" {
		var findings []domain.TechOpFinding
		if err := json.Unmarshal([]byte(findingsRaw), &findings); err != nil {
			return domain.RequestTechOp{}, err
		}
		op.Findings = findings
	}
	return op, nil
}

const selectTechOpColumnsNoPrefix = `t.id,t.request_id,t.card_id,t.card_version,t.revision,t.kind,t.attempt_no,t.profile_name,t.profile_version,t.claim,t.status,t.budget_consumed,t.summary,t.findings_json,t.error_code,t.block_event_id,t.blocked_participant,t.created_at,t.started_at,t.finished_at,t.updated_at`
const selectTechOpColumns = `SELECT id,request_id,card_id,card_version,revision,kind,attempt_no,profile_name,profile_version,claim,status,budget_consumed,summary,findings_json,error_code,block_event_id,blocked_participant,created_at,started_at,finished_at,updated_at FROM request_tech_ops`

func loadTechOpByIDTx(ctx context.Context, tx *sql.Tx, requestID, opID string) (domain.RequestTechOp, bool, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return domain.RequestTechOp{}, false, err
	}
	var op domain.RequestTechOp
	row := tx.QueryRowContext(ctx, selectTechOpColumns+` WHERE request_id=? AND id=?`, requestID, opID)
	op, err = scanRequestTechOp(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestTechOp{}, false, nil
	}
	if err != nil {
		return domain.RequestTechOp{}, false, err
	}
	return op, true, nil
}

func loadLatestTechOpForCardTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, kind domain.TechOpKind) (*domain.RequestTechOp, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return nil, err
	}
	row := tx.QueryRowContext(ctx, selectTechOpColumns+`
 WHERE request_id=? AND card_id=? AND kind=?
 ORDER BY rowid DESC LIMIT 1`, requestID, cardID, string(kind))
	op, err := scanRequestTechOp(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

func techOpLogicalScopeKey(kind domain.TechOpKind, profileName string) string {
	if kind == domain.TechOpKindCandidateReview {
		return string(domain.TechOpKindCandidateReview)
	}
	return string(kind) + "\x00" + profileName
}

func resolveAdmissionTechOpProfile(kind domain.TechOpKind, profileName string, policy TechOpPolicy) (name, version string) {
	if kind != domain.TechOpKindCandidateCheck {
		return "", ""
	}
	name = strings.TrimSpace(profileName)
	if name == "" {
		name = strings.TrimSpace(policy.DefaultCheckProfile)
	}
	if name != "" && len(policy.CheckProfileDigests) > 0 {
		version = policy.CheckProfileDigests[name]
	}
	return name, version
}

func loadLatestTechOpForCardScopeTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, kind domain.TechOpKind, profileName string) (*domain.RequestTechOp, error) {
	if kind == domain.TechOpKindCandidateReview || (kind == domain.TechOpKindCandidateCheck && profileName == "") {
		return loadLatestTechOpForCardTx(ctx, tx, requestID, cardID, kind)
	}
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return nil, err
	}
	row := tx.QueryRowContext(ctx, selectTechOpColumns+`
 WHERE request_id=? AND card_id=? AND kind=? AND profile_name=?
 ORDER BY rowid DESC LIMIT 1`, requestID, cardID, string(kind), profileName)
	op, err := scanRequestTechOp(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

func loadUnresolvedTechOpForCardTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, cardVersion int64, revision string) (*domain.RequestTechOp, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl || revision == "" {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, selectTechOpColumns+`
 WHERE request_id=? AND card_id=? AND card_version=? AND revision=?
 ORDER BY rowid DESC`, requestID, cardID, cardVersion, revision)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	seenScope := make(map[string]bool)
	hasPassedCheck := false
	for rows.Next() {
		op, err := scanRequestTechOp(rows.Scan)
		if err != nil {
			return nil, err
		}
		scopeKey := techOpLogicalScopeKey(op.Kind, op.ProfileName)
		if seenScope[scopeKey] {
			continue
		}
		seenScope[scopeKey] = true
		if op.Kind == domain.TechOpKindCandidateCheck && op.Status == domain.TechOpStatusPassed {
			hasPassedCheck = true
			continue
		}
		if op.Kind == domain.TechOpKindCandidateCheck && op.ProfileName == "" && hasPassedCheck {
			continue
		}
		if op.Status != domain.TechOpStatusPassed && op.Status != domain.TechOpStatusSuperseded {
			opCopy := op
			return &opCopy, nil
		}
	}
	return nil, rows.Err()
}

func loadPassedCheckDigestsForCardTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, cardVersion int64, revision string) (map[string]string, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl || revision == "" {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT profile_name, profile_version FROM request_tech_ops
 WHERE request_id=? AND card_id=? AND card_version=? AND revision=?
   AND kind='candidate_check' AND status='passed' AND profile_name!=''
 ORDER BY rowid ASC`, requestID, cardID, cardVersion, revision)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out map[string]string
	for rows.Next() {
		var name, ver string
		if err := rows.Scan(&name, &ver); err != nil {
			return nil, err
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[name] = ver
	}
	return out, rows.Err()
}

type kanbanTechOpEntry struct {
	CardVersion int64
	Revision    string
	Summary     domain.KanbanTechOpSummary
}

type kanbanTechOpRow struct {
	cardID      string
	cardVer     int64
	rev         string
	id          string
	kind        domain.TechOpKind
	profileName string
	status      domain.TechOpStatus
	attemptNo   int
	consumed    bool
	summary     string
	errCode     string
}

func shouldReplaceKanbanTechOp(existing kanbanTechOpEntry, has bool, candidateStatus domain.TechOpStatus) bool {
	if !has {
		return true
	}
	existingActive := existing.Summary.Status == domain.TechOpStatusQueued || existing.Summary.Status == domain.TechOpStatusRunning
	candidateActive := candidateStatus == domain.TechOpStatusQueued || candidateStatus == domain.TechOpStatusRunning
	return !existingActive && candidateActive
}

func applyKanbanTechOpRow(
	out map[string]kanbanTechOpEntry,
	seenScope map[string]bool,
	hasPassedCheck map[string]bool,
	r kanbanTechOpRow,
) {
	scopeKey := r.cardID + "\x00" + techOpLogicalScopeKey(r.kind, r.profileName)
	if seenScope[scopeKey] {
		return
	}
	seenScope[scopeKey] = true
	if r.kind == domain.TechOpKindCandidateCheck && r.status == domain.TechOpStatusPassed {
		hasPassedCheck[r.cardID] = true
		return
	}
	if r.status == domain.TechOpStatusPassed || r.status == domain.TechOpStatusSuperseded {
		return
	}
	if r.kind == domain.TechOpKindCandidateCheck && r.profileName == "" && hasPassedCheck[r.cardID] {
		return
	}
	existing, has := out[r.cardID]
	if !shouldReplaceKanbanTechOp(existing, has, r.status) {
		return
	}
	out[r.cardID] = kanbanTechOpEntry{
		CardVersion: r.cardVer,
		Revision:    r.rev,
		Summary: domain.KanbanTechOpSummary{
			ID:             r.id,
			Kind:           r.kind,
			Status:         r.status,
			AttemptNo:      r.attemptNo,
			BudgetConsumed: r.consumed,
			Summary:        r.summary,
			ErrorCode:      r.errCode,
		},
	}
}

func loadKanbanActiveTechOpsTx(ctx context.Context, tx *sql.Tx, requestIDs []string) (map[string]kanbanTechOpEntry, error) {
	out := make(map[string]kanbanTechOpEntry)
	if len(requestIDs) == 0 {
		return out, nil
	}
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return out, err
	}
	// Evaluate logical scopes on each card's latest (card_version, revision) so
	// an unresolved named check is not hidden behind a newer passing default
	// check, while older resolved attempts never linger.
	inSQL, args := sqlInClause(requestIDs)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx, `SELECT card_id,card_version,revision,id,kind,profile_name,status,attempt_no,budget_consumed,summary,error_code
 FROM request_tech_ops
 WHERE request_id IN `+inSQL+`
 ORDER BY rowid DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type cardTarget struct {
		ver int64
		rev string
	}
	latestTarget := make(map[string]cardTarget)
	seenScope := make(map[string]bool)
	hasPassedCheck := make(map[string]bool)
	for rows.Next() {
		var r kanbanTechOpRow
		var kind, status string
		var consumed int
		if err := rows.Scan(&r.cardID, &r.cardVer, &r.rev, &r.id, &kind, &r.profileName, &status, &r.attemptNo, &consumed, &r.summary, &r.errCode); err != nil {
			return nil, err
		}
		target := cardTarget{ver: r.cardVer, rev: r.rev}
		if prev, exists := latestTarget[r.cardID]; !exists {
			latestTarget[r.cardID] = target
		} else if prev != target {
			continue
		}
		r.kind = domain.TechOpKind(kind)
		r.status = domain.TechOpStatus(status)
		r.consumed = consumed == 1
		applyKanbanTechOpRow(out, seenScope, hasPassedCheck, r)
	}
	return out, rows.Err()
}

func nextTechOpAttemptNoTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, kind domain.TechOpKind) (int, error) {
	var maxAttempt int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(attempt_no),0)
 FROM request_tech_ops WHERE request_id=? AND card_id=? AND kind=?`, requestID, cardID, string(kind)).Scan(&maxAttempt); err != nil {
		return 0, err
	}
	return maxAttempt + 1, nil
}

func insertQueuedTechOpTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID string,
	cardVersion int64,
	revision string,
	kind domain.TechOpKind,
	now string,
) (domain.RequestTechOp, error) {
	return insertQueuedTechOpWithProfileTx(ctx, tx, requestID, cardID, cardVersion, revision, kind, "", "", now)
}

func insertQueuedTechOpWithProfileTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID string,
	cardVersion int64,
	revision string,
	kind domain.TechOpKind,
	profileName, profileVersion string,
	now string,
) (domain.RequestTechOp, error) {
	attemptNo, err := nextTechOpAttemptNoTx(ctx, tx, requestID, cardID, kind)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	op := domain.RequestTechOp{
		ID:             uuid.NewV4().String(),
		RequestID:      requestID,
		CardID:         cardID,
		CardVersion:    cardVersion,
		Revision:       revision,
		Kind:           kind,
		AttemptNo:      attemptNo,
		ProfileName:    profileName,
		ProfileVersion: profileVersion,
		Status:         domain.TechOpStatusQueued,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO request_tech_ops(
 id,request_id,card_id,card_version,revision,kind,attempt_no,profile_name,profile_version,claim,
 status,budget_consumed,summary,findings_json,error_code,block_event_id,blocked_participant,created_at,started_at,finished_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,'','queued',0,'','[]','','','',?,'','',?)`,
		op.ID, op.RequestID, op.CardID, op.CardVersion, op.Revision, string(op.Kind), op.AttemptNo, op.ProfileName, op.ProfileVersion, op.CreatedAt, op.UpdatedAt,
	); err != nil {
		return domain.RequestTechOp{}, err
	}
	return op, nil
}

func hasProjectDeliveryCheckBindingTx(ctx context.Context, tx *sql.Tx, projectID string) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !hasTbl {
		return false, err
	}
	var chkName string
	err = tx.QueryRowContext(ctx, `SELECT delivery_check_profile FROM project_acp_bindings WHERE project_id=?`, projectID).Scan(&chkName)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(chkName) != "", nil
}

func checkTaskResultTechOpFencesTx(t *requestTx, cardID, allowOwnedBlockParticipant string) error {
	if err := t.checkCardActiveWorkflowFencesTx(cardID); err != nil {
		return err
	}
	if pause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, cardID); err != nil {
		return err
	} else if pause != nil && pause.Mode == domain.ReviewPauseModePaused {
		return domain.Conflict("card review is paused (mode=paused); resume or switch to local_rework before queuing technical operations")
	}
	if stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, cardID); err != nil {
		return err
	} else if stop != nil {
		return domain.Conflict("card review is stopped after repeated findings; clear repeat stop before queuing technical operations")
	}
	if allowOwnedBlockParticipant != cardID {
		var cardBlocked bool
		if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked'
)`, t.RequestID, cardID).Scan(&cardBlocked); err != nil {
			return err
		}
		if cardBlocked {
			return domain.Conflict("card has an active block requiring recovery before queuing a technical operation")
		}
	}
	return nil
}

func checkTechOpActiveWorkflowFencesTx(t *requestTx, cardID, allowOwnedBlockParticipant string) error {
	if t.request.UsesTaskResult() {
		return checkTaskResultTechOpFencesTx(t, cardID, allowOwnedBlockParticipant)
	}
	if openIntent, err := hasOpenCandidateCommitIntentTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	} else if openIntent {
		return domain.Conflict("request has an open candidate commit submission pending finalization")
	}
	if activeOp, err := hasActiveTechOpTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	} else if activeOp {
		return domain.Conflict("request already has an active technical operation")
	}
	if activeRev, err := t.hasActiveReview(); err != nil {
		return err
	} else if activeRev {
		return domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return err
	} else if activeChk {
		return domain.Conflict("request acceptance checks are in progress")
	}
	if paused, mode, err := hasActiveReviewPauseTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	} else if paused && mode == domain.ReviewPauseModePaused {
		return domain.Conflict("request review is paused (mode=paused); resume or switch to local_rework before queuing technical operations")
	}
	return checkTechOpAssignmentFencesTx(t, allowOwnedBlockParticipant)
}

func checkTechOpAssignmentFencesTx(t *requestTx, allowOwnedBlockParticipant string) error {
	var devRunning bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND participant!=? AND phase IN ('setup','running')
)`, t.RequestID, domain.Coordinator).Scan(&devRunning); err != nil {
		return err
	}
	if devRunning {
		return domain.Conflict("request has an active developer turn in progress")
	}
	var otherBlocked bool
	var err error
	if allowOwnedBlockParticipant != "" {
		err = t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND phase='blocked' AND participant!=?
)`, t.RequestID, allowOwnedBlockParticipant).Scan(&otherBlocked)
	} else {
		err = t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND phase='blocked'
)`, t.RequestID).Scan(&otherBlocked)
	}
	if err != nil {
		return err
	}
	if otherBlocked {
		return domain.Conflict("request has an active block requiring recovery before queuing a technical operation")
	}
	return nil
}

func requireTechOpWorkspaceReadyTx(t *requestTx, cardID string) error {
	if t.request.UsesTaskResult() {
		ws, hasWS, err := loadCardWorkspace(t.ctx, t.tx, cardID)
		if err != nil {
			return err
		}
		if !hasWS || ws.State != RequestWorkspaceReady {
			return domain.Conflict("card workspace is not ready")
		}
		return nil
	}
	ws, hasWS, err := loadRequestWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return domain.Conflict("request workspace is not ready")
	}
	return nil
}

func validateTechOpCreationPreconditionsTx(
	t *requestTx,
	cardID string,
	expectedVersion int64,
	revision string,
	kind domain.TechOpKind,
	profileName string,
	policy TechOpPolicy,
	allowOwnedBlockParticipant string,
) (domain.RequestCard, error) {
	if !domain.ValidTechOpKind(kind) {
		return domain.RequestCard{}, domain.Invalid("valid tech op kind required (candidate_check or candidate_review)")
	}
	if !observerUUID(cardID) || expectedVersion < 1 || !validRevision(revision) {
		return domain.RequestCard{}, domain.Invalid("canonical card_id, expected_version >= 1, and full revision SHA required")
	}
	if err := validateTechOpProfileName(kind, profileName); err != nil {
		return domain.RequestCard{}, err
	}
	if err := t.requireSupportedProtocol(); err != nil {
		return domain.RequestCard{}, err
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return domain.RequestCard{}, err
	}
	if t.request.State != "in_progress" {
		return domain.RequestCard{}, domain.Conflict("request must be in progress")
	}
	if t.request.PlanApprovalPending() {
		return domain.RequestCard{}, domain.Conflict("request plan approval is required before implementation")
	}
	if err := checkTechOpActiveWorkflowFencesTx(t, cardID, allowOwnedBlockParticipant); err != nil {
		return domain.RequestCard{}, err
	}
	if err := requireTechOpWorkspaceReadyTx(t, cardID); err != nil {
		return domain.RequestCard{}, err
	}
	card, err := t.card(cardID)
	if err != nil {
		return domain.RequestCard{}, err
	}
	if err := validateTechOpCardTargetTx(t, card, expectedVersion, revision, kind); err != nil {
		return domain.RequestCard{}, err
	}
	if err := validateTechOpPolicyTx(t, cardID, kind, profileName, policy); err != nil {
		return domain.RequestCard{}, err
	}
	return card, nil
}

func validateTechOpCardTargetTx(t *requestTx, card domain.RequestCard, expectedVersion int64, revision string, kind domain.TechOpKind) error {
	if t.request.UsesTaskResult() && (card.State == "done" || card.State == "pull_request") {
		return domain.Conflict("technical operations require an active unaccepted card")
	}
	if card.Version != expectedVersion {
		return domain.Conflict("card version mismatch")
	}
	if card.Revision != revision {
		return domain.Conflict("card revision mismatch")
	}
	if t.request.UsesTaskResult() && kind == domain.TechOpKindCandidateReview {
		if stoppedHead, err := hasRepeatStopForCardHeadTx(t.ctx, t.tx, card.ID, revision); err != nil {
			return err
		} else if stoppedHead {
			return domain.Conflict("blocking review findings require a new revision before another candidate review")
		}
		return validateCandidateReviewDependencyPinsTx(t.ctx, t.tx, t.RequestID, card, revision)
	}
	return nil
}

func validateCandidateReviewDependencyPinsTx(ctx context.Context, tx *sql.Tx, requestID string, card domain.RequestCard, revision string) error {
	if card.ReviewStatus == domain.CardReviewStatusReverifyRequired {
		return domain.Conflict("card dependencies changed; reverify or resubmit before candidate_review")
	}
	latest, hasRes, err := loadLatestCardResultTx(ctx, tx, requestID, card.ID)
	if err != nil {
		return err
	}
	if hasRes && latest.HeadRevision == revision {
		curDeps, depErr := snapshotAcceptedDependencyResultsTx(ctx, tx, requestID, card.DependsOn)
		if depErr != nil {
			var dErr *domain.Error
			if errors.As(depErr, &dErr) && (dErr.Code == "conflict" || dErr.Code == "not_found") {
				return domain.Conflict("card dependency version is not currently accepted; resubmit before candidate_review")
			}
			return depErr
		}
		if !slices.Equal(latest.Dependencies, curDeps) {
			return domain.Conflict("card dependency version changed; resubmit before candidate_review")
		}
	}
	return nil
}

func validateTechOpProfileName(kind domain.TechOpKind, profileName string) error {
	if profileName == "" {
		return nil
	}
	if kind != domain.TechOpKindCandidateCheck {
		return domain.Invalid("profile is only supported for candidate_check")
	}
	if len(profileName) > 64 || strings.TrimSpace(profileName) != profileName {
		return domain.Invalid("invalid candidate_check profile name")
	}
	for i := 0; i < len(profileName); i++ {
		c := profileName[i]
		if c <= 0x20 || c >= 0x7f {
			return domain.Invalid("invalid candidate_check profile name")
		}
	}
	return nil
}

func validateTechOpPolicyTx(t *requestTx, cardID string, kind domain.TechOpKind, profileName string, policy TechOpPolicy) error {
	if kind == domain.TechOpKindCandidateCheck {
		if policy.CheckUnavailable {
			return domain.Conflict("trusted delivery_checks worker is not configured for project")
		}
		if profileName != "" && len(policy.AllowedCheckProfiles) > 0 && !policy.AllowedCheckProfiles[profileName] {
			return domain.Conflict(fmt.Sprintf("delivery_checks profile %q is not configured for project", profileName))
		}
		return nil
	}
	if kind != domain.TechOpKindCandidateReview {
		return nil
	}
	if policy.ReviewUnavailable {
		return domain.Conflict("trusted revmux review worker is not configured for project")
	}
	policy = normalizeTechOpPolicy(policy)
	if t.request.UsesTaskResult() {
		used, err := countCardUsedReviewRoundsTx(t.ctx, t.tx, t.RequestID, cardID)
		if err != nil {
			return err
		}
		effectiveMax, err := effectiveCardReviewMaxRoundsTx(t.ctx, t.tx, cardID, policy.MaxReviewRounds)
		if err != nil {
			return err
		}
		if used >= effectiveMax {
			return domain.Conflict("card review round limit reached")
		}
		return nil
	}
	used, err := countUsedReviewRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	effectiveMax, err := effectiveReviewMaxRoundsTx(t.ctx, t.tx, t.RequestID, policy.MaxReviewRounds)
	if err != nil {
		return err
	}
	if used >= effectiveMax {
		return domain.Conflict("review round limit reached")
	}
	return nil
}

// countUsedReviewRoundsTx counts all review rounds consumed across both
// request_reviews and launched candidate_review request_tech_ops.
func countUsedReviewRoundsTx(ctx context.Context, tx *sql.Tx, requestID string) (int, error) {
	var finalCount int
	if hasRev, err := hasTable(ctx, tx, "request_reviews"); err != nil {
		return 0, err
	} else if hasRev {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM request_reviews WHERE request_id=?`, requestID).Scan(&finalCount); err != nil {
			return 0, err
		}
	}
	candCount, err := countConsumedCandidateReviewRoundsTx(ctx, tx, requestID)
	if err != nil {
		return 0, err
	}
	return finalCount + candCount, nil
}

// TechOpPreflight carries the result of an authorization + idempotent replay
// check before performing live Git tip verification for candidate_review.
type TechOpPreflight struct {
	Replay         *Result
	NeedsTipVerify bool
	CardID         string
	Revision       string
}

// PreflightCreateRequestTechOp validates caller authorization, claim, and
// idempotent replay BEFORE live Git tip inspection so lost-response replays
// always return their original 202 receipt without touching Git, and
// unauthorized callers fail closed with 401/403 before workspace locking.
func (s *Store) PreflightCreateRequestTechOp(
	ctx context.Context,
	target RequestTarget,
	key string,
	in domain.CreateTechOpInput,
	policy TechOpPolicy,
) (TechOpPreflight, error) {
	if target.Actor != domain.RequestOwner && target.Actor != domain.Coordinator {
		return TechOpPreflight{}, requestDenied()
	}
	if !observerUUID(key) || !observerUUID(target.RequestID) {
		return TechOpPreflight{}, domain.Invalid("canonical request and idempotency UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return TechOpPreflight{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, callbackClients: s.CallbackClients()}
	t.Action = "tech-op-create"
	if err := t.authorizeClaim(); err != nil {
		return TechOpPreflight{}, err
	}
	if err := t.participant(t.Actor); err != nil {
		return TechOpPreflight{}, err
	}
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", target.RequestID))
	if err != nil {
		return TechOpPreflight{}, err
	}
	t.request = req
	m := techOpCreateMutation(target, key, in)
	if replay, found, rErr := resultReplay(ctx, tx, m, false); rErr != nil {
		return TechOpPreflight{}, rErr
	} else if found {
		return TechOpPreflight{Replay: &replay}, nil
	}
	if req.IsDirectMode() && target.Actor == domain.Coordinator {
		return TechOpPreflight{}, requestDenied()
	}
	if _, err := validateTechOpCreationPreconditionsTx(&t, in.CardID, in.ExpectedVersion, in.Revision, in.Kind, in.Profile, policy, ""); err != nil {
		return TechOpPreflight{}, err
	}
	return TechOpPreflight{
		NeedsTipVerify: in.Kind == domain.TechOpKindCandidateReview,
		CardID:         in.CardID,
		Revision:       in.Revision,
	}, nil
}

// PreflightRetryRequestTechOp validates caller authorization, claim, and
// idempotent replay BEFORE live Git tip inspection for candidate_review retry.
func (s *Store) PreflightRetryRequestTechOp(
	ctx context.Context,
	target RequestTarget,
	key, opID string,
	policy TechOpPolicy,
) (TechOpPreflight, error) {
	if target.Actor != domain.RequestOwner && target.Actor != domain.Coordinator {
		return TechOpPreflight{}, requestDenied()
	}
	if !observerUUID(key) || !observerUUID(target.RequestID) || !observerUUID(opID) {
		return TechOpPreflight{}, domain.Invalid("canonical request, op, and idempotency UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return TechOpPreflight{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, callbackClients: s.CallbackClients()}
	t.Action = "tech-op-retry"
	if err := t.authorizeClaim(); err != nil {
		return TechOpPreflight{}, err
	}
	if err := t.participant(t.Actor); err != nil {
		return TechOpPreflight{}, err
	}
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", target.RequestID))
	if err != nil {
		return TechOpPreflight{}, err
	}
	t.request = req
	m := techOpRetryMutation(target, key, opID)
	if replay, found, rErr := resultReplay(ctx, tx, m, false); rErr != nil {
		return TechOpPreflight{}, rErr
	} else if found {
		return TechOpPreflight{Replay: &replay}, nil
	}
	prev, err := loadRetryableTechOpForPreflightTx(&t, opID, policy)
	if err != nil {
		return TechOpPreflight{}, err
	}
	return TechOpPreflight{
		NeedsTipVerify: prev.Kind == domain.TechOpKindCandidateReview,
		CardID:         prev.CardID,
		Revision:       prev.Revision,
	}, nil
}

func loadRetryableTechOpForPreflightTx(t *requestTx, opID string, policy TechOpPolicy) (domain.RequestTechOp, error) {
	if t.request.IsDirectMode() && t.Actor == domain.Coordinator {
		return domain.RequestTechOp{}, requestDenied()
	}
	prev, found, err := loadTechOpByIDTx(t.ctx, t.tx, t.RequestID, opID)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	if !found {
		return domain.RequestTechOp{}, &domain.Error{Code: "not_found", Message: "technical operation not found"}
	}
	if prev.Status != domain.TechOpStatusFailed && prev.Status != domain.TechOpStatusUnavailable && prev.Status != domain.TechOpStatusInterrupted {
		return domain.RequestTechOp{}, domain.Conflict("only failed, unavailable, or interrupted technical operations may be retried")
	}
	ownedBlockParticipant, err := techOpOwnsCurrentParticipantBlockTx(t.ctx, t.tx, prev)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	retryProfile := ""
	if prev.Kind == domain.TechOpKindCandidateCheck {
		retryProfile = prev.ProfileName
	}
	if _, err := validateTechOpCreationPreconditionsTx(t, prev.CardID, prev.CardVersion, prev.Revision, prev.Kind, retryProfile, policy, ownedBlockParticipant); err != nil {
		return domain.RequestTechOp{}, err
	}
	return prev, nil
}

func techOpCreateMutation(target RequestTarget, key string, in domain.CreateTechOpInput) Mutation {
	return Mutation{
		Key:    key,
		Method: http.MethodPost,
		Path:   "/acp/v1/requests/" + target.RequestID + "/tech-ops",
		Hash: observerHash(struct {
			Actor string
			Input domain.CreateTechOpInput
		}{target.Actor, in}),
	}
}

func techOpRetryMutation(target RequestTarget, key, opID string) Mutation {
	return Mutation{
		Key:    key,
		Method: http.MethodPost,
		Path:   "/acp/v1/requests/" + target.RequestID + "/tech-ops/" + opID + "/retry",
		Hash:   observerHash(struct{ Actor string }{target.Actor}),
	}
}

// CreateRequestTechOp queues one typed candidate_check or candidate_review
// operation bound to an exact (card_id, expected_version, revision).
// Allowed for owner or coordinator (never expands developer privileges).
func (s *Store) CreateRequestTechOp(
	ctx context.Context,
	target RequestTarget,
	key string,
	in domain.CreateTechOpInput,
	policy TechOpPolicy,
) (Result, error) {
	if target.Actor != domain.RequestOwner && target.Actor != domain.Coordinator {
		return Result{}, requestDenied()
	}
	if !observerUUID(key) || !observerUUID(target.RequestID) {
		return Result{}, domain.Invalid("canonical request and idempotency UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: s.acpNow().UTC().Format(time.RFC3339Nano), callbackClients: s.CallbackClients()}
	t.Action = "tech-op-create"
	if err := t.authorizeClaim(); err != nil {
		return Result{}, err
	}
	if err := t.participant(t.Actor); err != nil {
		return Result{}, err
	}
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", target.RequestID))
	if err != nil {
		return Result{}, err
	}
	t.request = req
	m := techOpCreateMutation(target, key, in)
	if replay, found, rErr := resultReplay(ctx, tx, m, false); rErr != nil {
		return Result{}, rErr
	} else if found {
		return replay, nil
	}
	if req.IsDirectMode() && target.Actor == domain.Coordinator {
		return Result{}, requestDenied()
	}
	card, err := validateTechOpCreationPreconditionsTx(&t, in.CardID, in.ExpectedVersion, in.Revision, in.Kind, in.Profile, policy, "")
	if err != nil {
		return Result{}, err
	}
	pinnedName, pinnedVersion := resolveAdmissionTechOpProfile(in.Kind, in.Profile, policy)
	op, err := insertQueuedTechOpWithProfileTx(ctx, tx, target.RequestID, card.ID, card.Version, in.Revision, in.Kind, pinnedName, pinnedVersion, t.now)
	if err != nil {
		return Result{}, err
	}
	if t.Actor == domain.Coordinator {
		if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET handed_off=max(handed_off,2) WHERE request_id=? AND participant='coordinator' AND phase='running'`, target.RequestID); err != nil {
			return Result{}, err
		}
	}
	body, err := json.Marshal(op)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: http.StatusAccepted, Body: body}
	if err := resultReceiptWithClaim(ctx, tx, m, res, target); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

func (t *requestTx) retryTechOpTx(opID string, policy TechOpPolicy) (domain.RequestTechOp, error) {
	if t.request.IsDirectMode() && t.Actor == domain.Coordinator {
		return domain.RequestTechOp{}, requestDenied()
	}
	prev, found, err := loadTechOpByIDTx(t.ctx, t.tx, t.RequestID, opID)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	if !found {
		return domain.RequestTechOp{}, &domain.Error{Code: "not_found", Message: "technical operation not found"}
	}
	if prev.Status != domain.TechOpStatusFailed && prev.Status != domain.TechOpStatusUnavailable && prev.Status != domain.TechOpStatusInterrupted {
		return domain.RequestTechOp{}, domain.Conflict("only failed, unavailable, or interrupted technical operations may be retried")
	}
	ownedBlockParticipant, err := techOpOwnsCurrentParticipantBlockTx(t.ctx, t.tx, prev)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	retryProfile := ""
	if prev.Kind == domain.TechOpKindCandidateCheck {
		retryProfile = prev.ProfileName
	}
	if _, err := validateTechOpCreationPreconditionsTx(t, prev.CardID, prev.CardVersion, prev.Revision, prev.Kind, retryProfile, policy, ownedBlockParticipant); err != nil {
		return domain.RequestTechOp{}, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE request_tech_ops
 SET status='superseded', claim='', updated_at=?
 WHERE id=? AND status IN ('failed','unavailable','interrupted')`, t.now, prev.ID); err != nil {
		return domain.RequestTechOp{}, err
	}
	pinnedName, pinnedVersion := resolveAdmissionTechOpProfile(prev.Kind, retryProfile, policy)
	nextOp, err := insertQueuedTechOpWithProfileTx(t.ctx, t.tx, t.RequestID, prev.CardID, prev.CardVersion, prev.Revision, prev.Kind, pinnedName, pinnedVersion, t.now)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	if err := t.clearOwnedTechOpBlockTx(ownedBlockParticipant, prev); err != nil {
		return domain.RequestTechOp{}, err
	}
	if t.Actor == domain.Coordinator {
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE acp_assignments SET handed_off=max(handed_off,2) WHERE request_id=? AND participant='coordinator' AND phase='running'`, t.RequestID); err != nil {
			return domain.RequestTechOp{}, err
		}
	}
	return nextOp, nil
}

func (t *requestTx) clearOwnedTechOpBlockTx(ownedBlockParticipant string, prev domain.RequestTechOp) error {
	if ownedBlockParticipant == "" {
		return nil
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE acp_assignments SET phase='idle'
 WHERE request_id=? AND participant=? AND phase='blocked'`, t.RequestID, ownedBlockParticipant)
	if err != nil {
		return err
	}
	if n, rErr := res.RowsAffected(); rErr != nil {
		return rErr
	} else if n > 0 && prev.BlockEventID != "" {
		if err := recordRequestBlockResolutionTx(t.ctx, t.tx, t.RequestID, prev.BlockEventID, ownedBlockParticipant, t.now, t.Actor, "tech_op_retry"); err != nil {
			return err
		}
	}
	if err := recordOwnerRetryUnblockTx(t, ownedBlockParticipant, res, fmt.Sprintf("Owner retried technical operation %s (%s), releasing participant block.", prev.Kind, prev.ID)); err != nil {
		return err
	}
	if err := supersedeParticipantBlockNotificationsTx(t.ctx, t.tx, t.RequestID, ownedBlockParticipant, t.now, domain.NotificationSupersededBlockCleared); err != nil {
		return err
	}
	if err := supersedeParticipantBlockCallbacksTx(t.ctx, t.tx, t.RequestID, ownedBlockParticipant, t.now, domain.CallbackSupersededBlockCleared); err != nil {
		return err
	}
	return supersedeParticipantBlockReactionsTx(t.ctx, t.tx, t.RequestID, ownedBlockParticipant, t.now, domain.BlockReactionSupersededBlockCleared)
}

// RetryRequestTechOp supersedes a failed, unavailable, or interrupted tech op
// and queues a fresh attempt on the exact same (card_id, card_version, revision)
// with claim-fencing so any late finish from the superseded attempt is rejected.
func (s *Store) RetryRequestTechOp(
	ctx context.Context,
	target RequestTarget,
	key string,
	opID string,
	policy TechOpPolicy,
) (Result, error) {
	if target.Actor != domain.RequestOwner && target.Actor != domain.Coordinator {
		return Result{}, requestDenied()
	}
	if !observerUUID(key) || !observerUUID(target.RequestID) || !observerUUID(opID) {
		return Result{}, domain.Invalid("canonical request, op, and idempotency UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: s.acpNow().UTC().Format(time.RFC3339Nano), callbackClients: s.CallbackClients()}
	t.Action = "tech-op-retry"
	if err := t.authorizeClaim(); err != nil {
		return Result{}, err
	}
	if err := t.participant(t.Actor); err != nil {
		return Result{}, err
	}
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", target.RequestID))
	if err != nil {
		return Result{}, err
	}
	t.request = req
	m := techOpRetryMutation(target, key, opID)
	if replay, found, rErr := resultReplay(ctx, tx, m, false); rErr != nil {
		return Result{}, rErr
	} else if found {
		return replay, nil
	}
	nextOp, err := t.retryTechOpTx(opID, policy)
	if err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(nextOp)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: http.StatusAccepted, Body: body}
	if err := resultReceiptWithClaim(ctx, tx, m, res, target); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

// ListRequestTechOps returns all request_tech_ops rows for requestID ordered
// chronologically. Allowed for owner, coordinator, or any card participant.
func (s *Store) ListRequestTechOps(ctx context.Context, target RequestTarget) ([]domain.RequestTechOp, error) {
	if !observerUUID(target.RequestID) {
		return nil, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target}
	t.Action = "tech-ops-list"
	if err := t.authorizeClaim(); err != nil {
		return nil, err
	}
	if err := t.participant(t.Actor); err != nil {
		return nil, err
	}
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return []domain.RequestTechOp{}, err
	}
	rows, err := tx.QueryContext(ctx, selectTechOpColumns+` WHERE request_id=? ORDER BY rowid ASC`, target.RequestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.RequestTechOp{}
	for rows.Next() {
		op, err := scanRequestTechOp(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// MarkTechOpBudgetConsumed durably records budget_consumed=1 right as a
// candidate_review revmux process is actually launched, while keeping pre-spawn
// unavailable checks at budget_consumed=0.
func (s *Store) MarkTechOpBudgetConsumed(ctx context.Context, opID, claim string) error {
	if !observerUUID(opID) || !observerUUID(claim) {
		return domain.Invalid("canonical op and claim UUIDs required")
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE request_tech_ops
 SET budget_consumed=1, updated_at=?
 WHERE id=? AND status='running' AND claim=?`, now, opID, claim)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.Conflict("tech op claim is no longer running")
	}
	return nil
}

// RecoverTechOps reconciles any request_tech_ops rows left in 'running' by a
// previous daemon crash, marking them 'interrupted' without ever fabricating
// 'passed' and preserving any already-recorded budget_consumed=1.
func (s *Store) RecoverTechOps(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return err
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	rows, err := tx.QueryContext(ctx, selectTechOpColumns+` WHERE status='running' ORDER BY rowid ASC`)
	if err != nil {
		return err
	}
	var running []domain.RequestTechOp
	for rows.Next() {
		op, err := scanRequestTechOp(rows.Scan)
		if err != nil {
			_ = rows.Close()
			return err
		}
		running = append(running, op)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, op := range running {
		if _, err := tx.ExecContext(ctx, `UPDATE request_tech_ops
 SET status='interrupted', claim='', error_code='daemon_restarted',
 summary=CASE WHEN summary='' THEN 'technical operation interrupted by daemon restart' ELSE summary END,
 finished_at=?, updated_at=?
 WHERE id=? AND status='running'`, now, now, op.ID); err != nil {
			return err
		}
		req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", op.RequestID))
		if err != nil {
			return err
		}
		if err := postReviewOwnerNotice(ctx, tx, op.RequestID, now, fmt.Sprintf("Technical operation %s (%s, attempt %d) was interrupted by daemon restart. Retry explicitly after checking host state.", op.Kind, op.ID, op.AttemptNo)); err != nil {
			return err
		}
		if err := blockTechOpParticipantTx(ctx, tx, s.CallbackClients(), req, op, "technical operation interrupted by daemon restart", now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReconcileUnservicedTechOps transitions any queued request_tech_ops whose
// project no longer has a configured verifier worker on daemon startup to a
// recoverable unavailable state without consuming review budget.
func (s *Store) ReconcileUnservicedTechOps(ctx context.Context, servicedChecks, servicedReviews map[string]bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+selectTechOpColumnsNoPrefix+`, r.project_id
 FROM request_tech_ops t
 JOIN work_requests r ON r.id=t.request_id
 WHERE t.status='queued'
 ORDER BY t.rowid ASC`)
	if err != nil {
		return err
	}
	type unservicedOp struct {
		op        domain.RequestTechOp
		projectID string
	}
	var list []unservicedOp
	for rows.Next() {
		var op domain.RequestTechOp
		var kind, status, findingsRaw, projectID string
		var consumed int
		if err := rows.Scan(
			&op.ID, &op.RequestID, &op.CardID, &op.CardVersion, &op.Revision,
			&kind, &op.AttemptNo, &op.ProfileName, &op.ProfileVersion, &op.Claim,
			&status, &consumed, &op.Summary, &findingsRaw, &op.ErrorCode,
			&op.BlockEventID, &op.BlockedParticipant,
			&op.CreatedAt, &op.StartedAt, &op.FinishedAt, &op.UpdatedAt,
			&projectID,
		); err != nil {
			_ = rows.Close()
			return err
		}
		op.Kind = domain.TechOpKind(kind)
		op.Status = domain.TechOpStatus(status)
		op.BudgetConsumed = consumed == 1
		if op.Kind == domain.TechOpKindCandidateCheck && servicedChecks[projectID] {
			continue
		}
		if op.Kind == domain.TechOpKindCandidateReview && servicedReviews[projectID] {
			continue
		}
		list = append(list, unservicedOp{op: op, projectID: projectID})
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	for _, item := range list {
		op := item.op
		errCode := "delivery_checks_unavailable"
		summary := "trusted delivery_checks worker is not configured for project on daemon startup"
		if op.Kind == domain.TechOpKindCandidateReview {
			errCode = "review_worker_unavailable"
			summary = "trusted revmux review worker is not configured for project on daemon startup"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE request_tech_ops
 SET status='unavailable', claim='', budget_consumed=0, error_code=?, summary=?, finished_at=?, updated_at=?
 WHERE id=? AND status='queued'`, errCode, summary, now, now, op.ID); err != nil {
			return err
		}
		op.Status = domain.TechOpStatusUnavailable
		op.ErrorCode = errCode
		op.Summary = summary
		req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", op.RequestID))
		if err != nil {
			return err
		}
		if err := postReviewOwnerNotice(ctx, tx, op.RequestID, now, fmt.Sprintf("Technical operation %s (%s, attempt %d) stopped on daemon startup: %s. Configure the verifier and retry explicitly.", op.Kind, op.ID, op.AttemptNo, summary)); err != nil {
			return err
		}
		if err := blockTechOpParticipantTx(ctx, tx, s.CallbackClients(), req, op, summary, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func loadTechOpWorkspaceAndBudgetTx(ctx context.Context, tx *sql.Tx, req domain.Request, op domain.RequestTechOp, maxRounds int) (RequestWorkspace, bool, int, int, error) {
	var ws RequestWorkspace
	var hasWS bool
	var err error
	if req.UsesTaskResult() {
		ws, hasWS, err = loadCardWorkspace(ctx, tx, op.CardID)
	} else {
		ws, hasWS, err = loadRequestWorkspace(ctx, tx, req.ID)
	}
	if err != nil || !hasWS || ws.State != RequestWorkspaceReady {
		return RequestWorkspace{}, false, 0, 0, err
	}
	var usedRounds int
	if req.UsesTaskResult() {
		usedRounds, err = countCardUsedReviewRoundsTx(ctx, tx, req.ID, op.CardID)
	} else {
		usedRounds, err = countUsedReviewRoundsTx(ctx, tx, req.ID)
	}
	if err != nil {
		return RequestWorkspace{}, false, 0, 0, err
	}
	effectiveMax := normalizeReviewMaxRounds(maxRounds)
	if op.Kind == domain.TechOpKindCandidateReview {
		if req.UsesTaskResult() {
			effectiveMax, err = effectiveCardReviewMaxRoundsTx(ctx, tx, op.CardID, maxRounds)
		} else {
			effectiveMax, err = effectiveReviewMaxRoundsTx(ctx, tx, req.ID, maxRounds)
		}
		if err != nil {
			return RequestWorkspace{}, false, 0, 0, err
		}
	}
	return ws, true, usedRounds, effectiveMax, nil
}

func stopExhaustedCandidateReviewOpTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, req domain.Request, op domain.RequestTechOp, effectiveMax int, nowStr string) error {
	summary := fmt.Sprintf("candidate_review stopped before launch: shared review round limit (%d) reached", effectiveMax)
	if req.UsesTaskResult() {
		summary = fmt.Sprintf("candidate_review stopped before launch: card %s review round limit (%d) reached", op.CardID, effectiveMax)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_tech_ops
 SET status='unavailable', claim='', budget_consumed=0, error_code='review_round_limit_reached', summary=?, finished_at=?, updated_at=?
 WHERE id=? AND status='queued'`, summary, nowStr, nowStr, op.ID); err != nil {
		return err
	}
	op.Status = domain.TechOpStatusUnavailable
	op.ErrorCode = "review_round_limit_reached"
	op.Summary = summary
	if err := postReviewOwnerNotice(ctx, tx, req.ID, nowStr, summary); err != nil {
		return err
	}
	return blockTechOpParticipantTx(ctx, tx, clients, req, op, summary, nowStr)
}

func claimTechOpCandidateTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	projectID, opID, reqID string,
	now time.Time,
	maxRounds int,
) (*ClaimedTechOp, bool, error) {
	op, found, err := loadTechOpByIDTx(ctx, tx, reqID, opID)
	if err != nil || !found || op.Status != domain.TechOpStatusQueued {
		return nil, false, err
	}
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", reqID))
	if err != nil {
		return nil, false, err
	}
	if req.State != "in_progress" {
		return nil, false, nil
	}
	ws, ready, usedRounds, effectiveMax, err := loadTechOpWorkspaceAndBudgetTx(ctx, tx, req, op, maxRounds)
	if err != nil || !ready {
		return nil, false, err
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	if superseded, sErr := supersedeStaleCandidateReviewBeforeClaimTx(ctx, tx, req, op, nowStr); sErr != nil {
		return nil, false, sErr
	} else if superseded {
		return nil, true, nil
	}
	if op.Kind == domain.TechOpKindCandidateReview && usedRounds >= effectiveMax {
		if err := stopExhaustedCandidateReviewOpTx(ctx, tx, clients, req, op, effectiveMax, nowStr); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	claim := uuid.NewV4().String()
	res, err := tx.ExecContext(ctx, `UPDATE request_tech_ops
 SET status='running', claim=?, started_at=?, updated_at=?
 WHERE id=? AND status='queued'`, claim, nowStr, nowStr, op.ID)
	if err != nil {
		return nil, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE acp_request_queue SET served=1,last_turn=`+nextProjectQueueTurnSQL+` WHERE request_id=?`, projectID, projectID, reqID); err != nil {
		return nil, false, err
	}
	contract, err := loadTechOpTaskContractTx(ctx, tx, req, op)
	if err != nil {
		return nil, false, err
	}
	baseRev := ws.BaseRevision
	if contract != nil && contract.BaseRevision != "" {
		baseRev = contract.BaseRevision
	}
	op.Status = domain.TechOpStatusRunning
	op.Claim = claim
	op.StartedAt = nowStr
	op.UpdatedAt = nowStr
	return &ClaimedTechOp{
		ProjectID:                projectID,
		Op:                       op,
		Workspace:                ws,
		BaseRevision:             baseRev,
		Request:                  req,
		TaskContract:             contract,
		UsedReviewRounds:         usedRounds,
		EffectiveMaxReviewRounds: effectiveMax,
	}, false, nil
}

func loadTechOpTaskContractTx(ctx context.Context, tx *sql.Tx, req domain.Request, op domain.RequestTechOp) (*domain.ReviewTaskContract, error) {
	if op.Kind != domain.TechOpKindCandidateReview || !req.UsesTaskResult() || op.CardID == "" {
		return nil, nil
	}
	return buildCardReviewContractTx(ctx, tx, req, op.CardID, 0, op.CardVersion, op.Revision, "")
}

func supersedeStaleCandidateReviewBeforeClaimTx(ctx context.Context, tx *sql.Tx, req domain.Request, op domain.RequestTechOp, nowStr string) (bool, error) {
	if op.Kind != domain.TechOpKindCandidateReview || !req.UsesTaskResult() || op.CardID == "" {
		return false, nil
	}
	stop, sErr := loadActiveCardReviewRepeatStopTx(ctx, tx, op.CardID)
	if sErr != nil {
		return false, sErr
	}
	stale := stop != nil
	if !stale {
		card, cErr := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", req.ID, op.CardID))
		if cErr != nil {
			var dErr *domain.Error
			if errors.As(cErr, &dErr) && dErr.Code == "not_found" {
				stale = true
			} else {
				return false, cErr
			}
		} else if card.Version != op.CardVersion || card.Revision != op.Revision {
			stale = true
		} else if pinErr := validateCandidateReviewDependencyPinsTx(ctx, tx, req.ID, card, op.Revision); pinErr != nil {
			var dErr *domain.Error
			if errors.As(pinErr, &dErr) && dErr.Code == "conflict" {
				stale = true
			} else {
				return false, pinErr
			}
		}
	}
	if !stale {
		return false, nil
	}
	summary := "card candidate or dependency version changed before candidate_review launch"
	if stop != nil {
		summary = "card review repeat stop became active before candidate_review launch"
	}
	_, uErr := tx.ExecContext(ctx, `UPDATE request_tech_ops
 SET status='superseded', claim='', budget_consumed=0, summary=?, error_code='target_changed', finished_at=?, updated_at=?
 WHERE id=? AND status='queued'`, summary, nowStr, nowStr, op.ID)
	return uErr == nil, uErr
}

// RecordTechOpProfile pins the resolved profile name and version on a running
// tech op under its active claim before launching the verifier/revmux runner.
func (s *Store) RecordTechOpProfile(ctx context.Context, opID, claim, profileName, profileVersion string) error {
	if !observerUUID(opID) || !observerUUID(claim) {
		return domain.Invalid("canonical op and claim UUIDs required")
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE request_tech_ops
 SET profile_name=?, profile_version=?, updated_at=?
 WHERE id=? AND status='running' AND claim=?`, profileName, profileVersion, now, opID, claim)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return domain.Conflict("tech op claim is no longer running")
	}
	return nil
}

func loadAndValidateRunningTechOpTx(ctx context.Context, tx *sql.Tx, opID, claim string, fin TechOpFinish) (domain.RequestTechOp, error) {
	row := tx.QueryRowContext(ctx, selectTechOpColumns+` WHERE id=? AND status='running' AND claim=?`, opID, claim)
	op, err := scanRequestTechOp(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestTechOp{}, domain.Conflict("tech op claim is not active or was superseded")
	}
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	if fin.ExpectedProfileName != "" && op.ProfileName != "" && op.ProfileName != fin.ExpectedProfileName {
		return domain.RequestTechOp{}, domain.Conflict("tech op profile name mismatch")
	}
	if fin.ExpectedProfileVersion != "" && op.ProfileVersion != "" && op.ProfileVersion != fin.ExpectedProfileVersion {
		return domain.RequestTechOp{}, domain.Conflict("tech op profile version mismatch")
	}
	return op, nil
}

func marshalTechOpFindings(findings []domain.TechOpFinding) string {
	if len(findings) == 0 {
		return "[]"
	}
	if raw, err := json.Marshal(findings); err == nil {
		return string(raw)
	}
	return "[]"
}

// FinishTechOp commits the result of one running request_tech_ops under strict
// (id, status='running', claim) CAS, re-verifying card version, revision, and
// profile match before advancing the workflow or requesting automatic rework.
func (s *Store) FinishTechOp(ctx context.Context, opID, claim string, fin TechOpFinish) (domain.RequestTechOp, error) {
	if !observerUUID(opID) || !observerUUID(claim) {
		return domain.RequestTechOp{}, domain.Invalid("canonical op and claim UUIDs required")
	}
	switch fin.Status {
	case domain.TechOpStatusPassed, domain.TechOpStatusFailed, domain.TechOpStatusUnavailable, domain.TechOpStatusInterrupted:
	default:
		return domain.RequestTechOp{}, domain.Invalid("invalid terminal tech op status")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	defer func() { _ = tx.Rollback() }()

	op, err := loadAndValidateRunningTechOpTx(ctx, tx, opID, claim, fin)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	findingsJSON := marshalTechOpFindings(fin.Findings)
	budgetInt := 0
	if fin.Status == domain.TechOpStatusUnavailable && !fin.BudgetConsumed {
		// Confirmed pre-spawn failure (no child process ever launched) does not spend a review round.
		budgetInt = 0
	} else if op.BudgetConsumed || fin.BudgetConsumed {
		budgetInt = 1
	}

	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", op.RequestID))
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: op.RequestID, CardID: op.CardID}, now: now, request: req, callbackClients: s.CallbackClients()}
	card, cardErr := t.card(op.CardID)
	if req.State != "in_progress" || cardErr != nil || card.Version != op.CardVersion || card.Revision != op.Revision {
		return supersedeStaleTechOpTx(ctx, tx, op, claim, budgetInt, fin, findingsJSON, now)
	}

	res, err := tx.ExecContext(ctx, `UPDATE request_tech_ops
 SET status=?, claim='', budget_consumed=?, summary=?, findings_json=?, error_code=?, finished_at=?, updated_at=?
 WHERE id=? AND status='running' AND claim=?`,
		string(fin.Status), budgetInt, fin.Summary, findingsJSON, fin.ErrorCode, now, now, op.ID, claim)
	if err != nil {
		return domain.RequestTechOp{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return domain.RequestTechOp{}, err
	} else if n == 0 {
		return domain.RequestTechOp{}, domain.Conflict("tech op claim lost during finish")
	}
	op.Status = fin.Status
	op.Claim = ""
	op.BudgetConsumed = budgetInt == 1
	op.Summary = fin.Summary
	op.Findings = fin.Findings
	op.ErrorCode = fin.ErrorCode
	op.FinishedAt = now
	op.UpdatedAt = now

	if err := applyTechOpOutcomeTx(ctx, tx, s.CallbackClients(), req, card, op, fin, now); err != nil {
		return domain.RequestTechOp{}, err
	}
	return op, tx.Commit()
}

func supersedeStaleTechOpTx(ctx context.Context, tx *sql.Tx, op domain.RequestTechOp, claim string, budgetInt int, fin TechOpFinish, findingsJSON, now string) (domain.RequestTechOp, error) {
	if _, err := tx.ExecContext(ctx, `UPDATE request_tech_ops
 SET status='superseded', claim='', budget_consumed=?, summary=?, findings_json=?, error_code='target_changed', finished_at=?, updated_at=?
 WHERE id=? AND status='running' AND claim=?`, budgetInt, fin.Summary, findingsJSON, now, now, op.ID, claim); err != nil {
		return domain.RequestTechOp{}, err
	}
	op.Status = domain.TechOpStatusSuperseded
	op.Claim = ""
	op.BudgetConsumed = budgetInt == 1
	op.Summary = fin.Summary
	op.Findings = fin.Findings
	op.ErrorCode = "target_changed"
	op.FinishedAt = now
	op.UpdatedAt = now
	return op, tx.Commit()
}

func applyTechOpOutcomeTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	req domain.Request,
	card domain.RequestCard,
	op domain.RequestTechOp,
	fin TechOpFinish,
	now string,
) error {
	policy := normalizeTechOpPolicy(fin.Policy)
	switch op.Status {
	case domain.TechOpStatusPassed:
		notice := fmt.Sprintf("Technical op %s passed for card %s (v%d, rev %s): %s",
			op.Kind, card.ID, card.Version, shortRev(op.Revision), strings.TrimSpace(op.Summary))
		if err := postTechOpChannelNoticeTx(ctx, tx, req.ID, techOpNoticeRecipient(req, card.ID), notice, now); err != nil {
			return err
		}
		if !req.IsDirectMode() {
			if req.UsesTaskResult() {
				if pause, pErr := loadActiveCardReviewPauseTx(ctx, tx, card.ID); pErr != nil {
					return pErr
				} else if pause != nil && pause.Mode == domain.ReviewPauseModeLocalRework {
					return nil
				}
			}
			return setCoordinatorReviewAssignment(ctx, tx, req.ID, false)
		}
		return nil

	case domain.TechOpStatusFailed:
		if fin.Degraded {
			msg := fmt.Sprintf("Technical op %s (%s) returned degraded results (budget round consumed): %s", op.Kind, op.ID, strings.TrimSpace(op.Summary))
			if err := postReviewOwnerNotice(ctx, tx, req.ID, now, msg); err != nil {
				return err
			}
			return blockTechOpParticipantTx(ctx, tx, clients, req, op, msg, now)
		}
		if stopped, err := maybeStopCandidateReviewForRepeatCauseTx(ctx, tx, clients, req, card, op, fin.GatingCount, fin.FindingsTruncated, policy.MaxReviewRounds, now); err != nil {
			return err
		} else if stopped {
			return nil
		}
		canRework, limitMsg, err := canAutoReworkAfterTechOpTx(ctx, tx, req, card.ID, op.Kind, policy)
		if err != nil {
			return err
		}
		if !canRework {
			msg := fmt.Sprintf("Technical op %s (%s) stopped: %s", op.Kind, op.ID, limitMsg)
			if err := postReviewOwnerNotice(ctx, tx, req.ID, now, msg); err != nil {
				return err
			}
			return blockTechOpParticipantTx(ctx, tx, clients, req, op, msg, now)
		}
		return autoReworkCardAfterTechOpTx(ctx, tx, clients, req, card, op, now)

	default: // unavailable | interrupted
		reason := strings.TrimSpace(op.Summary)
		if reason == "" {
			reason = string(op.Status)
		}
		if op.ErrorCode != "" {
			reason = op.ErrorCode + ": " + reason
		}
		msg := fmt.Sprintf("Technical op %s (%s) stopped (%s): %s", op.Kind, op.ID, op.Status, reason)
		if err := postReviewOwnerNotice(ctx, tx, req.ID, now, msg); err != nil {
			return err
		}
		return blockTechOpParticipantTx(ctx, tx, clients, req, op, msg, now)
	}
}

func techOpNoticeRecipient(req domain.Request, cardID string) string {
	if req.IsDirectMode() {
		return cardID
	}
	return domain.Coordinator
}

func canAutoReworkAfterTechOpTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	cardID string,
	kind domain.TechOpKind,
	policy TechOpPolicy,
) (bool, string, error) {
	requestID := req.ID
	if req.UsesTaskResult() {
		if pause, err := loadActiveCardReviewPauseTx(ctx, tx, cardID); err != nil {
			return false, "", err
		} else if pause != nil && pause.Mode == domain.ReviewPauseModePaused {
			return false, "card review is paused (mode=paused)", nil
		}
		if stop, err := loadActiveCardReviewRepeatStopTx(ctx, tx, cardID); err != nil {
			return false, "", err
		} else if stop != nil {
			return false, "card review repeat stop is active", nil
		}
	} else if paused, mode, err := hasActiveReviewPauseTx(ctx, tx, requestID); err != nil {
		return false, "", err
	} else if paused && mode == domain.ReviewPauseModePaused {
		return false, "request review is paused (mode=paused)", nil
	}
	var failedCount int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM request_tech_ops
 WHERE request_id=? AND card_id=? AND kind=? AND status='failed'`, requestID, cardID, string(kind)).Scan(&failedCount); err != nil {
		return false, "", err
	}
	if failedCount >= policy.MaxAutoReworkAttempts {
		return false, fmt.Sprintf("automatic rework limit (%d) reached for %s", policy.MaxAutoReworkAttempts, kind), nil
	}
	if kind == domain.TechOpKindCandidateReview {
		if req.UsesTaskResult() {
			used, err := countCardUsedReviewRoundsTx(ctx, tx, requestID, cardID)
			if err != nil {
				return false, "", err
			}
			effectiveMax, err := effectiveCardReviewMaxRoundsTx(ctx, tx, cardID, policy.MaxReviewRounds)
			if err != nil {
				return false, "", err
			}
			if used >= effectiveMax {
				return false, fmt.Sprintf("card review round limit (%d) reached", effectiveMax), nil
			}
			return true, "", nil
		}
		used, err := countUsedReviewRoundsTx(ctx, tx, requestID)
		if err != nil {
			return false, "", err
		}
		effectiveMax, err := effectiveReviewMaxRoundsTx(ctx, tx, requestID, policy.MaxReviewRounds)
		if err != nil {
			return false, "", err
		}
		if used >= effectiveMax {
			return false, fmt.Sprintf("shared review round limit (%d) reached", effectiveMax), nil
		}
	}
	return true, "", nil
}

func formatTechOpFeedback(op domain.RequestTechOp) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Automated %s (attempt %d on %s) failed", op.Kind, op.AttemptNo, shortRev(op.Revision))
	summary := strings.TrimSpace(strings.ReplaceAll(op.Summary, "\x00", ""))
	if summary != "" {
		b.WriteString(": ")
		b.WriteString(summary)
	}
	for i, f := range op.Findings {
		if i >= 8 {
			fmt.Fprintf(&b, "\n... and %d more finding(s)", len(op.Findings)-i)
			break
		}
		loc := strings.ReplaceAll(f.File, "\x00", "")
		if loc != "" {
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, f.Line)
			}
			loc += " "
		}
		sev := strings.ReplaceAll(f.Severity, "\x00", "")
		if sev != "" {
			sev = "[" + sev + "] "
		}
		msg := strings.TrimSpace(strings.ReplaceAll(f.Message, "\x00", ""))
		b.WriteString("\n- " + sev + loc + msg)
	}
	return truncateUTF8Bytes(strings.ReplaceAll(b.String(), "\x00", ""), 4000)
}

// techOpOwnsCurrentParticipantBlockTx returns prev.BlockedParticipant iff prev
// recorded a durable block_event_id and that exact event is STILL the latest
// work_blocked event for (prev.RequestID, prev.BlockedParticipant) while that
// participant is currently in phase='blocked'. Any newer ACP/review/acceptance
// block prevents prev's retry from clearing the newer block.
func techOpOwnsCurrentParticipantBlockTx(ctx context.Context, tx *sql.Tx, prev domain.RequestTechOp) (string, error) {
	if prev.BlockEventID == "" || prev.BlockedParticipant == "" {
		return "", nil
	}
	var isBlocked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked'
)`, prev.RequestID, prev.BlockedParticipant).Scan(&isBlocked); err != nil || !isBlocked {
		return "", err
	}
	var latestEventID string
	err := tx.QueryRowContext(ctx, `SELECT event_id FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.participant')=?
 ORDER BY seq DESC LIMIT 1`, prev.RequestID, prev.BlockedParticipant).Scan(&latestEventID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if latestEventID != prev.BlockEventID {
		return "", nil
	}
	return prev.BlockedParticipant, nil
}

func autoReworkCardAfterTechOpTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	req domain.Request,
	card domain.RequestCard,
	op domain.RequestTechOp,
	now string,
) error {
	feedback := formatTechOpFeedback(op)
	if err := postTechOpChannelNoticeTx(ctx, tx, req.ID, card.ID, feedback, now); err != nil {
		return err
	}
	t := requestTx{
		ctx: ctx,
		tx:  tx,
		RequestTarget: RequestTarget{
			Action:    "move",
			Actor:     domain.Coordinator,
			RequestID: req.ID,
			CardID:    card.ID,
		},
		now:             now,
		request:         req,
		callbackClients: clients,
	}
	in := RequestInput{
		State:           "development",
		ExpectedVersion: card.Version,
		Reason:          feedback,
	}
	if req.UsesReviewFlow() && isReviewFlowSubmissionStage(card.State) {
		in.State = card.State
		in.ReviewAction = domain.CardReviewActionRework
	}
	if _, err := t.move(in, nil); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,1,'idle')
 ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+1, phase=CASE WHEN phase='idle' THEN 'idle' ELSE phase END`, req.ID, card.ID)
	return err
}

func postTechOpChannelNoticeTx(ctx context.Context, tx *sql.Tx, requestID, recipient, text, now string) error {
	note := domain.ChannelMessage{
		ID:        uuid.NewV4().String(),
		RequestID: requestID,
		Author:    "arteld",
		Recipient: recipient,
		Text:      text,
		CreatedAt: now,
	}
	t := requestTx{ctx: ctx, tx: tx}
	return t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", note, note.ID, requestID)
}

func blockTechOpParticipantTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	req domain.Request,
	op domain.RequestTechOp,
	reason, now string,
) error {
	participant := domain.Coordinator
	evCardID := ""
	if req.IsDirectMode() || req.UsesTaskResult() {
		participant = op.CardID
	}
	if req.UsesTaskResult() {
		evCardID = op.CardID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,0,'blocked')
 ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, req.ID, participant); err != nil {
		return err
	}
	// Use BlockSource=acp with a dedicated techop:<op.ID> source identity so
	// final-gate review/acceptance consumers never look up a tech-op UUID in
	// request_reviews or request_acceptance_runs, while still materializing all
	// bound notifications, callbacks, and block reactions atomically.
	ev := domain.RequestEvent{
		EventID:     uuid.NewV4().String(),
		Kind:        domain.RequestEventWorkBlocked,
		RequestID:   req.ID,
		ProjectID:   req.ProjectID,
		OccurredAt:  now,
		CardID:      evCardID,
		BlockSource: domain.RequestBlockSourceACP,
		Participant: participant,
	}
	if err := insertRequestEventTx(ctx, tx, ev); err != nil {
		return err
	}
	if err := materializeBoundWorkBlockSignalsTx(ctx, tx, clients, req.ID, now, "techop:"+op.ID, ev); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE request_tech_ops
 SET block_event_id=?, blocked_participant=?, updated_at=?
 WHERE id=?`, ev.EventID, participant, now, op.ID); err != nil {
		return err
	}
	return nil
}

func techOpIDForBlockEventTx(ctx context.Context, tx *sql.Tx, requestID, eventID string) (string, bool, error) {
	if eventID == "" {
		return "", false, nil
	}
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return "", false, err
	}
	var opID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM request_tech_ops
 WHERE request_id=? AND block_event_id=? ORDER BY rowid DESC LIMIT 1`, requestID, eventID).Scan(&opID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return opID, opID != "", nil
}

func eventOwnedByTechOpTx(ctx context.Context, tx *sql.Tx, requestID, eventID string) (bool, error) {
	_, ok, err := techOpIDForBlockEventTx(ctx, tx, requestID, eventID)
	return ok, err
}
