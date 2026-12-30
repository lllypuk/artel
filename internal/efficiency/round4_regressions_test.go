package efficiency_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
)

func makePassedRound1Raw(t *testing.T, reqID string) json.RawMessage {
	t.Helper()
	rev := domain.RequestReview{
		ID: "70707070-aaaa-4111-8111-111111111111", RequestID: reqID, Round: 1, Cycle: 1,
		RevmuxTask: "t", RevmuxRun: "r1", Profile: "hybrid", State: domain.RequestReviewPassed,
		GatePassed: true, BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
		RequestedBy: "coordinator", Findings: []domain.RequestReviewFinding{},
		CreatedAt: "2026-12-14T10:50:00Z", StartedAt: "2026-12-14T10:50:05Z", FinishedAt: "2026-12-14T10:55:00Z",
	}
	raw, err := json.Marshal(rev)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestRound4CohortSharesNilWhenDatasetUsageIncomplete covers bugs+impl-1:
// when Totals.UsageComplete is false (e.g. a third request is reviews_only or
// stats_task_only), CohortStats TurnShare and TotalTokensShare MUST stay nil
// and recommendations/observations must NOT claim dataset-wide majority share.
func TestRound4CohortSharesNilWhenDatasetUsageIncomplete(t *testing.T) {
	checkIncompleteCohortShares(t, "third_reviews_only", false)
	checkIncompleteCohortShares(t, "third_task_only", true)
}

func checkIncompleteCohortShares(t *testing.T, name string, useTaskOnly bool) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		dir := t.TempDir()
		reqA := makeMinimalRequestReport("71717171-1111-4111-8111-111111111111", "", "", "2026-12-14T11:00:00Z", 4, 400000)
		reqA.Window.From, reqA.Window.To = nil, nil
		reqA.Flow.State = "done"

		reqB := makeMinimalRequestReport("71717171-2222-4111-8111-111111111111", "", "", "2026-12-14T12:00:00Z", 6, 600000)
		reqB.Window.From, reqB.Window.To = nil, nil
		reqB.Flow.State = "in_progress"
		reqB.Quality.ReworkReturns = 2
		reqB.Live.Counts.BlockedRequests = 1

		writeJSONFile(t, filepath.Join(dir, "req-a.json"), reqA)
		writeJSONFile(t, filepath.Join(dir, "rev-a.json"), store.RequestPage{Items: []json.RawMessage{makePassedRound1Raw(t, reqA.RequestID)}, NextAfter: 0})
		writeJSONFile(t, filepath.Join(dir, "req-b.json"), reqB)

		if useTaskOnly {
			cardC := store.CardMetricsReport{
				ProjectID: "11111111-1111-4111-8111-111111111111",
				RequestID: "71717171-3333-4111-8111-111111111111",
				CardID:    "71717171-cccc-4111-8111-111111111111",
				Window:    store.MetricsWindow{AsOf: "2026-12-14T12:30:00Z"},
				Flow:      store.CardFlow{State: "done", DependsOn: []string{}},
				Quality:   store.CardQualityMetrics{ReworkReturns: 0},
				Usage:     store.UsageMetrics{ACPTurns: 5, TotalTokens: store.UsageCounter{Total: int64Ptr(500000), ReportedTurns: 5, TotalTurns: 5}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
			}
			writeJSONFile(t, filepath.Join(dir, "task-c.json"), cardC)
		} else {
			revC := makeFailedRound1Raw(t, "71717171-3333-4111-8111-111111111111", "2026-12-14T12:30:00Z")
			writeJSONFile(t, filepath.Join(dir, "rev-c.json"), store.RequestPage{Items: []json.RawMessage{revC}, NextAfter: 0})
		}

		rep := loadAndAnalyzeDir(t, dir)
		if rep.Totals.UsageComplete {
			t.Fatalf("expected Totals.UsageComplete=false")
		}
		if rep.CohortCompare == nil {
			t.Fatalf("expected CohortCompare between closed A and blocked B")
		}
		for _, c := range []efficiency.CohortStats{rep.CohortCompare.SingleRoundClosed, rep.CohortCompare.MultiRoundBlocked} {
			if c.TurnShare != nil || c.TotalTokensShare != nil {
				t.Fatalf("cohort %q must not compute whole-dataset shares when Totals.UsageComplete=false: %+v", c.Name, c)
			}
		}
		assertOutputsContainAndExclude(t, rep,
			[]string{"не рассчитываются"},
			[]string{"60.00% всех", "основная доля расхода"},
		)
	})
}

