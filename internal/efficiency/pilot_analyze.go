package efficiency

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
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
		byRole:         make(map[string]string),
		goalByRole:     make(map[string]string),
		byReviewer:     make(map[string]string),
		goalByReviewer: make(map[string]string),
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
	byRole         map[string]string
	goalByRole     map[string]string
	byReviewer     map[string]string
	goalByReviewer map[string]string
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
	stageCosts         map[string]map[string]*pilotCostAccumulator
	stageAttempts      map[string]int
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
		stageCosts: map[string]map[string]*pilotCostAccumulator{
			PilotAttemptACPRequest:     make(map[string]*pilotCostAccumulator),
			PilotAttemptReviewRound:    make(map[string]*pilotCostAccumulator),
			PilotAttemptManualFollowup: make(map[string]*pilotCostAccumulator),
		},
		stageAttempts: make(map[string]int, 3),
	}
}

func addAttemptCostsToMap(target map[string]*pilotCostAccumulator, att PilotAttempt, artifactCostMismatch map[string]bool) {
	for _, rec := range att.Usage.CostByCurrency {
		cur := strings.ToUpper(strings.TrimSpace(rec.Currency))
		acc, ok := target[cur]
		if !ok {
			acc = &pilotCostAccumulator{currency: cur, exactSum: new(big.Rat), known: true}
			target[cur] = acc
		}
		acc.attemptsCovered++
		addCheckedCount(&acc.reportedTurns, &acc.overflow, int64(rec.ReportedTurns))
		addCheckedCount(&acc.missingTurns, &acc.overflow, int64(rec.MissingTurns))
		addCheckedCount(&acc.totalTurns, &acc.overflow, int64(rec.TotalTurns))
		if rec.Overflow || acc.overflow {
			acc.overflow = true
			acc.known = false
		}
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
		if acc, ok := target[cur]; ok {
			acc.mismatchFound = true
		} else {
			target[cur] = &pilotCostAccumulator{currency: cur, exactSum: new(big.Rat), known: false, mismatchFound: true}
		}
	}
}

func (a *pilotArmAccumulator) addAttemptCosts(att PilotAttempt, artifactCostMismatch map[string]bool) {
	a.stageAttempts[att.Kind]++
	addAttemptCostsToMap(a.costs, att, artifactCostMismatch)
	if sc, ok := a.stageCosts[att.Kind]; ok {
		addAttemptCostsToMap(sc, att, artifactCostMismatch)
	}
}

func (a *pilotArmAccumulator) isCostCompleteForAttempts(c *pilotCostAccumulator, expectedAttempts int) bool {
	if a.registryIncomplete {
		return false
	}
	if !c.known || c.overflow || c.mismatchFound ||
		c.missingTurns != 0 || c.totalTurns <= 0 || c.reportedTurns != c.totalTurns ||
		expectedAttempts <= 0 || c.attemptsCovered != expectedAttempts {
		return false
	}
	_, ok := ratToFiniteFloat64(c.exactSum)
	return ok
}

func (a *pilotArmAccumulator) isCostComplete(c *pilotCostAccumulator) bool {
	return a.isCostCompleteForAttempts(c, a.totalAttempts)
}

