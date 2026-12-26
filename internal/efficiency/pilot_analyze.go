package efficiency

import (
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// AnalyzePilot deterministically evaluates a loaded token-utility pilot manifest
// without invoking external commands, network, daemon, or wall clock.
func AnalyzePilot(loaded *LoadedPilot) (*PilotReport, error) {
	if loaded == nil {
		return nil, fmt.Errorf("loaded pilot is nil")
	}
	m := loaded.Manifest
	report := &PilotReport{
		SchemaVersion:        m.SchemaVersion,
		PilotID:              m.PilotID,
		Title:                m.Title,
		CreatedAt:            m.CreatedAt,
		Invariants:           m.Invariants,
		RuleChangeAuthorized: false,
		StopSignals:          []string{},
		ProtocolViolations:   []string{},
		CompletenessGaps:     []string{},
		Pairs:                []PilotPairComparison{},
		CostComparison:       []PilotCurrencyComparison{},
		AdvisorySizeSignals:  []PilotAdvisorySizeSignal{},
	}

	if len(m.Pairs) != PilotRequiredComparablePairs {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("pilot requires exactly %d comparable pairs, got %d", PilotRequiredComparablePairs, len(m.Pairs)))
	}

	baseAcc := newPilotArmAccumulator(PilotArmBaseline)
	scAcc := newPilotArmAccumulator(PilotArmSelfCheck)
	modelTracker := &pilotModelTracker{
		byRole:     make(map[string]string),
		goalByRole: make(map[string]string),
	}

	pairsSorted := make([]PilotPair, len(m.Pairs))
	copy(pairsSorted, m.Pairs)
	sort.Slice(pairsSorted, func(i, j int) bool { return pairsSorted[i].PairID < pairsSorted[j].PairID })

	for _, pair := range pairsSorted {
		var baseGoal, scGoal PilotGoal
		for _, g := range pair.Goals {
			if g.Arm == PilotArmBaseline {
				baseGoal = g
			} else {
				scGoal = g
			}
		}
		baseSummary := evaluatePilotGoal(pair.PairID, baseGoal, m.Invariants, loaded, modelTracker, report, baseAcc)
		scSummary := evaluatePilotGoal(pair.PairID, scGoal, m.Invariants, loaded, modelTracker, report, scAcc)
		report.Pairs = append(report.Pairs, comparePilotPair(pair, baseSummary, scSummary))
	}

	report.Baseline = baseAcc.finalize()
	report.SelfCheck = scAcc.finalize()
	report.CostComparison = comparePilotCosts(baseAcc, scAcc, report.Baseline, report.SelfCheck)

	finalizePilotDecision(report)
	return report, nil
}

type pilotTokenAccumulator struct {
	attempts      int
	inputUncached int64
	output        int64
	cacheRead     int64
	cacheWrite    int64
	thought       int64
	total         int64
	hasThought    bool
	inputKnown    bool
	outputKnown   bool
	readKnown     bool
	writeKnown    bool
	thoughtKnown  bool
	totalKnown    bool
	reportedTurns int64
	missingTurns  int64
	totalTurns    int64
	overflow      bool
	complete      bool
}

func newPilotTokenAccumulator() *pilotTokenAccumulator {
	return &pilotTokenAccumulator{
		inputKnown:   true,
		outputKnown:  true,
		readKnown:    true,
		writeKnown:   true,
		thoughtKnown: true,
		totalKnown:   true,
		complete:     true,
	}
}

func (a *pilotTokenAccumulator) addUsage(u PilotStageUsage, complete bool) {
	a.attempts++
	addCheckedCount(&a.reportedTurns, &a.overflow, int64(u.ReportedTurns))
	addCheckedCount(&a.missingTurns, &a.overflow, int64(u.MissingTurns))
	addCheckedCount(&a.totalTurns, &a.overflow, int64(u.TotalTurns))
	if u.Overflow || a.overflow {
		a.overflow = true
		a.complete = false
	}
	if !complete {
		a.complete = false
	}
	addNullableInt64(&a.inputUncached, &a.inputKnown, &a.overflow, u.InputUncached)
	addNullableInt64(&a.output, &a.outputKnown, &a.overflow, u.Output)
	addNullableInt64(&a.cacheRead, &a.readKnown, &a.overflow, u.CacheRead)
	addNullableInt64(&a.cacheWrite, &a.writeKnown, &a.overflow, u.CacheWrite)
	addNullableInt64(&a.total, &a.totalKnown, &a.overflow, u.Total)
	if u.Thought != nil {
		a.hasThought = true
		addNullableInt64(&a.thought, &a.thoughtKnown, &a.overflow, u.Thought)
	}
}

func addCheckedCount(sum *int64, overflow *bool, delta int64) {
	if *overflow {
		return
	}
	next, ov := addInt64Checked(*sum, delta)
	if ov {
		*overflow = true
		return
	}
	*sum = next
}

func addNullableInt64(sum *int64, known *bool, overflow *bool, val *int64) {
	if val == nil {
		*known = false
		return
	}
	if *overflow || !*known {
		return
	}
	next, ov := addInt64Checked(*sum, *val)
	if ov {
		*overflow = true
		*known = false
		return
	}
	*sum = next
}

func (a *pilotTokenAccumulator) isComplete() bool {
	if a.attempts == 0 {
		return true
	}
	return a.complete && a.inputKnown && a.outputKnown && a.readKnown &&
		a.writeKnown && a.totalKnown && !a.overflow && a.missingTurns == 0
}

func (a *pilotTokenAccumulator) result() PilotTokenTotals {
	out := PilotTokenTotals{
		Attempts:      a.attempts,
		ReportedTurns: a.reportedTurns,
		MissingTurns:  a.missingTurns,
		TotalTurns:    a.totalTurns,
		Overflow:      a.overflow,
		Complete:      a.isComplete(),
	}
	if a.attempts == 0 || a.overflow {
		return out
	}
	if a.inputKnown {
		out.InputUncached = int64Ptr(a.inputUncached)
	}
	if a.outputKnown {
		out.Output = int64Ptr(a.output)
	}
	if a.readKnown {
		out.CacheRead = int64Ptr(a.cacheRead)
	}
	if a.writeKnown {
		out.CacheWrite = int64Ptr(a.cacheWrite)
	}
	if a.hasThought && a.thoughtKnown {
		out.Thought = int64Ptr(a.thought)
	}
	if a.totalKnown {
		out.Total = int64Ptr(a.total)
	}
	return out
}

type pilotCostAccumulator struct {
	currency        string
	exactSum        *big.Rat
	known           bool
	reportedTurns   int64
	missingTurns    int64
	totalTurns      int64
	attemptsCovered int
	mismatchFound   bool
	overflow        bool
}

func floatToExactDecimalRat(v float64) (*big.Rat, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, false
	}
	s := strconv.FormatFloat(v, 'f', -1, 64)
	r, ok := new(big.Rat).SetString(s)
	return r, ok
}

