package domain

import (
	"strings"
	"unicode/utf8"
)

const (
	BlockReactionBindingActive  = "active"
	BlockReactionBindingRevoked = "revoked"

	BlockReactionStatePending     = "pending"
	BlockReactionStateReceived    = "received"
	BlockReactionStateAnalyzing   = "analyzing"
	BlockReactionStateUnknown     = "unknown"
	BlockReactionStateRecommended = "recommended"
	BlockReactionStateSuperseded  = "superseded"
	BlockReactionStateDismissed   = "dismissed"

	BlockReactionAttemptAnalyzing        = "analyzing"
	BlockReactionAttemptRetryableFailure = "retryable_failure"
	BlockReactionAttemptUnknown          = "unknown"
	BlockReactionAttemptRecommended      = "recommended"
	BlockReactionAttemptSuperseded       = "superseded"

	BlockReactionFailureHandlerUnavailable  = "handler_unavailable"
	BlockReactionFailureAnalyzerUnavailable = "analyzer_unavailable"
	BlockReactionFailureTemporaryError      = "temporary_error"

	BlockReactionUnknownTimeout             = "timeout"
	BlockReactionUnknownInterrupted         = "interrupted"
	BlockReactionUnknownAmbiguousOutcome    = "ambiguous_outcome"
	BlockReactionUnknownHandlerDisconnected = "handler_disconnected"
	BlockReactionUnknownDaemonRestart       = "daemon_restart"
	BlockReactionUnknownAbandonedAttempt    = "abandoned_attempt"

	BlockReactionResolveUnknown   = "unknown"
	BlockReactionResolveReceived  = "received"
	BlockReactionResolveDismissed = "dismissed"

	BlockReactionSupersededBlockCleared     = "block_cleared"
	BlockReactionSupersededReviewSuperseded = "review_superseded"
	BlockReactionSupersededRequestClosed    = "request_closed"
	BlockReactionSupersededBindingRevoked   = "binding_revoked"
	BlockReactionSupersededSourceInactive   = "source_inactive"

	BlockCauseReviewRoundLimitFailed     = "review_round_limit_failed"
	BlockCauseReviewRoundLimitDegraded   = "review_round_limit_degraded"
	BlockCauseReviewRepeatStopped        = "review_repeat_stopped"
	BlockCauseReviewDegraded             = "review_degraded"
	BlockCauseReviewError                = "review_error"
	BlockCauseReviewInterrupted          = "review_interrupted"
	BlockCauseACPSetupFailed             = "acp_setup_failed"
	BlockCauseACPTurnStalled             = "acp_turn_stalled"
	BlockCauseACPTurnTimeout             = "acp_turn_timeout"
	BlockCauseACPTurnInterrupted         = "acp_turn_interrupted"
	BlockCauseACPBlockedUnknown          = "acp_blocked_unknown"
	BlockCauseAcceptanceCheckFailed      = "acceptance_check_failed"
	BlockCauseAcceptanceCheckUnavailable = "acceptance_check_unavailable"
	BlockCauseAcceptanceCheckTimedOut    = "acceptance_check_timed_out"
	BlockCauseAcceptanceCheckInterrupted = "acceptance_check_interrupted"
	BlockCauseAcceptanceCheckError       = "acceptance_check_error"

	BlockActionInspectReviewFindings            = "inspect_review_findings"
	BlockActionIncreaseReviewLimitOrFixManually = "increase_review_limit_or_fix_manually"
	BlockActionRetryDegradedReview              = "retry_degraded_review"
	BlockActionInspectReviewError               = "inspect_review_error"
	BlockActionInspectACPBlock                  = "inspect_acp_block"
	BlockActionInspectAcceptanceChecks          = "inspect_acceptance_checks"
	BlockActionInspectWorkspaceAndGit           = "inspect_workspace_and_git"
	BlockActionManualOwnerDecision              = "manual_owner_decision"

	MaxBlockSummaryBytes       = 2048
	MaxBlockOptionLabelBytes   = 120
	MaxBlockOptionSummaryBytes = 512
	MaxBlockOptions            = 5
	MaxBlockEvidenceRefs       = 32
	MaxBlockEvidenceRefBytes   = 128
)

