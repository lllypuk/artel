package domain

import "testing"

func TestComputeFindingCauseKeyV1StabilityAndAmbiguityGuards(t *testing.T) {
	// Same defect with shifted line refs, commit SHAs, and round refs must produce identical v1 key.
	k1, v1 := ComputeFindingCauseKeyV1("./internal/store/Quota.go", "Round 1: Missing authz check in quota_guard at line 42 (commit a1b2c3d4)")
	k2, v2 := ComputeFindingCauseKeyV1("internal/store/Quota.go", "r02 missing authz check in quota_guard :108-115 (deadbeef1234)")
	if k1 == "" || v1 != FindingFingerprintVersionV1 || k1 != k2 || v2 != v1 {
		t.Fatalf("expected matching v1 cause keys across volatile metadata, got (%q,%q) vs (%q,%q)", k1, v1, k2, v2)
	}

	// Russian round/attempt prefixes must normalize identically across rounds.
	kRU1, _ := ComputeFindingCauseKeyV1("internal/store/Quota.go", "Раунд 1: Отсутствует проверка прав арендатора")
	kRU2, _ := ComputeFindingCauseKeyV1("internal/store/Quota.go", "Попытка 2: Отсутствует проверка прав арендатора")
	if kRU1 == "" || kRU1 != kRU2 {
		t.Fatalf("expected matching v1 cause keys across Russian round/attempt prefixes, got %q vs %q", kRU1, kRU2)
	}

	// Inline file:line references (quota.go:42 vs quota.go:88) must normalize identically.
	kInline1, _ := ComputeFindingCauseKeyV1("internal/store/Quota.go", "Missing guard in quota.go:42 before write")
	kInline2, _ := ComputeFindingCauseKeyV1("internal/store/Quota.go", "Missing guard in quota.go:88-92 before write")
	if kInline1 == "" || kInline1 != kInline2 {
		t.Fatalf("expected matching v1 cause keys across inline file:line shifts, got %q vs %q", kInline1, kInline2)
	}

	// Case-sensitive relative paths must stay distinct.
	kLower, _ := ComputeFindingCauseKeyV1("internal/store/quota.go", "Missing authz check in quota_guard")
	if kLower == k1 {
		t.Fatalf("expected case-preserving file path to yield distinct cause_key, got %q", kLower)
	}

	// Distinct defects in the same file must NOT merge.
	kOther, _ := ComputeFindingCauseKeyV1("internal/store/Quota.go", "Race condition in audit log flush")
	if kOther == "" || kOther == k1 {
		t.Fatalf("expected distinct defects in same file to stay distinct: k1=%q kOther=%q", k1, kOther)
	}

	// Blank, traversal, or ambiguous titles must return empty key and never auto-stop.
	for _, tc := range []struct{ file, title string }{
		{"", "Missing authz check in quota_guard"},
		{"../escape.go", "Missing authz check in quota_guard"},
		{"internal/store/Quota.go", ""},
		{"internal/store/Quota.go", "bug"},
		{"internal/store/Quota.go", "fix issue error"},
		{"internal/store/Quota.go", "line 42 a1b2c3d4"},
	} {
		if k, v := ComputeFindingCauseKeyV1(tc.file, tc.title); k != "" || v != "" {
			t.Fatalf("expected empty key for ambiguous input (%q,%q), got (%q,%q)", tc.file, tc.title, k, v)
		}
	}
}

