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

func hasValidAgentEffortRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok && hasNonNullFields(obj,
		"claimed_turns", "overlapping_turns", "open_turns",
		"known_duration_turns", "unknown_duration_turns",
		"setup_known_turns", "setup_unknown_turns",
		"prompt_known_turns", "prompt_unknown_turns",
	)
}

func hasValidAgentReliabilityRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok && hasNonNullFields(obj,
		"total_turns", "setup_only_attempts", "prompted_turns", "open_turns",
		"completed_turns", "stalled_turns", "failed_starts", "timeouts",
		"interruptions", "daemon_restart_interruptions", "released_turns", "blocked_turns",
		"automatic_setup_retries", "automatic_setup_requeues", "confirmed_owner_unblocks",
		"follow_up_turns_after_failure", "follow_up_after_setup_retry",
		"follow_up_after_auto_requeue", "follow_up_after_owner_unblock",
	)
}

func hasValidUsageCounterRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok && hasNonNullFields(obj, "overflow", "reported_turns", "missing_turns", "total_turns")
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
		if !ok || !hasNonNullFields(cObj, "currency", "overflow", "reported_turns") {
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
	if !ok || !hasNonNullFields(keyObj, "role") {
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
	if !ok || !hasNonNullFields(win, "as_of") {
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

func validateAgentMetricsReport(rep store.AgentMetricsReport) error {
	if _, err := time.Parse(time.RFC3339Nano, rep.Window.AsOf); err != nil {
		return fmt.Errorf("%w: invalid agent metrics timestamp", ErrUnavailable)
	}
	if rep.Groups == nil {
		return fmt.Errorf("%w: missing agent groups", ErrUnavailable)
	}
	for _, g := range rep.Groups {
		if strings.TrimSpace(g.Key.Role) == "" {
			return fmt.Errorf("%w: empty agent group role", ErrUnavailable)
		}
	}
	return nil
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

func (d *AgentCompareDetail) finalAgentsPending() bool {
	if d == nil || d.Agents == nil {
		return false
	}
	doneHint := d.RequestState == "done" ||
		(d.Metrics != nil && d.Metrics.Flow.State == "done") ||
		(d.Reviews != nil && d.Reviews.RequestState == "done")
	if !doneHint {
		return false
	}
	return d.Agents.Totals.Effort.OpenTurns > 0 ||
		d.Agents.Totals.Reliability.OpenTurns > 0 ||
		hasAgentGroupOpenTurns(d.Agents.Groups)
}

func (d *AgentCompareDetail) finalMetricsPending() bool {
	if d == nil || d.Metrics == nil {
		return false
	}
	if d.Reviews != nil && d.Reviews.RequestState == "done" && d.Metrics.Flow.State != "done" {
		return true
	}
	return d.Metrics.Flow.State == "done" &&
		(len(d.Metrics.Live.Running) != 0 || d.Metrics.Effort.Total.OpenTurns > 0 || d.Metrics.Reliability.OpenTurns > 0)
}

func (d *AgentCompareDetail) finalReviewsPending() bool {
	if d == nil || d.Reviews == nil {
		return false
	}
	if d.Metrics != nil && d.Metrics.Flow.State == "done" && d.Reviews.RequestState != "done" {
		return true
	}
	return d.Reviews.RequestState == "done" &&
		(d.Reviews.Revmux.ActiveRounds > 0 ||
			d.Reviews.ACP.Totals.Effort.Total.OpenTurns > 0 ||
			d.Reviews.ACP.Totals.Reliability.OpenTurns > 0 ||
			hasIntervalOpenTurns(d.Reviews.ACP.Intervals))
}

func agentCompareSnapshotsDisagree(d *AgentCompareDetail) bool {
	if d == nil || d.Agents == nil || d.Metrics == nil {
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

func addOptDurationMS(sum int64, p *int64) int64 {
	if p == nil || *p < 0 {
		return sum
	}
	return sum + *p
}

func mergeRoleEffort(dst, src store.EffortMetric) store.EffortMetric {
	dst.ClaimedTurns += src.ClaimedTurns
	dst.OverlappingTurns += src.OverlappingTurns
	dst.OpenTurns += src.OpenTurns
	dst.KnownDurationTurns += src.KnownDurationTurns
	dst.UnknownDurationTurns += src.UnknownDurationTurns
	dst.SetupKnownTurns += src.SetupKnownTurns
	dst.SetupUnknownTurns += src.SetupUnknownTurns
	dst.PromptKnownTurns += src.PromptKnownTurns
	dst.PromptUnknownTurns += src.PromptUnknownTurns

	if dst.KnownDurationTurns == 0 && dst.UnknownDurationTurns > 0 {
		dst.TotalMS = nil
	} else {
		v := addOptDurationMS(addOptDurationMS(0, dst.TotalMS), src.TotalMS)
		dst.TotalMS = &v
	}
	if dst.SetupKnownTurns == 0 && dst.SetupUnknownTurns > 0 {
		dst.SetupMS = nil
	} else {
		v := addOptDurationMS(addOptDurationMS(0, dst.SetupMS), src.SetupMS)
		dst.SetupMS = &v
	}
	if dst.PromptKnownTurns == 0 && dst.PromptUnknownTurns > 0 {
		dst.PromptMS = nil
	} else {
		v := addOptDurationMS(addOptDurationMS(0, dst.PromptMS), src.PromptMS)
		dst.PromptMS = &v
	}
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

func mergeUsageCounter(dst, src store.UsageCounter) store.UsageCounter {
	out := store.UsageCounter{
		Overflow:      dst.Overflow || src.Overflow,
		ReportedTurns: dst.ReportedTurns + src.ReportedTurns,
		MissingTurns:  dst.MissingTurns + src.MissingTurns,
		TotalTurns:    dst.TotalTurns + src.TotalTurns,
	}
	if out.Overflow || out.ReportedTurns == 0 {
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

func aggregateRolesFromAgents(rep *store.AgentMetricsReport, reqMetrics *store.RequestMetricsReport) []roleAgentSummary {
	if rep == nil {
		return nil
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
		} else if r.GroupCount > 1 && reqMetrics != nil {
			if wc := coherentRoleWallClock(role, r.Effort, reqMetrics); wc != nil {
				r.WallClockMS = wc
			}
		}
		out = append(out, *r)
	}
	return out
}

func coherentRoleWallClock(role string, agg store.EffortMetric, reqMetrics *store.RequestMetricsReport) *int64 {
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
		ref.KnownDurationTurns != agg.KnownDurationTurns ||
		ref.UnknownDurationTurns != agg.UnknownDurationTurns {
		return nil
	}
	return cloneInt64Ptr(ref.WallClockActiveMS)
}
