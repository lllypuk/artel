package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lllypuk/artel/internal/store"
)

const maxDoneReportCache = 32

// RequestReportDetail holds the read-only "Время и ревью" breakdown for one
// selected request, keeping stats request and stats reviews states strictly
// independent so a review stats failure never hides the main request summary.
type RequestReportDetail struct {
	RequestID         string
	ProjectName       string
	RequestGoal       string
	Loaded            bool
	Metrics           *store.RequestMetricsReport
	MetricsError      string
	MetricsCardsError string
	MetricsStale      bool
	Reviews           *store.RequestReviewsMetricsReport
	ReviewsError      string
	ReviewsStale      bool
}

// FetchRequestReportOptions controls caching and independent endpoint reads for
// the "Время и ревью" report view.
type FetchRequestReportOptions struct {
	Force                 bool
	IncludeMetrics        bool
	IncludeReviews        bool
	PrevMetrics           *store.RequestMetricsReport
	PrevMetricsError      string
	PrevMetricsCardsError string
	PrevMetricsStale      bool
	PrevReviews           *store.RequestReviewsMetricsReport
	PrevReviewsError      string
	PrevReviewsStale      bool
}

func hasIntervalOpenTurns(intervals []store.RequestReviewACPInterval) bool {
	for _, iv := range intervals {
		if iv.Effort.Total.OpenTurns > 0 || iv.Reliability.OpenTurns > 0 {
			return true
		}
	}
	return false
}

func (d *RequestReportDetail) finalMetricsPending() bool {
	if d == nil || d.Metrics == nil {
		return false
	}
	if d.Reviews != nil && d.Reviews.RequestState == "done" && d.Metrics.Flow.State != "done" {
		return true
	}
	return d.Metrics.Flow.State == "done" &&
		(len(d.Metrics.Live.Running) != 0 || d.Metrics.Effort.Total.OpenTurns > 0 || d.Metrics.Reliability.OpenTurns > 0)
}

func (d *RequestReportDetail) finalReviewsPending() bool {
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

func (d *RequestReportDetail) finalReportPending() bool {
	return d.finalMetricsPending() || d.finalReviewsPending()
}

func isSettledDoneReport(d RequestReportDetail) bool {
	return d.Loaded &&
		d.Metrics != nil && d.MetricsError == "" && !d.MetricsStale &&
		d.Reviews != nil && d.ReviewsError == "" && !d.ReviewsStale &&
		d.Metrics.Flow.State == "done" &&
		d.Reviews.RequestState == "done" &&
		!d.finalReportPending()
}

func validateRequestMetricsForReport(requestID string, rep store.RequestMetricsReport) error {
	if _, err := time.Parse(time.RFC3339Nano, rep.Window.AsOf); err != nil {
		return fmt.Errorf("%w: invalid metrics timestamp", ErrUnavailable)
	}
	if rep.RequestID != requestID || !isCanonicalUUID(rep.ProjectID) {
		return fmt.Errorf("%w: incomplete metrics identity", ErrUnavailable)
	}
	switch rep.Flow.State {
	case "todo", "in_progress", "done", "not_created", "unknown":
		return nil
	default:
		return fmt.Errorf("%w: invalid metrics request state", ErrUnavailable)
	}
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func decodeJSONObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(bytes.TrimSpace(raw)) == 0 || isJSONNull(raw) {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func hasNonNullFields(obj map[string]json.RawMessage, keys ...string) bool {
	for _, k := range keys {
		v, ok := obj[k]
		if !ok || len(bytes.TrimSpace(v)) == 0 || isJSONNull(v) {
			return false
		}
	}
	return true
}

func hasValidEffortRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok && hasNonNullFields(obj, "claimed_turns", "overlapping_turns", "open_turns", "known_duration_turns", "unknown_duration_turns")
}

func hasValidRoleEffortRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(obj, "total", "coordinator", "developer") {
		return false
	}
	return hasValidEffortRaw(obj["total"]) && hasValidEffortRaw(obj["coordinator"]) && hasValidEffortRaw(obj["developer"])
}

func hasValidUsageRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(obj, "acp_turns", "total_tokens") {
		return false
	}
	tok, ok := decodeJSONObject(obj["total_tokens"])
	return ok && hasNonNullFields(tok, "overflow", "reported_turns", "missing_turns", "total_turns")
}

func hasValidReliabilityRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok && hasNonNullFields(obj, "open_turns", "automatic_setup_retries", "automatic_setup_requeues")
}

func hasValidRevmuxCounterRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok && hasNonNullFields(obj, "overflow", "reported_rounds", "missing_rounds", "total_rounds")
}

