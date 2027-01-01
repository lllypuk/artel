package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	DefaultReviewMaxRounds      = 3
	MaxReviewMaxRounds          = 5
	DefaultReviewInitialProfile = "hybrid"
	DefaultReviewConfirmProfile = "hybrid-final"
)

// ErrReviewClaimMismatch reports that an in-flight review claim was already
// reconciled or superseded before completion could be persisted.
var ErrReviewClaimMismatch = errors.New("review claim no longer active")

// ReviewPolicy specifies project-level revmux profile and round-limit policy.
type ReviewPolicy struct {
	InitialProfile string
	ConfirmProfile string
	MaxRounds      int
	Unavailable    bool
}

func normalizeReviewMaxRounds(maxRounds int) int {
	if maxRounds <= 0 {
		return DefaultReviewMaxRounds
	}
	if maxRounds > MaxReviewMaxRounds {
		return MaxReviewMaxRounds
	}
	return maxRounds
}

func (p ReviewPolicy) normalized() ReviewPolicy {
	p.MaxRounds = normalizeReviewMaxRounds(p.MaxRounds)
	if p.InitialProfile == "" {
		p.InitialProfile = DefaultReviewInitialProfile
	}
	if p.ConfirmProfile == "" {
		p.ConfirmProfile = DefaultReviewConfirmProfile
	}
	return p
}

// ClaimedReview holds all durable inputs needed by the daemon worker to run
// one isolated revmux round.
type ClaimedReview struct {
	Review        domain.RequestReview
	CardID        string
	ResultVersion int64
	ProjectID     string
	ProjectRoot   string
	Workspace     RequestWorkspace
	RequestGoal   string
	ReviewPolicy  string
	TaskContract  *domain.ReviewTaskContract
	CardTitles    []string
	Claim         string
	TaskMaxRounds int
}

// ReviewFinish carries the parsed outcome of a claimed revmux round back into
// the store.
type ReviewFinish struct {
	State             domain.RequestReviewState
	ExitCode          *int
	GatePassed        bool
	GatingCount       int
	Sources           *domain.RequestReviewSources
	Findings          []domain.RequestReviewFinding
	OpenQuestions     []domain.RequestReviewOpenQuestion
	FindingsTruncated bool
	Diagnostic        *domain.RequestReviewDiagnostic
	Telemetry         *domain.RequestReviewTelemetry
	StopReason        string
}

func cloneReviewDiagnostic(in *domain.RequestReviewDiagnostic) *domain.RequestReviewDiagnostic {
	if in == nil {
		return nil
	}
	cp := *in
	if in.AppliedLimits != nil {
		lim := *in.AppliedLimits
		cp.AppliedLimits = &lim
	}
	return &cp
}

func ensureReviewDiagnostic(rv *domain.RequestReview, maxRounds int) *domain.RequestReviewDiagnostic {
	if rv.State == domain.RequestReviewPassed {
		rv.Diagnostic = nil
		return nil
	}
	if rv.Diagnostic == nil {
		rv.Diagnostic = defaultReviewDiagnostic(rv.State, maxRounds)
	}
	if rv.Diagnostic.AppliedLimits == nil {
		rv.Diagnostic.AppliedLimits = &domain.RequestReviewAppliedLimits{MaxRounds: maxRounds}
	} else if rv.Diagnostic.AppliedLimits.MaxRounds <= 0 {
		rv.Diagnostic.AppliedLimits.MaxRounds = maxRounds
	}
	return rv.Diagnostic
}

func defaultReviewDiagnostic(state domain.RequestReviewState, maxRounds int) *domain.RequestReviewDiagnostic {
	limits := &domain.RequestReviewAppliedLimits{MaxRounds: maxRounds}
	switch state {
	case domain.RequestReviewFailed:
		return &domain.RequestReviewDiagnostic{
			Category:      domain.RequestReviewDiagnosticCodeFindings,
			Stage:         "gate",
			ReasonCode:    "gating_findings",
			AppliedLimits: limits,
			NextStep:      "rework_and_new_revision",
		}
	case domain.RequestReviewDegraded:
		return &domain.RequestReviewDiagnostic{
			Category:      domain.RequestReviewDiagnosticIncompleteRoster,
			Stage:         "find",
			ReasonCode:    "degraded_sources",
			AppliedLimits: limits,
			NextStep:      "retry_review",
		}
	case domain.RequestReviewInterrupted:
		return &domain.RequestReviewDiagnostic{
			Category:      domain.RequestReviewDiagnosticInterrupted,
			Stage:         "runtime",
			ReasonCode:    "daemon_restart",
			AppliedLimits: limits,
			NextStep:      "inspect_and_retry",
		}
	default:
		return &domain.RequestReviewDiagnostic{
			Category:      domain.RequestReviewDiagnosticExecutionError,
			Stage:         "runtime",
			ReasonCode:    "process_error",
			AppliedLimits: limits,
			NextStep:      "retry_review",
		}
	}
}

func migrateRequestReviews(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 13 {
		cols := []struct{ table, column, ddl string }{
			{
				table:  "projects",
				column: "review_mode",
				ddl:    "ALTER TABLE projects ADD COLUMN review_mode TEXT NOT NULL DEFAULT 'coordinator' CHECK(review_mode IN ('coordinator','revmux'))",
			},
			{
				table:  "work_requests",
				column: "review_required",
				ddl:    "ALTER TABLE work_requests ADD COLUMN review_required INTEGER NOT NULL DEFAULT 0 CHECK(review_required IN (0,1))",
			},
		}
		for _, c := range cols {
			ok, err := hasColumn(ctx, tx, c.table, c.column)
			if err != nil {
				return fmt.Errorf("check review column %s.%s: %w", c.table, c.column, err)
			}
			if !ok {
				if _, err := tx.ExecContext(ctx, c.ddl); err != nil {
					return fmt.Errorf("add review column %s.%s: %w", c.table, c.column, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, requestReviewsSchema); err != nil {
			return fmt.Errorf("upgrade request reviews schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT id,root_path,archived,review_mode,record FROM projects LIMIT 0",
		"SELECT id,project_id,review_required,record FROM work_requests LIMIT 0",
		"SELECT id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,retry_of,claim,record FROM request_reviews LIMIT 0",
	}, "invalid request reviews schema")
}

// ProjectReviewMode returns the stored review mode for projectID.
func (s *Store) ProjectReviewMode(ctx context.Context, projectID string) (domain.ReviewMode, error) {
	if !observerUUID(projectID) {
		return "", domain.Invalid("canonical project UUID required")
	}
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT review_mode FROM projects WHERE id=?", projectID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err != nil {
		return "", err
	}
	if raw == string(domain.ReviewModeRevmux) {
		return domain.ReviewModeRevmux, nil
	}
	return domain.ReviewModeCoordinator, nil
}

// RequestReviewRequired reports whether revmux review is required for requestID
// by either its latched start requirement or its project's current review_mode.
func (s *Store) RequestReviewRequired(ctx context.Context, requestID string) (bool, error) {
	if !observerUUID(requestID) {
		return false, domain.Invalid("canonical request UUID required")
	}
	var reqRequired bool
	var projMode string
	err := s.db.QueryRowContext(ctx, `SELECT r.review_required, p.review_mode
 FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id=?`, requestID).Scan(&reqRequired, &projMode)
	if errors.Is(err, sql.ErrNoRows) {
		return false, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return false, err
	}
	return reqRequired || projMode == string(domain.ReviewModeRevmux), nil
}

// RequestProjectID returns the project_id owning requestID.
func (s *Store) RequestProjectID(ctx context.Context, requestID string) (string, error) {
	if !observerUUID(requestID) {
		return "", domain.Invalid("canonical request UUID required")
	}
	var projectID string
	err := s.db.QueryRowContext(ctx, "SELECT project_id FROM work_requests WHERE id=?", requestID).Scan(&projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &domain.Error{Code: "not_found", Message: "request not found"}
	}
	return projectID, err
}

// ListRequestReviews returns all revmux review rounds recorded for requestID
// ordered chronologically by round number.
func (s *Store) ListRequestReviews(ctx context.Context, requestID string) ([]domain.RequestReview, error) {
	if !observerUUID(requestID) {
		return nil, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM work_requests WHERE id=?)", requestID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: requestID}}
	return t.loadRequestReviews()
}

func projectReviewModeTx(ctx context.Context, tx *sql.Tx, projectID string) (domain.ReviewMode, error) {
	hasProj, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil || !hasProj {
		return domain.ReviewModeCoordinator, err
	}
	var raw string
	if err := tx.QueryRowContext(ctx, "SELECT review_mode FROM projects WHERE id=?", projectID).Scan(&raw); err != nil {
		return domain.ReviewModeCoordinator, err
	}
	if raw == string(domain.ReviewModeRevmux) {
		return domain.ReviewModeRevmux, nil
	}
	return domain.ReviewModeCoordinator, nil
}

func (t *requestTx) loadReviewFlags() (reqRequired bool, projMode string, ok bool, err error) {
	hasReq, err := hasColumn(t.ctx, t.tx, "work_requests", "review_required")
	if err != nil {
		return false, "", false, err
	}
	hasProj, err := hasColumn(t.ctx, t.tx, "projects", "review_mode")
	if err != nil {
		return false, "", false, err
	}
	if !hasReq || !hasProj {
		return false, "", false, nil
	}
	err = t.tx.QueryRowContext(t.ctx, `SELECT r.review_required, p.review_mode
 FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id=?`, t.RequestID).Scan(&reqRequired, &projMode)
	if err != nil {
		return false, "", false, err
	}
	return reqRequired, projMode, true, nil
}

func (t *requestTx) resolvedReviewRequired() (bool, error) {
	reqRequired, projMode, ok, err := t.loadReviewFlags()
	if err != nil || !ok {
		return false, err
	}
	if domain.IsRequestClosed(t.request.State) {
		return reqRequired, nil
	}
	return reqRequired || projMode == string(domain.ReviewModeRevmux), nil
}

func (t *requestTx) effectiveReviewRequired() (bool, error) {
	reqRequired, projMode, ok, err := t.loadReviewFlags()
	if err != nil || !ok {
		return false, err
	}
	return reqRequired || projMode == string(domain.ReviewModeRevmux), nil
}

func (t *requestTx) hasActiveReview() (bool, error) {
	hasReviews, err := hasTable(t.ctx, t.tx, "request_reviews")
	if err != nil || !hasReviews {
		return false, err
	}
	var active bool
	err = t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_reviews WHERE request_id=? AND state IN ('pending','running'))", t.RequestID).Scan(&active)
	return active, err
}

func (t *requestTx) isRequestBlocked() (bool, error) {
	hasACP, err := hasTable(t.ctx, t.tx, "acp_assignments")
	if err != nil || !hasACP {
		return false, err
	}
	var blocked bool
	err = t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase='blocked')", t.RequestID).Scan(&blocked)
	return blocked, err
}

func (t *requestTx) loadRequestReviews() ([]domain.RequestReview, error) {
	hasReviews, err := hasTable(t.ctx, t.tx, "request_reviews")
	if err != nil || !hasReviews {
		return []domain.RequestReview{}, err
	}
	rows, err := t.tx.QueryContext(t.ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY round", t.RequestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.RequestReview{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var rv domain.RequestReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			return nil, err
		}
		out = append(out, rv)
	}
	return out, rows.Err()
}

