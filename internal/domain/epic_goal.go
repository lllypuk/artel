package domain

import (
	"strings"
	"unicode/utf8"
)

const (
	EpicGoalMaxTextBytes          = 16384
	EpicGoalMaxCriterionDescBytes = 4096
	EpicGoalMaxBoundaryBytes      = 4096
	EpicGoalMaxItemTitleBytes     = 1024
	EpicGoalMaxItemSummaryBytes   = 4096
	EpicGoalMaxCommentBytes       = 4096
	EpicGoalMaxCriteria           = 64
	EpicGoalMaxBoundaries         = 64
	EpicGoalMaxDeliveryItems      = 32
)

// EpicGoalDecisionKind is the owner's explicit decision on one exact version of
// an epic goal proposal.
type EpicGoalDecisionKind string

const (
	EpicGoalDecisionApproved         EpicGoalDecisionKind = "approved"
	EpicGoalDecisionDeferred         EpicGoalDecisionKind = "deferred"
	EpicGoalDecisionRejected         EpicGoalDecisionKind = "rejected"
	EpicGoalDecisionChangesRequested EpicGoalDecisionKind = "changes_requested"
)

// ValidEpicGoalDecision reports whether kind is a supported owner decision.
func ValidEpicGoalDecision(kind EpicGoalDecisionKind) bool {
	switch kind {
	case EpicGoalDecisionApproved, EpicGoalDecisionDeferred, EpicGoalDecisionRejected, EpicGoalDecisionChangesRequested:
		return true
	default:
		return false
	}
}

// ValidEpicGoalKey reports whether key is a stable identifier suitable for
// criterion IDs and delivery scope item keys.
func ValidEpicGoalKey(key string) bool {
	return ValidEpicKey(key)
}

