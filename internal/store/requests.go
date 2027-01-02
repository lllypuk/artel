package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func migrateRequests(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 7 {
		if _, err := tx.ExecContext(ctx, requestsSchema); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT id,project_id,record FROM work_requests LIMIT 0",
		"SELECT request_id,id,record FROM request_cards LIMIT 0",
		"SELECT request_id,card_id,record FROM request_transitions LIMIT 0",
		"SELECT request_id,id,record FROM request_channel LIMIT 0",
		"SELECT request_id,id,record FROM request_decisions LIMIT 0",
	}, "invalid request schema")
}

func migrateRequestTransitionDependsOn(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 25 {
		ok, err := hasColumn(ctx, tx, "request_transitions", "previous_depends_on")
		if err != nil {
			return err
		}
		if !ok {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE request_transitions ADD COLUMN previous_depends_on TEXT CHECK(previous_depends_on IS NULL OR json_valid(previous_depends_on))"); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=25;"); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,card_id,record,previous_depends_on FROM request_transitions LIMIT 0",
	}, "invalid request transition schema")
}

type RequestInput struct {
	CardVersions           []string                     `json:"card_versions,omitempty"`
	ProjectID              string                       `json:"project_id,omitempty"`
	ProtocolVersion        string                       `json:"protocol_version,omitempty"`
	ReviewPolicy           string                       `json:"review_policy,omitempty"`
	Goal                   string                       `json:"goal,omitempty"`
	Title                  string                       `json:"title,omitempty"`
	Spec                   *domain.TaskSpec             `json:"spec,omitempty"`
	DependsOn              []string                     `json:"depends_on,omitempty"`
	Consultation           bool                         `json:"consultation,omitempty"`
	State                  string                       `json:"state,omitempty"`
	ReviewAction           string                       `json:"review_action,omitempty"`
	ExpectedVersion        int64                        `json:"expected_version,omitempty"`
	Revision               string                       `json:"revision,omitempty"`
	Verification           string                       `json:"verification,omitempty"`
	Summary                string                       `json:"summary,omitempty"`
	Evidence               string                       `json:"evidence,omitempty"`
	ArtifactContent        string                       `json:"artifact_content,omitempty"`
	ArtifactMediaType      string                       `json:"artifact_media_type,omitempty"`
	RetryOf                string                       `json:"retry_of,omitempty"`
	ReviewScope            string                       `json:"review_scope,omitempty"`
	ExpectedBlockEventID   string                       `json:"expected_block_event_id,omitempty"`
	ExpectedReviewID       string                       `json:"expected_review_id,omitempty"`
	ExpectedPauseID        string                       `json:"expected_pause_id,omitempty"`
	ExpectedStopID         string                       `json:"expected_stop_id,omitempty"`
	ExpectedResultVersion  int64                        `json:"expected_result_version,omitempty"`
	Strategy               string                       `json:"strategy,omitempty"`
	CauseLink              *domain.CardReworkCauseLink  `json:"cause_link,omitempty"`
	Mode                   string                       `json:"mode,omitempty"`
	DecisionID             string                       `json:"decision_id,omitempty"`
	ReviewID               string                       `json:"review_id,omitempty"`
	Reason                 string                       `json:"reason,omitempty"`
	Recipient              string                       `json:"recipient,omitempty"`
	Text                   string                       `json:"text,omitempty"`
	Question               string                       `json:"question,omitempty"`
	Options                []string                     `json:"options,omitempty"`
	Recommendation         string                       `json:"recommendation,omitempty"`
	Scope                  string                       `json:"scope,omitempty"`
	Choice                 string                       `json:"choice,omitempty"`
	DeliveryGoalID         string                       `json:"delivery_goal_id,omitempty"`
	DeliveryLimit          *domain.RequestDeliveryLimit `json:"delivery_limit,omitempty"`
	FlowTargetBranch       string                       `json:"flow_target_branch,omitempty"`
	FlowTimezone           string                       `json:"flow_timezone,omitempty"`
	FlowPreviousRequest    string                       `json:"flow_previous_request,omitempty"`
	ResponderKind          string                       `json:"responder_kind,omitempty"`
	RequirePlanApproval    bool                         `json:"require_plan_approval,omitempty"`
	ExecutionMode          string                       `json:"execution_mode,omitempty"`
	ExpectedHead           string                       `json:"expected_head,omitempty"`
	ExpectedProjectVersion int64                        `json:"expected_project_version,omitempty"`
	ExpectedBindingVersion int64                        `json:"expected_binding_version,omitempty"`
	ResearchUnavailable    bool                         `json:"-"`
	AcceptanceChecks       []domain.AcceptanceCheckSpec `json:"acceptance_checks,omitempty"`
	CriteriaVersion        int64                        `json:"criteria_version,omitempty"`
	Notes                  []string                     `json:"notes,omitempty"`
}

// RequestTarget selects an operation and its authenticated logical actor. The
// developer's address is its immutable card ID, scoped to this request. When
// Claim is non-empty, authorization requires that claim to be currently active
// in phase='running' (strictly after StartACPPrompt) inside the same SQLite
// transaction. Claim is excluded from JSON serialization so stored idempotency
// receipt hashes remain byte-identical with pre-claim receipts.
type RequestTarget struct {
	Action, Actor, RequestID, CardID, DecisionID, ReviewID string
	CheckID                                                string `json:"CheckID,omitempty"`
	Claim                                                  string `json:"-"`
}

type requestTx struct {
	ctx context.Context
	tx  *sql.Tx
	RequestTarget
	request         domain.Request
	now             string
	callbackClients *domain.CallbackClientRegistry
	skipFlow        bool // test-only hook for pre-v37 migration fixtures
}

func (s *Store) RequestInstance(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, "SELECT instance_id FROM metadata WHERE id=1").Scan(&id)
	return id, err
}

func requestRecord[T any](row *sql.Row) (T, error) {
	var out T
	var record []byte
	err := row.Scan(&record)
	if errors.Is(err, sql.ErrNoRows) {
		return out, &domain.Error{Code: "not_found", Message: "request resource not found"}
	}
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(record, &out)
	return out, err
}

func (t *requestTx) card(id string) (domain.RequestCard, error) {
	c, err := requestRecord[domain.RequestCard](t.tx.QueryRowContext(t.ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", t.RequestID, id))
	if err != nil {
		return domain.RequestCard{}, err
	}
	shortID, err := lookupCardNumberTx(t.ctx, t.tx, c.ID)
	if err != nil {
		return domain.RequestCard{}, err
	}
	c.ShortID = shortID
	return c, nil
}

func requestDenied() error {
	return &domain.Error{Code: "forbidden", Message: "operation outside assignment"}
}

func (t *requestTx) participant(actor string) error {
	if actor == domain.RequestOwner || actor == domain.Coordinator {
		return nil
	}
	if !observerUUID(actor) {
		return requestDenied()
	}
	var found bool
	err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_cards WHERE request_id=? AND id=?)", t.RequestID, actor).Scan(&found)
	if err == nil && !found {
		return requestDenied()
	}
	return err
}

func (t *requestTx) authorizeClaim() error {
	if t.Claim == "" {
		return nil
	}
	var active bool
	err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND claim=? AND phase='running')", t.RequestID, t.Actor, t.Claim).Scan(&active)
	if err != nil {
		return err
	}
	if !active {
		return &domain.Error{Code: "unauthorized", Message: "valid request credential required"}
	}
	return nil
}

func (t *requestTx) authorize() error {
	if err := t.authorizeClaim(); err != nil {
		return err
	}
	if t.Action == "create" || t.Action == "list" {
		if t.Actor != domain.RequestOwner {
			return requestDenied()
		}
		return nil
	}
	if err := t.participant(t.Actor); err != nil {
		return err
	}
	var err error
	t.request, err = requestRecord[domain.Request](t.tx.QueryRowContext(t.ctx, "SELECT record FROM work_requests WHERE id=?", t.RequestID))
	if err != nil {
		return err
	}
	return t.authorizeAction()
}

func (t *requestTx) authorizeDirectAction() error {
	switch t.Action {
	case "start", "close", "add-card", "approve-card":
		return requestDenied()
	case "request-review", "review-continue", "review-budget", "run-checks", "answer", "credential", "waive-check", "reviews", "review":
		return requireActorEqual(t.Actor, domain.RequestOwner)
	case "ask":
		if t.Actor == domain.Coordinator || t.Actor == domain.RequestOwner {
			return requestDenied()
		}
	case "move":
		if t.Actor != t.CardID && t.Actor != domain.RequestOwner {
			return requestDenied()
		}
	case "card", "transitions", "card-results":
		if t.Actor != domain.RequestOwner && t.Actor != domain.Coordinator && t.Actor != t.CardID {
			return requestDenied()
		}
	case "submit-candidate":
		if t.Actor != t.CardID || t.Actor == domain.RequestOwner || t.Actor == domain.Coordinator {
			return requestDenied()
		}
	}
	return nil
}

func requireActorEqual(actor, want string) error {
	if actor != want {
		return requestDenied()
	}
	return nil
}

func (t *requestTx) authorizeAction() error {
	if t.request.IsDirectMode() {
		return t.authorizeDirectAction()
	}
	switch t.Action {
	case "start", "close", "request-review", "card-request-review", "add-card", "approve-card", "ask":
		if t.Actor != domain.Coordinator {
			return requestDenied()
		}
	case "run-checks", "card-run-checks":
		if t.Actor != domain.RequestOwner && t.Actor != domain.Coordinator {
			return requestDenied()
		}
	case "answer", "credential", "waive-check", "review-continue", "card-review-continue", "card-review-pause", "card-review-pause-clear", "card-review-repeat-clear":
		if t.Actor != domain.RequestOwner {
			return requestDenied()
		}
	case "move":
		if t.Actor != domain.Coordinator && t.Actor != t.CardID {
			return requestDenied()
		}
	case "card-results":
		return t.authorizeCardResultsRead()
	case "card", "transitions", "card-reviews", "card-review", "card-review-budget", "card-checks":
		if t.Actor != domain.RequestOwner && t.Actor != domain.Coordinator && t.Actor != t.CardID {
			return requestDenied()
		}
	case "reviews", "review", "review-budget":
		if t.Actor != domain.RequestOwner && t.Actor != domain.Coordinator {
			return requestDenied()
		}
	}
	return nil
}

func (t *requestTx) authorizeCardResultsRead() error {
	if t.Actor == domain.RequestOwner || t.Actor == domain.Coordinator || t.Actor == t.CardID {
		return nil
	}
	depAllowed, err := t.actorCardDependsOn(t.CardID)
	if err != nil {
		return err
	}
	if !depAllowed {
		return requestDenied()
	}
	return nil
}

