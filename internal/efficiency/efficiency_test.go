package efficiency_test

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
)

func int64Ptr(v int64) *int64       { return &v }
func float64Ptr(v float64) *float64 { return &v }
func strPtr(v string) *string       { return &v }
func intPtr(v int) *int             { return &v }

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

// TestWireCompatibilityWithRealStoreAndDomainTypes verifies that real JSON
// emitted by store.*MetricsReport and domain.RequestReview / CardTransition
// decodes strictly without unknown-field errors and preserves every metric.
func TestWireCompatibilityWithRealStoreAndDomainTypes(t *testing.T) {
	dir := t.TempDir()
	reqID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	projID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	cardID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"

	reqReport := store.RequestMetricsReport{
		ProjectID: projID,
		RequestID: reqID,
		Window:    store.MetricsWindow{AsOf: "2026-12-14T12:00:00Z"},
		Live:      store.LiveMetrics{Running: []store.LiveRunningItem{}, Queued: []store.LiveQueuedItem{}, WaitingForOwner: []store.LiveOwnerWaitItem{}, Blocked: []store.LiveBlockedItem{}, DependencyWaiting: []store.LiveDependencyWaitItem{}},
		Flow: store.RequestFlow{
			State:         "done",
			CreatedAt:     "2026-12-14T10:00:00Z",
			StartedAt:     strPtr("2026-12-14T10:00:05Z"),
			CompletedAt:   strPtr("2026-12-14T10:15:00Z"),
			LeadTimeMS:    int64Ptr(900000),
			CardStageTime: map[string]store.StageTimeMetric{"planned": {TotalMS: int64Ptr(5000), KnownCards: 1}, "development": {TotalMS: int64Ptr(600000), KnownCards: 1}, "review": {TotalMS: int64Ptr(120000), KnownCards: 1}, "testing": {TotalMS: int64Ptr(0)}, "pull_request": {TotalMS: int64Ptr(0)}, "release": {TotalMS: int64Ptr(0)}},
		},
		Effort: store.RoleEffortSummary{
			Total:       store.EffortMetric{ClaimedTurns: 3, KnownDurationTurns: 3, TotalMS: int64Ptr(400000), SetupKnownTurns: 3, SetupMS: int64Ptr(6000), PromptKnownTurns: 3, PromptMS: int64Ptr(394000), WallClockActiveMS: int64Ptr(400000)},
			Coordinator: store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, TotalMS: int64Ptr(100000), SetupKnownTurns: 2, SetupMS: int64Ptr(4000), PromptKnownTurns: 2, PromptMS: int64Ptr(96000), WallClockActiveMS: int64Ptr(100000)},
			Developer:   store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, TotalMS: int64Ptr(300000), SetupKnownTurns: 1, SetupMS: int64Ptr(2000), PromptKnownTurns: 1, PromptMS: int64Ptr(298000), WallClockActiveMS: int64Ptr(300000)},
		},
		Waits: store.WaitMetric{OwnerDecisionWaitMS: 60000, BlockedMS: 30000, CombinedHumanWaitMS: 75000, OverlapMS: 15000},
		Quality: store.QualityMetrics{
			ReviewSubmissions: 1, CompletedCards: 1, ReviewedCompletedCards: 1, FirstPassAcceptedCards: 1,
			FirstPassAcceptanceRate: float64Ptr(1.0), CompletedReviewIterations: 1, AvgIterationsPerReviewedCard: float64Ptr(1.0),
		},
		Reliability: store.ReliabilityMetrics{TotalTurns: 3, PromptedTurns: 3, CompletedTurns: 3, ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
		Usage: store.UsageMetrics{
			ACPTurns:          3,
			ModelCalls:        store.UsageCounter{Total: int64Ptr(12), ReportedTurns: 3, TotalTurns: 3},
			InputTokens:       store.UsageCounter{Total: int64Ptr(50000), ReportedTurns: 3, TotalTurns: 3},
			OutputTokens:      store.UsageCounter{Total: int64Ptr(10000), ReportedTurns: 3, TotalTurns: 3},
			CachedReadTokens:  store.UsageCounter{Total: int64Ptr(900000), ReportedTurns: 3, TotalTurns: 3},
			CachedWriteTokens: store.UsageCounter{Total: int64Ptr(0), ReportedTurns: 1, MissingTurns: 2, TotalTurns: 3},
			ThoughtTokens:     store.UsageCounter{Total: nil, ReportedTurns: 0, MissingTurns: 3, TotalTurns: 3},
			TotalTokens:       store.UsageCounter{Total: int64Ptr(1000000), ReportedTurns: 3, TotalTurns: 3},
			Cost: store.UsageCostSummary{
				ByCurrency:    []store.CurrencyCost{{Currency: "USD", Total: float64Ptr(0.75), ReportedTurns: 3}},
				ReportedTurns: 3, TotalTurns: 3,
			},
		},
		Cards: []store.RequestCardSummary{
			{
				CardID: cardID, State: "done", DependsOn: []string{},
				StageTime: map[string]store.StageTimeMetric{"planned": {TotalMS: int64Ptr(5000), KnownCards: 1}, "development": {TotalMS: int64Ptr(600000), KnownCards: 1}, "review": {TotalMS: int64Ptr(120000), KnownCards: 1}, "testing": {TotalMS: int64Ptr(0)}, "pull_request": {TotalMS: int64Ptr(0)}, "release": {TotalMS: int64Ptr(0)}},
				Usage:     store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(800000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
			},
		},
		Agents: []store.AgentGroupStats{
			{
				Key:         store.AgentGroupKey{Role: "coordinator", Adapter: strPtr("codex"), ProfileKey: strPtr("p1"), ConfiguredModel: strPtr("m-coord")},
				Reliability: store.ReliabilityMetrics{TotalTurns: 2, PromptedTurns: 2, CompletedTurns: 2, ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
				Usage: store.UsageMetrics{
					ACPTurns:         2,
					TotalTokens:      store.UsageCounter{Total: int64Ptr(200000), ReportedTurns: 2, TotalTurns: 2},
					CachedReadTokens: store.UsageCounter{Total: int64Ptr(180000), ReportedTurns: 2, TotalTurns: 2},
					Cost:             store.UsageCostSummary{ByCurrency: []store.CurrencyCost{{Currency: "USD", Total: float64Ptr(0.15), ReportedTurns: 2}}, ReportedTurns: 2, TotalTurns: 2},
				},
			},
			{
				Key:         store.AgentGroupKey{Role: "developer", Adapter: strPtr("agy"), ProfileKey: strPtr("p2"), ConfiguredModel: strPtr("m-dev")},
				Reliability: store.ReliabilityMetrics{TotalTurns: 1, PromptedTurns: 1, CompletedTurns: 1, ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
				Usage: store.UsageMetrics{
					ACPTurns:         1,
					TotalTokens:      store.UsageCounter{Total: int64Ptr(800000), ReportedTurns: 1, TotalTurns: 1},
					CachedReadTokens: store.UsageCounter{Total: int64Ptr(720000), ReportedTurns: 1, TotalTurns: 1},
					Cost:             store.UsageCostSummary{ByCurrency: []store.CurrencyCost{{Currency: "USD", Total: float64Ptr(0.60), ReportedTurns: 1}}, ReportedTurns: 1, TotalTurns: 1},
				},
			},
		},
	}
	writeJSONFile(t, filepath.Join(dir, "stats-request.json"), reqReport)

	rev := domain.RequestReview{
		ID: "dddddddd-dddd-4ddd-8ddd-dddddddddddd", RequestID: reqID, Round: 1, Cycle: 1,
		RevmuxTask: "t1", RevmuxRun: "r1", Profile: "hybrid", State: domain.RequestReviewPassed,
		BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{},
		Verification: "ok", RequestedBy: "coordinator", ExitCode: intPtr(0), GatePassed: true,
		Sources:   &domain.RequestReviewSources{Expected: 4, Reported: 4, Degraded: []string{}},
		Findings:  []domain.RequestReviewFinding{},
		CreatedAt: "2026-12-14T10:12:00Z", StartedAt: "2026-12-14T10:12:05Z", FinishedAt: "2026-12-14T10:14:05Z",
	}
	revRaw, err := json.Marshal(rev)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "reviews.json"), store.RequestPage{Items: []json.RawMessage{revRaw}, NextAfter: 0})

	tr := domain.CardTransition{
		RequestID: reqID, CardID: cardID, From: "development", To: "review",
		Revision: "0002", Version: 3, Author: cardID, CreatedAt: "2026-12-14T10:11:00Z",
	}
	trRaw, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "transitions.json"), store.RequestPage{Items: []json.RawMessage{trRaw}, NextAfter: 0})

	ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{dir}})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}
	if rep.Totals.Usage.ACPTurns != 3 || rep.Totals.Usage.TotalTokens.Total == nil || *rep.Totals.Usage.TotalTokens.Total != 1000000 {
		t.Fatalf("unexpected totals: %+v", rep.Totals.Usage)
	}
	// Verify explicit 0 vs null distinction: cached_write_tokens has explicit 0 (1/3), thought_tokens is nil (0/3).
	if rep.Totals.Usage.CachedWriteTokens.Total == nil || *rep.Totals.Usage.CachedWriteTokens.Total != 0 || rep.Totals.Usage.CachedWriteTokens.ReportedTurns != 1 {
		t.Fatalf("explicit zero lost: %+v", rep.Totals.Usage.CachedWriteTokens)
	}
	if rep.Totals.Usage.ThoughtTokens.Total != nil || rep.Totals.Usage.ThoughtTokens.ReportedTurns != 0 {
		t.Fatalf("missing counter turned into non-null: %+v", rep.Totals.Usage.ThoughtTokens)
	}
	// Verify role-model confounding detection.
	if !rep.ModelsConfounded {
		t.Fatalf("expected ModelsConfounded=true when codex/m-coord is only coordinator and agy/m-dev is only developer")
	}
	// Verify revmux duration computed accurately (120000ms exec).
	if rep.ReviewSummary.TotalExecDurationMS == nil || *rep.ReviewSummary.TotalExecDurationMS != 120000 {
		t.Fatalf("unexpected revmux exec duration: %+v", rep.ReviewSummary.TotalExecDurationMS)
	}
	// Verify de-overlapped wait preserved (75000ms, never 60000+30000=90000).
	if rep.Totals.Waits == nil || rep.Totals.Waits.CombinedHumanWaitMS != 75000 || rep.Totals.Waits.OverlapMS != 15000 {
		t.Fatalf("unexpected waits: %+v", rep.Totals.Waits)
	}
}

