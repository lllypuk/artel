package store

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func runFailedCardReviewWithFindings(
	t *testing.T,
	s *Store,
	projID, reqID, cardID, rev string,
	findings []domain.RequestReviewFinding,
	maxRounds int,
) domain.CardReview {
	t.Helper()
	mustRequestCardReview(t, s, reqID, cardID, rev, "verify "+rev[:8], maxRounds)
	code := 1
	gating := 0
	for _, f := range findings {
		if f.Severity == "critical" || f.Severity == "major" {
			gating++
		}
	}
	return mustClaimAndFinishCardReview(t, s, projID, cardID, maxRounds, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &code,
		GatePassed:  false,
		GatingCount: gating,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings:    findings,
	})
}

func assertPrivacySafeRepeatBlockContext(t *testing.T, s *Store, reqID, cardID, rvID, shaA1 string, stop *domain.CardReviewRepeatStop) {
	t.Helper()
	ctx := t.Context()
	txCtx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	revCtx, cause, err := buildReviewBlockContextTx(ctx, txCtx, domain.BlockReaction{
		RequestID: reqID, Participant: cardID, BlockSource: domain.RequestBlockSourceReview,
		ReviewID: rvID, EventID: stop.BlockEventID,
	})
	_ = txCtx.Rollback()
	if err != nil || revCtx == nil || cause != domain.BlockCauseReviewRepeatStopped ||
		!revCtx.RepeatStopActive || revCtx.RepeatStopID != stop.StopID ||
		revCtx.PriorHeadRevision != shaA1 || revCtx.RemainingRounds != 3 || !revCtx.BudgetRemaining ||
		revCtx.CauseGroupsCount != 1 || !slices.Contains(revCtx.StrategyOptions, domain.RepeatClearStrategyNarrowToManualFallback) {
		t.Fatalf("unexpected BlockReactionReviewContext: cause=%q ctx=%+v err=%v", cause, revCtx, err)
	}
	ctxBytes, _ := json.Marshal(revCtx)
	for _, forbidden := range []string{"line_parser.go", "dispatch.go", "SN1001SN1002", "Laptop entry"} {
		if strings.Contains(string(ctxBytes), forbidden) {
			t.Fatalf("scoped BlockReactionReviewContext leaked raw path/prose %q: %s", forbidden, string(ctxBytes))
		}
	}
}

func assertRepeatStopCoreAndEnrichedDetails(t *testing.T, stop *domain.CardReviewRepeatStop, rv1ID, rv2ID, shaA1, shaA2 string) {
	t.Helper()
	if stop.PriorReviewID != rv1ID || stop.ReviewID != rv2ID ||
		stop.PriorResultVersion != 1 || stop.ResultVersion != 2 ||
		stop.PriorHeadRevision != shaA1 || stop.HeadRevision != shaA2 ||
		stop.ProofBasis != domain.RepeatProofBasisCriterionMechanismEffect {
		t.Fatalf("RepeatStop core identity mismatch: %+v", stop)
	}
	if stop.Criterion != "confirmed_shortage_only" ||
		stop.Mechanism != "serial_cardinality_tokenization" ||
		stop.Effect != "ambiguous_item_classified_as_confirmed_shortage" ||
		!strings.Contains(stop.ControlCase, "SN1001") ||
		!strings.Contains(stop.Counterexample, "SN1001SN1002") {
		t.Fatalf("RepeatStop cause/evidence mismatch: %+v", stop)
	}
	assertRepeatStopBudgetAndStrategies(t, stop)
}

func assertRepeatStopBudgetAndStrategies(t *testing.T, stop *domain.CardReviewRepeatStop) {
	t.Helper()
	if stop.RemainingRoundsAtStop != 3 || stop.EffectiveMaxRoundsAtStop != 5 || !stop.BudgetRemainingAtStop {
		t.Fatalf("RepeatStop budget mismatch: %+v", stop)
	}
	if len(stop.WhatChanged) < 3 || len(stop.StrategyOptions) != 2 || !stop.StrategyOptions[1].Available ||
		len(stop.MatchedFindings) != 1 || !slices.Equal(stop.MatchedFindings[0].FindingIDs, []string{"r2-f1", "r2-f2"}) {
		t.Fatalf("RepeatStop changes/strategies/findings mismatch: %+v", stop)
	}
}