func hasColumn(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	var query string
	switch table {
	case "projects":
		query = "SELECT count(*) FROM pragma_table_info('projects') WHERE name=?"
	case "work_requests":
		query = "SELECT count(*) FROM pragma_table_info('work_requests') WHERE name=?"
	case "request_cards":
		query = "SELECT count(*) FROM pragma_table_info('request_cards') WHERE name=?"
	case "request_reviews":
		query = "SELECT count(*) FROM pragma_table_info('request_reviews') WHERE name=?"
	case "request_transitions":
		query = "SELECT count(*) FROM pragma_table_info('request_transitions') WHERE name=?"
	case "request_channel":
		query = "SELECT count(*) FROM pragma_table_info('request_channel') WHERE name=?"
	case "acp_assignments":
		query = "SELECT count(*) FROM pragma_table_info('acp_assignments') WHERE name=?"
	case "acp_turns":
		query = "SELECT count(*) FROM pragma_table_info('acp_turns') WHERE name=?"
	case "delivery_groups":
		query = "SELECT count(*) FROM pragma_table_info('delivery_groups') WHERE name=?"
	case "delivery_group_members":
		query = "SELECT count(*) FROM pragma_table_info('delivery_group_members') WHERE name=?"
	case "request_workspaces":
		query = "SELECT count(*) FROM pragma_table_info('request_workspaces') WHERE name=?"
	case "request_numbers":
		query = "SELECT count(*) FROM pragma_table_info('request_numbers') WHERE name=?"
	case "card_review_repeat_stops":
		query = "SELECT count(*) FROM pragma_table_info('card_review_repeat_stops') WHERE name=?"
	default:
		return false, errors.New("unknown table")
	}
	var count int
	err := tx.QueryRowContext(ctx, query, column).Scan(&count)
	return count > 0, err
}

func (t *requestTx) write(query string, value any, args ...any) error {
	// short_id and delivery_stage are read-only projections and must never be
	// duplicated into work_requests.record or request_cards.record JSON.
	switch v := value.(type) {
	case domain.Request:
		v.ShortID = 0
		v.DeliveryStage = ""
		v.TaskProgress = nil
		value = v
	case *domain.Request:
		if v != nil {
			cp := *v
			cp.ShortID = 0
			cp.DeliveryStage = ""
			cp.TaskProgress = nil
			value = cp
		}
	case domain.RequestCard:
		v.ShortID = 0
		v.Workspace = nil
		v.ResultState = nil
		v.ReviewBudget = nil
		v.DependenciesReady = nil
		v.UnsatisfiedDependencies = nil
		value = v
	case *domain.RequestCard:
		if v != nil {
			cp := *v
			cp.ShortID = 0
			cp.Workspace = nil
			cp.ResultState = nil
			cp.ReviewBudget = nil
			cp.DependenciesReady = nil
			cp.UnsatisfiedDependencies = nil
			value = cp
		}
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, query, append([]any{string(data)}, args...)...)
	return err
}

// RequestMutationPlan describes pre-Git validation results for a request mutation.
type RequestMutationPlan struct {
	Replay             *Result
	NeedsWorkspaceOp   bool
	Action             string
	ProjectID          string
	ProjectRoot        string
	CardID             string
	HasACPBinding      bool
	BoundRepoCommonDir string
	Workspace          RequestWorkspace

	RequireTip         bool
	VerifyCandidateTip bool
	EffectiveRevision  string
	DepRevisions       []string
	CloseCards         []domain.VerifiedCard
}

// RequestCommitGuard rechecks the persisted workspace and close-card snapshots
// inside the SQLite write transaction. Live Git validation precedes that
// transaction.
type RequestCommitGuard struct {
	RequireReadyWorkspace        bool
	ExpectedWorkspace            *RequestWorkspace
	ExpectedMoveRevision         string
	RequireVerifiedDeps          bool
	ExpectedDepRevisions         []string
	ExpectedCloseCards           []domain.VerifiedCard
	VerifiedCandidateHead        string
	VerifiedCandidateHeadInvalid bool
	ExpectedAcceptedCards        []domain.VerifiedCard
	ReviewPolicy                 *ReviewPolicy
	AcceptancePolicy             *AcceptanceCheckPolicy
	VerifiedFollowUpParent       *VerifiedFollowUpParent
	VerifiedCreateBase           *VerifiedCreateBase
	ExpectedUnpinnedRoot         string
	ProjectDirectOnly            bool
	ProjectHasACPDeveloper       *bool
}

func requestMutation(target RequestTarget, key string, in RequestInput) Mutation {
	hashIn := in
	if target.Action == "create" {
		// Policy version pins guard fresh creates against concurrent binding/project
		// updates without altering the semantic request payload or breaking replay
		// when a caller retries with omitted or refreshed version preconditions.
		hashIn.ExpectedProjectVersion = 0
		hashIn.ExpectedBindingVersion = 0
	}
	var hash string
	if target.Action == "approve-card" && hashIn.DependsOn != nil && len(hashIn.DependsOn) == 0 {
		hash = observerHash(struct {
			Target         RequestTarget
			Input          RequestInput
			ClearDependsOn bool
		}{target, hashIn, true})
	} else {
		hash = observerHash(struct {
			Target RequestTarget
			Input  RequestInput
		}{target, hashIn})
	}
	return Mutation{
		Key:    key,
		Method: "ACP",
		Path:   target.Action,
		Hash:   hash,
	}
}

// PrepareRequestMutationWithPolicy validates authorization, idempotency, and
// state preconditions with an explicit project review policy override.
func (s *Store) PrepareRequestMutationWithPolicy(ctx context.Context, target RequestTarget, key string, in RequestInput, policy *ReviewPolicy) (RequestMutationPlan, error) {
	return s.PrepareRequestMutationWithPolicies(ctx, target, key, in, policy, nil)
}

// PrepareRequestMutationWithPolicies validates authorization, idempotency, and
// state preconditions with explicit project review and acceptance-check
// runtime policies.
func (s *Store) PrepareRequestMutationWithPolicies(
	ctx context.Context,
	target RequestTarget,
	key string,
	in RequestInput,
	policy *ReviewPolicy,
	checksPolicy *AcceptanceCheckPolicy,
) (RequestMutationPlan, error) {
	if !observerUUID(key) {
		return RequestMutationPlan{}, domain.Invalid("canonical idempotency UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RequestMutationPlan{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: time.Now().UTC().Format(time.RFC3339Nano)}
	if err = t.authorize(); err != nil {
		return RequestMutationPlan{}, err
	}
	m := requestMutation(target, key, in)
	result, found, err := resultReplay(ctx, tx, m, false)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if found {
		return RequestMutationPlan{Replay: &result}, nil
	}
	if target.Action == "create" {
		return t.planCreateAction(in)
	}
	if err = t.requireSupportedProtocol(); err != nil {
		return RequestMutationPlan{}, err
	}
	if !actionNeedsWorkspacePlan(target.Action) {
		return RequestMutationPlan{}, nil
	}
	if err = t.writableProject(t.request.ProjectID); err != nil {
		return RequestMutationPlan{}, err
	}
	if target.Action != "follow-up" && domain.IsRequestClosed(t.request.State) {
		return RequestMutationPlan{}, domain.Conflict("request is closed")
	}
	var projectRoot string
	err = tx.QueryRowContext(ctx, `SELECT coalesce(q.workspace, p.root_path)
 FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE r.id=?`, t.RequestID).Scan(&projectRoot)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, t.RequestID)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	return t.planWorkspaceAction(in, projectRoot, ws, hasWS, policy, checksPolicy)
}

func (t *requestTx) planWorkspaceAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool, policy *ReviewPolicy, checksPolicy *AcceptanceCheckPolicy) (RequestMutationPlan, error) {
	switch t.Action {
	case "follow-up":
		if t.Actor != domain.RequestOwner {
			return RequestMutationPlan{}, requestDenied()
		}
		if t.request.State != "done" || t.request.Result == nil || !validRevision(t.request.Result.Revision) {
			return RequestMutationPlan{}, domain.Conflict("follow-up requires a completed parent request with a verified result revision")
		}
		if !hasWS || (ws.State != RequestWorkspaceReady && ws.State != RequestWorkspaceCleaned) {
			return RequestMutationPlan{}, domain.Conflict("parent request workspace provenance is unavailable")
		}
		return RequestMutationPlan{
			NeedsWorkspaceOp:  true,
			Action:            "follow-up",
			ProjectID:         t.request.ProjectID,
			ProjectRoot:       projectRoot,
			Workspace:         ws,
			EffectiveRevision: t.request.Result.Revision,
		}, nil
	case "start", "move", "close", "request-review", "review-continue", "review-pause", "review-pause-clear", "run-checks",
		"card-request-review", "card-review-continue", "card-run-checks":
		if t.request.PlanApprovalPending() {
			return RequestMutationPlan{}, domain.Conflict("request plan approval is required before implementation")
		}
		return t.planImplementationWorkspaceAction(in, projectRoot, ws, hasWS, policy, checksPolicy)
	default:
		return RequestMutationPlan{}, nil
	}
}

func actionNeedsWorkspacePlan(action string) bool {
	switch action {
	case "start", "move", "close", "request-review", "review-continue", "review-pause", "review-pause-clear", "run-checks", "follow-up",
		"card-request-review", "card-review-continue", "card-run-checks":
		return true
	default:
		return false
	}
}

func actionRequiresCleanCandidateCommit(action string) bool {
	switch action {
	case "move", "close", "request-review", "review-continue", "review-pause", "review-pause-clear", "run-checks":
		return true
	default:
		return false
	}
}

func (t *requestTx) checkOpenCandidateCommitForAction() error {
	if !actionRequiresCleanCandidateCommit(t.Action) {
		return nil
	}
	var open bool
	var err error
	if t.request.UsesTaskResult() && t.Action == "move" && t.CardID != "" {
		open, err = hasOpenCandidateCommitIntentForCardTx(t.ctx, t.tx, t.RequestID, t.CardID)
	} else {
		open, err = hasOpenCandidateCommitIntentTx(t.ctx, t.tx, t.RequestID)
	}
	if err != nil {
		return err
	}
	if open {
		return domain.Conflict("request has an open candidate commit submission pending finalization")
	}
	return nil
}

func (t *requestTx) planImplementationWorkspaceAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool, policy *ReviewPolicy, checksPolicy *AcceptanceCheckPolicy) (RequestMutationPlan, error) {
	if err := t.checkOpenCandidateCommitForAction(); err != nil {
		return RequestMutationPlan{}, err
	}
	switch t.Action {
	case "start":
		if t.request.State != "todo" {
			return RequestMutationPlan{}, domain.Conflict("request already started")
		}
		if waitingDep, err := hasUnmergedMergeTrainDependenciesTx(t.ctx, t.tx, t.RequestID); err != nil {
			return RequestMutationPlan{}, err
		} else if waitingDep {
			return RequestMutationPlan{}, domain.Conflict(legacyFrozenMergeTrainConflictMessage)
		}
		wsMode, err := projectWorkspaceModeTx(t.ctx, t.tx, t.request.ProjectID)
		if err != nil {
			return RequestMutationPlan{}, err
		}
		if wsMode == domain.ProjectWorkspaceModeNone {
			return RequestMutationPlan{}, nil
		}
		return RequestMutationPlan{
			NeedsWorkspaceOp: true,
			Action:           "start",
			ProjectID:        t.request.ProjectID,
			ProjectRoot:      projectRoot,
			Workspace:        ws,
		}, nil
	case "move":
		return t.planMoveAction(in, projectRoot, ws, hasWS, policy)
	case "close":
		return t.planCloseAction(in, projectRoot, ws, hasWS)
	case "request-review":
		return t.planRequestReviewAction(in, projectRoot, ws, hasWS, policy)
	case "review-continue":
		return t.planReviewContinueAction(in, projectRoot, ws, hasWS, policy)
	case "review-pause":
		return t.planReviewPauseAction(in, projectRoot, ws, hasWS, policy)
	case "review-pause-clear":
		return t.planReviewPauseClearAction(in, projectRoot, ws, hasWS)
	case "run-checks":
		return t.planRunChecksAction(in, projectRoot, ws, hasWS, checksPolicy)
	case "card-request-review":
		return t.planCardRequestReviewAction(in, projectRoot, policy)
	case "card-review-continue":
		return t.planCardReviewContinueAction(in, projectRoot, policy)
	case "card-run-checks":
		return t.planCardRunChecksAction(in, projectRoot, checksPolicy)
	default:
		return RequestMutationPlan{}, nil
	}
}