func (t *requestTx) review(id string) (domain.RequestReview, error) {
	return requestRecord[domain.RequestReview](t.tx.QueryRowContext(t.ctx, "SELECT record FROM request_reviews WHERE request_id=? AND id=?", t.RequestID, id))
}

func hasFailedReviewForHead(history []domain.RequestReview, headRev string) bool {
	for _, r := range history {
		if r.State == domain.RequestReviewFailed && r.HeadRevision == headRev {
			return true
		}
	}
	return false
}

func historyUsesBaseRevision(history []domain.RequestReview, baseRev string) bool {
	if baseRev == "" {
		return false
	}
	for _, r := range history {
		if r.BaseRevision == baseRev {
			return true
		}
	}
	return false
}

func nextReviewCycle(history []domain.RequestReview, currentCycle int) int {
	for _, r := range history {
		// A lost receipt can leave a passed archive that revmux refuses to run again.
		if r.Cycle == currentCycle && (r.State == domain.RequestReviewPassed ||
			r.State == domain.RequestReviewInterrupted || r.State == domain.RequestReviewError) {
			return currentCycle + 1
		}
	}
	return currentCycle
}

func validateSameRangeRetry(latest domain.RequestReview, retryOf string) (int, error) {
	switch latest.State {
	case domain.RequestReviewDegraded:
		if retryOf != latest.ID {
			return 0, domain.Conflict("explicit retry_of required to retry degraded review")
		}
	case domain.RequestReviewError, domain.RequestReviewInterrupted:
		if retryOf != latest.ID {
			return 0, domain.Conflict("explicit retry_of required to retry failed review")
		}
		return latest.Cycle + 1, nil
	default:
		return 0, domain.Conflict("review cannot be retried")
	}
	return latest.Cycle, nil
}

func resolveReviewCycleAndRetry(baseRev string, in RequestInput, cards []domain.VerifiedCard, history []domain.RequestReview, requireExactCards bool) (int, error) {
	if len(history) == 0 {
		if in.RetryOf != "" {
			return 0, domain.Conflict("no prior review to retry")
		}
		return 1, nil
	}
	if hasFailedReviewForHead(history, in.Revision) {
		return 0, domain.Conflict("blocking review findings require a new revision before another review")
	}
	latest := history[len(history)-1]
	sameHead := latest.HeadRevision == in.Revision
	sameRange := sameHead && latest.BaseRevision == baseRev
	sameTarget := sameRange && slices.Equal(latest.Cards, cards)
	if sameTarget && latest.State == domain.RequestReviewPassed {
		return 0, domain.Conflict("review already passed for current revision and cards")
	}
	if sameHead && latest.State != domain.RequestReviewPassed {
		if latest.BaseRevision != baseRev {
			return 0, domain.Conflict("explicit retry_of with matching review_scope required to retry incomplete review")
		}
		if requireExactCards && !sameTarget {
			return 0, domain.Conflict("retry_of requires matching card versions for direct-mode review retry")
		}
		return validateSameRangeRetry(latest, in.RetryOf)
	}
	if in.RetryOf != "" {
		return 0, domain.Conflict("retry_of cannot be used for a different revision or card set")
	}
	return nextReviewCycle(history, latest.Cycle), nil
}

func selectReviewProfileAndName(requestID string, cycle int, retryOf string, history []domain.RequestReview, policy ReviewPolicy) (profile, task, run string) {
	hasCompletedRound := false
	runInCycle := 1
	for _, r := range history {
		if r.State == domain.RequestReviewPassed || r.State == domain.RequestReviewFailed {
			hasCompletedRound = true
		}
		if r.Cycle == cycle {
			runInCycle++
		}
	}
	profile = policy.InitialProfile
	if hasCompletedRound {
		profile = policy.ConfirmProfile
	}
	task = "artel-" + requestID
	if cycle > 1 {
		task = fmt.Sprintf("artel-%s-c%d", requestID, cycle)
	}
	switch {
	case retryOf != "":
		run = fmt.Sprintf("%02d-retry", runInCycle)
	case cycle == 1 && runInCycle == 1:
		run = "01-initial"
	default:
		run = fmt.Sprintf("%02d-after-fix", runInCycle)
	}
	return profile, task, run
}

func (t *requestTx) validateRequestReviewPreconditions(in RequestInput, policy ReviewPolicy) error {
	if t.request.State != "in_progress" {
		return domain.Conflict("request must be in progress")
	}
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return err
	}
	if !required {
		return domain.Conflict("revmux review is not enabled for this request")
	}
	if !validRevision(in.Revision) || !validResultText(in.Verification, 8192, true) {
		return domain.Invalid("exact revision and verification required")
	}
	if in.RetryOf != "" && !observerUUID(in.RetryOf) {
		return domain.Invalid("canonical retry_of review UUID required")
	}
	if policy.Unavailable {
		return domain.Conflict("trusted revmux review worker is not configured for project")
	}
	if activePause, err := loadActiveRequestReviewPauseTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	} else if activePause != nil {
		return domain.Conflict("request review is paused; resume review pause or use review-continue with expected_pause_id")
	}
	active, err := t.hasActiveReview()
	if err != nil {
		return err
	}
	if active {
		return domain.Conflict("request review is already pending or running")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return err
	} else if activeChk {
		return domain.Conflict("request acceptance checks are in progress")
	}
	if t.request.IsDirectMode() && t.Actor == domain.RequestOwner {
		return t.validateDirectOwnerReviewRetryPreconditions(in)
	}
	blocked, err := t.isRequestBlocked()
	if err != nil {
		return err
	}
	if blocked {
		return domain.Conflict("request is blocked pending owner recovery")
	}
	return nil
}

