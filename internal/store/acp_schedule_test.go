package store

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func addStoreProject(t *testing.T, s *Store, rootPath string, mode domain.ReviewMode) string {
	t.Helper()
	p := domain.Project{
		ID:           uuid.NewV4().String(),
		RootPath:     rootPath,
		Name:         "proj-" + rootPath,
		ReviewMode:   mode,
		Version:      1,
		QueueVersion: 1,
	}
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects = append(snap.Projects, p)
		return Result{Status: 201, Body: []byte(`{}`)}, &Event{
			Action:    "seed",
			ProjectID: p.ID,
			Timestamp: "2026-12-14T00:00:00Z",
			Changes:   []Change{},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func archiveStoreProject(t *testing.T, s *Store, projectID string) {
	t.Helper()
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == projectID {
				snap.Projects[i].Archived = true
				snap.Projects[i].Version++
			}
		}
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{
			Action: "project.archive", ProjectID: projectID, Timestamp: "2026-12-14T00:01:00Z", Changes: []Change{},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func createStoreRequest(t *testing.T, s *Store, projectID, goal string) string {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID, Goal: goal, ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	return req.ID
}

func mustClaimACPWork(t *testing.T, s *Store, projectID string, opts ProjectWorkClaimOptions, wantReq, wantParticipant string) *ACPAssignment {
	t.Helper()
	w, err := s.ClaimProjectWork(t.Context(), projectID, opts)
	if err != nil || w == nil || w.Assignment == nil {
		t.Fatalf("expected ACP claim (%s/%s), got %+v err=%v", wantReq, wantParticipant, w, err)
	}
	if w.Assignment.RequestID != wantReq || (wantParticipant != "" && w.Assignment.Participant != wantParticipant) {
		t.Fatalf("unexpected ACP claim: got %s/%s want %s/%s", w.Assignment.RequestID, w.Assignment.Participant, wantReq, wantParticipant)
	}
	return w.Assignment
}

func mustClaimReviewWork(t *testing.T, s *Store, projectID string, opts ProjectWorkClaimOptions, wantReq string) *ClaimedReview {
	t.Helper()
	w, err := s.ClaimProjectWork(t.Context(), projectID, opts)
	if err != nil || w == nil || w.Review == nil || w.Review.Review.RequestID != wantReq {
		t.Fatalf("expected review claim for %s, got %+v err=%v", wantReq, w, err)
	}
	return w.Review
}

func mustClaimNoWork(t *testing.T, s *Store, projectID string, opts ProjectWorkClaimOptions, label string) {
	t.Helper()
	if w, err := s.ClaimProjectWork(t.Context(), projectID, opts); err != nil || w != nil {
		t.Fatalf("%s: expected nil claim, got %+v err=%v", label, w, err)
	}
}

func mustStartAndFinishACP(t *testing.T, s *Store, a *ACPAssignment, session string, body func()) {
	t.Helper()
	if err := s.StartACPPrompt(t.Context(), a, session, "pk"); err != nil {
		t.Fatal(err)
	}
	if body != nil {
		body()
	}
	if err := s.FinishACP(t.Context(), a, ""); err != nil {
		t.Fatal(err)
	}
}

func (b *reviewStoreBoard) addCard(reqID, title string) domain.RequestCard {
	b.t.Helper()
	res := b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: title})
	var card domain.RequestCard
	if err := json.Unmarshal(res.Body, &card); err != nil {
		b.t.Fatal(err)
	}
	return card
}

func (b *reviewStoreBoard) queuePendingReviewForRequest(reqID, headRev string) (string, domain.RequestReview) {
	b.t.Helper()
	card := b.addCard(reqID, "card-"+reqID)
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: headRev})
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "checked"})
	rvRes, err := b.s.MutateRequestVerified(b.t.Context(), RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), RequestInput{
		Revision: headRev, Verification: "verified", CardVersions: []string{card.ID + "@4"},
	}, &RequestCommitGuard{
		ReviewPolicy: &ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3},
	})
	if err != nil {
		b.t.Fatalf("request-review failed: %v", err)
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(rvRes.Body, &rv); err != nil {
		b.t.Fatal(err)
	}
	return card.ID, rv
}

func TestClaimProjectWorkConcurrencyLimitAndPerRequestExclusivity(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	r1 := b.startWithReadyWorkspace()
	r2 := b.startWithReadyWorkspace()
	r3 := b.startWithReadyWorkspace()
	opt2 := ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 3}
	opt1 := ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 3}

	// Under MaxConcurrent=2, two distinct requests claim concurrently while a 3rd waits.
	a1 := mustClaimACPWork(t, b.s, b.projectID, opt2, r1, domain.Coordinator)
	if err := b.s.StartACPPrompt(t.Context(), a1, "s1", "pk"); err != nil {
		t.Fatal(err)
	}
	c1 := b.addCard(r1, "R1-C1")
	c2 := b.addCard(r1, "R1-C2")

	// Second slot claims r2 (never r1's ready cards); third claim waits at limit 2.
	a2 := mustClaimACPWork(t, b.s, b.projectID, opt2, r2, domain.Coordinator)
	if err := b.s.StartACPPrompt(t.Context(), a2, "s2", "pk"); err != nil {
		t.Fatal(err)
	}
	mustClaimNoWork(t, b.s, b.projectID, opt2, "3rd claim blocked at limit 2")

	// Release r2 -> r3 takes slot 2; release r3 -> only r1 has ready cards while r1 coordinator still runs.
	b.mutate(r2, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "paused"})
	if err := b.s.FinishACP(t.Context(), a2, ""); err != nil {
		t.Fatal(err)
	}
	a3 := mustClaimACPWork(t, b.s, b.projectID, opt2, r3, domain.Coordinator)
	mustStartAndFinishACP(t, b.s, a3, "s3", func() {
		b.mutate(r3, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "paused"})
	})
	mustClaimNoWork(t, b.s, b.projectID, opt2, "per-request exclusivity while coordinator active")
	if err := b.s.FinishACP(t.Context(), a1, ""); err != nil {
		t.Fatal(err)
	}

	// Claim c1 on r1; sibling card c2 on r1 must NOT be claimed concurrently under limit=2.
	dev1 := mustClaimACPWork(t, b.s, b.projectID, opt2, r1, c1.ID)
	mustClaimNoWork(t, b.s, b.projectID, opt2, "per-request exclusivity for sibling card")
	rev1 := strings.Repeat("a", 40)
	mustStartAndFinishACP(t, b.s, dev1, "sd1", func() {
		b.mutate(r1, c1.ID, c1.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.mutate(r1, c1.ID, c1.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev1})
	})

	// Submit request-review while coordinator turn is still running: revmux must wait until coordinator finishes.
	b.mutate(r1, c2.ID, c2.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(r1, c2.ID, c2.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev1})
	coordTurn := mustClaimACPWork(t, b.s, b.projectID, opt2, r1, domain.Coordinator)
	if err := b.s.StartACPPrompt(t.Context(), coordTurn, "s1", "pk"); err != nil {
		t.Fatal(err)
	}
	b.mutate(r1, domain.Coordinator, c1.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	b.mutate(r1, domain.Coordinator, c2.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	if _, err := b.s.MutateRequestVerified(t.Context(), RequestTarget{
		RequestID: r1, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), RequestInput{
		Revision: rev1, Verification: "verified", CardVersions: []string{c1.ID + "@4", c2.ID + "@4"},
	}, &RequestCommitGuard{
		ReviewPolicy: &ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3},
	}); err != nil {
		t.Fatal(err)
	}
	mustClaimNoWork(t, b.s, b.projectID, opt2, "revmux must wait while same-request coordinator runs")
	if err := b.s.FinishACP(t.Context(), coordTurn, ""); err != nil {
		t.Fatal(err)
	}

	// Now r1's review claims; under limit=1 r2 ACP waits, under limit=2 r2 ACP runs alongside r1 review.
	mustClaimReviewWork(t, b.s, b.projectID, opt2, r1)
	b.mutate(r2, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "wake r2"})
	mustClaimNoWork(t, b.s, b.projectID, opt1, "limit=1 blocks ACP while review runs")
	mustClaimACPWork(t, b.s, b.projectID, opt2, r2, domain.Coordinator)
}

