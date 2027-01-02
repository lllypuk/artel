package domain

// RequestReviewState represents the lifecycle state of an autonomous request's
// final revmux review round.
type RequestReviewState string

const (
	RequestReviewPending     RequestReviewState = "pending"
	RequestReviewRunning     RequestReviewState = "running"
	RequestReviewPassed      RequestReviewState = "passed"
	RequestReviewFailed      RequestReviewState = "failed"
	RequestReviewDegraded    RequestReviewState = "degraded"
	RequestReviewError       RequestReviewState = "error"
	RequestReviewInterrupted RequestReviewState = "interrupted"
)

// ValidRequestReviewState reports whether s is a supported request review state.
func ValidRequestReviewState(s RequestReviewState) bool {
	switch s {
	case RequestReviewPending,
		RequestReviewRunning,
		RequestReviewPassed,
		RequestReviewFailed,
		RequestReviewDegraded,
		RequestReviewError,
		RequestReviewInterrupted:
		return true
	}
	return false
}

// RequestReviewSources summarizes source completeness reported by revmux.
type RequestReviewSources struct {
	Expected int      `json:"expected"`
	Reported int      `json:"reported"`
	Degraded []string `json:"degraded"`
}

// RequestReviewFinding stores a bounded finding produced by revmux, plus
// optional deterministic Artel-side analysis annotations (clearly separated
// from native revmux fields via ContractBoundary).
type RequestReviewFinding struct {
	ID                 string   `json:"id"`
	File               string   `json:"file"`
	Line               int      `json:"line"`
	EndLine            int      `json:"end_line"`
	Severity           string   `json:"severity"`
	Confidence         int      `json:"confidence"`
	Title              string   `json:"title"`
	Body               string   `json:"body"`
	Fix                string   `json:"fix"`
	Verdict            string   `json:"verdict"`
	Reason             string   `json:"reason"`
	Sources            []string `json:"sources"`
	Lenses             []string `json:"lenses"`
	Classification     string   `json:"classification,omitempty"`
	Surface            string   `json:"surface,omitempty"`
	EvidenceMode       string   `json:"evidence_mode,omitempty"`
	CauseKey           string   `json:"cause_key,omitempty"`
	FingerprintVersion string   `json:"fingerprint_version,omitempty"`
	ProofBasis         string   `json:"proof_basis,omitempty"`
	Criterion          string   `json:"criterion,omitempty"`
	Mechanism          string   `json:"mechanism,omitempty"`
	Effect             string   `json:"effect,omitempty"`
	ControlCase        string   `json:"control_case,omitempty"`
	Counterexample     string   `json:"counterexample,omitempty"`
	Lineage            string   `json:"lineage,omitempty"`
	PriorReviewID      string   `json:"prior_review_id,omitempty"`
	PriorFindingID     string   `json:"prior_finding_id,omitempty"`
}

// RequestReviewOpenQuestion stores an open question emitted by revmux synthesis.
type RequestReviewOpenQuestion struct {
	ID       string   `json:"id,omitempty"`
	File     string   `json:"file,omitempty"`
	Line     int      `json:"line,omitempty"`
	Question string   `json:"question,omitempty"`
	Title    string   `json:"title,omitempty"`
	Body     string   `json:"body,omitempty"`
	Sources  []string `json:"sources,omitempty"`
	Lenses   []string `json:"lenses,omitempty"`
}

// RequestReviewDiagnosticCategory distinguishes code findings from revmux
// pipeline stage failures, incomplete rosters, preflight errors, and restarts.
type RequestReviewDiagnosticCategory string

const (
	RequestReviewDiagnosticCodeFindings     RequestReviewDiagnosticCategory = "code_findings"
	RequestReviewDiagnosticIncompleteRoster RequestReviewDiagnosticCategory = "incomplete_roster"
	RequestReviewDiagnosticSynthesisFailed  RequestReviewDiagnosticCategory = "synthesis_failed"
	RequestReviewDiagnosticFindFailed       RequestReviewDiagnosticCategory = "find_failed"
	RequestReviewDiagnosticVerifyFailed     RequestReviewDiagnosticCategory = "verify_failed"
	RequestReviewDiagnosticPreflightFailed  RequestReviewDiagnosticCategory = "preflight_failed"
	RequestReviewDiagnosticExecutionError   RequestReviewDiagnosticCategory = "execution_error"
	RequestReviewDiagnosticInterrupted      RequestReviewDiagnosticCategory = "interrupted"
)