func (a *pilotArmAccumulator) finalize() PilotArmSummary {
	byStage := make(map[string]PilotTokenTotals, len(a.byStage))
	for k, v := range a.byStage {
		byStage[k] = v.result()
	}
	costByStage := make(map[string][]PilotCostTotals, len(a.stageCosts))
	for stage, cmap := range a.stageCosts {
		costByStage[stage] = a.finalizeCostMap(cmap, a.stageAttempts[stage])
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
		CostByCurrency:             a.finalizeCostMap(a.costs, a.totalAttempts),
		CostByStage:                costByStage,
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

func (a *pilotArmAccumulator) finalizeCostMap(costs map[string]*pilotCostAccumulator, expectedAttempts int) []PilotCostTotals {
	keys := make([]string, 0, len(costs))
	for k := range costs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]PilotCostTotals, 0, len(keys))
	for _, k := range keys {
		c := costs[k]
		item := PilotCostTotals{
			Currency:      c.currency,
			ReportedTurns: c.reportedTurns,
			MissingTurns:  c.missingTurns,
			TotalTurns:    c.totalTurns,
			Overflow:      c.overflow,
			Complete:      a.isCostCompleteForAttempts(c, expectedAttempts),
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

type pilotFlowContext struct {
	orderedRequestIDs          []string
	reviewCountsByReq          map[string]int
	reviewTelemetryByReq       map[string]*PilotFlowReviewTelemetry
	knownRevDurByReq           map[string]int64
	humanWaitByReq             map[string]int64
	flowCostMismatchByAttempt  map[string]map[string]bool
	hasExternalCompletion      bool
	hasHumanExternalAssistance bool
	hasOwnerHelpEvidence       bool
}

func isPilotAttemptClaimingFinished(status string) bool {
	return status == PilotAttemptStatusCompleted || status == PilotAttemptStatusPassed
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
	linkedACPWallClockMS := make(map[string]int64)
	statsReviewClean := make(map[string]bool)
	statsReviewReqByAttempt := make(map[string]string)
	statsReviewProfileByAttempt := make(map[string]string)
	statsReviewStateByAttempt := make(map[string]string)
	flowCtx := &pilotFlowContext{
		reviewCountsByReq:         make(map[string]int),
		reviewTelemetryByReq:      make(map[string]*PilotFlowReviewTelemetry),
		knownRevDurByReq:          make(map[string]int64),
		humanWaitByReq:            make(map[string]int64),
		flowCostMismatchByAttempt: make(map[string]map[string]bool),
	}
	registryOK := reconcileGoalAttemptRegistry(goal, inv, loaded, linkedReviewDurations, linkedACPWallClockMS, statsReviewClean, statsReviewReqByAttempt, statsReviewProfileByAttempt, statsReviewStateByAttempt, flowCtx, armAcc, report)
	goalComplete := registryOK
	reviewProfiles := inferReviewProfilesByPhase(goal, inv, loaded.Artifacts, statsReviewReqByAttempt, statsReviewProfileByAttempt, statsReviewStateByAttempt)
	goalAccepted := isPilotOutcomeAccepted(goal.Outcome)

	var maxAttemptDurMS int64
	reviewArtifactsOK := true
	for _, att := range goal.Attempts {
		armAcc.totalAttempts++
		if att.DurationMS != nil && *att.DurationMS > maxAttemptDurMS {
			maxAttemptDurMS = *att.DurationMS
		}
		if !addAttemptComparableTurns(goal.GoalID, att, &goalTurns, &goalTurnsKnown, &goalTurnsOverflow, armAcc, report) {
			goalComplete = false
		}
		attComplete, costMismatch := checkAttemptUsageAndArtifact(goal.GoalID, goalAccepted, att, inv, loaded.Artifacts, linkedReviewDurations, linkedACPWallClockMS, reviewProfiles, flowCtx, models, armAcc, report)
		if !attComplete {
			goalComplete = false
			if att.Kind == PilotAttemptReviewRound {
				reviewArtifactsOK = false
			}
		}
		for cur := range flowCtx.flowCostMismatchByAttempt[att.AttemptID] {
			costMismatch[cur] = true
		}
		goalTok.addUsage(att.Usage, attComplete)
		armAcc.byStage[att.Kind].addUsage(att.Usage, attComplete)
		armAcc.allStages.addUsage(att.Usage, attComplete)
		armAcc.addAttemptCosts(att, costMismatch)
	}

	reviewHistoryOK := reconcileGoalReviewHistoryAndArtifacts(goal, inv, loaded.Artifacts, statsReviewReqByAttempt, statsReviewStateByAttempt, flowCtx, armAcc, report)
	if !reviewHistoryOK {
		goalComplete = false
	}

	minAcceptDurMS, durOK := computeGoalMinAcceptanceDurationMS(goal, linkedReviewDurations, linkedACPWallClockMS, statsReviewReqByAttempt, flowCtx, maxAttemptDurMS, report)
	if !durOK {
		goalComplete = false
	}

	repeats, sameRule, newDefect := countGoalReturns(goal, report)
	armAcc.repeatFindings += repeats
	armAcc.sameRuleFindings += sameRule
	armAcc.newDefectFindings += newDefect
	armAcc.totalReturns += len(goal.ReviewReturns)

	if !recordGoalTimesAndOutcome(goal, minAcceptDurMS, armAcc, report) {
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
		VerifiedFirstPass:         isGoalVerifiedFirstPass(goal, loaded.Artifacts, statsReviewClean, registryOK && reviewHistoryOK && reviewArtifactsOK),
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

func inferReviewProfilesByPhase(
	goal PilotGoal,
	inv PilotInvariants,
	artifacts map[string]PilotArtifactRef,
	statsReviewReqByAttempt map[string]string,
	statsReviewProfileByAttempt map[string]string,
	statsReviewStateByAttempt map[string]string,
) map[string]string {
	out := make(map[string]string)
	soleACPReqID := findSoleGoalACPRequestID(goal)
	hasCompletedByGroup := make(map[string]bool)
	unresolvedByGroup := make(map[string]bool)
	for _, att := range goal.Attempts {
		if att.Kind != PilotAttemptReviewRound {
			continue
		}
		grp := resolveReviewAttemptRequestKey(att, statsReviewReqByAttempt, soleACPReqID)
		if prof := statsReviewProfileByAttempt[att.AttemptID]; prof != "" {
			out[att.AttemptID] = prof
		} else if hasCompletedByGroup[grp] {
			out[att.AttemptID] = effectiveReviewConfirmProfile(inv)
		} else if !unresolvedByGroup[grp] {
			out[att.AttemptID] = inv.ReviewProfile
		}
		updateReviewGroupPhase(att, grp, artifacts, statsReviewStateByAttempt, hasCompletedByGroup, unresolvedByGroup)
	}
	return out
}

func updateReviewGroupPhase(
	att PilotAttempt,
	grp string,
	artifacts map[string]PilotArtifactRef,
	statsReviewStateByAttempt map[string]string,
	hasCompletedByGroup map[string]bool,
	unresolvedByGroup map[string]bool,
) {
	if st := statsReviewStateByAttempt[att.AttemptID]; st != "" {
		if st == "passed" || st == "failed" {
			hasCompletedByGroup[grp] = true
		}
		return
	}
	if att.Status == PilotAttemptStatusPassed || att.Status == PilotAttemptStatusFailed {
		hasCompletedByGroup[grp] = true
		return
	}
	if att.Status == PilotAttemptStatusBlocked || att.Status == PilotAttemptStatusCancelled {
		if ref, ok := artifacts[att.AttemptID]; ok && ref.RevmuxReport != nil &&
			ref.RevmuxReport.GatePassed != nil && !*ref.RevmuxReport.GatePassed && revmuxSourcesClean(ref.RevmuxReport) {
			unresolvedByGroup[grp] = true
		}
	}
}

func computeGoalMinAcceptanceDurationMS(
	goal PilotGoal,
	linkedReviewDurations map[string]int64,
	linkedACPWallClockMS map[string]int64,
	statsReviewReqByAttempt map[string]string,
	flowCtx *pilotFlowContext,
	maxAttemptDurMS int64,
	report *PilotReport,
) (int64, bool) {
	minDur := maxAttemptDurMS
	for _, dur := range linkedReviewDurations {
		if dur > minDur {
			minDur = dur
		}
	}
	for _, dur := range linkedACPWallClockMS {
		if dur > minDur {
			minDur = dur
		}
	}
	soleACPReqID := findSoleGoalACPRequestID(goal)
	revSumsByReq := make(map[string]int64)
	schedRevSumsByReq := make(map[string]int64)
	acpDurByReq := make(map[string]int64)
	for reqID, dur := range linkedACPWallClockMS {
		acpDurByReq[reqID] = dur
	}
	ok := true
	for _, att := range goal.Attempts {
		if att.Kind == PilotAttemptACPRequest && att.DurationMS != nil {
			if *att.DurationMS > acpDurByReq[att.RequestID] {
				acpDurByReq[att.RequestID] = *att.DurationMS
			}
			continue
		}
		if att.Kind != PilotAttemptReviewRound {
			continue
		}
		dur, hasDur := resolvedAttemptDuration(att, linkedReviewDurations)
		if !hasDur {
			continue
		}
		reqKey := resolveReviewAttemptRequestKey(att, statsReviewReqByAttempt, soleACPReqID)
		next, ov := addInt64Checked(revSumsByReq[reqKey], dur)
		if ov {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: sequential review duration sum overflow for request %s", goal.GoalID, reqKey))
			continue
		}
		revSumsByReq[reqKey] = next
		if next > minDur {
			minDur = next
		}
		if isArtelScheduledReviewAttempt(att, reqKey, statsReviewReqByAttempt, flowCtx) {
			reqID := strings.TrimPrefix(reqKey, "req:")
			schedRevSumsByReq[reqID] = next
		}
	}
	perReqBound := computePerRequestNonOverlapBounds(goal.GoalID, acpDurByReq, linkedACPWallClockMS, revSumsByReq, schedRevSumsByReq, flowCtx, &minDur, &ok, report)
	if flowCtx != nil && len(flowCtx.orderedRequestIDs) > 0 {
		var flowSeqSum int64
		for _, reqID := range flowCtx.orderedRequestIDs {
			next, ov := addInt64Checked(flowSeqSum, perReqBound[reqID])
			if ov {
				ok = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s: sequential flow duration sum overflow", goal.GoalID))
				break
			}
			flowSeqSum = next
		}
		if flowSeqSum > minDur {
			minDur = flowSeqSum
		}
	}
	return minDur, ok
}

func isArtelScheduledReviewAttempt(att PilotAttempt, reqKey string, statsReviewReqByAttempt map[string]string, flowCtx *pilotFlowContext) bool {
	if statsReviewReqByAttempt[att.AttemptID] != "" {
		return true
	}
	if flowCtx != nil && strings.HasPrefix(reqKey, "req:") {
		reqID := strings.TrimPrefix(reqKey, "req:")
		if flowCtx.reviewCountsByReq[reqID] > 0 {
			return true
		}
	}
	return false
}

func computePerRequestNonOverlapBounds(
	goalID string,
	acpDurByReq map[string]int64,
	linkedACPWallClockMS map[string]int64,
	revSumsByReq map[string]int64,
	schedRevSumsByReq map[string]int64,
	flowCtx *pilotFlowContext,
	minDur *int64,
	ok *bool,
	report *PilotReport,
) map[string]int64 {
	reqSet := make(map[string]struct{})
	for id := range acpDurByReq {
		reqSet[id] = struct{}{}
	}
	for id := range schedRevSumsByReq {
		reqSet[id] = struct{}{}
	}
	if flowCtx != nil {
		for _, id := range flowCtx.orderedRequestIDs {
			reqSet[id] = struct{}{}
		}
		for id := range flowCtx.knownRevDurByReq {
			reqSet[id] = struct{}{}
		}
		for id := range flowCtx.humanWaitByReq {
			reqSet[id] = struct{}{}
		}
	}
	reqIDs := make([]string, 0, len(reqSet))
	for id := range reqSet {
		reqIDs = append(reqIDs, id)
	}
	sort.Strings(reqIDs)

	bounds := make(map[string]int64, len(reqIDs))
	for _, reqID := range reqIDs {
		schedRev := schedRevSumsByReq[reqID]
		if flowCtx != nil && flowCtx.knownRevDurByReq[reqID] > schedRev {
			schedRev = flowCtx.knownRevDurByReq[reqID]
		}
		bound := max(acpDurByReq[reqID], revSumsByReq["req:"+reqID], schedRev)
		acpWall := linkedACPWallClockMS[reqID]
		if acpWall > 0 && schedRev > 0 {
			nonOverlap, ov := addInt64Checked(acpWall, schedRev)
			if ov {
				*ok = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s request %q: non-overlapping ACP+review duration sum overflow", goalID, reqID))
			} else if nonOverlap > bound {
				bound = nonOverlap
			}
		}
		if flowCtx != nil && flowCtx.humanWaitByReq[reqID] > bound {
			bound = flowCtx.humanWaitByReq[reqID]
		}
		bounds[reqID] = bound
		if bound > *minDur {
			*minDur = bound
		}
	}
	return bounds
}

func resolvedAttemptDuration(att PilotAttempt, linkedReviewDurations map[string]int64) (int64, bool) {
	if att.DurationMS != nil {
		return *att.DurationMS, true
	}
	d, found := linkedReviewDurations[att.AttemptID]
	return d, found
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
			armAcc.registryIncomplete = true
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
	linkedACPWallClockMS map[string]int64,
	statsReviewClean map[string]bool,
	statsReviewReqByAttempt map[string]string,
	statsReviewProfileByAttempt map[string]string,
	statsReviewStateByAttempt map[string]string,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	complete := true
	presentReqIDs := make(map[string]struct{})
	presentACPByReqID := make(map[string]PilotAttempt)
	presentReviewRuns := make(map[string]PilotAttempt)
	recordedReviewRounds := 0
	for _, att := range goal.Attempts {
		if att.Kind == PilotAttemptACPRequest {
			presentReqIDs[att.RequestID] = struct{}{}
			presentACPByReqID[att.RequestID] = att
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
	// Run stats reviews first so statsReviewReqByAttempt bindings are available
	// when checking per-request review counts against flow_history_file.
	if !reconcileStatsReviewsRounds(goal, inv, loaded.Artifacts, presentReviewRuns, linkedReviewDurations, statsReviewClean, statsReviewReqByAttempt, statsReviewProfileByAttempt, statsReviewStateByAttempt, flowCtx, armAcc, report) {
		complete = false
	}
	if fh, ok := loaded.FlowHistory[goal.GoalID]; ok {
		if !reconcileFlowHistoryArtifact(goal, inv, fh, presentACPByReqID, recordedReviewRounds, linkedACPWallClockMS, statsReviewReqByAttempt, flowCtx, armAcc, report) {
			complete = false
		}
	}
	return complete
}

func reconcileFlowHistoryArtifact(
	goal PilotGoal,
	inv PilotInvariants,
	fh PilotFlowHistoryArtifact,
	presentACPByReqID map[string]PilotAttempt,
	recordedReviewRounds int,
	linkedACPWallClockMS map[string]int64,
	statsReviewReqByAttempt map[string]string,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	if fh.ProjectID != inv.Project {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file project_id %q != pilot invariant %q", goal.GoalID, fh.ProjectID, inv.Project))
	}
	if !reconcileFlowHistoryWindow(goal.GoalID, fh.Window, armAcc, report) {
		ok = false
	}
	if fh.Unit == nil {
		return ok
	}
	if fh.Unit.Item.ExternalAssisted {
		flowCtx.hasExternalCompletion = true
	}
	if !reconcileFlowUnitDeliveryBoundary(goal, fh.Unit, armAcc, report) {
		ok = false
	}
	if fh.Unit.Item.AttemptsCount == nil || *fh.Unit.Item.AttemptsCount != len(fh.Unit.Attempts) {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file unit.item.attempts_count missing or disagrees with attempts list (%d)",
				goal.GoalID, len(fh.Unit.Attempts)))
	}
	if len(fh.Unit.Attempts) == 0 && len(presentACPByReqID) > 0 {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file lists 0 attempts while manifest has %d acp_request(s)",
				goal.GoalID, len(presentACPByReqID)))
	}
	if !reconcileFlowHistoryAttempts(goal, inv.MaxReviewRounds, fh, presentACPByReqID, recordedReviewRounds, linkedACPWallClockMS, statsReviewReqByAttempt, flowCtx, armAcc, report) {
		ok = false
	}
	return ok
}

func reconcileFlowUnitDeliveryBoundary(goal PilotGoal, unit *PilotFlowUnitArtifact, armAcc *pilotArmAccumulator, report *PilotReport) bool {
	if unit == nil || !isPilotOutcomeAccepted(goal.Outcome) {
		return true
	}
	ok := true
	unitBound := strings.TrimSpace(unit.Item.Boundary)
	goalBound := strings.TrimSpace(goal.AcceptanceBound)
	if unitBound != "" && (goalBound == "local_acceptance" || goalBound == "target_branch") && unitBound != goalBound {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file unit.item.boundary %q != goal acceptance_boundary %q", goal.GoalID, unitBound, goalBound))
	}
	unitState := strings.TrimSpace(unit.Item.State)
	if unitState != "" && unitState != "delivered" {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: accepted goal has undelivered flow unit state %q (expected \"delivered\")", goal.GoalID, unitState))
	}
	return ok
}

func reconcileFlowHistoryWindow(goalID string, win *PilotFlowWindowArtifact, armAcc *pilotArmAccumulator, report *PilotReport) bool {
	if win == nil {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file missing required window section", goalID))
		return false
	}
	toStr := strings.TrimSpace(win.To)
	asOfStr := strings.TrimSpace(win.AsOf)
	if toStr == "" || asOfStr == "" {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file requires both window.as_of and window.to", goalID))
		return false
	}
	toT, errTo := time.Parse(time.RFC3339Nano, toStr)
	asOfT, errAsOf := time.Parse(time.RFC3339Nano, asOfStr)
	if errTo != nil || errAsOf != nil {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file has invalid window timestamps (to=%q as_of=%q)", goalID, toStr, asOfStr))
		return false
	}
	if toT.Before(asOfT) {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file uses historical cutoff window.to (%s) before window.as_of (%s)", goalID, toStr, asOfStr))
		return false
	}
	if fromStr := strings.TrimSpace(win.From); fromStr != "" {
		fromT, errFrom := time.Parse(time.RFC3339Nano, fromStr)
		if errFrom != nil {
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file has invalid window.from timestamp %q", goalID, fromStr))
			return false
		}
		if fromT.After(asOfT) || fromT.After(toT) {
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file window.from (%s) is later than observation end (as_of=%s to=%s)", goalID, fromStr, asOfStr, toStr))
			return false
		}
	}
	return true
}

func recordFlowAttemptReviewTelemetry(
	goalID, reqID string,
	tel *PilotFlowReviewTelemetry,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	if tel == nil {
		return true
	}
	flowCtx.reviewTelemetryByReq[reqID] = tel
	if tel.KnownDurationMS == nil {
		return true
	}
	if *tel.KnownDurationMS < 0 {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file request %q has negative review_telemetry.known_duration_ms", goalID, reqID))
		return false
	}
	if *tel.KnownDurationMS > flowCtx.knownRevDurByReq[reqID] {
		flowCtx.knownRevDurByReq[reqID] = *tel.KnownDurationMS
	}
	return true
}

func reconcileFlowAttemptWaits(
	goalID, reqID string,
	waits *PilotFlowWaits,
	linkedACPWallClockMS map[string]int64,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	if waits == nil {
		return true
	}
	ok := true
	if waits.ActiveACPMS != nil {
		if *waits.ActiveACPMS < 0 {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s request %q: negative flow waits.active_acp_ms (%d)", goalID, reqID, *waits.ActiveACPMS))
		} else if *waits.ActiveACPMS > linkedACPWallClockMS[reqID] {
			linkedACPWallClockMS[reqID] = *waits.ActiveACPMS
		}
	}
	if waits.ReviewRunWaitMS != nil {
		if *waits.ReviewRunWaitMS < 0 {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s request %q: negative flow waits.review_run_wait_ms (%d)", goalID, reqID, *waits.ReviewRunWaitMS))
		} else if *waits.ReviewRunWaitMS > flowCtx.knownRevDurByReq[reqID] {
			flowCtx.knownRevDurByReq[reqID] = *waits.ReviewRunWaitMS
		}
	}
	if waits.HumanResponderWaitMS != nil {
		if *waits.HumanResponderWaitMS < 0 {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s request %q: negative flow waits.human_responder_wait_ms (%d)", goalID, reqID, *waits.HumanResponderWaitMS))
		} else if *waits.HumanResponderWaitMS > 0 {
			flowCtx.hasOwnerHelpEvidence = true
			if *waits.HumanResponderWaitMS > flowCtx.humanWaitByReq[reqID] {
				flowCtx.humanWaitByReq[reqID] = *waits.HumanResponderWaitMS
			}
		}
	}
	return ok
}

func reconcileFlowAttemptStateAndUsage(
	goal PilotGoal,
	win *PilotFlowWindowArtifact,
	manAtt PilotAttempt,
	state, createdAt string,
	extComp *PilotExternalCompletion,
	waits *PilotFlowWaits,
	usage *UsageMetrics,
	linkedACPWallClockMS map[string]int64,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	if extComp != nil {
		flowCtx.hasExternalCompletion = true
		if strings.EqualFold(strings.TrimSpace(extComp.Claimed.AssistanceSource), "human") {
			flowCtx.hasHumanExternalAssistance = true
		}
	}
	if state == "closed_external" {
		flowCtx.hasExternalCompletion = true
	}
	if state != "" && (isPilotOutcomeAccepted(goal.Outcome) || isPilotAttemptClaimingFinished(manAtt.Status)) &&
		state != "done" && state != "closed_external" {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: flow_history_file attempt state %q is not closed (stale snapshot)",
				goal.GoalID, manAtt.AttemptID, state))
	}
	if createdStr := strings.TrimSpace(createdAt); createdStr != "" {
		if _, err := time.Parse(time.RFC3339Nano, createdStr); err != nil {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: flow_history_file has invalid attempt created_at %q", goal.GoalID, manAtt.AttemptID, createdStr))
		}
	}
	if !reconcileFlowAttemptWaits(goal.GoalID, manAtt.RequestID, waits, linkedACPWallClockMS, flowCtx, armAcc, report) {
		ok = false
	}
	if usage == nil {
		return ok
	}
	if !requireFlowAttemptCreatedAtForWindow(goal.GoalID, manAtt.AttemptID, win, createdAt, armAcc, report) {
		ok = false
	}
	fullLifetime := isFlowAttemptUsageFullLifetime(win, createdAt)
	if !reconcileFlowAttemptUsageCounters(goal.GoalID, manAtt, *usage, fullLifetime, armAcc, report) {
		ok = false
	}
	reconcileFlowAttemptUsageCosts(manAtt, usage.Cost, fullLifetime, flowCtx)
	return ok
}