// TestPilotFourRequestsExactReproducibility verifies the exact numbers and
// methodological boundaries required by Epic 12 on the four real pilot aggregates.
func TestPilotFourRequestsExactReproducibility(t *testing.T) {
	psvPath := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/pilot-four-requests.psv")
	rep := loadAndAnalyzePSV(t, psvPath)
	assertPilotTotals(t, rep)
	assertPilotRolesAndCohorts(t, rep)
	assertPilotMissingFields(t, rep)
	assertPilotRepeatability(t, psvPath, rep)
}

func loadAndAnalyzePSV(t *testing.T, psvPath string) *efficiency.AnalysisReport {
	t.Helper()
	ds, err := efficiency.Load(efficiency.LoadOptions{SummaryTables: []string{psvPath}})
	if err != nil {
		t.Fatalf("Load pilot PSV failed: %v", err)
	}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatalf("Analyze pilot PSV failed: %v", err)
	}
	return rep
}

func assertPilotTotals(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	if rep.Totals.Requests != 4 || rep.Totals.ClosedRequests != 2 || rep.Totals.BlockedRequests != 2 {
		t.Fatalf("unexpected request counts: %+v", rep.Totals)
	}
	if rep.Totals.Usage.ACPTurns != 80 || rep.Totals.RevmuxRounds != 12 || rep.Totals.CardReturns != 6 {
		t.Fatalf("unexpected turns/rounds/returns: turns=%d rounds=%d returns=%d", rep.Totals.Usage.ACPTurns, rep.Totals.RevmuxRounds, rep.Totals.CardReturns)
	}
	if rep.Totals.Usage.TotalTokens.Total == nil || *rep.Totals.Usage.TotalTokens.Total != 281676002 {
		t.Fatalf("expected total_tokens=281676002, got %+v", rep.Totals.Usage.TotalTokens)
	}
	if rep.Totals.Usage.CachedReadTokens.Total == nil || *rep.Totals.Usage.CachedReadTokens.Total != 274712287 {
		t.Fatalf("expected cached_read_tokens=274712287, got %+v", rep.Totals.Usage.CachedReadTokens)
	}
	if rep.Totals.Derived.NonCachedReadRemainder == nil || *rep.Totals.Derived.NonCachedReadRemainder != 6963715 {
		t.Fatalf("expected remainder=6963715, got %+v", rep.Totals.Derived.NonCachedReadRemainder)
	}
	if rep.Totals.Derived.CachedReadShareOfTotal == nil || math.Abs(*rep.Totals.Derived.CachedReadShareOfTotal-0.975277571) > 1e-6 {
		t.Fatalf("unexpected cached_read share: %+v", rep.Totals.Derived.CachedReadShareOfTotal)
	}
}

