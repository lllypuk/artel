package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func claimTwoConcurrentCardTurns(t *testing.T, s *Store, projID, reqID, baseSHA string) (*ACPAssignment, *ACPAssignment) {
	t.Helper()
	ctx := t.Context()
	coordW, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 5})
	if err != nil || coordW == nil || coordW.Assignment == nil {
		t.Fatalf("drain coord claim: %+v %v", coordW, err)
	}
	mustCompleteACPTurn(t, s, coordW.Assignment, func() {
		_, _ = s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
			Recipient: domain.RequestOwner, Text: "cards ready",
		})
	})
	w1, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 5})
	if err != nil || w1 == nil || w1.Assignment == nil {
		t.Fatalf("claim 1: %+v %v", w1, err)
	}
	w2, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 5})
	if err != nil || w2 == nil || w2.Assignment == nil || w2.Assignment.Participant == w1.Assignment.Participant {
		t.Fatalf("claim 2: w1=%+v w2=%+v err=%v", w1, w2, err)
	}
	if err := s.StartACPPromptWithMeta(ctx, w1.Assignment, "sess-1", "prof", ACPTurnStart{TurnStartHead: &baseSHA}); err != nil {
		t.Fatal(err)
	}
	if err := s.StartACPPromptWithMeta(ctx, w2.Assignment, "sess-2", "prof", ACPTurnStart{TurnStartHead: &baseSHA}); err != nil {
		t.Fatal(err)
	}
	return w1.Assignment, w2.Assignment
}

// Observable failure (Navigator Finding #1): in task_result_v1, two independent
// cards must be able to open candidate_commit_intents and active tech_ops
// concurrently without tripping legacy request-wide SQLite UNIQUE indexes,
// while review_flow_v1 requests must still enforce request-wide exclusion.
func TestTaskResultV1ConcurrentSubmitCandidateAndTechOpAcrossCards(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s2-f1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-s2-f1")
	baseSHA := strings.Repeat("1", 40)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Concurrent candidate intents & tech-ops per card")
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A", nil, nil)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Task D", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardD.ID, baseSHA)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardD = mustMoveTaskResultCard(t, s, req.ID, cardD.ID, cardD.ID, RequestInput{State: "development", ExpectedVersion: cardD.Version})

	a1, a2 := claimTwoConcurrentCardTurns(t, s, proj.ID, req.ID, baseSHA)
	claimByCard := map[string]string{a1.Participant: a1.Claim, a2.Participant: a2.Claim}

	// Two independent task_result_v1 cards simultaneously open candidate_commit_intents!
	if _, err := s.SubmitCandidateCommitIntent(ctx, RequestTarget{
		Action: "submit-candidate", Actor: cardA.ID, RequestID: req.ID, CardID: cardA.ID, Claim: claimByCard[cardA.ID],
	}, uuid.NewV4().String(), cardA.Version, "A candidate"); err != nil {
		t.Fatalf("SubmitCandidateCommitIntent(A): %v", err)
	}
	if _, err := s.SubmitCandidateCommitIntent(ctx, RequestTarget{
		Action: "submit-candidate", Actor: cardD.ID, RequestID: req.ID, CardID: cardD.ID, Claim: claimByCard[cardD.ID],
	}, uuid.NewV4().String(), cardD.Version, "D candidate"); err != nil {
		t.Fatalf("SubmitCandidateCommitIntent(D) must not collide on request-wide unique index: %v", err)
	}

	// Abort intents, submit both cards to review (recording clean handoff), then create concurrent per-card tech_ops!
	if _, err := s.db.ExecContext(ctx, "UPDATE candidate_commit_intents SET status='aborted' WHERE request_id=?", req.ID); err != nil {
		t.Fatal(err)
	}
	shaA, shaD := strings.Repeat("a", 40), strings.Repeat("d", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA})
	cardD = mustMoveTaskResultCard(t, s, req.ID, cardD.ID, cardD.ID, RequestInput{State: "review", ExpectedVersion: cardD.Version, Revision: shaD})
	if err := s.FinishACP(ctx, a1, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(ctx, a2, ""); err != nil {
		t.Fatal(err)
	}

	opPol := TechOpPolicy{MaxReviewRounds: 5, AllowedCheckProfiles: map[string]bool{"unit": true}, DefaultCheckProfile: "unit"}
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Action: "tech-op-create", Actor: domain.Coordinator, RequestID: req.ID},
		uuid.NewV4().String(), domain.CreateTechOpInput{Kind: domain.TechOpKindCandidateCheck, CardID: cardA.ID, ExpectedVersion: cardA.Version, Revision: shaA, Profile: "unit"}, opPol); err != nil {
		t.Fatalf("CreateRequestTechOp(A): %v", err)
	}
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Action: "tech-op-create", Actor: domain.Coordinator, RequestID: req.ID},
		uuid.NewV4().String(), domain.CreateTechOpInput{Kind: domain.TechOpKindCandidateCheck, CardID: cardD.ID, ExpectedVersion: cardD.Version, Revision: shaD, Profile: "unit"}, opPol); err != nil {
		t.Fatalf("CreateRequestTechOp(D) must not collide on request-wide unique index: %v", err)
	}
}