func assertEnrichedInspectRepeatStop(t *testing.T, s *Store, reqID, cardID, shaA1, shaA2 string, rv1, rv2 domain.CardReview) *domain.CardReviewRepeatStop {
	t.Helper()
	if rv2.GatePassed || rv2.GatingCount != 2 || len(rv2.Findings) != 2 {
		t.Fatalf("raw revmux verdict/findings mutated: gate=%v gating=%d len=%d", rv2.GatePassed, rv2.GatingCount, len(rv2.Findings))
	}
	if len(rv2.CauseGroups) != 1 || rv2.CauseGroups[0].Lineage != domain.FindingLineageRepeated ||
		!slices.Equal(rv2.CauseGroups[0].FindingIDs, []string{"r2-f1", "r2-f2"}) ||
		!slices.Equal(rv2.CauseGroups[0].PriorFindingIDs, []string{"r1-f1"}) {
		t.Fatalf("expected 1 intra-round merged CauseGroup with both finding IDs, got %+v", rv2.CauseGroups)
	}
	b2 := mustReadCardReviewBudget(t, s, reqID, cardID, 5)
	if b2.RepeatStop == nil || b2.ConsumedRounds != 2 || b2.RemainingRounds != 3 || b2.Exhausted {
		t.Fatalf("expected 2/5 non-exhausted repeat-stop budget, got %+v", b2)
	}
	assertRepeatStopCoreAndEnrichedDetails(t, b2.RepeatStop, rv1.ID, rv2.ID, shaA1, shaA2)
	assertPrivacySafeRepeatBlockContext(t, s, reqID, cardID, rv2.ID, shaA1, b2.RepeatStop)
	return b2.RepeatStop
}

func assertSameTitleDifferentMechanismAndBareV1Controls(t *testing.T, s *Store, projID, reqID string, cardE, cardF domain.RequestCard) {
	t.Helper()
	// Negative control 1: SAME file & SAME title, DIFFERENT mechanism -> NO repeat-stop;
	// two distinct mechanisms in same file within one round stay separate CauseGroups.
	cardE = mustMoveTaskResultCard(t, s, reqID, cardE.ID, cardE.ID, RequestInput{State: "development", ExpectedVersion: cardE.Version})
	shaE1 := strings.Repeat("3", 40)
	cardE = mustMoveTaskResultCard(t, s, reqID, cardE.ID, cardE.ID, RequestInput{State: "review", ExpectedVersion: cardE.Version, Revision: shaE1, Evidence: "E v1"})
	rvE1 := runFailedCardReviewWithFindings(t, s, projID, reqID, cardE.ID, shaE1, []domain.RequestReviewFinding{
		{
			ID: "e1-f1", File: "internal/shortage/extract.go", Line: 15, Severity: "major",
			Title:   "Shortage validation fails on edge input",
			Body:    "Criterion: confirmed_shortage_only\nMechanism: empty_warehouse_code_guard\nEffect: nil_deref_on_missing_warehouse\n",
			Sources: []string{"pi-bugs"},
		},
		{
			ID: "e1-f2", File: "internal/shortage/extract.go", Line: 90, Severity: "major",
			Title:   "Distinct bug in same file",
			Body:    "Criterion: confirmed_shortage_only\nMechanism: currency_rounding_precision\nEffect: fractional_unit_truncated\n",
			Sources: []string{"pi-bugs"},
		},
	}, 5)
	if len(rvE1.CauseGroups) != 2 {
		t.Fatalf("distinct defects in the same file must NOT be merged into one CauseGroup, got %+v", rvE1.CauseGroups)
	}
	cardE = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardE.ID, RequestInput{State: "review", ExpectedVersion: cardE.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix warehouse guard"})
	shaE2 := strings.Repeat("4", 40)
	cardE = mustMoveTaskResultCard(t, s, reqID, cardE.ID, cardE.ID, RequestInput{State: "review", ExpectedVersion: cardE.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaE2, Evidence: "E v2"})
	_ = runFailedCardReviewWithFindings(t, s, projID, reqID, cardE.ID, shaE2, []domain.RequestReviewFinding{{
		ID: "e2-f1", File: "internal/shortage/extract.go", Line: 72, Severity: "major",
		Title:   "Shortage validation fails on edge input",
		Body:    "Criterion: confirmed_shortage_only\nMechanism: negative_quantity_overflow_check\nEffect: integer_underflow_in_delta\n",
		Sources: []string{"pi-bugs"},
	}}, 5)
	if bE := mustReadCardReviewBudget(t, s, reqID, cardE.ID, 5); bE.RepeatStop != nil {
		t.Fatalf("negative control failed: same file & title with DIFFERENT mechanism must NOT trigger repeat-stop: %+v", bE.RepeatStop)
	}

	// Negative control 2: Bare v1 (same file & title, NO structured v2 and NO coordinator link) -> UncertainLink ONLY, NO repeat-stop.
	cardF = mustMoveTaskResultCard(t, s, reqID, cardF.ID, cardF.ID, RequestInput{State: "development", ExpectedVersion: cardF.Version})
	shaF1 := strings.Repeat("5", 40)
	cardF = mustMoveTaskResultCard(t, s, reqID, cardF.ID, cardF.ID, RequestInput{State: "review", ExpectedVersion: cardF.Version, Revision: shaF1, Evidence: "F v1"})
	_ = runFailedCardReviewWithFindings(t, s, projID, reqID, cardF.ID, shaF1, []domain.RequestReviewFinding{{
		ID: "f1-raw", File: "internal/shortage/extract.go", Line: 10, Severity: "major",
		Title: "Parser rejects valid row format", Body: "Plain unstructured prose without criterion/mechanism/effect.",
	}}, 5)
	cardF = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardF.ID, RequestInput{State: "review", ExpectedVersion: cardF.Version, ReviewAction: domain.CardReviewActionRework, Reason: "rework F"})
	shaF2 := strings.Repeat("6", 40)
	cardF = mustMoveTaskResultCard(t, s, reqID, cardF.ID, cardF.ID, RequestInput{State: "review", ExpectedVersion: cardF.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaF2, Evidence: "F v2"})
	rvF2 := runFailedCardReviewWithFindings(t, s, projID, reqID, cardF.ID, shaF2, []domain.RequestReviewFinding{{
		ID: "f2-raw", File: "internal/shortage/extract.go", Line: 30, Severity: "major",
		Title: "Parser rejects valid row format", Body: "Plain unstructured prose again.",
	}}, 5)
	if bF := mustReadCardReviewBudget(t, s, reqID, cardF.ID, 5); bF.RepeatStop != nil {
		t.Fatalf("bare v1 file+title coincidence must NOT trigger repeat-stop: %+v", bF.RepeatStop)
	}
	if len(rvF2.UncertainLinks) != 1 || rvF2.UncertainLinks[0].Basis != domain.UncertainLinkBasisHeuristicFileTitleV1 {
		t.Fatalf("expected uncertain hint for bare v1 match, got %+v", rvF2.UncertainLinks)
	}
}

