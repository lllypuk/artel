package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const maxDoneAgentCompareCache = 32

// AgentCompareDetail holds the read-only per-agent time and token comparison
// for one selected request, built strictly on demand from:
//   - GET /v1/stats/agents?request_id={id} (stats agents --request)
//   - GET /v1/stats/requests/{id} (stats request, for elapsed time, role wall-clock, and request-level autonomy)
//   - GET /v1/stats/requests/{id}/reviews (stats reviews, for strictly separate revmux duration/tokens)
//
// Each endpoint state is isolated so a failure in one section never hides or
// fabricates zeros for the others.
type AgentCompareDetail struct {
	RequestID    string
	ProjectName  string
	RequestGoal  string
	RequestState string
	Loaded       bool
	Agents       *store.AgentMetricsReport
	AgentsError  string
	AgentsStale  bool
	Metrics      *store.RequestMetricsReport
	MetricsError string
	MetricsStale bool
	Reviews      *store.RequestReviewsMetricsReport
	ReviewsError string
	ReviewsStale bool
}

// FetchAgentCompareOptions controls caching and independent endpoint reads for
// the read-only agent comparison screen.
type FetchAgentCompareOptions struct {
	Force            bool
	IncludeAgents    bool
	IncludeMetrics   bool
	IncludeReviews   bool
	PrevAgents       *store.AgentMetricsReport
	PrevAgentsError  string
	PrevAgentsStale  bool
	PrevMetrics      *store.RequestMetricsReport
	PrevMetricsError string
	PrevMetricsStale bool
	PrevReviews      *store.RequestReviewsMetricsReport
	PrevReviewsError string
	PrevReviewsStale bool
}

func cloneReliabilityMetrics(r store.ReliabilityMetrics) store.ReliabilityMetrics {
	r.ByFailureKind = cloneStringIntMap(r.ByFailureKind)
	r.ByRecoveryMode = cloneStringIntMap(r.ByRecoveryMode)
	return r
}

func cloneAgentGroupStats(groups []store.AgentGroupStats) []store.AgentGroupStats {
	if groups == nil {
		return nil
	}
	cp := make([]store.AgentGroupStats, len(groups))
	for i, g := range groups {
		g.Key.Adapter = cloneStringPtr(g.Key.Adapter)
		g.Key.ProfileKey = cloneStringPtr(g.Key.ProfileKey)
		g.Key.ConfiguredModel = cloneStringPtr(g.Key.ConfiguredModel)
		g.Key.ConfiguredLevelID = cloneStringPtr(g.Key.ConfiguredLevelID)
		g.Key.ConfiguredLevelValue = cloneStringPtr(g.Key.ConfiguredLevelValue)
		g.Effort = cloneEffortMetric(g.Effort)
		g.Reliability = cloneReliabilityMetrics(g.Reliability)
		g.Usage = cloneUsageMetrics(g.Usage)
		cp[i] = g
	}
	return cp
}

func cloneAgentMetricsReport(rep *store.AgentMetricsReport) *store.AgentMetricsReport {
	if rep == nil {
		return nil
	}
	cp := *rep
	cp.Window.From = cloneStringPtr(rep.Window.From)
	cp.Window.To = cloneStringPtr(rep.Window.To)
	cp.Totals.Effort = cloneEffortMetric(rep.Totals.Effort)
	cp.Totals.Reliability = cloneReliabilityMetrics(rep.Totals.Reliability)
	cp.Totals.Usage = cloneUsageMetrics(rep.Totals.Usage)
	cp.Groups = cloneAgentGroupStats(rep.Groups)
	return &cp
}

func hasPresentFields(obj map[string]json.RawMessage, keys ...string) bool {
	for _, k := range keys {
		v, ok := obj[k]
		if !ok || len(strings.TrimSpace(string(v))) == 0 {
			return false
		}
	}
	return true
}

func hasValidAgentEffortRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok &&
		hasNonNullFields(obj,
			"claimed_turns", "overlapping_turns", "open_turns",
			"known_duration_turns", "unknown_duration_turns",
			"setup_known_turns", "setup_unknown_turns",
			"prompt_known_turns", "prompt_unknown_turns",
		) &&
		hasPresentFields(obj, "total_ms", "setup_ms", "prompt_ms", "wall_clock_active_ms")
}

func hasValidAgentReliabilityRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(obj,
		"total_turns", "setup_only_attempts", "prompted_turns", "open_turns",
		"completed_turns", "stalled_turns", "failed_starts", "timeouts",
		"interruptions", "daemon_restart_interruptions", "released_turns", "blocked_turns",
		"by_failure_kind", "by_recovery_mode",
		"automatic_setup_retries", "automatic_setup_requeues", "confirmed_owner_unblocks",
		"follow_up_turns_after_failure", "follow_up_after_setup_retry",
		"follow_up_after_auto_requeue", "follow_up_after_owner_unblock",
	) {
		return false
	}
	_, okFail := decodeJSONObject(obj["by_failure_kind"])
	_, okRec := decodeJSONObject(obj["by_recovery_mode"])
	return okFail && okRec
}

func hasValidUsageCounterRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok &&
		hasNonNullFields(obj, "overflow", "reported_turns", "missing_turns", "total_turns") &&
		hasPresentFields(obj, "total")
}

func hasValidAgentUsageRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(obj,
		"acp_turns", "model_calls",
		"input_tokens", "output_tokens",
		"cached_read_tokens", "cached_write_tokens",
		"thought_tokens", "total_tokens", "cost",
	) {
		return false
	}
	for _, field := range []string{
		"model_calls", "input_tokens", "output_tokens",
		"cached_read_tokens", "cached_write_tokens",
		"thought_tokens", "total_tokens",
	} {
		if !hasValidUsageCounterRaw(obj[field]) {
			return false
		}
	}
	cost, ok := decodeJSONObject(obj["cost"])
	if !ok || !hasNonNullFields(cost, "by_currency", "reported_turns", "missing_turns", "total_turns") {
		return false
	}
	var currencies []json.RawMessage
	if err := json.Unmarshal(cost["by_currency"], &currencies); err != nil || currencies == nil {
		return false
	}
	for _, cRaw := range currencies {
		cObj, ok := decodeJSONObject(cRaw)
		if !ok || !hasNonNullFields(cObj, "currency", "overflow", "reported_turns") || !hasPresentFields(cObj, "total") {
			return false
		}
	}
	return true
}

func validateAgentGroupRaw(item json.RawMessage) error {
	obj, ok := decodeJSONObject(item)
	if !ok || !hasNonNullFields(obj, "key", "effort", "reliability", "usage") {
		return fmt.Errorf("%w: incomplete agent group entry", ErrUnavailable)
	}
	keyObj, ok := decodeJSONObject(obj["key"])
	if !ok || !hasNonNullFields(keyObj, "role") ||
		!hasPresentFields(keyObj, "adapter", "profile_key", "configured_model", "configured_level_id", "configured_level_value") {
		return fmt.Errorf("%w: incomplete agent group key", ErrUnavailable)
	}
	if !hasValidAgentEffortRaw(obj["effort"]) ||
		!hasValidAgentReliabilityRaw(obj["reliability"]) ||
		!hasValidAgentUsageRaw(obj["usage"]) {
		return fmt.Errorf("%w: incomplete agent group counters", ErrUnavailable)
	}
	return nil
}

func validateAgentMetricsRaw(raw json.RawMessage) error {
	root, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(root, "window", "totals", "groups") {
		return fmt.Errorf("%w: incomplete agent metrics sections", ErrUnavailable)
	}
	win, ok := decodeJSONObject(root["window"])
	if !ok || !hasNonNullFields(win, "as_of") || !hasPresentFields(win, "from", "to") {
		return fmt.Errorf("%w: missing agent metrics window", ErrUnavailable)
	}
	totals, ok := decodeJSONObject(root["totals"])
	if !ok || !hasNonNullFields(totals, "effort", "reliability", "usage") {
		return fmt.Errorf("%w: incomplete agent totals section", ErrUnavailable)
	}
	if !hasValidAgentEffortRaw(totals["effort"]) ||
		!hasValidAgentReliabilityRaw(totals["reliability"]) ||
		!hasValidAgentUsageRaw(totals["usage"]) {
		return fmt.Errorf("%w: incomplete agent totals counters", ErrUnavailable)
	}
	if isJSONNull(root["groups"]) {
		return fmt.Errorf("%w: missing agent groups", ErrUnavailable)
	}
	var groups []json.RawMessage
	if err := json.Unmarshal(root["groups"], &groups); err != nil || groups == nil {
		return fmt.Errorf("%w: malformed agent groups", ErrUnavailable)
	}
	for _, item := range groups {
		if err := validateAgentGroupRaw(item); err != nil {
			return err
		}
	}
	return nil
}

func validOptionalPhaseDuration(known, unknown int, ms *int64) bool {
	if known < 0 || unknown < 0 {
		return false
	}
	if known > 0 {
		return ms != nil && *ms >= 0
	}
	if unknown > 0 {
		return ms == nil
	}
	return ms == nil || *ms == 0
}

func validateAgentEffortMetric(e store.EffortMetric) error {
	if e.ClaimedTurns < 0 || e.OverlappingTurns < 0 || e.OpenTurns < 0 ||
		e.KnownDurationTurns < 0 || e.UnknownDurationTurns < 0 ||
		e.KnownDurationTurns+e.UnknownDurationTurns != e.OverlappingTurns {
		return fmt.Errorf("%w: inconsistent agent effort counts", ErrUnavailable)
	}
	if !validOptionalPhaseDuration(e.KnownDurationTurns, e.UnknownDurationTurns, e.TotalMS) ||
		!validOptionalPhaseDuration(e.KnownDurationTurns, e.UnknownDurationTurns, e.WallClockActiveMS) ||
		!validOptionalPhaseDuration(e.SetupKnownTurns, e.SetupUnknownTurns, e.SetupMS) ||
		!validOptionalPhaseDuration(e.PromptKnownTurns, e.PromptUnknownTurns, e.PromptMS) {
		return fmt.Errorf("%w: inconsistent agent effort duration", ErrUnavailable)
	}
	return nil
}

func validateAgentReliabilityMetric(r store.ReliabilityMetrics) error {
	if r.TotalTurns < 0 || r.SetupOnlyAttempts < 0 || r.PromptedTurns < 0 || r.OpenTurns < 0 ||
		r.SetupOnlyAttempts+r.PromptedTurns != r.TotalTurns {
		return fmt.Errorf("%w: inconsistent agent reliability counts", ErrUnavailable)
	}
	return nil
}