func TestClaimProjectWorkFairOrderingBetweenACPAndRevmux(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	b.s.SetACPClock(func() time.Time { return now })
	opt1 := ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 3}

	r1 := b.startWithReadyWorkspace()
	r2 := b.startWithReadyWorkspace()
	r3 := b.startWithReadyWorkspace()

	// Serve r1 first (last_turn=1) and queue a pending review on r1.
	a1 := mustClaimACPWork(t, b.s, b.projectID, opt1, r1, domain.Coordinator)
	mustStartAndFinishACP(t, b.s, a1, "s1", func() {
		b.queuePendingReviewForRequest(r1, strings.Repeat("1", 40))
	})

	// r2 and r3 (last_turn=0) must be served BEFORE r1's pending review (last_turn=1).
	a2 := mustClaimACPWork(t, b.s, b.projectID, opt1, r2, domain.Coordinator)
	if err := b.s.FinishACPWithObservation(t.Context(), a2, "tempfail", ACPTurnFinish{
		FailureKind: "wire_error", SetupRetryable: true,
	}); err != nil {
		t.Fatal(err)
	}

	// r2 entered setup_retry_backoff -> slot released immediately for r3.
	a3 := mustClaimACPWork(t, b.s, b.projectID, opt1, r3, domain.Coordinator)
	var dec domain.RequestDecision
	mustStartAndFinishACP(t, b.s, a3, "s3", func() {
		decRes := b.mutate(r3, domain.Coordinator, "", "ask", RequestInput{
			Question: "which mode?", Scope: "r3", Options: []string{"a", "b"}, Recommendation: "a",
		})
		if err := json.Unmarshal(decRes.Body, &dec); err != nil {
			t.Fatal(err)
		}
	})

	// r3 waits for owner, r2 is in backoff -> r1's pending review runs next.
	rv1 := mustClaimReviewWork(t, b.s, b.projectID, opt1, r1)
	if _, err := b.s.FinishReview(t.Context(), rv1, ReviewFinish{
		State:      domain.RequestReviewPassed,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
	}, 3); err != nil {
		t.Fatal(err)
	}

	// Expire r2 backoff and answer r3 decision -> fair order is r2 (2), r3 (3), r1 (4).
	now = now.Add(DefaultACPSetupRetryDelay + time.Second)
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{
		RequestID: r3, Actor: domain.RequestOwner, DecisionID: dec.ID, Action: "answer",
	}, uuid.NewV4().String(), RequestInput{Choice: "b"}); err != nil {
		t.Fatal(err)
	}
	for _, wantReq := range []string{r2, r3, r1} {
		a := mustClaimACPWork(t, b.s, b.projectID, opt1, wantReq, domain.Coordinator)
		mustStartAndFinishACP(t, b.s, a, "sx", func() {
			b.mutate(wantReq, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "step"})
		})
	}
}

func TestClaimProjectWorkStaleReviewAdvancesToReadyPeer(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	r1 := b.startWithReadyWorkspace()
	r2 := b.startWithReadyWorkspace()

	card1, rv1 := b.queuePendingReviewForRequest(r1, strings.Repeat("2", 40))
	claimed1, err := b.s.ClaimReview(t.Context(), b.projectID, 3)
	if err != nil || claimed1 == nil || claimed1.Review.ID != rv1.ID {
		t.Fatalf("claim round 1: %+v %v", claimed1, err)
	}
	if _, err := b.s.FinishReview(t.Context(), claimed1, ReviewFinish{
		State:   domain.RequestReviewDegraded,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}},
	}, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.MutateRequestVerified(t.Context(), RequestTarget{
		RequestID: r1, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), RequestInput{
		Revision: strings.Repeat("2", 40), Verification: "retry", RetryOf: rv1.ID, CardVersions: []string{card1 + "@4"},
	}, &RequestCommitGuard{
		ReviewPolicy: &ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(t.Context(), "UPDATE acp_request_queue SET last_turn=0, served=0 WHERE request_id=?", r1); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(t.Context(), "UPDATE acp_request_queue SET last_turn=1, served=1 WHERE request_id=?", r2); err != nil {
		t.Fatal(err)
	}

	// ClaimProjectWork marks r1's stale round-2 review as error and advances directly to r2.
	mustClaimACPWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 1}, r2, domain.Coordinator)
	revs, err := b.s.ListRequestReviews(t.Context(), r1)
	if err != nil || len(revs) != 2 || revs[1].State != domain.RequestReviewError {
		t.Fatalf("expected stale r1 round-2 review marked error, got %+v err=%v", revs, err)
	}
}

func TestClaimProjectWorkDuplicateRootSharesCapacityAndDistinctRootsStayParallel(t *testing.T) {
	s := openTest(t)
	p1 := addStoreProject(t, s, "/shared-root", domain.ReviewModeCoordinator)
	pOther := addStoreProject(t, s, "/distinct-root", domain.ReviewModeCoordinator)

	r1a := createStoreRequest(t, s, p1, "test shared root")
	rOther := createStoreRequest(t, s, pOther, "test distinct root")

	// Claim r1a on p1, then archive p1 and re-register the same root path as p2.
	mustClaimACPWork(t, s, p1, ProjectWorkClaimOptions{MaxConcurrent: 1}, r1a, domain.Coordinator)
	archiveStoreProject(t, s, p1)
	p2 := addStoreProject(t, s, "/shared-root", domain.ReviewModeCoordinator)
	r2a := createStoreRequest(t, s, p2, "re-registered 1")
	_ = createStoreRequest(t, s, p2, "re-registered 2")

	// 1) Re-registered root with limit=1 cannot bypass the active turn on archived p1.
	mustClaimNoWork(t, s, p2, ProjectWorkClaimOptions{MaxConcurrent: 1}, "re-registered root limit=1")

	// 2) Re-registered root with limit=2 shares capacity with p1 (1 + 1 = 2); 3rd request waits.
	mustClaimACPWork(t, s, p2, ProjectWorkClaimOptions{MaxConcurrent: 2}, r2a, domain.Coordinator)
	mustClaimNoWork(t, s, p2, ProjectWorkClaimOptions{MaxConcurrent: 2}, "re-registered root limit=2 cap")

	// 3) Distinct root project runs in parallel unimpeded.
	mustClaimACPWork(t, s, pOther, ProjectWorkClaimOptions{MaxConcurrent: 1}, rOther, domain.Coordinator)
}

func moveStoreProjectRoot(t *testing.T, s *Store, projectID, newRoot string) {
	t.Helper()
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == projectID {
				snap.Projects[i].RootPath = newRoot
				snap.Projects[i].Version++
			}
		}
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{
			Action: "project.edit", ProjectID: projectID, Timestamp: "2026-12-14T00:02:00Z", Changes: []Change{},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func startRequestWithReadyWorkspace(t *testing.T, s *Store, projectID, rootPath, goal string) string {
	t.Helper()
	reqID := createStoreRequest(t, s, projectID, goal)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "start",
	}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	baseRev := strings.Repeat("b", 40)
	if _, _, err := s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID:     reqID,
		ProjectRoot:   rootPath,
		RepoCommonDir: rootPath + "/.git",
		BaseRevision:  baseRev,
		Branch:        RequestWorkspaceBranchPrefix + reqID,
		WorktreePath:  rootPath + "/.wt/" + reqID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), reqID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: rootPath + "/.git/worktrees/" + reqID, AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	return reqID
}

func queueReadyReview(t *testing.T, s *Store, reqID, headRev string) {
	t.Helper()
	b := &reviewStoreBoard{t: t, s: s}
	b.queuePendingReviewForRequest(reqID, headRev)
}