func ratToFiniteFloat64(r *big.Rat) (float64, bool) {
	if r == nil {
		return 0, false
	}
	f, _ := r.Float64()
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

type pilotModelTracker struct {
	byRole     map[string]string
	goalByRole map[string]string
}

type pilotArmAccumulator struct {
	arm                string
	goals              []PilotGoalSummary
	accepted           int
	acceptedAuto       int
	acceptedOwner      int
	acceptedManual     int
	rejected           int
	totalAttempts      int
	totalTurns         int64
	turnsKnown         bool
	turnsOverflow      bool
	repeatFindings     int
	sameRuleFindings   int
	newDefectFindings  int
	totalReturns       int
	ownerManualMS      int64
	ownerManualKnown   bool
	totalAcceptMS      int64
	totalAcceptKnown   bool
	timeOverflow       bool
	registryIncomplete bool
	byStage            map[string]*pilotTokenAccumulator
	allStages          *pilotTokenAccumulator
	costs              map[string]*pilotCostAccumulator
}

func newPilotArmAccumulator(arm string) *pilotArmAccumulator {
	return &pilotArmAccumulator{
		arm:              arm,
		turnsKnown:       true,
		ownerManualKnown: true,
		totalAcceptKnown: true,
		byStage: map[string]*pilotTokenAccumulator{
			PilotAttemptACPRequest:     newPilotTokenAccumulator(),
			PilotAttemptReviewRound:    newPilotTokenAccumulator(),
			PilotAttemptManualFollowup: newPilotTokenAccumulator(),
		},
		allStages: newPilotTokenAccumulator(),
		costs:     make(map[string]*pilotCostAccumulator),
	}
}

func (a *pilotArmAccumulator) addAttemptCosts(att PilotAttempt, artifactCostMismatch map[string]bool) {
	for _, rec := range att.Usage.CostByCurrency {
		cur := strings.ToUpper(strings.TrimSpace(rec.Currency))
		acc, ok := a.costs[cur]
		if !ok {
			acc = &pilotCostAccumulator{currency: cur, exactSum: new(big.Rat), known: true}
			a.costs[cur] = acc
		}
		acc.attemptsCovered++
		addCheckedCount(&acc.reportedTurns, &acc.overflow, int64(rec.ReportedTurns))
		addCheckedCount(&acc.missingTurns, &acc.overflow, int64(rec.MissingTurns))
		addCheckedCount(&acc.totalTurns, &acc.overflow, int64(rec.TotalTurns))
		if rec.Overflow || acc.overflow {
			acc.overflow = true
			acc.known = false
		}
		// Cost turn count must cover the attempt's usage turns.
		if rec.TotalTurns != att.Usage.TotalTurns || rec.MissingTurns > 0 {
			acc.mismatchFound = true
		}
		if artifactCostMismatch[cur] {
			acc.mismatchFound = true
		}
		if rec.Amount == nil {
			acc.known = false
			continue
		}
		if acc.known && !acc.overflow {
			rat, ok := floatToExactDecimalRat(*rec.Amount)
			if !ok {
				acc.overflow = true
				acc.known = false
				continue
			}
			acc.exactSum.Add(acc.exactSum, rat)
		}
	}
	for cur := range artifactCostMismatch {
		if acc, ok := a.costs[cur]; ok {
			acc.mismatchFound = true
		} else {
			a.costs[cur] = &pilotCostAccumulator{currency: cur, exactSum: new(big.Rat), known: false, mismatchFound: true}
		}
	}
}

func (a *pilotArmAccumulator) isCostComplete(c *pilotCostAccumulator) bool {
	if a.registryIncomplete {
		return false
	}
	if !c.known || c.overflow || c.mismatchFound ||
		c.missingTurns != 0 || c.totalTurns <= 0 || c.reportedTurns != c.totalTurns ||
		a.totalAttempts <= 0 || c.attemptsCovered != a.totalAttempts {
		return false
	}
	_, ok := ratToFiniteFloat64(c.exactSum)
	return ok
}

func (a *pilotArmAccumulator) finalize() PilotArmSummary {
	byStage := make(map[string]PilotTokenTotals, len(a.byStage))
	for k, v := range a.byStage {
		byStage[k] = v.result()
	}
	all := a.allStages.result()
	summary := PilotArmSummary{
		Arm:                        a.arm,
		GoalsTotal:                 len(a.goals),
		AcceptedGoals:              a.accepted,
		AcceptedWithoutOwnerHelp:   a.acceptedAuto,
		AcceptedWithOwnerHelp:      a.acceptedOwner,
		AcceptedWithManualFollowup: a.acceptedManual,
		RejectedOrIncompleteGoals:  a.rejected,
		TotalAttempts:              a.totalAttempts,
		RepeatFindings:             a.repeatFindings,
		SameRuleOtherCaseFindings:  a.sameRuleFindings,
		NewDefectFindings:          a.newDefectFindings,
		TotalReviewReturns:         a.totalReturns,
		ByStage:                    byStage,
		AllStages:                  all,
		CostByCurrency:             a.finalizeCosts(),
		Goals:                      a.goals,
	}
	if a.turnsKnown && !a.turnsOverflow {
		summary.TotalTurns = int64Ptr(a.totalTurns)
	}
	if a.ownerManualKnown && !a.timeOverflow {
		summary.OwnerManualMS = int64Ptr(a.ownerManualMS)
	}
	if a.totalAcceptKnown && !a.timeOverflow {
		summary.TotalAcceptanceMS = int64Ptr(a.totalAcceptMS)
	}
	if a.accepted > 0 && all.Complete && all.Total != nil {
		summary.TokensPerAcceptedResult = float64Ptr(float64(*all.Total) / float64(a.accepted))
	}
	if a.accepted > 0 && all.Complete && all.InputUncached != nil {
		summary.UncachedPerAcceptedResult = float64Ptr(float64(*all.InputUncached) / float64(a.accepted))
	}
	return summary
}

func (a *pilotArmAccumulator) finalizeCosts() []PilotCostTotals {
	keys := make([]string, 0, len(a.costs))
	for k := range a.costs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]PilotCostTotals, 0, len(keys))
	for _, k := range keys {
		c := a.costs[k]
		item := PilotCostTotals{
			Currency:      c.currency,
			ReportedTurns: c.reportedTurns,
			MissingTurns:  c.missingTurns,
			TotalTurns:    c.totalTurns,
			Overflow:      c.overflow,
			Complete:      a.isCostComplete(c),
		}
		if c.known && !c.overflow && c.exactSum != nil {
			if f, ok := ratToFiniteFloat64(c.exactSum); ok {
				item.Total = float64Ptr(f)
			} else {
				item.Overflow = true
				item.Complete = false
			}
		}
		out = append(out, item)
	}
	return out
}

func evaluatePilotGoal(
	pairID int,
	goal PilotGoal,
	inv PilotInvariants,
	loaded *LoadedPilot,
	models *pilotModelTracker,
	report *PilotReport,
	armAcc *pilotArmAccumulator,
) PilotGoalSummary {
	checkGoalProtocolAndStops(pairID, goal, inv, report)
	collectGoalAdvisorySizeSignals(pairID, goal, report)

	goalTok := newPilotTokenAccumulator()
	var goalTurns int64
	goalTurnsKnown := true
	goalTurnsOverflow := false
	linkedReviewDurations := make(map[string]int64)
	statsReviewClean := make(map[string]bool)
	goalComplete := reconcileGoalAttemptRegistry(goal, inv, loaded, linkedReviewDurations, statsReviewClean, armAcc, report)

	var maxAttemptDurMS int64
	for _, att := range goal.Attempts {
		armAcc.totalAttempts++
		if att.DurationMS != nil && *att.DurationMS > maxAttemptDurMS {
			maxAttemptDurMS = *att.DurationMS
		}
		if !addAttemptComparableTurns(goal.GoalID, att, &goalTurns, &goalTurnsKnown, &goalTurnsOverflow, armAcc, report) {
			goalComplete = false
		}
		attComplete, costMismatch := checkAttemptUsageAndArtifact(goal.GoalID, att, inv, loaded.Artifacts, linkedReviewDurations, models, report)
		if !attComplete {
			goalComplete = false
		}
		goalTok.addUsage(att.Usage, attComplete)
		armAcc.byStage[att.Kind].addUsage(att.Usage, attComplete)
		armAcc.allStages.addUsage(att.Usage, attComplete)
		armAcc.addAttemptCosts(att, costMismatch)
	}
	for _, dur := range linkedReviewDurations {
		if dur > maxAttemptDurMS {
			maxAttemptDurMS = dur
		}
	}

	if !reconcileGoalReviewHistoryAndArtifacts(goal, inv, loaded.Artifacts, report) {
		goalComplete = false
	}

	repeats, sameRule, newDefect := countGoalReturns(goal, report)
	armAcc.repeatFindings += repeats
	armAcc.sameRuleFindings += sameRule
	armAcc.newDefectFindings += newDefect
	armAcc.totalReturns += len(goal.ReviewReturns)

	if !recordGoalTimesAndOutcome(goal, maxAttemptDurMS, armAcc, report) {
		goalComplete = false
	}

	tokResult := goalTok.result()
	if !tokResult.Complete {
		goalComplete = false
	}
	accepted := isPilotOutcomeAccepted(goal.Outcome)
	summary := PilotGoalSummary{
		GoalID:                    goal.GoalID,
		PairID:                    pairID,
		Arm:                       goal.Arm,
		Outcome:                   goal.Outcome,
		Accepted:                  accepted,
		VerifiedFirstPass:         isGoalVerifiedFirstPass(goal, loaded.Artifacts, statsReviewClean),
		Attempts:                  len(goal.Attempts),
		RoundsToAccept:            goal.RoundsToAccept,
		RepeatFindings:            repeats,
		SameRuleOtherCaseFindings: sameRule,
		NewDefectFindings:         newDefect,
		TotalReviewReturns:        len(goal.ReviewReturns),
		OwnerManualMS:             goal.OwnerManualMS,
		TotalAcceptanceMS:         goal.TotalAcceptanceMS,
		Tokens:                    tokResult,
		Complete:                  goalComplete,
	}
	if goalTurnsKnown && !goalTurnsOverflow {
		summary.Turns = int64Ptr(goalTurns)
	}
	armAcc.goals = append(armAcc.goals, summary)
	return summary
}

func addAttemptComparableTurns(
	goalID string,
	att PilotAttempt,
	goalTurns *int64,
	goalTurnsKnown *bool,
	goalTurnsOverflow *bool,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	comparableTurns := int64(att.Usage.TotalTurns)
	if att.Turns != nil && int64(*att.Turns) != comparableTurns {
		*goalTurnsKnown = false
		armAcc.turnsKnown = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: turns (%d) != usage.total_turns (%d)",
				goalID, att.AttemptID, *att.Turns, att.Usage.TotalTurns))
		return false
	}
	if comparableTurns <= 0 {
		*goalTurnsKnown = false
		armAcc.turnsKnown = false
		return false
	}
	addCheckedCount(goalTurns, goalTurnsOverflow, comparableTurns)
	addCheckedCount(&armAcc.totalTurns, &armAcc.turnsOverflow, comparableTurns)
	if *goalTurnsOverflow || armAcc.turnsOverflow {
		*goalTurnsKnown = false
		armAcc.turnsKnown = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: turn count overflow", goalID, att.AttemptID))
		return false
	}
	return true
}

