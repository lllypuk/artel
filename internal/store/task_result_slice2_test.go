package store

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustReadCardReviewBudget(t *testing.T, s *Store, reqID, cardID string, maxRounds int) domain.CardReviewBudget {
	t.Helper()
	val, err := s.ReadRequest(t.Context(), RequestTarget{
		Action: "card-review-budget", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID,
	}, RequestQuery{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatalf("read card-review-budget(%s): %v", cardID, err)
	}
	return val.(domain.CardReviewBudget)
}

func mustRequestCardReview(t *testing.T, s *Store, reqID, cardID, rev, verification string, maxRounds int) domain.CardReview {
	t.Helper()
	res, err := s.MutateRequestVerified(t.Context(), RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, RequestID: reqID, CardID: cardID,
	}, uuid.NewV4().String(), RequestInput{
		Revision: rev, Verification: verification,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatalf("card-request-review(%s): %v", cardID, err)
	}
	var rv domain.CardReview
	if err := json.Unmarshal(res.Body, &rv); err != nil {
		t.Fatal(err)
	}
	return rv
}

func mustClaimAndFinishCardReview(t *testing.T, s *Store, projID, cardID string, maxRounds int, finish ReviewFinish) domain.CardReview {
	t.Helper()
	work, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{
		MaxConcurrent: 2, ReviewMaxRounds: maxRounds,
	})
	if err != nil || work == nil || work.Review == nil || work.Review.CardID != cardID {
		t.Fatalf("expected ClaimProjectWork to claim card review for %s, got work=%+v err=%v", cardID, work, err)
	}
	rv, err := s.FinishCardReview(t.Context(), work.Review, finish, maxRounds)
	if err != nil {
		t.Fatalf("FinishCardReview(%s): %v", cardID, err)
	}
	return rv
}

func passReviewFinish() ReviewFinish {
	exit0 := 0
	return ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &exit0, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}
}

func failReviewFinish(gating int) ReviewFinish {
	exit1 := 1
	return ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatePassed: false, GatingCount: gating,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}
}

func mustSubmitCardForReview(t *testing.T, s *Store, proj domain.Project, reqID string, c domain.RequestCard, baseSHA, headSHA string) domain.RequestCard {
	t.Helper()
	pinReadyCardWorkspaceForTest(t, s, proj, reqID, c.ID, baseSHA)
	c = mustMoveTaskResultCard(t, s, reqID, c.ID, c.ID, RequestInput{State: "development", ExpectedVersion: c.Version})
	return mustMoveTaskResultCard(t, s, reqID, c.ID, c.ID, RequestInput{
		State: "review", ExpectedVersion: c.Version, Revision: headSHA, Reason: "submit " + c.Title,
	})
}

func mustCompleteACPTurn(t *testing.T, s *Store, a *ACPAssignment, work func()) {
	t.Helper()
	if err := s.StartACPPrompt(t.Context(), a, "sess-"+a.Participant, "prof"); err != nil {
		t.Fatalf("StartACPPrompt(%s): %v", a.Participant, err)
	}
	if work != nil {
		work()
	}
	if err := s.FinishACP(t.Context(), a, ""); err != nil {
		t.Fatalf("FinishACP(%s): %v", a.Participant, err)
	}
}

func assertCardWorkBlockedEvent(t *testing.T, s *Store, reqID, wantCardID string, wantResultVer int64) domain.RequestEvent {
	t.Helper()
	evts, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(evts.Events) - 1; i >= 0; i-- {
		e := evts.Events[i]
		if e.Kind == domain.RequestEventWorkBlocked && e.CardID == wantCardID && e.ResultVersion == wantResultVer {
			return e
		}
	}
	t.Fatalf("expected work_blocked event with card_id=%s result_version=%d, got %+v", wantCardID, wantResultVer, evts.Events)
	return domain.RequestEvent{}
}