func requireFlowAttemptCreatedAtForWindow(
	goalID, attemptID string,
	win *PilotFlowWindowArtifact,
	createdAt string,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	if win == nil || strings.TrimSpace(win.From) == "" || strings.TrimSpace(createdAt) != "" {
		return true
	}
	armAcc.registryIncomplete = true
	report.CompletenessGaps = append(report.CompletenessGaps,
		fmt.Sprintf("goal %s attempt %s: flow_history_file attempt with usage and nonblank window.from requires created_at", goalID, attemptID))
	return false
}

func isFlowAttemptUsageFullLifetime(win *PilotFlowWindowArtifact, createdAt string) bool {
	if win == nil || strings.TrimSpace(win.From) == "" {
		return true
	}
	if strings.TrimSpace(createdAt) == "" {
		return false
	}
	fromT, errF := time.Parse(time.RFC3339Nano, strings.TrimSpace(win.From))
	createdT, errC := time.Parse(time.RFC3339Nano, strings.TrimSpace(createdAt))
	return errF == nil && errC == nil && !createdT.Before(fromT)
}

func reconcileFlowAttemptUsageCounters(
	goalID string,
	manAtt PilotAttempt,
	art UsageMetrics,
	fullLifetime bool,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	prefix := fmt.Sprintf("goal %s attempt %s", goalID, manAtt.AttemptID)
	if (fullLifetime && manAtt.Usage.TotalTurns != art.ACPTurns) || (!fullLifetime && art.ACPTurns > 0 && manAtt.Usage.TotalTurns < art.ACPTurns) {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest total_turns (%d) inconsistent with flow_history_file acp_turns (%d)", prefix, manAtt.Usage.TotalTurns, art.ACPTurns))
	}
	checks := []struct {
		name      string
		manVal    *int64
		compareEq bool
		counter   UsageCounter
	}{
		{"input_tokens", nil, false, art.InputTokens},
		{"output", manAtt.Usage.Output, true, art.OutputTokens},
		{"cache_read", manAtt.Usage.CacheRead, true, art.CachedReadTokens},
		{"cache_write", manAtt.Usage.CacheWrite, true, art.CachedWriteTokens},
		{"total", manAtt.Usage.Total, true, art.TotalTokens},
	}
	for _, c := range checks {
		if !reconcileSingleFlowCounter(prefix, c.name, c.manVal, c.compareEq, c.counter, art.ACPTurns, fullLifetime, armAcc, report) {
			ok = false
		}
	}
	return ok
}