func recordGoalTimesAndOutcome(goal PilotGoal, maxAttemptDurMS int64, armAcc *pilotArmAccumulator, report *PilotReport) bool {
	complete := true
	if goal.OwnerManualMS == nil {
		complete = false
		armAcc.ownerManualKnown = false
		report.CompletenessGaps = append(report.CompletenessGaps, fmt.Sprintf("goal %s: missing owner_manual_ms", goal.GoalID))
	} else {
		addNullableInt64(&armAcc.ownerManualMS, &armAcc.ownerManualKnown, &armAcc.timeOverflow, goal.OwnerManualMS)
	}
	if goal.TotalAcceptanceMS == nil {
		complete = false
		armAcc.totalAcceptKnown = false
		report.CompletenessGaps = append(report.CompletenessGaps, fmt.Sprintf("goal %s: missing total_acceptance_ms", goal.GoalID))
	} else {
		if maxAttemptDurMS > 0 && *goal.TotalAcceptanceMS < maxAttemptDurMS {
			complete = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: total_acceptance_ms (%d) is shorter than longest attempt duration_ms (%d)",
					goal.GoalID, *goal.TotalAcceptanceMS, maxAttemptDurMS))
		}
		addNullableInt64(&armAcc.totalAcceptMS, &armAcc.totalAcceptKnown, &armAcc.timeOverflow, goal.TotalAcceptanceMS)
	}
	if armAcc.timeOverflow {
		complete = false
		report.CompletenessGaps = append(report.CompletenessGaps, fmt.Sprintf("goal %s: time duration sum overflow", goal.GoalID))
	}
	if goal.PostAcceptance7d.DataLoss == nil || goal.PostAcceptance7d.DuplicateExternalAction == nil {
		complete = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: post_acceptance_7d.data_loss and duplicate_external_action must be explicitly recorded", goal.GoalID))
	}
	if isPilotOutcomeAccepted(goal.Outcome) {
		armAcc.accepted++
		switch goal.Outcome {
		case PilotOutcomeAcceptedAutonomous:
			armAcc.acceptedAuto++
		case PilotOutcomeAcceptedOwnerHelp:
			armAcc.acceptedOwner++
		case PilotOutcomeAcceptedManualFollowup:
			armAcc.acceptedManual++
		}
		if goal.RoundsToAccept == nil {
			complete = false
			report.CompletenessGaps = append(report.CompletenessGaps, fmt.Sprintf("goal %s: accepted goal missing rounds_to_accept", goal.GoalID))
		}
		if goal.PostAcceptance7d.Observed == nil || !*goal.PostAcceptance7d.Observed || goal.PostAcceptance7d.MissedMajorOrCritical == nil {
			complete = false
			report.CompletenessGaps = append(report.CompletenessGaps, fmt.Sprintf("goal %s: 7-day post-acceptance observation incomplete", goal.GoalID))
		}
	} else {
		armAcc.rejected++
	}
	return complete
}

func reconcileGoalAttemptRegistry(
	goal PilotGoal,
	inv PilotInvariants,
	loaded *LoadedPilot,
	linkedReviewDurations map[string]int64,
	statsReviewClean map[string]bool,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	complete := true
	presentReqIDs := make(map[string]struct{})
	presentReviewRuns := make(map[string]PilotAttempt)
	recordedReviewRounds := 0
	for _, att := range goal.Attempts {
		if att.Kind == PilotAttemptACPRequest {
			presentReqIDs[att.RequestID] = struct{}{}
		}
		if att.Kind == PilotAttemptReviewRound {
			recordedReviewRounds++
			presentReviewRuns[att.ReviewTask+"\x00"+att.ReviewRun] = att
		}
	}
	for _, reqID := range goal.ExpectedRequestIDs {
		if _, ok := presentReqIDs[reqID]; !ok {
			complete = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: expected_request_ids entry %q missing from attempts (dropped attempt)", goal.GoalID, reqID))
		}
	}
	if fh, ok := loaded.FlowHistory[goal.GoalID]; ok {
		if !reconcileFlowHistoryArtifact(goal.GoalID, inv, fh, presentReqIDs, recordedReviewRounds, armAcc, report) {
			complete = false
		}
	}
	if !reconcileStatsReviewsRounds(goal, inv, loaded.Artifacts, presentReviewRuns, linkedReviewDurations, statsReviewClean, armAcc, report) {
		complete = false
	}
	return complete
}

func reconcileFlowHistoryArtifact(
	goalID string,
	inv PilotInvariants,
	fh PilotFlowHistoryArtifact,
	presentReqIDs map[string]struct{},
	recordedReviewRounds int,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	if fh.ProjectID != inv.Project {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file project_id %q != pilot invariant %q", goalID, fh.ProjectID, inv.Project))
	}
	if fh.Unit == nil {
		return ok
	}
	if fh.Unit.Item.AttemptsCount == nil || *fh.Unit.Item.AttemptsCount != len(fh.Unit.Attempts) {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file unit.item.attempts_count missing or disagrees with attempts list (%d)",
				goalID, len(fh.Unit.Attempts)))
	}
	if len(fh.Unit.Attempts) == 0 && len(presentReqIDs) > 0 {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file lists 0 attempts while manifest has %d acp_request(s)",
				goalID, len(presentReqIDs)))
	}
	exportedReviewRounds := 0
	reviewRoundsKnown := true
	for _, a := range fh.Unit.Attempts {
		if _, present := presentReqIDs[a.RequestID]; !present {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file request %q (attempt_seq=%d) missing from manifest attempts",
					goalID, a.RequestID, a.AttemptSeq))
		}
		if a.ReviewRounds == nil || *a.ReviewRounds < 0 {
			ok = false
			reviewRoundsKnown = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file request %q missing valid review_rounds count", goalID, a.RequestID))
		} else {
			exportedReviewRounds += *a.ReviewRounds
		}
	}
	if reviewRoundsKnown && recordedReviewRounds < exportedReviewRounds {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file records %d review_rounds across attempts, manifest has only %d",
				goalID, exportedReviewRounds, recordedReviewRounds))
	}
	return ok
}

func reconcileStatsReviewsRounds(
	goal PilotGoal,
	inv PilotInvariants,
	artifacts map[string]PilotArtifactRef,
	presentReviewRuns map[string]PilotAttempt,
	linkedReviewDurations map[string]int64,
	statsReviewClean map[string]bool,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	complete := true
	returnsByAttempt := make(map[string]int)
	for _, ret := range goal.ReviewReturns {
		returnsByAttempt[ret.AttemptID]++
	}
	for _, att := range goal.Attempts {
		ref, ok := artifacts[att.AttemptID]
		if !ok || ref.ReviewStats == nil {
			continue
		}
		if !reconcileSingleStatsReviewsArtifact(goal.GoalID, att.AttemptID, inv, ref.ReviewStats, presentReviewRuns, returnsByAttempt, linkedReviewDurations, statsReviewClean, armAcc, report) {
			complete = false
		}
	}
	return complete
}

func reconcileSingleStatsReviewsArtifact(
	goalID, acpAttemptID string,
	inv PilotInvariants,
	rs *PilotRequestReviewStatsArtifact,
	presentReviewRuns map[string]PilotAttempt,
	returnsByAttempt map[string]int,
	linkedReviewDurations map[string]int64,
	statsReviewClean map[string]bool,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	prefix := fmt.Sprintf("goal %s attempt %s", goalID, acpAttemptID)
	if !rs.HasRounds || rs.Revmux.TotalRounds == nil || rs.Revmux.ActiveRounds == nil {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews artifact missing rounds or revmux total_rounds/active_rounds", prefix))
		return false
	}
	if *rs.Revmux.TotalRounds != len(rs.Rounds) {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews total_rounds (%d) != exported rounds (%d)", prefix, *rs.Revmux.TotalRounds, len(rs.Rounds)))
	}
	if *rs.Revmux.ActiveRounds != 0 {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews has %d active (unfinished) round(s)", prefix, *rs.Revmux.ActiveRounds))
	}
	sortedRounds := make([]PilotRequestReviewRoundArtifact, len(rs.Rounds))
	copy(sortedRounds, rs.Rounds)
	sort.SliceStable(sortedRounds, func(i, j int) bool { return sortedRounds[i].Round < sortedRounds[j].Round })

	seenRoundNum := make(map[int]struct{}, len(sortedRounds))
	seenRunKey := make(map[string]struct{}, len(sortedRounds))
	hasCompletedRound := false
	for idx, r := range sortedRounds {
		expectedRound := idx + 1
		key := r.RevmuxTask + "\x00" + r.RevmuxRun
		if _, dup := seenRoundNum[r.Round]; dup || r.Round != expectedRound {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: stats reviews rounds are non-contiguous or duplicate (expected round %d, got %d)", prefix, expectedRound, r.Round))
		}
		seenRoundNum[r.Round] = struct{}{}
		if _, dup := seenRunKey[key]; dup {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: stats reviews duplicate review run (%s/%s)", prefix, r.RevmuxTask, r.RevmuxRun))
		}
		seenRunKey[key] = struct{}{}

		expectedProfile := inv.ReviewProfile
		if hasCompletedRound {
			expectedProfile = effectiveReviewConfirmProfile(inv)
		}
		if r.State == "passed" || r.State == "failed" {
			hasCompletedRound = true
		}

		manAtt, present := presentReviewRuns[key]
		if !present {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: stats reviews round %d (%s/%s) missing from manifest review_round attempts",
					goalID, r.Round, r.RevmuxTask, r.RevmuxRun))
			continue
		}
		roundOK, cleanPass := reconcileSingleStatsReviewRound(goalID, expectedProfile, manAtt, r, returnsByAttempt[manAtt.AttemptID], linkedReviewDurations, report)
		if !roundOK {
			ok = false
		}
		statsReviewClean[manAtt.AttemptID] = roundOK && cleanPass && r.Round == 1
	}
	return ok
}