// Observable failure (LM-MVP-REVIEW-02):
//  1. Under review_policy=mvp with budget 5, card A violating the same product
//     rule/mechanism/effect across v1 -> v2 under different file/title/source
//     order (with 2 intra-round duplicate findings in v2) stops at 2/5 (rem 3)
//     with 1 work_blocked event, 1 merged CauseGroup without mutating raw
//     findings/gating_count, rich initiator context, privacy-safe block
//     reaction context, independent sibling completion, and restart durability.
//  2. Negative controls: same file & title with different mechanism, bare v1
//     file+title coincidence, and distinct defects in the same file.
func TestMVPGroundedRepeatStopAcrossTitlePathAndNegativeSameTitleControl(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "mvp-repeat-v2.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := mustCreateRevmuxProject(t, s, "mvp-repeat-v2-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Synthetic shortage confirmation vs manual check", domain.RequestReviewPolicyMVP)
	spec := &domain.TaskSpec{
		Subject:            "Shortage confirmation parser",
		ExpectedResult:     "Only confirmed shortage goes into the engineer request; ambiguity stays on manual check.",
		DeliverableKind:    domain.DeliverableKindGit,
		DeliveryTarget:     domain.DeliveryTargetLocal,
		AcceptanceCriteria: "confirmed_shortage_only: only confirmed shortage goes into engineer request; ambiguous rows stay on manual check.",
		VerificationMethod: "unit and table tests covering single-serial laptop rows and unseparated serial lines",
		ManualFallback:     "Keep ambiguous serial lines on operator manual check with full raw line context and zero auto-request.",
	}
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A Shortage Parser", nil, spec)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Task D Independent Sibling", nil, spec)
	cardE := mustAddTaskResultCard(t, s, req.ID, "Task E Negative Same-Title Control", nil, spec)
	cardF := mustAddTaskResultCard(t, s, req.ID, "Task F Negative Bare V1 Control", nil, spec)

	baseSHA := strings.Repeat("a", 40)
	for _, cid := range []string{cardA.ID, cardD.ID, cardE.ID, cardF.ID} {
		pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cid, baseSHA)
	}

	// Card A: v1 -> rework -> v2 (different file/title/source order + 2 intra-round dupes).
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	shaA1 := strings.Repeat("1", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, Revision: shaA1,
		Reason: "v1 serial tokenizer", Evidence: "unit test baseline passed",
	})
	rv1 := runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, cardA.ID, shaA1, []domain.RequestReviewFinding{{
		ID: "r1-f1", File: "internal/shortage/extract.go", Line: 42, Severity: "major",
		Title: "Laptop entry with one serial number counted as two numbers",
		Body: "Criterion: confirmed_shortage_only\n" +
			"Mechanism: serial_cardinality_tokenization\n" +
			"Effect: ambiguous_item_classified_as_confirmed_shortage\n" +
			"Control: single laptop row with one serial must keep cardinality 1\n" +
			"Counterexample: 'Laptop SN-4412' emitted two serial tokens and triggered false shortage\n",
		Verdict: "confirmed", Sources: []string{"pi-bugs", "agy-adversarial"}, Lenses: []string{"bugs"},
	}}, 5)
	if b1 := mustReadCardReviewBudget(t, s, req.ID, cardA.ID, 5); b1.RepeatStop != nil {
		t.Fatalf("r1 must not trigger repeat-stop: %+v", b1.RepeatStop)
	}

	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework,
		Reason: "fix serial tokenizer so laptop + one serial is not split",
	})
	shaA2 := strings.Repeat("2", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionResubmit,
		Revision: shaA2, Reason: "v2 delimiter merge", Evidence: "laptop single-serial test fixed",
	})
	rv2 := runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, cardA.ID, shaA2, []domain.RequestReviewFinding{
		{
			ID: "r2-f1", File: "internal/shortage/line_parser.go", Line: 87, Severity: "major",
			Title: "Two unseparated serial numbers on one line merged into one count",
			Body: "Criterion: confirmed_shortage_only\n" +
				"Mechanism: serial_cardinality_tokenization\n" +
				"Effect: ambiguous_item_classified_as_confirmed_shortage\n" +
				"Control: 'SN1001 SN1002' on one line without delimiter stays ambiguous\n" +
				"Counterexample: line 'SN1001SN1002' collapsed into 1 serial and auto-confirmed shortage\n",
			Verdict: "confirmed", Sources: []string{"agy-adversarial", "pi-bugs"}, Lenses: []string{"correctness"},
		},
		{
			ID: "r2-f2", File: "internal/shortage/dispatch.go", Line: 19, Severity: "major",
			Title: "Engineer request receives unconfirmed shortage from merged serial line",
			Body: "Criterion: confirmed_shortage_only\n" +
				"Mechanism: serial_cardinality_tokenization\n" +
				"Effect: ambiguous_item_classified_as_confirmed_shortage\n" +
				"Control: ambiguous serial line must route to manual check\n" +
				"Counterexample: dispatch accepted collapsed serial count as confirmed shortage\n",
			Verdict: "confirmed", Sources: []string{"pi-bugs"}, Lenses: []string{"bugs"},
		},
	}, 5)

	stop := assertEnrichedInspectRepeatStop(t, s, req.ID, cardA.ID, shaA1, shaA2, rv1, rv2)
	verifySiblingCardDIndependentCompletion(t, s, proj.ID, req.ID, cardD)
	assertSameTitleDifferentMechanismAndBareV1Controls(t, s, proj.ID, req.ID, cardE, cardF)

	// Reopen SQLite after daemon restart — verify rich stop context & single work_blocked event survive.
	s2 := reopenAndVerifyRepeatStopPersisted(t, s, dbPath, req.ID, cardA.ID, stop, rv2.ID)
	defer func() { _ = s2.Close() }()
	bRestart := mustReadCardReviewBudget(t, s2, req.ID, cardA.ID, 5)
	if bRestart.RepeatStop == nil || bRestart.RepeatStop.PriorHeadRevision != shaA1 ||
		bRestart.RepeatStop.Criterion != "confirmed_shortage_only" ||
		bRestart.RepeatStop.Mechanism != "serial_cardinality_tokenization" ||
		bRestart.RepeatStop.RemainingRoundsAtStop != 3 ||
		!strings.Contains(bRestart.RepeatStop.Counterexample, "SN1001SN1002") ||
		len(bRestart.RepeatStop.WhatChanged) < 3 {
		t.Fatalf("enriched RepeatStop fields did not survive daemon restart: %+v", bRestart.RepeatStop)
	}
}

