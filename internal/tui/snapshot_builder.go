package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// FetchOverview reads independently sampled pages and keeps the first page's
// timestamp. A later page can reflect work started after that timestamp.
func (c *Client) FetchOverview(ctx context.Context) (OverviewSnapshot, error) {
	return c.FetchOverviewWithClosed(ctx, "")
}

// FetchOverviewWithClosed reads independently sampled overview pages with an
// explicit closed-task filter ("recent" or "all").
func (c *Client) FetchOverviewWithClosed(ctx context.Context, closed string) (OverviewSnapshot, error) {
	activityFetchedAt := make(map[string]time.Time)
	rep, err := c.fetchOverviewPaginated(ctx, closed, activityFetchedAt)
	if err != nil {
		return OverviewSnapshot{}, err
	}
	snap := c.snapshotFromOverviewReport(rep)
	snap.ClosedMode = closed
	snap.activityFetchedAt = activityFetchedAt
	return snap, nil
}

const (
	maxOverviewPages          = 32
	maxOverviewAttentionPages = 64
	maxOverviewQuestionPages  = 32
)

func (c *Client) fetchOverviewPaginated(ctx context.Context, closed string, activityFetchedAt map[string]time.Time) (store.OverviewReport, error) {
	openLimit := store.DefaultOverviewOpenLimit
	queueLimit := store.DefaultOverviewQueueLimit
	doneLimit := store.DefaultOverviewDoneLimit
	questionLimit := store.DefaultOverviewQuestionLimit
	openAfter := ""
	pages := 0

	var merged store.OverviewReport
	seenOpen := make(map[string]bool)
	seenQueued := make(map[string]bool)
	seenQ := make(map[string]bool)
	seenBlk := make(map[string]bool)

	for {
		page, err := c.GetOverview(ctx, OverviewFetchParams{
			OpenLimit:     openLimit,
			QueueLimit:    queueLimit,
			DoneLimit:     doneLimit,
			QuestionLimit: questionLimit,
			OpenAfter:     openAfter,
			Closed:        closed,
		})
		if errors.Is(err, ErrResponseTooLarge) {
			nextOpen, nextQueue, nextDone, nextQ, shrunk := shrinkOverviewPageLimits(openLimit, queueLimit, doneLimit, questionLimit)
			if shrunk {
				openLimit, queueLimit, doneLimit, questionLimit = nextOpen, nextQueue, nextDone, nextQ
				continue
			}
			if pages > 0 {
				merged.OpenTruncated = true
				merged.AttentionTruncated = true
				merged.ActiveTruncated = true
				break
			}
			return store.OverviewReport{}, err
		}
		if err != nil {
			return store.OverviewReport{}, err
		}

		fetchedAt := time.Now()
		prevOpen := len(merged.OpenRequests)
		mergeOverviewPage(&merged, page, pages == 0, queueLimit == 0, doneLimit == 0, seenOpen, seenQueued, seenQ, seenBlk)
		// Each page supplies its own age_ms at sampling time. Keep the receipt
		// time of the page whose row survives deduplication.
		recordOverviewActivityReceipts(activityFetchedAt, merged.OpenRequests[prevOpen:], fetchedAt)
		pages++

		if !page.OpenTruncated || page.OpenNextAfter == "" {
			break
		}
		if page.OpenNextAfter == openAfter {
			merged.OpenTruncated = true
			merged.AttentionTruncated = true
			merged.ActiveTruncated = true
			break
		}
		needMorePriority := page.AttentionTruncated || page.ActiveTruncated
		if !needMorePriority && len(merged.OpenRequests) >= store.DefaultOverviewOpenLimit {
			break
		}
		if needMorePriority && pages >= maxOverviewAttentionPages {
			break
		}
		if !needMorePriority && pages >= maxOverviewPages {
			break
		}
		openAfter = page.OpenNextAfter
		queueLimit = 0
		doneLimit = 0
		questionLimit = 0
	}

	if merged.QuestionsTruncated && merged.QuestionNextAfter > 0 {
		if err := c.fetchOverviewQuestionPages(ctx, closed, &merged, seenQ); err != nil {
			return store.OverviewReport{}, err
		}
	}
	return merged, nil
}

func recordOverviewActivityReceipts(receipts map[string]time.Time, rows []store.OverviewOpenRequest, fetchedAt time.Time) {
	for _, row := range rows {
		if row.Running != nil && row.Running.LastActivity != nil {
			receipts[row.ID] = fetchedAt
		}
	}
}