func validateAgentUsageCounter(u store.UsageCounter) error {
	if u.ReportedTurns < 0 || u.MissingTurns < 0 || u.TotalTurns < 0 ||
		u.ReportedTurns+u.MissingTurns != u.TotalTurns {
		return fmt.Errorf("%w: inconsistent agent usage counts", ErrUnavailable)
	}
	if u.Overflow {
		if u.Total != nil || u.ReportedTurns == 0 {
			return fmt.Errorf("%w: inconsistent agent usage overflow", ErrUnavailable)
		}
		return nil
	}
	if u.ReportedTurns > 0 {
		if u.Total == nil || *u.Total < 0 {
			return fmt.Errorf("%w: missing agent usage total", ErrUnavailable)
		}
		return nil
	}
	if u.Total != nil {
		return fmt.Errorf("%w: unexpected agent usage total with zero reported turns", ErrUnavailable)
	}
	return nil
}

func validateAgentUsageCost(c store.UsageCostSummary) error {
	if c.ReportedTurns < 0 || c.MissingTurns < 0 || c.TotalTurns < 0 ||
		c.ReportedTurns+c.MissingTurns != c.TotalTurns {
		return fmt.Errorf("%w: inconsistent agent cost counts", ErrUnavailable)
	}
	sumReported := 0
	for _, entry := range c.ByCurrency {
		if strings.TrimSpace(entry.Currency) == "" || entry.ReportedTurns <= 0 {
			return fmt.Errorf("%w: invalid agent currency cost entry", ErrUnavailable)
		}
		if entry.Overflow {
			if entry.Total != nil {
				return fmt.Errorf("%w: inconsistent agent currency cost overflow", ErrUnavailable)
			}
		} else if entry.Total == nil || *entry.Total < 0 || math.IsNaN(*entry.Total) || math.IsInf(*entry.Total, 0) {
			return fmt.Errorf("%w: missing or invalid agent currency cost total", ErrUnavailable)
		}
		sumReported += entry.ReportedTurns
	}
	if sumReported != c.ReportedTurns {
		return fmt.Errorf("%w: inconsistent agent cost currency turns", ErrUnavailable)
	}
	return nil
}

func validateAgentUsageMetric(u store.UsageMetrics) error {
	if u.ACPTurns < 0 {
		return fmt.Errorf("%w: negative agent turns", ErrUnavailable)
	}
	for _, c := range []store.UsageCounter{
		u.ModelCalls, u.InputTokens, u.OutputTokens,
		u.CachedReadTokens, u.CachedWriteTokens, u.ThoughtTokens, u.TotalTokens,
	} {
		if c.TotalTurns != u.ACPTurns {
			return fmt.Errorf("%w: mismatched agent usage turn count", ErrUnavailable)
		}
		if err := validateAgentUsageCounter(c); err != nil {
			return err
		}
	}
	if u.Cost.TotalTurns != u.ACPTurns {
		return fmt.Errorf("%w: mismatched agent cost turn count", ErrUnavailable)
	}
	return validateAgentUsageCost(u.Cost)
}

func durationSumMatchesTotal(groupSum *int64, total *int64, groupCount int) bool {
	if total == nil {
		return groupSum == nil
	}
	if groupSum == nil {
		return false
	}
	if *groupSum > *total {
		return false
	}
	// sumIntervalsMS sums nanosecond durations before truncating to milliseconds,
	// so summing truncated per-group sums can lag total by at most len(groups) ms.
	return *total-*groupSum <= int64(groupCount)
}

func usageCounterMatchesAggregate(agg, tot store.UsageCounter) bool {
	if agg.ReportedTurns != tot.ReportedTurns ||
		agg.MissingTurns != tot.MissingTurns ||
		agg.TotalTurns != tot.TotalTurns ||
		agg.Overflow != tot.Overflow {
		return false
	}
	if tot.Total == nil {
		return agg.Total == nil
	}
	return agg.Total != nil && *agg.Total == *tot.Total
}

func validateAgentEffortTotalsMatch(eff, totEff store.EffortMetric, groupCount int) error {
	countsMatch := eff.ClaimedTurns == totEff.ClaimedTurns &&
		eff.OverlappingTurns == totEff.OverlappingTurns &&
		eff.KnownDurationTurns == totEff.KnownDurationTurns &&
		eff.UnknownDurationTurns == totEff.UnknownDurationTurns &&
		eff.SetupKnownTurns == totEff.SetupKnownTurns &&
		eff.SetupUnknownTurns == totEff.SetupUnknownTurns &&
		eff.PromptKnownTurns == totEff.PromptKnownTurns &&
		eff.PromptUnknownTurns == totEff.PromptUnknownTurns
	if !countsMatch ||
		!durationSumMatchesTotal(eff.TotalMS, totEff.TotalMS, groupCount) ||
		!durationSumMatchesTotal(eff.SetupMS, totEff.SetupMS, groupCount) ||
		!durationSumMatchesTotal(eff.PromptMS, totEff.PromptMS, groupCount) {
		return fmt.Errorf("%w: agent group effort disagrees with totals", ErrUnavailable)
	}
	return nil
}