// Observable failure: explicit coordinator cause_link on rework validates prior
// review/finding/non-contradiction, triggers repeat-stop when r2 corroborates it,
// and does NOT trigger repeat-stop when r2 fails for an unrelated defect.
func TestMVPCoordinatorCauseLinkValidationCorroborationAndUnrelatedControl(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "coord-cause-link.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "coord-link-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Coordinator cause link", domain.RequestReviewPolicyMVP)
	cardA := mustAddTaskResultCard(t, s, req.ID, "Card Linked Repeat", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Card Linked Unrelated", nil, nil)
	baseSHA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseSHA)

	// Card A: r1 fails with unstructured finding -> coordinator links r1:f-a1 explicitly -> r2 corroborates via Prior-Finding -> repeat-stop!
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	shaA1 := strings.Repeat("1", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA1, Evidence: "A v1"})
	rvA1 := runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, cardA.ID, shaA1, []domain.RequestReviewFinding{{
		ID: "f-a1", File: "internal/service/fields.go", Line: 20, Severity: "major",
		Title: "Field entered earlier dropped after rule change", Body: "Plain observation.",
	}}, 5)

	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix",
		CauseLink: &domain.CardReworkCauseLink{PriorReviewID: rvA1.ID, PriorFindingID: "nonexistent", Criterion: "preserve_entered_fields", Mechanism: "service_rule_state_merge"},
	}); err == nil {
		t.Fatal("expected nonexistent prior_finding_id in cause_link to fail")
	}

	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix field preservation",
		CauseLink: &domain.CardReworkCauseLink{
			PriorReviewID: rvA1.ID, PriorFindingID: "f-a1",
			Criterion: "preserve_entered_fields", Mechanism: "service_rule_state_merge",
		},
	})
	shaA2 := strings.Repeat("2", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaA2, Evidence: "A v2",
	})
	rvA2 := runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, cardA.ID, shaA2, []domain.RequestReviewFinding{{
		ID: "f-a2", File: "internal/service/form.go", Line: 88, Severity: "major",
		Title: "Second field cleared on service rule switch",
		Body:  "Prior-Finding: f-a1\nControl: changing service rule keeps prior fields\nCounterexample: comment field wiped\n",
	}}, 5)
	bA := mustReadCardReviewBudget(t, s, req.ID, cardA.ID, 5)
	if bA.RepeatStop == nil || bA.RepeatStop.ProofBasis != domain.RepeatProofBasisCoordinatorEvidenceLink ||
		rvA2.Findings[0].Lineage != domain.FindingLineageRepeated {
		t.Fatalf("expected coordinator_evidence_link repeat-stop, got rv=%+v budget=%+v", rvA2, bA)
	}

	// Card B: valid coordinator link, but r2 fails with a COMPLETELY DIFFERENT defect -> NO repeat-stop!
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	shaB1 := strings.Repeat("3", 40)
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB1, Evidence: "B v1"})
	rvB1 := runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, cardB.ID, shaB1, []domain.RequestReviewFinding{{
		ID: "f-b1", File: "internal/service/fields.go", Line: 20, Severity: "major",
		Title: "Field entered earlier dropped after rule change", Body: "Plain observation.",
	}}, 5)
	cardB = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix field preservation",
		CauseLink: &domain.CardReworkCauseLink{
			PriorReviewID: rvB1.ID, PriorFindingID: "f-b1",
			Criterion: "preserve_entered_fields", Mechanism: "service_rule_state_merge",
		},
	})
	shaB2 := strings.Repeat("4", 40)
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaB2, Evidence: "B v2",
	})
	_ = runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, cardB.ID, shaB2, []domain.RequestReviewFinding{{
		ID: "f-b2", File: "internal/export/csv.go", Line: 12, Severity: "major",
		Title: "CSV exporter crashes on empty slice",
		Body:  "Criterion: csv_export_stability\nMechanism: empty_slice_bounds_check\nEffect: index_out_of_range_panic\n",
	}}, 5)
	if bB := mustReadCardReviewBudget(t, s, req.ID, cardB.ID, 5); bB.RepeatStop != nil {
		t.Fatalf("unrelated r2 defect must NOT trigger coordinator cause_link repeat-stop: %+v", bB.RepeatStop)
	}
	assertAmbiguousPriorCauseLinkRejected(t, s, proj, req.ID, baseSHA)
}

