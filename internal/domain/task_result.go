package domain

import "strings"

const (
	ProjectWorkspaceModeGit  = "git"
	ProjectWorkspaceModeNone = "none"

	DeliverableKindGit      = "git"
	DeliverableKindArtifact = "artifact"

	DeliveryTargetLocal = "local"
	DeliveryTargetMR    = "mr"

	CardAcceptanceStateNone             = "none"
	CardAcceptanceStateCandidate        = "candidate"
	CardAcceptanceStateAccepted         = "accepted"
	CardAcceptanceStateReworkRequested  = "rework_requested"
	CardAcceptanceStateReverifyRequired = "reverify_required"

	CardPublicationStateNone                    = "none"
	CardPublicationStatePendingPublish          = "pending_publish"
	CardPublicationStateAwaitingPublishApproval = "awaiting_publish_approval"
	CardPublicationStateAwaitingDestination     = "awaiting_destination"
	CardPublicationStatePublishing              = "publishing"
	CardPublicationStatePublished               = "published"
	CardPublicationStateUnknown                 = "unknown"
	CardPublicationStateNotApplied              = "not_applied"
)

// ValidProjectWorkspaceMode reports whether m is a supported project workspace mode.
func ValidProjectWorkspaceMode(m string) bool {
	return m == "" || m == ProjectWorkspaceModeGit || m == ProjectWorkspaceModeNone
}

// NormalizeProjectWorkspaceMode resolves an empty workspace mode to git.
func NormalizeProjectWorkspaceMode(m string) string {
	if m == ProjectWorkspaceModeNone {
		return ProjectWorkspaceModeNone
	}
	return ProjectWorkspaceModeGit
}

// ValidDeliverableKind reports whether kind is a supported task deliverable kind.
func ValidDeliverableKind(kind string) bool {
	return kind == "" || kind == DeliverableKindGit || kind == DeliverableKindArtifact
}

// ValidDeliveryTarget reports whether target is a supported task delivery target.
func ValidDeliveryTarget(target string) bool {
	return target == "" || target == DeliveryTargetLocal || target == DeliveryTargetMR
}

// ValidCardPublicationState reports whether state is a canonical publication state.
func ValidCardPublicationState(state string) bool {
	switch state {
	case CardPublicationStateNone,
		CardPublicationStatePendingPublish,
		CardPublicationStateAwaitingPublishApproval,
		CardPublicationStateAwaitingDestination,
		CardPublicationStatePublishing,
		CardPublicationStatePublished,
		CardPublicationStateUnknown,
		CardPublicationStateNotApplied:
		return true
	default:
		return false
	}
}

// TaskSpec defines the coordinator-authored deliverable contract for one task
// card in task_result_v1.
type TaskSpec struct {
	Subject            string `json:"subject,omitempty"`
	ExpectedResult     string `json:"expected_result,omitempty"`
	DeliverableKind    string `json:"deliverable_kind,omitempty"`
	DeliveryTarget     string `json:"delivery_target,omitempty"`
	AcceptanceCriteria string `json:"acceptance_criteria,omitempty"`
	VerificationMethod string `json:"verification_method,omitempty"`
	ManualFallback     string `json:"manual_fallback,omitempty"`
	Exclusions         string `json:"exclusions,omitempty"`
}

// EffectiveDeliverableKind returns the resolved deliverable kind ("git" default).
func (s *TaskSpec) EffectiveDeliverableKind() string {
	if s != nil && s.DeliverableKind == DeliverableKindArtifact {
		return DeliverableKindArtifact
	}
	return DeliverableKindGit
}

// EffectiveDeliveryTarget returns the resolved delivery target ("local" default).
func (s *TaskSpec) EffectiveDeliveryTarget() string {
	if s != nil && s.DeliveryTarget == DeliveryTargetMR {
		return DeliveryTargetMR
	}
	return DeliveryTargetLocal
}

// Validate checks task specification field bounds and compatibility.
func (s *TaskSpec) Validate() error {
	if s == nil {
		return nil
	}
	if !ValidDeliverableKind(s.DeliverableKind) {
		return Invalid("deliverable_kind must be git or artifact")
	}
	if !ValidDeliveryTarget(s.DeliveryTarget) {
		return Invalid("delivery_target must be local or mr")
	}
	if s.EffectiveDeliverableKind() == DeliverableKindArtifact && s.EffectiveDeliveryTarget() == DeliveryTargetMR {
		return Invalid("artifact tasks cannot use delivery_target=mr")
	}
	for _, field := range []struct {
		name string
		val  string
		max  int
	}{
		{"subject", s.Subject, 1024},
		{"expected_result", s.ExpectedResult, 2048},
		{"acceptance_criteria", s.AcceptanceCriteria, 4096},
		{"verification_method", s.VerificationMethod, 2048},
		{"manual_fallback", s.ManualFallback, 2048},
		{"exclusions", s.Exclusions, 2048},
	} {
		if field.val == "" {
			continue
		}
		if err := ValidateText(field.val, 1, field.max); err != nil {
			return Invalid("invalid task spec " + field.name)
		}
	}
	return nil
}