func (t *requestTx) planMoveAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool, policy *ReviewPolicy) (RequestMutationPlan, error) {
	if t.request.State != "in_progress" {
		return RequestMutationPlan{}, domain.Conflict("request must be in progress")
	}
	if err := t.checkMoveActiveReviewAndChecksTx(); err != nil {
		return RequestMutationPlan{}, err
	}
	c, err := t.card(t.CardID)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if err := t.validateMoveWithPolicy(c, in, policy); err != nil {
		return RequestMutationPlan{}, err
	}
	if t.request.UsesTaskResult() {
		return t.planTaskResultMoveAction(c, in, projectRoot)
	}
	if !moveNeedsWorkspaceVerification(t.request, in) {
		return RequestMutationPlan{}, nil
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return RequestMutationPlan{}, domain.Conflict("request workspace is not ready")
	}
	effective := in.Revision
	if effective == "" {
		effective = c.Revision
	}
	plan := RequestMutationPlan{
		NeedsWorkspaceOp: true,
		Action:           "move",
		ProjectID:        t.request.ProjectID,
		ProjectRoot:      projectRoot,
		Workspace:        ws,

		RequireTip:        moveRequiresTip(t.request, t.Actor, c.State, in),
		EffectiveRevision: effective,
	}
	if t.request.UsesReviewFlow() && in.ReviewAction == domain.CardReviewActionAccept {
		verifyTip, expectedCards, err := t.planAcceptCandidateTipVerificationTx(c)
		if err != nil {
			return RequestMutationPlan{}, err
		}
		plan.VerifyCandidateTip = verifyTip
		plan.CloseCards = expectedCards
	}
	return plan, nil
}

func (t *requestTx) planTaskResultMoveAction(c domain.RequestCard, in RequestInput, projectRoot string) (RequestMutationPlan, error) {
	if c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact {
		return RequestMutationPlan{}, nil
	}
	if in.ReviewAction == "" && c.State == "planned" && in.State == "development" {
		return RequestMutationPlan{
			NeedsWorkspaceOp: true,
			Action:           "prepare-card-workspace",
			ProjectID:        t.request.ProjectID,
			ProjectRoot:      projectRoot,
			CardID:           c.ID,
		}, nil
	}
	if !moveNeedsWorkspaceVerification(t.request, in) {
		return RequestMutationPlan{}, nil
	}
	cardWS, hasCardWS, err := loadCardWorkspace(t.ctx, t.tx, c.ID)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if !hasCardWS || cardWS.State != RequestWorkspaceReady {
		return RequestMutationPlan{}, domain.Conflict("card workspace is not ready")
	}
	effective := in.Revision
	if effective == "" {
		effective = c.Revision
	}
	depRevs, err := loadCardDepAcceptedGitRevsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp:  true,
		Action:            "move",
		ProjectID:         t.request.ProjectID,
		ProjectRoot:       projectRoot,
		CardID:            c.ID,
		Workspace:         cardWS,
		RequireTip:        moveRequiresTip(t.request, t.Actor, c.State, in),
		EffectiveRevision: effective,
		DepRevisions:      depRevs,
	}, nil
}

func (t *requestTx) planTaskResultCloseAction(in RequestInput) (RequestMutationPlan, error) {
	if !validResultText(in.Verification, 8192, true) || !validResultText(in.Summary, 8192, true) {
		return RequestMutationPlan{}, domain.Invalid("verification and summary required")
	}
	if err := t.requireReviewFlowCloseReady(); err != nil {
		return RequestMutationPlan{}, err
	}
	cards, err := t.verifiedCards(in)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if _, err := t.resolveTaskResultCloseRevision(in, cards); err != nil {
		return RequestMutationPlan{}, err
	}
	if unresolved, err := t.hasUnresolvedDecisions(); err != nil {
		return RequestMutationPlan{}, err
	} else if unresolved {
		return RequestMutationPlan{}, domain.Conflict("owner decisions must be answered")
	}
	return RequestMutationPlan{}, nil
}

func (t *requestTx) planCloseAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool) (RequestMutationPlan, error) {
	if t.request.State != "in_progress" {
		return RequestMutationPlan{}, domain.Conflict("request must be in progress")
	}
	if t.request.UsesTaskResult() {
		return t.planTaskResultCloseAction(in)
	}
	if !validRevision(in.Revision) || !validResultText(in.Verification, 8192, true) || !validResultText(in.Summary, 8192, true) {
		return RequestMutationPlan{}, domain.Invalid("exact revision, verification and summary required")
	}
	if err := t.requireReviewFlowCloseReady(); err != nil {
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
	if !hasWS || ws.State != RequestWorkspaceReady {
		return RequestMutationPlan{}, domain.Conflict("request workspace is not ready")
	}
	if err := t.validateCloseReview(ws, hasWS, in.Revision, cards); err != nil {
		return RequestMutationPlan{}, err
	}
	if _, _, err := t.validateCloseAcceptanceChecks(in.Revision); err != nil {
		return RequestMutationPlan{}, err
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp: true,
		Action:           "close",
		ProjectID:        t.request.ProjectID,
		ProjectRoot:      projectRoot,
		Workspace:        ws,

		CloseCards: cards,
	}, nil
}

func (t *requestTx) planRequestReviewAction(in RequestInput, projectRoot string, ws RequestWorkspace, hasWS bool, policy *ReviewPolicy) (RequestMutationPlan, error) {
	var p ReviewPolicy
	if policy != nil {
		p = *policy
	}
	rv, err := t.validateRequestReview(in, ws, hasWS, p)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp: true,
		Action:           "request-review",
		ProjectID:        t.request.ProjectID,
		ProjectRoot:      projectRoot,
		Workspace:        ws,

		CloseCards: rv.Cards,
	}, nil
}

func (s *Store) MutateRequest(ctx context.Context, target RequestTarget, key string, in RequestInput) (Result, error) {
	return s.mutateRequest(ctx, target, key, in, nil)
}

// MutateRequestVerified commits a request mutation after re-verifying any
// pre-verified workspace binding and card revision snapshot inside the same
// immediate SQLite transaction.
func (s *Store) MutateRequestVerified(ctx context.Context, target RequestTarget, key string, in RequestInput, guard *RequestCommitGuard) (Result, error) {
	return s.mutateRequest(ctx, target, key, in, guard)
}

func (s *Store) mutateRequest(ctx context.Context, target RequestTarget, key string, in RequestInput, guard *RequestCommitGuard) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: s.acpNow().UTC().Format(time.RFC3339Nano), callbackClients: s.CallbackClients()}
	if err = t.authorize(); err != nil {
		return Result{}, err
	}
	m := requestMutation(target, key, in)
	result, found, err := resultReplay(ctx, tx, m, false)
	if err != nil || found {
		return result, err
	}
	if err = t.checkWorkspaceGuard(guard); err != nil {
		return Result{}, err
	}
	value, err := t.mutateWithGuard(in, guard)
	if err != nil {
		return Result{}, err
	}
	if err := t.schedule(value, in); err != nil {
		return Result{}, err
	}
	result.Status = 200
	result.Body, err = json.Marshal(value)
	if err != nil {
		return Result{}, err
	}
	if err = resultReceiptWithClaim(ctx, tx, m, result, target); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

func workspacesMatchGuard(ws, exp RequestWorkspace) bool {
	return ws.CardID == exp.CardID && ws.RequestID == exp.RequestID && ws.ProjectRoot == exp.ProjectRoot &&
		ws.RepoCommonDir == exp.RepoCommonDir && ws.BaseRevision == exp.BaseRevision &&
		ws.Branch == exp.Branch && ws.WorktreePath == exp.WorktreePath &&
		ws.State == exp.State && ws.Identity == exp.Identity
}

func (t *requestTx) checkWorkspaceGuard(guard *RequestCommitGuard) error {
	if guard == nil || !guard.RequireReadyWorkspace {
		return nil
	}
	if guard.ExpectedWorkspace != nil && guard.ExpectedWorkspace.IsCardWorkspace() {
		ws, found, err := loadCardWorkspace(t.ctx, t.tx, guard.ExpectedWorkspace.CardID)
		if err != nil {
			return err
		}
		if !found || ws.State != RequestWorkspaceReady {
			return domain.Conflict("card workspace is not ready")
		}
		if !workspacesMatchGuard(ws, *guard.ExpectedWorkspace) {
			return domain.Conflict("card workspace state changed")
		}
		if guard.RequireVerifiedDeps {
			c, cErr := t.card(guard.ExpectedWorkspace.CardID)
			if cErr != nil {
				return cErr
			}
			liveDeps, dErr := loadCardDepAcceptedGitRevsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
			if dErr != nil {
				return dErr
			}
			if !slices.Equal(liveDeps, guard.ExpectedDepRevisions) {
				return domain.Conflict("card dependency revisions changed during verification")
			}
		}
		return nil
	}
	ws, found, err := loadRequestWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if !found || ws.State != RequestWorkspaceReady {
		return domain.Conflict("request workspace is not ready")
	}
	if guard.ExpectedWorkspace != nil && !workspacesMatchGuard(ws, *guard.ExpectedWorkspace) {
		return domain.Conflict("request workspace state changed")
	}
	return nil
}

func (t *requestTx) writableProject(id string) error {
	var archived bool
	err := t.tx.QueryRowContext(t.ctx, "SELECT archived FROM projects WHERE id=?", id).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err == nil && archived {
		return domain.Conflict("project is archived")
	}
	return err
}

func (t *requestTx) loadOptionalWorkspace() (*domain.RequestWorkspace, error) {
	exists, err := hasTable(t.ctx, t.tx, "request_workspaces")
	if err != nil || !exists {
		return nil, err
	}
	ws, found, err := loadRequestWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return nil, err
	}
	return domainRequestWorkspace(ws, found), nil
}

func (t *requestTx) mutate(in RequestInput) (any, error) {
	return t.mutateWithGuard(in, nil)
}

// Check project root consistency under the same write lock as queue insertion
// and the owner receipt.
func (t *requestTx) checkNewRequestRoot(projectID string) error {
	mismatch, err := bindingRootMismatchTx(t.ctx, t.tx, projectID)
	if err != nil {
		return err
	}
	if mismatch {
		return domain.Conflict("restore the registered project root to match the ACP binding before creating requests")
	}
	return nil
}