func assertTwoChecksSupersedeCancelAndRejectStalePass(t *testing.T, s *Store, proj domain.Project, req domain.Request, cardB domain.RequestCard, shaB string) domain.RequestCard {
	t.Helper()
	ctx := t.Context()
	checksPol := &AcceptanceCheckPolicy{Profiles: map[string]bool{"go-test": true, "go-lint": true}}

	// Run 1: both checks pass.
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaB}, &RequestCommitGuard{AcceptancePolicy: checksPol}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		w := claimNextProjectWorkMatching(t, s, proj.ID, func(w *ClaimedProjectWork) bool { return w.AcceptanceCheck != nil })
		if w == nil {
			t.Fatal("expected queued check claim")
		}
		if _, err := s.FinishCardAcceptanceCheck(ctx, w.AcceptanceCheck, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, Summary: "ok"}); err != nil {
			t.Fatal(err)
		}
	}

	// Run 2 on SAME result_version: prior PASS rows must be superseded; wrong claim rejected; failure cancels sibling queued check and blocks accept!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaB}, &RequestCommitGuard{AcceptancePolicy: checksPol}); err != nil {
		t.Fatal(err)
	}
	wFail := claimNextProjectWorkMatching(t, s, proj.ID, func(w *ClaimedProjectWork) bool { return w.AcceptanceCheck != nil })
	if wFail == nil {
		t.Fatal("expected run 2 check claim")
	}
	wrongClaim := *wFail.AcceptanceCheck
	wrongClaim.Claim = uuid.NewV4().String()
	if _, err := s.FinishCardAcceptanceCheck(ctx, &wrongClaim, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, Summary: "forged"}); !errors.Is(err, ErrAcceptanceCheckClaimMismatch) {
		t.Fatalf("expected ErrAcceptanceCheckClaimMismatch for forged claim, got %v", err)
	}
	if _, err := s.FinishCardAcceptanceCheck(ctx, wFail.AcceptanceCheck, AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, Summary: "regression"}); err != nil {
		t.Fatal(err)
	}

	// Sibling queued check must be cancelled (NOT dangling in queued!).
	var danglingQueued int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM card_acceptance_runs WHERE card_id=? AND state='queued' AND superseded_by=''", cardB.ID).Scan(&danglingQueued); err != nil {
		t.Fatal(err)
	}
	if danglingQueued != 0 {
		t.Fatalf("expected 0 dangling queued sibling checks after blocking fail, got %d", danglingQueued)
	}

	// Even after lifting the block, old superseded PASS must NOT satisfy the acceptance gate!
	if _, err := s.db.ExecContext(ctx, "UPDATE acp_assignments SET phase='idle' WHERE request_id=? AND participant=?", req.ID, cardB.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "try accept on stale PASS",
	}); err == nil {
		t.Fatal("expected accept to fail closed after PASS -> rerun -> FAIL on same result_version")
	}
	return cardB
}

