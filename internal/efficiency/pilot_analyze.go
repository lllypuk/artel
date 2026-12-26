package efficiency

import (
	"fmt"
	"math/big"
	"sort"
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
		baseSummary := evaluatePilotGoal(pair.PairID, baseGoal, m.Invariants, loaded, report, baseAcc)
		scSummary := evaluatePilotGoal(pair.PairID, scGoal, m.Invariants, loaded, report, scAcc)
		report.Pairs = append(report.Pairs, comparePilotPair(pair, baseSummary, scSummary))
	}

	report.Baseline = baseAcc.finalize()
	report.SelfCheck = scAcc.finalize()
	report.CostComparison = comparePilotCosts(report.Baseline, report.SelfCheck)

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
	reportedTurns int
	missingTurns  int
	totalTurns    int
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
	a.reportedTurns += u.ReportedTurns
	a.missingTurns += u.MissingTurns
	a.totalTurns += u.TotalTurns
	if u.Overflow {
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
	currency      string
	sum           float64
	known         bool
	reportedTurns int
	missingTurns  int
	totalTurns    int
	overflow      bool
}

type pilotArmAccumulator struct {
	arm               string
	goals             []PilotGoalSummary
	accepted          int
	acceptedAuto      int
	acceptedOwner     int
	acceptedManual    int
	rejected          int
	totalAttempts     int
	totalTurns        int
	turnsKnown        bool
	repeatFindings    int
	sameRuleFindings  int
	newDefectFindings int
	totalReturns      int
	ownerManualMS     int64
	ownerManualKnown  bool
	totalAcceptMS     int64
	totalAcceptKnown  bool
	timeOverflow      bool
	byStage           map[string]*pilotTokenAccumulator
	allStages         *pilotTokenAccumulator
	costs             map[string]*pilotCostAccumulator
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

func (a *pilotArmAccumulator) addCost(rec PilotCostRecord) {
	cur := strings.TrimSpace(rec.Currency)
	acc, ok := a.costs[cur]
	if !ok {
		acc = &pilotCostAccumulator{currency: cur, known: true}
		a.costs[cur] = acc
	}
	acc.reportedTurns += rec.ReportedTurns
	acc.missingTurns += rec.MissingTurns
	acc.totalTurns += rec.TotalTurns
	if rec.Overflow {
		acc.overflow = true
		acc.known = false
	}
	if rec.Amount == nil {
		acc.known = false
		return
	}
	if acc.known && !acc.overflow {
		next, ov := addFloat64Checked(acc.sum, *rec.Amount)
		if ov {
			acc.overflow = true
			acc.known = false
			return
		}
		acc.sum = next
	}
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
	if a.turnsKnown {
		summary.TotalTurns = intPtr(a.totalTurns)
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
		complete := c.known && !c.overflow && c.missingTurns == 0 && c.totalTurns > 0 && c.reportedTurns == c.totalTurns
		item := PilotCostTotals{
			Currency:      c.currency,
			ReportedTurns: c.reportedTurns,
			MissingTurns:  c.missingTurns,
			TotalTurns:    c.totalTurns,
			Overflow:      c.overflow,
			Complete:      complete,
		}
		if c.known && !c.overflow {
			item.Total = float64Ptr(c.sum)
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
	report *PilotReport,
	armAcc *pilotArmAccumulator,
) PilotGoalSummary {
	checkGoalProtocolAndStops(pairID, goal, inv, report)
	collectGoalAdvisorySizeSignals(pairID, goal, report)

	goalTok := newPilotTokenAccumulator()
	goalTurns := 0
	goalTurnsKnown := true
	goalComplete := reconcileGoalAttemptRegistry(goal, inv, loaded, report)

	for _, att := range goal.Attempts {
		armAcc.totalAttempts++
		if att.Turns == nil {
			goalTurnsKnown = false
			armAcc.turnsKnown = false
		} else {
			goalTurns += *att.Turns
			armAcc.totalTurns += *att.Turns
		}
		attComplete := checkAttemptUsageAndArtifact(goal.GoalID, att, inv, loaded.Artifacts, report)
		if !attComplete {
			goalComplete = false
		}
		goalTok.addUsage(att.Usage, attComplete)
		armAcc.byStage[att.Kind].addUsage(att.Usage, attComplete)
		armAcc.allStages.addUsage(att.Usage, attComplete)
		for _, c := range att.Usage.CostByCurrency {
			armAcc.addCost(c)
		}
	}

	if !reconcileGoalReviewReturnsWithArtifacts(goal, loaded.Artifacts, report) {
		goalComplete = false
	}

	repeats, sameRule, newDefect := countGoalReturns(goal, report)
	armAcc.repeatFindings += repeats
	armAcc.sameRuleFindings += sameRule
	armAcc.newDefectFindings += newDefect
	armAcc.totalReturns += len(goal.ReviewReturns)

	if !recordGoalTimesAndOutcome(goal, armAcc, report) {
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
		VerifiedFirstPass:         isGoalVerifiedFirstPass(goal, loaded.Artifacts),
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
	if goalTurnsKnown {
		summary.Turns = intPtr(goalTurns)
	}
	armAcc.goals = append(armAcc.goals, summary)
	return summary
}

func recordGoalTimesAndOutcome(goal PilotGoal, armAcc *pilotArmAccumulator, report *PilotReport) bool {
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
		addNullableInt64(&armAcc.totalAcceptMS, &armAcc.totalAcceptKnown, &armAcc.timeOverflow, goal.TotalAcceptanceMS)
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

func reconcileGoalAttemptRegistry(goal PilotGoal, inv PilotInvariants, loaded *LoadedPilot, report *PilotReport) bool {
	complete := true
	presentReqIDs := make(map[string]struct{})
	presentReviewRuns := make(map[string]struct{})
	for _, att := range goal.Attempts {
		if att.Kind == PilotAttemptACPRequest {
			presentReqIDs[strings.TrimSpace(att.RequestID)] = struct{}{}
		}
		if att.Kind == PilotAttemptReviewRound {
			presentReviewRuns[strings.TrimSpace(att.ReviewTask)+"\x00"+strings.TrimSpace(att.ReviewRun)] = struct{}{}
		}
	}
	for _, reqID := range goal.ExpectedRequestIDs {
		id := strings.TrimSpace(reqID)
		if id == "" {
			continue
		}
		if _, ok := presentReqIDs[id]; !ok {
			complete = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: expected_request_ids entry %q missing from attempts (dropped attempt)", goal.GoalID, id))
		}
	}
	if fh, ok := loaded.FlowHistory[goal.GoalID]; ok {
		if strings.TrimSpace(fh.ProjectID) != "" && fh.ProjectID != inv.Project {
			complete = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s: flow_history_file project_id %q != pilot invariant %q", goal.GoalID, fh.ProjectID, inv.Project))
		}
		for _, a := range fh.Attempts {
			if _, ok := presentReqIDs[strings.TrimSpace(a.RequestID)]; !ok {
				complete = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s: flow_history_file request %q (attempt #%d) missing from manifest attempts",
						goal.GoalID, a.RequestID, a.AttemptNumber))
			}
		}
	}
	for _, att := range goal.Attempts {
		ref, ok := loaded.Artifacts[att.AttemptID]
		if !ok || ref.ReviewStats == nil {
			continue
		}
		for _, r := range ref.ReviewStats.Rounds {
			key := strings.TrimSpace(r.Task) + "\x00" + strings.TrimSpace(r.Run)
			if _, present := presentReviewRuns[key]; !present {
				complete = false
				report.CompletenessGaps = append(report.CompletenessGaps,
					fmt.Sprintf("goal %s: stats reviews round %d (%s/%s) missing from manifest review_round attempts",
						goal.GoalID, r.Round, r.Task, r.Run))
			}
		}
	}
	return complete
}

func reconcileGoalReviewReturnsWithArtifacts(goal PilotGoal, artifacts map[string]PilotArtifactRef, report *PilotReport) bool {
	complete := true
	returnsByAttempt := make(map[string][]PilotReviewReturn)
	for _, ret := range goal.ReviewReturns {
		returnsByAttempt[ret.AttemptID] = append(returnsByAttempt[ret.AttemptID], ret)
	}
	for _, att := range goal.Attempts {
		if att.Kind != PilotAttemptReviewRound {
			continue
		}
		ref, ok := artifacts[att.AttemptID]
		if !ok || ref.RevmuxReport == nil {
			continue
		}
		rev := ref.RevmuxReport
		rets := returnsByAttempt[att.AttemptID]
		if len(rets) != rev.GatingCount {
			complete = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("goal %s attempt %s: review_returns count (%d) != revmux gating_count (%d)",
					goal.GoalID, att.AttemptID, len(rets), rev.GatingCount))
		}
		if len(rev.Findings) > 0 {
			validIDs := make(map[string]struct{}, len(rev.Findings))
			for _, f := range rev.Findings {
				if f.Severity == "critical" || f.Severity == "major" || f.Severity == "" {
					validIDs[f.ID] = struct{}{}
				}
			}
			for _, ret := range rets {
				if _, found := validIDs[ret.FindingID]; !found {
					complete = false
					report.CompletenessGaps = append(report.CompletenessGaps,
						fmt.Sprintf("goal %s attempt %s: finding_id %q not found in gating findings of revmux artifact",
							goal.GoalID, att.AttemptID, ret.FindingID))
				}
			}
		}
	}
	return complete
}

func isGoalVerifiedFirstPass(goal PilotGoal, artifacts map[string]PilotArtifactRef) bool {
	if !isPilotOutcomeAccepted(goal.Outcome) || goal.RoundsToAccept == nil || *goal.RoundsToAccept != 1 || len(goal.ReviewReturns) != 0 {
		return false
	}
	reviewAttempts := 0
	passedReview := false
	for _, att := range goal.Attempts {
		if att.Kind != PilotAttemptReviewRound {
			continue
		}
		reviewAttempts++
		if att.Status != PilotAttemptStatusPassed {
			return false
		}
		if ref, ok := artifacts[att.AttemptID]; ok && ref.RevmuxReport != nil {
			if !ref.RevmuxReport.GatePassed || ref.RevmuxReport.GatingCount != 0 {
				return false
			}
		}
		passedReview = true
	}
	return reviewAttempts == 1 && passedReview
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
	if !sc.DevScenarioTableChecked {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check dev_scenario_table_checked must be true", goal.GoalID))
	}
	if strings.TrimSpace(sc.CoordIndependentCase) == "" {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check coord_independent_case is required", goal.GoalID))
	}
	if sc.ExtraAgentOrMandatoryModel {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check added extra agent or mandatory model call", goal.GoalID))
	}
	if sc.FullPerCardReviewAdded {
		report.ProtocolViolations = append(report.ProtocolViolations,
			fmt.Sprintf("goal %s: self_check added full per-card review", goal.GoalID))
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

func checkAttemptUsageAndArtifact(goalID string, att PilotAttempt, inv PilotInvariants, artifacts map[string]PilotArtifactRef, report *PilotReport) bool {
	u := att.Usage
	complete := true
	prefix := fmt.Sprintf("goal %s attempt %s", goalID, att.AttemptID)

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
		if !reconcileAttemptWithArtifact(prefix, att, inv, ref, report) {
			complete = false
		}
	}
	return complete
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

func reconcileAttemptWithArtifact(prefix string, att PilotAttempt, inv PilotInvariants, ref PilotArtifactRef, report *PilotReport) bool {
	switch {
	case ref.RequestReport != nil:
		return reconcileACPUsageArtifact(prefix, att, inv, ref.RequestReport.ProjectID, ref.RequestReport.RequestID, ref.RequestReport.Window, ref.RequestReport.Usage, report)
	case ref.ReviewStats != nil:
		return reconcileACPUsageArtifact(prefix, att, inv, ref.ReviewStats.ProjectID, ref.ReviewStats.RequestID, ref.ReviewStats.Window, ref.ReviewStats.ACP.Totals.Usage, report)
	case ref.RevmuxReport != nil:
		return reconcileRevmuxArtifact(prefix, att, ref.RevmuxReport, report)
	default:
		return true
	}
}

func reconcileACPUsageArtifact(prefix string, att PilotAttempt, inv PilotInvariants, artProjID, artReqID string, win MetricsWindow, artUsage UsageMetrics, report *PilotReport) bool {
	ok := true
	if strings.TrimSpace(artProjID) != "" && artProjID != inv.Project {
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
	for name, counter := range map[string]UsageCounter{
		"input_tokens":        artUsage.InputTokens,
		"output_tokens":       artUsage.OutputTokens,
		"cached_read_tokens":  artUsage.CachedReadTokens,
		"cached_write_tokens": artUsage.CachedWriteTokens,
		"total_tokens":        artUsage.TotalTokens,
	} {
		if counter.Overflow || counter.MissingTurns > 0 {
			ok = false
			report.CompletenessGaps = append(report.CompletenessGaps,
				fmt.Sprintf("%s: source_file %s incomplete (missing_turns=%d overflow=%t)",
					prefix, name, counter.MissingTurns, counter.Overflow))
		}
	}
	if !reconcileACPCounterValues(prefix, att.Usage, artUsage, report) {
		ok = false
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
	if art.ACPTurns > 0 && man.TotalTurns != art.ACPTurns {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest total_turns (%d) != source_file acp_turns (%d)", prefix, man.TotalTurns, art.ACPTurns))
	}
	return ok
}

func reconcileRevmuxArtifact(prefix string, att PilotAttempt, rev *PilotRevmuxArtifact, report *PilotReport) bool {
	ok := true
	if rev.Scope.Task != att.ReviewTask || rev.Scope.Run != att.ReviewRun {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file revmux scope (%s/%s) != attempt (%s/%s)",
				prefix, rev.Scope.Task, rev.Scope.Run, att.ReviewTask, att.ReviewRun))
	}
	if len(rev.Sources.Degraded) > 0 || (rev.Sources.Expected > 0 && rev.Sources.Reported < rev.Sources.Expected) {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: source_file revmux run degraded or incomplete (%d/%d sources, degraded=%d)",
				prefix, rev.Sources.Reported, rev.Sources.Expected, len(rev.Sources.Degraded)))
	}
	if rev.Stats.Tokens != nil && att.Usage.Total != nil && *rev.Stats.Tokens != *att.Usage.Total {
		ok = false
		report.CompletenessGaps = append(report.CompletenessGaps,
			fmt.Sprintf("%s: manifest total (%d) != source_file revmux tokens (%d)", prefix, *att.Usage.Total, *rev.Stats.Tokens))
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
		improved := true
		cmp.ComparisonMode = "baseline_unaccepted"
		cmp.SelfCheckImproved = &improved
		cmp.Detail = "self_check accepted while baseline remained unaccepted"
		return cmp
	}

	if base.VerifiedFirstPass && sc.VerifiedFirstPass {
		cmp.ComparisonMode = "first_round_turns_and_attempts"
		if base.Turns == nil || sc.Turns == nil {
			cmp.Detail = "both goals verified round-1 pass, but turn counts are unknown"
			return cmp
		}
		// Strict dominance without adding heterogeneous units: strictly fewer turns
		// with no more attempts, or strictly fewer attempts with no more turns.
		improved := (*sc.Turns < *base.Turns && sc.Attempts <= base.Attempts) ||
			(*sc.Turns <= *base.Turns && sc.Attempts < base.Attempts)
		cmp.SelfCheckImproved = &improved
		cmp.Detail = fmt.Sprintf("both verified round-1 pass: baseline turns=%d attempts=%d vs self_check turns=%d attempts=%d",
			*base.Turns, base.Attempts, *sc.Turns, sc.Attempts)
		return cmp
	}

	cmp.ComparisonMode = "repeats_and_rework"
	baseRounds := 0
	if base.RoundsToAccept != nil {
		baseRounds = *base.RoundsToAccept
	}
	scRounds := 0
	if sc.RoundsToAccept != nil {
		scRounds = *sc.RoundsToAccept
	}
	// Strict dominance: no regression on repeats or total rework returns, with at least
	// one strictly smaller (or equal repeats & returns with strictly fewer review rounds).
	improved := sc.RepeatFindings <= base.RepeatFindings &&
		sc.TotalReviewReturns <= base.TotalReviewReturns &&
		(sc.RepeatFindings < base.RepeatFindings || sc.TotalReviewReturns < base.TotalReviewReturns || scRounds < baseRounds)
	cmp.SelfCheckImproved = &improved
	cmp.Detail = fmt.Sprintf("baseline repeats=%d returns=%d rounds=%d vs self_check repeats=%d returns=%d rounds=%d",
		base.RepeatFindings, base.TotalReviewReturns, baseRounds, sc.RepeatFindings, sc.TotalReviewReturns, scRounds)
	return cmp
}

func comparePilotCosts(base, sc PilotArmSummary) []PilotCurrencyComparison {
	baseMap := make(map[string]PilotCostTotals, len(base.CostByCurrency))
	scMap := make(map[string]PilotCostTotals, len(sc.CostByCurrency))
	currencies := make(map[string]struct{})
	for _, c := range base.CostByCurrency {
		baseMap[c.Currency] = c
		currencies[c.Currency] = struct{}{}
	}
	for _, c := range sc.CostByCurrency {
		scMap[c.Currency] = c
		currencies[c.Currency] = struct{}{}
	}
	keys := make([]string, 0, len(currencies))
	for k := range currencies {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]PilotCurrencyComparison, 0, len(keys))
	for _, cur := range keys {
		b, hasB := baseMap[cur]
		s, hasS := scMap[cur]
		item := PilotCurrencyComparison{Currency: cur}
		if hasB && b.Total != nil {
			item.BaselineTotal = b.Total
			if base.AcceptedGoals > 0 && b.Complete {
				item.BaselinePerAccepted = float64Ptr(*b.Total / float64(base.AcceptedGoals))
			}
		}
		if hasS && s.Total != nil {
			item.SelfCheckTotal = s.Total
			if sc.AcceptedGoals > 0 && s.Complete {
				item.SelfCheckPerAccepted = float64Ptr(*s.Total / float64(sc.AcceptedGoals))
			}
		}
		if hasB && hasS && b.Complete && s.Complete && item.BaselinePerAccepted != nil && item.SelfCheckPerAccepted != nil {
			saved := *item.SelfCheckPerAccepted < *item.BaselinePerAccepted
			item.MonetarySavingsConfirmed = &saved
		} else {
			item.CompletenessNote = "monetary cost comparison incomplete or unavailable in one or both arms"
		}
		out = append(out, item)
	}
	return out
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
	// Exact cross-multiplication: scTotal * baseAccepted < baseTotal * scAccepted.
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
	// Exact per-accepted-goal <= +10% check:
	// 10 * scTotalMS * baseAccepted <= 11 * baseTotalMS * scAccepted.
	lhs := new(big.Int).Mul(big.NewInt(10), big.NewInt(*sc.TotalAcceptanceMS))
	lhs.Mul(lhs, big.NewInt(int64(base.AcceptedGoals)))
	rhs := new(big.Int).Mul(big.NewInt(11), big.NewInt(*base.TotalAcceptanceMS))
	rhs.Mul(rhs, big.NewInt(int64(sc.AcceptedGoals)))
	within := lhs.Cmp(rhs) <= 0
	return &within
}

func finalizePilotDecision(report *PilotReport) {
	report.StopTriggered = len(report.StopSignals) > 0
	criteria := computePilotCriteria(report)

	criteriaComplete := criteria.TokensPerAcceptedReduced != nil &&
		criteria.PairsImprovementMet != nil &&
		criteria.OwnerManualNotIncreased != nil &&
		criteria.TotalTimeWithin10Pct != nil

	switch {
	case report.StopTriggered:
		report.Decision = PilotDecisionStop
		report.EconomyClaimAllowed = false
		criteria.Summary = "stop signal triggered; pilot halted regardless of token metrics"
	case len(report.ProtocolViolations) > 0:
		report.Decision = PilotDecisionProtocolViolation
		report.EconomyClaimAllowed = false
		criteria.Summary = "protocol invariant violated; cannot declare pilot benefit"
	case len(report.CompletenessGaps) > 0 || !criteriaComplete:
		report.Decision = PilotDecisionIncompleteData
		report.EconomyClaimAllowed = false
		criteria.Summary = "incomplete data or unreconciled counters; fix accounting before claiming savings"
	case *criteria.TokensPerAcceptedReduced && *criteria.PairsImprovementMet &&
		*criteria.OwnerManualNotIncreased && *criteria.TotalTimeWithin10Pct:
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
