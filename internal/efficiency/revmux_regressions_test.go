package efficiency_test

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
)

func boolPtr(v bool) *bool { return &v }

// TestRegressionProjectOnlyDedupAndInstants covers bugs+impl-1 and bugs+impl-11:
// duplicate stats project snapshots for one project must select the latest as_of
// by instant (.100001Z > .1Z) and use ONLY that selected snapshot across totals,
// roles, reliability, and models (10 turns, not 20).
func TestRegressionProjectOnlyDedupAndInstants(t *testing.T) {
	dir := t.TempDir()
	projID := "11111111-1111-4111-8111-111111111111"
	makeProj := func(asOf string, turns int, totalTok int64) store.ProjectMetricsReport {
		return store.ProjectMetricsReport{
			ProjectID: projID,
			Window:    store.MetricsWindow{AsOf: asOf},
			Waits:     store.ProjectWaits{PerRequestTotals: store.WaitMetric{OwnerDecisionWaitMS: 1200}, WallClock: store.WaitMetric{OwnerDecisionWaitMS: 600}},
			Live:      store.LiveMetrics{Running: []store.LiveRunningItem{}, Queued: []store.LiveQueuedItem{}, WaitingForOwner: []store.LiveOwnerWaitItem{}, Blocked: []store.LiveBlockedItem{}, DependencyWaiting: []store.LiveDependencyWaitItem{}},
			Flow:      store.ProjectFlow{CardStageTime: map[string]store.StageTimeMetric{"planned": {}, "development": {}, "review": {}, "testing": {}, "pull_request": {}, "release": {}}},
			Reliability: store.ReliabilityMetrics{
				TotalTurns: turns, PromptedTurns: turns, CompletedTurns: turns,
				ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{},
			},
			Usage: store.UsageMetrics{
				ACPTurns:    turns,
				TotalTokens: store.UsageCounter{Total: int64Ptr(totalTok), ReportedTurns: turns, TotalTurns: turns},
				Cost:        store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: turns, TotalTurns: turns},
			},
			Agents: []store.AgentGroupStats{{
				Key:         store.AgentGroupKey{Role: "developer", Adapter: strPtr("agy"), ProfileKey: strPtr("p1"), ConfiguredModel: strPtr("m-dev")},
				Reliability: store.ReliabilityMetrics{TotalTurns: turns, PromptedTurns: turns, CompletedTurns: turns, ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
				Usage: store.UsageMetrics{
					ACPTurns:    turns,
					TotalTokens: store.UsageCounter{Total: int64Ptr(totalTok), ReportedTurns: turns, TotalTurns: turns},
					Cost:        store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: turns, TotalTurns: turns},
				},
			}},
		}
	}
	// Notice .1Z sorts AFTER .100001Z lexicographically, but .100001Z is the LATER instant!
	writeJSONFile(t, filepath.Join(dir, "p1.json"), makeProj("2026-12-14T12:00:00.1Z", 5, 500))
	writeJSONFile(t, filepath.Join(dir, "p2.json"), makeProj("2026-12-14T12:00:00.100001Z", 10, 1000))

	rep := loadAndAnalyzeDir(t, dir)
	if rep.Totals.Waits == nil || rep.Totals.Waits.OwnerDecisionWaitMS != 1200 || rep.Projects[0].Waits.WallClock.OwnerDecisionWaitMS != 600 {
		t.Fatalf("project wait aggregation: %+v", rep.Totals.Waits)
	}
	if rep.Totals.Usage.ACPTurns != 10 || *rep.Totals.Usage.TotalTokens.Total != 1000 {
		t.Fatalf("expected latest project instant (.100001Z) with 10 turns / 1000 tokens, got turns=%d total=%+v", rep.Totals.Usage.ACPTurns, rep.Totals.Usage.TotalTokens)
	}
	if len(rep.Models) != 1 || rep.Models[0].Usage.ACPTurns != 10 {
		t.Fatalf("project-only models double-counted superseded snapshot: %+v", rep.Models)
	}
	for _, r := range rep.Roles {
		if r.Role == "developer" && r.Usage.ACPTurns != 10 {
			t.Fatalf("project-only role breakdown double-counted: %+v", r.Usage)
		}
	}
}