// RequestReviewAppliedLimits records the effective timeout and round limits
// applied during one revmux review round.
type RequestReviewAppliedLimits struct {
	TimeoutSeconds     int    `json:"timeout_seconds,omitempty"`
	IdleTimeoutSeconds int    `json:"idle_timeout_seconds,omitempty"`
	IdleTimeoutSource  string `json:"idle_timeout_source,omitempty"`
	HardTimeoutSeconds int    `json:"hard_timeout_seconds,omitempty"`
	HardTimeoutSource  string `json:"hard_timeout_source,omitempty"`
	MaxRounds          int    `json:"max_rounds,omitempty"`
}

// RequestReviewDiagnostic holds privacy-safe structured diagnostics for a
// non-passed revmux review round, distinguishing stage, reason, applied limits,
// and allowed next step without exposing raw stderr or untrusted text.
type RequestReviewDiagnostic struct {
	Category      RequestReviewDiagnosticCategory `json:"category"`
	Stage         string                          `json:"stage"`
	ReasonCode    string                          `json:"reason_code"`
	AppliedLimits *RequestReviewAppliedLimits     `json:"applied_limits,omitempty"`
	NextStep      string                          `json:"next_step"`
}

// RequestReview records one revmux review round for an autonomous request,
// bound to its pinned base revision, target tip revision, card versions, and
// coordinator verification summary.
type RequestReview struct {
	ID                string                      `json:"id"`
	RequestID         string                      `json:"request_id"`
	Round             int                         `json:"round"`
	Cycle             int                         `json:"cycle"`
	RevmuxTask        string                      `json:"revmux_task"`
	RevmuxRun         string                      `json:"revmux_run"`
	Profile           string                      `json:"profile"`
	State             RequestReviewState          `json:"state"`
	BaseRevision      string                      `json:"base_revision"`
	HeadRevision      string                      `json:"head_revision"`
	Cards             []VerifiedCard              `json:"cards"`
	Verification      string                      `json:"verification"`
	RequestedBy       string                      `json:"requested_by"`
	RetryOf           string                      `json:"retry_of,omitempty"`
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
	CreatedAt         string                      `json:"created_at"`
	StartedAt         string                      `json:"started_at,omitempty"`
	FinishedAt        string                      `json:"finished_at,omitempty"`
}

// RequestReviewTelemetryStatus classifies the completeness of stored revmux
// run-level telemetry for a review round.
type RequestReviewTelemetryStatus string

const (
	RequestReviewTelemetryComplete    RequestReviewTelemetryStatus = "complete"
	RequestReviewTelemetryPartial     RequestReviewTelemetryStatus = "partial"
	RequestReviewTelemetryUnavailable RequestReviewTelemetryStatus = "unavailable"
	RequestReviewTelemetryUnknown     RequestReviewTelemetryStatus = "unknown"
)

// ValidRequestReviewTelemetryStatus reports whether s is a supported telemetry status.
func ValidRequestReviewTelemetryStatus(s RequestReviewTelemetryStatus) bool {
	switch s {
	case RequestReviewTelemetryComplete,
		RequestReviewTelemetryPartial,
		RequestReviewTelemetryUnavailable,
		RequestReviewTelemetryUnknown:
		return true
	}
	return false
}

// RequestReviewTelemetrySource identifies which verified revmux artifact(s)
// supplied a round's run-level telemetry.
type RequestReviewTelemetrySource string

const (
	RequestReviewTelemetrySourceNone              RequestReviewTelemetrySource = "none"
	RequestReviewTelemetrySourceReport            RequestReviewTelemetrySource = "report"
	RequestReviewTelemetrySourceManifest          RequestReviewTelemetrySource = "manifest"
	RequestReviewTelemetrySourceReportAndManifest RequestReviewTelemetrySource = "report_and_manifest"
)

// ValidRequestReviewTelemetrySource reports whether s is a supported telemetry source.
func ValidRequestReviewTelemetrySource(s RequestReviewTelemetrySource) bool {
	switch s {
	case RequestReviewTelemetrySourceNone,
		RequestReviewTelemetrySourceReport,
		RequestReviewTelemetrySourceManifest,
		RequestReviewTelemetrySourceReportAndManifest:
		return true
	}
	return false
}