// BlockReactionBinding records an explicit owner-approved, revocable opt-in
// link from one autonomous work request to one external block-reaction recipient.
// It never exposes the stored token verifier in API responses.
type BlockReactionBinding struct {
	Seq         int64   `json:"seq"`
	ID          string  `json:"id"`
	RequestID   string  `json:"request_id"`
	ProjectID   string  `json:"project_id"`
	RecipientID string  `json:"recipient_id"`
	Status      string  `json:"status"`
	Version     int64   `json:"version"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	RevokedAt   *string `json:"revoked_at"`
}

// BlockRecommendationOption presents one short advisory choice for the owner.
type BlockRecommendationOption struct {
	Label   string `json:"label"`
	Summary string `json:"summary"`
}

// BlockRecommendation stores a strictly advisory analysis result produced by a
// bound external recipient for one work_blocked occurrence.
type BlockRecommendation struct {
	AdvisoryOnly      bool                        `json:"advisory_only"`
	Classification    string                      `json:"classification"`
	CauseSummary      string                      `json:"cause_summary"`
	RecommendedAction string                      `json:"recommended_action"`
	ActionSummary     string                      `json:"action_summary"`
	Options           []BlockRecommendationOption `json:"options"`
	EvidenceRefs      []string                    `json:"evidence_refs"`
	CreatedAt         string                      `json:"created_at,omitempty"`
}

// BlockReaction tracks durable, deduplicated reception, analysis start, and
// advisory recommendation state for one work_blocked occurrence on one binding.
type BlockReaction struct {
	Seq                   int64                `json:"seq"`
	ID                    string               `json:"id"`
	RequestID             string               `json:"request_id"`
	ProjectID             string               `json:"project_id"`
	BindingID             string               `json:"binding_id"`
	RecipientID           string               `json:"recipient_id"`
	SourceID              string               `json:"source_id"`
	BlockSource           string               `json:"block_source"`
	Participant           string               `json:"participant,omitempty"`
	ReviewID              string               `json:"review_id,omitempty"`
	ReviewState           string               `json:"review_state,omitempty"`
	EventID               string               `json:"event_id,omitempty"`
	State                 string               `json:"state"`
	Version               int64                `json:"version"`
	AttemptCount          int                  `json:"attempt_count"`
	ActiveAttemptID       string               `json:"active_attempt_id,omitempty"`
	ReceivedBy            string               `json:"received_by,omitempty"`
	LastFailureReason     string               `json:"last_failure_reason,omitempty"`
	UnknownReason         string               `json:"unknown_reason,omitempty"`
	Resolution            string               `json:"resolution,omitempty"`
	SupersededReason      string               `json:"superseded_reason,omitempty"`
	ReplacementReactionID string               `json:"replacement_reaction_id,omitempty"`
	Recommendation        *BlockRecommendation `json:"recommendation"`
	CreatedAt             string               `json:"created_at"`
	UpdatedAt             string               `json:"updated_at"`
	ReceivedAt            *string              `json:"received_at"`
	AnalysisStartedAt     *string              `json:"analysis_started_at"`
	LastAttemptAt         *string              `json:"last_attempt_at"`
	RecommendedAt         *string              `json:"recommended_at"`
	SupersededAt          *string              `json:"superseded_at"`
	DismissedAt           *string              `json:"dismissed_at"`
	ResolvedAt            *string              `json:"resolved_at"`
}

// BlockReactionAttempt records one discrete analysis execution attempt.
type BlockReactionAttempt struct {
	ID            string  `json:"id"`
	ReactionID    string  `json:"reaction_id"`
	BindingID     string  `json:"binding_id"`
	AttemptNumber int     `json:"attempt_number"`
	HandlerID     string  `json:"handler_id,omitempty"`
	State         string  `json:"state"`
	FailureReason string  `json:"failure_reason,omitempty"`
	UnknownReason string  `json:"unknown_reason,omitempty"`
	StartedAt     string  `json:"started_at"`
	FinishedAt    *string `json:"finished_at"`
	Resolution    string  `json:"resolution,omitempty"`
	ResolvedAt    *string `json:"resolved_at"`
}

// BlockReactionDetail returns one reaction together with a bounded page of its attempt history.
type BlockReactionDetail struct {
	Reaction          BlockReaction          `json:"reaction"`
	Attempts          []BlockReactionAttempt `json:"attempts"`
	NextAttemptsAfter int                    `json:"next_attempts_after"`
	HasMoreAttempts   bool                   `json:"has_more_attempts"`
}

// BlockReactionStartResult returns the updated reaction alongside the started or updated attempt.
type BlockReactionStartResult struct {
	Reaction BlockReaction        `json:"reaction"`
	Attempt  BlockReactionAttempt `json:"attempt"`
}

// BlockReactionReviewContext exposes strictly sanitized, typed metadata about a
// review block without review prose, verification text, channel dialogue, or paths.
type BlockReactionReviewContext struct {
	ReviewID              string         `json:"review_id"`
	CardID                string         `json:"card_id,omitempty"`
	Round                 int            `json:"round"`
	Cycle                 int            `json:"cycle"`
	TotalRounds           int            `json:"total_rounds"`
	State                 string         `json:"state"`
	RoundLimitReached     bool           `json:"round_limit_reached"`
	BaseRevision          string         `json:"base_revision"`
	HeadRevision          string         `json:"head_revision"`
	GatePassed            bool           `json:"gate_passed"`
	GatingCount           int            `json:"gating_count"`
	SourcesExpected       int            `json:"sources_expected"`
	SourcesReported       int            `json:"sources_reported"`
	SourcesDegradedCount  int            `json:"sources_degraded_count"`
	FindingsCount         int            `json:"findings_count"`
	FindingsTruncated     bool           `json:"findings_truncated"`
	FindingSeverityCounts map[string]int `json:"finding_severity_counts"`
	OpenQuestionsCount    int            `json:"open_questions_count"`
	RetryOf               string         `json:"retry_of,omitempty"`
	RepeatStopActive      bool           `json:"repeat_stop_active,omitempty"`
	RepeatStopID          string         `json:"repeat_stop_id,omitempty"`
	PriorReviewID         string         `json:"prior_review_id,omitempty"`
	ResultVersion         int64          `json:"result_version,omitempty"`
	PriorResultVersion    int64          `json:"prior_result_version,omitempty"`
	PriorHeadRevision     string         `json:"prior_head_revision,omitempty"`
	RepeatProofBasis      string         `json:"repeat_proof_basis,omitempty"`
	RemainingRounds       int            `json:"remaining_rounds,omitempty"`
	EffectiveMaxRounds    int            `json:"effective_max_rounds,omitempty"`
	BudgetRemaining       bool           `json:"budget_remaining,omitempty"`
	MatchedFindingsCount  int            `json:"matched_findings_count,omitempty"`
	CauseGroupsCount      int            `json:"cause_groups_count,omitempty"`
	StrategyOptions       []string       `json:"strategy_options,omitempty"`
	CreatedAt             string         `json:"created_at"`
	StartedAt             string         `json:"started_at,omitempty"`
	FinishedAt            string         `json:"finished_at,omitempty"`
}

// BlockReactionACPContext exposes strictly sanitized, typed metadata about an
// ACP block without goals, card titles, channel text, models, profiles, or paths.
type BlockReactionACPContext struct {
	Participant     string  `json:"participant"`
	Role            string  `json:"role"`
	CardID          string  `json:"card_id,omitempty"`
	CardState       string  `json:"card_state,omitempty"`
	AssignmentPhase string  `json:"assignment_phase"`
	TurnPhase       string  `json:"turn_phase,omitempty"`
	TurnOutcome     string  `json:"turn_outcome,omitempty"`
	FailureKind     string  `json:"failure_kind,omitempty"`
	StopReason      string  `json:"stop_reason,omitempty"`
	HandedOff       int     `json:"handed_off"`
	ClaimedAt       *string `json:"claimed_at"`
	PromptStartedAt *string `json:"prompt_started_at"`
	EndedAt         *string `json:"ended_at"`
	ReconciledAt    *string `json:"reconciled_at"`
}

// BlockReactionAcceptanceCheckContext carries typed, sanitized metadata for an
// acceptance-check-sourced work_blocked reaction.
type BlockReactionAcceptanceCheckContext struct {
	CheckRunID string `json:"check_run_id"`
	CheckID    string `json:"check_id"`
	CheckKind  string `json:"check_kind"`
	CheckState string `json:"check_state"`
	Profile    string `json:"profile"`
	Revision   string `json:"revision"`
	Summary    string `json:"summary,omitempty"`
}

// BlockReactionContext is the minimal typed, privacy-safe cause payload served
// to a bound external recipient for one work_blocked occurrence.
type BlockReactionContext struct {
	ReactionID      string                               `json:"reaction_id"`
	BindingID       string                               `json:"binding_id"`
	RequestID       string                               `json:"request_id"`
	ProjectID       string                               `json:"project_id"`
	RecipientID     string                               `json:"recipient_id"`
	RequestState    string                               `json:"request_state"`
	ReviewRequired  bool                                 `json:"review_required"`
	BlockActive     bool                                 `json:"block_active"`
	BlockSource     string                               `json:"block_source"`
	CauseCode       string                               `json:"cause_code"`
	Participant     string                               `json:"participant,omitempty"`
	EventID         string                               `json:"event_id,omitempty"`
	OccurredAt      string                               `json:"occurred_at"`
	Review          *BlockReactionReviewContext          `json:"review,omitempty"`
	ACP             *BlockReactionACPContext             `json:"acp,omitempty"`
	AcceptanceCheck *BlockReactionAcceptanceCheckContext `json:"acceptance_check,omitempty"`
}

// ValidBlockReactionBindingStatus reports whether status is a supported binding status.
func ValidBlockReactionBindingStatus(status string) bool {
	return status == BlockReactionBindingActive || status == BlockReactionBindingRevoked
}

// ValidBlockReactionRecipientID validates a canonical external recipient identifier:
// 1..128 bytes matching ^[a-z0-9][a-z0-9._:-]{0,127}$.
func ValidBlockReactionRecipientID(id string) bool {
	if len(id) < 1 || len(id) > 128 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return false
			}
			continue
		}
		if !isLower && !isDigit && c != '.' && c != '_' && c != ':' && c != '-' {
			return false
		}
	}
	return true
}

// ValidBlockReactionState reports whether state is a supported block reaction state.
func ValidBlockReactionState(state string) bool {
	switch state {
	case BlockReactionStatePending,
		BlockReactionStateReceived,
		BlockReactionStateAnalyzing,
		BlockReactionStateUnknown,
		BlockReactionStateRecommended,
		BlockReactionStateSuperseded,
		BlockReactionStateDismissed:
		return true
	default:
		return false
	}
}

// ValidBlockReactionAttemptOutcome reports whether outcome is valid when closing an attempt.
func ValidBlockReactionAttemptOutcome(outcome string) bool {
	switch outcome {
	case BlockReactionAttemptRecommended,
		BlockReactionAttemptRetryableFailure,
		BlockReactionAttemptUnknown:
		return true
	default:
		return false
	}
}

// ValidBlockReactionFailureReason reports whether reason is valid for a proven pre-analysis failure.
func ValidBlockReactionFailureReason(reason string) bool {
	switch reason {
	case BlockReactionFailureHandlerUnavailable,
		BlockReactionFailureAnalyzerUnavailable,
		BlockReactionFailureTemporaryError:
		return true
	default:
		return false
	}
}

// ValidBlockReactionUnknownReason reports whether reason is valid in a client-reported unknown outcome.
func ValidBlockReactionUnknownReason(reason string) bool {
	switch reason {
	case BlockReactionUnknownTimeout,
		BlockReactionUnknownInterrupted,
		BlockReactionUnknownAmbiguousOutcome,
		BlockReactionUnknownHandlerDisconnected:
		return true
	default:
		return false
	}
}

// ValidBlockReactionResolveAction reports whether action is valid on the owner resolve endpoint.
func ValidBlockReactionResolveAction(action string) bool {
	switch action {
	case BlockReactionResolveUnknown,
		BlockReactionResolveReceived,
		BlockReactionResolveDismissed:
		return true
	default:
		return false
	}
}

// ValidBlockCauseCode reports whether code is a supported typed block classification.
func ValidBlockCauseCode(code string) bool {
	switch code {
	case BlockCauseReviewRoundLimitFailed,
		BlockCauseReviewRoundLimitDegraded,
		BlockCauseReviewRepeatStopped,
		BlockCauseReviewDegraded,
		BlockCauseReviewError,
		BlockCauseReviewInterrupted,
		BlockCauseACPSetupFailed,
		BlockCauseACPTurnStalled,
		BlockCauseACPTurnTimeout,
		BlockCauseACPTurnInterrupted,
		BlockCauseACPBlockedUnknown,
		BlockCauseAcceptanceCheckFailed,
		BlockCauseAcceptanceCheckUnavailable,
		BlockCauseAcceptanceCheckTimedOut,
		BlockCauseAcceptanceCheckInterrupted,
		BlockCauseAcceptanceCheckError:
		return true
	default:
		return false
	}
}

// ValidBlockRecommendedAction reports whether action is a supported advisory owner action.
func ValidBlockRecommendedAction(action string) bool {
	switch action {
	case BlockActionInspectReviewFindings,
		BlockActionIncreaseReviewLimitOrFixManually,
		BlockActionRetryDegradedReview,
		BlockActionInspectReviewError,
		BlockActionInspectACPBlock,
		BlockActionInspectAcceptanceChecks,
		BlockActionInspectWorkspaceAndGit,
		BlockActionManualOwnerDecision:
		return true
	default:
		return false
	}
}

// ValidBlockHandlerID checks an optional handler diagnostic label (no control chars, <= 128 bytes).
func ValidBlockHandlerID(id string) bool {
	return ValidReceiverID(id)
}

func validBoundedUTF8Text(s string, maxBytes int) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || len(s) > maxBytes || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return false
	}
	return true
}

func validEvidenceRef(ref string) bool {
	if len(ref) < 1 || len(ref) > MaxBlockEvidenceRefBytes {
		return false
	}
	for i := range len(ref) {
		c := ref[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == ':' || c == '/' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// NormalizeAndValidateBlockRecommendation validates and canonicalizes an advisory
// recommendation submitted by a bound external handler.
func NormalizeAndValidateBlockRecommendation(rec *BlockRecommendation) error {
	if rec == nil {
		return Invalid("recommendation required")
	}
	if !ValidBlockCauseCode(rec.Classification) {
		return Invalid("invalid recommendation classification")
	}
	if !ValidBlockRecommendedAction(rec.RecommendedAction) {
		return Invalid("invalid recommended_action")
	}
	if !validBoundedUTF8Text(rec.CauseSummary, MaxBlockSummaryBytes) {
		return Invalid("cause_summary must be non-empty UTF-8 up to 2048 bytes without NUL")
	}
	if !validBoundedUTF8Text(rec.ActionSummary, MaxBlockSummaryBytes) {
		return Invalid("action_summary must be non-empty UTF-8 up to 2048 bytes without NUL")
	}
	if len(rec.Options) > MaxBlockOptions {
		return Invalid("recommendation options exceed limit")
	}
	if rec.Options == nil {
		rec.Options = []BlockRecommendationOption{}
	}
	for _, opt := range rec.Options {
		if !validBoundedUTF8Text(opt.Label, MaxBlockOptionLabelBytes) || !validBoundedUTF8Text(opt.Summary, MaxBlockOptionSummaryBytes) {
			return Invalid("invalid recommendation option")
		}
	}
	if len(rec.EvidenceRefs) > MaxBlockEvidenceRefs {
		return Invalid("recommendation evidence_refs exceed limit")
	}
	if rec.EvidenceRefs == nil {
		rec.EvidenceRefs = []string{}
	}
	for _, ref := range rec.EvidenceRefs {
		if !validEvidenceRef(ref) {
			return Invalid("invalid recommendation evidence_ref")
		}
	}
	rec.AdvisoryOnly = true
	return nil
}
