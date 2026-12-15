package domain

import (
	"strings"
	"unicode/utf8"
)

// DeliveryAction identifies one of the four explicit, independent external
// delivery capabilities that an owner may allow for a project's verified
// request revisions. All four are disallowed by default (local-only).
type DeliveryAction string

const (
	DeliveryActionPublishBranch     DeliveryAction = "publish_branch"
	DeliveryActionCreatePullRequest DeliveryAction = "create_pull_request"
	DeliveryActionMergeTargetBranch DeliveryAction = "merge_target_branch"
	DeliveryActionRelease           DeliveryAction = "release"

	RuntimeDeliveryScopeLocal = "local_verified_git_revision"

	RevisionDeliveryStateInProgress = "in_progress"
	RevisionDeliveryStateSucceeded  = "succeeded"
	RevisionDeliveryStateUnknown    = "unknown"
	RevisionDeliveryStateNotApplied = "not_applied"

	RevisionDeliveryUnknownResponseLost   = "response_lost"
	RevisionDeliveryUnknownTimeout        = "timeout"
	RevisionDeliveryUnknownInterrupted    = "interrupted"
	RevisionDeliveryUnknownDaemonRestart  = "daemon_restart"
	RevisionDeliveryUnknownAmbiguousError = "ambiguous_error"

	RevisionDeliveryResolveConfirmSucceeded  = "confirm_succeeded"
	RevisionDeliveryResolveConfirmNotApplied = "confirm_not_applied"
)

// AllDeliveryActions returns the four canonical delivery actions in stable order.
func AllDeliveryActions() []DeliveryAction {
	return []DeliveryAction{
		DeliveryActionPublishBranch,
		DeliveryActionCreatePullRequest,
		DeliveryActionMergeTargetBranch,
		DeliveryActionRelease,
	}
}

// ValidDeliveryAction reports whether action is one of the four explicit delivery actions.
func ValidDeliveryAction(action DeliveryAction) bool {
	switch action {
	case DeliveryActionPublishBranch,
		DeliveryActionCreatePullRequest,
		DeliveryActionMergeTargetBranch,
		DeliveryActionRelease:
		return true
	default:
		return false
	}
}

// ValidRevisionDeliveryResolution reports whether resolution is an accepted
// owner reconciliation action for an unknown revision delivery outcome.
func ValidRevisionDeliveryResolution(resolution string) bool {
	return resolution == RevisionDeliveryResolveConfirmSucceeded ||
		resolution == RevisionDeliveryResolveConfirmNotApplied
}

// DeliveryPermissions holds the four independent, explicit external delivery
// permissions. The zero value is local-only (all actions disallowed).
type DeliveryPermissions struct {
	PublishBranch     bool `json:"publish_branch"`
	CreatePullRequest bool `json:"create_pull_request"`
	MergeTargetBranch bool `json:"merge_target_branch"`
	Release           bool `json:"release"`
}

// Allows reports whether action is explicitly allowed.
func (p DeliveryPermissions) Allows(action DeliveryAction) bool {
	switch action {
	case DeliveryActionPublishBranch:
		return p.PublishBranch
	case DeliveryActionCreatePullRequest:
		return p.CreatePullRequest
	case DeliveryActionMergeTargetBranch:
		return p.MergeTargetBranch
	case DeliveryActionRelease:
		return p.Release
	default:
		return false
	}
}

// IsLocalOnly reports whether all four external delivery actions are disallowed.
func (p DeliveryPermissions) IsLocalOnly() bool {
	return !p.PublishBranch && !p.CreatePullRequest && !p.MergeTargetBranch && !p.Release
}

// Intersect returns the component-wise conjunction of two permission sets.
func (p DeliveryPermissions) Intersect(other DeliveryPermissions) DeliveryPermissions {
	return DeliveryPermissions{
		PublishBranch:     p.PublishBranch && other.PublishBranch,
		CreatePullRequest: p.CreatePullRequest && other.CreatePullRequest,
		MergeTargetBranch: p.MergeTargetBranch && other.MergeTargetBranch,
		Release:           p.Release && other.Release,
	}
}