func reconcileSingleFlowCounter(
	prefix, name string,
	manVal *int64,
	compareEq bool,
	counter UsageCounter,
	acpTurns int,
	fullLifetime bool,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	if counter.Overflow || counter.MissingTurns > 0 || counter.CoverageUnknown {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: flow_history_file %s incomplete (overflow=%t missing_turns=%d unknown_cov=%t)",
				prefix, name, counter.Overflow, counter.MissingTurns, counter.CoverageUnknown))
		return false
	}
	if fullLifetime {
		if counter.ReportedTurns != acpTurns || counter.TotalTurns != acpTurns || (acpTurns > 0 && counter.Total == nil) {
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: flow_history_file %s missing total or turn coverage (%d/%d) != acp_turns (%d)",
					prefix, name, counter.ReportedTurns, counter.TotalTurns, acpTurns))
			return false
		}
		if acpTurns == 0 && compareEq && manVal != nil && *manVal > 0 {
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: manifest %s (%d) non-zero while flow_history_file has 0 acp_turns", prefix, name, *manVal))
			return false
		}
	}
	if !compareEq || counter.Total == nil {
		return true
	}
	if manVal == nil || *manVal < *counter.Total {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest %s below flow_history_file %s (%d)", prefix, name, name, *counter.Total))
		return false
	}
	if fullLifetime && *manVal != *counter.Total {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest %s (%d) != flow_history_file %s (%d)", prefix, name, *manVal, name, *counter.Total))
		return false
	}
	return true
}

func reconcileFlowAttemptUsageCosts(manAtt PilotAttempt, artCost UsageCostSummary, fullLifetime bool, flowCtx *pilotFlowContext) {
	if !fullLifetime && len(artCost.ByCurrency) == 0 && artCost.TotalTurns == 0 && artCost.MissingTurns == 0 {
		return
	}
	cm := flowCtx.flowCostMismatchByAttempt[manAtt.AttemptID]
	if cm == nil {
		cm = make(map[string]bool)
		flowCtx.flowCostMismatchByAttempt[manAtt.AttemptID] = cm
	}
	if fullLifetime {
		reconcileArtifactCosts(manAtt.Usage, artCost, cm)
		return
	}
	if artCost.MissingTurns > 0 {
		markAttemptCurrenciesMismatched(manAtt.Usage, artCost, cm)
		return
	}
	manMap := make(map[string]PilotCostRecord, len(manAtt.Usage.CostByCurrency))
	for _, c := range manAtt.Usage.CostByCurrency {
		manMap[strings.ToUpper(strings.TrimSpace(c.Currency))] = c
	}
	for _, ac := range artCost.ByCurrency {
		cur := strings.ToUpper(strings.TrimSpace(ac.Currency))
		if ac.Overflow || ac.Total == nil {
			cm[cur] = true
			continue
		}
		mc, exists := manMap[cur]
		if !exists || mc.Amount == nil {
			cm[cur] = true
			continue
		}
		rArt, okA := floatToExactDecimalRat(*ac.Total)
		rMan, okM := floatToExactDecimalRat(*mc.Amount)
		if !okA || !okM || rMan.Cmp(rArt) < 0 {
			cm[cur] = true
		}
	}
}

func reconcileFlowHistoryAttempts(
	goal PilotGoal,
	maxReviewRounds int,
	fh PilotFlowHistoryArtifact,
	presentACPByReqID map[string]PilotAttempt,
	recordedReviewRounds int,
	linkedACPWallClockMS map[string]int64,
	statsReviewReqByAttempt map[string]string,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	var exportedReviewRounds int64
	reviewRoundsKnown := true
	n := len(fh.Unit.Attempts)
	seenSeq := make(map[int]struct{}, n)
	seenReq := make(map[string]struct{}, n)
	orderedReqs := make([]string, n)
	seqContiguous := true

	for _, a := range fh.Unit.Attempts {
		if a.AttemptSeq < 1 || a.AttemptSeq > n {
			ok = false
			seqContiguous = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file attempt_seq %d out of contiguous range 1..%d", goal.GoalID, a.AttemptSeq, n))
		} else if _, dup := seenSeq[a.AttemptSeq]; dup {
			ok = false
			seqContiguous = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file duplicate attempt_seq %d", goal.GoalID, a.AttemptSeq))
		} else {
			orderedReqs[a.AttemptSeq-1] = a.RequestID
		}
		seenSeq[a.AttemptSeq] = struct{}{}
		if _, dup := seenReq[a.RequestID]; dup {
			ok = false
			seqContiguous = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file duplicate request_id %q", goal.GoalID, a.RequestID))
		}
		seenReq[a.RequestID] = struct{}{}
		if manAtt, present := presentACPByReqID[a.RequestID]; !present {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file request %q (attempt_seq=%d) missing from manifest attempts",
					goal.GoalID, a.RequestID, a.AttemptSeq))
		} else if !reconcileFlowAttemptStateAndUsage(goal, fh.Window, manAtt, a.State, a.CreatedAt, a.ExternalCompletion, a.Waits, a.Usage, linkedACPWallClockMS, flowCtx, armAcc, report) {
			ok = false
		}
		if !recordFlowAttemptReviewTelemetry(goal.GoalID, a.RequestID, a.ReviewTelemetry, flowCtx, armAcc, report) {
			ok = false
		}
		if !addFlowAttemptReviewRounds(goal.GoalID, a.RequestID, a.ReviewRounds, flowCtx, &exportedReviewRounds, &reviewRoundsKnown, armAcc, report) {
			ok = false
		}
	}
	if seqContiguous && n > 0 {
		flowCtx.orderedRequestIDs = orderedReqs
	}
	if n > 0 && !reconcileFlowMissingManifestRequests(goal.GoalID, presentACPByReqID, seenReq, armAcc, report) {
		ok = false
	}
	if !reconcileFlowReviewRoundTotals(goal, maxReviewRounds, seqContiguous, reviewRoundsKnown, exportedReviewRounds, recordedReviewRounds, flowCtx, statsReviewReqByAttempt, armAcc, report) {
		ok = false
	}
	return ok
}

func reconcileFlowReviewRoundTotals(
	goal PilotGoal,
	maxReviewRounds int,
	seqContiguous bool,
	reviewRoundsKnown bool,
	exportedReviewRounds int64,
	recordedReviewRounds int,
	flowCtx *pilotFlowContext,
	statsReviewReqByAttempt map[string]string,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	if reviewRoundsKnown && exportedReviewRounds > int64(maxReviewRounds) {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: flow_history_file review_rounds (%d) exceed max_review_rounds (%d)",
				goal.GoalID, exportedReviewRounds, maxReviewRounds))
	}
	if reviewRoundsKnown && int64(recordedReviewRounds) < exportedReviewRounds {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file records %d review_rounds across attempts, manifest has only %d",
				goal.GoalID, exportedReviewRounds, recordedReviewRounds))
	}
	if seqContiguous && reviewRoundsKnown && !reconcileFlowPerRequestReviewCounts(goal, flowCtx, statsReviewReqByAttempt, armAcc, report) {
		ok = false
	}
	return ok
}

func addFlowAttemptReviewRounds(
	goalID, reqID string,
	rounds *int,
	flowCtx *pilotFlowContext,
	exportedReviewRounds *int64,
	reviewRoundsKnown *bool,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	if rounds == nil || *rounds < 0 {
		*reviewRoundsKnown = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file request %q missing valid review_rounds count", goalID, reqID))
		return false
	}
	flowCtx.reviewCountsByReq[reqID] = *rounds
	if !*reviewRoundsKnown {
		return true
	}
	next, ov := addInt64Checked(*exportedReviewRounds, int64(*rounds))
	if ov {
		*reviewRoundsKnown = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: flow_history_file review_rounds sum overflow", goalID))
		return false
	}
	*exportedReviewRounds = next
	return true
}

func reconcileFlowMissingManifestRequests(
	goalID string,
	presentACPByReqID map[string]PilotAttempt,
	seenReq map[string]struct{},
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	missingInFlow := make([]string, 0)
	for reqID := range presentACPByReqID {
		if _, exported := seenReq[reqID]; !exported {
			missingInFlow = append(missingInFlow, reqID)
		}
	}
	if len(missingInFlow) == 0 {
		return true
	}
	sort.Strings(missingInFlow)
	armAcc.registryIncomplete = true
	for _, reqID := range missingInFlow {
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: manifest acp_request %q missing from flow_history_file attempts", goalID, reqID))
	}
	return false
}

