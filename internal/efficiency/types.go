// Package efficiency implements strictly offline, read-only efficiency analysis
// over saved Artel CLI reports (`artelctl stats`, `artelctl requests reviews`,
// `artelctl requests transitions`) and compact request summary tables.
//
// It never opens SQLite, never connects to a daemon, never invokes external
// models or `revmux`, and never mutates Artel state.
package efficiency

import "encoding/json"

// BundleSchemaVersion identifies the supported JSON manifest schema for
// offline efficiency analysis bundles.
const BundleSchemaVersion = "artel_efficiency_bundle_v1"

// MetricsWindow mirrors store.MetricsWindow (UTC RFC3339Nano bounds).
type MetricsWindow struct {
	AsOf string  `json:"as_of"`
	From *string `json:"from"`
	To   *string `json:"to"`
}

// DurationSummary mirrors store.DurationSummary.
type DurationSummary struct {
	TotalCount   int      `json:"total_count"`
	KnownCount   int      `json:"known_count"`
	UnknownCount int      `json:"unknown_count"`
	TotalMS      *int64   `json:"total_ms"`
	AvgMS        *float64 `json:"avg_ms"`
	MinMS        *int64   `json:"min_ms"`
	MaxMS        *int64   `json:"max_ms"`
}

// StageTimeMetric mirrors store.StageTimeMetric.
type StageTimeMetric struct {
	TotalMS      *int64 `json:"total_ms"`
	KnownCards   int    `json:"known_cards"`
	UnknownCards int    `json:"unknown_cards"`
}

// EffortMetric mirrors store.EffortMetric. Turn-overlap counts are nullable so
// merging disjoint adjacent windows of one request can mark straddle-sensitive
// counts as null (unknown union across window boundary) while keeping exact
// per-slice counts in PeriodSlices and exact additive ClaimedTurns / milliseconds.
type EffortMetric struct {
	ClaimedTurns                 int    `json:"claimed_turns"`
	OverlappingTurns             *int   `json:"overlapping_turns"`
	OpenTurns                    *int   `json:"open_turns"`
	KnownDurationTurns           *int   `json:"known_duration_turns"`
	UnknownDurationTurns         *int   `json:"unknown_duration_turns"`
	TotalMS                      *int64 `json:"total_ms"`
	SetupKnownTurns              *int   `json:"setup_known_turns"`
	SetupUnknownTurns            *int   `json:"setup_unknown_turns"`
	SetupMS                      *int64 `json:"setup_ms"`
	PromptKnownTurns             *int   `json:"prompt_known_turns"`
	PromptUnknownTurns           *int   `json:"prompt_unknown_turns"`
	PromptMS                     *int64 `json:"prompt_ms"`
	WallClockActiveMS            *int64 `json:"wall_clock_active_ms"`
	NonAdditiveTurnCountsUnknown bool   `json:"non_additive_turn_counts_unknown,omitempty"`
	// DurationIncomplete is set by a merge in which a merged effort had turns
	// of unknown duration. It is what carries the fact once a merge clears
	// the turn counts that would say how many, also while the summed duration
	// is still unknown. It is printed where a duration is summed.
	DurationIncomplete bool `json:"duration_incomplete,omitempty"`
}

// RoleEffortSummary mirrors store.RoleEffortSummary.
type RoleEffortSummary struct {
	Total       EffortMetric `json:"total"`
	Coordinator EffortMetric `json:"coordinator"`
	Developer   EffortMetric `json:"developer"`
}

// WaitMetric mirrors store.WaitMetric.
type WaitMetric struct {
	OwnerDecisionWaitMS   int64 `json:"owner_decision_wait_ms"`
	BlockedMS             int64 `json:"blocked_ms"`
	CombinedHumanWaitMS   int64 `json:"combined_human_wait_ms"`
	OverlapMS             int64 `json:"overlap_ms"`
	UnknownBlockIntervals int   `json:"unknown_block_intervals"`
}

// ProjectWaits mirrors store.ProjectWaits.
type ProjectWaits struct {
	PerRequestTotals WaitMetric `json:"per_request_totals"`
	WallClock        WaitMetric `json:"wall_clock"`
}

// QualityMetrics mirrors store.QualityMetrics.
type QualityMetrics struct {
	ReviewSubmissions            int      `json:"review_submissions"`
	ReviewReturns                int      `json:"review_returns"`
	ReworkReturns                int      `json:"rework_returns"`
	CompletedCards               *int     `json:"completed_cards"`
	ReviewedCompletedCards       *int     `json:"reviewed_completed_cards"`
	UnreviewedCompletedCards     *int     `json:"unreviewed_completed_cards"`
	FirstPassAcceptedCards       *int     `json:"first_pass_accepted_cards"`
	FirstPassAcceptanceRate      *float64 `json:"first_pass_acceptance_rate"`
	CompletedReviewIterations    *int     `json:"completed_review_iterations"`
	AvgIterationsPerReviewedCard *float64 `json:"avg_iterations_per_reviewed_card"`
}

// CardQualityMetrics mirrors store.CardQualityMetrics.
type CardQualityMetrics struct {
	ReviewSubmissions         int   `json:"review_submissions"`
	ReviewReturns             int   `json:"review_returns"`
	ReworkReturns             int   `json:"rework_returns"`
	LifetimeReviewSubmissions int   `json:"lifetime_review_submissions"`
	LifetimeReworkReturns     int   `json:"lifetime_rework_returns"`
	FirstPassAccepted         *bool `json:"first_pass_accepted"`
}

// AutonomyMetrics mirrors store.AutonomyMetrics.
type AutonomyMetrics struct {
	OwnerDecisionsAsked                    int      `json:"owner_decisions_asked"`
	OwnerDecisionsAnswered                 int      `json:"owner_decisions_answered"`
	OwnerDecisionsOpenAtEnd                int      `json:"owner_decisions_open_at_end"`
	OwnerMessages                          int      `json:"owner_messages"`
	ConfirmedOperationalRecoveries         int      `json:"confirmed_operational_recoveries"`
	OtherOwnerContactMessages              int      `json:"other_owner_contact_messages"`
	CompletedRequests                      int      `json:"completed_requests"`
	CompletedWithoutRecordedOwnerHelp      int      `json:"completed_without_recorded_owner_help"`
	CompletedWithoutRecordedOwnerHelpShare *float64 `json:"completed_without_recorded_owner_help_share"`
	CompletedDecisionFree                  int      `json:"completed_decision_free"`
	CompletedDecisionFreeShare             *float64 `json:"completed_decision_free_share"`
	CompletedConfirmedRecoveryFree         int      `json:"completed_confirmed_recovery_free"`
	CompletedConfirmedRecoveryFreeShare    *float64 `json:"completed_confirmed_recovery_free_share"`
}

// RequestAutonomyMetrics mirrors store.RequestAutonomyMetrics.
type RequestAutonomyMetrics struct {
	OwnerDecisionsAsked               int   `json:"owner_decisions_asked"`
	OwnerDecisionsAnswered            int   `json:"owner_decisions_answered"`
	OwnerDecisionsOpenAtEnd           int   `json:"owner_decisions_open_at_end"`
	OwnerMessages                     int   `json:"owner_messages"`
	ConfirmedOperationalRecoveries    int   `json:"confirmed_operational_recoveries"`
	OtherOwnerContactMessages         int   `json:"other_owner_contact_messages"`
	CompletedWithoutRecordedOwnerHelp *bool `json:"completed_without_recorded_owner_help"`
	DecisionFree                      *bool `json:"decision_free"`
	ConfirmedRecoveryFree             *bool `json:"confirmed_recovery_free"`
}