// TestRegressionBundleSummaryFallbackAndLinkedHistory covers bugs+impl-2:
// summary in a BundleRequestEntry is a fallback (skipped when stats_request is
// present) and when used as summary-only links reviews/transitions on one request.
func TestRegressionBundleSummaryFallbackAndLinkedHistory(t *testing.T) {
	dir := t.TempDir()
	reqID1 := "22222222-1111-4111-8111-111111111111"
	reqID2 := "22222222-2222-4222-8222-222222222222"
	req1 := makeMinimalRequestReport(reqID1, "", "", "2026-12-14T12:00:00Z", 4, 4000)
	req1.Window.From, req1.Window.To = nil, nil
	writeJSONFile(t, filepath.Join(dir, "req1.json"), req1)

	rev2 := domain.RequestReview{
		ID: "aaaa2222-2222-4222-8222-222222222222", RequestID: reqID2, Round: 1, Cycle: 1,
		RevmuxTask: "t", RevmuxRun: "r", Profile: "hybrid", State: domain.RequestReviewPassed,
		BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "ok",
		RequestedBy: "coordinator", GatePassed: true, Findings: []domain.RequestReviewFinding{},
		CreatedAt: "2026-12-14T11:00:00Z", StartedAt: "2026-12-14T11:00:05Z", FinishedAt: "2026-12-14T11:02:05Z",
	}
	rev2Raw, err := json.Marshal(rev2)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "rev2.json"), store.RequestPage{Items: []json.RawMessage{rev2Raw}, NextAfter: 0})

	bundle := efficiency.Bundle{
		Schema: efficiency.BundleSchemaVersion,
		Requests: []efficiency.BundleRequestEntry{
			{
				Label:        "Detailed With Fallback",
				Outcome:      "закрыт",
				StatsRequest: "req1.json",
				SummaryFallback: &efficiency.SummaryRequestInput{
					Label:       "Detailed With Fallback",
					Outcome:     "закрыт",
					Coordinator: efficiency.SummaryRoleInput{ACPTurns: 2, TotalTokens: int64Ptr(1000)},
					Developer:   efficiency.SummaryRoleInput{ACPTurns: 2, TotalTokens: int64Ptr(3000)},
				},
			},
			{
				Label:   "Summary With Linked Reviews",
				Outcome: "закрыт",
				Reviews: []string{"rev2.json"},
				SummaryFallback: &efficiency.SummaryRequestInput{
					Label:        "Summary With Linked Reviews",
					Outcome:      "закрыт",
					RevmuxRounds: 1,
					Coordinator:  efficiency.SummaryRoleInput{ACPTurns: 1, TotalTokens: int64Ptr(500)},
					Developer:    efficiency.SummaryRoleInput{ACPTurns: 1, TotalTokens: int64Ptr(1500)},
				},
			},
		},
	}
	bundle.SummaryRows = []efficiency.SummaryRequestInput{*bundle.Requests[0].SummaryFallback}
	writeJSONFile(t, filepath.Join(dir, "bundle.json"), bundle)
	rep := loadAndAnalyzeDir(t, dir)
	if rep.Totals.Requests != 2 || rep.Totals.Usage.ACPTurns != 6 || *rep.Totals.Usage.TotalTokens.Total != 6000 {
		t.Fatalf("bundle fallback created duplicate request: reqs=%d turns=%d total=%+v", rep.Totals.Requests, rep.Totals.Usage.ACPTurns, rep.Totals.Usage.TotalTokens)
	}
	// Summary-only entry must have its linked rev2 detailed round attached on the SAME request!
	var sumReq *efficiency.RequestAnalysis
	for i := range rep.Requests {
		if rep.Requests[i].Label == "Summary With Linked Reviews" {
			sumReq = &rep.Requests[i]
		}
	}
	if sumReq == nil || len(sumReq.Reviews.DetailedRounds) != 1 || sumReq.RequestID != reqID2 {
		t.Fatalf("summary-only bundle entry did not link its reviews onto one request: %+v", sumReq)
	}
}