func effectiveReviewConfirmProfile(inv PilotInvariants) string {
	if strings.TrimSpace(inv.ReviewConfirmProfile) != "" {
		return strings.TrimSpace(inv.ReviewConfirmProfile)
	}
	if inv.ReviewProfile == "hybrid" {
		return "hybrid-final"
	}
	return inv.ReviewProfile
}

func reconcileSingleStatsReviewRound(
	goalID string,
	expectedProfile string,
	manAtt PilotAttempt,
	r PilotRequestReviewRoundArtifact,
	manReturnCount int,
	linkedReviewDurations map[string]int64,
	report *PilotReport,
) (roundOK bool, cleanPass bool) {
	ok := true
	prefix := fmt.Sprintf("goal %s attempt %s", goalID, manAtt.AttemptID)
	if r.Profile == "" || r.Profile != expectedProfile {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("%s: stats reviews round %d profile %q != expected policy profile %q", prefix, r.Round, r.Profile, expectedProfile))
	}
	if manAtt.Round == nil || *manAtt.Round != r.Round {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest round does not match stats reviews round %d", prefix, r.Round))
	}
	if !reconcileStatsReviewOutcomeAndSources(prefix, manAtt, r, manReturnCount, report) {
		ok = false
	}
	if r.Revmux.Status != "complete" {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews round %d telemetry status %q (expected \"complete\")", prefix, r.Round, r.Revmux.Status))
	}
	if r.Revmux.Tokens == nil {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews round %d missing revmux.tokens", prefix, r.Round))
	} else if manAtt.Usage.Total != nil && *r.Revmux.Tokens != *manAtt.Usage.Total {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest total (%d) != stats reviews revmux.tokens (%d)", prefix, *manAtt.Usage.Total, *r.Revmux.Tokens))
	}
	if !recordLinkedReviewDuration(prefix, manAtt, r.Revmux.DurationMS, linkedReviewDurations, report) {
		ok = false
	}
	cleanPass = r.State == "passed" && r.GatePassed != nil && *r.GatePassed &&
		r.GatingCount != nil && *r.GatingCount == 0 && r.Revmux.Status == "complete"
	return ok, cleanPass
}

func reconcileStatsReviewOutcomeAndSources(
	prefix string,
	manAtt PilotAttempt,
	r PilotRequestReviewRoundArtifact,
	manReturnCount int,
	report *PilotReport,
) bool {
	ok := true
	sourcesClean := r.Degraded != nil && !*r.Degraded && r.Sources != nil &&
		r.Sources.Expected > 0 && r.Sources.Reported == r.Sources.Expected && r.Sources.DegradedCount == 0
	if !sourcesClean {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews round %d degraded or incomplete source coverage", prefix, r.Round))
	}
	if r.GatePassed == nil || r.GatingCount == nil {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews round %d missing gate_passed or gating_count", prefix, r.Round))
		return ok
	}
	switch r.State {
	case "passed":
		if !*r.GatePassed || *r.GatingCount != 0 || manAtt.Status != PilotAttemptStatusPassed || manReturnCount != 0 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: stats reviews round %d state=passed inconsistent with gate_passed=%t gating_count=%d manifest_status=%q returns=%d",
					prefix, r.Round, *r.GatePassed, *r.GatingCount, manAtt.Status, manReturnCount))
		}
	case "failed":
		if *r.GatePassed || *r.GatingCount <= 0 || manAtt.Status == PilotAttemptStatusPassed || manReturnCount != *r.GatingCount {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: stats reviews round %d state=failed inconsistent with gate_passed=%t gating_count=%d manifest_status=%q returns=%d",
					prefix, r.Round, *r.GatePassed, *r.GatingCount, manAtt.Status, manReturnCount))
		}
	default:
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews round %d has non-clean state %q", prefix, r.Round, r.State))
	}
	return ok
}

func recordLinkedReviewDuration(
	prefix string,
	att PilotAttempt,
	artDur *int64,
	linkedReviewDurations map[string]int64,
	report *PilotReport,
) bool {
	if artDur == nil {
		return true
	}
	if *artDur < 0 {
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: linked review artifact has negative duration_ms (%d)", prefix, *artDur))
		return false
	}
	ok := true
	if att.DurationMS != nil && *att.DurationMS != *artDur {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest duration_ms (%d) != linked review artifact duration_ms (%d)", prefix, *att.DurationMS, *artDur))
	}
	if prev, exists := linkedReviewDurations[att.AttemptID]; exists && prev != *artDur {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: conflicting linked review durations (%d vs %d)", prefix, prev, *artDur))
		if *artDur > prev {
			linkedReviewDurations[att.AttemptID] = *artDur
		}
		return ok
	}
	linkedReviewDurations[att.AttemptID] = *artDur
	return ok
}

func reconcileGoalReviewHistoryAndArtifacts(goal PilotGoal, inv PilotInvariants, artifacts map[string]PilotArtifactRef, report *PilotReport) bool {
	complete := true
	returnsByAttempt := make(map[string][]PilotReviewReturn)
	for _, ret := range goal.ReviewReturns {
		returnsByAttempt[ret.AttemptID] = append(returnsByAttempt[ret.AttemptID], ret)
	}

	acpCount := 0
	var reviewAttempts []PilotAttempt
	for _, att := range goal.Attempts {
		switch att.Kind {
		case PilotAttemptACPRequest:
			acpCount++
		case PilotAttemptReviewRound:
			reviewAttempts = append(reviewAttempts, att)
		}
	}

	if len(reviewAttempts) > inv.MaxReviewRounds {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: recorded review_round attempts (%d) exceed max_review_rounds (%d)",
				goal.GoalID, len(reviewAttempts), inv.MaxReviewRounds))
	}

	terminalReview, chronOK := checkReviewAttemptChronology(goal.GoalID, reviewAttempts, returnsByAttempt, report)
	if !chronOK {
		complete = false
	}

	if isPilotOutcomeAccepted(goal.Outcome) {
		if acpCount == 0 {
			complete = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: accepted goal missing acp_request attempt", goal.GoalID))
		}
		if len(reviewAttempts) == 0 {
			complete = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: accepted goal missing review_round attempt", goal.GoalID))
		} else {
			if terminalReview == nil || terminalReview.Status != PilotAttemptStatusPassed {
				complete = false
				status := ""
				attID := ""
				if terminalReview != nil {
					status = terminalReview.Status
					attID = terminalReview.AttemptID
				}
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s: accepted goal terminal review_round %s has status %q (expected passed)",
						goal.GoalID, attID, status))
			}
			if goal.RoundsToAccept != nil && *goal.RoundsToAccept != len(reviewAttempts) {
				complete = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s: rounds_to_accept (%d) != recorded review_round attempts (%d)",
						goal.GoalID, *goal.RoundsToAccept, len(reviewAttempts)))
			}
		}
	}

	for _, att := range reviewAttempts {
		ref, ok := artifacts[att.AttemptID]
		if !ok || ref.RevmuxReport == nil {
			continue
		}
		if !reconcileRevmuxReturnsAndGate(goal.GoalID, att, ref.RevmuxReport, returnsByAttempt[att.AttemptID], report) {
			complete = false
		}
	}
	return complete
}

