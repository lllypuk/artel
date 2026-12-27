package tui

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const maxDoneCardHistoryCache = 32

// CardHistoryDetail holds on-demand per-card history for one opened card,
// keeping GET /v1/stats/tasks/{card} and paginated GET /acp/v1/requests/{id}/cards/{card}/transitions
// strictly independent so one failure never hides the other section.
type CardHistoryDetail struct {
	RequestID          string
	CardID             string
	CardTitle          string
	ProjectName        string
	RequestGoal        string
	RequestState       string
	ExternalClosedAt   string
	RequestError       string
	CardTitles         map[string]string
	Loaded             bool
	TaskMetrics        *store.CardMetricsReport
	TaskError          string
	TaskStale          bool
	Transitions        []domain.CardTransition
	TransitionsLoaded  bool
	TransitionsError   string
	TransitionsStale   bool
	TransitionsClipped bool
}

// FetchCardHistoryOptions controls caching and independent endpoint reads for
// the read-only card history screen.
type FetchCardHistoryOptions struct {
	Force                  bool
	IncludeTask            bool
	IncludeTransitions     bool
	RequestState           string
	ExternalClosedAt       string
	RequestRowMissing      bool
	CardTitle              string
	CardTitles             map[string]string
	PrevTaskMetrics        *store.CardMetricsReport
	PrevTaskError          string
	PrevTaskStale          bool
	PrevTransitions        []domain.CardTransition
	PrevTransitionsLoaded  bool
	PrevTransitionsError   string
	PrevTransitionsStale   bool
	PrevTransitionsClipped bool
}

func cardHistoryCacheKey(requestID, cardID string) string {
	return requestID + "\x00" + cardID
}

func (c *Client) clearDoneCardHistoryForRequestLocked(requestID string) {
	prefix := requestID + "\x00"
	for k := range c.doneCardHistoryCache {
		if strings.HasPrefix(k, prefix) {
			delete(c.doneCardHistoryCache, k)
		}
	}
}

func cloneCardTransitions(src []domain.CardTransition) []domain.CardTransition {
	if src == nil {
		return nil
	}
	cp := make([]domain.CardTransition, len(src))
	copy(cp, src)
	return cp
}

