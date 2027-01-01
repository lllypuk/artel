package domain

// Request participants have stable addresses within a request. Each developer
// address is the UUID of its assigned card, including across review returns.
const (
	RequestOwner = "owner"
	Coordinator  = "coordinator"

	CardConsultationPending  = "pending"
	CardConsultationResolved = "resolved"

	RequestClosedExternal = "closed_external"
	RequestPlanRejected   = "rejected"

	// RequestProtocolLegacy identifies pre-v0.3.0 requests with stage-only card
	// transitions and manual done before close.
	RequestProtocolLegacy = ""
	// RequestProtocolReviewFlow identifies v0.3.0 requests with explicit
	// in-stage review actions, intermediate acceptance, and atomic done on close.
	RequestProtocolReviewFlow = "review_flow_v1"
	// RequestProtocolTaskResult identifies requests where each task card owns an
	// isolated deliverable, immutable versioned results, verification, budget,
	// acceptance, and publication boundary while the request aggregates progress.
	RequestProtocolTaskResult = "task_result_v1"

	// RequestReviewPolicyStrict is the default full strict review policy.
	RequestReviewPolicyStrict = "strict"
	// RequestReviewPolicyMVP is the explicit owner-selected MVP review policy
	// for task_result_v1 requests.
	RequestReviewPolicyMVP = "mvp"

	// Explicit in-stage review actions for RequestProtocolReviewFlow.
	CardReviewActionAccept   = "accept"
	CardReviewActionRework   = "rework"
	CardReviewActionResubmit = "resubmit"

	// Card review lifecycle statuses in post-development stages
	// (review, testing, pull_request, release).
	CardReviewStatusPendingReview    = "pending_review"
	CardReviewStatusReworkRequested  = "rework_requested"
	CardReviewStatusAccepted         = "accepted"
	CardReviewStatusReverifyRequired = "reverify_required"

	// Structured action markers stored on CardTransition.Action for
	// RequestProtocolReviewFlow auditability, metrics, and TUI history.
	CardTransitionActionStart                 = "start"
	CardTransitionActionSubmit                = "submit"
	CardTransitionActionStageAdvance          = "stage_advance"
	CardTransitionActionAccept                = "accept"
	CardTransitionActionRework                = "rework"
	CardTransitionActionResubmit              = "resubmit"
	CardTransitionActionDependencyInvalidated = "dependency_invalidated"
	CardTransitionActionApproveConsultation   = "approve_consultation"
	CardTransitionActionCloseDone             = "close_done"
)

// ProtocolUsesReviewFlow reports whether version uses explicit in-stage review
// actions and intermediate acceptance (review_flow_v1 and task_result_v1).
func ProtocolUsesReviewFlow(version string) bool {
	return version == RequestProtocolReviewFlow || version == RequestProtocolTaskResult
}

// ProtocolUsesTaskResult reports whether version uses per-task minimal
// deliverables and immutable CardResult versions (task_result_v1).
func ProtocolUsesTaskResult(version string) bool {
	return version == RequestProtocolTaskResult
}

// ValidRequestReviewPolicy reports whether policy is a supported explicit
// request review policy ("", "strict", or "mvp").
func ValidRequestReviewPolicy(policy string) bool {
	return policy == "" || policy == RequestReviewPolicyStrict || policy == RequestReviewPolicyMVP
}

// NormalizeRequestReviewPolicy resolves an empty review policy to "strict".
func NormalizeRequestReviewPolicy(policy string) string {
	if policy == RequestReviewPolicyMVP {
		return RequestReviewPolicyMVP
	}
	return RequestReviewPolicyStrict
}

// SupportedRequestProtocol reports whether version is a known request workflow
// protocol that this binary may mutate and schedule.
func SupportedRequestProtocol(version string) bool {
	return version == RequestProtocolLegacy || ProtocolUsesReviewFlow(version)
}

// IsRequestClosed reports whether the request has reached a terminal state.
func IsRequestClosed(state string) bool {
	return state == "done" || state == RequestClosedExternal || state == RequestPlanRejected
}

type ExternalRequestClosure struct {
	RequestID          string `json:"request_id"`
	Reason             string `json:"reason"`
	ClosedAt           string `json:"closed_at"`
	Revision           string `json:"revision"`
	BlockEventID       string `json:"block_event_id,omitempty"`
	ReviewID           string `json:"review_id,omitempty"`
	FlowUnitID         string `json:"flow_unit_id,omitempty"`
	FlowCancelled      bool   `json:"flow_cancelled,omitempty"`
	FlowOutcomeAtClose string `json:"flow_outcome_at_close,omitempty"`
}

