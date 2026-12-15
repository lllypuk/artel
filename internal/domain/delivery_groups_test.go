package domain

import (
	"slices"
	"strings"
	"testing"
)

func TestDeliveryGroupingPolicyModeRestrictionsAndAutoOutcome(t *testing.T) {
	def := DefaultProjectDeliveryGroupingPolicy("11111111-1111-4111-8111-111111111111")
	if def.DefaultMode != DeliveryGroupingModeAuto || !slices.Equal(def.AllowedModes, AllDeliveryGroupingModes()) {
		t.Fatalf("unexpected default grouping policy: %+v", def)
	}
	if !def.AllowsAutoOutcome(true, false) || !def.AllowsAutoOutcome(false, true) || !def.AllowsAutoOutcome(true, true) {
		t.Fatalf("default policy should allow all auto outcomes: %+v", def)
	}

	singleOnly := ProjectDeliveryGroupingPolicy{
		DefaultMode:  DeliveryGroupingModeSinglePR,
		AllowedModes: []DeliveryGroupingMode{DeliveryGroupingModeSinglePR},
	}
	if !singleOnly.AllowsMode(DeliveryGroupingModeSinglePR) || singleOnly.AllowsMode(DeliveryGroupingModeSeparatePRs) || singleOnly.AllowsMode(DeliveryGroupingModeAuto) {
		t.Fatalf("single_pr-only policy misclassified modes: %+v", singleOnly)
	}
	if singleOnly.AllowsAutoOutcome(true, false) {
		t.Fatal("single_pr-only policy must reject auto outcomes")
	}

	autoNoCombine := ProjectDeliveryGroupingPolicy{
		DefaultMode:  DeliveryGroupingModeAuto,
		AllowedModes: []DeliveryGroupingMode{DeliveryGroupingModeSeparatePRs, DeliveryGroupingModeAuto},
	}
	if !autoNoCombine.AllowsAutoOutcome(false, true) {
		t.Fatal("auto+separate_prs must allow separate PR outcome")
	}
	if autoNoCombine.AllowsAutoOutcome(true, false) || autoNoCombine.AllowsAutoOutcome(true, true) {
		t.Fatal("auto+separate_prs must reject any combined unit outcome")
	}

	autoOnly := ProjectDeliveryGroupingPolicy{
		DefaultMode:  DeliveryGroupingModeAuto,
		AllowedModes: []DeliveryGroupingMode{DeliveryGroupingModeAuto},
	}
	if !autoOnly.AllowsAutoOutcome(true, false) || !autoOnly.AllowsAutoOutcome(false, true) || !autoOnly.AllowsAutoOutcome(true, true) {
		t.Fatal("auto-only policy should allow agent to select combined, separate, or partitioned outcomes")
	}
}

func TestIntersectDeliveryPoliciesNarrowingAndRevocation(t *testing.T) {
	proj := ProjectDeliveryPolicy{
		ProjectID: "11111111-1111-4111-8111-111111111111",
		Permissions: DeliveryPermissions{
			PublishBranch:     true,
			CreatePullRequest: true,
			MergeTargetBranch: false,
			Release:           false,
		},
		Version: 2,
	}
	reqA := RequestDeliveryPolicy{
		RequestID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		Effective: DeliveryPermissions{PublishBranch: true, CreatePullRequest: true},
	}
	reqB := RequestDeliveryPolicy{
		RequestID:        "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		Effective:        DeliveryPermissions{PublishBranch: true, CreatePullRequest: false},
		ClampedByProject: []DeliveryAction{DeliveryActionRelease},
	}

	eff := IntersectDeliveryPolicies(proj, []RequestDeliveryPolicy{reqA, reqB})
	if !eff.Effective.PublishBranch || eff.Effective.CreatePullRequest || eff.Effective.MergeTargetBranch || eff.Effective.Release {
		t.Fatalf("unexpected intersected permissions: %+v", eff.Effective)
	}
	if !slices.Equal(eff.DeniedByProject, []DeliveryAction{DeliveryActionMergeTargetBranch, DeliveryActionRelease}) {
		t.Fatalf("unexpected project denials: %+v", eff.DeniedByProject)
	}
	if len(eff.DeniedByRequests) != 1 || eff.DeniedByRequests[0].Action != DeliveryActionCreatePullRequest || eff.DeniedByRequests[0].RequestID != reqB.RequestID {
		t.Fatalf("expected request B to be reported as denying create_pull_request, got %+v", eff.DeniedByRequests)
	}
	if !slices.Equal(eff.ClampedByProject, []DeliveryAction{DeliveryActionRelease}) {
		t.Fatalf("expected clamped release, got %+v", eff.ClampedByProject)
	}
}

