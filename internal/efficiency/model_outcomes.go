package efficiency

import "sort"

// modelContribution is one agent group of one saved report. requestKey is the
// analysis key of the request it belongs to, or empty for a group of a project
// or agents slice that carries no request identity.
type modelContribution struct {
	group      AgentGroupStats
	requestKey string
	linkage    string
}

// modelKey is the comparison key of one model group.
type modelKey struct {
	role, adapter, profile, model, level string
}

func modelKeyOf(k AgentGroupKey) modelKey {
	return modelKey{
		role:    k.Role,
		adapter: derefOrUnknown(k.Adapter),
		profile: derefOrUnknown(k.ProfileKey),
		model:   derefOrUnknown(k.ConfiguredModel),
		level:   formatLevel(k.ConfiguredLevelID, k.ConfiguredLevelValue),
	}
}

func lessModelKey(a, b modelKey) bool {
	switch {
	case a.role != b.role:
		return a.role < b.role
	case a.model != b.model:
		return a.model < b.model
	case a.level != b.level:
		return a.level < b.level
	case a.adapter != b.adapter:
		return a.adapter < b.adapter
	default:
		return a.profile < b.profile
	}
}

// modelAggregate accumulates one model group across saved reports and keeps the
// unique requests it ran in.
type modelAggregate struct {
	breakdown *ModelBreakdown
	requests  map[string]bool
	linkage   string
	// reliabilityExported holds while every merged group carried the block
	// and failure counters of its own turns.
	reliabilityExported bool
}

func (a *modelAggregate) addRequest(key, linkage string) {
	a.requests[key] = true
	switch {
	case len(a.requests) == 1:
		a.linkage = linkage
	case a.linkage != linkage:
		a.linkage = ModelLinkageMixed
	}
}

func noteRoleGroup(roleGroups map[string]map[string]map[modelKey]bool, requestKey string, k modelKey) {
	roles := roleGroups[requestKey]
	if roles == nil {
		roles = make(map[string]map[modelKey]bool)
		roleGroups[requestKey] = roles
	}
	groups := roles[k.role]
	if groups == nil {
		groups = make(map[modelKey]bool)
		roles[k.role] = groups
	}
	groups[k] = true
}

func (s *analysisState) addScopeModels(groups []AgentGroupStats) {
	for _, g := range groups {
		s.modelGroups = append(s.modelGroups, modelContribution{group: g, linkage: ModelLinkageScope})
	}
}

// mergeAgentGroups merges the groups of distinct cards that share a key.
func mergeAgentGroups(groups []AgentGroupStats) []AgentGroupStats {
	byKey := make(map[modelKey]*AgentGroupStats, len(groups))
	order := make([]modelKey, 0, len(groups))
	for _, g := range groups {
		k := modelKeyOf(g.Key)
		acc, ok := byKey[k]
		if !ok {
			copied := g
			byKey[k] = &copied
			order = append(order, k)
			continue
		}
		acc.Usage = mergeUsage(acc.Usage, g.Usage)
		acc.Effort = mergeGroupEffort(acc.Effort, g.Effort, false)
		acc.Reliability = mergeReliability(acc.Reliability, g.Reliability)
		acc.ReliabilityExported = acc.ReliabilityExported && g.ReliabilityExported
	}
	out := make([]AgentGroupStats, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out
}

// buildRequestModels lists the groups that ran in one request and marks every
// role that ran more than one of them. A role that shows one group is called
// single only where the groups account for every turn of the request
// (coverTurns): a turn no group accounts for may have run on another model.
func buildRequestModels(groups []AgentGroupStats, coverTurns bool) ([]RequestModelGroup, string) {
	ordered := append([]AgentGroupStats(nil), groups...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return lessModelKey(modelKeyOf(ordered[i].Key), modelKeyOf(ordered[j].Key))
	})
	perRole := make(map[string]map[modelKey]bool, len(ordered))
	models := make([]RequestModelGroup, 0, len(ordered))
	for _, g := range ordered {
		k := modelKeyOf(g.Key)
		if perRole[k.role] == nil {
			perRole[k.role] = make(map[modelKey]bool)
		}
		perRole[k.role][k] = true
		models = append(models, RequestModelGroup{
			Role:            k.role,
			Adapter:         k.adapter,
			ProfileKey:      k.profile,
			ConfiguredModel: k.model,
			ConfiguredLevel: k.level,
			ACPTurns:        g.Usage.ACPTurns,
			Usage:           g.Usage,
		})
	}
	shared := false
	for i := range models {
		if len(perRole[models[i].Role]) > 1 {
			models[i].SharedRole = true
			shared = true
		}
	}
	attribution := ModelAttributionSingle
	switch {
	case len(models) == 0:
		attribution = ModelAttributionNoData
	case shared:
		attribution = ModelAttributionShared
	case !coverTurns:
		attribution = ModelAttributionIncomplete
	}
	return models, attribution
}

