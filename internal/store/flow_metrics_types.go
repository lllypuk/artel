package store

import (
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	DefaultFlowWindowDays = 28
	MaxFlowWindowDays     = 366
	DefaultFlowPageLimit  = 100
	MaxFlowPageLimit      = 100

	FlowBucketDay  = "day"
	FlowBucketWeek = "week"

	FlowUnitStateIncoming         = "incoming"
	FlowUnitStateInProgress       = "in_progress"
	FlowUnitStateAwaitingDelivery = "awaiting_delivery"
	FlowUnitStateDelivered        = "delivered"
	FlowUnitStateCancelled        = "cancelled"

	FlowListDelivered        = "delivered"
	FlowListWIP              = "wip"
	FlowListIncoming         = "incoming"
	FlowListAwaitingDelivery = "awaiting_delivery"
	FlowListCancelled        = "cancelled"
	FlowListUnlinked         = "unlinked"
	FlowListAll              = "all"
)

type ProjectFlowMetricsQuery struct {
	ProjectID  string
	From       *time.Time
	To         *time.Time
	Bucket     string
	List       string
	UnitID     string
	SnapshotID string
	After      string
	Limit      int
	AsOf       time.Time
}

type FlowMetricsWindow struct {
	AsOf     string `json:"as_of"`
	From     string `json:"from"`
	To       string `json:"to"`
	Timezone string `json:"timezone"`
	Bucket   string `json:"bucket"`
}

type FlowLeadTimePoint struct {
	UnitID         string                    `json:"unit_id"`
	Boundary       domain.FlowBoundary       `json:"boundary"`
	DeliverySource domain.FlowDeliverySource `json:"delivery_source"`
	DeliveredAt    string                    `json:"delivered_at"`
	LeadTimeMS     int64                     `json:"lead_time_ms"`
	WaitToStartMS  int64                     `json:"wait_to_start_ms"`
	ExternalAssist bool                      `json:"external_assisted"`
	LateRecorded   bool                      `json:"late_recorded"`
	AttemptsCount  int                       `json:"attempts_count"`
	CurrentReqID   string                    `json:"current_request_id"`
}

type FlowLeadTimeDistribution struct {
	Count    int                 `json:"count"`
	MedianMS *float64            `json:"median_ms"`
	MinMS    *int64              `json:"min_ms"`
	MaxMS    *int64              `json:"max_ms"`
	Points   []FlowLeadTimePoint `json:"points"`
}

type FlowLeadTimeByBoundary struct {
	All             FlowLeadTimeDistribution `json:"all"`
	LocalAcceptance FlowLeadTimeDistribution `json:"local_acceptance"`
	TargetBranch    FlowLeadTimeDistribution `json:"target_branch"`
}

type FlowCFDCounts struct {
	Incoming         int `json:"incoming"`
	InProgress       int `json:"in_progress"`
	AwaitingDelivery int `json:"awaiting_delivery"`
	Delivered        int `json:"delivered"`
	Cancelled        int `json:"cancelled"`
	Total            int `json:"total"`
}

type FlowBucketThroughput struct {
	Total            int `json:"total"`
	LocalAcceptance  int `json:"local_acceptance"`
	TargetBranch     int `json:"target_branch"`
	ExternalAssisted int `json:"external_assisted"`
}

type FlowSeriesBucket struct {
	Label      string               `json:"label"`
	Start      string               `json:"start"`
	End        string               `json:"end"`
	Partial    bool                 `json:"partial"`
	Throughput FlowBucketThroughput `json:"throughput"`
	CFD        FlowCFDCounts        `json:"cfd"`
}

