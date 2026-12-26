package efficiency_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
	"golang.org/x/sys/unix"
)

func i64(v int64) *int64     { return &v }
func iPtr(v int) *int        { return &v }
func f64(v float64) *float64 { return &v }
func bPtr(v bool) *bool      { return &v }

func makeVerifiedUsage(uncached, out, cacheRead, cacheWrite int64, turns int, usd float64) efficiency.PilotStageUsage {
	tot := uncached + out + cacheRead + cacheWrite
	return efficiency.PilotStageUsage{
		TokenAccountingBasis: efficiency.PilotAccountingUncachedSplitVerified,
		InputUncached:        i64(uncached),
		Output:               i64(out),
		CacheRead:            i64(cacheRead),
		CacheWrite:           i64(cacheWrite),
		Total:                i64(tot),
		ReportedTurns:        turns,
		MissingTurns:         0,
		TotalTurns:           turns,
		CostByCurrency: []efficiency.PilotCostRecord{
			{Currency: "USD", Amount: f64(usd), ReportedTurns: turns, MissingTurns: 0, TotalTurns: turns},
		},
	}
}

func makeCleanSelfCheck() *efficiency.PilotSelfCheck {
	return &efficiency.PilotSelfCheck{
		Rules: []efficiency.PilotSelfCheckRule{
			{
				RuleID:           "R1",
				MutationSites:    "internal/store/foo.go:writeFoo",
				Readers:          "internal/api/foo.go:getFoo",
				ForbiddenOutcome: "stale version accepted after concurrent update",
			},
		},
		DevScenarioTableChecked:    bPtr(true),
		CoordIndependentCase:       "restart between write and read",
		ExtraAgentOrMandatoryModel: bPtr(false),
		FullPerCardReviewAdded:     bPtr(false),
	}
}

func makeClean7d() efficiency.PilotPostAcceptance7d {
	return efficiency.PilotPostAcceptance7d{
		Observed:                bPtr(true),
		MissedMajorOrCritical:   iPtr(0),
		DataLoss:                bPtr(false),
		DuplicateExternalAction: bPtr(false),
	}
}

func makeBaselineWinning3PairManifest() efficiency.PilotManifest {
	makeGoal := func(id, arm, reqID, revTask, revRun string, acpUncached, revUncached int64, turns int, rounds int, ownerMS, totalMS int64, returns []efficiency.PilotReviewReturn, sc *efficiency.PilotSelfCheck) efficiency.PilotGoal {
		revStatus := efficiency.PilotAttemptStatusPassed
		if len(returns) > 0 && rounds > 1 {
			revStatus = efficiency.PilotAttemptStatusFailed
		}
		attempts := []efficiency.PilotAttempt{
			{
				AttemptID: id + "-acp-1",
				Kind:      efficiency.PilotAttemptACPRequest,
				Status:    efficiency.PilotAttemptStatusCompleted,
				RequestID: reqID,
				Turns:     iPtr(turns),
				Usage:     makeVerifiedUsage(acpUncached, 1000, 5000, 500, turns, 1.0),
			},
			{
				AttemptID:  id + "-rev-1",
				Kind:       efficiency.PilotAttemptReviewRound,
				Status:     revStatus,
				Round:      iPtr(1),
				ReviewTask: revTask,
				ReviewRun:  revRun,
				Turns:      iPtr(1),
				Usage:      makeVerifiedUsage(revUncached, 500, 1000, 100, 1, 0.25),
			},
		}
		if rounds > 1 {
			attempts = append(attempts, efficiency.PilotAttempt{
				AttemptID:  id + "-rev-2",
				Kind:       efficiency.PilotAttemptReviewRound,
				Status:     efficiency.PilotAttemptStatusPassed,
				Round:      iPtr(2),
				ReviewTask: revTask,
				ReviewRun:  "02-after-fix",
				Turns:      iPtr(1),
				Usage:      makeVerifiedUsage(revUncached, 400, 900, 100, 1, 0.20),
			})
		}
		return efficiency.PilotGoal{
			GoalID:            id,
			Arm:               arm,
			AcceptanceBound:   "local_acceptance",
			Outcome:           efficiency.PilotOutcomeAcceptedAutonomous,
			SelfCheck:         sc,
			Attempts:          attempts,
			ReviewReturns:     returns,
			RoundsToAccept:    iPtr(rounds),
			OwnerManualMS:     i64(ownerMS),
			TotalAcceptanceMS: i64(totalMS),
			PostAcceptance7d:  makeClean7d(),
		}
	}

	p1BaseReturns := []efficiency.PilotReviewReturn{
		{
			AttemptID:                  "p1-base-rev-1",
			Round:                      1,
			FindingID:                  "f-1",
			RuleID:                     "R1",
			Condition:                  "concurrent update",
			ObservedFailure:            "stale write succeeded",
			Reproduction:               "go test ./internal/store -run TestStale",
			Classification:             efficiency.PilotReturnRepeat,
			AllRuleSitesCheckedNextRnd: bPtr(true),
		},
	}
	p2BaseReturns := []efficiency.PilotReviewReturn{
		{
			AttemptID:       "p2-base-rev-1",
			Round:           1,
			FindingID:       "f-2",
			RuleID:          "R2",
			Condition:       "revoked token",
			ObservedFailure: "HTTP 200 instead of 401",
			Reproduction:    "go test ./internal/api -run TestRevoked",
			Classification:  efficiency.PilotReturnNewDefect,
		},
	}

	return efficiency.PilotManifest{
		SchemaVersion: efficiency.PilotSchemaVersion,
		PilotID:       "pilot-20261226-synthetic",
		Title:         "Synthetic 3-Pair Token Utility Pilot",
		CreatedAt:     "2026-12-26T10:00:00Z",
		Invariants: efficiency.PilotInvariants{
			Project:             "proj-1",
			CoordinatorProfile:  "coord-v1",
			DeveloperProfile:    "dev-v1",
			ReviewProfile:       "hybrid",
			ChecksProfile:       "make lint test + pre-mr",
			CheckOrderMode:      "post_review",
			PermissionsBoundary: "local_only",
			MaxReviewRounds:     5,
		},
		Pairs: []efficiency.PilotPair{
			{
				PairID:            1,
				ComparabilityNote: "State transition guard in store",
				Goals: []efficiency.PilotGoal{
					makeGoal("p1-base", efficiency.PilotArmBaseline, "req-1b", "t1b", "01-initial", 4000, 1000, 6, 2, 10000, 100000, p1BaseReturns, nil),
					makeGoal("p1-sc", efficiency.PilotArmSelfCheck, "req-1s", "t1s", "01-initial", 3000, 800, 4, 1, 8000, 105000, nil, makeCleanSelfCheck()),
				},
			},
			{
				PairID:            2,
				ComparabilityNote: "API permission check",
				Goals: []efficiency.PilotGoal{
					makeGoal("p2-base", efficiency.PilotArmBaseline, "req-2b", "t2b", "01-initial", 4500, 1000, 7, 2, 12000, 100000, p2BaseReturns, nil),
					makeGoal("p2-sc", efficiency.PilotArmSelfCheck, "req-2s", "t2s", "01-initial", 3200, 800, 5, 1, 10000, 105000, nil, makeCleanSelfCheck()),
				},
			},
			{
				PairID:            3,
				ComparabilityNote: "Both round-1 pass; compare turns and attempts",
				Goals: []efficiency.PilotGoal{
					makeGoal("p3-base", efficiency.PilotArmBaseline, "req-3b", "t3b", "01-initial", 3500, 800, 6, 1, 5000, 100000, nil, nil),
					makeGoal("p3-sc", efficiency.PilotArmSelfCheck, "req-3s", "t3s", "01-initial", 2800, 800, 4, 1, 5000, 100000, nil, makeCleanSelfCheck()),
				},
			},
		},
	}
}

func writeManifestAndAnalyze(t *testing.T, m efficiency.PilotManifest, extraFiles map[string]any) (*efficiency.PilotReport, error) {
	t.Helper()
	dir := t.TempDir()
	for rel, obj := range extraFiles {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifestPath := filepath.Join(dir, "pilot.json")
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := efficiency.LoadPilotManifest(manifestPath)
	if err != nil {
		return nil, err
	}
	return efficiency.AnalyzePilot(loaded)
}

func TestPilotContinueDecisionAndAdvisorySignalsAndRendering(t *testing.T) {
	m := makeBaselineWinning3PairManifest()
	m.Title = "Pilot ![img](https://evil.example) <script> `code`"
	m.Pairs[0].Goals[1].SizeSignals = &efficiency.PilotSizeSignalInputs{
		AddedImplLines:       iPtr(1600),
		ACPToFirstReviewMS:   i64(61 * 60 * 1000),
		Round1GatingFindings: iPtr(5),
	}

	rep, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep.Decision != efficiency.PilotDecisionContinuePilot || !rep.EconomyClaimAllowed || rep.RuleChangeAuthorized {
		t.Fatalf("expected continue_pilot without rule change, got decision=%s economy=%t rule=%t gaps=%v",
			rep.Decision, rep.EconomyClaimAllowed, rep.RuleChangeAuthorized, rep.CompletenessGaps)
	}
	if rep.Criteria.PairsWithFewerRepeatsOrRework != 3 || rep.Pairs[2].ComparisonMode != "first_round_turns_and_attempts" {
		t.Fatalf("unexpected pair results: %+v", rep.Pairs)
	}
	if len(rep.AdvisorySizeSignals) != 3 {
		t.Fatalf("expected 3 advisory signals, got %+v", rep.AdvisorySizeSignals)
	}
	txt := efficiency.FormatPilotText(rep)
	md := efficiency.FormatPilotMarkdown(rep)
	js, err := efficiency.FormatPilotJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(txt, "stage acp_request:") || !strings.Contains(txt, "stage review_round:") {
		t.Fatalf("expected per-stage split in text output:\n%s", txt)
	}
	if !strings.Contains(md, "## Cost Comparison (Separate From Tokens)") {
		t.Fatalf("expected cost comparison table in markdown output:\n%s", md)
	}
	if strings.Contains(md, "![img]") || strings.Contains(md, "<script>") {
		t.Fatalf("markdown output must escape active image/HTML syntax:\n%s", md)
	}
	if !strings.Contains(string(js), `"continue_pilot"`) {
		t.Fatalf("unexpected JSON output: %s", js)
	}
}

func makeRealStoreExports() (store.ProjectFlowMetricsReport, store.RequestReviewsMetricsReport) {
	flowExport := store.ProjectFlowMetricsReport{
		ProjectID: "proj-1",
		Window: store.FlowMetricsWindow{
			AsOf: "2026-12-26T10:30:00Z",
			From: "2026-11-28T10:30:00Z",
			To:   "2026-12-26T10:30:00Z",
		},
		Unit: &store.FlowUnitHistory{
			Item: store.FlowUnitListItem{
				UnitID:        "unit-real-1",
				State:         store.FlowUnitStateDelivered,
				Boundary:      domain.FlowBoundaryLocalAcceptance,
				AttemptsCount: 1,
			},
			Attempts: []store.FlowAttemptHistory{
				{
					AttemptSeq:   1,
					RequestID:    "req-1s",
					State:        "done",
					CreatedAt:    "2026-12-26T10:00:00Z",
					ReviewRounds: 1,
					ReviewTelemetry: store.FlowReviewTelemetryCoverage{
						TotalRounds:    1,
						CompleteRounds: 1,
						KnownTokens:    i64(2400),
					},
					Usage: store.UsageMetrics{
						ACPTurns:          4,
						InputTokens:       store.UsageCounter{Total: i64(3000), ReportedTurns: 4, TotalTurns: 4},
						OutputTokens:      store.UsageCounter{Total: i64(1000), ReportedTurns: 4, TotalTurns: 4},
						CachedReadTokens:  store.UsageCounter{Total: i64(5000), ReportedTurns: 4, TotalTurns: 4},
						CachedWriteTokens: store.UsageCounter{Total: i64(500), ReportedTurns: 4, TotalTurns: 4},
						TotalTokens:       store.UsageCounter{Total: i64(9500), ReportedTurns: 4, TotalTurns: 4},
						Cost: store.UsageCostSummary{
							ByCurrency:    []store.CurrencyCost{{Currency: "USD", Total: f64(1.0), ReportedTurns: 4}},
							ReportedTurns: 4,
							TotalTurns:    4,
						},
					},
				},
			},
		},
	}
	tok1 := int64(2600)
	tok2 := int64(2400)
	dur1 := int64(15000)
	dur2 := int64(12000)
	revExport := store.RequestReviewsMetricsReport{
		ProjectID:    "proj-1",
		RequestID:    "req-1b",
		RequestState: "done",
		Window:       store.MetricsWindow{AsOf: "2026-12-26T10:00:00Z"},
		Revmux: store.RequestReviewRevmuxSummary{
			TotalRounds:  2,
			ActiveRounds: 0,
		},
		ACP: store.RequestReviewACPSummary{
			Totals: store.RequestReviewACPTotals{
				Usage: store.UsageMetrics{
					ACPTurns:          6,
					InputTokens:       store.UsageCounter{Total: i64(4000), ReportedTurns: 6, TotalTurns: 6},
					OutputTokens:      store.UsageCounter{Total: i64(1000), ReportedTurns: 6, TotalTurns: 6},
					CachedReadTokens:  store.UsageCounter{Total: i64(5000), ReportedTurns: 6, TotalTurns: 6},
					CachedWriteTokens: store.UsageCounter{Total: i64(500), ReportedTurns: 6, TotalTurns: 6},
					TotalTokens:       store.UsageCounter{Total: i64(10500), ReportedTurns: 6, TotalTurns: 6},
					Cost: store.UsageCostSummary{
						ByCurrency:    []store.CurrencyCost{{Currency: "USD", Total: f64(1.0), ReportedTurns: 6}},
						ReportedTurns: 6,
						TotalTurns:    6,
					},
				},
			},
		},
		Rounds: []store.RequestReviewRoundMetrics{
			{
				Round:       1,
				RevmuxTask:  "t1b",
				RevmuxRun:   "01-initial",
				Profile:     "hybrid",
				State:       domain.RequestReviewFailed,
				GatePassed:  bPtr(false),
				GatingCount: iPtr(1),
				Degraded:    bPtr(false),
				Sources:     &store.RequestReviewSourcesSummary{Expected: 4, Reported: 4, DegradedCount: 0},
				Revmux:      domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, Tokens: &tok1, DurationMS: &dur1},
			},
			{
				Round:       2,
				RevmuxTask:  "t1b",
				RevmuxRun:   "02-after-fix",
				Profile:     "hybrid-final",
				State:       domain.RequestReviewPassed,
				GatePassed:  bPtr(true),
				GatingCount: iPtr(0),
				Degraded:    bPtr(false),
				Sources:     &store.RequestReviewSourcesSummary{Expected: 2, Reported: 2, DegradedCount: 0},
				Revmux:      domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, Tokens: &tok2, DurationMS: &dur2},
			},
		},
	}
	return flowExport, revExport
}