// classifyFirstRound reads the result of round 1 out of the reconciled review
// history of one request.
func classifyFirstRound(rv RequestReviewView) string {
	if rv.RoundsKnown && rv.RoundsRecorded != nil && *rv.RoundsRecorded == 0 && rv.RoundsComplete {
		return FirstRoundNone
	}
	for i := range rv.DetailedRounds {
		rd := &rv.DetailedRounds[i]
		if rd.Round != 1 {
			continue
		}
		switch rd.State {
		case "passed":
			return FirstRoundPassed
		case "failed":
			return FirstRoundNotPassed
		case "degraded", "error", "interrupted":
			return FirstRoundNoVerdict
		case "pending", "running":
			return FirstRoundRunning
		}
		return FirstRoundUnknown
	}
	return FirstRoundUnknown
}

// modelRequestOutcomes sums the observed results of the unique requests one
// model group ran in. The same request is counted for every group that ran in
// it, so totals of several groups of one role overlap and must not be added.
func modelRequestOutcomes(k modelKey, members map[string]bool, linkage string, roleGroups map[string]map[string]map[modelKey]bool, byKey map[string]*RequestAnalysis) ModelRequestOutcomes {
	out := ModelRequestOutcomes{Linkage: linkage, Attribution: ModelOutcomesUnavailable}
	if len(members) == 0 {
		out.Linkage = ModelLinkageScope
		return out
	}
	out.Known = true
	out.Count = len(members)
	keys := make([]string, 0, len(members))
	for key := range members {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var rounds, returns outcomeTotalAcc
	for _, key := range keys {
		r := byKey[key]
		switch {
		case len(roleGroups[key][k.role]) > 1:
			out.SharedRoleRequests++
		case r != nil && r.ModelsCoverTurns:
			out.ExclusiveRoleRequests++
		default:
			out.IncompleteCoverageRequests++
		}
		if r == nil {
			continue
		}
		accumulateRequestState(&out, r)
		tallyFirstRound(&out.FirstRound, r.Reviews.FirstRound)
		if r.Reviews.RoundsKnown && r.Reviews.RoundsRecorded != nil {
			rounds.add(*r.Reviews.RoundsRecorded, r.Reviews.RoundsComplete)
		}
		if r.CardReturns != nil {
			returns.add(*r.CardReturns, r.CardReturnsComplete)
		}
		accumulateOwnerHelp(&out.OwnerHelp, r)
		accumulateBlocksFailures(&out.BlocksFailures, r)
	}
	switch {
	case out.SharedRoleRequests == 0 && out.IncompleteCoverageRequests == 0:
		out.Attribution = ModelOutcomesExclusive
	case out.ExclusiveRoleRequests == 0 && out.IncompleteCoverageRequests == 0:
		out.Attribution = ModelOutcomesSharedRole
	case out.ExclusiveRoleRequests == 0:
		out.Attribution = ModelOutcomesIncomplete
	default:
		out.Attribution = ModelOutcomesMixed
	}
	out.Rounds = rounds.linked(out.Count)
	out.Returns = returns.linked(out.Count)
	return out
}

// The functions below add the results of one request. Each result is taken
// only where the saved reports carried its fields; one they left out stays
// unknown for that request instead of becoming zero.

// accumulateRequestState counts the state of the exported snapshot where it
// was exported. An annotation of a bundle manifest does not reach it.
func accumulateRequestState(out *ModelRequestOutcomes, r *RequestAnalysis) {
	if !r.StateKnown {
		return
	}
	out.StateKnownRequests++
	switch r.SnapshotOutcome {
	case "закрыт":
		out.ClosedRequests++
	case "блокировка":
		out.BlockedRequests++
	default:
		out.OtherRequests++
	}
}

func tallyFirstRound(c *FirstRoundCounts, result string) {
	switch result {
	case FirstRoundPassed:
		c.Passed++
	case FirstRoundNotPassed:
		c.NotPassed++
	case FirstRoundNoVerdict:
		c.NoVerdict++
	case FirstRoundRunning:
		c.Running++
	case FirstRoundNone:
		c.None++
	default:
		c.Unknown++
	}
}

// accumulateOwnerHelp counts recorded owner involvement where the saved
// reports carried the autonomy counters of every merged window.
func accumulateOwnerHelp(o *OwnerHelpOutcome, r *RequestAnalysis) {
	if !r.OwnerHelpKnown || r.Autonomy == nil {
		return
	}
	o.KnownRequests++
	if r.Autonomy.OwnerDecisionsAnswered > 0 || r.Autonomy.OwnerMessages > 0 {
		o.HelpedRequests++
	}
	o.DecisionsAnswered += r.Autonomy.OwnerDecisionsAnswered
	o.OwnerMessages += r.Autonomy.OwnerMessages
	o.ConfirmedRecoveries += r.Autonomy.ConfirmedOperationalRecoveries
}

// accumulateBlocksFailures counts the blocks and failures of the whole
// request. Only a request report covers the turns of every role, and only
// where the saved reports carried the reliability counters of every merged
// window; card reports hold developer turns of the exported cards alone.
func accumulateBlocksFailures(bf *BlocksFailuresOutcome, r *RequestAnalysis) {
	if !r.BlocksFailuresKnown || r.Reliability == nil {
		return
	}
	bf.KnownRequests++
	failed := failedTurns(*r.Reliability)
	if r.Reliability.BlockedTurns > 0 || (r.StateKnown && r.SnapshotOutcome == "блокировка") {
		bf.BlockedRequests++
	}
	if failed > 0 {
		bf.FailedRequests++
	}
	bf.BlockedTurns += r.Reliability.BlockedTurns
	bf.FailedTurns += failed
	if r.Reliability.OutcomesIncomplete {
		bf.IncompleteRequests++
	}
}

// outcomeTotalAcc sums one request-level counter over the requests where it
// is known and remembers whether each history was complete.
type outcomeTotalAcc struct {
	out OutcomeTotal
}

func (a *outcomeTotalAcc) add(value int, complete bool) {
	if a.out.KnownRequests == 0 {
		a.out.Complete = true
	}
	a.out.KnownRequests++
	a.out.Total = addOptIntPtr(a.out.Total, &value)
	a.out.Complete = a.out.Complete && complete
}

// linked finishes the sum for a group that ran in count requests.
func (a outcomeTotalAcc) linked(count int) OutcomeTotal {
	a.out.Complete = a.out.Complete && a.out.KnownRequests == count
	return a.out
}

// failedTurns counts the closed turns of any role that did not complete:
// stalled, failed start, timeout or interruption.
func failedTurns(rel ReliabilityMetrics) int {
	return rel.StalledTurns + rel.FailedStarts + rel.Timeouts + rel.Interruptions
}

// totalCounter names one token counter that is reported separately from
// total_tokens.
type totalCounter struct {
	id, label string
	read      func(UsageMetrics) UsageCounter
}

var totalCounters = []totalCounter{
	{"input_tokens", "input", func(u UsageMetrics) UsageCounter { return u.InputTokens }},
	{"output_tokens", "output", func(u UsageMetrics) UsageCounter { return u.OutputTokens }},
	{"cached_read_tokens", "чтение кеша", func(u UsageMetrics) UsageCounter { return u.CachedReadTokens }},
	{"cached_write_tokens", "запись кеша", func(u UsageMetrics) UsageCounter { return u.CachedWriteTokens }},
	{"thought_tokens", "thought", func(u UsageMetrics) UsageCounter { return u.ThoughtTokens }},
}

// reportedTotalCounters returns the separately reported token counters that
// are known for every turn of the group. It reports false when total_tokens is
// not fully known or a counter is known for only some turns, because saved
// aggregates then cannot be compared. A counter that was reported on no turn
// is left out rather than treated as zero.
func reportedTotalCounters(u UsageMetrics) ([]totalCounter, bool) {
	if !counterFullyReported(u.TotalTokens) {
		return nil, false
	}
	counters := make([]totalCounter, 0, len(totalCounters))
	for _, c := range totalCounters {
		switch reported := c.read(u); {
		case counterFullyReported(reported):
			counters = append(counters, c)
		case reported.Total == nil && reported.ReportedTurns == 0 && !reported.Overflow && !reported.CoverageUnknown:
		default:
			return nil, false
		}
	}
	return counters, true
}

// counterFullyReported requires a value for every turn of the usage.
func counterFullyReported(c UsageCounter) bool {
	return !c.Overflow && !c.CoverageUnknown && c.Total != nil && c.TotalTurns > 0 && c.MissingTurns == 0 && c.ReportedTurns == c.TotalTurns
}

// totalComposition compares total_tokens numerically with the sum of its
// separately reported counters. It derives no token count: the sum is only
// compared with the total and then discarded. The result observes saved
// numbers and says nothing about how the adapter defines its counters.
func totalComposition(u UsageMetrics) string {
	counters, ok := reportedTotalCounters(u)
	if !ok || len(counters) == 0 {
		return TotalCompositionUnknown
	}
	var sum int64
	for _, c := range counters {
		next, over := addInt64Checked(sum, *c.read(u).Total)
		if over {
			return TotalCompositionUnknown
		}
		sum = next
	}
	switch total := *u.TotalTokens.Total; {
	case sum == total:
		return TotalCompositionEqual
	case sum < total:
		return TotalCompositionAbove
	default:
		return TotalCompositionBelow
	}
}