func validateRequestMetricsRaw(raw json.RawMessage) error {
	root, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(root, "project_id", "request_id", "window", "live", "flow", "effort", "waits", "quality", "autonomy", "reliability", "usage") {
		return fmt.Errorf("%w: incomplete metrics sections", ErrUnavailable)
	}
	win, ok := decodeJSONObject(root["window"])
	if !ok || !hasNonNullFields(win, "as_of") {
		return fmt.Errorf("%w: missing metrics window", ErrUnavailable)
	}
	flow, ok := decodeJSONObject(root["flow"])
	if !ok || !hasNonNullFields(flow, "state") {
		return fmt.Errorf("%w: missing metrics flow", ErrUnavailable)
	}
	waits, ok := decodeJSONObject(root["waits"])
	if !ok || !hasNonNullFields(waits, "owner_decision_wait_ms", "blocked_ms", "combined_human_wait_ms", "overlap_ms", "unknown_block_intervals") {
		return fmt.Errorf("%w: incomplete waits section", ErrUnavailable)
	}
	qual, ok := decodeJSONObject(root["quality"])
	if !ok || !hasNonNullFields(qual, "review_submissions", "review_returns", "rework_returns", "completed_cards", "reviewed_completed_cards", "unreviewed_completed_cards", "first_pass_accepted_cards") {
		return fmt.Errorf("%w: incomplete quality section", ErrUnavailable)
	}
	aut, ok := decodeJSONObject(root["autonomy"])
	if !ok || !hasNonNullFields(aut, "owner_decisions_asked", "owner_decisions_answered", "owner_decisions_open_at_end", "owner_messages", "confirmed_operational_recoveries", "other_owner_contact_messages") {
		return fmt.Errorf("%w: incomplete autonomy section", ErrUnavailable)
	}
	if !hasValidRoleEffortRaw(root["effort"]) || !hasValidReliabilityRaw(root["reliability"]) || !hasValidUsageRaw(root["usage"]) {
		return fmt.Errorf("%w: incomplete effort/reliability/usage section", ErrUnavailable)
	}
	return nil
}

func validateRequestReviewsRaw(raw json.RawMessage) error {
	root, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(root, "project_id", "request_id", "request_state", "review_required", "window", "revmux", "rounds", "acp") {
		return fmt.Errorf("%w: incomplete reviews sections", ErrUnavailable)
	}
	revmux, ok := decodeJSONObject(root["revmux"])
	if !ok || !hasNonNullFields(revmux, "total_rounds", "active_rounds", "duration_ms", "tokens", "daemon_duration_ms") {
		return fmt.Errorf("%w: incomplete revmux summary", ErrUnavailable)
	}
	if !hasValidRevmuxCounterRaw(revmux["duration_ms"]) || !hasValidRevmuxCounterRaw(revmux["tokens"]) || !hasValidRevmuxCounterRaw(revmux["daemon_duration_ms"]) {
		return fmt.Errorf("%w: incomplete revmux counters", ErrUnavailable)
	}
	if !hasValidReviewRoundsRaw(root["rounds"]) || !hasValidReviewACPRaw(root["acp"]) {
		return fmt.Errorf("%w: incomplete reviews rounds or acp", ErrUnavailable)
	}
	return nil
}

func hasValidReviewRoundsRaw(raw json.RawMessage) bool {
	if isJSONNull(raw) {
		return false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return false
	}
	for _, item := range items {
		obj, ok := decodeJSONObject(item)
		if !ok || !hasNonNullFields(obj, "review_id", "round", "cycle", "state", "queue_wait_ms", "revmux") {
			return false
		}
		tel, ok := decodeJSONObject(obj["revmux"])
		if !ok || !hasNonNullFields(tel, "status") {
			return false
		}
	}
	return true
}

func hasValidReviewACPRaw(raw json.RawMessage) bool {
	acpObj, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(acpObj, "totals", "intervals") {
		return false
	}
	totals, ok := decodeJSONObject(acpObj["totals"])
	if !ok || !hasNonNullFields(totals, "effort", "reliability", "usage") {
		return false
	}
	if !hasValidRoleEffortRaw(totals["effort"]) || !hasValidReliabilityRaw(totals["reliability"]) || !hasValidUsageRaw(totals["usage"]) {
		return false
	}
	var ivs []json.RawMessage
	if err := json.Unmarshal(acpObj["intervals"], &ivs); err != nil || ivs == nil {
		return false
	}
	for _, iv := range ivs {
		obj, ok := decodeJSONObject(iv)
		if !ok || !hasNonNullFields(obj, "kind", "effort", "reliability", "usage") {
			return false
		}
		if !hasValidRoleEffortRaw(obj["effort"]) || !hasValidReliabilityRaw(obj["reliability"]) || !hasValidUsageRaw(obj["usage"]) {
			return false
		}
	}
	return true
}

func cloneMetricsReport(m *store.RequestMetricsReport) *store.RequestMetricsReport {
	if m == nil {
		return nil
	}
	cp := *m
	if m.Flow.OpenElapsedMS != nil {
		v := *m.Flow.OpenElapsedMS
		cp.Flow.OpenElapsedMS = &v
	}
	if len(m.Live.Running) > 0 {
		cp.Live.Running = make([]store.LiveRunningItem, len(m.Live.Running))
		copy(cp.Live.Running, m.Live.Running)
		for i := range cp.Live.Running {
			if cp.Live.Running[i].ElapsedMS != nil {
				v := *cp.Live.Running[i].ElapsedMS
				cp.Live.Running[i].ElapsedMS = &v
			}
		}
	}
	cp.Cards = cloneRequestCardSummaries(m.Cards)
	return &cp
}

