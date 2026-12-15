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

// TestRound2SummaryFiveRoundsWithSingleReviewDetail covers bugs+impl-1:
// a summary with 5 rounds linked to a single round-1 review detail must retain
// 5 rounds (never collapse to 1) and mark DetailsComplete=false.
func TestRound2SummaryFiveRoundsWithSingleReviewDetail(t *testing.T) {
	dir := t.TempDir()
	reqID := "10101010-1111-4111-8111-111111111111"
	rev1 := domain.RequestReview{
		ID: "10101010-aaaa-4111-8111-111111111111", RequestID: reqID, Round: 1, Cycle: 1,
		RevmuxTask: "t", RevmuxRun: "r1", Profile: "hybrid", State: domain.RequestReviewFailed,
		BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
		RequestedBy: "coordinator", GatingCount: 1, Findings: []domain.RequestReviewFinding{},
		CreatedAt: "2026-12-14T10:00:00Z", StartedAt: "2026-12-14T10:00:05Z", FinishedAt: "2026-12-14T10:05:00Z",
	}
	writeJSONFile(t, filepath.Join(dir, "rev1-detail.json"), rev1)
	bundle := efficiency.Bundle{
		Schema: efficiency.BundleSchemaVersion,
		Requests: []efficiency.BundleRequestEntry{{
			Label:   "Blocked Five Rounds",
			Outcome: "блокировка",
			Reviews: []string{"rev1-detail.json"},
			SummaryFallback: &efficiency.SummaryRequestInput{
				Label:        "Blocked Five Rounds",
				Outcome:      "блокировка",
				RevmuxRounds: 5,
				CardReturns:  3,
				Coordinator:  efficiency.SummaryRoleInput{ACPTurns: 10, TotalTokens: int64Ptr(10000)},
				Developer:    efficiency.SummaryRoleInput{ACPTurns: 5, TotalTokens: int64Ptr(50000)},
			},
		}},
	}
	writeJSONFile(t, filepath.Join(dir, "bundle.json"), bundle)

	rep := loadAndAnalyzeDir(t, dir)
	if len(rep.Requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(rep.Requests))
	}
	rv := rep.Requests[0].Reviews
	if rs := rep.ReviewSummary; rs.DetailsComplete || rs.DetailedRoundCount != 1 || rs.Observed.FailedRounds != 1 {
		t.Fatalf("partial review coverage: %+v", rs)
	}
	for _, view := range []any{rep.ReviewSummary, rep.Requests[0].Reviews} {
		assertNullFields(t, view, "passed_rounds", "failed_rounds", "retry_rounds", "total_gating_findings")
	}
	if strings.Contains(efficiency.FormatText(rep), "passed=0") {
		t.Error("missing review details treated as measured outcomes")
	}
	if rv.RoundsRecorded == nil || *rv.RoundsRecorded != 5 || !rv.RoundsComplete || rv.DetailsComplete || len(rv.DetailedRounds) != 1 {
		t.Fatalf("summary 5 rounds + single detail corrupted: %+v", rv)
	}
}