func TestClaimProjectWorkSharedMovedRootEnforcesStrictestActiveLimitRegardlessOfOrder(t *testing.T) {
	s := openTest(t)
	rootX := "/moved-root-x"
	rootY := "/moved-root-y"

	// Project A starts on X (limit 2), creates rA1 and rA1b pinned to X, then moves root_path to Y and creates rA2 pinned to Y.
	projA := addStoreProject(t, s, rootX, domain.ReviewModeRevmux)
	rA1 := startRequestWithReadyWorkspace(t, s, projA, rootX, "A1 on X")
	rA1b := startRequestWithReadyWorkspace(t, s, projA, rootX, "A1b on X")
	moveStoreProjectRoot(t, s, projA, rootY)
	rA2 := startRequestWithReadyWorkspace(t, s, projA, rootY, "A2 on Y")

	// Project B registers X with stricter limit 1.
	projB := addStoreProject(t, s, rootX, domain.ReviewModeRevmux)
	rB1 := startRequestWithReadyWorkspace(t, s, projB, rootX, "B1 on X")

	limits := map[string]int{projA: 2, projB: 1}
	optA := ProjectWorkClaimOptions{MaxConcurrent: 2, ProjectLimits: limits, ReviewMaxRounds: 3}
	optB := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ReviewMaxRounds: 3}

	// Order 1: B claims rB1 on X first -> A MUST NOT claim rA1/rA1b on X, but MUST still claim rA2 on independent root Y.
	bTurn := mustClaimACPWork(t, s, projB, optB, rB1, domain.Coordinator)
	aOnY := mustClaimACPWork(t, s, projA, optA, rA2, domain.Coordinator)
	mustClaimNoWork(t, s, projA, optA, "A blocked on shared root X while B holds X")

	// Release B on X -> A can now claim rA1 on X alongside active rA2 on Y (total 2 for A, 1 on X, 1 on Y).
	mustStartAndFinishACP(t, s, bTurn, "sb1", func() {
		queueReadyReview(t, s, rB1, strings.Repeat("c", 40))
	})

	// Order 2: A claims rA1 on X first -> B's pending revmux review on X waits, and A's sibling rA1b on X also waits.
	aOnX := mustClaimACPWork(t, s, projA, optA, rA1, domain.Coordinator)
	mustClaimNoWork(t, s, projB, optB, "B pending review blocked while A active on shared root X")
	mustStartAndFinishACP(t, s, aOnY, "sa2", func() {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: rA2, Actor: domain.Coordinator, Action: "message"}, uuid.NewV4().String(), RequestInput{
			Recipient: domain.RequestOwner, Text: "y done step",
		}); err != nil {
			t.Fatal(err)
		}
	})
	mustClaimNoWork(t, s, projA, optA, "A cannot launch 2nd executor on X when B enforces limit 1 on X")

	// Release A's turn on X (queueing a revmux review on rA1) -> B's pending review on X is now claimed, blocking A's review on X.
	mustStartAndFinishACP(t, s, aOnX, "sa1", func() {
		queueReadyReview(t, s, rA1, strings.Repeat("d", 40))
	})
	bRev := mustClaimReviewWork(t, s, projB, optB, rB1)
	mustClaimNoWork(t, s, projA, optA, "A review and ACP on X blocked while B runs revmux on X")

	// While B's revmux runs on X, wake rA2 on Y -> A still runs rA2 on Y in parallel without starvation!
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: rA2, Actor: domain.RequestOwner, Action: "message"}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "wake Y",
	}); err != nil {
		t.Fatal(err)
	}
	aOnY2 := mustClaimACPWork(t, s, projA, optA, rA2, domain.Coordinator)
	mustStartAndFinishACP(t, s, aOnY2, "sa2b", func() {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: rA2, Actor: domain.Coordinator, Action: "message"}, uuid.NewV4().String(), RequestInput{
			Recipient: domain.RequestOwner, Text: "y step 2",
		}); err != nil {
			t.Fatal(err)
		}
	})

	// Finish B's review on X -> A can now claim its queued work on X (either rA1b or rA1's review by fair order).
	if _, err := s.FinishReview(t.Context(), bRev, ReviewFinish{
		State:      domain.RequestReviewPassed,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
	}, 3); err != nil {
		t.Fatal(err)
	}
	aNextX := mustClaimACPWork(t, s, projA, optA, rA1b, domain.Coordinator)
	mustClaimNoWork(t, s, projA, optA, "A review on X still blocked while rA1b runs on X")
	mustStartAndFinishACP(t, s, aNextX, "sa1b", func() {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: rA1b, Actor: domain.Coordinator, Action: "message"}, uuid.NewV4().String(), RequestInput{
			Recipient: domain.RequestOwner, Text: "x done step",
		}); err != nil {
			t.Fatal(err)
		}
	})
	mustClaimReviewWork(t, s, projA, optA, rA1)
}

func TestClaimProjectWorkPendingReviewWaitsWhenSlotsFilledByACP(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	r1 := b.startWithReadyWorkspace()
	r2 := b.startWithReadyWorkspace()
	r3 := b.startWithReadyWorkspace()

	// Queue a ready pending review on r3 before claiming r1 and r2.
	b.queuePendingReviewForRequest(r3, strings.Repeat("e", 40))

	opt2 := ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 3}
	a1 := mustClaimACPWork(t, b.s, b.projectID, opt2, r1, domain.Coordinator)
	a2 := mustClaimACPWork(t, b.s, b.projectID, opt2, r2, domain.Coordinator)

	// Both slots are occupied by ACP turns on r1 and r2 -> r3's ready pending review must wait.
	mustClaimNoWork(t, b.s, b.projectID, opt2, "pending revmux review must wait when all slots hold ACP turns")

	// Free one ACP slot -> r3's pending review is admitted immediately alongside r1's running ACP turn.
	mustStartAndFinishACP(t, b.s, a2, "s2", func() {
		b.mutate(r2, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "done"})
	})
	mustClaimReviewWork(t, b.s, b.projectID, opt2, r3)

	// Finish r1 cleanly to verify no leftover state.
	mustStartAndFinishACP(t, b.s, a1, "s1", func() {
		b.mutate(r1, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "done"})
	})
}

func insertRawBackgroundOp(t *testing.T, s *Store, kind, projectID, workspace, state string) string {
	t.Helper()
	id := uuid.NewV4().String()
	now := "2026-12-20T00:00:00Z"
	if _, err := s.db.ExecContext(t.Context(),
		`INSERT INTO background_operations(id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at)
 VALUES(?,?,?,?,?,'','',0,?,?)`,
		id, kind, projectID, workspace, state, now, now); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestClaimProjectWorkBackgroundOperationSlotAccounting verifies:
//   - An unknown background_operations kind in state=queued is never claimed and
//     never blocks neighboring ACP work.
//   - An active background_operations row occupies a slot in both
//     ClaimProjectWork and legacy ClaimACPWithProfile.
//   - Archiving a project fails queued background_operations with project_archived
//     while preserving already-active setup rows.
func TestClaimProjectWorkBackgroundOperationSlotAccounting(t *testing.T) {
	s := openTest(t)
	root := t.TempDir()
	proj := addStoreProject(t, s, root, domain.ReviewModeCoordinator)

	unknownQueued := insertRawBackgroundOp(t, s, "future_unknown_kind", proj, root, "queued")
	mustClaimNoWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 2}, "unknown queued kind must not be claimed")
	var unknownState string
	if err := s.db.QueryRowContext(t.Context(), "SELECT state FROM background_operations WHERE id=?", unknownQueued).Scan(&unknownState); err != nil || unknownState != "queued" {
		t.Fatalf("unknown queued op mutated: state=%q err=%v", unknownState, err)
	}

	reqID := createStoreRequest(t, s, proj, "Blocked by active background op")
	unknownRunning := insertRawBackgroundOp(t, s, "future_unknown_kind", proj, root, "running")
	mustClaimNoWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 1}, "unknown running op must occupy slot")
	legacyClaim, err := s.ClaimACPWithProfile(t.Context(), proj, nil)
	if err != nil || legacyClaim != nil {
		t.Fatalf("legacy ClaimACPWithProfile bypassed active unknown background op: %+v err=%v", legacyClaim, err)
	}

	// Once running op finishes, ordinary ACP claims reqID normally even with unknownQueued still present.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE background_operations SET state='succeeded' WHERE id=?", unknownRunning); err != nil {
		t.Fatal(err)
	}
	mustClaimACPWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 1}, reqID, domain.Coordinator)

	// Archiving fails queued background op while preserving active setup op.
	setupOp := insertRawBackgroundOp(t, s, "future_unknown_kind", proj, root, "setup")
	setStoreProjectArchived(t, s, proj, true)
	var queuedState, queuedReason, setupState string
	if err := s.db.QueryRowContext(t.Context(), "SELECT state, reason_code FROM background_operations WHERE id=?", unknownQueued).Scan(&queuedState, &queuedReason); err != nil || queuedState != "failed" || queuedReason != "project_archived" {
		t.Fatalf("archived queued op=(%q,%q), want (failed, project_archived) err=%v", queuedState, queuedReason, err)
	}
	if err := s.db.QueryRowContext(t.Context(), "SELECT state FROM background_operations WHERE id=?", setupOp).Scan(&setupState); err != nil || setupState != "setup" {
		t.Fatalf("archived setup op=%q, want setup err=%v", setupState, err)
	}
}