// ValidateRequiredForTaskResult enforces the executable task_result_v1 server
// contract: every task card must declare its expected_result,
// acceptance_criteria, and verification_method alongside valid deliverable and
// delivery target fields.
func (s *TaskSpec) ValidateRequiredForTaskResult() error {
	if s == nil {
		return Invalid("task_result_v1 requires spec with expected_result, acceptance_criteria, and verification_method")
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(s.ExpectedResult) == "" {
		return Invalid("task_result_v1 requires spec.expected_result")
	}
	if strings.TrimSpace(s.AcceptanceCriteria) == "" {
		return Invalid("task_result_v1 requires spec.acceptance_criteria")
	}
	if strings.TrimSpace(s.VerificationMethod) == "" {
		return Invalid("task_result_v1 requires spec.verification_method")
	}
	return nil
}

// Normalize returns a canonical copy of TaskSpec with defaults populated when
// any field is specified, or defaults suitable for task_result_v1.
func (s *TaskSpec) Normalize() *TaskSpec {
	if s == nil {
		return &TaskSpec{
			DeliverableKind: DeliverableKindGit,
			DeliveryTarget:  DeliveryTargetLocal,
		}
	}
	cp := *s
	cp.Subject = strings.TrimSpace(cp.Subject)
	cp.ExpectedResult = strings.TrimSpace(cp.ExpectedResult)
	cp.AcceptanceCriteria = strings.TrimSpace(cp.AcceptanceCriteria)
	cp.VerificationMethod = strings.TrimSpace(cp.VerificationMethod)
	cp.DeliverableKind = cp.EffectiveDeliverableKind()
	cp.DeliveryTarget = cp.EffectiveDeliveryTarget()
	return &cp
}

// CardResultDependency pins the exact accepted upstream deliverable version
// consumed when a dependent task's result was created.
type CardResultDependency struct {
	CardID          string `json:"card_id"`
	ResultVersion   int64  `json:"result_version"`
	DeliverableKind string `json:"deliverable_kind"`
	Revision        string `json:"revision,omitempty"`
	ArtifactID      string `json:"artifact_id,omitempty"`
	ArtifactDigest  string `json:"artifact_digest,omitempty"`
}

// CardResult is one immutable versioned deliverable snapshot produced by a task
// card in task_result_v1.
type CardResult struct {
	ID                string                 `json:"id"`
	RequestID         string                 `json:"request_id"`
	CardID            string                 `json:"card_id"`
	ResultVersion     int64                  `json:"result_version"`
	CardVersion       int64                  `json:"card_version"`
	DeliverableKind   string                 `json:"deliverable_kind"`
	DeliveryTarget    string                 `json:"delivery_target"`
	BaseRevision      string                 `json:"base_revision,omitempty"`
	HeadRevision      string                 `json:"head_revision,omitempty"`
	Branch            string                 `json:"branch,omitempty"`
	ArtifactID        string                 `json:"artifact_id,omitempty"`
	ArtifactMediaType string                 `json:"artifact_media_type,omitempty"`
	ArtifactDigest    string                 `json:"artifact_digest,omitempty"`
	ArtifactSizeBytes int64                  `json:"artifact_size_bytes,omitempty"`
	ArtifactContent   string                 `json:"artifact_content,omitempty"`
	Summary           string                 `json:"summary,omitempty"`
	Evidence          string                 `json:"evidence,omitempty"`
	Dependencies      []CardResultDependency `json:"dependencies,omitempty"`
	Author            string                 `json:"author"`
	CreatedAt         string                 `json:"created_at"`
}

// CardResultState tracks a task card's mutable acceptance and publication
// pointers over its immutable CardResult history.
type CardResultState struct {
	CardID                string `json:"card_id"`
	LatestResultVersion   int64  `json:"latest_result_version"`
	AcceptedResultVersion int64  `json:"accepted_result_version,omitempty"`
	AcceptedAt            string `json:"accepted_at,omitempty"`
	AcceptedBy            string `json:"accepted_by,omitempty"`
	AcceptedReason        string `json:"accepted_reason,omitempty"`
	AcceptanceState       string `json:"acceptance_state"`
	DeliveryTarget        string `json:"delivery_target"`
	PublicationState      string `json:"publication_state"`
	PublicationRef        string `json:"publication_ref,omitempty"`
	UpdatedAt             string `json:"updated_at,omitempty"`
}

// RequestTaskProgress aggregates task-level completion, acceptance, and
// publication progress onto a Request without introducing an intermediate layer.
type RequestTaskProgress struct {
	Total                 int `json:"total"`
	Completed             int `json:"completed"`
	AcceptedLocally       int `json:"accepted_locally"`
	AwaitingPublication   int `json:"awaiting_publication"`
	InProgress            int `json:"in_progress"`
	Blocked               int `json:"blocked"`
	WaitingOnDependencies int `json:"waiting_on_dependencies"`
	Remaining             int `json:"remaining"`
}