func (t *requestTx) planCreateAction(in RequestInput) (RequestMutationPlan, error) {
	if !observerUUID(in.ProjectID) || !validResultText(in.Goal, 16384, true) {
		return RequestMutationPlan{}, domain.Invalid("project and goal required")
	}
	if in.ExpectedHead != "" && !validRevision(in.ExpectedHead) {
		return RequestMutationPlan{}, domain.Invalid("expected_head must be a valid full Git revision")
	}
	if in.ExpectedProjectVersion < 0 || in.ExpectedBindingVersion < 0 {
		return RequestMutationPlan{}, domain.Invalid("expected version must be a positive integer")
	}
	if err := t.writableProject(in.ProjectID); err != nil {
		return RequestMutationPlan{}, err
	}
	if err := t.checkNewRequestRoot(in.ProjectID); err != nil {
		return RequestMutationPlan{}, err
	}
	var projectRoot string
	if err := t.tx.QueryRowContext(t.ctx, "SELECT root_path FROM projects WHERE id=?", in.ProjectID).Scan(&projectRoot); err != nil {
		return RequestMutationPlan{}, err
	}
	wsMode, err := projectWorkspaceModeTx(t.ctx, t.tx, in.ProjectID)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	if wsMode == domain.ProjectWorkspaceModeNone {
		if in.ExpectedHead != "" {
			return RequestMutationPlan{}, domain.Invalid("expected_head is not supported for non-git projects")
		}
		if in.FlowTargetBranch != "" {
			return RequestMutationPlan{}, domain.Invalid("flow_target_branch is not supported for non-git projects")
		}
		return RequestMutationPlan{
			NeedsWorkspaceOp: false,
			Action:           "create",
			ProjectID:        in.ProjectID,
			ProjectRoot:      projectRoot,
		}, nil
	}
	var boundCommonDir string
	hasBinding := false
	err = t.tx.QueryRowContext(t.ctx, "SELECT repo_common_dir FROM project_acp_bindings WHERE project_id=?", in.ProjectID).Scan(&boundCommonDir)
	if err == nil {
		hasBinding = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return RequestMutationPlan{}, err
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp:   true,
		Action:             "create",
		ProjectID:          in.ProjectID,
		ProjectRoot:        projectRoot,
		HasACPBinding:      hasBinding,
		BoundRepoCommonDir: boundCommonDir,
	}, nil
}

func (t *requestTx) validateCreateBaseGuard(in RequestInput, guard *RequestCommitGuard) (*VerifiedCreateBase, error) {
	var verifiedBase *VerifiedCreateBase
	if guard != nil && guard.VerifiedCreateBase != nil {
		verifiedBase = guard.VerifiedCreateBase
		if verifiedBase.ProjectID != in.ProjectID || !validRevision(verifiedBase.BaseRevision) || verifiedBase.RepoCommonDir == "" {
			return nil, domain.Conflict("verified create base does not match target project")
		}
		var currentRoot string
		if err := t.tx.QueryRowContext(t.ctx, "SELECT root_path FROM projects WHERE id=?", in.ProjectID).Scan(&currentRoot); err != nil {
			return nil, err
		}
		if currentRoot != verifiedBase.ProjectRoot {
			return nil, domain.Conflict("project root changed during request creation")
		}
		if err := t.verifyCreateBaseBindingRepo(in.ProjectID, verifiedBase.RepoCommonDir); err != nil {
			return nil, err
		}
	} else if guard != nil && guard.ExpectedUnpinnedRoot != "" {
		var currentRoot string
		if err := t.tx.QueryRowContext(t.ctx, "SELECT root_path FROM projects WHERE id=?", in.ProjectID).Scan(&currentRoot); err != nil {
			return nil, err
		}
		if currentRoot != guard.ExpectedUnpinnedRoot {
			return nil, domain.Conflict("project root changed during request creation")
		}
		var boundCommonDir string
		if err := t.tx.QueryRowContext(t.ctx, "SELECT repo_common_dir FROM project_acp_bindings WHERE project_id=?", in.ProjectID).Scan(&boundCommonDir); err == nil {
			return nil, domain.Conflict("ACP project binding changed during request creation")
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if in.ExpectedHead != "" && (verifiedBase == nil || verifiedBase.BaseRevision != in.ExpectedHead) {
		return nil, domain.Conflict("repository HEAD does not match expected_head")
	}
	if err := t.verifyCreatePolicyVersions(in); err != nil {
		return nil, err
	}
	return verifiedBase, nil
}

func (t *requestTx) verifyCreatePolicyVersions(in RequestInput) error {
	if in.ExpectedProjectVersion > 0 {
		proj, found, err := loadProjectTx(t.ctx, t.tx, in.ProjectID)
		if err != nil {
			return err
		}
		if !found || proj.Version != in.ExpectedProjectVersion {
			return domain.Conflict("project policy changed since inspection; re-check readiness and retry")
		}
	}
	if in.ExpectedBindingVersion > 0 {
		hasBindings, bErr := hasTable(t.ctx, t.tx, "project_acp_bindings")
		if bErr != nil {
			return bErr
		}
		if !hasBindings {
			return domain.Conflict("project ACP binding changed since inspection; re-check readiness and retry")
		}
		var curBindingVer int64
		err := t.tx.QueryRowContext(t.ctx, "SELECT version FROM project_acp_bindings WHERE project_id=?", in.ProjectID).Scan(&curBindingVer)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Conflict("project ACP binding changed since inspection; re-check readiness and retry")
		}
		if err != nil {
			return err
		}
		if curBindingVer != in.ExpectedBindingVersion {
			return domain.Conflict("project ACP binding changed since inspection; re-check readiness and retry")
		}
	}
	return nil
}

func (t *requestTx) verifyCreateBaseBindingRepo(projectID, repoCommonDir string) error {
	var boundCommonDir string
	err := t.tx.QueryRowContext(t.ctx, "SELECT repo_common_dir FROM project_acp_bindings WHERE project_id=?", projectID).Scan(&boundCommonDir)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if boundCommonDir != repoCommonDir {
		return domain.Conflict("repository identity changed relative to ACP project binding")
	}
	return nil
}

func (t *requestTx) validateCreateExecutionMode(projectID, mode string, guard *RequestCommitGuard) (string, error) {
	if !domain.ValidExecutionMode(mode) {
		return "", domain.Invalid("execution_mode must be coordinator or direct")
	}
	execMode := domain.NormalizeExecutionMode(mode)
	if execMode != domain.ExecutionModeCoordinator {
		return execMode, nil
	}
	if guard != nil && guard.ProjectDirectOnly {
		return "", domain.Conflict("project is configured for direct mode only (no coordinator profile); set execution_mode=direct")
	}
	hasBindings, bErr := hasTable(t.ctx, t.tx, "project_acp_bindings")
	if bErr != nil || !hasBindings {
		return execMode, bErr
	}
	var coordProf string
	err := t.tx.QueryRowContext(t.ctx, "SELECT coordinator_profile FROM project_acp_bindings WHERE project_id=?", projectID).Scan(&coordProf)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil && strings.TrimSpace(coordProf) == "" {
		return "", domain.Conflict("project is bound for direct mode only (no coordinator profile); set execution_mode=direct")
	}
	return execMode, nil
}

func (t *requestTx) insertWorkRequestRow(r domain.Request, execMode string) (int64, error) {
	hasExecModeCol, err := hasColumn(t.ctx, t.tx, "work_requests", "execution_mode")
	if err != nil {
		return 0, err
	}
	if hasExecModeCol {
		if err := t.write("INSERT INTO work_requests(record,id,project_id,execution_mode) VALUES(?,?,?,?)", r, r.ID, r.ProjectID, execMode); err != nil {
			return 0, err
		}
	} else {
		if err := t.write("INSERT INTO work_requests(record,id,project_id) VALUES(?,?,?)", r, r.ID, r.ProjectID); err != nil {
			return 0, err
		}
	}
	return allocateRequestNumberTx(t.ctx, t.tx, r.ID)
}

func projectWorkspaceModeTx(ctx context.Context, tx *sql.Tx, projectID string) (string, error) {
	hasMode, err := hasColumn(ctx, tx, "projects", "workspace_mode")
	if err != nil || !hasMode {
		return domain.ProjectWorkspaceModeGit, err
	}
	var mode string
	err = tx.QueryRowContext(ctx, "SELECT workspace_mode FROM projects WHERE id=?", projectID).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProjectWorkspaceModeGit, nil
	}
	if err != nil {
		return "", err
	}
	return domain.NormalizeProjectWorkspaceMode(mode), nil
}

func resolveCreateProtocolVersion(requested, execMode, workspaceMode string) (string, error) {
	protocolVersion := domain.RequestProtocolTaskResult
	if execMode == domain.ExecutionModeDirect && requested == "" {
		protocolVersion = domain.RequestProtocolReviewFlow
	}
	if requested != "" {
		if requested != domain.RequestProtocolReviewFlow && requested != domain.RequestProtocolTaskResult {
			return "", domain.Invalid("protocol_version must be review_flow_v1 or task_result_v1")
		}
		protocolVersion = requested
	}
	if workspaceMode == domain.ProjectWorkspaceModeNone && protocolVersion != domain.RequestProtocolTaskResult {
		return "", domain.Invalid("non-git workspace_mode=none projects require task_result_v1 protocol")
	}
	if protocolVersion == domain.RequestProtocolTaskResult && execMode == domain.ExecutionModeDirect {
		return "", domain.Invalid("task_result_v1 requires coordinator execution mode")
	}
	return protocolVersion, nil
}

func (t *requestTx) validateCreateWorkspaceMode(in RequestInput) (string, error) {
	wsMode, err := projectWorkspaceModeTx(t.ctx, t.tx, in.ProjectID)
	if err != nil {
		return "", err
	}
	if wsMode == domain.ProjectWorkspaceModeNone {
		if in.ExpectedHead != "" {
			return "", domain.Invalid("expected_head is not supported for non-git projects")
		}
		if in.FlowTargetBranch != "" {
			return "", domain.Invalid("flow_target_branch is not supported for non-git projects")
		}
	}
	return wsMode, nil
}

func validateCreateReviewPolicy(policy, protocolVersion string) error {
	if !domain.ValidRequestReviewPolicy(policy) {
		return domain.Invalid("review_policy must be strict or mvp")
	}
	if policy == domain.RequestReviewPolicyMVP && protocolVersion != domain.RequestProtocolTaskResult {
		return domain.Invalid("review_policy=mvp requires task_result_v1 protocol")
	}
	return nil
}