func assertConcurrentTwoCardClaimsAndSubmitAB(
	t *testing.T, s *Store, proj domain.Project, reqID, baseSHA string,
	cardA, cardB, cardD domain.RequestCard, maxRounds int,
) (domain.RequestCard, domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	c1, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: maxRounds})
	if err != nil || c1 == nil || c1.Assignment == nil {
		t.Fatalf("claim 1 under max_concurrent=2: %+v %v", c1, err)
	}
	c2, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: maxRounds})
	if err != nil || c2 == nil || c2.Assignment == nil || c2.Assignment.Participant == c1.Assignment.Participant {
		t.Fatalf("expected second independent card claimed concurrently under max_concurrent=2, got c1=%+v c2=%+v err=%v", c1, c2, err)
	}
	if c3, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: maxRounds}); err != nil || c3 != nil {
		t.Fatalf("expected 3rd claim blocked by max_concurrent=2 cap, got %+v %v", c3, err)
	}
	pinReadyCardWorkspaceForTest(t, s, proj, reqID, cardA.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, reqID, cardB.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, reqID, cardD.ID, baseSHA)
	if err := s.StartACPPrompt(ctx, c1.Assignment, "sess-1", "prof"); err != nil {
		t.Fatal(err)
	}
	if err := s.StartACPPrompt(ctx, c2.Assignment, "sess-2", "prof"); err != nil {
		t.Fatal(err)
	}
	cardA = mustMoveTaskResultCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: strings.Repeat("a", 40), Reason: "A v1"})
	cardB = mustMoveTaskResultCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	cardB = mustMoveTaskResultCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: strings.Repeat("b", 40), Reason: "B v1"})
	if err := s.FinishACP(ctx, c1.Assignment, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(ctx, c2.Assignment, ""); err != nil {
		t.Fatal(err)
	}
	return cardA, cardB
}

func exhaustCardBTwoRounds(t *testing.T, s *Store, projID, reqID string, cardB domain.RequestCard, shaB1, shaB2 string, maxRounds int) (domain.RequestCard, domain.CardReview, domain.RequestEvent) {
	t.Helper()
	mustRequestCardReview(t, s, reqID, cardB.ID, shaB1, "go test ./b v1", maxRounds)
	if rv := mustClaimAndFinishCardReview(t, s, projID, cardB.ID, maxRounds, failReviewFinish(3)); rv.State != domain.RequestReviewFailed {
		t.Fatalf("expected B round 1 failed, got %+v", rv)
	}
	cardB = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix B findings",
	})
	cardB = mustMoveTaskResultCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaB2, Reason: "B v2",
	})
	mustRequestCardReview(t, s, reqID, cardB.ID, shaB2, "go test ./b v2", maxRounds)
	rvB2 := mustClaimAndFinishCardReview(t, s, projID, cardB.ID, maxRounds, failReviewFinish(1))
	blkEvt := assertCardWorkBlockedEvent(t, s, reqID, cardB.ID, 2)
	if blkEvt.ReviewID != rvB2.ID {
		t.Fatalf("expected work_blocked review_id=%s, got %+v", rvB2.ID, blkEvt)
	}
	return cardB, rvB2, blkEvt
}

func claimAndFinishCardDUnderCap1(t *testing.T, s *Store, projID, reqID string, cardD domain.RequestCard, shaD1 string, maxRounds int) domain.RequestCard {
	t.Helper()
	ctx := t.Context()
	for range 10 {
		w, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: maxRounds})
		if err != nil || w == nil || w.Assignment == nil {
			t.Fatalf("expected D to claim a slot under max_concurrent=1 while B is blocked, got %+v err=%v", w, err)
		}
		if w.Assignment.Participant == domain.Coordinator {
			mustCompleteACPTurn(t, s, w.Assignment, func() {
				_, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
					Recipient: domain.RequestOwner, Text: "status update while D works",
				})
				if err != nil {
					t.Fatal(err)
				}
			})
			continue
		}
		if w.Assignment.Participant != cardD.ID {
			t.Fatalf("expected ready sibling D (%s), got %s", cardD.ID, w.Assignment.Participant)
		}
		mustCompleteACPTurn(t, s, w.Assignment, func() {
			cardD = mustMoveTaskResultCard(t, s, reqID, cardD.ID, cardD.ID, RequestInput{State: "development", ExpectedVersion: cardD.Version})
			cardD = mustMoveTaskResultCard(t, s, reqID, cardD.ID, cardD.ID, RequestInput{State: "review", ExpectedVersion: cardD.Version, Revision: shaD1, Reason: "D v1"})
		})
		mustRequestCardReview(t, s, reqID, cardD.ID, shaD1, "go test ./d", maxRounds)
		mustClaimAndFinishCardReview(t, s, projID, cardD.ID, maxRounds, passReviewFinish())
		return mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardD.ID, RequestInput{
			State: "review", ExpectedVersion: cardD.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept D",
		})
	}
	t.Fatal("failed to claim sibling D within 10 iterations")
	return domain.RequestCard{}
}

