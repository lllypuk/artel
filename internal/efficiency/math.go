package efficiency

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	nonCachedRemainderNote           = "Разность total_tokens - cached_read_tokens приведена как сравнение переданных счётчиков; без отдельных полей input_tokens, output_tokens, cached_write_tokens и thought_tokens её состав и денежная стоимость неизвестны."
	nonCachedRemainderUnknownCovNote = "Разность total_tokens - cached_read_tokens и доля cached_read приведены как сравнение переданных агрегатов при неизвестном покрытии cached_read_tokens по ходам; состав разности и денежная стоимость неизвестны."
	revmuxExclusionNote              = "Отчёты artelctl stats учитывают только ходы ACP (координатор и разработчик) и не включают токены или стоимость моделей, запущенных внутри самого revmux."
)

var canonicalStages = []string{
	"planned",
	"development",
	"review",
	"testing",
	"pull_request",
	"release",
}

func usagePtr(u UsageMetrics) *UsageMetrics {
	return &u
}

func usageOrEmpty(u *UsageMetrics) UsageMetrics {
	if u == nil {
		return emptyUsage(0)
	}
	return *u
}

func intPtr(v int) *int {
	return &v
}

func int64Ptr(v int64) *int64 {
	return &v
}

func float64Ptr(v float64) *float64 {
	return &v
}

func addInt64Checked(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, true
	}
	if b < 0 && a < math.MinInt64-b {
		return 0, true
	}
	return a + b, false
}

func addFloat64Checked(a, b float64) (float64, bool) {
	if math.IsNaN(a) || math.IsInf(a, 0) || math.IsNaN(b) || math.IsInf(b, 0) {
		return 0, true
	}
	sum := a + b
	if math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0, true
	}
	return sum, false
}

func emptyCounter(turns int) UsageCounter {
	return UsageCounter{
		Total:         nil,
		Overflow:      false,
		ReportedTurns: 0,
		MissingTurns:  turns,
		TotalTurns:    turns,
	}
}

func fullCounter(turns int, val *int64) UsageCounter {
	if val == nil {
		return emptyCounter(turns)
	}
	v := *val
	return UsageCounter{
		Total:         &v,
		Overflow:      false,
		ReportedTurns: turns,
		MissingTurns:  0,
		TotalTurns:    turns,
	}
}

func unknownCoverageCounter(turns int, val *int64) UsageCounter {
	if val == nil {
		return emptyCounter(turns)
	}
	v := *val
	return UsageCounter{
		Total:           &v,
		Overflow:        false,
		ReportedTurns:   0,
		MissingTurns:    0,
		TotalTurns:      turns,
		CoverageUnknown: true,
	}
}

func emptyUsage(turns int) UsageMetrics {
	return UsageMetrics{
		ACPTurns:          turns,
		ModelCalls:        emptyCounter(turns),
		InputTokens:       emptyCounter(turns),
		OutputTokens:      emptyCounter(turns),
		CachedReadTokens:  emptyCounter(turns),
		CachedWriteTokens: emptyCounter(turns),
		ThoughtTokens:     emptyCounter(turns),
		TotalTokens:       emptyCounter(turns),
		Cost: UsageCostSummary{
			ByCurrency:    []CurrencyCost{},
			ReportedTurns: 0,
			MissingTurns:  turns,
			TotalTurns:    turns,
		},
	}
}

func mergeCounter(dst, src UsageCounter) UsageCounter {
	out := UsageCounter{
		ReportedTurns:   dst.ReportedTurns + src.ReportedTurns,
		MissingTurns:    dst.MissingTurns + src.MissingTurns,
		TotalTurns:      dst.TotalTurns + src.TotalTurns,
		Overflow:        dst.Overflow || src.Overflow,
		CoverageUnknown: dst.CoverageUnknown || src.CoverageUnknown,
	}
	if out.Overflow {
		out.Total = nil
		return out
	}
	switch {
	case dst.Total != nil && src.Total != nil:
		sum, ov := addInt64Checked(*dst.Total, *src.Total)
		if ov {
			out.Overflow = true
			out.Total = nil
		} else {
			out.Total = &sum
		}
	case dst.Total != nil:
		v := *dst.Total
		out.Total = &v
	case src.Total != nil:
		v := *src.Total
		out.Total = &v
	default:
		out.Total = nil
	}
	return out
}