// ReliabilityMetrics mirrors store.ReliabilityMetrics.
type ReliabilityMetrics struct {
	TotalTurns                        int            `json:"total_turns"`
	SetupOnlyAttempts                 int            `json:"setup_only_attempts"`
	PromptedTurns                     int            `json:"prompted_turns"`
	OpenTurns                         *int           `json:"open_turns"`
	OutcomesIncomplete                bool           `json:"outcomes_incomplete,omitempty"`
	CompletedTurns                    int            `json:"completed_turns"`
	StalledTurns                      int            `json:"stalled_turns"`
	FailedStarts                      int            `json:"failed_starts"`
	Timeouts                          int            `json:"timeouts"`
	Interruptions                     int            `json:"interruptions"`
	DaemonRestartInterruptions        int            `json:"daemon_restart_interruptions"`
	ReleasedTurns                     int            `json:"released_turns"`
	BlockedTurns                      int            `json:"blocked_turns"`
	ByFailureKind                     map[string]int `json:"by_failure_kind"`
	ByRecoveryMode                    map[string]int `json:"by_recovery_mode"`
	AutomaticSetupRetries             int            `json:"automatic_setup_retries"`
	AutomaticSetupRequeues            int            `json:"automatic_setup_requeues"`
	ConfirmedOwnerUnblocks            int            `json:"confirmed_owner_unblocks"`
	OwnerUnblocksPer100CompletedTurns *float64       `json:"owner_unblocks_per_100_completed_turns"`
	HandoffFactMessages               int            `json:"handoff_fact_messages"`
	FollowUpTurnsAfterFailure         int            `json:"follow_up_turns_after_failure"`
	FollowUpAfterSetupRetry           int            `json:"follow_up_after_setup_retry"`
	FollowUpAfterAutoRequeue          int            `json:"follow_up_after_auto_requeue"`
	FollowUpAfterOwnerUnblock         int            `json:"follow_up_after_owner_unblock"`
}

// UsageCounter mirrors store.UsageCounter, with optional CoverageUnknown when
// an offline summary aggregate provides a numeric total without turn-level coverage.
type UsageCounter struct {
	Total           *int64 `json:"total"`
	Overflow        bool   `json:"overflow"`
	ReportedTurns   int    `json:"reported_turns"`
	MissingTurns    int    `json:"missing_turns"`
	TotalTurns      int    `json:"total_turns"`
	CoverageUnknown bool   `json:"coverage_unknown,omitempty"`
}

// CurrencyCost mirrors store.CurrencyCost.
type CurrencyCost struct {
	Currency      string   `json:"currency"`
	Total         *float64 `json:"total"`
	Overflow      bool     `json:"overflow"`
	ReportedTurns int      `json:"reported_turns"`
}

// UsageCostSummary mirrors store.UsageCostSummary.
type UsageCostSummary struct {
	ByCurrency    []CurrencyCost `json:"by_currency"`
	ReportedTurns int            `json:"reported_turns"`
	MissingTurns  int            `json:"missing_turns"`
	TotalTurns    int            `json:"total_turns"`
}

// UsageMetrics mirrors store.UsageMetrics.
type UsageMetrics struct {
	ACPTurns          int              `json:"acp_turns"`
	ModelCalls        UsageCounter     `json:"model_calls"`
	InputTokens       UsageCounter     `json:"input_tokens"`
	OutputTokens      UsageCounter     `json:"output_tokens"`
	CachedReadTokens  UsageCounter     `json:"cached_read_tokens"`
	CachedWriteTokens UsageCounter     `json:"cached_write_tokens"`
	ThoughtTokens     UsageCounter     `json:"thought_tokens"`
	TotalTokens       UsageCounter     `json:"total_tokens"`
	Cost              UsageCostSummary `json:"cost"`
}

// AgentGroupKey mirrors store.AgentGroupKey.
type AgentGroupKey struct {
	Role                 string  `json:"role"`
	Adapter              *string `json:"adapter"`
	ProfileKey           *string `json:"profile_key"`
	ConfiguredModel      *string `json:"configured_model"`
	ConfiguredLevelID    *string `json:"configured_level_id"`
	ConfiguredLevelValue *string `json:"configured_level_value"`
}

// AgentGroupStats mirrors store.AgentGroupStats.
type AgentGroupStats struct {
	Key         AgentGroupKey      `json:"key"`
	Effort      EffortMetric       `json:"effort"`
	Reliability ReliabilityMetrics `json:"reliability"`
	Usage       UsageMetrics       `json:"usage"`
	// ReliabilityExported says whether the saved group carried the block and
	// failure counters of its own turns. It is filled by UnmarshalJSON; a
	// group built in memory has it false until set.
	ReliabilityExported bool `json:"-"`
}

// AgentTotals mirrors store.AgentTotals.
type AgentTotals struct {
	Effort      EffortMetric       `json:"effort"`
	Reliability ReliabilityMetrics `json:"reliability"`
	Usage       UsageMetrics       `json:"usage"`
}

// RequestCardSummary mirrors store.RequestCardSummary.
type RequestCardSummary struct {
	CardID                 string                     `json:"card_id"`
	State                  string                     `json:"state"`
	DependsOn              []string                   `json:"depends_on"`
	CreatedAt              *string                    `json:"created_at"`
	CompletedAt            *string                    `json:"completed_at"`
	LeadTimeMS             *int64                     `json:"lead_time_ms"`
	OpenElapsedMS          *int64                     `json:"open_elapsed_ms"`
	StageTime              map[string]StageTimeMetric `json:"stage_time"`
	QueueTimeInPeriod      StageTimeMetric            `json:"queue_time_in_period"`
	DependencyWaitInPeriod StageTimeMetric            `json:"dependency_wait_in_period"`
	Quality                CardQualityMetrics         `json:"quality"`
	DeveloperEffort        EffortMetric               `json:"developer_effort"`
	Usage                  UsageMetrics               `json:"usage"`
}

// ProjectFlow mirrors store.ProjectFlow.
type ProjectFlow struct {
	RequestsIncoming            int                        `json:"requests_incoming"`
	RequestsCompleted           int                        `json:"requests_completed"`
	RequestsBacklog             json.RawMessage            `json:"requests_backlog"`
	CardsIncoming               int                        `json:"cards_incoming"`
	CardsIncomingUnknownCreated int                        `json:"cards_incoming_unknown_created"`
	CardsCompleted              int                        `json:"cards_completed"`
	CardsCompletedUnknownTime   int                        `json:"cards_completed_unknown_time"`
	CardsBacklog                json.RawMessage            `json:"cards_backlog"`
	CompletedRequestLeadTime    DurationSummary            `json:"completed_request_lead_time"`
	OpenRequestElapsed          DurationSummary            `json:"open_request_elapsed"`
	CompletedRequestQueueTime   DurationSummary            `json:"completed_request_queue_time"`
	RequestQueueTimeInPeriod    DurationSummary            `json:"request_queue_time_in_period"`
	CompletedCardLeadTime       DurationSummary            `json:"completed_card_lead_time"`
	OpenCardElapsed             DurationSummary            `json:"open_card_elapsed"`
	CardQueueTimeInPeriod       DurationSummary            `json:"card_queue_time_in_period"`
	CardDependencyWaitInPeriod  DurationSummary            `json:"card_dependency_wait_in_period"`
	CardStageTime               map[string]StageTimeMetric `json:"card_stage_time"`
}