func assertSlice2KanbanIsolation(t *testing.T, s *Store, projID, cardAID, cardBID, cardDID string, maxRounds int) {
	t.Helper()
	report, err := s.KanbanTasks(t.Context(), KanbanTasksQuery{ProjectID: projID, ProjectReviewMaxRounds: map[string]int{projID: maxRounds}})
	if err != nil {
		t.Fatal(err)
	}
	byCard := map[string]KanbanTaskItem{}
	for _, it := range report.Tasks {
		if it.CardID != nil {
			byCard[*it.CardID] = it
		}
	}
	itB, itA, itD := byCard[cardBID], byCard[cardAID], byCard[cardDID]
	if itB.Blocked == nil || itB.ReviewBudget == nil || !itB.ReviewBudget.Exhausted || itB.ReviewBudget.ConsumedRounds != 2 {
		t.Fatalf("expected Kanban item B blocked + exhausted 2/2, got %+v", itB)
	}
	if itA.RequestBlocked || itA.Blocked != nil || itA.CardResultState == nil || itA.CardResultState.AcceptedResultVersion != 1 {
		t.Fatalf("expected Kanban item A accepted v1 and untainted, got %+v", itA)
	}
	if itD.RequestBlocked || itD.Blocked != nil || itD.ReviewBudget == nil || itD.ReviewBudget.ConsumedRounds != 1 {
		t.Fatalf("expected Kanban item D done/untainted with 1/2 budget, got %+v", itD)
	}
	if itB.RequestTaskProgress == nil || itB.RequestTaskProgress.Total != 4 || itB.RequestTaskProgress.Completed != 2 || itB.RequestTaskProgress.Remaining != 2 {
		t.Fatalf("unexpected Kanban RequestTaskProgress: %+v", itB.RequestTaskProgress)
	}
}

// Observable failure: exhausting card B's review round budget must block ONLY
// card B (emitting work_blocked with card_id=B), must leave A/C/D budgets
// untouched, must release B's slot so independent D claims and finishes under
// max_concurrent=1, must allow independent siblings to claim concurrently under
// max_concurrent=2, and must render per-card budget/block/progress in KanbanTasks
// without tainting sibling cards with RequestBlocked=true.
func TestTaskResultV1PerCardBudgetIsolationSlotReleaseConcurrencyAndKanban(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s2-iso.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-s2-iso")
	baseSHA := strings.Repeat("1", 40)
	const maxRounds = 2
	req := createStartedTaskResultRequest(t, s, proj.ID, "Isolate B review limit from A, C, D")

	coordClaim, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: maxRounds})
	if err != nil || coordClaim == nil || coordClaim.Assignment == nil {
		t.Fatalf("expected initial coordinator claim, got %+v %v", coordClaim, err)
	}
	var cardA, cardB, cardC, cardD domain.RequestCard
	mustCompleteACPTurn(t, s, coordClaim.Assignment, func() {
		cardA = mustAddTaskResultCard(t, s, req.ID, "Task A: fix", nil, nil)
		cardB = mustAddTaskResultCard(t, s, req.ID, "Task B: feature", nil, nil)
		cardC = mustAddTaskResultCard(t, s, req.ID, "Task C: depends on B", []string{cardB.ID}, nil)
		cardD = mustAddTaskResultCard(t, s, req.ID, "Task D: independent", nil, nil)
	})

	cardA, cardB = assertConcurrentTwoCardClaimsAndSubmitAB(t, s, proj, req.ID, baseSHA, cardA, cardB, cardD, maxRounds)

	// Pass A's review (1/2) and accept A -> A reaches done with v1.
	mustRequestCardReview(t, s, req.ID, cardA.ID, strings.Repeat("a", 40), "go test ./a", maxRounds)
	mustClaimAndFinishCardReview(t, s, proj.ID, cardA.ID, maxRounds, passReviewFinish())
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept A",
	})
	if cardA.State != "done" || cardA.ResultState == nil || cardA.ResultState.AcceptedResultVersion != 1 {
		t.Fatalf("expected A done v1, got %+v", cardA)
	}

	exhaustCardBTwoRounds(t, s, proj.ID, req.ID, cardB, strings.Repeat("b", 40), strings.Repeat("2", 40), maxRounds)
	bBudget := mustReadCardReviewBudget(t, s, req.ID, cardB.ID, maxRounds)
	aBudget := mustReadCardReviewBudget(t, s, req.ID, cardA.ID, maxRounds)
	cBudget := mustReadCardReviewBudget(t, s, req.ID, cardC.ID, maxRounds)
	dBudget := mustReadCardReviewBudget(t, s, req.ID, cardD.ID, maxRounds)
	if !bBudget.Exhausted || bBudget.ConsumedRounds != 2 || bBudget.OwnerGrantsRemaining != 3 ||
		aBudget.ConsumedRounds != 1 || cBudget.ConsumedRounds != 0 || dBudget.ConsumedRounds != 0 {
		t.Fatalf("unexpected budgets: A=%+v B=%+v C=%+v D=%+v", aBudget, bBudget, cBudget, dBudget)
	}

	cardD = claimAndFinishCardDUnderCap1(t, s, proj.ID, req.ID, cardD, strings.Repeat("d", 40), maxRounds)
	if cardD.State != "done" {
		t.Fatalf("expected D done while B blocked, got %+v", cardD)
	}
	assertSlice2KanbanIsolation(t, s, proj.ID, cardA.ID, cardB.ID, cardD.ID, maxRounds)
}

