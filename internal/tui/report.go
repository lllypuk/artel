package tui

import (
	"context"
	"fmt"
	"time"

	"github.com/lllypuk/artel/internal/store"
)

const maxDoneReportCache = 32

// RequestReportDetail holds the read-only "Время и ревью" breakdown for one
// selected request, keeping stats request and stats reviews states strictly
// independent so a review stats failure never hides the main request summary.
type RequestReportDetail struct {
	RequestID    string
	ProjectName  string
	RequestGoal  string
	Loaded       bool
	Metrics      *store.RequestMetricsReport
	MetricsError string
	MetricsStale bool
	Reviews      *store.RequestReviewsMetricsReport
	ReviewsError string
	ReviewsStale bool
}

// FetchRequestReportOptions controls caching and independent endpoint reads for
// the "Время и ревью" report view.
type FetchRequestReportOptions struct {
	Force            bool
	IncludeMetrics   bool
	IncludeReviews   bool
	PrevMetrics      *store.RequestMetricsReport
	PrevMetricsError string
	PrevMetricsStale bool
	PrevReviews      *store.RequestReviewsMetricsReport
	PrevReviewsError string
	PrevReviewsStale bool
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
	case "todo", "in_progress", "done", "not_created":
		return nil
	default:
		return fmt.Errorf("%w: invalid metrics request state", ErrUnavailable)
	}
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
// stats request and stats reviews endpoints independently, reusing the bounded
// cache for settled completed requests.
func (c *Client) FetchRequestReport(ctx context.Context, requestID, projectName, goal string) RequestReportDetail {
	return c.FetchRequestReportWithOptions(ctx, requestID, projectName, goal, FetchRequestReportOptions{
		IncludeMetrics: true,
		IncludeReviews: true,
	})
}

// FetchRequestReportWithOptions loads stats request and/or stats reviews
// independently while preserving already-loaded sections on partial retries.
func (c *Client) FetchRequestReportWithOptions(
	ctx context.Context,
	requestID, projectName, goal string,
	opts FetchRequestReportOptions,
) RequestReportDetail {
	if opts.Force {
		c.mu.Lock()
		delete(c.doneReportCache, requestID)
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
		if rep, err := c.RequestMetrics(ctx, requestID); err == nil {
			if vErr := validateRequestMetricsForReport(requestID, rep); vErr != nil {
				detail.MetricsError = formatLoadErrorRU(vErr)
			} else {
				detail.Metrics = &rep
			}
		} else {
			detail.MetricsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Metrics = cloneMetricsReport(opts.PrevMetrics)
		detail.MetricsError = opts.PrevMetricsError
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
		detail.MetricsStale = true
	}
	if detail.Reviews == nil && detail.ReviewsError != "" && prev.Reviews != nil {
		detail.Reviews = prev.Reviews
		detail.ReviewsStale = true
	}
	copyDetail := detail
	return &copyDetail
}
