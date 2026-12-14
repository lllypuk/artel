package efficiency

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const maxEnumeratedMissingRounds = 32

func reviewStateRank(state string) int {
	switch state {
	case "passed", "failed", "degraded", "error", "interrupted":
		return 3
	case "running":
		return 2
	case "pending":
		return 1
	default:
		return 0
	}
}

func isTerminalReviewState(state string) bool {
	return reviewStateRank(state) == 3
}

func reviewConflict(a, b RequestReview) bool {
	if !isTerminalReviewState(a.State) || !isTerminalReviewState(b.State) {
		return false
	}
	return a.State != b.State ||
		a.GatePassed != b.GatePassed ||
		a.GatingCount != b.GatingCount ||
		a.HeadRevision != b.HeadRevision
}

// preferReview returns true if candidate should replace current in an
// order-independent way (terminal > running > pending, then later timestamps,
// then richer findings/gating, then canonical JSON tie-breaker).
func preferReview(candidate, current RequestReview) bool {
	rc, rcur := reviewStateRank(candidate.State), reviewStateRank(current.State)
	if rc != rcur {
		return rc > rcur
	}
	if cmp := compareInstants(candidate.FinishedAt, current.FinishedAt); cmp != 0 {
		return cmp > 0
	}
	if cmp := compareInstants(candidate.StartedAt, current.StartedAt); cmp != 0 {
		return cmp > 0
	}
	if cmp := compareInstants(candidate.CreatedAt, current.CreatedAt); cmp != 0 {
		return cmp > 0
	}
	if len(candidate.Findings) != len(current.Findings) {
		return len(candidate.Findings) > len(current.Findings)
	}
	if candidate.GatingCount != current.GatingCount {
		return candidate.GatingCount > current.GatingCount
	}
	ca, _ := json.Marshal(candidate)
	cb, _ := json.Marshal(current)
	return string(ca) > string(cb)
}

func (s *analysisState) deduplicateSortedReviews(requestID string, raw []RequestReview) []RequestReview {
	byID := make(map[string]RequestReview, len(raw))
	conflictSeen := make(map[string]bool)
	for _, rev := range raw {
		prev, exists := byID[rev.ID]
		if !exists {
			byID[rev.ID] = rev
			continue
		}
		if reviewConflict(prev, rev) && !conflictSeen[rev.ID] {
			conflictSeen[rev.ID] = true
			s.warnings = append(s.warnings, Warning{
				Code:    "conflicting_review_duplicate",
				Scope:   requestID + "/" + rev.ID,
				Message: fmt.Sprintf("Для раунда ревью %s обнаружены противоречивые финальные записи (%s vs %s); выбор выполнен детерминированно, требуется сверка исходных выгрузок.", rev.ID, prev.State, rev.State),
			})
		}
		if preferReview(rev, prev) {
			byID[rev.ID] = rev
		}
	}
	dedup := make([]RequestReview, 0, len(byID))
	for _, rev := range byID {
		dedup = append(dedup, rev)
	}
	sort.Slice(dedup, func(i, j int) bool {
		if dedup[i].Round != dedup[j].Round {
			return dedup[i].Round < dedup[j].Round
		}
		if cmp := compareInstants(dedup[i].CreatedAt, dedup[j].CreatedAt); cmp != 0 {
			return cmp < 0
		}
		return dedup[i].ID < dedup[j].ID
	})
	return dedup
}

func computeMissingRounds(seenRounds map[int]bool, maxRound int) ([]int, int) {
	if maxRound <= 0 {
		return nil, 0
	}
	missingCount := maxRound - len(seenRounds)
	if missingCount <= 0 {
		return nil, 0
	}
	var listed []int
	for r := 1; r <= maxRound && len(listed) < maxEnumeratedMissingRounds; r++ {
		if !seenRounds[r] {
			listed = append(listed, r)
		}
	}
	return listed, missingCount
}

type reviewPageSpan struct {
	minRound  int
	maxRound  int
	nextAfter int64
}