func setStoreProjectArchived(t *testing.T, s *Store, projectID string, archived bool) {
	t.Helper()
	m := Mutation{Key: uuid.NewV4().String(), Method: "PATCH", Path: "/v1/projects/" + projectID, Hash: uuid.NewV4().String()}
	_, err := s.Apply(t.Context(), m, func(snap *Snapshot) (Result, *Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == projectID {
				snap.Projects[i].Archived = archived
				snap.Projects[i].Version++
				return Result{Status: 200, Body: []byte(`{}`)}, &Event{
					Action:    "project_updated",
					ProjectID: projectID,
					Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				}, nil
			}
		}
		return Result{}, nil, domain.Conflict("project not found")
	})
	if err != nil {
		t.Fatalf("set project archived=%v: %v", archived, err)
	}
}

func bindStoreTestProject(t *testing.T, s *Store, projectID, rootPath, commonDir string, limit int) {
	t.Helper()
	ver := strings.Repeat("a", 64)
	project, found, err := s.Project(t.Context(), projectID)
	if err != nil || !found {
		t.Fatalf("load scheduling fixture %s: %v", projectID, err)
	}
	var review *domain.ProfileRef
	if project.EffectiveReviewMode() == domain.ReviewModeRevmux {
		review = &domain.ProfileRef{Name: "revmux", Version: ver}
	}
	if _, err := s.CreateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: projectID,
	}, domain.ProjectACPBinding{
		ProjectID:             projectID,
		CanonicalRoot:         rootPath,
		RepoCommonDir:         commonDir,
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord", Version: ver},
		Developer:             domain.ProfileRef{Name: "dev", Version: ver},
		Review:                review,
		MaxConcurrentRequests: limit,
	}); err != nil {
		t.Fatalf("CreateProjectACPBinding(%s): %v", projectID, err)
	}
}

// TestClaimProjectWorkSharedGitCommonDirAcrossLinkedWorktreesAndWorkKinds
// verifies that linked Git worktrees pointing at the same Git common directory
// share one concurrency pool across static and bound projects, ACP turns,
// revmux reviews, and background operations, while independent repos stay
// parallel and concurrent claims never double-schedule the same request.
func TestClaimProjectWorkSharedGitCommonDirAcrossLinkedWorktreesAndWorkKinds(t *testing.T) {
	s := openTest(t)
	sharedCommon := t.TempDir() + "/shared.git"
	rootMain := t.TempDir() + "/main-checkout"
	rootLinked := t.TempDir() + "/linked-worktree"
	rootOther := t.TempDir() + "/other-repo"
	otherCommon := t.TempDir() + "/other.git"

	projStatic := addStoreProject(t, s, rootMain, domain.ReviewModeRevmux)
	projBound := addStoreProject(t, s, rootLinked, domain.ReviewModeRevmux)
	projOther := addStoreProject(t, s, rootOther, domain.ReviewModeCoordinator)
	bindStoreTestProject(t, s, projBound, rootLinked, sharedCommon, 2)
	bindStoreTestProject(t, s, projOther, rootOther, otherCommon, 1)

	limits := map[string]int{projStatic: 1, projBound: 2, projOther: 1}
	repoDirs := map[string]string{projStatic: sharedCommon, projBound: sharedCommon, projOther: otherCommon}
	wsDirs := map[string]string{rootMain: sharedCommon, rootLinked: sharedCommon, rootOther: otherCommon}
	optStatic := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: repoDirs, WorkspaceRepoDirs: wsDirs, ReviewMaxRounds: 3}
	optBound := ProjectWorkClaimOptions{MaxConcurrent: 2, ProjectLimits: limits, ProjectRepoDirs: repoDirs, WorkspaceRepoDirs: wsDirs, ReviewMaxRounds: 3}
	optOther := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: repoDirs, WorkspaceRepoDirs: wsDirs, ReviewMaxRounds: 3}

	reqStatic := createStoreRequest(t, s, projStatic, "Static repo work")
	reqBound1 := createStoreRequest(t, s, projBound, "Bound linked-wt work 1")
	reqBound2 := createStoreRequest(t, s, projBound, "Bound linked-wt work 2")
	reqOther := createStoreRequest(t, s, projOther, "Independent repo work")

	// 1. Static project holds an active ACP turn -> bound linked-worktree project MUST wait,
	//    while independent repo project claims in parallel.
	aStatic := mustClaimACPWork(t, s, projStatic, optStatic, reqStatic, domain.Coordinator)
	mustClaimNoWork(t, s, projBound, optBound, "linked worktree must not get a second slot while static main repo runs")
	aOther := mustClaimACPWork(t, s, projOther, optOther, reqOther, domain.Coordinator)
	if err := s.FinishACP(t.Context(), aOther, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), aStatic, ""); err != nil {
		t.Fatal(err)
	}

	// 2. Bound ACP turn also enforces strictest limit min(1,2)=1 across shared Git repo.
	aBound1 := mustClaimACPWork(t, s, projBound, optBound, reqBound1, domain.Coordinator)
	mustClaimNoWork(t, s, projBound, optBound, "strictest limit min(1,2)=1 blocks bound project 2nd slot")
	mustClaimNoWork(t, s, projStatic, optStatic, "shared Git repo blocks static project while bound project runs")
	if err := s.FinishACP(t.Context(), aBound1, ""); err != nil {
		t.Fatal(err)
	}
	aBound2 := mustClaimACPWork(t, s, projBound, optBound, reqBound2, domain.Coordinator)
	if err := s.FinishACP(t.Context(), aBound2, ""); err != nil {
		t.Fatal(err)
	}

	// 3. Archive static project -> bound project regains its full limit=2 across two distinct requests
	//    while concurrent goroutines never double-claim the same request or exceed limit=2.
	archiveStoreProject(t, s, projStatic)
	r1 := createStoreRequest(t, s, projBound, "Parallel after archive 1")
	r2 := createStoreRequest(t, s, projBound, "Parallel after archive 2")
	r3 := createStoreRequest(t, s, projBound, "Parallel after archive 3")
	var wg sync.WaitGroup
	claimedCh := make(chan string, 8)
	errCh := make(chan error, 8)
	for range 6 {
		wg.Go(func() {
			w, err := s.ClaimProjectWork(t.Context(), projBound, optBound)
			if err != nil {
				errCh <- err
				return
			}
			if w != nil && w.Assignment != nil {
				claimedCh <- w.Assignment.RequestID
			}
		})
	}
	wg.Wait()
	close(claimedCh)
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent ClaimProjectWork error: %v", err)
	}
	seen := make(map[string]int)
	for id := range claimedCh {
		seen[id]++
	}
	if len(seen) != 2 {
		t.Fatalf("expected exactly 2 distinct claimed requests at limit=2 (candidates %s,%s,%s), got %v", r1, r2, r3, seen)
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("request %s was claimed %d times concurrently", id, count)
		}
	}
}