func TestFindingClassificationNeverDowngradesBlockingOrFabricatesUnknowns(t *testing.T) {
	// Blocking severity in a test file keeps surface=test_harness AND classification=blocking_breakage.
	fTestMajor := RequestReviewFinding{
		ID:       "f1",
		File:     "internal/app/quota_test.go",
		Severity: "major",
		Title:    "Test assertion silently skips permission check",
		Body:     "Assertion is commented out.",
	}
	if got := ClassifyFindingSurface(fTestMajor.File); got != FindingSurfaceTestHarness {
		t.Fatalf("surface=%q want %q", got, FindingSurfaceTestHarness)
	}
	if got := ClassifyFindingCategory(fTestMajor); got != FindingClassBlockingBreakage {
		t.Fatalf("classification=%q want %q", got, FindingClassBlockingBreakage)
	}
	if got := ClassifyFindingEvidenceMode(fTestMajor); got != FindingEvidenceUnknown {
		t.Fatalf("unproven evidence_mode=%q want %q", got, FindingEvidenceUnknown)
	}

	// Explicit reproduction marker -> reproduced; explicit static marker -> static.
	fRepro := fTestMajor
	fRepro.Body = "Reproduced with go test: FAIL: TestQuota"
	if got := ClassifyFindingEvidenceMode(fRepro); got != FindingEvidenceReproduced {
		t.Fatalf("evidence_mode=%q want %q", got, FindingEvidenceReproduced)
	}
	fReproRU := fTestMajor
	fReproRU.Body = "Воспроизведено командой go test ./internal/store"
	if got := ClassifyFindingEvidenceMode(fReproRU); got != FindingEvidenceReproduced {
		t.Fatalf("RU reproduced evidence_mode=%q want %q", got, FindingEvidenceReproduced)
	}
	fStatic := fTestMajor
	fStatic.Reason = "Observed via static analysis of branch"
	if got := ClassifyFindingEvidenceMode(fStatic); got != FindingEvidenceStatic {
		t.Fatalf("evidence_mode=%q want %q", got, FindingEvidenceStatic)
	}

	// Negations, bare prose mentions, and ambiguous/contradictory markers must NEVER be misclassified as reproduced;
	// space-separated colon markers, affirmative exit-code evidence, and Cyrillic inflections must match accurately.
	for _, tc := range []struct {
		body string
		want string
	}{
		{"Static analysis, not reproduced", FindingEvidenceStatic},
		{"Static analysis, не воспроизведено", FindingEvidenceStatic},
		{"Статический анализ выявил отсутствие проверки", FindingEvidenceStatic},
		{"Could not be reproduced in local suite", FindingEvidenceUnknown},
		{"Не было воспроизведено в тестах", FindingEvidenceUnknown},
		{"The caller ignores the exit code from helper", FindingEvidenceUnknown},
		{"Not reproduced in unit tests", FindingEvidenceUnknown},
		{"Не воспроизведено, обнаружено при чтении кода", FindingEvidenceUnknown},
		{"Unreproduced race suspected on shutdown", FindingEvidenceUnknown},
		{"Cannot reproduce locally without production fixture", FindingEvidenceUnknown},
		{"Reproduced locally; also noted in static analysis", FindingEvidenceUnknown},
		{"FAIL: TestQuota", FindingEvidenceReproduced},
		{"panic: runtime error: invalid memory address", FindingEvidenceReproduced},
		{"Repro: go test ./internal/store -run TestQuota", FindingEvidenceReproduced},
		{"Command exited with code 2 on invalid token", FindingEvidenceReproduced},
		{"Observed exit code 1 when deleting tenant", FindingEvidenceReproduced},
	} {
		fNeg := fTestMajor
		fNeg.Body = tc.body
		if got := ClassifyFindingEvidenceMode(fNeg); got != tc.want {
			t.Fatalf("body=%q: evidence_mode=%q want %q", tc.body, got, tc.want)
		}
	}

	// Minor with ambiguous prose -> unknown (never fabricated).
	fMinorAmb := RequestReviewFinding{Severity: "minor", Title: "Consider edge case", Body: "Might matter later"}
	if got := ClassifyFindingCategory(fMinorAmb); got != FindingClassUnknown {
		t.Fatalf("ambiguous minor classification=%q want %q", got, FindingClassUnknown)
	}
	fMinorDebt := RequestReviewFinding{Severity: "minor", Title: "Follow-up tech debt cleanup"}
	if got := ClassifyFindingCategory(fMinorDebt); got != FindingClassDeferredDebt {
		t.Fatalf("debt minor classification=%q want %q", got, FindingClassDeferredDebt)
	}
	fMinorRec := RequestReviewFinding{Severity: "minor", Title: "Cosmetic naming suggestion"}
	if got := ClassifyFindingCategory(fMinorRec); got != FindingClassRecommendation {
		t.Fatalf("rec minor classification=%q want %q", got, FindingClassRecommendation)
	}
}