func resolveChainRootBaseRevisionTx(ctx context.Context, tx *sql.Tx, requestID string) (string, bool, error) {
	hasCont, err := hasTable(ctx, tx, "request_continuations")
	if err != nil || !hasCont {
		return "", false, err
	}
	var rootID string
	err = tx.QueryRowContext(ctx, `SELECT root_request_id FROM request_continuations WHERE request_id=?`, requestID).Scan(&rootID)
	if errors.Is(err, sql.ErrNoRows) || rootID == "" || rootID == requestID {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if hasWS, err := hasTable(ctx, tx, "request_workspaces"); err != nil {
		return "", false, err
	} else if hasWS {
		var baseRev string
		err := tx.QueryRowContext(ctx, `SELECT base_revision FROM request_workspaces WHERE request_id=?`, rootID).Scan(&baseRev)
		if err == nil && validRevision(baseRev) {
			return baseRev, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	if hasPin, err := hasTable(ctx, tx, "request_pinned_bases"); err != nil {
		return "", false, err
	} else if hasPin {
		var pinRev string
		err := tx.QueryRowContext(ctx, `SELECT base_revision FROM request_pinned_bases WHERE request_id=?`, rootID).Scan(&pinRev)
		if err == nil && validRevision(pinRev) {
			return pinRev, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	return "", false, nil
}

func resolveRetryReviewBaseRevision(
	history []domain.RequestReview,
	retryOf, scope, wsBase, chainBase string,
	hasChainBase bool,
	desired string,
) (string, error) {
	for _, item := range history {
		if item.ID != retryOf {
			continue
		}
		if scope == "" {
			if item.BaseRevision == wsBase || (hasChainBase && item.BaseRevision == chainBase) {
				return item.BaseRevision, nil
			}
			return wsBase, nil
		}
		if item.BaseRevision != desired {
			return "", domain.Conflict("retry_of review_scope does not match original review base")
		}
		return desired, nil
	}
	return desired, nil
}

func resolveReviewBaseRevisionTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID string,
	ws RequestWorkspace,
	in RequestInput,
	history []domain.RequestReview,
) (string, error) {
	scope := strings.TrimSpace(in.ReviewScope)
	if scope == "integration" {
		var proto string
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(record,'$.protocol_version'),'') FROM work_requests WHERE id=?", requestID).Scan(&proto); err != nil {
			return "", err
		}
		if !domain.ProtocolUsesTaskResult(proto) {
			return "", domain.Invalid("review_scope=integration is only supported for task_result_v1 requests")
		}
		return ws.BaseRevision, nil
	}
	if scope != "" && scope != "request" && scope != "chain" {
		return "", domain.Invalid("review_scope must be request or chain")
	}
	chainBase, hasChainBase, err := resolveChainRootBaseRevisionTx(ctx, tx, requestID)
	if err != nil {
		return "", err
	}
	if scope == "chain" && !hasChainBase {
		return "", domain.Conflict("review_scope=chain requires a follow-up request with a verified continuation root")
	}
	chainUsed := hasChainBase && chainBase != ws.BaseRevision && historyUsesBaseRevision(history, chainBase)
	if chainUsed && scope == "request" {
		return "", domain.Conflict("cannot downgrade review_scope from chain to request after a chain-scope review")
	}
	desired := ws.BaseRevision
	if scope == "chain" || (scope == "" && chainUsed) {
		desired = chainBase
	}
	if in.RetryOf == "" {
		return desired, nil
	}
	return resolveRetryReviewBaseRevision(history, in.RetryOf, scope, ws.BaseRevision, chainBase, hasChainBase, desired)
}

func (t *requestTx) validateRequestReview(in RequestInput, ws RequestWorkspace, hasWS bool, policy ReviewPolicy) (domain.RequestReview, error) {
	policy = policy.normalized()
	if err := t.validateRequestReviewPreconditions(in, policy); err != nil {
		return domain.RequestReview{}, err
	}
	cards, err := t.verifiedCards(in)
	if err != nil {
		return domain.RequestReview{}, err
	}
	unresolved, err := t.hasUnresolvedDecisions()
	if err != nil {
		return domain.RequestReview{}, err
	}
	if unresolved {
		return domain.RequestReview{}, domain.Conflict("owner decisions must be answered")
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return domain.RequestReview{}, domain.Conflict("request workspace is not ready")
	}
	history, err := t.loadRequestReviews()
	if err != nil {
		return domain.RequestReview{}, err
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestReview{}, err
	}
	effectiveMax, err := effectiveReviewMaxRoundsTx(t.ctx, t.tx, t.RequestID, policy.MaxRounds)
	if err != nil {
		return domain.RequestReview{}, err
	}
	if len(history)+candRounds+1 > effectiveMax {
		return domain.RequestReview{}, domain.Conflict("review round limit reached")
	}
	baseRev, err := resolveReviewBaseRevisionTx(t.ctx, t.tx, t.RequestID, ws, in, history)
	if err != nil {
		return domain.RequestReview{}, err
	}
	nextRound := len(history) + 1
	requireExactCards := t.request.IsDirectMode() && t.Actor == domain.RequestOwner
	cycle, err := resolveReviewCycleAndRetry(baseRev, in, cards, history, requireExactCards)
	if err != nil {
		return domain.RequestReview{}, err
	}
	profile, task, run := selectReviewProfileAndName(t.RequestID, cycle, in.RetryOf, history, policy)
	return domain.RequestReview{
		ID:           uuid.NewV4().String(),
		RequestID:    t.RequestID,
		Round:        nextRound,
		Cycle:        cycle,
		RevmuxTask:   task,
		RevmuxRun:    run,
		Profile:      profile,
		State:        domain.RequestReviewPending,
		BaseRevision: baseRev,
		HeadRevision: in.Revision,
		Cards:        cards,
		Verification: in.Verification,
		RequestedBy:  t.Actor,
		RetryOf:      in.RetryOf,
		Findings:     []domain.RequestReviewFinding{},
		CreatedAt:    t.now,
	}, nil
}

func (t *requestTx) requestReview(in RequestInput, guard *RequestCommitGuard) (domain.RequestReview, error) {
	var policy ReviewPolicy
	if guard != nil && guard.ReviewPolicy != nil {
		policy = *guard.ReviewPolicy
	}
	ws, hasWS, err := loadOptionalStoreWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestReview{}, err
	}
	rv, err := t.validateRequestReview(in, ws, hasWS, policy)
	if err != nil {
		return domain.RequestReview{}, err
	}
	if guard != nil && len(guard.ExpectedCloseCards) > 0 && !slices.Equal(rv.Cards, guard.ExpectedCloseCards) {
		return domain.RequestReview{}, domain.Conflict("request cards changed during revision verification")
	}
	if _, err := t.tx.ExecContext(t.ctx, "UPDATE work_requests SET review_required=1 WHERE id=?", t.RequestID); err != nil {
		return domain.RequestReview{}, err
	}
	cardsJSON, err := json.Marshal(rv.Cards)
	if err != nil {
		return domain.RequestReview{}, err
	}
	recordJSON, err := json.Marshal(rv)
	if err != nil {
		return domain.RequestReview{}, err
	}
	effectiveMax, err := effectiveReviewMaxRoundsTx(t.ctx, t.tx, t.RequestID, policy.normalized().MaxRounds)
	if err != nil {
		return domain.RequestReview{}, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,retry_of,claim,max_rounds,record
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,'',?,?)`,
		rv.ID, rv.RequestID, rv.Round, rv.Cycle, rv.RevmuxTask, rv.RevmuxRun, rv.Profile, string(rv.State),
		rv.BaseRevision, rv.HeadRevision, string(cardsJSON), rv.Verification, rv.RetryOf, effectiveMax, string(recordJSON)); err != nil {
		return domain.RequestReview{}, err
	}
	if err := supersedeReviewBlockNotificationsTx(t.ctx, t.tx, t.RequestID, t.now, domain.NotificationSupersededReviewSuperseded); err != nil {
		return domain.RequestReview{}, err
	}
	if err := supersedeReviewBlockReactionsTx(t.ctx, t.tx, t.RequestID, t.now, domain.BlockReactionSupersededReviewSuperseded); err != nil {
		return domain.RequestReview{}, err
	}
	if err := supersedeReviewBlockCallbacksTx(t.ctx, t.tx, t.RequestID, t.now, domain.CallbackSupersededReviewSuperseded); err != nil {
		return domain.RequestReview{}, err
	}
	if t.request.IsDirectMode() && t.Actor == domain.RequestOwner && in.RetryOf != "" {
		if err := t.releaseDirectReviewBlockForRetryTx(in.RetryOf); err != nil {
			return domain.RequestReview{}, err
		}
	}
	return rv, nil
}

func (t *requestTx) validateDirectOwnerReviewRetryPreconditions(in RequestInput) error {
	if in.RetryOf == "" {
		return domain.Conflict("direct-mode owner review retry requires explicit retry_of")
	}
	var openDecision bool
	if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='')", t.RequestID).Scan(&openDecision); err != nil {
		return err
	}
	if openDecision {
		return domain.Conflict("request has an open owner decision")
	}
	var activeDev bool
	if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))", t.RequestID).Scan(&activeDev); err != nil {
		return err
	}
	if activeDev {
		return domain.Conflict("request has an active assignment turn")
	}
	if unresolvedOp, err := hasUnresolvedTechOpForDirectRequestTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	} else if unresolvedOp {
		return domain.Conflict("request has an unresolved technical operation on the current card snapshot")
	}
	participant, _, err := reviewBlockParticipantAndDirectTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	var otherBlocked bool
	if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase='blocked' AND participant!=?)", t.RequestID, participant).Scan(&otherBlocked); err != nil {
		return err
	}
	if otherBlocked {
		return domain.Conflict("request is blocked pending owner recovery for another assignment")
	}
	var cardBlocked bool
	if participant != "" {
		if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')", t.RequestID, participant).Scan(&cardBlocked); err != nil {
			return err
		}
	}
	if cardBlocked {
		origin, err := lookupLatestParticipantBlockOriginTx(t.ctx, t.tx, t.RequestID, participant)
		if err != nil {
			return err
		}
		if !origin.Known || origin.BlockSource != domain.RequestBlockSourceReview || origin.ReviewID != in.RetryOf {
			return domain.Conflict("request is blocked by another workflow stage; cannot retry review")
		}
	}
	return nil
}

func recordOwnerRetryUnblockTx(t *requestTx, participant string, res sql.Result, noticeText string) error {
	if t.Actor != domain.RequestOwner || participant == "" || res == nil {
		return nil
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if hasTurns, err := hasTable(t.ctx, t.tx, "acp_turns"); err != nil {
		return err
	} else if hasTurns {
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE acp_turns SET unblocked_at=?, recovery_mode='owner_unblock'
 WHERE request_id=? AND participant=? AND blocked=1 AND unblocked_at IS NULL`, t.now, t.RequestID, participant); err != nil {
			return err
		}
	}
	note := domain.ChannelMessage{
		ID:        uuid.NewV4().String(),
		RequestID: t.RequestID,
		Author:    "arteld",
		Recipient: domain.RequestOwner,
		Text:      noticeText,
		CreatedAt: t.now,
	}
	return t.write("INSERT INTO request_channel(record,id,request_id,released_block) VALUES(?,?,?,1)", note, note.ID, t.RequestID)
}

