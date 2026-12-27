package efficiency

// PilotSchemaVersion identifies the supported JSON manifest schema for the
// v0.3.0 item 5 ("token utility / pre-review self-check") offline pilot.
const PilotSchemaVersion = "artel_token_utility_pilot_v1"

// Pilot arm constants.
const (
	PilotArmBaseline  = "baseline"
	PilotArmSelfCheck = "self_check"
)

// Pilot goal outcome constants.
const (
	PilotOutcomeAcceptedAutonomous     = "accepted_autonomous"
	PilotOutcomeAcceptedOwnerHelp      = "accepted_with_owner_help"
	PilotOutcomeAcceptedManualFollowup = "accepted_with_manual_followup"
	PilotOutcomeRejectedOrIncomplete   = "rejected_or_incomplete"
)

// Pilot attempt kind constants.
const (
	PilotAttemptACPRequest     = "acp_request"
	PilotAttemptReviewRound    = "review_round"
	PilotAttemptManualFollowup = "manual_followup"
)

// Pilot attempt status constants.
const (
	PilotAttemptStatusPassed    = "passed"
	PilotAttemptStatusFailed    = "failed"
	PilotAttemptStatusBlocked   = "blocked"
	PilotAttemptStatusCancelled = "cancelled"
	PilotAttemptStatusCompleted = "completed"
)

// Pilot token accounting basis constants.
const (
	PilotAccountingUncachedSplitVerified = "uncached_split_verified"
	PilotAccountingAggregateOnly         = "aggregate_only"
	PilotAccountingUnknown               = "unknown"
)

// Pilot review return classification constants.
const (
	PilotReturnRepeat            = "repeat"
	PilotReturnSameRuleOtherCase = "same_rule_other_case"
	PilotReturnNewDefect         = "new_defect"
)

// Pilot decision constants (ordered by fail-closed precedence).
const (
	PilotDecisionStop              = "stop"
	PilotDecisionProtocolViolation = "protocol_violation"
	PilotDecisionIncompleteData    = "incomplete_data"
	PilotDecisionContinuePilot     = "continue_pilot"
	PilotDecisionNoBenefit         = "no_benefit"
)

// Advisory size-signal thresholds from docs/plans/README.md item 5.
const (
	PilotSizeWarnAddedLines       = 1500
	PilotSizeWarnACPToReview45mMS = 45 * 60 * 1000
	PilotSizeWarnACPToReview60mMS = 60 * 60 * 1000
	PilotSizeWarnRound1Findings   = 5
	PilotMaxSelfCheckRules        = 5
	PilotRequiredComparablePairs  = 3
)

// PilotManifest is the pre-registered offline manifest for a token-utility A/B pilot.
type PilotManifest struct {
	SchemaVersion string          `json:"schema_version"`
	PilotID       string          `json:"pilot_id"`
	Title         string          `json:"title"`
	CreatedAt     string          `json:"created_at"`
	Invariants    PilotInvariants `json:"invariants"`
	Pairs         []PilotPair     `json:"pairs"`
}

// PilotInvariants fixes the conditions held constant across baseline and self_check.
type PilotInvariants struct {
	Project              string `json:"project"`
	CoordinatorProfile   string `json:"coordinator_profile"`
	DeveloperProfile     string `json:"developer_profile"`
	ReviewProfile        string `json:"review_profile"`
	ReviewConfirmProfile string `json:"review_confirm_profile,omitempty"`
	ChecksProfile        string `json:"checks_profile"`
	CheckOrderMode       string `json:"check_order_mode"`
	PermissionsBoundary  string `json:"permissions_boundary"`
	MaxReviewRounds      int    `json:"max_review_rounds"`
}

// PilotPair holds two pre-registered comparable goals (baseline and self_check).
type PilotPair struct {
	PairID            int         `json:"pair_id"`
	ComparabilityNote string      `json:"comparability_note"`
	Goals             []PilotGoal `json:"goals"`
}