func reconcileFlowPerRequestReviewCounts(
	goal PilotGoal,
	flowCtx *pilotFlowContext,
	statsReviewReqByAttempt map[string]string,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	if len(flowCtx.orderedRequestIDs) == 0 {
		return true
	}
	ok := true
	soleACPReqID := findSoleGoalACPRequestID(goal)
	manifestCountByReq := make(map[string]int, len(flowCtx.orderedRequestIDs))
	manifestTokensByReq := make(map[string]int64, len(flowCtx.orderedRequestIDs))
	manifestTokensValidByReq := make(map[string]bool, len(flowCtx.orderedRequestIDs))
	for _, reqID := range flowCtx.orderedRequestIDs {
		manifestTokensValidByReq[reqID] = true
	}
	for _, att := range goal.Attempts {
		if att.Kind != PilotAttemptReviewRound {
			continue
		}
		key := resolveReviewAttemptRequestKey(att, statsReviewReqByAttempt, soleACPReqID)
		if !strings.HasPrefix(key, "req:") {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: ambiguous review_round request binding with multi-attempt flow_history_file (set request_id or link stats reviews)",
					goal.GoalID, att.AttemptID))
			continue
		}
		reqID := strings.TrimPrefix(key, "req:")
		manifestCountByReq[reqID]++
		if _, known := flowCtx.reviewCountsByReq[reqID]; !known {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: review_round request_id %q absent from flow_history_file", goal.GoalID, att.AttemptID, reqID))
			continue
		}
		if att.Usage.Total == nil {
			manifestTokensValidByReq[reqID] = false
		} else if manifestTokensValidByReq[reqID] {
			next, ov := addInt64Checked(manifestTokensByReq[reqID], *att.Usage.Total)
			if ov {
				manifestTokensValidByReq[reqID] = false
			} else {
				manifestTokensByReq[reqID] = next
			}
		}
	}
	for _, reqID := range flowCtx.orderedRequestIDs {
		want := flowCtx.reviewCountsByReq[reqID]
		got := manifestCountByReq[reqID]
		if got != want {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s request %q: manifest has %d review_round attempt(s) vs flow_history_file review_rounds=%d",
					goal.GoalID, reqID, got, want))
		}
		if !reconcileFlowRequestReviewTokens(goal.GoalID, reqID, want, manifestTokensByReq[reqID], manifestTokensValidByReq[reqID], flowCtx.reviewTelemetryByReq[reqID], armAcc, report) {
			ok = false
		}
	}
	return ok
}

func validateFlowReviewTelemetryCounts(
	goalID, reqID string,
	wantRounds int,
	tel *PilotFlowReviewTelemetry,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	if tel.TotalRounds != nil && (*tel.TotalRounds < 0 || *tel.TotalRounds != wantRounds) {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s request %q: flow_history_file review_telemetry.total_rounds (%d) contradicts review_rounds (%d)",
				goalID, reqID, *tel.TotalRounds, wantRounds))
	}
	if tel.CompleteRounds != nil && (*tel.CompleteRounds < 0 || *tel.CompleteRounds > wantRounds) {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s request %q: flow_history_file review_telemetry.complete_rounds (%d) out of range for review_rounds (%d)",
				goalID, reqID, *tel.CompleteRounds, wantRounds))
	}
	return ok
}

func reconcileFlowRequestReviewTokens(
	goalID, reqID string,
	wantRounds int,
	manTokens int64,
	manTokensValid bool,
	tel *PilotFlowReviewTelemetry,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	if tel == nil {
		return true
	}
	ok := validateFlowReviewTelemetryCounts(goalID, reqID, wantRounds, tel, armAcc, report)
	if tel.KnownTokens == nil {
		return ok
	}
	if *tel.KnownTokens < 0 {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s request %q: flow_history_file has negative review_telemetry.known_tokens (%d)", goalID, reqID, *tel.KnownTokens))
		return false
	}
	completeCov := tel.CompleteRounds != nil && *tel.CompleteRounds == wantRounds &&
		(tel.TotalRounds == nil || *tel.TotalRounds == wantRounds)
	if completeCov {
		if !manTokensValid || manTokens != *tel.KnownTokens {
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s request %q: manifest review tokens (%d) != flow_history_file review_telemetry.known_tokens (%d)",
					goalID, reqID, manTokens, *tel.KnownTokens))
			return false
		}
		return ok
	}
	if !manTokensValid || manTokens < *tel.KnownTokens {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s request %q: manifest review tokens (%d) below flow_history_file review_telemetry.known_tokens lower bound (%d)",
				goalID, reqID, manTokens, *tel.KnownTokens))
		return false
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
	statsReviewReqByAttempt map[string]string,
	statsReviewProfileByAttempt map[string]string,
	statsReviewStateByAttempt map[string]string,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	complete := true
	returnsByAttempt := make(map[string]int)
	for _, ret := range goal.ReviewReturns {
		returnsByAttempt[ret.AttemptID]++
	}
	acpCount := 0
	hasAnyStatsReviews := false
	totalStatsRounds := 0
	for _, att := range goal.Attempts {
		if att.Kind == PilotAttemptACPRequest {
			acpCount++
		}
		ref, ok := artifacts[att.AttemptID]
		if !ok || ref.ReviewStats == nil {
			continue
		}
		hasAnyStatsReviews = true
		rs := ref.ReviewStats
		exported := len(rs.Rounds)
		if rs.Revmux.TotalRounds != nil && *rs.Revmux.TotalRounds > exported {
			exported = *rs.Revmux.TotalRounds
		}
		totalStatsRounds += exported
		if !reconcileSingleStatsReviewsArtifact(goal, att, inv, rs, presentReviewRuns, returnsByAttempt, linkedReviewDurations, statsReviewClean, statsReviewReqByAttempt, statsReviewProfileByAttempt, statsReviewStateByAttempt, flowCtx, armAcc, report) {
			complete = false
		}
	}
	if totalStatsRounds > inv.MaxReviewRounds {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: stats reviews exported rounds (%d) exceed max_review_rounds (%d)",
				goal.GoalID, totalStatsRounds, inv.MaxReviewRounds))
	}
	if hasAnyStatsReviews && acpCount > 1 {
		for _, att := range goal.Attempts {
			if att.Kind != PilotAttemptReviewRound {
				continue
			}
			if att.RequestID == "" && statsReviewReqByAttempt[att.AttemptID] == "" {
				complete = false
				armAcc.registryIncomplete = true
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s attempt %s: review_round on multi-request goal with stats reviews export has neither request_id nor export binding",
						goal.GoalID, att.AttemptID))
			}
		}
	}
	return complete
}

func validateStatsReviewsHeader(
	prefix string,
	goalAccepted bool,
	acpAtt PilotAttempt,
	rs *PilotRequestReviewStatsArtifact,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) (canContinue bool, ok bool) {
	ok = true
	if rs.RequestState == "closed_external" && flowCtx != nil {
		flowCtx.hasExternalCompletion = true
	}
	if rs.RequestState != "" && (isPilotAttemptClaimingFinished(acpAtt.Status) || goalAccepted) &&
		rs.RequestState != "done" && rs.RequestState != "closed_external" {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews request_state %q is not closed (stale snapshot)", prefix, rs.RequestState))
	}
	if !rs.HasRounds || rs.Revmux.TotalRounds == nil || rs.Revmux.ActiveRounds == nil {
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: stats reviews artifact missing rounds or revmux total_rounds/active_rounds", prefix))
		return false, false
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
	return true, ok
}

func reconcileStatsReviewsReverseBindings(
	goal PilotGoal,
	requestID string,
	seenRunKey map[string]struct{},
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	soleACPReqID := findSoleGoalACPRequestID(goal)
	for _, att := range goal.Attempts {
		if att.Kind != PilotAttemptReviewRound {
			continue
		}
		boundToThisReq := att.RequestID == requestID || (att.RequestID == "" && soleACPReqID == requestID)
		if !boundToThisReq {
			continue
		}
		key := att.ReviewTask + "\x00" + att.ReviewRun
		if _, exported := seenRunKey[key]; !exported {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: review_round (%s/%s) bound to request %q missing from stats reviews export (stale snapshot)",
					goal.GoalID, att.AttemptID, att.ReviewTask, att.ReviewRun, requestID))
		}
	}
	return ok
}

func reconcileSingleStatsReviewsArtifact(
	goal PilotGoal,
	acpAtt PilotAttempt,
	inv PilotInvariants,
	rs *PilotRequestReviewStatsArtifact,
	presentReviewRuns map[string]PilotAttempt,
	returnsByAttempt map[string]int,
	linkedReviewDurations map[string]int64,
	statsReviewClean map[string]bool,
	statsReviewReqByAttempt map[string]string,
	statsReviewProfileByAttempt map[string]string,
	statsReviewStateByAttempt map[string]string,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	prefix := fmt.Sprintf("goal %s attempt %s", goal.GoalID, acpAtt.AttemptID)
	canContinue, ok := validateStatsReviewsHeader(prefix, isPilotOutcomeAccepted(goal.Outcome), acpAtt, rs, flowCtx, armAcc, report)
	if !canContinue {
		return false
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
		if r.Profile == "" || r.Profile != expectedProfile {
			report.ProtocolViolations = append(report.ProtocolViolations,
				fmt.Sprintf("%s: stats reviews round %d (%s/%s) profile %q != expected policy profile %q",
					prefix, r.Round, r.RevmuxTask, r.RevmuxRun, r.Profile, expectedProfile))
		}

		manAtt, present := presentReviewRuns[key]
		if !present {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: stats reviews round %d (%s/%s) missing from manifest review_round attempts",
					goal.GoalID, r.Round, r.RevmuxTask, r.RevmuxRun))
			continue
		}
		statsReviewReqByAttempt[manAtt.AttemptID] = rs.RequestID
		statsReviewProfileByAttempt[manAtt.AttemptID] = r.Profile
		statsReviewStateByAttempt[manAtt.AttemptID] = r.State
		if manAtt.RequestID != "" && manAtt.RequestID != rs.RequestID {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: manifest request_id %q != stats reviews request_id %q",
					goal.GoalID, manAtt.AttemptID, manAtt.RequestID, rs.RequestID))
		}
		roundOK, cleanPass := reconcileSingleStatsReviewRound(goal.GoalID, manAtt, r, returnsByAttempt[manAtt.AttemptID], linkedReviewDurations, report)
		if !roundOK {
			ok = false
			if manAtt.Status == PilotAttemptStatusPassed {
				armAcc.registryIncomplete = true
			}
		}
		statsReviewClean[manAtt.AttemptID] = roundOK && cleanPass && r.Round == 1
	}

	if !reconcileStatsReviewsReverseBindings(goal, rs.RequestID, seenRunKey, armAcc, report) {
		ok = false
	}
	return ok
}