func assertCardPauseAndLocalReworkFlow(t *testing.T, s *Store, reqID string, cardB domain.RequestCard, rvB2ID, blkEvtID, shaB3 string, maxRounds int) (domain.RequestCard, domain.CardReviewPauseResult) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.Coordinator, RequestID: reqID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: rvB2ID, Reason: "coord attempt",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}}); err == nil {
		t.Fatal("expected coordinator to be forbidden on card-review-pause")
	}
	pauseRes, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: rvB2ID, ExpectedBlockEventID: blkEvtID, Reason: "hold B",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatalf("card-review-pause paused: %v", err)
	}
	var paused domain.CardReviewPauseResult
	_ = json.Unmarshal(pauseRes.Body, &paused)
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionRework, Reason: "should fail while paused",
	}); err == nil {
		t.Fatal("expected rework on paused card B to fail closed")
	}
	localRes, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rvB2ID, ExpectedPauseID: paused.Pause.PauseID, Reason: "fix locally before +1",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatalf("card-review-pause local_rework: %v", err)
	}
	var localPaused domain.CardReviewPauseResult
	_ = json.Unmarshal(localRes.Body, &localPaused)
	cardB = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionRework, Reason: "local rework B",
	})
	cardB = mustMoveTaskResultCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaB3, Reason: "B v3",
	})
	evts, err := s.RequestEvents(ctx, RequestEventQuery{RequestID: reqID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evts.Events {
		if e.Kind == domain.RequestEventReviewCandidateReady && e.CardID == cardB.ID && e.ResultVersion == 3 {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected review_candidate_ready(CardID=B, ResultVersion=3), got %+v", evts.Events)
	}
	return cardB, localPaused
}

func assertCardContinueCASReplayAndDoubleSpendRejection(
	t *testing.T, s *Store, reqID, cardBID, rvB2ID, pauseID, shaB2, shaB3 string, maxRounds int,
) domain.CardReviewContinueResult {
	t.Helper()
	ctx := t.Context()
	for _, bad := range []RequestInput{
		{Revision: shaB3, Verification: "missing ver", Reason: "missing expected_result_version", ExpectedReviewID: rvB2ID, ExpectedPauseID: pauseID},
		{Revision: shaB2, Verification: "stale sha", Reason: "stale", ExpectedReviewID: rvB2ID, ExpectedPauseID: pauseID, ExpectedResultVersion: 3},
		{Revision: shaB3, Verification: "stale rev id", Reason: "stale", ExpectedReviewID: uuid.NewV4().String(), ExpectedPauseID: pauseID, ExpectedResultVersion: 3},
		{Revision: shaB3, Verification: "stale pause id", Reason: "stale", ExpectedReviewID: rvB2ID, ExpectedPauseID: uuid.NewV4().String(), ExpectedResultVersion: 3},
	} {
		if _, err := s.MutateRequestVerified(ctx, RequestTarget{
			Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardBID,
		}, uuid.NewV4().String(), bad, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}}); err == nil {
			t.Fatalf("expected card-review-continue to reject stale input %+v", bad)
		}
	}
	contKey := uuid.NewV4().String()
	contIn := RequestInput{
		Revision: shaB3, Verification: "v3 fixed", Reason: "grant +1 for B@v3",
		ExpectedReviewID: rvB2ID, ExpectedPauseID: pauseID, ExpectedResultVersion: 3,
	}
	cont1, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardBID,
	}, contKey, contIn, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatalf("card-review-continue: %v", err)
	}
	cont2, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardBID,
	}, contKey, contIn, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil || !bytes.Equal(cont1.Body, cont2.Body) {
		t.Fatalf("expected byte-identical replay for card-review-continue: err=%v", err)
	}
	var granted domain.CardReviewContinueResult
	_ = json.Unmarshal(cont1.Body, &granted)
	if granted.Review.Round != 3 || granted.Grant.GrantNo != 1 || granted.Budget.EffectiveMaxRounds != 3 || granted.Budget.OwnerGrantsRemaining != 2 {
		t.Fatalf("unexpected +1 grant result: %+v", granted)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardBID,
	}, uuid.NewV4().String(), RequestInput{
		Revision: shaB3, Verification: "second +1", Reason: "double spend attempt", ExpectedReviewID: rvB2ID, ExpectedResultVersion: 3,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}}); err == nil {
		t.Fatal("expected concurrent second +1 grant to fail closed")
	}
	return granted
}

