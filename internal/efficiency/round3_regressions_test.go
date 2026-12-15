package efficiency_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
)

func makeFailedRound1Raw(t *testing.T, reqID, finishedAt string) json.RawMessage {
	t.Helper()
	rev := domain.RequestReview{
		ID: "90909090-aaaa-4111-8111-111111111111", RequestID: reqID, Round: 1, Cycle: 1,
		RevmuxTask: "t", RevmuxRun: "r1", Profile: "hybrid", State: domain.RequestReviewFailed,
		BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
		RequestedBy: "coordinator", GatingCount: 1, Findings: []domain.RequestReviewFinding{},
		CreatedAt: "2026-12-14T11:00:00Z", StartedAt: "2026-12-14T11:00:10Z", FinishedAt: finishedAt,
	}
	raw, err := json.Marshal(rev)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestRound3FullSnapshotPlusPostRound1StraddleAndContinuations covers bugs+impl-1:
//   - A straddling --from slice after a full snapshot keeps the full snapshot as base
//     (never losing initial turns/tokens/cards) while retaining the slice for attribution.
//   - A disjoint continuation after full.as_of still combines with full even when a
//     contained sub-window is also present.
//   - A contiguous before/after partition covering [start, >=full.as_of) supersedes full
//     without double counting.
func TestRound3FullSnapshotPlusPostRound1StraddleAndContinuations(t *testing.T) {
	reqID := "60606060-1111-4111-8111-111111111111"
	rev1Raw := makeFailedRound1Raw(t, reqID, "2026-12-14T11:05:00Z")

	t.Run("straddling_post_round1_preserves_full_snapshot_and_attribution", func(t *testing.T) {
		dir := t.TempDir()
		full := makeMinimalRequestReport(reqID, "", "", "2026-12-14T12:00:00Z", 9, 9000)
		full.Window.From, full.Window.To = nil, nil
		post := makeMinimalRequestReport(reqID, "2026-12-14T11:05:00Z", "", "2026-12-14T12:05:00Z", 3, 3000)
		post.Window.To = nil
		writeJSONFile(t, filepath.Join(dir, "full.json"), full)
		writeJSONFile(t, filepath.Join(dir, "post.json"), post)
		writeJSONFile(t, filepath.Join(dir, "rev.json"), store.RequestPage{Items: []json.RawMessage{rev1Raw}, NextAfter: 0})

		rep := loadAndAnalyzeDir(t, dir)
		if !hasWarningCode(rep.Warnings, "scope_overlap") {
			t.Fatalf("expected scope_overlap warning, got %+v", rep.Warnings)
		}
		if rep.Totals.Usage.ACPTurns != 9 || *rep.Totals.Usage.TotalTokens.Total != 9000 {
			t.Fatalf("full snapshot base lost on straddling --from slice: turns=%d total=%+v", rep.Totals.Usage.ACPTurns, rep.Totals.Usage.TotalTokens)
		}
		rw := rep.Requests[0].ReworkAttribution.ReworkWindowSliceUsage
		if rw == nil || rw.ACPTurns != 3 || *rw.TotalTokens.Total != 3000 {
			t.Fatalf("post-round-1 attribution dropped on straddle: %+v", rep.Requests[0].ReworkAttribution)
		}
	})

	t.Run("disjoint_continuation_with_contained_subwindow", func(t *testing.T) {
		dir := t.TempDir()
		full := makeMinimalRequestReport(reqID, "", "", "2026-12-14T11:10:00Z", 4, 4000)
		full.Window.From, full.Window.To = nil, nil
		sub := makeMinimalRequestReport(reqID, "2026-12-14T11:05:00Z", "2026-12-14T11:10:00Z", "2026-12-14T11:10:00Z", 1, 1000)
		after := makeMinimalRequestReport(reqID, "2026-12-14T11:10:00Z", "2026-12-14T11:30:00Z", "2026-12-14T12:00:00Z", 2, 2000)
		writeJSONFile(t, filepath.Join(dir, "full.json"), full)
		writeJSONFile(t, filepath.Join(dir, "sub.json"), sub)
		writeJSONFile(t, filepath.Join(dir, "after.json"), after)
		writeJSONFile(t, filepath.Join(dir, "rev.json"), store.RequestPage{Items: []json.RawMessage{rev1Raw}, NextAfter: 0})

		rep := loadAndAnalyzeDir(t, dir)
		if rep.Totals.Usage.ACPTurns != 6 || *rep.Totals.Usage.TotalTokens.Total != 6000 {
			t.Fatalf("expected full(4)+after(2)=6 turns without double-counting sub(1), got turns=%d total=%+v", rep.Totals.Usage.ACPTurns, rep.Totals.Usage.TotalTokens)
		}
		rw := rep.Requests[0].ReworkAttribution.ReworkWindowSliceUsage
		if rw == nil || rw.ACPTurns != 3 {
			t.Fatalf("expected disjoint sub(1)+after(2)=3 post-round-1 turns, got %+v", rw)
		}
	})

	t.Run("contiguous_before_after_partition_supersedes_full", func(t *testing.T) {
		dir := t.TempDir()
		full := makeMinimalRequestReport(reqID, "", "", "2026-12-14T11:30:00Z", 4, 4000)
		full.Window.From, full.Window.To = nil, nil
		before := makeMinimalRequestReport(reqID, "", "2026-12-14T11:05:00Z", "2026-12-14T12:00:00Z", 2, 2000)
		before.Window.From = nil
		after := makeMinimalRequestReport(reqID, "2026-12-14T11:05:00Z", "", "2026-12-14T12:00:00Z", 3, 3000)
		after.Window.To = nil
		writeJSONFile(t, filepath.Join(dir, "full.json"), full)
		writeJSONFile(t, filepath.Join(dir, "before.json"), before)
		writeJSONFile(t, filepath.Join(dir, "after.json"), after)
		writeJSONFile(t, filepath.Join(dir, "rev.json"), store.RequestPage{Items: []json.RawMessage{rev1Raw}, NextAfter: 0})

		rep := loadAndAnalyzeDir(t, dir)
		if rep.Totals.Usage.ACPTurns != 5 || *rep.Totals.Usage.TotalTokens.Total != 5000 {
			t.Fatalf("expected contiguous before(2)+after(3)=5 turns without double-counting full, got turns=%d total=%+v", rep.Totals.Usage.ACPTurns, rep.Totals.Usage.TotalTokens)
		}
		rw := rep.Requests[0].ReworkAttribution.ReworkWindowSliceUsage
		if rw == nil || rw.ACPTurns != 3 {
			t.Fatalf("expected after slice(3) for post-round-1 attribution, got %+v", rw)
		}
	})
}

// TestRound3PerRequestModelEffortDisjointMerge covers bugs+impl-2:
// adjacent disjoint slices of ONE request merge matching agent/model groups via
// mergeEffort(..., true) so WallClockActiveMS adds cleanly and straddling turn
// counts are nulled instead of doubled.
func TestRound3PerRequestModelEffortDisjointMerge(t *testing.T) {
	dir := t.TempDir()
	reqID := "61616161-1111-4111-8111-111111111111"
	key := store.AgentGroupKey{
		Role: "developer", Adapter: strPtr("agy"), ProfileKey: strPtr("prof-dev"), ConfiguredModel: strPtr("model-a"),
	}

	s1 := makeMinimalRequestReport(reqID, "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", 1, 1000)
	s1.Agents = []store.AgentGroupStats{{
		Key: key,
		Effort: store.EffortMetric{
			ClaimedTurns: 1, OverlappingTurns: 1, KnownDurationTurns: 1, PromptKnownTurns: 1,
			TotalMS: int64Ptr(30000), PromptMS: int64Ptr(30000), WallClockActiveMS: int64Ptr(30000),
		},
		Usage: store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(1000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}
	s2 := makeMinimalRequestReport(reqID, "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", "2026-12-14T12:00:00Z", 0, 0)
	s2.Agents = []store.AgentGroupStats{{
		Key: key,
		Effort: store.EffortMetric{
			ClaimedTurns: 0, OverlappingTurns: 1, KnownDurationTurns: 1, PromptKnownTurns: 1,
			TotalMS: int64Ptr(30000), PromptMS: int64Ptr(30000), WallClockActiveMS: int64Ptr(30000),
		},
		Usage: store.UsageMetrics{ACPTurns: 0, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}
	writeJSONFile(t, filepath.Join(dir, "s1.json"), s1)
	writeJSONFile(t, filepath.Join(dir, "s2.json"), s2)

	rep := loadAndAnalyzeDir(t, dir)
	if len(rep.Models) != 1 {
		t.Fatalf("expected 1 merged model group, got %d", len(rep.Models))
	}
	eff := rep.Models[0].Effort
	if eff.ClaimedTurns != 1 || eff.TotalMS == nil || *eff.TotalMS != 60000 || eff.WallClockActiveMS == nil || *eff.WallClockActiveMS != 60000 {
		t.Fatalf("expected model effort claimed=1 total=60000 wall=60000, got %+v", eff)
	}
	if !eff.NonAdditiveTurnCountsUnknown || eff.OverlappingTurns != nil || eff.KnownDurationTurns != nil {
		t.Fatalf("straddle-sensitive model turn counts must be nil across same-request disjoint slices: %+v", eff)
	}
}

// TestRound3TaskOnlyAndMixedCoordinatorScopeAndIncompleteReturns covers bugs+impl-3
// and adversarial-3 across pure stats_task_only and mixed stats_request + stats_task_only.
func TestRound3TaskOnlyAndMixedCoordinatorScopeAndIncompleteReturns(t *testing.T) {
	cardReport := store.CardMetricsReport{
		ProjectID: "11111111-1111-4111-8111-111111111111",
		RequestID: "62626262-1111-4111-8111-111111111111",
		CardID:    "62626262-aaaa-4111-8111-111111111111",
		Window:    store.MetricsWindow{AsOf: "2026-12-14T12:00:00Z"},
		Flow:      store.CardFlow{State: "done", DependsOn: []string{}},
		Quality:   store.CardQualityMetrics{ReviewSubmissions: 1, ReworkReturns: 0, FirstPassAccepted: boolPtr(true)},
		Usage: store.UsageMetrics{
			ACPTurns:    2,
			TotalTokens: store.UsageCounter{Total: int64Ptr(250000), ReportedTurns: 2, TotalTurns: 2},
			Cost:        store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}},
		},
	}

	t.Run("pure_task_only_coordinator_null_and_returns_incomplete", func(t *testing.T) {
		checkPureTaskOnly(t, cardReport)
	})
	t.Run("mixed_request_and_task_only_partial_coordinator_and_returns", func(t *testing.T) {
		checkMixedRequestAndTaskOnly(t, cardReport)
	})
}

func checkPureTaskOnly(t *testing.T, cardReport store.CardMetricsReport) {
	t.Helper()
	dir := t.TempDir()
	writeJSONFile(t, filepath.Join(dir, "task.json"), cardReport)
	rep := loadAndAnalyzeDir(t, dir)
	if rep.Scope.UsageSourceScope != "task_only" || rep.Totals.CoordinatorScopeMissing != 1 || rep.Totals.UsageComplete || rep.Totals.CardReturnsComplete {
		t.Fatalf("unexpected task_only scope/completeness: scope=%q totals=%+v", rep.Scope.UsageSourceScope, rep.Totals)
	}
	if rep.Requests[0].CardReturnsComplete || rep.Requests[0].Coordinator.UsageKnown || rep.Requests[0].Coordinator.Usage != nil {
		t.Fatalf("task_only request must keep coordinator nil and card_returns_complete=false: %+v", rep.Requests[0])
	}
	if rep.Roles[1].UsageComplete {
		t.Error("one card does not prove complete developer coverage")
	}
	coord := rep.Roles[0]
	if coord.Role != "coordinator" || coord.UsageKnown || coord.Usage != nil || coord.ACPTurns != nil {
		t.Fatalf("task_only coordinator role must be unknown/nil: %+v", coord)
	}
	assertOutputsContainAndExclude(t, rep,
		[]string{"область координатора отсутствует", "наблюдаемо 0 (неполн.)"},
		[]string{"координатор: ходы=0", "координатор — 0 ходов"},
	)
	rawJSON, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `"usage_source_scope": "task_only"`) || !strings.Contains(string(rawJSON), `"card_returns_complete": false`) {
		t.Fatalf("task_only JSON missing scope/completeness flags:\n%s", string(rawJSON))
	}
	cardReport.CardID = "62626262-3333-4333-8111-111111111111"
	cardReport.Window.From = strPtr("2026-12-14T11:00:00Z")
	writeJSONFile(t, filepath.Join(dir, "bounded.json"), cardReport)
	mixed := loadAndAnalyzeDir(t, dir)
	if !mixed.Scope.MixedWindows || !hasWarningCode(mixed.Warnings, "mixed_windows") || mixed.Requests[0].Window != nil {
		t.Error("mixed card windows silently unified")
	}
}

func checkMixedRequestAndTaskOnly(t *testing.T, cardReport store.CardMetricsReport) {
	t.Helper()
	dir := t.TempDir()
	reqA := makeMinimalRequestReport("62626262-2222-4111-8111-111111111111", "", "", "2026-12-14T12:00:00Z", 4, 400000)
	reqA.Window.From, reqA.Window.To = nil, nil
	reqA.Agents = []store.AgentGroupStats{
		{Key: store.AgentGroupKey{Role: "coordinator"}, Usage: store.UsageMetrics{ACPTurns: 3, TotalTokens: store.UsageCounter{Total: int64Ptr(100000), ReportedTurns: 3, TotalTurns: 3}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}}},
		{Key: store.AgentGroupKey{Role: "developer"}, Usage: store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(300000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}}},
	}
	writeJSONFile(t, filepath.Join(dir, "req-a.json"), reqA)
	writeJSONFile(t, filepath.Join(dir, "task-b.json"), cardReport)

	rep := loadAndAnalyzeDir(t, dir)
	if rep.Scope.UsageSourceScope != "requests" || rep.Totals.CoordinatorScopeMissing != 1 || rep.Totals.UsageComplete || rep.Totals.CardReturnsComplete {
		t.Fatalf("mixed sample must mark partial coordinator and incomplete returns: scope=%q totals=%+v", rep.Scope.UsageSourceScope, rep.Totals)
	}
	if rep.Roles[1].UsageComplete {
		t.Error("one card does not prove complete developer coverage")
	}
	coord := rep.Roles[0]
	if !coord.UsageKnown || coord.UsageComplete || coord.UsageKnownRequests != 1 || coord.ACPTurns == nil || *coord.ACPTurns != 3 || coord.TurnShare != nil {
		t.Fatalf("mixed coordinator role mismatch: %+v", coord)
	}
	assertOutputsContainAndExclude(t, rep,
		[]string{"1 из 2 запросов", "stats task"},
		[]string{"координатор — 0 ходов"},
	)
	examples := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/full-telemetry")
	files := []string{filepath.Join(dir, "task-b.json"), filepath.Join(examples, "stats-request-b-rework.json")}
	for _, want := range [][]string{
		{"координатор — 0 из 2 запросов", "разработчик — 1 из 2 запросов", "ходов ACP — 2 (по 1 из 2 запросов)", "ходов ACP — 3", "ходов с разбивкой — 2"},
		{"координатор — 1 из 3 запросов", "разработчик — 2 из 3 запросов", "ходов ACP — 5 (по 2 из 3 запросов)", "ходов ACP — 4", "ходов с разбивкой — 3"},
	} {
		mixed := loadAndAnalyzeFiles(t, files...)
		obs := strings.Join(mixed.Observations, " ")
		for _, part := range append(want, "stats task") {
			if !strings.Contains(obs, part) {
				t.Errorf("missing %q for %d files", part, len(files))
			}
		}
		files = append(files, filepath.Join(examples, "stats-request-a.json"))
	}
}