// TestRegressionMultipleStandaloneAgentSlicesNotSummed covers bugs+impl-10:
// multiple standalone stats agents reports lack filter identity and must NOT be
// summed in Totals, Roles, or Models; each slice is reported separately.
func TestRegressionMultipleStandaloneAgentSlicesNotSummed(t *testing.T) {
	dir := t.TempDir()
	a := store.AgentMetricsReport{
		Window: store.MetricsWindow{AsOf: "2026-12-14T12:00:00Z"},
		Totals: store.AgentTotals{
			Usage: store.UsageMetrics{
				ACPTurns:    4,
				TotalTokens: store.UsageCounter{Total: int64Ptr(4000), ReportedTurns: 4, TotalTurns: 4},
				Cost:        store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: 4, TotalTurns: 4},
			},
		},
		Groups: []store.AgentGroupStats{{
			Key: store.AgentGroupKey{Role: "developer", Adapter: strPtr("agy"), ConfiguredModel: strPtr("m-dev")},
			Usage: store.UsageMetrics{
				ACPTurns:    4,
				TotalTokens: store.UsageCounter{Total: int64Ptr(4000), ReportedTurns: 4, TotalTurns: 4},
				Cost:        store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: 4, TotalTurns: 4},
			},
		}},
	}
	writeJSONFile(t, filepath.Join(dir, "agents1.json"), a)
	writeJSONFile(t, filepath.Join(dir, "agents2.json"), a)

	rep := loadAndAnalyzeDir(t, dir)
	if !hasWarningCode(rep.Warnings, "unmergeable_agent_slices") {
		t.Fatalf("expected unmergeable_agent_slices warning, got %+v", rep.Warnings)
	}
	if rep.Totals.UnaggregatedReason == "" || rep.Totals.Usage != nil || rep.Totals.UsageKnown || len(rep.Roles) != 0 || len(rep.Models) != 0 {
		t.Fatalf("multiple standalone stats agents must not be summed: totals=%+v roles=%d models=%d", rep.Totals, len(rep.Roles), len(rep.Models))
	}
	if len(rep.AgentSlices) != 2 {
		t.Fatalf("expected both slices preserved separately, got %d", len(rep.AgentSlices))
	}
}

// TestRegressionDisjointWindowsSpanCardsAndQuality covers bugs+impl-3 and
// adversarial-11 (disjoint windows of one request preserve early cards/stages,
// open-start sorts first, full span shown, and wall_clock_active_ms sums ONLY
// for proven disjoint slices of one request, not across distinct requests).
func TestRegressionDisjointWindowsSpanCardsAndQuality(t *testing.T) {
	dir := t.TempDir()
	reqID := "33333333-1111-4111-8111-111111111111"
	card1 := "33333333-aaaa-4111-8111-111111111111"

	// Open-start slice (-inf, 11:00) containing card1 development work.
	early := makeMinimalRequestReport(reqID, "", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", 2, 2000)
	early.Window.From = nil
	early.Flow.State = "in_progress"
	early.Waits.UnknownBlockIntervals = 1

	early.Effort.Total = store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, TotalMS: int64Ptr(100000), WallClockActiveMS: int64Ptr(100000)}
	early.Quality = store.QualityMetrics{ReviewSubmissions: 1, ReworkReturns: 1}
	early.Cards = []store.RequestCardSummary{{
		CardID: card1, State: "development", DependsOn: []string{},
		StageTime: map[string]store.StageTimeMetric{"planned": {TotalMS: int64Ptr(1000), KnownCards: 1}, "development": {TotalMS: int64Ptr(50000), KnownCards: 1}, "review": {}, "testing": {}, "pull_request": {}, "release": {}},
		Quality:   store.CardQualityMetrics{ReviewSubmissions: 1, ReworkReturns: 1},
		Usage:     store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(1500), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}

	// Later slice [11:00, 12:00) completing card1 and closing request.
	late := makeMinimalRequestReport(reqID, "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", "2026-12-14T12:05:00Z", 3, 3000)
	late.Flow.State = "done"
	late.Waits.UnknownBlockIntervals = 1
	late.Flow.LeadTimeMS = int64Ptr(3600000)
	late.Effort.Total = store.EffortMetric{ClaimedTurns: 3, KnownDurationTurns: 3, TotalMS: int64Ptr(150000), WallClockActiveMS: int64Ptr(150000)}
	late.Quality = store.QualityMetrics{ReviewSubmissions: 1, CompletedCards: 1, ReviewedCompletedCards: 1, CompletedReviewIterations: 2}
	late.Cards = []store.RequestCardSummary{{
		CardID: card1, State: "done", DependsOn: []string{}, LeadTimeMS: int64Ptr(3000000),
		StageTime: map[string]store.StageTimeMetric{"planned": {}, "development": {TotalMS: int64Ptr(40000), KnownCards: 1}, "review": {TotalMS: int64Ptr(20000), KnownCards: 1}, "testing": {}, "pull_request": {}, "release": {}},
		Quality:   store.CardQualityMetrics{ReviewSubmissions: 1, FirstPassAccepted: boolPtr(false)},
		Usage:     store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: int64Ptr(2500), ReportedTurns: 2, TotalTurns: 2}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}

	// Write in reverse filename order to verify period sorting puts open-start first.
	writeJSONFile(t, filepath.Join(dir, "01_late.json"), late)
	writeJSONFile(t, filepath.Join(dir, "02_early.json"), early)

	rep := loadAndAnalyzeDir(t, dir)
	if len(rep.Requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(rep.Requests))
	}
	r := rep.Requests[0]
	if r.Waits.UnknownBlockIntervals != 1 || rep.Totals.Waits.UnknownBlockIntervals != 1 {
		t.Errorf("same block counted twice: %+v", r.Waits)
	}
	if r.Outcome != "закрыт" || r.LeadTimeMS == nil || *r.LeadTimeMS != 3600000 {
		t.Fatalf("expected latest period state/lead_time, got outcome=%q lead=%+v", r.Outcome, r.LeadTimeMS)
	}
	if r.Window.From != nil || r.Window.To == nil || *r.Window.To != "2026-12-14T12:00:00Z" {
		t.Fatalf("expected full span [nil .. 12:00), got %+v", r.Window)
	}
	if len(r.Cards) != 1 || r.Cards[0].Usage.ACPTurns != 3 || *r.Cards[0].Usage.TotalTokens.Total != 4000 || *r.Cards[0].StageTime["development"].TotalMS != 90000 {
		t.Fatalf("disjoint slice card merge lost earlier work: %+v", r.Cards)
	}
	if r.Effort.Total.WallClockActiveMS == nil || *r.Effort.Total.WallClockActiveMS != 250000 {
		t.Fatalf("disjoint slices of one request should sum wall_clock_active_ms=250000, got %+v", r.Effort.Total.WallClockActiveMS)
	}
}