func TestPilotRealStoreCLIExportsCompatibility(t *testing.T) {
	// Exercise REAL store.ProjectFlowMetricsReport and store.RequestReviewsMetricsReport
	// marshalled by Go, proving full wire compatibility with `artelctl stats flow --unit`
	// and `artelctl stats reviews --request`.
	m := makeBaselineWinning3PairManifest()
	m.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/real-flow-unit.json"
	m.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/real-stats-reviews.json"
	flowExport, revExport := makeRealStoreExports()

	rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/real-flow-unit.json":     flowExport,
		"artifacts/real-stats-reviews.json": revExport,
	})
	if err != nil {
		t.Fatalf("real store exports should load cleanly: %v", err)
	}
	if rep.Decision != efficiency.PilotDecisionContinuePilot {
		t.Fatalf("expected continue_pilot with real store exports, got %s (gaps=%v violations=%v)",
			rep.Decision, rep.CompletenessGaps, rep.ProtocolViolations)
	}

	// Dropping an attempt recorded in store.ProjectFlowMetricsReport must block BOTH token decision AND monetary savings.
	flowDrop := flowExport
	flowDrop.Unit = &store.FlowUnitHistory{
		Item: store.FlowUnitListItem{UnitID: "unit-real-1", AttemptsCount: 2},
		Attempts: []store.FlowAttemptHistory{
			{AttemptSeq: 1, RequestID: "req-1s", ReviewRounds: 1},
			{AttemptSeq: 2, RequestID: "req-dropped", ReviewRounds: 0},
		},
	}
	repDrop, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/real-flow-unit.json":     flowDrop,
		"artifacts/real-stats-reviews.json": revExport,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repDrop.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("dropped flow attempt must yield incomplete_data, got %s", repDrop.Decision)
	}
	if len(repDrop.CostComparison) != 1 || repDrop.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("dropped flow attempt must block monetary_savings_confirmed, got %+v", repDrop.CostComparison)
	}

	// Flow history recording more review_rounds than manifest must yield incomplete_data.
	flowExtraRev := flowExport
	flowExtraRev.Unit = &store.FlowUnitHistory{
		Item:     store.FlowUnitListItem{UnitID: "unit-real-1", AttemptsCount: 1},
		Attempts: []store.FlowAttemptHistory{{AttemptSeq: 1, RequestID: "req-1s", ReviewRounds: 2}},
	}
	repExtraRev, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/real-flow-unit.json":     flowExtraRev,
		"artifacts/real-stats-reviews.json": revExport,
	})
	if err != nil || repExtraRev.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("flow history review_rounds > manifest rounds must yield incomplete_data: err=%v rep=%v", err, repExtraRev)
	}
}

func TestPilotRealStoreReviewStateProfileAndRoundValidation(t *testing.T) {
	m := makeBaselineWinning3PairManifest()
	m.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/real-flow-unit.json"
	m.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/real-stats-reviews.json"
	flowExport, revExport := makeRealStoreExports()

	// Contradictory state=failed with gate_passed=true must yield incomplete_data.
	revBadState := revExport
	revBadState.Rounds = append([]store.RequestReviewRoundMetrics(nil), revExport.Rounds...)
	revBadState.Rounds[1].State = domain.RequestReviewFailed
	if rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/real-flow-unit.json":     flowExport,
		"artifacts/real-stats-reviews.json": revBadState,
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("state=failed with gate_passed=true must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Non-complete telemetry status ("partial") must yield incomplete_data.
	revPartial := revExport
	revPartial.Rounds = append([]store.RequestReviewRoundMetrics(nil), revExport.Rounds...)
	revPartial.Rounds[1].Revmux.Status = domain.RequestReviewTelemetryPartial
	if rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/real-flow-unit.json":     flowExport,
		"artifacts/real-stats-reviews.json": revPartial,
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("partial telemetry status must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Using hybrid-final on round 1 must yield protocol_violation.
	revWrongProf := revExport
	revWrongProf.Rounds = append([]store.RequestReviewRoundMetrics(nil), revExport.Rounds...)
	revWrongProf.Rounds[0].Profile = "hybrid-final"
	if rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/real-flow-unit.json":     flowExport,
		"artifacts/real-stats-reviews.json": revWrongProf,
	}); err != nil || rep.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("hybrid-final on round 1 must yield protocol_violation: err=%v rep=%v", err, rep)
	}

	// Truncated rounds (total_rounds=2, only 1 exported) must fail.
	revTrunc := revExport
	revTrunc.Rounds = revExport.Rounds[:1]
	if rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/real-flow-unit.json":     flowExport,
		"artifacts/real-stats-reviews.json": revTrunc,
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("truncated stats reviews rounds must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Linked stats reviews duration_ms > total_acceptance_ms must fail even if manifest omits duration_ms.
	revLongDur := revExport
	revLongDur.Rounds = append([]store.RequestReviewRoundMetrics(nil), revExport.Rounds...)
	longDur := int64(500_000)
	revLongDur.Rounds[1].Revmux.DurationMS = &longDur
	if rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/real-flow-unit.json":     flowExport,
		"artifacts/real-stats-reviews.json": revLongDur,
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("linked stats reviews duration_ms > total_acceptance_ms must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Round-number mismatch isolated on a contiguous 2-round export with swapped manifest round numbers.
	mSwapped := makeBaselineWinning3PairManifest()
	mSwapped.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/real-stats-reviews.json"
	mSwapped.Pairs[0].Goals[0].Attempts[1].Round = iPtr(2)
	mSwapped.Pairs[0].Goals[0].Attempts[2].Round = iPtr(1)
	mSwapped.Pairs[0].Goals[0].ReviewReturns[0].Round = 2
	repSwap, err := writeManifestAndAnalyze(t, mSwapped, map[string]any{
		"artifacts/real-stats-reviews.json": revExport,
	})
	if err != nil || repSwap.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("swapped manifest rounds vs contiguous stats reviews must fail: err=%v rep=%v", err, repSwap)
	}
	foundRoundMismatch := false
	for _, g := range repSwap.CompletenessGaps {
		if strings.Contains(g, "manifest round does not match stats reviews round") {
			foundRoundMismatch = true
		}
	}
	if !foundRoundMismatch {
		t.Fatalf("expected explicit manifest-vs-stats-reviews round mismatch diagnostic, got %v", repSwap.CompletenessGaps)
	}
}

func TestPilotFailedFirstAttemptCounterexampleAndZeroAccepted(t *testing.T) {
	// Navigator counterexample (#51): baseline spends 100; self_check fails attempt 1 (70)
	// and succeeds attempt 2 (60) -> total 130 > 100 -> must NOT claim savings.
	m := makeBaselineWinning3PairManifest()
	for i := range m.Pairs {
		for j := range m.Pairs[i].Goals {
			g := &m.Pairs[i].Goals[j]
			if g.Arm == efficiency.PilotArmBaseline {
				g.Attempts[0].Usage = makeVerifiedUsage(50, 20, 20, 10, 2, 0.5)
				g.Attempts[0].Turns = iPtr(2)
				g.Attempts[1].Usage = makeVerifiedUsage(10, 5, 5, 5, 1, 0.1)
				if len(g.Attempts) > 2 {
					g.Attempts = g.Attempts[:2]
					g.Attempts[1].Status = efficiency.PilotAttemptStatusPassed
					g.ReviewReturns = nil
					g.RoundsToAccept = iPtr(1)
				}
			} else {
				g.Attempts[0].Usage = makeVerifiedUsage(30, 10, 10, 10, 2, 0.3)
				g.Attempts[0].Turns = iPtr(2)
				g.Attempts[1].Usage = makeVerifiedUsage(10, 5, 5, 5, 1, 0.1)
				g.Attempts[1].RequestID = g.Attempts[0].RequestID
				g.Attempts = append([]efficiency.PilotAttempt{{
					AttemptID: g.GoalID + "-acp-failed-0",
					Kind:      efficiency.PilotAttemptACPRequest,
					Status:    efficiency.PilotAttemptStatusFailed,
					RequestID: g.GoalID + "-req-failed",
					Turns:     iPtr(2),
					Usage:     makeVerifiedUsage(35, 15, 10, 10, 2, 0.4),
				}}, g.Attempts...)
			}
		}
	}
	rep, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep.Decision != efficiency.PilotDecisionNoBenefit || rep.EconomyClaimAllowed {
		t.Fatalf("failed first attempt spend must block savings: decision=%s economy=%t", rep.Decision, rep.EconomyClaimAllowed)
	}
	if rep.SelfCheck.AllStages.Total == nil || *rep.SelfCheck.AllStages.Total != 465 {
		t.Fatalf("expected self_check total 465 including failed attempts, got %v", rep.SelfCheck.AllStages.Total)
	}
	if rep.Criteria.TokensPerAcceptedReduced == nil || *rep.Criteria.TokensPerAcceptedReduced {
		t.Fatalf("expected tokens_per_accepted_reduced=false when failed attempt tokens are counted")
	}

	// Fully measured pilot with 0 accepted self-check goals must be no_benefit, not incomplete_data.
	mZero := makeBaselineWinning3PairManifest()
	for i := range mZero.Pairs {
		mZero.Pairs[i].Goals[1].Outcome = efficiency.PilotOutcomeRejectedOrIncomplete
		mZero.Pairs[i].Goals[1].RoundsToAccept = nil
	}
	repZeroAcc, err := writeManifestAndAnalyze(t, mZero, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repZeroAcc.Decision != efficiency.PilotDecisionNoBenefit || len(repZeroAcc.CompletenessGaps) != 0 {
		t.Fatalf("fully measured 0-accepted self_check must yield no_benefit, got %s (gaps=%v)", repZeroAcc.Decision, repZeroAcc.CompletenessGaps)
	}
}

func TestPilotTimeBoundsRejectedNumeratorAndLongestAttempt(t *testing.T) {
	// Exact +10% passes; +1ms fails.
	m := makeBaselineWinning3PairManifest()
	for i := range m.Pairs {
		m.Pairs[i].Goals[0].TotalAcceptanceMS = i64(100_000)
		m.Pairs[i].Goals[1].TotalAcceptanceMS = i64(110_000)
	}
	rep, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil || rep.Decision != efficiency.PilotDecisionContinuePilot {
		t.Fatalf("exact +10%% must pass: err=%v decision=%v", err, rep)
	}
	m.Pairs[2].Goals[1].TotalAcceptanceMS = i64(110_001)
	repOver, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil || repOver.Decision != efficiency.PilotDecisionNoBenefit {
		t.Fatalf("+10%%+1ms must yield no_benefit: err=%v decision=%v", err, repOver)
	}

	// Nonzero rejected-goal time alone pushing self_check over +10% per accepted goal.
	mRej := makeBaselineWinning3PairManifest()
	for i := range mRej.Pairs {
		mRej.Pairs[i].Goals[0].TotalAcceptanceMS = i64(100_000)
		mRej.Pairs[i].Goals[1].TotalAcceptanceMS = i64(80_000)
	}
	mRej.Pairs[2].Goals[1].Outcome = efficiency.PilotOutcomeRejectedOrIncomplete
	mRej.Pairs[2].Goals[1].RoundsToAccept = nil
	mRej.Pairs[2].Goals[1].TotalAcceptanceMS = i64(80_000) // accepted=2*80k=160k (<=220k), total=240k/2=120k (+20% > +10%!)
	repRej, err := writeManifestAndAnalyze(t, mRej, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repRej.Criteria.TotalTimeWithin10Pct == nil || *repRej.Criteria.TotalTimeWithin10Pct {
		t.Fatalf("rejected goal duration in numerator must push per-accepted time over +10%%")
	}

	// Total acceptance duration shorter than longest attempt must be flagged as incomplete_data.
	mShort := makeBaselineWinning3PairManifest()
	mShort.Pairs[0].Goals[1].Attempts[0].DurationMS = i64(200_000)
	mShort.Pairs[0].Goals[1].TotalAcceptanceMS = i64(50_000)
	repShort, err := writeManifestAndAnalyze(t, mShort, nil)
	if err != nil || repShort.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("total_acceptance_ms < longest attempt must yield incomplete_data: err=%v decision=%v", err, repShort)
	}
}

func TestPilotCostCoverageDecimalEqualityAndReviewHistoryIntegrity(t *testing.T) {
	// Partial cost coverage (missing cost record on 1 attempt) must NOT confirm monetary savings.
	m := makeBaselineWinning3PairManifest()
	m.Pairs[1].Goals[1].Attempts[0].Usage.CostByCurrency = nil
	rep, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Decision != efficiency.PilotDecisionContinuePilot {
		t.Fatalf("partial cost must not block token decision, got %s", rep.Decision)
	}
	if len(rep.CostComparison) != 1 || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("partial cost coverage must leave MonetarySavingsConfirmed=nil, got %+v", rep.CostComparison)
	}

	// Decimal equality: 0.10 + 0.20 == 0.30 + 0.00 must NOT claim monetary savings.
	mDec := makeBaselineWinning3PairManifest()
	for i := range mDec.Pairs {
		gB := &mDec.Pairs[i].Goals[0]
		gS := &mDec.Pairs[i].Goals[1]
		if len(gB.Attempts) > 2 {
			gB.Attempts = gB.Attempts[:2]
			gB.Attempts[1].Status = efficiency.PilotAttemptStatusPassed
			gB.ReviewReturns = nil
			gB.RoundsToAccept = iPtr(1)
		}
		gB.Attempts[0].Usage.CostByCurrency[0].Amount = f64(0.10)
		gB.Attempts[1].Usage.CostByCurrency[0].Amount = f64(0.20)
		gS.Attempts[0].Usage.CostByCurrency[0].Amount = f64(0.30)
		gS.Attempts[1].Usage.CostByCurrency[0].Amount = f64(0.00)
	}
	repDec, err := writeManifestAndAnalyze(t, mDec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(repDec.CostComparison) != 1 || repDec.CostComparison[0].MonetarySavingsConfirmed == nil || *repDec.CostComparison[0].MonetarySavingsConfirmed {
		t.Fatalf("0.10+0.20 vs 0.30+0.00 must have MonetarySavingsConfirmed=false, got %+v", repDec.CostComparison)
	}

	// Deleting acp_request or final passing review_round from accepted goal must yield incomplete_data.
	mNoRev := makeBaselineWinning3PairManifest()
	mNoRev.Pairs[0].Goals[1].Attempts = mNoRev.Pairs[0].Goals[1].Attempts[:1]
	repNoRev, err := writeManifestAndAnalyze(t, mNoRev, nil)
	if err != nil || repNoRev.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("accepted goal without review_round must yield incomplete_data, got %v %v", err, repNoRev)
	}

	// Baseline unaccepted with 0 returns vs self_check accepted with 1 return must NOT count as rework win.
	mBaseRej := makeBaselineWinning3PairManifest()
	mBaseRej.Pairs[0].Goals[0].Outcome = efficiency.PilotOutcomeRejectedOrIncomplete
	mBaseRej.Pairs[0].Goals[0].RoundsToAccept = nil
	mBaseRej.Pairs[0].Goals[0].ReviewReturns = nil
	mBaseRej.Pairs[0].Goals[1].Attempts[1].Status = efficiency.PilotAttemptStatusFailed
	mBaseRej.Pairs[0].Goals[1].Attempts = append(mBaseRej.Pairs[0].Goals[1].Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-sc-rev-2", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusPassed,
		Round: iPtr(2), ReviewTask: "t1s", ReviewRun: "02-after-fix", Turns: iPtr(1),
		Usage: makeVerifiedUsage(500, 200, 400, 100, 1, 0.10),
	})
	mBaseRej.Pairs[0].Goals[1].RoundsToAccept = iPtr(2)
	mBaseRej.Pairs[0].Goals[1].ReviewReturns = []efficiency.PilotReviewReturn{{
		AttemptID: "p1-sc-rev-1", Round: 1, FindingID: "sc-f1", RuleID: "R1",
		Condition: "c", ObservedFailure: "f", Reproduction: "r", Classification: efficiency.PilotReturnNewDefect,
	}}
	repBaseRej, err := writeManifestAndAnalyze(t, mBaseRej, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repBaseRej.Pairs[0].SelfCheckImproved == nil || *repBaseRej.Pairs[0].SelfCheckImproved {
		t.Fatalf("baseline_unaccepted with fewer returns than self_check must not count as rework win: %+v", repBaseRej.Pairs[0])
	}
}