// TestRound3SummaryFiveRoundsWithStaleTerminatedList covers adversarial-4:
// a summary of 5 rounds paired with a stale [r1], next_after=0 list keeps 5
// (never downgrading to 1 or entering the 1-round closed cohort) and marks details incomplete.
func TestRound3SummaryFiveRoundsWithStaleTerminatedList(t *testing.T) {
	dir := t.TempDir()
	reqID := "63636363-1111-4111-8111-111111111111"
	rev1Raw := makeFailedRound1Raw(t, reqID, "2026-12-14T11:05:00Z")
	writeJSONFile(t, filepath.Join(dir, "stale-reviews.json"), store.RequestPage{Items: []json.RawMessage{rev1Raw}, NextAfter: 0})

	bundle := efficiency.Bundle{
		Schema: "artel_efficiency_bundle_v1",
		Requests: []efficiency.BundleRequestEntry{
			{
				Label:   "Пятирандовый запрос",
				Outcome: "закрыт",
				Reviews: []string{"stale-reviews.json"},
				SummaryFallback: &efficiency.SummaryRequestInput{
					Label: "Пятирандовый запрос", Outcome: "закрыт", RevmuxRounds: 5, CardReturns: 2,
					Coordinator: efficiency.SummaryRoleInput{ACPTurns: 5, TotalTokens: int64Ptr(50000)},
					Developer:   efficiency.SummaryRoleInput{ACPTurns: 5, TotalTokens: int64Ptr(150000)},
				},
			},
			{
				Label:   "Заблокированный запрос",
				Outcome: "блокировка",
				SummaryFallback: &efficiency.SummaryRequestInput{
					Label: "Заблокированный запрос", Outcome: "блокировка", RevmuxRounds: 5, CardReturns: 3,
					Coordinator: efficiency.SummaryRoleInput{ACPTurns: 8, TotalTokens: int64Ptr(80000)},
					Developer:   efficiency.SummaryRoleInput{ACPTurns: 7, TotalTokens: int64Ptr(200000)},
				},
			},
		},
	}
	writeJSONFile(t, filepath.Join(dir, "bundle.json"), bundle)

	rep := loadAndAnalyzeDir(t, dir)
	if !hasWarningCode(rep.Warnings, "summary_review_count_mismatch") {
		t.Fatalf("expected summary_review_count_mismatch warning, got %+v", rep.Warnings)
	}
	rv := rep.Requests[0].Reviews
	if rv.RoundsRecorded == nil || *rv.RoundsRecorded != 5 || rv.DetailsComplete || rv.RoundsComplete {
		t.Fatalf("stale [r1] next_after=0 must not overwrite summary 5 rounds or look complete: %+v", rv)
	}
	if rep.CohortCompare != nil {
		t.Fatalf("discrepant 5-round request must never enter 1-round closed cohort: %+v", rep.CohortCompare)
	}
}