// RequestFlow mirrors store.RequestFlow.
type RequestFlow struct {
	State                       string                     `json:"state"`
	CreatedAt                   string                     `json:"created_at"`
	StartedAt                   *string                    `json:"started_at"`
	CompletedAt                 *string                    `json:"completed_at"`
	ExternalClosedAt            *string                    `json:"external_closed_at"`
	RejectedAt                  *string                    `json:"rejected_at,omitempty"`
	LeadTimeMS                  *int64                     `json:"lead_time_ms"`
	OpenElapsedMS               *int64                     `json:"open_elapsed_ms"`
	QueueTimeTotalMS            *int64                     `json:"queue_time_total_ms"`
	QueueTimeInPeriodMS         *int64                     `json:"queue_time_in_period_ms"`
	CardsIncoming               int                        `json:"cards_incoming"`
	CardsIncomingUnknownCreated int                        `json:"cards_incoming_unknown_created"`
	CardsCompleted              int                        `json:"cards_completed"`
	CardsCompletedUnknownTime   int                        `json:"cards_completed_unknown_time"`
	CardsBacklog                json.RawMessage            `json:"cards_backlog"`
	CompletedCardLeadTime       DurationSummary            `json:"completed_card_lead_time"`
	OpenCardElapsed             DurationSummary            `json:"open_card_elapsed"`
	CardQueueTimeInPeriod       DurationSummary            `json:"card_queue_time_in_period"`
	CardDependencyWaitInPeriod  DurationSummary            `json:"card_dependency_wait_in_period"`
	CardStageTime               map[string]StageTimeMetric `json:"card_stage_time"`
}

// CardFlow mirrors store.CardFlow.
type CardFlow struct {
	State                  string                     `json:"state"`
	DependsOn              []string                   `json:"depends_on"`
	CreatedAt              *string                    `json:"created_at"`
	CompletedAt            *string                    `json:"completed_at"`
	LeadTimeMS             *int64                     `json:"lead_time_ms"`
	OpenElapsedMS          *int64                     `json:"open_elapsed_ms"`
	StageTime              map[string]StageTimeMetric `json:"stage_time"`
	QueueTimeInPeriod      StageTimeMetric            `json:"queue_time_in_period"`
	DependencyWaitInPeriod StageTimeMetric            `json:"dependency_wait_in_period"`
}

// ProjectMetricsReport mirrors store.ProjectMetricsReport.
type ProjectMetricsReport struct {
	ProjectID        string             `json:"project_id"`
	Archived         bool               `json:"archived"`
	Window           MetricsWindow      `json:"window"`
	Live             json.RawMessage    `json:"live"`
	Flow             ProjectFlow        `json:"flow"`
	Effort           RoleEffortSummary  `json:"effort"`
	Waits            ProjectWaits       `json:"waits"`
	DecisionDelivery json.RawMessage    `json:"decision_delivery"`
	Quality          QualityMetrics     `json:"quality"`
	Autonomy         AutonomyMetrics    `json:"autonomy"`
	Reliability      ReliabilityMetrics `json:"reliability"`
	Usage            UsageMetrics       `json:"usage"`
	Operations       json.RawMessage    `json:"operations,omitempty"`
	Agents           []AgentGroupStats  `json:"agents"`
}

// RequestMetricsReport mirrors store.RequestMetricsReport.
type RequestMetricsReport struct {
	ProjectID          string                 `json:"project_id"`
	RequestID          string                 `json:"request_id"`
	Window             MetricsWindow          `json:"window"`
	Live               json.RawMessage        `json:"live"`
	Flow               RequestFlow            `json:"flow"`
	Effort             RoleEffortSummary      `json:"effort"`
	Waits              WaitMetric             `json:"waits"`
	DecisionDelivery   json.RawMessage        `json:"decision_delivery"`
	Quality            QualityMetrics         `json:"quality"`
	Autonomy           RequestAutonomyMetrics `json:"autonomy"`
	ExternalCompletion json.RawMessage        `json:"external_completion,omitempty"`
	Reliability        ReliabilityMetrics     `json:"reliability"`
	Usage              UsageMetrics           `json:"usage"`
	Operations         json.RawMessage        `json:"operations,omitempty"`
	Cards              []RequestCardSummary   `json:"cards"`
	Agents             []AgentGroupStats      `json:"agents"`
	// Present says which result fields the saved report carries. It is filled
	// by UnmarshalJSON; a report built in memory has none until set.
	Present RequestPresence `json:"-"`
}

// RequestPresence says which result fields a saved request report carries.
// A report may leave a field out, and its zero value is then not a
// measurement. The loader accepts such reports; results read from a missing
// field stay unknown.
type RequestPresence struct {
	// State: flow.state was exported.
	State bool
	// BlockedCount: live.counts.blocked_requests was exported. Without it an
	// open request cannot be told apart from a blocked one.
	BlockedCount bool
	// OwnerHelp: the autonomy counters of owner help were exported.
	OwnerHelp bool
	// Reliability: the reliability counters of blocks and failures were exported.
	Reliability bool
}

// CardMetricsReport mirrors store.CardMetricsReport.
type CardMetricsReport struct {
	ProjectID                      string             `json:"project_id"`
	RequestID                      string             `json:"request_id"`
	CardID                         string             `json:"card_id"`
	Window                         MetricsWindow      `json:"window"`
	Live                           json.RawMessage    `json:"live"`
	Flow                           CardFlow           `json:"flow"`
	DeveloperEffort                EffortMetric       `json:"developer_effort"`
	DeveloperBlockedMS             int64              `json:"developer_blocked_ms"`
	DeveloperUnknownBlockIntervals int                `json:"developer_unknown_block_intervals"`
	RequestWaitsContext            WaitMetric         `json:"request_waits_context"`
	Quality                        CardQualityMetrics `json:"quality"`
	Autonomy                       json.RawMessage    `json:"autonomy"`
	Reliability                    ReliabilityMetrics `json:"reliability"`
	Usage                          UsageMetrics       `json:"usage"`
	Agents                         []AgentGroupStats  `json:"agents"`
}

// AgentMetricsReport mirrors store.AgentMetricsReport.
type AgentMetricsReport struct {
	Window MetricsWindow     `json:"window"`
	Totals AgentTotals       `json:"totals"`
	Groups []AgentGroupStats `json:"groups"`
}

// RequestReviewSources mirrors domain.RequestReviewSources.
type RequestReviewSources struct {
	Expected int      `json:"expected"`
	Reported int      `json:"reported"`
	Degraded []string `json:"degraded"`
}