func effectiveReviewConfirmProfile(inv PilotInvariants) string {
	if strings.TrimSpace(inv.ReviewConfirmProfile) != "" {
		return strings.TrimSpace(inv.ReviewConfirmProfile)
	}
	return "hybrid-final"
}

func reconcileSingleStatsReviewRound(
	goalID string,
	manAtt PilotAttempt,
	r PilotRequestReviewRoundArtifact,
	manReturnCount int,
	linkedReviewDurations map[string]int64,
	report *PilotReport,
) (roundOK bool, cleanPass bool) {
	ok := true
	prefix := fmt.Sprintf("goal %s attempt %s", goalID, manAtt.AttemptID)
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

func findSoleGoalACPRequestID(goal PilotGoal) string {
	reqID := ""
	for _, att := range goal.Attempts {
		if att.Kind != PilotAttemptACPRequest {
			continue
		}
		if reqID != "" {
			return ""
		}
		reqID = att.RequestID
	}
	return reqID
}

func stripReviewCycleSuffix(task string) string {
	idx := strings.LastIndex(task, "-c")
	if idx <= 0 || idx+2 >= len(task) {
		return task
	}
	for i := idx + 2; i < len(task); i++ {
		if task[i] < '0' || task[i] > '9' {
			return task
		}
	}
	return task[:idx]
}

func resolveReviewAttemptRequestKey(att PilotAttempt, statsReviewReqByAttempt map[string]string, soleACPReqID string) string {
	if reqID, ok := statsReviewReqByAttempt[att.AttemptID]; ok && reqID != "" {
		return "req:" + reqID
	}
	if att.RequestID != "" {
		return "req:" + att.RequestID
	}
	if soleACPReqID != "" {
		return "req:" + soleACPReqID
	}
	return "task:" + stripReviewCycleSuffix(att.ReviewTask)
}

func reconcileGoalReviewHistoryAndArtifacts(
	goal PilotGoal,
	inv PilotInvariants,
	artifacts map[string]PilotArtifactRef,
	statsReviewReqByAttempt map[string]string,
	statsReviewStateByAttempt map[string]string,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	complete := true
	returnsByAttempt := make(map[string][]PilotReviewReturn)
	for _, ret := range goal.ReviewReturns {
		returnsByAttempt[ret.AttemptID] = append(returnsByAttempt[ret.AttemptID], ret)
	}

	acpReqIDs := make(map[string]struct{})
	acpByReqID := make(map[string]PilotAttempt)
	var lastACP *PilotAttempt
	manualCount := 0
	var reviewAttempts []PilotAttempt
	for i := range goal.Attempts {
		att := goal.Attempts[i]
		switch att.Kind {
		case PilotAttemptACPRequest:
			acpReqIDs[att.RequestID] = struct{}{}
			acpByReqID[att.RequestID] = att
			cp := att
			lastACP = &cp
		case PilotAttemptReviewRound:
			reviewAttempts = append(reviewAttempts, att)
		case PilotAttemptManualFollowup:
			manualCount++
		}
	}

	if len(reviewAttempts) > inv.MaxReviewRounds {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: recorded review_round attempts (%d) exceed max_review_rounds (%d)",
				goal.GoalID, len(reviewAttempts), inv.MaxReviewRounds))
	}

	terminalReview, terminalGroup, chronOK := checkReviewAttemptChronology(goal, acpReqIDs, reviewAttempts, returnsByAttempt, statsReviewReqByAttempt, flowCtx, report)
	if !chronOK {
		complete = false
		armAcc.registryIncomplete = true
	}

	if !reconcileGoalManualFollowupAndAutonomy(goal, manualCount, flowCtx, armAcc, report) {
		complete = false
	}

	if isPilotOutcomeAccepted(goal.Outcome) {
		if !reconcileAcceptedGoalHistory(goal, acpByReqID, lastACP, reviewAttempts, terminalReview, terminalGroup, flowCtx, armAcc, report) {
			complete = false
		}
	}

	for _, att := range reviewAttempts {
		ref, ok := artifacts[att.AttemptID]
		if !ok || ref.RevmuxReport == nil {
			continue
		}
		if !reconcileRevmuxReturnsAndGate(goal.GoalID, att, ref.RevmuxReport, returnsByAttempt[att.AttemptID], statsReviewStateByAttempt[att.AttemptID], report) {
			complete = false
			if att.Status == PilotAttemptStatusPassed {
				armAcc.registryIncomplete = true
			}
		}
	}
	return complete
}

func reconcileGoalManualFollowupAndAutonomy(
	goal PilotGoal,
	manualCount int,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	if goal.Outcome == PilotOutcomeAcceptedManualFollowup && manualCount == 0 {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: outcome accepted_with_manual_followup requires at least one manual_followup attempt", goal.GoalID))
	}
	if goal.Outcome == PilotOutcomeAcceptedAutonomous && manualCount > 0 {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: outcome accepted_autonomous contradicts %d manual_followup attempt(s)", goal.GoalID, manualCount))
	}
	if flowCtx != nil {
		if goal.Outcome == PilotOutcomeAcceptedAutonomous && (flowCtx.hasExternalCompletion || flowCtx.hasHumanExternalAssistance || flowCtx.hasOwnerHelpEvidence) {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: outcome accepted_autonomous contradicts linked external_completion/owner-help evidence", goal.GoalID))
		}
		if flowCtx.hasHumanExternalAssistance && manualCount == 0 {
			ok = false
			armAcc.registryIncomplete = true
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: linked human external_completion requires recorded manual_followup attempt", goal.GoalID))
		}
	}
	return ok
}

func reconcileAcceptedGoalHistory(
	goal PilotGoal,
	acpByReqID map[string]PilotAttempt,
	lastACP *PilotAttempt,
	reviewAttempts []PilotAttempt,
	terminalReview *PilotAttempt,
	terminalGroup string,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	ok := true
	var termACP *PilotAttempt
	if len(acpByReqID) == 0 {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: accepted goal missing acp_request attempt", goal.GoalID))
	} else {
		termACP = lastACP
		if flowCtx != nil && len(flowCtx.orderedRequestIDs) > 0 {
			if att, found := acpByReqID[flowCtx.orderedRequestIDs[len(flowCtx.orderedRequestIDs)-1]]; found {
				cp := att
				termACP = &cp
			}
		}
		if termACP == nil || !isPilotAttemptClaimingFinished(termACP.Status) {
			ok = false
			armAcc.registryIncomplete = true
			status := ""
			if termACP != nil {
				status = termACP.Status
			}
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: accepted goal terminal acp_request has non-finished status %q", goal.GoalID, status))
		}
	}
	if len(reviewAttempts) == 0 {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: accepted goal missing review_round attempt", goal.GoalID))
		return ok
	}
	if terminalReview == nil || terminalReview.Status != PilotAttemptStatusPassed {
		ok = false
		armAcc.registryIncomplete = true
		status, attID := "", ""
		if terminalReview != nil {
			status = terminalReview.Status
			attID = terminalReview.AttemptID
		}
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: accepted goal terminal review_round %s has status %q (expected passed)",
				goal.GoalID, attID, status))
	}
	if termACP != nil && terminalGroup != "req:"+termACP.RequestID {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: accepted goal terminal review (%s) does not match terminal acp_request (req:%s)",
				goal.GoalID, terminalGroup, termACP.RequestID))
	}
	if goal.RoundsToAccept != nil && *goal.RoundsToAccept != len(reviewAttempts) {
		ok = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s: rounds_to_accept (%d) != recorded review_round attempts (%d)",
				goal.GoalID, *goal.RoundsToAccept, len(reviewAttempts)))
	}
	return ok
}

func checkReviewAttemptChronology(
	goal PilotGoal,
	acpReqIDs map[string]struct{},
	reviewAttempts []PilotAttempt,
	returnsByAttempt map[string][]PilotReviewReturn,
	statsReviewReqByAttempt map[string]string,
	flowCtx *pilotFlowContext,
	report *PilotReport,
) (*PilotAttempt, string, bool) {
	ok := true
	soleACPReqID := findSoleGoalACPRequestID(goal)
	flowRank := buildFlowRankMap(flowCtx)
	groupOrder := make([]string, 0)
	byGroup := make(map[string][]PilotAttempt)
	closedGroups := make(map[string]struct{})
	activeGroup := ""
	lastFlowRank := -1
	interleaved := false

	for _, att := range reviewAttempts {
		if att.Status == PilotAttemptStatusPassed && len(returnsByAttempt[att.AttemptID]) > 0 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: passed review_round attempt cannot carry %d blocking review_returns",
					goal.GoalID, att.AttemptID, len(returnsByAttempt[att.AttemptID])))
		}
		if att.Status == PilotAttemptStatusFailed && len(returnsByAttempt[att.AttemptID]) == 0 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: failed review_round attempt must classify at least one gating review_return",
					goal.GoalID, att.AttemptID))
		}
		if att.Round == nil || *att.Round < 1 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: review_round attempt missing positive round number", goal.GoalID, att.AttemptID))
		}
		if att.RequestID != "" {
			if _, exists := acpReqIDs[att.RequestID]; !exists {
				ok = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s attempt %s: review_round request_id %q does not match any acp_request on this goal",
						goal.GoalID, att.AttemptID, att.RequestID))
			}
		}
		grp := resolveReviewAttemptRequestKey(att, statsReviewReqByAttempt, soleACPReqID)
		if !checkFlowGroupRank(goal.GoalID, att.AttemptID, grp, flowRank, &lastFlowRank, report) {
			ok = false
			interleaved = true
		}
		if activeGroup != "" && grp != activeGroup {
			closedGroups[activeGroup] = struct{}{}
			if _, reopened := closedGroups[grp]; reopened {
				ok = false
				interleaved = true
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s attempt %s: interleaved review chronology across request groups (%s)", goal.GoalID, att.AttemptID, grp))
			}
		}
		activeGroup = grp
		if _, exists := byGroup[grp]; !exists {
			groupOrder = append(groupOrder, grp)
		}
		byGroup[grp] = append(byGroup[grp], att)
	}

	for _, grp := range groupOrder {
		if !checkSingleReviewGroupRounds(goal.GoalID, grp, acpReqIDs, byGroup[grp], report) {
			ok = false
		}
	}
	if len(reviewAttempts) == 0 || interleaved {
		return nil, "", ok
	}
	lastAtt := reviewAttempts[len(reviewAttempts)-1]
	return &lastAtt, activeGroup, ok
}