func TestPilotReviewHistoryChronologyAndCostTurnOverflow(t *testing.T) {
	// Passed review_round carrying a blocking return without any artifact must yield incomplete_data.
	mPassRet := makeBaselineWinning3PairManifest()
	mPassRet.Pairs[0].Goals[1].ReviewReturns = []efficiency.PilotReviewReturn{{
		AttemptID: "p1-sc-rev-1", Round: 1, FindingID: "sc-pass-f1", RuleID: "R1",
		Condition: "c", ObservedFailure: "f", Reproduction: "r", Classification: efficiency.PilotReturnNewDefect,
	}}
	if rep, err := writeManifestAndAnalyze(t, mPassRet, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("passed review_round with blocking return must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Lone round 2 without round 1, and out-of-order [round 2 failed, round 1 passed] must yield incomplete_data.
	mRound2Only := makeBaselineWinning3PairManifest()
	mRound2Only.Pairs[0].Goals[1].Attempts[1].Round = iPtr(2)
	if rep, err := writeManifestAndAnalyze(t, mRound2Only, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.SelfCheck.Goals[0].VerifiedFirstPass {
		t.Fatalf("lone round 2 must yield incomplete_data and verified_first_pass=false: err=%v rep=%v", err, rep)
	}
	mReordered := makeBaselineWinning3PairManifest()
	gB0 := &mReordered.Pairs[0].Goals[0]
	gB0.Attempts[1], gB0.Attempts[2] = gB0.Attempts[2], gB0.Attempts[1]
	gB0.Attempts[1].Status = efficiency.PilotAttemptStatusFailed
	gB0.Attempts[2].Status = efficiency.PilotAttemptStatusPassed
	gB0.ReviewReturns = nil
	if rep, err := writeManifestAndAnalyze(t, mReordered, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("out-of-order review rounds must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Huge finite costs summing past float64 max must mark overflow without failing JSON encoding.
	mCostOv := makeBaselineWinning3PairManifest()
	mCostOv.Pairs[0].Goals[0].Attempts[0].Usage.CostByCurrency[0].Amount = f64(1e308)
	mCostOv.Pairs[0].Goals[0].Attempts[1].Usage.CostByCurrency[0].Amount = f64(1e308)
	repCostOv, err := writeManifestAndAnalyze(t, mCostOv, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repCostOv.CostComparison[0].MonetarySavingsConfirmed != nil || !repCostOv.Baseline.CostByCurrency[0].Overflow {
		t.Fatalf("1e308+1e308 cost sum must mark overflow and leave savings nil: %+v %+v",
			repCostOv.Baseline.CostByCurrency[0], repCostOv.CostComparison[0])
	}
	if _, err := efficiency.FormatPilotJSON(repCostOv); err != nil {
		t.Fatalf("JSON encoding must not fail on overflowed cost sum: %v", err)
	}

	// Mismatched attempt.turns vs usage.total_turns and turn overflow must yield incomplete_data.
	mTurn := makeBaselineWinning3PairManifest()
	mTurn.Pairs[2].Goals[1].Attempts[0].Turns = iPtr(1)
	if rep, err := writeManifestAndAnalyze(t, mTurn, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("attempt.turns != usage.total_turns must yield incomplete_data: err=%v rep=%v", err, rep)
	}
	mOv := makeBaselineWinning3PairManifest()
	mOv.Pairs[2].Goals[1].Attempts[0].Turns = iPtr(math.MaxInt)
	mOv.Pairs[2].Goals[1].Attempts[0].Usage.ReportedTurns = math.MaxInt
	mOv.Pairs[2].Goals[1].Attempts[0].Usage.TotalTurns = math.MaxInt
	if rep, err := writeManifestAndAnalyze(t, mOv, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("turn accumulator overflow must yield incomplete_data: err=%v rep=%v", err, rep)
	}
}

func TestPilotCaseAliasedStopSignalAndSecurityGuards(t *testing.T) {
	// Case-aliased JSON key attempting to overwrite data_loss:true with DATA_LOSS:false must be rejected!
	dir := t.TempDir()
	m := makeBaselineWinning3PairManifest()
	raw, _ := json.Marshal(m)
	tampered := strings.Replace(string(raw), `"data_loss":false`, `"data_loss":true,"DATA_LOSS":false`, 1)
	p := filepath.Join(dir, "case-alias.json")
	if err := os.WriteFile(p, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := efficiency.LoadPilotManifest(p); err == nil || !strings.Contains(err.Error(), "case-aliased") {
		t.Fatalf("expected case-aliased key rejection, got %v", err)
	}

	// Non-canonical single uppercase key (DATA_LOSS) rejected too.
	tampered2 := strings.Replace(string(raw), `"data_loss":false`, `"DATA_LOSS":false`, 1)
	p2 := filepath.Join(dir, "noncanon.json")
	if err := os.WriteFile(p2, []byte(tampered2), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := efficiency.LoadPilotManifest(p2); err == nil || !strings.Contains(err.Error(), "non-canonical") {
		t.Fatalf("expected non-canonical key rejection, got %v", err)
	}

	// Missing self_check exclusion declaration must be protocol_violation.
	mExcl := makeBaselineWinning3PairManifest()
	mExcl.Pairs[0].Goals[1].SelfCheck.ExtraAgentOrMandatoryModel = nil
	repExcl, err := writeManifestAndAnalyze(t, mExcl, nil)
	if err != nil || repExcl.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("nil extra_agent_or_mandatory_model_call must yield protocol_violation: err=%v rep=%v", err, repExcl)
	}

	// Manual follow-up attempting to reuse ACP request_id or source_file rejected.
	mMan := makeBaselineWinning3PairManifest()
	mMan.Pairs[0].Goals[0].Attempts = append(mMan.Pairs[0].Goals[0].Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-man-dup",
		Kind:      efficiency.PilotAttemptManualFollowup,
		Status:    efficiency.PilotAttemptStatusCompleted,
		RequestID: "req-1b",
		Usage:     makeVerifiedUsage(100, 50, 50, 10, 1, 0.05),
	})
	if _, err := writeManifestAndAnalyze(t, mMan, nil); err == nil || !strings.Contains(err.Error(), "manual_followup must not set") {
		t.Fatalf("manual_followup with request_id must be rejected, got %v", err)
	}

	// Empty stats request JSON (only request_id, missing usage/window) must NOT pass reconciliation.
	mEmpty := makeBaselineWinning3PairManifest()
	mEmpty.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/empty-req.json"
	repEmpty, err := writeManifestAndAnalyze(t, mEmpty, map[string]any{
		"artifacts/empty-req.json": map[string]any{"request_id": "req-1b"},
	})
	if err != nil || repEmpty.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("request_id-only source_file must yield incomplete_data: err=%v rep=%v", err, repEmpty)
	}

	// Revmux artifact with gate_passed=true, gating_count=0, but a major finding in findings[] must fail.
	mRevBad := makeBaselineWinning3PairManifest()
	mRevBad.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/bad-rev.json"
	repRevBad, err := writeManifestAndAnalyze(t, mRevBad, map[string]any{
		"artifacts/bad-rev.json": map[string]any{
			"scope":        map[string]any{"task": "t1s", "run": "01-initial"},
			"sources":      map[string]any{"expected": 4, "reported": 4, "degraded": []string{}},
			"gate_passed":  true,
			"gating_count": 0,
			"findings":     []map[string]any{{"id": "hidden-major", "severity": "major"}},
			"stats":        map[string]any{"tokens": 2400},
		},
	})
	if err != nil || repRevBad.Decision != efficiency.PilotDecisionIncompleteData || repRevBad.SelfCheck.Goals[0].VerifiedFirstPass {
		t.Fatalf("revmux with hidden major finding must yield incomplete_data and verified_first_pass=false: err=%v decision=%v firstPass=%v",
			err, repRevBad.Decision, repRevBad.SelfCheck.Goals[0].VerifiedFirstPass)
	}

	// Artifact aliasing manifest itself must be rejected.
	mSelf := makeBaselineWinning3PairManifest()
	mSelf.Pairs[0].Goals[0].Attempts[0].SourceFile = "pilot.json"
	if _, err := writeManifestAndAnalyze(t, mSelf, nil); err == nil || !strings.Contains(err.Error(), "must not alias the manifest") {
		t.Fatalf("artifact aliasing manifest must be rejected, got %v", err)
	}
}

func TestPilotStopPrecedenceAccountingContractsAndRound2Guards(t *testing.T) {
	// Valid stop signal (data_loss=true) beats protocol_violation + incomplete_data.
	mStop := makeBaselineWinning3PairManifest()
	mStop.Pairs[0].Goals[1].PostAcceptance7d.DataLoss = bPtr(true)
	mStop.Pairs[0].Goals[1].CheckOrderMode = "parallel" // also protocol_violation
	mStop.Pairs[1].Goals[0].OwnerManualMS = nil         // also incomplete_data
	repStop, err := writeManifestAndAnalyze(t, mStop, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repStop.Decision != efficiency.PilotDecisionStop || !repStop.StopTriggered || repStop.EconomyClaimAllowed {
		t.Fatalf("valid data_loss stop must override violation+incomplete: decision=%s stop=%t econ=%t",
			repStop.Decision, repStop.StopTriggered, repStop.EconomyClaimAllowed)
	}

	// Missing stop declaration, aggregate_only accounting, unreconciled cancelled zero, and duplicate request_id.
	mNilStop := makeBaselineWinning3PairManifest()
	mNilStop.Pairs[0].Goals[1].PostAcceptance7d.DataLoss = nil
	if rep, err := writeManifestAndAnalyze(t, mNilStop, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("nil data_loss must yield incomplete_data: err=%v rep=%v", err, rep)
	}
	mAgg := makeBaselineWinning3PairManifest()
	mAgg.Pairs[0].Goals[0].Attempts[0].Usage.TokenAccountingBasis = efficiency.PilotAccountingAggregateOnly
	if rep, err := writeManifestAndAnalyze(t, mAgg, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("aggregate_only basis must yield incomplete_data: err=%v rep=%v", err, rep)
	}
	mZero := makeBaselineWinning3PairManifest()
	mZero.Pairs[0].Goals[0].Attempts[0].Status = efficiency.PilotAttemptStatusCancelled
	mZero.Pairs[0].Goals[0].Attempts[0].Usage = makeVerifiedUsage(0, 1000, 5000, 500, 6, 1.0)
	if rep, err := writeManifestAndAnalyze(t, mZero, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("unreconciled cancelled zero counter must yield incomplete_data: err=%v rep=%v", err, rep)
	}
	mDupReq := makeBaselineWinning3PairManifest()
	mDupReq.Pairs[1].Goals[0].Attempts[0].RequestID = mDupReq.Pairs[0].Goals[0].Attempts[0].RequestID
	if _, err := writeManifestAndAnalyze(t, mDupReq, nil); err == nil || !strings.Contains(err.Error(), "duplicate acp_request") {
		t.Fatalf("duplicate request_id must be rejected, got %v", err)
	}
}

func TestPilotACPCostCounterAndProfileReconciliation(t *testing.T) {
	// Linked ACP export with empty by_currency and missing cost turns leaves monetary_savings_confirmed=nil without blocking token decision.
	mEmptyCost := makeBaselineWinning3PairManifest()
	mEmptyCost.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/req-empty-cost.json"
	reqEmptyCost := map[string]any{
		"project_id": "proj-1",
		"request_id": "req-1b",
		"window":     map[string]any{"as_of": "2026-12-26T10:00:00Z"},
		"usage": map[string]any{
			"acp_turns":           6,
			"input_tokens":        map[string]any{"total": 4000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"output_tokens":       map[string]any{"total": 1000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_read_tokens":  map[string]any{"total": 5000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_write_tokens": map[string]any{"total": 500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"total_tokens":        map[string]any{"total": 10500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cost":                map[string]any{"by_currency": []any{}, "reported_turns": 0, "missing_turns": 6, "total_turns": 6},
		},
	}
	repEmptyCost, err := writeManifestAndAnalyze(t, mEmptyCost, map[string]any{
		"artifacts/req-empty-cost.json": reqEmptyCost,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repEmptyCost.Decision != efficiency.PilotDecisionContinuePilot {
		t.Fatalf("missing artifact cost must not block token decision, got %s (gaps=%v)", repEmptyCost.Decision, repEmptyCost.CompletenessGaps)
	}
	if len(repEmptyCost.CostComparison) != 1 || repEmptyCost.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("empty export cost must leave MonetarySavingsConfirmed=nil, got %+v", repEmptyCost.CostComparison)
	}

	// ACP counter denominator > acp_turns must yield incomplete_data.
	reqBadDenom := map[string]any{
		"project_id": "proj-1",
		"request_id": "req-1b",
		"window":     map[string]any{"as_of": "2026-12-26T10:00:00Z"},
		"usage": map[string]any{
			"acp_turns":           6,
			"input_tokens":        map[string]any{"total": 4000, "reported_turns": 7, "missing_turns": 0, "total_turns": 7},
			"output_tokens":       map[string]any{"total": 1000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_read_tokens":  map[string]any{"total": 5000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_write_tokens": map[string]any{"total": 500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"total_tokens":        map[string]any{"total": 10500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cost":                map[string]any{"by_currency": []any{}, "reported_turns": 0, "missing_turns": 6, "total_turns": 6},
		},
	}
	if rep, err := writeManifestAndAnalyze(t, mEmptyCost, map[string]any{"artifacts/req-empty-cost.json": reqBadDenom}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("counter reported_turns=7 on acp_turns=6 must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Request export with wrong developer profile must yield protocol_violation.
	reqWrongDev := map[string]any{
		"project_id": "proj-1",
		"request_id": "req-1b",
		"window":     map[string]any{"as_of": "2026-12-26T10:00:00Z"},
		"usage":      reqEmptyCost["usage"],
		"agents": []map[string]any{{
			"key": map[string]any{"role": "developer", "profile_key": "other-dev-profile", "configured_model": "model-a"},
		}},
	}
	if rep, err := writeManifestAndAnalyze(t, mEmptyCost, map[string]any{"artifacts/req-empty-cost.json": reqWrongDev}); err != nil || rep.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("wrong developer profile in stats request must yield protocol_violation: err=%v rep=%v", err, rep)
	}
}

func TestPilotRevmuxSourcesDurationSortedFindingsAndLoaderGuards(t *testing.T) {
	// Revmux artifact: omitted degraded, degraded agents roster, duration_ms > total_acceptance_ms, and deterministic sorted missing findings.
	mRev := makeBaselineWinning3PairManifest()
	mRev.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/rev.json"
	if rep, err := writeManifestAndAnalyze(t, mRev, map[string]any{
		"artifacts/rev.json": map[string]any{
			"scope":        map[string]any{"task": "t1s", "run": "01-initial"},
			"sources":      map[string]any{"expected": 4, "reported": 4},
			"gate_passed":  true,
			"gating_count": 0,
			"findings":     []any{},
			"stats":        map[string]any{"tokens": 2400},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.SelfCheck.Goals[0].VerifiedFirstPass {
		t.Fatalf("omitted sources.degraded must fail: err=%v decision=%v firstPass=%v", err, rep.Decision, rep.SelfCheck.Goals[0].VerifiedFirstPass)
	}
	if rep, err := writeManifestAndAnalyze(t, mRev, map[string]any{
		"artifacts/rev.json": map[string]any{
			"scope": map[string]any{"task": "t1s", "run": "01-initial"},
			"sources": map[string]any{
				"expected": 2, "reported": 2, "degraded": []string{},
				"agents": []map[string]any{
					{"name": "a1", "degraded": false},
					{"name": "a2", "degraded": true},
				},
			},
			"gate_passed":  true,
			"gating_count": 0,
			"findings":     []any{},
			"stats":        map[string]any{"tokens": 2400},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("degraded agent in revmux roster must fail: err=%v rep=%v", err, rep)
	}
	if rep, err := writeManifestAndAnalyze(t, mRev, map[string]any{
		"artifacts/rev.json": map[string]any{
			"scope":        map[string]any{"task": "t1s", "run": "01-initial"},
			"sources":      map[string]any{"expected": 2, "reported": 2, "degraded": []string{}},
			"gate_passed":  true,
			"gating_count": 0,
			"findings":     []any{},
			"stats":        map[string]any{"tokens": 2400, "duration_ms": 2_000_000},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("revmux duration_ms > total_acceptance_ms must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Deterministic ordering of missing gating findings diagnostics.
	mMiss := makeBaselineWinning3PairManifest()
	mMiss.Pairs[0].Goals[1].Attempts[1].Status = efficiency.PilotAttemptStatusFailed
	mMiss.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/rev-miss.json"
	repMiss, err := writeManifestAndAnalyze(t, mMiss, map[string]any{
		"artifacts/rev-miss.json": map[string]any{
			"scope":        map[string]any{"task": "t1s", "run": "01-initial"},
			"sources":      map[string]any{"expected": 2, "reported": 2, "degraded": []string{}},
			"gate_passed":  false,
			"gating_count": 2,
			"findings":     []map[string]any{{"id": "z-bug", "severity": "major"}, {"id": "a-bug", "severity": "critical"}},
			"stats":        map[string]any{"tokens": 2400},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	idxA, idxZ := -1, -1
	for i, g := range repMiss.CompletenessGaps {
		if strings.Contains(g, `"a-bug"`) {
			idxA = i
		}
		if strings.Contains(g, `"z-bug"`) {
			idxZ = i
		}
	}
	if idxA < 0 || idxZ < 0 || idxA >= idxZ {
		t.Fatalf("missing gating findings must be sorted deterministically, got gaps=%v", repMiss.CompletenessGaps)
	}
}

func TestPilotUnicodeFoldKeyAndFIFOArtifactRejection(t *testing.T) {
	dir := t.TempDir()
	artDir := filepath.Join(dir, "artifacts")
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "longs.json"),
		[]byte(`{"scope":{"task":"t1s","run":"01-initial"},"gate_passed":false,"gate_pa`+"\u017f"+`sed":true,"gating_count":0,"findings":[],"sources":{"expected":1,"reported":1,"degraded":[]},"stats":{"tokens":2400}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mLongS := makeBaselineWinning3PairManifest()
	mLongS.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/longs.json"
	rawLongS, _ := json.Marshal(mLongS)
	pLongS := filepath.Join(dir, "pilot-longs.json")
	if err := os.WriteFile(pLongS, rawLongS, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := efficiency.LoadPilotManifest(pLongS); err == nil || !strings.Contains(err.Error(), "case-aliased") {
		t.Fatalf("Unicode long-s aliased duplicate key must be rejected, got %v", err)
	}

	fifoPath := filepath.Join(artDir, "pipe.json")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo failed: %v", err)
	}
	mFIFO := makeBaselineWinning3PairManifest()
	mFIFO.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/pipe.json"
	rawFIFO, _ := json.Marshal(mFIFO)
	pFIFO := filepath.Join(dir, "pilot-fifo.json")
	if err := os.WriteFile(pFIFO, rawFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := efficiency.LoadPilotManifest(pFIFO); err == nil || !strings.Contains(err.Error(), "expected regular file") {
		t.Fatalf("FIFO source_file must be rejected without hanging, got %v", err)
	}
}

func TestPilotMultiCycleReviewChronologyAndInterleaving(t *testing.T) {
	// Valid Artel multi-cycle request: rounds 1 & 2 on t1b, passing round 3 on t1b-c2!
	m := makeBaselineWinning3PairManifest()
	m.Invariants.ReviewProfile = "custom-initial" // omitted review_confirm_profile must default to "hybrid-final"
	g := &m.Pairs[0].Goals[0]
	g.Attempts[0].SourceFile = "artifacts/multi-cycle-reviews.json"
	g.Attempts[2].Status = efficiency.PilotAttemptStatusFailed
	g.Attempts = append(g.Attempts, efficiency.PilotAttempt{
		AttemptID:  "p1-base-rev-3",
		Kind:       efficiency.PilotAttemptReviewRound,
		Status:     efficiency.PilotAttemptStatusPassed,
		RequestID:  "req-1b",
		Round:      iPtr(3),
		ReviewTask: "t1b-c2",
		ReviewRun:  "01-after-fix",
		Turns:      iPtr(1),
		Usage:      makeVerifiedUsage(900, 300, 800, 100, 1, 0.20),
	})
	g.RoundsToAccept = iPtr(3)
	g.ReviewReturns = append(g.ReviewReturns, efficiency.PilotReviewReturn{
		AttemptID: "p1-base-rev-2", Round: 2, FindingID: "f-r2", RuleID: "R1",
		Condition: "c", ObservedFailure: "f", Reproduction: "r", Classification: efficiency.PilotReturnNewDefect,
	})

	_, revExport := makeRealStoreExports()
	tok3 := int64(2100)
	revExport.Revmux.TotalRounds = 3
	revExport.Rounds[0].Profile = "custom-initial"
	revExport.Rounds[1].Profile = "hybrid-final"
	revExport.Rounds[1].State = domain.RequestReviewFailed
	revExport.Rounds[1].GatePassed = bPtr(false)
	revExport.Rounds[1].GatingCount = iPtr(1)
	revExport.Rounds = append(revExport.Rounds, store.RequestReviewRoundMetrics{
		Round:       3,
		RevmuxTask:  "t1b-c2",
		RevmuxRun:   "01-after-fix",
		Profile:     "hybrid-final",
		State:       domain.RequestReviewPassed,
		GatePassed:  bPtr(true),
		GatingCount: iPtr(0),
		Degraded:    bPtr(false),
		Sources:     &store.RequestReviewSourcesSummary{Expected: 2, Reported: 2, DegradedCount: 0},
		Revmux:      domain.RequestReviewTelemetry{Status: domain.RequestReviewTelemetryComplete, Tokens: &tok3},
	})

	rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/multi-cycle-reviews.json": revExport,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Decision != efficiency.PilotDecisionContinuePilot {
		t.Fatalf("valid multi-cycle -c2 review with default hybrid-final confirm profile must succeed, got %s (gaps=%v violations=%v)",
			rep.Decision, rep.CompletenessGaps, rep.ProtocolViolations)
	}
	if len(rep.Baseline.CostByStage[efficiency.PilotAttemptACPRequest]) != 1 || len(rep.Baseline.CostByStage[efficiency.PilotAttemptReviewRound]) != 1 {
		t.Fatalf("expected per-stage currency totals in CostByStage, got %+v", rep.Baseline.CostByStage)
	}

	// Interleaved chronology: A1 failed, B1 passed, A2 failed must NOT accept B1 as terminal!
	mInter := makeBaselineWinning3PairManifest()
	gI := &mInter.Pairs[0].Goals[0]
	gI.Attempts = append(gI.Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-base-acp-2", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusCompleted,
		RequestID: "req-1b-2", Turns: iPtr(2), Usage: makeVerifiedUsage(500, 100, 200, 50, 2, 0.2),
	})
	gI.Attempts[1].RequestID = "req-1b"
	gI.Attempts[2] = efficiency.PilotAttempt{
		AttemptID: "p1-base-rev-b1", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusPassed,
		RequestID: "req-1b-2", Round: iPtr(1), ReviewTask: "t1b-other", ReviewRun: "01-initial", Turns: iPtr(1),
		Usage: makeVerifiedUsage(500, 100, 200, 50, 1, 0.1),
	}
	gI.Attempts = append(gI.Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-base-rev-a2", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusFailed,
		RequestID: "req-1b", Round: iPtr(2), ReviewTask: "t1b", ReviewRun: "02-after-fix", Turns: iPtr(1),
		Usage: makeVerifiedUsage(500, 100, 200, 50, 1, 0.1),
	})
	gI.RoundsToAccept = iPtr(3)
	if repI, err := writeManifestAndAnalyze(t, mInter, nil); err != nil || repI.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("interleaved A1/B1/A2 chronology must yield incomplete_data: err=%v rep=%v", err, repI)
	}
}

func TestPilotRound3RegistryMoneyTimeRosterAndCaseFoldingGuards(t *testing.T) {
	// Missing ACP attempt or lone round 2 or missing manual_followup must block monetary_savings_confirmed.
	mDropACP := makeBaselineWinning3PairManifest()
	mDropACP.Pairs[1].Goals[1].Attempts = mDropACP.Pairs[1].Goals[1].Attempts[1:]
	repDropACP, err := writeManifestAndAnalyze(t, mDropACP, nil)
	if err != nil || repDropACP.Decision != efficiency.PilotDecisionIncompleteData || repDropACP.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("dropped ACP attempt must yield incomplete_data and nil monetary savings: err=%v decision=%v cost=%+v",
			err, repDropACP.Decision, repDropACP.CostComparison)
	}

	mManualMiss := makeBaselineWinning3PairManifest()
	mManualMiss.Pairs[1].Goals[1].Outcome = efficiency.PilotOutcomeAcceptedManualFollowup
	repMan, err := writeManifestAndAnalyze(t, mManualMiss, nil)
	if err != nil || repMan.Decision != efficiency.PilotDecisionIncompleteData || repMan.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("accepted_with_manual_followup without manual_followup attempt must fail and block monetary savings: err=%v decision=%v cost=%+v",
			err, repMan.Decision, repMan.CostComparison)
	}

	// Sequential reviews on one request: 90_000 + 90_000 = 180_000 > total_acceptance_ms 100_000.
	mSeqDur := makeBaselineWinning3PairManifest()
	mSeqDur.Pairs[0].Goals[0].Attempts[1].DurationMS = i64(90_000)
	mSeqDur.Pairs[0].Goals[0].Attempts[2].DurationMS = i64(90_000)
	mSeqDur.Pairs[0].Goals[0].TotalAcceptanceMS = i64(100_000)
	if rep, err := writeManifestAndAnalyze(t, mSeqDur, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("sequential review durations summing past total_acceptance_ms must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Case-folded AGENTS key and explicit null agents must be rejected/failed.
	mCaseAg := makeBaselineWinning3PairManifest()
	mCaseAg.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/case-agents.json"
	if _, err := writeManifestAndAnalyze(t, mCaseAg, map[string]any{
		"artifacts/case-agents.json": map[string]any{
			"scope":        map[string]any{"task": "t1s", "run": "01-initial"},
			"sources":      map[string]any{"expected": 1, "reported": 1, "degraded": []string{}, "AGENTS": []map[string]any{{"name": "a1", "degraded": true}}},
			"gate_passed":  true,
			"gating_count": 0,
			"findings":     []any{},
			"stats":        map[string]any{"tokens": 2400},
		},
	}); err == nil || !strings.Contains(err.Error(), "non-canonical") {
		t.Fatalf("case-folded AGENTS key must be rejected at load, got %v", err)
	}
	if rep, err := writeManifestAndAnalyze(t, mCaseAg, map[string]any{
		"artifacts/case-agents.json": map[string]any{
			"scope":        map[string]any{"task": "t1s", "run": "01-initial"},
			"sources":      map[string]any{"expected": 1, "reported": 1, "degraded": []string{}, "agents": nil},
			"gate_passed":  true,
			"gating_count": 0,
			"findings":     []any{},
			"stats":        map[string]any{"tokens": 2400},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("explicit null sources.agents must fail reconciliation: err=%v rep=%v", err, rep)
	}

	// Conflicting revmux reviewer actual_model across comparable first-round runs must yield protocol_violation.
	mRevModel := makeBaselineWinning3PairManifest()
	mRevModel.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/rev-m1.json"
	mRevModel.Pairs[1].Goals[1].Attempts[1].SourceFile = "artifacts/rev-m2.json"
	repRevModel, err := writeManifestAndAnalyze(t, mRevModel, map[string]any{
		"artifacts/rev-m1.json": map[string]any{
			"scope": map[string]any{"task": "t1s", "run": "01-initial"},
			"sources": map[string]any{
				"expected": 1, "reported": 1, "degraded": []string{},
				"agents": []map[string]any{{"name": "bugs+impl", "requested_model": "model-x", "actual_model": "model-x", "degraded": false}},
			},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
		"artifacts/rev-m2.json": map[string]any{
			"scope": map[string]any{"task": "t2s", "run": "01-initial"},
			"sources": map[string]any{
				"expected": 1, "reported": 1, "degraded": []string{},
				"agents": []map[string]any{{"name": "bugs+impl", "requested_model": "model-x", "actual_model": "model-y", "degraded": false}},
			},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
	})
	if err != nil || repRevModel.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("conflicting revmux reviewer actual_model must yield protocol_violation: err=%v rep=%v", err, repRevModel)
	}
}

func TestPilotFlowHistorySequenceDuplicatesAndOverflow(t *testing.T) {
	m := makeBaselineWinning3PairManifest()
	m.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh.json"
	validWin := map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"}

	// Missing window on flow_history_file must fail and block monetary_savings_confirmed.
	if rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/fh.json": map[string]any{
			"project_id": "proj-1",
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 1, "request_id": "req-1s", "review_rounds": 1}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("flow_history without window must yield incomplete_data and nil monetary savings: err=%v rep=%v", err, rep)
	}

	// Lone attempt_seq=2 (gap at 1) must fail.
	if rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/fh.json": map[string]any{
			"project_id": "proj-1",
			"window":     validWin,
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 2, "request_id": "req-1s", "review_rounds": 1}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("attempt_seq=2 without 1 must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Duplicate request_id with attempts_count=2 must fail.
	if rep, err := writeManifestAndAnalyze(t, m, map[string]any{
		"artifacts/fh.json": map[string]any{
			"project_id": "proj-1",
			"window":     validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "attempts_count": 2},
				"attempts": []map[string]any{
					{"attempt_seq": 1, "request_id": "req-1s", "review_rounds": 1},
					{"attempt_seq": 2, "request_id": "req-1s", "review_rounds": 0},
				},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("duplicate request_id in flow_history must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// Overflowing review_rounds sum (MaxInt64 + 1) must fail cleanly instead of wrapping negative.
	m2 := makeBaselineWinning3PairManifest()
	m2.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-ov.json"
	m2.Pairs[0].Goals[1].Attempts = append(m2.Pairs[0].Goals[1].Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-sc-acp-2", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusCompleted,
		RequestID: "req-1s-2", Turns: iPtr(1), Usage: makeVerifiedUsage(100, 50, 50, 10, 1, 0.05),
	})
	if rep, err := writeManifestAndAnalyze(t, m2, map[string]any{
		"artifacts/fh-ov.json": map[string]any{
			"project_id": "proj-1",
			"window":     validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "attempts_count": 2},
				"attempts": []map[string]any{
					{"attempt_seq": 1, "request_id": "req-1s", "review_rounds": math.MaxInt64},
					{"attempt_seq": 2, "request_id": "req-1s-2", "review_rounds": 1},
				},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("overflowing flow_history review_rounds must yield incomplete_data: err=%v rep=%v", err, rep)
	}
}

func TestPilotRound4FlowSequenceReverseStatsAndStageModels(t *testing.T) {
	// 1. Linked flow sequence: listing B-fail before A-pass must fail cleanly (with ample time budget and classified return).
	mSeq := makeBaselineWinning3PairManifest()
	g := &mSeq.Pairs[0].Goals[1]
	g.FlowHistoryFile = "artifacts/flow-ab.json"
	g.TotalAcceptanceMS = i64(250_000)
	g.Attempts = []efficiency.PilotAttempt{
		{AttemptID: "a-acp", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusCompleted, RequestID: "req-A", Turns: iPtr(2), Usage: makeVerifiedUsage(1000, 300, 1000, 100, 2, 0.3)},
		{AttemptID: "b-acp", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusCompleted, RequestID: "req-B", Turns: iPtr(2), Usage: makeVerifiedUsage(1000, 300, 1000, 100, 2, 0.3)},
		{AttemptID: "b-rev-1", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusFailed, RequestID: "req-B", Round: iPtr(1), ReviewTask: "tB", ReviewRun: "01-initial", Turns: iPtr(1), DurationMS: i64(90_000), Usage: makeVerifiedUsage(400, 100, 400, 50, 1, 0.1)},
		{AttemptID: "a-rev-1", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusPassed, RequestID: "req-A", Round: iPtr(1), ReviewTask: "tA", ReviewRun: "01-initial", Turns: iPtr(1), DurationMS: i64(90_000), Usage: makeVerifiedUsage(400, 100, 400, 50, 1, 0.1)},
	}
	g.ReviewReturns = []efficiency.PilotReviewReturn{{
		AttemptID: "b-rev-1", Round: 1, FindingID: "fb-1", RuleID: "R1",
		Condition: "c", ObservedFailure: "f", Reproduction: "r", Classification: efficiency.PilotReturnNewDefect,
	}}
	g.RoundsToAccept = iPtr(2)
	flowAB := map[string]any{
		"project_id": "proj-1",
		"window":     map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"},
		"unit": map[string]any{
			"item": map[string]any{"unit_id": "u-ab", "attempts_count": 2},
			"attempts": []map[string]any{
				{"attempt_seq": 1, "request_id": "req-A", "review_rounds": 1},
				{"attempt_seq": 2, "request_id": "req-B", "review_rounds": 1},
			},
		},
	}
	if rep, err := writeManifestAndAnalyze(t, mSeq, map[string]any{"artifacts/flow-ab.json": flowAB}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("out-of-flow-order B-fail then A-pass must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// 2. Per-request flow review count mismatch (A=1, B=1 in flow vs A=0, B=2 in manifest) with ample time budget.
	g.Attempts[2] = efficiency.PilotAttempt{AttemptID: "b-rev-1", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusFailed, RequestID: "req-B", Round: iPtr(1), ReviewTask: "tB", ReviewRun: "01-initial", Turns: iPtr(1), DurationMS: i64(90_000), Usage: makeVerifiedUsage(400, 100, 400, 50, 1, 0.1)}
	g.Attempts[3] = efficiency.PilotAttempt{AttemptID: "b-rev-2", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusPassed, RequestID: "req-B", Round: iPtr(2), ReviewTask: "tB", ReviewRun: "02-after-fix", Turns: iPtr(1), DurationMS: i64(90_000), Usage: makeVerifiedUsage(400, 100, 400, 50, 1, 0.1)}
	if rep, err := writeManifestAndAnalyze(t, mSeq, map[string]any{"artifacts/flow-ab.json": flowAB}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("per-request review_rounds mismatch (A=0,B=2 vs A=1,B=1) must fail: err=%v rep=%v", err, rep)
	}

	// 3. Correct order A-fail (90k) then B-pass (90k) with total_acceptance_ms=100_000 must fail sequential flow duration bound!
	g.Attempts[2] = efficiency.PilotAttempt{AttemptID: "a-rev-1", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusFailed, RequestID: "req-A", Round: iPtr(1), ReviewTask: "tA", ReviewRun: "01-initial", Turns: iPtr(1), DurationMS: i64(90_000), Usage: makeVerifiedUsage(400, 100, 400, 50, 1, 0.1)}
	g.Attempts[3] = efficiency.PilotAttempt{AttemptID: "b-rev-1", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusPassed, RequestID: "req-B", Round: iPtr(1), ReviewTask: "tB", ReviewRun: "01-initial", Turns: iPtr(1), DurationMS: i64(90_000), Usage: makeVerifiedUsage(400, 100, 400, 50, 1, 0.1)}
	g.ReviewReturns = []efficiency.PilotReviewReturn{{
		AttemptID: "a-rev-1", Round: 1, FindingID: "fa-1", RuleID: "R1",
		Condition: "c", ObservedFailure: "f", Reproduction: "r", Classification: efficiency.PilotReturnNewDefect,
	}}
	g.TotalAcceptanceMS = i64(100_000)
	if rep, err := writeManifestAndAnalyze(t, mSeq, map[string]any{"artifacts/flow-ab.json": flowAB}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("sequential flow reviews 90k+90k > 100k must fail: err=%v rep=%v", err, rep)
	}

	// 4. Historical flow window cutoff (to < as_of) must fail.
	g.TotalAcceptanceMS = i64(250_000)
	flowCutoff := map[string]any{
		"project_id": "proj-1",
		"window":     map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:00:00Z"},
		"unit":       flowAB["unit"],
	}
	if rep, err := writeManifestAndAnalyze(t, mSeq, map[string]any{"artifacts/flow-ab.json": flowCutoff}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("flow history window.to < window.as_of must yield incomplete_data: err=%v rep=%v", err, rep)
	}
}

func TestPilotRound4StaleStatsReviewsStageModelsAndTerminalMoney(t *testing.T) {
	// 1. Stale stats reviews snapshot (total_rounds=1 with only round 1 while manifest claims round 2 pass; or request_state=in_progress with rounds=[]).
	mStale := makeBaselineWinning3PairManifest()
	mStale.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/stale-reviews.json"
	_, revExport := makeRealStoreExports()
	revStale1 := revExport
	revStale1.Revmux.TotalRounds = 1
	revStale1.Rounds = revExport.Rounds[:1]
	if rep, err := writeManifestAndAnalyze(t, mStale, map[string]any{"artifacts/stale-reviews.json": revStale1}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("stale stats reviews omitting manifest round 2 must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	mInProg := makeBaselineWinning3PairManifest()
	mInProg.Pairs[0].Goals[1].Attempts[0].SourceFile = "artifacts/inprog-reviews.json"
	revEmpty := revExport
	revEmpty.RequestID = "req-1s"
	revEmpty.RequestState = "in_progress"
	revEmpty.Revmux.TotalRounds = 0
	revEmpty.Rounds = []store.RequestReviewRoundMetrics{}
	revEmpty.ACP.Totals.Usage.ACPTurns = 4
	revEmpty.ACP.Totals.Usage.InputTokens = store.UsageCounter{Total: i64(3000), ReportedTurns: 4, TotalTurns: 4}
	revEmpty.ACP.Totals.Usage.OutputTokens = store.UsageCounter{Total: i64(1000), ReportedTurns: 4, TotalTurns: 4}
	revEmpty.ACP.Totals.Usage.CachedReadTokens = store.UsageCounter{Total: i64(5000), ReportedTurns: 4, TotalTurns: 4}
	revEmpty.ACP.Totals.Usage.CachedWriteTokens = store.UsageCounter{Total: i64(500), ReportedTurns: 4, TotalTurns: 4}
	revEmpty.ACP.Totals.Usage.TotalTokens = store.UsageCounter{Total: i64(9500), ReportedTurns: 4, TotalTurns: 4}
	revEmpty.ACP.Totals.Usage.Cost = store.UsageCostSummary{ByCurrency: []store.CurrencyCost{{Currency: "USD", Total: f64(1.0), ReportedTurns: 4}}, ReportedTurns: 4, TotalTurns: 4}
	if rep, err := writeManifestAndAnalyze(t, mInProg, map[string]any{"artifacts/inprog-reviews.json": revEmpty}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("stale in_progress/0-round stats reviews against passing manifest review must fail: err=%v rep=%v", err, rep)
	}

	// 2. Conflicting revmux stats.stages synthesis model across comparable runs yields protocol_violation.
	mStageMod := makeBaselineWinning3PairManifest()
	mStageMod.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/rev-s1.json"
	mStageMod.Pairs[1].Goals[1].Attempts[1].SourceFile = "artifacts/rev-s2.json"
	if rep, err := writeManifestAndAnalyze(t, mStageMod, map[string]any{
		"artifacts/rev-s1.json": map[string]any{
			"scope": map[string]any{"task": "t1s", "run": "01-initial"}, "sources": map[string]any{"expected": 1, "reported": 1, "degraded": []string{}},
			"gate_passed": true, "gating_count": 0, "findings": []any{},
			"stats": map[string]any{"tokens": 2400, "stages": []map[string]any{{"name": "synthesis", "model": "model-alpha"}}},
		},
		"artifacts/rev-s2.json": map[string]any{
			"scope": map[string]any{"task": "t2s", "run": "01-initial"}, "sources": map[string]any{"expected": 1, "reported": 1, "degraded": []string{}},
			"gate_passed": true, "gating_count": 0, "findings": []any{},
			"stats": map[string]any{"tokens": 2400, "stages": []map[string]any{{"name": "synthesis", "model": "model-beta"}}},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("conflicting revmux synthesis stage model must yield protocol_violation: err=%v rep=%v", err, rep)
	}

	// 3. Non-passing terminal review or omitted rounds_to_accept must block monetary_savings_confirmed.
	mTermFail := makeBaselineWinning3PairManifest()
	mTermFail.Pairs[0].Goals[0].Attempts = mTermFail.Pairs[0].Goals[0].Attempts[:2] // drop passing round 2, leaving failed round 1
	mTermFail.Pairs[0].Goals[0].RoundsToAccept = iPtr(1)
	if rep, err := writeManifestAndAnalyze(t, mTermFail, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("failed terminal review on accepted goal must block monetary_savings_confirmed: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
	mNilRounds := makeBaselineWinning3PairManifest()
	mNilRounds.Pairs[0].Goals[0].RoundsToAccept = nil
	if rep, err := writeManifestAndAnalyze(t, mNilRounds, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("omitted rounds_to_accept on accepted goal must block monetary_savings_confirmed: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
}

func TestPilotRound5MultiRequestOpenStateFlowTelemetryAndFailedReturns(t *testing.T) {
	// 1. Multi-request goal with zero-round stats reviews exports and an unbound manifest review must fail and block monetary savings.
	mMulti := makeBaselineWinning3PairManifest()
	gM := &mMulti.Pairs[0].Goals[1]
	gM.Attempts[0].SourceFile = "artifacts/rev-m1.json"
	gM.Attempts = append(gM.Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-sc-acp-2", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusCompleted,
		RequestID: "req-1s-2", SourceFile: "artifacts/rev-m2.json", Turns: iPtr(4), Usage: makeVerifiedUsage(3000, 1000, 5000, 500, 4, 1.0),
	})
	_, baseRev := makeRealStoreExports()
	zeroRev := func(reqID string) store.RequestReviewsMetricsReport {
		r := baseRev
		r.RequestID = reqID
		r.RequestState = "done"
		r.Revmux = store.RequestReviewRevmuxSummary{TotalRounds: 0, ActiveRounds: 0}
		r.Rounds = []store.RequestReviewRoundMetrics{}
		r.ACP.Totals.Usage.ACPTurns = 4
		r.ACP.Totals.Usage.InputTokens = store.UsageCounter{Total: i64(3000), ReportedTurns: 4, TotalTurns: 4}
		r.ACP.Totals.Usage.OutputTokens = store.UsageCounter{Total: i64(1000), ReportedTurns: 4, TotalTurns: 4}
		r.ACP.Totals.Usage.CachedReadTokens = store.UsageCounter{Total: i64(5000), ReportedTurns: 4, TotalTurns: 4}
		r.ACP.Totals.Usage.CachedWriteTokens = store.UsageCounter{Total: i64(500), ReportedTurns: 4, TotalTurns: 4}
		r.ACP.Totals.Usage.TotalTokens = store.UsageCounter{Total: i64(9500), ReportedTurns: 4, TotalTurns: 4}
		r.ACP.Totals.Usage.Cost = store.UsageCostSummary{ByCurrency: []store.CurrencyCost{{Currency: "USD", Total: f64(1.0), ReportedTurns: 4}}, ReportedTurns: 4, TotalTurns: 4}
		return r
	}
	if rep, err := writeManifestAndAnalyze(t, mMulti, map[string]any{
		"artifacts/rev-m1.json": zeroRev("req-1s"),
		"artifacts/rev-m2.json": zeroRev("req-1s-2"),
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("unbound review on multi-request goal with stats reviews must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 2. Narrowed ACP export or open flow.state="in_progress" must block monetary savings and yield incomplete_data.
	mNarrow := makeBaselineWinning3PairManifest()
	mNarrow.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/req-narrow.json"
	reqBase := map[string]any{
		"project_id": "proj-1", "request_id": "req-1b",
		"flow":   map[string]any{"state": "done"},
		"window": map[string]any{"as_of": "2026-12-26T10:00:00Z", "from": "2026-12-25T00:00:00Z"},
		"usage": map[string]any{
			"acp_turns":           6,
			"input_tokens":        map[string]any{"total": 4000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"output_tokens":       map[string]any{"total": 1000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_read_tokens":  map[string]any{"total": 5000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_write_tokens": map[string]any{"total": 500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"total_tokens":        map[string]any{"total": 10500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cost":                map[string]any{"by_currency": []map[string]any{{"currency": "USD", "total": 1.0, "reported_turns": 6}}, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
		},
	}
	if rep, err := writeManifestAndAnalyze(t, mNarrow, map[string]any{"artifacts/req-narrow.json": reqBase}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("narrowed ACP export must invalidate monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
	reqBase["window"] = map[string]any{"as_of": "2026-12-26T10:00:00Z"}
	reqBase["flow"] = map[string]any{"state": "in_progress"}
	mNarrow.Pairs[0].Goals[0].Attempts[0].Status = efficiency.PilotAttemptStatusPassed
	if rep, err := writeManifestAndAnalyze(t, mNarrow, map[string]any{"artifacts/req-narrow.json": reqBase}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("open stats request flow.state=in_progress must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 3. Linked failed revmux contradicting manifest passing terminal review must block monetary_savings_confirmed.
	mFailRev := makeBaselineWinning3PairManifest()
	mFailRev.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/fail-rev.json"
	if rep, err := writeManifestAndAnalyze(t, mFailRev, map[string]any{
		"artifacts/fail-rev.json": map[string]any{
			"scope": map[string]any{"task": "t1s", "run": "01-initial"}, "sources": map[string]any{"expected": 2, "reported": 2, "degraded": []string{}},
			"gate_passed": false, "gating_count": 1, "findings": []map[string]any{{"id": "f-block", "severity": "major"}},
			"stats": map[string]any{"tokens": 2400},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("failed revmux contradicting passing terminal review must block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
}

func TestPilotRound5SequentialACPFlowBoundsReviewTokensAndFailedReturns(t *testing.T) {
	// 1. Sequential flow requests: A has ACP duration 90k (0 reviews), B has review duration 90k -> lower bound 180k > 100k!
	mFlowACP := makeBaselineWinning3PairManifest()
	g := &mFlowACP.Pairs[0].Goals[1]
	g.FlowHistoryFile = "artifacts/flow-acp-rev.json"
	g.Attempts = []efficiency.PilotAttempt{
		{AttemptID: "a-acp", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusFailed, RequestID: "req-A", Turns: iPtr(2), DurationMS: i64(90_000), Usage: makeVerifiedUsage(1000, 300, 1000, 100, 2, 0.3)},
		{AttemptID: "b-acp", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusCompleted, RequestID: "req-B", Turns: iPtr(2), Usage: makeVerifiedUsage(1000, 300, 1000, 100, 2, 0.3)},
		{AttemptID: "b-rev-1", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusPassed, RequestID: "req-B", Round: iPtr(1), ReviewTask: "tB", ReviewRun: "01-initial", Turns: iPtr(1), DurationMS: i64(90_000), Usage: makeVerifiedUsage(400, 100, 400, 50, 1, 0.1)},
	}
	g.TotalAcceptanceMS = i64(100_000)
	flowACPRev := map[string]any{
		"project_id": "proj-1",
		"window":     map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"},
		"unit": map[string]any{
			"item": map[string]any{"unit_id": "u-ar", "attempts_count": 2},
			"attempts": []map[string]any{
				{"attempt_seq": 1, "request_id": "req-A", "review_rounds": 0},
				{"attempt_seq": 2, "request_id": "req-B", "review_rounds": 1},
			},
		},
	}
	if rep, err := writeManifestAndAnalyze(t, mFlowACP, map[string]any{"artifacts/flow-acp-rev.json": flowACPRev}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("sequential flow ACP A (90k) + review B (90k) > 100k must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// 2. Flow review_telemetry.known_tokens=800_000 vs manifest 2400 must fail and block monetary savings.
	mFlowTok := makeBaselineWinning3PairManifest()
	mFlowTok.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/flow-tok.json"
	if rep, err := writeManifestAndAnalyze(t, mFlowTok, map[string]any{
		"artifacts/flow-tok.json": map[string]any{
			"project_id": "proj-1",
			"window":     map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"},
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u-tok", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "review_rounds": 1,
					"review_telemetry": map[string]any{"total_rounds": 1, "complete_rounds": 1, "known_tokens": 800000},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("flow review_telemetry.known_tokens mismatch must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 3. Failed review round without any classified review_return (no artifact) must yield incomplete_data.
	mFailNoRet := makeBaselineWinning3PairManifest()
	mFailNoRet.Pairs[0].Goals[0].ReviewReturns = nil
	if rep, err := writeManifestAndAnalyze(t, mFailNoRet, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("failed review_round with 0 review_returns must yield incomplete_data: err=%v rep=%v", err, rep)
	}
}

func TestPilotRound6FlowUsageStateProjectAndRevmuxRegistryGuards(t *testing.T) {
	validWin := map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"}

	// 1. Flow attempt state=in_progress, flow ACP usage 800_000 vs manifest 9500, and cross-project flow must all fail & block monetary savings.
	mFlow := makeBaselineWinning3PairManifest()
	mFlow.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/flow.json"
	if rep, err := writeManifestAndAnalyze(t, mFlow, map[string]any{
		"artifacts/flow.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 1, "request_id": "req-1s", "state": "in_progress", "review_rounds": 1}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("flow attempt state=in_progress must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
	if rep, err := writeManifestAndAnalyze(t, mFlow, map[string]any{
		"artifacts/flow.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1,
					"usage": map[string]any{"acp_turns": 4, "total_tokens": map[string]any{"total": 800000, "reported_turns": 4, "total_turns": 4}},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("flow attempt usage 800000 vs manifest 9500 must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
	if rep, err := writeManifestAndAnalyze(t, mFlow, map[string]any{
		"artifacts/flow.json": map[string]any{
			"project_id": "other-project", "window": validWin,
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("cross-project flow history must block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 2. Standalone revmux scope mismatch or incomplete sources (3/4) on passing review must block monetary savings.
	mRev := makeBaselineWinning3PairManifest()
	mRev.Pairs[0].Goals[1].Attempts[1].SourceFile = "artifacts/rev-bad.json"
	if rep, err := writeManifestAndAnalyze(t, mRev, map[string]any{
		"artifacts/rev-bad.json": map[string]any{
			"scope": map[string]any{"task": "wrong-task", "run": "01-initial"}, "sources": map[string]any{"expected": 4, "reported": 4, "degraded": []string{}},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("revmux scope mismatch on passing review must block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
	if rep, err := writeManifestAndAnalyze(t, mRev, map[string]any{
		"artifacts/rev-bad.json": map[string]any{
			"scope": map[string]any{"task": "t1s", "run": "01-initial"}, "sources": map[string]any{"expected": 4, "reported": 3, "degraded": []string{"s4"}},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("revmux incomplete sources (3/4) on passing review must block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
}

func TestPilotRound6StatusAutonomyWallClockAndRetryProfileGuards(t *testing.T) {
	// 1. Ambiguous "completed" status on review_round must be rejected at load.
	mCompRev := makeBaselineWinning3PairManifest()
	mCompRev.Pairs[0].Goals[0].Attempts[1].Status = efficiency.PilotAttemptStatusCompleted
	if _, err := writeManifestAndAnalyze(t, mCompRev, nil); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("completed status on review_round must be rejected, got %v", err)
	}

	// 2. Non-finished ACP status on accepted goal or open stats request with non-finished status must fail & block monetary savings.
	mBlockedACP := makeBaselineWinning3PairManifest()
	mBlockedACP.Pairs[0].Goals[1].Attempts[0].Status = efficiency.PilotAttemptStatusBlocked
	if rep, err := writeManifestAndAnalyze(t, mBlockedACP, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("accepted goal with blocked terminal ACP must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 3. accepted_autonomous contradicting manual_followup OR linked external_completion(human), plus linked ACP wall_clock_active_ms > total_acceptance_ms.
	mAutoMan := makeBaselineWinning3PairManifest()
	mAutoMan.Pairs[0].Goals[1].Attempts = append(mAutoMan.Pairs[0].Goals[1].Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-sc-man-1", Kind: efficiency.PilotAttemptManualFollowup, Status: efficiency.PilotAttemptStatusCompleted,
		Turns: iPtr(1), Usage: makeVerifiedUsage(100, 50, 50, 10, 1, 0.05),
	})
	if rep, err := writeManifestAndAnalyze(t, mAutoMan, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("accepted_autonomous with manual_followup attempt must fail: err=%v rep=%v", err, rep)
	}

	mExt := makeBaselineWinning3PairManifest()
	mExt.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/req-ext.json"
	reqExt := map[string]any{
		"project_id": "proj-1", "request_id": "req-1b",
		"flow":                map[string]any{"state": "closed_external"},
		"window":              map[string]any{"as_of": "2026-12-26T10:00:00Z"},
		"external_completion": map[string]any{"request_id": "req-1b", "claimed": map[string]any{"assistance_source": "human"}},
		"usage": map[string]any{
			"acp_turns":           6,
			"input_tokens":        map[string]any{"total": 4000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"output_tokens":       map[string]any{"total": 1000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_read_tokens":  map[string]any{"total": 5000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_write_tokens": map[string]any{"total": 500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"total_tokens":        map[string]any{"total": 10500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cost":                map[string]any{"by_currency": []map[string]any{{"currency": "USD", "total": 1.0, "reported_turns": 6}}, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
		},
	}
	if rep, err := writeManifestAndAnalyze(t, mExt, map[string]any{"artifacts/req-ext.json": reqExt}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("accepted_autonomous with human external_completion must fail: err=%v rep=%v", err, rep)
	}

	// Linked ACP effort.total.wall_clock_active_ms=180_000 > total_acceptance_ms=100_000 must fail.
	reqWall := map[string]any{
		"project_id": "proj-1", "request_id": "req-1b",
		"flow":   map[string]any{"state": "done"},
		"effort": map[string]any{"total": map[string]any{"wall_clock_active_ms": 180000}},
		"window": map[string]any{"as_of": "2026-12-26T10:00:00Z"},
		"usage":  reqExt["usage"],
	}
	if rep, err := writeManifestAndAnalyze(t, mExt, map[string]any{"artifacts/req-ext.json": reqWall}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("linked ACP wall_clock_active_ms 180k > total_acceptance_ms 100k must fail: err=%v rep=%v", err, rep)
	}

	// 4. Standalone revmux retry after blocked round 1 stays in initial profile (hybrid), so conflicting model against another round-1 run triggers protocol_violation!
	mRetryProf := makeBaselineWinning3PairManifest()
	gS := &mRetryProf.Pairs[0].Goals[1]
	gS.Attempts = []efficiency.PilotAttempt{
		gS.Attempts[0],
		{AttemptID: "p1-sc-rev-blk", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusBlocked, Round: iPtr(1), ReviewTask: "t1s", ReviewRun: "01-initial", Turns: iPtr(1), Usage: makeVerifiedUsage(500, 100, 200, 50, 1, 0.1)},
		{AttemptID: "p1-sc-rev-2", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusPassed, Round: iPtr(2), ReviewTask: "t1s", ReviewRun: "02-retry", SourceFile: "artifacts/rev-retry.json", Turns: iPtr(1), Usage: makeVerifiedUsage(800, 500, 1000, 100, 1, 0.25)},
	}
	gS.RoundsToAccept = iPtr(2)
	mRetryProf.Pairs[1].Goals[1].Attempts[1].SourceFile = "artifacts/rev-p2.json"
	if rep, err := writeManifestAndAnalyze(t, mRetryProf, map[string]any{
		"artifacts/rev-retry.json": map[string]any{
			"scope": map[string]any{"task": "t1s", "run": "02-retry"},
			"sources": map[string]any{
				"expected": 1, "reported": 1, "degraded": []string{},
				"agents": []map[string]any{{"name": "bugs+impl", "actual_model": "model-drift", "degraded": false}},
			},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
		"artifacts/rev-p2.json": map[string]any{
			"scope": map[string]any{"task": "t2s", "run": "01-initial"},
			"sources": map[string]any{
				"expected": 1, "reported": 1, "degraded": []string{},
				"agents": []map[string]any{{"name": "bugs+impl", "actual_model": "model-base", "degraded": false}},
			},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("retry after blocked round 1 must remain in initial profile and detect model drift: err=%v rep=%v", err, rep)
	}
}

func TestPilotRound7ClosedExternalFlowOverflowReverseAndNonOverlapGuards(t *testing.T) {
	validWin := map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"}

	// 1. stats reviews request_state=closed_external contradicts accepted_autonomous without external_completion field.
	mClosedExt := makeBaselineWinning3PairManifest()
	mClosedExt.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/rev-ext.json"
	_, revExport := makeRealStoreExports()
	revClosedExt := revExport
	revClosedExt.RequestState = "closed_external"
	if rep, err := writeManifestAndAnalyze(t, mClosedExt, map[string]any{"artifacts/rev-ext.json": revClosedExt}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("closed_external stats reviews must block accepted_autonomous and monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 2. Flow-history usage overflow (total:null, overflow:true) and missing_turns (3/4) must fail & block monetary savings.
	mFlow := makeBaselineWinning3PairManifest()
	mFlow.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-ov.json"
	if rep, err := writeManifestAndAnalyze(t, mFlow, map[string]any{
		"artifacts/fh-ov.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "created_at": "2026-12-26T10:00:00Z", "review_rounds": 1,
					"usage": map[string]any{"acp_turns": 4, "total_tokens": map[string]any{"total": nil, "overflow": true, "reported_turns": 4, "total_turns": 4}},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("flow usage overflow must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
	if rep, err := writeManifestAndAnalyze(t, mFlow, map[string]any{
		"artifacts/fh-ov.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "created_at": "2026-12-26T10:00:00Z", "review_rounds": 1,
					"usage": map[string]any{
						"acp_turns":           4,
						"input_tokens":        map[string]any{"total": 2000, "reported_turns": 3, "missing_turns": 1, "total_turns": 4},
						"output_tokens":       map[string]any{"total": 1000, "reported_turns": 4, "total_turns": 4},
						"cached_read_tokens":  map[string]any{"total": 5000, "reported_turns": 4, "total_turns": 4},
						"cached_write_tokens": map[string]any{"total": 500, "reported_turns": 4, "total_turns": 4},
						"total_tokens":        map[string]any{"total": 8500, "reported_turns": 3, "missing_turns": 1, "total_turns": 4},
					},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("flow usage missing_turns must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 3. Flow-history omitting manifest ACP request B must fail & block monetary savings.
	mFlowMiss := makeBaselineWinning3PairManifest()
	gFM := &mFlowMiss.Pairs[0].Goals[1]
	gFM.FlowHistoryFile = "artifacts/fh-a-only.json"
	gFM.Attempts[1].RequestID = "req-1s"
	gFM.Attempts = append(gFM.Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-sc-acp-b", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusBlocked,
		RequestID: "req-1s-b", Turns: iPtr(1), Usage: makeVerifiedUsage(100, 50, 50, 10, 1, 0.05),
	})
	if rep, err := writeManifestAndAnalyze(t, mFlowMiss, map[string]any{
		"artifacts/fh-a-only.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("manifest ACP request absent from flow_history must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}
}

func TestPilotRound7TerminalBindingNonOverlapAndAmbiguousStandaloneFail(t *testing.T) {
	// 1. Without flow history: completed A (with passing review bound to A) followed by completed B (no review) must fail!
	mNoFlow := makeBaselineWinning3PairManifest()
	gNF := &mNoFlow.Pairs[0].Goals[1]
	gNF.Attempts[1].RequestID = "req-1s"
	gNF.Attempts = append(gNF.Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-sc-acp-b", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusCompleted,
		RequestID: "req-1s-b", Turns: iPtr(2), Usage: makeVerifiedUsage(500, 100, 200, 50, 2, 0.2),
	})
	if rep, err := writeManifestAndAnalyze(t, mNoFlow, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.SelfCheck.Goals[0].VerifiedFirstPass || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("terminal review on A when terminal ACP is B must fail: err=%v decision=%v firstPass=%v cost=%+v", err, rep.Decision, rep.SelfCheck.Goals[0].VerifiedFirstPass, rep.CostComparison)
	}

	// 2. Stats reviews request_id mismatch on review attempt must block monetary_savings_confirmed.
	mReqMis := makeBaselineWinning3PairManifest()
	mReqMis.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/rev-mis.json"
	mReqMis.Pairs[0].Goals[0].Attempts = append(mReqMis.Pairs[0].Goals[0].Attempts, efficiency.PilotAttempt{
		AttemptID: "p1-base-acp-2", Kind: efficiency.PilotAttemptACPRequest, Status: efficiency.PilotAttemptStatusCompleted,
		RequestID: "req-1b-2", Turns: iPtr(1), Usage: makeVerifiedUsage(100, 50, 50, 10, 1, 0.05),
	})
	mReqMis.Pairs[0].Goals[0].Attempts[1].RequestID = "req-1b-2"
	mReqMis.Pairs[0].Goals[0].Attempts[2].RequestID = "req-1b-2"
	_, revExport := makeRealStoreExports()
	if rep, err := writeManifestAndAnalyze(t, mReqMis, map[string]any{"artifacts/rev-mis.json": revExport}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("stats reviews request_id mismatch must block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 3. Same-request Artel-scheduled ACP wall_clock_active_ms (90k) + stats reviews review duration (45k) > total_acceptance_ms (105k).
	mNonOv := makeBaselineWinning3PairManifest()
	mNonOv.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/rev-nonov.json"
	mNonOv.Pairs[0].Goals[0].TotalAcceptanceMS = i64(105_000)
	revNonOv := revExport
	revNonOv.ACP.Totals.Effort.Total.WallClockActiveMS = i64(90_000)
	d1, d2 := int64(25_000), int64(20_000)
	revNonOv.Rounds[0].Revmux.DurationMS = &d1
	revNonOv.Rounds[1].Revmux.DurationMS = &d2
	if rep, err := writeManifestAndAnalyze(t, mNonOv, map[string]any{"artifacts/rev-nonov.json": revNonOv}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("Artel-scheduled ACP (90k) + review (45k) > total_acceptance_ms (105k) must fail: err=%v rep=%v", err, rep)
	}

	// 4. Clean standalone failing revmux report paired with manifest status=blocked without stats reviews must fail.
	mAmbig := makeBaselineWinning3PairManifest()
	gA := &mAmbig.Pairs[0].Goals[0]
	gA.Attempts[1].Status = efficiency.PilotAttemptStatusBlocked
	gA.Attempts[1].SourceFile = "artifacts/rev-fail-clean.json"
	if rep, err := writeManifestAndAnalyze(t, mAmbig, map[string]any{
		"artifacts/rev-fail-clean.json": map[string]any{
			"scope": map[string]any{"task": "t1b", "run": "01-initial"}, "sources": map[string]any{"expected": 2, "reported": 2, "degraded": []string{}},
			"gate_passed": false, "gating_count": 1, "findings": []map[string]any{{"id": "f-1", "severity": "major"}},
			"stats": map[string]any{"tokens": 2600},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("clean standalone failing revmux paired with blocked status without stats reviews must fail: err=%v rep=%v", err, rep)
	}
}

func TestPilotRound8ZeroTurnsFlowWaitsBoundaryUnresolvedPhaseAndArtelScope(t *testing.T) {
	validWin := map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"}

	// 1. Full-lifetime flow export with explicit zero Usage (acp_turns=0) against 4-turn manifest must fail & block monetary savings.
	mZeroFlow := makeBaselineWinning3PairManifest()
	mZeroFlow.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-zero.json"
	flowExport, _ := makeRealStoreExports()
	flowExport.Unit.Attempts[0].Usage = store.UsageMetrics{}
	if rep, err := writeManifestAndAnalyze(t, mZeroFlow, map[string]any{"artifacts/fh-zero.json": flowExport}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("full-lifetime flow usage with acp_turns=0 vs 4-turn manifest must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	// 2. Unresolved standalone clean failing revmux on blocked round 1 must NOT trigger false protocol_violation on round 2 confirmation model.
	mUnres := makeBaselineWinning3PairManifest()
	gU := &mUnres.Pairs[0].Goals[0]
	gU.Attempts[1].Status = efficiency.PilotAttemptStatusBlocked
	gU.Attempts[1].SourceFile = "artifacts/rev-u1.json"
	gU.Attempts[2].SourceFile = "artifacts/rev-u2.json"
	mUnres.Pairs[1].Goals[1].Attempts[1].SourceFile = "artifacts/rev-p2.json"
	repUnres, err := writeManifestAndAnalyze(t, mUnres, map[string]any{
		"artifacts/rev-u1.json": map[string]any{
			"scope": map[string]any{"task": "t1b", "run": "01-initial"}, "sources": map[string]any{"expected": 1, "reported": 1, "degraded": []string{}},
			"gate_passed": false, "gating_count": 1, "findings": []map[string]any{{"id": "f-1", "severity": "major"}},
			"stats": map[string]any{"tokens": 2600},
		},
		"artifacts/rev-u2.json": map[string]any{
			"scope": map[string]any{"task": "t1b", "run": "02-after-fix"},
			"sources": map[string]any{
				"expected": 1, "reported": 1, "degraded": []string{},
				"agents": []map[string]any{{"name": "bugs+impl", "actual_model": "confirm-model", "degraded": false}},
			},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
		"artifacts/rev-p2.json": map[string]any{
			"scope": map[string]any{"task": "t2s", "run": "01-initial"},
			"sources": map[string]any{
				"expected": 1, "reported": 1, "degraded": []string{},
				"agents": []map[string]any{{"name": "bugs+impl", "actual_model": "initial-model", "degraded": false}},
			},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
	})
	if err != nil || repUnres.Decision != efficiency.PilotDecisionIncompleteData || len(repUnres.ProtocolViolations) != 0 {
		t.Fatalf("unresolved standalone phase must yield incomplete_data without false protocol_violation: err=%v decision=%v violations=%v", err, repUnres.Decision, repUnres.ProtocolViolations)
	}

	// 3. Flow unit awaiting_delivery on target_branch boundary, flow waits.active_acp_ms + review non-overlap, and waits.human_responder_wait_ms > 0.
	mBound := makeBaselineWinning3PairManifest()
	mBound.Pairs[0].Goals[1].AcceptanceBound = "target_branch"
	mBound.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-await.json"
	if rep, err := writeManifestAndAnalyze(t, mBound, map[string]any{
		"artifacts/fh-await.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "boundary": "target_branch", "state": "awaiting_delivery", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("awaiting_delivery target_branch unit must fail and block monetary savings: err=%v decision=%v cost=%+v", err, rep.Decision, rep.CostComparison)
	}

	mWaits := makeBaselineWinning3PairManifest()
	mWaits.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-waits.json"
	mWaits.Pairs[0].Goals[1].TotalAcceptanceMS = i64(105_000)
	if rep, err := writeManifestAndAnalyze(t, mWaits, map[string]any{
		"artifacts/fh-waits.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1,
					"waits":            map[string]any{"active_acp_ms": 90000},
					"review_telemetry": map[string]any{"total_rounds": 1, "complete_rounds": 1, "known_duration_ms": 45000, "known_tokens": 2400},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("flow waits.active_acp_ms (90k) + review (45k) > total_acceptance_ms (105k) must fail: err=%v rep=%v", err, rep)
	}

	mWaits.Pairs[0].Goals[1].TotalAcceptanceMS = i64(200_000)
	if rep, err := writeManifestAndAnalyze(t, mWaits, map[string]any{
		"artifacts/fh-waits.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1,
					"waits": map[string]any{"human_responder_wait_ms": 5000},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("flow waits.human_responder_wait_ms > 0 must contradict accepted_autonomous: err=%v rep=%v", err, rep)
	}

	// 4. Artel-generated scope artel-<UUID>/02-after-fix labeled round=1 must fail and not get VerifiedFirstPass.
	mArtelRun := makeBaselineWinning3PairManifest()
	mArtelRun.Pairs[0].Goals[1].Attempts[0].RequestID = "11111111-1111-4111-8111-111111111111"
	mArtelRun.Pairs[0].Goals[1].Attempts[1].ReviewTask = "artel-11111111-1111-4111-8111-111111111111"
	mArtelRun.Pairs[0].Goals[1].Attempts[1].ReviewRun = "02-after-fix"
	if rep, err := writeManifestAndAnalyze(t, mArtelRun, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.SelfCheck.Goals[0].VerifiedFirstPass || rep.CostComparison[0].MonetarySavingsConfirmed != nil {
		t.Fatalf("Artel 02-after-fix labeled round 1 must fail and clear first pass & monetary savings: err=%v decision=%v firstPass=%v cost=%+v", err, rep.Decision, rep.SelfCheck.Goals[0].VerifiedFirstPass, rep.CostComparison)
	}
}

func TestPilotRound9MaxReviewDurArtelUUIDCycleOrdPhaseAndBadTimestamps(t *testing.T) {
	validWin := map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"}

	// 1. waits.review_run_wait_ms (60k) > review_telemetry.known_duration_ms (30k) + active_acp_ms (90k) = 150k > 130k!
	mDur := makeBaselineWinning3PairManifest()
	mDur.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-dur.json"
	mDur.Pairs[0].Goals[1].TotalAcceptanceMS = i64(130_000)
	if rep, err := writeManifestAndAnalyze(t, mDur, map[string]any{
		"artifacts/fh-dur.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1,
					"waits":            map[string]any{"active_acp_ms": 90000, "review_run_wait_ms": 60000},
					"review_telemetry": map[string]any{"total_rounds": 1, "complete_rounds": 1, "known_duration_ms": 30000, "known_tokens": 2400},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("larger review_run_wait_ms (60k) must not be overwritten by known_duration_ms (30k): err=%v rep=%v", err, rep)
	}

	// 2. Artel UUID mismatch against sole ACP request when review_round.request_id is omitted.
	mUUID := makeBaselineWinning3PairManifest()
	mUUID.Pairs[0].Goals[1].Attempts[0].RequestID = "11111111-1111-4111-8111-111111111111"
	mUUID.Pairs[0].Goals[1].Attempts[1].ReviewTask = "artel-22222222-2222-4222-8222-222222222222"
	mUUID.Pairs[0].Goals[1].Attempts[1].ReviewRun = "01-initial"
	if rep, err := writeManifestAndAnalyze(t, mUUID, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData || rep.SelfCheck.Goals[0].VerifiedFirstPass {
		t.Fatalf("foreign Artel UUID on sole-ACP review must fail and clear VerifiedFirstPass: err=%v rep=%v", err, rep)
	}

	// 3. Cycle-2 skipping 01-after-fix (going straight to 02-after-fix) must fail.
	mCycSkip := makeBaselineWinning3PairManifest()
	gCS := &mCycSkip.Pairs[0].Goals[0]
	gCS.Attempts[0].RequestID = "11111111-1111-4111-8111-111111111111"
	gCS.Attempts[1].ReviewTask = "artel-11111111-1111-4111-8111-111111111111"
	gCS.Attempts[1].ReviewRun = "01-initial"
	gCS.Attempts[2].ReviewTask = "artel-11111111-1111-4111-8111-111111111111-c2"
	gCS.Attempts[2].ReviewRun = "02-after-fix"
	if rep, err := writeManifestAndAnalyze(t, mCycSkip, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("cycle 2 starting at 02-after-fix (skipping ordinal 1) must fail: err=%v rep=%v", err, rep)
	}

	// 4. Ambiguous blocked round 2 AFTER unambiguous failed round 1 still enforces confirmation-profile model on round 3 -> protocol_violation!
	mConf := makeBaselineWinning3PairManifest()
	gC := &mConf.Pairs[0].Goals[0]
	gC.Attempts = append(gC.Attempts[:2],
		efficiency.PilotAttempt{
			AttemptID: "p1-base-rev-2-blk", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusBlocked,
			Round: iPtr(2), ReviewTask: "t1b", ReviewRun: "02-after-fix", SourceFile: "artifacts/rev-blk.json", Turns: iPtr(1),
			Usage: makeVerifiedUsage(900, 300, 800, 100, 1, 0.20),
		},
		efficiency.PilotAttempt{
			AttemptID: "p1-base-rev-3-pass", Kind: efficiency.PilotAttemptReviewRound, Status: efficiency.PilotAttemptStatusPassed,
			Round: iPtr(3), ReviewTask: "t1b", ReviewRun: "03-after-fix", SourceFile: "artifacts/rev-c3.json", Turns: iPtr(1),
			Usage: makeVerifiedUsage(900, 300, 800, 100, 1, 0.20),
		},
	)
	gC.RoundsToAccept = iPtr(3)
	mConf.Pairs[1].Goals[0].Attempts[2].SourceFile = "artifacts/rev-p2-c2.json"
	if rep, err := writeManifestAndAnalyze(t, mConf, map[string]any{
		"artifacts/rev-blk.json": map[string]any{
			"scope": map[string]any{"task": "t1b", "run": "02-after-fix"}, "sources": map[string]any{"expected": 1, "reported": 1, "degraded": []string{}},
			"gate_passed": false, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2100},
		},
		"artifacts/rev-c3.json": map[string]any{
			"scope": map[string]any{"task": "t1b", "run": "03-after-fix"},
			"sources": map[string]any{
				"expected": 1, "reported": 1, "degraded": []string{},
				"agents": []map[string]any{{"name": "bugs+impl", "actual_model": "confirm-model-B", "degraded": false}},
			},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2100},
		},
		"artifacts/rev-p2-c2.json": map[string]any{
			"scope": map[string]any{"task": "t2b", "run": "02-after-fix"},
			"sources": map[string]any{
				"expected": 1, "reported": 1, "degraded": []string{},
				"agents": []map[string]any{{"name": "bugs+impl", "actual_model": "confirm-model-A", "degraded": false}},
			},
			"gate_passed": true, "gating_count": 0, "findings": []any{}, "stats": map[string]any{"tokens": 2400},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("confirmation phase after round 1 failed must not be suppressed by round 2 blocked: err=%v decision=%v violations=%v", err, rep.Decision, rep.ProtocolViolations)
	}

	// 5. Malformed nonblank window.from and malformed attempt created_at must yield incomplete_data.
	mBadTS := makeBaselineWinning3PairManifest()
	mBadTS.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-badts.json"
	if rep, err := writeManifestAndAnalyze(t, mBadTS, map[string]any{
		"artifacts/fh-badts.json": map[string]any{
			"project_id": "proj-1", "window": map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "not-a-timestamp", "to": "2026-12-26T10:30:00Z"},
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("malformed flow window.from must yield incomplete_data: err=%v rep=%v", err, rep)
	}
	if rep, err := writeManifestAndAnalyze(t, mBadTS, map[string]any{
		"artifacts/fh-badts.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 1, "request_id": "req-1s", "state": "done", "created_at": "not-a-timestamp", "review_rounds": 1}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("malformed flow attempt created_at must yield incomplete_data: err=%v rep=%v", err, rep)
	}
}

func TestPilotRound10UUIDSuffixOmittedProfileCapTaskGroupFlowBoundsAndTelemetry(t *testing.T) {
	validWin := map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-11-28T10:30:00Z", "to": "2026-12-26T10:30:00Z"}

	// 1. Navigator P1: UUID whose last segment starts with -c<digits> must still be parsed as Artel task.
	mUUIDC := makeBaselineWinning3PairManifest()
	mUUIDC.Pairs[0].Goals[1].Attempts[0].RequestID = "11111111-1111-4111-8111-c12345678901"
	mUUIDC.Pairs[0].Goals[1].Attempts[1].ReviewTask = "artel-11111111-1111-4111-8111-c12345678901"
	mUUIDC.Pairs[0].Goals[1].Attempts[1].ReviewRun = "02-after-fix"
	if rep, err := writeManifestAndAnalyze(t, mUUIDC, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("Artel UUID with -c<digits> tail segment must still be recognized and reject 02-after-fix as round 1: err=%v rep=%v", err, rep)
	}

	// 2. Omitted manifest review round in stats reviews must still flag wrong profile & max_review_rounds as protocol_violation.
	mOmitProf := makeBaselineWinning3PairManifest()
	mOmitProf.Pairs[0].Goals[1].Attempts[0].SourceFile = "artifacts/sr-omit-prof.json"
	mOmitProf.Pairs[0].Goals[1].Attempts[1].ReviewRun = "02-after-fix"
	if rep, err := writeManifestAndAnalyze(t, mOmitProf, map[string]any{
		"artifacts/sr-omit-prof.json": map[string]any{
			"request_id": "req-1s", "request_state": "done",
			"acp":    map[string]any{"totals": map[string]any{}},
			"revmux": map[string]any{"total_rounds": 2, "active_rounds": 0},
			"rounds": []map[string]any{
				{"round": 1, "revmux_task": "t1s", "revmux_run": "01-initial", "profile": "fast", "state": "failed", "gating_count": 1, "sources_expected": 1, "sources_reported": 1, "revmux": map[string]any{"status": "complete", "tokens": 1000, "duration_ms": 1000}},
				{"round": 2, "revmux_task": "t1s", "revmux_run": "02-after-fix", "profile": "hybrid-final", "state": "passed", "gating_count": 0, "sources_expected": 1, "sources_reported": 1, "revmux": map[string]any{"status": "complete", "tokens": 2400, "duration_ms": 2000}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("omitted manifest round with wrong profile in stats reviews must yield protocol_violation: err=%v decision=%v violations=%v", err, rep.Decision, rep.ProtocolViolations)
	}

	mFlowCap := makeBaselineWinning3PairManifest()
	mFlowCap.Invariants.MaxReviewRounds = 2
	mFlowCap.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-cap.json"
	if rep, err := writeManifestAndAnalyze(t, mFlowCap, map[string]any{
		"artifacts/fh-cap.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item":     map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 3}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("flow_history review_rounds exceeding max_review_rounds must yield protocol_violation: err=%v decision=%v", err, rep.Decision)
	}

	// 3. Task-grouped Artel review on multi-ACP goal referencing foreign UUID must fail.
	mTaskGrp := makeBaselineWinning3PairManifest()
	gTG := &mTaskGrp.Pairs[0].Goals[0]
	gTG.Attempts[0].RequestID = "11111111-1111-4111-8111-111111111111"
	acp2 := gTG.Attempts[0]
	acp2.AttemptID = "p1-base-acp-2"
	acp2.RequestID = "22222222-2222-4222-8222-222222222222"
	rev1 := gTG.Attempts[1]
	rev1.RequestID = ""
	rev1.ReviewTask = "artel-33333333-3333-4333-8333-333333333333"
	rev1.ReviewRun = "01-initial"
	rev2 := gTG.Attempts[2]
	rev2.RequestID = acp2.RequestID
	rev2.Round = iPtr(1)
	rev2.ReviewTask = "artel-22222222-2222-4222-8222-222222222222"
	rev2.ReviewRun = "01-initial"
	gTG.Attempts = []efficiency.PilotAttempt{gTG.Attempts[0], acp2, rev1, rev2}
	if rep, err := writeManifestAndAnalyze(t, mTaskGrp, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("task-grouped Artel review referencing foreign UUID must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// 4. Future window.from and missing created_at with usage + nonblank window.from must fail.
	mFutWin := makeBaselineWinning3PairManifest()
	mFutWin.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-fut.json"
	if rep, err := writeManifestAndAnalyze(t, mFutWin, map[string]any{
		"artifacts/fh-fut.json": map[string]any{
			"project_id": "proj-1", "window": map[string]any{"as_of": "2026-12-26T10:30:00Z", "from": "2026-12-27T10:30:00Z", "to": "2026-12-26T10:30:00Z"},
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "created_at": "2026-12-26T10:00:00Z", "review_rounds": 1,
					"usage": map[string]any{"acp_turns": 0, "total_tokens": map[string]any{"total": 0, "reported_turns": 0, "total_turns": 0}},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("window.from after observation end must yield incomplete_data: err=%v rep=%v", err, rep)
	}
	if rep, err := writeManifestAndAnalyze(t, mFutWin, map[string]any{
		"artifacts/fh-fut.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1,
					"usage": map[string]any{"acp_turns": 0, "total_tokens": map[string]any{"total": 0, "reported_turns": 0, "total_turns": 0}},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("usage-bearing attempt without created_at under nonblank window.from must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// 5. Cycle 2 cannot advance after cycle 1 containing only failed rounds.
	mCycFail := makeBaselineWinning3PairManifest()
	gCF := &mCycFail.Pairs[0].Goals[0]
	gCF.Attempts[0].RequestID = "11111111-1111-4111-8111-111111111111"
	gCF.Attempts[1].ReviewTask = "artel-11111111-1111-4111-8111-111111111111"
	gCF.Attempts[1].ReviewRun = "01-initial"
	gCF.Attempts[2].ReviewTask = "artel-11111111-1111-4111-8111-111111111111-c2"
	gCF.Attempts[2].ReviewRun = "01-after-fix"
	if rep, err := writeManifestAndAnalyze(t, mCycFail, nil); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("cycle 2 after all-failed cycle 1 must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// 6. human_responder_wait_ms (180k) must enforce acceptance-time lower bound (> 105k).
	mHumanWait := makeBaselineWinning3PairManifest()
	mHumanWait.Pairs[0].Goals[1].Outcome = efficiency.PilotOutcomeAcceptedOwnerHelp
	mHumanWait.Pairs[0].Goals[1].TotalAcceptanceMS = i64(105_000)
	mHumanWait.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-hw.json"
	if rep, err := writeManifestAndAnalyze(t, mHumanWait, map[string]any{
		"artifacts/fh-hw.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1,
					"waits": map[string]any{"human_responder_wait_ms": 180000},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("human_responder_wait_ms exceeding total_acceptance_ms must yield incomplete_data: err=%v rep=%v", err, rep)
	}

	// 7. Contradictory review_rounds=1 vs review_telemetry.total_rounds=2 must fail even without known_tokens.
	mTelCount := makeBaselineWinning3PairManifest()
	mTelCount.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/fh-tc.json"
	if rep, err := writeManifestAndAnalyze(t, mTelCount, map[string]any{
		"artifacts/fh-tc.json": map[string]any{
			"project_id": "proj-1", "window": validWin,
			"unit": map[string]any{
				"item": map[string]any{"unit_id": "u1", "boundary": "local_acceptance", "state": "delivered", "attempts_count": 1},
				"attempts": []map[string]any{{
					"attempt_seq": 1, "request_id": "req-1s", "state": "done", "review_rounds": 1,
					"review_telemetry": map[string]any{"total_rounds": 2, "complete_rounds": 2},
				}},
			},
		},
	}); err != nil || rep.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("contradictory review_telemetry.total_rounds without known_tokens must yield incomplete_data: err=%v rep=%v", err, rep)
	}
}