// DeliveryPermissionsPatch carries optional explicit owner updates for the four
// independent delivery permissions.
type DeliveryPermissionsPatch struct {
	PublishBranch     *bool `json:"publish_branch,omitempty"`
	CreatePullRequest *bool `json:"create_pull_request,omitempty"`
	MergeTargetBranch *bool `json:"merge_target_branch,omitempty"`
	Release           *bool `json:"release,omitempty"`
}

// IsEmpty reports whether no permission field is specified.
func (p DeliveryPermissionsPatch) IsEmpty() bool {
	return p.PublishBranch == nil &&
		p.CreatePullRequest == nil &&
		p.MergeTargetBranch == nil &&
		p.Release == nil
}

// ApplyToProject returns the updated project permissions after applying any
// explicitly provided fields in p over current.
func (p DeliveryPermissionsPatch) ApplyToProject(current DeliveryPermissions) DeliveryPermissions {
	next := current
	if p.PublishBranch != nil {
		next.PublishBranch = *p.PublishBranch
	}
	if p.CreatePullRequest != nil {
		next.CreatePullRequest = *p.CreatePullRequest
	}
	if p.MergeTargetBranch != nil {
		next.MergeTargetBranch = *p.MergeTargetBranch
	}
	if p.Release != nil {
		next.Release = *p.Release
	}
	return next
}

// RequestDeliveryLimit stores optional owner-configured per-request delivery
// bounds. A request may only narrow current project permissions; a nil field
// defers to the current project policy, false always disallows the action, and
// a previously recorded true is clamped to false whenever the current project
// policy disallows that action.
type RequestDeliveryLimit struct {
	PublishBranch     *bool `json:"publish_branch,omitempty"`
	CreatePullRequest *bool `json:"create_pull_request,omitempty"`
	MergeTargetBranch *bool `json:"merge_target_branch,omitempty"`
	Release           *bool `json:"release,omitempty"`
}

// IsEmpty reports whether no request-level bound is set.
func (l RequestDeliveryLimit) IsEmpty() bool {
	return l.PublishBranch == nil &&
		l.CreatePullRequest == nil &&
		l.MergeTargetBranch == nil &&
		l.Release == nil
}

// Merge returns a copy of l updated with any explicitly set fields in patch.
func (l RequestDeliveryLimit) Merge(patch DeliveryPermissionsPatch) RequestDeliveryLimit {
	next := l
	if patch.PublishBranch != nil {
		v := *patch.PublishBranch
		next.PublishBranch = &v
	}
	if patch.CreatePullRequest != nil {
		v := *patch.CreatePullRequest
		next.CreatePullRequest = &v
	}
	if patch.MergeTargetBranch != nil {
		v := *patch.MergeTargetBranch
		next.MergeTargetBranch = &v
	}
	if patch.Release != nil {
		v := *patch.Release
		next.Release = &v
	}
	return next
}

// ExceedsProject returns every delivery action that l explicitly tries to allow
// (*field == true) while the current project permissions disallow it.
func (l RequestDeliveryLimit) ExceedsProject(project DeliveryPermissions) []DeliveryAction {
	exceeded := []DeliveryAction{}
	check := func(limit *bool, allowed bool, action DeliveryAction) {
		if limit != nil && *limit && !allowed {
			exceeded = append(exceeded, action)
		}
	}
	check(l.PublishBranch, project.PublishBranch, DeliveryActionPublishBranch)
	check(l.CreatePullRequest, project.CreatePullRequest, DeliveryActionCreatePullRequest)
	check(l.MergeTargetBranch, project.MergeTargetBranch, DeliveryActionMergeTargetBranch)
	check(l.Release, project.Release, DeliveryActionRelease)
	return exceeded
}

