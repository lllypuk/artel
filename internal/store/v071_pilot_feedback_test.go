package store

import (
	"encoding/json"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestTechOpNamedProfileRetryAndUnresolvedNamedGuard(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("f", 40)
	proj := mustCreateProject(t, s, "techop-named-profile")
	res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "named check profile guard", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(res.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	card, _, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: rev1})
	ver := card.Version + 2

	policy := TechOpPolicy{AllowedCheckProfiles: map[string]bool{"unit": true, "integration": true}}
	// Reject profile on candidate_review and unknown profile on candidate_check.
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: card.ID, ExpectedVersion: ver, Revision: rev1, Kind: domain.TechOpKindCandidateReview, Profile: "integration",
	}, policy); err == nil {
		t.Fatal("profile must be rejected for candidate_review")
	}
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: card.ID, ExpectedVersion: ver, Revision: rev1, Kind: domain.TechOpKindCandidateCheck, Profile: "unknown_prof",
	}, policy); err == nil {
		t.Fatal("unknown delivery check profile must be rejected")
	}

	// Counterexample (#537): passed default ("unit") -> unavailable named ("integration") -> passed default ("unit")
	// MUST NOT hide the unresolved named "integration" check!
	opDef1 := mustCreateNamedTechOpV071(t, s, req.ID, card.ID, ver, rev1, "unit", policy)
	cDef1 := mustClaimTechOpV44(t, s, proj.ID, opDef1.ID, 1)
	if _, err := s.FinishTechOp(ctx, opDef1.ID, cDef1.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusPassed, ExpectedProfileName: "unit", ExpectedProfileVersion: strings.Repeat("a", 64), Summary: "unit ok",
	}); err != nil {
		t.Fatal(err)
	}
	opNamed := mustCreateNamedTechOpV071(t, s, req.ID, card.ID, ver, rev1, "integration", policy)
	cNamed := mustClaimTechOpV44(t, s, proj.ID, opNamed.ID, 1)
	if _, err := s.FinishTechOp(ctx, opNamed.ID, cNamed.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusUnavailable, ExpectedProfileName: "integration", ExpectedProfileVersion: strings.Repeat("b", 64), Summary: "db missing",
	}); err != nil {
		t.Fatal(err)
	}
	// Owner unblocks card without fixing integration, then runs another passed default check.
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle', directed=0 WHERE request_id=? AND participant=?`, req.ID, card.ID); err != nil {
		t.Fatal(err)
	}
	opDef2 := mustCreateNamedTechOpV071(t, s, req.ID, card.ID, ver, rev1, "unit", policy)
	cDef2 := mustClaimTechOpV44(t, s, proj.ID, opDef2.ID, 1)
	if _, err := s.FinishTechOp(ctx, opDef2.ID, cDef2.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusPassed, ExpectedProfileName: "unit", ExpectedProfileVersion: strings.Repeat("a", 64), Summary: "unit ok 2",
	}); err != nil {
		t.Fatal(err)
	}
	states, err := s.ListDirectRequests(ctx, proj.ID)
	if err != nil || len(states) != 1 || states[0].UnresolvedTechOp == nil || states[0].UnresolvedTechOp.ID != opNamed.ID {
		t.Fatalf("expected UnresolvedTechOp to still point to unresolved named op %s, got %+v err=%v", opNamed.ID, states, err)
	}
	if accepted, err := s.DirectAcceptCard(ctx, req.ID, card.ID, ver, rev1, nil); err != nil || accepted {
		t.Fatalf("DirectAcceptCard MUST refuse while named integration op is unresolved, accepted=%v err=%v", accepted, err)
	}
	// Retry preserves the named profile "integration".
	retryRes, err := s.RetryRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), opNamed.ID, policy)
	if err != nil {
		t.Fatalf("RetryRequestTechOp named profile: %v", err)
	}
	var retried domain.RequestTechOp
	_ = json.Unmarshal(retryRes.Body, &retried)
	if retried.ProfileName != "integration" {
		t.Fatalf("expected retry to preserve profile_name=integration, got %q", retried.ProfileName)
	}
}

func mustCreateNamedTechOpV071(t *testing.T, s *Store, reqID, cardID string, ver int64, rev, profile string, policy TechOpPolicy) domain.RequestTechOp {
	t.Helper()
	res, err := s.CreateRequestTechOp(t.Context(), RequestTarget{Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: cardID, ExpectedVersion: ver, Revision: rev, Kind: domain.TechOpKindCandidateCheck, Profile: profile,
	}, policy)
	if err != nil {
		t.Fatalf("CreateRequestTechOp(%s): %v", profile, err)
	}
	var op domain.RequestTechOp
	_ = json.Unmarshal(res.Body, &op)
	return op
}