// TestClaimProjectWorkPinnedActiveRepoSurvivesRootSwapWithoutMergingHistoricalRepos
// verifies that active ACP turns (both setup before workspace binding and bound
// running turns) and active revmux reviews continue to
// occupy their pinned Git common directory and enforce the strictest limit even
// after the project's root path is swapped to a new repository in the runtime
// snapshot, while independent repos stay parallel and historical completed work
// never permanently merges the old and new repositories.
func TestClaimProjectWorkPinnedActiveRepoSurvivesRootSwapWithoutMergingHistoricalRepos(t *testing.T) {
	s := openTest(t)
	sharedCommon := t.TempDir() + "/shared.git"
	newLinkedCommon := t.TempDir() + "/new-linked.git"
	otherCommon := t.TempDir() + "/other.git"
	rootMain := t.TempDir() + "/main"
	rootLinked := t.TempDir() + "/linked"
	rootOther := t.TempDir() + "/other"

	projMain := addStoreProject(t, s, rootMain, domain.ReviewModeRevmux)
	projLinked := addStoreProject(t, s, rootLinked, domain.ReviewModeRevmux)
	projOther := addStoreProject(t, s, rootOther, domain.ReviewModeCoordinator)
	bindStoreTestProject(t, s, projMain, rootMain, sharedCommon, 2)
	bindStoreTestProject(t, s, projOther, rootOther, otherCommon, 1)

	limits := map[string]int{projMain: 2, projLinked: 1, projOther: 1}
	initialRepoDirs := map[string]string{projMain: sharedCommon, projLinked: sharedCommon, projOther: otherCommon}
	initialWSDirs := map[string]string{rootMain: sharedCommon, rootLinked: sharedCommon, rootOther: otherCommon}
	swappedRepoDirs := map[string]string{projMain: sharedCommon, projLinked: newLinkedCommon, projOther: otherCommon}
	swappedWSDirs := map[string]string{rootMain: sharedCommon, rootLinked: newLinkedCommon, rootOther: otherCommon}

	optLinkedInitial := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: initialRepoDirs, WorkspaceRepoDirs: initialWSDirs, ReviewMaxRounds: 3}
	optMainSwapped := ProjectWorkClaimOptions{MaxConcurrent: 2, ProjectLimits: limits, ProjectRepoDirs: swappedRepoDirs, WorkspaceRepoDirs: swappedWSDirs, ReviewMaxRounds: 3}
	optLinkedSwapped := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: swappedRepoDirs, WorkspaceRepoDirs: swappedWSDirs, ReviewMaxRounds: 3}
	optOtherSwapped := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: swappedRepoDirs, WorkspaceRepoDirs: swappedWSDirs, ReviewMaxRounds: 3}

	// 1. Setup before request_workspaces exists: claim on linked while mapped to sharedCommon,
	//    then swap snapshot to newLinkedCommon -> projMain (limit 2) MUST still see active setup
	//    on sharedCommon and strictest limit min(2,1)=1; independent projOther still runs.
	rSetup := createStoreRequest(t, s, projLinked, "Setup before binding")
	rMain1 := createStoreRequest(t, s, projMain, "Main req 1")
	rOther := createStoreRequest(t, s, projOther, "Other repo req")

	aSetup := mustClaimACPWork(t, s, projLinked, optLinkedInitial, rSetup, domain.Coordinator)
	mustClaimNoWork(t, s, projMain, optMainSwapped, "active setup on sharedCommon must block main even after snapshot swap")
	aOther := mustClaimACPWork(t, s, projOther, optOtherSwapped, rOther, domain.Coordinator)
	if err := s.FinishACP(t.Context(), aOther, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseACPSetup(t.Context(), aSetup, "", ACPTurnStart{}); err != nil {
		t.Fatal(err)
	}

	// 2. Active bound ACP turn (request_workspaces pinned to sharedCommon) survives snapshot swap.
	if _, _, err := s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID: rSetup, ProjectRoot: rootLinked, RepoCommonDir: sharedCommon,
		BaseRevision: strings.Repeat("a", 40), Branch: RequestWorkspaceBranchPrefix + rSetup,
		WorktreePath: t.TempDir() + "/wt-" + rSetup,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), rSetup, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "1", GitFileDev: "1", GitFileIno: "2",
		AdminGitDir: t.TempDir() + "/admin-" + rSetup, AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	aBound := mustClaimACPWork(t, s, projLinked, optLinkedSwapped, rSetup, domain.Coordinator)
	if err := s.StartACPPrompt(t.Context(), aBound, "sess-linked", "pk"); err != nil {
		t.Fatal(err)
	}
	mustClaimNoWork(t, s, projMain, optMainSwapped, "active running ACP pinned to sharedCommon must block main after snapshot swap")

	// 3. Active revmux review on rSetup (pinned to sharedCommon) also blocks main after snapshot swap.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: rSetup, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	queueReadyReview(t, s, rSetup, strings.Repeat("b", 40))
	if err := s.FinishACP(t.Context(), aBound, ""); err != nil {
		t.Fatal(err)
	}
	revClaim := mustClaimReviewWork(t, s, projLinked, optLinkedSwapped, rSetup)
	mustClaimNoWork(t, s, projMain, optMainSwapped, "active revmux review pinned to sharedCommon must block main after snapshot swap")
	if _, err := s.FinishReview(t.Context(), revClaim, ReviewFinish{
		State:      domain.RequestReviewPassed,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
	}, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: rSetup, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{
		Revision: strings.Repeat("b", 40), Verification: "verified", Summary: "completed on old repo",
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Once old work on sharedCommon is completed, historical request_workspaces
	//    MUST NOT merge newLinkedCommon with sharedCommon:
	//    projMain regains full limit=2 AND projLinked claims newLinkedCommon in parallel.
	rMain2 := createStoreRequest(t, s, projMain, "Main req 2")
	rNewLinked := createStoreRequest(t, s, projLinked, "New independent linked repo req")
	aMain1 := mustClaimACPWork(t, s, projMain, optMainSwapped, rMain1, domain.Coordinator)
	aMain2 := mustClaimACPWork(t, s, projMain, optMainSwapped, rMain2, domain.Coordinator)
	aNewLinked := mustClaimACPWork(t, s, projLinked, optLinkedSwapped, rNewLinked, domain.Coordinator)
	for _, a := range []*ACPAssignment{aMain1, aMain2, aNewLinked} {
		if err := s.FinishACP(t.Context(), a, ""); err != nil {
			t.Fatal(err)
		}
	}
}

func updateStoreProjectRoot(t *testing.T, s *Store, projectID, newRoot string) {
	t.Helper()
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == projectID {
				snap.Projects[i].RootPath = newRoot
				snap.Projects[i].Version++
			}
		}
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{
			Action: "project.edit", ProjectID: projectID, Timestamp: "2026-12-23T00:00:00Z", Changes: []Change{},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func mustClaimStaleRepo(t *testing.T, s *Store, projectID string, opts ProjectWorkClaimOptions, label string) {
	t.Helper()
	w, err := s.ClaimProjectWork(t.Context(), projectID, opts)
	if !errors.Is(err, ErrClaimRepoStateStale) || w != nil {
		t.Fatalf("%s: expected ErrClaimRepoStateStale and nil work, got w=%+v err=%v", label, w, err)
	}
}

func TestClaimProjectWorkVerifyRepoSnapshotPreventsStaleIDAndBindingFallback(t *testing.T) {
	s := openTest(t)
	base := t.TempDir()
	rootA := base + "/repoA"
	linkedA := base + "/linkedA"
	rootB := base + "/repoB"
	rootB2 := base + "/repoB2"
	rootHung := base + "/hung"
	commonA := base + "/repoA.git"
	commonB := base + "/repoB.git"
	commonB2 := base + "/repoB2.git"

	projA := addStoreProject(t, s, rootA, domain.ReviewModeCoordinator)
	projB := addStoreProject(t, s, rootB, domain.ReviewModeCoordinator)
	rA1 := createStoreRequest(t, s, projA, "A1")
	rA2 := createStoreRequest(t, s, projA, "A2")

	baseOpts := ProjectWorkClaimOptions{
		MaxConcurrent:      2,
		ProjectLimits:      map[string]int{projA: 2, projB: 1},
		ProjectRepoDirs:    map[string]string{projA: commonA, projB: commonB},
		WorkspaceRepoDirs:  map[string]string{rootA: commonA, rootB: commonB},
		VerifyRepoSnapshot: true,
		VerifiedProjectRepos: map[string]VerifiedProjectRepo{
			projA: {RootPath: rootA, CommonDir: commonA},
			projB: {RootPath: rootB, CommonDir: commonB},
		},
	}

	// Claim A1 normally.
	a1 := mustClaimACPWork(t, s, projA, baseOpts, rA1, domain.Coordinator)

	// 1. Move B.root_path from rootB -> linkedA while opts still carry stale (B, rootB -> commonB)
	//    and stale ProjectRepoDirs[B] = commonB. Must NOT map linkedA -> commonB by ID; must return ErrClaimRepoStateStale.
	updateStoreProjectRoot(t, s, projB, linkedA)
	mustClaimStaleRepo(t, s, projA, baseOpts, "stale root_path change on static B")

	// Also ensure an archived foreign project's durable binding at linkedA (reused path!)
	// does NOT populate wsToRepo[linkedA] or mask B's unverified root change.
	projArchivedD := addStoreProject(t, s, linkedA+"-tmp", domain.ReviewModeCoordinator)
	updateStoreProjectRoot(t, s, projB, rootB)
	updateStoreProjectRoot(t, s, projArchivedD, linkedA)
	bindStoreTestProject(t, s, projArchivedD, linkedA, base+"/oldD.git", 1)
	archiveStoreProject(t, s, projArchivedD)
	updateStoreProjectRoot(t, s, projArchivedD, linkedA+"-archived")
	updateStoreProjectRoot(t, s, projB, linkedA)
	mustClaimStaleRepo(t, s, projA, baseOpts, "archived foreign binding at reused linkedA path must not satisfy verification")

	// Also ensure a stale durable binding (canonical_root=rootB != live linkedA2 after PATCH) does NOT poison linkedA2.
	linkedA2 := base + "/linkedA2"
	projBoundB := addStoreProject(t, s, rootB, domain.ReviewModeCoordinator)
	bindStoreTestProject(t, s, projBoundB, rootB, commonB, 1)
	updateStoreProjectRoot(t, s, projBoundB, linkedA2)
	archiveStoreProject(t, s, projB)
	boundStaleOpts := baseOpts
	boundStaleOpts.ProjectLimits = map[string]int{projA: 2, projBoundB: 1}
	boundStaleOpts.ProjectRepoDirs = map[string]string{projA: commonA, projBoundB: commonB}
	boundStaleOpts.VerifiedProjectRepos = map[string]VerifiedProjectRepo{
		projA:      {RootPath: rootA, CommonDir: commonA},
		projBoundB: {RootPath: rootB, CommonDir: commonB},
	}
	mustClaimStaleRepo(t, s, projA, boundStaleOpts, "stale durable binding canonical_root mismatch")
	archiveStoreProject(t, s, projBoundB)

	// Unarchive projB at linkedA for remaining assertions.
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == projB {
				snap.Projects[i].Archived = false
				snap.Projects[i].Version++
			}
		}
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{
			Action: "project.unarchive", ProjectID: projB, Timestamp: "2026-12-23T00:01:00Z", Changes: []Change{},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Once linkedA is verified as commonA, A2 waits cleanly (nil, nil) without stale error.
	verifiedOpts := baseOpts
	verifiedOpts.WorkspaceRepoDirs = map[string]string{rootA: commonA, rootB: commonB, linkedA: commonA}
	verifiedOpts.VerifiedProjectRepos = map[string]VerifiedProjectRepo{
		projA: {RootPath: rootA, CommonDir: commonA},
		projB: {RootPath: linkedA, CommonDir: commonA},
	}
	mustClaimNoWork(t, s, projA, verifiedOpts, "verified linkedA enforces shared limit=1")

	// 3. Seed an unpinned open request on B in linkedA, then move B.root_path to rootB2.
	//    Missing WorkspaceRepoDirs[linkedA] triggers ErrClaimRepoStateStale; providing separate maps
	//    (B -> rootB2/commonB2, WorkspaceRepoDirs[linkedA] -> commonA) enforces shared limit=1.
	_ = createStoreRequest(t, s, projB, "Unpinned B queue in linkedA")
	updateStoreProjectRoot(t, s, projB, rootB2)
	missingOldWS := baseOpts
	missingOldWS.WorkspaceRepoDirs = map[string]string{rootA: commonA, rootB2: commonB2}
	missingOldWS.VerifiedProjectRepos = map[string]VerifiedProjectRepo{
		projA: {RootPath: rootA, CommonDir: commonA},
		projB: {RootPath: rootB2, CommonDir: commonB2},
	}
	mustClaimStaleRepo(t, s, projA, missingOldWS, "missing unpinned open queue workspace map")

	separateMaps := missingOldWS
	separateMaps.WorkspaceRepoDirs = map[string]string{rootA: commonA, rootB2: commonB2, linkedA: commonA}
	mustClaimNoWork(t, s, projA, separateMaps, "separate WorkspaceRepoDirs enforces limit from unpinned open queue")

	// 4. New stricter project D on rootHung: unverified triggers ErrClaimRepoStateStale,
	//    while a worktree check scoped to A proves disjointness and avoids stalling A.
	archiveStoreProject(t, s, projB)
	projHung := addStoreProject(t, s, rootHung, domain.ReviewModeCoordinator)
	hungOpts := baseOpts
	hungOpts.ProjectLimits = map[string]int{projA: 2, projHung: 1}
	hungOpts.WorkspaceRepoDirs = map[string]string{rootA: commonA}
	hungOpts.VerifiedProjectRepos = map[string]VerifiedProjectRepo{
		projA: {RootPath: rootA, CommonDir: commonA},
	}
	mustClaimStaleRepo(t, s, projA, hungOpts, "new unverified stricter project")

	hungOpts.CheckedUnresolvedRoots = map[string]bool{rootHung: true}
	mustClaimNoWork(t, s, projA, hungOpts, "failed inspection alone cannot prove disjointness")
	hungOpts.DisjointRootsByRepo = map[string]map[string]bool{commonA: {rootHung: true}}
	a2 := mustClaimACPWork(t, s, projA, hungOpts, rA2, domain.Coordinator)

	// 5. Tighter durable binding limit (1) overrides looser stale opts.MaxConcurrent/ProjectLimits (2).
	bindStoreTestProject(t, s, projA, rootA, commonA, 1)
	if err := s.FinishACP(t.Context(), a2, ""); err != nil {
		t.Fatal(err)
	}
	rA3 := createStoreRequest(t, s, projA, "A3 blocked by tighter binding limit=1")
	_ = rA3
	mustClaimNoWork(t, s, projA, hungOpts, "tighter durable binding max_concurrent_requests=1 enforced inside tx")

	if err := s.FinishACP(t.Context(), a1, ""); err != nil {
		t.Fatal(err)
	}
}

func TestClaimProjectWorkCheckSnapshotFreshAbortsAfterSQLiteWait(t *testing.T) {
	s := openTest(t)
	base := t.TempDir()
	rootA := base + "/repoA"
	commonA := base + "/repoA.git"
	projA := addStoreProject(t, s, rootA, domain.ReviewModeCoordinator)
	rA1 := createStoreRequest(t, s, projA, "A1")
	rA2 := createStoreRequest(t, s, projA, "A2")

	var fresh atomic.Bool
	fresh.Store(true)
	opts := ProjectWorkClaimOptions{
		MaxConcurrent:      2,
		ProjectLimits:      map[string]int{projA: 2},
		WorkspaceRepoDirs:  map[string]string{rootA: commonA},
		VerifyRepoSnapshot: true,
		VerifiedProjectRepos: map[string]VerifiedProjectRepo{
			projA: {RootPath: rootA, CommonDir: commonA},
		},
		CheckSnapshotFresh: fresh.Load,
	}
	a1 := mustClaimACPWork(t, s, projA, opts, rA1, domain.Coordinator)

	// Hold an exclusive SQLite write transaction so ClaimProjectWork must wait on SQLite,
	// then flip CheckSnapshotFresh to false before releasing the lock (simulating a snapshot
	// generation advance between the last snapshot read and SQLite tx acquisition).
	txEntered := make(chan struct{})
	releaseTx := make(chan struct{})
	applyDone := make(chan error, 1)
	go func() {
		_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(_ *Snapshot) (Result, *Event, error) {
			close(txEntered)
			<-releaseTx
			return Result{Status: 200, Body: []byte(`{}`)}, &Event{
				Action: "noop.hold", ProjectID: projA, Timestamp: "2026-12-23T01:25:00Z", Changes: []Change{},
			}, nil
		})
		applyDone <- err
	}()
	<-txEntered

	type claimRes struct {
		work *ClaimedProjectWork
		err  error
	}
	claimDone := make(chan claimRes, 1)
	go func() {
		w, err := s.ClaimProjectWork(t.Context(), projA, opts)
		claimDone <- claimRes{work: w, err: err}
	}()
	// Give ClaimProjectWork time to enter BeginTx and block waiting on SQLite.
	time.Sleep(40 * time.Millisecond)
	fresh.Store(false)
	close(releaseTx)

	if err := <-applyDone; err != nil {
		t.Fatalf("holding Apply failed: %v", err)
	}
	got := <-claimDone
	if !errors.Is(got.err, ErrClaimRepoStateStale) || got.work != nil {
		t.Fatalf("expected ErrClaimRepoStateStale after SQLite wait when snapshot generation advanced, got work=%+v err=%v", got.work, got.err)
	}
	turnsA2, err := s.ListACPTurns(t.Context(), ACPTurnFilter{RequestID: rA2})
	if err != nil || len(turnsA2) != 0 {
		t.Fatalf("expected 0 acp_turns rows for aborted claim of rA2, got len=%d err=%v", len(turnsA2), err)
	}

	// Once fresh again, A2 claims cleanly.
	fresh.Store(true)
	a2 := mustClaimACPWork(t, s, projA, opts, rA2, domain.Coordinator)
	for _, a := range []*ACPAssignment{a1, a2} {
		if err := s.FinishACP(t.Context(), a, ""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClaimProjectWorkPinnedQueueNeedsItsOwnPeerCheck(t *testing.T) {
	s := openTest(t)
	x, y, linked := t.TempDir(), t.TempDir(), t.TempDir()
	a := addStoreProject(t, s, x, domain.ReviewModeCoordinator)
	first := startRequestWithReadyWorkspace(t, s, a, x, "old X1")
	second := startRequestWithReadyWorkspace(t, s, a, x, "old X2")
	moveStoreProjectRoot(t, s, a, y)
	independent := startRequestWithReadyWorkspace(t, s, a, y, "new Y")
	b := addStoreProject(t, s, linked, domain.ReviewModeCoordinator)
	opts := ProjectWorkClaimOptions{MaxConcurrent: 2, ProjectLimits: map[string]int{a: 2, b: 1}, VerifyRepoSnapshot: true,
		WorkspaceRepoDirs:      map[string]string{y: y + "/.git"},
		CheckedUnresolvedRoots: map[string]bool{x: true, linked: true},
	}
	a1 := mustClaimACPWork(t, s, a, opts, first, domain.Coordinator)
	opts.DisjointRootsByRepo = map[string]map[string]bool{y + "/.git": {linked: true, x: true}}
	// Only Y could be inspected. Never infer that B is also independent of X.
	mustClaimACPWork(t, s, a, opts, independent, domain.Coordinator)
	if err := s.FinishACP(t.Context(), a1, ""); err != nil {
		t.Fatal(err)
	}
	mustClaimACPWork(t, s, a, opts, second, domain.Coordinator)
}

func TestClaimProjectWorkUnsupportedPeerDoesNotLimitFormerRepo(t *testing.T) {
	for _, kind := range []string{"pinned", "unpinned"} {
		t.Run(kind, func(t *testing.T) {
			s := openTest(t)
			x, y := t.TempDir(), t.TempDir()
			b := addStoreProject(t, s, x, domain.ReviewModeCoordinator)
			var peer string
			if kind == "pinned" {
				peer = startRequestWithReadyWorkspace(t, s, b, x, "B on X")
			} else {
				peer = createStoreRequest(t, s, b, "B on X")
			}
			moveStoreProjectRoot(t, s, b, y)
			a := addStoreProject(t, s, x, domain.ReviewModeCoordinator)
			first := createStoreRequest(t, s, a, "A1")
			second := createStoreRequest(t, s, a, "A2")
			opts := ProjectWorkClaimOptions{
				MaxConcurrent: 2, ProjectLimits: map[string]int{a: 2, b: 1},
				WorkspaceRepoDirs: map[string]string{x: x + "/.git", y: y + "/.git"},
			}
			mustClaimACPWork(t, s, a, opts, first, domain.Coordinator)
			mustClaimNoWork(t, s, a, opts, "supported B still limits X")
			setStoreRequestProtocol(t, s, peer, "future_v99")
			_, _, _, extra, err := s.ListProjectOpenWorkspaces(t.Context(), a, opts, nil)
			if err != nil || len(extra) != 0 {
				t.Errorf("unsupported B still needs workspace inspection: %v err=%v", extra, err)
			}
			mustClaimACPWork(t, s, a, opts, second, domain.Coordinator)
		})
	}
}

func setStoreRequestProtocol(t *testing.T, s *Store, reqID, protocol string) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(),
		"UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?", protocol, reqID); err != nil {
		t.Fatal(err)
	}
}

func assertUnknownProtocolOnlyIdle(t *testing.T, b *reviewStoreBoard, opt1 ProjectWorkClaimOptions) {
	t.Helper()
	_, openWS, _, _, err := b.s.ListProjectOpenWorkspaces(t.Context(), b.projectID, opt1, nil)
	if err != nil || len(openWS) != 0 {
		t.Fatalf("unknown-protocol requests must not appear in open workspaces: ws=%v err=%v", openWS, err)
	}
	mustClaimNoWork(t, b.s, b.projectID, opt1, "only unknown-protocol requests")
	if a, err := b.s.ClaimACPWithProfile(t.Context(), b.projectID, nil); err != nil || a != nil {
		t.Fatalf("ClaimACPWithProfile claimed unknown protocol: %+v err=%v", a, err)
	}
	if rv, err := b.s.ClaimReview(t.Context(), b.projectID, 3); err != nil || rv != nil {
		t.Fatalf("ClaimReview claimed unknown protocol: %+v err=%v", rv, err)
	}
}

func mustQueueRequestReviewWithClaim(t *testing.T, b *reviewStoreBoard, reqID, claim, revSHA, cardVer string) {
	t.Helper()
	if _, err := b.s.MutateRequestVerified(t.Context(), RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "request-review", Claim: claim,
	}, uuid.NewV4().String(), RequestInput{
		Revision: revSHA, Verification: "verified", CardVersions: []string{cardVer},
	}, &RequestCommitGuard{
		ReviewPolicy: &ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3},
	}); err != nil {
		t.Fatal(err)
	}
}

