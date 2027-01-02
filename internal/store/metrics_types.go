package store

import (
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// MetricsPeriod specifies an optional half-open reporting window [From, To) and
// a consistent observation point AsOf (defaults to current UTC time).
type MetricsPeriod struct {
	From *time.Time
	To   *time.Time
	AsOf time.Time
}

// MetricsWindow describes the UTC RFC3339Nano bounds used for a metric report.
type MetricsWindow struct {
	AsOf string  `json:"as_of"`
	From *string `json:"from"`
	To   *string `json:"to"`
}

// ProjectMetricsQuery selects a project and reporting period.
type ProjectMetricsQuery struct {
	ProjectID string
	Period    MetricsPeriod
}

// RequestMetricsQuery selects a work request and reporting period.
type RequestMetricsQuery struct {
	RequestID string
	Period    MetricsPeriod
}

// CardMetricsQuery selects a card (and optional owning request) and reporting period.
type CardMetricsQuery struct {
	RequestID string
	CardID    string
	Period    MetricsPeriod
}

// AgentMetricsQuery filters grouped agent metrics across optional scope and attributes.
type AgentMetricsQuery struct {
	ProjectID  string
	RequestID  string
	CardID     string
	Role       string
	Adapter    string
	ProfileKey string
	Model      string
	Period     MetricsPeriod
}

// LiveBlocker identifies structured blocker state without free-text channel or stderr payloads.
type LiveBlocker struct {
	Kind            string  `json:"kind"`
	BlockSource     string  `json:"block_source,omitempty"`
	EventID         string  `json:"event_id,omitempty"`
	ReviewID        string  `json:"review_id,omitempty"`
	Outcome         *string `json:"outcome"`
	FailureKind     *string `json:"failure_kind"`
	StopReason      *string `json:"stop_reason"`
	TurnPhase       *string `json:"turn_phase"`
	Adapter         *string `json:"adapter"`
	ProfileKey      *string `json:"profile_key"`
	ConfiguredModel *string `json:"configured_model"`
}

// LiveRunningItem describes an active setup or running ACP assignment at as_of.
type LiveRunningItem struct {
	ProjectID            string  `json:"project_id"`
	RequestID            string  `json:"request_id"`
	CardID               *string `json:"card_id"`
	Participant          string  `json:"participant"`
	Role                 string  `json:"role"`
	RequestState         string  `json:"request_state"`
	CardStage            *string `json:"card_stage"`
	TurnPhase            string  `json:"turn_phase"`
	ClaimID              string  `json:"claim_id"`
	Adapter              *string `json:"adapter"`
	AdapterVersion       *string `json:"adapter_version"`
	ProfileKey           *string `json:"profile_key"`
	ConfiguredModel      *string `json:"configured_model"`
	ConfiguredLevelID    *string `json:"configured_level_id"`
	ConfiguredLevelValue *string `json:"configured_level_value"`
	ClaimedAt            *string `json:"claimed_at"`
	PromptStartedAt      *string `json:"prompt_started_at"`
	ElapsedMS            *int64  `json:"elapsed_ms"`
	SetupElapsedMS       *int64  `json:"setup_elapsed_ms"`
	PromptElapsedMS      *int64  `json:"prompt_elapsed_ms"`
}

// LiveQueuedItem describes an idle assignment eligible for the ACP slot at as_of,
// including assignments waiting in bounded pre-prompt setup retry backoff.
type LiveQueuedItem struct {
	ProjectID       string  `json:"project_id"`
	RequestID       string  `json:"request_id"`
	CardID          *string `json:"card_id"`
	Participant     string  `json:"participant"`
	Role            string  `json:"role"`
	RequestState    string  `json:"request_state"`
	CardStage       *string `json:"card_stage"`
	QueueReason     string  `json:"queue_reason"`
	QueuedSince     *string `json:"queued_since"`
	ElapsedMS       *int64  `json:"elapsed_ms"`
	RetryAfter      *string `json:"retry_after"`
	SetupRetryCount int     `json:"setup_retry_count"`
}

// LiveOwnerWaitItem describes an unanswered owner decision at as_of.
type LiveOwnerWaitItem struct {
	ProjectID   string `json:"project_id"`
	RequestID   string `json:"request_id"`
	DecisionID  string `json:"decision_id"`
	Author      string `json:"author"`
	CreatedAt   string `json:"created_at"`
	ElapsedMS   int64  `json:"elapsed_ms"`
	BlockerKind string `json:"blocker_kind"`
}

// LiveBlockedItem describes a blocked ACP assignment awaiting owner intervention at as_of.
type LiveBlockedItem struct {
	ProjectID    string      `json:"project_id"`
	RequestID    string      `json:"request_id"`
	CardID       *string     `json:"card_id"`
	Participant  string      `json:"participant"`
	Role         string      `json:"role"`
	RequestState string      `json:"request_state"`
	CardStage    *string     `json:"card_stage"`
	BlockedSince *string     `json:"blocked_since"`
	ElapsedMS    *int64      `json:"elapsed_ms"`
	Blocker      LiveBlocker `json:"blocker"`
}

// LiveDependencyWaitItem describes an open card waiting on unfinished dependencies at as_of.
type LiveDependencyWaitItem struct {
	ProjectID              string   `json:"project_id"`
	RequestID              string   `json:"request_id"`
	CardID                 string   `json:"card_id"`
	Stage                  string   `json:"stage"`
	UnfinishedDependencies []string `json:"unfinished_dependencies"`
	CreatedAt              *string  `json:"created_at"`
	ElapsedMS              *int64   `json:"elapsed_ms"`
	BlockerKind            string   `json:"blocker_kind"`
}

// LiveCounts summarizes current operational counts at as_of.
type LiveCounts struct {
	RunningAssignments       int            `json:"running_assignments"`
	QueuedAssignments        int            `json:"queued_assignments"`
	BlockedAssignments       int            `json:"blocked_assignments"`
	BlockedRequests          int            `json:"blocked_requests"`
	WaitingForOwnerDecisions int            `json:"waiting_for_owner_decisions"`
	WaitingForOwnerRequests  int            `json:"waiting_for_owner_requests"`
	DependencyWaitingCards   int            `json:"dependency_waiting_cards"`
	OpenRequests             RequestBacklog `json:"open_requests"`
	OpenCards                CardBacklog    `json:"open_cards"`
}

// LiveMetrics captures live operational visibility as of Window.AsOf.
type LiveMetrics struct {
	Counts            LiveCounts               `json:"counts"`
	Running           []LiveRunningItem        `json:"running"`
	Queued            []LiveQueuedItem         `json:"queued"`
	WaitingForOwner   []LiveOwnerWaitItem      `json:"waiting_for_owner"`
	Blocked           []LiveBlockedItem        `json:"blocked"`
	DependencyWaiting []LiveDependencyWaitItem `json:"dependency_waiting"`
}

// DurationSummary aggregates durations in milliseconds while preserving unknown counts.
type DurationSummary struct {
	TotalCount   int      `json:"total_count"`
	KnownCount   int      `json:"known_count"`
	UnknownCount int      `json:"unknown_count"`
	TotalMS      *int64   `json:"total_ms"`
	AvgMS        *float64 `json:"avg_ms"`
	MinMS        *int64   `json:"min_ms"`
	MaxMS        *int64   `json:"max_ms"`
}

// StageTimeMetric reports total clipped time in a stage alongside missing-timestamp coverage.
type StageTimeMetric struct {
	TotalMS      *int64 `json:"total_ms"`
	KnownCards   int    `json:"known_cards"`
	UnknownCards int    `json:"unknown_cards"`
}

// RequestBacklog counts open requests by lifecycle state.
type RequestBacklog struct {
	Total        int `json:"total"`
	Todo         int `json:"todo"`
	InProgress   int `json:"in_progress"`
	UnknownState int `json:"unknown_state"`
}

// CardBacklog counts open cards by Kanban stage with unknown-timestamp coverage.
type CardBacklog struct {
	Total                 int            `json:"total"`
	ByStage               map[string]int `json:"by_stage"`
	UnknownCreatedAtCards int            `json:"unknown_created_at_cards"`
	UnknownExistenceCards int            `json:"unknown_existence_cards"`
}

// ProjectFlow summarizes incoming/completed throughput, backlog, lead/queue/stage durations.
type ProjectFlow struct {
	RequestsIncoming            int                        `json:"requests_incoming"`
	RequestsCompleted           int                        `json:"requests_completed"`
	RequestsBacklog             RequestBacklog             `json:"requests_backlog"`
	CardsIncoming               int                        `json:"cards_incoming"`
	CardsIncomingUnknownCreated int                        `json:"cards_incoming_unknown_created"`
	CardsCompleted              int                        `json:"cards_completed"`
	CardsCompletedUnknownTime   int                        `json:"cards_completed_unknown_time"`
	CardsBacklog                CardBacklog                `json:"cards_backlog"`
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

// RequestFlow summarizes timing and card flow for a single work request.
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
	CardsBacklog                CardBacklog                `json:"cards_backlog"`
	CompletedCardLeadTime       DurationSummary            `json:"completed_card_lead_time"`
	OpenCardElapsed             DurationSummary            `json:"open_card_elapsed"`
	CardQueueTimeInPeriod       DurationSummary            `json:"card_queue_time_in_period"`
	CardDependencyWaitInPeriod  DurationSummary            `json:"card_dependency_wait_in_period"`
	CardStageTime               map[string]StageTimeMetric `json:"card_stage_time"`
}

// CardFlow summarizes lifecycle timing and stage durations for a single card.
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

// EffortMetric aggregates active ACP turn durations clipped to the reporting window.
type EffortMetric struct {
	ClaimedTurns         int    `json:"claimed_turns"`
	OverlappingTurns     int    `json:"overlapping_turns"`
	OpenTurns            int    `json:"open_turns"`
	KnownDurationTurns   int    `json:"known_duration_turns"`
	UnknownDurationTurns int    `json:"unknown_duration_turns"`
	TotalMS              *int64 `json:"total_ms"`
	SetupKnownTurns      int    `json:"setup_known_turns"`
	SetupUnknownTurns    int    `json:"setup_unknown_turns"`
	SetupMS              *int64 `json:"setup_ms"`
	PromptKnownTurns     int    `json:"prompt_known_turns"`
	PromptUnknownTurns   int    `json:"prompt_unknown_turns"`
	PromptMS             *int64 `json:"prompt_ms"`
	WallClockActiveMS    *int64 `json:"wall_clock_active_ms"`
}

// RoleEffortSummary separates total, request-scoped coordinator, and card-scoped developer effort.
type RoleEffortSummary struct {
	Total       EffortMetric `json:"total"`
	Coordinator EffortMetric `json:"coordinator"`
	Developer   EffortMetric `json:"developer"`
}

// WaitMetric reports de-overlapped owner-decision wait and blocked durations.
// BlockedMS measures ACP turn blocks (preserving CombinedHumanWaitMS = union(decisions, acp_blocks)
// and OverlapMS), while EventBlockedMS measures non-ACP work_blocked events (review / acceptance_check)
// and TotalBlockedMS is the deduplicated union of both.
type WaitMetric struct {
	OwnerDecisionWaitMS   int64 `json:"owner_decision_wait_ms"`
	BlockedMS             int64 `json:"blocked_ms"`
	EventBlockedMS        int64 `json:"event_blocked_ms"`
	TotalBlockedMS        int64 `json:"total_blocked_ms"`
	CombinedHumanWaitMS   int64 `json:"combined_human_wait_ms"`
	OverlapMS             int64 `json:"overlap_ms"`
	UnknownBlockIntervals int   `json:"unknown_block_intervals"`
}

// ProjectWaits presents both per-request summed waits and deduplicated project wall-clock waits.
type ProjectWaits struct {
	PerRequestTotals WaitMetric `json:"per_request_totals"`
	WallClock        WaitMetric `json:"wall_clock"`
}

// DecisionDeliveryMetrics reports per-decision delivery confirmation and
// post-confirmation response times separately from waits.owner_decision_wait_ms.
type DecisionDeliveryMetrics struct {
	TotalDecisions             int             `json:"total_decisions"`
	ConfirmedDecisions         int             `json:"confirmed_decisions"`
	UnconfirmedDecisions       int             `json:"unconfirmed_decisions"`
	QueuedUnconfirmed          int             `json:"queued_unconfirmed"`
	Pending                    int             `json:"pending"`
	Delivering                 int             `json:"delivering"`
	UnknownOutcome             int             `json:"unknown_outcome"`
	AnsweredBeforeConfirmation int             `json:"answered_before_confirmation"`
	Unbound                    int             `json:"unbound"`
	DismissedOrSuperseded      int             `json:"dismissed_or_superseded"`
	TimeToConfirmation         DurationSummary `json:"time_to_confirmation"`
	ConfirmationToAnswer       DurationSummary `json:"confirmation_to_answer"`
}

// QualityMetrics captures observable review submissions, returns, and first-pass acceptance.
type QualityMetrics struct {
	ReviewSubmissions            int      `json:"review_submissions"`
	ReviewReturns                int      `json:"review_returns"`
	ReworkReturns                int      `json:"rework_returns"`
	CompletedCards               int      `json:"completed_cards"`
	ReviewedCompletedCards       int      `json:"reviewed_completed_cards"`
	UnreviewedCompletedCards     int      `json:"unreviewed_completed_cards"`
	FirstPassAcceptedCards       int      `json:"first_pass_accepted_cards"`
	FirstPassAcceptanceRate      *float64 `json:"first_pass_acceptance_rate"`
	CompletedReviewIterations    int      `json:"completed_review_iterations"`
	AvgIterationsPerReviewedCard *float64 `json:"avg_iterations_per_reviewed_card"`
}

// CardQualityMetrics summarizes review outcomes for a single card.
type CardQualityMetrics struct {
	ReviewSubmissions         int   `json:"review_submissions"`
	ReviewReturns             int   `json:"review_returns"`
	ReworkReturns             int   `json:"rework_returns"`
	LifetimeReviewSubmissions int   `json:"lifetime_review_submissions"`
	LifetimeReworkReturns     int   `json:"lifetime_rework_returns"`
	FirstPassAccepted         *bool `json:"first_pass_accepted"`
}

// AutonomyMetrics separates owner product decisions from owner channel contacts/recoveries.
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

// RequestAutonomyMetrics summarizes owner involvement and whole-history completion flags for one request.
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

// CardAutonomyMetrics reports owner channel contacts directed to a card alongside request decision context.
type CardAutonomyMetrics struct {
	OwnerMessagesToCard                  int `json:"owner_messages_to_card"`
	ConfirmedOperationalRecoveriesToCard int `json:"confirmed_operational_recoveries_to_card"`
	OtherOwnerContactToCard              int `json:"other_owner_contact_to_card"`
	RequestOwnerDecisionsAskedContext    int `json:"request_owner_decisions_asked_context"`
	RequestOwnerDecisionsAnsweredContext int `json:"request_owner_decisions_answered_context"`
}

// ReliabilityMetrics reports observable turn outcomes, failures, and recoveries,
// distinguishing setup-only attempts from prompted work turns and breaking down
// recoveries by durable recovery mode.
type ReliabilityMetrics struct {
	TotalTurns                        int            `json:"total_turns"`
	SetupOnlyAttempts                 int            `json:"setup_only_attempts"`
	PromptedTurns                     int            `json:"prompted_turns"`
	OpenTurns                         int            `json:"open_turns"`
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

// UsageCounter aggregates a nullable integer usage field with explicit reporting coverage.
type UsageCounter struct {
	Total         *int64 `json:"total"`
	Overflow      bool   `json:"overflow"`
	ReportedTurns int    `json:"reported_turns"`
	MissingTurns  int    `json:"missing_turns"`
	TotalTurns    int    `json:"total_turns"`
}

// CurrencyCost aggregates finite reported costs for a single currency code.
type CurrencyCost struct {
	Currency      string   `json:"currency"`
	Total         *float64 `json:"total"`
	Overflow      bool     `json:"overflow"`
	ReportedTurns int      `json:"reported_turns"`
}

// UsageCostSummary aggregates reported turn costs separately by currency with coverage.
type UsageCostSummary struct {
	ByCurrency    []CurrencyCost `json:"by_currency"`
	ReportedTurns int            `json:"reported_turns"`
	MissingTurns  int            `json:"missing_turns"`
	TotalTurns    int            `json:"total_turns"`
}

// UsageMetrics separates ACP turns from adapter-reported model calls, tokens, and costs.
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

// AgentGroupKey identifies a grouped agent slice by role, adapter, profile, and model.
type AgentGroupKey struct {
	Role                 string  `json:"role"`
	Adapter              *string `json:"adapter"`
	ProfileKey           *string `json:"profile_key"`
	ConfiguredModel      *string `json:"configured_model"`
	ConfiguredLevelID    *string `json:"configured_level_id"`
	ConfiguredLevelValue *string `json:"configured_level_value"`
}

// AgentGroupStats combines effort, reliability, and usage for one agent group.
type AgentGroupStats struct {
	Key         AgentGroupKey      `json:"key"`
	Effort      EffortMetric       `json:"effort"`
	Reliability ReliabilityMetrics `json:"reliability"`
	Usage       UsageMetrics       `json:"usage"`
}

// AgentTotals holds overall totals across all matching agent groups.
type AgentTotals struct {
	Effort      EffortMetric       `json:"effort"`
	Reliability ReliabilityMetrics `json:"reliability"`
	Usage       UsageMetrics       `json:"usage"`
}

// RequestCardSummary reports card-level flow, quality, and developer effort within RequestMetricsReport.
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

// CandidateCommitMetrics reports unique daemon candidate commit intents in the window.
type CandidateCommitMetrics struct {
	Submitted int `json:"submitted"`
	Applied   int `json:"applied"`
	Aborted   int `json:"aborted"`
	Pending   int `json:"pending"`
}

// TechOpMetrics reports typed candidate_check / candidate_review activity in the window.
type TechOpMetrics struct {
	Total            int    `json:"total"`
	CandidateChecks  int    `json:"candidate_checks"`
	CandidateReviews int    `json:"candidate_reviews"`
	Passed           int    `json:"passed"`
	Failed           int    `json:"failed"`
	Unavailable      int    `json:"unavailable"`
	Interrupted      int    `json:"interrupted"`
	Superseded       int    `json:"superseded"`
	Active           int    `json:"active"`
	AvgDurationMS    *int64 `json:"avg_duration_ms"`
}

// ExecutorSwitchMetrics reports applied switch-executor receipts and active overrides.
type ExecutorSwitchMetrics struct {
	Applied         int `json:"applied"`
	ActiveOverrides int `json:"active_overrides"`
}

// InterventionBreakdownMetrics separates human vs initiator_agent vs unknown answers and unblocks.
type InterventionBreakdownMetrics struct {
	HumanAnswers          int   `json:"human_answers"`
	InitiatorAgentAnswers int   `json:"initiator_agent_answers"`
	UnknownAnswers        int   `json:"unknown_answers"`
	OwnerUnblocks         int   `json:"owner_unblocks"`
	HumanWaitMS           int64 `json:"human_wait_ms"`
	InitiatorAgentWaitMS  int64 `json:"initiator_agent_wait_ms"`
	UnknownWaitMS         int64 `json:"unknown_wait_ms"`
}

// WorkflowOperationsMetrics summarizes v43/v44 closed-loop operations and intervention breakdown.
type WorkflowOperationsMetrics struct {
	CandidateCommits CandidateCommitMetrics       `json:"candidate_commits"`
	TechOps          TechOpMetrics                `json:"tech_ops"`
	ExecutorSwitches ExecutorSwitchMetrics        `json:"executor_switches"`
	Interventions    InterventionBreakdownMetrics `json:"interventions"`
}

// ProjectMetricsReport is the SQLite projection returned by ProjectMetrics.
type ProjectMetricsReport struct {
	ProjectID        string                    `json:"project_id"`
	Archived         bool                      `json:"archived"`
	Window           MetricsWindow             `json:"window"`
	Live             LiveMetrics               `json:"live"`
	Flow             ProjectFlow               `json:"flow"`
	Effort           RoleEffortSummary         `json:"effort"`
	Waits            ProjectWaits              `json:"waits"`
	DecisionDelivery DecisionDeliveryMetrics   `json:"decision_delivery"`
	Quality          QualityMetrics            `json:"quality"`
	Autonomy         AutonomyMetrics           `json:"autonomy"`
	Reliability      ReliabilityMetrics        `json:"reliability"`
	Usage            UsageMetrics              `json:"usage"`
	Operations       WorkflowOperationsMetrics `json:"operations"`
	Agents           []AgentGroupStats         `json:"agents"`
}

// RequestMetricsReport is the SQLite projection returned by RequestMetrics.
type RequestMetricsReport struct {
	ProjectID          string                     `json:"project_id"`
	RequestID          string                     `json:"request_id"`
	Window             MetricsWindow              `json:"window"`
	Live               LiveMetrics                `json:"live"`
	Flow               RequestFlow                `json:"flow"`
	Effort             RoleEffortSummary          `json:"effort"`
	Waits              WaitMetric                 `json:"waits"`
	DecisionDelivery   DecisionDeliveryMetrics    `json:"decision_delivery"`
	Quality            QualityMetrics             `json:"quality"`
	Autonomy           RequestAutonomyMetrics     `json:"autonomy"`
	ExternalCompletion *domain.ExternalCompletion `json:"external_completion"`
	Reliability        ReliabilityMetrics         `json:"reliability"`
	Usage              UsageMetrics               `json:"usage"`
	Operations         WorkflowOperationsMetrics  `json:"operations"`
	Cards              []RequestCardSummary       `json:"cards"`
	Agents             []AgentGroupStats          `json:"agents"`
}

// CardMetricsReport is the SQLite projection returned by CardMetrics.
type CardMetricsReport struct {
	ProjectID                      string              `json:"project_id"`
	RequestID                      string              `json:"request_id"`
	CardID                         string              `json:"card_id"`
	Window                         MetricsWindow       `json:"window"`
	Live                           LiveMetrics         `json:"live"`
	Flow                           CardFlow            `json:"flow"`
	DeveloperEffort                EffortMetric        `json:"developer_effort"`
	DeveloperBlockedMS             int64               `json:"developer_blocked_ms"`
	DeveloperUnknownBlockIntervals int                 `json:"developer_unknown_block_intervals"`
	RequestWaitsContext            WaitMetric          `json:"request_waits_context"`
	Quality                        CardQualityMetrics  `json:"quality"`
	Autonomy                       CardAutonomyMetrics `json:"autonomy"`
	Reliability                    ReliabilityMetrics  `json:"reliability"`
	Usage                          UsageMetrics        `json:"usage"`
	Agents                         []AgentGroupStats   `json:"agents"`
}

// AgentMetricsReport is the SQLite projection returned by AgentMetrics.
type AgentMetricsReport struct {
	Window MetricsWindow     `json:"window"`
	Totals AgentTotals       `json:"totals"`
	Groups []AgentGroupStats `json:"groups"`
}