func checkReviewAttemptChronology(
	goalID string,
	reviewAttempts []PilotAttempt,
	returnsByAttempt map[string][]PilotReviewReturn,
	report *PilotReport,
) (*PilotAttempt, bool) {
	ok := true
	taskOrder := make([]string, 0)
	byTask := make(map[string][]PilotAttempt)
	for _, att := range reviewAttempts {
		if att.Status == PilotAttemptStatusPassed && len(returnsByAttempt[att.AttemptID]) > 0 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: passed review_round attempt cannot carry %d blocking review_returns",
					goalID, att.AttemptID, len(returnsByAttempt[att.AttemptID])))
		}
		if att.Round == nil || *att.Round < 1 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: review_round attempt missing positive round number", goalID, att.AttemptID))
		}
		if _, exists := byTask[att.ReviewTask]; !exists {
			taskOrder = append(taskOrder, att.ReviewTask)
		}
		byTask[att.ReviewTask] = append(byTask[att.ReviewTask], att)
	}

	var terminal *PilotAttempt
	for _, task := range taskOrder {
		atts := byTask[task]
		seenRounds := make(map[int]struct{}, len(atts))
		maxRound := -1
		var taskTerminal PilotAttempt
		for idx, att := range atts {
			if att.Round == nil {
				continue
			}
			r := *att.Round
			if _, dup := seenRounds[r]; dup {
				ok = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s review_task %s: duplicate round %d", goalID, task, r))
			}
			seenRounds[r] = struct{}{}
			if r != idx+1 {
				ok = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s review_task %s attempt %s: non-contiguous or out-of-order round %d (expected %d)",
						goalID, task, att.AttemptID, r, idx+1))
			}
			if r > maxRound {
				maxRound = r
				taskTerminal = att
			}
		}
		if maxRound > 0 {
			cp := taskTerminal
			terminal = &cp
		} else if len(atts) > 0 {
			cp := atts[len(atts)-1]
			terminal = &cp
		}
	}
	return terminal, ok
}

func reconcileRevmuxReturnsAndGate(goalID string, att PilotAttempt, rev *PilotRevmuxArtifact, rets []PilotReviewReturn, report *PilotReport) bool {
	ok := true
	prefix := fmt.Sprintf("goal %s attempt %s", goalID, att.AttemptID)
	if rev.GatePassed == nil || rev.GatingCount == nil || !rev.HasFindings {
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: revmux artifact missing required gate_passed, gating_count, or findings", prefix))
		return false
	}
	gatingIDs := make(map[string]struct{})
	for _, f := range rev.Findings {
		if f.Severity == "critical" || f.Severity == "major" {
			if _, dup := gatingIDs[f.ID]; dup {
				ok = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("%s: revmux artifact has duplicate gating finding id %q", prefix, f.ID))
			}
			gatingIDs[f.ID] = struct{}{}
		}
	}
	if len(gatingIDs) != *rev.GatingCount {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: revmux gating_count (%d) != derived major/critical findings (%d)", prefix, *rev.GatingCount, len(gatingIDs)))
	}
	if *rev.GatePassed != (*rev.GatingCount == 0) {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: revmux gate_passed (%t) inconsistent with gating_count (%d)", prefix, *rev.GatePassed, *rev.GatingCount))
	}
	if (*rev.GatePassed && att.Status != PilotAttemptStatusPassed) || (!*rev.GatePassed && att.Status == PilotAttemptStatusPassed) {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest status %q contradicts revmux gate_passed=%t", prefix, att.Status, *rev.GatePassed))
	}
	retIDs := make(map[string]struct{}, len(rets))
	for _, r := range rets {
		retIDs[r.FindingID] = struct{}{}
		if _, found := gatingIDs[r.FindingID]; !found {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: review_return finding_id %q not present in revmux gating findings", prefix, r.FindingID))
		}
	}
	missingIDs := make([]string, 0)
	for id := range gatingIDs {
		if _, found := retIDs[id]; !found {
			missingIDs = append(missingIDs, id)
		}
	}
	sort.Strings(missingIDs)
	for _, id := range missingIDs {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: revmux gating finding %q missing from manifest review_returns", prefix, id))
	}
	return ok
}

func isGoalVerifiedFirstPass(goal PilotGoal, artifacts map[string]PilotArtifactRef, statsReviewClean map[string]bool) bool {
	if !isPilotOutcomeAccepted(goal.Outcome) || goal.RoundsToAccept == nil || *goal.RoundsToAccept != 1 || len(goal.ReviewReturns) != 0 {
		return false
	}
	reviewAttempts := 0
	for _, att := range goal.Attempts {
		if att.Kind != PilotAttemptReviewRound {
			continue
		}
		reviewAttempts++
		if att.Status != PilotAttemptStatusPassed || att.Round == nil || *att.Round != 1 {
			return false
		}
		if ref, ok := artifacts[att.AttemptID]; ok && ref.RevmuxReport != nil {
			rev := ref.RevmuxReport
			if rev.GatePassed == nil || !*rev.GatePassed || rev.GatingCount == nil || *rev.GatingCount != 0 {
				return false
			}
			if !revmuxSourcesClean(rev) {
				return false
			}
		}
		if clean, linked := statsReviewClean[att.AttemptID]; linked && !clean {
			return false
		}
	}
	return reviewAttempts == 1
}

func checkGoalProtocolAndStops(pairID int, goal PilotGoal, inv PilotInvariants, report *PilotReport) {
	if goal.CheckOrderMode != "" && goal.CheckOrderMode != inv.CheckOrderMode {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s (pair %d): check_order_mode %q differs from pilot invariant %q",
				goal.GoalID, pairID, goal.CheckOrderMode, inv.CheckOrderMode))
	}
	if goal.RoundsToAccept != nil && *goal.RoundsToAccept > inv.MaxReviewRounds {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: rounds_to_accept (%d) exceeds max_review_rounds (%d)",
				goal.GoalID, *goal.RoundsToAccept, inv.MaxReviewRounds))
	}
	checkSelfCheckCompliance(goal, report)
	if goal.PostAcceptance7d.MissedMajorOrCritical != nil && *goal.PostAcceptance7d.MissedMajorOrCritical > 0 {
		report.StopSignals = append(report.StopSignals,
			fmt.Sprintf("goal %s: %d missed major/critical defect(s) within 7 days", goal.GoalID, *goal.PostAcceptance7d.MissedMajorOrCritical))
	}
	if goal.PostAcceptance7d.DataLoss != nil && *goal.PostAcceptance7d.DataLoss {
		report.StopSignals = append(report.StopSignals, fmt.Sprintf("goal %s: data_loss reported", goal.GoalID))
	}
	if goal.PostAcceptance7d.DuplicateExternalAction != nil && *goal.PostAcceptance7d.DuplicateExternalAction {
		report.StopSignals = append(report.StopSignals, fmt.Sprintf("goal %s: duplicate_external_action reported", goal.GoalID))
	}
}

func checkSelfCheckCompliance(goal PilotGoal, report *PilotReport) {
	if goal.Arm == PilotArmBaseline {
		if goal.SelfCheck != nil {
			report.ProtocolViolations = append(report.ProtocolViolations,
				fmt.Sprintf("goal %s: baseline arm must not include self_check", goal.GoalID))
		}
		return
	}
	if goal.SelfCheck == nil {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check arm requires self_check block", goal.GoalID))
		return
	}
	sc := goal.SelfCheck
	if len(sc.Rules) > PilotMaxSelfCheckRules {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check has %d rules (max %d)", goal.GoalID, len(sc.Rules), PilotMaxSelfCheckRules))
	}
	for i, rule := range sc.Rules {
		if strings.TrimSpace(rule.RuleID) == "" || strings.TrimSpace(rule.MutationSites) == "" ||
			strings.TrimSpace(rule.Readers) == "" || strings.TrimSpace(rule.ForbiddenOutcome) == "" {
			report.ProtocolViolations = append(report.ProtocolViolations,
				fmt.Sprintf("goal %s: self_check rule #%d missing required fields", goal.GoalID, i+1))
		}
	}
	if sc.DevScenarioTableChecked == nil || !*sc.DevScenarioTableChecked {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check dev_scenario_table_checked must be explicitly true", goal.GoalID))
	}
	if strings.TrimSpace(sc.CoordIndependentCase) == "" {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check coord_independent_case is required", goal.GoalID))
	}
	if sc.ExtraAgentOrMandatoryModel == nil || *sc.ExtraAgentOrMandatoryModel {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check extra_agent_or_mandatory_model_call must be explicitly false", goal.GoalID))
	}
	if sc.FullPerCardReviewAdded == nil || *sc.FullPerCardReviewAdded {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check full_per_card_review_added must be explicitly false", goal.GoalID))
	}
}

func countGoalReturns(goal PilotGoal, report *PilotReport) (repeats, sameRule, newDefect int) {
	for _, ret := range goal.ReviewReturns {
		switch ret.Classification {
		case PilotReturnRepeat:
			repeats++
			if ret.AllRuleSitesCheckedNextRnd == nil || !*ret.AllRuleSitesCheckedNextRnd {
				report.ProtocolViolations = append(report.ProtocolViolations,
					fmt.Sprintf("goal %s finding %s: repeat finding missing all_rule_sites_checked_before_next_round=true",
						goal.GoalID, ret.FindingID))
			}
		case PilotReturnSameRuleOtherCase:
			sameRule++
		case PilotReturnNewDefect:
			newDefect++
		}
	}
	return repeats, sameRule, newDefect
}