func (c *Client) fetchOverviewQuestionPages(ctx context.Context, closed string, merged *store.OverviewReport, seenQ map[string]bool) error {
	qLimit := store.DefaultOverviewQuestionLimit
	qAfter := merged.QuestionNextAfter
	for pages := 0; pages < maxOverviewQuestionPages && merged.QuestionsTruncated && qAfter > 0; {
		page, err := c.GetOverview(ctx, OverviewFetchParams{
			OpenLimit:     1,
			QueueLimit:    0,
			DoneLimit:     0,
			QuestionLimit: qLimit,
			QuestionAfter: qAfter,
			Closed:        closed,
		})
		if errors.Is(err, ErrResponseTooLarge) {
			if qLimit > 1 {
				qLimit = max(1, qLimit/2)
				continue
			}
			merged.QuestionsTruncated = true
			return nil
		}
		if err != nil {
			return err
		}
		for _, q := range page.OpenQuestions {
			if !seenQ[q.DecisionID] {
				seenQ[q.DecisionID] = true
				merged.OpenQuestions = append(merged.OpenQuestions, q)
			}
		}
		merged.QuestionsTruncated = page.QuestionsTruncated
		merged.QuestionNextAfter = page.QuestionNextAfter
		if page.TotalOpenQuestions > merged.TotalOpenQuestions {
			merged.TotalOpenQuestions = page.TotalOpenQuestions
		}
		pages++
		if !page.QuestionsTruncated || page.QuestionNextAfter <= qAfter {
			if page.QuestionsTruncated && page.QuestionNextAfter <= qAfter {
				merged.QuestionsTruncated = true
			}
			return nil
		}
		qAfter = page.QuestionNextAfter
	}
	return nil
}

func shrinkOverviewPageLimits(openLimit, queueLimit, doneLimit, questionLimit int) (nextOpen, nextQueue, nextDone, nextQ int, shrunk bool) {
	nextOpen, nextQueue, nextDone, nextQ = openLimit, queueLimit, doneLimit, questionLimit
	if openLimit > 1 {
		nextOpen = max(1, openLimit/2)
		shrunk = true
	}
	if questionLimit > 1 {
		nextQ = max(1, questionLimit/2)
		shrunk = true
	}
	if queueLimit > 0 && (queueLimit > 10 || openLimit <= 10) {
		if queueLimit == 1 {
			nextQueue = 0
		} else {
			nextQueue = queueLimit / 2
		}
		shrunk = true
	}
	if doneLimit > 0 && (doneLimit > 10 || openLimit <= 10) {
		if doneLimit == 1 {
			nextDone = 0
		} else {
			nextDone = doneLimit / 2
		}
		shrunk = true
	}
	return nextOpen, nextQueue, nextDone, nextQ, shrunk
}

func mergeOverviewPage(
	merged *store.OverviewReport,
	page store.OverviewReport,
	firstPage, droppedQueue, droppedDone bool,
	seenOpen, seenQueued, seenQ, seenBlk map[string]bool,
) {
	if firstPage {
		merged.AsOf = page.AsOf
		merged.Projects = page.Projects
		merged.TotalOpenQuestions = page.TotalOpenQuestions
		merged.QuestionsTruncated = page.QuestionsTruncated
		merged.QuestionNextAfter = page.QuestionNextAfter
		merged.QueuedTruncated = page.QueuedTruncated
		merged.DoneRequests = page.DoneRequests
		merged.DoneTruncated = page.DoneTruncated
		for _, r := range page.QueuedRequests {
			if !seenQueued[r.ID] {
				seenQueued[r.ID] = true
				merged.QueuedRequests = append(merged.QueuedRequests, r)
			}
		}
		if droppedQueue {
			for _, p := range page.Projects {
				if p.OpenCount > 0 {
					merged.QueuedTruncated = true
					break
				}
			}
		}
		if droppedDone {
			for _, p := range page.Projects {
				if p.HasRequests {
					merged.DoneTruncated = true
					break
				}
			}
		}
	}
	for _, r := range page.OpenRequests {
		if !seenOpen[r.ID] {
			seenOpen[r.ID] = true
			merged.OpenRequests = append(merged.OpenRequests, r)
		}
	}
	for _, q := range page.OpenQuestions {
		if !seenQ[q.DecisionID] {
			seenQ[q.DecisionID] = true
			merged.OpenQuestions = append(merged.OpenQuestions, q)
		}
	}
	for _, b := range page.Blockers {
		key := b.RequestID + ":" + b.Participant
		if !seenBlk[key] {
			seenBlk[key] = true
			merged.Blockers = append(merged.Blockers, b)
		}
	}
	merged.OpenTruncated = page.OpenTruncated
	merged.AttentionTruncated = page.AttentionTruncated
	merged.ActiveTruncated = page.ActiveTruncated
	merged.OpenNextAfter = page.OpenNextAfter
}