type FlowWaitsBreakdown struct {
	DecisionWaitMS             int64 `json:"decision_wait_ms"`
	BlockWaitMS                int64 `json:"block_wait_ms"`
	ReviewQueueWaitMS          int64 `json:"review_queue_wait_ms"`
	ReviewRunWaitMS            int64 `json:"review_run_wait_ms"`
	AcceptanceChecksWaitMS     int64 `json:"acceptance_checks_wait_ms"`
	ExternalChecksWaitMS       int64 `json:"external_checks_wait_ms"`
	CheckWaitMS                int64 `json:"check_wait_ms"`
	DeliveryWaitMS             int64 `json:"delivery_wait_ms"`
	ActiveACPMS                int64 `json:"active_acp_ms"`
	DecisionAndCheckCombinedMS int64 `json:"decision_and_check_combined_ms"`
	DecisionAndCheckOverlapMS  int64 `json:"decision_and_check_overlap_ms"`
	AllWaitsCombinedMS         int64 `json:"all_waits_combined_ms"`
	AllWaitsOverlapMS          int64 `json:"all_waits_overlap_ms"`
	ChecksDuringActiveACPMS    int64 `json:"checks_during_active_acp_ms"`
	ChecksOutsideActiveACPMS   int64 `json:"checks_outside_active_acp_ms"`
	HumanResponderWaitMS       int64 `json:"human_responder_wait_ms"`
	InitiatorResponderWaitMS   int64 `json:"initiator_responder_wait_ms"`
	UnknownResponderWaitMS     int64 `json:"unknown_responder_wait_ms"`
	UnknownIntervals           int   `json:"unknown_intervals"`
}

type FlowAutonomySummary struct {
	LinkedRequestsCreated            int      `json:"linked_requests_created"`
	AutonomousAccepted               int      `json:"autonomous_accepted"`
	AutonomousRate                   *float64 `json:"autonomous_rate"`
	AcceptedWithIntervention         int      `json:"accepted_with_intervention"`
	ClosedExternal                   int      `json:"closed_external"`
	NotCompleted                     int      `json:"not_completed"`
	RequestsWithHuman                int      `json:"requests_with_human"`
	RequestsWithInitiatorAgent       int      `json:"requests_with_initiator_agent"`
	RequestsWithUnknownResponder     int      `json:"requests_with_unknown_responder"`
	DeliveredUnitsInWindow           int      `json:"delivered_units_in_window"`
	ExternalAssistedDeliveredUnits   int      `json:"external_assisted_delivered_units"`
	ExternalAssistedRate             *float64 `json:"external_assisted_rate"`
	LateExternalDeclarationDelivered int      `json:"late_external_declaration_delivered"`
}

type FlowReviewTelemetryCoverage struct {
	TotalRounds       int    `json:"total_rounds"`
	CompleteRounds    int    `json:"complete_rounds"`
	PartialRounds     int    `json:"partial_rounds"`
	UnavailableRounds int    `json:"unavailable_rounds"`
	UnknownRounds     int    `json:"unknown_rounds"`
	KnownDurationMS   *int64 `json:"known_duration_ms"`
	KnownTokens       *int64 `json:"known_tokens"`
}

type FlowSummary struct {
	Throughput            FlowBucketThroughput        `json:"throughput"`
	LeadTime              FlowLeadTimeByBoundary      `json:"lead_time"`
	WIP                   int                         `json:"wip"`
	StateCounts           FlowCFDCounts               `json:"state_counts"`
	OpenWIPAgeMS          DurationSummary             `json:"open_wip_age_ms"`
	WaitToStartMS         DurationSummary             `json:"wait_to_start_ms"`
	Waits                 FlowWaitsBreakdown          `json:"waits"`
	Autonomy              FlowAutonomySummary         `json:"autonomy"`
	Usage                 UsageMetrics                `json:"usage"`
	ReviewTelemetry       FlowReviewTelemetryCoverage `json:"review_telemetry"`
	UnlinkedRequests      int                         `json:"unlinked_requests"`
	CancelledOpenRequests int                         `json:"cancelled_open_requests"`
	UnknownDateUnits      int                         `json:"unknown_date_units"`
}

// FlowReviewCandidate summarizes one review-paused, repeat-stopped, or
// review_candidate_ready target waiting for owner attention on a flow unit.
type FlowReviewCandidate struct {
	CardID        string `json:"card_id,omitempty"`
	ReviewID      string `json:"review_id,omitempty"`
	ResultVersion int64  `json:"result_version,omitempty"`
	Revision      string `json:"revision,omitempty"`
	PauseMode     string `json:"pause_mode,omitempty"`
	RepeatStopID  string `json:"repeat_stop_id,omitempty"`
	ReadyAt       string `json:"ready_at,omitempty"`
}