func (t *requestTx) releaseDirectReviewBlockForRetryTx(retryOf string) error {
	participant, _, err := reviewBlockParticipantAndDirectTx(t.ctx, t.tx, t.RequestID)
	if err != nil || participant == "" {
		return err
	}
	origin, err := lookupLatestParticipantBlockOriginTx(t.ctx, t.tx, t.RequestID, participant)
	if err != nil {
		return err
	}
	if !origin.Known || origin.BlockSource != domain.RequestBlockSourceReview || origin.ReviewID != retryOf {
		return nil
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE acp_assignments SET phase='idle'
 WHERE request_id=? AND participant=? AND phase='blocked'`, t.RequestID, participant)
	if err != nil {
		return err
	}
	if n, rErr := res.RowsAffected(); rErr != nil {
		return rErr
	} else if n > 0 && origin.EventID != "" {
		if err := recordRequestBlockResolutionTx(t.ctx, t.tx, t.RequestID, origin.EventID, participant, t.now, t.Actor, "review_retry"); err != nil {
			return err
		}
	}
	return recordOwnerRetryUnblockTx(t, participant, res, fmt.Sprintf("Owner retried direct-mode review (%s), releasing participant block.", retryOf))
}

func loadOptionalStoreWorkspace(ctx context.Context, tx *sql.Tx, requestID string) (RequestWorkspace, bool, error) {
	exists, err := hasTable(ctx, tx, "request_workspaces")
	if err != nil || !exists {
		return RequestWorkspace{}, false, err
	}
	return loadRequestWorkspace(ctx, tx, requestID)
}

func reviewMatchesClosedRequestTx(ctx context.Context, tx *sql.Tx, latest domain.RequestReview, requestID, wsBaseRev, revision string, cards []domain.VerifiedCard) error {
	chainRoot, _, err := resolveChainRootBaseRevisionTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	return reviewMatchesCloseTargetWithChainBase(latest, requestID, wsBaseRev, chainRoot, revision, cards)
}

func reviewMatchesCloseTargetWithChainBase(latest domain.RequestReview, requestID, wsBaseRev, chainRootBase, revision string, cards []domain.VerifiedCard) error {
	if latest.State != domain.RequestReviewPassed {
		return domain.Conflict("latest revmux review did not pass")
	}
	if !latest.GatePassed || latest.GatingCount != 0 || latest.Sources == nil ||
		len(latest.Sources.Degraded) != 0 || latest.Sources.Expected < 1 || latest.Sources.Reported != latest.Sources.Expected {
		return domain.Conflict("revmux review confirmation is incomplete")
	}
	baseOK := latest.BaseRevision == wsBaseRev || (chainRootBase != "" && latest.BaseRevision == chainRootBase)
	if latest.RequestID != requestID || !baseOK || latest.HeadRevision != revision ||
		!slices.Equal(latest.Cards, cards) || strings.TrimSpace(latest.Verification) == "" {
		return domain.Conflict("revmux review confirmation is stale for current revision or cards")
	}
	return nil
}

func (t *requestTx) validateCloseReview(ws RequestWorkspace, hasWS bool, revision string, cards []domain.VerifiedCard) error {
	active, err := t.hasActiveReview()
	if err != nil {
		return err
	}
	if active {
		return domain.Conflict("request review is still in progress")
	}
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return err
	}
	if !required {
		return nil
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return domain.Conflict("request workspace is not ready")
	}
	var raw []byte
	err = t.tx.QueryRowContext(t.ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY round DESC LIMIT 1", t.RequestID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Conflict("mandatory revmux review required before close")
	}
	if err != nil {
		return err
	}
	var latest domain.RequestReview
	if err := json.Unmarshal(raw, &latest); err != nil {
		return err
	}
	if err := reviewMatchesClosedRequestTx(t.ctx, t.tx, latest, t.RequestID, ws.BaseRevision, revision, cards); err != nil {
		return err
	}
	return nil
}

func insertReviewBlockedEventTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, requestID, projectID, now, reviewID string, state domain.RequestReviewState, participant string) error {
	eventID := uuid.NewV4().String()
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		EventID:     eventID,
		Kind:        domain.RequestEventWorkBlocked,
		RequestID:   requestID,
		ProjectID:   projectID,
		OccurredAt:  now,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: participant,
		ReviewID:    reviewID,
		ReviewState: string(state),
	}); err != nil {
		return err
	}
	if err := materializeNotificationForActiveBindingTx(ctx, tx, requestID, now, notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    "review:" + reviewID,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: participant,
		ReviewID:    reviewID,
		ReviewState: string(state),
		EventID:     eventID,
	}); err != nil {
		return err
	}
	if err := materializeCallbackForActiveBindingTx(ctx, tx, clients, requestID, now, callbackCandidate{
		Kind:        domain.CallbackKindWorkBlocked,
		SourceID:    "review:" + reviewID,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: participant,
		ReviewID:    reviewID,
		ReviewState: string(state),
		EventID:     eventID,
	}); err != nil {
		return err
	}
	return materializeBlockReactionsForActiveBindingsTx(ctx, tx, requestID, now, blockReactionCandidate{
		SourceID:    "review:" + reviewID,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: participant,
		ReviewID:    reviewID,
		ReviewState: string(state),
		EventID:     eventID,
	})
}

func postReviewOwnerNotice(ctx context.Context, tx *sql.Tx, requestID, now, text string) error {
	note := domain.ChannelMessage{
		ID:        uuid.NewV4().String(),
		RequestID: requestID,
		Author:    "arteld",
		Recipient: domain.RequestOwner,
		Text:      text,
		CreatedAt: now,
	}
	t := requestTx{ctx: ctx, tx: tx}
	return t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", note, note.ID, requestID)
}

func setCoordinatorReviewAssignment(ctx context.Context, tx *sql.Tx, requestID string, block bool) error {
	directMode, err := isDirectRequestTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	if directMode {
		if !block {
			return nil
		}
		if cid := directPrimaryCardIDTx(ctx, tx, requestID); cid != "" {
			_, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,0,'blocked')
   ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, requestID, cid)
			return err
		}
		return nil
	}
	if block {
		_, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?, 'coordinator', 0, 'blocked')
   ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, requestID)
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?, 'coordinator', 1, 'idle')
   ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+1`, requestID)
	return err
}