// TestRound3BundleSameLabelDifferentReviewUUIDs covers adversarial-5:
// two bundle entries sharing a label but linked to different review UUIDs keep both summaries.
func TestRound3BundleSameLabelDifferentReviewUUIDs(t *testing.T) {
	dir := t.TempDir()
	rev1Raw := makeFailedRound1Raw(t, "64646464-1111-4111-8111-111111111111", "2026-12-14T11:05:00Z")
	rev2Raw := makeFailedRound1Raw(t, "64646464-2222-4111-8111-111111111111", "2026-12-14T12:05:00Z")
	writeJSONFile(t, filepath.Join(dir, "rev1.json"), store.RequestPage{Items: []json.RawMessage{rev1Raw}, NextAfter: 0})
	writeJSONFile(t, filepath.Join(dir, "rev2.json"), store.RequestPage{Items: []json.RawMessage{rev2Raw}, NextAfter: 0})

	bundle := efficiency.Bundle{
		Schema: "artel_efficiency_bundle_v1",
		Requests: []efficiency.BundleRequestEntry{
			{
				Label: "Повторная задача", Reviews: []string{"rev1.json"},
				SummaryFallback: &efficiency.SummaryRequestInput{
					Label: "Повторная задача", Outcome: "закрыт", RevmuxRounds: 1, CardReturns: 0,
					Coordinator: efficiency.SummaryRoleInput{ACPTurns: 2, TotalTokens: int64Ptr(10000)},
					Developer:   efficiency.SummaryRoleInput{ACPTurns: 1, TotalTokens: int64Ptr(40000)},
				},
			},
			{
				Label: "Повторная задача", Reviews: []string{"rev2.json"},
				SummaryFallback: &efficiency.SummaryRequestInput{
					Label: "Повторная задача", Outcome: "закрыт", RevmuxRounds: 1, CardReturns: 1,
					Coordinator: efficiency.SummaryRoleInput{ACPTurns: 3, TotalTokens: int64Ptr(20000)},
					Developer:   efficiency.SummaryRoleInput{ACPTurns: 2, TotalTokens: int64Ptr(60000)},
				},
			},
		},
	}
	writeJSONFile(t, filepath.Join(dir, "bundle.json"), bundle)

	rep := loadAndAnalyzeDir(t, dir)
	if len(rep.Requests) != 2 || rep.Totals.Usage.ACPTurns != 8 || *rep.Totals.Usage.TotalTokens.Total != 130000 {
		t.Fatalf("same-label bundle entries with distinct review UUIDs lost metrics: reqs=%d turns=%d total=%+v", len(rep.Requests), rep.Totals.Usage.ACPTurns, rep.Totals.Usage.TotalTokens)
	}
	if hasWarningCode(rep.Warnings, "duplicate_summary_input") || hasWarningCode(rep.Warnings, "duplicate_summary_conflict") {
		t.Fatalf("distinct request UUIDs must not trigger summary dedup warning: %+v", rep.Warnings)
	}

	// An unlinked copy cannot identify which of two identical requests it describes.
	bundle.Requests[1].SummaryFallback = bundle.Requests[0].SummaryFallback
	bundle.SummaryRows = []efficiency.SummaryRequestInput{*bundle.Requests[0].SummaryFallback}
	writeJSONFile(t, filepath.Join(dir, "bundle.json"), bundle)
	rep = loadAndAnalyzeDir(t, dir)
	if len(rep.Requests) != 2 || rep.Totals.Usage.ACPTurns != 6 || !hasWarningCode(rep.Warnings, "ambiguous_summary_input") {
		t.Fatalf("ambiguous row must not create a third request: %+v", rep.Warnings)
	}
	if rs := rep.ReviewSummary; !rs.DetailsComplete || rs.FailedRounds == nil || *rs.FailedRounds != 2 || rs.PassedRounds == nil || *rs.PassedRounds != 0 {
		t.Fatalf("complete review outcomes: %+v", rs)
	}
}