type RequestWorkspace struct {
	BaseRevision          string `json:"base_revision"`
	Branch                string `json:"branch"`
	Path                  string `json:"path"`
	State                 string `json:"state"`
	CleanedAt             string `json:"cleaned_at,omitempty"`
	CleanedTargetBranch   string `json:"cleaned_target_branch,omitempty"`
	CleanedTargetRevision string `json:"cleaned_target_revision,omitempty"`
}

type RequestOutcome struct {
	Workspace    *RequestWorkspace       `json:"workspace"`
	Result       *RequestResult          `json:"result"`
	Progress     *RequestProgressSummary `json:"progress,omitempty"`
	Continuation *RequestContinuation    `json:"continuation,omitempty"`
}

const (
	KanbanDeliveryStageLocal     = "local"
	KanbanDeliveryStageVerified  = "verified"
	KanbanDeliveryStageDelivered = "delivered"

	RequestNumberKindRequest = "request"
	RequestNumberKindCard    = "card"
)

type RequestNumberLookup struct {
	ShortID        int64  `json:"short_id"`
	Kind           string `json:"kind,omitempty"`
	RequestID      string `json:"request_id"`
	RequestShortID int64  `json:"request_short_id,omitempty"`
	CardID         string `json:"card_id,omitempty"`
	CardTitle      string `json:"card_title,omitempty"`
	CardStage      string `json:"card_stage,omitempty"`
	ProjectID      string `json:"project_id"`
	State          string `json:"state"`
}