func TestPlanDeliveryUnitsDependenciesAndCycleRejection(t *testing.T) {
	reqA := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	reqB := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	reqC := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	reqD := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"

	// B depends on A; C is independent. In separate_prs, A precedes B and unit B depends on unit A.
	members := []DeliveryGroupMemberSpec{
		{RequestID: reqB, DependsOn: []string{reqA}},
		{RequestID: reqA},
		{RequestID: reqC},
	}
	separate, err := PlanDeliveryUnits(members, DeliveryGroupingStrategySeparatePRs, nil)
	if err != nil {
		t.Fatalf("plan separate_prs: %v", err)
	}
	if len(separate) != 3 {
		t.Fatalf("expected 3 separate units, got %+v", separate)
	}
	orderByReq := map[string]PlannedDeliveryUnit{}
	for _, u := range separate {
		orderByReq[u.RequestIDs[0]] = u
	}
	if orderByReq[reqA].MergeOrder >= orderByReq[reqB].MergeOrder {
		t.Fatalf("expected A merge_order < B merge_order, got A=%d B=%d", orderByReq[reqA].MergeOrder, orderByReq[reqB].MergeOrder)
	}
	if !slices.Equal(orderByReq[reqB].DependsOnUnits, []string{orderByReq[reqA].UnitKey}) {
		t.Fatalf("expected unit B to depend on unit A, got %+v", orderByReq[reqB].DependsOnUnits)
	}
	if len(orderByReq[reqC].DependsOnUnits) != 0 {
		t.Fatalf("independent unit C must have no dependencies, got %+v", orderByReq[reqC].DependsOnUnits)
	}

	// Single PR orders A before B inside the single unit.
	single, err := PlanDeliveryUnits(members, DeliveryGroupingStrategySinglePR, nil)
	if err != nil || len(single) != 1 {
		t.Fatalf("plan single_pr: %+v err=%v", single, err)
	}
	if slices.Index(single[0].RequestIDs, reqA) >= slices.Index(single[0].RequestIDs, reqB) {
		t.Fatalf("expected A before B inside combined unit, got %+v", single[0].RequestIDs)
	}

	// Direct member cycle is rejected.
	if _, err := PlanDeliveryUnits([]DeliveryGroupMemberSpec{
		{RequestID: reqA, DependsOn: []string{reqB}},
		{RequestID: reqB, DependsOn: []string{reqA}},
	}, DeliveryGroupingStrategySinglePR, nil); err == nil {
		t.Fatal("expected cyclic member dependency error")
	}

	// Cross-unit cycle introduced by an invalid partitioned grouping is rejected:
	// B depends on A and D depends on C; grouping {A, D} and {B, C} creates a cycle between units.
	cyclicMembers := []DeliveryGroupMemberSpec{
		{RequestID: reqA},
		{RequestID: reqB, DependsOn: []string{reqA}},
		{RequestID: reqC},
		{RequestID: reqD, DependsOn: []string{reqC}},
	}
	if _, err := PlanDeliveryUnits(cyclicMembers, DeliveryGroupingStrategyPartitioned, []DeliveryUnitPartitionSpec{
		{UnitKey: "u1", RequestIDs: []string{reqA, reqD}},
		{UnitKey: "u2", RequestIDs: []string{reqB, reqC}},
	}); err == nil {
		t.Fatal("expected cyclic cross-unit partition error")
	}
}

