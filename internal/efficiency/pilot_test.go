package efficiency_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/efficiency"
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
		DevScenarioTableChecked:    true,
		CoordIndependentCase:       "restart between write and read",
		ExtraAgentOrMandatoryModel: false,
		FullPerCardReviewAdded:     false,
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

func TestPilotContinueDecisionAndAdvisorySignals(t *testing.T) {
	m := makeBaselineWinning3PairManifest()
	// Add advisory size signals exceeding every threshold: must remain advisory_only
	// and never prevent continue_pilot.
	m.Pairs[0].Goals[1].SizeSignals = &efficiency.PilotSizeSignalInputs{
		AddedImplLines:       iPtr(1600),
		ACPToFirstReviewMS:   i64(61 * 60 * 1000),
		Round1GatingFindings: iPtr(5),
	}

	rep, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep.Decision != efficiency.PilotDecisionContinuePilot {
		t.Fatalf("expected continue_pilot, got %s (violations=%v gaps=%v)", rep.Decision, rep.ProtocolViolations, rep.CompletenessGaps)
	}
	if !rep.EconomyClaimAllowed {
		t.Fatalf("expected economy_claim_allowed=true")
	}
	if rep.RuleChangeAuthorized {
		t.Fatalf("three pairs must never authorize global rule_change_authorized")
	}
	if rep.Criteria.PairsWithFewerRepeatsOrRework != 3 {
		t.Fatalf("expected 3 improved pairs (including pair 3 first-round turns comparison), got %d", rep.Criteria.PairsWithFewerRepeatsOrRework)
	}
	if rep.Pairs[2].ComparisonMode != "first_round_turns_and_attempts" {
		t.Fatalf("expected pair 3 to use first_round_turns_and_attempts, got %q", rep.Pairs[2].ComparisonMode)
	}
	if len(rep.AdvisorySizeSignals) != 3 {
		t.Fatalf("expected 3 advisory size signals, got %+v", rep.AdvisorySizeSignals)
	}
	for _, sig := range rep.AdvisorySizeSignals {
		if !sig.AdvisoryOnly {
			t.Fatalf("size signal must be advisory_only=true: %+v", sig)
		}
	}
	if len(rep.CostComparison) != 1 || rep.CostComparison[0].MonetarySavingsConfirmed == nil || !*rep.CostComparison[0].MonetarySavingsConfirmed {
		t.Fatalf("expected separate USD monetary savings confirmation, got %+v", rep.CostComparison)
	}
	txt := efficiency.FormatPilotText(rep)
	md := efficiency.FormatPilotMarkdown(rep)
	js, err := efficiency.FormatPilotJSON(rep)
	if err != nil || !strings.Contains(txt, "Decision: continue_pilot") || !strings.Contains(md, "## Stage Token Split") || !strings.Contains(string(js), `"continue_pilot"`) {
		t.Fatalf("unexpected rendered outputs: err=%v", err)
	}
}

