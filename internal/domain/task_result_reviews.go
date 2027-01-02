package domain

import "strings"

const (
	CardReviewScopeTask  = "task"
	CardReviewScopeChain = "chain"

	// CardAcceptanceCheckCancelled marks a per-card check run whose candidate
	// inputs drifted or whose sibling required check already stopped.
	CardAcceptanceCheckCancelled AcceptanceCheckRunState = AcceptanceCheckCancelled
)

// CardReviewSourceID returns the canonical notification/callback/block-reaction
// source ID for a per-card review alert, carrying both card and review UUIDs so
// detail consumers resolve card-scoped endpoints even for participantless alerts.
func CardReviewSourceID(cardID, reviewID string) string {
	return "card-review:" + cardID + ":" + reviewID
}

// ParseCardReviewSourceID extracts the card and review UUIDs from a
// CardReviewSourceID value ("card-review:<cardID>:<reviewID>").
func ParseCardReviewSourceID(sourceID string) (cardID, reviewID string, ok bool) {
	rest, found := strings.CutPrefix(sourceID, "card-review:")
	if !found {
		return "", "", false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// ToRequestReview projects a per-card review into the RequestReview detail shape
// used by notification, callback, and block-reaction consumers.
func (rv CardReview) ToRequestReview() RequestReview {
	return RequestReview{
		ID:                rv.ID,
		RequestID:         rv.RequestID,
		Round:             rv.Round,
		Cycle:             rv.Cycle,
		RevmuxTask:        rv.RevmuxTask,
		RevmuxRun:         rv.RevmuxRun,
		Profile:           rv.Profile,
		State:             rv.State,
		BaseRevision:      rv.BaseRevision,
		HeadRevision:      rv.HeadRevision,
		Cards:             []VerifiedCard{{CardID: rv.CardID, Version: rv.CardVersion, Revision: rv.HeadRevision}},
		Verification:      rv.Verification,
		RequestedBy:       rv.RequestedBy,
		RetryOf:           rv.RetryOf,
		ExitCode:          rv.ExitCode,
		GatePassed:        rv.GatePassed,
		GatingCount:       rv.GatingCount,
		Sources:           rv.Sources,
		Findings:          rv.Findings,
		CauseGroups:       rv.CauseGroups,
		UncertainLinks:    rv.UncertainLinks,
		OpenQuestions:     rv.OpenQuestions,
		FindingsTruncated: rv.FindingsTruncated,
		ContractBoundary:  rv.ContractBoundary,
		Diagnostic:        rv.Diagnostic,
		StopReason:        rv.StopReason,
		CreatedAt:         rv.CreatedAt,
		StartedAt:         rv.StartedAt,
		FinishedAt:        rv.FinishedAt,
	}
}

// ValidCardReviewScope reports whether scope is a supported per-card review scope.
func ValidCardReviewScope(scope string) bool {
	return scope == "" || scope == CardReviewScopeTask || scope == CardReviewScopeChain
}

// CardReview records one isolated revmux review round for one task card in
// task_result_v1, bound to its exact (card_id, result_version, card_version)
// and card workspace diff range.
type CardReview struct {
	ID                string                      `json:"id"`
	RequestID         string                      `json:"request_id"`
	CardID            string                      `json:"card_id"`
	ResultVersion     int64                       `json:"result_version"`
	CardVersion       int64                       `json:"card_version"`
	Round             int                         `json:"round"`
	Cycle             int                         `json:"cycle"`
	Scope             string                      `json:"scope"`
	RevmuxTask        string                      `json:"revmux_task"`
	RevmuxRun         string                      `json:"revmux_run"`
	Profile           string                      `json:"profile"`
	State             RequestReviewState          `json:"state"`
	BaseRevision      string                      `json:"base_revision"`
	HeadRevision      string                      `json:"head_revision"`
	Verification      string                      `json:"verification"`
	RequestedBy       string                      `json:"requested_by"`
	RetryOf           string                      `json:"retry_of,omitempty"`
	MaxRounds         int                         `json:"max_rounds,omitempty"`
	ExitCode          *int                        `json:"exit_code,omitempty"`
	GatePassed        bool                        `json:"gate_passed"`
	GatingCount       int                         `json:"gating_count"`
	Sources           *RequestReviewSources       `json:"sources,omitempty"`
	Findings          []RequestReviewFinding      `json:"findings"`
	CauseGroups       []CardReviewCauseGroup      `json:"cause_groups,omitempty"`
	UncertainLinks    []CardReviewUncertainLink   `json:"uncertain_links,omitempty"`
	OpenQuestions     []RequestReviewOpenQuestion `json:"open_questions,omitempty"`
	FindingsTruncated bool                        `json:"findings_truncated,omitempty"`
	ContractBoundary  *ReviewContractBoundary     `json:"contract_boundary,omitempty"`
	Diagnostic        *RequestReviewDiagnostic    `json:"diagnostic,omitempty"`
	StopReason        string                      `json:"stop_reason,omitempty"`
	Telemetry         *RequestReviewTelemetry     `json:"telemetry,omitempty"`
	CreatedAt         string                      `json:"created_at"`
	StartedAt         string                      `json:"started_at,omitempty"`
	FinishedAt        string                      `json:"finished_at,omitempty"`
}

// CardReviewGrant records one explicit, bounded, owner-authorized +1 extra
// review round granted strictly to one task card and target result version
// without altering any sibling card's budget or clearing sibling blocks.
type CardReviewGrant struct {
	ID                   string `json:"id"`
	RequestID            string `json:"request_id"`
	CardID               string `json:"card_id"`
	GrantNo              int    `json:"grant_no"`
	ExtraRounds          int    `json:"extra_rounds"`
	TargetResultVersion  int64  `json:"target_result_version"`
	TargetRevision       string `json:"target_revision"`
	ExpectedBlockEventID string `json:"expected_block_event_id,omitempty"`
	ExpectedReviewID     string `json:"expected_review_id,omitempty"`
	Reason               string `json:"reason"`
	GrantedBy            string `json:"granted_by"`
	ReviewID             string `json:"review_id,omitempty"`
	GrantedAt            string `json:"granted_at"`
}

// CardReviewPause records an explicit owner pause state on one task card whose
// per-card mandatory review budget is exhausted.
type CardReviewPause struct {
	PauseID   string `json:"pause_id"`
	RequestID string `json:"request_id"`
	CardID    string `json:"card_id"`
	ReviewID  string `json:"review_id"`
	Mode      string `json:"mode"`
	Reason    string `json:"reason"`
	PausedBy  string `json:"paused_by"`
	PausedAt  string `json:"paused_at"`
	UpdatedAt string `json:"updated_at"`
}

// CardReviewBudget summarizes mandatory review consumption, verified verdicts,
// remaining grants, active pause, and allowed next actions for one task card.
type CardReviewBudget struct {
	RequestID                  string                `json:"request_id"`
	CardID                     string                `json:"card_id"`
	ReviewRequired             bool                  `json:"review_required"`
	BaseMaxRounds              int                   `json:"base_max_rounds"`
	OwnerGrantedRounds         int                   `json:"owner_granted_rounds"`
	MaxOwnerGrantRounds        int                   `json:"max_owner_grant_rounds"`
	OwnerGrantsRemaining       int                   `json:"owner_grants_remaining"`
	EffectiveMaxRounds         int                   `json:"effective_max_rounds"`
	ConsumedRounds             int                   `json:"consumed_rounds"`
	RemainingRounds            int                   `json:"remaining_rounds"`
	CardReviewRounds           int                   `json:"card_review_rounds"`
	CandidateReviewRounds      int                   `json:"candidate_review_rounds"`
	ActiveReviewID             string                `json:"active_review_id,omitempty"`
	VerifiedPassedRounds       int                   `json:"verified_passed_rounds"`
	VerifiedFailedRounds       int                   `json:"verified_failed_rounds"`
	TechnicalErrorRounds       int                   `json:"technical_error_rounds"`
	IncompleteRosterRounds     int                   `json:"incomplete_roster_rounds"`
	InterruptedRounds          int                   `json:"interrupted_rounds"`
	CandidateReviewErrorRounds int                   `json:"candidate_review_error_rounds"`
	LatestRound                int                   `json:"latest_round,omitempty"`
	LatestReviewID             string                `json:"latest_review_id,omitempty"`
	LatestReviewState          RequestReviewState    `json:"latest_review_state,omitempty"`
	LatestHeadRevision         string                `json:"latest_head_revision,omitempty"`
	LatestStopReason           string                `json:"latest_stop_reason,omitempty"`
	LatestVerifiedRound        int                   `json:"latest_verified_round,omitempty"`
	LatestVerifiedReviewID     string                `json:"latest_verified_review_id,omitempty"`
	LatestVerifiedState        RequestReviewState    `json:"latest_verified_state,omitempty"`
	LatestVerifiedHeadRevision string                `json:"latest_verified_head_revision,omitempty"`
	LatestVerifiedGatingCount  *int                  `json:"latest_verified_gating_count,omitempty"`
	CandidateResultVersion     int64                 `json:"candidate_result_version,omitempty"`
	CandidateRevision          string                `json:"candidate_revision,omitempty"`
	ReviewBaseRevision         string                `json:"review_base_revision,omitempty"`
	ReviewRange                string                `json:"review_range,omitempty"`
	Exhausted                  bool                  `json:"exhausted"`
	Pause                      *CardReviewPause      `json:"pause,omitempty"`
	RepeatStop                 *CardReviewRepeatStop `json:"repeat_stop,omitempty"`
	ActiveTurn                 bool                  `json:"active_turn,omitempty"`
	CurrentReviewBlockEventID  string                `json:"current_review_block_event_id,omitempty"`
	AvailableActions           []string              `json:"available_actions"`
	AvailableActionsAfterTurn  []string              `json:"available_actions_after_turn,omitempty"`
	UnavailableReasons         map[string]string     `json:"unavailable_reasons,omitempty"`
	Grants                     []CardReviewGrant     `json:"grants"`
}

// CardReviewContinueResult is returned by POST /acp/v1/requests/{id}/cards/{card}/reviews/continue.
type CardReviewContinueResult struct {
	Grant    CardReviewGrant  `json:"grant"`
	Review   CardReview       `json:"review"`
	Budget   CardReviewBudget `json:"budget"`
	Decision *RequestDecision `json:"decision,omitempty"`
}

// CardReviewPauseResult is returned by POST /acp/v1/requests/{id}/cards/{card}/reviews/pause.
type CardReviewPauseResult struct {
	Pause    CardReviewPause  `json:"pause"`
	Budget   CardReviewBudget `json:"budget"`
	Decision *RequestDecision `json:"decision,omitempty"`
}

// CardReviewPauseClearResult is returned by DELETE /acp/v1/requests/{id}/cards/{card}/reviews/pause.
type CardReviewPauseClearResult struct {
	Cleared bool             `json:"cleared"`
	PauseID string           `json:"pause_id"`
	Budget  CardReviewBudget `json:"budget"`
}

// CardAcceptanceRun records one isolated verifier check execution bound to one
// task card and exact immutable CardResult version.
type CardAcceptanceRun struct {
	ID              string                  `json:"id"`
	RequestID       string                  `json:"request_id"`
	CardID          string                  `json:"card_id"`
	ResultVersion   int64                   `json:"result_version"`
	ProjectID       string                  `json:"project_id"`
	CriteriaVersion int64                   `json:"criteria_version"`
	CheckID         string                  `json:"check_id"`
	VerifierProfile string                  `json:"verifier_profile"`
	ConfigDigest    string                  `json:"verifier_config_digest,omitempty"`
	Revision        string                  `json:"revision,omitempty"`
	ArtifactDigest  string                  `json:"artifact_digest,omitempty"`
	State           AcceptanceCheckRunState `json:"state"`
	Attempt         int                     `json:"attempt"`
	Summary         string                  `json:"summary,omitempty"`
	ExitCode        *int                    `json:"exit_code,omitempty"`
	StartedAt       string                  `json:"started_at,omitempty"`
	FinishedAt      string                  `json:"finished_at,omitempty"`
	SupersededBy    string                  `json:"superseded_by,omitempty"`
	CreatedAt       string                  `json:"created_at"`
}

// CardAcceptanceSnapshot summarizes per-card acceptance check criteria,
// latest evaluated outcomes, and durable check runs for one card.
type CardAcceptanceSnapshot struct {
	RequestID        string                     `json:"request_id"`
	CardID           string                     `json:"card_id"`
	ResultVersion    int64                      `json:"result_version,omitempty"`
	Revision         string                     `json:"revision,omitempty"`
	Criteria         *RequestAcceptanceCriteria `json:"criteria,omitempty"`
	AcceptanceStatus RequestAcceptanceStatus    `json:"acceptance_status"`
	Outcomes         []AcceptanceCheckOutcome   `json:"outcomes"`
	Runs             []CardAcceptanceRun        `json:"runs"`
	RunsNextAfter    int64                      `json:"runs_next_after,omitempty"`
	Truncated        bool                       `json:"truncated,omitempty"`
}