type reviewCandidate struct {
	review          domain.RequestReview
	projectID       string
	projectRoot     string
	requestGoal     string
	protocolVersion string
}

func decodeReviewCandidate(rawRV, rawReq []byte, projID, projRoot string) (*reviewCandidate, error) {
	var rv domain.RequestReview
	if err := json.Unmarshal(rawRV, &rv); err != nil {
		return nil, err
	}
	var req domain.Request
	if err := json.Unmarshal(rawReq, &req); err != nil {
		return nil, err
	}
	return &reviewCandidate{
		review:          rv,
		projectID:       projID,
		projectRoot:     projRoot,
		requestGoal:     req.Goal,
		protocolVersion: req.ProtocolVersion,
	}, nil
}

func loadPendingReviewByIDTx(ctx context.Context, tx *sql.Tx, reviewID string) (*reviewCandidate, error) {
	var rawRV, rawReq []byte
	var projID, projRoot string
	err := tx.QueryRowContext(ctx, `SELECT rv.record, p.id, p.root_path, r.record
 FROM request_reviews rv
 JOIN work_requests r ON r.id=rv.request_id
 JOIN projects p ON p.id=r.project_id
 WHERE rv.id=? AND rv.state='pending'
   AND `+requestSupportedProtocolSQL, reviewID).Scan(&rawRV, &projID, &projRoot, &rawReq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeReviewCandidate(rawRV, rawReq, projID, projRoot)
}

func loadReadyReviewCandidate(ctx context.Context, tx *sql.Tx, projectID string) (*reviewCandidate, error) {
	if mismatch, err := bindingRootMismatchTx(ctx, tx, projectID); err != nil || mismatch {
		return nil, err
	}
	var rawRV, rawReq []byte
	var projID, projRoot string
	err := tx.QueryRowContext(ctx, `SELECT rv.record, p.id, p.root_path, r.record
 FROM request_reviews rv
 JOIN work_requests r ON r.id=rv.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN acp_request_queue q ON q.request_id=r.id
 WHERE p.id=? AND p.archived=0
   AND json_extract(r.record,'$.state')='in_progress'
   AND `+requestSupportedProtocolSQL+`
   AND rv.state='pending'
   AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
   AND `+requestNoActiveExecutor+`
   AND `+projectActiveSlotsCount+` < 1
 ORDER BY q.last_turn, q.served, r.rowid, rv.round
 LIMIT 1`, projectID).Scan(&rawRV, &projID, &projRoot, &rawReq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeReviewCandidate(rawRV, rawReq, projID, projRoot)
}

func reviewBaseMatchesWorkspaceOrChainTx(ctx context.Context, tx *sql.Tx, requestID string, ws RequestWorkspace, hasWS bool, baseRev string) (bool, error) {
	if !hasWS || ws.State != RequestWorkspaceReady {
		return false, nil
	}
	if ws.BaseRevision == baseRev {
		return true, nil
	}
	chainRoot, ok, err := resolveChainRootBaseRevisionTx(ctx, tx, requestID)
	if err != nil {
		return false, err
	}
	return ok && baseRev == chainRoot, nil
}

func validatePendingReviewFreshness(ctx context.Context, tx *sql.Tx, rv domain.RequestReview, protocolVersion string, maxRounds int) (RequestWorkspace, []string, int, string, error) {
	if !domain.SupportedRequestProtocol(protocolVersion) {
		return RequestWorkspace{}, nil, 0, "", domain.Conflict("unsupported request protocol version")
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, rv.RequestID)
	if err != nil {
		return RequestWorkspace{}, nil, 0, "", err
	}
	cards, titles, ready, err := loadReadyCandidateCardsTx(ctx, tx, rv.RequestID, protocolVersion)
	if err != nil {
		return RequestWorkspace{}, nil, 0, "", err
	}
	var unresolved bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='')", rv.RequestID).Scan(&unresolved); err != nil {
		return RequestWorkspace{}, nil, 0, "", err
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(ctx, tx, rv.RequestID)
	if err != nil {
		return RequestWorkspace{}, nil, 0, "", err
	}
	effectiveRound := rv.Round + candRounds
	baseMatches, err := reviewBaseMatchesWorkspaceOrChainTx(ctx, tx, rv.RequestID, ws, hasWS, rv.BaseRevision)
	if err != nil {
		return RequestWorkspace{}, nil, effectiveRound, "", err
	}
	switch {
	case effectiveRound > maxRounds:
		return ws, nil, effectiveRound, fmt.Sprintf("review round limit (%d) reached", maxRounds), nil
	case !baseMatches:
		return ws, nil, effectiveRound, "request workspace changed before review execution", nil
	case !ready || !slices.Equal(cards, rv.Cards):
		return ws, nil, effectiveRound, "request cards changed before review execution", nil
	case unresolved:
		return ws, nil, effectiveRound, "unresolved owner decisions block review execution", nil
	}
	return ws, titles, effectiveRound, "", nil
}

func stopStalePendingReviewTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, cand *reviewCandidate, effectiveRound, maxRounds int, staleReason, now string) error {
	cand.review.State = domain.RequestReviewError
	cand.review.StopReason = staleReason
	cand.review.Diagnostic = &domain.RequestReviewDiagnostic{
		Category:      domain.RequestReviewDiagnosticPreflightFailed,
		Stage:         "preflight",
		ReasonCode:    "preflight_error",
		AppliedLimits: &domain.RequestReviewAppliedLimits{MaxRounds: maxRounds},
		NextStep:      "fix_config_and_retry",
	}
	if strings.Contains(staleReason, "round limit") {
		cand.review.Diagnostic.ReasonCode = "round_limit_reached"
	}
	exhausted := effectiveRound >= maxRounds
	if exhausted {
		cand.review.Diagnostic.NextStep = "review_round_limit_reached"
		cand.review.StopReason = rewriteStopReasonForRoundLimit(cand.review.StopReason, maxRounds, fmt.Sprintf("review round limit (%d) reached", maxRounds))
	}
	cand.review.FinishedAt = now
	rec, err := json.Marshal(cand.review)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE request_reviews SET state='error', claim='', record=? WHERE id=? AND state='pending'", string(rec), cand.review.ID); err != nil {
		return err
	}
	if err := insertRequestReviewMetricsTx(ctx, tx, cand.review, nil, now); err != nil {
		return err
	}
	if err := setCoordinatorReviewAssignment(ctx, tx, cand.review.RequestID, true); err != nil {
		return err
	}
	blockParticipant, isDirect, err := reviewBlockParticipantAndDirectTx(ctx, tx, cand.review.RequestID)
	if err != nil {
		return err
	}
	notice := fmt.Sprintf("Request review round %d (%s) stopped before execution: %s. Inspect the request and send coordinator instructions to resume.", cand.review.Round, cand.review.ID, cand.review.StopReason)
	if exhausted {
		notice = fmt.Sprintf("Request review round %d (%s) stopped before execution: %s.", cand.review.Round, cand.review.ID, cand.review.StopReason)
	} else if isDirect {
		notice = fmt.Sprintf("Direct-mode review round %d (%s) stopped before execution: %s. Inspect the request before resuming.", cand.review.Round, cand.review.ID, cand.review.StopReason)
	}
	if err := postReviewOwnerNotice(ctx, tx, cand.review.RequestID, now, notice); err != nil {
		return err
	}
	return insertReviewBlockedEventTx(ctx, tx, clients, cand.review.RequestID, cand.projectID, now, cand.review.ID, domain.RequestReviewError, blockParticipant)
}

func claimReviewCandidateTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, projectID string, cand *reviewCandidate, maxRounds int) (*ClaimedReview, bool, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	effectiveMax, err := effectiveReviewMaxRoundsTx(ctx, tx, cand.review.RequestID, maxRounds)
	if err != nil {
		return nil, false, err
	}
	ws, titles, effectiveRound, staleReason, err := validatePendingReviewFreshness(ctx, tx, cand.review, cand.protocolVersion, effectiveMax)
	if err != nil {
		return nil, false, err
	}
	if staleReason != "" {
		if err := stopStalePendingReviewTx(ctx, tx, clients, cand, effectiveRound, effectiveMax, staleReason, now); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}

	var priorEarlierCycles int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM request_reviews WHERE request_id=? AND cycle<?", cand.review.RequestID, cand.review.Cycle).Scan(&priorEarlierCycles); err != nil {
		return nil, false, err
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(ctx, tx, cand.review.RequestID)
	if err != nil {
		return nil, false, err
	}
	taskMaxRounds := max(1, effectiveMax-priorEarlierCycles-candRounds)
	claim := uuid.NewV4().String()
	cand.review.State = domain.RequestReviewRunning
	cand.review.StartedAt = now
	rec, err := json.Marshal(cand.review)
	if err != nil {
		return nil, false, err
	}
	res, err := tx.ExecContext(ctx, "UPDATE request_reviews SET state='running', claim=?, max_rounds=?, record=? WHERE id=? AND state='pending' AND claim=''", claim, effectiveMax, string(rec), cand.review.ID)
	if err != nil {
		return nil, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if n != 1 {
		return nil, false, nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE acp_request_queue SET served=1,last_turn="+nextProjectQueueTurnSQL+" WHERE request_id=?", projectID, projectID, cand.review.RequestID); err != nil {
		return nil, false, err
	}
	return &ClaimedReview{
		Review:        cand.review,
		ProjectID:     cand.projectID,
		ProjectRoot:   cand.projectRoot,
		Workspace:     ws,
		RequestGoal:   cand.requestGoal,
		ReviewPolicy:  domain.RequestReviewPolicyStrict,
		CardTitles:    titles,
		Claim:         claim,
		TaskMaxRounds: taskMaxRounds,
	}, false, nil
}

// ClaimReview claims the next pending revmux review for projectID if the project
// and workspace execution slot are free.
func (s *Store) ClaimReview(ctx context.Context, projectID string, maxRounds int) (*ClaimedReview, error) {
	maxRounds = normalizeReviewMaxRounds(maxRounds)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	cand, err := loadReadyReviewCandidate(ctx, tx, projectID)
	if err != nil || cand == nil {
		return nil, err
	}
	claimed, _, err := claimReviewCandidateTx(ctx, tx, s.CallbackClients(), projectID, cand, maxRounds)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

func verifyPassedReviewStillValid(ctx context.Context, tx *sql.Tx, rv domain.RequestReview, finish ReviewFinish) (bool, error) {
	if !finish.GatePassed || finish.GatingCount != 0 || finish.Sources == nil ||
		len(finish.Sources.Degraded) != 0 || finish.Sources.Expected < 1 || finish.Sources.Reported != finish.Sources.Expected {
		return false, nil
	}
	var reqState, protocolVersion string
	var archived bool
	err := tx.QueryRowContext(ctx, `SELECT json_extract(r.record,'$.state'),
 coalesce(json_extract(r.record,'$.protocol_version'),''),
 p.archived
 FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id=?`, rv.RequestID).Scan(&reqState, &protocolVersion, &archived)
	if err != nil {
		return false, err
	}
	if !domain.SupportedRequestProtocol(protocolVersion) {
		return false, domain.Conflict("unsupported request protocol version")
	}
	if archived || reqState != "in_progress" {
		return false, nil
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, rv.RequestID)
	if err != nil {
		return false, err
	}
	baseMatches, err := reviewBaseMatchesWorkspaceOrChainTx(ctx, tx, rv.RequestID, ws, hasWS, rv.BaseRevision)
	if err != nil || !baseMatches {
		return false, err
	}
	cards, _, ready, err := loadReadyCandidateCardsTx(ctx, tx, rv.RequestID, protocolVersion)
	if err != nil {
		return false, err
	}
	if !ready || !slices.Equal(cards, rv.Cards) {
		return false, nil
	}
	var unresolved bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='')", rv.RequestID).Scan(&unresolved); err != nil {
		return false, err
	}
	if unresolved {
		return false, nil
	}
	return true, nil
}

func isDirectRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return false, err
	}
	return req.IsDirectMode(), nil
}

func directPrimaryCardIDTx(ctx context.Context, tx *sql.Tx, requestID string) string {
	var cardID string
	_ = tx.QueryRowContext(ctx, "SELECT id FROM request_cards WHERE request_id=? ORDER BY rowid ASC LIMIT 1", requestID).Scan(&cardID)
	return cardID
}

func rewriteStopReasonForRoundLimit(reason string, maxRounds int, defaultReason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return defaultReason
	}
	if idx := strings.Index(reason, "next: "); idx >= 0 {
		prefix := reason[:idx]
		rest := reason[idx+len("next: "):]
		end := strings.IndexAny(rest, ");")
		if end >= 0 {
			reason = prefix + "next: review_round_limit_reached" + rest[end:]
		} else {
			reason = prefix + "next: review_round_limit_reached"
		}
	}
	if strings.Contains(reason, "review round limit") {
		return reason
	}
	return fmt.Sprintf("review round limit (%d) reached: %s", maxRounds, reason)
}

func applyDegradedReviewOutcome(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, rv *domain.RequestReview, diag *domain.RequestReviewDiagnostic, directMode bool, effectiveRound, maxRounds int, now string) error {
	if effectiveRound >= maxRounds {
		if diag != nil {
			diag.NextStep = "review_round_limit_reached"
		}
		rv.StopReason = rewriteStopReasonForRoundLimit(
			rv.StopReason,
			maxRounds,
			fmt.Sprintf("review round limit (%d) reached after incomplete report", maxRounds),
		)
		return stopReviewRound(ctx, tx, clients, rv, now, fmt.Sprintf("Request review round %d (%s) stopped: %s.", rv.Round, rv.ID, rv.StopReason), domain.RequestReviewDegraded)
	}
	degraded := "unknown"
	if rv.Sources != nil && len(rv.Sources.Degraded) > 0 {
		degraded = strings.Join(rv.Sources.Degraded, ", ")
	}
	detail := fmt.Sprintf("degraded sources: %s", degraded)
	if rv.StopReason != "" {
		detail = rv.StopReason
	}
	if directMode {
		return stopReviewRound(ctx, tx, clients, rv, now, fmt.Sprintf("Request review round %d (%s) returned an incomplete report (%s). Close remains blocked.", rv.Round, rv.ID, detail), domain.RequestReviewDegraded)
	}
	if err := postReviewOwnerNotice(ctx, tx, rv.RequestID, now, fmt.Sprintf("Request review round %d (%s) returned an incomplete report (%s). Close remains blocked; coordinator has been woken and may request a single explicit --retry-of retry.", rv.Round, rv.ID, detail)); err != nil {
		return err
	}
	if err := setCoordinatorReviewAssignment(ctx, tx, rv.RequestID, false); err != nil {
		return err
	}
	return insertReviewBlockedEventTx(ctx, tx, clients, rv.RequestID, "", now, rv.ID, domain.RequestReviewDegraded, "")
}

func applyErrorReviewOutcome(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, rv *domain.RequestReview, diag *domain.RequestReviewDiagnostic, effectiveRound, maxRounds int, now string) error {
	if rv.StopReason == "" {
		rv.StopReason = "revmux review failed"
	}
	if effectiveRound >= maxRounds {
		if diag != nil {
			diag.NextStep = "review_round_limit_reached"
		}
		rv.StopReason = rewriteStopReasonForRoundLimit(
			rv.StopReason,
			maxRounds,
			fmt.Sprintf("revmux review failed (review round limit (%d) reached)", maxRounds),
		)
	}
	state := domain.RequestReviewError
	if rv.State == domain.RequestReviewInterrupted {
		state = domain.RequestReviewInterrupted
	}
	return stopReviewRound(ctx, tx, clients, rv, now, fmt.Sprintf("Request review round %d (%s) blocked: %s. After checking, send coordinator an owner message with instructions to resume.", rv.Round, rv.ID, rv.StopReason), state)
}