// RequestReviewTelemetry holds safe, whole-run revmux aggregates captured by
// the daemon for one review round. It never stores prompts, paths, dialogue,
// logs, tool payloads, or re-summed stage/agent totals.
//
// Nil DurationMS or Tokens means missing/unknown, never zero; an explicit 0 is
// represented by a non-nil pointer to 0.
type RequestReviewTelemetry struct {
	Status           RequestReviewTelemetryStatus `json:"status"`
	Source           RequestReviewTelemetrySource `json:"source"`
	DurationMS       *int64                       `json:"duration_ms"`
	Tokens           *int64                       `json:"tokens"`
	RevmuxStartedAt  *string                      `json:"revmux_started_at"`
	RevmuxFinishedAt *string                      `json:"revmux_finished_at"`
	RecordedAt       *string                      `json:"recorded_at"`
}

// RequestReviewMetricsRecord binds one round's revmux telemetry to its
// canonical Artel review round identity.
type RequestReviewMetricsRecord struct {
	ReviewID     string                 `json:"review_id"`
	RequestID    string                 `json:"request_id"`
	Round        int                    `json:"round"`
	Cycle        int                    `json:"cycle"`
	RevmuxTask   string                 `json:"revmux_task"`
	RevmuxRun    string                 `json:"revmux_run"`
	BaseRevision string                 `json:"base_revision"`
	HeadRevision string                 `json:"head_revision"`
	Telemetry    RequestReviewTelemetry `json:"telemetry"`
}

const (
	// MaxReviewBaseMaxRounds is the maximum project-configured base round budget.
	MaxReviewBaseMaxRounds = 5
	// MaxOwnerReviewExtraRounds caps explicit owner-authorized extra review rounds
	// granted on a single request after exhausting the base review budget.
	MaxOwnerReviewExtraRounds = 3
	// MaxEffectiveReviewMaxRounds is the absolute per-request ceiling including
	// explicit owner continuation grants.
	MaxEffectiveReviewMaxRounds = MaxReviewBaseMaxRounds + MaxOwnerReviewExtraRounds
)

// RequestReviewGrant records one explicit, bounded, owner-authorized extra
// mandatory review round granted for a specific target revision without
// resetting history or weakening the revmux gate.
type RequestReviewGrant struct {
	ID                   string `json:"id"`
	RequestID            string `json:"request_id"`
	GrantNo              int    `json:"grant_no"`
	ExtraRounds          int    `json:"extra_rounds"`
	TargetRevision       string `json:"target_revision"`
	ExpectedBlockEventID string `json:"expected_block_event_id,omitempty"`
	ExpectedReviewID     string `json:"expected_review_id,omitempty"`
	Reason               string `json:"reason"`
	GrantedBy            string `json:"granted_by"`
	ReviewID             string `json:"review_id,omitempty"`
	GrantedAt            string `json:"granted_at"`
}

const (
	ReviewPauseModeLocalRework = "local_rework"
	ReviewPauseModePaused      = "paused"
)

// ValidReviewPauseMode reports whether mode is a supported owner review pause mode.
func ValidReviewPauseMode(mode string) bool {
	return mode == ReviewPauseModeLocalRework || mode == ReviewPauseModePaused
}

// RequestReviewPause records an explicit owner-authored pause state on a
// request whose mandatory review budget is exhausted, pinned to a concrete
// latest non-passed review round and rotated pause_id for CAS updates/clears.
type RequestReviewPause struct {
	PauseID   string `json:"pause_id"`
	RequestID string `json:"request_id"`
	ReviewID  string `json:"review_id"`
	Mode      string `json:"mode"`
	Reason    string `json:"reason"`
	PausedBy  string `json:"paused_by"`
	PausedAt  string `json:"paused_at"`
	UpdatedAt string `json:"updated_at"`
}

// RequestReviewPauseResult is returned by POST /acp/v1/requests/{id}/reviews/pause.
type RequestReviewPauseResult struct {
	Pause    RequestReviewPause  `json:"pause"`
	Budget   RequestReviewBudget `json:"budget"`
	Decision *RequestDecision    `json:"decision,omitempty"`
}

// RequestReviewPauseClearResult is returned by DELETE /acp/v1/requests/{id}/reviews/pause.
type RequestReviewPauseClearResult struct {
	Cleared bool                `json:"cleared"`
	PauseID string              `json:"pause_id"`
	Budget  RequestReviewBudget `json:"budget"`
}