type RequestDiffPatch struct {
	RequestID         string `json:"request_id"`
	CardID            string `json:"card_id,omitempty"`
	ResultVersion     int64  `json:"result_version,omitempty"`
	ProjectID         string `json:"project_id"`
	Scope             string `json:"scope"`
	BaseRevision      string `json:"base_revision,omitempty"`
	HeadRevision      string `json:"head_revision,omitempty"`
	Range             string `json:"range,omitempty"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	Patch             string `json:"patch"`
	Truncated         bool   `json:"truncated"`
	HiddenCount       int    `json:"hidden_count,omitempty"`
	ChangedFiles      int    `json:"changed_files"`
	Note              string `json:"note,omitempty"`
}

type Request struct {
	ID                    string                         `json:"id"`
	ShortID               int64                          `json:"short_id,omitempty"`
	ProjectID             string                         `json:"project_id"`
	Goal                  string                         `json:"goal"`
	DeliveryGoalID        string                         `json:"delivery_goal_id,omitempty"`
	FlowUnitID            string                         `json:"flow_unit_id,omitempty"`
	ProtocolVersion       string                         `json:"protocol_version,omitempty"`
	ReviewPolicy          string                         `json:"review_policy,omitempty"`
	ExecutionMode         string                         `json:"execution_mode,omitempty"`
	PinnedBaseRevision    string                         `json:"pinned_base_revision,omitempty"`
	State                 string                         `json:"state"`
	Coordinator           string                         `json:"coordinator"`
	ReviewRequired        bool                           `json:"review_required"`
	ReviewBudget          *RequestReviewBudget           `json:"review_budget,omitempty"`
	PlanApproval          *RequestPlanApproval           `json:"plan_approval,omitempty"`
	AcceptanceCriteria    *RequestAcceptanceCriteria     `json:"acceptance_criteria,omitempty"`
	AcceptanceStatus      RequestAcceptanceStatus        `json:"acceptance_status,omitempty"`
	AcceptanceChecks      []AcceptanceCheckOutcome       `json:"acceptance_checks,omitempty"`
	Progress              *RequestProgressSummary        `json:"progress,omitempty"`
	TaskProgress          *RequestTaskProgress           `json:"task_progress,omitempty"`
	Continuation          *RequestContinuation           `json:"continuation,omitempty"`
	Workspace             *RequestWorkspace              `json:"workspace"`
	Result                *RequestResult                 `json:"result"`
	ExternalClosure       *ExternalRequestClosure        `json:"external_closure,omitempty"`
	ProfileOverrides      []RequestProfileOverride       `json:"profile_overrides,omitempty"`
	ActiveCandidateCommit *RequestCandidateCommitSummary `json:"active_candidate_commit,omitempty"`
	DeliveryStage         string                         `json:"delivery_stage,omitempty"`
	CreatedAt             string                         `json:"created_at"`
}

// IsLegacyProtocol reports whether the request uses the pre-v0.3.0 workflow.
func (r Request) IsLegacyProtocol() bool {
	return r.ProtocolVersion == RequestProtocolLegacy
}

// UsesReviewFlow reports whether the request uses the in-stage review
// and intermediate acceptance workflow (review_flow_v1 or task_result_v1).
func (r Request) UsesReviewFlow() bool {
	return ProtocolUsesReviewFlow(r.ProtocolVersion)
}

// UsesTaskResult reports whether the request uses per-task deliverables and
// immutable CardResult versions (task_result_v1).
func (r Request) UsesTaskResult() bool {
	return ProtocolUsesTaskResult(r.ProtocolVersion)
}

// EffectiveReviewPolicy returns the resolved request review policy ("strict"
// by default, or "mvp" only when explicitly configured by the owner).
func (r Request) EffectiveReviewPolicy() string {
	return NormalizeRequestReviewPolicy(r.ReviewPolicy)
}

// UsesMVPReviewPolicy reports whether the request explicitly opted into the
// task_result_v1 MVP review policy.
func (r Request) UsesMVPReviewPolicy() bool {
	return r.UsesTaskResult() && r.EffectiveReviewPolicy() == RequestReviewPolicyMVP
}

// EffectiveExecutionMode returns "direct" or "coordinator" (defaulting empty
// historical records to "coordinator").
func (r Request) EffectiveExecutionMode() string {
	return NormalizeExecutionMode(r.ExecutionMode)
}

// IsDirectMode reports whether the request runs under the deterministic Go
// orchestrator without an LLM coordinator.
func (r Request) IsDirectMode() bool {
	return r.EffectiveExecutionMode() == ExecutionModeDirect
}

// HasSupportedProtocol reports whether the request protocol version is known to
// this binary. Unknown versions must be rejected fail-closed for writes and
// scheduling.
func (r Request) HasSupportedProtocol() bool {
	return SupportedRequestProtocol(r.ProtocolVersion)
}

type VerifiedCard struct {
	CardID   string `json:"card_id"`
	Version  int64  `json:"version"`
	Revision string `json:"revision"`
}

type RequestResult struct {
	Cards            []VerifiedCard           `json:"cards"`
	Revision         string                   `json:"revision"`
	Verification     string                   `json:"verification"`
	Summary          string                   `json:"summary,omitempty"`
	CriteriaVersion  int64                    `json:"criteria_version,omitempty"`
	AcceptanceChecks []AcceptanceCheckOutcome `json:"acceptance_checks,omitempty"`
	Author           string                   `json:"author"`
	CreatedAt        string                   `json:"created_at"`
}

// CardDependencyAcceptance pins the accepted version and revision of one direct
// dependency when a card receives intermediate acceptance.
type CardDependencyAcceptance struct {
	CardID   string `json:"card_id"`
	Version  int64  `json:"version"`
	Revision string `json:"revision"`
}

// CardAcceptance records a card's current intermediate acceptance in
// RequestProtocolReviewFlow. Clearing Acceptance revokes intermediate readiness.
type CardAcceptance struct {
	Version      int64                      `json:"version"`
	Revision     string                     `json:"revision"`
	Author       string                     `json:"author"`
	Reason       string                     `json:"reason"`
	AcceptedAt   string                     `json:"accepted_at"`
	Dependencies []CardDependencyAcceptance `json:"dependencies,omitempty"`
}

type RequestCard struct {
	ID                      string            `json:"id"`
	ShortID                 int64             `json:"short_id,omitempty"`
	RequestID               string            `json:"request_id"`
	Title                   string            `json:"title"`
	Spec                    *TaskSpec         `json:"spec,omitempty"`
	Developer               string            `json:"developer"`
	DependsOn               []string          `json:"depends_on"`
	State                   string            `json:"state"`
	Consultation            string            `json:"consultation,omitempty"`
	ReviewStatus            string            `json:"review_status,omitempty"`
	ReviewRound             int               `json:"review_round,omitempty"`
	Acceptance              *CardAcceptance   `json:"acceptance,omitempty"`
	Revision                string            `json:"revision"`
	Version                 int64             `json:"version"`
	Workspace               *RequestWorkspace `json:"workspace,omitempty"`
	ResultState             *CardResultState  `json:"result_state,omitempty"`
	ReviewBudget            *CardReviewBudget `json:"review_budget,omitempty"`
	DependenciesReady       *bool             `json:"dependencies_ready,omitempty"`
	UnsatisfiedDependencies []string          `json:"unsatisfied_dependencies,omitempty"`
}

// InConsultation reports whether the card is held in planned state for
// pre-implementation developer consultation until the coordinator approves it.
func (c RequestCard) InConsultation() bool {
	return c.Consultation == CardConsultationPending
}

// HasValidAcceptance reports whether the card currently holds a structurally
// valid intermediate acceptance for its presented revision in a review stage.
func (c RequestCard) HasValidAcceptance() bool {
	return CardReviewStage(c.State) &&
		c.ReviewStatus == CardReviewStatusAccepted &&
		c.Acceptance != nil &&
		c.Acceptance.Version > 0 &&
		c.Acceptance.Revision != "" &&
		c.Acceptance.Revision == c.Revision
}

// HasValidTaskResultAcceptance reports whether a task_result_v1 card currently
// holds a structurally valid acceptance (either in a post-submission review/PR
// stage awaiting publication, or already done locally).
func (c RequestCard) HasValidTaskResultAcceptance() bool {
	if (!CardReviewStage(c.State) && c.State != "done") ||
		c.ReviewStatus != CardReviewStatusAccepted ||
		c.Acceptance == nil ||
		c.Acceptance.Version <= 0 {
		return false
	}
	if c.Spec != nil && c.Spec.EffectiveDeliverableKind() == DeliverableKindArtifact {
		return true
	}
	return c.Acceptance.Revision != "" && c.Acceptance.Revision == c.Revision
}

type CardTransition struct {
	RequestID string `json:"request_id"`
	CardID    string `json:"card_id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Action    string `json:"action,omitempty"`
	Revision  string `json:"revision"`
	Version   int64  `json:"version"`
	Author    string `json:"author"`
	Reason    string `json:"reason"`
	CreatedAt string `json:"created_at"`
}