// TestRound4SummaryVsHighRoundNumberAndUnclosedPage covers bugs+impl-2:
// summary=1 paired with a single detail for round=3 OR an unclosed page [r1]
// with next_after>0 must warn summary_review_count_mismatch, keep the proven
// lower bound, mark both completeness flags false, and stay out of closed-1 cohort.
func TestRound4SummaryVsHighRoundNumberAndUnclosedPage(t *testing.T) {
	t.Run("summary_1_vs_single_detail_round_3", func(t *testing.T) {
		dir := t.TempDir()
		reqID := "72727272-1111-4111-8111-111111111111"
		rev3 := domain.RequestReview{
			ID: "72727272-cccc-4111-8111-111111111111", RequestID: reqID, Round: 3, Cycle: 3,
			RevmuxTask: "t", RevmuxRun: "r3", Profile: "hybrid-final", State: domain.RequestReviewPassed,
			GatePassed: true, BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
			RequestedBy: "coordinator", Findings: []domain.RequestReviewFinding{},
			CreatedAt: "2026-12-14T11:20:00Z", StartedAt: "2026-12-14T11:20:05Z", FinishedAt: "2026-12-14T11:25:00Z",
		}
		writeJSONFile(t, filepath.Join(dir, "rev3.json"), rev3)
		writeSummaryConflictBundle(t, dir, "rev3.json")

		rep := loadAndAnalyzeDir(t, dir)
		if !hasWarningCode(rep.Warnings, "summary_review_count_mismatch") {
			t.Fatalf("expected summary_review_count_mismatch warning, got %+v", rep.Warnings)
		}
		rv := rep.Requests[0].Reviews
		if rv.RoundsRecorded == nil || *rv.RoundsRecorded != 3 || rv.RoundsComplete || rv.DetailsComplete {
			t.Fatalf("summary=1 + round=3 detail must keep proven lower bound 3 with both complete=false: %+v", rv)
		}
		if rep.CohortCompare != nil {
			t.Fatalf("contradictory summary=1 + round=3 must not enter 1-round cohort: %+v", rep.CohortCompare)
		}
	})

	t.Run("summary_1_vs_unclosed_page_next_after_gt_0", func(t *testing.T) {
		dir := t.TempDir()
		reqID := "72727272-2222-4111-8111-111111111111"
		writeJSONFile(t, filepath.Join(dir, "rev-p1.json"), store.RequestPage{Items: []json.RawMessage{makeFailedRound1Raw(t, reqID, "2026-12-14T11:05:00Z")}, NextAfter: 1})
		writeSummaryConflictBundle(t, dir, "rev-p1.json")

		rep := loadAndAnalyzeDir(t, dir)
		if !hasWarningCode(rep.Warnings, "summary_review_count_mismatch") {
			t.Fatalf("expected summary_review_count_mismatch warning, got %+v", rep.Warnings)
		}
		rv := rep.Requests[0].Reviews
		if rv.RoundsComplete || rv.DetailsComplete {
			t.Fatalf("summary=1 + [r1] next_after>0 must set both completeness flags false: %+v", rv)
		}
		if rep.CohortCompare != nil {
			t.Fatalf("unclosed [r1] next_after>0 must not enter 1-round closed cohort: %+v", rep.CohortCompare)
		}
	})
}

func writeSummaryConflictBundle(t *testing.T, dir, revFile string) {
	t.Helper()
	bundle := efficiency.Bundle{
		Schema: "artel_efficiency_bundle_v1",
		Requests: []efficiency.BundleRequestEntry{
			{
				Label: "Спорный запрос", Outcome: "закрыт", Reviews: []string{revFile},
				SummaryFallback: &efficiency.SummaryRequestInput{
					Label: "Спорный запрос", Outcome: "закрыт", RevmuxRounds: 1, CardReturns: 0,
					Coordinator: efficiency.SummaryRoleInput{ACPTurns: 2, TotalTokens: int64Ptr(10000)},
					Developer:   efficiency.SummaryRoleInput{ACPTurns: 2, TotalTokens: int64Ptr(40000)},
				},
			},
			{
				Label: "Блокированный", Outcome: "блокировка",
				SummaryFallback: &efficiency.SummaryRequestInput{
					Label: "Блокированный", Outcome: "блокировка", RevmuxRounds: 5, CardReturns: 2,
					Coordinator: efficiency.SummaryRoleInput{ACPTurns: 5, TotalTokens: int64Ptr(50000)},
					Developer:   efficiency.SummaryRoleInput{ACPTurns: 5, TotalTokens: int64Ptr(150000)},
				},
			},
		},
	}
	writeJSONFile(t, filepath.Join(dir, "bundle.json"), bundle)
}