// TestRound3CohortPartialReviewsAndReturnsCoverage covers adversarial-6:
// a blocked request with no review history in MultiRoundBlocked exposes nil
// RevmuxRounds (never 0) across JSON, tables, and observations.
func TestRound3CohortPartialReviewsAndReturnsCoverage(t *testing.T) {
	dir := t.TempDir()
	reqA := makeMinimalRequestReport("65656565-1111-4111-8111-111111111111", "", "", "2026-12-14T11:00:00Z", 4, 400000)
	reqA.Window.From, reqA.Window.To = nil, nil
	reqA.Flow.State = "done"

	revA := domain.RequestReview{
		ID: "65656565-aaaa-4111-8111-111111111111", RequestID: reqA.RequestID, Round: 1, Cycle: 1,
		RevmuxTask: "t", RevmuxRun: "r1", Profile: "hybrid", State: domain.RequestReviewPassed,
		GatePassed: true, BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
		RequestedBy: "coordinator", Findings: []domain.RequestReviewFinding{},
		CreatedAt: "2026-12-14T10:50:00Z", StartedAt: "2026-12-14T10:50:05Z", FinishedAt: "2026-12-14T10:55:00Z",
	}
	revARaw, err := json.Marshal(revA)
	if err != nil {
		t.Fatal(err)
	}

	reqB := makeMinimalRequestReport("65656565-2222-4111-8111-111111111111", "", "", "2026-12-14T12:00:00Z", 6, 900000)
	reqB.Window.From, reqB.Window.To = nil, nil
	reqB.Flow.State = "in_progress"
	reqB.Quality.ReworkReturns = 2
	reqB.Live.Counts.BlockedRequests = 1

	writeJSONFile(t, filepath.Join(dir, "req-a.json"), reqA)
	writeJSONFile(t, filepath.Join(dir, "rev-a.json"), store.RequestPage{Items: []json.RawMessage{revARaw}, NextAfter: 0})
	writeJSONFile(t, filepath.Join(dir, "req-b.json"), reqB)

	rep := loadAndAnalyzeDir(t, dir)
	if rep.CohortCompare == nil {
		t.Fatalf("expected cohort comparison between closed 1-round A and blocked B")
	}
	cm := rep.CohortCompare.MultiRoundBlocked
	if cm.RevmuxRounds != nil || cm.RevmuxRoundsKnown != 0 || cm.RevmuxRoundsComplete {
		t.Fatalf("blocked cohort without review history must expose nil revmux_rounds: %+v", cm)
	}
	assertOutputsContainAndExclude(t, rep,
		[]string{"раундов revmux: нет данных", "нет данных"},
		[]string{"0 раундов revmux", "раундов=0"},
	)
	rawJSON, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `"revmux_rounds": null`) {
		t.Fatalf("cohort JSON must emit null revmux_rounds:\n%s", string(rawJSON))
	}
}