// TestRound2SameCardStageMergeAndReopenClear covers bugs+impl-2 and adversarial-7:
// one card across 2 disjoint windows counts at most once (known=1 or unknown=1
// with nil TotalMS), and a done -> development reopen clears stale lead_time_ms
// and first_pass_accepted to nil.
func TestRound2SameCardStageMergeAndReopenClear(t *testing.T) {
	dir := t.TempDir()
	reqID := "20202020-1111-4111-8111-111111111111"
	cardID := "20202020-aaaa-4111-8111-111111111111"

	s1 := makeMinimalRequestReport(reqID, "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", 2, 2000)
	s1.Cards = []store.RequestCardSummary{{
		CardID: cardID, State: "done", DependsOn: []string{}, LeadTimeMS: int64Ptr(600000),
		StageTime: map[string]store.StageTimeMetric{
			"planned":      {TotalMS: int64Ptr(10000), KnownCards: 1, UnknownCards: 0},
			"development":  {TotalMS: int64Ptr(50000), KnownCards: 1, UnknownCards: 0},
			"review":       {TotalMS: int64Ptr(20000), KnownCards: 1, UnknownCards: 0},
			"testing":      {TotalMS: int64Ptr(0), KnownCards: 0, UnknownCards: 0},
			"pull_request": {TotalMS: int64Ptr(0), KnownCards: 0, UnknownCards: 0},
			"release":      {TotalMS: int64Ptr(0), KnownCards: 0, UnknownCards: 0},
		},
		QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: int64Ptr(10000), KnownCards: 1},
		DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: int64Ptr(0), KnownCards: 0},
		Quality:                store.CardQualityMetrics{ReviewSubmissions: 1, FirstPassAccepted: boolPtr(true)},
		Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(1000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}

	// Slice 2 reopens the card (done -> development), clearing lead_time_ms and first_pass_accepted to nil,
	// and has unknown planned duration.
	s2 := makeMinimalRequestReport(reqID, "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", "2026-12-14T12:00:00Z", 1, 1000)
	s2.Cards = []store.RequestCardSummary{{
		CardID: cardID, State: "development", DependsOn: []string{}, LeadTimeMS: nil,
		StageTime: map[string]store.StageTimeMetric{
			"planned":      {TotalMS: nil, KnownCards: 0, UnknownCards: 1},
			"development":  {TotalMS: int64Ptr(40000), KnownCards: 1, UnknownCards: 0},
			"review":       {TotalMS: int64Ptr(0), KnownCards: 0, UnknownCards: 0},
			"testing":      {TotalMS: int64Ptr(0), KnownCards: 0, UnknownCards: 0},
			"pull_request": {TotalMS: int64Ptr(0), KnownCards: 0, UnknownCards: 0},
			"release":      {TotalMS: int64Ptr(0), KnownCards: 0, UnknownCards: 0},
		},
		QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: nil, KnownCards: 0, UnknownCards: 1},
		DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: int64Ptr(0), KnownCards: 0},
		Quality:                store.CardQualityMetrics{ReworkReturns: 1, FirstPassAccepted: nil},
		Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(1000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
	}}
	writeJSONFile(t, filepath.Join(dir, "s1.json"), s1)
	writeJSONFile(t, filepath.Join(dir, "s2.json"), s2)

	rep := loadAndAnalyzeDir(t, dir)
	c := rep.Requests[0].Cards[0]
	// Reopen must overwrite stale done fields with nil.
	if c.State != "development" || c.LeadTimeMS != nil || c.FirstPassAccepted != nil {
		t.Fatalf("reopened card retained stale completion fields: state=%q lead=%+v fpa=%+v", c.State, c.LeadTimeMS, c.FirstPassAccepted)
	}
	// Same card in development: KnownCards=1 (not 2!), TotalMS=90000.
	devSt := c.StageTime["development"]
	if devSt.KnownCards != 1 || devSt.UnknownCards != 0 || devSt.TotalMS == nil || *devSt.TotalMS != 90000 {
		t.Fatalf("same-card development stage miscounted: %+v", devSt)
	}
	// Same card in planned: unknown in slice 2 -> UnknownCards=1, KnownCards=0, TotalMS=nil.
	planSt := c.StageTime["planned"]
	if planSt.KnownCards != 0 || planSt.UnknownCards != 1 || planSt.TotalMS != nil {
		t.Fatalf("same-card unknown planned stage not nulled: %+v", planSt)
	}
	// Untouched testing stage -> 0/0 with 0ms.
	testSt := c.StageTime["testing"]
	if testSt.KnownCards != 0 || testSt.UnknownCards != 0 || testSt.TotalMS == nil || *testSt.TotalMS != 0 {
		t.Fatalf("untouched stage should be 0ms / 0/0: %+v", testSt)
	}
}

