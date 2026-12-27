package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const maxDoneReportCache = 32

// ReportQuestionMark retains only the identity and recorded timestamps of one
// request decision for the «Время и ревью» timeline. Question text, scope,
// options, recommendation, choice, and the answering participant are
// deliberately not retained, so the report can neither render dialogue content
// nor attribute an answer to a person or a review round.
type ReportQuestionMark struct {
	ID         string
	AskedAt    string
	AnsweredAt string
	// Answered mirrors the daemon's rule (a recorded choice) and never implies
	// that a human answered.
	Answered bool
}

// RequestReportDetail holds the read-only "Время и ревью" breakdown for one
// selected request, keeping stats request, stats reviews, and the bounded
// decision history strictly independent so a failure in one section never
// hides or fabricates data for the others.
type RequestReportDetail struct {
	RequestID              string
	ProjectName            string
	RequestGoal            string
	Loaded                 bool
	Metrics                *store.RequestMetricsReport
	MetricsError           string
	MetricsCardsError      string
	MetricsAcceptanceError string
	MetricsAgentsError     string
	MetricsStale           bool
	Reviews                *store.RequestReviewsMetricsReport
	ReviewsError           string
	ReviewsStale           bool
	Questions              []ReportQuestionMark
	QuestionsLoaded        bool
	QuestionsError         string
	QuestionsStale         bool
	QuestionsClipped       bool
	// QuestionsAsOf is the stats request snapshot that preceded the questions
	// read. The wait of an open question is measured against it and never
	// against a later snapshot: when a questions refresh fails, the question
	// may already have been answered. It is empty when no snapshot preceded
	// the read; the wait of an open question then stays unknown.
	QuestionsAsOf string
}

// FetchRequestReportOptions controls caching and independent endpoint reads for
// the "Время и ревью" report view.
type FetchRequestReportOptions struct {
	Force                      bool
	IncludeMetrics             bool
	IncludeReviews             bool
	IncludeQuestions           bool
	PrevMetrics                *store.RequestMetricsReport
	PrevMetricsError           string
	PrevMetricsCardsError      string
	PrevMetricsAcceptanceError string
	PrevMetricsAgentsError     string
	PrevMetricsStale           bool
	PrevReviews                *store.RequestReviewsMetricsReport
	PrevReviewsError           string
	PrevReviewsStale           bool
	PrevQuestions              []ReportQuestionMark
	PrevQuestionsLoaded        bool
	PrevQuestionsError         string
	PrevQuestionsStale         bool
	PrevQuestionsClipped       bool
	PrevQuestionsAsOf          string
}