func applyReviewOutcomeEffects(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, rv *domain.RequestReview, maxRounds int, now string) error {
	directMode, err := isDirectRequestTx(ctx, tx, rv.RequestID)
	if err != nil {
		return err
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(ctx, tx, rv.RequestID)
	if err != nil {
		return err
	}
	effectiveRound := rv.Round + candRounds
	diag := ensureReviewDiagnostic(rv, maxRounds)
	switch rv.State {
	case domain.RequestReviewPassed:
		if directMode {
			return nil
		}
		return setCoordinatorReviewAssignment(ctx, tx, rv.RequestID, false)
	case domain.RequestReviewFailed:
		if effectiveRound >= maxRounds {
			if diag != nil {
				diag.NextStep = "review_round_limit_reached"
			}
			rv.StopReason = fmt.Sprintf("review round limit (%d) reached with %d gating finding(s)", maxRounds, rv.GatingCount)
			return stopReviewRound(ctx, tx, clients, rv, now, fmt.Sprintf("Request review round %d (%s) stopped: %s.", rv.Round, rv.ID, rv.StopReason), domain.RequestReviewFailed)
		}
		if directMode {
			return nil
		}
		return setCoordinatorReviewAssignment(ctx, tx, rv.RequestID, false)
	case domain.RequestReviewDegraded:
		return applyDegradedReviewOutcome(ctx, tx, clients, rv, diag, directMode, effectiveRound, maxRounds, now)
	default:
		return applyErrorReviewOutcome(ctx, tx, clients, rv, diag, effectiveRound, maxRounds, now)
	}
}

func reviewBlockParticipantAndDirectTx(ctx context.Context, tx *sql.Tx, requestID string) (string, bool, error) {
	directMode, err := isDirectRequestTx(ctx, tx, requestID)
	if err != nil || !directMode {
		return domain.Coordinator, false, err
	}
	if cid := directPrimaryCardIDTx(ctx, tx, requestID); cid != "" {
		return cid, true, nil
	}
	return "", true, nil
}

func stopReviewRound(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, rv *domain.RequestReview, now, notice string, eventState domain.RequestReviewState) error {
	participant, directMode, err := reviewBlockParticipantAndDirectTx(ctx, tx, rv.RequestID)
	if err != nil {
		return err
	}
	if err := setCoordinatorReviewAssignment(ctx, tx, rv.RequestID, true); err != nil {
		return err
	}
	if directMode {
		notice = fmt.Sprintf("Direct-mode review round %d (%s) blocked: %s. Inspect the request before resuming.", rv.Round, rv.ID, rv.StopReason)
	}
	if err := postReviewOwnerNotice(ctx, tx, rv.RequestID, now, notice); err != nil {
		return err
	}
	return insertReviewBlockedEventTx(ctx, tx, clients, rv.RequestID, "", now, rv.ID, eventState, participant)
}

func normalizeReviewFindings(in []domain.RequestReviewFinding) []domain.RequestReviewFinding {
	out := make([]domain.RequestReviewFinding, len(in))
	for i, f := range in {
		if f.Sources == nil {
			f.Sources = []string{}
		}
		if f.Lenses == nil {
			f.Lenses = []string{}
		}
		out[i] = f
	}
	return out
}

func normalizeReviewSources(in *domain.RequestReviewSources) *domain.RequestReviewSources {
	if in == nil {
		return nil
	}
	out := *in
	if out.Degraded == nil {
		out.Degraded = []string{}
	}
	return &out
}

func reconcilePassedReviewStateChangeTx(ctx context.Context, tx *sql.Tx, rv domain.RequestReview, finish *ReviewFinish, effectiveMax int) error {
	if finish.State != domain.RequestReviewPassed {
		return nil
	}
	valid, err := verifyPassedReviewStillValid(ctx, tx, rv, *finish)
	if err != nil || valid {
		return err
	}
	finish.State = domain.RequestReviewError
	finish.GatePassed = false
	finish.StopReason = "request state changed during review"
	finish.Diagnostic = &domain.RequestReviewDiagnostic{
		Category:      domain.RequestReviewDiagnosticExecutionError,
		Stage:         "runtime",
		ReasonCode:    "state_changed",
		AppliedLimits: &domain.RequestReviewAppliedLimits{MaxRounds: effectiveMax},
		NextStep:      "retry_review",
	}
	return nil
}

// FinishReview atomically commits the outcome of a running review and schedules
// coordinator wakeup or owner-facing block notices in the same transaction.
func (s *Store) FinishReview(ctx context.Context, claimed *ClaimedReview, finish ReviewFinish, maxRounds int) (domain.RequestReview, error) {
	if claimed == nil || claimed.Claim == "" {
		return domain.RequestReview{}, ErrReviewClaimMismatch
	}
	maxRounds = normalizeReviewMaxRounds(maxRounds)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.RequestReview{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var raw []byte
	var claim, state string
	err = tx.QueryRowContext(ctx, "SELECT record, claim, state FROM request_reviews WHERE id=?", claimed.Review.ID).Scan(&raw, &claim, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestReview{}, ErrReviewClaimMismatch
	}
	if err != nil {
		return domain.RequestReview{}, err
	}
	if claim != claimed.Claim || state != string(domain.RequestReviewRunning) {
		return domain.RequestReview{}, ErrReviewClaimMismatch
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(raw, &rv); err != nil {
		return domain.RequestReview{}, err
	}
	var protocolVersion string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(record,'$.protocol_version'),'') FROM work_requests WHERE id=?", rv.RequestID).Scan(&protocolVersion); err != nil {
		return domain.RequestReview{}, err
	}
	if !domain.SupportedRequestProtocol(protocolVersion) {
		return domain.RequestReview{}, domain.Conflict("unsupported request protocol version")
	}
	effectiveMax, err := effectiveReviewMaxRoundsTx(ctx, tx, rv.RequestID, maxRounds)
	if err != nil {
		return domain.RequestReview{}, err
	}
	if err := reconcilePassedReviewStateChangeTx(ctx, tx, rv, &finish, effectiveMax); err != nil {
		return domain.RequestReview{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	findings := normalizeReviewFindings(finish.Findings)
	sources := normalizeReviewSources(finish.Sources)
	rv.State = finish.State
	rv.ExitCode = finish.ExitCode
	rv.GatePassed = finish.GatePassed
	rv.GatingCount = finish.GatingCount
	rv.Sources = sources
	rv.Findings = findings
	rv.OpenQuestions = finish.OpenQuestions
	rv.FindingsTruncated = finish.FindingsTruncated
	rv.Diagnostic = cloneReviewDiagnostic(finish.Diagnostic)
	rv.StopReason = finish.StopReason
	rv.FinishedAt = now

	if err := applyReviewOutcomeEffects(ctx, tx, s.CallbackClients(), &rv, effectiveMax, now); err != nil {
		return domain.RequestReview{}, err
	}
	updated, err := json.Marshal(rv)
	if err != nil {
		return domain.RequestReview{}, err
	}
	res, err := tx.ExecContext(ctx, "UPDATE request_reviews SET state=?, claim='', record=? WHERE id=? AND claim=?", string(rv.State), string(updated), rv.ID, claimed.Claim)
	if err != nil {
		return domain.RequestReview{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return domain.RequestReview{}, err
	}
	if n != 1 {
		return domain.RequestReview{}, ErrReviewClaimMismatch
	}
	if err := insertRequestReviewMetricsTx(ctx, tx, rv, finish.Telemetry, now); err != nil {
		return domain.RequestReview{}, err
	}
	return rv, tx.Commit()
}

type reconciledReviewRow struct {
	review       domain.RequestReview
	projectID    string
	rowMaxRounds int
}

func resolveReconciledReviewMaxRoundsTx(ctx context.Context, tx *sql.Tx, requestID, projectID string, rowMaxRounds int, projectMaxRounds map[string]int) (int, error) {
	if projectMaxRounds != nil && projectMaxRounds[projectID] > 0 {
		return effectiveReviewMaxRoundsTx(ctx, tx, requestID, projectMaxRounds[projectID])
	}
	if rowMaxRounds > 0 {
		return min(rowMaxRounds, domain.MaxEffectiveReviewMaxRounds), nil
	}
	return effectiveReviewMaxRoundsTx(ctx, tx, requestID, DefaultReviewMaxRounds)
}

func applyStartupReconciledReviewDiagnostic(ctx context.Context, tx *sql.Tx, row reconciledReviewRow, projectMaxRounds map[string]int, diag domain.RequestReviewDiagnostic, baseStopReason string) (domain.RequestReview, bool, error) {
	rv := row.review
	maxRounds, err := resolveReconciledReviewMaxRoundsTx(ctx, tx, rv.RequestID, row.projectID, row.rowMaxRounds, projectMaxRounds)
	if err != nil {
		return rv, false, err
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(ctx, tx, rv.RequestID)
	if err != nil {
		return rv, false, err
	}
	effectiveRound := rv.Round + candRounds
	diag.AppliedLimits = &domain.RequestReviewAppliedLimits{MaxRounds: maxRounds}
	rv.StopReason = baseStopReason
	exhausted := effectiveRound >= maxRounds
	if exhausted {
		diag.NextStep = "review_round_limit_reached"
		rv.StopReason = rewriteStopReasonForRoundLimit(rv.StopReason, maxRounds, fmt.Sprintf("review round limit (%d) reached", maxRounds))
	}
	rv.Diagnostic = &diag
	return rv, exhausted, nil
}

// RecoverReviews reconciles any review rounds left running across a daemon crash
// or shutdown, marking them interrupted and blocking coordinator until owner
// inspection without blind automatic retries.
func (s *Store) RecoverReviews(ctx context.Context) error {
	return s.RecoverReviewsWithMaxRounds(ctx, nil)
}

func loadRunningRequestReviewsForRecoveryTx(ctx context.Context, tx *sql.Tx) ([]reconciledReviewRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT rv.record, r.project_id, rv.max_rounds
 FROM request_reviews rv
 JOIN work_requests r ON r.id = rv.request_id
 WHERE rv.state='running'
   AND `+requestSupportedProtocolSQL+`
 ORDER BY rv.rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var interrupted []reconciledReviewRow
	for rows.Next() {
		var raw []byte
		var projectID string
		var rowMaxRounds int
		if err := rows.Scan(&raw, &projectID, &rowMaxRounds); err != nil {
			return nil, err
		}
		var rv domain.RequestReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			return nil, err
		}
		interrupted = append(interrupted, reconciledReviewRow{review: rv, projectID: projectID, rowMaxRounds: rowMaxRounds})
	}
	return interrupted, rows.Err()
}

// RecoverReviewsWithMaxRounds reconciles running review rounds across a daemon
// restart using live configured per-project max_rounds when available (falling
// back to each review's persisted max_rounds or DefaultReviewMaxRounds).
func (s *Store) RecoverReviewsWithMaxRounds(ctx context.Context, projectMaxRounds map[string]int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return err
	}
	interrupted, err := loadRunningRequestReviewsForRecoveryTx(ctx, tx)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, row := range interrupted {
		rv, exhausted, err := applyStartupReconciledReviewDiagnostic(ctx, tx, row, projectMaxRounds, domain.RequestReviewDiagnostic{
			Category:   domain.RequestReviewDiagnosticInterrupted,
			Stage:      "runtime",
			ReasonCode: "daemon_restart",
			NextStep:   "inspect_and_retry",
		}, "review interrupted by daemon restart; outcome unknown")
		if err != nil {
			return err
		}
		rv.State = domain.RequestReviewInterrupted
		rv.GatePassed = false
		rv.FinishedAt = now
		rec, err := json.Marshal(rv)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE request_reviews SET state='interrupted', claim='', record=? WHERE id=?", string(rec), rv.ID); err != nil {
			return err
		}
		if err := setCoordinatorReviewAssignment(ctx, tx, rv.RequestID, true); err != nil {
			return err
		}
		blockParticipant, isDirect, err := reviewBlockParticipantAndDirectTx(ctx, tx, rv.RequestID)
		if err != nil {
			return err
		}
		notice := fmt.Sprintf("Request review round %d (%s) interrupted by daemon restart; outcome unknown. Inspect request and send coordinator an owner message before resuming.", rv.Round, rv.ID)
		if exhausted {
			notice = fmt.Sprintf("Request review round %d (%s) stopped: %s.", rv.Round, rv.ID, rv.StopReason)
		} else if isDirect {
			notice = fmt.Sprintf("Direct-mode review round %d (%s) interrupted by daemon restart; outcome unknown. Inspect the request before resuming.", rv.Round, rv.ID)
		}
		if err := postReviewOwnerNotice(ctx, tx, rv.RequestID, now, notice); err != nil {
			return err
		}
		if err := insertReviewBlockedEventTx(ctx, tx, s.CallbackClients(), rv.RequestID, "", now, rv.ID, domain.RequestReviewInterrupted, blockParticipant); err != nil {
			return err
		}
	}
	if err := recoverCardReviewsTx(ctx, tx, s.CallbackClients(), projectMaxRounds); err != nil {
		return err
	}
	return tx.Commit()
}

func loadUnservicedPendingReviews(ctx context.Context, tx *sql.Tx, servicedProjects map[string]bool) ([]reconciledReviewRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT rv.record, r.project_id, rv.max_rounds
 FROM request_reviews rv
 JOIN work_requests r ON r.id = rv.request_id
 WHERE rv.state = 'pending'
   AND `+requestSupportedProtocolSQL+`
 ORDER BY rv.rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var unserviced []reconciledReviewRow
	for rows.Next() {
		var raw []byte
		var projectID string
		var rowMaxRounds int
		if err := rows.Scan(&raw, &projectID, &rowMaxRounds); err != nil {
			return nil, err
		}
		if servicedProjects[projectID] {
			continue
		}
		var rv domain.RequestReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			return nil, err
		}
		unserviced = append(unserviced, reconciledReviewRow{review: rv, projectID: projectID, rowMaxRounds: rowMaxRounds})
	}
	return unserviced, rows.Err()
}

// ReconcileUnservicedReviews fails closed any saved pending revmux reviews
// whose projects have no configured trusted revmux worker on daemon startup.
func (s *Store) ReconcileUnservicedReviews(ctx context.Context, servicedProjects map[string]bool) error {
	return s.ReconcileUnservicedReviewsWithMaxRounds(ctx, servicedProjects, nil)
}

// ReconcileUnservicedReviewsWithMaxRounds reconciles unserviced pending revmux
// reviews on daemon startup while honoring each project's or review's round limit.
func (s *Store) ReconcileUnservicedReviewsWithMaxRounds(ctx context.Context, servicedProjects map[string]bool, projectMaxRounds map[string]int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return err
	}
	unserviced, err := loadUnservicedPendingReviews(ctx, tx, servicedProjects)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, row := range unserviced {
		rv, exhausted, err := applyStartupReconciledReviewDiagnostic(ctx, tx, row, projectMaxRounds, domain.RequestReviewDiagnostic{
			Category:   domain.RequestReviewDiagnosticPreflightFailed,
			Stage:      "preflight",
			ReasonCode: "worker_unconfigured",
			NextStep:   "fix_config_and_retry",
		}, "trusted revmux review worker is not configured for project on daemon startup")
		if err != nil {
			return err
		}
		rv.State = domain.RequestReviewError
		rv.GatePassed = false
		rv.FinishedAt = now
		rec, err := json.Marshal(rv)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE request_reviews SET state='error', claim='', record=? WHERE id=? AND state='pending'", string(rec), rv.ID); err != nil {
			return err
		}
		if err := insertRequestReviewMetricsTx(ctx, tx, rv, nil, now); err != nil {
			return err
		}
		if err := setCoordinatorReviewAssignment(ctx, tx, rv.RequestID, true); err != nil {
			return err
		}
		blockParticipant, isDirect, err := reviewBlockParticipantAndDirectTx(ctx, tx, rv.RequestID)
		if err != nil {
			return err
		}
		notice := fmt.Sprintf("Request review round %d (%s) stopped on daemon startup: trusted revmux review worker is not configured for project. Configure revmux for this project and send coordinator an owner message before resuming.", rv.Round, rv.ID)
		if exhausted {
			notice = fmt.Sprintf("Request review round %d (%s) stopped on daemon startup: %s.", rv.Round, rv.ID, rv.StopReason)
		} else if isDirect {
			notice = fmt.Sprintf("Direct-mode review round %d (%s) stopped on daemon startup: trusted revmux review worker is not configured for project. Configure revmux for this project before resuming.", rv.Round, rv.ID)
		}
		if err := postReviewOwnerNotice(ctx, tx, rv.RequestID, now, notice); err != nil {
			return err
		}
		if err := insertReviewBlockedEventTx(ctx, tx, s.CallbackClients(), rv.RequestID, "", now, rv.ID, domain.RequestReviewError, blockParticipant); err != nil {
			return err
		}
	}
	if err := reconcileUnservicedCardReviewsTx(ctx, tx, s.CallbackClients(), servicedProjects, projectMaxRounds); err != nil {
		return err
	}
	return tx.Commit()
}
