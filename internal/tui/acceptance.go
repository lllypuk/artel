package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	maxDoneAcceptanceCache       = 32
	maxAcceptanceTransitionCards = 16
)

// CardReopenInfo holds bounded transition-derived reopen and post-review return
// counts for one candidate card whose rework_returns exceed review_returns.
type CardReopenInfo struct {
	Reopens            int
	OtherPostReview    int
	LatestTransitionAt string
	Loaded             bool
	Clipped            bool
	Stale              bool
	Error              string
}

// RequestAcceptanceDetail holds the read-only "Приёмка и помощь" screen for
// one selected request, built strictly on demand from:
//   - GET /v1/stats/requests/{id} (stats request)
//   - GET /v1/stats/requests/{id}/reviews (stats reviews)
//   - Bounded request history as needed:
//   - GET /acp/v1/requests/{id} (request protocol version and closure timestamp)
//   - GET /acp/v1/requests/{id}/cards (card titles and review/acceptance state when cards or blockers exist)
//   - GET /acp/v1/requests/{id}/cards/{card}/transitions (only for cards where rework_returns > review_returns)
//   - GET /acp/v1/requests/{id}/decisions (only when owner decisions exist)
//   - GET /acp/v1/requests/{id}/reviews (only when coordinator is actively blocked, for review stop_reason/details)
//
// Each source is isolated so a failure in one section never hides or fabricates
// zeros for the others, and stale/incomplete snapshots never look like confirmed
// autonomous acceptance.
type RequestAcceptanceDetail struct {
	RequestID              string
	ProjectName            string
	RequestGoal            string
	RequestState           string
	ProtocolVersion        string
	RequestCompletedAt     string
	RequestLoaded          bool
	RequestError           string
	RequestStale           bool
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
	CardTitles             map[string]string
	Cards                  map[string]domain.RequestCard
	CardsLoaded            bool
	CardsError             string
	CardsStale             bool
	CardsClipped           bool
	CardReopens            map[string]CardReopenInfo
	TransitionsLoaded      bool
	TransitionsError       string
	TransitionsStale       bool
	TransitionsClipped     bool
	TransitionsCapped      bool
	Decisions              []domain.RequestDecision
	DecisionsLoaded        bool
	DecisionsError         string
	DecisionsStale         bool
	DecisionsClipped       bool
	LatestReview           *domain.RequestReview
	LatestReviewLoaded     bool
	LatestReviewError      string
	LatestReviewStale      bool
	LatestReviewClipped    bool
}

// FetchRequestAcceptanceOptions controls caching and independent endpoint reads
// for the read-only "Приёмка и помощь" screen.
//
// IncludeHistory requests bounded card titles, candidate reopen transitions,
// and decisions strictly against fresh usable stats request metrics; when
// IncludeMetrics fails, dependent history endpoints are not queried against
// stale metrics and previously loaded history is preserved as stale.
type FetchRequestAcceptanceOptions struct {
	Force                      bool
	IncludeMetrics             bool
	IncludeReviews             bool
	IncludeHistory             bool
	RequestState               string
	PrevProtocolVersion        string
	PrevRequestCompletedAt     string
	PrevRequestLoaded          bool
	PrevRequestError           string
	PrevRequestStale           bool
	PrevMetrics                *store.RequestMetricsReport
	PrevMetricsError           string
	PrevMetricsCardsError      string
	PrevMetricsAcceptanceError string
	PrevMetricsAgentsError     string
	PrevMetricsStale           bool
	PrevReviews                *store.RequestReviewsMetricsReport
	PrevReviewsError           string
	PrevReviewsStale           bool
	PrevCardTitles             map[string]string
	PrevCards                  map[string]domain.RequestCard
	PrevCardsLoaded            bool
	PrevCardsError             string
	PrevCardsStale             bool
	PrevCardsClipped           bool
	PrevCardReopens            map[string]CardReopenInfo
	PrevTransitionsLoaded      bool
	PrevTransitionsError       string
	PrevTransitionsStale       bool
	PrevTransitionsClipped     bool
	PrevTransitionsCapped      bool
	PrevDecisions              []domain.RequestDecision
	PrevDecisionsLoaded        bool
	PrevDecisionsError         string
	PrevDecisionsStale         bool
	PrevDecisionsClipped       bool
	PrevLatestReview           *domain.RequestReview
	PrevLatestReviewLoaded     bool
	PrevLatestReviewError      string
	PrevLatestReviewStale      bool
	PrevLatestReviewClipped    bool
}