func makeTestFailedCardReview(id string, round int, resVer int64, file, title, body string, lenses []string) CardReview {
	return CardReview{
		ID:            id,
		Round:         round,
		ResultVersion: resVer,
		State:         RequestReviewFailed,
		GatePassed:    false,
		GatingCount:   1,
		Findings: []RequestReviewFinding{{
			ID:       "f-" + id,
			File:     file,
			Severity: "major",
			Title:    title,
			Body:     body,
			Lenses:   lenses,
		}},
	}
}

func assertGroundedRepeatMatchDetails(t *testing.T, r1, r2 CardReview, m *CardReviewRepeatMatch) {
	t.Helper()
	if m == nil || m.PriorReviewID != r1.ID || m.PriorResultVersion != 1 || len(m.CauseKeys) != 1 ||
		m.ProofBasis != RepeatProofBasisCriterionMechanismEffect || m.Criterion != "tenant_isolation_before_delete" ||
		m.Mechanism != "pre_delete_tenant_guard" || m.Effect != "cross_tenant_record_deleted" {
		t.Fatalf("expected grounded v2 repeat match on r2, got %+v", m)
	}
	if r2.GatePassed || r2.ContractBoundary == nil || !r2.ContractBoundary.GateAuthoritative {
		t.Fatalf("AnnotateCardReview must preserve gate_passed=false and ContractBoundary: %+v", r2)
	}
	if r2.Findings[0].Lineage != FindingLineageRepeated || r2.Findings[0].PriorReviewID != r1.ID || r2.Findings[0].PriorFindingID != "f-"+r1.ID {
		t.Fatalf("expected repeated lineage on finding: %+v", r2.Findings[0])
	}
	if len(r2.CauseGroups) != 1 || r2.CauseGroups[0].Lineage != FindingLineageRepeated {
		t.Fatalf("expected 1 repeated cause group on r2: %+v", r2.CauseGroups)
	}
}

func TestAnnotateCardReviewRepeatSequenceRules(t *testing.T) {
	const groundedBody = "Criterion: tenant_isolation_before_delete\nMechanism: pre_delete_tenant_guard\nEffect: cross_tenant_record_deleted\nControl: delete rejects foreign tenant\nCounterexample: tenant B deleted tenant A row\n"

	// 1. Two consecutive verified failed rounds on DIFFERENT result versions with same grounded v2 cause
	// (even with different file, different title, and different lenses!) -> proven repeat match.
	r1 := makeTestFailedCardReview("11111111-1111-4111-8111-111111111111", 1, 1, "internal/auth.go", "Missing tenant isolation check on delete", groundedBody, []string{"bugs"})
	if m := AnnotateCardReview(&r1, nil); m != nil {
		t.Fatalf("round 1 must not trigger repeat match: %+v", m)
	}
	r2 := makeTestFailedCardReview("22222222-2222-4222-8222-222222222222", 2, 2, "internal/store/delete.go", "Foreign tenant row removed via batch endpoint", groundedBody, []string{"adversarial"})
	m := AnnotateCardReview(&r2, []CardReview{r1})
	assertGroundedRepeatMatchDetails(t, r1, r2, m)

	// 2. Same result_version retry -> NO repeat match.
	r2SameVer := makeTestFailedCardReview("22222222-2222-4222-8222-222222222224", 2, 1, "internal/auth.go", "Missing tenant isolation check on delete", groundedBody, []string{"bugs"})
	if mSame := AnnotateCardReview(&r2SameVer, []CardReview{r1}); mSame != nil {
		t.Fatalf("same-version retry must not trigger repeat match: %+v", mSame)
	}

	// 3. Intervening PASS resets the consecutive streak.
	rPass := CardReview{ID: "33333333-3333-4333-8333-333333333333", Round: 2, ResultVersion: 2, State: RequestReviewPassed, GatePassed: true}
	r3AfterPass := makeTestFailedCardReview("44444444-4444-4444-8444-444444444444", 3, 3, "internal/auth.go", "Missing tenant isolation check on delete", groundedBody, []string{"bugs"})
	if mAfterPass := AnnotateCardReview(&r3AfterPass, []CardReview{r1, rPass}); mAfterPass != nil {
		t.Fatalf("intervening PASS must break repeat streak: %+v", mAfterPass)
	}

	// 4. Intervening degraded/error round does NOT erase prior verified failure on v1.
	rDeg := CardReview{ID: "55555555-5555-4555-8555-555555555555", Round: 2, ResultVersion: 1, State: RequestReviewDegraded}
	r3AfterDeg := makeTestFailedCardReview("66666666-6666-4666-8666-666666666666", 3, 2, "internal/store/delete.go", "Retried after degraded", groundedBody, []string{"bugs"})
	if mAfterDeg := AnnotateCardReview(&r3AfterDeg, []CardReview{r1, rDeg}); mAfterDeg == nil || mAfterDeg.PriorReviewID != r1.ID {
		t.Fatalf("expected repeat match across intervening degraded round, got %+v", mAfterDeg)
	}
}

