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

func TestAnnotateCardReviewRepeatSequenceRules(t *testing.T) {
	mkFailed := func(id string, round int, resVer int64, file, title string, lenses []string) CardReview {
		rv := CardReview{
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
				Lenses:   lenses,
			}},
		}
		return rv
	}

	// 1. Two consecutive verified failed rounds on DIFFERENT result versions with same cause -> match (even with different lenses!).
	r1 := mkFailed("11111111-1111-4111-8111-111111111111", 1, 1, "internal/auth.go", "Missing tenant isolation check on delete", []string{"bugs"})
	if m := AnnotateCardReview(&r1, nil); m != nil {
		t.Fatalf("round 1 must not trigger repeat match: %+v", m)
	}
	r2 := mkFailed("22222222-2222-4222-8222-222222222222", 2, 2, "internal/auth.go", "Missing tenant isolation check on delete (line 99)", []string{"adversarial"})
	m := AnnotateCardReview(&r2, []CardReview{r1})
	if m == nil || m.PriorReviewID != r1.ID || m.PriorResultVersion != 1 || len(m.CauseKeys) != 1 {
		t.Fatalf("expected repeat match on r2, got %+v", m)
	}
	if r2.GatePassed || r2.ContractBoundary == nil || !r2.ContractBoundary.GateAuthoritative {
		t.Fatalf("AnnotateCardReview must preserve gate_passed=false and ContractBoundary: %+v", r2)
	}
	if r2.Findings[0].Lineage != FindingLineageRepeated || r2.Findings[0].PriorReviewID != r1.ID || r2.Findings[0].PriorFindingID != "f-"+r1.ID {
		t.Fatalf("expected repeated lineage on finding: %+v", r2.Findings[0])
	}

	// 2. Different cause on r2 -> NO repeat match (not a global 2-round limit).
	r2Diff := mkFailed("22222222-2222-4222-8222-222222222223", 2, 2, "internal/auth.go", "Unhandled nil pointer in session cache", []string{"bugs"})
	if mDiff := AnnotateCardReview(&r2Diff, []CardReview{r1}); mDiff != nil {
		t.Fatalf("distinct cause must not trigger repeat match: %+v", mDiff)
	}

	// 3. Same result_version retry -> NO repeat match.
	r2SameVer := mkFailed("22222222-2222-4222-8222-222222222224", 2, 1, "internal/auth.go", "Missing tenant isolation check on delete", []string{"bugs"})
	if mSame := AnnotateCardReview(&r2SameVer, []CardReview{r1}); mSame != nil {
		t.Fatalf("same-version retry must not trigger repeat match: %+v", mSame)
	}

	// 4. Intervening PASS resets the consecutive streak.
	rPass := CardReview{ID: "33333333-3333-4333-8333-333333333333", Round: 2, ResultVersion: 2, State: RequestReviewPassed, GatePassed: true}
	r3AfterPass := mkFailed("44444444-4444-4444-8444-444444444444", 3, 3, "internal/auth.go", "Missing tenant isolation check on delete", []string{"bugs"})
	if mAfterPass := AnnotateCardReview(&r3AfterPass, []CardReview{r1, rPass}); mAfterPass != nil {
		t.Fatalf("intervening PASS must break repeat streak: %+v", mAfterPass)
	}

	// 5. Intervening degraded/error round does NOT erase prior verified failure on v1.
	rDeg := CardReview{ID: "55555555-5555-4555-8555-555555555555", Round: 2, ResultVersion: 1, State: RequestReviewDegraded}
	r3AfterDeg := mkFailed("66666666-6666-4666-8666-666666666666", 3, 2, "internal/auth.go", "Missing tenant isolation check on delete", []string{"bugs"})
	if mAfterDeg := AnnotateCardReview(&r3AfterDeg, []CardReview{r1, rDeg}); mAfterDeg == nil || mAfterDeg.PriorReviewID != r1.ID {
		t.Fatalf("expected repeat match across intervening degraded round, got %+v", mAfterDeg)
	}
}
