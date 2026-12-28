package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MergeTrainItemState is the durable lifecycle state of one task's MR slot in
// the sequential per-(repository, target_branch) merge train (Epic 23).
type MergeTrainItemState string

const (
	MergeTrainStateWaitingRequest      MergeTrainItemState = "waiting_request"
	MergeTrainStateWaitingDependency   MergeTrainItemState = "waiting_dependency"
	MergeTrainStateQueued              MergeTrainItemState = "queued"
	MergeTrainStateAssembling          MergeTrainItemState = "assembling"
	MergeTrainStateVerifying           MergeTrainItemState = "verifying"
	MergeTrainStatePublishing          MergeTrainItemState = "publishing"
	MergeTrainStateMROpenCIPending     MergeTrainItemState = "mr_open_ci_pending"
	MergeTrainStateMerging             MergeTrainItemState = "merging"
	MergeTrainStateAwaitingManualMerge MergeTrainItemState = "awaiting_manual_merge"
	MergeTrainStateNeedsRework         MergeTrainItemState = "needs_rework"
	MergeTrainStateNeedsDecision       MergeTrainItemState = "needs_decision"
	MergeTrainStateReconcileRequired   MergeTrainItemState = "reconcile_required"
	MergeTrainStateMerged              MergeTrainItemState = "merged"
	MergeTrainStateCancelled           MergeTrainItemState = "cancelled"
)