func TestFollowUpChainScopeReviewCoversRootBaseAndSatisfiesClose(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rootBase := strings.Repeat("1", 40)
	parentRev := strings.Repeat("2", 40)
	followRev := strings.Repeat("3", 40)
	proj := mustCreateProjectWithReviewMode(t, s, "chain-review-proj", domain.ReviewModeRevmux)

	// Root request (parent): base=rootBase -> result=parentRev (done).
	pReqRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "parent A",
	})
	if err != nil {
		t.Fatal(err)
	}
	var pReq domain.Request
	_ = json.Unmarshal(pReqRes.Body, &pReq)
	mustInsertReadyWorkspace(t, s, pReq.ID, proj.RootPath, rootBase)
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: pReq.ID}, uuid.NewV4().String(), RequestInput{})
	pCardRes, _ := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: pReq.ID}, uuid.NewV4().String(), RequestInput{Title: "card A"})
	var pCard domain.RequestCard
	_ = json.Unmarshal(pCardRes.Body, &pCard)
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: pCard.ID, RequestID: pReq.ID, CardID: pCard.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: pCard.ID, RequestID: pReq.ID, CardID: pCard.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: 2, Revision: parentRev})
	// Accept parent card, pass review, close parent.
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: pReq.ID, CardID: pCard.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok",
	})
	rvParentRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: pReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: parentRev, Verification: "parent ok", CardVersions: []string{pCard.ID + "@4"},
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 3}})
	if err != nil {
		t.Fatal(err)
	}
	var rvParent domain.RequestReview
	_ = json.Unmarshal(rvParentRes.Body, &rvParent)
	mustPassReviewV071(t, s, proj.ID, rvParent.ID)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: pReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: parentRev, Verification: "parent ok", Summary: "parent done", CardVersions: []string{pCard.ID + "@4"},
	}); err != nil {
		t.Fatalf("close parent: %v", err)
	}

	// Follow-up request anchored at parentRev -> new commit followRev.
	fuRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "follow-up", Actor: domain.RequestOwner, RequestID: pReq.ID}, uuid.NewV4().String(), RequestInput{Goal: "follow-up B"}, &RequestCommitGuard{
		VerifiedFollowUpParent: &VerifiedFollowUpParent{
			ParentRequestID: pReq.ID, ProjectID: proj.ID, ResultRevision: parentRev, BaseRevision: rootBase, RepoCommonDir: proj.RootPath + "/.git", ProjectRoot: proj.RootPath,
		},
	})
	if err != nil {
		t.Fatalf("follow-up B: %v", err)
	}
	var fuWrap domain.FollowUpCreateResult
	_ = json.Unmarshal(fuRes.Body, &fuWrap)
	fuReq := fuWrap.Request
	mustInsertReadyWorkspace(t, s, fuReq.ID, proj.RootPath, parentRev)
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{})
	cardRes, _ := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{Title: "card B"})
	var fuCard domain.RequestCard
	_ = json.Unmarshal(cardRes.Body, &fuCard)
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: fuCard.ID, RequestID: fuReq.ID, CardID: fuCard.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: fuCard.ID, RequestID: fuReq.ID, CardID: fuCard.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: 2, Revision: followRev})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: fuReq.ID, CardID: fuCard.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accepted",
	})

	// Request chain-scope review on follow-up: BaseRevision MUST resolve to rootBase (X), not parentRev (A)!
	rvRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: followRev, Verification: "chain review X..B", CardVersions: []string{fuCard.ID + "@4"}, ReviewScope: "chain",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 3}})
	if err != nil {
		t.Fatalf("request-review --scope chain: %v", err)
	}
	var rvChain domain.RequestReview
	_ = json.Unmarshal(rvRes.Body, &rvChain)
	if rvChain.BaseRevision != rootBase || rvChain.HeadRevision != followRev {
		t.Fatalf("expected chain review range %s..%s, got %s..%s", rootBase, followRev, rvChain.BaseRevision, rvChain.HeadRevision)
	}
	mustPassReviewV071(t, s, proj.ID, rvChain.ID)

	// Passing chain review satisfies close for followRev, while a different revision still fails closed.
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: strings.Repeat("4", 40), Verification: "stale", Summary: "must fail", CardVersions: []string{fuCard.ID + "@4"},
	}); err == nil {
		t.Fatal("close on different revision MUST fail even after chain review pass")
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: followRev, Verification: "chain review X..B passed", Summary: "done", CardVersions: []string{fuCard.ID + "@4"},
	}); err != nil {
		t.Fatalf("close after passed chain review failed: %v", err)
	}
}