// TestRegressionModelBijectionAndWallClockAcrossRequests covers bugs+impl-4
// and adversarial-11 (two developer models != full confounding; wall_clock_active_ms
// across distinct requests must be nil while total_ms sums).
func TestRegressionModelBijectionAndWallClockAcrossRequests(t *testing.T) {
	dir := t.TempDir()
	r1 := makeMinimalRequestReport("44444444-1111-4111-8111-111111111111", "", "", "2026-12-14T12:00:00Z", 1, 1000)
	r1.Window.From, r1.Window.To = nil, nil
	r1.Effort.Total = store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, TotalMS: int64Ptr(60000), WallClockActiveMS: int64Ptr(60000)}
	r1.Agents = []store.AgentGroupStats{{
		Key:    store.AgentGroupKey{Role: "developer", Adapter: strPtr("agy"), ConfiguredModel: strPtr("dev-model-a"), ConfiguredLevelValue: strPtr("high")},
		Effort: store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, TotalMS: int64Ptr(60000), WallClockActiveMS: int64Ptr(60000)},
		Usage:  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(1000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}
	r2 := makeMinimalRequestReport("44444444-2222-4222-8222-222222222222", "", "", "2026-12-14T12:00:00Z", 1, 2000)
	r2.Window.From, r2.Window.To = nil, nil
	r2.Effort.Total = store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, TotalMS: int64Ptr(90000), WallClockActiveMS: int64Ptr(90000)}
	r2.Agents = []store.AgentGroupStats{{
		Key:    store.AgentGroupKey{Role: "developer", Adapter: strPtr("pi"), ConfiguredModel: strPtr("dev-model-b"), ConfiguredLevelValue: strPtr("medium")},
		Effort: store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, TotalMS: int64Ptr(90000), WallClockActiveMS: int64Ptr(90000)},
		Usage:  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(2000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}
	writeJSONFile(t, filepath.Join(dir, "r1.json"), r1)
	writeJSONFile(t, filepath.Join(dir, "r2.json"), r2)

	rep := loadAndAnalyzeDir(t, dir)
	if rep.ModelsConfounded {
		t.Fatalf("two developer models must NOT trigger full role-model confounding")
	}
	if rep.Totals.Effort == nil || *rep.Totals.Effort.Total.TotalMS != 150000 {
		t.Fatalf("expected additive total_ms=150000 across requests, got %+v", rep.Totals.Effort)
	}
	if rep.Totals.Effort.Total.WallClockActiveMS != nil {
		t.Fatalf("wall_clock_active_ms must NOT be summed across distinct requests, got %d", *rep.Totals.Effort.Total.WallClockActiveMS)
	}
}