func cloneQuestionMarks(src []ReportQuestionMark) []ReportQuestionMark {
	if src == nil {
		return nil
	}
	return append([]ReportQuestionMark(nil), src...)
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

// isSettledDoneReport reports whether every section of a completed request's
// report is final. A report whose question history is unloaded, failed, or
// stale is never cached, otherwise reopening it would keep showing an
// unloaded or outdated question timeline. The questions must also belong to
// the same snapshot as the summary, so the cached report never presents waits
// of an older question list against a newer total.
func isSettledDoneReport(d RequestReportDetail) bool {
	return d.Loaded &&
		d.Metrics != nil && d.MetricsError == "" && !d.MetricsStale &&
		d.Reviews != nil && d.ReviewsError == "" && !d.ReviewsStale &&
		d.QuestionsLoaded && d.QuestionsError == "" && !d.QuestionsStale &&
		d.QuestionsAsOf == d.Metrics.Window.AsOf &&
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
	case "todo", "in_progress", "done", domain.RequestClosedExternal, domain.RequestPlanRejected, "not_created", "unknown":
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

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneExternalCompletion(ec *domain.ExternalCompletion) *domain.ExternalCompletion {
	if ec == nil {
		return nil
	}
	cp := *ec
	return &cp
}

func cloneMetricsReport(m *store.RequestMetricsReport) *store.RequestMetricsReport {
	if m == nil {
		return nil
	}
	cp := *m
	cp.Window.From = cloneStringPtr(m.Window.From)
	cp.Window.To = cloneStringPtr(m.Window.To)
	cp.Live = cloneLiveMetrics(m.Live)
	cp.Flow.StartedAt = cloneStringPtr(m.Flow.StartedAt)
	cp.Flow.CompletedAt = cloneStringPtr(m.Flow.CompletedAt)
	cp.Flow.ExternalClosedAt = cloneStringPtr(m.Flow.ExternalClosedAt)
	cp.Flow.RejectedAt = cloneStringPtr(m.Flow.RejectedAt)
	cp.Flow.LeadTimeMS = cloneInt64Ptr(m.Flow.LeadTimeMS)
	cp.Flow.OpenElapsedMS = cloneInt64Ptr(m.Flow.OpenElapsedMS)
	cp.Flow.QueueTimeTotalMS = cloneInt64Ptr(m.Flow.QueueTimeTotalMS)
	cp.Flow.QueueTimeInPeriodMS = cloneInt64Ptr(m.Flow.QueueTimeInPeriodMS)
	cp.Flow.CardsBacklog.ByStage = cloneStringIntMap(m.Flow.CardsBacklog.ByStage)
	cp.Effort.Total = cloneEffortMetric(m.Effort.Total)
	cp.Effort.Coordinator = cloneEffortMetric(m.Effort.Coordinator)
	cp.Effort.Developer = cloneEffortMetric(m.Effort.Developer)
	cp.Quality.FirstPassAcceptanceRate = cloneFloat64Ptr(m.Quality.FirstPassAcceptanceRate)
	cp.Quality.AvgIterationsPerReviewedCard = cloneFloat64Ptr(m.Quality.AvgIterationsPerReviewedCard)
	cp.Autonomy.CompletedWithoutRecordedOwnerHelp = cloneBoolPtr(m.Autonomy.CompletedWithoutRecordedOwnerHelp)
	cp.Autonomy.DecisionFree = cloneBoolPtr(m.Autonomy.DecisionFree)
	cp.Autonomy.ConfirmedRecoveryFree = cloneBoolPtr(m.Autonomy.ConfirmedRecoveryFree)
	cp.ExternalCompletion = cloneExternalCompletion(m.ExternalCompletion)
	cp.Reliability = cloneReliabilityMetrics(m.Reliability)
	cp.Usage = cloneUsageMetrics(m.Usage)
	cp.Cards = cloneRequestCardSummaries(m.Cards)
	cp.Agents = cloneAgentGroupStats(m.Agents)
	return &cp
}

func cloneRevmuxCounter(c store.RevmuxCounter) store.RevmuxCounter {
	c.Total = cloneInt64Ptr(c.Total)
	return c
}

func cloneRoleEffortSummary(e store.RoleEffortSummary) store.RoleEffortSummary {
	e.Total = cloneEffortMetric(e.Total)
	e.Coordinator = cloneEffortMetric(e.Coordinator)
	e.Developer = cloneEffortMetric(e.Developer)
	return e
}

func cloneReviewsReport(r *store.RequestReviewsMetricsReport) *store.RequestReviewsMetricsReport {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Window.From = cloneStringPtr(r.Window.From)
	cp.Window.To = cloneStringPtr(r.Window.To)
	cp.Revmux.ByState = cloneStringIntMap(r.Revmux.ByState)
	cp.Revmux.ByTelemetryStatus = cloneStringIntMap(r.Revmux.ByTelemetryStatus)
	cp.Revmux.DurationMS = cloneRevmuxCounter(r.Revmux.DurationMS)
	cp.Revmux.Tokens = cloneRevmuxCounter(r.Revmux.Tokens)
	cp.Revmux.DaemonDurationMS = cloneRevmuxCounter(r.Revmux.DaemonDurationMS)
	if r.Rounds != nil {
		rounds := make([]store.RequestReviewRoundMetrics, len(r.Rounds))
		for i, rd := range r.Rounds {
			rd.RetryOf = cloneStringPtr(rd.RetryOf)
			rd.ExitCode = cloneIntPtr(rd.ExitCode)
			rd.GatePassed = cloneBoolPtr(rd.GatePassed)
			rd.GatingCount = cloneIntPtr(rd.GatingCount)
			rd.Degraded = cloneBoolPtr(rd.Degraded)
			if rd.Sources != nil {
				src := *rd.Sources
				rd.Sources = &src
			}
			rd.StartedAt = cloneStringPtr(rd.StartedAt)
			rd.FinishedAt = cloneStringPtr(rd.FinishedAt)
			rd.DaemonDurationMS = cloneInt64Ptr(rd.DaemonDurationMS)
			rd.Revmux.DurationMS = cloneInt64Ptr(rd.Revmux.DurationMS)
			rd.Revmux.Tokens = cloneInt64Ptr(rd.Revmux.Tokens)
			rd.Revmux.RevmuxStartedAt = cloneStringPtr(rd.Revmux.RevmuxStartedAt)
			rd.Revmux.RevmuxFinishedAt = cloneStringPtr(rd.Revmux.RevmuxFinishedAt)
			rd.Revmux.RecordedAt = cloneStringPtr(rd.Revmux.RecordedAt)
			rounds[i] = rd
		}
		cp.Rounds = rounds
	}
	cp.ACP.Totals.Effort = cloneRoleEffortSummary(r.ACP.Totals.Effort)
	cp.ACP.Totals.Reliability = cloneReliabilityMetrics(r.ACP.Totals.Reliability)
	cp.ACP.Totals.Usage = cloneUsageMetrics(r.ACP.Totals.Usage)
	if r.ACP.Intervals != nil {
		ivs := make([]store.RequestReviewACPInterval, len(r.ACP.Intervals))
		for i, iv := range r.ACP.Intervals {
			iv.Window.From = cloneStringPtr(iv.Window.From)
			iv.Window.To = cloneStringPtr(iv.Window.To)
			iv.Round = cloneIntPtr(iv.Round)
			iv.ReviewID = cloneStringPtr(iv.ReviewID)
			iv.AfterRound = cloneIntPtr(iv.AfterRound)
			iv.AfterReviewID = cloneStringPtr(iv.AfterReviewID)
			iv.BeforeRound = cloneIntPtr(iv.BeforeRound)
			iv.BeforeReviewID = cloneStringPtr(iv.BeforeReviewID)
			iv.Effort = cloneRoleEffortSummary(iv.Effort)
			iv.Reliability = cloneReliabilityMetrics(iv.Reliability)
			iv.Usage = cloneUsageMetrics(iv.Usage)
			ivs[i] = iv
		}
		cp.ACP.Intervals = ivs
	}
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
	d.Questions = cloneQuestionMarks(d.Questions)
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
	d.Questions = cloneQuestionMarks(d.Questions)
	c.doneReportCache[d.RequestID] = d
}

// reportQuestionMarks loads the bounded decision history of one request and
// reduces every record to identity and timestamps. A clipped history is
// reported to the caller so the timeline can mark itself incomplete instead of
// presenting a prefix as the whole story.
func (c *Client) reportQuestionMarks(ctx context.Context, requestID string) ([]ReportQuestionMark, bool, error) {
	decs, clipped, err := c.ListDecisionsBounded(ctx, requestID)
	if err != nil {
		return nil, false, err
	}
	sec := c.secret()
	marks := make([]ReportQuestionMark, 0, len(decs))
	for _, dec := range decs {
		marks = append(marks, ReportQuestionMark{
			ID:         RedactSecret(dec.ID, sec),
			AskedAt:    dec.CreatedAt,
			AnsweredAt: dec.AnsweredAt,
			Answered:   dec.Choice != "",
		})
	}
	return marks, clipped, nil
}

// FetchRequestReport loads the read-only "Время и ревью" report from
// GET /v1/stats/requests/{id}, GET /acp/v1/requests/{id}/decisions, and
// GET /v1/stats/requests/{id}/reviews independently, reusing the bounded cache
// for settled completed requests.
func (c *Client) FetchRequestReport(ctx context.Context, requestID, projectName, goal string) RequestReportDetail {
	return c.FetchRequestReportWithOptions(ctx, requestID, projectName, goal, FetchRequestReportOptions{
		IncludeMetrics:   true,
		IncludeReviews:   true,
		IncludeQuestions: true,
	})
}

// FetchRequestReportWithOptions loads stats request, the bounded decision
// history, and/or stats reviews independently, validating required numeric
// sections on each read and preserving already-loaded sections on partial
// retries. When Force is false, a settled completed report is returned
// directly from the bounded cache; when Force is true, any cached entry is
// invalidated before querying the daemon.
func (c *Client) FetchRequestReportWithOptions(
	ctx context.Context,
	requestID, projectName, goal string,
	opts FetchRequestReportOptions,
) RequestReportDetail {
	if opts.Force {
		c.invalidateRequestCaches(requestID)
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
		if res, err := c.requestMetricsForReportInternal(ctx, requestID); err == nil {
			detail.Metrics = &res.rep
			if res.cardsErr != nil {
				detail.MetricsCardsError = formatLoadErrorRU(res.cardsErr)
			}
			if res.acceptanceErr != nil {
				detail.MetricsAcceptanceError = formatLoadErrorRU(res.acceptanceErr)
			}
			if res.agentsErr != nil {
				detail.MetricsAgentsError = formatLoadErrorRU(res.agentsErr)
			}
		} else {
			detail.MetricsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Metrics = cloneMetricsReport(opts.PrevMetrics)
		detail.MetricsError = opts.PrevMetricsError
		detail.MetricsCardsError = opts.PrevMetricsCardsError
		detail.MetricsAcceptanceError = opts.PrevMetricsAcceptanceError
		detail.MetricsAgentsError = opts.PrevMetricsAgentsError
		detail.MetricsStale = opts.PrevMetricsStale
	}

	// Questions explain the decision wait of stats request, so they are read
	// right after it to keep the two snapshots as close as possible.
	if opts.IncludeQuestions {
		if marks, clipped, err := c.reportQuestionMarks(ctx, requestID); err == nil {
			detail.Questions = marks
			detail.QuestionsLoaded = true
			detail.QuestionsClipped = clipped
		} else {
			detail.QuestionsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Questions = cloneQuestionMarks(opts.PrevQuestions)
		detail.QuestionsLoaded = opts.PrevQuestionsLoaded
		detail.QuestionsError = opts.PrevQuestionsError
		detail.QuestionsStale = opts.PrevQuestionsStale
		detail.QuestionsClipped = opts.PrevQuestionsClipped
		detail.QuestionsAsOf = opts.PrevQuestionsAsOf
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

	if opts.IncludeQuestions && detail.QuestionsLoaded && detail.Metrics != nil {
		// Only the stats request snapshot precedes the decisions read, so only
		// it may date the open questions. The reviews fallback is read after
		// the decisions and would extend their wait; without a preceding
		// snapshot the wait of an open question stays unknown.
		detail.QuestionsAsOf = detail.Metrics.Window.AsOf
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
		detail.MetricsAcceptanceError = prev.MetricsAcceptanceError
		detail.MetricsAgentsError = prev.MetricsAgentsError
		detail.MetricsStale = true
	}
	if detail.Reviews == nil && detail.ReviewsError != "" && prev.Reviews != nil {
		detail.Reviews = prev.Reviews
		detail.ReviewsStale = true
	}
	if !detail.QuestionsLoaded && detail.QuestionsError != "" && prev.QuestionsLoaded {
		detail.Questions = cloneQuestionMarks(prev.Questions)
		detail.QuestionsLoaded = true
		detail.QuestionsClipped = prev.QuestionsClipped
		detail.QuestionsStale = true
		// The retained questions keep the snapshot they were read with, so
		// the wait of an open question is not extended to the newer metrics.
		detail.QuestionsAsOf = prev.QuestionsAsOf
	}
	copyDetail := detail
	return &copyDetail
}