func TestAnnotateCardReviewUncertainAndCoordinatorLinks(t *testing.T) {
	const groundedBody = "Criterion: tenant_isolation_before_delete\nMechanism: pre_delete_tenant_guard\nEffect: cross_tenant_record_deleted\n"
	r1 := makeTestFailedCardReview("11111111-1111-4111-8111-111111111111", 1, 1, "internal/auth.go", "Missing tenant isolation check on delete", groundedBody, []string{"bugs"})
	AnnotateCardReview(&r1, nil)

	// Different mechanism in the SAME file and SAME title -> NO repeat match and NO uncertain link.
	diffMechBody := "Criterion: tenant_isolation_before_delete\nMechanism: session_cache_null_deref\nEffect: panic_on_expired_session\n"
	r2Diff := makeTestFailedCardReview("22222222-2222-4222-8222-222222222223", 2, 2, "internal/auth.go", "Missing tenant isolation check on delete", diffMechBody, []string{"bugs"})
	if mDiff := AnnotateCardReview(&r2Diff, []CardReview{r1}); mDiff != nil || len(r2Diff.UncertainLinks) != 0 {
		t.Fatalf("distinct mechanism in same file/title must not trigger repeat or uncertain link: m=%+v unc=%+v", mDiff, r2Diff.UncertainLinks)
	}

	// Shared criterion + mechanism with DIFFERENT effect -> UncertainLink ONLY, NEVER proven repeat
	// (even when a coordinator link omits Effect!).
	diffEffBody := "Criterion: tenant_isolation_before_delete\nMechanism: pre_delete_tenant_guard\nEffect: stale_audit_metric_counter\n"
	r2DiffEff := makeTestFailedCardReview("22222222-2222-4222-8222-222222222229", 2, 2, "internal/auth.go", "Audit counter drift", diffEffBody, []string{"bugs"})
	coordNoEff := CardReworkCauseLink{
		PriorReviewID:  r1.ID,
		PriorFindingID: "f-" + r1.ID,
		Criterion:      "tenant_isolation_before_delete",
		Mechanism:      "pre_delete_tenant_guard",
	}
	if mEff := AnnotateCardReviewWithLinks(&r2DiffEff, []CardReview{r1}, []CardReworkCauseLink{coordNoEff}); mEff != nil {
		t.Fatalf("different effect must NOT trigger proven repeat even with coordinator link omitting Effect: %+v", mEff)
	}
	if len(r2DiffEff.UncertainLinks) != 1 || r2DiffEff.UncertainLinks[0].Basis != UncertainLinkBasisCriterionMechanismEffectMismatch {
		t.Fatalf("expected uncertain link for criterion+mechanism with different effect, got %+v", r2DiffEff.UncertainLinks)
	}

	// Bare v1 (file+title only, no structured evidence and no coordinator link) -> UncertainLink ONLY, NEVER proven repeat!
	r1Bare := makeTestFailedCardReview("11111111-1111-4111-8111-111111111119", 1, 1, "internal/auth.go", "Missing tenant isolation check on delete", "Plain prose only.", []string{"bugs"})
	AnnotateCardReview(&r1Bare, nil)
	r2Bare := makeTestFailedCardReview("22222222-2222-4222-8222-222222222228", 2, 2, "internal/auth.go", "Missing tenant isolation check on delete (line 99)", "Plain prose only.", []string{"bugs"})
	if mBare := AnnotateCardReview(&r2Bare, []CardReview{r1Bare}); mBare != nil {
		t.Fatalf("bare v1 file+title must NOT trigger proven repeat: %+v", mBare)
	}
	if len(r2Bare.UncertainLinks) != 1 || r2Bare.UncertainLinks[0].Basis != UncertainLinkBasisHeuristicFileTitleV1 {
		t.Fatalf("expected heuristic_file_title_v1 uncertain link, got %+v", r2Bare.UncertainLinks)
	}

	// Unverified Prior-Finding ref alone -> UncertainLink ONLY, NEVER proven repeat!
	r2UnvRef := makeTestFailedCardReview("22222222-2222-4222-8222-222222222227", 2, 2, "internal/other.go", "Another wording", "Prior-Finding: f-"+r1Bare.ID+"\n", []string{"bugs"})
	if mRef := AnnotateCardReview(&r2UnvRef, []CardReview{r1Bare}); mRef != nil {
		t.Fatalf("unverified Prior-Finding ref alone must NOT trigger proven repeat: %+v", mRef)
	}
	if len(r2UnvRef.UncertainLinks) != 1 || r2UnvRef.UncertainLinks[0].Basis != UncertainLinkBasisUnverifiedPriorFindingRef {
		t.Fatalf("expected unverified_prior_finding_ref uncertain link, got %+v", r2UnvRef.UncertainLinks)
	}

	// Validated coordinator link corroborated by r2 finding -> PROVEN repeat; unrelated r2 finding -> NO repeat!
	coordLink := CardReworkCauseLink{
		PriorReviewID:  r1Bare.ID,
		PriorFindingID: "f-" + r1Bare.ID,
		Criterion:      "tenant_isolation_before_delete",
		Mechanism:      "pre_delete_tenant_guard",
	}
	r2CoordCorrob := makeTestFailedCardReview("22222222-2222-4222-8222-222222222226", 2, 2, "internal/other.go", "Still fails guard", "Prior-Finding: f-"+r1Bare.ID+"\n", []string{"bugs"})
	if mCoord := AnnotateCardReviewWithLinks(&r2CoordCorrob, []CardReview{r1Bare}, []CardReworkCauseLink{coordLink}); mCoord == nil || mCoord.ProofBasis != RepeatProofBasisCoordinatorEvidenceLink {
		t.Fatalf("expected coordinator_evidence_link proven repeat, got %+v", mCoord)
	}
	r2CoordUnrel := makeTestFailedCardReview("22222222-2222-4222-8222-222222222225", 2, 2, "internal/other.go", "Unrelated formatting crash", "Criterion: csv_export_format\nMechanism: utf8_bom_writer\nEffect: malformed_header_bytes\n", []string{"bugs"})
	if mUnrel := AnnotateCardReviewWithLinks(&r2CoordUnrel, []CardReview{r1Bare}, []CardReworkCauseLink{coordLink}); mUnrel != nil {
		t.Fatalf("unrelated r2 bug must NOT trigger coordinator_evidence_link repeat: %+v", mUnrel)
	}
}