func TestEvaluateDeliveryUnitVerificationRejectsStaleOrOldBaseEvidence(t *testing.T) {
	base1 := strings.Repeat("1", 40)
	base2 := strings.Repeat("2", 40)
	rev1 := strings.Repeat("a", 40)
	rev2 := strings.Repeat("b", 40)

	// Unchanged direct single request with valid individual verification passes.
	direct := EvaluateDeliveryUnitVerification(DeliveryUnitVerificationInput{
		AssemblyState:        DeliveryUnitAssemblyAssembled,
		AssemblyKind:         DeliveryUnitAssemblyKindDirectRequest,
		BaseRevision:         base1,
		AssembledRevision:    rev1,
		MemberCount:          1,
		DirectSingleVerified: true,
		ReviewRequired:       true,
	})
	if !direct.Satisfied || direct.State != DeliveryUnitVerificationVerified {
		t.Fatalf("expected direct single verified, got %+v", direct)
	}

	// Failed explicit re-verification for the same (base1, rev1) MUST override DirectSingleVerified.
	directFailedRecheck := EvaluateDeliveryUnitVerification(DeliveryUnitVerificationInput{
		AssemblyState:        DeliveryUnitAssemblyAssembled,
		AssemblyKind:         DeliveryUnitAssemblyKindDirectRequest,
		BaseRevision:         base1,
		AssembledRevision:    rev1,
		MemberCount:          1,
		DirectSingleVerified: true,
		ReviewRequired:       true,
		Evidences: []DeliveryUnitVerification{
			{BaseRevision: base1, HeadRevision: rev1, ChecksPassed: false, ChecksSummary: "regression test failed"},
		},
	})
	if directFailedRecheck.Satisfied || directFailedRecheck.State != DeliveryUnitVerificationAwaiting {
		t.Fatalf("failed re-verification on direct unit must block verification, got %+v", directFailedRecheck)
	}

	// Newer passing evidence supersedes the earlier failed re-verification.
	directRecheckRecovered := EvaluateDeliveryUnitVerification(DeliveryUnitVerificationInput{
		AssemblyState:        DeliveryUnitAssemblyAssembled,
		AssemblyKind:         DeliveryUnitAssemblyKindDirectRequest,
		BaseRevision:         base1,
		AssembledRevision:    rev1,
		MemberCount:          1,
		DirectSingleVerified: true,
		ReviewRequired:       true,
		Evidences: []DeliveryUnitVerification{
			{BaseRevision: base1, HeadRevision: rev1, ChecksPassed: false, ChecksSummary: "regression test failed"},
			{BaseRevision: base1, HeadRevision: rev1, ChecksPassed: true, ChecksSummary: "fixed", ReviewPassed: true, ReviewRef: "revmux:recheck-1"},
		},
	})
	if !directRecheckRecovered.Satisfied || directRecheckRecovered.State != DeliveryUnitVerificationVerified || directRecheckRecovered.Source != "unit_verification_evidence" {
		t.Fatalf("fresh passing re-verification should recover direct unit, got %+v", directRecheckRecovered)
	}

	// Combined unit NEVER inherits DirectSingleVerified.
	combined := EvaluateDeliveryUnitVerification(DeliveryUnitVerificationInput{
		AssemblyState:        DeliveryUnitAssemblyAssembled,
		AssemblyKind:         DeliveryUnitAssemblyKindCombined,
		BaseRevision:         base1,
		AssembledRevision:    rev1,
		MemberCount:          2,
		DirectSingleVerified: true,
		ReviewRequired:       true,
	})
	if combined.Satisfied || combined.State != DeliveryUnitVerificationAwaiting {
		t.Fatalf("combined unit without fresh evidence must await verification, got %+v", combined)
	}

	// Checks passed without required revmux review stays awaiting_verification.
	checksOnly := EvaluateDeliveryUnitVerification(DeliveryUnitVerificationInput{
		AssemblyState:     DeliveryUnitAssemblyAssembled,
		AssemblyKind:      DeliveryUnitAssemblyKindCombined,
		BaseRevision:      base1,
		AssembledRevision: rev1,
		MemberCount:       2,
		ReviewRequired:    true,
		Evidences: []DeliveryUnitVerification{
			{BaseRevision: base1, HeadRevision: rev1, ChecksPassed: true, ReviewPassed: false},
		},
	})
	if checksOnly.Satisfied || checksOnly.State != DeliveryUnitVerificationAwaiting {
		t.Fatalf("missing mandatory review must remain awaiting_verification, got %+v", checksOnly)
	}

	// Evidence for old base (base1, rev1) is stale when unit moved to (base2, rev2) or even (base2, rev1).
	staleBase := EvaluateDeliveryUnitVerification(DeliveryUnitVerificationInput{
		AssemblyState:     DeliveryUnitAssemblyAssembled,
		AssemblyKind:      DeliveryUnitAssemblyKindRebased,
		BaseRevision:      base2,
		AssembledRevision: rev2,
		MemberCount:       1,
		ReviewRequired:    true,
		Evidences: []DeliveryUnitVerification{
			{BaseRevision: base1, HeadRevision: rev1, ChecksPassed: true, ReviewPassed: true, ReviewRef: "revmux:run-1"},
		},
	})
	if staleBase.Satisfied || staleBase.State != DeliveryUnitVerificationStale {
		t.Fatalf("evidence on old base must be marked stale, got %+v", staleBase)
	}

	// Exact (base2, rev2) evidence with checks + revmux review satisfies verification.
	fresh := EvaluateDeliveryUnitVerification(DeliveryUnitVerificationInput{
		AssemblyState:     DeliveryUnitAssemblyAssembled,
		AssemblyKind:      DeliveryUnitAssemblyKindRebased,
		BaseRevision:      base2,
		AssembledRevision: rev2,
		MemberCount:       1,
		ReviewRequired:    true,
		Evidences: []DeliveryUnitVerification{
			{BaseRevision: base1, HeadRevision: rev1, ChecksPassed: true, ReviewPassed: true, ReviewRef: "revmux:run-1"},
			{BaseRevision: base2, HeadRevision: rev2, ChecksPassed: true, ReviewPassed: true, ReviewRef: "revmux:run-2"},
		},
	})
	if !fresh.Satisfied || fresh.State != DeliveryUnitVerificationVerified || fresh.MatchedEvidence == nil || fresh.MatchedEvidence.ReviewRef != "revmux:run-2" {
		t.Fatalf("expected fresh exact evidence to verify unit, got %+v", fresh)
	}
}