// KanbanReviewBudgetSummary is a compact read-only projection attached to open
// Kanban rows when mandatory review budget is exhausted, owner-paused, or
// repeat-cause stopped.
type KanbanReviewBudgetSummary struct {
	ReviewRequired         *bool  `json:"review_required,omitempty"`
	ConsumedRounds         int    `json:"consumed_rounds"`
	EffectiveMaxRounds     int    `json:"effective_max_rounds"`
	OwnerGrantsRemaining   int    `json:"owner_grants_remaining"`
	Exhausted              bool   `json:"exhausted"`
	CurrentCandidatePassed *bool  `json:"current_candidate_passed,omitempty"`
	PauseMode              string `json:"pause_mode,omitempty"`
	PausedReviewID         string `json:"paused_review_id,omitempty"`
	RepeatStopActive       bool   `json:"repeat_stop_active,omitempty"`
	RepeatStopID           string `json:"repeat_stop_id,omitempty"`
	RepeatStopCause        string `json:"repeat_stop_cause,omitempty"`
}

// RequestReviewBudget separates mandatory review budget consumption and
// technical/incomplete rounds from verified review verdicts without conflating
// findings counts across rounds, and reports remaining capacity and actions.
type RequestReviewBudget struct {
	RequestID                  string               `json:"request_id"`
	ReviewRequired             bool                 `json:"review_required"`
	BaseMaxRounds              int                  `json:"base_max_rounds"`
	OwnerGrantedRounds         int                  `json:"owner_granted_rounds"`
	MaxOwnerGrantRounds        int                  `json:"max_owner_grant_rounds"`
	OwnerGrantsRemaining       int                  `json:"owner_grants_remaining"`
	EffectiveMaxRounds         int                  `json:"effective_max_rounds"`
	ConsumedRounds             int                  `json:"consumed_rounds"`
	RemainingRounds            int                  `json:"remaining_rounds"`
	RequestReviewRounds        int                  `json:"request_review_rounds"`
	CandidateReviewRounds      int                  `json:"candidate_review_rounds"`
	ActiveReviewID             string               `json:"active_review_id,omitempty"`
	VerifiedPassedRounds       int                  `json:"verified_passed_rounds"`
	VerifiedFailedRounds       int                  `json:"verified_failed_rounds"`
	TechnicalErrorRounds       int                  `json:"technical_error_rounds"`
	IncompleteRosterRounds     int                  `json:"incomplete_roster_rounds"`
	InterruptedRounds          int                  `json:"interrupted_rounds"`
	CandidateReviewErrorRounds int                  `json:"candidate_review_error_rounds"`
	LatestRound                int                  `json:"latest_round,omitempty"`
	LatestReviewID             string               `json:"latest_review_id,omitempty"`
	LatestReviewState          RequestReviewState   `json:"latest_review_state,omitempty"`
	LatestHeadRevision         string               `json:"latest_head_revision,omitempty"`
	LatestStopReason           string               `json:"latest_stop_reason,omitempty"`
	LatestVerifiedRound        int                  `json:"latest_verified_round,omitempty"`
	LatestVerifiedReviewID     string               `json:"latest_verified_review_id,omitempty"`
	LatestVerifiedState        RequestReviewState   `json:"latest_verified_state,omitempty"`
	LatestVerifiedHeadRevision string               `json:"latest_verified_head_revision,omitempty"`
	LatestVerifiedGatingCount  *int                 `json:"latest_verified_gating_count,omitempty"`
	CandidateRevision          string               `json:"candidate_revision,omitempty"`
	CandidateCardVersions      []string             `json:"candidate_card_versions,omitempty"`
	ReviewBaseRevision         string               `json:"review_base_revision,omitempty"`
	ReviewRange                string               `json:"review_range,omitempty"`
	Exhausted                  bool                 `json:"exhausted"`
	Pause                      *RequestReviewPause  `json:"pause,omitempty"`
	ActiveTurn                 bool                 `json:"active_turn,omitempty"`
	CurrentReviewBlockEventID  string               `json:"current_review_block_event_id,omitempty"`
	AvailableActions           []string             `json:"available_actions"`
	AvailableActionsAfterTurn  []string             `json:"available_actions_after_turn,omitempty"`
	UnavailableReasons         map[string]string    `json:"unavailable_reasons,omitempty"`
	Grants                     []RequestReviewGrant `json:"grants"`
}

// RequestReviewContinueResult is returned by POST /acp/v1/requests/{id}/reviews/continue.
type RequestReviewContinueResult struct {
	Grant    RequestReviewGrant  `json:"grant"`
	Review   RequestReview       `json:"review"`
	Budget   RequestReviewBudget `json:"budget"`
	Decision *RequestDecision    `json:"decision,omitempty"`
}