// TestRound4DeveloperEffortIncludesTaskOnlyWithoutDoubleCount covers bugs+impl-3:
// stats_request (dev 20s / 2 turns) + another request's stats_task (dev 50s / 5 turns)
// produces developer role effort 70s / 7 turns matching Models without double counting.
func TestRound4DeveloperEffortIncludesTaskOnlyWithoutDoubleCount(t *testing.T) {
	dir := t.TempDir()
	devKey := store.AgentGroupKey{Role: "developer", Adapter: strPtr("agy"), ProfileKey: strPtr("prof-dev"), ConfiguredModel: strPtr("model-dev")}

	reqA := makeMinimalRequestReport("73737373-1111-4111-8111-111111111111", "", "", "2026-12-14T12:00:00Z", 3, 300000)
	reqA.Window.From, reqA.Window.To = nil, nil
	reqA.Effort = store.RoleEffortSummary{
		Total:       store.EffortMetric{ClaimedTurns: 3, OverlappingTurns: 3, KnownDurationTurns: 3, TotalMS: int64Ptr(30000), WallClockActiveMS: int64Ptr(30000)},
		Coordinator: store.EffortMetric{ClaimedTurns: 1, OverlappingTurns: 1, KnownDurationTurns: 1, TotalMS: int64Ptr(10000), WallClockActiveMS: int64Ptr(10000)},
		Developer:   store.EffortMetric{ClaimedTurns: 2, OverlappingTurns: 2, KnownDurationTurns: 2, TotalMS: int64Ptr(20000), WallClockActiveMS: int64Ptr(20000)},
	}
	reqA.Agents = []store.AgentGroupStats{
		{Key: store.AgentGroupKey{Role: "coordinator"}, Effort: reqA.Effort.Coordinator, Usage: store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: int64Ptr(100000), ReportedTurns: 1, TotalTurns: 1}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}}},
		{Key: devKey, Effort: reqA.Effort.Developer, Usage: store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: int64Ptr(200000), ReportedTurns: 2, TotalTurns: 2}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}}},
	}

	devEffortB := store.EffortMetric{ClaimedTurns: 5, OverlappingTurns: 5, KnownDurationTurns: 5, TotalMS: int64Ptr(50000), WallClockActiveMS: int64Ptr(50000)}
	taskB := store.CardMetricsReport{
		ProjectID:       "11111111-1111-4111-8111-111111111111",
		RequestID:       "73737373-2222-4111-8111-111111111111",
		CardID:          "73737373-bbbb-4111-8111-111111111111",
		Window:          store.MetricsWindow{AsOf: "2026-12-14T12:00:00Z"},
		Flow:            store.CardFlow{State: "done", DependsOn: []string{}},
		Quality:         store.CardQualityMetrics{ReworkReturns: 0},
		DeveloperEffort: devEffortB,
		Usage:           store.UsageMetrics{ACPTurns: 5, TotalTokens: store.UsageCounter{Total: int64Ptr(500000), ReportedTurns: 5, TotalTurns: 5}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
		Agents:          []store.AgentGroupStats{{Key: devKey, Effort: devEffortB, Usage: store.UsageMetrics{ACPTurns: 5, TotalTokens: store.UsageCounter{Total: int64Ptr(500000), ReportedTurns: 5, TotalTurns: 5}, Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}}}},
	}

	reqA.Reliability.TotalTurns = 3
	taskB.Reliability = store.ReliabilityMetrics{TotalTurns: 5, SetupOnlyAttempts: 2, FollowUpTurnsAfterFailure: 1}
	writeJSONFile(t, filepath.Join(dir, "req-a.json"), reqA)
	writeJSONFile(t, filepath.Join(dir, "task-b.json"), taskB)

	rep := loadAndAnalyzeDir(t, dir)
	if rel := rep.Totals.Reliability; rel == nil || rel.TotalTurns != 8 || rel.SetupOnlyAttempts != 2 || rel.FollowUpTurnsAfterFailure != 1 {
		t.Fatalf("mixed task and request reliability: %+v", rel)
	}
	var devRole *efficiency.RoleBreakdown
	for i := range rep.Roles {
		if rep.Roles[i].Role == "developer" {
			devRole = &rep.Roles[i]
		}
	}
	if devRole == nil || devRole.Effort == nil || devRole.Effort.ClaimedTurns != 7 || devRole.Effort.TotalMS == nil || *devRole.Effort.TotalMS != 70000 {
		t.Fatalf("developer role effort should equal 70000ms / 7 turns, got %+v", devRole)
	}
	var devModel *efficiency.ModelBreakdown
	for i := range rep.Models {
		if rep.Models[i].Role == "developer" {
			devModel = &rep.Models[i]
		}
	}
	if devModel == nil || devModel.Effort.ClaimedTurns != 7 || devModel.Effort.TotalMS == nil || *devModel.Effort.TotalMS != 70000 {
		t.Fatalf("developer model effort mismatch: %+v", devModel)
	}
}