func mustPassReviewV071(t *testing.T, s *Store, projID, reviewID string) {
	t.Helper()
	ctx := t.Context()
	w, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 3})
	if err != nil || w == nil || w.Review == nil || w.Review.Review.ID != reviewID {
		t.Fatalf("claim review %s: %+v err=%v", reviewID, w, err)
	}
	if _, err := s.FinishReview(ctx, w.Review, ReviewFinish{
		State: domain.RequestReviewPassed, GatePassed: true, GatingCount: 0,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 3); err != nil {
		t.Fatalf("FinishReview: %v", err)
	}
}

func TestMetricsOperationsV43V44AndInterventionBreakdown(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("7", 40)
	proj := mustCreateProject(t, s, "metrics-ops-proj")
	req, card := setupSubmittedCardForTechOpTest(t, s, proj, rev1)

	// 1. Tech op (candidate_check passed).
	op := mustCreateTechOpV44(t, s, req.ID, card.ID, card.Version, rev1, domain.TechOpKindCandidateCheck, TechOpPolicy{})
	cOp := mustClaimTechOpV44(t, s, proj.ID, op.ID, 1)
	if _, err := s.FinishTechOp(ctx, op.ID, cOp.Op.Claim, TechOpFinish{Status: domain.TechOpStatusPassed, Summary: "ok"}); err != nil {
		t.Fatal(err)
	}

	// 2. Two owner decisions: one answered by human, one by initiator_agent.
	mustAskAndAnswerV071(t, s, req.ID, "product choice?", "product", []string{"A", "B"}, "A", string(domain.ExternalAssistanceHuman))
	mustAskAndAnswerV071(t, s, req.ID, "tech check?", "tech", []string{"run", "skip"}, "run", string(domain.ExternalAssistanceInitiatorAgent))

	// 3. Two executor switches on the same role (1 active override row via UPSERT, 2 applied receipts).
	for _, prof := range []string{"dev-a", "dev-b"} {
		key := uuid.NewV4().String()
		resolveFn := func() (SwitchExecutorResolvedProfile, error) {
			return SwitchExecutorResolvedProfile{Name: prof, Version: strings.Repeat("9", 64)}, nil
		}
		if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, key, domain.SwitchExecutorInput{
			Profile: prof, Role: "developer",
		}, resolveFn); err != nil {
			t.Fatalf("SwitchRequestExecutor(%s): %v", prof, err)
		}
		// Idempotent replay of the same key MUST NOT double-count applied switches.
		if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, key, domain.SwitchExecutorInput{
			Profile: prof, Role: "developer",
		}, resolveFn); err != nil {
			t.Fatalf("replay SwitchRequestExecutor(%s): %v", prof, err)
		}
	}

	pm, err := s.ProjectMetrics(ctx, ProjectMetricsQuery{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("ProjectMetrics: %v", err)
	}
	assertOperationsMetricsV071(t, pm.Operations)

	rm, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: req.ID})
	if err != nil {
		t.Fatalf("RequestMetrics: %v", err)
	}
	assertOperationsMetricsV071(t, rm.Operations)
}

func mustAskAndAnswerV071(t *testing.T, s *Store, reqID, q, scope string, opts []string, choice, responderKind string) {
	t.Helper()
	ctx := t.Context()
	dRes, err := s.MutateRequest(ctx, RequestTarget{Action: "ask", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Question: q, Scope: scope, Options: opts, Recommendation: choice,
	})
	if err != nil {
		t.Fatal(err)
	}
	var d domain.RequestDecision
	_ = json.Unmarshal(dRes.Body, &d)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "answer", Actor: domain.RequestOwner, RequestID: reqID, DecisionID: d.ID}, uuid.NewV4().String(), RequestInput{
		Choice: choice, ResponderKind: responderKind,
	}); err != nil {
		t.Fatal(err)
	}
}

func assertOperationsMetricsV071(t *testing.T, ops WorkflowOperationsMetrics) {
	t.Helper()
	if ops.TechOps.Total != 1 || ops.TechOps.CandidateChecks != 1 || ops.TechOps.Passed != 1 || ops.TechOps.AvgDurationMS == nil {
		t.Fatalf("unexpected tech_ops metrics: %+v", ops.TechOps)
	}
	if ops.ExecutorSwitches.Applied != 2 || ops.ExecutorSwitches.ActiveOverrides != 1 {
		t.Fatalf("expected applied=2 (not UPSERT count or replay) and active_overrides=1, got %+v", ops.ExecutorSwitches)
	}
	if ops.Interventions.HumanAnswers != 1 || ops.Interventions.InitiatorAgentAnswers != 1 || ops.Interventions.UnknownAnswers != 0 {
		t.Fatalf("expected human=1 initiator_agent=1 unknown=0, got %+v", ops.Interventions)
	}
}