func (t *requestTx) persistCreateRequestRelatedState(
	r *domain.Request,
	in RequestInput,
	verifiedBase *VerifiedCreateBase,
	researchOpID string,
	mergedChecks []domain.AcceptanceCheckSpec,
	flowLink preparedFlowLink,
) error {
	if verifiedBase != nil {
		if err := persistRequestPinnedBaseTx(t.ctx, t.tx, r.ID, verifiedBase.BaseRevision, verifiedBase.RepoCommonDir, t.now); err != nil {
			return err
		}
	}
	if err := t.persistCreateRequestPlanApproval(*r, researchOpID); err != nil {
		return err
	}
	if len(mergedChecks) > 0 {
		criteria, err := persistRequestAcceptanceCriteriaTx(t.ctx, t.tx, r.ID, r.ProjectID, mergedChecks, t.now)
		if err != nil {
			return err
		}
		r.AcceptanceCriteria = criteria
		r.AcceptanceStatus = domain.AcceptanceStatusAwaitingChecks
	}
	if err := t.persistCreateRequestFlow(flowLink, r.ID); err != nil {
		return err
	}
	return applyCreateRequestDeliveryLimitTx(t.ctx, t.tx, r.ID, r.ProjectID, in.DeliveryLimit, t.now)
}

func (t *requestTx) createRequest(in RequestInput, guard *RequestCommitGuard) (any, error) {
	if err := t.validateCreateRequestBasics(in); err != nil {
		return nil, err
	}
	wsMode, err := t.validateCreateWorkspaceMode(in)
	if err != nil {
		return nil, err
	}
	verifiedBase, err := t.validateCreateBaseGuard(in, guard)
	if err != nil {
		return nil, err
	}
	mode, err := projectReviewModeTx(t.ctx, t.tx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	projectChecks, err := loadProjectAcceptanceChecksTx(t.ctx, t.tx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	mergedChecks, err := domain.MergeProjectAndRequestAcceptanceChecks(projectChecks, in.AcceptanceChecks)
	if err != nil {
		return nil, err
	}
	flowLink, err := t.prepareCreateRequestFlow(in)
	if err != nil {
		return nil, err
	}
	execMode, err := t.validateCreateExecutionMode(in.ProjectID, in.ExecutionMode, guard)
	if err != nil {
		return nil, err
	}
	protocolVersion, err := resolveCreateProtocolVersion(in.ProtocolVersion, execMode, wsMode)
	if err != nil {
		return nil, err
	}
	if err := validateCreateReviewPolicy(in.ReviewPolicy, protocolVersion); err != nil {
		return nil, err
	}
	r := domain.Request{
		ID:              uuid.NewV4().String(),
		ProjectID:       in.ProjectID,
		Goal:            in.Goal,
		DeliveryGoalID:  in.DeliveryGoalID,
		FlowUnitID:      flowLink.unitID,
		ProtocolVersion: protocolVersion,
		ReviewPolicy:    in.ReviewPolicy,
		State:           "todo",
		Coordinator:     domain.Coordinator,
		ReviewRequired:  mode == domain.ReviewModeRevmux,
		CreatedAt:       t.now,
	}
	if in.ExecutionMode == domain.ExecutionModeDirect {
		r.ExecutionMode = domain.ExecutionModeDirect
	}
	if verifiedBase != nil {
		r.PinnedBaseRevision = verifiedBase.BaseRevision
	}
	researchOpID := initCreateRequestPlanApproval(&r, in)
	shortID, err := t.insertWorkRequestRow(r, execMode)
	if err != nil {
		return nil, err
	}
	r.ShortID = shortID
	if err := t.persistCreateRequestRelatedState(&r, in, verifiedBase, researchOpID, mergedChecks, flowLink); err != nil {
		return nil, err
	}
	return r, nil
}

func (t *requestTx) validateCreateRequestBasics(in RequestInput) error {
	if !observerUUID(in.ProjectID) || !validResultText(in.Goal, 16384, true) {
		return domain.Invalid("project and goal required")
	}
	if in.ExpectedHead != "" && !validRevision(in.ExpectedHead) {
		return domain.Invalid("expected_head must be a valid full Git revision")
	}
	if in.DeliveryGoalID != "" && !domain.ValidDeliveryGoalID(in.DeliveryGoalID) {
		return domain.Invalid("invalid delivery_goal_id")
	}
	if err := t.writableProject(in.ProjectID); err != nil {
		return err
	}
	return t.checkNewRequestRoot(in.ProjectID)
}

func initCreateRequestPlanApproval(r *domain.Request, in RequestInput) string {
	if !in.RequirePlanApproval {
		return ""
	}
	if in.ResearchUnavailable {
		r.PlanApproval = &domain.RequestPlanApproval{
			Required:        true,
			Status:          domain.PlanApprovalResearchBlocked,
			BlockReasonCode: "research_profile_missing",
			BlockID:         uuid.NewV4().String(),
		}
		return ""
	}
	opID := uuid.NewV4().String()
	r.PlanApproval = &domain.RequestPlanApproval{
		Required:          true,
		Status:            domain.PlanApprovalPendingProposal,
		ActiveOperationID: opID,
	}
	return opID
}

func (t *requestTx) persistCreateRequestPlanApproval(r domain.Request, researchOpID string) error {
	if researchOpID != "" {
		workspace, err := queueWorkspaceForRequestTx(t.ctx, t.tx, r.ID, r.ProjectID)
		if err != nil {
			return err
		}
		return enqueueRequestResearchWithIDTx(t.ctx, t.tx, researchOpID, r.ProjectID, r.ID, workspace, 0, "", t.now)
	}
	if r.PlanApproval != nil && r.PlanApproval.Status == domain.PlanApprovalResearchBlocked {
		return insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
			Kind:       domain.RequestEventPlanResearchBlocked,
			RequestID:  r.ID,
			ProjectID:  r.ProjectID,
			OccurredAt: t.now,
			ReasonCode: r.PlanApproval.BlockReasonCode,
		})
	}
	return nil
}

func (t *requestTx) mutateWithGuard(in RequestInput, guard *RequestCommitGuard) (any, error) {
	if t.Action == "create" {
		return t.createRequest(in, guard)
	}
	if err := t.requireSupportedProtocol(); err != nil {
		return nil, err
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return nil, err
	}
	if t.Action == "follow-up" {
		return t.createFollowUpRequest(in, guard)
	}
	if domain.IsRequestClosed(t.request.State) {
		return nil, domain.Conflict("request is closed")
	}
	if t.request.PlanApprovalPending() {
		return nil, domain.Conflict("request plan approval is required before implementation")
	}
	switch t.Action {
	case "start":
		if t.request.State != "todo" {
			return nil, domain.Conflict("request already started")
		}
		if waitingDep, err := hasUnmergedMergeTrainDependenciesTx(t.ctx, t.tx, t.RequestID); err != nil {
			return nil, err
		} else if waitingDep {
			return nil, domain.Conflict(legacyFrozenMergeTrainConflictMessage)
		}
		ws, err := t.loadOptionalWorkspace()
		if err != nil {
			return nil, err
		}
		t.request.State = "in_progress"
		t.request.Workspace = ws
		return t.persistStartedRequest()
	case "message":
		return t.message(in)
	}
	if t.request.State != "in_progress" {
		return nil, domain.Conflict("request must be in progress")
	}
	return t.mutateInProgressRequest(in, guard)
}

func (t *requestTx) checkMoveActiveReviewAndChecksTx() error {
	if t.request.UsesTaskResult() {
		if active, err := hasActiveCardReviewTx(t.ctx, t.tx, t.CardID); err != nil {
			return err
		} else if active {
			return domain.Conflict("card review is in progress")
		}
		if activeChk, err := hasActiveCardAcceptanceChecksTx(t.ctx, t.tx, t.CardID); err != nil {
			return err
		} else if activeChk {
			return domain.Conflict("card acceptance checks are in progress")
		}
		return nil
	}
	if active, err := t.hasActiveReview(); err != nil {
		return err
	} else if active {
		return domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return err
	} else if activeChk {
		return domain.Conflict("request acceptance checks are in progress")
	}
	return nil
}

func (t *requestTx) checkInProgressMutationFences() error {
	switch t.Action {
	case "close", "request-review", "review-continue", "review-pause", "review-pause-clear", "run-checks", "approve-card", "move":
	default:
		return nil
	}
	var open, activeOp bool
	var err error
	if t.request.UsesTaskResult() && (t.Action == "move" || t.Action == "approve-card") && t.CardID != "" {
		open, err = hasOpenCandidateCommitIntentForCardTx(t.ctx, t.tx, t.RequestID, t.CardID)
		if err == nil && !open {
			activeOp, err = hasActiveTechOpForCardTx(t.ctx, t.tx, t.RequestID, t.CardID)
		}
	} else {
		open, err = hasOpenCandidateCommitIntentTx(t.ctx, t.tx, t.RequestID)
		if err == nil && !open {
			activeOp, err = hasActiveTechOpTx(t.ctx, t.tx, t.RequestID)
		}
	}
	if err != nil {
		return err
	}
	if open {
		return domain.Conflict("request has an open candidate commit submission pending finalization")
	}
	if activeOp {
		return domain.Conflict("request has an active technical operation in progress")
	}
	return nil
}

func (t *requestTx) mutateInProgressRequest(in RequestInput, guard *RequestCommitGuard) (any, error) {
	if err := t.checkInProgressMutationFences(); err != nil {
		return nil, err
	}
	switch t.Action {
	case "close":
		return t.close(in, guard)
	case "request-review", "review-continue", "review-pause", "review-pause-clear", "run-checks",
		"card-request-review", "card-review-continue", "card-review-pause", "card-review-pause-clear", "card-review-repeat-clear", "card-run-checks":
		return t.mutateInProgressVerificationAction(in, guard)
	case "waive-check":
		return t.waiveAcceptanceCheck(in)
	case "add-card":
		return t.addCard(in)
	case "approve-card":
		return t.approveCard(in)
	case "move":
		return t.move(in, guard)
	case "ask":
		return t.ask(in)
	case "answer":
		return t.answer(in)
	default:
		return nil, domain.Invalid("unknown request action")
	}
}

func (t *requestTx) mutateInProgressVerificationAction(in RequestInput, guard *RequestCommitGuard) (any, error) {
	switch t.Action {
	case "request-review":
		return t.requestReview(in, guard)
	case "review-continue":
		return t.continueRequestReview(in, guard)
	case "review-pause":
		return t.pauseRequestReview(in, guard)
	case "review-pause-clear":
		return t.clearReviewPause(in, guard)
	case "run-checks":
		return t.runChecks(in, guard)
	case "card-request-review":
		return t.requestCardReview(in, guard)
	case "card-review-continue":
		return t.continueCardReview(in, guard)
	case "card-review-pause":
		return t.pauseCardReview(in, guard)
	case "card-review-pause-clear":
		return t.clearCardReviewPause(in, guard)
	case "card-review-repeat-clear":
		return t.clearCardReviewRepeatStop(in, guard)
	case "card-run-checks":
		return t.runCardChecks(in, guard)
	default:
		return nil, domain.Invalid("unknown request action")
	}
}