// TestRound3TransitionPaginationIncompletePerCard covers minor adversarial-7:
// unclosed next_after>0 on card_transitions marks TransitionsIncomplete even when
// observed ReturnTransitions is 0, and clears once the continuation page arrives.
func TestRound3TransitionPaginationIncompletePerCard(t *testing.T) {
	reqID := "66666666-1111-4111-8111-111111111111"
	cardID := "66666666-aaaa-4111-8111-111111111111"
	tr1Raw, err := json.Marshal(domain.CardTransition{
		RequestID: reqID, CardID: cardID, From: "planned", To: "development", Version: 2, Author: "dev", CreatedAt: "2026-12-14T10:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	tr2Raw, err := json.Marshal(domain.CardTransition{
		RequestID: reqID, CardID: cardID, From: "development", To: "review", Version: 3, Author: "dev", CreatedAt: "2026-12-14T10:15:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	tr3Raw, err := json.Marshal(domain.CardTransition{
		RequestID: reqID, CardID: cardID, From: "review", To: "development", Version: 4, Author: "coord", CreatedAt: "2026-12-14T10:30:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}

	dir1 := t.TempDir()
	writeJSONFile(t, filepath.Join(dir1, "tr-p1.json"), store.RequestPage{Items: []json.RawMessage{tr1Raw}, NextAfter: 1})
	rep1 := loadAndAnalyzeDir(t, dir1)
	if !rep1.Requests[0].TransitionsIncomplete || rep1.Requests[0].ReturnTransitions != 0 || !hasWarningCode(rep1.Warnings, "incomplete_transition_pagination") {
		t.Fatalf("unclosed transition pagination not flagged: req=%+v warnings=%+v", rep1.Requests[0], rep1.Warnings)
	}
	if !strings.Contains(efficiency.FormatText(rep1), "история переходов неполная") {
		t.Fatalf("text output missing incomplete transition history note")
	}

	dir2 := t.TempDir()
	writeJSONFile(t, filepath.Join(dir2, "tr-p1.json"), store.RequestPage{Items: []json.RawMessage{tr1Raw, tr2Raw}, NextAfter: 2})
	writeJSONFile(t, filepath.Join(dir2, "tr-p2.json"), store.RequestPage{Items: []json.RawMessage{tr3Raw}, NextAfter: 0})
	rep2 := loadAndAnalyzeDir(t, dir2)
	if rep2.Requests[0].TransitionsIncomplete || rep2.Requests[0].ReturnTransitions != 1 || hasWarningCode(rep2.Warnings, "incomplete_transition_pagination") {
		t.Fatalf("complete 2-page transition chain falsely flagged: req=%+v warnings=%+v", rep2.Requests[0], rep2.Warnings)
	}
}