func assertCardReviewRestartRecoveryAndPauseClear(t *testing.T, dbPath, projID, reqID, cardBID, grantedRevID string, maxRounds int) {
	t.Helper()
	ctx := t.Context()
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.RecoverReviewsWithMaxRounds(ctx, map[string]int{projID: maxRounds}); err != nil {
		t.Fatalf("RecoverReviewsWithMaxRounds: %v", err)
	}
	bAfter := mustReadCardReviewBudget(t, s, reqID, cardBID, maxRounds)
	if bAfter.LatestReviewState != domain.RequestReviewInterrupted || bAfter.OwnerGrantedRounds != 1 || bAfter.OwnerGrantsRemaining != 2 || bAfter.ConsumedRounds != 3 || bAfter.CurrentReviewBlockEventID == "" {
		t.Fatalf("unexpected B budget after crash recovery: %+v", bAfter)
	}
	p3Res, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardBID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: grantedRevID, ExpectedBlockEventID: bAfter.CurrentReviewBlockEventID, Reason: "pause after restart",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatalf("pause after restart: %v", err)
	}
	var p3 domain.CardReviewPauseResult
	_ = json.Unmarshal(p3Res.Body, &p3)
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardBID,
	}, uuid.NewV4().String(), RequestInput{ExpectedPauseID: uuid.NewV4().String()}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}}); err == nil {
		t.Fatal("expected clear pause with wrong expected_pause_id to fail")
	}
	clearRes, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardBID,
	}, uuid.NewV4().String(), RequestInput{ExpectedPauseID: p3.Pause.PauseID}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}})
	if err != nil {
		t.Fatalf("clear card review pause: %v", err)
	}
	var cleared domain.CardReviewPauseClearResult
	_ = json.Unmarshal(clearRes.Body, &cleared)
	if !cleared.Cleared || cleared.Budget.Pause != nil {
		t.Fatalf("expected cleared pause, got %+v", cleared)
	}
}