// TestRegressionOutcomeLiveVsHistoricalAndSingleSlice covers bugs+impl-6,
// docs+tests-4, and adversarial-7.
func TestRegressionOutcomeLiveVsHistoricalAndSingleSlice(t *testing.T) {
	// 1. Live blocked_requests=0 overrides historical blocked_turns>0; historical window uses flow.state.
	dir := t.TempDir()
	openUnblocked := makeMinimalRequestReport("55555555-1111-4111-8111-111111111111", "", "", "2026-12-14T12:00:00Z", 2, 2000)
	openUnblocked.Window.From, openUnblocked.Window.To = nil, nil
	openUnblocked.Flow.State = "in_progress"
	openUnblocked.Reliability.BlockedTurns = 2
	openUnblocked.Live.Counts.BlockedRequests = 0
	// Card with 0 returns and first_pass_accepted=nil must NOT be counted as first-pass!
	openUnblocked.Cards = []store.RequestCardSummary{{
		CardID: "55555555-aaaa-4111-8111-111111111111", State: "development", DependsOn: []string{},
		StageTime: map[string]store.StageTimeMetric{"planned": {}, "development": {}, "review": {}, "testing": {}, "pull_request": {}, "release": {}},
		Usage:     store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(1000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}
	writeJSONFile(t, filepath.Join(dir, "open.json"), openUnblocked)

	histBlockedLive := makeMinimalRequestReport("55555555-2222-4222-8222-222222222222", "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", 1, 1000)
	histBlockedLive.Flow.State = "in_progress"
	histBlockedLive.Live.Counts.BlockedRequests = 1
	writeJSONFile(t, filepath.Join(dir, "hist.json"), histBlockedLive)

	rep := loadAndAnalyzeDir(t, dir)
	for _, r := range rep.Requests {
		switch r.RequestID {
		case openUnblocked.RequestID:
			if r.Outcome != "в работе" {
				t.Fatalf("live.counts.blocked_requests=0 must not be classified as blocked, got %q", r.Outcome)
			}
			if r.ReworkAttribution.FirstPassCardCount != 0 || r.ReworkAttribution.UnclassifiedCardCount != 1 {
				t.Fatalf("card without first_pass_accepted=true must not count as first-pass: %+v", r.ReworkAttribution)
			}
		case histBlockedLive.RequestID:
			if r.Outcome != "в работе (на конец периода)" {
				t.Fatalf("historical window must separate period-end state from live as_of block, got %q", r.Outcome)
			}
		}
	}

	// 2. Single bounded slice stats-request-b-rework.json + reviews-b.json WITHOUT full snapshot (docs+tests-4).
	fullDir := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/full-telemetry")
	ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{
		filepath.Join(fullDir, "stats-request-b-rework.json"),
		filepath.Join(fullDir, "reviews-b.json"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	repSlice, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatal(err)
	}
	if repSlice.Totals.Usage.ACPTurns != 3 || *repSlice.Totals.Usage.TotalTokens.Total != 3270000 {
		t.Fatalf("single rework slice must be counted once in totals: turns=%d total=%+v", repSlice.Totals.Usage.ACPTurns, repSlice.Totals.Usage.TotalTokens)
	}
	rw := repSlice.Requests[0].ReworkAttribution.ReworkWindowSliceUsage
	if rw == nil || rw.ACPTurns != 3 || *rw.TotalTokens.Total != 3270000 || math.Abs(*rw.Cost.ByCurrency[0].Total-1.45) > 1e-9 {
		t.Fatalf("single rework slice must populate ReworkWindowSliceUsage: %+v", rw)
	}
}

// TestRegressionReviewsCompletenessDuplicatesAndMinors covers adversarial-8,
// adversarial-9, adversarial-10, and related minors (huge round cap, truncated
// findings, PSV header after comments, duplicate transitions, empty page next_after).
func TestRegressionReviewsCompletenessDuplicatesAndMinors(t *testing.T) {
	reqID := "66666666-1111-4111-8111-111111111111"
	revID := "66666666-aaaa-4111-8111-111111111111"
	runningRev := domain.RequestReview{
		ID: revID, RequestID: reqID, Round: 1, Cycle: 1, RevmuxTask: "t", RevmuxRun: "r",
		Profile: "hybrid", State: domain.RequestReviewRunning, BaseRevision: "0001", HeadRevision: "0002",
		Cards: []domain.VerifiedCard{}, Verification: "v", RequestedBy: "coordinator",
		Findings: []domain.RequestReviewFinding{}, CreatedAt: "2026-12-14T10:00:00Z", StartedAt: "2026-12-14T10:00:05Z",
	}
	passedRev := runningRev
	passedRev.State = domain.RequestReviewPassed
	passedRev.GatePassed = true
	passedRev.FindingsTruncated = true
	passedRev.FinishedAt = "2026-12-14T10:02:00Z"

	// Test BOTH input orders: running before passed AND passed before running -> MUST pick passed!
	for _, reverse := range []bool{false, true} {
		dir := t.TempDir()
		if reverse {
			writeJSONFile(t, filepath.Join(dir, "01.json"), passedRev)
			writeJSONFile(t, filepath.Join(dir, "02.json"), runningRev)
		} else {
			writeJSONFile(t, filepath.Join(dir, "01.json"), runningRev)
			writeJSONFile(t, filepath.Join(dir, "02.json"), passedRev)
		}
		rep := loadAndAnalyzeDir(t, dir)
		if rep.Requests[0].Reviews.DetailedRounds[0].State != "passed" {
			t.Fatalf("order-dependent review dedup (reverse=%v): got %q", reverse, rep.Requests[0].Reviews.DetailedRounds[0].State)
		}
		// Single review detail without terminated list MUST NOT be marked complete (adversarial-8).
		if rep.Requests[0].Reviews.RoundsComplete || !hasWarningCode(rep.Warnings, "single_review_detail_incomplete") {
			t.Fatalf("single review detail must be incomplete: complete=%v warnings=%+v", rep.Requests[0].Reviews.RoundsComplete, rep.Warnings)
		}
		if !hasWarningCode(rep.Warnings, "truncated_review_findings") {
			t.Fatalf("expected truncated_review_findings warning")
		}
	}

	// Conflicting terminal states + huge round cap + partial aggregate completeness (adversarial-9 & adversarial-10).
	assertConflictingReviewsAndHugeRound(t, passedRev)
	assertMinorPSVTransitionsTimezoneAndZeroCohort(t, reqID)
}

func assertConflictingReviewsAndHugeRound(t *testing.T, passedRev domain.RequestReview) {
	t.Helper()
	dir2 := t.TempDir()
	failedRev := passedRev
	failedRev.State = domain.RequestReviewFailed
	failedRev.GatePassed = false
	failedRev.GatingCount = 1
	hugeRev := passedRev
	hugeRev.ID = "66666666-bbbb-4111-8111-111111111111"
	hugeRev.Round = 1000000
	writeJSONFile(t, filepath.Join(dir2, "a_pass.json"), passedRev)
	writeJSONFile(t, filepath.Join(dir2, "b_fail.json"), failedRev)
	writeJSONFile(t, filepath.Join(dir2, "c_huge.json"), hugeRev)
	req2 := makeMinimalRequestReport("66666666-2222-4222-8222-222222222222", "", "", "2026-12-14T12:00:00Z", 1, 500)
	req2.Window.From, req2.Window.To = nil, nil
	writeJSONFile(t, filepath.Join(dir2, "d_req2.json"), req2)
	writeJSONFile(t, filepath.Join(dir2, "e_empty_next.json"), store.RequestPage{Items: []json.RawMessage{}, NextAfter: 5})

	rep2 := loadAndAnalyzeDir(t, dir2)
	if !hasWarningCode(rep2.Warnings, "conflicting_review_duplicate") {
		t.Fatalf("expected conflicting_review_duplicate warning, got %+v", rep2.Warnings)
	}
	if !hasWarningCode(rep2.Warnings, "incomplete_empty_page_pagination") {
		t.Fatalf("expected incomplete_empty_page_pagination warning, got %+v", rep2.Warnings)
	}
	if rep2.Totals.RevmuxRoundsComplete || rep2.ReviewSummary.RoundsComplete {
		t.Fatalf("aggregate rounds must be incomplete when any request lacks complete reviews")
	}
	if len(rep2.Requests[0].Reviews.MissingRoundNumbers) != 32 || rep2.Requests[0].Reviews.MissingRoundCount != 999998 {
		t.Fatalf("huge round missing enumeration not capped properly: len=%d count=%d", len(rep2.Requests[0].Reviews.MissingRoundNumbers), rep2.Requests[0].Reviews.MissingRoundCount)
	}
}

func assertMinorPSVTransitionsTimezoneAndZeroCohort(t *testing.T, reqID string) {
	t.Helper()
	// PSV header after comment lines must be skipped cleanly.
	psvText := "# comment 1\n# comment 2\nназвание | исход Artel | раундов revmux | возвратов карточек | координатор | разработчик\nЗапрос X | закрыт | 1 | 0 | 1,100,90 | 1,200,180\n"
	rows, err := efficiency.ParseSummaryTable(strings.NewReader(psvText))
	if err != nil || len(rows) != 1 || rows[0].Label != "Запрос X" {
		t.Fatalf("PSV header after comments failed: rows=%+v err=%v", rows, err)
	}

	// Duplicate transitions deduplicated cleanly.
	trDir := t.TempDir()
	tr := domain.CardTransition{RequestID: reqID, CardID: "c1", From: "review", To: "development", Version: 3, Author: "coordinator", CreatedAt: "2026-12-14T10:00:00Z"}
	trRaw, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(trDir, "tr.json"), store.RequestPage{Items: []json.RawMessage{trRaw, trRaw}, NextAfter: 0})
	writeJSONFile(t, filepath.Join(trDir, "req.json"), makeMinimalRequestReport(reqID, "", "", "2026-12-14T12:00:00Z", 1, 100))
	repTr := loadAndAnalyzeDir(t, trDir)
	if repTr.Requests[0].TransitionCount != 1 || repTr.Requests[0].ReturnTransitions != 1 {
		t.Fatalf("duplicate transitions were double-counted: total=%d returns=%d", repTr.Requests[0].TransitionCount, repTr.Requests[0].ReturnTransitions)
	}

	// Equal-instant windows with timezone offsets deduplicate without double-counting.
	tzDir := t.TempDir()
	wUTC := makeMinimalRequestReport(reqID, "2026-12-14T05:00:00Z", "2026-12-14T06:00:00Z", "2026-12-14T12:00:00Z", 2, 200)
	wOff := makeMinimalRequestReport(reqID, "2026-12-14T10:00:00+05:00", "2026-12-14T11:00:00+05:00", "2026-12-14T12:01:00Z", 2, 200)
	writeJSONFile(t, filepath.Join(tzDir, "w1.json"), wUTC)
	writeJSONFile(t, filepath.Join(tzDir, "w2.json"), wOff)
	repTZ := loadAndAnalyzeDir(t, tzDir)
	if repTZ.Totals.Usage.ACPTurns != 2 || !hasWarningCode(repTZ.Warnings, "scope_overlap") {
		t.Fatalf("timezone-equivalent windows were not deduplicated: turns=%d warnings=%+v", repTZ.Totals.Usage.ACPTurns, repTZ.Warnings)
	}

	// Closed request with 0 revmux rounds must NOT enter SingleRoundClosed cohort.
	psv0 := "Ноль раундов | закрыт | 0 | 0 | 1,100,90 | 1,200,180\nПять раундов | блокировка | 5 | 2 | 2,400,350 | 2,800,750\n"
	rows0, err := efficiency.ParseSummaryTable(strings.NewReader(psv0))
	if err != nil {
		t.Fatal(err)
	}
	ds0 := &efficiency.Dataset{Artifacts: []efficiency.LoadedArtifact{
		{Kind: "summary_row", Label: rows0[0].Label, Summary: &rows0[0]},
		{Kind: "summary_row", Label: rows0[1].Label, Summary: &rows0[1]},
	}}
	rep0, err := efficiency.Analyze(ds0)
	if err != nil {
		t.Fatal(err)
	}
	if rep0.CohortCompare != nil {
		t.Fatalf("0-round closed request must not be grouped into SingleRoundClosed cohort: %+v", rep0.CohortCompare)
	}
}