func assertClaimACPWithProfileResult(t *testing.T, s *Store, projectID, wantReq, wantPart, wantProto string) *ACPAssignment {
	t.Helper()
	a, err := s.ClaimACPWithProfile(t.Context(), projectID, nil)
	if err != nil || a == nil || a.RequestID != wantReq || a.Participant != wantPart || a.ProtocolVersion != wantProto {
		t.Fatalf("ClaimACPWithProfile got %+v err=%v, want (%s, %s, proto=%q)", a, err, wantReq, wantPart, wantProto)
	}
	return a
}

func TestClaimProjectWorkMixedProtocolQueueAndUnknownProtocolIsolation(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	opt1 := ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 3}
	revSHA := strings.Repeat("9", 40)

	// 1. Unknown-protocol requests placed FIRST in queue (both ACP and pending review).
	reqUnkACP := b.startWithReadyWorkspace()
	setStoreRequestProtocol(t, b.s, reqUnkACP, "future_v99")
	reqUnkRev := b.startWithReadyWorkspace()
	_, _ = b.queuePendingReviewForRequest(reqUnkRev, revSHA)
	setStoreRequestProtocol(t, b.s, reqUnkRev, "future_v99")
	assertUnknownProtocolOnlyIdle(t, b, opt1)

	// 2. Legacy and review_flow_v1 requests behind unknown-protocol requests are claimed with accurate ProtocolVersion.
	reqLeg := b.startWithReadyWorkspace()
	setStoreRequestProtocol(t, b.s, reqLeg, domain.RequestProtocolLegacy)
	reqRF := b.startReviewFlowWithReadyWorkspace()

	aLeg := mustClaimACPWork(t, b.s, b.projectID, opt1, reqLeg, domain.Coordinator)
	if aLeg.ProtocolVersion != domain.RequestProtocolLegacy {
		t.Fatalf("legacy claim ProtocolVersion=%q, want empty", aLeg.ProtocolVersion)
	}
	var legCard domain.RequestCard
	mustStartAndFinishACP(t, b.s, aLeg, "s-leg", func() { legCard = b.addCard(reqLeg, "legacy card") })

	aRF := mustClaimACPWork(t, b.s, b.projectID, opt1, reqRF, domain.Coordinator)
	if aRF.ProtocolVersion != domain.RequestProtocolReviewFlow {
		t.Fatalf("review_flow claim ProtocolVersion=%q, want %q", aRF.ProtocolVersion, domain.RequestProtocolReviewFlow)
	}
	var rfCard domain.RequestCard
	mustStartAndFinishACP(t, b.s, aRF, "s-rf", func() { rfCard = b.addCard(reqRF, "rf card") })

	devLeg := assertClaimACPWithProfileResult(t, b.s, b.projectID, reqLeg, legCard.ID, domain.RequestProtocolLegacy)
	mustStartAndFinishACP(t, b.s, devLeg, "s-dev-leg", func() {
		b.mutate(reqLeg, legCard.ID, legCard.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.mutate(reqLeg, legCard.ID, legCard.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: revSHA})
	})

	// Pre-launch recheck: protocol becoming unknown before StartACPPromptWithMeta returns ErrACPNoLongerReady.
	devRF := assertClaimACPWithProfileResult(t, b.s, b.projectID, reqRF, rfCard.ID, domain.RequestProtocolReviewFlow)
	setStoreRequestProtocol(t, b.s, reqRF, "future_v99")
	if err := b.s.StartACPPromptWithMeta(t.Context(), devRF, "s-dev-rf", "pk", ACPTurnStart{}); !errors.Is(err, ErrACPNoLongerReady) {
		t.Fatalf("expected ErrACPNoLongerReady when protocol becomes unsupported before prompt, got %v", err)
	}
	if err := b.s.ReleaseACPSetup(t.Context(), devRF, "pk", ACPTurnStart{}); err != nil {
		t.Fatal(err)
	}
	setStoreRequestProtocol(t, b.s, reqRF, domain.RequestProtocolReviewFlow)

	// Legacy pending review claimed by ClaimReview while skipping reqUnkRev.
	aLegCoord := mustClaimACPWork(t, b.s, b.projectID, opt1, reqLeg, domain.Coordinator)
	mustStartAndFinishACP(t, b.s, aLegCoord, "s-leg-2", func() {
		b.mutate(reqLeg, domain.Coordinator, legCard.ID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "leg done"})
		mustQueueRequestReviewWithClaim(t, b, reqLeg, aLegCoord.Claim, revSHA, legCard.ID+"@4")
	})
	claimedLegRV, err := b.s.ClaimReview(t.Context(), b.projectID, 3)
	if err != nil || claimedLegRV == nil || claimedLegRV.Review.RequestID != reqLeg {
		t.Fatalf("ClaimReview must skip unknown-protocol review and claim legacy review, got %+v err=%v", claimedLegRV, err)
	}
	zero := 0
	if _, err := b.s.FinishReview(t.Context(), claimedLegRV, ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources(),
	}, 3); err != nil {
		t.Fatal(err)
	}

	devRF2 := mustClaimACPWork(t, b.s, b.projectID, opt1, reqRF, rfCard.ID)
	mustStartAndFinishACP(t, b.s, devRF2, "s-dev-rf-2", func() {
		b.mutate(reqRF, rfCard.ID, rfCard.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.mutate(reqRF, rfCard.ID, rfCard.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: revSHA})
	})
	aLegClose := mustClaimACPWork(t, b.s, b.projectID, opt1, reqLeg, domain.Coordinator)
	mustStartAndFinishACP(t, b.s, aLegClose, "s-leg-3", func() {
		b.mutate(reqLeg, domain.Coordinator, "", "close", RequestInput{Revision: revSHA, Verification: "verified", Summary: "s"})
	})
	coordRF2 := mustClaimACPWork(t, b.s, b.projectID, opt1, reqRF, domain.Coordinator)
	mustStartAndFinishACP(t, b.s, coordRF2, "s-coord-rf-2", func() {
		b.mutate(reqRF, domain.Coordinator, rfCard.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accepted"})
		mustQueueRequestReviewWithClaim(t, b, reqRF, coordRF2.Claim, revSHA, rfCard.ID+"@4")
	})

	claimedRV := mustClaimReviewWork(t, b.s, b.projectID, opt1, reqRF)
	if claimedRV.Review.RequestID != reqRF {
		t.Fatalf("unexpected claimed review: %+v", claimedRV)
	}
	histUnk, err := b.s.ListRequestReviews(t.Context(), reqUnkRev)
	if err != nil || len(histUnk) != 1 || histUnk[0].State != domain.RequestReviewPending {
		t.Fatalf("unknown-protocol pending review was mutated: %+v err=%v", histUnk, err)
	}
}