type ChannelMessage struct {
	ID            string                   `json:"id"`
	RequestID     string                   `json:"request_id"`
	Author        string                   `json:"author"`
	Recipient     string                   `json:"recipient"`
	Text          string                   `json:"text"`
	ResponderKind ExternalAssistanceSource `json:"responder_kind,omitempty"`
	CreatedAt     string                   `json:"created_at"`
}

type RequestDecision struct {
	ID             string                   `json:"id"`
	RequestID      string                   `json:"request_id"`
	Author         string                   `json:"author"`
	Recipient      string                   `json:"recipient"`
	Question       string                   `json:"question"`
	Options        []string                 `json:"options"`
	Recommendation string                   `json:"recommendation"`
	Scope          string                   `json:"scope"`
	ReviewID       string                   `json:"review_id,omitempty"`
	Choice         string                   `json:"choice"`
	AnsweredBy     string                   `json:"answered_by"`
	AnsweredAt     string                   `json:"answered_at"`
	ResponderKind  ExternalAssistanceSource `json:"responder_kind,omitempty"`
	CreatedAt      string                   `json:"created_at"`
}

func CardStage(s string) bool {
	switch s {
	case "planned", "development", "review", "testing", "pull_request", "release", "done":
		return true
	}
	return false
}

// CanDeveloperMoveCard reports whether the card's responsible developer may
// transition between from and to. Developers can only start planned work and
// submit a committed revision to review.
func CanDeveloperMoveCard(from, to string) bool {
	return (from == "planned" && to == "development") || (from == "development" && to == "review")
}

// CanCoordinatorMoveCard reports whether the request coordinator may advance a
// submitted card or return it to development. A local-only delivery can finish
// after review or testing; projects with a remote delivery boundary can
// continue through pull request and release. Returns to development are also
// allowed from done while the request remains open.
func CanCoordinatorMoveCard(from, to string) bool {
	switch from {
	case "review":
		return to == "testing" || to == "development" || to == "done"
	case "testing":
		return to == "development" || to == "pull_request" || to == "done"
	case "pull_request":
		return to == "development" || to == "release" || to == "done"
	case "release":
		return to == "development" || to == "done"
	case "done":
		return to == "development"
	default:
		return false
	}
}

// CanMoveCard reports whether any role can move a card from from to to.
func CanMoveCard(from, to string) bool {
	return CanDeveloperMoveCard(from, to) || CanCoordinatorMoveCard(from, to)
}