func TestAuthorizeDeliveryGroupActorAndBranchValidation(t *testing.T) {
	if err := AuthorizeDeliveryGroupActor(RequestOwner); err != nil {
		t.Fatalf("owner must be authorized: %v", err)
	}
	for _, actor := range []string{"", Coordinator, "11111111-1111-4111-8111-111111111111"} {
		if err := AuthorizeDeliveryGroupActor(actor); err == nil {
			t.Fatalf("actor %q must be rejected", actor)
		}
	}
	for _, ok := range []string{"main", "release/v1.0", "artel/delivery/group-1/pr-1"} {
		if !ValidDeliveryBranchName(ok) {
			t.Fatalf("expected valid branch name %q", ok)
		}
	}
	for _, bad := range []string{"", "-flag", "a..b", "a//b", "refs/.hidden", "branch.lock", "bad name", "bad\nname"} {
		if ValidDeliveryBranchName(bad) {
			t.Fatalf("expected invalid branch name %q", bad)
		}
	}
}

func TestComputeDeliveryGroupStatusWhenModeRevokedPreservesDeliveryOutcomes(t *testing.T) {
	decided := DeliveryGroup{DecisionState: DeliveryGroupDecisionDecided}
	awaiting := DeliveryGroup{DecisionState: DeliveryGroupDecisionAwaiting}

	cases := []struct {
		name             string
		group            DeliveryGroup
		units            []DeliveryUnitDetail
		wantAllowed      string
		wantRevoked      string
		wantReasonOnDeny bool
	}{
		{
			name:             "ready becomes blocked when mode revoked",
			group:            decided,
			units:            []DeliveryUnitDetail{{ReadinessState: DeliveryUnitReadinessReady}},
			wantAllowed:      DeliveryGroupStatusReady,
			wantRevoked:      DeliveryGroupStatusBlocked,
			wantReasonOnDeny: true,
		},
		{
			name:  "partial_ready (ready + blocked) becomes blocked when mode revoked",
			group: decided,
			units: []DeliveryUnitDetail{
				{ReadinessState: DeliveryUnitReadinessReady},
				{ReadinessState: DeliveryUnitReadinessBlockedMember, BlockingReasons: []string{"member B blocked"}},
			},
			wantAllowed:      DeliveryGroupStatusPartialReady,
			wantRevoked:      DeliveryGroupStatusBlocked,
			wantReasonOnDeny: true,
		},
		{
			name:  "partial_ready (delivered + waiting) becomes blocked when mode revoked",
			group: decided,
			units: []DeliveryUnitDetail{
				{ReadinessState: DeliveryUnitReadinessReady, Deliveries: []DeliveryUnitDelivery{{State: RevisionDeliveryStateSucceeded}}},
				{ReadinessState: DeliveryUnitReadinessWaitingMembers, BlockingReasons: []string{"member B pending"}},
			},
			wantAllowed:      DeliveryGroupStatusPartialReady,
			wantRevoked:      DeliveryGroupStatusBlocked,
			wantReasonOnDeny: true,
		},
		{
			name:             "awaiting_decision becomes blocked when auto revoked",
			group:            awaiting,
			wantAllowed:      DeliveryGroupStatusAwaitingDecision,
			wantRevoked:      DeliveryGroupStatusBlocked,
			wantReasonOnDeny: true,
		},
		{
			name:  "unknown outcome stays visible when mode revoked",
			group: decided,
			units: []DeliveryUnitDetail{
				{ReadinessState: DeliveryUnitReadinessReady, Deliveries: []DeliveryUnitDelivery{{State: RevisionDeliveryStateUnknown}}},
				{ReadinessState: DeliveryUnitReadinessReady},
			},
			wantAllowed:      DeliveryGroupStatusUnknown,
			wantRevoked:      DeliveryGroupStatusUnknown,
			wantReasonOnDeny: true,
		},
		{
			name:  "in_progress delivery stays delivering when mode revoked",
			group: decided,
			units: []DeliveryUnitDetail{
				{ReadinessState: DeliveryUnitReadinessReady, Deliveries: []DeliveryUnitDelivery{{State: RevisionDeliveryStateInProgress}}},
				{ReadinessState: DeliveryUnitReadinessReady},
			},
			wantAllowed:      DeliveryGroupStatusDelivering,
			wantRevoked:      DeliveryGroupStatusDelivering,
			wantReasonOnDeny: true,
		},
		{
			name:  "fully confirmed group stays completed when mode revoked",
			group: decided,
			units: []DeliveryUnitDetail{
				{ReadinessState: DeliveryUnitReadinessReady, Deliveries: []DeliveryUnitDelivery{{State: RevisionDeliveryStateSucceeded}}},
			},
			wantAllowed:      DeliveryGroupStatusCompleted,
			wantRevoked:      DeliveryGroupStatusCompleted,
			wantReasonOnDeny: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotAllowed, _ := ComputeDeliveryGroupStatus(tc.group, true, tc.units)
			if gotAllowed != tc.wantAllowed {
				t.Fatalf("modeAllowed=true: got %s want %s", gotAllowed, tc.wantAllowed)
			}
			gotRevoked, reasons := ComputeDeliveryGroupStatus(tc.group, false, tc.units)
			if gotRevoked != tc.wantRevoked {
				t.Fatalf("modeAllowed=false: got %s want %s (reasons=%v)", gotRevoked, tc.wantRevoked, reasons)
			}
			if tc.wantReasonOnDeny && !slices.Contains(reasons, "group mode is currently disallowed by project grouping policy") {
				t.Fatalf("expected policy disallow reason in %v", reasons)
			}
		})
	}
}