func assertPilotRolesAndCohorts(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	var coord, dev *efficiency.RoleBreakdown
	for i := range rep.Roles {
		switch rep.Roles[i].Role {
		case "coordinator":
			coord = &rep.Roles[i]
		case "developer":
			dev = &rep.Roles[i]
		}
	}
	if coord == nil || dev == nil {
		t.Fatalf("missing coordinator or developer role breakdown")
	}
	if coord.Usage.ACPTurns != 48 || *coord.Usage.TotalTokens.Total != 31291749 {
		t.Fatalf("unexpected coordinator totals: %+v", coord.Usage)
	}
	if dev.Usage.ACPTurns != 32 || *dev.Usage.TotalTokens.Total != 250384253 {
		t.Fatalf("unexpected developer totals: %+v", dev.Usage)
	}
	if rep.CohortCompare == nil {
		t.Fatalf("expected CohortCompare")
	}
	if *rep.CohortCompare.SingleRoundClosed.TotalTokens.Total != 60334171 {
		t.Fatalf("unexpected single-round closed total: %+v", rep.CohortCompare.SingleRoundClosed)
	}
	if *rep.CohortCompare.MultiRoundBlocked.TotalTokens.Total != 221341831 {
		t.Fatalf("unexpected multi-round blocked total: %+v", rep.CohortCompare.MultiRoundBlocked)
	}
}