func assertAmbiguousPriorCauseLinkRejected(t *testing.T, s *Store, proj domain.Project, reqID, baseSHA string) {
	t.Helper()
	ctx := t.Context()
	cardC := mustAddTaskResultCard(t, s, reqID, "Card Ambiguous Prior", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, reqID, cardC.ID, baseSHA)
	cardC = mustMoveTaskResultCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "development", ExpectedVersion: cardC.Version})
	shaC1 := strings.Repeat("5", 40)
	cardC = mustMoveTaskResultCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "review", ExpectedVersion: cardC.Version, Revision: shaC1, Evidence: "C v1"})
	rvC1 := runFailedCardReviewWithFindings(t, s, proj.ID, reqID, cardC.ID, shaC1, []domain.RequestReviewFinding{{
		ID: "f-c1", File: "internal/service/fields.go", Line: 20, Severity: "major", Title: "Ambiguous prior finding",
		Body: "Criterion: preserve_entered_fields\nMechanism: service_rule_a\nMechanism: service_rule_b\nEffect: field_dropped\n",
	}}, 5)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: cardC.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix",
		CauseLink: &domain.CardReworkCauseLink{PriorReviewID: rvC1.ID, PriorFindingID: "f-c1", Criterion: "preserve_entered_fields", Mechanism: "service_rule_a"},
	}); err == nil {
		t.Fatal("expected cause_link targeting ambiguous prior r1 finding to fail")
	}
}

func assertPreV52ByteExactReplayWithoutStrategy(t *testing.T, s *Store, reqID, cardID string, stop *domain.CardReviewRepeatStop, rv2ID string) {
	t.Helper()
	ctx := t.Context()
	legacyKey := uuid.NewV4().String()
	legacyIn := RequestInput{
		ExpectedStopID: stop.StopID, ExpectedReviewID: rv2ID, ExpectedResultVersion: 2, ExpectedBlockEventID: stop.BlockEventID,
		Reason: "pre-v52 clear",
	}
	legacyTarget := RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID}
	legacyMut := requestMutation(legacyTarget, legacyKey, legacyIn)
	wantBody := `{"cleared":true,"stop":{"stop_id":"` + stop.StopID + `"}}`
	txSeed, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := resultReceipt(ctx, txSeed, legacyMut, Result{Status: 200, Body: []byte(wantBody)}); err != nil {
		_ = txSeed.Rollback()
		t.Fatal(err)
	}
	if err := txSeed.Commit(); err != nil {
		t.Fatal(err)
	}
	replayed, err := s.MutateRequestVerified(ctx, legacyTarget, legacyKey, legacyIn, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil || replayed.Status != 200 || string(replayed.Body) != wantBody {
		t.Fatalf("expected byte-exact pre-v52 replay without strategy, got status=%d body=%s err=%v", replayed.Status, string(replayed.Body), err)
	}
}