func TestFinishReviewRejectsUnknownProtocolForAllOutcomes(t *testing.T) {
	exit0 := 0
	exit1 := 1
	outcomes := []struct {
		name   string
		finish ReviewFinish
	}{
		{"failed", ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1}},
		{"degraded", ReviewFinish{State: domain.RequestReviewDegraded, ExitCode: &exit1, Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"s2"}}}},
		{"error", ReviewFinish{State: domain.RequestReviewError, StopReason: "boom"}},
		{"interrupted", ReviewFinish{State: domain.RequestReviewInterrupted, StopReason: "interrupted"}},
		{"malformed_passed", ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &exit0, GatePassed: false, GatingCount: 1}},
		{"clean_passed", ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &exit0, GatePassed: true, Sources: cleanSources()}},
	}
	for _, tc := range outcomes {
		t.Run(tc.name, func(t *testing.T) {
			b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
			reqID := b.startWithReadyWorkspace()
			card := mustAddCardJSON(t, b, reqID, "Card 1")
			mustConsumeCoordinatorWake(t, b.s, reqID)

			sha := strings.Repeat("a", 40)
			b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
			b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha})
			b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{
				State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accepted",
			})
			mustRequestReview(t, b, reqID, sha, "verified", "", []string{card.ID + "@4"})

			claimed, err := b.s.ClaimReview(t.Context(), b.projectID, 3)
			if err != nil || claimed == nil {
				t.Fatalf("ClaimReview: %+v err=%v", claimed, err)
			}

			var beforePhase string
			var beforeWake int64
			if err := b.s.db.QueryRowContext(t.Context(), "SELECT phase, wake FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&beforePhase, &beforeWake); err != nil {
				t.Fatal(err)
			}
			var beforeMsgs int
			if err := b.s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_channel WHERE request_id=?", reqID).Scan(&beforeMsgs); err != nil {
				t.Fatal(err)
			}

			// Mutate protocol to unsupported after claim.
			setStoreRequestProtocol(t, b.s, reqID, "future_v99")

			_, err = b.s.FinishReview(t.Context(), claimed, tc.finish, 3)
			var derr *domain.Error
			if !errors.As(err, &derr) || derr.Code != "conflict" {
				t.Fatalf("FinishReview(%s) expected conflict on unknown protocol, got %v", tc.name, err)
			}

			// Review must stay running with no coordinator assignment or channel mutations.
			var rvState, rvClaim string
			if err := b.s.db.QueryRowContext(t.Context(), "SELECT state, claim FROM request_reviews WHERE id=?", claimed.Review.ID).Scan(&rvState, &rvClaim); err != nil {
				t.Fatal(err)
			}
			if rvState != string(domain.RequestReviewRunning) || rvClaim != claimed.Claim {
				t.Fatalf("review row mutated on rejected FinishReview: state=%q claim=%q", rvState, rvClaim)
			}
			var afterPhase string
			var afterWake int64
			if err := b.s.db.QueryRowContext(t.Context(), "SELECT phase, wake FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&afterPhase, &afterWake); err != nil {
				t.Fatal(err)
			}
			if afterPhase != beforePhase || afterWake != beforeWake {
				t.Fatalf("coordinator assignment mutated: (%s,%d) -> (%s,%d)", beforePhase, beforeWake, afterPhase, afterWake)
			}
			var afterMsgs int
			if err := b.s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_channel WHERE request_id=?", reqID).Scan(&afterMsgs); err != nil {
				t.Fatal(err)
			}
			if afterMsgs != beforeMsgs {
				t.Fatalf("channel messages mutated: %d -> %d", beforeMsgs, afterMsgs)
			}
		})
	}
}