// TestRound4StaleEarlySliceDoesNotSupersedeNewerFullSnapshot covers adversarial-1:
// when the before slice has as_of < full.as_of (so a turn claimed in the early
// slice finished only before full.as_of), the contiguous pair MUST NOT replace
// the full snapshot and drop that turn's tokens.
func TestRound4StaleEarlySliceDoesNotSupersedeNewerFullSnapshot(t *testing.T) {
	dir := t.TempDir()
	reqID := "74747474-1111-4111-8111-111111111111"

	// Early before slice exported at 11:06 (turn 1 still open -> missing tokens).
	before := makeMinimalRequestReport(reqID, "", "2026-12-14T11:05:00Z", "2026-12-14T11:06:00Z", 2, 0)
	before.Window.From = nil
	before.Usage.TotalTokens = store.UsageCounter{Total: nil, ReportedTurns: 0, MissingTurns: 2, TotalTurns: 2}

	// Full snapshot exported at 11:30 AFTER turn 1 finished (500k tokens recorded).
	full := makeMinimalRequestReport(reqID, "", "", "2026-12-14T11:30:00Z", 2, 500000)
	full.Window.From, full.Window.To = nil, nil

	// After slice exported at 12:00 (turn 2 claimed after 11:05 -> 100k tokens).
	after := makeMinimalRequestReport(reqID, "2026-12-14T11:05:00Z", "", "2026-12-14T12:00:00Z", 1, 100000)
	after.Window.To = nil

	writeJSONFile(t, filepath.Join(dir, "before.json"), before)
	writeJSONFile(t, filepath.Join(dir, "full.json"), full)
	writeJSONFile(t, filepath.Join(dir, "after.json"), after)

	rep := loadAndAnalyzeDir(t, dir)
	if !hasWarningCode(rep.Warnings, "scope_overlap") {
		t.Fatalf("expected scope_overlap warning when stale before slice as_of < full.as_of, got %+v", rep.Warnings)
	}
	if rep.Totals.Usage.TotalTokens.Total == nil || *rep.Totals.Usage.TotalTokens.Total != 500000 {
		t.Fatalf("full snapshot 500k tokens lost to stale before slice: %+v", rep.Totals.Usage.TotalTokens)
	}
}