func sortOverview(snap *OverviewSnapshot) {
	slices.SortFunc(snap.Attention, func(a, b AttentionItem) int {
		if a.Kind != b.Kind {
			if a.Kind == AttentionQuestion {
				return -1
			}
			return 1
		}
		ea := int64(-1)
		eb := int64(-1)
		if a.ElapsedMS != nil {
			ea = *a.ElapsedMS
		}
		if b.ElapsedMS != nil {
			eb = *b.ElapsedMS
		}
		if ea != eb {
			if ea > eb {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Key, b.Key)
	})

	sortReqRows := func(rows []RequestRow, newestFirst bool) {
		slices.SortFunc(rows, func(a, b RequestRow) int {
			if !newestFirst && a.Priority != b.Priority {
				return a.Priority - b.Priority
			}
			if a.CreatedAt != b.CreatedAt {
				if newestFirst {
					return strings.Compare(b.CreatedAt, a.CreatedAt)
				}
				return strings.Compare(a.CreatedAt, b.CreatedAt)
			}
			return strings.Compare(a.RequestID, b.RequestID)
		})
	}
	sortReqRows(snap.ActiveRequests, false)
	sortReqRows(snap.QueuedRequests, false)
	sortReqRows(snap.DoneRequests, true)
}

// FetchAttentionDetail loads full on-demand details for a selected question or blocker
// (used on explicit user open and manual 'r' refresh).
func (c *Client) FetchAttentionDetail(ctx context.Context, item AttentionItem) AttentionDetail {
	return c.fetchAttentionDetail(ctx, item, true)
}

// FetchAttentionDetailAuto refreshes an open attention detail on automatic ticks
// without re-scanning full RequestMetrics history when live blocker state is
// already supplied by GET /v1/overview.
func (c *Client) FetchAttentionDetailAuto(ctx context.Context, item AttentionItem) AttentionDetail {
	return c.fetchAttentionDetail(ctx, item, item.BlockSource == "")
}

func (c *Client) fetchAttentionDetail(ctx context.Context, item AttentionItem, includeMetrics bool) AttentionDetail {
	detail := AttentionDetail{
		Item:   item,
		Loaded: true,
	}
	if item.Kind == AttentionQuestion {
		return c.fetchQuestionDetail(ctx, item, false, false)
	}

	return c.fetchBlockerDetail(ctx, detail, includeMetrics)
}

func (c *Client) fetchQuestionDetail(ctx context.Context, item AttentionItem, closedExternal, lookupParent bool) AttentionDetail {
	detail := AttentionDetail{Item: item, Loaded: true, requestClosedExternal: closedExternal}
	if lookupParent {
		req, err := c.GetRequest(ctx, item.RequestID)
		if err != nil {
			detail.LoadError = "Не удалось прочитать состояние запроса: " + formatLoadErrorRU(err)
			return detail
		}
		if req.ID != item.RequestID {
			detail.LoadError = "Получено состояние другого запроса"
			return detail
		}
		detail.requestClosedExternal = req.State == domain.RequestClosedExternal || req.State == domain.RequestPlanRejected
	}

	dec, clipped, err := c.FindDecisionBounded(ctx, item.RequestID, item.DecisionID)
	if err != nil {
		detail.LoadError = formatLoadErrorRU(err)
		return detail
	}
	detail.HistoryClipped = clipped
	switch {
	case dec != nil:
		redacted := c.redactDecision(*dec)
		detail.Decision = &redacted
		detail.Resolved = strings.TrimSpace(redacted.Choice) != ""
		detail.decisionCheckedAfterClosure = detail.requestClosedExternal
	case clipped:
		detail.ScanningHistory = true
	default:
		detail.LoadError = "Вопрос не найден в списке решений запроса"
	}
	return detail
}

func (c *Client) fetchBlockerDetail(ctx context.Context, detail AttentionDetail, includeMetrics bool) AttentionDetail {
	item := detail.Item
	if includeMetrics {
		if rep, err := c.RequestMetrics(ctx, item.RequestID); err == nil {
			stillBlocked := false
			for _, b := range rep.Live.Blocked {
				if b.Participant == item.Participant {
					stillBlocked = true
					applyLiveBlockerRefresh(&detail.Item, b, c.secret())
					break
				}
			}
			if !stillBlocked {
				detail.blockerCleared = true
				detail.Resolved = true
			}
		} else {
			detail.LoadError = formatLoadErrorRU(err)
		}
	}

	if reviews, clipped, err := c.ListReviewsBounded(ctx, item.RequestID); err == nil {
		if clipped {
			detail.HistoryClipped = true
		} else if len(reviews) > 0 {
			rv := reviews[len(reviews)-1]
			rv.StopReason = RedactSecret(rv.StopReason, c.secret())
			detail.LatestReview = &rv
		}
	} else {
		detail.ReviewFailed = true
	}

	resolvedSource, reviewID := resolveBlockerTarget(
		detail.Item.Participant,
		detail.Item.BlockSource,
		detail.Item.Since,
		detail.Item.Review,
		detail.LatestReview,
		hasACPBlockerMetadata(detail.Item.Blocker),
	)
	if resolvedSource == domain.RequestBlockSourceReview && detail.LatestReview != nil && detail.Item.BlockSource != domain.RequestBlockSourceReview {
		detail.Item.BlockSource = domain.RequestBlockSourceReview
		detail.Item.BlockerKind = blockerKindRU("review_" + string(detail.LatestReview.State))
		if rvTime, ok := reviewTimestamp(detail.LatestReview); ok {
			detail.Item.Since = rvTime.Format(time.RFC3339Nano)
		}
	}

	if msgs, caughtUp, err := c.FetchChannelNoticesBounded(ctx, item.RequestID); err == nil {
		if caughtUp {
			detail.ChannelNotice = latestArteldNotice(msgs, detail.Item.Participant, reviewID, resolvedSource, detail.Item.Since, c.secret())
		} else {
			detail.ChannelTruncated = true
			detail.HistoryClipped = true
		}
	} else {
		detail.ChannelFailed = true
	}
	return detail
}

func applyLiveBlockerRefresh(item *AttentionItem, b store.LiveBlockedItem, secret string) {
	bc := b.Blocker
	bc.StopReason = redactStringPtr(b.Blocker.StopReason, secret)
	acpSince := derefString(b.BlockedSince)
	switch item.BlockSource {
	case domain.RequestBlockSourceReview:
		// Only supersede a known review blocker if a newer ACP turn blocked after that review.
		acpT, okACP := parseRFC3339Time(acpSince)
		revT, okRev := overviewReviewTimestamp(item.Review)
		if !okACP || !okRev || !acpT.After(revT) {
			return
		}
		item.BlockSource = domain.RequestBlockSourceACP
		item.Review = nil
	case domain.RequestBlockSourceAcceptanceCheck:
		if strings.HasPrefix(b.Blocker.Kind, "acceptance_check_") {
			item.Blocker = &bc
			item.BlockerKind = blockerKindRU(b.Blocker.Kind)
			item.ElapsedMS = b.ElapsedMS
			if acpSince != "" {
				item.Since = acpSince
			}
			return
		}
		// Preserve Overview acceptance-check metadata unless a newer verified ACP turn superseded it.
		acpT, okACP := parseRFC3339Time(acpSince)
		accT, okAcc := parseRFC3339Time(item.Since)
		if !hasACPBlockerMetadata(&b.Blocker) || !okACP || !okAcc || !acpT.After(accT) {
			return
		}
		item.BlockSource = domain.RequestBlockSourceACP
		item.Review = nil
	}
	item.Blocker = &bc
	item.BlockerKind = blockerKindRU(b.Blocker.Kind)
	item.ElapsedMS = b.ElapsedMS
	item.Since = acpSince
}

const maxDoneDetailCache = 32

func requestDetailHasOpenTurn(m *store.RequestMetricsReport) bool {
	return m != nil && (len(m.Live.Running) > 0 || m.Effort.Total.OpenTurns > 0 || m.Reliability.OpenTurns > 0)
}

// The coordinator may close a request before its final ACP usage is recorded.
func (d *RequestDetail) finalMetricsPending() bool {
	return d.Request != nil && domain.IsRequestClosed(d.Request.State) &&
		(d.Metrics == nil || d.Metrics.Flow.State != d.Request.State || requestDetailHasOpenTurn(d.Metrics))
}

func isImmutableDoneRequestDetail(d RequestDetail) bool {
	return d.Loaded && d.LoadError == "" && d.RefreshError == "" &&
		!d.MetricsFailed && !d.CardsFailed && !d.DecisionsFailed && !d.ReviewsFailed && !d.ChannelFailed &&
		d.Request != nil && domain.IsRequestClosed(d.Request.State) && !d.finalMetricsPending() && !d.ChannelTruncated
}

func (c *Client) cachedDoneRequestDetail(requestID, projectName string) (RequestDetail, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneRequestCache == nil {
		return RequestDetail{}, false
	}
	d, ok := c.doneRequestCache[requestID]
	if !ok {
		return RequestDetail{}, false
	}
	if projectName != "" {
		d.ProjectName = projectName
	}
	if d.Metrics != nil {
		mCopy := *d.Metrics
		d.Metrics = &mCopy
	}
	return d, true
}

func (c *Client) storeDoneRequestDetail(d RequestDetail) {
	if !isImmutableDoneRequestDetail(d) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneRequestCache == nil {
		c.doneRequestCache = make(map[string]RequestDetail)
	}
	if len(c.doneRequestCache) >= maxDoneDetailCache {
		for k := range c.doneRequestCache {
			delete(c.doneRequestCache, k)
			break
		}
	}
	// Never freeze mutable post-done delivery state in doneRequestCache (#632).
	d.DeliveryStage = ""
	if d.Request != nil {
		rCopy := *d.Request
		rCopy.DeliveryStage = ""
		d.Request = &rCopy
	}
	c.doneRequestCache[d.RequestID] = d
}

// FetchRequestDetailOptions controls caching and whether historical RequestMetrics
// is re-queried during a request detail refresh.
type FetchRequestDetailOptions struct {
	Force             bool
	IncludeMetrics    bool
	PrevMetrics       *store.RequestMetricsReport
	PrevMetricsFailed bool
}

// FetchRequestDetail loads full on-demand details for one request (cards, decisions,
// metrics, summary), returning the cached immutable result for completed requests.
func (c *Client) FetchRequestDetail(ctx context.Context, requestID, projectName string) RequestDetail {
	return c.FetchRequestDetailWithOptions(ctx, requestID, projectName, FetchRequestDetailOptions{
		IncludeMetrics: true,
	})
}

// FetchRequestDetailForce bypasses the completed-request cache (used on manual 'r').
func (c *Client) FetchRequestDetailForce(ctx context.Context, requestID, projectName string) RequestDetail {
	return c.FetchRequestDetailWithOptions(ctx, requestID, projectName, FetchRequestDetailOptions{
		Force:          true,
		IncludeMetrics: true,
	})
}

// A child-only retry can be the first read to see completion. Never promote
// metrics from before the transition into the completed-request cache.
func (opts FetchRequestDetailOptions) shouldFetchMetrics(req *domain.Request) bool {
	return opts.IncludeMetrics || (req != nil && domain.IsRequestClosed(req.State) && !opts.PrevMetricsFailed &&
		opts.PrevMetrics != nil && opts.PrevMetrics.Flow.State != req.State)
}

func (c *Client) populateRequestDetailMetrics(ctx context.Context, requestID string, detail *RequestDetail, opts FetchRequestDetailOptions) {
	switch {
	case opts.shouldFetchMetrics(detail.Request):
		startedAt := time.Now()
		if rep, err := c.RequestMetrics(ctx, requestID); err == nil {
			detail.Metrics = &rep
			detail.metricsStartedAt = startedAt
		} else {
			detail.MetricsFailed = true
		}
	case opts.PrevMetrics != nil:
		mCopy := *opts.PrevMetrics
		detail.Metrics = &mCopy
		detail.MetricsFailed = opts.PrevMetricsFailed
	default:
		detail.MetricsFailed = true
	}
}

// FetchRequestDetailWithOptions fetches bounded request detail endpoints and
// optionally preserves previously loaded RequestMetrics so partial child retries
// or channel catch-up only re-scan history when crossing into completion.
func (c *Client) FetchRequestDetailWithOptions(ctx context.Context, requestID, projectName string, opts FetchRequestDetailOptions) RequestDetail {
	if opts.Force {
		// If a manual refresh fails, the next retry must reach the daemon.
		c.mu.Lock()
		delete(c.doneRequestCache, requestID)
		c.mu.Unlock()
	} else if cached, ok := c.cachedDoneRequestDetail(requestID, projectName); ok {
		if cached.Request != nil && cached.Request.State == "done" {
			if freshReq, err := c.GetRequest(ctx, requestID); err == nil {
				redacted := c.redactRequest(freshReq)
				cached.DeliveryStage = redacted.DeliveryStage
			}
		}
		return cached
	}
	detail := RequestDetail{
		RequestID:   requestID,
		ProjectName: projectName,
		Loaded:      true,
	}
	req, err := c.GetRequest(ctx, requestID)
	if err != nil {
		detail.LoadError = formatLoadErrorRU(err)
		return detail
	}
	redactedReq := c.redactRequest(req)
	detail.Request = &redactedReq
	detail.DeliveryStage = redactedReq.DeliveryStage

	c.populateRequestDetailMetrics(ctx, requestID, &detail, opts)
	if cards, clipped, err := c.ListCardsBounded(ctx, requestID); err == nil {
		for i := range cards {
			cards[i].Title = RedactSecret(cards[i].Title, c.secret())
		}
		detail.Cards = cards
		if clipped {
			detail.HistoryClipped = true
		}
	} else {
		detail.CardsFailed = true
	}
	if decs, clipped, err := c.ListDecisionsBounded(ctx, requestID); err == nil {
		for i := range decs {
			decs[i] = c.redactDecision(decs[i])
		}
		detail.Decisions = decs
		if clipped {
			detail.HistoryClipped = true
		}
	} else {
		detail.DecisionsFailed = true
	}
	if reviews, clipped, err := c.ListReviewsBounded(ctx, requestID); err == nil {
		for i := range reviews {
			reviews[i].StopReason = RedactSecret(reviews[i].StopReason, c.secret())
		}
		if clipped {
			// A prefix of ascending history cannot identify the latest review.
			detail.HistoryClipped = true
		} else {
			detail.Reviews = reviews
		}
	} else {
		detail.ReviewsFailed = true
	}
	hasBlock := detail.Metrics != nil && len(detail.Metrics.Live.Blocked) > 0
	if hasBlock {
		if msgs, caughtUp, err := c.FetchChannelNoticesBounded(ctx, requestID); err == nil {
			if caughtUp {
				populateRequestBlockerNotices(&detail, msgs, c.secret())
			} else {
				detail.ChannelTruncated = true
				detail.HistoryClipped = true
			}
		} else {
			detail.ChannelFailed = true
		}
	}
	c.storeDoneRequestDetail(detail)
	return detail
}

func populateRequestBlockerNotices(detail *RequestDetail, msgs []domain.ChannelMessage, secret string) {
	if detail.Metrics == nil || len(detail.Metrics.Live.Blocked) == 0 {
		return
	}
	cardTitles := make(map[string]string, len(detail.Cards))
	for _, card := range detail.Cards {
		cardTitles[card.ID] = SanitizeInline(RedactSecret(card.Title, secret))
	}
	var latestRev *domain.RequestReview
	if len(detail.Reviews) > 0 {
		rv := detail.Reviews[len(detail.Reviews)-1]
		latestRev = &rv
	}
	for _, b := range detail.Metrics.Live.Blocked {
		blockedSince := derefString(b.BlockedSince)
		knownSrc := ""
		if strings.HasPrefix(b.Blocker.Kind, "acceptance_check_") {
			knownSrc = domain.RequestBlockSourceAcceptanceCheck
		}
		src, revID := resolveBlockerTarget(b.Participant, knownSrc, blockedSince, nil, latestRev, hasACPBlockerMetadata(&b.Blocker))
		notice := latestArteldNotice(msgs, b.Participant, revID, src, blockedSince, secret)
		kind := blockerKindRU(b.Blocker.Kind)
		if src == domain.RequestBlockSourceReview && latestRev != nil {
			kind = blockerKindRU("review_" + string(latestRev.State))
		}
		detail.BlockerNotices = append(detail.BlockerNotices, RequestBlockerNotice{
			Participant: b.Participant,
			Role:        roleLabelRU(b.Role),
			CardTitle:   cardTitles[derefString(b.CardID)],
			BlockSource: src,
			BlockerKind: kind,
			Notice:      notice,
		})
	}
}

func parseRFC3339Time(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func reviewTimestamp(rv *domain.RequestReview) (time.Time, bool) {
	if rv == nil {
		return time.Time{}, false
	}
	if rv.FinishedAt != "" {
		return parseRFC3339Time(rv.FinishedAt)
	}
	return parseRFC3339Time(rv.CreatedAt)
}

func overviewReviewTimestamp(rv *store.OverviewReview) (time.Time, bool) {
	if rv == nil {
		return time.Time{}, false
	}
	if rv.FinishedAt != "" {
		return parseRFC3339Time(rv.FinishedAt)
	}
	return parseRFC3339Time(rv.CreatedAt)
}

func hasACPBlockerMetadata(b *store.LiveBlocker) bool {
	if b == nil {
		return false
	}
	return b.Outcome != nil || b.FailureKind != nil || b.TurnPhase != nil
}

func isReviewNotBeforeBlock(rv *domain.RequestReview, blockedSince string, hasACPMeta bool) bool {
	if rv == nil || !domain.ValidRequestBlockReviewState(string(rv.State)) {
		return false
	}
	rvTime, okRev := reviewTimestamp(rv)
	if !okRev {
		return false
	}
	if blockedSince == "" {
		return !hasACPMeta
	}
	blkTime, okBlk := parseRFC3339Time(blockedSince)
	if !okBlk {
		return false
	}
	return !rvTime.Before(blkTime)
}

// resolveBlockerTarget determines the effective block source and review ID for
// channel-notice matching. Only coordinator blockers can be linked to a review,
// and only when the review is confirmed to be the current blocking cause (not an
// older degraded/failed review superseded by a newer ACP turn block).
func resolveBlockerTarget(
	participant, knownSource, blockedSince string,
	itemReview *store.OverviewReview,
	latestReview *domain.RequestReview,
	hasACPMeta bool,
) (source, reviewID string) {
	if participant != domain.Coordinator {
		return domain.RequestBlockSourceACP, ""
	}
	switch knownSource {
	case domain.RequestBlockSourceAcceptanceCheck:
		return domain.RequestBlockSourceAcceptanceCheck, ""
	case domain.RequestBlockSourceReview:
		if latestReview != nil && domain.ValidRequestBlockReviewState(string(latestReview.State)) {
			if itemReview == nil {
				return domain.RequestBlockSourceReview, latestReview.ID
			}
			if lt, okL := reviewTimestamp(latestReview); okL {
				if it, okI := overviewReviewTimestamp(itemReview); !okI || !lt.Before(it) {
					return domain.RequestBlockSourceReview, latestReview.ID
				}
			}
		}
		if itemReview != nil {
			return domain.RequestBlockSourceReview, itemReview.ID
		}
		return domain.RequestBlockSourceReview, ""
	case domain.RequestBlockSourceACP:
		if latestReview != nil && domain.ValidRequestBlockReviewState(string(latestReview.State)) {
			rvTime, okR := reviewTimestamp(latestReview)
			blkTime, okB := parseRFC3339Time(blockedSince)
			if okR && okB && rvTime.After(blkTime) {
				return domain.RequestBlockSourceReview, latestReview.ID
			}
		}
		return domain.RequestBlockSourceACP, ""
	default:
		if isReviewNotBeforeBlock(latestReview, blockedSince, hasACPMeta) {
			return domain.RequestBlockSourceReview, latestReview.ID
		}
		return domain.RequestBlockSourceACP, ""
	}
}

func isACPNoticeForOtherParticipant(clean, participant string) bool {
	if participant == "" {
		return false
	}
	rest, ok := strings.CutPrefix(clean, "ACP assignment ")
	if !ok {
		return false
	}
	target, _, _ := strings.Cut(rest, " ")
	return target != "" && target != participant
}

func isReviewChannelNotice(clean string) bool {
	return strings.Contains(clean, "Request review round ")
}

func isAcceptanceCheckChannelNotice(clean string) bool {
	return strings.HasPrefix(clean, "Required acceptance checks ") ||
		strings.HasPrefix(clean, "Owner waived blocking infrastructure checks ")
}

// latestArteldNotice selects the most relevant recent arteld channel notice
// strictly scoped to the active blocker's source, participant, review ID, and
// block time so an older review notice or another participant's ACP block never
// overrides the current cause (bugs+impl-1 / adversarial-4).
func latestArteldNotice(msgs []domain.ChannelMessage, participant, reviewID, blockSource, blockedSince, secret string) string {
	blkTime, hasBlkTime := parseRFC3339Time(blockedSince)
	if blockSource == domain.RequestBlockSourceAcceptanceCheck {
		return latestAcceptanceCheckArteldNotice(msgs, blkTime, hasBlkTime, secret)
	}
	if blockSource == domain.RequestBlockSourceReview {
		return latestReviewArteldNotice(msgs, reviewID, blkTime, hasBlkTime, secret)
	}
	if blockSource == domain.RequestBlockSourceACP {
		return latestACPArteldNotice(msgs, participant, blkTime, hasBlkTime, secret)
	}
	return latestUnknownSourceArteldNotice(msgs, participant, blkTime, hasBlkTime, secret)
}

func latestAcceptanceCheckArteldNotice(msgs []domain.ChannelMessage, blkTime time.Time, hasBlkTime bool, secret string) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Author != "arteld" {
			continue
		}
		clean := SanitizeMultiline(RedactSecret(m.Text, secret))
		if clean == "" || !isAcceptanceCheckChannelNotice(clean) {
			continue
		}
		if hasBlkTime {
			if msgTime, ok := parseRFC3339Time(m.CreatedAt); ok && msgTime.Before(blkTime.Add(-2*time.Second)) {
				continue
			}
		}
		return clean
	}
	return ""
}