func buildFlowRankMap(flowCtx *pilotFlowContext) map[string]int {
	if flowCtx == nil || len(flowCtx.orderedRequestIDs) == 0 {
		return nil
	}
	m := make(map[string]int, len(flowCtx.orderedRequestIDs))
	for i, id := range flowCtx.orderedRequestIDs {
		m["req:"+id] = i
	}
	return m
}

func checkFlowGroupRank(goalID, attID, grp string, flowRank map[string]int, lastRank *int, report *PilotReport) bool {
	if len(flowRank) == 0 {
		return true
	}
	rank, known := flowRank[grp]
	if !known {
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: review_round group %q not linked to flow_history_file sequence", goalID, attID, grp))
		return false
	}
	if rank < *lastRank {
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: review_round group %q appears out of flow_history_file attempt_seq order", goalID, attID, grp))
		return false
	}
	*lastRank = rank
	return true
}

func parseArtelRevmuxIdentity(task, run string) (reqID string, cycle int, runOrd int, isArtel bool) {
	if !strings.HasPrefix(task, "artel-") {
		return "", 0, 0, false
	}
	rest := strings.TrimPrefix(task, "artel-")
	if len(rest) < 36 || !isCanonicalUUIDString(rest[:36]) {
		return "", 0, 0, false
	}
	core := rest[:36]
	suffix := rest[36:]
	cycle = 1
	if suffix != "" {
		if !strings.HasPrefix(suffix, "-c") || len(suffix) <= 2 {
			return "", 0, 0, false
		}
		parsedCycle, err := strconv.Atoi(suffix[2:])
		if err != nil || parsedCycle < 2 || strconv.Itoa(parsedCycle) != suffix[2:] {
			return "", 0, 0, false
		}
		cycle = parsedCycle
	}
	dash := strings.IndexByte(run, '-')
	if dash < 1 {
		return core, cycle, 0, true
	}
	ord, err := strconv.Atoi(run[:dash])
	if err != nil || ord < 1 {
		return core, cycle, 0, true
	}
	return core, cycle, ord, true
}

func isCanonicalUUIDString(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

type artelReviewCycleTracker struct {
	lastCycle  int
	nextOrd    int
	canAdvance bool
}

func checkSingleReviewGroupRounds(goalID, grp string, acpReqIDs map[string]struct{}, atts []PilotAttempt, report *PilotReport) bool {
	ok := true
	seenRounds := make(map[int]struct{}, len(atts))
	tracker := &artelReviewCycleTracker{nextOrd: 1}
	for idx, att := range atts {
		if att.Round == nil {
			continue
		}
		r := *att.Round
		if _, dup := seenRounds[r]; dup {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s review group %s: duplicate round %d", goalID, grp, r))
		}
		seenRounds[r] = struct{}{}
		if r != idx+1 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s review group %s attempt %s: non-contiguous or out-of-order round %d (expected %d)",
					goalID, grp, att.AttemptID, r, idx+1))
		}
		if reqID, cycle, runOrd, isArtel := parseArtelRevmuxIdentity(att.ReviewTask, att.ReviewRun); isArtel {
			if !checkArtelReviewAttemptIdentity(goalID, grp, acpReqIDs, att, reqID, cycle, runOrd, tracker, report) {
				ok = false
			}
		}
	}
	return ok
}

func checkArtelReviewAttemptIdentity(
	goalID, grp string,
	acpReqIDs map[string]struct{},
	att PilotAttempt,
	scopeReqID string,
	cycle int,
	runOrd int,
	tracker *artelReviewCycleTracker,
	report *PilotReport,
) bool {
	ok := true
	if _, exists := acpReqIDs[scopeReqID]; !exists {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: Artel revmux task %q references request %q absent from goal acp_request attempts",
				goalID, att.AttemptID, att.ReviewTask, scopeReqID))
	}
	if att.RequestID != "" && att.RequestID != scopeReqID {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: Artel revmux task %q references request %q != manifest request_id %q",
				goalID, att.AttemptID, att.ReviewTask, scopeReqID, att.RequestID))
	}
	if strings.HasPrefix(grp, "req:") && strings.TrimPrefix(grp, "req:") != scopeReqID {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: Artel revmux task %q references request %q != resolved group %q",
				goalID, att.AttemptID, att.ReviewTask, scopeReqID, grp))
	}
	if runOrd < 1 {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: Artel revmux run %q missing numeric ordinal", goalID, att.AttemptID, att.ReviewRun))
		return ok
	}
	return checkArtelReviewCycleProgression(goalID, att, cycle, runOrd, tracker, report) && ok
}

func checkArtelReviewCycleProgression(
	goalID string,
	att PilotAttempt,
	cycle int,
	runOrd int,
	tracker *artelReviewCycleTracker,
	report *PilotReport,
) bool {
	ok := true
	switch {
	case tracker.lastCycle == 0:
		if cycle != 1 || runOrd != 1 || att.ReviewRun != "01-initial" {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: first Artel revmux run must be cycle 1 \"01-initial\", got cycle %d %q",
					goalID, att.AttemptID, cycle, att.ReviewRun))
		}
		tracker.canAdvance = att.Status != PilotAttemptStatusFailed
	case cycle == tracker.lastCycle:
		if runOrd != tracker.nextOrd {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: Artel revmux cycle %d expected run ordinal %d, got %d (%q)",
					goalID, att.AttemptID, cycle, tracker.nextOrd, runOrd, att.ReviewRun))
		}
		if att.Status != PilotAttemptStatusFailed {
			tracker.canAdvance = true
		}
	case cycle == tracker.lastCycle+1:
		if runOrd != 1 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: Artel revmux cycle %d must start at run ordinal 1, got %d (%q)",
					goalID, att.AttemptID, cycle, runOrd, att.ReviewRun))
		}
		if !tracker.canAdvance {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: Artel revmux cycle %d cannot advance after cycle %d containing only failed rounds",
					goalID, att.AttemptID, cycle, tracker.lastCycle))
		}
		tracker.canAdvance = att.Status != PilotAttemptStatusFailed
	default:
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("goal %s attempt %s: Artel revmux cycle %d out of sequence after cycle %d", goalID, att.AttemptID, cycle, tracker.lastCycle))
		tracker.canAdvance = att.Status != PilotAttemptStatusFailed
	}
	tracker.lastCycle = cycle
	tracker.nextOrd = runOrd + 1
	return ok
}

func reconcileRevmuxReturnsAndGate(goalID string, att PilotAttempt, rev *PilotRevmuxArtifact, rets []PilotReviewReturn, canonicalStatsState string, report *PilotReport) bool {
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
	if !*rev.GatePassed && revmuxSourcesClean(rev) && canonicalStatsState == "" &&
		(att.Status == PilotAttemptStatusBlocked || att.Status == PilotAttemptStatusCancelled) {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: clean failing standalone revmux report paired with status %q is ambiguous without stats reviews evidence", prefix, att.Status))
	}
	if !reconcileRevmuxFindingIDSet(prefix, gatingIDs, rets, report) {
		ok = false
	}
	return ok
}