// PilotGoal records one pre-registered deliverable goal and all of its attempts.
type PilotGoal struct {
	GoalID             string                 `json:"goal_id"`
	Arm                string                 `json:"arm"`
	CheckOrderMode     string                 `json:"check_order_mode,omitempty"`
	AcceptanceBound    string                 `json:"acceptance_boundary"`
	Outcome            string                 `json:"outcome"`
	FlowHistoryFile    string                 `json:"flow_history_file,omitempty"`
	ExpectedRequestIDs []string               `json:"expected_request_ids,omitempty"`
	SelfCheck          *PilotSelfCheck        `json:"self_check,omitempty"`
	Attempts           []PilotAttempt         `json:"attempts"`
	ReviewReturns      []PilotReviewReturn    `json:"review_returns"`
	RoundsToAccept     *int                   `json:"rounds_to_accept,omitempty"`
	OwnerManualMS      *int64                 `json:"owner_manual_ms"`
	TotalAcceptanceMS  *int64                 `json:"total_acceptance_ms"`
	PostAcceptance7d   PilotPostAcceptance7d  `json:"post_acceptance_7d"`
	SizeSignals        *PilotSizeSignalInputs `json:"size_signals,omitempty"`
}

// PilotSelfCheck records the structured pre-review self-check used in the self_check arm.
// Boolean control fields are nullable so omission is never mistaken for explicit false.
type PilotSelfCheck struct {
	Rules                      []PilotSelfCheckRule `json:"rules"`
	DevScenarioTableChecked    *bool                `json:"dev_scenario_table_checked"`
	CoordIndependentCase       string               `json:"coord_independent_case"`
	ExtraAgentOrMandatoryModel *bool                `json:"extra_agent_or_mandatory_model_call"`
	FullPerCardReviewAdded     *bool                `json:"full_per_card_review_added"`
}

// PilotSelfCheckRule captures one state/permission invariant selected by the coordinator.
type PilotSelfCheckRule struct {
	RuleID           string `json:"rule_id"`
	MutationSites    string `json:"mutation_sites"`
	Readers          string `json:"readers"`
	ForbiddenOutcome string `json:"forbidden_outcome"`
}