// Apply evaluates effective permissions by intersecting current project
// permissions with this request's bounds. Any stale true bound in l whose
// corresponding project permission is currently false is clamped to false and
// reported in clamped.
func (l RequestDeliveryLimit) Apply(project DeliveryPermissions) (effective DeliveryPermissions, clamped []DeliveryAction) {
	clamped = []DeliveryAction{}
	eval := func(projAllowed bool, reqBound *bool, action DeliveryAction) bool {
		if reqBound == nil {
			return projAllowed
		}
		if !*reqBound {
			return false
		}
		if !projAllowed {
			clamped = append(clamped, action)
			return false
		}
		return true
	}
	effective = DeliveryPermissions{
		PublishBranch:     eval(project.PublishBranch, l.PublishBranch, DeliveryActionPublishBranch),
		CreatePullRequest: eval(project.CreatePullRequest, l.CreatePullRequest, DeliveryActionCreatePullRequest),
		MergeTargetBranch: eval(project.MergeTargetBranch, l.MergeTargetBranch, DeliveryActionMergeTargetBranch),
		Release:           eval(project.Release, l.Release, DeliveryActionRelease),
	}
	return effective, clamped
}

// ProjectDeliveryPolicy is the owner-configured delivery boundary policy for a
// project, alongside truthful runtime availability metadata.
type ProjectDeliveryPolicy struct {
	ProjectID                      string              `json:"project_id"`
	Permissions                    DeliveryPermissions `json:"permissions"`
	Version                        int64               `json:"version"`
	UpdatedAt                      string              `json:"updated_at,omitempty"`
	RuntimeExternalDeliveryEnabled bool                `json:"runtime_external_delivery_enabled"`
	RuntimeDeliveryScope           string              `json:"runtime_delivery_scope"`
}

// RequestDeliveryPolicy is the diagnostic snapshot combining current project
// permissions, request narrowing bounds, computed effective permissions, and
// any stale request permissions clamped by current project policy.
type RequestDeliveryPolicy struct {
	RequestID                      string               `json:"request_id"`
	ProjectID                      string               `json:"project_id"`
	ProjectPolicy                  DeliveryPermissions  `json:"project_policy"`
	ProjectPolicyVersion           int64                `json:"project_policy_version"`
	RequestLimit                   RequestDeliveryLimit `json:"request_limit"`
	RequestLimitVersion            int64                `json:"request_limit_version"`
	Effective                      DeliveryPermissions  `json:"effective"`
	ClampedByProject               []DeliveryAction     `json:"clamped_by_project"`
	UpdatedAt                      string               `json:"updated_at,omitempty"`
	RuntimeExternalDeliveryEnabled bool                 `json:"runtime_external_delivery_enabled"`
	RuntimeDeliveryScope           string               `json:"runtime_delivery_scope"`
}

// RevisionDelivery is the durable record of one external delivery execution
// attempt lifecycle bound to a closed request's verified Git revision.
type RevisionDelivery struct {
	Seq                  int64          `json:"seq"`
	ID                   string         `json:"id"`
	RequestID            string         `json:"request_id"`
	ProjectID            string         `json:"project_id"`
	Action               DeliveryAction `json:"action"`
	VerifiedRevision     string         `json:"verified_revision"`
	BaseRevision         string         `json:"base_revision"`
	Branch               string         `json:"branch"`
	State                string         `json:"state"`
	Version              int64          `json:"version"`
	AttemptCount         int            `json:"attempt_count"`
	ActiveAttemptID      string         `json:"active_attempt_id,omitempty"`
	ProjectPolicyVersion int64          `json:"project_policy_version"`
	RequestLimitVersion  int64          `json:"request_limit_version"`
	ExternalRef          string         `json:"external_ref,omitempty"`
	OutcomeSummary       string         `json:"outcome_summary,omitempty"`
	UnknownReason        string         `json:"unknown_reason,omitempty"`
	FailureReason        string         `json:"failure_reason,omitempty"`
	Resolution           string         `json:"resolution,omitempty"`
	ResolutionReason     string         `json:"resolution_reason,omitempty"`
	CreatedAt            string         `json:"created_at"`
	UpdatedAt            string         `json:"updated_at"`
	FinishedAt           *string        `json:"finished_at"`
	ResolvedAt           *string        `json:"resolved_at"`
}

