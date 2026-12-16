package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/store"
)

const maxDoneCardCompareCache = 32

// CardCompareDetail holds the read-only per-card comparison for one request,
// built strictly from request-level aggregates (GET /v1/stats/requests/{id})
// and bounded card titles (GET /acp/v1/requests/{id}/cards) without per-card
// background polling.
type CardCompareDetail struct {
	RequestID             string
	ProjectName           string
	RequestGoal           string
	Loaded                bool
	Metrics               *store.RequestMetricsReport
	MetricsError          string
	MetricsCardsError     string
	MetricsStale          bool
	CardTitles            map[string]string
	CardsLoaded           bool
	CardsError            string
	CardsStale            bool
	CardsClipped          bool
	SelectedCardID        string
	LastSelectedIndex     int
	ensureSelectedVisible bool
	selFirstLine          int
	selLastLine           int
	lastBodyHeight        int
	hasSelBounds          bool
}

// FetchCardCompareOptions controls caching and independent endpoint reads for
// the read-only card comparison screen.
type FetchCardCompareOptions struct {
	Force                 bool
	IncludeMetrics        bool
	IncludeCards          bool
	PrevMetrics           *store.RequestMetricsReport
	PrevMetricsError      string
	PrevMetricsCardsError string
	PrevMetricsStale      bool
	PrevCardTitles        map[string]string
	PrevCardsLoaded       bool
	PrevCardsError        string
	PrevCardsStale        bool
	PrevCardsClipped      bool
}