func checkAttemptUsageAndArtifact(
	goalID string,
	att PilotAttempt,
	inv PilotInvariants,
	artifacts map[string]PilotArtifactRef,
	linkedReviewDurations map[string]int64,
	models *pilotModelTracker,
	report *PilotReport,
) (bool, map[string]bool) {
	u := att.Usage
	complete := true
	prefix := fmt.Sprintf("goal %s attempt %s", goalID, att.AttemptID)
	costMismatch := make(map[string]bool)

	if u.TokenAccountingBasis != PilotAccountingUncachedSplitVerified {
		complete = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: token_accounting_basis=%q (uncached split not verified)", prefix, u.TokenAccountingBasis))
	}
	if u.Overflow {
		complete = false
		report.CompletenessGaps = append(report.CompletenessGaps, fmt.Sprintf("%s: token counter overflow", prefix))
	}
	if u.MissingTurns > 0 || u.TotalTurns == 0 {
		complete = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: incomplete turn coverage (%d/%d reported)", prefix, u.ReportedTurns, u.TotalTurns))
	}
	if u.InputUncached == nil || u.Output == nil || u.CacheRead == nil || u.CacheWrite == nil || u.Total == nil {
		complete = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: missing split token counter(s) (input_uncached/output/cache_read/cache_write/total)", prefix))
	} else if u.TokenAccountingBasis == PilotAccountingUncachedSplitVerified {
		if !checkSplitTotalReconciles(prefix, u, report) {
			complete = false
		}
	}
	if !checkZeroReconciliation(prefix, att, report) {
		complete = false
	}
	if ref, ok := artifacts[att.AttemptID]; ok {
		if !reconcileAttemptWithArtifact(prefix, goalID, att, inv, ref, linkedReviewDurations, models, costMismatch, report) {
			complete = false
		}
	}
	return complete, costMismatch
}

func checkSplitTotalReconciles(prefix string, u PilotStageUsage, report *PilotReport) bool {
	parts := []int64{*u.InputUncached, *u.Output, *u.CacheRead, *u.CacheWrite}
	if u.Thought != nil {
		parts = append(parts, *u.Thought)
	}
	var sum int64
	for _, p := range parts {
		next, ov := addInt64Checked(sum, p)
		if ov {
			report.CompletenessGaps = append(report.CompletenessGaps, fmt.Sprintf("%s: split token sum overflow", prefix))
			return false
		}
		sum = next
	}
	if sum != *u.Total {
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: split token sum (%d) != total (%d)", prefix, sum, *u.Total))
		return false
	}
	return true
}

func checkZeroReconciliation(prefix string, att PilotAttempt, report *PilotReport) bool {
	u := att.Usage
	if u.ReportedTurns == 0 {
		return true
	}
	hasZero := (u.InputUncached != nil && *u.InputUncached == 0) ||
		(u.Output != nil && *u.Output == 0) ||
		(u.CacheRead != nil && *u.CacheRead == 0) ||
		(u.CacheWrite != nil && *u.CacheWrite == 0) ||
		(u.Total != nil && *u.Total == 0)
	if !hasZero {
		return true
	}
	if u.ZeroReconciled && strings.TrimSpace(u.ZeroReconciliationNote) != "" {
		return true
	}
	report.CompletenessGaps = append(report.CompletenessGaps,
		fmt.Sprintf("%s: zero token counter on attempt with reported turns without zero_reconciled confirmation", prefix))
	return false
}

func reconcileAttemptWithArtifact(
	prefix, goalID string,
	att PilotAttempt,
	inv PilotInvariants,
	ref PilotArtifactRef,
	linkedReviewDurations map[string]int64,
	models *pilotModelTracker,
	costMismatch map[string]bool,
	report *PilotReport,
) bool {
	switch {
	case ref.RequestReport != nil:
		reconcileRequestAgents(prefix, goalID, ref.RequestReport.Agents, inv, models, report)
		return reconcileACPUsageArtifact(prefix, att, inv, ref, ref.RequestReport.ProjectID, ref.RequestReport.RequestID, ref.RequestReport.Window, ref.RequestReport.Usage, costMismatch, report)
	case ref.ReviewStats != nil:
		return reconcileACPUsageArtifact(prefix, att, inv, ref, ref.ReviewStats.ProjectID, ref.ReviewStats.RequestID, ref.ReviewStats.Window, ref.ReviewStats.ACP.Totals.Usage, costMismatch, report)
	case ref.RevmuxReport != nil:
		return reconcileRevmuxArtifact(prefix, att, ref.RevmuxReport, linkedReviewDurations, report)
	default:
		return true
	}
}

func reconcileRequestAgents(
	prefix, goalID string,
	agents []AgentGroupStats,
	inv PilotInvariants,
	models *pilotModelTracker,
	report *PilotReport,
) {
	for _, ag := range agents {
		role := strings.TrimSpace(ag.Key.Role)
		profileKey := ""
		if ag.Key.ProfileKey != nil {
			profileKey = strings.TrimSpace(*ag.Key.ProfileKey)
		}
		if role == "coordinator" && profileKey != "" && profileKey != inv.CoordinatorProfile {
			report.ProtocolViolations = append(report.ProtocolViolations,
				fmt.Sprintf("%s: stats request coordinator profile %q != pilot invariant %q", prefix, profileKey, inv.CoordinatorProfile))
		}
		if role == "developer" && profileKey != "" && profileKey != inv.DeveloperProfile {
			report.ProtocolViolations = append(report.ProtocolViolations,
				fmt.Sprintf("%s: stats request developer profile %q != pilot invariant %q", prefix, profileKey, inv.DeveloperProfile))
		}
		if (role == "coordinator" || role == "developer") && ag.Key.ConfiguredModel != nil && strings.TrimSpace(*ag.Key.ConfiguredModel) != "" {
			model := strings.TrimSpace(*ag.Key.ConfiguredModel)
			if prev, exists := models.byRole[role]; exists && prev != model {
				report.ProtocolViolations = append(report.ProtocolViolations,
					fmt.Sprintf("%s: stats request %s configured_model %q conflicts with %q seen on goal %s",
						prefix, role, model, prev, models.goalByRole[role]))
			} else if !exists {
				models.byRole[role] = model
				models.goalByRole[role] = goalID
			}
		}
	}
}

func reconcileACPUsageArtifact(
	prefix string,
	att PilotAttempt,
	inv PilotInvariants,
	ref PilotArtifactRef,
	artProjID, artReqID string,
	win MetricsWindow,
	artUsage UsageMetrics,
	costMismatch map[string]bool,
	report *PilotReport,
) bool {
	ok := true
	if !ref.HasUsage || !ref.HasWindow {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file missing required usage or window section", prefix))
	}
	if artProjID != inv.Project {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file project_id %q != pilot invariant %q", prefix, artProjID, inv.Project))
	}
	if artReqID != att.RequestID {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file request_id %q != attempt request_id %q", prefix, artReqID, att.RequestID))
	}
	if win.From != nil || win.To != nil {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file uses narrowed window (from/to set); full lifetime snapshot required", prefix))
	}
	orderedCounters := []struct {
		name    string
		counter UsageCounter
	}{
		{"input_tokens", artUsage.InputTokens},
		{"output_tokens", artUsage.OutputTokens},
		{"cached_read_tokens", artUsage.CachedReadTokens},
		{"cached_write_tokens", artUsage.CachedWriteTokens},
		{"total_tokens", artUsage.TotalTokens},
	}
	for _, c := range orderedCounters {
		if c.counter.Overflow || c.counter.MissingTurns > 0 || c.counter.CoverageUnknown || c.counter.Total == nil ||
			c.counter.ReportedTurns != artUsage.ACPTurns || c.counter.TotalTurns != artUsage.ACPTurns {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: source_file %s incomplete or turn coverage (%d/%d) != acp_turns (%d) (missing_turns=%d overflow=%t unknown_cov=%t)",
					prefix, c.name, c.counter.ReportedTurns, c.counter.TotalTurns, artUsage.ACPTurns, c.counter.MissingTurns, c.counter.Overflow, c.counter.CoverageUnknown))
		}
	}
	if !reconcileACPCounterValues(prefix, att.Usage, artUsage, report) {
		ok = false
	}
	reconcileArtifactCosts(att.Usage, artUsage.Cost, costMismatch)
	return ok
}

func reconcileACPCounterValues(prefix string, man PilotStageUsage, art UsageMetrics, report *PilotReport) bool {
	ok := true
	checks := []struct {
		name   string
		manVal *int64
		artVal *int64
	}{
		{"total", man.Total, art.TotalTokens.Total},
		{"output", man.Output, art.OutputTokens.Total},
		{"cache_read", man.CacheRead, art.CachedReadTokens.Total},
		{"cache_write", man.CacheWrite, art.CachedWriteTokens.Total},
	}
	for _, c := range checks {
		if c.artVal != nil && c.manVal != nil && *c.artVal != *c.manVal {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: manifest %s (%d) != source_file %s (%d)", prefix, c.name, *c.manVal, c.name, *c.artVal))
		}
	}
	if man.TotalTurns != art.ACPTurns {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest total_turns (%d) != source_file acp_turns (%d)", prefix, man.TotalTurns, art.ACPTurns))
	}
	return ok
}