// RevisionDeliveryAttempt records one discrete invocation of a delivery target.
type RevisionDeliveryAttempt struct {
	ID            string  `json:"id"`
	DeliveryID    string  `json:"delivery_id"`
	AttemptNumber int     `json:"attempt_number"`
	State         string  `json:"state"`
	ExternalRef   string  `json:"external_ref,omitempty"`
	FailureReason string  `json:"failure_reason,omitempty"`
	UnknownReason string  `json:"unknown_reason,omitempty"`
	StartedAt     string  `json:"started_at"`
	FinishedAt    *string `json:"finished_at"`
	Resolution    string  `json:"resolution,omitempty"`
	ResolvedAt    *string `json:"resolved_at"`
}

// RevisionDeliveryRecoveryGuide explains how an owner reconciles an uncertain
// or interrupted delivery without causing duplicate external publications.
type RevisionDeliveryRecoveryGuide struct {
	State          string   `json:"state"`
	UnknownReason  string   `json:"unknown_reason,omitempty"`
	Action         string   `json:"action"`
	VerifyRevision string   `json:"verify_revision"`
	VerifyBranch   string   `json:"verify_branch"`
	Steps          []string `json:"steps"`
}

// RevisionDeliveryDetail pairs a durable delivery record with its attempts and
// optional recovery instructions when the outcome is uncertain.
type RevisionDeliveryDetail struct {
	Delivery RevisionDelivery               `json:"delivery"`
	Attempts []RevisionDeliveryAttempt      `json:"attempts"`
	Recovery *RevisionDeliveryRecoveryGuide `json:"recovery,omitempty"`
}

// BuildRevisionDeliveryRecoveryGuide constructs actionable reconciliation steps
// when a delivery is in unknown or in_progress state.
func BuildRevisionDeliveryRecoveryGuide(d RevisionDelivery) *RevisionDeliveryRecoveryGuide {
	if d.State == RevisionDeliveryStateInProgress {
		return &RevisionDeliveryRecoveryGuide{
			State:          d.State,
			Action:         string(d.Action),
			VerifyRevision: d.VerifiedRevision,
			VerifyBranch:   d.Branch,
			Steps: []string{
				"An attempt is currently in_progress; do not repeat this delivery action.",
				"Wait for the active attempt to complete, or wait for daemon restart recovery to transition an interrupted in_progress record to unknown.",
				"Owner reconciliation via artelctl requests delivery-resolve is only permitted once the delivery state is unknown.",
			},
		}
	}
	if d.State != RevisionDeliveryStateUnknown {
		return nil
	}
	steps := []string{
		"Do not repeat this delivery action automatically while outcome is uncertain.",
		"Inspect the target system for action " + string(d.Action) + " matching branch " + d.Branch + " and verified revision " + d.VerifiedRevision + ".",
		"If the target already reflects this verified revision, reconcile with: artelctl requests delivery-resolve --request " + d.RequestID + " --delivery " + d.ID + " --expected-version <VERSION> --resolution confirm_succeeded --reason \"<evidence>\" [--external-ref <ref>].",
		"If you confirmed nothing was applied externally, reconcile with: artelctl requests delivery-resolve --request " + d.RequestID + " --delivery " + d.ID + " --expected-version <VERSION> --resolution confirm_not_applied --reason \"<evidence>\".",
	}
	return &RevisionDeliveryRecoveryGuide{
		State:          d.State,
		UnknownReason:  d.UnknownReason,
		Action:         string(d.Action),
		VerifyRevision: d.VerifiedRevision,
		VerifyBranch:   d.Branch,
		Steps:          steps,
	}
}

// ValidDeliveryExternalRef validates an optional sanitized external reference
// (such as a branch ref, PR identifier, merge commit SHA, or release tag).
func ValidDeliveryExternalRef(ref string) bool {
	if ref == "" {
		return true
	}
	if len(ref) > 256 || !utf8.ValidString(ref) || strings.TrimSpace(ref) != ref {
		return false
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