// TestRound2ProjectOrAgentsPlusReviewsOnlyFallback covers adversarial-2:
// stats-project.json + reviews-b.json (and stats-agents.json + reviews-b.json)
// must preserve project/agent usage, roles, and models while aggregating reviews independently.
func TestRound2ProjectOrAgentsPlusReviewsOnlyFallback(t *testing.T) {
	fullDir := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/full-telemetry")
	revFile := filepath.Join(fullDir, "reviews-b.json")

	for _, tc := range []struct {
		name      string
		usageFile string
		wantScope string
	}{
		{"project+reviews", filepath.Join(fullDir, "stats-project.json"), "project_fallback"},
		{"agents+reviews", filepath.Join(fullDir, "stats-agents.json"), "agent_slice_fallback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{tc.usageFile, revFile}})
			if err != nil {
				t.Fatal(err)
			}
			rep, err := efficiency.Analyze(ds)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Scope.UsageSourceScope != tc.wantScope {
				t.Fatalf("expected usage_source_scope=%q, got %q", tc.wantScope, rep.Scope.UsageSourceScope)
			}
			if rep.Totals.Usage.ACPTurns != 13 || *rep.Totals.Usage.TotalTokens.Total != 12030000 {
				t.Fatalf("usage lost when combined with reviews_only: turns=%d total=%+v", rep.Totals.Usage.ACPTurns, rep.Totals.Usage.TotalTokens)
			}
			if len(rep.Roles) != 2 || len(rep.Models) != 2 {
				t.Fatalf("roles/models lost: roles=%d models=%d", len(rep.Roles), len(rep.Models))
			}
			if rep.ReviewSummary.TotalRounds == nil || *rep.ReviewSummary.TotalRounds != 2 {
				t.Fatalf("reviews not aggregated independently: %+v", rep.ReviewSummary)
			}
			if rep.Totals.CardReturns != nil || rep.Totals.CardReturnsKnown != 0 || rep.Totals.CardReturnsComplete {
				t.Fatalf("project/agents + reviews_only must keep card_returns unknown (nil), got %+v", rep.Totals)
			}
		})
	}
}

