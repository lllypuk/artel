package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type projectFetchResult struct {
	project          app.ProjectSummary
	metrics          *store.ProjectMetricsReport
	requests         []domain.Request
	historyTruncated bool
	metricsFailed    bool
	err              error
}

type pendingRequestItem struct {
	req     domain.Request
	running []store.LiveRunningItem
	queued  []store.LiveQueuedItem
	blocked []store.LiveBlockedItem
	waiting []store.LiveOwnerWaitItem
	pName   string
	active  bool
}

// FetchOverview loads a bounded, consistent read-only overview across all active projects.
// It uses GET /v1/overview with size-limit backoff and cursor pagination so valid
// multi-megabyte payloads never cause permanent disconnection, and falls back to
// per-project bounded reads only when talking to an older server returning HTTP 404.
func (c *Client) FetchOverview(ctx context.Context) (OverviewSnapshot, error) {
	rep, err := c.fetchOverviewPaginated(ctx)
	if err == nil {
		return c.snapshotFromOverviewReport(rep), nil
	}
	if !errors.Is(err, ErrNotFound) {
		return OverviewSnapshot{}, err
	}
	return c.fetchOverviewLegacy(ctx)
}

const (
	maxOverviewPages          = 32
	maxOverviewAttentionPages = 64
	maxOverviewQuestionPages  = 32
)

func (c *Client) fetchOverviewPaginated(ctx context.Context) (store.OverviewReport, error) {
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

		mergeOverviewPage(&merged, page, pages == 0, queueLimit == 0, doneLimit == 0, seenOpen, seenQueued, seenQ, seenBlk)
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
		if err := c.fetchOverviewQuestionPages(ctx, &merged, seenQ); err != nil {
			return store.OverviewReport{}, err
		}
	}
	return merged, nil
}