func validateAgentUsageTotalsMatch(usage, totUsage store.UsageMetrics) error {
	if usage.ACPTurns != totUsage.ACPTurns ||
		usage.Cost.ReportedTurns != totUsage.Cost.ReportedTurns ||
		usage.Cost.MissingTurns != totUsage.Cost.MissingTurns ||
		usage.Cost.TotalTurns != totUsage.Cost.TotalTurns {
		return fmt.Errorf("%w: agent group usage disagrees with totals", ErrUnavailable)
	}
	pairs := [][2]store.UsageCounter{
		{usage.ModelCalls, totUsage.ModelCalls},
		{usage.InputTokens, totUsage.InputTokens},
		{usage.OutputTokens, totUsage.OutputTokens},
		{usage.CachedReadTokens, totUsage.CachedReadTokens},
		{usage.CachedWriteTokens, totUsage.CachedWriteTokens},
		{usage.ThoughtTokens, totUsage.ThoughtTokens},
		{usage.TotalTokens, totUsage.TotalTokens},
	}
	for _, p := range pairs {
		if !usageCounterMatchesAggregate(p[0], p[1]) {
			return fmt.Errorf("%w: agent group usage disagrees with totals", ErrUnavailable)
		}
	}
	return nil
}

func validateAgentTotalsAgainstGroups(rep store.AgentMetricsReport) error {
	var eff store.EffortMetric
	var rel store.ReliabilityMetrics
	var usage store.UsageMetrics
	for _, g := range rep.Groups {
		eff = mergeRoleEffort(eff, g.Effort)
		rel = mergeReliability(rel, g.Reliability)
		usage = mergeUsageMetrics(usage, g.Usage)
	}
	if len(rep.Groups) == 0 {
		zero := int64(0)
		eff.TotalMS = &zero
		eff.SetupMS = &zero
		eff.PromptMS = &zero
	}
	if err := validateAgentEffortTotalsMatch(eff, rep.Totals.Effort, len(rep.Groups)); err != nil {
		return err
	}
	totRel := rep.Totals.Reliability
	if rel.TotalTurns != totRel.TotalTurns ||
		rel.PromptedTurns != totRel.PromptedTurns ||
		rel.SetupOnlyAttempts != totRel.SetupOnlyAttempts {
		return fmt.Errorf("%w: agent group reliability disagrees with totals", ErrUnavailable)
	}
	return validateAgentUsageTotalsMatch(usage, rep.Totals.Usage)
}

func validateAgentMetricsReport(rep store.AgentMetricsReport) error {
	if _, err := time.Parse(time.RFC3339Nano, rep.Window.AsOf); err != nil {
		return fmt.Errorf("%w: invalid agent metrics timestamp", ErrUnavailable)
	}
	if rep.Groups == nil {
		return fmt.Errorf("%w: missing agent groups", ErrUnavailable)
	}
	if err := validateAgentEffortMetric(rep.Totals.Effort); err != nil {
		return err
	}
	if err := validateAgentReliabilityMetric(rep.Totals.Reliability); err != nil {
		return err
	}
	if err := validateAgentUsageMetric(rep.Totals.Usage); err != nil {
		return err
	}
	for _, g := range rep.Groups {
		if strings.TrimSpace(g.Key.Role) == "" {
			return fmt.Errorf("%w: empty agent group role", ErrUnavailable)
		}
		if err := validateAgentEffortMetric(g.Effort); err != nil {
			return err
		}
		if err := validateAgentReliabilityMetric(g.Reliability); err != nil {
			return err
		}
		if err := validateAgentUsageMetric(g.Usage); err != nil {
			return err
		}
	}
	return validateAgentTotalsAgainstGroups(rep)
}