func TestHandoffRecoveryDoesNotUnblockBlockedCoordinator(t *testing.T) {
	f := newHandoffFactFixture(t)
	mustExecStore(t, f.s, "UPDATE acp_assignments SET phase='blocked',directed=0 WHERE request_id=? AND participant=?", f.requestID, domain.Coordinator)
	coordWake, coordConsumed, _, _ := handoffFactAssignmentState(t, f.s, f.requestID, domain.Coordinator)
	devWake, devConsumed, devDirected, _ := handoffFactAssignmentState(t, f.s, f.requestID, f.cardID)
	handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
	assertHandoffFactRecorded(t, f)
	assertNoHandoffFactSideEffects(t, f.s, f.requestID)
	cw, cc, cd, cphase := handoffFactAssignmentState(t, f.s, f.requestID, domain.Coordinator)
	if cw != coordWake || cc != coordConsumed || !cd || cphase != "blocked" {
		t.Fatalf("blocked coordinator = wake=%d consumed=%d directed=%v phase=%q, want (%d,%d,true,blocked)",
			cw, cc, cd, cphase, coordWake, coordConsumed)
	}
	dw, dc, dd, dphase := handoffFactAssignmentState(t, f.s, f.requestID, f.cardID)
	if dw != devWake || dc != devConsumed || dd != devDirected || dphase != "idle" {
		t.Fatalf("developer assignment = (%d,%d,directed=%v,phase=%q), want (%d,%d,%v,idle)",
			dw, dc, dd, dphase, devWake, devConsumed, devDirected)
	}
}