func (t *requestTx) persistStartedRequest() (any, error) {
	hasStartedAt, err := hasColumn(t.ctx, t.tx, "work_requests", "started_at")
	if err != nil {
		return nil, err
	}
	hasReviewReq, err := hasColumn(t.ctx, t.tx, "work_requests", "review_required")
	if err != nil {
		return nil, err
	}
	hasProjMode, err := hasColumn(t.ctx, t.tx, "projects", "review_mode")
	if err != nil {
		return nil, err
	}
	reviewRequired := 0
	if hasReviewReq && hasProjMode {
		var mode string
		if err := t.tx.QueryRowContext(t.ctx, "SELECT review_mode FROM projects WHERE id=?", t.request.ProjectID).Scan(&mode); err != nil {
			return nil, err
		}
		if mode == string(domain.ReviewModeRevmux) {
			reviewRequired = 1
		}
	}
	t.request.ReviewRequired = reviewRequired == 1
	var writeErr error
	switch {
	case hasStartedAt && hasReviewReq:
		writeErr = t.write("UPDATE work_requests SET record=?, started_at=?, review_required=? WHERE id=?", t.request, t.now, reviewRequired, t.RequestID)
	case hasStartedAt:
		writeErr = t.write("UPDATE work_requests SET record=?, started_at=? WHERE id=?", t.request, t.now, t.RequestID)
	default:
		writeErr = t.write("UPDATE work_requests SET record=? WHERE id=?", t.request, t.RequestID)
	}
	if writeErr != nil {
		return t.request, writeErr
	}
	if err := t.recordFlowCommitment(); err != nil {
		return t.request, err
	}
	shortID, err := lookupRequestNumberTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return t.request, err
	}
	t.request.ShortID = shortID
	return t.request, nil
}

func validRevision(value string) bool {
	if (len(value) != 40 && len(value) != 64) || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (t *requestTx) hasUnresolvedDecisions() (bool, error) {
	var unresolved bool
	err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='')", t.RequestID).Scan(&unresolved)
	return unresolved, err
}

func (t *requestTx) resolveTaskResultCloseRevision(in RequestInput, cards []domain.VerifiedCard) (string, error) {
	if len(cards) == 1 && cards[0].Revision != "" {
		if in.Revision == "" {
			return cards[0].Revision, nil
		}
		if !validRevision(in.Revision) || in.Revision != cards[0].Revision {
			return "", domain.Conflict("finished candidate revision required")
		}
		return in.Revision, nil
	}
	if in.Revision != "" {
		return "", domain.Invalid("multi-task or artifact task_result_v1 close must omit revision")
	}
	return "", nil
}

func (t *requestTx) validateTaskResultClosePreconditions(in RequestInput) (string, []domain.VerifiedCard, RequestWorkspace, bool, error) {
	if !validResultText(in.Verification, 8192, true) || !validResultText(in.Summary, 8192, true) {
		return "", nil, RequestWorkspace{}, false, domain.Invalid("verification and summary required")
	}
	if err := t.requireReviewFlowCloseReady(); err != nil {
		return "", nil, RequestWorkspace{}, false, err
	}
	cards, err := t.verifiedCards(in)
	if err != nil {
		return "", nil, RequestWorkspace{}, false, err
	}
	effectiveRev, err := t.resolveTaskResultCloseRevision(in, cards)
	if err != nil {
		return "", nil, RequestWorkspace{}, false, err
	}
	if unresolved, err := t.hasUnresolvedDecisions(); err != nil {
		return "", nil, RequestWorkspace{}, false, err
	} else if unresolved {
		return "", nil, RequestWorkspace{}, false, domain.Conflict("owner decisions must be answered")
	}
	if err := t.verifyTaskResultCloseReviewsTx(cards); err != nil {
		return "", nil, RequestWorkspace{}, false, err
	}
	storeWS, hasWS, err := loadOptionalStoreWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return "", nil, RequestWorkspace{}, false, err
	}
	return effectiveRev, cards, storeWS, hasWS, nil
}

func (t *requestTx) verifyTaskResultCloseReviewsTx(cards []domain.VerifiedCard) error {
	required, err := t.effectiveReviewRequired()
	if err != nil || !required {
		return err
	}
	for _, vc := range cards {
		c, err := t.card(vc.CardID)
		if err != nil {
			return err
		}
		if c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact {
			continue
		}
		st, hasState, err := loadCardResultStateTx(t.ctx, t.tx, c.ID)
		if err != nil {
			return err
		}
		ver := st.AcceptedResultVersion
		if !hasState || ver < 1 {
			ver = st.LatestResultVersion
		}
		res, hasRes, err := loadCardResultByVersionTx(t.ctx, t.tx, t.RequestID, c.ID, ver)
		if err != nil {
			return err
		}
		if !hasRes || res.HeadRevision != vc.Revision {
			return domain.Conflict("card requires an accepted git result version before closing request")
		}
		if err := verifyCardLatestReviewPassedTx(t.ctx, t.tx, c.ID, res, "closing request"); err != nil {
			return err
		}
	}
	return nil
}

func (t *requestTx) validateClosePreconditions(in RequestInput, guard *RequestCommitGuard) (string, []domain.VerifiedCard, RequestWorkspace, bool, *domain.RequestAcceptanceCriteria, []domain.AcceptanceCheckOutcome, error) {
	if t.request.UsesTaskResult() {
		effectiveRev, cards, storeWS, hasWS, err := t.validateTaskResultClosePreconditions(in)
		if err != nil {
			return "", nil, RequestWorkspace{}, false, nil, nil, err
		}
		criteria, _, checkOutcomes, err := evaluateTaskResultRequestAcceptanceTx(t.ctx, t.tx, t.request, "")
		if err != nil {
			return "", nil, RequestWorkspace{}, false, nil, nil, err
		}
		return effectiveRev, cards, storeWS, hasWS, criteria, checkOutcomes, nil
	}
	if !validRevision(in.Revision) || !validResultText(in.Verification, 8192, true) || !validResultText(in.Summary, 8192, true) {
		return "", nil, RequestWorkspace{}, false, nil, nil, domain.Invalid("exact revision, verification and summary required")
	}
	if err := t.requireReviewFlowCloseReady(); err != nil {
		return "", nil, RequestWorkspace{}, false, nil, nil, err
	}
	cards, err := t.verifiedCards(in)
	if err != nil {
		return "", nil, RequestWorkspace{}, false, nil, nil, err
	}
	if guard != nil && len(guard.ExpectedCloseCards) > 0 && !slices.Equal(cards, guard.ExpectedCloseCards) {
		return "", nil, RequestWorkspace{}, false, nil, nil, domain.Conflict("request cards changed during revision verification")
	}
	if unresolved, err := t.hasUnresolvedDecisions(); err != nil {
		return "", nil, RequestWorkspace{}, false, nil, nil, err
	} else if unresolved {
		return "", nil, RequestWorkspace{}, false, nil, nil, domain.Conflict("owner decisions must be answered")
	}
	storeWS, hasWS, err := loadOptionalStoreWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return "", nil, RequestWorkspace{}, false, nil, nil, err
	}
	if err := t.validateCloseReview(storeWS, hasWS, in.Revision, cards); err != nil {
		return "", nil, RequestWorkspace{}, false, nil, nil, err
	}
	criteria, checkOutcomes, err := t.validateCloseAcceptanceChecks(in.Revision)
	if err != nil {
		return "", nil, RequestWorkspace{}, false, nil, nil, err
	}
	return in.Revision, cards, storeWS, hasWS, criteria, checkOutcomes, nil
}

func (t *requestTx) close(in RequestInput, guard *RequestCommitGuard) (any, error) {
	effectiveRev, cards, storeWS, hasWS, criteria, checkOutcomes, err := t.validateClosePreconditions(in, guard)
	if err != nil {
		return nil, err
	}
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return nil, err
	}
	ws := domainRequestWorkspace(storeWS, hasWS)
	t.request.State = "done"
	t.request.ReviewRequired = required
	t.request.Workspace = ws
	res := &domain.RequestResult{Cards: cards, Revision: effectiveRev, Verification: in.Verification, Summary: in.Summary, Author: t.Actor, CreatedAt: t.now}
	if criteria != nil {
		res.CriteriaVersion = criteria.Version
		res.AcceptanceChecks = checkOutcomes
	}
	t.request.Result = res
	hasClosedAt, err := hasColumn(t.ctx, t.tx, "work_requests", "closed_at")
	if err != nil {
		return nil, err
	}
	if hasClosedAt {
		if err := t.write("UPDATE work_requests SET record=?, closed_at=? WHERE id=?", t.request, normalizeClosedAtUTC(res.CreatedAt), t.RequestID); err != nil {
			return nil, err
		}
	} else {
		if err := t.write("UPDATE work_requests SET record=? WHERE id=?", t.request, t.RequestID); err != nil {
			return nil, err
		}
	}
	if t.request.UsesReviewFlow() && !t.request.UsesTaskResult() {
		if err := t.closeReviewFlowCards(cards, in.Summary); err != nil {
			return nil, err
		}
	}
	eventID := uuid.NewV4().String()
	if err := insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		EventID:    eventID,
		Kind:       domain.RequestEventRequestCompleted,
		RequestID:  t.RequestID,
		ProjectID:  t.request.ProjectID,
		OccurredAt: t.now,
		Revision:   effectiveRev,
	}); err != nil {
		return nil, err
	}
	if err := t.recordCloseSideEffects(eventID, effectiveRev); err != nil {
		return nil, err
	}
	if err := t.recordFlowLocalClose(effectiveRev); err != nil {
		return nil, err
	}
	shortID, err := lookupRequestNumberTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return nil, err
	}
	t.request.ShortID = shortID
	if t.request.UsesTaskResult() {
		if tp, tpErr := computeRequestTaskProgressTx(t.ctx, t.tx, t.RequestID); tpErr == nil {
			t.request.TaskProgress = tp
		}
	}
	return t.request, nil
}

func (t *requestTx) recordCloseSideEffects(eventID, revision string) error {
	if err := t.supersedeRequestSignals(); err != nil {
		return err
	}
	if err := materializeNotificationForActiveBindingTx(t.ctx, t.tx, t.RequestID, t.now, notificationCandidate{
		Kind:     domain.NotificationKindRequestCompleted,
		SourceID: "request:" + t.RequestID,
		Revision: revision,
		EventID:  eventID,
	}); err != nil {
		return err
	}
	return materializeCallbackForActiveBindingTx(t.ctx, t.tx, t.callbackClients, t.RequestID, t.now, callbackCandidate{
		Kind:     domain.CallbackKindRequestCompleted,
		SourceID: "request:" + t.RequestID,
		Revision: revision,
		EventID:  eventID,
	})
}

func (t *requestTx) supersedeRequestSignals() error {
	if err := clearRequestReviewPauseTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	}
	if err := supersedeRequestOpenNotificationsTx(t.ctx, t.tx, t.RequestID, t.now, domain.NotificationSupersededRequestClosed); err != nil {
		return err
	}
	if err := supersedeRequestBlockReactionsTx(t.ctx, t.tx, t.RequestID, t.now, domain.BlockReactionSupersededRequestClosed); err != nil {
		return err
	}
	return supersedeRequestOpenCallbacksTx(t.ctx, t.tx, t.RequestID, t.now, domain.CallbackSupersededRequestClosed)
}