func assertPilotMissingFields(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	for name, c := range map[string]efficiency.UsageCounter{
		"model_calls":  rep.Totals.Usage.ModelCalls,
		"input":        rep.Totals.Usage.InputTokens,
		"output":       rep.Totals.Usage.OutputTokens,
		"cached_write": rep.Totals.Usage.CachedWriteTokens,
		"thought":      rep.Totals.Usage.ThoughtTokens,
	} {
		if c.Total != nil || c.ReportedTurns != 0 || c.MissingTurns != 80 {
			t.Fatalf("counter %s must be null with 0/80 coverage, got %+v", name, c)
		}
	}
	if len(rep.Totals.Usage.Cost.ByCurrency) != 0 || rep.Totals.Usage.Cost.ReportedTurns != 0 {
		t.Fatalf("cost must be absent on pilot summary, got %+v", rep.Totals.Usage.Cost)
	}
}

func assertPilotRepeatability(t *testing.T, psvPath string, rep *efficiency.AnalysisReport) {
	t.Helper()
	rep2 := loadAndAnalyzePSV(t, psvPath)
	j1, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := efficiency.FormatJSON(rep2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(j1, j2) {
		t.Fatalf("non-deterministic JSON output across repeated runs")
	}
	if efficiency.FormatMarkdown(rep) != efficiency.FormatMarkdown(rep2) {
		t.Fatalf("non-deterministic Markdown output across repeated runs")
	}
}

// TestAntiDoubleCountingAcrossScopesAndWindows proves that combining project,
// request, task, agents, sub-window, and overlapping snapshots never double-counts
// turns or tokens, while adjacent non-overlapping windows sum exactly once.
func TestAntiDoubleCountingAcrossScopesAndWindows(t *testing.T) {
	assertFullExampleNoDoubleCount(t)
	assertWindowOverlapAndAdjacency(t)
}

func assertFullExampleNoDoubleCount(t *testing.T) {
	t.Helper()
	fullDir := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/full-telemetry")
	ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{fullDir}})
	if err != nil {
		t.Fatalf("Load full example failed: %v", err)
	}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatalf("Analyze full example failed: %v", err)
	}
	if rep.Totals.Usage.ACPTurns != 13 || *rep.Totals.Usage.TotalTokens.Total != 12030000 {
		t.Fatalf("double-counting detected in full example: turns=%d total=%+v", rep.Totals.Usage.ACPTurns, rep.Totals.Usage.TotalTokens)
	}
	var reqB *efficiency.RequestAnalysis
	for i := range rep.Requests {
		if rep.Requests[i].RequestID == "33333333-3333-4333-8333-333333333333" {
			reqB = &rep.Requests[i]
		}
	}
	if reqB == nil || reqB.ReworkAttribution.ReworkWindowSliceUsage == nil || *reqB.ReworkAttribution.ReworkWindowSliceUsage.TotalTokens.Total != 3270000 {
		t.Fatalf("expected rework sub-window attribution 3270000 on request B, got %+v", reqB)
	}
	if len(rep.Scope.ScopesNotDoubleCount) < 3 {
		t.Fatalf("expected explicit anti-double-counting notes, got %+v", rep.Scope.ScopesNotDoubleCount)
	}
}