// TestRound2PaginationStaleVsFreshAndRealChain covers adversarial-3.
func TestRound2PaginationStaleVsFreshAndRealChain(t *testing.T) {
	reqID := "30303030-1111-4111-8111-111111111111"
	makeRev := func(id string, round int) json.RawMessage {
		raw, err := json.Marshal(domain.RequestReview{
			ID: id, RequestID: reqID, Round: round, Cycle: round,
			RevmuxTask: "t", RevmuxRun: "r", Profile: "hybrid", State: domain.RequestReviewFailed,
			BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
			RequestedBy: "coordinator", GatingCount: 1, Findings: []domain.RequestReviewFinding{},
			CreatedAt: "2026-12-14T10:00:00Z", StartedAt: "2026-12-14T10:00:05Z", FinishedAt: "2026-12-14T10:05:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	r1 := makeRev("30303030-aaaa-4111-8111-111111111111", 1)
	r2 := makeRev("30303030-bbbb-4111-8111-111111111111", 2)
	r3 := makeRev("30303030-cccc-4111-8111-111111111111", 3)

	// 1. Stale page ([r1], next_after=0) + fresher page ([r1], next_after=5) -> MUST be unclosed!
	staleDir := t.TempDir()
	writeJSONFile(t, filepath.Join(staleDir, "p_stale.json"), store.RequestPage{Items: []json.RawMessage{r1}, NextAfter: 0})
	writeJSONFile(t, filepath.Join(staleDir, "p_fresh.json"), store.RequestPage{Items: []json.RawMessage{r1}, NextAfter: 5})
	repStale := loadAndAnalyzeDir(t, staleDir)
	if !repStale.Requests[0].Reviews.PaginationIncomplete || repStale.Requests[0].Reviews.RoundsComplete || repStale.Requests[0].Reviews.DetailsComplete {
		t.Fatalf("stale next_after=0 falsely closed fresher next_after>0 page: %+v", repStale.Requests[0].Reviews)
	}

	// 2. Real 2-page chain ([r1, r2], next_after=2) + ([r3], next_after=0) -> MUST be complete!
	chainDir := t.TempDir()
	writeJSONFile(t, filepath.Join(chainDir, "p1.json"), store.RequestPage{Items: []json.RawMessage{r1, r2}, NextAfter: 2})
	writeJSONFile(t, filepath.Join(chainDir, "p2.json"), store.RequestPage{Items: []json.RawMessage{r3}, NextAfter: 0})
	repChain := loadAndAnalyzeDir(t, chainDir)
	rv := repChain.Requests[0].Reviews
	if rv.PaginationIncomplete || !rv.RoundsComplete || !rv.DetailsComplete || rv.RoundsRecorded == nil || *rv.RoundsRecorded != 3 {
		t.Fatalf("valid 2-page review chain was not marked complete: %+v", rv)
	}
	replacement := filepath.Join(staleDir, "p_full.json")
	writeJSONFile(t, replacement, store.RequestPage{Items: []json.RawMessage{r1, r2}})
	if got := loadAndAnalyzeDir(t, staleDir).ReviewSummary; !got.DetailsComplete || got.DetailedRoundCount != 2 {
		t.Errorf("replacement page did not close the list: %+v", got)
	}
	writeJSONFile(t, filepath.Join(staleDir, "r3.json"), r3)
	if got := loadAndAnalyzeDir(t, staleDir).ReviewSummary; got.DetailsComplete || got.FailedRounds != nil {
		t.Errorf("older terminal page certifies newer rounds: %+v", got)
	}
}

// TestRound2UnboundedAsOfGapAndOverlap covers adversarial-4.
func TestRound2UnboundedAsOfGapAndOverlap(t *testing.T) {
	reqID := "40404040-1111-4111-8111-111111111111"
	rev1 := domain.RequestReview{
		ID: "40404040-aaaa-4111-8111-111111111111", RequestID: reqID, Round: 1, Cycle: 1,
		RevmuxTask: "t", RevmuxRun: "r1", Profile: "hybrid", State: domain.RequestReviewFailed,
		BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
		RequestedBy: "coordinator", GatingCount: 1, Findings: []domain.RequestReviewFinding{},
		CreatedAt: "2026-12-14T11:00:00Z", StartedAt: "2026-12-14T11:00:10Z", FinishedAt: "2026-12-14T11:05:00Z",
	}
	rev1Raw, err := json.Marshal(rev1)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Early snapshot (from=nil, to=nil, as_of=11:00, 2 turns, in_progress) + later disjoint rework window [11:05, 11:30) (3 turns, done).
	disjointDir := t.TempDir()
	earlySnap := makeMinimalRequestReport(reqID, "", "", "2026-12-14T11:00:00Z", 2, 2000)
	earlySnap.Window.From, earlySnap.Window.To = nil, nil
	earlySnap.Flow.State = "in_progress"
	laterRework := makeMinimalRequestReport(reqID, "2026-12-14T11:05:00Z", "2026-12-14T11:30:00Z", "2026-12-14T12:00:00Z", 3, 3000)
	laterRework.Flow.State = "done"
	writeJSONFile(t, filepath.Join(disjointDir, "early.json"), earlySnap)
	writeJSONFile(t, filepath.Join(disjointDir, "rework.json"), laterRework)
	writeJSONFile(t, filepath.Join(disjointDir, "rev.json"), store.RequestPage{Items: []json.RawMessage{rev1Raw}, NextAfter: 0})

	repDisj := loadAndAnalyzeDir(t, disjointDir)
	if repDisj.Totals.Usage.ACPTurns != 5 || *repDisj.Totals.Usage.TotalTokens.Total != 5000 {
		t.Fatalf("disjoint early snapshot + later rework window should total 5 turns / 5000 tokens, got turns=%d total=%+v", repDisj.Totals.Usage.ACPTurns, repDisj.Totals.Usage.TotalTokens)
	}
	if repDisj.Requests[0].Outcome != "закрыт" {
		t.Fatalf("expected latest period outcome 'закрыт', got %q", repDisj.Requests[0].Outcome)
	}
	if !hasWarningCode(repDisj.Warnings, "window_gap") {
		t.Fatalf("expected window_gap warning for (11:00..11:05), got %+v", repDisj.Warnings)
	}
	if repDisj.Requests[0].ReworkAttribution.ReworkWindowSliceUsage == nil || repDisj.Requests[0].ReworkAttribution.ReworkWindowSliceUsage.ACPTurns != 3 {
		t.Fatalf("expected post-round-1 window estimate of 3 turns, got %+v", repDisj.Requests[0].ReworkAttribution)
	}

	// 2. Straddling window [10:30, 11:30) crossing earlySnap as_of=11:00 MUST NOT be summed
	// and MUST preserve the full snapshot (2 turns) as base total while keeping the window separately!
	straddleDir := t.TempDir()
	straddleWin := makeMinimalRequestReport(reqID, "2026-12-14T10:30:00Z", "2026-12-14T11:30:00Z", "2026-12-14T12:00:00Z", 4, 4000)
	writeJSONFile(t, filepath.Join(straddleDir, "early.json"), earlySnap)
	writeJSONFile(t, filepath.Join(straddleDir, "straddle.json"), straddleWin)
	repStrad := loadAndAnalyzeDir(t, straddleDir)
	if !hasWarningCode(repStrad.Warnings, "scope_overlap") || repStrad.Totals.Usage.ACPTurns != 2 || len(repStrad.Requests[0].PeriodSlices) != 1 {
		t.Fatalf("straddling window crossing as_of must warn scope_overlap, preserve full snapshot (2 turns), and keep bounded slice: turns=%d slices=%d warnings=%+v", repStrad.Totals.Usage.ACPTurns, len(repStrad.Requests[0].PeriodSlices), repStrad.Warnings)
	}
}

// TestRound2StraddlingEffortAndAutonomyAcrossDisjointSlices covers adversarial-5 and adversarial-6.
func TestRound2StraddlingEffortAndAutonomyAcrossDisjointSlices(t *testing.T) {
	dir := t.TempDir()
	reqID := "50505050-1111-4111-8111-111111111111"

	// Turn 1 runs 10:55..11:05 (straddles 11:00 -> overlapping_turns=1 in BOTH windows, claimed_turns=1 only in slice 1).
	s1 := makeMinimalRequestReport(reqID, "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", 1, 1000)
	s1.Effort.Total = store.EffortMetric{ClaimedTurns: 1, OverlappingTurns: 1, KnownDurationTurns: 1, TotalMS: int64Ptr(300000), WallClockActiveMS: int64Ptr(300000)}
	s1.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 1, OwnerDecisionsOpenAtEnd: 0, OwnerMessages: 1, ConfirmedOperationalRecoveries: 1}

	s2 := makeMinimalRequestReport(reqID, "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", "2026-12-14T12:00:00Z", 1, 1000)
	s2.Effort.Total = store.EffortMetric{ClaimedTurns: 1, OverlappingTurns: 2, KnownDurationTurns: 2, TotalMS: int64Ptr(600000), WallClockActiveMS: int64Ptr(600000)}
	s2.Autonomy = store.RequestAutonomyMetrics{OwnerDecisionsAsked: 0, OwnerDecisionsAnswered: 0, OwnerDecisionsOpenAtEnd: 0, OwnerMessages: 2, OtherOwnerContactMessages: 2, CompletedWithoutRecordedOwnerHelp: boolPtr(false)}

	writeJSONFile(t, filepath.Join(dir, "s1.json"), s1)
	writeJSONFile(t, filepath.Join(dir, "s2.json"), s2)

	rep := loadAndAnalyzeDir(t, dir)
	eff := rep.Requests[0].Effort.Total
	if eff.ClaimedTurns != 2 || *eff.TotalMS != 900000 || *eff.WallClockActiveMS != 900000 {
		t.Fatalf("additive effort fields wrong: %+v", eff)
	}
	if !eff.NonAdditiveTurnCountsUnknown || eff.OverlappingTurns != nil || eff.KnownDurationTurns != nil {
		t.Fatalf("straddle-sensitive turn counts must be nil across disjoint windows: %+v", eff)
	}
	// Per-slice counts must remain intact inside PeriodSlices.
	if len(rep.Requests[0].PeriodSlices) != 2 || *rep.Requests[0].PeriodSlices[0].Effort.Total.OverlappingTurns != 1 || *rep.Requests[0].PeriodSlices[1].Effort.Total.OverlappingTurns != 2 {
		t.Fatalf("per-slice overlapping_turns not preserved: %+v", rep.Requests[0].PeriodSlices)
	}
	// Autonomy period events must sum across disjoint slices while end-of-period state comes from slice 2.
	aut := rep.Requests[0].Autonomy
	if aut.OwnerDecisionsAsked != 1 || aut.OwnerDecisionsAnswered != 1 || aut.OwnerMessages != 3 || aut.ConfirmedOperationalRecoveries != 1 || aut.OtherOwnerContactMessages != 2 {
		t.Fatalf("autonomy events from earlier slice were lost: %+v", aut)
	}
	if aut.CompletedWithoutRecordedOwnerHelp == nil || *aut.CompletedWithoutRecordedOwnerHelp {
		t.Fatalf("expected latest slice completion flag false, got %+v", aut.CompletedWithoutRecordedOwnerHelp)
	}
}

// TestRound2SingleRowRecommendationRationale covers adversarial-8:
// a single 1-round request with 1 card return ("Подготовка ACP") must NOT claim
// that most turns/tokens went to multi-round requests.
func TestRound2SingleRowRecommendationRationale(t *testing.T) {
	psv := "Подготовка ACP | закрыт | 1 | 1 | 4,2228897,2148992 | 2,35095804,34327113\n"
	rows, err := efficiency.ParseSummaryTable(strings.NewReader(psv))
	if err != nil {
		t.Fatal(err)
	}
	ds := &efficiency.Dataset{Artifacts: []efficiency.LoadedArtifact{
		{Kind: "summary_row", Label: rows[0].Label, Summary: &rows[0]},
	}}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Recommendations) == 0 {
		t.Fatalf("expected recommendations")
	}
	rat := rep.Recommendations[0].Rationale
	if strings.Contains(rat, "основная концентрация") || strings.Contains(rat, "основная доля расхода") {
		t.Fatalf("single 1-round row falsely claimed multi-round majority share: %q", rat)
	}
	if !strings.Contains(rat, "возвратов карточек: 1") || !strings.Contains(rat, "не доказаны") {
		t.Fatalf("expected honest observed return + unmeasured rework spend wording, got %q", rat)
	}
	// Verify JSON, text, and markdown all carry the same rationale consistently.
	text := efficiency.FormatText(rep)
	md := efficiency.FormatMarkdown(rep)
	rawJSON, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{text, md, string(rawJSON)} {
		if !strings.Contains(out, "возвратов карточек: 1") {
			t.Fatalf("output missing consistent rationale")
		}
	}
}

// TestRound2UnknownVsZeroAndPartialCoverageExamples verifies the three example
// combinations checked by the coordinator:
//  1. reviews-b.json alone: unknown ACP turns and unknown card returns (never 0)
//  2. stats-request-a.json + reviews-b.json: explicit 1/2 partial coverage for
//     usage, returns, and reviews, and unknown rounds in A's outlier observation
//  3. stats-project.json + reviews-b.json: preserves 13 project turns in its
//     separate project scope while keeping request-level card_returns unknown.
func TestRound2UnknownVsZeroAndPartialCoverageExamples(t *testing.T) {
	fullDir := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/full-telemetry")
	reqA := filepath.Join(fullDir, "stats-request-a.json")
	revB := filepath.Join(fullDir, "reviews-b.json")
	proj := filepath.Join(fullDir, "stats-project.json")

	t.Run("reviews_only_no_false_zeros", func(t *testing.T) {
		checkReviewsOnlyNoFalseZeros(t, revB)
	})
	t.Run("request_a_plus_reviews_b_partial_coverage", func(t *testing.T) {
		checkRequestAPlusReviewsBPartial(t, reqA, revB)
	})
	t.Run("project_plus_reviews_b_separate_scopes_unknown_returns", func(t *testing.T) {
		checkProjectPlusReviewsBSeparateScopes(t, proj, revB)
	})
}

func loadAndAnalyzeFiles(t *testing.T, files ...string) *efficiency.AnalysisReport {
	t.Helper()
	ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: files})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func checkReviewsOnlyNoFalseZeros(t *testing.T, revB string) {
	t.Helper()
	rep := loadAndAnalyzeFiles(t, revB)
	if rep.Totals.UsageKnown || rep.Totals.ACPTurns != nil || rep.Totals.CardReturns != nil || rep.Completeness.TotalTurns != nil {
		t.Fatalf("reviews_only must keep usage/turns/returns unknown (nil): totals=%+v comp=%+v", rep.Totals, rep.Completeness)
	}
	if len(rep.Roles) != 0 || rep.Requests[0].UsageKnown || rep.Requests[0].ACPTurns != nil {
		t.Fatalf("reviews_only must not emit 0-turn roles/request usage: roles=%+v req=%+v", rep.Roles, rep.Requests[0])
	}
	text := efficiency.FormatText(rep)
	md := efficiency.FormatMarkdown(rep)
	rawJSON, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"ходы ACP=0", "ходов ACP=0", "всего ходов ACP: 0", "возвратов=0", "возвратов карточек: 0", "возвраты карточек (0)"} {
		if strings.Contains(text, forbidden) || strings.Contains(md, forbidden) {
			t.Fatalf("reviews_only output falsely reported zero %q:\nTEXT:\n%s\nMD:\n%s", forbidden, text, md)
		}
	}
	for _, want := range []string{`"acp_turns": null`, `"card_returns": null`, `"usage_known": false`} {
		if !strings.Contains(string(rawJSON), want) {
			t.Fatalf("reviews_only JSON missing %s:\n%s", want, string(rawJSON))
		}
	}
}