func reconcileArtifactCosts(man PilotStageUsage, artCost UsageCostSummary, costMismatch map[string]bool) {
	manMap := make(map[string]PilotCostRecord, len(man.CostByCurrency))
	union := make(map[string]struct{}, len(man.CostByCurrency)+len(artCost.ByCurrency))
	for _, c := range man.CostByCurrency {
		cur := strings.ToUpper(strings.TrimSpace(c.Currency))
		manMap[cur] = c
		union[cur] = struct{}{}
	}
	artMap := make(map[string]CurrencyCost, len(artCost.ByCurrency))
	for _, ac := range artCost.ByCurrency {
		cur := strings.ToUpper(strings.TrimSpace(ac.Currency))
		artMap[cur] = ac
		union[cur] = struct{}{}
	}
	artCoverageOK := artCost.MissingTurns == 0 && artCost.TotalTurns == man.TotalTurns && artCost.ReportedTurns == man.TotalTurns
	for cur := range union {
		mc, inMan := manMap[cur]
		ac, inArt := artMap[cur]
		if !artCoverageOK || !inMan || !inArt || ac.Overflow || ac.Total == nil || mc.Amount == nil || mc.Overflow {
			costMismatch[cur] = true
			continue
		}
		if ac.ReportedTurns != man.TotalTurns || ac.ReportedTurns != mc.ReportedTurns || mc.MissingTurns > 0 || mc.TotalTurns != man.TotalTurns {
			costMismatch[cur] = true
			continue
		}
		rArt, okA := floatToExactDecimalRat(*ac.Total)
		rMan, okM := floatToExactDecimalRat(*mc.Amount)
		if !okA || !okM || rArt.Cmp(rMan) != 0 {
			costMismatch[cur] = true
		}
	}
}

func revmuxSourcesClean(rev *PilotRevmuxArtifact) bool {
	if rev == nil || rev.Sources == nil || !rev.HasDegraded || rev.Sources.Degraded == nil {
		return false
	}
	if rev.Sources.Expected == nil || rev.Sources.Reported == nil ||
		*rev.Sources.Expected <= 0 || *rev.Sources.Reported != *rev.Sources.Expected || len(rev.Sources.Degraded) > 0 {
		return false
	}
	if rev.HasAgents {
		if len(rev.Sources.Agents) != *rev.Sources.Expected {
			return false
		}
		seen := make(map[string]struct{}, len(rev.Sources.Agents))
		for _, ag := range rev.Sources.Agents {
			name := strings.TrimSpace(ag.Name)
			if name == "" || ag.Degraded == nil || *ag.Degraded {
				return false
			}
			if _, dup := seen[name]; dup {
				return false
			}
			seen[name] = struct{}{}
		}
	}
	return true
}

func reconcileRevmuxArtifact(
	prefix string,
	att PilotAttempt,
	rev *PilotRevmuxArtifact,
	linkedReviewDurations map[string]int64,
	report *PilotReport,
) bool {
	ok := true
	if rev.Scope.Task != att.ReviewTask || rev.Scope.Run != att.ReviewRun {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file revmux scope (%s/%s) != attempt (%s/%s)",
				prefix, rev.Scope.Task, rev.Scope.Run, att.ReviewTask, att.ReviewRun))
	}
	if !revmuxSourcesClean(rev) {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file revmux run degraded or missing/mismatched sources", prefix))
	}
	if rev.Stats.Tokens == nil {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file revmux missing stats.tokens", prefix))
	} else if att.Usage.Total != nil && *rev.Stats.Tokens != *att.Usage.Total {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest total (%d) != source_file revmux tokens (%d)", prefix, *att.Usage.Total, *rev.Stats.Tokens))
	}
	if !recordLinkedReviewDuration(prefix, att, rev.Stats.DurationMS, linkedReviewDurations, report) {
		ok = false
	}
	return ok
}

func collectGoalAdvisorySizeSignals(pairID int, goal PilotGoal, report *PilotReport) {
	if goal.SizeSignals == nil {
		return
	}
	sz := goal.SizeSignals
	if sz.AddedImplLines != nil && *sz.AddedImplLines >= PilotSizeWarnAddedLines {
		report.AdvisorySizeSignals = append(report.AdvisorySizeSignals, PilotAdvisorySizeSignal{
			GoalID:       goal.GoalID,
			PairID:       pairID,
			Arm:          goal.Arm,
			Signal:       "added_impl_lines_high",
			Observed:     fmt.Sprintf("%d lines", *sz.AddedImplLines),
			Threshold:    fmt.Sprintf(">= %d lines", PilotSizeWarnAddedLines),
			AdvisoryOnly: true,
		})
	}
	if sz.ACPToFirstReviewMS != nil && *sz.ACPToFirstReviewMS >= PilotSizeWarnACPToReview45mMS {
		sig := "acp_to_first_review_45m"
		thr := ">= 45m"
		if *sz.ACPToFirstReviewMS >= PilotSizeWarnACPToReview60mMS {
			sig = "acp_to_first_review_60m"
			thr = ">= 60m"
		}
		report.AdvisorySizeSignals = append(report.AdvisorySizeSignals, PilotAdvisorySizeSignal{
			GoalID:       goal.GoalID,
			PairID:       pairID,
			Arm:          goal.Arm,
			Signal:       sig,
			Observed:     fmt.Sprintf("%dms", *sz.ACPToFirstReviewMS),
			Threshold:    thr,
			AdvisoryOnly: true,
		})
	}
	if sz.Round1GatingFindings != nil && *sz.Round1GatingFindings >= PilotSizeWarnRound1Findings {
		report.AdvisorySizeSignals = append(report.AdvisorySizeSignals, PilotAdvisorySizeSignal{
			GoalID:       goal.GoalID,
			PairID:       pairID,
			Arm:          goal.Arm,
			Signal:       "round1_gating_findings_high",
			Observed:     fmt.Sprintf("%d findings", *sz.Round1GatingFindings),
			Threshold:    fmt.Sprintf(">= %d findings", PilotSizeWarnRound1Findings),
			AdvisoryOnly: true,
		})
	}
}

func comparePilotPair(pair PilotPair, base, sc PilotGoalSummary) PilotPairComparison {
	cmp := PilotPairComparison{
		PairID:            pair.PairID,
		ComparabilityNote: pair.ComparabilityNote,
		BaselineGoalID:    base.GoalID,
		SelfCheckGoalID:   sc.GoalID,
	}
	if !base.Accepted && !sc.Accepted {
		improved := false
		cmp.ComparisonMode = "both_unaccepted"
		cmp.SelfCheckImproved = &improved
		cmp.Detail = "neither goal in pair was accepted"
		return cmp
	}
	if !sc.Accepted && base.Accepted {
		improved := false
		cmp.ComparisonMode = "self_check_unaccepted"
		cmp.SelfCheckImproved = &improved
		cmp.Detail = "self_check goal was not accepted while baseline succeeded"
		return cmp
	}
	if sc.Accepted && !base.Accepted {
		// Acceptance advantage is tracked separately; count rework improvement only
		// when the pair also demonstrates strictly fewer repeats/returns without regression.
		improved := sc.RepeatFindings <= base.RepeatFindings &&
			sc.TotalReviewReturns <= base.TotalReviewReturns &&
			(sc.RepeatFindings < base.RepeatFindings || sc.TotalReviewReturns < base.TotalReviewReturns)
		cmp.ComparisonMode = "baseline_unaccepted"
		cmp.SelfCheckImproved = &improved
		cmp.Detail = fmt.Sprintf("self_check accepted while baseline unaccepted (baseline repeats=%d returns=%d vs self_check repeats=%d returns=%d)",
			base.RepeatFindings, base.TotalReviewReturns, sc.RepeatFindings, sc.TotalReviewReturns)
		return cmp
	}

	if base.VerifiedFirstPass && sc.VerifiedFirstPass {
		cmp.ComparisonMode = "first_round_turns_and_attempts"
		if base.Turns == nil || sc.Turns == nil {
			cmp.Detail = "both goals verified round-1 pass, but comparable turn counts are unknown"
			return cmp
		}
		improved := (*sc.Turns < *base.Turns && sc.Attempts <= base.Attempts) ||
			(*sc.Turns <= *base.Turns && sc.Attempts < base.Attempts)
		cmp.SelfCheckImproved = &improved
		cmp.Detail = fmt.Sprintf("both verified round-1 pass: baseline turns=%d attempts=%d vs self_check turns=%d attempts=%d",
			*base.Turns, base.Attempts, *sc.Turns, sc.Attempts)
		return cmp
	}

	cmp.ComparisonMode = "repeats_and_rework"
	improved := sc.RepeatFindings <= base.RepeatFindings &&
		sc.TotalReviewReturns <= base.TotalReviewReturns &&
		(sc.RepeatFindings < base.RepeatFindings || sc.TotalReviewReturns < base.TotalReviewReturns)
	cmp.SelfCheckImproved = &improved
	cmp.Detail = fmt.Sprintf("baseline repeats=%d returns=%d vs self_check repeats=%d returns=%d",
		base.RepeatFindings, base.TotalReviewReturns, sc.RepeatFindings, sc.TotalReviewReturns)
	return cmp
}