func assertWindowOverlapAndAdjacency(t *testing.T) {
	t.Helper()
	reqID := "55555555-5555-4555-8555-555555555555"
	w1 := makeMinimalRequestReport(reqID, "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", 2, 1000)

	tmp := t.TempDir()
	w2Overlap := makeMinimalRequestReport(reqID, "2026-12-14T10:30:00Z", "2026-12-14T11:30:00Z", "2026-12-14T12:05:00Z", 3, 2000)
	writeJSONFile(t, filepath.Join(tmp, "w1.json"), w1)
	writeJSONFile(t, filepath.Join(tmp, "w2.json"), w2Overlap)
	repOv := loadAndAnalyzeDir(t, tmp)
	if repOv.Totals.Usage.ACPTurns != 3 || *repOv.Totals.Usage.TotalTokens.Total != 2000 {
		t.Fatalf("overlapping windows were summed: turns=%d total=%+v", repOv.Totals.Usage.ACPTurns, repOv.Totals.Usage.TotalTokens)
	}
	if !hasWarningCode(repOv.Warnings, "scope_overlap") {
		t.Fatalf("expected scope_overlap warning, got %+v", repOv.Warnings)
	}

	tmpAdj := t.TempDir()
	wAdj2 := makeMinimalRequestReport(reqID, "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", "2026-12-14T12:05:00Z", 3, 2000)
	writeJSONFile(t, filepath.Join(tmpAdj, "a1.json"), w1)
	writeJSONFile(t, filepath.Join(tmpAdj, "a2.json"), wAdj2)
	repAdj := loadAndAnalyzeDir(t, tmpAdj)
	if repAdj.Totals.Usage.ACPTurns != 5 || *repAdj.Totals.Usage.TotalTokens.Total != 3000 {
		t.Fatalf("adjacent windows did not sum once: turns=%d total=%+v", repAdj.Totals.Usage.ACPTurns, repAdj.Totals.Usage.TotalTokens)
	}
	if hasWarningCode(repAdj.Warnings, "scope_overlap") {
		t.Fatalf("adjacent non-overlapping windows should not trigger scope_overlap: %+v", repAdj.Warnings)
	}
}

func loadAndAnalyzeDir(t *testing.T, dir string) *efficiency.AnalysisReport {
	t.Helper()
	ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// TestIncompleteTelemetryOverflowCurrenciesAndPagination checks that overflow,
// multi-currency EUR+USD, explicit 0 vs null, partial coverage, degraded revmux,
// and unclosed pagination are preserved honestly without data fabrication.
func TestIncompleteTelemetryOverflowCurrenciesAndPagination(t *testing.T) {
	incDir := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/incomplete-telemetry")
	ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{incDir}})
	if err != nil {
		t.Fatalf("Load incomplete example failed: %v", err)
	}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatalf("Analyze incomplete example failed: %v", err)
	}

	if !rep.Totals.Usage.TotalTokens.Overflow || rep.Totals.Usage.TotalTokens.Total != nil {
		t.Fatalf("expected overflow=true and total=nil on total_tokens, got %+v", rep.Totals.Usage.TotalTokens)
	}
	if !rep.Completeness.HasOverflow {
		t.Fatalf("expected Completeness.HasOverflow=true")
	}
	// Derived shares must be nil when total_tokens overflowed or cached_read has partial coverage.
	if rep.Totals.Derived.CachedReadShareOfTotal != nil || rep.Totals.Derived.NonCachedReadRemainder != nil {
		t.Fatalf("expected nil derived shares on overflow/partial coverage, got %+v", rep.Totals.Derived)
	}
	// Multi-currency EUR and USD must remain strictly separated and sorted.
	if len(rep.Totals.Usage.Cost.ByCurrency) != 2 ||
		rep.Totals.Usage.Cost.ByCurrency[0].Currency != "EUR" ||
		rep.Totals.Usage.Cost.ByCurrency[1].Currency != "USD" {
		t.Fatalf("currencies not separated cleanly: %+v", rep.Totals.Usage.Cost.ByCurrency)
	}
	// Truncated pagination warning (next_after=2) must be emitted.
	if !hasWarningCode(rep.Warnings, "incomplete_review_pagination") {
		t.Fatalf("expected incomplete_review_pagination warning, got %+v", rep.Warnings)
	}
	// Degraded round + retry_of must be counted.
	if rep.ReviewSummary.DegradedRounds != 1 || rep.ReviewSummary.RetryRounds != 1 {
		t.Fatalf("unexpected review summary: %+v", rep.ReviewSummary)
	}
	// Rendered output must distinguish explicit 0 cached_write from null thought_tokens and show EUR and USD separately.
	text := efficiency.FormatText(rep)
	for _, want := range []string{"переполнение", "EUR 0.4500", "USD 1.8000", "cached_write=0 (неполн. 1/6)", "thought=нет данных (0/6)", "incomplete_review_pagination"} {
		if !strings.Contains(text, want) {
			t.Fatalf("rendered text missing %q:\n%s", want, text)
		}
	}
}