// evaluateReviewPagination proves whether paginated `request_reviews` pages for
// requestID form a genuinely terminated chain. A stale page with next_after=0
// alongside a fresher page with next_after>0 covering the same rounds is treated
// as unclosed because no continuation page exists strictly beyond the cursor.
func evaluateReviewPagination(pages []LoadedArtifact, requestID string) (terminated bool, unclosed bool) {
	var spans []reviewPageSpan
	overallMax := 0
	for _, p := range pages {
		if p.Kind != "request_reviews" {
			continue
		}
		minR, maxR := 0, 0
		for _, rev := range p.Reviews {
			if rev.RequestID != requestID {
				continue
			}
			if minR == 0 || rev.Round < minR {
				minR = rev.Round
			}
			if rev.Round > maxR {
				maxR = rev.Round
			}
		}
		if maxR == 0 {
			continue
		}
		if maxR > overallMax {
			overallMax = maxR
		}
		spans = append(spans, reviewPageSpan{minRound: minR, maxRound: maxR, nextAfter: p.NextAfter})
	}
	if len(spans) == 0 {
		return false, false
	}
	for _, sp := range spans {
		if sp.nextAfter <= 0 {
			continue
		}
		continued := false
		for _, other := range spans {
			if other.minRound > sp.maxRound {
				continued = true
				break
			}
		}
		if !continued {
			return false, true
		}
	}
	for _, sp := range spans {
		if sp.nextAfter == 0 && sp.maxRound == overallMax {
			return true, false
		}
	}
	return false, true
}

func deduplicateTransitions(raw []CardTransition) []CardTransition {
	if len(raw) <= 1 {
		return raw
	}
	type trKey struct {
		reqID, cardID, from, to, createdAt string
		version                            int64
	}
	seen := make(map[trKey]bool, len(raw))
	out := make([]CardTransition, 0, len(raw))
	for _, tr := range raw {
		k := trKey{
			reqID:     tr.RequestID,
			cardID:    tr.CardID,
			from:      tr.From,
			to:        tr.To,
			createdAt: tr.CreatedAt,
			version:   tr.Version,
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, tr)
	}
	return out
}