func mergeCost(dst, src UsageCostSummary) UsageCostSummary {
	byCur := make(map[string]CurrencyCost, len(dst.ByCurrency)+len(src.ByCurrency))
	addEntry := func(entry CurrencyCost) {
		cur := strings.ToUpper(strings.TrimSpace(entry.Currency))
		if cur == "" {
			cur = "UNK"
		}
		prev, ok := byCur[cur]
		if !ok {
			copied := CurrencyCost{
				Currency:      cur,
				Overflow:      entry.Overflow,
				ReportedTurns: entry.ReportedTurns,
			}
			if !entry.Overflow && entry.Total != nil {
				v := *entry.Total
				copied.Total = &v
			}
			byCur[cur] = copied
			return
		}
		prev.ReportedTurns += entry.ReportedTurns
		prev.Overflow = prev.Overflow || entry.Overflow
		switch {
		case prev.Overflow:
			prev.Total = nil
		case prev.Total != nil && entry.Total != nil:
			sum, ov := addFloat64Checked(*prev.Total, *entry.Total)
			if ov {
				prev.Overflow = true
				prev.Total = nil
			} else {
				prev.Total = &sum
			}
		case entry.Total != nil:
			v := *entry.Total
			prev.Total = &v
		}
		byCur[cur] = prev
	}
	for _, c := range dst.ByCurrency {
		addEntry(c)
	}
	for _, c := range src.ByCurrency {
		addEntry(c)
	}
	keys := make([]string, 0, len(byCur))
	for k := range byCur {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	list := make([]CurrencyCost, 0, len(keys))
	for _, k := range keys {
		list = append(list, byCur[k])
	}
	return UsageCostSummary{
		ByCurrency:    list,
		ReportedTurns: dst.ReportedTurns + src.ReportedTurns,
		MissingTurns:  dst.MissingTurns + src.MissingTurns,
		TotalTurns:    dst.TotalTurns + src.TotalTurns,
	}
}

func mergeUsage(dst, src UsageMetrics) UsageMetrics {
	return UsageMetrics{
		ACPTurns:          dst.ACPTurns + src.ACPTurns,
		ModelCalls:        mergeCounter(dst.ModelCalls, src.ModelCalls),
		InputTokens:       mergeCounter(dst.InputTokens, src.InputTokens),
		OutputTokens:      mergeCounter(dst.OutputTokens, src.OutputTokens),
		CachedReadTokens:  mergeCounter(dst.CachedReadTokens, src.CachedReadTokens),
		CachedWriteTokens: mergeCounter(dst.CachedWriteTokens, src.CachedWriteTokens),
		ThoughtTokens:     mergeCounter(dst.ThoughtTokens, src.ThoughtTokens),
		TotalTokens:       mergeCounter(dst.TotalTokens, src.TotalTokens),
		Cost:              mergeCost(dst.Cost, src.Cost),
	}
}

func mergeOptionalMS(a *int64, aKnown, aUnknown int, b *int64, bKnown, bUnknown int) *int64 {
	totalKnown := aKnown + bKnown
	totalUnknown := aUnknown + bUnknown
	if totalKnown == 0 {
		if totalUnknown > 0 {
			return nil
		}
		return int64Ptr(0)
	}
	var sum int64
	if a != nil {
		sum += *a
	}
	if b != nil {
		sum += *b
	}
	return &sum
}

func intPtrVal(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func addOptIntPtr(a, b *int) *int {
	if a == nil && b == nil {
		return nil
	}
	v := intPtrVal(a) + intPtrVal(b)
	return &v
}

func effortHasActivity(e EffortMetric) bool {
	if e.NonAdditiveTurnCountsUnknown {
		// The flag is set only by a merge of two efforts that both had
		// activity. Once it has cleared their turn counts, it is the only
		// evidence left that the turns exist.
		return true
	}
	if e.ClaimedTurns > 0 || intPtrVal(e.OverlappingTurns) > 0 || intPtrVal(e.KnownDurationTurns) > 0 || intPtrVal(e.UnknownDurationTurns) > 0 {
		return true
	}
	return (e.TotalMS != nil && *e.TotalMS > 0) || (e.WallClockActiveMS != nil && *e.WallClockActiveMS > 0)
}

func durationPresenceCounts(ms *int64, knownPtr, unknownPtr *int, countsCleared bool) (int, int) {
	if !countsCleared {
		return intPtrVal(knownPtr), intPtrVal(unknownPtr)
	}
	if ms != nil {
		return 1, 0
	}
	return 0, 1
}

// durationPresenceWithUncountedMS is durationPresenceCounts for the effort of
// a saved group. Milliseconds that the report states without a count of known
// durations count as a known duration, so that a merge keeps them instead of
// reading the absent count as zero. The count stays absent in the merged
// value: no coverage of turns is derived from the milliseconds.
func durationPresenceWithUncountedMS(ms *int64, knownPtr, unknownPtr *int, countsCleared bool) (int, int) {
	if countsCleared || ms == nil || knownPtr != nil {
		return durationPresenceCounts(ms, knownPtr, unknownPtr, countsCleared)
	}
	return 1, intPtrVal(unknownPtr)
}

// effortPresence reports, for the milliseconds of a duration and the counts
// of turns that come with them, how many turns are known and how many are
// known not to have them.
type effortPresence func(ms *int64, knownPtr, unknownPtr *int, countsCleared bool) (int, int)

// knownCountMerge merges the count of turns that have a duration. It sees
// the milliseconds of the duration on both sides, because a count may be
// missing where milliseconds are not.
type knownCountMerge func(dstMS *int64, dstCount *int, srcMS *int64, srcCount *int) *int

// effortMsMerge merges the milliseconds of a duration. It sees how many turns
// are known and known not to have it on both sides.
type effortMsMerge func(a *int64, aKnown, aUnknown int, b *int64, bKnown, bUnknown int) *int64

// effortMergeMode is the rule a merge of two efforts follows for a duration
// that comes without the count of turns that have it, or without anything
// at all.
type effortMergeMode struct {
	presence   effortPresence
	knownCount knownCountMerge
	ms         effortMsMerge
}

// requestEffortMerge is the rule for the effort of requests, roles and cards.
var requestEffortMerge = effortMergeMode{presence: durationPresenceCounts, knownCount: addKnownCounts, ms: mergeOptionalMS}

// groupEffortMerge is the rule for the effort of saved groups of one model.
// Milliseconds without a count of turns are kept through the merge, and the
// count stays absent: no count is derived from them, and the count of
// another merged turn does not stand in for it. Where nothing was stated,
// nothing is stated after the merge.
var groupEffortMerge = effortMergeMode{presence: durationPresenceWithUncountedMS, knownCount: keepKnownCountAbsent, ms: mergeGroupMS}

func addKnownCounts(_ *int64, dstCount *int, _ *int64, srcCount *int) *int {
	return addOptIntPtr(dstCount, srcCount)
}

// keepKnownCountAbsent is addKnownCounts for a saved group. Where a side
// states milliseconds without the count of turns that have them, the merged
// count stays absent, whatever the other side states. That keeps the result
// of a chain of merges the same in every order.
func keepKnownCountAbsent(dstMS *int64, dstCount *int, srcMS *int64, srcCount *int) *int {
	if (dstMS != nil && dstCount == nil) || (srcMS != nil && srcCount == nil) {
		return nil
	}
	return addOptIntPtr(dstCount, srcCount)
}

// mergeGroupMS adds only the milliseconds the reports state. The turn
// counts describe coverage, not whether zero milliseconds were measured.
// In particular, a synthesized zero could erase the known count of a
// measured turn on a subsequent merge via keepKnownCountAbsent.
func mergeGroupMS(a *int64, _, _ int, b *int64, _, _ int) *int64 {
	switch {
	case a == nil:
		return copyInt64Ptr(b)
	case b == nil:
		return copyInt64Ptr(a)
	default:
		return int64Ptr(*a + *b)
	}
}

// mergeEffort combines two EffortMetric values.
//   - When sameRequestDisjointSlices is true (disjoint half-open windows of ONE
//     request): ClaimedTurns and clipped milliseconds (TotalMS, SetupMS, PromptMS,
//     WallClockActiveMS) are additive, whereas straddle-sensitive turn counts
//     (OverlappingTurns, OpenTurns, Known/UnknownDurationTurns, Setup/Prompt turn
//     counts) are NOT additive and become nil when both slices have activity.
//   - When sameRequestDisjointSlices is false (distinct requests/projects/models):
//     turn counts and TotalMS/SetupMS/PromptMS are additive across distinct turns,
//     whereas WallClockActiveMS becomes nil when both sides have activity.
//   - Either way, DurationIncomplete is set when a merged effort had turns of
//     unknown duration. It is what carries the fact once the turn counts are
//     cleared, through this and any later merge.
func mergeEffort(dst, src EffortMetric, sameRequestDisjointSlices bool) EffortMetric {
	return mergeEffortMode(dst, src, sameRequestDisjointSlices, requestEffortMerge)
}

// mergeGroupEffort combines the effort of two saved groups of one model, as
// the analysis does for a model group. It differs from mergeEffort in two
// ways, each for total, setup and prompt time on its own: a duration that a
// report states without the count of turns that have it is kept, and its
// count stays absent through the merge; a duration that no report states is
// not made into zero.
func mergeGroupEffort(dst, src EffortMetric, sameRequestDisjointSlices bool) EffortMetric {
	return mergeEffortMode(dst, src, sameRequestDisjointSlices, groupEffortMerge)
}

func mergeEffortMode(dst, src EffortMetric, sameRequestDisjointSlices bool, mode effortMergeMode) EffortMetric {
	dstActive := effortHasActivity(dst)
	srcActive := effortHasActivity(src)

	dstTotK, dstTotU := mode.presence(dst.TotalMS, dst.KnownDurationTurns, dst.UnknownDurationTurns, dst.NonAdditiveTurnCountsUnknown)
	srcTotK, srcTotU := mode.presence(src.TotalMS, src.KnownDurationTurns, src.UnknownDurationTurns, src.NonAdditiveTurnCountsUnknown)
	dstSetK, dstSetU := mode.presence(dst.SetupMS, dst.SetupKnownTurns, dst.SetupUnknownTurns, dst.NonAdditiveTurnCountsUnknown)
	srcSetK, srcSetU := mode.presence(src.SetupMS, src.SetupKnownTurns, src.SetupUnknownTurns, src.NonAdditiveTurnCountsUnknown)
	dstPrmK, dstPrmU := mode.presence(dst.PromptMS, dst.PromptKnownTurns, dst.PromptUnknownTurns, dst.NonAdditiveTurnCountsUnknown)
	srcPrmK, srcPrmU := mode.presence(src.PromptMS, src.PromptKnownTurns, src.PromptUnknownTurns, src.NonAdditiveTurnCountsUnknown)

	out := EffortMetric{
		ClaimedTurns: dst.ClaimedTurns + src.ClaimedTurns,
		TotalMS:      mode.ms(dst.TotalMS, dstTotK, dstTotU, src.TotalMS, srcTotK, srcTotU),
		SetupMS:      mode.ms(dst.SetupMS, dstSetK, dstSetU, src.SetupMS, srcSetK, srcSetU),
		PromptMS:     mode.ms(dst.PromptMS, dstPrmK, dstPrmU, src.PromptMS, srcPrmK, srcPrmU),
	}
	out.mergeTurnCounts(dst, src, mode.knownCount, sameRequestDisjointSlices && dstActive && srcActive)
	out.WallClockActiveMS = mergedWallClock(dst, src, dstTotK, dstTotU, srcTotK, srcTotU,
		dstActive, srcActive, sameRequestDisjointSlices, mode.ms)
	// A merged effort has turns of unknown duration when a side says so or
	// carried the fact. The check does not depend on the summed duration:
	// when every duration is unknown the sum is nil, and the fact still has
	// to travel, because measured time may be merged in later.
	out.DurationIncomplete = dst.DurationIncomplete || src.DurationIncomplete || dstTotU > 0 || srcTotU > 0
	return out
}

// mergeTurnCounts adds the turn counts of two efforts to the receiver. The
// counts are not additive when both sides are active windows of one request
// or when a side already lost them; the receiver then says so instead of
// holding a number. The counts of turns that have a duration follow
// knownCount, so that each duration keeps its own rule.
func (out *EffortMetric) mergeTurnCounts(dst, src EffortMetric, knownCount knownCountMerge, activeWindowsOfOneRequest bool) {
	if activeWindowsOfOneRequest || dst.NonAdditiveTurnCountsUnknown || src.NonAdditiveTurnCountsUnknown {
		out.NonAdditiveTurnCountsUnknown = true
		return
	}
	out.OverlappingTurns = addOptIntPtr(dst.OverlappingTurns, src.OverlappingTurns)
	out.OpenTurns = addOptIntPtr(dst.OpenTurns, src.OpenTurns)
	out.KnownDurationTurns = knownCount(dst.TotalMS, dst.KnownDurationTurns, src.TotalMS, src.KnownDurationTurns)
	out.UnknownDurationTurns = addOptIntPtr(dst.UnknownDurationTurns, src.UnknownDurationTurns)
	out.SetupKnownTurns = knownCount(dst.SetupMS, dst.SetupKnownTurns, src.SetupMS, src.SetupKnownTurns)
	out.SetupUnknownTurns = addOptIntPtr(dst.SetupUnknownTurns, src.SetupUnknownTurns)
	out.PromptKnownTurns = knownCount(dst.PromptMS, dst.PromptKnownTurns, src.PromptMS, src.PromptKnownTurns)
	out.PromptUnknownTurns = addOptIntPtr(dst.PromptUnknownTurns, src.PromptUnknownTurns)
}

// mergedWallClock derives the overlap-free time of two efforts. Windows of
// one request add. For anything else it is kept only while one side has
// activity: the overlap between two active efforts is not known.
func mergedWallClock(dst, src EffortMetric, dstTotK, dstTotU, srcTotK, srcTotU int, dstActive, srcActive, sameRequestDisjointSlices bool, mergeMS effortMsMerge) *int64 {
	switch {
	case !dstActive && !srcActive:
		return mergeMS(dst.WallClockActiveMS, dstTotK, dstTotU, src.WallClockActiveMS, srcTotK, srcTotU)
	case dstActive && !srcActive:
		return copyInt64Ptr(dst.WallClockActiveMS)
	case !dstActive && srcActive:
		return copyInt64Ptr(src.WallClockActiveMS)
	case sameRequestDisjointSlices:
		if dst.WallClockActiveMS != nil && src.WallClockActiveMS != nil {
			sum := *dst.WallClockActiveMS + *src.WallClockActiveMS
			return &sum
		}
	}
	return nil
}

func copyInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func mergeRoleEffort(dst, src RoleEffortSummary, sameRequestDisjointSlices bool) RoleEffortSummary {
	return RoleEffortSummary{
		Total:       mergeEffort(dst.Total, src.Total, sameRequestDisjointSlices),
		Coordinator: mergeEffort(dst.Coordinator, src.Coordinator, sameRequestDisjointSlices),
		Developer:   mergeEffort(dst.Developer, src.Developer, sameRequestDisjointSlices),
	}
}

func mergeReliability(dst, src ReliabilityMetrics) ReliabilityMetrics {
	out := ReliabilityMetrics{
		TotalTurns:                 dst.TotalTurns + src.TotalTurns,
		SetupOnlyAttempts:          dst.SetupOnlyAttempts + src.SetupOnlyAttempts,
		PromptedTurns:              dst.PromptedTurns + src.PromptedTurns,
		OpenTurns:                  addOptIntPtr(dst.OpenTurns, src.OpenTurns),
		OutcomesIncomplete:         dst.OutcomesIncomplete || src.OutcomesIncomplete,
		CompletedTurns:             dst.CompletedTurns + src.CompletedTurns,
		StalledTurns:               dst.StalledTurns + src.StalledTurns,
		FailedStarts:               dst.FailedStarts + src.FailedStarts,
		Timeouts:                   dst.Timeouts + src.Timeouts,
		Interruptions:              dst.Interruptions + src.Interruptions,
		DaemonRestartInterruptions: dst.DaemonRestartInterruptions + src.DaemonRestartInterruptions,
		ReleasedTurns:              dst.ReleasedTurns + src.ReleasedTurns,
		BlockedTurns:               dst.BlockedTurns + src.BlockedTurns,
		ByFailureKind:              mergeCountMap(dst.ByFailureKind, src.ByFailureKind),
		ByRecoveryMode:             mergeCountMap(dst.ByRecoveryMode, src.ByRecoveryMode),
		AutomaticSetupRetries:      dst.AutomaticSetupRetries + src.AutomaticSetupRetries,
		AutomaticSetupRequeues:     dst.AutomaticSetupRequeues + src.AutomaticSetupRequeues,
		ConfirmedOwnerUnblocks:     dst.ConfirmedOwnerUnblocks + src.ConfirmedOwnerUnblocks,
		HandoffFactMessages:        dst.HandoffFactMessages + src.HandoffFactMessages,
		FollowUpTurnsAfterFailure:  dst.FollowUpTurnsAfterFailure + src.FollowUpTurnsAfterFailure,
		FollowUpAfterSetupRetry:    dst.FollowUpAfterSetupRetry + src.FollowUpAfterSetupRetry,
		FollowUpAfterAutoRequeue:   dst.FollowUpAfterAutoRequeue + src.FollowUpAfterAutoRequeue,
		FollowUpAfterOwnerUnblock:  dst.FollowUpAfterOwnerUnblock + src.FollowUpAfterOwnerUnblock,
	}
	if out.CompletedTurns > 0 {
		rate := float64(out.ConfirmedOwnerUnblocks) * 100 / float64(out.CompletedTurns)
		out.OwnerUnblocksPer100CompletedTurns = &rate
	}
	if out.OutcomesIncomplete {
		out.OpenTurns = nil
	}
	return out
}

func mergeCountMap(a, b map[string]int) map[string]int {
	out := make(map[string]int, len(a)+len(b))
	for k, v := range a {
		out[k] += v
	}
	for k, v := range b {
		out[k] += v
	}
	return out
}

func mergeWaitSum(dst, src WaitMetric) WaitMetric {
	return WaitMetric{
		OwnerDecisionWaitMS:   dst.OwnerDecisionWaitMS + src.OwnerDecisionWaitMS,
		BlockedMS:             dst.BlockedMS + src.BlockedMS,
		CombinedHumanWaitMS:   dst.CombinedHumanWaitMS + src.CombinedHumanWaitMS,
		OverlapMS:             dst.OverlapMS + src.OverlapMS,
		UnknownBlockIntervals: dst.UnknownBlockIntervals + src.UnknownBlockIntervals,
	}
}

func mergeStageMetric(dst, src StageTimeMetric) StageTimeMetric {
	known := dst.KnownCards + src.KnownCards
	unknown := dst.UnknownCards + src.UnknownCards
	return StageTimeMetric{
		TotalMS:      mergeOptionalMS(dst.TotalMS, dst.KnownCards, dst.UnknownCards, src.TotalMS, src.KnownCards, src.UnknownCards),
		KnownCards:   known,
		UnknownCards: unknown,
	}
}

// mergeSameCardStageMetric merges two disjoint windows of the SAME card.
// A single card is counted at most once (1 unknown with nil TotalMS if either
// window has unknown duration; 1 known with summed TotalMS if known in at least
// one window and unknown in neither; 0/0 with 0 TotalMS if untouched in both).
func mergeSameCardStageMetric(dst, src StageTimeMetric) StageTimeMetric {
	if dst.UnknownCards > 0 || src.UnknownCards > 0 {
		return StageTimeMetric{
			TotalMS:      nil,
			KnownCards:   0,
			UnknownCards: 1,
		}
	}
	if dst.KnownCards > 0 || src.KnownCards > 0 {
		var sum int64
		if dst.TotalMS != nil {
			sum += *dst.TotalMS
		}
		if src.TotalMS != nil {
			sum += *src.TotalMS
		}
		return StageTimeMetric{
			TotalMS:      &sum,
			KnownCards:   1,
			UnknownCards: 0,
		}
	}
	return StageTimeMetric{
		TotalMS:      int64Ptr(0),
		KnownCards:   0,
		UnknownCards: 0,
	}
}

func canComputeCachedReadShare(u UsageMetrics) (fullCached bool, ok bool) {
	if u.TotalTokens.Overflow || u.TotalTokens.Total == nil || u.TotalTokens.CoverageUnknown || u.TotalTokens.MissingTurns != 0 || u.TotalTokens.TotalTurns <= 0 {
		return false, false
	}
	if u.CachedReadTokens.Overflow || u.CachedReadTokens.Total == nil || u.CachedReadTokens.TotalTurns != u.TotalTokens.TotalTurns {
		return false, false
	}
	if u.CachedReadTokens.MissingTurns != 0 {
		return false, false
	}
	return !u.CachedReadTokens.CoverageUnknown, true
}

// computeDerived calculates conservative derived ratios without double-counting
// or fabricating missing data.
func computeDerived(u UsageMetrics) DerivedTokens {
	d := DerivedTokens{
		RemainderNote: nonCachedRemainderNote,
	}
	// The average needs the count of turns that reported the tokens. Where
	// that count is unknown, it stays out, also after a merge with a counter
	// that knows its own count.
	if !u.TotalTokens.Overflow && !u.TotalTokens.CoverageUnknown && u.TotalTokens.Total != nil && u.TotalTokens.ReportedTurns > 0 {
		avg := float64(*u.TotalTokens.Total) / float64(u.TotalTokens.ReportedTurns)
		d.AvgTotalTokensPerTurn = &avg
	}
	fullCached, ok := canComputeCachedReadShare(u)
	if !ok {
		return d
	}
	tot := *u.TotalTokens.Total
	cr := *u.CachedReadTokens.Total
	if tot > 0 && cr >= 0 && cr <= tot {
		share := float64(cr) / float64(tot)
		d.CachedReadShareOfTotal = &share
		rem := tot - cr
		d.NonCachedReadRemainder = &rem
		d.CachedReadCoverageKnown = fullCached
		if !fullCached {
			d.RemainderNote = nonCachedRemainderUnknownCovNote
		}
	}
	return d
}

func hasCompleteCounter(c UsageCounter) bool {
	return !c.Overflow && !c.CoverageUnknown && c.Total != nil && c.MissingTurns == 0 && c.TotalTurns > 0
}

func counterCoverageString(c UsageCounter) string {
	if c.CoverageUnknown && c.MissingTurns > 0 {
		msg := fmt.Sprintf("нет данных как минимум за %d из %d ходов, точное покрытие неизвестно", c.MissingTurns, c.TotalTurns)
		if c.Overflow {
			msg += ", переполнение"
		}
		return msg
	}
	if c.CoverageUnknown {
		if c.Overflow {
			return fmt.Sprintf("покрытие ходов неизвестно (всего ходов: %d), переполнение", c.TotalTurns)
		}
		if c.Total != nil {
			return fmt.Sprintf("покрытие ходов неизвестно (всего ходов: %d)", c.TotalTurns)
		}
		return fmt.Sprintf("покрытие ходов неизвестно (нет значения; всего ходов: %d)", c.TotalTurns)
	}
	return coverageString(c.ReportedTurns, c.TotalTurns, c.Overflow)
}

func coverageString(reported, total int, overflow bool) string {
	if total == 0 {
		return "0/0 ходов (нет ходов)"
	}
	base := fmt.Sprintf("%d/%d ходов (%.1f%%)", reported, total, 100*float64(reported)/float64(total))
	if overflow {
		return base + ", переполнение"
	}
	if reported == 0 {
		return base + " — нет данных"
	}
	if reported < total {
		return base + " — неполное покрытие"
	}
	return base + " — полное"
}

type parsedWindow struct {
	hasFrom bool
	hasTo   bool
	from    time.Time
	to      time.Time
	asOf    time.Time
	valid   bool
}

func parseWindow(w MetricsWindow) parsedWindow {
	asOf, err := time.Parse(time.RFC3339Nano, w.AsOf)
	if err != nil {
		return parsedWindow{}
	}
	pw := parsedWindow{asOf: asOf.UTC(), valid: true}
	if w.From != nil && *w.From != "" {
		t, err := time.Parse(time.RFC3339Nano, *w.From)
		if err != nil {
			return parsedWindow{}
		}
		pw.from = t.UTC()
		pw.hasFrom = true
	}
	if w.To != nil && *w.To != "" {
		t, err := time.Parse(time.RFC3339Nano, *w.To)
		if err != nil {
			return parsedWindow{}
		}
		pw.to = t.UTC()
		pw.hasTo = true
	}
	return pw
}

func (pw parsedWindow) effectiveEnd() time.Time {
	if pw.hasTo && !pw.to.After(pw.asOf) {
		return pw.to
	}
	return pw.asOf
}

// windowsOverlap reports whether two half-open windows [from, end) overlap.
// Half-open adjacency [T0, T1) and [T1, T2) does NOT overlap.
func windowsOverlap(a, b MetricsWindow) bool {
	pa := parseWindow(a)
	pb := parseWindow(b)
	if !pa.valid || !pb.valid {
		return true
	}
	aEnd := pa.effectiveEnd()
	bEnd := pb.effectiveEnd()
	if pa.hasFrom && !pa.from.Before(bEnd) {
		return false
	}
	if pb.hasFrom && !pb.from.Before(aEnd) {
		return false
	}
	return true
}

func parseInstant(raw string) (time.Time, bool) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// compareInstants compares two RFC3339Nano timestamps as instants in UTC,
// handling fractional seconds (.1Z vs .100001Z) and timezone offsets accurately.
func compareInstants(a, b string) int {
	ta, oka := parseInstant(a)
	tb, okb := parseInstant(b)
	switch {
	case oka && okb:
		if ta.Before(tb) {
			return -1
		}
		if ta.After(tb) {
			return 1
		}
		return 0
	case oka && !okb:
		return 1
	case !oka && okb:
		return -1
	default:
		return strings.Compare(a, b)
	}
}

func sameInstantPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ta, oka := parseInstant(*a)
	tb, okb := parseInstant(*b)
	if oka && okb {
		return ta.Equal(tb)
	}
	return *a == *b
}

func sameWindowBounds(a, b MetricsWindow) bool {
	return sameInstantPtr(a.From, b.From) && sameInstantPtr(a.To, b.To)
}

func isHistoricalWindow(w MetricsWindow) bool {
	pw := parseWindow(w)
	if !pw.valid || !pw.hasTo {
		return false
	}
	return pw.to.Before(pw.asOf)
}

func parseTimestampPairMS(startRaw, endRaw string) *int64 {
	if strings.TrimSpace(startRaw) == "" || strings.TrimSpace(endRaw) == "" {
		return nil
	}
	startTS, err1 := time.Parse(time.RFC3339Nano, startRaw)
	endTS, err2 := time.Parse(time.RFC3339Nano, endRaw)
	if err1 != nil || err2 != nil || endTS.Before(startTS) {
		return nil
	}
	ms := endTS.Sub(startTS).Milliseconds()
	return &ms
}