func TestPilotFailedFirstAttemptCounterexampleAndMissingUsage(t *testing.T) {
	// Navigator counterexample (#51): baseline spends 100; self_check fails attempt 1 (70)
	// and succeeds attempt 2 (60) -> total 130 > 100 -> must NOT claim savings.
	m := makeBaselineWinning3PairManifest()
	for i := range m.Pairs {
		for j := range m.Pairs[i].Goals {
			g := &m.Pairs[i].Goals[j]
			if g.Arm == efficiency.PilotArmBaseline {
				g.Attempts[0].Usage = makeVerifiedUsage(50, 20, 20, 10, 2, 0.5) // 100
				g.Attempts[1].Usage = makeVerifiedUsage(10, 5, 5, 5, 1, 0.1)    // 25
				if len(g.Attempts) > 2 {
					g.Attempts = g.Attempts[:2]
				}
			} else {
				// Failed attempt 1 (70) + accepted attempt 2 (60) = 130 > 100.
				g.Attempts[0].Usage = makeVerifiedUsage(30, 10, 10, 10, 2, 0.3) // 60
				g.Attempts[1].Usage = makeVerifiedUsage(10, 5, 5, 5, 1, 0.1)    // 25
				g.Attempts = append([]efficiency.PilotAttempt{{
					AttemptID: g.GoalID + "-acp-failed-0",
					Kind:      efficiency.PilotAttemptACPRequest,
					Status:    efficiency.PilotAttemptStatusFailed,
					RequestID: g.GoalID + "-req-failed",
					Turns:     iPtr(2),
					Usage:     makeVerifiedUsage(35, 15, 10, 10, 2, 0.4), // 70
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

	// Now make attempt 1 have missing usage (nil): must be incomplete_data, not 60!
	m.Pairs[0].Goals[1].Attempts[0].Usage.InputUncached = nil
	m.Pairs[0].Goals[1].Attempts[0].Usage.Total = nil
	rep2, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep2.Decision != efficiency.PilotDecisionIncompleteData || rep2.EconomyClaimAllowed {
		t.Fatalf("missing usage on failed first attempt must yield incomplete_data, got %s", rep2.Decision)
	}
}

func TestPilotTime10PctBoundaryAndPerAcceptedDenominator(t *testing.T) {
	// Exact +10% passes: 3*100_000 = 300_000 vs 3*110_000 = 330_000.
	m := makeBaselineWinning3PairManifest()
	for i := range m.Pairs {
		m.Pairs[i].Goals[0].TotalAcceptanceMS = i64(100_000)
		m.Pairs[i].Goals[1].TotalAcceptanceMS = i64(110_000)
	}
	rep, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Decision != efficiency.PilotDecisionContinuePilot {
		t.Fatalf("exact +10%% must pass, got %s", rep.Decision)
	}

	// +1 ms over +10% (330_001 vs 300_000) must fail.
	m.Pairs[2].Goals[1].TotalAcceptanceMS = i64(110_001)
	repOver, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repOver.Decision != efficiency.PilotDecisionNoBenefit || repOver.Criteria.TotalTimeWithin10Pct == nil || *repOver.Criteria.TotalTimeWithin10Pct {
		t.Fatalf("+10%%+1ms must fail TotalTimeWithin10Pct, got decision=%s within=%v", repOver.Decision, repOver.Criteria.TotalTimeWithin10Pct)
	}

	// Navigator #54 denominator counterexample: baseline accepts 3*100=300; self_check accepts 2*140=280 + 1 rejected (0ms) -> +40% per accepted!
	m2 := makeBaselineWinning3PairManifest()
	for i := range m2.Pairs {
		m2.Pairs[i].Goals[0].TotalAcceptanceMS = i64(100_000)
		m2.Pairs[i].Goals[1].TotalAcceptanceMS = i64(140_000)
	}
	m2.Pairs[2].Goals[1].Outcome = efficiency.PilotOutcomeRejectedOrIncomplete
	m2.Pairs[2].Goals[1].RoundsToAccept = nil
	m2.Pairs[2].Goals[1].TotalAcceptanceMS = i64(0)
	repDenom, err := writeManifestAndAnalyze(t, m2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repDenom.Criteria.TotalTimeWithin10Pct == nil || *repDenom.Criteria.TotalTimeWithin10Pct {
		t.Fatalf("per-accepted +40%% regression must fail TotalTimeWithin10Pct even when raw sum 280<=330")
	}
}

func TestPilotRegistryCompletenessArtifactReconciliationAndZeroChecks(t *testing.T) {
	// 1. Dropped attempt detected via flow_history_file.
	m := makeBaselineWinning3PairManifest()
	m.Pairs[0].Goals[1].FlowHistoryFile = "artifacts/flow-p1-sc.json"
	flowDoc := map[string]any{
		"project_id": "proj-1",
		"unit":       map[string]any{"id": "unit-1"},
		"attempts": []map[string]any{
			{"attempt_number": 1, "request_id": "req-dropped-failed"},
			{"attempt_number": 2, "request_id": "req-1s"},
		},
	}
	repDrop, err := writeManifestAndAnalyze(t, m, map[string]any{"artifacts/flow-p1-sc.json": flowDoc})
	if err != nil {
		t.Fatal(err)
	}
	if repDrop.Decision != efficiency.PilotDecisionIncompleteData || repDrop.EconomyClaimAllowed {
		t.Fatalf("dropped attempt from flow_history_file must yield incomplete_data, got %s", repDrop.Decision)
	}

	// 2. Exact equality with source_file rejects inflated baseline total.
	m2 := makeBaselineWinning3PairManifest()
	m2.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/stats-req-1b.json"
	reqDoc := map[string]any{
		"project_id": "proj-1",
		"request_id": "req-1b",
		"window":     map[string]any{"as_of": "2026-12-26T10:00:00Z", "from": nil, "to": nil},
		"usage": map[string]any{
			"acp_turns":           6,
			"input_tokens":        map[string]any{"total": 2000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"output_tokens":       map[string]any{"total": 1000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_read_tokens":  map[string]any{"total": 5000, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"cached_write_tokens": map[string]any{"total": 500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
			"total_tokens":        map[string]any{"total": 8500, "reported_turns": 6, "missing_turns": 0, "total_turns": 6},
		},
	}
	repInflated, err := writeManifestAndAnalyze(t, m2, map[string]any{"artifacts/stats-req-1b.json": reqDoc})
	if err != nil {
		t.Fatal(err)
	}
	if repInflated.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("inflated manifest total vs source_file must fail completeness, got %s", repInflated.Decision)
	}

	// 3. Revmux gating_count mismatch detected.
	m3 := makeBaselineWinning3PairManifest()
	m3.Pairs[0].Goals[0].Attempts[1].SourceFile = "artifacts/rev-1b.json"
	revDoc := map[string]any{
		"scope":        map[string]any{"task": "t1b", "run": "01-initial"},
		"sources":      map[string]any{"expected": 4, "reported": 4, "degraded": []string{}},
		"gate_passed":  false,
		"gating_count": 2, // manifest only logged 1 finding
		"findings":     []map[string]any{{"id": "f-1", "severity": "major"}, {"id": "f-missing", "severity": "major"}},
		"stats":        map[string]any{"tokens": 2600},
	}
	repRev, err := writeManifestAndAnalyze(t, m3, map[string]any{"artifacts/rev-1b.json": revDoc})
	if err != nil {
		t.Fatal(err)
	}
	if repRev.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("revmux gating_count mismatch must yield incomplete_data, got %s", repRev.Decision)
	}

	// 4. Unreconciled zero on cache_write (even when cancelled with reported_turns > 0) blocks savings.
	m4 := makeBaselineWinning3PairManifest()
	u := &m4.Pairs[0].Goals[1].Attempts[0].Usage
	u.CacheWrite = i64(0)
	u.Total = i64(*u.InputUncached + *u.Output + *u.CacheRead)
	m4.Pairs[0].Goals[1].Attempts[0].Status = efficiency.PilotAttemptStatusCancelled
	repZero, err := writeManifestAndAnalyze(t, m4, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repZero.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("unreconciled zero on cancelled attempt with turns must yield incomplete_data, got %s", repZero.Decision)
	}
	// With explicit reconciliation note, zero is accepted.
	u.ZeroReconciled = true
	u.ZeroReconciliationNote = "provider reported explicit 0 cache_write on turn log"
	repZeroOK, err := writeManifestAndAnalyze(t, m4, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repZeroOK.Decision != efficiency.PilotDecisionContinuePilot {
		t.Fatalf("reconciled zero should pass, got %s (gaps=%v)", repZeroOK.Decision, repZeroOK.CompletenessGaps)
	}

	// 5. aggregate_only basis (NonCachedReadRemainder cannot substitute for input_uncached).
	m5 := makeBaselineWinning3PairManifest()
	m5.Pairs[0].Goals[1].Attempts[1].Usage.TokenAccountingBasis = efficiency.PilotAccountingAggregateOnly
	repAgg, err := writeManifestAndAnalyze(t, m5, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repAgg.Decision != efficiency.PilotDecisionIncompleteData || repAgg.EconomyClaimAllowed {
		t.Fatalf("aggregate_only basis must yield incomplete_data, got %s", repAgg.Decision)
	}
}

func TestPilotStopSignalPrecedenceAndProtocolViolations(t *testing.T) {
	// Stop signal takes precedence over both protocol_violation and incomplete_data.
	m := makeBaselineWinning3PairManifest()
	m.Pairs[0].Goals[1].SelfCheck.ExtraAgentOrMandatoryModel = true
	m.Pairs[0].Goals[1].OwnerManualMS = nil
	m.Pairs[1].Goals[1].PostAcceptance7d.MissedMajorOrCritical = iPtr(1)
	rep, err := writeManifestAndAnalyze(t, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Decision != efficiency.PilotDecisionStop || !rep.StopTriggered || rep.EconomyClaimAllowed {
		t.Fatalf("stop signal must override all other states, got %s", rep.Decision)
	}

	// Nullable stop-signal omission is incomplete_data, never silently false.
	m2 := makeBaselineWinning3PairManifest()
	m2.Pairs[0].Goals[1].PostAcceptance7d.DataLoss = nil
	repNull, err := writeManifestAndAnalyze(t, m2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repNull.Decision != efficiency.PilotDecisionIncompleteData {
		t.Fatalf("nil data_loss must yield incomplete_data, got %s", repNull.Decision)
	}

	// Baseline contaminated with self_check -> protocol_violation.
	m3 := makeBaselineWinning3PairManifest()
	m3.Pairs[0].Goals[0].SelfCheck = makeCleanSelfCheck()
	repProto, err := writeManifestAndAnalyze(t, m3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repProto.Decision != efficiency.PilotDecisionProtocolViolation {
		t.Fatalf("baseline with self_check must yield protocol_violation, got %s", repProto.Decision)
	}
}

func TestPilotLoaderRejectsDuplicateKeysSymlinksTraversalAndCardReport(t *testing.T) {
	dir := t.TempDir()

	// Duplicate JSON key rejected.
	dupPath := filepath.Join(dir, "dup.json")
	if err := os.WriteFile(dupPath, []byte(`{"schema_version":"artel_token_utility_pilot_v1","schema_version":"artel_token_utility_pilot_v1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := efficiency.LoadPilotManifest(dupPath); err == nil || !strings.Contains(err.Error(), "duplicate JSON key") {
		t.Fatalf("expected duplicate JSON key error, got %v", err)
	}

	// Path traversal in source_file rejected.
	m := makeBaselineWinning3PairManifest()
	m.Pairs[0].Goals[0].Attempts[0].SourceFile = "../outside.json"
	if _, err := writeManifestAndAnalyze(t, m, nil); err == nil || !strings.Contains(err.Error(), "escapes manifest directory") {
		t.Fatalf("expected traversal rejection, got %v", err)
	}

	// Card/task stats report (card_id present) masquerading as request report rejected.
	m2 := makeBaselineWinning3PairManifest()
	m2.Pairs[0].Goals[0].Attempts[0].SourceFile = "artifacts/task.json"
	cardDoc := map[string]any{"request_id": "req-1b", "card_id": "card-1"}
	if _, err := writeManifestAndAnalyze(t, m2, map[string]any{"artifacts/task.json": cardDoc}); err == nil || !strings.Contains(err.Error(), "card_id") {
		t.Fatalf("expected card_id stats task rejection, got %v", err)
	}

	// Duplicate request_id across attempts rejected.
	m3 := makeBaselineWinning3PairManifest()
	m3.Pairs[1].Goals[0].Attempts[0].RequestID = m3.Pairs[0].Goals[0].Attempts[0].RequestID
	if _, err := writeManifestAndAnalyze(t, m3, nil); err == nil || !strings.Contains(err.Error(), "duplicate acp_request request_id") {
		t.Fatalf("expected duplicate request_id error, got %v", err)
	}

	// Symlink source_file rejected.
	symDir := t.TempDir()
	realFile := filepath.Join(symDir, "real.json")
	if err := os.WriteFile(realFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFile, filepath.Join(symDir, "link.json")); err != nil {
		t.Fatal(err)
	}
	m4 := makeBaselineWinning3PairManifest()
	m4.Pairs[0].Goals[0].Attempts[0].SourceFile = "link.json"
	raw, _ := json.Marshal(m4)
	mp := filepath.Join(symDir, "pilot.json")
	if err := os.WriteFile(mp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := efficiency.LoadPilotManifest(mp); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
}