func assertFinalRoundRepeatOverlapCase(t *testing.T, s *Store, projID, reqID string, cardCap2 domain.RequestCard, sha1, sha2, groundedBody string) {
	t.Helper()
	cardCap2 = mustMoveTaskResultCard(t, s, reqID, cardCap2.ID, cardCap2.ID, RequestInput{State: "development", ExpectedVersion: cardCap2.Version})
	cardCap2 = mustMoveTaskResultCard(t, s, reqID, cardCap2.ID, cardCap2.ID, RequestInput{State: "review", ExpectedVersion: cardCap2.Version, Revision: sha1, Evidence: "v1"})
	rvCap1 := runFailedCardReviewWithFindings(t, s, projID, reqID, cardCap2.ID, sha1, []domain.RequestReviewFinding{{
		ID: "cap1", File: "a.go", Line: 1, Severity: "major", Title: "Title A", Body: groundedBody,
	}}, 2)
	cardCap2 = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardCap2.ID, RequestInput{State: "review", ExpectedVersion: cardCap2.Version, ReviewAction: domain.CardReviewActionRework, Reason: "rework"})
	cardCap2 = mustMoveTaskResultCard(t, s, reqID, cardCap2.ID, cardCap2.ID, RequestInput{State: "review", ExpectedVersion: cardCap2.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2, Evidence: "v2"})
	rvCap2 := runFailedCardReviewWithFindings(t, s, projID, reqID, cardCap2.ID, sha2, []domain.RequestReviewFinding{{
		ID: "cap2", File: "b.go", Line: 2, Severity: "major", Title: "Title B", Body: groundedBody,
	}}, 2)
	if rvCap2.Diagnostic == nil || rvCap2.Diagnostic.ReasonCode != "repeat_cause_stopped" ||
		rvCap2.Diagnostic.NextStep != "owner_review_repeat_stop" ||
		rvCap2.Findings[0].Lineage != domain.FindingLineageRepeated ||
		!strings.Contains(rvCap2.StopReason, "review round limit") {
		t.Fatalf("final-round 2/2 card_review repeat must unify repeat-stop + round-limit diagnostics: %+v", rvCap2)
	}
	bCap2 := assertExhaustedCardRepeatStopContext(t, s, reqID, cardCap2.ID, rvCap1.ID, rvCap2.ID)
	assertExhaustedCardRepeatStopCleared(t, s, reqID, cardCap2.ID, bCap2.RepeatStop, rvCap2.ID)
}

func assertExhaustedCardRepeatStopContext(t *testing.T, s *Store, reqID, cardID, priorRevID, curRevID string) domain.CardReviewBudget {
	t.Helper()
	ctx := t.Context()
	bCap2 := mustReadCardReviewBudget(t, s, reqID, cardID, 2)
	if !bCap2.Exhausted || bCap2.RepeatStop == nil || bCap2.RemainingRounds != 0 || bCap2.OwnerGrantedRounds != 0 ||
		bCap2.RepeatStop.PriorReviewID != priorRevID || bCap2.RepeatStop.ReviewID != curRevID ||
		bCap2.RepeatStop.RemainingRoundsAtStop != 0 || bCap2.RepeatStop.BudgetRemainingAtStop || bCap2.RepeatStop.EffectiveMaxRoundsAtStop != 2 {
		t.Fatalf("final-round 2/2 card_review repeat must persist exhausted RepeatStop matching candidate_review: %+v", bCap2)
	}
	var blockCount int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM request_events WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.review_id')=?`, reqID, curRevID).Scan(&blockCount); err != nil || blockCount != 1 {
		t.Fatalf("expected strictly 1 work_blocked event on final-round overlap, got %d err=%v", blockCount, err)
	}
	txCap, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rvCtx, capCause, capErr := buildReviewBlockContextTx(ctx, txCap, domain.BlockReaction{
		RequestID: reqID, Participant: cardID, BlockSource: domain.RequestBlockSourceReview,
		ReviewID: curRevID, EventID: bCap2.CurrentReviewBlockEventID,
	})
	_ = txCap.Rollback()
	if capErr != nil || capCause != domain.BlockCauseReviewRepeatStopped || rvCtx == nil || !rvCtx.RoundLimitReached || rvCtx.BudgetRemaining || rvCtx.RemainingRounds != 0 {
		t.Fatalf("final-round 2/2 card_review repeat block context must report review_repeat_stopped + RoundLimitReached=true: cause=%q ctx=%+v err=%v", capCause, rvCtx, capErr)
	}
	return bCap2
}