// CardReviewAction reports whether action is a recognized explicit in-stage
// review operation in RequestProtocolReviewFlow.
func CardReviewAction(action string) bool {
	switch action {
	case CardReviewActionAccept, CardReviewActionRework, CardReviewActionResubmit:
		return true
	}
	return false
}

// CardReviewStage reports whether stage is a post-submission stage where
// in-stage review actions (accept, rework, resubmit) apply.
func CardReviewStage(stage string) bool {
	switch stage {
	case "review", "testing", "pull_request", "release":
		return true
	}
	return false
}

// CanDeveloperAdvanceReviewFlowStage reports whether a developer may change a
// card's stage from from to to in RequestProtocolReviewFlow.
func CanDeveloperAdvanceReviewFlowStage(from, to string) bool {
	return (from == "planned" && to == "development") || (from == "development" && to == "review")
}

// CanCoordinatorAdvanceReviewFlowStage reports whether the coordinator may
// advance a submitted card between post-submission stages in
// RequestProtocolReviewFlow without manual done or rollback to development.
func CanCoordinatorAdvanceReviewFlowStage(from, to string) bool {
	switch from {
	case "review":
		return to == "testing"
	case "testing":
		return to == "pull_request"
	case "pull_request":
		return to == "release"
	default:
		return false
	}
}

// CanDeveloperPerformReviewAction reports whether a developer may execute an
// explicit in-stage review action. Role eligibility is decoupled from which
// post-submission stage the card occupies.
func CanDeveloperPerformReviewAction(stage, action string) bool {
	return CardReviewStage(stage) && action == CardReviewActionResubmit
}

// CanCoordinatorPerformReviewAction reports whether the coordinator may execute
// an explicit in-stage review action. Role eligibility is decoupled from which
// post-submission stage the card occupies.
func CanCoordinatorPerformReviewAction(stage, action string) bool {
	return CardReviewStage(stage) && (action == CardReviewActionAccept || action == CardReviewActionRework)
}

// CanDeveloperPerformReviewFlowMove reports whether a developer may perform a
// stage move or explicit in-stage review action in RequestProtocolReviewFlow.
func CanDeveloperPerformReviewFlowMove(from, to, reviewAction string) bool {
	if reviewAction != "" {
		return from == to && CanDeveloperPerformReviewAction(from, reviewAction)
	}
	return CanDeveloperAdvanceReviewFlowStage(from, to)
}

// CanCoordinatorPerformReviewFlowMove reports whether the coordinator may
// perform a stage move or explicit in-stage review action in
// RequestProtocolReviewFlow.
func CanCoordinatorPerformReviewFlowMove(from, to, reviewAction string) bool {
	if reviewAction != "" {
		return from == to && CanCoordinatorPerformReviewAction(from, reviewAction)
	}
	return CanCoordinatorAdvanceReviewFlowStage(from, to)
}

// CanPerformReviewFlowMove reports whether any role may perform a stage move or
// explicit in-stage review action in RequestProtocolReviewFlow.
func CanPerformReviewFlowMove(from, to, reviewAction string) bool {
	return CanDeveloperPerformReviewFlowMove(from, to, reviewAction) ||
		CanCoordinatorPerformReviewFlowMove(from, to, reviewAction)
}

// CanCoordinatorPerformTaskResultMove reports whether the coordinator may
// perform a stage move or explicit in-stage review action in task_result_v1.
// Unlike review_flow_v1, task_result_v1 owns pull_request and done as server
// acceptance/publication outcomes (only review -> testing is a manual stage
// advance) and permits rework on accepted pull_request or done cards while the
// request remains open.
func CanCoordinatorPerformTaskResultMove(from, to, reviewAction string) bool {
	if reviewAction == CardReviewActionRework && from == "done" && (to == "done" || to == "review") {
		return true
	}
	if reviewAction != "" {
		if from == to && (from == "review" || from == "testing") &&
			(reviewAction == CardReviewActionAccept || reviewAction == CardReviewActionRework) {
			return true
		}
		return from == "pull_request" && to == "pull_request" && reviewAction == CardReviewActionRework
	}
	return from == "review" && to == "testing"
}

// CanPerformTaskResultMove reports whether any role may perform a stage move or
// explicit in-stage review action in task_result_v1.
func CanPerformTaskResultMove(from, to, reviewAction string) bool {
	return CanDeveloperPerformReviewFlowMove(from, to, reviewAction) ||
		CanCoordinatorPerformTaskResultMove(from, to, reviewAction)
}