func checkRequestAPlusReviewsBPartial(t *testing.T, reqA, revB string) {
	t.Helper()
	rep := loadAndAnalyzeFiles(t, reqA, revB)
	tot := rep.Totals
	if !tot.UsageKnown || tot.UsageKnownRequests != 1 || tot.UsageComplete || tot.ACPTurns == nil || *tot.ACPTurns != 4 {
		t.Fatalf("unexpected partial usage totals: %+v", tot)
	}
	if tot.CardReturns == nil || *tot.CardReturns != 0 || tot.CardReturnsKnown != 1 || tot.CardReturnsComplete {
		t.Fatalf("unexpected partial returns totals: %+v", tot)
	}
	if tot.RevmuxRounds == nil || *tot.RevmuxRounds != 2 || tot.RevmuxRoundsKnown != 1 || tot.RevmuxRoundsComplete {
		t.Fatalf("unexpected partial reviews totals: %+v", tot)
	}
	if rep.Requests[0].Reviews.RoundsRecorded != nil || rep.Requests[0].Reviews.RoundsKnown {
		t.Fatalf("request A must have nil/unknown revmux rounds: %+v", rep.Requests[0].Reviews)
	}
	assertOutputsContainAndExclude(t, rep,
		[]string{"1/2 запр.", "охват 1 из 2 запросов", "раундов revmux: нет данных"},
		[]string{"раундов revmux: 0", "всего ходов ACP: 4", "ходы ACP=0"},
	)
}

