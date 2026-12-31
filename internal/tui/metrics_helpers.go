package tui

import (
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func firstNonEmpty(cur, fallback string) string {
	if cur != "" {
		return cur
	}
	return fallback
}

// FormatReportDurationMS formats a millisecond duration for request detail
// metrics without collapsing positive sub-second durations to "0с".
func FormatReportDurationMS(ms *int64) string {
	if ms == nil {
		return "н/д"
	}
	v := *ms
	if v < 0 {
		v = 0
	}
	if v == 0 {
		return "0с"
	}
	if v < 1000 {
		return fmt.Sprintf("%dмс", v)
	}
	if v < 60_000 {
		sec := v / 1000
		rem := v % 1000
		if rem == 0 {
			return fmt.Sprintf("%dс", sec)
		}
		frac := strings.TrimRight(fmt.Sprintf("%03d", rem), "0")
		return fmt.Sprintf("%d.%sс", sec, frac)
	}
	totalSec := v / 1000
	mins := totalSec / 60
	secs := totalSec % 60
	if mins < 60 {
		return fmt.Sprintf("%dм %02dс", mins, secs)
	}
	hours := mins / 60
	remMins := mins % 60
	if hours < 24 {
		if secs > 0 {
			return fmt.Sprintf("%dч %02dм %02dс", hours, remMins, secs)
		}
		return fmt.Sprintf("%dч %02dм", hours, remMins)
	}
	days := hours / 24
	remHours := hours % 24
	if remMins > 0 {
		return fmt.Sprintf("%dд %dч %02dм", days, remHours, remMins)
	}
	return fmt.Sprintf("%dд %dч", days, remHours)
}

func formatEffortWallClock(e store.EffortMetric) string {
	if e.WallClockActiveMS == nil {
		if e.UnknownDurationTurns > 0 {
			return fmt.Sprintf("н/д (неизв. ходов: %d)", e.UnknownDurationTurns)
		}
		return "н/д"
	}
	base := FormatReportDurationMS(e.WallClockActiveMS)
	if e.UnknownDurationTurns > 0 {
		return fmt.Sprintf("%s (неполн., без %d ход.)", base, e.UnknownDurationTurns)
	}
	return base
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

func cloneExternalCompletion(ec *domain.ExternalCompletion) *domain.ExternalCompletion {
	if ec == nil {
		return nil
	}
	cp := *ec
	return &cp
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

func cloneReliabilityMetrics(r store.ReliabilityMetrics) store.ReliabilityMetrics {
	r.ByFailureKind = cloneStringIntMap(r.ByFailureKind)
	r.ByRecoveryMode = cloneStringIntMap(r.ByRecoveryMode)
	return r
}

func cloneAgentGroupStats(groups []store.AgentGroupStats) []store.AgentGroupStats {
	if groups == nil {
		return nil
	}
	cp := make([]store.AgentGroupStats, len(groups))
	for i, g := range groups {
		g.Key.Adapter = cloneStringPtr(g.Key.Adapter)
		g.Key.ProfileKey = cloneStringPtr(g.Key.ProfileKey)
		g.Key.ConfiguredModel = cloneStringPtr(g.Key.ConfiguredModel)
		g.Key.ConfiguredLevelID = cloneStringPtr(g.Key.ConfiguredLevelID)
		g.Key.ConfiguredLevelValue = cloneStringPtr(g.Key.ConfiguredLevelValue)
		g.Effort = cloneEffortMetric(g.Effort)
		g.Reliability = cloneReliabilityMetrics(g.Reliability)
		g.Usage = cloneUsageMetrics(g.Usage)
		cp[i] = g
	}
	return cp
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