// Observable failure: owner +1 grant on exhausted card B must reject non-owners,
// stale candidate SHA, and stale CAS IDs; release ONLY B's review block (leaving
// a separate block on sibling D intact); replay idempotently without double-spend;
// reject a second concurrent +1; survive a daemon restart mid-review without
// double-spend; and enforce per-card review pause (paused vs local_rework + clear).
func TestTaskResultV1CardReviewContinuePauseReplayRestartAndBlockIsolation(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "task-result-s2-grant.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}

	proj := mustCreateRevmuxProject(t, s, "tr-s2-grant")
	baseSHA := strings.Repeat("1", 40)
	shaB1, shaB2, shaB3 := strings.Repeat("b", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	const maxRounds = 2

	req := createStartedTaskResultRequest(t, s, proj.ID, "Grant +1, pause, replay, restart")
	cardB := mustAddTaskResultCard(t, s, req.ID, "Task B", nil, nil)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Task D", nil, nil)

	cardB = mustSubmitCardForReview(t, s, proj, req.ID, cardB, baseSHA, shaB1)
	cardB, rvB2, blkEvtB := exhaustCardBTwoRounds(t, s, proj.ID, req.ID, cardB, shaB1, shaB2, maxRounds)

	// Independently block sibling D so we verify +1/pause on B NEVER clears D's block!
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant=?`, req.ID, cardD.ID); err != nil {
		t.Fatal(err)
	}

	_, localPaused := assertCardPauseAndLocalReworkFlow(t, s, req.ID, cardB, rvB2.ID, blkEvtB.EventID, shaB3, maxRounds)
	granted := assertCardContinueCASReplayAndDoubleSpendRejection(t, s, req.ID, cardB.ID, rvB2.ID, localPaused.Pause.PauseID, shaB2, shaB3, maxRounds)

	var dPhase string
	if err := s.db.QueryRowContext(ctx, "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", req.ID, cardD.ID).Scan(&dPhase); err != nil {
		t.Fatal(err)
	}
	if dPhase != "blocked" {
		t.Fatalf("expected sibling D to remain blocked after B's pause/+1, got phase=%q", dPhase)
	}
	if dBudget := mustReadCardReviewBudget(t, s, req.ID, cardD.ID, maxRounds); dBudget.ConsumedRounds != 0 || dBudget.OwnerGrantedRounds != 0 {
		t.Fatalf("expected D budget untouched, got %+v", dBudget)
	}

	wRev, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: maxRounds})
	if err != nil || wRev == nil || wRev.Review == nil || wRev.Review.Review.ID != granted.Review.ID {
		t.Fatalf("expected ClaimProjectWork to claim B round 3 review, got %+v err=%v", wRev, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertCardReviewRestartRecoveryAndPauseClear(t, dbPath, proj.ID, req.ID, cardB.ID, granted.Review.ID, maxRounds)
}

func claimNextProjectWorkMatching(t *testing.T, s *Store, projID string, match func(*ClaimedProjectWork) bool) *ClaimedProjectWork {
	t.Helper()
	ctx := t.Context()
	for range 6 {
		w, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 5})
		if err != nil {
			t.Fatal(err)
		}
		if w == nil {
			return nil
		}
		if match(w) {
			return w
		}
		if w.Assignment != nil {
			_ = s.FinishACP(ctx, w.Assignment, "")
		}
	}
	return nil
}

func assertPerCardAcceptanceCheckRun(t *testing.T, s *Store, projID, reqID, cardBID, shaB string) {
	t.Helper()
	ctx := t.Context()
	checksPolicy := &AcceptanceCheckPolicy{Profiles: map[string]bool{"go-test": true}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: reqID, CardID: cardBID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaB}, &RequestCommitGuard{AcceptancePolicy: checksPolicy}); err != nil {
		t.Fatalf("card-run-checks(B): %v", err)
	}
	chkWork := claimNextProjectWorkMatching(t, s, projID, func(w *ClaimedProjectWork) bool { return w.AcceptanceCheck != nil })
	if chkWork == nil || chkWork.AcceptanceCheck.CardID != cardBID {
		t.Fatalf("expected ClaimProjectWork to claim card acceptance check for B, got %+v", chkWork)
	}
	if _, err := s.FinishCardAcceptanceCheck(ctx, chkWork.AcceptanceCheck, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "unit tests passed",
	}); err != nil {
		t.Fatalf("FinishCardAcceptanceCheck: %v", err)
	}
	snapBVal, err := s.ReadRequest(ctx, RequestTarget{Action: "card-checks", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardBID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	snapB := snapBVal.(domain.CardAcceptanceSnapshot)
	if snapB.AcceptanceStatus != domain.AcceptanceStatusChecksPassed || len(snapB.Runs) != 1 || snapB.Runs[0].CardID != cardBID {
		t.Fatalf("unexpected B card-checks snapshot: %+v", snapB)
	}
}

func assertCandidateReviewTechOpCardBudgetIsolation(t *testing.T, s *Store, projID, reqID string, cardA, cardB domain.RequestCard, shaB string) {
	t.Helper()
	ctx := t.Context()
	opKey := uuid.NewV4().String()
	opIn := domain.CreateTechOpInput{Kind: domain.TechOpKindCandidateReview, CardID: cardB.ID, ExpectedVersion: cardB.Version, Revision: shaB}
	opPolicy := TechOpPolicy{MaxReviewRounds: 5}
	pre, err := s.PreflightCreateRequestTechOp(ctx, RequestTarget{Action: "tech-op-create", Actor: domain.Coordinator, RequestID: reqID}, opKey, opIn, opPolicy)
	if err != nil || pre.CardID != cardB.ID {
		t.Fatalf("PreflightCreateRequestTechOp(B): pre=%+v err=%v", pre, err)
	}
	opRes, err := s.CreateRequestTechOp(ctx, RequestTarget{Action: "tech-op-create", Actor: domain.Coordinator, RequestID: reqID}, opKey, opIn, opPolicy)
	if err != nil {
		t.Fatalf("CreateRequestTechOp(B): %v", err)
	}
	var op domain.RequestTechOp
	_ = json.Unmarshal(opRes.Body, &op)
	opWork := claimNextProjectWorkMatching(t, s, projID, func(w *ClaimedProjectWork) bool { return w.TechOp != nil })
	if opWork == nil || opWork.TechOp.Op.ID != op.ID || opWork.TechOp.Workspace.Branch != CardWorkspaceBranchPrefix+cardB.ID {
		t.Fatalf("expected ClaimProjectWork to claim candidate_review tech-op on B's card workspace, got %+v", opWork)
	}
	if err := s.MarkTechOpBudgetConsumed(ctx, opWork.TechOp.Op.ID, opWork.TechOp.Op.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTechOp(ctx, opWork.TechOp.Op.ID, opWork.TechOp.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusPassed, Summary: "candidate review ok",
	}); err != nil {
		t.Fatal(err)
	}
	bBudget := mustReadCardReviewBudget(t, s, reqID, cardB.ID, 5)
	aBudget := mustReadCardReviewBudget(t, s, reqID, cardA.ID, 5)
	if bBudget.CandidateReviewRounds != 1 || bBudget.ConsumedRounds != 1 || aBudget.CandidateReviewRounds != 0 || aBudget.ConsumedRounds != 0 {
		t.Fatalf("unexpected candidate_review budget isolation: B=%+v A=%+v", bBudget, aBudget)
	}
}

// Observable failure: per-card acceptance checks (card_acceptance_runs) must
// claim and complete independently per card, and a card-scoped candidate_review
// tech-op must use card_workspaces and spend ONLY that card's review budget
// without touching sibling cards' budgets.
func TestTaskResultV1CardChecksAndCandidateReviewTechOpCardIsolation(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s2-ops.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-s2-ops")
	baseSHA, shaA, shaB := strings.Repeat("1", 40), strings.Repeat("a", 40), strings.Repeat("b", 40)

	reqRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Per-card checks and candidate_review tech-op isolation",
		ProtocolVersion: domain.RequestProtocolTaskResult,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{
			{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "go-test"},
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
	cardA := mustSubmitCardForReview(t, s, proj, req.ID, mustAddTaskResultCard(t, s, req.ID, "Task A", nil, nil), baseSHA, shaA)
	cardB := mustSubmitCardForReview(t, s, proj, req.ID, mustAddTaskResultCard(t, s, req.ID, "Task B", nil, nil), baseSHA, shaB)

	assertPerCardAcceptanceCheckRun(t, s, proj.ID, req.ID, cardB.ID, shaB)
	assertCandidateReviewTechOpCardBudgetIsolation(t, s, proj.ID, req.ID, cardA, cardB, shaB)
}