func cloneCardTitles(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	cp := make(map[string]string, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return cp
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStageTimeMetric(m store.StageTimeMetric) store.StageTimeMetric {
	m.TotalMS = cloneInt64Ptr(m.TotalMS)
	return m
}

func cloneEffortMetric(e store.EffortMetric) store.EffortMetric {
	e.TotalMS = cloneInt64Ptr(e.TotalMS)
	e.SetupMS = cloneInt64Ptr(e.SetupMS)
	e.PromptMS = cloneInt64Ptr(e.PromptMS)
	e.WallClockActiveMS = cloneInt64Ptr(e.WallClockActiveMS)
	return e
}

func cloneUsageCounter(u store.UsageCounter) store.UsageCounter {
	u.Total = cloneInt64Ptr(u.Total)
	return u
}

func cloneUsageMetrics(u store.UsageMetrics) store.UsageMetrics {
	u.ModelCalls = cloneUsageCounter(u.ModelCalls)
	u.InputTokens = cloneUsageCounter(u.InputTokens)
	u.OutputTokens = cloneUsageCounter(u.OutputTokens)
	u.CachedReadTokens = cloneUsageCounter(u.CachedReadTokens)
	u.CachedWriteTokens = cloneUsageCounter(u.CachedWriteTokens)
	u.ThoughtTokens = cloneUsageCounter(u.ThoughtTokens)
	u.TotalTokens = cloneUsageCounter(u.TotalTokens)
	if len(u.Cost.ByCurrency) > 0 {
		byCurr := make([]store.CurrencyCost, len(u.Cost.ByCurrency))
		for i, c := range u.Cost.ByCurrency {
			c.Total = cloneFloat64Ptr(c.Total)
			byCurr[i] = c
		}
		u.Cost.ByCurrency = byCurr
	}
	return u
}

func cloneRequestCardSummaries(cards []store.RequestCardSummary) []store.RequestCardSummary {
	if cards == nil {
		return nil
	}
	cp := make([]store.RequestCardSummary, len(cards))
	for i, c := range cards {
		if c.DependsOn != nil {
			deps := make([]string, len(c.DependsOn))
			copy(deps, c.DependsOn)
			c.DependsOn = deps
		}
		c.CreatedAt = cloneStringPtr(c.CreatedAt)
		c.CompletedAt = cloneStringPtr(c.CompletedAt)
		c.LeadTimeMS = cloneInt64Ptr(c.LeadTimeMS)
		c.OpenElapsedMS = cloneInt64Ptr(c.OpenElapsedMS)
		if c.StageTime != nil {
			st := make(map[string]store.StageTimeMetric, len(c.StageTime))
			for k, v := range c.StageTime {
				st[k] = cloneStageTimeMetric(v)
			}
			c.StageTime = st
		}
		c.QueueTimeInPeriod = cloneStageTimeMetric(c.QueueTimeInPeriod)
		c.DependencyWaitInPeriod = cloneStageTimeMetric(c.DependencyWaitInPeriod)
		c.Quality.FirstPassAccepted = cloneBoolPtr(c.Quality.FirstPassAccepted)
		c.DeveloperEffort = cloneEffortMetric(c.DeveloperEffort)
		c.Usage = cloneUsageMetrics(c.Usage)
		cp[i] = c
	}
	return cp
}

func hasValidStageTimeRaw(raw json.RawMessage) bool {
	obj, ok := decodeJSONObject(raw)
	return ok && hasNonNullFields(obj, "known_cards", "unknown_cards")
}

func validCardCompareState(state string) bool {
	switch state {
	case "planned", "development", "review", "testing", "pull_request", "release", "done", "unknown", "not_created":
		return true
	default:
		return false
	}
}

func validateSingleCardSummaryRaw(item json.RawMessage) error {
	obj, ok := decodeJSONObject(item)
	if !ok || !hasNonNullFields(obj,
		"card_id", "state", "stage_time", "queue_time_in_period",
		"dependency_wait_in_period", "quality", "developer_effort", "usage",
	) {
		return fmt.Errorf("%w: incomplete card summary", ErrUnavailable)
	}
	var cardID, state string
	if err := json.Unmarshal(obj["card_id"], &cardID); err != nil || !isCanonicalUUID(cardID) {
		return fmt.Errorf("%w: invalid card id in metrics", ErrUnavailable)
	}
	if err := json.Unmarshal(obj["state"], &state); err != nil || !validCardCompareState(state) {
		return fmt.Errorf("%w: invalid card state in metrics", ErrUnavailable)
	}
	stageMap, ok := decodeJSONObject(obj["stage_time"])
	if !ok {
		return fmt.Errorf("%w: invalid card stage_time", ErrUnavailable)
	}
	for _, sv := range stageMap {
		if !hasValidStageTimeRaw(sv) {
			return fmt.Errorf("%w: incomplete card stage metric", ErrUnavailable)
		}
	}
	if !hasValidStageTimeRaw(obj["queue_time_in_period"]) || !hasValidStageTimeRaw(obj["dependency_wait_in_period"]) {
		return fmt.Errorf("%w: incomplete card wait/queue metric", ErrUnavailable)
	}
	qual, ok := decodeJSONObject(obj["quality"])
	if !ok || !hasNonNullFields(qual, "review_submissions", "review_returns", "rework_returns") {
		return fmt.Errorf("%w: incomplete card quality section", ErrUnavailable)
	}
	if !hasValidEffortRaw(obj["developer_effort"]) || !hasValidUsageRaw(obj["usage"]) {
		return fmt.Errorf("%w: incomplete card effort/usage section", ErrUnavailable)
	}
	return nil
}

// validateRequestMetricsCardsRaw verifies that the request metrics payload
// includes a non-null cards[] array with required per-card numeric sections so
// missing or null payloads never render as an empty list or false zeros.
func validateRequestMetricsCardsRaw(raw json.RawMessage) error {
	root, ok := decodeJSONObject(raw)
	if !ok {
		return fmt.Errorf("%w: incomplete card metrics", ErrUnavailable)
	}
	cardsRaw, exists := root["cards"]
	if !exists || len(cardsRaw) == 0 || isJSONNull(cardsRaw) {
		return fmt.Errorf("%w: missing cards metrics section", ErrUnavailable)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(cardsRaw, &items); err != nil || items == nil {
		return fmt.Errorf("%w: malformed cards metrics section", ErrUnavailable)
	}
	for _, item := range items {
		if err := validateSingleCardSummaryRaw(item); err != nil {
			return err
		}
	}
	return nil
}

func (d *CardCompareDetail) hasUsableMetrics() bool {
	return d != nil && d.Metrics != nil && d.MetricsCardsError == ""
}

func (d *CardCompareDetail) finalMetricsPending() bool {
	if !d.hasUsableMetrics() {
		return false
	}
	return d.Metrics.Flow.State == "done" &&
		(len(d.Metrics.Live.Running) != 0 || d.Metrics.Effort.Total.OpenTurns > 0 || d.Metrics.Reliability.OpenTurns > 0)
}

func isSettledDoneCardCompare(d CardCompareDetail) bool {
	return d.Loaded &&
		d.hasUsableMetrics() &&
		d.MetricsError == "" && !d.MetricsStale &&
		d.Metrics.Flow.State == "done" &&
		!d.finalMetricsPending() &&
		d.CardsLoaded && d.CardsError == "" && !d.CardsStale && !d.CardsClipped
}

func (c *Client) cachedDoneCardCompare(requestID, projectName, goal string) (CardCompareDetail, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneCardCompareCache == nil {
		return CardCompareDetail{}, false
	}
	d, ok := c.doneCardCompareCache[requestID]
	if !ok {
		return CardCompareDetail{}, false
	}
	if projectName != "" {
		d.ProjectName = projectName
	}
	if goal != "" {
		d.RequestGoal = goal
	}
	d.Metrics = cloneMetricsReport(d.Metrics)
	d.CardTitles = cloneCardTitles(d.CardTitles)
	return d, true
}

func (c *Client) storeDoneCardCompare(d CardCompareDetail) {
	if !isSettledDoneCardCompare(d) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneCardCompareCache == nil {
		c.doneCardCompareCache = make(map[string]CardCompareDetail)
	}
	if len(c.doneCardCompareCache) >= maxDoneCardCompareCache {
		for k := range c.doneCardCompareCache {
			delete(c.doneCardCompareCache, k)
			break
		}
	}
	d.Metrics = cloneMetricsReport(d.Metrics)
	d.CardTitles = cloneCardTitles(d.CardTitles)
	d.SelectedCardID = ""
	d.LastSelectedIndex = 0
	d.ensureSelectedVisible = false
	d.selFirstLine = 0
	d.selLastLine = 0
	d.lastBodyHeight = 0
	d.hasSelBounds = false
	c.doneCardCompareCache[d.RequestID] = d
}

// FetchCardCompare loads request-level card comparison aggregates from
// GET /v1/stats/requests/{id} and bounded card titles from
// GET /acp/v1/requests/{id}/cards without per-card background polling.
func (c *Client) FetchCardCompare(ctx context.Context, requestID, projectName, goal string) CardCompareDetail {
	return c.FetchCardCompareWithOptions(ctx, requestID, projectName, goal, FetchCardCompareOptions{
		IncludeMetrics: true,
		IncludeCards:   true,
	})
}

// FetchCardCompareWithOptions loads stats request and/or bounded card titles
// independently, reusing settled done caches when Force is false and keeping
// opts.Prev* for any skipped section. When an included section fails, it
// reports the section error so mergeCardCompareFrame can retain previously
// loaded state and mark it stale.
func (c *Client) FetchCardCompareWithOptions(
	ctx context.Context,
	requestID, projectName, goal string,
	opts FetchCardCompareOptions,
) CardCompareDetail {
	if opts.Force {
		c.mu.Lock()
		delete(c.doneCardCompareCache, requestID)
		delete(c.doneReportCache, requestID)
		delete(c.doneAgentCompareCache, requestID)
		c.clearDoneCardHistoryForRequestLocked(requestID)
		c.mu.Unlock()
	} else if cached, ok := c.cachedDoneCardCompare(requestID, projectName, goal); ok {
		return cached
	}

	detail := CardCompareDetail{
		RequestID:   requestID,
		ProjectName: projectName,
		RequestGoal: goal,
		Loaded:      true,
	}

	if opts.IncludeMetrics {
		if !opts.Force {
			if cachedRep, ok := c.cachedDoneRequestReport(requestID, projectName, goal); ok &&
				cachedRep.Metrics != nil && cachedRep.MetricsCardsError == "" {
				detail.Metrics = cachedRep.Metrics
			}
		}
		if detail.Metrics == nil {
			rep, cardsErr, err := c.requestMetricsForReportInternal(ctx, requestID)
			switch {
			case err != nil:
				detail.MetricsError = formatLoadErrorRU(err)
			case cardsErr != nil:
				detail.MetricsCardsError = formatLoadErrorRU(cardsErr)
				detail.MetricsError = detail.MetricsCardsError
			default:
				detail.Metrics = &rep
			}
		}
	} else {
		detail.Metrics = cloneMetricsReport(opts.PrevMetrics)
		detail.MetricsError = opts.PrevMetricsError
		detail.MetricsCardsError = opts.PrevMetricsCardsError
		detail.MetricsStale = opts.PrevMetricsStale
	}

	if opts.IncludeCards {
		if cards, clipped, err := c.ListCardsBounded(ctx, requestID); err == nil {
			titles := make(map[string]string, len(cards))
			sec := c.secret()
			for _, card := range cards {
				titles[card.ID] = SanitizeInline(RedactSecret(card.Title, sec))
			}
			detail.CardTitles = titles
			detail.CardsLoaded = true
			detail.CardsClipped = clipped
		} else {
			detail.CardsError = formatLoadErrorRU(err)
		}
	} else {
		detail.CardTitles = cloneCardTitles(opts.PrevCardTitles)
		detail.CardsLoaded = opts.PrevCardsLoaded
		detail.CardsError = opts.PrevCardsError
		detail.CardsStale = opts.PrevCardsStale
		detail.CardsClipped = opts.PrevCardsClipped
	}

	c.storeDoneCardCompare(detail)
	return detail
}

// mergeCardCompareFrame reconciles a newly fetched CardCompareDetail onto prev,
// retaining previously loaded metrics or titles with stale flags on failed
// refreshes while preserving SelectedCardID and LastSelectedIndex.
func mergeCardCompareFrame(prev *CardCompareDetail, detail CardCompareDetail) *CardCompareDetail {
	if detail.ProjectName == "" {
		detail.ProjectName = prev.ProjectName
	}
	if detail.RequestGoal == "" {
		detail.RequestGoal = prev.RequestGoal
	}
	if !detail.hasUsableMetrics() && (detail.MetricsError != "" || detail.MetricsCardsError != "") && prev.hasUsableMetrics() {
		detail.Metrics = prev.Metrics
		detail.MetricsCardsError = ""
		detail.MetricsStale = true
	}
	if !detail.CardsLoaded && detail.CardsError != "" && len(prev.CardTitles) > 0 {
		detail.CardTitles = cloneCardTitles(prev.CardTitles)
		detail.CardsLoaded = prev.CardsLoaded
		detail.CardsClipped = prev.CardsClipped
		detail.CardsStale = true
	}
	detail.SelectedCardID = prev.SelectedCardID
	detail.LastSelectedIndex = prev.LastSelectedIndex
	detail.ensureSelectedVisible = prev.ensureSelectedVisible
	copyDetail := detail
	reconcileCardCompareSelection(&copyDetail)
	return &copyDetail
}

func reconcileCardCompareSelection(d *CardCompareDetail) {
	if d == nil || !d.hasUsableMetrics() || len(d.Metrics.Cards) == 0 {
		if d != nil {
			d.SelectedCardID = ""
			d.LastSelectedIndex = 0
		}
		return
	}
	cards := d.Metrics.Cards
	if d.SelectedCardID != "" {
		for i, c := range cards {
			if c.CardID == d.SelectedCardID {
				d.LastSelectedIndex = i
				return
			}
		}
	}
	idx := d.LastSelectedIndex
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cards) {
		idx = len(cards) - 1
	}
	d.SelectedCardID = cards[idx].CardID
	d.LastSelectedIndex = idx
}

func (d *CardCompareDetail) selectedCardIndex() int {
	if d == nil || !d.hasUsableMetrics() || len(d.Metrics.Cards) == 0 {
		return -1
	}
	for i, c := range d.Metrics.Cards {
		if c.CardID == d.SelectedCardID {
			return i
		}
	}
	return 0
}

type cardCompareLeaders struct {
	TimeLine             string
	TokenLine            string
	TimeLeaderIDs        map[string]bool
	TokenLeaderIDs       map[string]bool
	TimeCoveragePartial  bool
	TokenCoveragePartial bool
}

func cardDisplayName(cardID string, titles map[string]string, secret string) string {
	if titles != nil {
		if raw, ok := titles[cardID]; ok {
			if clean := SanitizeInline(RedactSecret(raw, secret)); clean != "" {
				return clean
			}
		}
	}
	return "карточка " + ShortID(cardID)
}

func joinLeaderCardNames(indices []int, cards []store.RequestCardSummary, titles map[string]string, secret string) string {
	if len(indices) == 0 {
		return "—"
	}
	names := make([]string, 0, min(len(indices), 2))
	for i := 0; i < len(indices) && i < 2; i++ {
		names = append(names, cardDisplayName(cards[indices[i]].CardID, titles, secret))
	}
	if len(indices) > 2 {
		return fmt.Sprintf("%s и ещё %d", strings.Join(names, ", "), len(indices)-2)
	}
	return strings.Join(names, ", ")
}

func computeCardCompareLeaders(cards []store.RequestCardSummary, titles map[string]string, secret string) cardCompareLeaders {
	res := cardCompareLeaders{
		TimeLeaderIDs:  make(map[string]bool),
		TokenLeaderIDs: make(map[string]bool),
	}
	if len(cards) == 0 {
		res.TimeLine = "—"
		res.TokenLine = "—"
		return res
	}
	computeDeveloperTimeLeader(cards, titles, secret, &res)
	computeDeveloperTokenLeader(cards, titles, secret, &res)
	return res
}

func computeDeveloperTimeLeader(cards []store.RequestCardSummary, titles map[string]string, secret string, res *cardCompareLeaders) {
	var (
		knownCount   int
		unknownCount int
		unavailCount int
		partialCount int
		openCards    int
		maxMS        int64
		leaders      []int
	)
	for i, c := range cards {
		eff := c.DeveloperEffort
		if eff.OpenTurns > 0 {
			openCards++
		}
		if eff.WallClockActiveMS == nil {
			if eff.UnknownDurationTurns > 0 {
				unknownCount++
			} else {
				unavailCount++
			}
			continue
		}
		knownCount++
		if eff.UnknownDurationTurns > 0 {
			partialCount++
		}
		val := *eff.WallClockActiveMS
		if len(leaders) == 0 || val > maxMS {
			maxMS = val
			leaders = []int{i}
		} else if val == maxMS {
			leaders = append(leaders, i)
		}
	}
	incompleteCards := unknownCount + unavailCount + partialCount
	res.TimeCoveragePartial = incompleteCards > 0

	switch {
	case knownCount == 0:
		if unknownCount > 0 {
			res.TimeLine = fmt.Sprintf("неизв. (неизв. длит. у %d из %d карт.)", unknownCount, len(cards))
		} else {
			res.TimeLine = "н/д"
		}
	case maxMS == 0:
		if incompleteCards > 0 {
			res.TimeLine = fmt.Sprintf("не определён (по изв. 0с; неполн./неизв. у %d из %d карт.)", incompleteCards, len(cards))
		} else {
			res.TimeLine = "нет (у всех 0с)"
		}
	default:
		for _, idx := range leaders {
			res.TimeLeaderIDs[cards[idx].CardID] = true
		}
		names := joinLeaderCardNames(leaders, cards, titles, secret)
		line := fmt.Sprintf("%s — %s", names, FormatReportDurationMS(&maxMS))
		if len(leaders) > 1 {
			line += " (равенство)"
		}
		if incompleteCards > 0 {
			line += fmt.Sprintf(" (по изв.; неполн./неизв. у %d из %d карт.)", incompleteCards, len(cards))
		}
		if openCards > 0 {
			line += " (есть акт. ход)"
		}
		res.TimeLine = line
	}
}

func computeDeveloperTokenLeader(cards []store.RequestCardSummary, titles map[string]string, secret string, res *cardCompareLeaders) {
	var (
		overflowIdx  []int
		knownCount   int
		unknownCount int
		partialCount int
		maxTok       int64
		leaders      []int
	)
	for i, c := range cards {
		tok := c.Usage.TotalTokens
		if tok.Overflow {
			overflowIdx = append(overflowIdx, i)
			continue
		}
		if tok.TotalTurns == 0 {
			continue
		}
		if tok.Total == nil {
			unknownCount++
			continue
		}
		knownCount++
		if tok.MissingTurns > 0 {
			partialCount++
		}
		val := *tok.Total
		if len(leaders) == 0 || val > maxTok {
			maxTok = val
			leaders = []int{i}
		} else if val == maxTok {
			leaders = append(leaders, i)
		}
	}
	incompleteCards := unknownCount + partialCount
	res.TokenCoveragePartial = incompleteCards > 0 || len(overflowIdx) > 0

	switch {
	case len(overflowIdx) > 0:
		names := joinLeaderCardNames(overflowIdx, cards, titles, secret)
		res.TokenLine = fmt.Sprintf("переполн. у %s (точное сравнение невозможно)", names)
	case knownCount == 0:
		if unknownCount > 0 {
			res.TokenLine = fmt.Sprintf("неизв. (нет данных по токенам у %d из %d карт.)", unknownCount, len(cards))
		} else {
			res.TokenLine = "— (0 ходов разработчика)"
		}
	case maxTok == 0:
		if incompleteCards > 0 {
			res.TokenLine = fmt.Sprintf("не определён (по учтённым 0; неполн./неизв. у %d из %d карт.)", incompleteCards, len(cards))
		} else {
			res.TokenLine = "нет (у всех 0)"
		}
	default:
		for _, idx := range leaders {
			res.TokenLeaderIDs[cards[idx].CardID] = true
		}
		names := joinLeaderCardNames(leaders, cards, titles, secret)
		var line string
		if len(leaders) == 1 {
			tok := cards[leaders[0]].Usage.TotalTokens
			line = fmt.Sprintf("%s — %d (%d/%d ход.)", names, maxTok, tok.ReportedTurns, tok.TotalTurns)
		} else {
			line = fmt.Sprintf("%s — %d (равенство)", names, maxTok)
		}
		if incompleteCards > 0 {
			line += fmt.Sprintf(" (по учтённым; неполн./неизв. у %d из %d карт.)", incompleteCards, len(cards))
		}
		res.TokenLine = line
	}
}