func latestReviewArteldNotice(msgs []domain.ChannelMessage, reviewID string, blkTime time.Time, hasBlkTime bool, secret string) string {
	var fallback string
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Author != "arteld" {
			continue
		}
		clean := SanitizeMultiline(RedactSecret(m.Text, secret))
		if clean == "" || !isReviewChannelNotice(clean) {
			continue
		}
		if reviewID != "" && strings.Contains(clean, reviewID) {
			return clean
		}
		if fallback == "" {
			if msgTime, ok := parseRFC3339Time(m.CreatedAt); !hasBlkTime || !ok || !msgTime.Before(blkTime.Add(-2*time.Second)) {
				fallback = clean
			}
		}
	}
	return fallback
}

func latestACPArteldNotice(msgs []domain.ChannelMessage, participant string, blkTime time.Time, hasBlkTime bool, secret string) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Author != "arteld" {
			continue
		}
		clean := SanitizeMultiline(RedactSecret(m.Text, secret))
		if clean == "" || isReviewChannelNotice(clean) || isAcceptanceCheckChannelNotice(clean) || isACPNoticeForOtherParticipant(clean, participant) {
			continue
		}
		if hasBlkTime {
			if msgTime, ok := parseRFC3339Time(m.CreatedAt); ok && msgTime.Before(blkTime.Add(-2*time.Second)) {
				continue
			}
		}
		if participant == "" || strings.Contains(clean, participant) {
			return clean
		}
	}
	return ""
}