func parseLiveBlockedRequests(raw json.RawMessage) *int {
	if len(raw) == 0 {
		return nil
	}
	var snap struct {
		Counts *struct {
			BlockedRequests *int `json:"blocked_requests"`
		} `json:"counts"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil || snap.Counts == nil {
		return nil
	}
	return snap.Counts.BlockedRequests
}

// mergeCardsAcrossDisjointSlices merges per-card additive metrics, stage times,
// and latest lifecycle state across chronologically ordered disjoint [from, to)
// slices of a single request so earlier-slice card work is never dropped.
func mergeCardsAcrossDisjointSlices(slices []*RequestMetricsReport) []CardAnalysis {
	byID := make(map[string]*CardAnalysis)
	var order []string
	for _, sl := range slices {
		for _, c := range sl.Cards {
			acc, ok := byID[c.CardID]
			if !ok {
				copied := cardSummaryToAnalysis(c)
				byID[c.CardID] = &copied
				order = append(order, c.CardID)
				continue
			}
			mergeCardAnalysis(acc, c)
		}
	}
	out := make([]CardAnalysis, 0, len(order))
	for _, id := range order {
		acc := byID[id]
		acc.Derived = computeDerived(acc.Usage)
		out = append(out, *acc)
	}
	return out
}

func cardSummaryToAnalysis(c RequestCardSummary) CardAnalysis {
	stages := make(map[string]StageTimeMetric, len(c.StageTime))
	for k, v := range c.StageTime {
		stages[k] = v
	}
	return CardAnalysis{
		CardID:                 c.CardID,
		State:                  c.State,
		LeadTimeMS:             copyInt64Ptr(c.LeadTimeMS),
		ReviewSubmissions:      c.Quality.ReviewSubmissions,
		ReviewReturns:          c.Quality.ReviewReturns,
		ReworkReturns:          c.Quality.ReworkReturns,
		FirstPassAccepted:      copyBoolPtr(c.Quality.FirstPassAccepted),
		DeveloperEffort:        c.DeveloperEffort,
		Usage:                  c.Usage,
		Derived:                computeDerived(c.Usage),
		StageTime:              stages,
		QueueTimeInPeriod:      c.QueueTimeInPeriod,
		DependencyWaitInPeriod: c.DependencyWaitInPeriod,
	}
}

func mergeCardAnalysis(acc *CardAnalysis, c RequestCardSummary) {
	// For a chronologically later slice where the card exists, overwrite state,
	// lead_time_ms, and first_pass_accepted unconditionally (even when nil, e.g.
	// after a done -> development reopen).
	if c.State != "" && c.State != "not_created" {
		acc.State = c.State
		acc.LeadTimeMS = copyInt64Ptr(c.LeadTimeMS)
		acc.FirstPassAccepted = copyBoolPtr(c.Quality.FirstPassAccepted)
	}
	acc.ReviewSubmissions += c.Quality.ReviewSubmissions
	acc.ReviewReturns += c.Quality.ReviewReturns
	acc.ReworkReturns += c.Quality.ReworkReturns
	acc.DeveloperEffort = mergeEffort(acc.DeveloperEffort, c.DeveloperEffort, true)
	acc.Usage = mergeUsage(acc.Usage, c.Usage)
	if acc.StageTime == nil {
		acc.StageTime = make(map[string]StageTimeMetric, len(c.StageTime))
	}
	for _, st := range canonicalStages {
		if m, ok := c.StageTime[st]; ok {
			acc.StageTime[st] = mergeSameCardStageMetric(acc.StageTime[st], m)
		}
	}
	acc.QueueTimeInPeriod = mergeSameCardStageMetric(acc.QueueTimeInPeriod, c.QueueTimeInPeriod)
	acc.DependencyWaitInPeriod = mergeSameCardStageMetric(acc.DependencyWaitInPeriod, c.DependencyWaitInPeriod)
}

func mergeRequestAutonomyAcrossDisjointSlices(slices []*RequestMetricsReport) RequestAutonomyMetrics {
	last := slices[len(slices)-1].Autonomy
	out := RequestAutonomyMetrics{
		OwnerDecisionsOpenAtEnd:           last.OwnerDecisionsOpenAtEnd,
		CompletedWithoutRecordedOwnerHelp: copyBoolPtr(last.CompletedWithoutRecordedOwnerHelp),
		DecisionFree:                      copyBoolPtr(last.DecisionFree),
		ConfirmedRecoveryFree:             copyBoolPtr(last.ConfirmedRecoveryFree),
	}
	for _, sl := range slices {
		out.OwnerDecisionsAsked += sl.Autonomy.OwnerDecisionsAsked
		out.OwnerDecisionsAnswered += sl.Autonomy.OwnerDecisionsAnswered
		out.OwnerMessages += sl.Autonomy.OwnerMessages
		out.ConfirmedOperationalRecoveries += sl.Autonomy.ConfirmedOperationalRecoveries
		out.OtherOwnerContactMessages += sl.Autonomy.OtherOwnerContactMessages
	}
	return out
}

func copyBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func mergeQualityAcrossDisjointSlices(slices []*RequestMetricsReport) QualityMetrics {
	var q QualityMetrics
	for _, sl := range slices {
		q.ReviewSubmissions += sl.Quality.ReviewSubmissions
		q.ReviewReturns += sl.Quality.ReviewReturns
		q.ReworkReturns += sl.Quality.ReworkReturns
		q.CompletedCards += sl.Quality.CompletedCards
		q.ReviewedCompletedCards += sl.Quality.ReviewedCompletedCards
		q.UnreviewedCompletedCards += sl.Quality.UnreviewedCompletedCards
		q.FirstPassAcceptedCards += sl.Quality.FirstPassAcceptedCards
		q.CompletedReviewIterations += sl.Quality.CompletedReviewIterations
	}
	if q.ReviewedCompletedCards > 0 {
		rate := float64(q.FirstPassAcceptedCards) / float64(q.ReviewedCompletedCards)
		q.FirstPassAcceptanceRate = &rate
		avg := float64(q.CompletedReviewIterations) / float64(q.ReviewedCompletedCards)
		q.AvgIterationsPerReviewedCard = &avg
	}
	return q
}

func combinedWindowSpan(slices []*RequestMetricsReport) MetricsWindow {
	first := slices[0].Window
	last := slices[len(slices)-1].Window
	maxAsOf := first.AsOf
	for _, sl := range slices[1:] {
		if compareInstants(sl.Window.AsOf, maxAsOf) > 0 {
			maxAsOf = sl.Window.AsOf
		}
	}
	return MetricsWindow{
		AsOf: maxAsOf,
		From: first.From,
		To:   last.To,
	}
}

func sortReportsByPeriod(list []*RequestMetricsReport) {
	sort.Slice(list, func(i, j int) bool {
		pi := parseWindow(list[i].Window)
		pj := parseWindow(list[j].Window)
		// Open start (from == nil) always comes chronologically first.
		if pi.hasFrom != pj.hasFrom {
			return !pi.hasFrom
		}
		if pi.hasFrom && pj.hasFrom && !pi.from.Equal(pj.from) {
			return pi.from.Before(pj.from)
		}
		ei, ej := pi.effectiveEnd(), pj.effectiveEnd()
		if !ei.Equal(ej) {
			return ei.Before(ej)
		}
		return compareInstants(list[i].Window.AsOf, list[j].Window.AsOf) < 0
	})
}

func sortReportsByAsOf(list []*RequestMetricsReport) {
	sort.Slice(list, func(i, j int) bool {
		return compareInstants(list[i].Window.AsOf, list[j].Window.AsOf) < 0
	})
}

func normalizeHistoricalState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done":
		return "закрыт"
	case "in_progress":
		return "в работе (на конец периода)"
	case "todo":
		return "todo (на конец периода)"
	case "not_created":
		return "не создан (на конец периода)"
	case "unknown_state":
		return "неизвестно (на конец периода)"
	default:
		return strings.TrimSpace(state) + " (на конец периода)"
	}
}
