package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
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
	assertUnresolvedNamedOpAndRetryV071(t, s, proj.ID, req.ID, card.ID, ver, rev1, opNamed.ID, policy)
}

func assertUnresolvedNamedOpAndRetryV071(t *testing.T, s *Store, projID, reqID, cardID string, ver int64, rev, opNamedID string, policy TechOpPolicy) {
	t.Helper()
	ctx := t.Context()
	states, err := s.ListDirectRequests(ctx, projID)
	if err != nil || len(states) != 1 || states[0].UnresolvedTechOp == nil || states[0].UnresolvedTechOp.ID != opNamedID {
		t.Fatalf("expected UnresolvedTechOp to still point to unresolved named op %s, got %+v err=%v", opNamedID, states, err)
	}
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: projID})
	if err != nil || len(kb.Tasks) != 1 || kb.Tasks[0].ActiveTechOp == nil || kb.Tasks[0].ActiveTechOp.ID != opNamedID {
		t.Fatalf("Kanban MUST surface unresolved named check %s, got %+v err=%v", opNamedID, kb.Tasks, err)
	}
	if accepted, err := s.DirectAcceptCard(ctx, reqID, cardID, ver, rev, nil); err != nil || accepted {
		t.Fatalf("DirectAcceptCard MUST refuse while named integration op is unresolved, accepted=%v err=%v", accepted, err)
	}
	retryRes, err := s.RetryRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), opNamedID, policy)
	if err != nil {
		t.Fatalf("RetryRequestTechOp named profile: %v", err)
	}
	var retried domain.RequestTechOp
	_ = json.Unmarshal(retryRes.Body, &retried)
	if retried.ProfileName != "integration" {
		t.Fatalf("expected retry to preserve profile_name=integration, got %q", retried.ProfileName)
	}
}