func assertExhaustedCardRepeatStopCleared(t *testing.T, s *Store, reqID, cardID string, stop *domain.CardReviewRepeatStop, curRevID string) {
	t.Helper()
	clearRes, err := s.MutateRequestVerified(t.Context(), RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: stop.StopID, ExpectedReviewID: curRevID, ExpectedResultVersion: 2, ExpectedBlockEventID: stop.BlockEventID,
		Strategy: domain.RepeatClearStrategyReworkNewApproach, Reason: "clear unified 2/2 card repeat stop",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}})
	if err != nil {
		t.Fatalf("clear unified 2/2 card repeat-stop failed: %v", err)
	}
	var cleared domain.CardReviewRepeatClearResult
	if err := json.Unmarshal(clearRes.Body, &cleared); err != nil {
		t.Fatal(err)
	}
	if !cleared.Budget.Exhausted || cleared.Budget.RemainingRounds != 0 || cleared.Budget.OwnerGrantedRounds != 0 ||
		slices.Contains(cleared.Budget.AvailableActions, "request_review") ||
		!slices.Contains(cleared.Budget.AvailableActions, "owner_review_continue_on_new_revision") {
		t.Fatalf("clearing unified 2/2 card repeat-stop must keep budget exhausted requiring +1 review-continue: %+v", cleared.Budget)
	}
}

// Observable failure:
//  1. narrow_to_manual_fallback MUST be rejected with 409 when TaskSpec.ManualFallback is empty.
//  2. On the final review round (2/2), a proven repeat MUST preserve exhausted/round-limit
//     behavior without bypassing +1 grants and emit strictly ONE work_blocked event while
//     retaining repeated lineage and cause groups.
//  3. Pre-v52 byte-exact idempotency receipt replay (without strategy field) keeps returning 200.
func TestMVPRepeatClearStrategyGuardFinalRoundOverlapAndV51Replay(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "strategy-and-final-round.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "strategy-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Strategy guard and final round", domain.RequestReviewPolicyMVP)
	noFallbackSpec := &domain.TaskSpec{
		ExpectedResult:     "Strict automated behavior only",
		DeliverableKind:    domain.DeliverableKindGit,
		DeliveryTarget:     domain.DeliveryTargetLocal,
		AcceptanceCriteria: "confirmed_shortage_only",
		VerificationMethod: "unit tests",
	}
	cardNoFB := mustAddTaskResultCard(t, s, req.ID, "Card Without ManualFallback", nil, noFallbackSpec)
	cardCap2 := mustAddTaskResultCard(t, s, req.ID, "Card Final Round Overlap", nil, noFallbackSpec)
	baseSHA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardNoFB.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardCap2.ID, baseSHA)

	const groundedBody = "Criterion: confirmed_shortage_only\nMechanism: serial_cardinality_tokenization\nEffect: ambiguous_item_classified_as_confirmed_shortage\n"
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)

	cardNoFB = mustMoveTaskResultCard(t, s, req.ID, cardNoFB.ID, cardNoFB.ID, RequestInput{State: "development", ExpectedVersion: cardNoFB.Version})
	cardNoFB = mustMoveTaskResultCard(t, s, req.ID, cardNoFB.ID, cardNoFB.ID, RequestInput{State: "review", ExpectedVersion: cardNoFB.Version, Revision: sha1, Evidence: "v1"})
	_ = runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, cardNoFB.ID, sha1, []domain.RequestReviewFinding{{
		ID: "nf1", File: "a.go", Line: 1, Severity: "major", Title: "Title A", Body: groundedBody,
	}}, 5)
	cardNoFB = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardNoFB.ID, RequestInput{State: "review", ExpectedVersion: cardNoFB.Version, ReviewAction: domain.CardReviewActionRework, Reason: "rework"})
	cardNoFB = mustMoveTaskResultCard(t, s, req.ID, cardNoFB.ID, cardNoFB.ID, RequestInput{State: "review", ExpectedVersion: cardNoFB.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2, Evidence: "v2"})
	rv2 := runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, cardNoFB.ID, sha2, []domain.RequestReviewFinding{{
		ID: "nf2", File: "b.go", Line: 2, Severity: "major", Title: "Title B", Body: groundedBody,
	}}, 5)
	bNoFB := mustReadCardReviewBudget(t, s, req.ID, cardNoFB.ID, 5)
	if bNoFB.RepeatStop == nil || len(bNoFB.RepeatStop.StrategyOptions) != 2 || bNoFB.RepeatStop.StrategyOptions[1].Available {
		t.Fatalf("expected narrow_to_manual_fallback unavailable when TaskSpec.ManualFallback is empty: %+v", bNoFB.RepeatStop)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: req.ID, CardID: cardNoFB.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: bNoFB.RepeatStop.StopID, ExpectedReviewID: rv2.ID, ExpectedResultVersion: 2, ExpectedBlockEventID: bNoFB.RepeatStop.BlockEventID,
		Strategy: domain.RepeatClearStrategyNarrowToManualFallback, Reason: "try unagreed narrowing",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err == nil || !strings.Contains(err.Error(), "TaskSpec.manual_fallback") {
		t.Fatalf("expected 409 rejecting narrow_to_manual_fallback without TaskSpec.ManualFallback, got %v", err)
	}

	assertPreV52ByteExactReplayWithoutStrategy(t, s, req.ID, cardNoFB.ID, bNoFB.RepeatStop, rv2.ID)
	assertFinalRoundRepeatOverlapCase(t, s, proj.ID, req.ID, cardCap2, sha1, sha2, groundedBody)
}