type FlowUnitListItem struct {
	UnitID                  string                    `json:"unit_id"`
	State                   string                    `json:"state"`
	Boundary                domain.FlowBoundary       `json:"boundary"`
	TargetBranch            string                    `json:"target_branch,omitempty"`
	ArrivedAt               string                    `json:"arrived_at"`
	CommittedAt             *string                   `json:"committed_at"`
	AgeMS                   *int64                    `json:"age_ms"`
	WaitToStartMS           *int64                    `json:"wait_to_start_ms"`
	LeadTimeMS              *int64                    `json:"lead_time_ms"`
	DeliveredAt             *string                   `json:"delivered_at,omitempty"`
	DeliveredRecordedAt     *string                   `json:"delivered_recorded_at,omitempty"`
	DeliverySource          domain.FlowDeliverySource `json:"delivery_source,omitempty"`
	LateRecorded            bool                      `json:"late_recorded"`
	CancelledAt             *string                   `json:"cancelled_at,omitempty"`
	AwaitingSince           *string                   `json:"awaiting_since,omitempty"`
	CurrentRequestID        string                    `json:"current_request_id"`
	CurrentRequestState     string                    `json:"current_request_state"`
	AccountingCancelledOpen bool                      `json:"accounting_cancelled_open"`
	AttemptsCount           int                       `json:"attempts_count"`
	ActiveCardStages        []string                  `json:"active_card_stages"`
	WaitReasons             []string                  `json:"wait_reasons"`
	RequiredAction          string                    `json:"required_action,omitempty"`
	ReviewCandidates        []FlowReviewCandidate     `json:"review_candidates,omitempty"`
	LastActivityAt          *string                   `json:"last_activity_at,omitempty"`
	ExternalAssisted        bool                      `json:"external_assisted"`
	LateExternalDeclared    bool                      `json:"late_external_declared"`
	Waits                   FlowWaitsBreakdown        `json:"waits"`
}

type FlowUnlinkedRequestItem struct {
	RequestID string `json:"request_id"`
	State     string `json:"state"`
	CreatedAt string `json:"created_at"`
}

type FlowListPage struct {
	Kind             string                    `json:"kind"`
	Total            int                       `json:"total"`
	Limit            int                       `json:"limit"`
	NextCursor       *string                   `json:"next_cursor,omitempty"`
	Items            []FlowUnitListItem        `json:"items,omitempty"`
	UnlinkedRequests []FlowUnlinkedRequestItem `json:"unlinked_requests,omitempty"`
}

type FlowAttemptHistory struct {
	AttemptSeq         int                         `json:"attempt_seq"`
	RequestID          string                      `json:"request_id"`
	PreviousRequestID  *string                     `json:"previous_request_id,omitempty"`
	LinkedAt           string                      `json:"linked_at"`
	State              string                      `json:"state"`
	CreatedAt          string                      `json:"created_at"`
	StartedAt          *string                     `json:"started_at,omitempty"`
	CompletedAt        *string                     `json:"completed_at,omitempty"`
	ExternalClosedAt   *string                     `json:"external_closed_at,omitempty"`
	ObservationEnd     string                      `json:"observation_end"`
	ReworkReturns      int                         `json:"rework_returns"`
	UnblockCount       int                         `json:"unblock_count"`
	ReviewRounds       int                         `json:"review_rounds"`
	ExternalChecks     []domain.FlowCheck          `json:"external_checks"`
	ExternalCompletion *domain.ExternalCompletion  `json:"external_completion,omitempty"`
	CardStageTime      map[string]StageTimeMetric  `json:"card_stage_time"`
	Waits              FlowWaitsBreakdown          `json:"waits"`
	Usage              UsageMetrics                `json:"usage"`
	ReviewTelemetry    FlowReviewTelemetryCoverage `json:"review_telemetry"`
}

type FlowUnitHistory struct {
	Item         FlowUnitListItem     `json:"item"`
	DeliveredRev string               `json:"delivered_revision,omitempty"`
	TargetRev    string               `json:"delivered_target_revision,omitempty"`
	Attempts     []FlowAttemptHistory `json:"attempts"`
}

type ProjectFlowMetricsReport struct {
	ProjectID  string             `json:"project_id"`
	Archived   bool               `json:"archived"`
	SnapshotID string             `json:"snapshot_id"`
	Window     FlowMetricsWindow  `json:"window"`
	Summary    FlowSummary        `json:"summary"`
	Series     []FlowSeriesBucket `json:"series"`
	List       *FlowListPage      `json:"list,omitempty"`
	Unit       *FlowUnitHistory   `json:"unit,omitempty"`
}