func latestUnknownSourceArteldNotice(msgs []domain.ChannelMessage, participant string, blkTime time.Time, hasBlkTime bool, secret string) string {
	var newestUnscoped string
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Author != "arteld" {
			continue
		}
		clean := SanitizeMultiline(RedactSecret(m.Text, secret))
		if clean == "" || isACPNoticeForOtherParticipant(clean, participant) {
			continue
		}
		if newestUnscoped == "" {
			newestUnscoped = clean
		}
		if isReviewChannelNotice(clean) {
			if participant == domain.Coordinator && strings.Contains(clean, "blocked") {
				if msgTime, ok := parseRFC3339Time(m.CreatedAt); !hasBlkTime || (ok && !msgTime.Before(blkTime)) {
					return clean
				}
			}
			continue
		}
		if participant != "" && strings.Contains(clean, participant) {
			if hasBlkTime {
				if msgTime, ok := parseRFC3339Time(m.CreatedAt); ok && msgTime.Before(blkTime.Add(-2*time.Second)) {
					continue
				}
			}
			return clean
		}
	}
	if participant == "" {
		return newestUnscoped
	}
	return ""
}

func formatLoadErrorRU(err error) string {
	switch {
	case errors.Is(err, ErrUnauthorized):
		return "Ошибка авторизации (HTTP 401): проверьте --token-file"
	case errors.Is(err, ErrNotFound):
		return "Запись не найдена на сервере (HTTP 404)"
	default:
		return "Не удалось загрузить данные с arteld"
	}
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func formatAgentSpec(role string, adapter, model *string) string {
	r := roleLabelRU(role)
	ad := SanitizeInline(derefString(adapter))
	mo := SanitizeInline(derefString(model))
	switch {
	case ad != "" && mo != "":
		return fmt.Sprintf("%s · %s/%s", r, ad, mo)
	case mo != "":
		return fmt.Sprintf("%s · %s", r, mo)
	case ad != "":
		return fmt.Sprintf("%s · %s", r, ad)
	case r != "":
		return r
	default:
		return "—"
	}
}

func roleLabelRU(role string) string {
	switch role {
	case domain.Coordinator:
		return "коорд"
	case "developer":
		return "разраб"
	case "orchestrator":
		return "система"
	case domain.RequestOwner:
		return "владелец"
	default:
		if isCanonicalUUID(role) {
			return "разраб " + ShortID(role)
		}
		s := SanitizeInline(role)
		if s == "" {
			return "агент"
		}
		return s
	}
}

func cardStageRU(stage string) string {
	switch stage {
	case "planned":
		return "запланирована"
	case "development":
		return "разработка"
	case "review":
		return "ревью"
	case "testing":
		return "проверка"
	case "pull_request":
		return "PR"
	case "release":
		return "релиз"
	case "done":
		return "готова"
	case "unknown":
		return "неизвестно"
	case "not_created":
		return "не создана"
	default:
		return SanitizeInline(stage)
	}
}

func requestStateRU(state string) string {
	switch state {
	case "todo":
		return "в очереди"
	case "in_progress":
		return "в работе"
	case "done":
		return "завершён"
	case domain.RequestClosedExternal:
		return "закрыт владельцем после внешнего завершения"
	case domain.RequestPlanRejected:
		return "отклонён владельцем на согласовании плана"
	case "unknown":
		return "неизвестно"
	case "not_created":
		return "не создан"
	default:
		return SanitizeInline(state)
	}
}

func blockerKindRU(kind string) string {
	switch kind {
	case "timeout":
		return "таймаут хода агента"
	case "setup_failure":
		return "ошибка подготовки адаптера"
	case "stalled":
		return "агент завис без прогресса"
	case "turn_interrupted":
		return "ход прерван"
	case "daemon_restart":
		return "перезапуск демона во время хода"
	case "assignment_blocked":
		return "назначение заблокировано"
	case "review_failed":
		return "ревью: блокирующие замечания или лимит раундов"
	case "review_degraded":
		return "ревью: неполный отчёт источников"
	case "review_error":
		return "ревью: ошибка выполнения revmux"
	case "review_interrupted":
		return "ревью: прервано"
	case "acceptance_check_unavailable":
		return "приёмка: проверяющий недоступен"
	case "acceptance_check_timed_out":
		return "приёмка: таймаут проверки"
	case "acceptance_check_interrupted":
		return "приёмка: проверка прервана"
	case "acceptance_check_error":
		return "приёмка: ошибка выполнения проверки"
	case "acceptance_check_failed":
		return "приёмка: проверка не пройдена"
	case "acceptance_check_blocked":
		return "приёмка: заблокировано обязательной проверкой"
	default:
		s := SanitizeInline(kind)
		if s == "" {
			return "блокировка"
		}
		return s
	}
}

func reviewStateRU(state domain.RequestReviewState) string {
	switch state {
	case domain.RequestReviewPending:
		return "в очереди"
	case domain.RequestReviewRunning:
		return "выполняется"
	case domain.RequestReviewPassed:
		return "пройдено"
	case domain.RequestReviewFailed:
		return "есть замечания"
	case domain.RequestReviewDegraded:
		return "неполный отчёт"
	case domain.RequestReviewError:
		return "ошибка ревью"
	case domain.RequestReviewInterrupted:
		return "ревью прервано"
	default:
		return SanitizeInline(string(state))
	}
}