// A single-card result verifies precisely its current revision. For integrated
// work the coordinator attests to the integrated SHA and explicitly pins all
// contributing card versions. The receipt includes their exact revisions.
func (t *requestTx) verifiedCards(in RequestInput) ([]domain.VerifiedCard, error) {
	cards, _, ready, err := loadReadyCandidateCardsTx(t.ctx, t.tx, t.RequestID, t.request.ProtocolVersion)
	if err != nil {
		return nil, err
	}
	if len(cards) == 0 {
		return nil, domain.Conflict("finished candidate revision required")
	}
	if !ready {
		return nil, domain.Conflict("unfinished request cards")
	}
	if !t.request.UsesTaskResult() && len(cards) == 1 && cards[0].Revision != in.Revision {
		return nil, domain.Conflict("finished candidate revision required")
	}
	if len(cards) > 1 || len(in.CardVersions) > 0 {
		actual := make([]string, len(cards))
		for i, c := range cards {
			actual[i] = c.CardID + "@" + strconv.FormatInt(c.Version, 10)
		}
		expected := slices.Clone(in.CardVersions)
		slices.Sort(expected)
		if !slices.Equal(actual, expected) {
			return nil, domain.Conflict("current versions of every card required")
		}
	}
	return cards, nil
}

func (t *requestTx) validateCardDependencies(cardID string, dependsOn []string) error {
	if len(dependsOn) > 100 {
		return domain.Invalid("invalid title or dependencies")
	}
	seen := map[string]bool{}
	for _, id := range dependsOn {
		if !observerUUID(id) || seen[id] {
			return domain.Invalid("invalid or duplicate dependency")
		}
		if id == cardID {
			return domain.Conflict("circular card dependency")
		}
		seen[id] = true
		if _, err := t.card(id); err != nil {
			return err
		}
	}
	if cardID == "" || len(dependsOn) == 0 {
		return nil
	}
	rows, err := t.tx.QueryContext(t.ctx, "SELECT id, record FROM request_cards WHERE request_id=?", t.RequestID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	depsByCard := map[string][]string{}
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var card domain.RequestCard
		if err := json.Unmarshal(raw, &card); err != nil {
			return err
		}
		depsByCard[id] = card.DependsOn
	}
	if err := rows.Err(); err != nil {
		return err
	}
	depsByCard[cardID] = dependsOn
	visited := map[string]bool{}
	queue := append([]string{}, dependsOn...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == cardID {
			return domain.Conflict("circular card dependency")
		}
		if visited[cur] {
			continue
		}
		visited[cur] = true
		queue = append(queue, depsByCard[cur]...)
	}
	return nil
}

func (t *requestTx) resolveAddCardSpec(in RequestInput) (*domain.TaskSpec, error) {
	if in.Spec != nil && !t.request.UsesTaskResult() {
		return nil, domain.Invalid("spec is only supported for task_result_v1 requests")
	}
	if !t.request.UsesTaskResult() {
		return nil, nil
	}
	wsMode, err := projectWorkspaceModeTx(t.ctx, t.tx, t.request.ProjectID)
	if err != nil {
		return nil, err
	}
	specIn := in.Spec
	if wsMode == domain.ProjectWorkspaceModeNone && specIn != nil && specIn.DeliverableKind == "" {
		cp := *specIn
		cp.DeliverableKind = domain.DeliverableKindArtifact
		specIn = &cp
	}
	if err := specIn.ValidateRequiredForTaskResult(); err != nil {
		return nil, err
	}
	norm := specIn.Normalize()
	if wsMode == domain.ProjectWorkspaceModeNone {
		if norm.EffectiveDeliverableKind() != domain.DeliverableKindArtifact {
			return nil, domain.Invalid("non-git workspace_mode=none project requires deliverable_kind=artifact")
		}
		if norm.EffectiveDeliveryTarget() != domain.DeliveryTargetLocal {
			return nil, domain.Invalid("non-git workspace_mode=none project requires delivery_target=local")
		}
	}
	if norm.Subject == "" {
		norm.Subject = strings.TrimSpace(in.Title)
	}
	return norm, nil
}

func (t *requestTx) addCard(in RequestInput) (any, error) {
	active, err := t.hasActiveReview()
	if err != nil {
		return nil, err
	}
	if active {
		return nil, domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return nil, err
	} else if activeChk {
		return nil, domain.Conflict("request acceptance checks are in progress")
	}
	if !validResultText(in.Title, 1024, true) {
		return nil, domain.Invalid("invalid title or dependencies")
	}
	spec, err := t.resolveAddCardSpec(in)
	if err != nil {
		return nil, err
	}
	if err := t.validateCardDependencies("", in.DependsOn); err != nil {
		return nil, err
	}
	id := uuid.NewV4().String()
	consultation := ""
	if in.Consultation {
		consultation = domain.CardConsultationPending
	}
	c := domain.RequestCard{
		ID:           id,
		RequestID:    t.RequestID,
		Developer:    id,
		Title:        in.Title,
		Spec:         spec,
		State:        "planned",
		Consultation: consultation,
		Version:      1,
		DependsOn:    append([]string{}, in.DependsOn...),
	}
	hasCreatedAt, err := hasColumn(t.ctx, t.tx, "request_cards", "created_at")
	if err != nil {
		return nil, err
	}
	if hasCreatedAt {
		if err := t.write("INSERT INTO request_cards(record,id,request_id,created_at) VALUES(?,?,?,?)", c, id, t.RequestID, t.now); err != nil {
			return nil, err
		}
	} else {
		if err := t.write("INSERT INTO request_cards(record,id,request_id) VALUES(?,?,?)", c, id, t.RequestID); err != nil {
			return nil, err
		}
	}
	if t.request.UsesTaskResult() {
		if err := initCardResultStateTx(t.ctx, t.tx, t.RequestID, id, spec.EffectiveDeliveryTarget(), t.now); err != nil {
			return nil, err
		}
		if st, hasSt, stErr := loadCardResultStateTx(t.ctx, t.tx, id); stErr == nil && hasSt {
			cp := st
			c.ResultState = &cp
		}
	}
	if !t.request.IsDirectMode() {
		shortID, err := allocateCardNumberTx(t.ctx, t.tx, id)
		if err != nil {
			return nil, err
		}
		c.ShortID = shortID
	}
	return c, supersedeParticipantlessAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_superseded")
}

func (t *requestTx) hasCompletedConsultationExchange(cardID string) (bool, error) {
	return hasCompletedConsultationExchangeTx(t.ctx, t.tx, t.RequestID, cardID)
}

func hasCompletedConsultationExchangeTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (bool, error) {
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1
 FROM request_channel q
 JOIN request_channel r ON r.request_id=q.request_id AND r.rowid>q.rowid
 WHERE q.request_id=?
  AND json_extract(q.record,'$.author')=?
  AND json_extract(q.record,'$.recipient')=?
  AND json_extract(r.record,'$.author')=?
  AND json_extract(r.record,'$.recipient')=?
)`, requestID, domain.Coordinator, cardID, cardID, domain.Coordinator).Scan(&ok)
	return ok, err
}

func (t *requestTx) hasUnfinishedConsultationTurn(cardID string) (bool, error) {
	var active bool
	err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments
 WHERE request_id=? AND participant=? AND phase IN ('setup','running','blocked')
)`, t.RequestID, cardID).Scan(&active)
	return active, err
}

func (t *requestTx) applyApproveCardUpdates(c *domain.RequestCard, in RequestInput) (any, error) {
	if in.Title != "" {
		if !validResultText(in.Title, 1024, true) {
			return nil, domain.Invalid("invalid title")
		}
		c.Title = in.Title
	}
	if in.DependsOn == nil {
		return nil, nil
	}
	if err := t.validateCardDependencies(c.ID, in.DependsOn); err != nil {
		return nil, err
	}
	var prevDepsJSON any
	if !slices.Equal(c.DependsOn, in.DependsOn) {
		prev := c.DependsOn
		if prev == nil {
			prev = []string{}
		}
		encoded, err := json.Marshal(prev)
		if err != nil {
			return nil, err
		}
		prevDepsJSON = string(encoded)
	}
	c.DependsOn = append([]string{}, in.DependsOn...)
	return prevDepsJSON, nil
}

func (t *requestTx) recordCardApprovalTransition(change domain.CardTransition, prevDepsJSON any) error {
	hasPrevDeps, err := hasColumn(t.ctx, t.tx, "request_transitions", "previous_depends_on")
	if err != nil {
		return err
	}
	if hasPrevDeps {
		return t.write("INSERT INTO request_transitions(record,request_id,card_id,previous_depends_on) VALUES(?,?,?,?)", change, t.RequestID, change.CardID, prevDepsJSON)
	}
	return t.write("INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)", change, t.RequestID, change.CardID)
}

func (t *requestTx) approveCard(in RequestInput) (any, error) {
	active, err := t.hasActiveReview()
	if err != nil {
		return nil, err
	}
	if active {
		return nil, domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return nil, err
	} else if activeChk {
		return nil, domain.Conflict("request acceptance checks are in progress")
	}
	c, err := t.card(t.CardID)
	if err != nil {
		return nil, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, c.Version); err != nil {
		return nil, err
	}
	if c.State != "planned" {
		return nil, domain.Conflict("only planned cards can be approved")
	}
	if !c.InConsultation() {
		return nil, domain.Conflict("card is not awaiting planning consultation")
	}
	if !validResultText(in.Reason, 4096, true) {
		return nil, domain.Invalid("approval reason required")
	}
	prevDepsJSON, err := t.applyApproveCardUpdates(&c, in)
	if err != nil {
		return nil, err
	}
	exchanged, err := t.hasCompletedConsultationExchange(c.ID)
	if err != nil {
		return nil, err
	}
	if !exchanged {
		return nil, domain.Conflict("planning consultation exchange required before approval")
	}
	unfinishedTurn, err := t.hasUnfinishedConsultationTurn(c.ID)
	if err != nil {
		return nil, err
	}
	if unfinishedTurn {
		return nil, domain.Conflict("developer consultation turn must finish before approval")
	}
	c.Consultation = domain.CardConsultationResolved
	c.Version++
	if err = t.write("UPDATE request_cards SET record=? WHERE id=?", c, c.ID); err != nil {
		return nil, err
	}
	change := domain.CardTransition{
		RequestID: t.RequestID,
		CardID:    c.ID,
		From:      "planned",
		To:        "planned",
		Revision:  "",
		Version:   c.Version,
		Author:    t.Actor,
		Reason:    in.Reason,
		CreatedAt: t.now,
	}
	if t.request.UsesReviewFlow() {
		change.Action = domain.CardTransitionActionApproveConsultation
	}
	if err = t.recordCardApprovalTransition(change, prevDepsJSON); err != nil {
		return nil, err
	}
	return c, nil
}

func (t *requestTx) validateMove(c domain.RequestCard, in RequestInput) error {
	return t.validateMoveWithPolicy(c, in, nil)
}