func reconcileRevmuxFindingIDSet(prefix string, gatingIDs map[string]struct{}, rets []PilotReviewReturn, report *PilotReport) bool {
	ok := true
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

func isGoalVerifiedFirstPass(
	goal PilotGoal,
	artifacts map[string]PilotArtifactRef,
	statsReviewClean map[string]bool,
	reviewReconciledOK bool,
) bool {
	if !reviewReconciledOK || !isPilotOutcomeAccepted(goal.Outcome) || goal.RoundsToAccept == nil || *goal.RoundsToAccept != 1 || len(goal.ReviewReturns) != 0 {
		return false
	}
	reviewAttempts := 0
	for _, att := range goal.Attempts {
		if att.Kind != PilotAttemptReviewRound {
			continue
		}
		reviewAttempts++
		if !isAttemptVerifiedFirstPassRound(att, artifacts, statsReviewClean) {
			return false
		}
	}
	return reviewAttempts == 1
}

func isAttemptVerifiedFirstPassRound(att PilotAttempt, artifacts map[string]PilotArtifactRef, statsReviewClean map[string]bool) bool {
	if att.Status != PilotAttemptStatusPassed || att.Round == nil || *att.Round != 1 {
		return false
	}
	if _, cycle, runOrd, isArtel := parseArtelRevmuxIdentity(att.ReviewTask, att.ReviewRun); isArtel {
		if cycle != 1 || runOrd != 1 || att.ReviewRun != "01-initial" {
			return false
		}
	}
	if ref, ok := artifacts[att.AttemptID]; ok && ref.RevmuxReport != nil {
		rev := ref.RevmuxReport
		if rev.GatePassed == nil || !*rev.GatePassed || rev.GatingCount == nil || *rev.GatingCount != 0 || !revmuxSourcesClean(rev) {
			return false
		}
	}
	if clean, linked := statsReviewClean[att.AttemptID]; linked && !clean {
		return false
	}
	return true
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
	goalAccepted bool,
	att PilotAttempt,
	inv PilotInvariants,
	artifacts map[string]PilotArtifactRef,
	linkedReviewDurations map[string]int64,
	linkedACPWallClockMS map[string]int64,
	reviewProfiles map[string]string,
	flowCtx *pilotFlowContext,
	models *pilotModelTracker,
	armAcc *pilotArmAccumulator,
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
		if !reconcileAttemptWithArtifact(prefix, goalID, goalAccepted, att, inv, ref, linkedReviewDurations, linkedACPWallClockMS, reviewProfiles, flowCtx, models, armAcc, costMismatch, report) {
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

func recordLinkedACPWallClock(
	prefix, reqID string,
	wallClock *int64,
	linkedACPWallClockMS map[string]int64,
	report *PilotReport,
) bool {
	if wallClock == nil {
		return true
	}
	if *wallClock < 0 {
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: linked ACP artifact has negative effort.total.wall_clock_active_ms (%d)", prefix, *wallClock))
		return false
	}
	if *wallClock > linkedACPWallClockMS[reqID] {
		linkedACPWallClockMS[reqID] = *wallClock
	}
	return true
}

func recordRequestExternalCompletionEvidence(req *RequestMetricsReport, flowCtx *pilotFlowContext) {
	if req == nil || flowCtx == nil {
		return
	}
	if req.Autonomy.CompletedWithoutRecordedOwnerHelp != nil && !*req.Autonomy.CompletedWithoutRecordedOwnerHelp {
		flowCtx.hasOwnerHelpEvidence = true
	}
	trimmed := bytes.TrimSpace(req.ExternalCompletion)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return
	}
	flowCtx.hasExternalCompletion = true
	var ec PilotExternalCompletion
	if err := json.Unmarshal(trimmed, &ec); err == nil {
		if strings.EqualFold(strings.TrimSpace(ec.Claimed.AssistanceSource), "human") {
			flowCtx.hasHumanExternalAssistance = true
		}
	}
}

func reconcileAttemptWithArtifact(
	prefix, goalID string,
	goalAccepted bool,
	att PilotAttempt,
	inv PilotInvariants,
	ref PilotArtifactRef,
	linkedReviewDurations map[string]int64,
	linkedACPWallClockMS map[string]int64,
	reviewProfiles map[string]string,
	flowCtx *pilotFlowContext,
	models *pilotModelTracker,
	armAcc *pilotArmAccumulator,
	costMismatch map[string]bool,
	report *PilotReport,
) bool {
	switch {
	case ref.RequestReport != nil:
		reconcileRequestAgents(prefix, goalID, ref.RequestReport.Agents, inv, models, report)
		recordRequestExternalCompletionEvidence(ref.RequestReport, flowCtx)
		durOK := recordLinkedACPWallClock(prefix, att.RequestID, ref.RequestReport.Effort.Total.WallClockActiveMS, linkedACPWallClockMS, report)
		return reconcileACPUsageArtifact(prefix, goalAccepted, att, inv, ref, ref.RequestReport.ProjectID, ref.RequestReport.RequestID, ref.RequestReport.Flow.State, ref.RequestReport.Window, ref.RequestReport.Usage, flowCtx, armAcc, costMismatch, report) && durOK
	case ref.ReviewStats != nil:
		durOK := recordLinkedACPWallClock(prefix, att.RequestID, ref.ReviewStats.ACP.Totals.Effort.Total.WallClockActiveMS, linkedACPWallClockMS, report)
		return reconcileACPUsageArtifact(prefix, goalAccepted, att, inv, ref, ref.ReviewStats.ProjectID, ref.ReviewStats.RequestID, ref.ReviewStats.RequestState, ref.ReviewStats.Window, ref.ReviewStats.ACP.Totals.Usage, flowCtx, armAcc, costMismatch, report) && durOK
	case ref.RevmuxReport != nil:
		if profile := reviewProfiles[att.AttemptID]; profile != "" {
			reconcileRevmuxReviewerModels(prefix, goalID, profile, ref.RevmuxReport, models, report)
		}
		return reconcileRevmuxArtifact(prefix, att, ref.RevmuxReport, linkedReviewDurations, armAcc, costMismatch, report)
	default:
		return true
	}
}

func reconcileRevmuxReviewerModels(
	prefix, goalID, profile string,
	rev *PilotRevmuxArtifact,
	models *pilotModelTracker,
	report *PilotReport,
) {
	if rev == nil {
		return
	}
	if rev.Sources != nil {
		for _, ag := range rev.Sources.Agents {
			name := strings.TrimSpace(ag.Name)
			if name == "" {
				continue
			}
			recordRevmuxModelConsistency(prefix, goalID, profile, "reviewer "+name, "actual_model", strings.TrimSpace(ag.ActualModel), models, report)
			recordRevmuxModelConsistency(prefix, goalID, profile, "reviewer "+name, "requested_model", strings.TrimSpace(ag.RequestedModel), models, report)
		}
	}
	for _, st := range rev.Stats.Stages {
		stageName := strings.TrimSpace(st.Name)
		model := strings.TrimSpace(st.Model)
		if stageName == "" || model == "" {
			continue
		}
		recordRevmuxModelConsistency(prefix, goalID, profile, "stage "+stageName, "model", model, models, report)
	}
}

func recordRevmuxModelConsistency(
	prefix, goalID, profile, subject, kind, model string,
	models *pilotModelTracker,
	report *PilotReport,
) {
	if model == "" {
		return
	}
	key := profile + "\x00" + subject + "\x00" + kind
	if prev, exists := models.byReviewer[key]; exists && prev != model {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("%s: revmux %s (%s) %s %q conflicts with %q seen on goal %s",
				prefix, subject, profile, kind, model, prev, models.goalByReviewer[key]))
	} else if !exists {
		models.byReviewer[key] = model
		models.goalByReviewer[key] = goalID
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

func markAttemptCurrenciesMismatched(man PilotStageUsage, artCost UsageCostSummary, costMismatch map[string]bool) {
	for _, c := range man.CostByCurrency {
		if cur := strings.ToUpper(strings.TrimSpace(c.Currency)); cur != "" {
			costMismatch[cur] = true
		}
	}
	for _, ac := range artCost.ByCurrency {
		if cur := strings.ToUpper(strings.TrimSpace(ac.Currency)); cur != "" {
			costMismatch[cur] = true
		}
	}
}

func validateACPExportIdentityAndWindow(
	prefix string,
	goalAccepted bool,
	att PilotAttempt,
	inv PilotInvariants,
	ref PilotArtifactRef,
	artProjID, artReqID, artReqState string,
	win MetricsWindow,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	report *PilotReport,
) bool {
	valid := true
	if artReqState == "closed_external" && flowCtx != nil {
		flowCtx.hasExternalCompletion = true
	}
	if !ref.HasUsage || !ref.HasWindow {
		valid = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file missing required usage or window section", prefix))
	}
	if artProjID != inv.Project {
		valid = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file project_id %q != pilot invariant %q", prefix, artProjID, inv.Project))
	}
	if artReqID != att.RequestID {
		valid = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file request_id %q != attempt request_id %q", prefix, artReqID, att.RequestID))
	}
	if win.From != nil || win.To != nil {
		valid = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file uses narrowed window (from/to set); full lifetime snapshot required", prefix))
	}
	if artReqState != "" && (isPilotAttemptClaimingFinished(att.Status) || goalAccepted) &&
		artReqState != "done" && artReqState != "closed_external" {
		valid = false
		armAcc.registryIncomplete = true
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file request state %q is not closed (stale snapshot)", prefix, artReqState))
	}
	return valid
}

func reconcileACPUsageArtifact(
	prefix string,
	goalAccepted bool,
	att PilotAttempt,
	inv PilotInvariants,
	ref PilotArtifactRef,
	artProjID, artReqID, artReqState string,
	win MetricsWindow,
	artUsage UsageMetrics,
	flowCtx *pilotFlowContext,
	armAcc *pilotArmAccumulator,
	costMismatch map[string]bool,
	report *PilotReport,
) bool {
	exportValid := validateACPExportIdentityAndWindow(prefix, goalAccepted, att, inv, ref, artProjID, artReqID, artReqState, win, flowCtx, armAcc, report)
	ok := exportValid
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
	if !exportValid {
		markAttemptCurrenciesMismatched(att.Usage, artUsage.Cost, costMismatch)
	} else {
		reconcileArtifactCosts(att.Usage, artUsage.Cost, costMismatch)
	}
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
	armAcc *pilotArmAccumulator,
	costMismatch map[string]bool,
	report *PilotReport,
) bool {
	ok := true
	if rev.Scope.Task != att.ReviewTask || rev.Scope.Run != att.ReviewRun {
		ok = false
		markAttemptCurrenciesMismatched(att.Usage, UsageCostSummary{}, costMismatch)
		if att.Status == PilotAttemptStatusPassed {
			armAcc.registryIncomplete = true
		}
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file revmux scope (%s/%s) != attempt (%s/%s)",
				prefix, rev.Scope.Task, rev.Scope.Run, att.ReviewTask, att.ReviewRun))
	}
	if !revmuxSourcesClean(rev) {
		ok = false
		if att.Status == PilotAttemptStatusPassed {
			armAcc.registryIncomplete = true
		}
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