func cloneCardReopens(src map[string]CardReopenInfo) map[string]CardReopenInfo {
	if len(src) == 0 {
		return nil
	}
	cp := make(map[string]CardReopenInfo, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return cp
}

func cloneDecisions(src []domain.RequestDecision) []domain.RequestDecision {
	if src == nil {
		return nil
	}
	cp := make([]domain.RequestDecision, len(src))
	for i, d := range src {
		if d.Options != nil {
			opts := make([]string, len(d.Options))
			copy(opts, d.Options)
			d.Options = opts
		}
		cp[i] = d
	}
	return cp
}

func cloneRequestReview(src *domain.RequestReview) *domain.RequestReview {
	if src == nil {
		return nil
	}
	cp := *src
	if src.ExitCode != nil {
		code := *src.ExitCode
		cp.ExitCode = &code
	}
	if src.Sources != nil {
		s := *src.Sources
		if src.Sources.Degraded != nil {
			s.Degraded = append([]string(nil), src.Sources.Degraded...)
		}
		cp.Sources = &s
	}
	return &cp
}

func validateExternalCompletionRaw(raw json.RawMessage, expectedRequestID string) error {
	if isJSONNull(raw) {
		return nil
	}
	obj, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(obj, "request_id", "claimed", "observed") {
		return fmt.Errorf("%w: malformed external_completion", ErrUnavailable)
	}
	claimed, ok := decodeJSONObject(obj["claimed"])
	if !ok || !hasNonNullFields(claimed, "revision", "assistance_source") {
		return fmt.Errorf("%w: incomplete external_completion claimed fields", ErrUnavailable)
	}
	observed, ok := decodeJSONObject(obj["observed"])
	if !ok || !hasNonNullFields(observed, "recorded_at", "recorded_by_credential") {
		return fmt.Errorf("%w: incomplete external_completion observed fields", ErrUnavailable)
	}
	var ec domain.ExternalCompletion
	if err := json.Unmarshal(raw, &ec); err != nil {
		return fmt.Errorf("%w: invalid external_completion JSON", ErrUnavailable)
	}
	if ec.RequestID != expectedRequestID ||
		!domain.ValidGitRevision(ec.Claimed.Revision) ||
		!domain.ValidExternalAssistanceSource(ec.Claimed.AssistanceSource) ||
		ec.Observed.RecordedByCredential != domain.RequestOwner {
		return fmt.Errorf("%w: invalid external_completion values", ErrUnavailable)
	}
	if _, err := time.Parse(time.RFC3339Nano, ec.Observed.RecordedAt); err != nil {
		return fmt.Errorf("%w: invalid external_completion timestamp", ErrUnavailable)
	}
	return nil
}

func validateLiveAcceptanceRaw(raw json.RawMessage) error {
	live, ok := decodeJSONObject(raw)
	if !ok || !hasNonNullFields(live, "counts", "blocked", "waiting_for_owner") {
		return fmt.Errorf("%w: incomplete live acceptance section", ErrUnavailable)
	}
	counts, ok := decodeJSONObject(live["counts"])
	if !ok || !hasNonNullFields(counts, "blocked_assignments", "waiting_for_owner_decisions") {
		return fmt.Errorf("%w: incomplete live counts", ErrUnavailable)
	}
	var blocked []json.RawMessage
	if err := json.Unmarshal(live["blocked"], &blocked); err != nil || blocked == nil {
		return fmt.Errorf("%w: malformed live blocked list", ErrUnavailable)
	}
	for _, item := range blocked {
		obj, ok := decodeJSONObject(item)
		if !ok || !hasNonNullFields(obj, "participant", "role", "blocker") {
			return fmt.Errorf("%w: incomplete live blocked entry", ErrUnavailable)
		}
		blk, ok := decodeJSONObject(obj["blocker"])
		if !ok || !hasNonNullFields(blk, "kind") {
			return fmt.Errorf("%w: incomplete live blocker descriptor", ErrUnavailable)
		}
	}
	var waiting []json.RawMessage
	if err := json.Unmarshal(live["waiting_for_owner"], &waiting); err != nil || waiting == nil {
		return fmt.Errorf("%w: malformed live waiting_for_owner list", ErrUnavailable)
	}
	for _, item := range waiting {
		obj, ok := decodeJSONObject(item)
		if !ok || !hasNonNullFields(obj, "decision_id", "author", "created_at") {
			return fmt.Errorf("%w: incomplete live waiting_for_owner entry", ErrUnavailable)
		}
	}
	return nil
}

// validateRequestMetricsAcceptanceRaw verifies that a GET /v1/stats/requests/{id}
// payload includes the exact fields required by "Приёмка и помощь" so missing
// external_completion, live blockers, autonomy completion flags, or recovery
// counters never synthesize zeros or false confirmation of absence of help.
func validateRequestMetricsAcceptanceRaw(raw json.RawMessage, expectedRequestID string) error {
	root, ok := decodeJSONObject(raw)
	if !ok || !hasPresentFields(root, "external_completion") {
		return fmt.Errorf("%w: missing external_completion field", ErrUnavailable)
	}
	if err := validateExternalCompletionRaw(root["external_completion"], expectedRequestID); err != nil {
		return err
	}
	if err := validateLiveAcceptanceRaw(root["live"]); err != nil {
		return err
	}
	flow, ok := decodeJSONObject(root["flow"])
	if !ok || !hasNonNullFields(flow, "cards_completed", "cards_backlog") {
		return fmt.Errorf("%w: incomplete flow backlog", ErrUnavailable)
	}
	backlog, ok := decodeJSONObject(flow["cards_backlog"])
	if !ok || !hasNonNullFields(backlog, "total") {
		return fmt.Errorf("%w: incomplete flow cards_backlog", ErrUnavailable)
	}
	aut, ok := decodeJSONObject(root["autonomy"])
	if !ok || !hasPresentFields(aut, "completed_without_recorded_owner_help", "decision_free", "confirmed_recovery_free") {
		return fmt.Errorf("%w: incomplete autonomy flags", ErrUnavailable)
	}
	rel, ok := decodeJSONObject(root["reliability"])
	if !ok || !hasNonNullFields(rel,
		"total_turns", "blocked_turns", "confirmed_owner_unblocks",
		"follow_up_turns_after_failure", "follow_up_after_setup_retry",
		"follow_up_after_auto_requeue", "follow_up_after_owner_unblock",
	) {
		return fmt.Errorf("%w: incomplete reliability recovery counters", ErrUnavailable)
	}
	return nil
}

// validateRequestMetricsAgentsRaw verifies that the optional per-agent recovery
// breakdown in GET /v1/stats/requests/{id} is a non-null array whose entries
// contain non-null recovery counters so missing agent fields never synthesize
// zeros while keeping the request-level summary intact.
func validateRequestMetricsAgentsRaw(raw json.RawMessage) error {
	root, ok := decodeJSONObject(raw)
	if !ok {
		return fmt.Errorf("%w: incomplete agent recovery section", ErrUnavailable)
	}
	agentsRaw, exists := root["agents"]
	if !exists || len(agentsRaw) == 0 || isJSONNull(agentsRaw) {
		return fmt.Errorf("%w: missing agents recovery section", ErrUnavailable)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(agentsRaw, &items); err != nil || items == nil {
		return fmt.Errorf("%w: malformed agents recovery section", ErrUnavailable)
	}
	for _, item := range items {
		obj, ok := decodeJSONObject(item)
		if !ok || !hasNonNullFields(obj, "key", "reliability") {
			return fmt.Errorf("%w: incomplete agent recovery entry", ErrUnavailable)
		}
		keyObj, ok := decodeJSONObject(obj["key"])
		if !ok || !hasNonNullFields(keyObj, "role") {
			return fmt.Errorf("%w: incomplete agent recovery key", ErrUnavailable)
		}
		rel, ok := decodeJSONObject(obj["reliability"])
		if !ok || !hasNonNullFields(rel,
			"automatic_setup_retries", "automatic_setup_requeues",
			"confirmed_owner_unblocks", "blocked_turns",
		) {
			return fmt.Errorf("%w: incomplete agent recovery counters", ErrUnavailable)
		}
	}
	return nil
}

func (d *RequestAcceptanceDetail) hasUsableMetrics() bool {
	return d != nil && d.Metrics != nil && d.MetricsAcceptanceError == ""
}

func (d *RequestAcceptanceDetail) hasFreshMetrics() bool {
	return d.hasUsableMetrics() && d.MetricsError == "" && !d.MetricsStale
}

func (d *RequestAcceptanceDetail) hasFreshReviews() bool {
	return d != nil && d.Reviews != nil && d.ReviewsError == "" && !d.ReviewsStale
}

func (d *RequestAcceptanceDetail) finalMetricsPending() bool {
	if !d.hasUsableMetrics() {
		return false
	}
	if d.Reviews != nil && d.Reviews.RequestState == "done" && d.Metrics.Flow.State != "done" {
		return true
	}
	return d.Metrics.Flow.State == "done" &&
		(len(d.Metrics.Live.Running) != 0 || d.Metrics.Effort.Total.OpenTurns > 0 || d.Metrics.Reliability.OpenTurns > 0)
}

func (d *RequestAcceptanceDetail) finalReviewsPending() bool {
	if d == nil || d.Reviews == nil {
		return false
	}
	if d.hasUsableMetrics() && d.Metrics.Flow.State == "done" && d.Reviews.RequestState != "done" {
		return true
	}
	return d.Reviews.RequestState == "done" &&
		(d.Reviews.Revmux.ActiveRounds > 0 ||
			d.Reviews.ACP.Totals.Effort.Total.OpenTurns > 0 ||
			d.Reviews.ACP.Totals.Reliability.OpenTurns > 0 ||
			hasIntervalOpenTurns(d.Reviews.ACP.Intervals))
}

func acceptanceSnapshotsDisagree(d *RequestAcceptanceDetail) bool {
	if !d.hasFreshMetrics() || !d.hasFreshReviews() {
		return false
	}
	st := d.Metrics.Flow.State
	if st != "todo" && st != "in_progress" && !domain.IsRequestClosed(st) {
		return false
	}
	return st != d.Reviews.RequestState
}

func (d *RequestAcceptanceDetail) finalPending() bool {
	return d.finalMetricsPending() || d.finalReviewsPending()
}

func cardPostReviewReturns(c store.RequestCardSummary) int {
	return max(0, max(c.Quality.ReworkReturns, c.Quality.LifetimeReworkReturns)-c.Quality.ReviewReturns)
}

func candidateReopenCardIDs(m *store.RequestMetricsReport, metricsCardsErr string) []string {
	if m == nil || metricsCardsErr != "" {
		return nil
	}
	var ids []string
	for _, c := range m.Cards {
		if cardPostReviewReturns(c) > 0 {
			ids = append(ids, c.CardID)
		}
	}
	return ids
}

func acceptanceReopensCompleteAndConsistent(d RequestAcceptanceDetail) bool {
	if d.Metrics == nil || d.MetricsCardsError != "" {
		return false
	}
	postReview := max(0, d.Metrics.Quality.ReworkReturns-d.Metrics.Quality.ReviewReturns)
	sumCardPost := 0
	for _, c := range d.Metrics.Cards {
		cardPost := cardPostReviewReturns(c)
		sumCardPost += cardPost
		if cardPost == 0 {
			continue
		}
		info, ok := d.CardReopens[c.CardID]
		if !ok || !info.Loaded || info.Stale || info.Clipped || info.Reopens+info.OtherPostReview != cardPost {
			return false
		}
	}
	return sumCardPost == postReview
}

func acceptanceNeedsCards(m *store.RequestMetricsReport) bool {
	if m == nil {
		return false
	}
	return len(m.Cards) > 0 || len(m.Live.Blocked) > 0
}

func acceptanceNeedsDecisions(m *store.RequestMetricsReport) bool {
	if m == nil {
		return false
	}
	return m.Autonomy.OwnerDecisionsAsked > 0 ||
		m.Autonomy.OwnerDecisionsOpenAtEnd > 0 ||
		len(m.Live.WaitingForOwner) > 0
}

func acceptanceNeedsLatestReview(m *store.RequestMetricsReport) bool {
	if m == nil {
		return false
	}
	for _, b := range m.Live.Blocked {
		if b.Participant == domain.Coordinator {
			return true
		}
	}
	return false
}

func acceptanceHistoryHasError(d *RequestAcceptanceDetail) bool {
	if !d.hasUsableMetrics() {
		return false
	}
	if d.RequestError != "" {
		return true
	}
	if acceptanceNeedsCards(d.Metrics) && (!d.CardsLoaded || d.CardsError != "") {
		return true
	}
	if len(candidateReopenCardIDs(d.Metrics, d.MetricsCardsError)) > 0 && (!d.TransitionsLoaded || d.TransitionsError != "") {
		return true
	}
	if acceptanceNeedsDecisions(d.Metrics) && (!d.DecisionsLoaded || d.DecisionsError != "") {
		return true
	}
	if acceptanceNeedsLatestReview(d.Metrics) && (!d.LatestReviewLoaded || d.LatestReviewError != "") {
		return true
	}
	return false
}

func validateReviewRoundsIntegrity(rev *store.RequestReviewsMetricsReport) string {
	if rev == nil {
		return ""
	}
	if len(rev.Rounds) != rev.Revmux.TotalRounds {
		return fmt.Sprintf("неполный набор раундов (%d из %d)", len(rev.Rounds), rev.Revmux.TotalRounds)
	}
	seen := make(map[int]bool, len(rev.Rounds))
	for _, rd := range rev.Rounds {
		if rd.Round <= 0 || seen[rd.Round] {
			return "некорректные или дублирующиеся номера раундов"
		}
		seen[rd.Round] = true
	}
	return ""
}

func acceptanceHistorySectionSettled(needed, loaded bool, errMsg string, stale, clipped bool) bool {
	if !needed {
		return true
	}
	return loaded && errMsg == "" && !stale && !clipped
}

func acceptanceHistorySettled(d RequestAcceptanceDetail) bool {
	if d.MetricsAgentsError != "" || d.RequestError != "" || d.RequestStale || !acceptanceReopensCompleteAndConsistent(d) {
		return false
	}
	if !acceptanceHistorySectionSettled(acceptanceNeedsCards(d.Metrics), d.CardsLoaded, d.CardsError, d.CardsStale, d.CardsClipped) {
		return false
	}
	needTrans := len(candidateReopenCardIDs(d.Metrics, d.MetricsCardsError)) > 0
	if !acceptanceHistorySectionSettled(needTrans, d.TransitionsLoaded, d.TransitionsError, d.TransitionsStale, d.TransitionsClipped || d.TransitionsCapped) {
		return false
	}
	if !acceptanceHistorySectionSettled(acceptanceNeedsDecisions(d.Metrics), d.DecisionsLoaded, d.DecisionsError, d.DecisionsStale, d.DecisionsClipped) {
		return false
	}
	return acceptanceHistorySectionSettled(acceptanceNeedsLatestReview(d.Metrics), d.LatestReviewLoaded, d.LatestReviewError, d.LatestReviewStale, d.LatestReviewClipped)
}

func isSettledDoneAcceptance(d RequestAcceptanceDetail) bool {
	if !d.Loaded || !d.hasFreshMetrics() || d.MetricsCardsError != "" || !d.hasFreshReviews() {
		return false
	}
	if d.Metrics.Flow.State != "done" || d.Reviews.RequestState != "done" || d.finalPending() || acceptanceSnapshotsDisagree(&d) {
		return false
	}
	if validateReviewRoundsIntegrity(d.Reviews) != "" {
		return false
	}
	return acceptanceHistorySettled(d)
}

func (c *Client) cachedDoneRequestAcceptance(requestID, projectName, goal string) (RequestAcceptanceDetail, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneAcceptanceCache == nil {
		return RequestAcceptanceDetail{}, false
	}
	d, ok := c.doneAcceptanceCache[requestID]
	if !ok {
		return RequestAcceptanceDetail{}, false
	}
	if projectName != "" {
		d.ProjectName = projectName
	}
	if goal != "" {
		d.RequestGoal = goal
	}
	d.Metrics = cloneMetricsReport(d.Metrics)
	d.Reviews = cloneReviewsReport(d.Reviews)
	d.CardTitles = cloneCardTitles(d.CardTitles)
	d.Cards = cloneRequestCardsMap(d.Cards)
	d.CardReopens = cloneCardReopens(d.CardReopens)
	d.Decisions = cloneDecisions(d.Decisions)
	d.LatestReview = cloneRequestReview(d.LatestReview)
	return d, true
}

func (c *Client) storeDoneRequestAcceptance(d RequestAcceptanceDetail) {
	if !isSettledDoneAcceptance(d) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doneAcceptanceCache == nil {
		c.doneAcceptanceCache = make(map[string]RequestAcceptanceDetail)
	}
	if len(c.doneAcceptanceCache) >= maxDoneAcceptanceCache {
		for k := range c.doneAcceptanceCache {
			delete(c.doneAcceptanceCache, k)
			break
		}
	}
	d.Metrics = cloneMetricsReport(d.Metrics)
	d.Reviews = cloneReviewsReport(d.Reviews)
	d.CardTitles = cloneCardTitles(d.CardTitles)
	d.Cards = cloneRequestCardsMap(d.Cards)
	d.CardReopens = cloneCardReopens(d.CardReopens)
	d.Decisions = cloneDecisions(d.Decisions)
	d.LatestReview = cloneRequestReview(d.LatestReview)
	c.doneAcceptanceCache[d.RequestID] = d
}

// FetchRequestAcceptance loads the read-only "Приёмка и помощь" screen for one
// selected request from stats request, stats reviews, and bounded request
// history (card titles, candidate reopen transitions, and decisions as needed).
func (c *Client) FetchRequestAcceptance(ctx context.Context, requestID, projectName, goal string) RequestAcceptanceDetail {
	return c.FetchRequestAcceptanceWithOptions(ctx, requestID, projectName, goal, FetchRequestAcceptanceOptions{
		IncludeMetrics: true,
		IncludeReviews: true,
		IncludeHistory: true,
	})
}

// FetchRequestAcceptanceWithOptions loads stats request, stats reviews, and
// bounded request history independently.
//
// Cache policy:
//   - Settled done entries that already have an immutable external_completion
//     are returned directly from cache when Force is false.
//   - Settled done entries with external_completion == nil always re-read
//     GET /v1/stats/requests/{id} (bypassing doneAcceptanceCache and
//     doneReportCache for metrics) so a first external_completion recorded after
//     closure appears on reopen without pressing 'r', while reusing settled
//     reviews and consistent bounded history without extra HTTP requests.
//   - When Force is true, all cached entries for requestID are invalidated.
func (c *Client) FetchRequestAcceptanceWithOptions(
	ctx context.Context,
	requestID, projectName, goal string,
	opts FetchRequestAcceptanceOptions,
) RequestAcceptanceDetail {
	var cachedAcc RequestAcceptanceDetail
	var hasCachedAcc bool
	if opts.Force {
		c.invalidateRequestCaches(requestID)
	} else {
		cachedAcc, hasCachedAcc = c.cachedDoneRequestAcceptance(requestID, projectName, goal)
		if hasCachedAcc && cachedAcc.Metrics != nil && cachedAcc.Metrics.ExternalCompletion != nil {
			return cachedAcc
		}
	}

	detail := RequestAcceptanceDetail{
		RequestID:    requestID,
		ProjectName:  projectName,
		RequestGoal:  goal,
		RequestState: opts.RequestState,
		Loaded:       true,
	}

	var cachedRep RequestReportDetail
	var hasCachedRep bool
	if !opts.Force && (opts.IncludeMetrics || opts.IncludeReviews) {
		cachedRep, hasCachedRep = c.cachedDoneRequestReport(requestID, projectName, goal)
	}

	c.populateAcceptanceMetrics(ctx, requestID, opts, cachedRep, hasCachedRep, &detail)
	c.populateAcceptanceReviews(ctx, requestID, opts, cachedAcc, hasCachedAcc, cachedRep, hasCachedRep, &detail)
	c.populateAcceptanceHistory(ctx, requestID, opts, cachedAcc, hasCachedAcc, &detail)

	c.storeDoneRequestAcceptance(detail)
	return detail
}

func (c *Client) invalidateRequestCaches(requestID string) {
	c.mu.Lock()
	delete(c.doneAcceptanceCache, requestID)
	delete(c.doneReportCache, requestID)
	delete(c.doneCardCompareCache, requestID)
	delete(c.doneAgentCompareCache, requestID)
	c.clearDoneCardHistoryForRequestLocked(requestID)
	c.mu.Unlock()
}

func (c *Client) populateAcceptanceMetrics(
	ctx context.Context,
	requestID string,
	opts FetchRequestAcceptanceOptions,
	cachedRep RequestReportDetail,
	hasCachedRep bool,
	detail *RequestAcceptanceDetail,
) {
	if !opts.IncludeMetrics {
		detail.Metrics = cloneMetricsReport(opts.PrevMetrics)
		detail.MetricsError = opts.PrevMetricsError
		detail.MetricsCardsError = opts.PrevMetricsCardsError
		detail.MetricsAcceptanceError = opts.PrevMetricsAcceptanceError
		detail.MetricsAgentsError = opts.PrevMetricsAgentsError
		detail.MetricsStale = opts.PrevMetricsStale
		return
	}
	// Only reuse doneReportCache metrics when external_completion is already
	// recorded (immutable write-once). When external_completion is nil, always
	// re-read stats request so a completion recorded after done is never missed.
	if hasCachedRep && cachedRep.Metrics != nil && cachedRep.MetricsAcceptanceError == "" &&
		cachedRep.Metrics.ExternalCompletion != nil {
		detail.Metrics = cachedRep.Metrics
		detail.MetricsCardsError = cachedRep.MetricsCardsError
		detail.MetricsAgentsError = cachedRep.MetricsAgentsError
		return
	}
	res, err := c.requestMetricsForReportInternal(ctx, requestID)
	switch {
	case err != nil:
		detail.MetricsError = formatLoadErrorRU(err)
	case res.acceptanceErr != nil:
		detail.MetricsAcceptanceError = formatLoadErrorRU(res.acceptanceErr)
		detail.MetricsError = detail.MetricsAcceptanceError
	default:
		detail.Metrics = &res.rep
		if res.cardsErr != nil {
			detail.MetricsCardsError = formatLoadErrorRU(res.cardsErr)
		}
		if res.agentsErr != nil {
			detail.MetricsAgentsError = formatLoadErrorRU(res.agentsErr)
		}
	}
}

func (c *Client) populateAcceptanceReviews(
	ctx context.Context,
	requestID string,
	opts FetchRequestAcceptanceOptions,
	cachedAcc RequestAcceptanceDetail,
	hasCachedAcc bool,
	cachedRep RequestReportDetail,
	hasCachedRep bool,
	detail *RequestAcceptanceDetail,
) {
	if !opts.IncludeReviews {
		detail.Reviews = cloneReviewsReport(opts.PrevReviews)
		detail.ReviewsError = opts.PrevReviewsError
		detail.ReviewsStale = opts.PrevReviewsStale
		return
	}
	if hasCachedAcc && cachedAcc.Reviews != nil {
		detail.Reviews = cachedAcc.Reviews
		return
	}
	if hasCachedRep && cachedRep.Reviews != nil {
		detail.Reviews = cachedRep.Reviews
		return
	}
	if rev, err := c.RequestReviewsMetrics(ctx, requestID); err == nil {
		detail.Reviews = &rev
	} else {
		detail.ReviewsError = formatLoadErrorRU(err)
	}
}

func cachedAcceptanceHistoryStillValid(cached RequestAcceptanceDetail, fresh *store.RequestMetricsReport, metricsCardsErr string) bool {
	if fresh == nil || fresh.Flow.State != "done" || metricsCardsErr != "" || cached.Metrics == nil || acceptanceNeedsLatestReview(fresh) {
		return false
	}
	if len(fresh.Cards) != len(cached.Metrics.Cards) ||
		fresh.Quality.ReworkReturns != cached.Metrics.Quality.ReworkReturns ||
		fresh.Quality.ReviewReturns != cached.Metrics.Quality.ReviewReturns ||
		fresh.Autonomy.OwnerDecisionsAsked != cached.Metrics.Autonomy.OwnerDecisionsAsked ||
		fresh.Autonomy.OwnerDecisionsAnswered != cached.Metrics.Autonomy.OwnerDecisionsAnswered ||
		fresh.Autonomy.OwnerDecisionsOpenAtEnd != cached.Metrics.Autonomy.OwnerDecisionsOpenAtEnd {
		return false
	}
	probe := cached
	probe.Metrics = fresh
	probe.MetricsCardsError = metricsCardsErr
	return acceptanceReopensCompleteAndConsistent(probe)
}

func copyCachedAcceptanceHistory(cached RequestAcceptanceDetail, detail *RequestAcceptanceDetail) {
	detail.ProtocolVersion = cached.ProtocolVersion
	detail.RequestCompletedAt = cached.RequestCompletedAt
	detail.RequestLoaded = cached.RequestLoaded
	detail.CardTitles = cloneCardTitles(cached.CardTitles)
	detail.Cards = cloneRequestCardsMap(cached.Cards)
	detail.CardsLoaded = cached.CardsLoaded
	detail.CardsClipped = cached.CardsClipped
	detail.CardReopens = cloneCardReopens(cached.CardReopens)
	detail.TransitionsLoaded = cached.TransitionsLoaded
	detail.TransitionsClipped = cached.TransitionsClipped
	detail.TransitionsCapped = cached.TransitionsCapped
	detail.Decisions = cloneDecisions(cached.Decisions)
	detail.DecisionsLoaded = cached.DecisionsLoaded
	detail.DecisionsClipped = cached.DecisionsClipped
	detail.LatestReview = cloneRequestReview(cached.LatestReview)
	detail.LatestReviewLoaded = cached.LatestReviewLoaded
	detail.LatestReviewClipped = cached.LatestReviewClipped
}

func (c *Client) populateAcceptanceHistory(
	ctx context.Context,
	requestID string,
	opts FetchRequestAcceptanceOptions,
	cachedAcc RequestAcceptanceDetail,
	hasCachedAcc bool,
	detail *RequestAcceptanceDetail,
) {
	if !opts.IncludeHistory {
		copyPrevAcceptanceHistory(opts, detail)
		return
	}
	if !detail.hasUsableMetrics() {
		// Preserve prior history when metrics failed; mergeRequestAcceptanceFrame marks stale.
		copyPrevAcceptanceHistory(opts, detail)
		return
	}
	if hasCachedAcc && cachedAcceptanceHistoryStillValid(cachedAcc, detail.Metrics, detail.MetricsCardsError) {
		copyCachedAcceptanceHistory(cachedAcc, detail)
		return
	}
	c.fetchAcceptanceRequest(ctx, requestID, opts, detail)
	c.fetchAcceptanceCardTitles(ctx, requestID, detail)
	c.fetchAcceptanceCandidateReopens(ctx, requestID, detail)
	c.fetchAcceptanceDecisions(ctx, requestID, detail)
	c.fetchAcceptanceLatestReview(ctx, requestID, detail)
}

func copyPrevAcceptanceHistory(opts FetchRequestAcceptanceOptions, detail *RequestAcceptanceDetail) {
	detail.ProtocolVersion = opts.PrevProtocolVersion
	detail.RequestCompletedAt = opts.PrevRequestCompletedAt
	detail.RequestLoaded = opts.PrevRequestLoaded
	detail.RequestError = opts.PrevRequestError
	detail.RequestStale = opts.PrevRequestStale
	detail.CardTitles = cloneCardTitles(opts.PrevCardTitles)
	detail.Cards = cloneRequestCardsMap(opts.PrevCards)
	detail.CardsLoaded = opts.PrevCardsLoaded
	detail.CardsError = opts.PrevCardsError
	detail.CardsStale = opts.PrevCardsStale
	detail.CardsClipped = opts.PrevCardsClipped
	detail.CardReopens = cloneCardReopens(opts.PrevCardReopens)
	detail.TransitionsLoaded = opts.PrevTransitionsLoaded
	detail.TransitionsError = opts.PrevTransitionsError
	detail.TransitionsStale = opts.PrevTransitionsStale
	detail.TransitionsClipped = opts.PrevTransitionsClipped
	detail.TransitionsCapped = opts.PrevTransitionsCapped
	detail.Decisions = cloneDecisions(opts.PrevDecisions)
	detail.DecisionsLoaded = opts.PrevDecisionsLoaded
	detail.DecisionsError = opts.PrevDecisionsError
	detail.DecisionsStale = opts.PrevDecisionsStale
	detail.DecisionsClipped = opts.PrevDecisionsClipped
	detail.LatestReview = cloneRequestReview(opts.PrevLatestReview)
	detail.LatestReviewLoaded = opts.PrevLatestReviewLoaded
	detail.LatestReviewError = opts.PrevLatestReviewError
	detail.LatestReviewStale = opts.PrevLatestReviewStale
	detail.LatestReviewClipped = opts.PrevLatestReviewClipped
}

func (c *Client) fetchAcceptanceRequest(ctx context.Context, requestID string, opts FetchRequestAcceptanceOptions, detail *RequestAcceptanceDetail) {
	needCompletedAt := detail.Metrics != nil && detail.Metrics.Flow.State == "done" &&
		detail.Metrics.Flow.CompletedAt == nil && opts.PrevRequestCompletedAt == ""
	if !opts.Force && opts.PrevRequestLoaded && !needCompletedAt {
		detail.ProtocolVersion = opts.PrevProtocolVersion
		detail.RequestCompletedAt = opts.PrevRequestCompletedAt
		detail.RequestLoaded = true
		return
	}
	req, err := c.GetRequest(ctx, requestID)
	if err != nil {
		detail.RequestError = formatLoadErrorRU(err)
		return
	}
	detail.ProtocolVersion = req.ProtocolVersion
	if req.State == "done" && req.Result != nil && req.Result.CreatedAt != "" {
		detail.RequestCompletedAt = req.Result.CreatedAt
	}
	detail.RequestLoaded = true
}

func (c *Client) fetchAcceptanceCardTitles(ctx context.Context, requestID string, detail *RequestAcceptanceDetail) {
	if !acceptanceNeedsCards(detail.Metrics) {
		detail.CardsLoaded = true
		return
	}
	cards, clipped, err := c.ListCardsBounded(ctx, requestID)
	if err != nil {
		detail.CardsError = formatLoadErrorRU(err)
		return
	}
	titles := make(map[string]string, len(cards))
	byID := make(map[string]domain.RequestCard, len(cards))
	sec := c.secret()
	for _, card := range cards {
		titles[card.ID] = SanitizeInline(RedactSecret(card.Title, sec))
		byID[card.ID] = cloneRequestCard(card)
	}
	detail.CardTitles = titles
	detail.Cards = byID
	detail.CardsLoaded = true
	detail.CardsClipped = clipped
}

func countCardOtherPostReviewReturns(transitions []domain.CardTransition) int {
	n := 0
	for _, tr := range transitions {
		if tr.Action != "" {
			if tr.Action == domain.CardTransitionActionRework {
				switch tr.From {
				case "testing", "pull_request", "release":
					n++
				}
			}
			continue
		}
		if tr.To != "development" {
			continue
		}
		switch tr.From {
		case "testing", "pull_request", "release":
			n++
		}
	}
	return n
}

func (c *Client) fetchAcceptanceCandidateReopens(ctx context.Context, requestID string, detail *RequestAcceptanceDetail) {
	candidates := candidateReopenCardIDs(detail.Metrics, detail.MetricsCardsError)
	if len(candidates) == 0 {
		detail.TransitionsLoaded = true
		return
	}
	if len(candidates) > maxAcceptanceTransitionCards {
		detail.TransitionsCapped = true
		candidates = candidates[:maxAcceptanceTransitionCards]
	}
	reopens := make(map[string]CardReopenInfo, len(candidates))
	var firstErr string
	anyLoaded := false
	for _, cardID := range candidates {
		trs, clipped, err := c.ListCardTransitionsBounded(ctx, requestID, cardID)
		if err != nil {
			errMsg := formatLoadErrorRU(err)
			if firstErr == "" {
				firstErr = errMsg
			}
			reopens[cardID] = CardReopenInfo{Error: errMsg}
			continue
		}
		anyLoaded = true
		if clipped {
			detail.TransitionsClipped = true
		}
		latestTS := ""
		for _, tr := range trs {
			if detail.ProtocolVersion == domain.RequestProtocolReviewFlow && tr.Action == domain.CardTransitionActionCloseDone {
				continue
			}
			if tr.CreatedAt != "" {
				latestTS = tr.CreatedAt
			}
		}
		reopens[cardID] = CardReopenInfo{
			Reopens:            countCardReopens(trs),
			OtherPostReview:    countCardOtherPostReviewReturns(trs),
			LatestTransitionAt: latestTS,
			Loaded:             true,
			Clipped:            clipped,
		}
	}
	detail.CardReopens = reopens
	detail.TransitionsError = firstErr
	detail.TransitionsLoaded = anyLoaded || firstErr == ""
}

func (c *Client) fetchAcceptanceDecisions(ctx context.Context, requestID string, detail *RequestAcceptanceDetail) {
	if !acceptanceNeedsDecisions(detail.Metrics) {
		detail.DecisionsLoaded = true
		return
	}
	decs, clipped, err := c.ListDecisionsBounded(ctx, requestID)
	if err != nil {
		detail.DecisionsError = formatLoadErrorRU(err)
		return
	}
	redacted := make([]domain.RequestDecision, len(decs))
	for i, dec := range decs {
		redacted[i] = c.redactDecision(dec)
	}
	detail.Decisions = redacted
	detail.DecisionsLoaded = true
	detail.DecisionsClipped = clipped
}

func (c *Client) fetchAcceptanceLatestReview(ctx context.Context, requestID string, detail *RequestAcceptanceDetail) {
	if !acceptanceNeedsLatestReview(detail.Metrics) {
		detail.LatestReviewLoaded = true
		return
	}
	reviews, clipped, err := c.ListReviewsBounded(ctx, requestID)
	if err != nil {
		detail.LatestReviewError = formatLoadErrorRU(err)
		return
	}
	detail.LatestReviewLoaded = true
	detail.LatestReviewClipped = clipped
	if clipped || len(reviews) == 0 {
		// A prefix of ascending review history cannot identify the latest review.
		return
	}
	rv := reviews[0]
	for _, cand := range reviews[1:] {
		if cand.Round >= rv.Round {
			rv = cand
		}
	}
	rv.StopReason = RedactSecret(rv.StopReason, c.secret())
	detail.LatestReview = &rv
}

func mergeAcceptanceReopens(prev *RequestAcceptanceDetail, detail *RequestAcceptanceDetail) {
	if detail.TransitionsError == "" || len(prev.CardReopens) == 0 {
		return
	}
	merged := cloneCardReopens(detail.CardReopens)
	if merged == nil {
		merged = make(map[string]CardReopenInfo, len(prev.CardReopens))
	}
	for cardID, prevInfo := range prev.CardReopens {
		if !prevInfo.Loaded {
			continue
		}
		cur, ok := merged[cardID]
		if !ok || (!cur.Loaded && cur.Error != "") {
			staleCopy := prevInfo
			staleCopy.Stale = true
			if cur.Error != "" {
				staleCopy.Error = cur.Error
			}
			merged[cardID] = staleCopy
			detail.TransitionsStale = true
		}
	}
	detail.CardReopens = merged
}

func restorePrevAcceptanceHistoryAsStale(prev, detail *RequestAcceptanceDetail) {
	detail.ProtocolVersion = prev.ProtocolVersion
	detail.RequestCompletedAt = prev.RequestCompletedAt
	detail.RequestLoaded = prev.RequestLoaded
	detail.RequestError = prev.RequestError
	detail.RequestStale = prev.RequestStale || prev.RequestLoaded

	detail.CardTitles = cloneCardTitles(prev.CardTitles)
	detail.Cards = cloneRequestCardsMap(prev.Cards)
	detail.CardsLoaded = prev.CardsLoaded
	detail.CardsClipped = prev.CardsClipped
	detail.CardsError = prev.CardsError
	detail.CardsStale = prev.CardsStale || prev.CardsLoaded || len(prev.CardTitles) > 0 || len(prev.Cards) > 0

	detail.CardReopens = cloneCardReopens(prev.CardReopens)
	detail.TransitionsLoaded = prev.TransitionsLoaded
	detail.TransitionsClipped = prev.TransitionsClipped
	detail.TransitionsCapped = prev.TransitionsCapped
	detail.TransitionsError = prev.TransitionsError
	detail.TransitionsStale = prev.TransitionsStale || prev.TransitionsLoaded || len(prev.CardReopens) > 0

	detail.Decisions = cloneDecisions(prev.Decisions)
	detail.DecisionsLoaded = prev.DecisionsLoaded
	detail.DecisionsClipped = prev.DecisionsClipped
	detail.DecisionsError = prev.DecisionsError
	detail.DecisionsStale = prev.DecisionsStale || prev.DecisionsLoaded || len(prev.Decisions) > 0

	detail.LatestReview = cloneRequestReview(prev.LatestReview)
	detail.LatestReviewLoaded = prev.LatestReviewLoaded
	detail.LatestReviewClipped = prev.LatestReviewClipped
	detail.LatestReviewError = prev.LatestReviewError
	prevHadReview := prev.LatestReview != nil || (prev.LatestReviewLoaded && acceptanceNeedsLatestReview(prev.Metrics))
	detail.LatestReviewStale = prev.LatestReviewStale || prevHadReview
}

func mergeAcceptanceRequestMeta(prev, detail *RequestAcceptanceDetail) {
	if !detail.RequestLoaded && detail.RequestError != "" && prev.RequestLoaded {
		detail.ProtocolVersion = prev.ProtocolVersion
		detail.RequestCompletedAt = prev.RequestCompletedAt
		detail.RequestLoaded = prev.RequestLoaded
		detail.RequestStale = true
	} else if !detail.RequestLoaded && detail.RequestError == "" && prev.RequestLoaded {
		detail.ProtocolVersion = prev.ProtocolVersion
		detail.RequestCompletedAt = prev.RequestCompletedAt
		detail.RequestLoaded = prev.RequestLoaded
	}
}

func mergeAcceptanceCardsFrame(prev, detail *RequestAcceptanceDetail) {
	prevHasCards := len(prev.CardTitles) > 0 || len(prev.Cards) > 0
	if !detail.CardsLoaded && detail.CardsError != "" && prevHasCards {
		detail.CardTitles = cloneCardTitles(prev.CardTitles)
		detail.Cards = cloneRequestCardsMap(prev.Cards)
		detail.CardsLoaded = prev.CardsLoaded
		detail.CardsClipped = prev.CardsClipped
		detail.CardsStale = true
	} else if len(detail.CardTitles) == 0 && len(detail.Cards) == 0 && prevHasCards && detail.CardsError == "" && !detail.CardsLoaded {
		detail.CardTitles = cloneCardTitles(prev.CardTitles)
		detail.Cards = cloneRequestCardsMap(prev.Cards)
	}
}

func mergeAcceptanceHistoryFrame(prev, detail *RequestAcceptanceDetail, metricsFellBack bool) {
	if metricsFellBack {
		restorePrevAcceptanceHistoryAsStale(prev, detail)
		return
	}
	mergeAcceptanceRequestMeta(prev, detail)
	mergeAcceptanceCardsFrame(prev, detail)
	mergeAcceptanceReopens(prev, detail)
	if !detail.DecisionsLoaded && detail.DecisionsError != "" && prev.DecisionsLoaded {
		detail.Decisions = cloneDecisions(prev.Decisions)
		detail.DecisionsLoaded = prev.DecisionsLoaded
		detail.DecisionsClipped = prev.DecisionsClipped
		detail.DecisionsStale = true
	}
	prevHadReview := prev.LatestReview != nil || (prev.LatestReviewLoaded && acceptanceNeedsLatestReview(prev.Metrics))
	if !detail.LatestReviewLoaded && detail.LatestReviewError != "" && prevHadReview {
		detail.LatestReview = cloneRequestReview(prev.LatestReview)
		detail.LatestReviewLoaded = prev.LatestReviewLoaded
		detail.LatestReviewClipped = prev.LatestReviewClipped
		detail.LatestReviewStale = true
	}
}

// mergeRequestAcceptanceFrame reconciles a newly fetched RequestAcceptanceDetail
// onto prev, keeping previously loaded sections with explicit stale flags on
// refresh failures so transient errors never wipe loaded context or synthesize
// false confirmation of autonomous acceptance.
func mergeRequestAcceptanceFrame(prev *RequestAcceptanceDetail, detail RequestAcceptanceDetail) *RequestAcceptanceDetail {
	detail.ProjectName = firstNonEmpty(detail.ProjectName, prev.ProjectName)
	detail.RequestGoal = firstNonEmpty(detail.RequestGoal, prev.RequestGoal)
	detail.RequestState = firstNonEmpty(detail.RequestState, prev.RequestState)
	metricsFellBack := false
	if !detail.hasUsableMetrics() && (detail.MetricsError != "" || detail.MetricsAcceptanceError != "") && prev.hasUsableMetrics() {
		detail.Metrics = prev.Metrics
		detail.MetricsCardsError = prev.MetricsCardsError
		detail.MetricsAcceptanceError = ""
		detail.MetricsAgentsError = prev.MetricsAgentsError
		detail.MetricsStale = true
		metricsFellBack = true
	}
	if detail.Reviews == nil && detail.ReviewsError != "" && prev.Reviews != nil {
		detail.Reviews = prev.Reviews
		detail.ReviewsStale = true
	}
	mergeAcceptanceHistoryFrame(prev, &detail, metricsFellBack)
	copyDetail := detail
	return &copyDetail
}