func (t *requestTx) validateMoveWithPolicy(c domain.RequestCard, in RequestInput, policy *ReviewPolicy) error {
	if t.request.UsesReviewFlow() {
		_, _, err := t.validateReviewFlowMoveWithPolicy(c, in, policy)
		return err
	}
	if in.ReviewAction != "" {
		if !domain.CardReviewAction(in.ReviewAction) {
			return domain.Invalid("invalid review action")
		}
		return domain.Conflict("review actions are unavailable for legacy requests")
	}
	if err := domain.CheckVersion(in.ExpectedVersion, c.Version); err != nil {
		return err
	}
	if !domain.CardStage(in.State) || in.State == c.State {
		return domain.Invalid("invalid card transition")
	}
	if !domain.CanMoveCard(c.State, in.State) {
		return domain.Conflict("card transition unavailable")
	}
	if err := t.validateMoveRoleAndReason(c.State, in); err != nil {
		return err
	}
	if err := validateMoveRevision(c, in); err != nil {
		return err
	}
	if c.InConsultation() {
		return domain.Conflict("card requires coordinator approval after planning consultation")
	}
	if t.Actor == domain.Coordinator && in.State == "development" {
		return nil
	}
	return t.requireDependenciesDone(c.DependsOn)
}

func (t *requestTx) validateMoveRoleAndReason(from string, in RequestInput) error {
	if t.Actor == domain.Coordinator {
		if !domain.CanCoordinatorMoveCard(from, in.State) {
			return requestDenied()
		}
		if !validResultText(in.Reason, 4096, true) {
			return domain.Invalid("coordinator intervention requires a reason")
		}
		return nil
	}
	if !domain.CanDeveloperMoveCard(from, in.State) {
		return requestDenied()
	}
	if !validResultText(in.Reason, 4096, false) {
		return domain.Invalid("invalid reason")
	}
	return nil
}

func validateMoveRevision(c domain.RequestCard, in RequestInput) error {
	switch in.State {
	case "planned", "development":
		if in.Revision != "" {
			return domain.Invalid("invalid revision for card stage")
		}
		return nil
	case "review":
		if in.Revision == "" {
			return domain.Invalid("exact candidate revision required")
		}
		if !validRevision(in.Revision) {
			return domain.Invalid("invalid revision for card stage")
		}
		return nil
	default:
		if !validRevision(c.Revision) {
			return domain.Conflict("submitted card revision required")
		}
		if in.Revision != "" {
			if !validRevision(in.Revision) {
				return domain.Invalid("invalid revision for card stage")
			}
			if in.Revision != c.Revision {
				return domain.Conflict("card revision cannot be substituted")
			}
		}
		return nil
	}
}

func (t *requestTx) requireDependenciesDone(dependsOn []string) error {
	for _, id := range dependsOn {
		dep, err := t.card(id)
		if err != nil {
			return err
		}
		if dep.State != "done" {
			return domain.Conflict("unfinished dependency")
		}
	}
	return nil
}

func (t *requestTx) move(in RequestInput, guard *RequestCommitGuard) (any, error) {
	if err := t.checkMoveActiveReviewAndChecksTx(); err != nil {
		return nil, err
	}
	c, err := t.card(t.CardID)
	if err != nil {
		return nil, err
	}
	if t.request.UsesReviewFlow() {
		res, err := t.moveReviewFlow(c, in, guard)
		if err != nil {
			return nil, err
		}
		return res, supersedeParticipantlessAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_superseded")
	}
	if err = t.validateMove(c, in); err != nil {
		return nil, err
	}
	if err = checkMoveCommitRevisionGuard(c, in, guard); err != nil {
		return nil, err
	}
	old := c.State
	c.State = in.State
	c.Version++
	if in.Revision != "" || c.State == "development" || c.State == "planned" {
		c.Revision = in.Revision
	}
	if err = t.write("UPDATE request_cards SET record=? WHERE id=?", c, c.ID); err != nil {
		return nil, err
	}
	change := domain.CardTransition{RequestID: t.RequestID, CardID: c.ID, From: old, To: c.State, Revision: c.Revision, Version: c.Version, Author: t.Actor, Reason: in.Reason, CreatedAt: t.now}
	if err = t.write("INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)", change, t.RequestID, c.ID); err != nil {
		return nil, err
	}
	if c.State == "done" {
		if err = insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
			Kind:        domain.RequestEventCardDone,
			RequestID:   t.RequestID,
			ProjectID:   t.request.ProjectID,
			OccurredAt:  t.now,
			CardID:      c.ID,
			CardVersion: c.Version,
			Revision:    c.Revision,
		}); err != nil {
			return nil, err
		}
	}
	return c, supersedeParticipantlessAcceptanceBlockSignalsTx(t.ctx, t.tx, t.RequestID, t.now, "acceptance_checks_superseded")
}

func (t *requestTx) message(in RequestInput) (any, error) {
	if !validResultText(in.Text, 8192, true) || in.Recipient == t.Actor {
		return nil, domain.Invalid("message text and distinct recipient required")
	}
	if t.request.IsDirectMode() && in.Recipient == domain.Coordinator {
		return nil, domain.Conflict("coordinator recipient is unavailable in direct execution mode")
	}
	if paused, mode, err := hasActiveReviewPauseTx(t.ctx, t.tx, t.RequestID); err != nil {
		return nil, err
	} else if paused && mode == domain.ReviewPauseModePaused {
		return nil, domain.Conflict("request review is paused; switch to local_rework or clear pause before messaging")
	}
	if t.request.UsesTaskResult() {
		for _, candidateCard := range []string{in.Recipient, t.Actor} {
			if !observerUUID(candidateCard) {
				continue
			}
			if cardPause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, candidateCard); err != nil {
				return nil, err
			} else if cardPause != nil && cardPause.Mode == domain.ReviewPauseModePaused {
				return nil, domain.Conflict("card review is paused; switch to local_rework or clear pause before messaging")
			}
			if repeatStop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, candidateCard); err != nil {
				return nil, err
			} else if repeatStop != nil {
				return nil, domain.Conflict("card review is stopped after repeated findings; clear repeat stop via review-repeat-clear before messaging")
			}
		}
	}
	var responderKind domain.ExternalAssistanceSource
	if in.ResponderKind != "" {
		if t.Actor != domain.RequestOwner {
			return nil, requestDenied()
		}
		responderKind = domain.ExternalAssistanceSource(in.ResponderKind)
		if !domain.ValidExternalAssistanceSource(responderKind) {
			return nil, domain.Invalid("responder_kind must be human, initiator_agent, or unknown")
		}
	}
	if err := t.participant(in.Recipient); err != nil {
		return nil, err
	}
	m := domain.ChannelMessage{
		ID:            uuid.NewV4().String(),
		RequestID:     t.RequestID,
		Author:        t.Actor,
		Recipient:     in.Recipient,
		Text:          in.Text,
		ResponderKind: responderKind,
		CreatedAt:     t.now,
	}
	return m, t.writeChannelMessageRecordTx(m)
}

// appendChannelMessageTx writes an addressed message and applies its standard
// wake/handoff scheduling inside the caller's active transaction. It is shared
// by request message mutations and server-side handoff fact messages.
func (t *requestTx) appendChannelMessageTx(message domain.ChannelMessage) error {
	if err := t.writeChannelMessageRecordTx(message); err != nil {
		return err
	}
	return t.scheduleChannelMessageTx(message)
}

func (t *requestTx) writeChannelMessageRecordTx(message domain.ChannelMessage) error {
	return t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", message, message.ID, t.RequestID)
}

func (t *requestTx) ask(in RequestInput) (any, error) {
	if !validResultText(in.Question, 4096, true) || !validResultText(in.Scope, 4096, true) || len(in.Options) < 2 || len(in.Options) > 32 || !slices.Contains(in.Options, in.Recommendation) {
		return nil, domain.Invalid("question, scope, distinct options and recommendation required")
	}
	seen := map[string]bool{}
	for _, option := range in.Options {
		if !validResultText(option, 1024, true) || seen[option] {
			return nil, domain.Invalid("invalid or duplicate decision option")
		}
		seen[option] = true
	}
	reviewID, err := t.validateAskReviewIDTx(in.ReviewID)
	if err != nil {
		return nil, err
	}
	d := domain.RequestDecision{ID: uuid.NewV4().String(), RequestID: t.RequestID, Author: t.Actor, Recipient: domain.RequestOwner, Question: in.Question, Scope: in.Scope, ReviewID: reviewID, Options: in.Options, Recommendation: in.Recommendation, CreatedAt: t.now}
	if err := t.write("INSERT INTO request_decisions(record,id,request_id) VALUES(?,?,?)", d, d.ID, t.RequestID); err != nil {
		return nil, err
	}
	eventID := uuid.NewV4().String()
	if err := insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		EventID:    eventID,
		Kind:       domain.RequestEventDecisionRequested,
		RequestID:  t.RequestID,
		ProjectID:  t.request.ProjectID,
		OccurredAt: t.now,
		DecisionID: d.ID,
	}); err != nil {
		return nil, err
	}
	if err := materializeNotificationForActiveBindingTx(t.ctx, t.tx, t.RequestID, t.now, notificationCandidate{
		Kind:       domain.NotificationKindDecisionRequested,
		SourceID:   "decision:" + d.ID,
		DecisionID: d.ID,
		EventID:    eventID,
	}); err != nil {
		return nil, err
	}
	if err := materializeCallbackForActiveBindingTx(t.ctx, t.tx, t.callbackClients, t.RequestID, t.now, callbackCandidate{
		Kind:       domain.CallbackKindDecisionRequested,
		SourceID:   "decision:" + d.ID,
		DecisionID: d.ID,
		EventID:    eventID,
	}); err != nil {
		return nil, err
	}
	return d, nil
}

func (t *requestTx) answer(in RequestInput) (any, error) {
	d, err := requestRecord[domain.RequestDecision](t.tx.QueryRowContext(t.ctx, "SELECT record FROM request_decisions WHERE request_id=? AND id=?", t.RequestID, t.DecisionID))
	if err != nil {
		return nil, err
	}
	if d.Choice != "" {
		return nil, domain.Conflict("decision already answered")
	}
	if !slices.Contains(d.Options, in.Choice) {
		return nil, domain.Invalid("choice must be a proposed option")
	}
	var responderKind domain.ExternalAssistanceSource
	if in.ResponderKind != "" {
		responderKind = domain.ExternalAssistanceSource(in.ResponderKind)
		if !domain.ValidExternalAssistanceSource(responderKind) {
			return nil, domain.Invalid("responder_kind must be human, initiator_agent, or unknown")
		}
	}
	d.Choice = in.Choice
	d.AnsweredBy = t.Actor
	d.AnsweredAt = t.now
	d.ResponderKind = responderKind
	if err := t.write("UPDATE request_decisions SET record=? WHERE id=?", d, d.ID); err != nil {
		return nil, err
	}
	if err := insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind:       domain.RequestEventDecisionAnswered,
		RequestID:  t.RequestID,
		ProjectID:  t.request.ProjectID,
		OccurredAt: t.now,
		DecisionID: d.ID,
	}); err != nil {
		return nil, err
	}
	if err := supersedeDecisionNotificationsTx(t.ctx, t.tx, t.RequestID, d.ID, t.now, domain.NotificationSupersededDecisionAnswered); err != nil {
		return nil, err
	}
	if err := supersedeDecisionCallbacksTx(t.ctx, t.tx, t.RequestID, d.ID, t.now, domain.CallbackSupersededDecisionAnswered); err != nil {
		return nil, err
	}
	return d, nil
}