func cloneReviewsReport(r *store.RequestReviewsMetricsReport) *store.RequestReviewsMetricsReport {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

func (c *Client) cachedDoneRequestReport(requestID, projectName, goal string) (RequestReportDetail, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneReportCache == nil {
		return RequestReportDetail{}, false
	}
	d, ok := c.doneReportCache[requestID]
	if !ok {
		return RequestReportDetail{}, false
	}
	if projectName != "" {
		d.ProjectName = projectName
	}
	if goal != "" {
		d.RequestGoal = goal
	}
	d.Metrics = cloneMetricsReport(d.Metrics)
	d.Reviews = cloneReviewsReport(d.Reviews)
	return d, true
}

func (c *Client) storeDoneRequestReport(d RequestReportDetail) {
	if !isSettledDoneReport(d) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneReportCache == nil {
		c.doneReportCache = make(map[string]RequestReportDetail)
	}
	if len(c.doneReportCache) >= maxDoneReportCache {
		for k := range c.doneReportCache {
			delete(c.doneReportCache, k)
			break
		}
	}
	d.Metrics = cloneMetricsReport(d.Metrics)
	d.Reviews = cloneReviewsReport(d.Reviews)
	c.doneReportCache[d.RequestID] = d
}

// FetchRequestReport loads the read-only "Время и ревью" report from both
// GET /v1/stats/requests/{id} and GET /v1/stats/requests/{id}/reviews
// independently, reusing the bounded cache for settled completed requests.
func (c *Client) FetchRequestReport(ctx context.Context, requestID, projectName, goal string) RequestReportDetail {
	return c.FetchRequestReportWithOptions(ctx, requestID, projectName, goal, FetchRequestReportOptions{
		IncludeMetrics: true,
		IncludeReviews: true,
	})
}

// FetchRequestReportWithOptions loads stats request and/or stats reviews
// independently, validating required numeric sections on each read and
// preserving already-loaded sections on partial retries. When Force is false,
// a settled completed report is returned directly from the bounded cache; when
// Force is true, any cached entry is invalidated before querying the daemon.
func (c *Client) FetchRequestReportWithOptions(
	ctx context.Context,
	requestID, projectName, goal string,
	opts FetchRequestReportOptions,
) RequestReportDetail {
	if opts.Force {
		c.mu.Lock()
		delete(c.doneReportCache, requestID)
		delete(c.doneCardCompareCache, requestID)
		delete(c.doneAgentCompareCache, requestID)
		c.clearDoneCardHistoryForRequestLocked(requestID)
		c.mu.Unlock()
	} else if cached, ok := c.cachedDoneRequestReport(requestID, projectName, goal); ok {
		return cached
	}

	detail := RequestReportDetail{
		RequestID:   requestID,
		ProjectName: projectName,
		RequestGoal: goal,
		Loaded:      true,
	}

	if opts.IncludeMetrics {
		if rep, cardsErr, err := c.requestMetricsForReportInternal(ctx, requestID); err == nil {
			detail.Metrics = &rep
			if cardsErr != nil {
				detail.MetricsCardsError = formatLoadErrorRU(cardsErr)
			}
		} else {
			detail.MetricsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Metrics = cloneMetricsReport(opts.PrevMetrics)
		detail.MetricsError = opts.PrevMetricsError
		detail.MetricsCardsError = opts.PrevMetricsCardsError
		detail.MetricsStale = opts.PrevMetricsStale
	}

	if opts.IncludeReviews {
		if rev, err := c.RequestReviewsMetrics(ctx, requestID); err == nil {
			detail.Reviews = &rev
		} else {
			detail.ReviewsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Reviews = cloneReviewsReport(opts.PrevReviews)
		detail.ReviewsError = opts.PrevReviewsError
		detail.ReviewsStale = opts.PrevReviewsStale
	}

	c.storeDoneRequestReport(detail)
	return detail
}

func mergeRequestReportFrame(prev *RequestReportDetail, detail RequestReportDetail) *RequestReportDetail {
	if detail.ProjectName == "" {
		detail.ProjectName = prev.ProjectName
	}
	if detail.RequestGoal == "" {
		detail.RequestGoal = prev.RequestGoal
	}
	if detail.Metrics == nil && detail.MetricsError != "" && prev.Metrics != nil {
		detail.Metrics = prev.Metrics
		detail.MetricsCardsError = prev.MetricsCardsError
		detail.MetricsStale = true
	}
	if detail.Reviews == nil && detail.ReviewsError != "" && prev.Reviews != nil {
		detail.Reviews = prev.Reviews
		detail.ReviewsStale = true
	}
	copyDetail := detail
	return &copyDetail
}