// RequestReviewFinding mirrors domain.RequestReviewFinding.
type RequestReviewFinding struct {
	ID         string   `json:"id"`
	File       string   `json:"file"`
	Line       int      `json:"line"`
	EndLine    int      `json:"end_line"`
	Severity   string   `json:"severity"`
	Confidence int      `json:"confidence"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Fix        string   `json:"fix"`
	Verdict    string   `json:"verdict"`
	Reason     string   `json:"reason"`
	Sources    []string `json:"sources"`
	Lenses     []string `json:"lenses"`
}

// RequestReviewAppliedLimits mirrors domain.RequestReviewAppliedLimits.
type RequestReviewAppliedLimits struct {
	TimeoutSeconds     int    `json:"timeout_seconds,omitempty"`
	IdleTimeoutSeconds int    `json:"idle_timeout_seconds,omitempty"`
	IdleTimeoutSource  string `json:"idle_timeout_source,omitempty"`
	HardTimeoutSeconds int    `json:"hard_timeout_seconds,omitempty"`
	HardTimeoutSource  string `json:"hard_timeout_source,omitempty"`
	MaxRounds          int    `json:"max_rounds,omitempty"`
}

// RequestReviewDiagnostic mirrors domain.RequestReviewDiagnostic.
type RequestReviewDiagnostic struct {
	Category      string                      `json:"category"`
	Stage         string                      `json:"stage"`
	ReasonCode    string                      `json:"reason_code"`
	AppliedLimits *RequestReviewAppliedLimits `json:"applied_limits,omitempty"`
	NextStep      string                      `json:"next_step"`
}

// RequestReview mirrors domain.RequestReview.
type RequestReview struct {
	ID                string                   `json:"id"`
	RequestID         string                   `json:"request_id"`
	Round             int                      `json:"round"`
	Cycle             int                      `json:"cycle"`
	RevmuxTask        string                   `json:"revmux_task"`
	RevmuxRun         string                   `json:"revmux_run"`
	Profile           string                   `json:"profile"`
	State             string                   `json:"state"`
	BaseRevision      string                   `json:"base_revision"`
	HeadRevision      string                   `json:"head_revision"`
	Cards             json.RawMessage          `json:"cards"`
	Verification      string                   `json:"verification"`
	RequestedBy       string                   `json:"requested_by"`
	RetryOf           string                   `json:"retry_of,omitempty"`
	ExitCode          *int                     `json:"exit_code,omitempty"`
	GatePassed        bool                     `json:"gate_passed"`
	GatingCount       int                      `json:"gating_count"`
	Sources           *RequestReviewSources    `json:"sources,omitempty"`
	Findings          []RequestReviewFinding   `json:"findings"`
	OpenQuestions     json.RawMessage          `json:"open_questions,omitempty"`
	FindingsTruncated bool                     `json:"findings_truncated,omitempty"`
	Diagnostic        *RequestReviewDiagnostic `json:"diagnostic,omitempty"`
	StopReason        string                   `json:"stop_reason,omitempty"`
	CreatedAt         string                   `json:"created_at"`
	StartedAt         string                   `json:"started_at,omitempty"`
	FinishedAt        string                   `json:"finished_at,omitempty"`
}

// CardTransition mirrors domain.CardTransition.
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

// RequestPage mirrors store.RequestPage for paginated CLI outputs.
type RequestPage struct {
	Items     []json.RawMessage `json:"items"`
	NextAfter int64             `json:"next_after"`
}

// SummaryRoleInput holds compact per-role aggregate values when full
// `artelctl stats` JSON is unavailable (e.g. a saved pilot summary table).
type SummaryRoleInput struct {
	ACPTurns         int    `json:"acp_turns"`
	TotalTokens      *int64 `json:"total_tokens"`
	CachedReadTokens *int64 `json:"cached_read_tokens"`
}

// SummaryRequestInput represents one compact request aggregate row.
type SummaryRequestInput struct {
	Label        string           `json:"label"`
	Outcome      string           `json:"outcome"`
	RevmuxRounds int              `json:"revmux_rounds"`
	CardReturns  int              `json:"card_returns"`
	Coordinator  SummaryRoleInput `json:"coordinator"`
	Developer    SummaryRoleInput `json:"developer"`
	Note         string           `json:"note,omitempty"`
}

// BundleRequestEntry links a human-readable label to saved Artel JSON files.
type BundleRequestEntry struct {
	Label           string               `json:"label"`
	Outcome         string               `json:"outcome,omitempty"`
	StatsRequest    string               `json:"stats_request,omitempty"`
	StatsWindows    []string             `json:"stats_windows,omitempty"`
	StatsTasks      []string             `json:"stats_tasks,omitempty"`
	StatsAgents     string               `json:"stats_agents,omitempty"`
	Reviews         []string             `json:"reviews,omitempty"`
	Transitions     []string             `json:"transitions,omitempty"`
	SummaryFallback *SummaryRequestInput `json:"summary,omitempty"`
}

// Bundle is the JSON manifest schema (`artel_efficiency_bundle_v1`) for
// combining saved Artel CLI reports and/or compact summary rows offline.
type Bundle struct {
	Schema        string                `json:"schema"`
	Title         string                `json:"title,omitempty"`
	Notes         []string              `json:"notes,omitempty"`
	StatsProjects []string              `json:"stats_projects,omitempty"`
	StatsAgents   []string              `json:"stats_agents,omitempty"`
	Requests      []BundleRequestEntry  `json:"requests,omitempty"`
	SummaryRows   []SummaryRequestInput `json:"summary_rows,omitempty"`
}

// LoadedArtifact records one loaded input source alongside its parsed kind.
type LoadedArtifact struct {
	Source          string
	Kind            string
	Label           string
	BundleEntryKey  string
	BundleEntryKeys []string
	EmptyReviewKeys []string
	// OutcomeHint optionally carries a human-readable outcome label from a bundle.
	OutcomeHint      string
	conflictingHints bool

	Project     *ProjectMetricsReport
	Request     *RequestMetricsReport
	Card        *CardMetricsReport
	Agents      *AgentMetricsReport
	Reviews     []RequestReview
	Transitions []CardTransition
	Summary     *SummaryRequestInput
	NextAfter   int64
}

// Dataset collects all artifacts loaded for a single offline analysis run.
type Dataset struct {
	Title      string
	Notes      []string
	DedupNotes []string
	Artifacts  []LoadedArtifact
}

// AnalysisReport is the unified structured output produced by Analyze for both
// complete and incomplete telemetry inputs.
type AnalysisReport struct {
	Notes            []string            `json:"notes,omitempty"`
	Title            string              `json:"title"`
	OfflineBoundary  string              `json:"offline_boundary"`
	Scope            ScopeSummary        `json:"scope"`
	Warnings         []Warning           `json:"warnings"`
	Totals           AggregateTotals     `json:"totals"`
	Requests         []RequestAnalysis   `json:"requests"`
	Projects         []ProjectScopeView  `json:"projects"`
	AgentSlices      []AgentSliceView    `json:"agent_slices"`
	Roles            []RoleBreakdown     `json:"roles"`
	Models           []ModelBreakdown    `json:"models"`
	ModelsConfounded bool                `json:"models_confounded"`
	ModelsNote       string              `json:"models_note"`
	Stages           []StageSummary      `json:"stages"`
	ReviewSummary    AggregateReviewView `json:"review_summary"`
	CohortCompare    *CohortComparison   `json:"cohort_comparison"`
	Completeness     CompletenessReport  `json:"completeness"`
	Observations     []string            `json:"observations"`
	Hypotheses       []string            `json:"hypotheses"`
	Recommendations  []Recommendation    `json:"recommendations"`
}

// ScopeSummary describes what scopes and windows were analyzed and how overlaps
// were handled.
type ScopeSummary struct {
	InputCount           int      `json:"input_count"`
	RequestCount         int      `json:"request_count"`
	ProjectReportCount   int      `json:"project_report_count"`
	CardReportCount      int      `json:"card_report_count"`
	AgentReportCount     int      `json:"agent_report_count"`
	ReviewRoundCount     int      `json:"review_round_count"`
	TransitionCount      int      `json:"transition_count"`
	SummaryRowCount      int      `json:"summary_row_count"`
	UsageSourceScope     string   `json:"usage_source_scope"`
	MixedWindows         bool     `json:"mixed_windows"`
	ScopesNotDoubleCount []string `json:"scopes_not_double_counted"`
}

// Warning highlights scope overlaps, truncated pagination, overflow, or mixed windows.
type Warning struct {
	Code    string `json:"code"`
	Scope   string `json:"scope"`
	Message string `json:"message"`
}

// DerivedTokens separates non-cached-read difference and cached-read share while
// strictly refusing to synthesize overlapping counters or claim unverified coverage.
type DerivedTokens struct {
	CachedReadShareOfTotal  *float64 `json:"cached_read_share_of_total"`
	CachedReadCoverageKnown bool     `json:"cached_read_coverage_known"`
	NonCachedReadRemainder  *int64   `json:"non_cached_read_remainder"`
	AvgTotalTokensPerTurn   *float64 `json:"avg_total_tokens_per_turn"`
	RemainderNote           string   `json:"remainder_note"`
}

// AggregateTotals summarizes non-overlapping request-level totals across the dataset.
type AggregateTotals struct {
	Requests                int                 `json:"requests"`
	ClosedRequests          int                 `json:"closed_requests"`
	BlockedRequests         int                 `json:"blocked_requests"`
	OtherRequests           int                 `json:"other_requests"`
	RevmuxRounds            *int                `json:"revmux_rounds"`
	RevmuxRoundsKnown       int                 `json:"revmux_rounds_known_requests"`
	RevmuxRoundsComplete    bool                `json:"revmux_rounds_complete"`
	CardReturns             *int                `json:"card_returns"`
	CardReturnsKnown        int                 `json:"card_returns_known_requests"`
	CardReturnsComplete     bool                `json:"card_returns_complete"`
	CardReturnsIncomplete   int                 `json:"card_returns_incomplete_requests,omitempty"`
	UsageKnown              bool                `json:"usage_known"`
	UsageKnownRequests      int                 `json:"usage_known_requests"`
	UsageComplete           bool                `json:"usage_complete"`
	CoordinatorScopeMissing int                 `json:"coordinator_scope_missing_requests,omitempty"`
	ACPTurns                *int                `json:"acp_turns"`
	Usage                   *UsageMetrics       `json:"usage"`
	Derived                 DerivedTokens       `json:"derived"`
	Effort                  *RoleEffortSummary  `json:"effort"`
	Waits                   *WaitMetric         `json:"waits"`
	Reliability             *ReliabilityMetrics `json:"reliability"`
	RevmuxTokensNote        string              `json:"revmux_tokens_note"`
	UnaggregatedReason      string              `json:"unaggregated_reason,omitempty"`
}

// PeriodSliceView describes one attribution window. Windows may overlap.
// Use the reconciled request totals instead of summing period_slices.
type PeriodSliceView struct {
	Window      MetricsWindow      `json:"window"`
	Usage       UsageMetrics       `json:"usage"`
	Derived     DerivedTokens      `json:"derived"`
	Effort      RoleEffortSummary  `json:"effort"`
	Quality     QualityMetrics     `json:"quality"`
	Reliability ReliabilityMetrics `json:"reliability"`
}

// CardAnalysis summarizes one card inside a request.
type CardAnalysis struct {
	CardID                 string                     `json:"card_id"`
	State                  string                     `json:"state"`
	LeadTimeMS             *int64                     `json:"lead_time_ms"`
	ReviewSubmissions      int                        `json:"review_submissions"`
	ReviewReturns          int                        `json:"review_returns"`
	ReworkReturns          int                        `json:"rework_returns"`
	FirstPassAccepted      *bool                      `json:"first_pass_accepted"`
	DeveloperEffort        EffortMetric               `json:"developer_effort"`
	Usage                  UsageMetrics               `json:"usage"`
	Derived                DerivedTokens              `json:"derived"`
	StageTime              map[string]StageTimeMetric `json:"stage_time"`
	QueueTimeInPeriod      StageTimeMetric            `json:"queue_time_in_period"`
	DependencyWaitInPeriod StageTimeMetric            `json:"dependency_wait_in_period"`
}

// ReviewRoundSummary describes one revmux round from saved review history.
type ReviewRoundSummary struct {
	ID                string         `json:"id"`
	Round             int            `json:"round"`
	Cycle             int            `json:"cycle"`
	Profile           string         `json:"profile"`
	State             string         `json:"state"`
	GatePassed        bool           `json:"gate_passed"`
	GatingCount       int            `json:"gating_count"`
	FindingsCount     int            `json:"findings_count"`
	FindingsTruncated bool           `json:"findings_truncated,omitempty"`
	SeverityCounts    map[string]int `json:"severity_counts"`
	DegradedSources   []string       `json:"degraded_sources"`
	RetryOf           string         `json:"retry_of,omitempty"`
	StopReason        string         `json:"stop_reason,omitempty"`
	QueueWaitMS       *int64         `json:"queue_wait_ms"`
	ExecDurationMS    *int64         `json:"exec_duration_ms"`
	TotalDurationMS   *int64         `json:"total_duration_ms"`
	CreatedAt         string         `json:"created_at"`
	StartedAt         string         `json:"started_at,omitempty"`
	FinishedAt        string         `json:"finished_at,omitempty"`
}

// ReviewCounts only covers rounds present in the detailed export.
type ReviewCounts struct {
	PassedRounds        int `json:"passed_rounds"`
	FailedRounds        int `json:"failed_rounds"`
	DegradedRounds      int `json:"degraded_rounds"`
	ErrorOrInterrupted  int `json:"error_or_interrupted_rounds"`
	RetryRounds         int `json:"retry_rounds"`
	TotalGatingFindings int `json:"total_gating_findings"`
}

// ReviewOutcomeTotals stays null unless all rounds are accounted for.
type ReviewOutcomeTotals struct {
	PassedRounds        *int `json:"passed_rounds"`
	FailedRounds        *int `json:"failed_rounds"`
	DegradedRounds      *int `json:"degraded_rounds"`
	ErrorOrInterrupted  *int `json:"error_or_interrupted_rounds"`
	RetryRounds         *int `json:"retry_rounds"`
	TotalGatingFindings *int `json:"total_gating_findings"`
}

func (c ReviewCounts) totals() ReviewOutcomeTotals {
	return ReviewOutcomeTotals{
		PassedRounds: &c.PassedRounds, FailedRounds: &c.FailedRounds, DegradedRounds: &c.DegradedRounds,
		ErrorOrInterrupted: &c.ErrorOrInterrupted, RetryRounds: &c.RetryRounds, TotalGatingFindings: &c.TotalGatingFindings,
	}
}

// Results of the first round of the final review (RequestReviewView.FirstRound).
const (
	// FirstRoundPassed: round 1 passed.
	FirstRoundPassed = "passed"
	// FirstRoundNotPassed: round 1 failed with blocking findings.
	FirstRoundNotPassed = "not_passed"
	// FirstRoundNoVerdict: round 1 was degraded, errored or interrupted. Its
	// retry is not code rework, so it counts as neither pass nor failure.
	FirstRoundNoVerdict = "no_verdict"
	// FirstRoundRunning: round 1 is pending or running.
	FirstRoundRunning = "running"
	// FirstRoundNone: the complete history has no rounds.
	FirstRoundNone = "none"
	// FirstRoundUnknown: the history is missing or round 1 is not in it.
	FirstRoundUnknown = "unknown"
)

// RequestReviewView aggregates revmux review rounds for one request.
type RequestReviewView struct {
	RoundsRecorded *int `json:"rounds_recorded"`
	// FirstRound is the observed result of round 1 (FirstRound* constants).
	FirstRound      string               `json:"first_round"`
	RoundsKnown     bool                 `json:"rounds_known"`
	RoundsComplete  bool                 `json:"rounds_complete"`
	DetailsComplete bool                 `json:"details_complete"`
	DetailedRounds  []ReviewRoundSummary `json:"detailed_rounds"`
	ReviewOutcomeTotals
	Observed             ReviewCounts `json:"observed_outcomes,omitzero"`
	KnownExecDurationCnt int          `json:"known_exec_duration_rounds"`
	TotalExecDurationMS  *int64       `json:"total_exec_duration_ms"`
	KnownWallDurationCnt int          `json:"known_wall_duration_rounds"`
	TotalWallDurationMS  *int64       `json:"total_wall_duration_ms"`
	PaginationIncomplete bool         `json:"pagination_incomplete"`
	MissingRoundNumbers  []int        `json:"missing_round_numbers"`
	MissingRoundCount    int          `json:"missing_round_count,omitempty"`
}

// ReworkCostAttribution reports what can and cannot be attributed to rework.
type ReworkCostAttribution struct {
	ReworkedCardCount      int           `json:"reworked_card_count"`
	FirstPassCardCount     int           `json:"first_pass_card_count"`
	UnclassifiedCardCount  int           `json:"unclassified_card_count,omitempty"`
	ReworkedCardsDevUsage  *UsageMetrics `json:"reworked_cards_dev_usage"`
	FirstPassCardsDevUsage *UsageMetrics `json:"first_pass_cards_dev_usage"`
	ReworkWindowSliceUsage *UsageMetrics `json:"rework_window_slice_usage"`
	MethodNote             string        `json:"method_note"`
}

// RequestAnalysis represents one unified analyzed request (whether from full
// `artelctl stats request` + `requests reviews` or compact summary input).
type RequestAnalysis struct {
	Key        string `json:"key"`
	RequestID  string `json:"request_id,omitempty"`
	ProjectID  string `json:"project_id,omitempty"`
	Label      string `json:"label"`
	SourceKind string `json:"source_kind"`
	Outcome    string `json:"outcome"`
	// SnapshotOutcome is the state read from the exported fields of the
	// selected snapshot alone. Outcome may come from an annotation of a
	// bundle manifest; SnapshotOutcome never does. Section 5 reads it.
	SnapshotOutcome       string                  `json:"snapshot_outcome"`
	Window                *MetricsWindow          `json:"window"`
	PeriodSlices          []PeriodSliceView       `json:"period_slices"`
	LeadTimeMS            *int64                  `json:"lead_time_ms"`
	OpenElapsedMS         *int64                  `json:"open_elapsed_ms"`
	UsageKnown            bool                    `json:"usage_known"`
	UsageComplete         bool                    `json:"usage_complete"`
	ACPTurns              *int                    `json:"acp_turns"`
	Usage                 *UsageMetrics           `json:"usage"`
	Derived               DerivedTokens           `json:"derived"`
	Coordinator           RoleSnapshot            `json:"coordinator"`
	Developer             RoleSnapshot            `json:"developer"`
	DevTokenShare         *float64                `json:"developer_total_tokens_share"`
	Effort                *RoleEffortSummary      `json:"effort"`
	Waits                 *WaitMetric             `json:"waits"`
	Quality               *QualityMetrics         `json:"quality"`
	Autonomy              *RequestAutonomyMetrics `json:"autonomy"`
	Reliability           *ReliabilityMetrics     `json:"reliability"`
	CardReturns           *int                    `json:"card_returns"`
	CardReturnsComplete   bool                    `json:"card_returns_complete"`
	Cards                 []CardAnalysis          `json:"cards"`
	Reviews               RequestReviewView       `json:"reviews"`
	ReworkAttribution     ReworkCostAttribution   `json:"rework_attribution"`
	TransitionCount       int                     `json:"transition_count"`
	ReturnTransitions     int                     `json:"return_transitions"`
	TransitionsIncomplete bool                    `json:"transitions_incomplete,omitempty"`
	// Models lists the agent groups that ran in this request.
	Models []RequestModelGroup `json:"models"`
	// ModelAttribution says whether a role ran several groups and whether the
	// groups account for every turn (ModelAttribution* constants).
	ModelAttribution string `json:"model_attribution"`
	// ModelsCoverTurns is true when the turn counts of Models add up to the
	// ACP turns of the request. A turn no group accounts for may have run
	// on a model the export does not show.
	ModelsCoverTurns bool `json:"models_cover_turns"`
	// StateKnown, OwnerHelpKnown and BlocksFailuresKnown say whether the saved
	// reports carried the fields that these request results are read from.
	// A false flag makes the result unknown for this request, never zero.
	StateKnown          bool   `json:"state_known"`
	OwnerHelpKnown      bool   `json:"owner_help_known"`
	BlocksFailuresKnown bool   `json:"blocks_failures_known"`
	Note                string `json:"note,omitempty"`
}

// RoleSnapshot holds per-role figures for one request.
type RoleSnapshot struct {
	UsageKnown bool          `json:"usage_known"`
	ACPTurns   *int          `json:"acp_turns"`
	Usage      *UsageMetrics `json:"usage"`
	Derived    DerivedTokens `json:"derived"`
	Effort     *EffortMetric `json:"effort"`
}

// ProjectScopeView keeps `artelctl stats project` separate from request sums.
type ProjectScopeView struct {
	ProjectID   string             `json:"project_id"`
	Archived    bool               `json:"archived"`
	Window      MetricsWindow      `json:"window"`
	Flow        ProjectFlow        `json:"flow"`
	Effort      RoleEffortSummary  `json:"effort"`
	Waits       ProjectWaits       `json:"waits"`
	Quality     QualityMetrics     `json:"quality"`
	Autonomy    AutonomyMetrics    `json:"autonomy"`
	Reliability ReliabilityMetrics `json:"reliability"`
	Usage       UsageMetrics       `json:"usage"`
	Derived     DerivedTokens      `json:"derived"`
	ScopeNote   string             `json:"scope_note"`
}

// AgentSliceView keeps standalone `artelctl stats agents` separate from request sums.
type AgentSliceView struct {
	Source    string            `json:"source"`
	Window    MetricsWindow     `json:"window"`
	Totals    AgentTotals       `json:"totals"`
	Derived   DerivedTokens     `json:"derived"`
	Groups    []AgentGroupStats `json:"groups"`
	ScopeNote string            `json:"scope_note"`
}

// RoleBreakdown aggregates contribution across coordinator vs developer roles.
type RoleBreakdown struct {
	ClaimsKnownRequests int                 `json:"claims_known_requests"`
	Role                string              `json:"role"`
	UsageKnown          bool                `json:"usage_known"`
	UsageKnownRequests  int                 `json:"usage_known_requests,omitempty"`
	UsageComplete       bool                `json:"usage_complete"`
	ACPTurns            *int                `json:"acp_turns"`
	TurnShare           *float64            `json:"turn_share"`
	TotalTokensShare    *float64            `json:"total_tokens_share"`
	Usage               *UsageMetrics       `json:"usage"`
	Derived             DerivedTokens       `json:"derived"`
	Effort              *EffortMetric       `json:"effort"`
	Reliability         *ReliabilityMetrics `json:"reliability"`
	Note                string              `json:"note,omitempty"`
}

// How the models of one request relate to its results (RequestAnalysis.ModelAttribution).
const (
	// ModelAttributionNoData: the request has no agent groups.
	ModelAttributionNoData = "no_model_data"
	// ModelAttributionSingle: every role that ran used one group, and the
	// groups account for every turn of the request.
	ModelAttributionSingle = "single_model_per_role"
	// ModelAttributionShared: at least one role ran several groups.
	ModelAttributionShared = "shared_role"
	// ModelAttributionIncomplete: the groups do not account for every turn
	// of the request, so a role that shows one group may have run others.
	ModelAttributionIncomplete = "incomplete_coverage"
)

// Which saved report ties a model group to requests (ModelRequestOutcomes.Linkage).
const (
	ModelLinkageRequest = "stats_request"
	ModelLinkageTask    = "stats_task"
	ModelLinkageMixed   = "mixed"
	// ModelLinkageScope: a project or agents slice without request identity.
	ModelLinkageScope = "scope"
)

// Whether request results can be read next to one model group alone
// (ModelRequestOutcomes.Attribution).
const (
	ModelOutcomesExclusive  = "exclusive"
	ModelOutcomesSharedRole = "shared_role"
	ModelOutcomesMixed      = "mixed"
	// ModelOutcomesIncomplete: no linked request proves the group alone, and
	// at least one has groups that do not account for every turn.
	ModelOutcomesIncomplete  = "incomplete"
	ModelOutcomesUnavailable = "unavailable"
)

// How total_tokens compares numerically with the separately reported token
// counters of one group (ModelBreakdown.TotalComposition). The values compare
// saved aggregates that are known for every turn. They observe numbers and
// prove nothing about how an adapter defines its counters.
const (
	TotalCompositionUnknown = "unknown"
	// TotalCompositionEqual: total equals the sum of the reported counters.
	TotalCompositionEqual = "equal_to_reported_sum"
	// TotalCompositionAbove: total exceeds the sum of the reported counters.
	TotalCompositionAbove = "above_reported_sum"
	// TotalCompositionBelow: the reported counters sum to more than total.
	TotalCompositionBelow = "below_reported_sum"
)

// ModelBreakdown aggregates contribution by (role, adapter, profile_key, model, level).
type ModelBreakdown struct {
	Role            string             `json:"role"`
	Adapter         string             `json:"adapter"`
	ProfileKey      string             `json:"profile_key"`
	ConfiguredModel string             `json:"configured_model"`
	ConfiguredLevel string             `json:"configured_level"`
	Usage           UsageMetrics       `json:"usage"`
	Derived         DerivedTokens      `json:"derived"`
	Effort          EffortMetric       `json:"effort"`
	Reliability     ReliabilityMetrics `json:"reliability"`
	// ReliabilityExported says whether every merged group carried the block
	// and failure counters of its own turns. Without it the zeros of
	// reliability are no measurement.
	ReliabilityExported bool `json:"reliability_exported"`
	// Requests links the spend above to the unique requests this group ran in
	// and sums their observed results.
	Requests ModelRequestOutcomes `json:"requests"`
	// TotalComposition compares total_tokens numerically with the separately
	// reported token counters (TotalComposition* constants). No token count is
	// derived from it and it is not a statement about the adapter.
	TotalComposition string `json:"total_composition"`
}

// RequestModelGroup is one (role, adapter, profile, model, level) group that
// ran in one request, with its own spend inside that request.
type RequestModelGroup struct {
	Role            string       `json:"role"`
	Adapter         string       `json:"adapter"`
	ProfileKey      string       `json:"profile_key"`
	ConfiguredModel string       `json:"configured_model"`
	ConfiguredLevel string       `json:"configured_level"`
	ACPTurns        int          `json:"acp_turns"`
	Usage           UsageMetrics `json:"usage"`
	// SharedRole is true when another group also ran in the same role of this
	// request: the request results then belong to neither group alone. False
	// alone proves nothing where ModelsCoverTurns of the request is false.
	SharedRole bool `json:"shared_role"`
}

// ModelRequestOutcomes links one model group to the unique requests it ran in
// and sums their observed results. A request result belongs to the whole
// request: it is counted for every group that ran in that request and is never
// divided between groups or roles. Each result keeps its own availability, and
// a result of a request that was not exported stays unknown rather than zero.
//
// The three request counts partition Count. SharedRoleRequests keep the joint
// participation that the saved groups show. A group seen alone in its role is
// exclusive only where the groups account for every turn of the request;
// otherwise its requests count under IncompleteCoverageRequests, because a
// model the export does not show may have run in the same role.
type ModelRequestOutcomes struct {
	// Known is false for a group of a project or agents slice that has no
	// request identity; Count and all results are then unavailable.
	Known                      bool   `json:"known"`
	Count                      int    `json:"count"`
	Linkage                    string `json:"linkage"`
	SharedRoleRequests         int    `json:"shared_role_requests"`
	ExclusiveRoleRequests      int    `json:"exclusive_role_requests"`
	IncompleteCoverageRequests int    `json:"incomplete_coverage_requests"`
	Attribution                string `json:"attribution"`
	// StateKnownRequests counts linked requests whose Artel state was exported.
	StateKnownRequests int                   `json:"state_known_requests"`
	ClosedRequests     int                   `json:"closed_requests"`
	BlockedRequests    int                   `json:"blocked_requests"`
	OtherRequests      int                   `json:"other_requests"`
	FirstRound         FirstRoundCounts      `json:"final_review_first_round"`
	Rounds             OutcomeTotal          `json:"revmux_rounds"`
	Returns            OutcomeTotal          `json:"card_returns"`
	OwnerHelp          OwnerHelpOutcome      `json:"owner_help"`
	BlocksFailures     BlocksFailuresOutcome `json:"blocks_failures"`
}

// FirstRoundCounts classifies the linked requests by the result of round 1 of
// their final review (FirstRound* constants).
type FirstRoundCounts struct {
	Passed    int `json:"passed"`
	NotPassed int `json:"not_passed"`
	NoVerdict int `json:"no_verdict"`
	Running   int `json:"running"`
	None      int `json:"none"`
	Unknown   int `json:"unknown"`
}

// OutcomeTotal sums one request-level counter over the linked requests where
// it is known. Total is null when it is known for none of them.
type OutcomeTotal struct {
	KnownRequests int  `json:"known_requests"`
	Total         *int `json:"total"`
	// Complete is true only when every linked request reported the counter
	// with a complete history.
	Complete bool `json:"complete"`
}

// OwnerHelpOutcome counts recorded owner involvement in the linked requests:
// answered owner decisions and owner-authored channel messages. No recorded
// help does not prove that no human took part.
type OwnerHelpOutcome struct {
	KnownRequests       int `json:"known_requests"`
	HelpedRequests      int `json:"helped_requests"`
	DecisionsAnswered   int `json:"owner_decisions_answered"`
	OwnerMessages       int `json:"owner_messages"`
	ConfirmedRecoveries int `json:"confirmed_operational_recoveries"`
}

// BlocksFailuresOutcome counts, over the linked requests, the requests and
// turns of any role with a recorded block (a blocked turn or a blocked request
// at the snapshot) or failure (stalled, failed start, timeout, interruption).
// They belong to the request and are not assigned to this group.
type BlocksFailuresOutcome struct {
	KnownRequests      int `json:"known_requests"`
	BlockedRequests    int `json:"blocked_requests"`
	FailedRequests     int `json:"failed_requests"`
	BlockedTurns       int `json:"blocked_turns"`
	FailedTurns        int `json:"failed_turns"`
	IncompleteRequests int `json:"incomplete_requests"`
}

// StageSummary aggregates card stage time across analyzed requests.
type StageSummary struct {
	Stage        string `json:"stage"`
	TotalMS      *int64 `json:"total_ms"`
	KnownCards   int    `json:"known_cards"`
	UnknownCards int    `json:"unknown_cards"`
	Note         string `json:"note,omitempty"`
}

// AggregateReviewView summarizes revmux rounds across all requests.
type AggregateReviewView struct {
	DetailsComplete        bool `json:"details_complete"`
	DetailedRoundCount     int  `json:"detailed_round_count"`
	TotalRounds            *int `json:"total_rounds"`
	RequestsWithRoundCount int  `json:"requests_with_round_count"`
	RequestsWithDetail     int  `json:"requests_with_detail"`
	RoundsComplete         bool `json:"rounds_complete"`
	IncompleteRequests     int  `json:"incomplete_requests"`
	ReviewOutcomeTotals
	Observed             ReviewCounts `json:"observed_outcomes,omitzero"`
	KnownExecDurationCnt int          `json:"known_exec_duration_rounds"`
	TotalExecDurationMS  *int64       `json:"total_exec_duration_ms"`
	KnownWallDurationCnt int          `json:"known_wall_duration_rounds"`
	TotalWallDurationMS  *int64       `json:"total_wall_duration_ms"`
	RevmuxTokensNote     string       `json:"revmux_tokens_note"`
}

// CohortStats describes a subgroup of requests (e.g., 1-round closed vs multi-round blocked).
type CohortStats struct {
	CoordUsageKnownRequests int          `json:"coordinator_usage_known_requests"`
	DevUsageKnownRequests   int          `json:"developer_usage_known_requests"`
	Name                    string       `json:"name"`
	Requests                int          `json:"requests"`
	RevmuxRounds            *int         `json:"revmux_rounds"`
	RevmuxRoundsKnown       int          `json:"revmux_rounds_known_requests"`
	RevmuxRoundsComplete    bool         `json:"revmux_rounds_complete"`
	CardReturns             *int         `json:"card_returns"`
	CardReturnsKnown        int          `json:"card_returns_known_requests"`
	CardReturnsComplete     bool         `json:"card_returns_complete"`
	ACPTurns                int          `json:"acp_turns"`
	TurnShare               *float64     `json:"turn_share"`
	TotalTokens             UsageCounter `json:"total_tokens"`
	TotalTokensShare        *float64     `json:"total_tokens_share"`
	AvgTokensPerReq         *float64     `json:"avg_total_tokens_per_request"`
	CoordAvgPerTurn         *float64     `json:"coordinator_avg_total_tokens_per_turn"`
	DevAvgPerTurn           *float64     `json:"developer_avg_total_tokens_per_turn"`
}

// CohortComparison compares closed low-round vs blocked/high-round requests.
type CohortComparison struct {
	SingleRoundClosed         CohortStats  `json:"single_round_closed"`
	MultiRoundBlocked         CohortStats  `json:"multi_round_blocked"`
	Other                     *CohortStats `json:"other,omitempty"`
	ExcludedIncompleteReviews int          `json:"excluded_incomplete_reviews"`
	ExcludedMissingUsage      int          `json:"excluded_missing_usage,omitempty"`
	Caveat                    string       `json:"caveat"`
}

// AttributionGap documents a missing/partial telemetry dimension and the concrete
// next verification step.
type AttributionGap struct {
	Area      string `json:"area"`
	Severity  string `json:"severity"`
	Gap       string `json:"gap"`
	Limit     string `json:"limit"`
	NextCheck string `json:"next_check"`
}

// CompletenessReport summarizes telemetry coverage across counters, currencies,
// review details, models, stages, and attribution gaps.
type CompletenessReport struct {
	UsageKnown              bool             `json:"usage_known"`
	UsageKnownRequests      int              `json:"usage_known_requests"`
	CoordinatorScopeMissing int              `json:"coordinator_scope_missing_requests,omitempty"`
	TotalRequests           int              `json:"total_requests"`
	TotalTurns              *int             `json:"total_turns"`
	ModelCallsCoverage      string           `json:"model_calls_coverage"`
	InputTokensCoverage     string           `json:"input_tokens_coverage"`
	OutputTokensCoverage    string           `json:"output_tokens_coverage"`
	CachedReadCoverage      string           `json:"cached_read_coverage"`
	CachedWriteCoverage     string           `json:"cached_write_coverage"`
	ThoughtTokensCoverage   string           `json:"thought_tokens_coverage"`
	TotalTokensCoverage     string           `json:"total_tokens_coverage"`
	CostCoverage            string           `json:"cost_coverage"`
	CurrenciesObserved      []string         `json:"currencies_observed"`
	HasEffortData           bool             `json:"has_effort_data"`
	HasWaitData             bool             `json:"has_wait_data"`
	HasStageTimeData        bool             `json:"has_stage_time_data"`
	HasModelBreakdown       bool             `json:"has_model_breakdown"`
	HasReviewRoundDetails   bool             `json:"has_review_round_details"`
	HasReworkWindowSlices   bool             `json:"has_rework_window_slices"`
	HasOverflow             bool             `json:"has_overflow"`
	Gaps                    []AttributionGap `json:"gaps"`
}

// ExperimentCriteria defines how to test an optimization safely without automatic changes.
type ExperimentCriteria struct {
	PrimaryMetrics   []string `json:"primary_metrics"`
	QualityGuardrail []string `json:"quality_guardrails"`
	NextCheck        string   `json:"next_check"`
	NoAutoChange     string   `json:"no_auto_change"`
}

// Recommendation pairs a concrete optimization proposal with its hypothesis and
// experiment criteria.
type Recommendation struct {
	Priority   int                `json:"priority"`
	Title      string             `json:"title"`
	Rationale  string             `json:"rationale"`
	Hypothesis string             `json:"hypothesis"`
	Action     string             `json:"action"`
	Criteria   ExperimentCriteria `json:"criteria"`
}