func cloneStringIntMap(src map[string]int) map[string]int {
	if src == nil {
		return nil
	}
	cp := make(map[string]int, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return cp
}

func cloneLiveMetrics(l store.LiveMetrics) store.LiveMetrics {
	l.Counts.OpenCards.ByStage = cloneStringIntMap(l.Counts.OpenCards.ByStage)
	if len(l.Running) > 0 {
		cp := make([]store.LiveRunningItem, len(l.Running))
		for i, item := range l.Running {
			item.CardID = cloneStringPtr(item.CardID)
			item.CardStage = cloneStringPtr(item.CardStage)
			item.Adapter = cloneStringPtr(item.Adapter)
			item.AdapterVersion = cloneStringPtr(item.AdapterVersion)
			item.ProfileKey = cloneStringPtr(item.ProfileKey)
			item.ConfiguredModel = cloneStringPtr(item.ConfiguredModel)
			item.ConfiguredLevelID = cloneStringPtr(item.ConfiguredLevelID)
			item.ConfiguredLevelValue = cloneStringPtr(item.ConfiguredLevelValue)
			item.ClaimedAt = cloneStringPtr(item.ClaimedAt)
			item.PromptStartedAt = cloneStringPtr(item.PromptStartedAt)
			item.ElapsedMS = cloneInt64Ptr(item.ElapsedMS)
			item.SetupElapsedMS = cloneInt64Ptr(item.SetupElapsedMS)
			item.PromptElapsedMS = cloneInt64Ptr(item.PromptElapsedMS)
			cp[i] = item
		}
		l.Running = cp
	}
	if len(l.Queued) > 0 {
		cp := make([]store.LiveQueuedItem, len(l.Queued))
		for i, item := range l.Queued {
			item.CardID = cloneStringPtr(item.CardID)
			item.CardStage = cloneStringPtr(item.CardStage)
			item.QueuedSince = cloneStringPtr(item.QueuedSince)
			item.ElapsedMS = cloneInt64Ptr(item.ElapsedMS)
			item.RetryAfter = cloneStringPtr(item.RetryAfter)
			cp[i] = item
		}
		l.Queued = cp
	}
	if len(l.WaitingForOwner) > 0 {
		cp := make([]store.LiveOwnerWaitItem, len(l.WaitingForOwner))
		copy(cp, l.WaitingForOwner)
		l.WaitingForOwner = cp
	}
	if len(l.Blocked) > 0 {
		cp := make([]store.LiveBlockedItem, len(l.Blocked))
		for i, item := range l.Blocked {
			item.CardID = cloneStringPtr(item.CardID)
			item.CardStage = cloneStringPtr(item.CardStage)
			item.BlockedSince = cloneStringPtr(item.BlockedSince)
			item.ElapsedMS = cloneInt64Ptr(item.ElapsedMS)
			item.Blocker.Outcome = cloneStringPtr(item.Blocker.Outcome)
			item.Blocker.FailureKind = cloneStringPtr(item.Blocker.FailureKind)
			item.Blocker.StopReason = cloneStringPtr(item.Blocker.StopReason)
			item.Blocker.TurnPhase = cloneStringPtr(item.Blocker.TurnPhase)
			item.Blocker.Adapter = cloneStringPtr(item.Blocker.Adapter)
			item.Blocker.ProfileKey = cloneStringPtr(item.Blocker.ProfileKey)
			item.Blocker.ConfiguredModel = cloneStringPtr(item.Blocker.ConfiguredModel)
			cp[i] = item
		}
		l.Blocked = cp
	}
	if len(l.DependencyWaiting) > 0 {
		cp := make([]store.LiveDependencyWaitItem, len(l.DependencyWaiting))
		for i, item := range l.DependencyWaiting {
			if item.UnfinishedDependencies != nil {
				deps := make([]string, len(item.UnfinishedDependencies))
				copy(deps, item.UnfinishedDependencies)
				item.UnfinishedDependencies = deps
			}
			item.CreatedAt = cloneStringPtr(item.CreatedAt)
			item.ElapsedMS = cloneInt64Ptr(item.ElapsedMS)
			cp[i] = item
		}
		l.DependencyWaiting = cp
	}
	return l
}

func cloneCardMetricsReport(m *store.CardMetricsReport) *store.CardMetricsReport {
	if m == nil {
		return nil
	}
	cp := *m
	cp.Window.From = cloneStringPtr(m.Window.From)
	cp.Window.To = cloneStringPtr(m.Window.To)
	cp.Live = cloneLiveMetrics(m.Live)
	if m.Flow.DependsOn != nil {
		deps := make([]string, len(m.Flow.DependsOn))
		copy(deps, m.Flow.DependsOn)
		cp.Flow.DependsOn = deps
	}
	cp.Flow.CreatedAt = cloneStringPtr(m.Flow.CreatedAt)
	cp.Flow.CompletedAt = cloneStringPtr(m.Flow.CompletedAt)
	cp.Flow.LeadTimeMS = cloneInt64Ptr(m.Flow.LeadTimeMS)
	cp.Flow.OpenElapsedMS = cloneInt64Ptr(m.Flow.OpenElapsedMS)
	if m.Flow.StageTime != nil {
		st := make(map[string]store.StageTimeMetric, len(m.Flow.StageTime))
		for k, v := range m.Flow.StageTime {
			st[k] = cloneStageTimeMetric(v)
		}
		cp.Flow.StageTime = st
	}
	cp.Flow.QueueTimeInPeriod = cloneStageTimeMetric(m.Flow.QueueTimeInPeriod)
	cp.Flow.DependencyWaitInPeriod = cloneStageTimeMetric(m.Flow.DependencyWaitInPeriod)
	cp.DeveloperEffort = cloneEffortMetric(m.DeveloperEffort)
	cp.Quality.FirstPassAccepted = cloneBoolPtr(m.Quality.FirstPassAccepted)
	cp.Reliability.ByFailureKind = cloneStringIntMap(m.Reliability.ByFailureKind)
	cp.Reliability.ByRecoveryMode = cloneStringIntMap(m.Reliability.ByRecoveryMode)
	cp.Usage = cloneUsageMetrics(m.Usage)
	if len(m.Agents) > 0 {
		ag := make([]store.AgentGroupStats, len(m.Agents))
		for i, a := range m.Agents {
			a.Key.Adapter = cloneStringPtr(a.Key.Adapter)
			a.Key.ProfileKey = cloneStringPtr(a.Key.ProfileKey)
			a.Key.ConfiguredModel = cloneStringPtr(a.Key.ConfiguredModel)
			a.Key.ConfiguredLevelID = cloneStringPtr(a.Key.ConfiguredLevelID)
			a.Key.ConfiguredLevelValue = cloneStringPtr(a.Key.ConfiguredLevelValue)
			a.Effort = cloneEffortMetric(a.Effort)
			a.Reliability.ByFailureKind = cloneStringIntMap(a.Reliability.ByFailureKind)
			a.Reliability.ByRecoveryMode = cloneStringIntMap(a.Reliability.ByRecoveryMode)
			a.Usage = cloneUsageMetrics(a.Usage)
			ag[i] = a
		}
		cp.Agents = ag
	}
	return &cp
}

func validateCardMetricsRaw(raw json.RawMessage) error {
	root, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(root,
		"project_id", "request_id", "card_id", "window", "live", "flow",
		"developer_effort", "developer_blocked_ms", "developer_unknown_block_intervals",
		"quality", "reliability", "usage",
	) {
		return fmt.Errorf("%w: incomplete card metrics sections", ErrUnavailable)
	}
	win, ok := decodeJSONObject(root["window"])
	if !ok || !hasNonNullFields(win, "as_of") {
		return fmt.Errorf("%w: missing card metrics window", ErrUnavailable)
	}
	flow, ok := decodeJSONObject(root["flow"])
	if !ok || !hasNonNullFields(flow, "state", "stage_time", "queue_time_in_period", "dependency_wait_in_period") {
		return fmt.Errorf("%w: incomplete card flow section", ErrUnavailable)
	}
	stageMap, ok := decodeJSONObject(flow["stage_time"])
	if !ok {
		return fmt.Errorf("%w: invalid card stage_time", ErrUnavailable)
	}
	for _, sv := range stageMap {
		if !hasValidStageTimeRaw(sv) {
			return fmt.Errorf("%w: incomplete card stage metric", ErrUnavailable)
		}
	}
	if !hasValidStageTimeRaw(flow["queue_time_in_period"]) || !hasValidStageTimeRaw(flow["dependency_wait_in_period"]) {
		return fmt.Errorf("%w: incomplete card wait/queue metric", ErrUnavailable)
	}
	qual, ok := decodeJSONObject(root["quality"])
	if !ok || !hasNonNullFields(qual, "review_submissions", "review_returns", "rework_returns") {
		return fmt.Errorf("%w: incomplete card quality section", ErrUnavailable)
	}
	if !hasValidEffortRaw(root["developer_effort"]) || !hasValidReliabilityRaw(root["reliability"]) || !hasValidUsageRaw(root["usage"]) {
		return fmt.Errorf("%w: incomplete card effort/reliability/usage section", ErrUnavailable)
	}
	return nil
}

func validateCardMetricsReport(requestID, cardID string, rep store.CardMetricsReport) error {
	if _, err := time.Parse(time.RFC3339Nano, rep.Window.AsOf); err != nil {
		return fmt.Errorf("%w: invalid card metrics timestamp", ErrUnavailable)
	}
	if rep.RequestID != requestID || rep.CardID != cardID || !isCanonicalUUID(rep.ProjectID) {
		return fmt.Errorf("%w: incomplete card metrics identity", ErrUnavailable)
	}
	if !validCardCompareState(rep.Flow.State) {
		return fmt.Errorf("%w: invalid card metrics state", ErrUnavailable)
	}
	return nil
}

func decodeCardTransitionPage(raw json.RawMessage, requestID, cardID string) ([]domain.CardTransition, int64, error) {
	root, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(root, "items") {
		return nil, 0, fmt.Errorf("%w: incomplete transitions page", ErrUnavailable)
	}
	var page struct {
		Items     []domain.CardTransition `json:"items"`
		NextAfter int64                   `json:"next_after"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || page.Items == nil {
		return nil, 0, fmt.Errorf("%w: malformed transitions page", ErrUnavailable)
	}
	for _, tr := range page.Items {
		if (tr.RequestID != "" && tr.RequestID != requestID) || (tr.CardID != "" && tr.CardID != cardID) {
			return nil, 0, fmt.Errorf("%w: mismatched transition identity", ErrUnavailable)
		}
		if strings.TrimSpace(tr.From) == "" || strings.TrimSpace(tr.To) == "" {
			return nil, 0, fmt.Errorf("%w: malformed transition stages", ErrUnavailable)
		}
	}
	return page.Items, page.NextAfter, nil
}

func (d *CardHistoryDetail) requestTerminatedNonDone() bool {
	return d != nil && (d.RequestState == domain.RequestClosedExternal || d.RequestState == domain.RequestPlanRejected)
}

func (d *CardHistoryDetail) finalMetricsPending() bool {
	if d == nil || d.TaskMetrics == nil {
		return false
	}
	if d.requestTerminatedNonDone() {
		closedAt, closedOK := parseRFC3339Maybe(d.ExternalClosedAt)
		asOf, asOfOK := parseRFC3339Maybe(d.TaskMetrics.Window.AsOf)
		if !closedOK || !asOfOK || asOf.Before(closedAt) {
			return true
		}
	}
	return (d.TaskMetrics.Flow.State == "done" || d.requestTerminatedNonDone()) &&
		(len(d.TaskMetrics.Live.Running) != 0 ||
			d.TaskMetrics.DeveloperEffort.OpenTurns > 0 ||
			d.TaskMetrics.Reliability.OpenTurns > 0)
}

func isSettledDoneCardHistory(d CardHistoryDetail) bool {
	return d.Loaded &&
		d.RequestState == "done" &&
		d.TaskMetrics != nil && d.TaskError == "" && !d.TaskStale &&
		d.TaskMetrics.Flow.State == "done" &&
		!d.finalMetricsPending() &&
		d.TransitionsLoaded && d.TransitionsError == "" && !d.TransitionsStale && !d.TransitionsClipped &&
		!cardHistorySnapshotsDisagree(&d)
}

func cardHistoryTailAfterAsOf(d *CardHistoryDetail) bool {
	if d == nil || d.TaskMetrics == nil || !d.TransitionsLoaded || d.TransitionsClipped || len(d.Transitions) == 0 {
		return false
	}
	last := d.Transitions[len(d.Transitions)-1]
	curTS, curOK := parseRFC3339Maybe(last.CreatedAt)
	asOf, asOfOK := parseRFC3339Maybe(d.TaskMetrics.Window.AsOf)
	return curOK && asOfOK && curTS.After(asOf)
}

func cardHistorySnapshotsDisagree(d *CardHistoryDetail) bool {
	if d == nil || d.TaskMetrics == nil || !d.TransitionsLoaded || d.TransitionsClipped {
		return false
	}
	if len(d.Transitions) == 0 {
		st := d.TaskMetrics.Flow.State
		return st != "planned" && st != "done"
	}
	last := d.Transitions[len(d.Transitions)-1]
	if last.To != d.TaskMetrics.Flow.State {
		return true
	}
	return cardHistoryTailAfterAsOf(d)
}

func (c *Client) cachedDoneCardHistory(requestID, cardID, cardTitle, projectName, goal string, cardTitles map[string]string) (CardHistoryDetail, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneCardHistoryCache == nil {
		return CardHistoryDetail{}, false
	}
	d, ok := c.doneCardHistoryCache[cardHistoryCacheKey(requestID, cardID)]
	if !ok {
		return CardHistoryDetail{}, false
	}
	if cardTitle != "" {
		d.CardTitle = cardTitle
	}
	if projectName != "" {
		d.ProjectName = projectName
	}
	if goal != "" {
		d.RequestGoal = goal
	}
	if len(cardTitles) > 0 {
		d.CardTitles = cloneCardTitles(cardTitles)
	} else {
		d.CardTitles = cloneCardTitles(d.CardTitles)
	}
	d.TaskMetrics = cloneCardMetricsReport(d.TaskMetrics)
	d.Transitions = cloneCardTransitions(d.Transitions)
	return d, true
}

func (c *Client) storeDoneCardHistory(d CardHistoryDetail) {
	if !isSettledDoneCardHistory(d) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneCardHistoryCache == nil {
		c.doneCardHistoryCache = make(map[string]CardHistoryDetail)
	}
	if len(c.doneCardHistoryCache) >= maxDoneCardHistoryCache {
		for k := range c.doneCardHistoryCache {
			delete(c.doneCardHistoryCache, k)
			break
		}
	}
	d.TaskMetrics = cloneCardMetricsReport(d.TaskMetrics)
	d.Transitions = cloneCardTransitions(d.Transitions)
	d.CardTitles = cloneCardTitles(d.CardTitles)
	c.doneCardHistoryCache[cardHistoryCacheKey(d.RequestID, d.CardID)] = d
}

// FetchCardHistory loads on-demand per-card history from GET /v1/stats/tasks/{card}
// and paginated GET /acp/v1/requests/{id}/cards/{card}/transitions.
func (c *Client) FetchCardHistory(
	ctx context.Context,
	requestID, cardID, cardTitle, projectName, goal, requestState string,
) CardHistoryDetail {
	return c.FetchCardHistoryWithOptions(ctx, requestID, cardID, projectName, goal, FetchCardHistoryOptions{
		IncludeTask:        true,
		IncludeTransitions: true,
		RequestState:       requestState,
		CardTitle:          cardTitle,
	})
}

// FetchCardHistoryWithOptions loads stats task and/or bounded transitions
// independently for one opened card, reusing the settled done cache only when
// both the request and card are settled done without open turns or clipping.
func (c *Client) FetchCardHistoryWithOptions(
	ctx context.Context,
	requestID, cardID, projectName, goal string,
	opts FetchCardHistoryOptions,
) CardHistoryDetail {
	if opts.Force {
		c.invalidateRequestCaches(requestID)
	} else if cached, ok := c.cachedDoneCardHistory(requestID, cardID, opts.CardTitle, projectName, goal, opts.CardTitles); ok {
		return cached
	}

	detail := CardHistoryDetail{
		RequestID:        requestID,
		CardID:           cardID,
		CardTitle:        SanitizeInline(RedactSecret(opts.CardTitle, c.secret())),
		ProjectName:      projectName,
		RequestGoal:      goal,
		RequestState:     opts.RequestState,
		ExternalClosedAt: opts.ExternalClosedAt,
		CardTitles:       cloneCardTitles(opts.CardTitles),
		Loaded:           true,
	}

	if detail.ExternalClosedAt == "" && (opts.RequestRowMissing && !domain.IsRequestClosed(detail.RequestState) ||
		detail.requestTerminatedNonDone()) {
		req, err := c.GetRequest(ctx, requestID)
		if err != nil {
			detail.RequestError = formatLoadErrorRU(err)
		} else if req.ID == requestID {
			if !detail.requestTerminatedNonDone() {
				detail.RequestState = req.State
			}
			if req.ExternalClosure != nil && req.State == domain.RequestClosedExternal {
				detail.ExternalClosedAt = req.ExternalClosure.ClosedAt
			}
			if req.PlanApproval != nil && req.State == domain.RequestPlanRejected && req.PlanApproval.RejectedAt != "" {
				detail.ExternalClosedAt = req.PlanApproval.RejectedAt
			}
		}
	}

	if opts.IncludeTask {
		if rep, err := c.CardMetrics(ctx, requestID, cardID); err == nil {
			detail.TaskMetrics = &rep
		} else {
			detail.TaskError = formatLoadErrorRU(err)
		}
	} else {
		detail.TaskMetrics = cloneCardMetricsReport(opts.PrevTaskMetrics)
		detail.TaskError = opts.PrevTaskError
		detail.TaskStale = opts.PrevTaskStale
	}

	if opts.IncludeTransitions {
		if trs, clipped, err := c.ListCardTransitionsBounded(ctx, requestID, cardID); err == nil {
			detail.Transitions = trs
			detail.TransitionsLoaded = true
			detail.TransitionsClipped = clipped
		} else {
			detail.TransitionsError = formatLoadErrorRU(err)
		}
	} else {
		detail.Transitions = cloneCardTransitions(opts.PrevTransitions)
		detail.TransitionsLoaded = opts.PrevTransitionsLoaded
		detail.TransitionsError = opts.PrevTransitionsError
		detail.TransitionsStale = opts.PrevTransitionsStale
		detail.TransitionsClipped = opts.PrevTransitionsClipped
	}

	c.storeDoneCardHistory(detail)
	return detail
}

func mergeCardHistoryFrame(prev *CardHistoryDetail, detail CardHistoryDetail) *CardHistoryDetail {
	if detail.CardTitle == "" {
		detail.CardTitle = prev.CardTitle
	}
	if detail.ProjectName == "" {
		detail.ProjectName = prev.ProjectName
	}
	if detail.RequestGoal == "" {
		detail.RequestGoal = prev.RequestGoal
	}
	if detail.RequestState == "" || prev.requestTerminatedNonDone() {
		detail.RequestState = prev.RequestState
	}
	detail.ExternalClosedAt = firstNonEmpty(prev.ExternalClosedAt, detail.ExternalClosedAt)
	if len(detail.CardTitles) == 0 && len(prev.CardTitles) > 0 {
		detail.CardTitles = cloneCardTitles(prev.CardTitles)
	}
	if detail.TaskMetrics == nil && detail.TaskError != "" && prev.TaskMetrics != nil {
		detail.TaskMetrics = prev.TaskMetrics
		detail.TaskStale = true
	}
	if !detail.TransitionsLoaded && detail.TransitionsError != "" && prev.TransitionsLoaded {
		detail.Transitions = cloneCardTransitions(prev.Transitions)
		detail.TransitionsLoaded = true
		detail.TransitionsClipped = prev.TransitionsClipped
		detail.TransitionsStale = true
	}
	copyDetail := detail
	return &copyDetail
}

type verifiedCardRevision struct {
	Revision         string
	Stage            string
	Version          int64
	CreatedAt        string
	ReopenedAfter    bool
	ReturnedAfter    bool
	InvalidatedAfter bool
}

func isVerifiedCardTargetStage(stage string) bool {
	switch stage {
	case "testing", "pull_request", "release", "done":
		return true
	default:
		return false
	}
}

func isReworkReturnSourceStage(stage string) bool {
	switch stage {
	case "review", "testing", "pull_request", "release", "done":
		return true
	default:
		return false
	}
}

func isValidGitRevision(value string) bool {
	if (len(value) != 40 && len(value) != 64) || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func isVerifiedCardTransition(tr domain.CardTransition) bool {
	if tr.Author != domain.Coordinator || !isValidGitRevision(strings.TrimSpace(tr.Revision)) {
		return false
	}
	if tr.Action != "" {
		switch tr.Action {
		case domain.CardTransitionActionAccept:
			return tr.From == tr.To && domain.CardReviewStage(tr.To)
		case domain.CardTransitionActionCloseDone:
			return tr.To == "done" && domain.CardReviewStage(tr.From)
		default:
			return false
		}
	}
	return isVerifiedCardTargetStage(tr.To) && domain.CanCoordinatorMoveCard(tr.From, tr.To)
}

func markPriorVerifiedRevisions(out []verifiedCardRevision, tr domain.CardTransition) {
	mark := func(fn func(*verifiedCardRevision)) {
		for i := range out {
			if !out[i].ReopenedAfter && !out[i].ReturnedAfter && !out[i].InvalidatedAfter {
				fn(&out[i])
			}
		}
	}
	switch {
	case tr.Action == domain.CardTransitionActionRework:
		mark(func(v *verifiedCardRevision) { v.ReturnedAfter = true })
	case tr.Action == domain.CardTransitionActionDependencyInvalidated:
		mark(func(v *verifiedCardRevision) { v.InvalidatedAfter = true })
	case tr.Action == "" && tr.From == "done" && tr.To == "development":
		mark(func(v *verifiedCardRevision) { v.ReopenedAfter = true })
	case tr.Action == "" && tr.To == "development" && domain.CanCoordinatorMoveCard(tr.From, tr.To):
		mark(func(v *verifiedCardRevision) { v.ReturnedAfter = true })
	}
}

// extractVerifiedCardRevisions returns only canonical git revisions recorded on
// valid coordinator transitions that confirm acceptance (legacy: advancing out
// of review into testing/pull_request/release/done; review_flow_v1: explicit
// accept or atomic close_done). Candidate revisions submitted to review,
// impossible stage jumps, non-coordinator moves, and non-hex revision strings
// are excluded. Consecutive advances of the same revision within one acceptance
// cycle are collapsed to the latest stage, while subsequent reopens, rework
// returns, or dependency invalidations mark earlier revisions accordingly.
func extractVerifiedCardRevisions(transitions []domain.CardTransition) []verifiedCardRevision {
	var out []verifiedCardRevision
	for _, tr := range transitions {
		markPriorVerifiedRevisions(out, tr)
		if !isVerifiedCardTransition(tr) {
			continue
		}
		rev := strings.TrimSpace(tr.Revision)
		if len(out) > 0 {
			last := &out[len(out)-1]
			if last.Revision == rev && !last.ReopenedAfter && !last.ReturnedAfter && !last.InvalidatedAfter {
				last.Stage = tr.To
				last.Version = tr.Version
				last.CreatedAt = tr.CreatedAt
				continue
			}
		}
		out = append(out, verifiedCardRevision{
			Revision:  rev,
			Stage:     tr.To,
			Version:   tr.Version,
			CreatedAt: tr.CreatedAt,
		})
	}
	return out
}

func countCardReopens(transitions []domain.CardTransition) int {
	n := 0
	for _, tr := range transitions {
		if tr.From == "done" {
			n++
		}
	}
	return n
}

func countCardTransitionReturns(transitions []domain.CardTransition) (rework, fromReview int) {
	for _, tr := range transitions {
		if tr.Action != "" {
			if tr.Action == domain.CardTransitionActionRework && domain.CardReviewStage(tr.From) {
				rework++
				if tr.From == "review" {
					fromReview++
				}
			}
			continue
		}
		if tr.To == "development" && isReworkReturnSourceStage(tr.From) {
			rework++
			if tr.From == "review" {
				fromReview++
			}
		}
	}
	return rework, fromReview
}