// TestEdgeCasesOverflowPathTraversalAndStandaloneScopes guards against int64
// wraparound across requests, bundle directory traversal, and standalone
// project/agents reports without request-level files.
func TestEdgeCasesOverflowPathTraversalAndStandaloneScopes(t *testing.T) {
	// 1. Cross-request int64 overflow must flip overflow=true and total=nil rather than wrap negative.
	dir := t.TempDir()
	r1 := makeMinimalRequestReport("66666666-6666-4666-8666-666666666661", "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", 1, math.MaxInt64-5)
	r2 := makeMinimalRequestReport("66666666-6666-4666-8666-666666666662", "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", 1, 10)
	writeJSONFile(t, filepath.Join(dir, "r1.json"), r1)
	writeJSONFile(t, filepath.Join(dir, "r2.json"), r2)
	ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Totals.Usage.TotalTokens.Overflow || rep.Totals.Usage.TotalTokens.Total != nil {
		t.Fatalf("expected int64 overflow protection, got %+v", rep.Totals.Usage.TotalTokens)
	}

	// 2. Bundle path traversal outside bundle directory must be rejected.
	travDir := t.TempDir()
	badBundle := efficiency.Bundle{
		Schema:        efficiency.BundleSchemaVersion,
		StatsProjects: []string{"../escape.json"},
	}
	writeJSONFile(t, filepath.Join(travDir, "bundle.json"), badBundle)
	if _, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{filepath.Join(travDir, "bundle.json")}}); err == nil {
		t.Fatalf("expected error on bundle path traversal")
	}

	// 3. Standalone stats agents report must analyze cleanly without request files.
	agentFile := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/full-telemetry/stats-agents.json")
	dsAgent, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{agentFile}})
	if err != nil {
		t.Fatal(err)
	}
	repAgent, err := efficiency.Analyze(dsAgent)
	if err != nil {
		t.Fatal(err)
	}
	if repAgent.Totals.Usage.ACPTurns != 13 || len(repAgent.Models) != 2 || !repAgent.ModelsConfounded {
		t.Fatalf("standalone stats agents analysis mismatch: turns=%d models=%d confounded=%v", repAgent.Totals.Usage.ACPTurns, len(repAgent.Models), repAgent.ModelsConfounded)
	}
}

func makeMinimalRequestReport(reqID, from, to, asOf string, turns int, totalTok int64) store.RequestMetricsReport {
	return store.RequestMetricsReport{
		ProjectID:   "11111111-1111-4111-8111-111111111111",
		RequestID:   reqID,
		Window:      store.MetricsWindow{AsOf: asOf, From: strPtr(from), To: strPtr(to)},
		Live:        store.LiveMetrics{Running: []store.LiveRunningItem{}, Queued: []store.LiveQueuedItem{}, WaitingForOwner: []store.LiveOwnerWaitItem{}, Blocked: []store.LiveBlockedItem{}, DependencyWaiting: []store.LiveDependencyWaitItem{}},
		Flow:        store.RequestFlow{State: "in_progress", CreatedAt: "2026-12-14T09:00:00Z", CardStageTime: map[string]store.StageTimeMetric{"planned": {}, "development": {}, "review": {}, "testing": {}, "pull_request": {}, "release": {}}},
		Reliability: store.ReliabilityMetrics{TotalTurns: turns, PromptedTurns: turns, CompletedTurns: turns, ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
		Usage: store.UsageMetrics{
			ACPTurns:    turns,
			TotalTokens: store.UsageCounter{Total: int64Ptr(totalTok), ReportedTurns: turns, TotalTurns: turns},
			Cost:        store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: turns, TotalTurns: turns},
		},
		Cards:  []store.RequestCardSummary{},
		Agents: []store.AgentGroupStats{},
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func hasWarningCode(warnings []efficiency.Warning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}