func (c *Client) fetchOverviewQuestionPages(ctx context.Context, merged *store.OverviewReport, seenQ map[string]bool) error {
	qLimit := store.DefaultOverviewQuestionLimit
	qAfter := merged.QuestionNextAfter
	for pages := 0; pages < maxOverviewQuestionPages && merged.QuestionsTruncated && qAfter > 0; {
		page, err := c.GetOverview(ctx, OverviewFetchParams{
			OpenLimit:     1,
			QueueLimit:    0,
			DoneLimit:     0,
			QuestionLimit: qLimit,
			QuestionAfter: qAfter,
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

func (c *Client) fetchOverviewLegacy(ctx context.Context) (OverviewSnapshot, error) {
	projects, err := c.ListProjects(ctx)
	if err != nil {
		return OverviewSnapshot{}, err
	}
	activeProjects := make([]app.ProjectSummary, 0, len(projects))
	for _, p := range projects {
		if !p.Archived {
			activeProjects = append(activeProjects, p)
		}
	}
	slices.SortFunc(activeProjects, func(a, b app.ProjectSummary) int {
		na := strings.ToLower(c.redactInline(a.Name))
		nb := strings.ToLower(c.redactInline(b.Name))
		if na != nb {
			return strings.Compare(na, nb)
		}
		return strings.Compare(a.ID, b.ID)
	})

	results, fatalErr := c.fetchProjectsParallel(ctx, activeProjects)
	if fatalErr != nil {
		return OverviewSnapshot{}, fatalErr
	}
	return c.assembleOverview(ctx, results), nil
}

func (c *Client) fetchProjectsParallel(ctx context.Context, projects []app.ProjectSummary) ([]projectFetchResult, error) {
	results := make([]projectFetchResult, len(projects))
	if len(projects) == 0 {
		return results, nil
	}
	sem := make(chan struct{}, projectFetchWorkers)
	var wg sync.WaitGroup
	for i, proj := range projects {
		wg.Add(1)
		go func(idx int, p app.ProjectSummary) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = projectFetchResult{project: p, err: ctx.Err()}
				return
			}
			results[idx] = c.fetchOneProject(ctx, p)
		}(i, proj)
	}
	wg.Wait()

	for _, r := range results {
		if errors.Is(r.err, ErrUnauthorized) || errors.Is(r.err, context.Canceled) {
			return nil, r.err
		}
	}
	return results, nil
}

func (c *Client) fetchOneProject(ctx context.Context, proj app.ProjectSummary) projectFetchResult {
	res := projectFetchResult{project: proj}
	reqs, truncated, reqErr := c.ListRequestsBounded(ctx, proj.ID)
	if reqErr != nil {
		res.err = reqErr
		return res
	}
	res.requests = reqs
	res.historyTruncated = truncated

	metrics, mErr := c.ProjectMetrics(ctx, proj.ID)
	if mErr != nil {
		if errors.Is(mErr, ErrUnauthorized) || errors.Is(mErr, context.Canceled) {
			res.err = mErr
			return res
		}
		res.metricsFailed = true
		return res
	}
	res.metrics = &metrics

	if truncated {
		var missingLive bool
		res.requests, missingLive = c.ensureLiveRequestsPresent(ctx, res.requests, metrics.Live)
		if missingLive {
			res.metricsFailed = true
		}
	}
	return res
}

func (c *Client) ensureLiveRequestsPresent(ctx context.Context, reqs []domain.Request, live store.LiveMetrics) ([]domain.Request, bool) {
	have := make(map[string]bool, len(reqs))
	for _, r := range reqs {
		have[r.ID] = true
	}
	needed := collectLiveRequestIDs(live)
	anyFailed := false
	for _, id := range needed {
		if have[id] {
			continue
		}
		r, err := c.GetRequest(ctx, id)
		if err == nil {
			reqs = append(reqs, r)
			have[id] = true
		} else {
			anyFailed = true
		}
	}
	return reqs, anyFailed
}

func collectLiveRequestIDs(live store.LiveMetrics) []string {
	seen := make(map[string]struct{})
	var ids []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, x := range live.Running {
		add(x.RequestID)
	}
	for _, x := range live.WaitingForOwner {
		add(x.RequestID)
	}
	for _, x := range live.Blocked {
		add(x.RequestID)
	}
	for _, x := range live.Queued {
		add(x.RequestID)
	}
	return ids
}

func (c *Client) assembleOverview(ctx context.Context, results []projectFetchResult) OverviewSnapshot {
	snap := OverviewSnapshot{
		FetchedAt:                time.Now(),
		Projects:                 make([]ProjectOverview, 0, len(results)),
		FailedProjectIDs:         make(map[string]bool),
		RequestsFailedProjectIDs: make(map[string]bool),
	}
	var openItems []pendingRequestItem

	for _, r := range results {
		pName := c.redactInline(r.project.Name)
		if pName == "" {
			pName = ShortID(r.project.ID)
		}
		if r.err != nil {
			snap.IncompleteMetrics = true
			snap.AttentionUncertain = true
			snap.FailedProjectIDs[r.project.ID] = true
			snap.RequestsFailedProjectIDs[r.project.ID] = true
			snap.PartialWarnings = append(snap.PartialWarnings, fmt.Sprintf("%s: список запросов недоступен", pName))
			snap.Projects = append(snap.Projects, ProjectOverview{
				ID:             r.project.ID,
				Name:           pName,
				ReviewMode:     string(r.project.ReviewMode),
				MetricsFailed:  true,
				RequestsFailed: true,
			})
			continue
		}
		if r.historyTruncated {
			snap.HistoryTruncated = true
		}
		if r.metricsFailed {
			snap.IncompleteMetrics = true
			snap.AttentionUncertain = true
			snap.FailedProjectIDs[r.project.ID] = true
			snap.PartialWarnings = append(snap.PartialWarnings, fmt.Sprintf("%s: метрики/внимание недоступны", pName))
		}
		if r.metrics != nil && snap.ServerAsOf == "" {
			snap.ServerAsOf = r.metrics.Window.AsOf
		}
		openItems = append(openItems, c.collectProjectPhaseA(ctx, r, pName, &snap)...)
	}

	c.populateOpenRequestRows(ctx, openItems, &snap)
	sortOverview(&snap)
	return snap
}

func (c *Client) collectProjectPhaseA(
	ctx context.Context,
	r projectFetchResult,
	pName string,
	snap *OverviewSnapshot,
) []pendingRequestItem {
	reqByID := make(map[string]domain.Request, len(r.requests))
	for _, req := range r.requests {
		reqByID[req.ID] = req
	}
	po := ProjectOverview{
		ID:            r.project.ID,
		Name:          pName,
		ReviewMode:    string(r.project.ReviewMode),
		MetricsFailed: r.metricsFailed,
		Empty:         len(r.requests) == 0,
	}

	live := store.LiveMetrics{}
	if r.metrics != nil {
		live = r.metrics.Live
	}
	runningByReq, queuedByReq, blockedByReq, waitByReq := indexLiveByRequest(live)

	for _, w := range live.WaitingForOwner {
		item := c.buildQuestionAttention(ctx, pName, reqByID[w.RequestID], w)
		snap.Attention = append(snap.Attention, item)
		snap.TotalQuestions++
		po.QuestionCount++
	}
	for _, b := range live.Blocked {
		item := c.buildBlockerAttention(ctx, pName, reqByID[b.RequestID], b)
		snap.Attention = append(snap.Attention, item)
		snap.TotalBlockers++
		po.BlockerCount++
	}

	var open []pendingRequestItem
	for _, req := range r.requests {
		if req.State == "done" {
			row := c.buildRequestRow(ctx, pName, req, nil, nil, nil, nil, nil, false)
			snap.DoneRequests = append(snap.DoneRequests, row)
			po.DoneCount++
			continue
		}
		run := runningByReq[req.ID]
		que := queuedByReq[req.ID]
		blk := blockedByReq[req.ID]
		wt := waitByReq[req.ID]
		isActive := req.State != "todo" || len(run) > 0 || len(blk) > 0 || len(wt) > 0
		if isActive {
			po.ActiveCount++
		} else {
			po.QueuedCount++
		}
		open = append(open, pendingRequestItem{
			req:     req,
			running: run,
			queued:  que,
			blocked: blk,
			waiting: wt,
			pName:   pName,
			active:  isActive,
		})
	}
	snap.Projects = append(snap.Projects, po)
	return open
}

func (c *Client) populateOpenRequestRows(ctx context.Context, items []pendingRequestItem, snap *OverviewSnapshot) {
	var activeItems, queuedItems []pendingRequestItem
	for _, it := range items {
		if it.active {
			activeItems = append(activeItems, it)
		} else {
			queuedItems = append(queuedItems, it)
		}
	}
	// Stable deterministic order across projects so rotation covers every active request fairly.
	sortPendingItems(activeItems)
	sortPendingItems(queuedItems)

	budget := maxLiveRequestMetrics
	metricsByReq, skipped := c.fetchPrioritizedMetrics(ctx, activeItems, queuedItems, budget)
	if skipped > 0 {
		snap.MetricsSkippedCount = skipped
		snap.IncompleteMetrics = true
		snap.PartialWarnings = append(snap.PartialWarnings, fmt.Sprintf("лимит метрик за цикл: пропущено %d активн.", skipped))
	}

	for _, it := range activeItems {
		res := metricsByReq[it.req.ID]
		row := c.buildRequestRow(ctx, it.pName, it.req, it.running, it.queued, it.blocked, it.waiting, res.report, res.incomplete)
		if row.TokensIncomplete || row.DurationIncomplete {
			snap.IncompleteMetrics = true
		}
		snap.ActiveRequests = append(snap.ActiveRequests, row)
	}
	for _, it := range queuedItems {
		res := metricsByReq[it.req.ID]
		row := c.buildRequestRow(ctx, it.pName, it.req, it.running, it.queued, it.blocked, it.waiting, res.report, res.incomplete)
		snap.QueuedRequests = append(snap.QueuedRequests, row)
	}
}

type metricsFetchOutcome struct {
	report     *store.RequestMetricsReport
	incomplete bool
}

func sortPendingItems(items []pendingRequestItem) {
	slices.SortFunc(items, func(a, b pendingRequestItem) int {
		_, pa := classifyRequestDisplayState(a.req.State, a.running, a.queued, a.blocked, a.waiting)
		_, pb := classifyRequestDisplayState(b.req.State, b.running, b.queued, b.blocked, b.waiting)
		if pa != pb {
			return pa - pb
		}
		if a.req.CreatedAt != b.req.CreatedAt {
			return strings.Compare(a.req.CreatedAt, b.req.CreatedAt)
		}
		return strings.Compare(a.req.ID, b.req.ID)
	})
}

func (c *Client) fetchPrioritizedMetrics(
	ctx context.Context,
	activeItems, queuedItems []pendingRequestItem,
	budget int,
) (map[string]metricsFetchOutcome, int) {
	out := make(map[string]metricsFetchOutcome, len(activeItems)+len(queuedItems))
	skippedActive := 0

	// Active requests ALWAYS get priority over queued (todo) requests.
	// When active requests exceed budget, rotate start index so none starve permanently.
	activeStart := c.nextMetricsRotation(len(activeItems), budget)
	for offset := 0; offset < len(activeItems); offset++ {
		it := activeItems[(activeStart+offset)%len(activeItems)]
		if budget > 0 {
			budget--
			if m, err := c.RequestMetrics(ctx, it.req.ID); err == nil {
				c.setRequestMetricsCache(it.req.ID, m)
				out[it.req.ID] = metricsFetchOutcome{report: &m}
				continue
			}
			if cached, ok := c.cachedRequestMetrics(it.req.ID); ok {
				out[it.req.ID] = metricsFetchOutcome{report: &cached, incomplete: true}
			} else {
				out[it.req.ID] = metricsFetchOutcome{incomplete: true}
			}
			continue
		}
		skippedActive++
		if cached, ok := c.cachedRequestMetrics(it.req.ID); ok {
			out[it.req.ID] = metricsFetchOutcome{report: &cached, incomplete: true}
		} else {
			out[it.req.ID] = metricsFetchOutcome{incomplete: true}
		}
	}

	// Only spend leftover budget on queued (todo) requests after all active requests.
	for _, it := range queuedItems {
		if budget <= 0 {
			break
		}
		budget--
		if m, err := c.RequestMetrics(ctx, it.req.ID); err == nil {
			c.setRequestMetricsCache(it.req.ID, m)
			out[it.req.ID] = metricsFetchOutcome{report: &m}
		}
	}
	return out, skippedActive
}

func indexLiveByRequest(live store.LiveMetrics) (
	running map[string][]store.LiveRunningItem,
	queued map[string][]store.LiveQueuedItem,
	blocked map[string][]store.LiveBlockedItem,
	waiting map[string][]store.LiveOwnerWaitItem,
) {
	running = make(map[string][]store.LiveRunningItem)
	queued = make(map[string][]store.LiveQueuedItem)
	blocked = make(map[string][]store.LiveBlockedItem)
	waiting = make(map[string][]store.LiveOwnerWaitItem)
	for _, x := range live.Running {
		running[x.RequestID] = append(running[x.RequestID], x)
	}
	for _, x := range live.Queued {
		queued[x.RequestID] = append(queued[x.RequestID], x)
	}
	for _, x := range live.Blocked {
		blocked[x.RequestID] = append(blocked[x.RequestID], x)
	}
	for _, x := range live.WaitingForOwner {
		waiting[x.RequestID] = append(waiting[x.RequestID], x)
	}
	return running, queued, blocked, waiting
}

func (c *Client) resolveCardTitle(ctx context.Context, requestID string, cardID *string) string {
	if cardID == nil || *cardID == "" {
		return ""
	}
	if title, ok := c.cachedCardTitle(requestID, *cardID); ok {
		return c.redactInline(title)
	}
	card, err := c.GetCard(ctx, requestID, *cardID)
	if err != nil || card.Title == "" {
		return "карточка " + ShortID(*cardID)
	}
	return c.redactInline(card.Title)
}

func (c *Client) resolveDecisionPreview(ctx context.Context, requestID, decisionID string) string {
	if d, ok := c.cachedDecision(requestID, decisionID); ok && d.Question != "" {
		return c.redactInline(d.Question)
	}
	dec, _, err := c.FindDecisionBounded(ctx, requestID, decisionID)
	if err != nil || dec == nil {
		return ""
	}
	return c.redactInline(dec.Question)
}

func (c *Client) buildQuestionAttention(ctx context.Context, projectName string, req domain.Request, w store.LiveOwnerWaitItem) AttentionItem {
	el := w.ElapsedMS
	return AttentionItem{
		Key:             "attn:question:" + w.DecisionID,
		Kind:            AttentionQuestion,
		ProjectID:       w.ProjectID,
		ProjectName:     projectName,
		RequestID:       w.RequestID,
		RequestGoal:     c.redactInline(req.Goal),
		DecisionID:      w.DecisionID,
		Author:          roleLabelRU(w.Author),
		QuestionPreview: c.resolveDecisionPreview(ctx, w.RequestID, w.DecisionID),
		ElapsedMS:       &el,
		Since:           w.CreatedAt,
	}
}

func (c *Client) buildBlockerAttention(ctx context.Context, projectName string, req domain.Request, b store.LiveBlockedItem) AttentionItem {
	blockerCopy := b.Blocker
	blockerCopy.StopReason = redactStringPtr(b.Blocker.StopReason, c.secret())
	cardID := ""
	if b.CardID != nil {
		cardID = *b.CardID
	}
	cardTitle := c.resolveCardTitle(ctx, b.RequestID, b.CardID)
	return AttentionItem{
		Key:         "attn:blocker:" + b.RequestID + ":" + b.Participant,
		Kind:        AttentionBlocker,
		ProjectID:   b.ProjectID,
		ProjectName: projectName,
		RequestID:   b.RequestID,
		RequestGoal: c.redactInline(req.Goal),
		Participant: b.Participant,
		Role:        roleLabelRU(b.Role),
		CardID:      cardID,
		CardTitle:   cardTitle,
		BlockSource: domain.RequestBlockSourceACP,
		BlockerKind: blockerKindRU(b.Blocker.Kind),
		Blocker:     &blockerCopy,
		ElapsedMS:   b.ElapsedMS,
		Since:       derefString(b.BlockedSince),
	}
}

func (c *Client) buildRequestRow(
	ctx context.Context,
	projectName string,
	req domain.Request,
	running []store.LiveRunningItem,
	queued []store.LiveQueuedItem,
	blocked []store.LiveBlockedItem,
	waiting []store.LiveOwnerWaitItem,
	rep *store.RequestMetricsReport,
	forceIncomplete bool,
) RequestRow {
	row := RequestRow{
		Key:            "req:" + req.ID,
		ProjectID:      req.ProjectID,
		ProjectName:    projectName,
		RequestID:      req.ID,
		Goal:           c.redactInline(req.Goal),
		State:          req.State,
		OpenQuestions:  len(waiting),
		ActiveBlockers: len(blocked),
		CreatedAt:      req.CreatedAt,
	}
	if req.Result != nil && strings.TrimSpace(req.Result.Summary) != "" {
		row.HasSummary = true
		row.SummaryPreview = c.redactInline(req.Result.Summary)
	}
	row.DisplayState, row.Priority = classifyRequestDisplayState(req.State, running, queued, blocked, waiting)
	row.CurrentTask, row.AgentLabel = c.describeActiveWork(ctx, req, running, queued, blocked, waiting, rep)
	applyRequestRowMetrics(&row, running, blocked, waiting, rep, forceIncomplete)
	return row
}

func classifyRequestDisplayState(
	state string,
	running []store.LiveRunningItem,
	queued []store.LiveQueuedItem,
	blocked []store.LiveBlockedItem,
	waiting []store.LiveOwnerWaitItem,
) (label string, priority int) {
	if state == "done" {
		return "Завершён", 50
	}
	if len(blocked) > 0 {
		return "Заблокирован", 10
	}
	if len(waiting) > 0 {
		return "Ждёт ответа", 20
	}
	if len(running) > 0 {
		if running[0].TurnPhase == "setup" {
			return "Подготовка", 30
		}
		return "В работе", 25
	}
	if len(queued) > 0 {
		if queued[0].QueueReason == "setup_retry_backoff" {
			return "Повтор подготовки", 35
		}
		if state == "todo" {
			return "В очереди", 40
		}
		return "Ожидает слот", 36
	}
	if state == "todo" {
		return "В очереди", 45
	}
	return "В работе", 38
}

func (c *Client) describeActiveWork(
	ctx context.Context,
	req domain.Request,
	running []store.LiveRunningItem,
	queued []store.LiveQueuedItem,
	blocked []store.LiveBlockedItem,
	waiting []store.LiveOwnerWaitItem,
	rep *store.RequestMetricsReport,
) (taskLabel, agentLabel string) {
	if len(running) > 0 {
		r := running[0]
		taskLabel = c.taskLabelForParticipant(ctx, req.ID, r.Role, r.CardID, r.CardStage)
		agentLabel = formatAgentSpec(r.Role, r.Adapter, r.ConfiguredModel)
		return taskLabel, agentLabel
	}
	if len(blocked) > 0 {
		b := blocked[0]
		taskLabel = c.taskLabelForParticipant(ctx, req.ID, b.Role, b.CardID, b.CardStage)
		agentLabel = formatAgentSpec(b.Role, b.Blocker.Adapter, b.Blocker.ConfiguredModel)
		return taskLabel, agentLabel
	}
	if len(waiting) > 0 {
		return "Вопрос владельцу", roleLabelRU(waiting[0].Author)
	}
	if len(queued) > 0 {
		q := queued[0]
		taskLabel = c.taskLabelForParticipant(ctx, req.ID, q.Role, q.CardID, q.CardStage)
		agentLabel = roleLabelRU(q.Role)
		return taskLabel, agentLabel
	}
	switch {
	case rep != nil && len(rep.Cards) > 0:
		done := 0
		for _, card := range rep.Cards {
			if card.State == "done" {
				done++
			}
		}
		taskLabel = fmt.Sprintf("Карточки: %d/%d", done, len(rep.Cards))
	case req.State == "todo":
		taskLabel = "Ожидает запуска"
	default:
		taskLabel = "—"
	}
	return taskLabel, "н/д"
}

func (c *Client) taskLabelForParticipant(ctx context.Context, reqID, role string, cardID, cardStage *string) string {
	if cardID != nil && *cardID != "" {
		title := c.resolveCardTitle(ctx, reqID, cardID)
		if cardStage != nil && *cardStage != "" {
			return fmt.Sprintf("%s (%s)", title, cardStageRU(*cardStage))
		}
		return title
	}
	if role == domain.Coordinator {
		return "Координатор"
	}
	return "—"
}

func applyRequestRowMetrics(
	row *RequestRow,
	running []store.LiveRunningItem,
	blocked []store.LiveBlockedItem,
	waiting []store.LiveOwnerWaitItem,
	rep *store.RequestMetricsReport,
	forceIncomplete bool,
) {
	if rep != nil {
		if rep.Flow.OpenElapsedMS != nil {
			row.ElapsedMS = rep.Flow.OpenElapsedMS
		} else if rep.Flow.LeadTimeMS != nil {
			row.ElapsedMS = rep.Flow.LeadTimeMS
		}
		row.ActiveMS = rep.Effort.Total.TotalMS
		if rep.Effort.Total.UnknownDurationTurns > 0 {
			row.DurationIncomplete = true
		}
		tok := rep.Usage.TotalTokens
		row.TokensOverflow = tok.Overflow
		if tok.Total != nil {
			v := *tok.Total
			row.TokensTotal = &v
			row.TokensKnown = true
		}
		if tok.MissingTurns > 0 || forceIncomplete {
			row.TokensIncomplete = true
		}
		return
	}
	if forceIncomplete {
		row.TokensIncomplete = true
	}
	switch {
	case len(running) > 0 && running[0].ElapsedMS != nil:
		row.ElapsedMS = running[0].ElapsedMS
	case len(blocked) > 0 && blocked[0].ElapsedMS != nil:
		row.ElapsedMS = blocked[0].ElapsedMS
	case len(waiting) > 0:
		el := waiting[0].ElapsedMS
		row.ElapsedMS = &el
	}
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
		dec, clipped, err := c.FindDecisionBounded(ctx, item.RequestID, item.DecisionID)
		if err != nil {
			detail.LoadError = formatLoadErrorRU(err)
			return detail
		}
		detail.HistoryClipped = clipped
		if dec != nil {
			redacted := c.redactDecision(*dec)
			detail.Decision = &redacted
			detail.Resolved = strings.TrimSpace(redacted.Choice) != ""
			return detail
		}
		if clipped {
			detail.ScanningHistory = true
			return detail
		}
		detail.LoadError = "Вопрос не найден в списке решений запроса"
		return detail
	}

	return c.fetchBlockerDetail(ctx, detail, includeMetrics)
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
		}
		if len(reviews) > 0 {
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
	if item.BlockSource == domain.RequestBlockSourceReview {
		// Only supersede a known review blocker if a newer ACP turn blocked after that review.
		acpT, okACP := parseRFC3339Time(acpSince)
		revT, okRev := overviewReviewTimestamp(item.Review)
		if !okACP || !okRev || !acpT.After(revT) {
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

// The coordinator may close a request before its final ACP usage is recorded.
func (d *RequestDetail) finalMetricsPending() bool {
	return d.Request != nil && d.Request.State == "done" &&
		(d.Metrics == nil || d.Metrics.Flow.State != "done" || len(d.Metrics.Live.Running) != 0)
}

func isImmutableDoneRequestDetail(d RequestDetail) bool {
	return d.Loaded && d.LoadError == "" && d.RefreshError == "" &&
		!d.MetricsFailed && !d.CardsFailed && !d.DecisionsFailed && !d.ReviewsFailed && !d.ChannelFailed &&
		d.Request != nil && d.Request.State == "done" && !d.finalMetricsPending() && !d.ChannelTruncated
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
	return opts.IncludeMetrics || (req != nil && req.State == "done" && !opts.PrevMetricsFailed &&
		opts.PrevMetrics != nil && opts.PrevMetrics.Flow.State != "done")
}

func (c *Client) populateRequestDetailMetrics(ctx context.Context, requestID string, detail *RequestDetail, opts FetchRequestDetailOptions) {
	switch {
	case opts.shouldFetchMetrics(detail.Request):
		if rep, err := c.RequestMetrics(ctx, requestID); err == nil {
			detail.Metrics = &rep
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
	if !opts.Force {
		if cached, ok := c.cachedDoneRequestDetail(requestID, projectName); ok {
			return cached
		}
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
		detail.Reviews = reviews
		if clipped {
			detail.HistoryClipped = true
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
		src, revID := resolveBlockerTarget(b.Participant, "", blockedSince, nil, latestRev, hasACPBlockerMetadata(&b.Blocker))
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
		if detail.ChannelNotice == "" && notice != "" {
			detail.ChannelNotice = notice
		}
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

// latestArteldNotice selects the most relevant recent arteld channel notice
// strictly scoped to the active blocker's source, participant, review ID, and
// block time so an older review notice or another participant's ACP block never
// overrides the current cause (bugs+impl-1 / adversarial-4).
func latestArteldNotice(msgs []domain.ChannelMessage, participant, reviewID, blockSource, blockedSince, secret string) string {
	blkTime, hasBlkTime := parseRFC3339Time(blockedSince)
	if blockSource == domain.RequestBlockSourceReview {
		return latestReviewArteldNotice(msgs, reviewID, blkTime, hasBlkTime, secret)
	}
	if blockSource == domain.RequestBlockSourceACP {
		return latestACPArteldNotice(msgs, participant, blkTime, hasBlkTime, secret)
	}
	return latestUnknownSourceArteldNotice(msgs, participant, blkTime, hasBlkTime, secret)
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
		if clean == "" || isReviewChannelNotice(clean) || isACPNoticeForOtherParticipant(clean, participant) {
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