// TestRound4StandaloneReviewBeforeBundleLinksWithoutDuplicates covers adversarial-2:
// passing standalone rev.json BEFORE bundle.json (and vice versa) MUST link to
// the same request UUID with 1 request and 2 rounds (never 2 requests / 4 rounds).
func TestRound4StandaloneReviewBeforeBundleLinksWithoutDuplicates(t *testing.T) {
	dir := t.TempDir()
	reqID := "75757575-1111-4111-8111-111111111111"
	r1 := makeFailedRound1Raw(t, reqID, "2026-12-14T11:05:00Z")
	r2, err := json.Marshal(domain.RequestReview{
		ID: "75757575-bbbb-4111-8111-111111111111", RequestID: reqID, Round: 2, Cycle: 2,
		RevmuxTask: "t", RevmuxRun: "r2", Profile: "hybrid-final", State: domain.RequestReviewPassed,
		GatePassed: true, BaseRevision: "0001", HeadRevision: "0003", Cards: []domain.VerifiedCard{}, Verification: "v",
		RequestedBy: "coordinator", Findings: []domain.RequestReviewFinding{},
		CreatedAt: "2026-12-14T11:20:00Z", StartedAt: "2026-12-14T11:20:05Z", FinishedAt: "2026-12-14T11:25:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	revPath := filepath.Join(dir, "reviews.json")
	writeJSONFile(t, revPath, store.RequestPage{Items: []json.RawMessage{r1, r2}, NextAfter: 0})

	bundlePath := filepath.Join(dir, "bundle.json")
	writeJSONFile(t, bundlePath, efficiency.Bundle{
		Schema: "artel_efficiency_bundle_v1",
		Requests: []efficiency.BundleRequestEntry{{
			Label: "Связанный запрос", Outcome: "закрыт", Reviews: []string{"reviews.json"},
			SummaryFallback: &efficiency.SummaryRequestInput{
				Label: "Связанный запрос", Outcome: "закрыт", RevmuxRounds: 2, CardReturns: 1,
				Coordinator: efficiency.SummaryRoleInput{ACPTurns: 3, TotalTokens: int64Ptr(30000)},
				Developer:   efficiency.SummaryRoleInput{ACPTurns: 2, TotalTokens: int64Ptr(90000)},
			},
		}},
	})

	table := filepath.Join(dir, "summary.psv")
	if err := os.WriteFile(table, []byte("Связанный запрос | закрыт | 2 | 1 | 3,30000,null | 2,90000,null\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, order := range [][]string{{revPath, bundlePath}, {bundlePath, revPath}, {table, bundlePath}, {bundlePath, table}} {
		rep := loadAndAnalyzeFiles(t, order...)
		if len(rep.Requests) != 1 || rep.Totals.Usage.ACPTurns != 5 {
			t.Fatalf("order %v duplicated requests/usage: reqs=%d turns=%d", order, len(rep.Requests), rep.Totals.Usage.ACPTurns)
		}
		if rep.Totals.RevmuxRounds == nil || *rep.Totals.RevmuxRounds != 2 || !rep.Requests[0].Reviews.DetailsComplete {
			t.Fatalf("order %v corrupted review link/count: totals=%+v rev=%+v", order, rep.Totals.RevmuxRounds, rep.Requests[0].Reviews)
		}
	}
}

// TestRound4TransitionChainMissingMiddleAndLeadingPage covers adversarial-4:
// page 1 + page 3 of transitions (with page 2 containing a return dropped) MUST
// be flagged incomplete, as must a standalone late page starting after planned.
func TestRound4TransitionChainMissingMiddleAndLeadingPage(t *testing.T) {
	reqID := "76767676-1111-4111-8111-111111111111"
	cardID := "76767676-aaaa-4111-8111-111111111111"
	marshalTr := func(from, to string, ver int64, ts string) json.RawMessage {
		raw, err := json.Marshal(domain.CardTransition{
			RequestID: reqID, CardID: cardID, From: from, To: to, Version: ver, Author: "dev", CreatedAt: ts,
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	p1 := marshalTr("planned", "development", 2, "2026-12-14T10:00:00Z")
	// Missing middle page: v3 development->review, v4 review->development (return!)
	p3 := marshalTr("development", "done", 5, "2026-12-14T11:00:00Z")

	// 1. Page 1 (next_after=1) + Page 3 (next_after=0) with missing middle page.
	dirGap := t.TempDir()
	writeJSONFile(t, filepath.Join(dirGap, "p1.json"), store.RequestPage{Items: []json.RawMessage{p1}, NextAfter: 1})
	writeJSONFile(t, filepath.Join(dirGap, "p3.json"), store.RequestPage{Items: []json.RawMessage{p3}, NextAfter: 0})
	repGap := loadAndAnalyzeDir(t, dirGap)
	if !repGap.Requests[0].TransitionsIncomplete || !hasWarningCode(repGap.Warnings, "incomplete_transition_pagination") {
		t.Fatalf("dropped middle transition page falsely marked complete: req=%+v warnings=%+v", repGap.Requests[0], repGap.Warnings)
	}

	// 2. Only Page 3 (starting at v5 development->done, next_after=0) -> missing leading page(s).
	dirTail := t.TempDir()
	writeJSONFile(t, filepath.Join(dirTail, "p3.json"), store.RequestPage{Items: []json.RawMessage{p3}, NextAfter: 0})
	repTail := loadAndAnalyzeDir(t, dirTail)
	if !repTail.Requests[0].TransitionsIncomplete || !hasWarningCode(repTail.Warnings, "incomplete_transition_pagination") {
		t.Fatalf("tail-only transition page starting after planned falsely marked complete: req=%+v warnings=%+v", repTail.Requests[0], repTail.Warnings)
	}
}

// TestRound4RejectsMissingOrNullUsageWhilePreservingMeasuredZero covers adversarial-5:
// stats request / task / project / agents with missing or null usage/quality/totals
// are rejected rather than silently decoded as measured complete zero, while a
// genuine measured 0 turns / 0 returns report is accepted and preserved.
func TestRound4RejectsMissingOrNullUsageWhilePreservingMeasuredZero(t *testing.T) {
	badInputs := []struct {
		name string
		body string
	}{
		{"request_missing_usage", `{"request_id":"77777777-1111-4111-8111-111111111111","window":{"as_of":"2026-12-14T12:00:00Z"},"flow":{"state":"todo"},"quality":{"rework_returns":0}}`},
		{"request_null_usage", `{"request_id":"77777777-1111-4111-8111-111111111111","window":{"as_of":"2026-12-14T12:00:00Z"},"flow":{"state":"todo"},"quality":{"rework_returns":0},"usage":null}`},
		{"request_empty_usage_no_turns", `{"request_id":"77777777-1111-4111-8111-111111111111","window":{"as_of":"2026-12-14T12:00:00Z"},"flow":{"state":"todo"},"quality":{"rework_returns":0},"usage":{}}`},
		{"request_missing_quality", `{"request_id":"77777777-1111-4111-8111-111111111111","window":{"as_of":"2026-12-14T12:00:00Z"},"flow":{"state":"todo"},"usage":{"acp_turns":0}}`},
		{"task_null_usage", `{"card_id":"77777777-aaaa-4111-8111-111111111111","request_id":"77777777-1111-4111-8111-111111111111","window":{"as_of":"2026-12-14T12:00:00Z"},"flow":{"state":"todo"},"quality":{"rework_returns":0},"usage":null}`},
		{"project_missing_usage", `{"project_id":"77777777-pppp-4111-8111-111111111111","window":{"as_of":"2026-12-14T12:00:00Z"},"flow":{},"quality":{}}`},
		{"agents_null_totals", `{"window":{"as_of":"2026-12-14T12:00:00Z"},"totals":null,"groups":[]}`},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), tc.name+".json")
			if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{p}}); err == nil {
				t.Fatalf("expected load error for %s, got nil", tc.name)
			}
		})
	}

	// Genuine measured 0 turns / 0 returns MUST still load and analyze as measured 0.
	dir := t.TempDir()
	zeroReq := makeMinimalRequestReport("77777777-2222-4111-8111-111111111111", "", "", "2026-12-14T12:00:00Z", 0, 0)
	zeroReq.Window.From, zeroReq.Window.To = nil, nil
	zeroReq.Flow.State = "todo"
	zeroReq.Usage.TotalTokens = store.UsageCounter{Total: nil, ReportedTurns: 0, MissingTurns: 0, TotalTurns: 0}
	writeJSONFile(t, filepath.Join(dir, "zero-req.json"), zeroReq)

	rep := loadAndAnalyzeDir(t, dir)
	if !rep.Totals.UsageKnown || !rep.Totals.UsageComplete || rep.Totals.ACPTurns == nil || *rep.Totals.ACPTurns != 0 {
		t.Fatalf("genuine measured zero request not preserved: %+v", rep.Totals)
	}
	if rep.Totals.CardReturns == nil || *rep.Totals.CardReturns != 0 || !rep.Totals.CardReturnsComplete {
		t.Fatalf("genuine measured zero returns not preserved: %+v", rep.Totals)
	}
}