func TestTechOpLogicalScopeClearsOlderAttemptAcrossProfileNames(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("e", 40)
	proj := mustCreateProject(t, s, "techop-scope-clear")
	res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "direct scope clear", ExecutionMode: domain.ExecutionModeDirect,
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
	card.Version += 2
	card.Revision = rev1

	// 1. Pre-spawn unnamed default candidate_check fails -> newer default check with recorded profile + pinned digest passes -> cleared.
	opUnnamed := mustCreateNamedTechOpV071(t, s, req.ID, card.ID, card.Version, rev1, "", TechOpPolicy{})
	cUnnamed := mustClaimTechOpV44(t, s, proj.ID, opUnnamed.ID, 1)
	if _, err := s.FinishTechOp(ctx, opUnnamed.ID, cUnnamed.Op.Claim, TechOpFinish{Status: domain.TechOpStatusUnavailable, Summary: "pre-spawn"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle', directed=0 WHERE request_id=?`, req.ID); err != nil {
		t.Fatal(err)
	}
	pinnedDigest := strings.Repeat("d", 64)
	opDefPass := mustCreateNamedTechOpV071(t, s, req.ID, card.ID, card.Version, rev1, "default", TechOpPolicy{
		AllowedCheckProfiles: map[string]bool{"default": true},
		CheckProfileDigests:  map[string]string{"default": pinnedDigest},
	})
	if opDefPass.ProfileVersion != pinnedDigest {
		t.Fatalf("expected admission to pin profile_version=%s, got %q", pinnedDigest, opDefPass.ProfileVersion)
	}
	cDefPass := mustClaimTechOpV44(t, s, proj.ID, opDefPass.ID, 1)
	if _, err := s.FinishTechOp(ctx, opDefPass.ID, cDefPass.Op.Claim, TechOpFinish{Status: domain.TechOpStatusPassed, Summary: "ok"}); err != nil {
		t.Fatal(err)
	}

	// 2. candidate_review attempt 1 records "hybrid" and fails -> attempt 2 records "hybrid-final" and passes -> cleared.
	opRev1 := mustCreateTechOpV44(t, s, req.ID, card.ID, card.Version, rev1, domain.TechOpKindCandidateReview, TechOpPolicy{})
	cRev1 := mustClaimTechOpV44(t, s, proj.ID, opRev1.ID, 3)
	if err := s.RecordTechOpProfile(ctx, opRev1.ID, cRev1.Op.Claim, "hybrid", strings.Repeat("1", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTechOp(ctx, opRev1.ID, cRev1.Op.Claim, TechOpFinish{Status: domain.TechOpStatusUnavailable, Summary: "degraded"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle', directed=0 WHERE request_id=?`, req.ID); err != nil {
		t.Fatal(err)
	}
	opRev2 := mustCreateTechOpV44(t, s, req.ID, card.ID, card.Version, rev1, domain.TechOpKindCandidateReview, TechOpPolicy{})
	cRev2 := mustClaimTechOpV44(t, s, proj.ID, opRev2.ID, 3)
	if err := s.RecordTechOpProfile(ctx, opRev2.ID, cRev2.Op.Claim, "hybrid-final", strings.Repeat("2", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTechOp(ctx, opRev2.ID, cRev2.Op.Claim, TechOpFinish{Status: domain.TechOpStatusPassed, Summary: "passed"}); err != nil {
		t.Fatal(err)
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	unres, err := loadUnresolvedTechOpForCardTx(ctx, tx, req.ID, card.ID, card.Version, rev1)
	_ = tx.Rollback()
	if err != nil || unres != nil {
		t.Fatalf("expected all scopes resolved after newer passing runs, got %+v err=%v", unres, err)
	}
	// On an active idle direct-mode request, DirectRestoreTechOpBlock exercises real restoration logic and MUST return false.
	if restored, err := s.DirectRestoreTechOpBlock(ctx, req.ID, opRev1.ID, card.Version, rev1); err != nil || restored {
		t.Fatalf("superseded candidate_review must not restore block: restored=%v err=%v", restored, err)
	}
	if restored, err := s.DirectRestoreTechOpBlock(ctx, req.ID, opUnnamed.ID, card.Version, rev1); err != nil || restored {
		t.Fatalf("superseded unnamed candidate_check must not restore block: restored=%v err=%v", restored, err)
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
	// Reject explicit review_scope=chain on non-follow-up root request.
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: pReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: parentRev, Verification: "non-followup chain must fail", CardVersions: []string{pCard.ID + "@4"}, ReviewScope: "chain",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err == nil {
		t.Fatal("review_scope=chain MUST be rejected on non-follow-up request")
	}
	rvParentRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: pReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: parentRev, Verification: "parent ok", CardVersions: []string{pCard.ID + "@4"},
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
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

	// Round 1: chain-scope review on followRev FAILS -> narrower request-scope on unchanged followRev MUST be rejected.
	rvFailRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: followRev, Verification: "chain review X..B", CardVersions: []string{fuCard.ID + "@4"}, ReviewScope: "chain",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil {
		t.Fatalf("request-review --review-scope chain: %v", err)
	}
	var rvFail domain.RequestReview
	_ = json.Unmarshal(rvFailRes.Body, &rvFail)
	if rvFail.BaseRevision != rootBase || rvFail.HeadRevision != followRev {
		t.Fatalf("expected chain review range %s..%s, got %s..%s", rootBase, followRev, rvFail.BaseRevision, rvFail.HeadRevision)
	}
	mustFinishReviewV071(t, s, proj.ID, rvFail.ID, ReviewFinish{
		State: domain.RequestReviewFailed, GatePassed: false, GatingCount: 1,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: followRev, Verification: "narrower bypass attempt", CardVersions: []string{fuCard.ID + "@4"}, ReviewScope: "request",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err == nil {
		t.Fatal("narrower request-scope review on unchanged head after failed chain review MUST fail")
	}

	// Rework to followRev2: explicit downgrade to request MUST fail, while omitted scope keeps chain base (rootBase).
	followRev2 := strings.Repeat("5", 40)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: fuReq.ID, CardID: fuCard.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: 4, ReviewAction: domain.CardReviewActionRework, Reason: "fix chain issue",
	}); err != nil {
		t.Fatalf("move rework: %v", err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: fuCard.ID, RequestID: fuReq.ID, CardID: fuCard.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: 5, ReviewAction: domain.CardReviewActionResubmit, Revision: followRev2,
	}); err != nil {
		t.Fatalf("move resubmit: %v", err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: fuReq.ID, CardID: fuCard.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "accepted v2",
	}); err != nil {
		t.Fatalf("move accept v2: %v", err)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: followRev2, Verification: "downgrade attempt", CardVersions: []string{fuCard.ID + "@7"}, ReviewScope: "request",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err == nil {
		t.Fatal("explicit downgrade from chain to request on rework round MUST fail")
	}
	rvDegRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: followRev2, Verification: "omitted scope preserves chain", CardVersions: []string{fuCard.ID + "@7"},
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil {
		t.Fatalf("rework round with omitted scope failed: %v", err)
	}
	var rvDeg domain.RequestReview
	_ = json.Unmarshal(rvDegRes.Body, &rvDeg)
	if rvDeg.BaseRevision != rootBase {
		t.Fatalf("omitted scope after chain review MUST keep rootBase %s, got %s", rootBase, rvDeg.BaseRevision)
	}
	mustFinishReviewV071(t, s, proj.ID, rvDeg.ID, ReviewFinish{
		State: domain.RequestReviewDegraded, GatePassed: false, GatingCount: 0,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"s2"}},
	})
	// Degraded review MUST require explicit retry_of even if caller tries changing scope or omitting retry_of.
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: followRev2, Verification: "missing retry_of", CardVersions: []string{fuCard.ID + "@7"}, ReviewScope: "chain",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err == nil {
		t.Fatal("degraded chain review MUST require explicit retry_of")
	}
	rvPassRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: fuReq.ID}, uuid.NewV4().String(), RequestInput{
		Revision: followRev2, Verification: "retry chain X..B2", CardVersions: []string{fuCard.ID + "@7"}, RetryOf: rvDeg.ID,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil {
		t.Fatalf("explicit retry_of degraded chain review failed: %v", err)
	}
	var rvChain domain.RequestReview
	_ = json.Unmarshal(rvPassRes.Body, &rvChain)
	if rvChain.BaseRevision != rootBase {
		t.Fatalf("retried chain review base=%s, want %s", rvChain.BaseRevision, rootBase)
	}
	mustPassReviewV071(t, s, proj.ID, rvChain.ID)

	// Open request progress projection MUST report review_satisfied=true for passed chain review.
	assertChainProgressAndPostCloseValidatorsV071(t, s, fuReq.ID, parentRev, followRev2, []domain.VerifiedCard{{CardID: fuCard.ID, Version: 7, Revision: followRev2}})
}

func assertChainProgressAndPostCloseValidatorsV071(t *testing.T, s *Store, reqID, wsBaseRev, rev string, cards []domain.VerifiedCard) {
	t.Helper()
	ctx := t.Context()
	rawReq, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatalf("ReadRequest: %v", err)
	}
	showReq := rawReq.(domain.Request)
	if showReq.Progress == nil || !showReq.Progress.ReviewSatisfied || showReq.Progress.ResultReadiness != domain.ResultReadyToClose {
		t.Fatalf("expected progress review_satisfied=true and ready_to_close for passed chain review, got %+v", showReq.Progress)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: strings.Repeat("4", 40), Verification: "stale", Summary: "must fail", CardVersions: []string{cards[0].CardID + "@7"},
	}); err == nil {
		t.Fatal("close on different revision MUST fail even after chain review pass")
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: rev, Verification: "chain review X..B2 passed", Summary: "done", CardVersions: []string{cards[0].CardID + "@7"},
	}); err != nil {
		t.Fatalf("close after passed chain review failed: %v", err)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := validateClosedRequestReviewTx(ctx, tx, reqID, wsBaseRev, rev, cards); err != nil {
		t.Fatalf("delivery_policy validator MUST accept closed chain review: %v", err)
	}
	if _, err := loadPassingClosedRequestReviewTx(ctx, tx, reqID, wsBaseRev, rev, cards); err != nil {
		t.Fatalf("delivery_groups validator MUST accept closed chain review: %v", err)
	}
}

func mustFinishReviewV071(t *testing.T, s *Store, projID, reviewID string, fin ReviewFinish) {
	t.Helper()
	ctx := t.Context()
	w, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 5})
	if err != nil || w == nil || w.Review == nil || w.Review.Review.ID != reviewID {
		t.Fatalf("claim review %s: %+v err=%v", reviewID, w, err)
	}
	if _, err := s.FinishReview(ctx, w.Review, fin, 5); err != nil {
		t.Fatalf("FinishReview: %v", err)
	}
}

func mustPassReviewV071(t *testing.T, s *Store, projID, reviewID string) {
	t.Helper()
	mustFinishReviewV071(t, s, projID, reviewID, ReviewFinish{
		State: domain.RequestReviewPassed, GatePassed: true, GatingCount: 0,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	})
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

func TestMetricsOperationsHalfOpenBoundariesHistoricalCutoffAndSwitchUnblocks(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("8", 40)
	proj := mustCreateProject(t, s, "metrics-ops-bounds")
	req, card := setupSubmittedCardForTechOpTest(t, s, proj, rev1)

	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Minute)
	t2 := t0.Add(20 * time.Minute)
	t3 := t0.Add(30 * time.Minute)

	// 1. Tech op created at t0+1m, finished at t1+1m (AFTER t1 cutoff).
	s.acpClock = func() time.Time { return t0.Add(time.Minute) }
	op1 := mustCreateTechOpV44(t, s, req.ID, card.ID, card.Version, rev1, domain.TechOpKindCandidateCheck, TechOpPolicy{})
	cOp1 := mustClaimTechOpV44(t, s, proj.ID, op1.ID, 1)
	s.acpClock = func() time.Time { return t1.Add(time.Minute) }
	if _, err := s.FinishTechOp(ctx, op1.ID, cOp1.Op.Claim, TechOpFinish{Status: domain.TechOpStatusPassed, Summary: "ok"}); err != nil {
		t.Fatal(err)
	}

	// 2. Tech op created at exact boundary t1 (MUST belong only to [t1, t2), NEVER [t0, t1)).
	s.acpClock = func() time.Time { return t1 }
	op2 := mustCreateTechOpV44(t, s, req.ID, card.ID, card.Version, rev1, domain.TechOpKindCandidateCheck, TechOpPolicy{})
	cOp2 := mustClaimTechOpV44(t, s, proj.ID, op2.ID, 1)
	s.acpClock = func() time.Time { return t1.Add(2 * time.Minute) }
	if _, err := s.FinishTechOp(ctx, op2.ID, cOp2.Op.Claim, TechOpFinish{Status: domain.TechOpStatusPassed, Summary: "ok2"}); err != nil {
		t.Fatal(err)
	}

	// 3. Decision created at t0+2m and answered by human at t1+5m -> in [t0, t1) MUST count as unknown wait, 0 human answers.
	dID := uuid.NewV4().String()
	decRec, _ := json.Marshal(domain.RequestDecision{
		ID: dID, RequestID: req.ID, Author: domain.Coordinator, Question: "q", Options: []string{"A", "B"},
		Choice: "A", ResponderKind: domain.ExternalAssistanceHuman,
		CreatedAt:  t0.Add(2 * time.Minute).Format(time.RFC3339Nano),
		AnsweredAt: t1.Add(5 * time.Minute).Format(time.RFC3339Nano),
	})
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)`, dID, req.ID, string(decRec)); err != nil {
		t.Fatal(err)
	}

	// 4. SwitchRequestExecutor unblocking a blocked developer at t1+3m -> OwnerUnblocks += 1 (replay doesn't double-count).
	evID := uuid.NewV4().String()
	if err := insertACPBlockFixtureV071(t, s, req.ID, proj.ID, card.ID, evID, t1.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	s.acpClock = func() time.Time { return t1.Add(3 * time.Minute) }
	swKey := uuid.NewV4().String()
	resolveFn := func() (SwitchExecutorResolvedProfile, error) {
		return SwitchExecutorResolvedProfile{Name: "dev-recovered", Version: strings.Repeat("5", 64)}, nil
	}
	if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, swKey, domain.SwitchExecutorInput{
		Profile: "dev-recovered", CardID: card.ID, ExpectedBlockEventID: evID,
	}, resolveFn); err != nil {
		t.Fatalf("SwitchRequestExecutor unblock: %v", err)
	}
	if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, swKey, domain.SwitchExecutorInput{
		Profile: "dev-recovered", CardID: card.ID, ExpectedBlockEventID: evID,
	}, resolveFn); err != nil {
		t.Fatalf("SwitchRequestExecutor replay: %v", err)
	}

	assertHalfOpenOperationsWindowsV071(t, s, req.ID, t0, t1, t2, t3)
}

func assertHalfOpenOperationsWindowsV071(t *testing.T, s *Store, reqID string, t0, t1, t2, t3 time.Time) {
	t.Helper()
	ctx := t.Context()
	// Window 1: [t0, t1) as of t3 -> op1 active (not passed yet), op2 excluded, decision wait is unknown (8m), 0 human answers, 0 switch unblocks.
	rep1, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{From: &t0, To: &t1, AsOf: t3}})
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Operations.TechOps.Total != 1 || rep1.Operations.TechOps.Active != 1 || rep1.Operations.TechOps.Passed != 0 || rep1.Operations.TechOps.AvgDurationMS != nil {
		t.Fatalf("window [t0,t1) must not leak post-cutoff tech-op finish or boundary op2: %+v", rep1.Operations.TechOps)
	}
	if rep1.Operations.Interventions.HumanAnswers != 0 || rep1.Operations.Interventions.HumanWaitMS != 0 || rep1.Operations.Interventions.UnknownWaitMS != int64((8*time.Minute).Milliseconds()) {
		t.Fatalf("window [t0,t1) must not attribute post-cutoff human answer: %+v", rep1.Operations.Interventions)
	}
	if rep1.Operations.Interventions.OwnerUnblocks != 0 {
		t.Fatalf("window [t0,t1) expected 0 owner unblocks, got %+v", rep1.Operations.Interventions)
	}

	// Window 2: [t1, t2) as of t3 -> op2 counted once (passed), human answer counted once, switch-executor unblock counted once.
	rep2, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{From: &t1, To: &t2, AsOf: t3}})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Operations.TechOps.Total != 1 || rep2.Operations.TechOps.Passed != 1 || rep2.Operations.TechOps.AvgDurationMS == nil {
		t.Fatalf("window [t1,t2) expected boundary op2 passed: %+v", rep2.Operations.TechOps)
	}
	if rep2.Operations.Interventions.HumanAnswers != 1 || rep2.Operations.Interventions.HumanWaitMS != int64((5*time.Minute).Milliseconds()) || rep2.Operations.Interventions.OwnerUnblocks != 1 {
		t.Fatalf("window [t1,t2) expected human answer + 5m wait + 1 switch unblock: %+v", rep2.Operations.Interventions)
	}
}

func insertACPBlockFixtureV071(t *testing.T, s *Store, reqID, projID, participant, eventID string, at time.Time) error {
	t.Helper()
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,0,'blocked')
 ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, reqID, participant); err != nil {
		return err
	}
	if err := insertRequestEventTx(t.Context(), tx, domain.RequestEvent{
		EventID: eventID, Kind: domain.RequestEventWorkBlocked, RequestID: reqID, ProjectID: projID,
		OccurredAt: at.UTC().Format(time.RFC3339Nano), BlockSource: domain.RequestBlockSourceACP, Participant: participant,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func TestMetricsOperationsHistoricalRetryAndOwnerRetryUnblocks(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("a", 40)
	proj := mustCreateProject(t, s, "metrics-ops-hist-retry")
	req, card := setupSubmittedCardForTechOpTest(t, s, proj, rev1)

	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Minute)
	t2 := t0.Add(20 * time.Minute)
	t3 := t0.Add(30 * time.Minute)

	// 1. Candidate check created at 10:01, claimed at 10:02, timed out (unavailable) at 10:05 (blocking participant).
	s.acpClock = func() time.Time { return t0.Add(time.Minute) }
	op1 := mustCreateTechOpV44(t, s, req.ID, card.ID, card.Version, rev1, domain.TechOpKindCandidateCheck, TechOpPolicy{})
	s.acpClock = func() time.Time { return t0.Add(2 * time.Minute) }
	cOp1 := mustClaimTechOpV44(t, s, proj.ID, op1.ID, 1)
	s.acpClock = func() time.Time { return t0.Add(5 * time.Minute) }
	if _, err := s.FinishTechOp(ctx, op1.ID, cOp1.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusUnavailable, ErrorCode: "check_timed_out", Summary: "check timed out",
	}); err != nil {
		t.Fatal(err)
	}

	// Query historical window [10:00, 10:10) BEFORE the later retry at 10:15.
	beforeRetry, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: req.ID, Period: MetricsPeriod{From: &t0, To: &t1, AsOf: t3}})
	if err != nil {
		t.Fatal(err)
	}
	if beforeRetry.Operations.TechOps.Unavailable != 1 || beforeRetry.Operations.TechOps.Active != 0 ||
		beforeRetry.Operations.TechOps.Superseded != 0 || beforeRetry.Operations.TechOps.AvgDurationMS == nil ||
		*beforeRetry.Operations.TechOps.AvgDurationMS != int64((3*time.Minute).Milliseconds()) {
		t.Fatalf("unexpected pre-retry historical tech_ops: %+v", beforeRetry.Operations.TechOps)
	}

	// 2. At 10:15 owner explicitly retries the timed-out op (superseding op1 & clearing the block) AND switches executor.
	s.acpClock = func() time.Time { return t1.Add(5 * time.Minute) }
	if _, err := s.RetryRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), op1.ID, TechOpPolicy{}); err != nil {
		t.Fatalf("RetryRequestTechOp: %v", err)
	}
	if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Profile: "dev-later", Role: "developer",
	}, func() (SwitchExecutorResolvedProfile, error) {
		return SwitchExecutorResolvedProfile{Name: "dev-later", Version: strings.Repeat("c", 64)}, nil
	}); err != nil {
		t.Fatalf("SwitchRequestExecutor: %v", err)
	}

	// 3. Owner acceptance-check block resolution at 10:16 MUST increment OwnerUnblocks;
	// replacement resolution (acceptance_check_waiver_replaced) and coordinator resolution MUST NOT.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_acceptance_block_resolutions(id,request_id,block_event_id,participant,resolved_at,resolved_by,reason) VALUES(?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), req.ID, uuid.NewV4().String(), domain.Coordinator, t1.Add(6*time.Minute).Format(time.RFC3339Nano), domain.RequestOwner, "owner_waiver"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_acceptance_block_resolutions(id,request_id,block_event_id,participant,resolved_at,resolved_by,reason) VALUES(?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), req.ID, uuid.NewV4().String(), domain.Coordinator, t1.Add(6*time.Minute+30*time.Second).Format(time.RFC3339Nano), domain.RequestOwner, "acceptance_check_waiver_replaced"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_acceptance_block_resolutions(id,request_id,block_event_id,participant,resolved_at,resolved_by,reason) VALUES(?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), req.ID, uuid.NewV4().String(), domain.Coordinator, t1.Add(7*time.Minute).Format(time.RFC3339Nano), domain.Coordinator, "coordinator_retry"); err != nil {
		t.Fatal(err)
	}

	assertHistoricalRetryImmutabilityAndUnblockV071(t, s, req.ID, beforeRetry, t0, t1, t2, t3)
}

func assertHistoricalRetryImmutabilityAndUnblockV071(t *testing.T, s *Store, reqID string, beforeRetry RequestMetricsReport, t0, t1, t2, t3 time.Time) {
	t.Helper()
	ctx := t.Context()
	// Repeating the exact same historical query [10:00, 10:10) AFTER the 10:15 retry MUST stay identical!
	afterRetry, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{From: &t0, To: &t1, AsOf: t3}})
	if err != nil {
		t.Fatal(err)
	}
	if afterRetry.Operations.TechOps.Unavailable != 1 || afterRetry.Operations.TechOps.Active != 0 ||
		afterRetry.Operations.TechOps.Superseded != 0 || afterRetry.Operations.TechOps.AvgDurationMS == nil ||
		*afterRetry.Operations.TechOps.AvgDurationMS != *beforeRetry.Operations.TechOps.AvgDurationMS {
		t.Fatalf("historical window [10:00,10:10) mutated after 10:15 retry: before=%+v after=%+v", beforeRetry.Operations.TechOps, afterRetry.Operations.TechOps)
	}
	if afterRetry.Operations.ExecutorSwitches.ActiveOverrides != 0 {
		t.Fatalf("historical window [10:00,10:10) must not leak 10:15 override: %+v", afterRetry.Operations.ExecutorSwitches)
	}

	// Window [10:10, 10:20) MUST count both owner retry unblock (1) + owner acceptance resolution (1) = 2 (excluding coordinator resolution).
	win2, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{From: &t1, To: &t2, AsOf: t3}})
	if err != nil {
		t.Fatal(err)
	}
	if win2.Operations.Interventions.OwnerUnblocks != 2 {
		t.Fatalf("expected OwnerUnblocks=2 (tech-op retry + owner acceptance resolution), got %+v", win2.Operations.Interventions)
	}
	if win2.Operations.ExecutorSwitches.Applied != 1 || win2.Operations.ExecutorSwitches.ActiveOverrides != 1 {
		t.Fatalf("expected Applied=1 ActiveOverrides=1 in [10:10,10:20), got %+v", win2.Operations.ExecutorSwitches)
	}
}