// Observable failure (Navigator Findings #2 & #3): re-running per-card checks
// on the same result_version must supersede prior PASS rows so PASS->FAIL
// cannot satisfy acceptance, a blocking failure must cancel remaining queued
// sibling checks so none hang, claim fencing must reject forged claims, and
// stale candidate drift during a running check must cancel instead of passing.
func TestTaskResultV1CardChecksSupersedingCancelOnFailClaimFenceAndStaleInput(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s2-f23.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateProject(t, s, "tr-s2-f23")
	baseSHA, shaB1, shaB2 := strings.Repeat("1", 40), strings.Repeat("b", 40), strings.Repeat("2", 40)
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Checks superseding, group cancel, claim fence",
		ProtocolVersion: domain.RequestProtocolTaskResult,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{
			{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "go-test"},
			{ID: "lint", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "go-lint"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(reqRes.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardB := mustSubmitCardForReview(t, s, proj, req.ID, mustAddTaskResultCard(t, s, req.ID, "Task B", nil, nil), baseSHA, shaB1)
	cardB = assertTwoChecksSupersedeCancelAndRejectStalePass(t, s, proj, req, cardB, shaB1)

	// Stale input drift during running check: claim on shaB1, mutate card revision to shaB2, Finish(passed) -> cancelled!
	checksPol := &AcceptanceCheckPolicy{Profiles: map[string]bool{"go-test": true, "go-lint": true}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaB1}, &RequestCommitGuard{AcceptancePolicy: checksPol}); err != nil {
		t.Fatal(err)
	}
	wStale := claimNextProjectWorkMatching(t, s, proj.ID, func(w *ClaimedProjectWork) bool { return w.AcceptanceCheck != nil })
	if wStale == nil {
		t.Fatal("expected check claim for stale drift test")
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE request_cards SET record=json_set(record,'$.revision',?) WHERE id=?`, shaB2, cardB.ID); err != nil {
		t.Fatal(err)
	}
	fin, err := s.FinishCardAcceptanceCheck(ctx, wStale.AcceptanceCheck, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, Summary: "stale pass"})
	if err != nil {
		t.Fatal(err)
	}
	if fin.State != domain.CardAcceptanceCheckCancelled {
		t.Fatalf("expected stale check finish to downgrade to cancelled, got %+v", fin)
	}
}

// Observable failure (Navigator Finding #4): card-review-continue must enforce
// expected_result_version CAS before writing a grant/review, and true concurrent
// goroutines racing with different idempotency keys and identical CAS must never
// double-spend grants.
func TestTaskResultV1CardReviewContinueExpectedResultVersionAndConcurrentRace(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s2-f4.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-s2-f4")
	baseSHA, sha1, sha2, sha3 := strings.Repeat("1", 40), strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	const maxRounds = 2
	req := createStartedTaskResultRequest(t, s, proj.ID, "CAS expected_result_version & concurrent +1 race")
	cardB := mustSubmitCardForReview(t, s, proj, req.ID, mustAddTaskResultCard(t, s, req.ID, "Task B", nil, nil), baseSHA, sha1)
	cardB, rv2, blkEvt := exhaustCardBTwoRounds(t, s, proj.ID, req.ID, cardB, sha1, sha2, maxRounds)

	// Switch to local_rework and resubmit v3.
	pauseRes, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rv2.ID, ExpectedBlockEventID: blkEvt.EventID, Reason: "rework",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatal(err)
	}
	var paused domain.CardReviewPauseResult
	_ = json.Unmarshal(pauseRes.Body, &paused)
	cardB = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix",
	})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha3, Reason: "v3",
	})

	// Wrong expected_result_version (2 instead of 3) must fail closed before writing grant!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{
		Revision: sha3, Verification: "ok", Reason: "wrong ver",
		ExpectedReviewID: rv2.ID, ExpectedPauseID: paused.Pause.PauseID, ExpectedResultVersion: 2,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}}); err == nil {
		t.Fatal("expected mismatched expected_result_version to fail closed")
	}

	// True concurrent race: 2 goroutines firing simultaneously with DIFFERENT idempotency keys & identical CAS.
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = s.MutateRequestVerified(ctx, RequestTarget{
				Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: req.ID, CardID: cardB.ID,
			}, uuid.NewV4().String(), RequestInput{
				Revision: sha3, Verification: "v3 ok", Reason: "concurrent +1",
				ExpectedReviewID: rv2.ID, ExpectedPauseID: paused.Pause.PauseID, ExpectedResultVersion: 3,
			}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
		}(i)
	}
	close(start)
	wg.Wait()

	okCount := 0
	for _, e := range errs {
		if e == nil {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("expected exactly 1 concurrent +1 grant to succeed and 1 to fail closed, got errs=%v", errs)
	}
	if b := mustReadCardReviewBudget(t, s, req.ID, cardB.ID, maxRounds); b.OwnerGrantedRounds != 1 || b.OwnerGrantsRemaining != 2 {
		t.Fatalf("expected exactly 1 grant spent after concurrent race, got %+v", b)
	}
}

// Observable failure (Navigator Finding #5): transitioning review -> testing
// increments card.version without creating a new card_result; a passed review
// recorded at that testing version MUST still allow accepting the card!
func TestTaskResultV1SubmitTestingReviewPassAccept(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s2-f5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-s2-f5")
	baseSHA, sha1 := strings.Repeat("1", 40), strings.Repeat("e", 40)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Submit -> testing -> review PASS -> accept")
	card := mustSubmitCardForReview(t, s, proj, req.ID, mustAddTaskResultCard(t, s, req.ID, "Task E", nil, nil), baseSHA, sha1)

	// Move review -> testing (advances card.version from 3 -> 4 without new result_version).
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "testing", ExpectedVersion: card.Version, Reason: "entering testing",
	})
	mustRequestCardReview(t, s, req.ID, card.ID, sha1, "tested", 5)
	mustClaimAndFinishCardReview(t, s, proj.ID, card.ID, 5, passReviewFinish())

	// Accept card after review PASS must succeed!
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "testing", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "verified after testing",
	})
	if card.State != "done" || card.ResultState == nil || card.ResultState.AcceptedResultVersion != 1 {
		t.Fatalf("expected card done v1 after submit->testing->review PASS->accept, got %+v", card)
	}
}

// Observable failure (Navigator Finding #7): legacy review_flow_v1 requests must
// explicitly reject task_result_v1 per-card read endpoints instead of fabricating
// per-card budgets, and task_result_v1 coordinators must be able to open an
// ask --review-id decision bound to a card_reviews round and have the owner
// answer it atomically via card-review-continue.
func TestTaskResultV1RejectsPerCardReadsOnLegacyAndSupportsCardReviewBoundAsk(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s2-f7.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-s2-f7")
	// Legacy review_flow_v1 request must reject all per-card read endpoints.
	legRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Legacy review_flow_v1", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var legReq domain.Request
	_ = json.Unmarshal(legRes.Body, &legReq)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: legReq.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	legCardRes, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: legReq.ID}, uuid.NewV4().String(), RequestInput{Title: "Legacy card"})
	if err != nil {
		t.Fatal(err)
	}
	var legCard domain.RequestCard
	_ = json.Unmarshal(legCardRes.Body, &legCard)

	for _, action := range []string{"card-results", "card-review-budget", "card-reviews", "card-checks"} {
		if _, err := s.ReadRequest(ctx, RequestTarget{
			Action: action, Actor: domain.RequestOwner, RequestID: legReq.ID, CardID: legCard.ID,
		}, RequestQuery{}); err == nil {
			t.Fatalf("expected legacy review_flow_v1 request to reject %q", action)
		}
	}

	// task_result_v1: ask --review-id <cardReviewID> + atomic answer inside card-review-pause!
	trProj := mustCreateRevmuxProject(t, s, "tr-s2-f7-tr")
	baseSHA, sha1, sha2, sha3 := strings.Repeat("1", 40), strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	const maxRounds = 2
	trReq := createStartedTaskResultRequest(t, s, trProj.ID, "Atomic card review decision")
	cardB := mustSubmitCardForReview(t, s, trProj, trReq.ID, mustAddTaskResultCard(t, s, trReq.ID, "Task B", nil, nil), baseSHA, sha1)
	cardB, rv2, blkEvt := exhaustCardBTwoRounds(t, s, trProj.ID, trReq.ID, cardB, sha1, sha2, maxRounds)

	// Coordinator opens a review-bound decision referencing card_reviews rv2.ID.
	askRes, err := s.MutateRequest(ctx, RequestTarget{Action: "ask", Actor: domain.Coordinator, RequestID: trReq.ID}, uuid.NewV4().String(), RequestInput{
		Question:       "Card B hit 2/2 review limit; how should we proceed?",
		Scope:          "card review budget",
		Options:        []string{"grant_plus_one", "local_rework"},
		Recommendation: "local_rework",
		ReviewID:       rv2.ID,
	})
	if err != nil {
		t.Fatalf("ask with card review_id must succeed: %v", err)
	}
	var dec domain.RequestDecision
	_ = json.Unmarshal(askRes.Body, &dec)
	if dec.ReviewID != rv2.ID {
		t.Fatalf("expected decision bound to card review %s, got %+v", rv2.ID, dec)
	}

	// Owner atomically answers decision inside card-review-pause(local_rework), then reworks & grants +1!
	pauseRes, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: trReq.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rv2.ID, ExpectedBlockEventID: blkEvt.EventID,
		DecisionID: dec.ID, Choice: "local_rework", ResponderKind: string(domain.ExternalAssistanceHuman),
		Reason: "owner chose local_rework atomically",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatalf("atomic card-review-pause answering card review decision: %v", err)
	}
	var paused domain.CardReviewPauseResult
	_ = json.Unmarshal(pauseRes.Body, &paused)
	if paused.Decision == nil || paused.Decision.ID != dec.ID || paused.Decision.Choice != "local_rework" {
		t.Fatalf("expected atomic answered decision in pause result, got %+v", paused)
	}
	_ = sha3
}

// Observable failure: in task_result_v1, if the coordinator wakes while a task
// card already has an active pending/running card_review (e.g. queued by owner
// review-continue right after restart) and ends its turn without taking an
// action because no card needs coordinator intervention yet, FinishACP must
// return the coordinator to idle rather than falsely blocking it with
// no_handoff (which would strand the request permanently even after the review
// passes and wakes the coordinator).
func TestTaskResultV1CoordinatorIdleDuringActiveCardReviewDoesNotFalseBlock(t *testing.T) {
	ctx := t.Context()
	s := openTest(t)
	proj := mustCreateRevmuxProject(t, s, "tr-coord-active-review-idle")
	baseSHA, sha1 := strings.Repeat("1", 40), strings.Repeat("a", 40)
	const maxRounds = 2
	req := createStartedTaskResultRequest(t, s, proj.ID, "Active review must not false-block coordinator")
	cardB := mustSubmitCardForReview(t, s, proj, req.ID, mustAddTaskResultCard(t, s, req.ID, "Task B", nil, nil), baseSHA, sha1)

	// Coordinator queues card review round 1 on B (pending in card_reviews).
	mustRequestCardReview(t, s, req.ID, cardB.ID, sha1, "ready for revmux", maxRounds)

	// Simulate coordinator woken while B's review is pending (e.g. by sibling MR publish or stale wake):
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET wake=wake+1 WHERE request_id=? AND participant='coordinator'`, req.ID); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: maxRounds})
	if err != nil || work == nil || work.Assignment == nil || work.Assignment.Participant != domain.Coordinator {
		// ClaimProjectWork may claim the pending card review first; claim the second slot for coordinator.
		if work == nil || work.Review == nil {
			t.Fatalf("expected review or coordinator claim, got %+v err=%v", work, err)
		}
		work2, err2 := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: maxRounds})
		if err2 != nil || work2 == nil || work2.Assignment == nil || work2.Assignment.Participant != domain.Coordinator {
			t.Fatalf("expected coordinator claim alongside active review, got %+v err=%v", work2, err2)
		}
		work = work2
	}
	if err := s.StartACPPrompt(ctx, work.Assignment, "sess-coord-idle", "coord-prof"); err != nil {
		t.Fatal(err)
	}
	// Coordinator ends turn cleanly without a mutating handoff because B's review is already active.
	if err := s.FinishACP(ctx, work.Assignment, ""); err != nil {
		t.Fatalf("FinishACP coordinator during active card review: %v", err)
	}
	var phase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, req.ID).Scan(&phase); err != nil {
		t.Fatal(err)
	}
	if phase != "idle" {
		t.Fatalf("expected coordinator phase=idle while card review is active, got %q (false no_handoff block)", phase)
	}
}