func TestNormalizeCauseOperatorsAndConflictingStructuredLabels(t *testing.T) {
	// Opposite comparison operators MUST produce distinct v2 keys and never match as repeats.
	kLt, vLt := ComputeFindingCauseKeyV2("confirmed_shortage_only", "serial_count < 2", "ambiguous_shortage_sent")
	kGt, vGt := ComputeFindingCauseKeyV2("confirmed_shortage_only", "serial_count > 2", "ambiguous_shortage_sent")
	kLe, _ := ComputeFindingCauseKeyV2("confirmed_shortage_only", "serial_count <= 2", "ambiguous_shortage_sent")
	kGe, _ := ComputeFindingCauseKeyV2("confirmed_shortage_only", "serial_count >= 2", "ambiguous_shortage_sent")
	kEq, _ := ComputeFindingCauseKeyV2("confirmed_shortage_only", "serial_count == 2", "ambiguous_shortage_sent")
	kNe, _ := ComputeFindingCauseKeyV2("confirmed_shortage_only", "serial_count != 2", "ambiguous_shortage_sent")
	if kLt == "" || vLt != FindingFingerprintVersionV2 || kGt == "" || vGt != FindingFingerprintVersionV2 {
		t.Fatalf("expected grounded v2 keys for operator conditions, got lt=%q gt=%q", kLt, kGt)
	}
	if kLt == kGt || kLe == kGe || kEq == kNe || kLt == kLe {
		t.Fatalf("opposite comparison operators collided: lt=%q gt=%q le=%q ge=%q eq=%q ne=%q", kLt, kGt, kLe, kGe, kEq, kNe)
	}
	// Bare operator expression with insufficient meaningful words remains ungrounded.
	if _, ok := NormalizeCauseIdentifier("a < b"); ok {
		t.Fatal("trivial 'a < b' must not become grounded via operator tokens")
	}

	// Conflicting duplicate structured labels in one finding must invalidate that field
	// and exclude the ambiguous finding from automatic v2 and coordinator repeat matching.
	r1 := makeTestFailedCardReview("11111111-1111-4111-8111-111111111111", 1, 1, "a.go", "Serial count bug",
		"Criterion: confirmed_shortage_only\nMechanism: serial_count < 2\nEffect: ambiguous_shortage_sent\n", []string{"bugs"})
	AnnotateCardReview(&r1, nil)
	r2Conflict := makeTestFailedCardReview("22222222-2222-4222-8222-222222222222", 2, 2, "a.go", "Serial count bug",
		"Criterion: confirmed_shortage_only\nMechanism: serial_count < 2\nMechanism: serial_count > 2\nEffect: ambiguous_shortage_sent\nPrior-Finding: f-"+r1.ID+"\n", []string{"bugs"})
	ev := ExtractFindingCauseEvidence(r2Conflict.Findings[0])
	if !ev.Ambiguous || ev.Mechanism != "" {
		t.Fatalf("expected conflicting duplicate Mechanism labels to mark Ambiguous=true and clear Mechanism, got %+v", ev)
	}
	coordLnk := CardReworkCauseLink{PriorReviewID: r1.ID, PriorFindingID: "f-" + r1.ID, Criterion: "confirmed_shortage_only", Mechanism: "serial_count < 2"}
	if m := AnnotateCardReviewWithLinks(&r2Conflict, []CardReview{r1}, []CardReworkCauseLink{coordLnk}); m != nil {
		t.Fatalf("ambiguous conflicting structured labels in r2 must NOT trigger repeat match: %+v", m)
	}
	if r2Conflict.Findings[0].CauseKey != "" {
		t.Fatalf("ambiguous conflicting finding must NOT fall back to v1 CauseKey: %+v", r2Conflict.Findings[0])
	}

	// Mirror case: conflicting duplicate structured labels in prior round r1 MUST
	// also prevent a coordinator cause_link from turning r2 into a proven repeat.
	r1Conflict := makeTestFailedCardReview("11111111-1111-4111-8111-111111111112", 1, 1, "a.go", "Serial count bug",
		"Criterion: confirmed_shortage_only\nMechanism: serial_count < 2\nMechanism: serial_count > 2\nEffect: ambiguous_shortage_sent\n", []string{"bugs"})
	AnnotateCardReview(&r1Conflict, nil)
	r2Clean := makeTestFailedCardReview("22222222-2222-4222-8222-222222222223", 2, 2, "a.go", "Serial count bug",
		"Criterion: confirmed_shortage_only\nMechanism: serial_count < 2\nEffect: ambiguous_shortage_sent\nPrior-Finding: f-"+r1Conflict.ID+"\n", []string{"bugs"})
	coordLnkPrior := CardReworkCauseLink{PriorReviewID: r1Conflict.ID, PriorFindingID: "f-" + r1Conflict.ID, Criterion: "confirmed_shortage_only", Mechanism: "serial_count < 2"}
	if m := AnnotateCardReviewWithLinks(&r2Clean, []CardReview{r1Conflict}, []CardReworkCauseLink{coordLnkPrior}); m != nil {
		t.Fatalf("ambiguous conflicting structured labels in prior r1 must NOT allow coordinator link repeat match: %+v", m)
	}
	if r2Clean.Findings[0].Lineage != FindingLineageNew {
		t.Fatalf("expected r2 against ambiguous prior r1 to remain new, got %+v", r2Clean.Findings[0])
	}
}