// TestReviewDiagnosticStrictImportSingleAndPaged verifies that exported
// domain.RequestReview records carrying structured diagnostic payloads
// (synthesis_failed, incomplete_roster, code_findings, etc.) decode cleanly
// under strict DisallowUnknownFields in both single-review and paginated files.
func TestReviewDiagnosticStrictImportSingleAndPaged(t *testing.T) {
	reqID := "78787878-1111-4111-8111-111111111111"
	exitCode := 2
	synthErr := domain.RequestReview{
		ID: "78787878-aaaa-4111-8111-111111111111", RequestID: reqID, Round: 1, Cycle: 1,
		RevmuxTask: "t", RevmuxRun: "r1", Profile: "hybrid", State: domain.RequestReviewError,
		BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
		RequestedBy: "coordinator", ExitCode: &exitCode, GatePassed: false, GatingCount: 0,
		Sources:  &domain.RequestReviewSources{Expected: 4, Reported: 4, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{},
		Diagnostic: &domain.RequestReviewDiagnostic{
			Category:   domain.RequestReviewDiagnosticSynthesisFailed,
			Stage:      "synthesis",
			ReasonCode: "idle_timeout",
			AppliedLimits: &domain.RequestReviewAppliedLimits{
				TimeoutSeconds:     900,
				IdleTimeoutSeconds: 360,
				IdleTimeoutSource:  "flag",
				HardTimeoutSeconds: 900,
				HardTimeoutSource:  "config",
				MaxRounds:          5,
			},
			NextStep: "retry_review_with_higher_idle_timeout",
		},
		StopReason: "revmux synthesis failed (idle_timeout)",
		CreatedAt:  "2026-12-30T10:00:00Z", StartedAt: "2026-12-30T10:00:05Z", FinishedAt: "2026-12-30T10:02:07Z",
	}
	degraded := domain.RequestReview{
		ID: "78787878-bbbb-4111-8111-111111111111", RequestID: reqID, Round: 2, Cycle: 1,
		RevmuxTask: "t", RevmuxRun: "r2", Profile: "hybrid-final", State: domain.RequestReviewDegraded,
		BaseRevision: "0001", HeadRevision: "0002", Cards: []domain.VerifiedCard{}, Verification: "v",
		RequestedBy: "coordinator", GatePassed: false, GatingCount: 0,
		Sources:  &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"bugs+impl"}},
		Findings: []domain.RequestReviewFinding{},
		Diagnostic: &domain.RequestReviewDiagnostic{
			Category:   domain.RequestReviewDiagnosticIncompleteRoster,
			Stage:      "find",
			ReasonCode: "degraded_sources",
			NextStep:   "retry_review_for_complete_roster",
		},
		CreatedAt: "2026-12-30T10:05:00Z", StartedAt: "2026-12-30T10:05:05Z", FinishedAt: "2026-12-30T10:11:05Z",
	}

	// 1. Single-review JSON export (`artelctl requests review --json`)
	singleDir := t.TempDir()
	writeJSONFile(t, filepath.Join(singleDir, "single.json"), synthErr)
	dsSingle, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{singleDir}})
	if err != nil {
		t.Fatalf("single review with diagnostic failed strict import: %v", err)
	}
	if len(dsSingle.Artifacts) != 1 || len(dsSingle.Artifacts[0].Reviews) != 1 ||
		dsSingle.Artifacts[0].Reviews[0].Diagnostic == nil ||
		dsSingle.Artifacts[0].Reviews[0].Diagnostic.Category != "synthesis_failed" ||
		dsSingle.Artifacts[0].Reviews[0].Diagnostic.AppliedLimits == nil ||
		dsSingle.Artifacts[0].Reviews[0].Diagnostic.AppliedLimits.IdleTimeoutSeconds != 360 {
		t.Fatalf("single review diagnostic not preserved: %+v", dsSingle.Artifacts)
	}

	// 2. Paginated reviews JSON export (`artelctl requests reviews --json`)
	raw1, err := json.Marshal(synthErr)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := json.Marshal(degraded)
	if err != nil {
		t.Fatal(err)
	}
	pageDir := t.TempDir()
	writeJSONFile(t, filepath.Join(pageDir, "reviews-page.json"), store.RequestPage{
		Items: []json.RawMessage{raw1, raw2}, NextAfter: 0,
	})
	rep := loadAndAnalyzeDir(t, pageDir)
	if len(rep.Requests) != 1 || rep.Totals.RevmuxRounds == nil || *rep.Totals.RevmuxRounds != 2 {
		t.Fatalf("paged reviews with diagnostic failed analysis: reqs=%d totals=%+v", len(rep.Requests), rep.Totals)
	}
}