// PilotAttempt records one unique attempt (ACP request, revmux round, or manual follow-up).
type PilotAttempt struct {
	AttemptID  string          `json:"attempt_id"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	RequestID  string          `json:"request_id,omitempty"`
	Round      *int            `json:"round,omitempty"`
	ReviewTask string          `json:"review_task,omitempty"`
	ReviewRun  string          `json:"review_run,omitempty"`
	SourceFile string          `json:"source_file,omitempty"`
	Turns      *int            `json:"turns,omitempty"`
	DurationMS *int64          `json:"duration_ms,omitempty"`
	Usage      PilotStageUsage `json:"usage"`
}

// PilotStageUsage records explicit split token counters and currency costs for an attempt.
type PilotStageUsage struct {
	TokenAccountingBasis   string            `json:"token_accounting_basis"`
	InputUncached          *int64            `json:"input_uncached"`
	Output                 *int64            `json:"output"`
	CacheRead              *int64            `json:"cache_read"`
	CacheWrite             *int64            `json:"cache_write"`
	Thought                *int64            `json:"thought,omitempty"`
	Total                  *int64            `json:"total"`
	ReportedTurns          int               `json:"reported_turns"`
	MissingTurns           int               `json:"missing_turns"`
	TotalTurns             int               `json:"total_turns"`
	Overflow               bool              `json:"overflow,omitempty"`
	ZeroReconciled         bool              `json:"zero_reconciled,omitempty"`
	ZeroReconciliationNote string            `json:"zero_reconciliation_note,omitempty"`
	CostByCurrency         []PilotCostRecord `json:"cost_by_currency"`
}

// PilotCostRecord captures reported cost in a single currency for an attempt.
type PilotCostRecord struct {
	Currency      string   `json:"currency"`
	Amount        *float64 `json:"amount"`
	ReportedTurns int      `json:"reported_turns"`
	MissingTurns  int      `json:"missing_turns"`
	TotalTurns    int      `json:"total_turns"`
	Overflow      bool     `json:"overflow,omitempty"`
}

// PilotReviewReturn classifies one gating review finding bound to a specific review attempt.
type PilotReviewReturn struct {
	AttemptID                  string `json:"attempt_id"`
	Round                      int    `json:"round"`
	FindingID                  string `json:"finding_id"`
	RuleID                     string `json:"rule_id"`
	Condition                  string `json:"condition"`
	ObservedFailure            string `json:"observed_failure"`
	Reproduction               string `json:"reproduction"`
	Classification             string `json:"classification"`
	AllRuleSitesCheckedNextRnd *bool  `json:"all_rule_sites_checked_before_next_round,omitempty"`
}

// PilotPostAcceptance7d records the 7-day post-acceptance quality observation and stop signals.
// All stop-signal booleans are nullable so omission is treated as incomplete data, never as false.
type PilotPostAcceptance7d struct {
	Observed                *bool `json:"observed"`
	MissedMajorOrCritical   *int  `json:"missed_major_or_critical"`
	DataLoss                *bool `json:"data_loss"`
	DuplicateExternalAction *bool `json:"duplicate_external_action"`
}

// PilotSizeSignalInputs records optional work-size observations (strictly advisory).
type PilotSizeSignalInputs struct {
	AddedImplLines       *int   `json:"added_impl_lines,omitempty"`
	ACPToFirstReviewMS   *int64 `json:"acp_to_first_review_ms,omitempty"`
	Round1GatingFindings *int   `json:"round1_gating_findings,omitempty"`
}

// PilotArtifactRef holds a verified local artifact linked from a PilotAttempt.
type PilotArtifactRef struct {
	AttemptID     string
	RelPath       string
	FullPath      string
	Kind          string
	HasUsage      bool
	HasWindow     bool
	RequestReport *RequestMetricsReport
	ReviewStats   *PilotRequestReviewStatsArtifact
	RevmuxReport  *PilotRevmuxArtifact
}

// PilotFlowWindowArtifact mirrors store.FlowMetricsWindow.
type PilotFlowWindowArtifact struct {
	AsOf string `json:"as_of"`
	From string `json:"from"`
	To   string `json:"to"`
}

// PilotFlowHistoryArtifact mirrors the relevant fields of store.ProjectFlowMetricsReport
// emitted by `artelctl stats flow --project UUID --unit UUID --json`.
type PilotFlowHistoryArtifact struct {
	ProjectID string                   `json:"project_id"`
	Window    *PilotFlowWindowArtifact `json:"window"`
	Unit      *PilotFlowUnitArtifact   `json:"unit"`
}

// PilotFlowReviewTelemetry mirrors store.FlowReviewTelemetryCoverage.
type PilotFlowReviewTelemetry struct {
	TotalRounds     *int   `json:"total_rounds"`
	CompleteRounds  *int   `json:"complete_rounds"`
	KnownDurationMS *int64 `json:"known_duration_ms"`
	KnownTokens     *int64 `json:"known_tokens"`
}

// PilotExternalCompletion mirrors the relevant fields of domain.ExternalCompletion.
type PilotExternalCompletion struct {
	RequestID string `json:"request_id"`
	Claimed   struct {
		AssistanceSource string `json:"assistance_source"`
	} `json:"claimed"`
}

// PilotFlowWaits mirrors the relevant fields of store.FlowWaitsBreakdown.
type PilotFlowWaits struct {
	ActiveACPMS          *int64 `json:"active_acp_ms"`
	ReviewRunWaitMS      *int64 `json:"review_run_wait_ms"`
	HumanResponderWaitMS *int64 `json:"human_responder_wait_ms"`
}

// PilotFlowUnitArtifact mirrors store.FlowUnitHistory.
type PilotFlowUnitArtifact struct {
	Item struct {
		UnitID           string `json:"unit_id"`
		State            string `json:"state"`
		Boundary         string `json:"boundary"`
		AttemptsCount    *int   `json:"attempts_count"`
		ExternalAssisted bool   `json:"external_assisted"`
	} `json:"item"`
	Attempts []struct {
		AttemptSeq         int                       `json:"attempt_seq"`
		RequestID          string                    `json:"request_id"`
		State              string                    `json:"state"`
		CreatedAt          string                    `json:"created_at"`
		ReviewRounds       *int                      `json:"review_rounds"`
		ExternalCompletion *PilotExternalCompletion  `json:"external_completion"`
		Waits              *PilotFlowWaits           `json:"waits"`
		Usage              *UsageMetrics             `json:"usage"`
		ReviewTelemetry    *PilotFlowReviewTelemetry `json:"review_telemetry"`
	} `json:"attempts"`
}

// PilotRequestReviewStatsArtifact mirrors store.RequestReviewsMetricsReport
// emitted by `artelctl stats reviews --request UUID --json`.
type PilotRequestReviewStatsArtifact struct {
	ProjectID    string        `json:"project_id"`
	RequestID    string        `json:"request_id"`
	RequestState string        `json:"request_state"`
	Window       MetricsWindow `json:"window"`
	Revmux       struct {
		TotalRounds  *int `json:"total_rounds"`
		ActiveRounds *int `json:"active_rounds"`
	} `json:"revmux"`
	ACP struct {
		Totals struct {
			Effort RoleEffortSummary `json:"effort"`
			Usage  UsageMetrics      `json:"usage"`
		} `json:"totals"`
	} `json:"acp"`
	Rounds    []PilotRequestReviewRoundArtifact `json:"rounds"`
	HasRounds bool                              `json:"-"`
}

// PilotRequestReviewRoundArtifact mirrors store.RequestReviewRoundMetrics.
type PilotRequestReviewRoundArtifact struct {
	Round       int    `json:"round"`
	RevmuxTask  string `json:"revmux_task"`
	RevmuxRun   string `json:"revmux_run"`
	Profile     string `json:"profile"`
	State       string `json:"state"`
	GatePassed  *bool  `json:"gate_passed"`
	GatingCount *int   `json:"gating_count"`
	Degraded    *bool  `json:"degraded"`
	Sources     *struct {
		Expected      int `json:"expected"`
		Reported      int `json:"reported"`
		DegradedCount int `json:"degraded_count"`
	} `json:"sources"`
	Revmux struct {
		Status     string `json:"status"`
		Tokens     *int64 `json:"tokens"`
		DurationMS *int64 `json:"duration_ms"`
	} `json:"revmux"`
}

// PilotRevmuxFinding captures finding identity and severity from a saved revmux JSON report.
type PilotRevmuxFinding struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
}

// PilotRevmuxAgent captures one reviewer entry in a revmux sources.agents roster.
type PilotRevmuxAgent struct {
	Name           string `json:"name"`
	RequestedModel string `json:"requested_model"`
	ActualModel    string `json:"actual_model"`
	Degraded       *bool  `json:"degraded"`
}

// PilotRevmuxStage captures stage-level model metadata from a saved revmux JSON report.
type PilotRevmuxStage struct {
	Name     string `json:"name"`
	Executor string `json:"executor"`
	Model    string `json:"model"`
}

// PilotRevmuxArtifact captures the verifiable metadata fields of a saved revmux JSON report.
type PilotRevmuxArtifact struct {
	Scope struct {
		Task string `json:"task"`
		Run  string `json:"run"`
	} `json:"scope"`
	Sources *struct {
		Expected *int               `json:"expected"`
		Reported *int               `json:"reported"`
		Degraded []string           `json:"degraded"`
		Agents   []PilotRevmuxAgent `json:"agents"`
	} `json:"sources"`
	HasDegraded bool                 `json:"-"`
	HasAgents   bool                 `json:"-"`
	GatePassed  *bool                `json:"gate_passed"`
	GatingCount *int                 `json:"gating_count"`
	Findings    []PilotRevmuxFinding `json:"findings"`
	HasFindings bool                 `json:"-"`
	Stats       struct {
		DurationMS *int64             `json:"duration_ms"`
		Tokens     *int64             `json:"tokens"`
		Stages     []PilotRevmuxStage `json:"stages"`
	} `json:"stats"`
}

// LoadedPilot bundles a validated PilotManifest with any linked local artifacts.
type LoadedPilot struct {
	ManifestPath string
	Manifest     PilotManifest
	Artifacts    map[string]PilotArtifactRef
	FlowHistory  map[string]PilotFlowHistoryArtifact
	InputPaths   []string
}

// PilotReport is the deterministic offline output of `artel-efficiency pilot`.
type PilotReport struct {
	SchemaVersion        string                    `json:"schema_version"`
	PilotID              string                    `json:"pilot_id"`
	Title                string                    `json:"title"`
	CreatedAt            string                    `json:"created_at"`
	Invariants           PilotInvariants           `json:"invariants"`
	Decision             string                    `json:"decision"`
	EconomyClaimAllowed  bool                      `json:"economy_claim_allowed"`
	RuleChangeAuthorized bool                      `json:"rule_change_authorized"`
	StopTriggered        bool                      `json:"stop_triggered"`
	StopSignals          []string                  `json:"stop_signals"`
	ProtocolViolations   []string                  `json:"protocol_violations"`
	CompletenessGaps     []string                  `json:"completeness_gaps"`
	Criteria             PilotDecisionCriteria     `json:"criteria"`
	Baseline             PilotArmSummary           `json:"baseline"`
	SelfCheck            PilotArmSummary           `json:"self_check"`
	Pairs                []PilotPairComparison     `json:"pairs"`
	CostComparison       []PilotCurrencyComparison `json:"cost_comparison"`
	AdvisorySizeSignals  []PilotAdvisorySizeSignal `json:"advisory_size_signals"`
}

// PilotDecisionCriteria records each evaluated decision criterion independently.
type PilotDecisionCriteria struct {
	ComparablePairsCount          int    `json:"comparable_pairs_count"`
	PairsWithFewerRepeatsOrRework int    `json:"pairs_with_fewer_repeats_or_rework"`
	TokensPerAcceptedReduced      *bool  `json:"tokens_per_accepted_reduced"`
	PairsImprovementMet           *bool  `json:"pairs_improvement_met"`
	OwnerManualNotIncreased       *bool  `json:"owner_manual_not_increased"`
	TotalTimeWithin10Pct          *bool  `json:"total_time_within_10_pct"`
	Summary                       string `json:"summary"`
}

// PilotArmSummary aggregates all goals (including unaccepted ones) in one arm.
type PilotArmSummary struct {
	Arm                        string                       `json:"arm"`
	GoalsTotal                 int                          `json:"goals_total"`
	AcceptedGoals              int                          `json:"accepted_goals"`
	AcceptedWithoutOwnerHelp   int                          `json:"accepted_without_owner_help"`
	AcceptedWithOwnerHelp      int                          `json:"accepted_with_owner_help"`
	AcceptedWithManualFollowup int                          `json:"accepted_with_manual_followup"`
	RejectedOrIncompleteGoals  int                          `json:"rejected_or_incomplete_goals"`
	TotalAttempts              int                          `json:"total_attempts"`
	TotalTurns                 *int64                       `json:"total_turns"`
	RepeatFindings             int                          `json:"repeat_findings"`
	SameRuleOtherCaseFindings  int                          `json:"same_rule_other_case_findings"`
	NewDefectFindings          int                          `json:"new_defect_findings"`
	TotalReviewReturns         int                          `json:"total_review_returns"`
	OwnerManualMS              *int64                       `json:"owner_manual_ms"`
	TotalAcceptanceMS          *int64                       `json:"total_acceptance_ms"`
	ByStage                    map[string]PilotTokenTotals  `json:"by_stage"`
	AllStages                  PilotTokenTotals             `json:"all_stages"`
	TokensPerAcceptedResult    *float64                     `json:"tokens_per_accepted_result"`
	UncachedPerAcceptedResult  *float64                     `json:"uncached_input_per_accepted_result"`
	CostByCurrency             []PilotCostTotals            `json:"cost_by_currency"`
	CostByStage                map[string][]PilotCostTotals `json:"cost_by_stage,omitempty"`
	Goals                      []PilotGoalSummary           `json:"goals"`
}

// PilotTokenTotals holds exact summed split token counters and completeness status.
type PilotTokenTotals struct {
	Attempts      int    `json:"attempts"`
	InputUncached *int64 `json:"input_uncached"`
	Output        *int64 `json:"output"`
	CacheRead     *int64 `json:"cache_read"`
	CacheWrite    *int64 `json:"cache_write"`
	Thought       *int64 `json:"thought,omitempty"`
	Total         *int64 `json:"total"`
	ReportedTurns int64  `json:"reported_turns"`
	MissingTurns  int64  `json:"missing_turns"`
	TotalTurns    int64  `json:"total_turns"`
	Overflow      bool   `json:"overflow"`
	Complete      bool   `json:"complete"`
}

// PilotCostTotals holds summed per-currency cost with explicit completeness tracking.
type PilotCostTotals struct {
	Currency      string   `json:"currency"`
	Total         *float64 `json:"total"`
	ReportedTurns int64    `json:"reported_turns"`
	MissingTurns  int64    `json:"missing_turns"`
	TotalTurns    int64    `json:"total_turns"`
	Overflow      bool     `json:"overflow"`
	Complete      bool     `json:"complete"`
}

// PilotGoalSummary summarizes one goal's outcomes, returns, spend, and completeness.
type PilotGoalSummary struct {
	GoalID                    string           `json:"goal_id"`
	PairID                    int              `json:"pair_id"`
	Arm                       string           `json:"arm"`
	Outcome                   string           `json:"outcome"`
	Accepted                  bool             `json:"accepted"`
	VerifiedFirstPass         bool             `json:"verified_first_pass"`
	Attempts                  int              `json:"attempts"`
	Turns                     *int64           `json:"turns"`
	RoundsToAccept            *int             `json:"rounds_to_accept,omitempty"`
	RepeatFindings            int              `json:"repeat_findings"`
	SameRuleOtherCaseFindings int              `json:"same_rule_other_case_findings"`
	NewDefectFindings         int              `json:"new_defect_findings"`
	TotalReviewReturns        int              `json:"total_review_returns"`
	OwnerManualMS             *int64           `json:"owner_manual_ms"`
	TotalAcceptanceMS         *int64           `json:"total_acceptance_ms"`
	Tokens                    PilotTokenTotals `json:"tokens"`
	Complete                  bool             `json:"complete"`
}

// PilotPairComparison compares baseline vs self_check for one pre-registered pair.
type PilotPairComparison struct {
	PairID            int    `json:"pair_id"`
	ComparabilityNote string `json:"comparability_note"`
	BaselineGoalID    string `json:"baseline_goal_id"`
	SelfCheckGoalID   string `json:"self_check_goal_id"`
	ComparisonMode    string `json:"comparison_mode"`
	SelfCheckImproved *bool  `json:"self_check_improved"`
	Detail            string `json:"detail"`
}

// PilotCurrencyComparison compares monetary spend per currency separately from tokens.
type PilotCurrencyComparison struct {
	Currency                 string   `json:"currency"`
	BaselineTotal            *float64 `json:"baseline_total"`
	SelfCheckTotal           *float64 `json:"self_check_total"`
	BaselinePerAccepted      *float64 `json:"baseline_per_accepted"`
	SelfCheckPerAccepted     *float64 `json:"self_check_per_accepted"`
	MonetarySavingsConfirmed *bool    `json:"monetary_savings_confirmed"`
	CompletenessNote         string   `json:"completeness_note,omitempty"`
}

// PilotAdvisorySizeSignal records an advisory-only work-size observation.
type PilotAdvisorySizeSignal struct {
	GoalID       string `json:"goal_id"`
	PairID       int    `json:"pair_id"`
	Arm          string `json:"arm"`
	Signal       string `json:"signal"`
	Observed     string `json:"observed"`
	Threshold    string `json:"threshold"`
	AdvisoryOnly bool   `json:"advisory_only"`
}