// EpicGoalCriterion is one verifiable acceptance condition in an epic goal version.
type EpicGoalCriterion struct {
	Check       string `json:"check,omitempty"`
	ID          string `json:"id"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// EpicGoalDeliveryItem identifies one deliverable unit in the epic delivery scope.
type EpicGoalDeliveryItem struct {
	DependsOn   []string `json:"depends_on,omitempty"`
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	Summary     string   `json:"summary,omitempty"`
	CriteriaIDs []string `json:"criteria_ids,omitempty"`
}

// EpicGoal is the project-scoped parent record grouping immutable condition
// versions, owner decisions, and explicitly linked implementation requests.
type EpicGoal struct {
	Brief          string `json:"brief,omitempty"`
	ID             string `json:"id"`
	ProjectID      string `json:"project_id"`
	EpicKey        string `json:"epic_key,omitempty"`
	CurrentVersion int64  `json:"current_version"`
	CreatedAt      string `json:"created_at"`
}

// EpicGoalVersion is one immutable snapshot of goal, criteria, boundaries,
// delivery composition, and linked request bindings. Owner decisions bind to
// its exact version number.
type EpicGoalVersion struct {
	ResearchTurnID  string                 `json:"research_turn_id,omitempty"`
	ResearchBaseSHA string                 `json:"research_base_sha,omitempty"`
	Diff            *EpicProposalDiff      `json:"diff,omitempty"`
	GoalID          string                 `json:"goal_id"`
	ProjectID       string                 `json:"project_id"`
	Version         int64                  `json:"version"`
	Goal            string                 `json:"goal"`
	Criteria        []EpicGoalCriterion    `json:"criteria"`
	Boundaries      []string               `json:"boundaries"`
	DeliveryScope   []EpicGoalDeliveryItem `json:"delivery_scope"`
	Requests        []EpicGoalRequestLink  `json:"requests,omitempty"`
	CreatedBy       string                 `json:"created_by"`
	CreatedAt       string                 `json:"created_at"`
}

// EpicGoalDecision records an immutable owner decision for one exact goal version.
type EpicGoalDecision struct {
	Requests    []EpicGoalRequestLink `json:"requests,omitempty"`
	ID          string                `json:"id"`
	GoalID      string                `json:"goal_id"`
	ProjectID   string                `json:"project_id"`
	GoalVersion int64                 `json:"goal_version"`
	Decision    EpicGoalDecisionKind  `json:"decision"`
	Actor       string                `json:"actor"`
	Comment     string                `json:"comment,omitempty"`
	CreatedAt   string                `json:"created_at"`
}

// EpicGoalRequestLink explicitly binds one implementation work request to an
// epic goal delivery scope item in the same project.
type EpicGoalRequestLink struct {
	ResultVersion   int64  `json:"result_version,omitempty"`
	GoalID          string `json:"goal_id"`
	ProjectID       string `json:"project_id"`
	RequestID       string `json:"request_id"`
	DeliveryItemKey string `json:"delivery_item_key"`
	GoalVersion     int64  `json:"goal_version,omitempty"`
	LinkedAt        string `json:"linked_at"`
}

// BackgroundOperationKind identifies one explicitly supported kind of daemon
// background work tracked in the shared background_operations queue.
type BackgroundOperationKind string

const (
	BackgroundOperationEpicResearch BackgroundOperationKind = "epic_research"
)

// ValidBackgroundOperationKind reports whether kind is explicitly supported.
func ValidBackgroundOperationKind(kind BackgroundOperationKind) bool {
	return kind == BackgroundOperationEpicResearch
}

// BackgroundOperationState is the shared lifecycle state of a queued daemon
// background operation used for slot accounting and crash recovery.
type BackgroundOperationState string

const (
	BackgroundOperationQueued     BackgroundOperationState = "queued"
	BackgroundOperationSetup      BackgroundOperationState = "setup"
	BackgroundOperationRunning    BackgroundOperationState = "running"
	BackgroundOperationSucceeded  BackgroundOperationState = "succeeded"
	BackgroundOperationFailed     BackgroundOperationState = "failed"
	BackgroundOperationSuperseded BackgroundOperationState = "superseded"
	BackgroundOperationUnknown    BackgroundOperationState = "unknown"
)

// ValidBackgroundOperationState reports whether state is a valid lifecycle state.
func ValidBackgroundOperationState(state BackgroundOperationState) bool {
	switch state {
	case BackgroundOperationQueued,
		BackgroundOperationSetup,
		BackgroundOperationRunning,
		BackgroundOperationSucceeded,
		BackgroundOperationFailed,
		BackgroundOperationSuperseded,
		BackgroundOperationUnknown:
		return true
	default:
		return false
	}
}

// EpicResearchState is the owner-visible state of an epic goal research attempt.
type EpicResearchState string

const (
	EpicResearchQueued     EpicResearchState = "queued"
	EpicResearchSetup      EpicResearchState = "setup"
	EpicResearchRunning    EpicResearchState = "running"
	EpicResearchProposed   EpicResearchState = "proposed"
	EpicResearchFailed     EpicResearchState = "failed"
	EpicResearchSuperseded EpicResearchState = "superseded"
	EpicResearchUnknown    EpicResearchState = "unknown"
)

// EpicResearchStateFromOperation maps a shared background operation state to
// the owner-visible epic research attempt state.
func EpicResearchStateFromOperation(state BackgroundOperationState) EpicResearchState {
	if state == BackgroundOperationSucceeded {
		return EpicResearchProposed
	}
	return EpicResearchState(state)
}

// EpicResearchAttempt is the owner-safe summary of one isolated coordinator
// research attempt for a managed epic goal. Absolute host paths and raw adapter
// output are intentionally excluded.
type EpicResearchAttempt struct {
	AttemptID       string            `json:"attempt_id"`
	GoalID          string            `json:"goal_id"`
	ProjectID       string            `json:"project_id"`
	State           EpicResearchState `json:"state"`
	ExpectedVersion int64             `json:"expected_version"`
	DecisionID      string            `json:"decision_id,omitempty"`
	BaseSHA         string            `json:"base_sha"`
	ReasonCode      string            `json:"reason_code,omitempty"`
	ProducedVersion int64             `json:"produced_version,omitempty"`
	CreatedAt       string            `json:"created_at"`
	UpdatedAt       string            `json:"updated_at"`
	StartedAt       string            `json:"started_at,omitempty"`
	FinishedAt      string            `json:"finished_at,omitempty"`
}

// EpicGoalView pairs the current goal and links with a page of immutable history.
type EpicGoalView struct {
	NextAfter string                `json:"next_after,omitempty"`
	Plans     []EpicPlanRef         `json:"plans,omitempty"`
	Research  *EpicResearchAttempt  `json:"research,omitempty"`
	Goal      EpicGoal              `json:"goal"`
	Versions  []EpicGoalVersion     `json:"versions"`
	Decisions []EpicGoalDecision    `json:"decisions"`
	Requests  []EpicGoalRequestLink `json:"requests"`
}

// CheckEpicGoalVersion validates an optimistic concurrency version for epic
// goal revisions and owner decisions.
func CheckEpicGoalVersion(expected, actual int64) error {
	if expected < 0 {
		return Invalid("non-negative expected version required")
	}
	if expected != actual {
		return &Error{Code: "conflict", Message: "epic goal version conflict", CurrentVersion: actual, HasCurrentVersion: true}
	}
	return nil
}

// ValidateEpicGoalDecisionActor ensures only the project owner may record an
// epic goal approval decision.
func ValidateEpicGoalDecisionActor(actor string) error {
	if actor != RequestOwner {
		return &Error{Code: "forbidden", Message: "only owner may decide epic goal approval"}
	}
	return nil
}

func validEpicGoalText(value string, maxBytes int, required bool) bool {
	return utf8.ValidString(value) && len(value) <= maxBytes && !strings.ContainsRune(value, 0) && (!required || strings.TrimSpace(value) != "")
}

func validateEpicGoalCriteria(criteria []EpicGoalCriterion, prev *EpicGoalVersion) (map[string]EpicGoalCriterion, error) {
	if len(criteria) < 1 || len(criteria) > EpicGoalMaxCriteria {
		return nil, Invalid("1 to 64 epic goal criteria required")
	}
	byID := make(map[string]EpicGoalCriterion, len(criteria))
	requiredCount := 0
	for _, c := range criteria {
		if !ValidEpicGoalKey(c.ID) || !validEpicGoalText(c.Description, EpicGoalMaxCriterionDescBytes, true) {
			return nil, Invalid("invalid epic goal criterion")
		}
		if _, dup := byID[c.ID]; dup {
			return nil, Invalid("duplicate epic goal criterion id")
		}
		byID[c.ID] = c
		if c.Required {
			requiredCount++
		}
	}
	if requiredCount == 0 {
		return nil, Invalid("at least one required epic goal criterion is mandatory")
	}
	if prev != nil {
		for _, old := range prev.Criteria {
			if !old.Required {
				continue
			}
			cur, ok := byID[old.ID]
			if !ok || !cur.Required {
				return nil, Conflict("mandatory epic goal criterion cannot be removed")
			}
		}
	}
	return byID, nil
}

func validateEpicGoalDeliveryScope(items []EpicGoalDeliveryItem, criteriaByID map[string]EpicGoalCriterion) error {
	if len(items) < 1 || len(items) > EpicGoalMaxDeliveryItems {
		return Invalid("1 to 32 epic goal delivery scope items required")
	}
	seenKeys := make(map[string]bool, len(items))
	for _, item := range items {
		if !ValidEpicGoalKey(item.Key) || seenKeys[item.Key] {
			return Invalid("invalid or duplicate delivery scope item key")
		}
		seenKeys[item.Key] = true
		if !validEpicGoalText(item.Title, EpicGoalMaxItemTitleBytes, true) ||
			!validEpicGoalText(item.Summary, EpicGoalMaxItemSummaryBytes, false) {
			return Invalid("invalid delivery scope item")
		}
		seenCrit := make(map[string]bool, len(item.CriteriaIDs))
		for _, cid := range item.CriteriaIDs {
			if _, ok := criteriaByID[cid]; !ok || seenCrit[cid] {
				return Invalid("invalid or duplicate delivery scope criterion reference")
			}
			seenCrit[cid] = true
		}
	}
	return nil
}

// ValidateEpicGoalVersion checks explicit links. Their results have no
// per-item version and cannot satisfy managed prerequisites.
func ValidateEpicGoalVersion(v EpicGoalVersion, prev *EpicGoalVersion) error {
	for _, item := range v.DeliveryScope {
		if len(item.DependsOn) > 0 {
			return Invalid("item dependencies require a managed goal")
		}
	}
	return validateEpicConditions(v, prev)
}

func validateEpicConditions(v EpicGoalVersion, prev *EpicGoalVersion) error {
	if !validEpicGoalText(v.Goal, EpicGoalMaxTextBytes, true) {
		return Invalid("epic goal text required")
	}
	criteriaByID, err := validateEpicGoalCriteria(v.Criteria, prev)
	if err != nil {
		return err
	}
	if len(v.Boundaries) < 1 || len(v.Boundaries) > EpicGoalMaxBoundaries {
		return Invalid("1 to 64 epic goal boundaries required")
	}
	for _, b := range v.Boundaries {
		if !validEpicGoalText(b, EpicGoalMaxBoundaryBytes, true) {
			return Invalid("invalid epic goal boundary")
		}
	}
	return validateEpicGoalDeliveryScope(v.DeliveryScope, criteriaByID)
}