func checkProjectPlusReviewsBSeparateScopes(t *testing.T, proj, revB string) {
	t.Helper()
	rep := loadAndAnalyzeFiles(t, proj, revB)
	if rep.Scope.UsageSourceScope != "project_fallback" || !rep.Totals.UsageKnown || rep.Totals.ACPTurns == nil || *rep.Totals.ACPTurns != 13 {
		t.Fatalf("project + reviews_b usage mismatch: scope=%q totals=%+v", rep.Scope.UsageSourceScope, rep.Totals)
	}
	if rep.Totals.CardReturns != nil || rep.Totals.CardReturnsKnown != 0 {
		t.Fatalf("project + reviews_b returns must remain unknown: %+v", rep.Totals)
	}
	assertOutputsContainAndExclude(t, rep,
		[]string{"stats project", "13", "возвратов карточек: нет данных"},
		[]string{"возвратов=0", "возвратов карточек: 0", "ходы ACP=0"},
	)
}

func assertOutputsContainAndExclude(t *testing.T, rep *efficiency.AnalysisReport, wants, forbiddens []string) {
	t.Helper()
	for _, out := range []string{efficiency.FormatText(rep), efficiency.FormatMarkdown(rep)} {
		for _, f := range forbiddens {
			if strings.Contains(out, f) {
				t.Fatalf("output falsely contained %q:\n%s", f, out)
			}
		}
		for _, w := range wants {
			if !strings.Contains(out, w) {
				t.Fatalf("output missing %q:\n%s", w, out)
			}
		}
	}
}