// ValidMergeTrainItemState reports whether s is a valid merge train item state.
func ValidMergeTrainItemState(s MergeTrainItemState) bool {
	switch s {
	case MergeTrainStateWaitingRequest,
		MergeTrainStateWaitingDependency,
		MergeTrainStateQueued,
		MergeTrainStateAssembling,
		MergeTrainStateVerifying,
		MergeTrainStatePublishing,
		MergeTrainStateMROpenCIPending,
		MergeTrainStateMerging,
		MergeTrainStateAwaitingManualMerge,
		MergeTrainStateNeedsRework,
		MergeTrainStateNeedsDecision,
		MergeTrainStateReconcileRequired,
		MergeTrainStateMerged,
		MergeTrainStateCancelled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether the merge train item has finished its lifecycle.
func (s MergeTrainItemState) IsTerminal() bool {
	return s == MergeTrainStateMerged || s == MergeTrainStateCancelled
}

// IsActiveExecution reports whether this item currently holds the sequential
// execution head of its (repo_queue_key, target_branch) queue.
func (s MergeTrainItemState) IsActiveExecution() bool {
	switch s {
	case MergeTrainStateAssembling,
		MergeTrainStateVerifying,
		MergeTrainStatePublishing,
		MergeTrainStateMerging:
		return true
	default:
		return false
	}
}

// MergeTrainMRState tracks the observed state of a task's merge request.
type MergeTrainMRState string

const (
	MergeTrainMRStateNone   MergeTrainMRState = ""
	MergeTrainMRStateOpen   MergeTrainMRState = "open"
	MergeTrainMRStateMerged MergeTrainMRState = "merged"
	MergeTrainMRStateClosed MergeTrainMRState = "closed"
)

// ValidMergeTrainMRState reports whether s is a supported MR state.
func ValidMergeTrainMRState(s MergeTrainMRState) bool {
	switch s {
	case MergeTrainMRStateNone, MergeTrainMRStateOpen, MergeTrainMRStateMerged, MergeTrainMRStateClosed:
		return true
	default:
		return false
	}
}

// MergeTrainCIStatus tracks external CI state for an exact (base, head) pair.
type MergeTrainCIStatus string

const (
	MergeTrainCINone    MergeTrainCIStatus = ""
	MergeTrainCIPending MergeTrainCIStatus = "pending"
	MergeTrainCIRunning MergeTrainCIStatus = "running"
	MergeTrainCIPassed  MergeTrainCIStatus = "passed"
	MergeTrainCIFailed  MergeTrainCIStatus = "failed"
	MergeTrainCIStale   MergeTrainCIStatus = "stale"
	MergeTrainCIUnknown MergeTrainCIStatus = "unknown"
)

// ValidMergeTrainCIStatus reports whether s is a supported CI status.
func ValidMergeTrainCIStatus(s MergeTrainCIStatus) bool {
	switch s {
	case MergeTrainCINone,
		MergeTrainCIPending,
		MergeTrainCIRunning,
		MergeTrainCIPassed,
		MergeTrainCIFailed,
		MergeTrainCIStale,
		MergeTrainCIUnknown:
		return true
	default:
		return false
	}
}

// MergeTrainIntentAction identifies one external write-ahead step for a task MR.
type MergeTrainIntentAction string

const (
	MergeTrainIntentPublishBranch MergeTrainIntentAction = "publish_branch"
	MergeTrainIntentUpsertMR      MergeTrainIntentAction = "upsert_mr"
	MergeTrainIntentMergeMR       MergeTrainIntentAction = "merge_mr"
)

// ValidMergeTrainIntentAction reports whether a is a valid write-ahead action.
func ValidMergeTrainIntentAction(a MergeTrainIntentAction) bool {
	switch a {
	case MergeTrainIntentPublishBranch, MergeTrainIntentUpsertMR, MergeTrainIntentMergeMR:
		return true
	default:
		return false
	}
}

// DeliveryActionForIntent maps a merge train external intent to the Epic 8
// delivery permission required to execute it.
func DeliveryActionForIntent(a MergeTrainIntentAction) DeliveryAction {
	switch a {
	case MergeTrainIntentPublishBranch:
		return DeliveryActionPublishBranch
	case MergeTrainIntentUpsertMR:
		return DeliveryActionCreatePullRequest
	case MergeTrainIntentMergeMR:
		return DeliveryActionMergeTargetBranch
	default:
		return ""
	}
}

// MergeTrainAttemptOutcome classifies a single assembled candidate evaluation.
type MergeTrainAttemptOutcome string

const (
	MergeTrainAttemptRunning     MergeTrainAttemptOutcome = "running"
	MergeTrainAttemptPassed      MergeTrainAttemptOutcome = "passed"
	MergeTrainAttemptFailed      MergeTrainAttemptOutcome = "failed"
	MergeTrainAttemptConflict    MergeTrainAttemptOutcome = "conflict"
	MergeTrainAttemptStale       MergeTrainAttemptOutcome = "stale"
	MergeTrainAttemptInterrupted MergeTrainAttemptOutcome = "interrupted"
)

// MergeTrainDecisionAction is an explicit owner decision for needs_decision items.
type MergeTrainDecisionAction string

const (
	MergeTrainDecisionReopenMR MergeTrainDecisionAction = "reopen_mr"
	MergeTrainDecisionCancel   MergeTrainDecisionAction = "cancel"
)

// ValidMergeTrainDecisionAction reports whether a is a supported owner decision.
func ValidMergeTrainDecisionAction(a MergeTrainDecisionAction) bool {
	return a == MergeTrainDecisionReopenMR || a == MergeTrainDecisionCancel
}

const (
	MergeTrainBranchPrefix = "artel/mr/"

	MergeTrainReasonWaitingRequest           = "waiting_request"
	MergeTrainReasonWaitingDependency        = "waiting_dependency"
	MergeTrainReasonWaitingHead              = "waiting_head"
	MergeTrainReasonBaseDrifted              = "base_drifted"
	MergeTrainReasonHeadChanged              = "head_changed"
	MergeTrainReasonCompositionChanged       = "composition_changed"
	MergeTrainReasonCriteriaChanged          = "criteria_changed"
	MergeTrainReasonConflict                 = "conflict"
	MergeTrainReasonCheckFailed              = "check_failed"
	MergeTrainReasonCheckUnavailable         = "check_unavailable"
	MergeTrainReasonReviewFailed             = "review_failed"
	MergeTrainReasonReviewUnavailable        = "review_unavailable"
	MergeTrainReasonEpicCheckFailed          = "epic_check_failed"
	MergeTrainReasonEpicReviewFailed         = "epic_review_failed"
	MergeTrainReasonCIPending                = "ci_pending"
	MergeTrainReasonCIFailed                 = "ci_failed"
	MergeTrainReasonExternalDeliveryDisabled = "external_delivery_disabled"
	MergeTrainReasonPublishPermissionMissing = "publish_permission_missing"
	MergeTrainReasonCreateMRPermissionMiss   = "create_mr_permission_missing"
	MergeTrainReasonMergePermissionMissing   = "merge_permission_missing"
	MergeTrainReasonAtomicMergeUnsupported   = "atomic_merge_unsupported"
	MergeTrainReasonMRClosedUnmerged         = "mr_closed_unmerged"
	MergeTrainReasonMRAlreadyMerged          = "mr_already_merged"
	MergeTrainReasonMRReopened               = "mr_reopened"
	MergeTrainReasonMRHeadMismatch           = "mr_head_mismatch"
	MergeTrainReasonPreparationFailed        = "preparation_failed"
	MergeTrainReasonPublishNotApplied        = "publish_not_applied"
	MergeTrainReasonUpsertMRNotApplied       = "upsert_mr_not_applied"
	MergeTrainReasonMergeNotApplied          = "merge_not_applied"
	MergeTrainReasonUnknownPublishOutcome    = "unknown_publish_outcome"
	MergeTrainReasonUnknownMROutcome         = "unknown_mr_outcome"
	MergeTrainReasonUnknownMergeOutcome      = "unknown_merge_outcome"
	MergeTrainReasonQueueFrozenUnknownMerge  = "queue_frozen_by_unknown_merge"
	MergeTrainReasonRepoIdentityChanged      = "repo_identity_changed"
	MergeTrainReasonGroupingPolicyBlocked    = "grouping_policy_disallowed"
	MergeTrainReasonOwnerCancelled           = "owner_cancelled"
)

// CanonicalRepoQueueKey hashes a canonical repository identity into a
// privacy-safe 32-hex-character queue partition key without exposing host paths.
func CanonicalRepoQueueKey(repoIdentity string) string {
	sum := sha256.Sum256([]byte("artel-merge-train-repo-v1\x00" + strings.TrimSpace(repoIdentity)))
	return hex.EncodeToString(sum[:16])
}

// MergeTrainBranchName returns the canonical local staging branch name for one
// merge train item.
func MergeTrainBranchName(itemID string) string {
	return MergeTrainBranchPrefix + itemID
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// ValidDeliveryCheckName reports whether name is a safe identifier for a
// project-scoped named delivery check (1..64 ASCII bytes, starts with
// alphanumeric, only [A-Za-z0-9._-], no "..").
func ValidDeliveryCheckName(name string) bool {
	if len(name) == 0 || len(name) > 64 || !utf8.ValidString(name) || strings.Contains(name, "..") {
		return false
	}
	if !isASCIIAlphaNum(name[0]) {
		return false
	}
	for i := range len(name) {
		b := name[i]
		if !isASCIIAlphaNum(b) && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return true
}

// ValidMergeTrainProfileName validates an optional named delivery_checks
// profile used for cross-task plan acceptance checks.
func ValidMergeTrainProfileName(name string) bool {
	if name == "" {
		return true
	}
	return ValidDeliveryCheckName(name)
}

// CanonicalPublicMRURL validates and canonicalizes an external MR URL,
// requiring http or https with a non-empty hostname and valid 16-bit port,
// lowercasing scheme/hostname, omitting scheme default ports, and stripping
// embedded user credentials, query strings, and fragments. Empty input returns ("", true).
func CanonicalPublicMRURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", true
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	rawHost := u.Hostname()
	if rawHost == "" {
		return "", false
	}
	host := canonicalMRHost(rawHost)
	canonicalPort := ""
	if rawPort := u.Port(); rawPort != "" {
		portNum, parseErr := strconv.ParseUint(rawPort, 10, 16)
		if parseErr != nil || portNum == 0 {
			return "", false
		}
		if (scheme == "http" && portNum != 80) || (scheme == "https" && portNum != 443) {
			canonicalPort = strconv.FormatUint(portNum, 10)
		}
	}
	switch {
	case canonicalPort != "":
		u.Host = net.JoinHostPort(host, canonicalPort)
	case strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	u.Scheme = scheme
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	if !canonicalizeMRURLPath(u) {
		return "", false
	}
	clean := strings.TrimSpace(u.String())
	if !ValidDeliveryExternalRef(clean) {
		return "", false
	}
	return clean, true
}

func canonicalMRHost(rawHost string) string {
	if addr, err := netip.ParseAddr(rawHost); err == nil {
		return addr.String()
	}
	return strings.ToLower(rawHost)
}

func isRFC3986Unreserved(b byte) bool {
	return isASCIIAlphaNum(b) || b == '-' || b == '.' || b == '_' || b == '~'
}

func fromHexDigit(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func isRFC3986PathLiteral(b byte) bool {
	if isRFC3986Unreserved(b) {
		return true
	}
	switch b {
	case '/', ':', '@', '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=':
		return true
	default:
		return false
	}
}

func canonicalizeMRURLPath(u *url.URL) bool {
	raw := u.RawPath
	if raw == "" {
		raw = u.EscapedPath()
	}
	if raw == "" {
		return true
	}
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' {
			if i+2 >= len(raw) {
				return false
			}
			hi, okHi := fromHexDigit(raw[i+1])
			lo, okLo := fromHexDigit(raw[i+2])
			if !okHi || !okLo {
				return false
			}
			decoded := (hi << 4) | lo
			if isRFC3986Unreserved(decoded) {
				b.WriteByte(decoded)
			} else {
				b.WriteByte('%')
				b.WriteByte(upperHex[hi])
				b.WriteByte(upperHex[lo])
			}
			i += 2
			continue
		}
		if isRFC3986PathLiteral(raw[i]) {
			b.WriteByte(raw[i])
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[raw[i]>>4])
		b.WriteByte(upperHex[raw[i]&0x0f])
	}
	normEscaped := b.String()
	unescaped, err := url.PathUnescape(normEscaped)
	if err != nil {
		return false
	}
	u.Path = unescaped
	u.RawPath = ""
	if u.EscapedPath() != normEscaped {
		u.RawPath = normEscaped
	}
	return true
}

// AuthorizeMergeTrainActor enforces owner-only access for all merge train
// mutations and inspections; developer and coordinator grants are rejected.
func AuthorizeMergeTrainActor(actor string) error {
	if actor != RequestOwner {
		return &Error{
			Code:    "forbidden",
			Message: "owner credential required for merge train operation",
		}
	}
	return nil
}

// MergeTrainTimings separates development, local checks, review, CI, and queue
// wait durations in milliseconds.
type MergeTrainTimings struct {
	DevMS         int64 `json:"dev_ms"`
	LocalChecksMS int64 `json:"local_checks_ms"`
	ReviewMS      int64 `json:"review_ms"`
	CIMS          int64 `json:"ci_ms"`
	QueueWaitMS   int64 `json:"queue_wait_ms"`
}

// MergeTrainItem is one task's MR queue slot on a (repo_queue_key, target_branch)
// sequential merge train. Host paths are intentionally excluded.
type MergeTrainItem struct {
	Seq                            int64               `json:"seq"`
	ID                             string              `json:"id"`
	ProjectID                      string              `json:"project_id"`
	RepoQueueKey                   string              `json:"repo_queue_key"`
	TargetBranch                   string              `json:"target_branch"`
	DeliveryGroupID                string              `json:"delivery_group_id,omitempty"`
	DeliveryUnitID                 string              `json:"delivery_unit_id,omitempty"`
	InitialRequestID               string              `json:"initial_request_id"`
	CurrentRequestID               string              `json:"current_request_id"`
	RevisionSeq                    int                 `json:"revision_seq"`
	ApprovalVersion                int64               `json:"approval_version"`
	DependsOn                      []string            `json:"depends_on"`
	PlanFinalCheckProfile          string              `json:"plan_final_check_profile,omitempty"`
	ReviewRequired                 bool                `json:"review_required"`
	State                          MergeTrainItemState `json:"state"`
	WaitReason                     string              `json:"wait_reason,omitempty"`
	BlockReason                    string              `json:"block_reason,omitempty"`
	StaleReason                    string              `json:"stale_reason,omitempty"`
	DeliveryBranch                 string              `json:"delivery_branch"`
	CandidateGen                   int64               `json:"candidate_gen"`
	BaseRevision                   string              `json:"base_revision,omitempty"`
	SourceRequestRevision          string              `json:"source_request_revision,omitempty"`
	AssembledRevision              string              `json:"assembled_revision,omitempty"`
	ChecksPassed                   bool                `json:"checks_passed"`
	ChecksSummary                  string              `json:"checks_summary,omitempty"`
	ReviewPassed                   bool                `json:"review_passed"`
	ReviewRef                      string              `json:"review_ref,omitempty"`
	EpicCheckRequired              bool                `json:"epic_check_required"`
	EpicCheckPassed                bool                `json:"epic_check_passed"`
	EpicCheckSummary               string              `json:"epic_check_summary,omitempty"`
	EpicReviewPassed               bool                `json:"epic_review_passed"`
	EpicReviewRef                  string              `json:"epic_review_ref,omitempty"`
	MRID                           string              `json:"mr_id,omitempty"`
	MRIID                          string              `json:"mr_iid,omitempty"`
	MRURL                          string              `json:"mr_url,omitempty"`
	MRState                        MergeTrainMRState   `json:"mr_state,omitempty"`
	MRBaseRevision                 string              `json:"mr_base_revision,omitempty"`
	MRHeadRevision                 string              `json:"mr_head_revision,omitempty"`
	CIStatus                       MergeTrainCIStatus  `json:"ci_status,omitempty"`
	CIBaseRevision                 string              `json:"ci_base_revision,omitempty"`
	CIHeadRevision                 string              `json:"ci_head_revision,omitempty"`
	CISummary                      string              `json:"ci_summary,omitempty"`
	MergedRevision                 string              `json:"merged_revision,omitempty"`
	MergedAt                       string              `json:"merged_at,omitempty"`
	Timings                        MergeTrainTimings   `json:"timings"`
	QueuePosition                  int                 `json:"queue_position"`
	BlockedByItemID                string              `json:"blocked_by_item_id,omitempty"`
	BlockedByMRIID                 string              `json:"blocked_by_mr_iid,omitempty"`
	QueueFrozenByItemID            string              `json:"queue_frozen_by_item_id,omitempty"`
	EffectivePermissions           DeliveryPermissions `json:"effective_permissions"`
	RuntimeExternalDeliveryEnabled bool                `json:"runtime_external_delivery_enabled"`
	RuntimeDeliveryScope           string              `json:"runtime_delivery_scope"`
	Version                        int64               `json:"version"`
	EnqueuedAt                     string              `json:"enqueued_at"`
	CreatedAt                      string              `json:"created_at"`
	UpdatedAt                      string              `json:"updated_at"`
}

// MergeTrainAttempt records one candidate assembly and verification round on an
// exact (approval_version, base_revision, source_request_revision, assembled_revision).
type MergeTrainAttempt struct {
	ID                    string                   `json:"id"`
	ItemID                string                   `json:"item_id"`
	AttemptNumber         int                      `json:"attempt_number"`
	CandidateGen          int64                    `json:"candidate_gen"`
	RequestID             string                   `json:"request_id"`
	ApprovalVersion       int64                    `json:"approval_version"`
	BaseRevision          string                   `json:"base_revision"`
	SourceRequestRevision string                   `json:"source_request_revision"`
	AssembledRevision     string                   `json:"assembled_revision,omitempty"`
	Outcome               MergeTrainAttemptOutcome `json:"outcome"`
	ChecksPassed          bool                     `json:"checks_passed"`
	ChecksSummary         string                   `json:"checks_summary,omitempty"`
	ReviewPassed          bool                     `json:"review_passed"`
	ReviewRef             string                   `json:"review_ref,omitempty"`
	EpicCheckRan          bool                     `json:"epic_check_ran"`
	EpicCheckPassed       bool                     `json:"epic_check_passed"`
	EpicCheckSummary      string                   `json:"epic_check_summary,omitempty"`
	EpicReviewPassed      bool                     `json:"epic_review_passed"`
	EpicReviewRef         string                   `json:"epic_review_ref,omitempty"`
	CIStatus              MergeTrainCIStatus       `json:"ci_status,omitempty"`
	CISummary             string                   `json:"ci_summary,omitempty"`
	InvalidatedReason     string                   `json:"invalidated_reason,omitempty"`
	LocalChecksMS         int64                    `json:"local_checks_ms"`
	ReviewMS              int64                    `json:"review_ms"`
	CIMS                  int64                    `json:"ci_ms"`
	StartedAt             string                   `json:"started_at"`
	FinishedAt            string                   `json:"finished_at,omitempty"`
}

// MergeTrainIntent is a durable write-ahead record for one external target
// operation (publish_branch, upsert_mr, merge_mr) with stable intent_key.
type MergeTrainIntent struct {
	Seq                  int64                  `json:"seq"`
	ID                   string                 `json:"id"`
	ItemID               string                 `json:"item_id"`
	ProjectID            string                 `json:"project_id"`
	Action               MergeTrainIntentAction `json:"action"`
	IntentKey            string                 `json:"intent_key"`
	CandidateGen         int64                  `json:"candidate_gen"`
	State                string                 `json:"state"`
	ExpectedBaseRevision string                 `json:"expected_base_revision"`
	ExpectedHeadRevision string                 `json:"expected_head_revision"`
	MRID                 string                 `json:"mr_id,omitempty"`
	MRIID                string                 `json:"mr_iid,omitempty"`
	MRURL                string                 `json:"mr_url,omitempty"`
	ExternalRef          string                 `json:"external_ref,omitempty"`
	MergedRevision       string                 `json:"merged_revision,omitempty"`
	OutcomeSummary       string                 `json:"outcome_summary,omitempty"`
	UnknownReason        string                 `json:"unknown_reason,omitempty"`
	FailureReason        string                 `json:"failure_reason,omitempty"`
	Resolution           string                 `json:"resolution,omitempty"`
	ResolutionReason     string                 `json:"resolution_reason,omitempty"`
	Version              int64                  `json:"version"`
	StartedAt            string                 `json:"started_at"`
	FinishedAt           string                 `json:"finished_at,omitempty"`
	ResolvedAt           string                 `json:"resolved_at,omitempty"`
}

// MergeTrainRevisionLink links each replacement/fix Request attached to the
// same task MR slot so fixes stay in the same MR.
type MergeTrainRevisionLink struct {
	ItemID      string `json:"item_id"`
	RequestID   string `json:"request_id"`
	RevisionSeq int    `json:"revision_seq"`
	AttachedAt  string `json:"attached_at"`
}

// MergeTrainPlanProgress tracks separate progress vs plan acceptance for a
// multi-task DeliveryGroup on the merge train. "2 of 3 in main" never implies
// plan acceptance.
type MergeTrainPlanProgress struct {
	GroupID          string `json:"group_id"`
	TargetBranch     string `json:"target_branch,omitempty"`
	TotalTasks       int    `json:"total_tasks"`
	MergedTasks      int    `json:"merged_tasks"`
	RemainingTasks   int    `json:"remaining_tasks"`
	FinalCheckPassed bool   `json:"final_check_passed"`
	PlanAccepted     bool   `json:"plan_accepted"`
}

// MergeTrainRecoveryGuide explains how to reconcile an unknown external intent.
type MergeTrainRecoveryGuide struct {
	IntentID           string                 `json:"intent_id"`
	Action             MergeTrainIntentAction `json:"action"`
	UnknownReason      string                 `json:"unknown_reason"`
	VerifyBranch       string                 `json:"verify_branch"`
	VerifyBaseRevision string                 `json:"verify_base_revision"`
	VerifyHeadRevision string                 `json:"verify_head_revision"`
	VerifyMRID         string                 `json:"verify_mr_id,omitempty"`
	FreezesQueue       bool                   `json:"freezes_queue"`
	ResolutionHint     string                 `json:"resolution_hint"`
}

// BuildMergeTrainRecoveryGuide builds a privacy-safe owner reconciliation guide
// when an intent is fenced in state=unknown.
func BuildMergeTrainRecoveryGuide(item MergeTrainItem, intent MergeTrainIntent) *MergeTrainRecoveryGuide {
	if intent.State != RevisionDeliveryStateUnknown {
		return nil
	}
	return &MergeTrainRecoveryGuide{
		IntentID:           intent.ID,
		Action:             intent.Action,
		UnknownReason:      intent.UnknownReason,
		VerifyBranch:       item.DeliveryBranch,
		VerifyBaseRevision: intent.ExpectedBaseRevision,
		VerifyHeadRevision: intent.ExpectedHeadRevision,
		VerifyMRID:         intent.MRID,
		FreezesQueue:       intent.Action == MergeTrainIntentMergeMR,
		ResolutionHint:     "inspect recipient repository/MR state read-only and run merge-train reconcile or merge-train resolve with confirm_succeeded/confirm_not_applied; never retry blindly",
	}
}

// MergeTrainItemDetail is the complete read view of one merge train item.
type MergeTrainItemDetail struct {
	Item         MergeTrainItem           `json:"item"`
	Attempts     []MergeTrainAttempt      `json:"attempts"`
	Intents      []MergeTrainIntent       `json:"intents"`
	Revisions    []MergeTrainRevisionLink `json:"revisions"`
	PlanProgress *MergeTrainPlanProgress  `json:"plan_progress,omitempty"`
	Recovery     *MergeTrainRecoveryGuide `json:"recovery,omitempty"`
}

// MergeTrainQueueView is the read view of a project's / repository's merge train.
type MergeTrainQueueView struct {
	AsOf                           string                   `json:"as_of"`
	ProjectID                      string                   `json:"project_id,omitempty"`
	RepoQueueKey                   string                   `json:"repo_queue_key,omitempty"`
	TargetBranch                   string                   `json:"target_branch,omitempty"`
	RuntimeExternalDeliveryEnabled bool                     `json:"runtime_external_delivery_enabled"`
	RuntimeDeliveryScope           string                   `json:"runtime_delivery_scope"`
	FrozenByItemID                 string                   `json:"frozen_by_item_id,omitempty"`
	Items                          []MergeTrainItem         `json:"items"`
	Plans                          []MergeTrainPlanProgress `json:"plans"`
}

// KanbanMergeTrainSummary is a compact, privacy-safe summary rendered on the
// Kanban board for requests participating in a task merge train.
type KanbanMergeTrainSummary struct {
	ItemID         string              `json:"item_id"`
	State          MergeTrainItemState `json:"state"`
	TargetBranch   string              `json:"target_branch"`
	QueuePosition  int                 `json:"queue_position"`
	MRIID          string              `json:"mr_iid,omitempty"`
	MRURL          string              `json:"mr_url,omitempty"`
	MRState        MergeTrainMRState   `json:"mr_state,omitempty"`
	WaitReason     string              `json:"wait_reason,omitempty"`
	BlockReason    string              `json:"block_reason,omitempty"`
	BlockedByMRIID string              `json:"blocked_by_mr_iid,omitempty"`
	BaseRevision   string              `json:"base_revision,omitempty"`
	CIStatus       MergeTrainCIStatus  `json:"ci_status,omitempty"`
	MergedRevision string              `json:"merged_revision,omitempty"`
	Label          string              `json:"label"`
}

// FormatMergeTrainBoardLabel builds a concise Russian status label for TUI and
// CLI summaries (e.g. "!42 · проверяем на новом main", "ждёт !42",
// "!43 · требуется ручное слияние").
func FormatMergeTrainBoardLabel(item MergeTrainItem) string {
	mrPrefix := ""
	if item.MRIID != "" {
		mrPrefix = item.MRIID + " · "
	}
	target := item.TargetBranch
	if target == "" {
		target = DefaultDeliveryTargetBranch
	}
	if label, ok := formatMergeTrainActiveLabel(item, mrPrefix, target); ok {
		return label
	}
	return formatMergeTrainInactiveLabel(item, mrPrefix, target)
}

func formatMergeTrainActiveLabel(item MergeTrainItem, mrPrefix, target string) (string, bool) {
	switch item.State {
	case MergeTrainStateMerged:
		if item.MRIID != "" {
			return "в " + target + " · " + item.MRIID, true
		}
		return "в " + target, true
	case MergeTrainStateAssembling, MergeTrainStateVerifying:
		if item.StaleReason == MergeTrainReasonBaseDrifted || item.CandidateGen > 1 {
			return mrPrefix + "проверяем на новом " + target, true
		}
		return mrPrefix + "проверяем для " + target, true
	case MergeTrainStatePublishing:
		return mrPrefix + "публикуем MR", true
	case MergeTrainStateMROpenCIPending:
		return mrPrefix + "ждёт CI", true
	case MergeTrainStateMerging:
		return mrPrefix + "сливаем в " + target, true
	default:
		return "", false
	}
}

func formatMergeTrainInactiveLabel(item MergeTrainItem, mrPrefix, _ string) string {
	switch item.State {
	case MergeTrainStateAwaitingManualMerge:
		if item.WaitReason == MergeTrainReasonExternalDeliveryDisabled {
			return "проверено локально · внешняя поставка выключена"
		}
		return mrPrefix + "требуется ручное слияние"
	case MergeTrainStateWaitingDependency:
		if item.BlockedByMRIID != "" {
			return "ждёт " + item.BlockedByMRIID
		}
		return "ждёт зависимость"
	case MergeTrainStateWaitingRequest:
		return "ждёт локальной приёмки"
	case MergeTrainStateQueued:
		if item.QueuePosition > 1 {
			return mrPrefix + "в очереди"
		}
		return mrPrefix + "готов к сборке"
	case MergeTrainStateNeedsRework:
		return mrPrefix + "нужна доработка (" + mergeTrainReasonRu(item.BlockReason) + ")"
	case MergeTrainStateNeedsDecision:
		return mrPrefix + "требуется решение владельца"
	case MergeTrainStateReconcileRequired:
		return mrPrefix + "требуется сверка исхода"
	case MergeTrainStateCancelled:
		return mrPrefix + "отменено"
	default:
		return mrPrefix + string(item.State)
	}
}

func mergeTrainReasonRu(reason string) string {
	switch reason {
	case MergeTrainReasonConflict:
		return "конфликт"
	case MergeTrainReasonCheckFailed:
		return "проверка не прошла"
	case MergeTrainReasonReviewFailed:
		return "замечания ревью"
	case MergeTrainReasonEpicCheckFailed:
		return "провалена сквозная проверка плана"
	case MergeTrainReasonEpicReviewFailed:
		return "замечания итогового ревью плана"
	case MergeTrainReasonCIFailed:
		return "CI не прошёл"
	case MergeTrainReasonMRClosedUnmerged:
		return "MR закрыт без слияния"
	case MergeTrainReasonMRHeadMismatch:
		return "вершина MR изменена вне Artel"
	case MergeTrainReasonPreparationFailed:
		return "рабочая копия задачи недоступна"
	default:
		if reason == "" {
			return "ошибка проверки"
		}
		return reason
	}
}