func comparePilotCosts(baseAcc, scAcc *pilotArmAccumulator, base, sc PilotArmSummary) []PilotCurrencyComparison {
	keys := sortedUnionKeys(baseAcc.costs, scAcc.costs)
	out := make([]PilotCurrencyComparison, 0, len(keys))
	for _, cur := range keys {
		out = append(out, compareSinglePilotCurrency(cur, baseAcc, scAcc, base.AcceptedGoals, sc.AcceptedGoals))
	}
	return out
}

func sortedUnionKeys(a, b map[string]*pilotCostAccumulator) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		seen[k] = struct{}{}
	}
	for k := range b {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func evalArmCurrencyForComparison(acc *pilotArmAccumulator, c *pilotCostAccumulator, has bool, accepted int) (total, perAccepted *float64, complete bool) {
	if !has {
		return nil, nil, false
	}
	complete = acc.isCostComplete(c)
	if !c.known || c.overflow {
		return nil, nil, false
	}
	f, ok := ratToFiniteFloat64(c.exactSum)
	if !ok {
		return nil, nil, false
	}
	total = float64Ptr(f)
	if accepted > 0 && complete {
		per, okPer := ratToFiniteFloat64(new(big.Rat).Quo(c.exactSum, big.NewRat(int64(accepted), 1)))
		if !okPer {
			return total, nil, false
		}
		perAccepted = float64Ptr(per)
	}
	return total, perAccepted, complete
}

func compareSinglePilotCurrency(cur string, baseAcc, scAcc *pilotArmAccumulator, baseAccepted, scAccepted int) PilotCurrencyComparison {
	b, hasB := baseAcc.costs[cur]
	s, hasS := scAcc.costs[cur]
	bTotal, bPer, bComplete := evalArmCurrencyForComparison(baseAcc, b, hasB, baseAccepted)
	sTotal, sPer, sComplete := evalArmCurrencyForComparison(scAcc, s, hasS, scAccepted)
	item := PilotCurrencyComparison{
		Currency:             cur,
		BaselineTotal:        bTotal,
		SelfCheckTotal:       sTotal,
		BaselinePerAccepted:  bPer,
		SelfCheckPerAccepted: sPer,
	}
	if bComplete && sComplete && baseAccepted > 0 && scAccepted > 0 {
		lhs := new(big.Rat).Mul(s.exactSum, big.NewRat(int64(baseAccepted), 1))
		rhs := new(big.Rat).Mul(b.exactSum, big.NewRat(int64(scAccepted), 1))
		saved := lhs.Cmp(rhs) < 0
		item.MonetarySavingsConfirmed = &saved
	} else {
		item.CompletenessNote = "monetary cost comparison incomplete or unavailable across all attempts in one or both arms"
	}
	return item
}

func computePilotCriteria(report *PilotReport) PilotDecisionCriteria {
	criteria := PilotDecisionCriteria{
		ComparablePairsCount: len(report.Pairs),
	}
	allPairsKnown := len(report.Pairs) == PilotRequiredComparablePairs
	for _, p := range report.Pairs {
		if p.SelfCheckImproved == nil {
			allPairsKnown = false
		} else if *p.SelfCheckImproved {
			criteria.PairsWithFewerRepeatsOrRework++
		}
	}
	if allPairsKnown {
		met := criteria.PairsWithFewerRepeatsOrRework >= 2
		criteria.PairsImprovementMet = &met
	}
	criteria.TokensPerAcceptedReduced = evalPilotTokenReduction(report.Baseline, report.SelfCheck)
	criteria.OwnerManualNotIncreased = evalPilotOwnerManualNonRegression(report.Baseline, report.SelfCheck)
	criteria.TotalTimeWithin10Pct = evalPilotTotalTimeWithin10Pct(report.Baseline, report.SelfCheck)
	return criteria
}

func evalPilotTokenReduction(base, sc PilotArmSummary) *bool {
	if !base.AllStages.Complete || !sc.AllStages.Complete ||
		base.AllStages.Total == nil || sc.AllStages.Total == nil ||
		base.AcceptedGoals <= 0 || sc.AcceptedGoals <= 0 {
		return nil
	}
	lhs := new(big.Int).Mul(big.NewInt(*sc.AllStages.Total), big.NewInt(int64(base.AcceptedGoals)))
	rhs := new(big.Int).Mul(big.NewInt(*base.AllStages.Total), big.NewInt(int64(sc.AcceptedGoals)))
	reduced := lhs.Cmp(rhs) < 0
	return &reduced
}

func evalPilotOwnerManualNonRegression(base, sc PilotArmSummary) *bool {
	if base.OwnerManualMS == nil || sc.OwnerManualMS == nil ||
		base.AcceptedGoals <= 0 || sc.AcceptedGoals <= 0 {
		return nil
	}
	rawOK := *sc.OwnerManualMS <= *base.OwnerManualMS
	lhs := new(big.Int).Mul(big.NewInt(*sc.OwnerManualMS), big.NewInt(int64(base.AcceptedGoals)))
	rhs := new(big.Int).Mul(big.NewInt(*base.OwnerManualMS), big.NewInt(int64(sc.AcceptedGoals)))
	notIncreased := rawOK && lhs.Cmp(rhs) <= 0
	return &notIncreased
}

func evalPilotTotalTimeWithin10Pct(base, sc PilotArmSummary) *bool {
	if base.TotalAcceptanceMS == nil || sc.TotalAcceptanceMS == nil ||
		base.AcceptedGoals <= 0 || sc.AcceptedGoals <= 0 {
		return nil
	}
	lhs := new(big.Int).Mul(big.NewInt(10), big.NewInt(*sc.TotalAcceptanceMS))
	lhs.Mul(lhs, big.NewInt(int64(base.AcceptedGoals)))
	rhs := new(big.Int).Mul(big.NewInt(11), big.NewInt(*base.TotalAcceptanceMS))
	rhs.Mul(rhs, big.NewInt(int64(sc.AcceptedGoals)))
	within := lhs.Cmp(rhs) <= 0
	return &within
}

func pilotAccountingComplete(report *PilotReport, criteria PilotDecisionCriteria) bool {
	return len(report.CompletenessGaps) == 0 &&
		report.Baseline.AllStages.Complete && report.SelfCheck.AllStages.Complete &&
		report.Baseline.OwnerManualMS != nil && report.SelfCheck.OwnerManualMS != nil &&
		report.Baseline.TotalAcceptanceMS != nil && report.SelfCheck.TotalAcceptanceMS != nil &&
		criteria.PairsImprovementMet != nil
}

func pilotContinueCriteriaMet(criteria PilotDecisionCriteria) bool {
	return criteria.TokensPerAcceptedReduced != nil && *criteria.TokensPerAcceptedReduced &&
		criteria.PairsImprovementMet != nil && *criteria.PairsImprovementMet &&
		criteria.OwnerManualNotIncreased != nil && *criteria.OwnerManualNotIncreased &&
		criteria.TotalTimeWithin10Pct != nil && *criteria.TotalTimeWithin10Pct
}

func finalizePilotDecision(report *PilotReport) {
	report.StopTriggered = len(report.StopSignals) > 0
	criteria := computePilotCriteria(report)

	switch {
	case report.StopTriggered:
		report.Decision = PilotDecisionStop
		report.EconomyClaimAllowed = false
		criteria.Summary = "stop signal triggered; pilot halted regardless of token metrics"
	case len(report.ProtocolViolations) > 0:
		report.Decision = PilotDecisionProtocolViolation
		report.EconomyClaimAllowed = false
		criteria.Summary = "protocol invariant violated; cannot declare pilot benefit"
	case !pilotAccountingComplete(report, criteria):
		report.Decision = PilotDecisionIncompleteData
		report.EconomyClaimAllowed = false
		criteria.Summary = "incomplete data or unreconciled counters; fix accounting before claiming savings"
	case report.SelfCheck.AcceptedGoals == 0 || report.Baseline.AcceptedGoals == 0:
		report.Decision = PilotDecisionNoBenefit
		report.EconomyClaimAllowed = false
		criteria.Summary = "complete accounting, but zero accepted goals in at least one arm; cannot claim token utility improvement"
	case pilotContinueCriteriaMet(criteria):
		report.Decision = PilotDecisionContinuePilot
		report.EconomyClaimAllowed = true
		criteria.Summary = "all 3-pair criteria met; warrants continuing pilot (not changing global project rules)"
	default:
		report.Decision = PilotDecisionNoBenefit
		report.EconomyClaimAllowed = false
		criteria.Summary = "complete data with no stop signals, but continue-pilot criteria not met"
	}

	report.Criteria = criteria
}