func assertExhaustedCandidateRepeatStopAndClear(t *testing.T, s *Store, reqID, cardID, op1ID, op2ID string) {
	t.Helper()
	b := mustReadCardReviewBudget(t, s, reqID, cardID, 2)
	if b.RepeatStop == nil || !b.Exhausted || b.ConsumedRounds != 2 || b.RemainingRounds != 0 || b.OwnerGrantedRounds != 0 {
		t.Fatalf("expected exhausted 2/2 candidate_review repeat-stop, got %+v", b)
	}
	if b.RepeatStop.PriorReviewID != op1ID || b.RepeatStop.ReviewID != op2ID ||
		b.RepeatStop.RemainingRoundsAtStop != 0 || b.RepeatStop.BudgetRemainingAtStop || b.RepeatStop.EffectiveMaxRoundsAtStop != 2 {
		t.Fatalf("unexpected repeat-stop snapshot on 2/2 limit: %+v", b.RepeatStop)
	}
	var blockCount int
	if err := s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM request_events WHERE request_id=? AND kind='work_blocked'`, reqID).Scan(&blockCount); err != nil || blockCount != 1 {
		t.Fatalf("expected strictly 1 work_blocked event on 2/2 candidate_review repeat, got %d err=%v", blockCount, err)
	}
	clearRes, err := s.MutateRequestVerified(t.Context(), RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: b.RepeatStop.StopID, ExpectedReviewID: op2ID, ExpectedResultVersion: 2, ExpectedBlockEventID: b.RepeatStop.BlockEventID,
		Strategy: domain.RepeatClearStrategyReworkNewApproach, Reason: "clear 2/2 candidate repeat stop",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}})
	if err != nil {
		t.Fatalf("clear 2/2 candidate repeat-stop failed: %v", err)
	}
	var cleared domain.CardReviewRepeatClearResult
	if err := json.Unmarshal(clearRes.Body, &cleared); err != nil {
		t.Fatal(err)
	}
	if !cleared.Budget.Exhausted || cleared.Budget.RemainingRounds != 0 || cleared.Budget.OwnerGrantedRounds != 0 ||
		slices.Contains(cleared.Budget.AvailableActions, "request_review") ||
		!slices.Contains(cleared.Budget.AvailableActions, "owner_review_continue_on_new_revision") {
		t.Fatalf("clearing 2/2 candidate repeat-stop must NOT bypass exhausted/+1 grant: %+v", cleared.Budget)
	}
}

// Observable failure: two matching grounded candidate_review FAILs hitting the
// final round limit (2/2) must still record the repeat-stop context (remaining=0,
// budget_remaining=false, exhausted=true), emit strictly ONE review-sourced
// work_blocked event (not a generic ACP block without repeat context), avoid a
// 3rd auto-rework, spend 0 extra grants, and STILL require +1 review-continue
// after repeat-stop clear.
func TestCandidateReviewRepeatStopOnFinalRoundLimitPreservesExhaustedAndRepeatContext(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "cand-final-round-repeat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "cand-final-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Candidate review final-round repeat", domain.RequestReviewPolicyMVP)
	card := mustAddTaskResultCard(t, s, req.ID, "Cand Limit 2 Card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, strings.Repeat("a", 40))

	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	sha1 := strings.Repeat("1", 40)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	op1 := runOneFailedCandidateReviewOp(t, s, proj.ID, req.ID, card, sha1, "internal/shortage/extract.go", "Missing tenant authz check (v1)", 2)
	card = mustReadCardForRepeatTest(t, s, req.ID, card.ID)
	if card.ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("expected 1st candidate_review FAIL (1/2) to auto-rework, got %s", card.ReviewStatus)
	}

	sha2 := strings.Repeat("2", 40)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2, Evidence: "v2",
	})
	op2 := runOneFailedCandidateReviewOp(t, s, proj.ID, req.ID, card, sha2, "internal/shortage/lines.go", "Missing tenant authz check (v2)", 2)
	card = mustReadCardForRepeatTest(t, s, req.ID, card.ID)
	if card.ReviewStatus != domain.CardReviewStatusPendingReview {
		t.Fatalf("2/2 candidate_review repeat must NOT auto-rework, got %s", card.ReviewStatus)
	}

	assertExhaustedCandidateRepeatStopAndClear(t, s, req.ID, card.ID, op1.ID, op2.ID)
}