// AgentMetricsForRequest fetches GET /v1/stats/agents?request_id={id} and
// validates required envelope, totals, and group counters so empty or partial
// responses never synthesize false zeros.
func (c *Client) AgentMetricsForRequest(ctx context.Context, requestID string) (store.AgentMetricsReport, error) {
	var rep store.AgentMetricsReport
	if !isCanonicalUUID(requestID) {
		return rep, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var raw json.RawMessage
	if err := c.getJSON(ctx, "/v1/stats/agents?request_id="+requestID, &raw); err != nil {
		return rep, err
	}
	if err := validateAgentMetricsRaw(raw); err != nil {
		return rep, err
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		return store.AgentMetricsReport{}, fmt.Errorf("%w: malformed agent metrics JSON", ErrUnavailable)
	}
	if err := validateAgentMetricsReport(rep); err != nil {
		return store.AgentMetricsReport{}, err
	}
	return rep, nil
}

func hasAgentGroupOpenTurns(groups []store.AgentGroupStats) bool {
	for _, g := range groups {
		if g.Effort.OpenTurns > 0 || g.Reliability.OpenTurns > 0 {
			return true
		}
	}
	return false
}

func (d *AgentCompareDetail) hasFreshAgents() bool {
	return d != nil && d.Agents != nil && d.AgentsError == "" && !d.AgentsStale
}

func (d *AgentCompareDetail) hasFreshMetrics() bool {
	return d != nil && d.Metrics != nil && d.MetricsError == "" && !d.MetricsStale
}

func (d *AgentCompareDetail) hasFreshReviews() bool {
	return d != nil && d.Reviews != nil && d.ReviewsError == "" && !d.ReviewsStale
}

func (d *AgentCompareDetail) effectiveDoneForAgents() bool {
	if d == nil {
		return false
	}
	if d.hasFreshMetrics() {
		return d.Metrics.Flow.State == "done"
	}
	if d.hasFreshReviews() {
		return d.Reviews.RequestState == "done"
	}
	return d.RequestState == "done"
}

func (d *AgentCompareDetail) finalAgentsPending() bool {
	if !d.hasFreshAgents() || !d.effectiveDoneForAgents() {
		return false
	}
	return d.Agents.Totals.Effort.OpenTurns > 0 ||
		d.Agents.Totals.Reliability.OpenTurns > 0 ||
		hasAgentGroupOpenTurns(d.Agents.Groups)
}

func (d *AgentCompareDetail) finalMetricsPending() bool {
	if !d.hasFreshMetrics() {
		return false
	}
	if d.hasFreshReviews() && d.Reviews.RequestState == "done" && d.Metrics.Flow.State != "done" {
		return true
	}
	return d.Metrics.Flow.State == "done" &&
		(len(d.Metrics.Live.Running) != 0 || d.Metrics.Effort.Total.OpenTurns > 0 || d.Metrics.Reliability.OpenTurns > 0)
}

func (d *AgentCompareDetail) finalReviewsPending() bool {
	if !d.hasFreshReviews() {
		return false
	}
	if d.hasFreshMetrics() && d.Metrics.Flow.State == "done" && d.Reviews.RequestState != "done" {
		return true
	}
	return d.Reviews.RequestState == "done" &&
		(d.Reviews.Revmux.ActiveRounds > 0 ||
			d.Reviews.ACP.Totals.Effort.Total.OpenTurns > 0 ||
			d.Reviews.ACP.Totals.Reliability.OpenTurns > 0 ||
			hasIntervalOpenTurns(d.Reviews.ACP.Intervals))
}

func agentCompareSnapshotsDisagree(d *AgentCompareDetail) bool {
	if !d.hasFreshAgents() || !d.hasFreshMetrics() {
		return false
	}
	if d.Agents.Totals.Reliability.TotalTurns != d.Metrics.Reliability.TotalTurns ||
		d.Agents.Totals.Effort.ClaimedTurns != d.Metrics.Effort.Total.ClaimedTurns ||
		d.Agents.Totals.Usage.ACPTurns != d.Metrics.Usage.ACPTurns {
		return true
	}
	return false
}

func (d *AgentCompareDetail) finalPending() bool {
	return d.finalAgentsPending() || d.finalMetricsPending() || d.finalReviewsPending()
}

func isSettledDoneAgentCompare(d AgentCompareDetail) bool {
	return d.Loaded &&
		d.Agents != nil && d.AgentsError == "" && !d.AgentsStale &&
		d.Metrics != nil && d.MetricsError == "" && !d.MetricsStale &&
		d.Reviews != nil && d.ReviewsError == "" && !d.ReviewsStale &&
		d.Metrics.Flow.State == "done" &&
		d.Reviews.RequestState == "done" &&
		!d.finalPending() &&
		!agentCompareSnapshotsDisagree(&d)
}

func (c *Client) cachedDoneAgentCompare(requestID, projectName, goal string) (AgentCompareDetail, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneAgentCompareCache == nil {
		return AgentCompareDetail{}, false
	}
	d, ok := c.doneAgentCompareCache[requestID]
	if !ok {
		return AgentCompareDetail{}, false
	}
	if projectName != "" {
		d.ProjectName = projectName
	}
	if goal != "" {
		d.RequestGoal = goal
	}
	d.Agents = cloneAgentMetricsReport(d.Agents)
	d.Metrics = cloneMetricsReport(d.Metrics)
	d.Reviews = cloneReviewsReport(d.Reviews)
	return d, true
}

func (c *Client) storeDoneAgentCompare(d AgentCompareDetail) {
	if !isSettledDoneAgentCompare(d) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneAgentCompareCache == nil {
		c.doneAgentCompareCache = make(map[string]AgentCompareDetail)
	}
	if len(c.doneAgentCompareCache) >= maxDoneAgentCompareCache {
		for k := range c.doneAgentCompareCache {
			delete(c.doneAgentCompareCache, k)
			break
		}
	}
	d.Agents = cloneAgentMetricsReport(d.Agents)
	d.Metrics = cloneMetricsReport(d.Metrics)
	d.Reviews = cloneReviewsReport(d.Reviews)
	c.doneAgentCompareCache[d.RequestID] = d
}

// FetchAgentCompare loads the read-only agent time & token comparison for one
// request from stats agents, stats request, and stats reviews independently.
func (c *Client) FetchAgentCompare(ctx context.Context, requestID, projectName, goal string) AgentCompareDetail {
	return c.FetchAgentCompareWithOptions(ctx, requestID, projectName, goal, FetchAgentCompareOptions{
		IncludeAgents:  true,
		IncludeMetrics: true,
		IncludeReviews: true,
	})
}

// FetchAgentCompareWithOptions loads stats agents, stats request, and stats
// reviews independently for one request, reusing settled done caches when Force
// is false and keeping opts.Prev* for any skipped section.
func (c *Client) FetchAgentCompareWithOptions(
	ctx context.Context,
	requestID, projectName, goal string,
	opts FetchAgentCompareOptions,
) AgentCompareDetail {
	if opts.Force {
		c.mu.Lock()
		delete(c.doneAgentCompareCache, requestID)
		delete(c.doneReportCache, requestID)
		delete(c.doneCardCompareCache, requestID)
		c.clearDoneCardHistoryForRequestLocked(requestID)
		c.mu.Unlock()
	} else if cached, ok := c.cachedDoneAgentCompare(requestID, projectName, goal); ok {
		return cached
	}

	detail := AgentCompareDetail{
		RequestID:   requestID,
		ProjectName: projectName,
		RequestGoal: goal,
		Loaded:      true,
	}

	var cachedRep RequestReportDetail
	var hasCachedRep bool
	if !opts.Force && (opts.IncludeMetrics || opts.IncludeReviews) {
		cachedRep, hasCachedRep = c.cachedDoneRequestReport(requestID, projectName, goal)
	}

	if opts.IncludeAgents {
		if rep, err := c.AgentMetricsForRequest(ctx, requestID); err == nil {
			detail.Agents = &rep
		} else {
			detail.AgentsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Agents = cloneAgentMetricsReport(opts.PrevAgents)
		detail.AgentsError = opts.PrevAgentsError
		detail.AgentsStale = opts.PrevAgentsStale
	}

	if opts.IncludeMetrics {
		if hasCachedRep && cachedRep.Metrics != nil {
			detail.Metrics = cachedRep.Metrics
		} else if rep, _, err := c.requestMetricsForReportInternal(ctx, requestID); err == nil {
			detail.Metrics = &rep
		} else {
			detail.MetricsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Metrics = cloneMetricsReport(opts.PrevMetrics)
		detail.MetricsError = opts.PrevMetricsError
		detail.MetricsStale = opts.PrevMetricsStale
	}

	if opts.IncludeReviews {
		if hasCachedRep && cachedRep.Reviews != nil {
			detail.Reviews = cachedRep.Reviews
		} else if rev, err := c.RequestReviewsMetrics(ctx, requestID); err == nil {
			detail.Reviews = &rev
		} else {
			detail.ReviewsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Reviews = cloneReviewsReport(opts.PrevReviews)
		detail.ReviewsError = opts.PrevReviewsError
		detail.ReviewsStale = opts.PrevReviewsStale
	}

	c.storeDoneAgentCompare(detail)
	return detail
}

// mergeAgentCompareFrame reconciles a newly fetched AgentCompareDetail onto
// prev, keeping previously loaded sections with stale flags on failed refreshes.
func mergeAgentCompareFrame(prev *AgentCompareDetail, detail AgentCompareDetail) *AgentCompareDetail {
	if detail.ProjectName == "" {
		detail.ProjectName = prev.ProjectName
	}
	if detail.RequestGoal == "" {
		detail.RequestGoal = prev.RequestGoal
	}
	if detail.RequestState == "" {
		detail.RequestState = prev.RequestState
	}
	if detail.Agents == nil && detail.AgentsError != "" && prev.Agents != nil {
		detail.Agents = prev.Agents
		detail.AgentsStale = true
	}
	if detail.Metrics == nil && detail.MetricsError != "" && prev.Metrics != nil {
		detail.Metrics = prev.Metrics
		detail.MetricsStale = true
	}
	if detail.Reviews == nil && detail.ReviewsError != "" && prev.Reviews != nil {
		detail.Reviews = prev.Reviews
		detail.ReviewsStale = true
	}
	copyDetail := detail
	return &copyDetail
}

// roleAgentSummary aggregates all AgentGroupStats slices for one role from the
// same AgentMetricsReport snapshot so role shares are always coherent with
// Totals.
type roleAgentSummary struct {
	Role        string
	Label       string
	GroupCount  int
	Effort      store.EffortMetric
	Reliability store.ReliabilityMetrics
	Usage       store.UsageMetrics
	WallClockMS *int64 // non-nil only when exact (0/1 groups or coherent stats request)
}

func mergeOptDurationMS(dstKnown, srcKnown int, dstMS, srcMS *int64, totalKnown, totalUnknown int) *int64 {
	if (dstKnown > 0 && (dstMS == nil || *dstMS < 0)) || (srcKnown > 0 && (srcMS == nil || *srcMS < 0)) {
		return nil
	}
	if totalKnown == 0 && totalUnknown > 0 {
		return nil
	}
	if totalKnown == 0 && totalUnknown == 0 {
		if (dstMS != nil && *dstMS < 0) || (srcMS != nil && *srcMS < 0) {
			return nil
		}
		zero := int64(0)
		return &zero
	}
	var sum int64
	if dstKnown > 0 && dstMS != nil {
		sum += *dstMS
	}
	if srcKnown > 0 && srcMS != nil {
		sum += *srcMS
	}
	return &sum
}

func mergeRoleEffort(dst, src store.EffortMetric) store.EffortMetric {
	dstKnown, dstSetupKnown, dstPromptKnown := dst.KnownDurationTurns, dst.SetupKnownTurns, dst.PromptKnownTurns
	dst.ClaimedTurns += src.ClaimedTurns
	dst.OverlappingTurns += src.OverlappingTurns
	dst.OpenTurns += src.OpenTurns
	dst.KnownDurationTurns += src.KnownDurationTurns
	dst.UnknownDurationTurns += src.UnknownDurationTurns
	dst.SetupKnownTurns += src.SetupKnownTurns
	dst.SetupUnknownTurns += src.SetupUnknownTurns
	dst.PromptKnownTurns += src.PromptKnownTurns
	dst.PromptUnknownTurns += src.PromptUnknownTurns

	dst.TotalMS = mergeOptDurationMS(dstKnown, src.KnownDurationTurns, dst.TotalMS, src.TotalMS, dst.KnownDurationTurns, dst.UnknownDurationTurns)
	dst.SetupMS = mergeOptDurationMS(dstSetupKnown, src.SetupKnownTurns, dst.SetupMS, src.SetupMS, dst.SetupKnownTurns, dst.SetupUnknownTurns)
	dst.PromptMS = mergeOptDurationMS(dstPromptKnown, src.PromptKnownTurns, dst.PromptMS, src.PromptMS, dst.PromptKnownTurns, dst.PromptUnknownTurns)
	return dst
}

func mergeReliability(dst, src store.ReliabilityMetrics) store.ReliabilityMetrics {
	dst.TotalTurns += src.TotalTurns
	dst.SetupOnlyAttempts += src.SetupOnlyAttempts
	dst.PromptedTurns += src.PromptedTurns
	dst.OpenTurns += src.OpenTurns
	dst.CompletedTurns += src.CompletedTurns
	dst.StalledTurns += src.StalledTurns
	dst.FailedStarts += src.FailedStarts
	dst.Timeouts += src.Timeouts
	dst.Interruptions += src.Interruptions
	dst.DaemonRestartInterruptions += src.DaemonRestartInterruptions
	dst.ReleasedTurns += src.ReleasedTurns
	dst.BlockedTurns += src.BlockedTurns
	dst.AutomaticSetupRetries += src.AutomaticSetupRetries
	dst.AutomaticSetupRequeues += src.AutomaticSetupRequeues
	dst.ConfirmedOwnerUnblocks += src.ConfirmedOwnerUnblocks
	dst.FollowUpTurnsAfterFailure += src.FollowUpTurnsAfterFailure
	dst.FollowUpAfterSetupRetry += src.FollowUpAfterSetupRetry
	dst.FollowUpAfterAutoRequeue += src.FollowUpAfterAutoRequeue
	dst.FollowUpAfterOwnerUnblock += src.FollowUpAfterOwnerUnblock
	if len(src.ByFailureKind) > 0 {
		if dst.ByFailureKind == nil {
			dst.ByFailureKind = make(map[string]int, len(src.ByFailureKind))
		}
		for k, v := range src.ByFailureKind {
			dst.ByFailureKind[k] += v
		}
	}
	if len(src.ByRecoveryMode) > 0 {
		if dst.ByRecoveryMode == nil {
			dst.ByRecoveryMode = make(map[string]int, len(src.ByRecoveryMode))
		}
		for k, v := range src.ByRecoveryMode {
			dst.ByRecoveryMode[k] += v
		}
	}
	return dst
}

func usageCounterMissingValue(u store.UsageCounter) bool {
	return !u.Overflow && u.ReportedTurns > 0 && (u.Total == nil || *u.Total < 0)
}

func mergeUsageCounter(dst, src store.UsageCounter) store.UsageCounter {
	out := store.UsageCounter{
		Overflow:      dst.Overflow || src.Overflow,
		ReportedTurns: dst.ReportedTurns + src.ReportedTurns,
		MissingTurns:  dst.MissingTurns + src.MissingTurns,
		TotalTurns:    dst.TotalTurns + src.TotalTurns,
	}
	if out.Overflow || out.ReportedTurns == 0 || usageCounterMissingValue(dst) || usageCounterMissingValue(src) {
		return out
	}
	var sum int64
	if dst.Total != nil {
		sum = *dst.Total
	}
	if src.Total != nil {
		if *src.Total > math.MaxInt64-sum {
			out.Overflow = true
			return out
		}
		sum += *src.Total
	}
	out.Total = &sum
	return out
}

func mergeUsageCost(dst, src store.UsageCostSummary) store.UsageCostSummary {
	out := store.UsageCostSummary{
		ReportedTurns: dst.ReportedTurns + src.ReportedTurns,
		MissingTurns:  dst.MissingTurns + src.MissingTurns,
		TotalTurns:    dst.TotalTurns + src.TotalTurns,
	}
	byCurr := make(map[string]store.CurrencyCost, len(dst.ByCurrency)+len(src.ByCurrency))
	addEntry := func(entry store.CurrencyCost) {
		cur, exists := byCurr[entry.Currency]
		if !exists {
			e := entry
			e.Total = cloneFloat64Ptr(entry.Total)
			byCurr[entry.Currency] = e
			return
		}
		cur.ReportedTurns += entry.ReportedTurns
		if cur.Overflow || entry.Overflow || cur.Total == nil || entry.Total == nil {
			cur.Overflow = true
			cur.Total = nil
			byCurr[entry.Currency] = cur
			return
		}
		next := *cur.Total + *entry.Total
		if math.IsInf(next, 0) || math.IsNaN(next) {
			cur.Overflow = true
			cur.Total = nil
		} else {
			cur.Total = &next
		}
		byCurr[entry.Currency] = cur
	}
	for _, e := range dst.ByCurrency {
		addEntry(e)
	}
	for _, e := range src.ByCurrency {
		addEntry(e)
	}
	if len(byCurr) > 0 {
		keys := make([]string, 0, len(byCurr))
		for k := range byCurr {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		out.ByCurrency = make([]store.CurrencyCost, 0, len(keys))
		for _, k := range keys {
			out.ByCurrency = append(out.ByCurrency, byCurr[k])
		}
	}
	return out
}

func mergeUsageMetrics(dst, src store.UsageMetrics) store.UsageMetrics {
	return store.UsageMetrics{
		ACPTurns:          dst.ACPTurns + src.ACPTurns,
		ModelCalls:        mergeUsageCounter(dst.ModelCalls, src.ModelCalls),
		InputTokens:       mergeUsageCounter(dst.InputTokens, src.InputTokens),
		OutputTokens:      mergeUsageCounter(dst.OutputTokens, src.OutputTokens),
		CachedReadTokens:  mergeUsageCounter(dst.CachedReadTokens, src.CachedReadTokens),
		CachedWriteTokens: mergeUsageCounter(dst.CachedWriteTokens, src.CachedWriteTokens),
		ThoughtTokens:     mergeUsageCounter(dst.ThoughtTokens, src.ThoughtTokens),
		TotalTokens:       mergeUsageCounter(dst.TotalTokens, src.TotalTokens),
		Cost:              mergeUsageCost(dst.Cost, src.Cost),
	}
}

func agentRoleLabelRU(role string) string {
	switch role {
	case domain.Coordinator:
		return "Координатор"
	case "developer":
		return "Разработчики"
	default:
		clean := SanitizeInline(role)
		if clean == "" {
			return "Неизвестная роль"
		}
		return clean
	}
}

func agentGroupRoleBadgeRU(role string) string {
	switch role {
	case domain.Coordinator:
		return "Координатор"
	case "developer":
		return "Разработчик"
	default:
		return agentRoleLabelRU(role)
	}
}

func aggregateRolesFromAgents(d *AgentCompareDetail) []roleAgentSummary {
	if d == nil || d.Agents == nil {
		return nil
	}
	rep := d.Agents
	var coherentMetrics *store.RequestMetricsReport
	if d.hasFreshAgents() && d.hasFreshMetrics() && !agentCompareSnapshotsDisagree(d) {
		coherentMetrics = d.Metrics
	}
	byRole := map[string]*roleAgentSummary{
		domain.Coordinator: {Role: domain.Coordinator, Label: agentRoleLabelRU(domain.Coordinator)},
		"developer":        {Role: "developer", Label: agentRoleLabelRU("developer")},
	}
	extraRoles := make([]string, 0)
	for _, g := range rep.Groups {
		r, exists := byRole[g.Key.Role]
		if !exists {
			r = &roleAgentSummary{Role: g.Key.Role, Label: agentRoleLabelRU(g.Key.Role)}
			byRole[g.Key.Role] = r
			extraRoles = append(extraRoles, g.Key.Role)
		}
		r.GroupCount++
		r.Effort = mergeRoleEffort(r.Effort, g.Effort)
		r.Reliability = mergeReliability(r.Reliability, g.Reliability)
		r.Usage = mergeUsageMetrics(r.Usage, g.Usage)
		if r.GroupCount == 1 {
			r.WallClockMS = cloneInt64Ptr(g.Effort.WallClockActiveMS)
		} else {
			r.WallClockMS = nil
		}
	}
	slices.Sort(extraRoles)
	order := append([]string{domain.Coordinator, "developer"}, extraRoles...)
	out := make([]roleAgentSummary, 0, len(order))
	for _, role := range order {
		r := byRole[role]
		if r.GroupCount == 0 {
			zero := int64(0)
			r.Effort.TotalMS = &zero
			r.Effort.SetupMS = &zero
			r.Effort.PromptMS = &zero
			r.WallClockMS = &zero
		} else if r.GroupCount > 1 && coherentMetrics != nil {
			if wc := coherentRoleWallClock(role, r.Effort, r.GroupCount, coherentMetrics); wc != nil {
				r.WallClockMS = wc
			}
		}
		out = append(out, *r)
	}
	return out
}

func coherentRoleWallClock(role string, agg store.EffortMetric, groupCount int, reqMetrics *store.RequestMetricsReport) *int64 {
	var ref store.EffortMetric
	switch role {
	case domain.Coordinator:
		ref = reqMetrics.Effort.Coordinator
	case "developer":
		ref = reqMetrics.Effort.Developer
	default:
		return nil
	}
	if ref.ClaimedTurns != agg.ClaimedTurns ||
		ref.OverlappingTurns != agg.OverlappingTurns ||
		ref.OpenTurns != agg.OpenTurns ||
		ref.KnownDurationTurns != agg.KnownDurationTurns ||
		ref.UnknownDurationTurns != agg.UnknownDurationTurns ||
		!durationSumMatchesTotal(agg.TotalMS, ref.TotalMS, groupCount) {
		return nil
	}
	if ref.WallClockActiveMS == nil || (agg.TotalMS != nil && *ref.WallClockActiveMS > *agg.TotalMS) {
		return nil
	}
	return cloneInt64Ptr(ref.WallClockActiveMS)
}
