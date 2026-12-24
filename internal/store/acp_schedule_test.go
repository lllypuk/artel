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
		snap.Queues[p.ID] = []string{}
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
		ProjectID: projectID, Goal: goal,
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
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "checked"})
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
	b.mutate(r1, domain.Coordinator, c1.ID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"})
	b.mutate(r1, domain.Coordinator, c2.ID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"})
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

func coordinatorWakeCount(t *testing.T, s *Store, reqID string) int {
	t.Helper()
	var wake int
	if err := s.db.QueryRowContext(t.Context(), "SELECT wake FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&wake); err != nil {
		t.Fatal(err)
	}
	return wake
}

func finishUnlinkedTurn(t *testing.T, s *Store, turn *ACPAssignment, sess string) {
	t.Helper()
	mustStartAndFinishACP(t, s, turn, sess, func() {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: turn.RequestID, Actor: domain.Coordinator, Action: "message", Claim: turn.Claim}, uuid.NewV4().String(), RequestInput{
			Recipient: domain.RequestOwner, Text: "unlinked done",
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestClaimProjectWorkEpicGoalGatingLimitsAndEpicKeyIsolation(t *testing.T) {
	s := openTest(t)
	projA := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	projB := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)

	// Two explicitly linked requests on one epic goal, one epic_key-only request,
	// one ordinary v3 request, and one request in another project.
	req1, req2, view := createLinkedPair(t, s, projA)
	epicOnlyRes, err := s.MutateRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: projA, Goal: "Epic key channel only", EpicKey: "epic-approval-1a",
	})
	if err != nil {
		t.Fatal(err)
	}
	var epicOnly domain.Request
	if err := json.Unmarshal(epicOnlyRes.Body, &epicOnly); err != nil {
		t.Fatal(err)
	}
	plainReq := createStoreRequest(t, s, projA, "Ordinary v3 request")
	otherProjReq := createStoreRequest(t, s, projB, "Other project request")

	// Even a directed owner message on unapproved req1 must not bypass approval.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: domain.RequestOwner, Action: "message"}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "nudge before approval",
	}); err != nil {
		t.Fatal(err)
	}

	opt2 := ProjectWorkClaimOptions{MaxConcurrent: 2}
	// Unapproved req1 and req2 must not occupy slots; epic_key-only and plain v3 are served.
	w1 := mustClaimACPWork(t, s, projA, opt2, epicOnly.ID, domain.Coordinator)
	w2 := mustClaimACPWork(t, s, projA, opt2, plainReq, domain.Coordinator)
	if w1.ApprovedGoalID != "" || w1.ApprovedGoalVersion != 0 || w2.ApprovedGoalID != "" || w2.ApprovedGoalVersion != 0 {
		t.Fatalf("unlinked claims must not carry epic goal binding: %+v %+v", w1, w2)
	}
	finishUnlinkedTurn(t, s, mustClaimACPWork(t, s, projB, opt2, otherProjReq, domain.Coordinator), "sb")
	finishUnlinkedTurn(t, s, w1, "su1")
	finishUnlinkedTurn(t, s, w2, "su2")
	mustClaimNoWork(t, s, projA, opt2, "unapproved linked requests must not be claimed")

	// Verify fresh linked requests do not receive spurious extra wakes upon v1 approval.
	wake1Before, wake2Before := coordinatorWakeCount(t, s, req1), coordinatorWakeCount(t, s, req2)
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: projA, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})
	if coordinatorWakeCount(t, s, req1) != wake1Before || coordinatorWakeCount(t, s, req2) != wake2Before {
		t.Fatalf("approval added redundant wakes to fresh requests")
	}

	// Limit 1 admits only one linked request; limit 2 admits the second concurrently.
	opt1 := ProjectWorkClaimOptions{MaxConcurrent: 1}
	c1 := mustClaimACPWork(t, s, projA, opt1, req1, domain.Coordinator)
	if c1.ApprovedGoalID != view.Goal.ID || c1.ApprovedGoalVersion != 1 {
		t.Fatalf("expected goal v1 binding on req1 claim, got %+v", c1)
	}
	mustClaimNoWork(t, s, projA, opt1, "limit 1 must hold req2 while req1 holds slot")

	c2 := mustClaimACPWork(t, s, projA, opt2, req2, domain.Coordinator)
	if c2.ApprovedGoalID != view.Goal.ID || c2.ApprovedGoalVersion != 1 {
		t.Fatalf("expected goal v1 binding on req2 claim, got %+v", c2)
	}
	mustClaimNoWork(t, s, projA, opt2, "both slots now occupied")
}

func mustCreateManagedBrief(t *testing.T, s *Store, projectID, brief string) domain.EpicGoal {
	t.Helper()
	res, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{
		ProjectID: projectID, Brief: brief,
	})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(res.Body, &goal); err != nil {
		t.Fatal(err)
	}
	return goal
}

func mustClaimResearchWork(t *testing.T, s *Store, projectID string, opts ProjectWorkClaimOptions, wantGoalID string) *ClaimedEpicResearch {
	t.Helper()
	w, err := s.ClaimProjectWork(t.Context(), projectID, opts)
	if err != nil {
		t.Fatalf("ClaimProjectWork: %v", err)
	}
	if w == nil || w.Research == nil || w.Assignment != nil || w.Review != nil {
		t.Fatalf("expected research claim for goal %s, got %+v", wantGoalID, w)
	}
	if w.Research.GoalID != wantGoalID {
		t.Fatalf("expected research for goal %s, got %+v", wantGoalID, w.Research)
	}
	return w.Research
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

func raceTwoResearchClaims(t *testing.T, s *Store, proj string) *ClaimedEpicResearch {
	t.Helper()
	var wg sync.WaitGroup
	var results [2]*ClaimedProjectWork
	var errs [2]error
	start := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			<-start
			results[i], errs[i] = s.ClaimProjectWork(t.Context(), proj, ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true})
		})
	}
	close(start)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent claim errors: %v", errs)
	}
	winner := results[0]
	if winner == nil {
		winner = results[1]
	} else if results[1] != nil {
		t.Fatalf("both concurrent callers claimed same research: %+v %+v", results[0], results[1])
	}
	if winner == nil || winner.Research == nil || winner.Research.Claim == "" {
		t.Fatalf("unexpected concurrent research winner: %+v", winner)
	}
	return winner.Research
}

// TestClaimProjectWorkEpicResearchEmptyProjectLimitsAndUnknownKind verifies:
//   - A project with zero work_requests rows can claim queued epic research only
//     when IncludeResearch is explicitly enabled (default false).
//   - Two concurrent callers racing for one queued research yield exactly one
//     winner in state=setup.
//   - An unknown background_operations kind in state=queued is never claimed and
//     never blocks neighboring supported research or ACP work.
//   - An active background_operations row of any kind occupies a slot in both
//     ClaimProjectWork and legacy ClaimACPWithProfile / ClaimReview.
func TestClaimProjectWorkEpicResearchEmptyProjectLimitsAndUnknownKind(t *testing.T) {
	s := openTest(t)
	root := t.TempDir()
	proj := addStoreProject(t, s, root, domain.ReviewModeCoordinator)
	goal := mustCreateManagedBrief(t, s, proj, "Empty project research")
	sha := strings.Repeat("a", 40)
	_, attempt := mustEnqueueEpicResearch(t, s, goal.ID, "", sampleResearchInput(proj, root, sha, 0))

	// Unknown queued kind must not be claimed and must not starve neighbors.
	unknownQueued := insertRawBackgroundOp(t, s, "future_unknown_kind", proj, root, "queued")

	// Default IncludeResearch=false never returns research.
	mustClaimNoWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 1}, "research disabled by default")

	// Race two callers for the single queued research attempt.
	winner := raceTwoResearchClaims(t, s, proj)
	if winner.AttemptID != attempt.AttemptID {
		t.Fatalf("unexpected concurrent research attempt: got %s want %s", winner.AttemptID, attempt.AttemptID)
	}
	view, err := s.ReadEpicGoal(t.Context(), proj, goal.ID)
	if err != nil || view.Research == nil || view.Research.State != domain.EpicResearchSetup {
		t.Fatalf("claimed research did not transition to setup: %+v err=%v", view.Research, err)
	}

	// Unknown queued op stays queued and unclaimed even with a free second slot.
	mustClaimNoWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true}, "unknown queued kind must not be claimed")
	var unknownState string
	if err := s.db.QueryRowContext(t.Context(), "SELECT state FROM background_operations WHERE id=?", unknownQueued).Scan(&unknownState); err != nil || unknownState != "queued" {
		t.Fatalf("unknown queued op mutated: state=%q err=%v", unknownState, err)
	}

	// Legacy ClaimACPWithProfile respects active background_operations (projectActiveSlotsCount).
	reqID := createStoreRequest(t, s, proj, "Blocked by active setup research")
	legacyClaim, err := s.ClaimACPWithProfile(t.Context(), proj, nil)
	if err != nil || legacyClaim != nil {
		t.Fatalf("legacy ClaimACPWithProfile bypassed active research slot: %+v err=%v", legacyClaim, err)
	}

	// Release research slot and insert an unknown kind in running state: it still counts against slots.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE background_operations SET state='failed', claim='' WHERE id=?; UPDATE epic_research_attempts SET active=0 WHERE operation_id=?;",
		attempt.AttemptID, attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	unknownRunning := insertRawBackgroundOp(t, s, "future_unknown_kind", proj, root, "running")
	mustClaimNoWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true}, "unknown running op must occupy slot")
	legacyClaim, err = s.ClaimACPWithProfile(t.Context(), proj, nil)
	if err != nil || legacyClaim != nil {
		t.Fatalf("legacy ClaimACPWithProfile bypassed active unknown background op: %+v err=%v", legacyClaim, err)
	}

	// Once running op finishes, ordinary ACP claims reqID normally even with unknownQueued still present.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE background_operations SET state='succeeded' WHERE id=?", unknownRunning); err != nil {
		t.Fatal(err)
	}
	mustClaimACPWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true}, reqID, domain.Coordinator)
}

func assertSharedRootAndDistinctRootResearchLimits(t *testing.T, s *Store) {
	t.Helper()
	sharedRoot := t.TempDir()
	movedRoot := t.TempDir()
	distinctRoot := t.TempDir()
	sha := strings.Repeat("b", 40)

	// projA starts on sharedRoot (limit 2), pins an ACP request on sharedRoot,
	// claims active research on sharedRoot, then moves root_path to movedRoot
	// while projB registers sharedRoot with stricter limit 1.
	projA := addStoreProject(t, s, sharedRoot, domain.ReviewModeCoordinator)
	projC := addStoreProject(t, s, distinctRoot, domain.ReviewModeCoordinator)
	goalA := mustCreateManagedBrief(t, s, projA, "Shared root A research")
	goalC := mustCreateManagedBrief(t, s, projC, "Distinct root C research")
	_, attA := mustEnqueueEpicResearch(t, s, goalA.ID, "", sampleResearchInput(projA, sharedRoot, sha, 0))
	mustEnqueueEpicResearch(t, s, goalC.ID, "", sampleResearchInput(projC, distinctRoot, sha, 0))

	// Claim goalA on sharedRoot, pin an ACP request on sharedRoot, then move projA onto movedRoot;
	// projB now owns sharedRoot with stricter limit 1.
	mustClaimResearchWork(t, s, projA, ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true}, goalA.ID)
	reqAOnShared := startRequestWithReadyWorkspace(t, s, projA, sharedRoot, "A pinned on shared")
	moveStoreProjectRoot(t, s, projA, movedRoot)
	reqAOnMoved := createStoreRequest(t, s, projA, "A on moved root")
	projB := addStoreProject(t, s, sharedRoot, domain.ReviewModeCoordinator)
	goalB := mustCreateManagedBrief(t, s, projB, "Shared root B research")
	_, attB := mustEnqueueEpicResearch(t, s, goalB.ID, "", sampleResearchInput(projB, sharedRoot, sha, 0))

	limits := map[string]int{projA: 2, projB: 1, projC: 1}
	optA := ProjectWorkClaimOptions{MaxConcurrent: 2, ProjectLimits: limits, IncludeResearch: true}
	optB := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, IncludeResearch: true}
	optC := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, IncludeResearch: true}

	// Active research in projA holds sharedRoot (strictest limit min(2,1)=1) so projB waits,
	// while projC on distinctRoot and projA's second slot on movedRoot proceed concurrently.
	mustClaimNoWork(t, s, projB, optB, "shared root occupied by projA research")
	mustClaimResearchWork(t, s, projC, optC, goalC.ID)
	aMovedTurn := mustClaimACPWork(t, s, projA, optA, reqAOnMoved, domain.Coordinator)
	mustClaimNoWork(t, s, projA, optA, "projA hit its own limit=2")

	// Release projA's research on sharedRoot and moved turn -> projB claims goalB on sharedRoot,
	// which in turn blocks projA's pinned request on sharedRoot under strictest limit=1.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE background_operations SET state='failed', claim='' WHERE id=?; UPDATE epic_research_attempts SET active=0 WHERE operation_id=?;",
		attA.AttemptID, attA.AttemptID); err != nil {
		t.Fatal(err)
	}
	mustStartAndFinishACP(t, s, aMovedTurn, "smoved", nil)
	mustClaimResearchWork(t, s, projB, optB, goalB.ID)
	mustClaimNoWork(t, s, projA, optA, "projA pinned sharedRoot request blocked by projB research under strictest limit=1")

	// Releasing projB's research slot immediately unblocks projA on sharedRoot.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE background_operations SET state='failed', claim='' WHERE id=?; UPDATE epic_research_attempts SET active=0 WHERE operation_id=?;",
		attB.AttemptID, attB.AttemptID); err != nil {
		t.Fatal(err)
	}
	mustClaimACPWork(t, s, projA, optA, reqAOnShared, domain.Coordinator)
}

func assertResearchRevmuxCompetition(t *testing.T, b *reviewStoreBoard, headSHA string) {
	t.Helper()
	revReq := b.startWithReadyWorkspace()
	b.addDoneCard(revReq, headSHA)
	b.mutate(revReq, domain.Coordinator, "", "request-review", RequestInput{Revision: headSHA, Verification: "ok"})

	goalRev := mustCreateManagedBrief(t, b.s, b.projectID, "Research competing with revmux")
	_, attRev := mustEnqueueEpicResearch(t, b.s, goalRev.ID, "", sampleResearchInput(b.projectID, "/test-review", headSHA, 0))
	opt1 := ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true}

	w1, err := b.s.ClaimProjectWork(t.Context(), b.projectID, opt1)
	if err != nil || w1 == nil || (w1.Research == nil && w1.Review == nil) {
		t.Fatalf("expected either research or review claim, got %+v err=%v", w1, err)
	}
	mustClaimNoWork(t, b.s, b.projectID, opt1, "limit 1 must block peer while review/research holds slot")
	if w1.Research != nil {
		legacyRev, err := b.s.ClaimReview(t.Context(), b.projectID, DefaultReviewMaxRounds)
		if err != nil || legacyRev != nil {
			t.Fatalf("legacy ClaimReview bypassed active research slot: %+v err=%v", legacyRev, err)
		}
		if _, err := b.s.db.ExecContext(t.Context(), "UPDATE background_operations SET state='failed', claim='' WHERE id=?; UPDATE epic_research_attempts SET active=0 WHERE operation_id=?;",
			attRev.AttemptID, attRev.AttemptID); err != nil {
			t.Fatal(err)
		}
		mustClaimReviewWork(t, b.s, b.projectID, opt1, revReq)
		return
	}
	if _, err := b.s.db.ExecContext(t.Context(), "UPDATE request_reviews SET state='passed', claim='' WHERE id=?", w1.Review.Review.ID); err != nil {
		t.Fatal(err)
	}
	mustClaimResearchWork(t, b.s, b.projectID, opt1, goalRev.ID)
}

func assertResearchACPFairness(t *testing.T, headSHA string) {
	t.Helper()
	sFair := openTest(t)
	fairRoot := t.TempDir()
	fairProj := addStoreProject(t, sFair, fairRoot, domain.ReviewModeCoordinator)
	opt1 := ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true}
	r1 := createStoreRequest(t, sFair, fairProj, "Busy request 1")
	r2 := createStoreRequest(t, sFair, fairProj, "Busy request 2")
	for _, r := range []string{r1, r2} {
		turn := mustClaimACPWork(t, sFair, fairProj, opt1, r, domain.Coordinator)
		mustStartAndFinishACP(t, sFair, turn, "s-"+r, func() {
			if _, err := sFair.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: domain.Coordinator, Action: "start", Claim: turn.Claim}, uuid.NewV4().String(), RequestInput{}); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := sFair.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: domain.RequestOwner, Action: "message"}, uuid.NewV4().String(), RequestInput{Recipient: domain.Coordinator, Text: "keep busy"}); err != nil {
			t.Fatal(err)
		}
	}
	fairGoal := mustCreateManagedBrief(t, sFair, fairProj, "Must not starve behind busy requests")
	mustEnqueueEpicResearch(t, sFair, fairGoal.ID, "", sampleResearchInput(fairProj, fairRoot, headSHA, 0))
	for range 3 {
		w, err := sFair.ClaimProjectWork(t.Context(), fairProj, opt1)
		if err != nil || w == nil {
			t.Fatalf("fairness claim failed: %+v err=%v", w, err)
		}
		if w.Research != nil && w.Research.GoalID == fairGoal.ID {
			return
		}
		if w.Assignment != nil {
			mustStartAndFinishACP(t, sFair, w.Assignment, "fair", func() {
				if _, err := sFair.MutateRequest(t.Context(), RequestTarget{RequestID: w.Assignment.RequestID, Actor: domain.Coordinator, Action: "message", Claim: w.Assignment.Claim}, uuid.NewV4().String(), RequestInput{Recipient: domain.RequestOwner, Text: "tick"}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	t.Fatal("queued epic research was starved behind ongoing ACP requests")
}

// TestClaimProjectWorkEpicResearchSharedRootReviewCompetitionAndFairness
// verifies shared-root strictest-limit enforcement, distinct-root concurrency,
// competition with revmux (both ClaimProjectWork and legacy ClaimReview), and
// starvation-free fairness between ongoing ACP turns and queued research.
func TestClaimProjectWorkEpicResearchSharedRootReviewCompetitionAndFairness(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	headSHA := strings.Repeat("d", 40)
	assertSharedRootAndDistinctRootResearchLimits(t, b.s)
	assertResearchRevmuxCompetition(t, b, headSHA)
	assertResearchACPFairness(t, headSHA)
}

// TestClaimProjectWorkEpicResearchPreClaimFreshnessAndLiveSlotHold verifies
// that stale queued research (root moved, version changed) transitions cleanly
// before claiming and advances to ready work, while an already-claimed live
// setup attempt retains its slot across manual goal version changes.
func TestClaimProjectWorkEpicResearchPreClaimFreshnessAndLiveSlotHold(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	sha := strings.Repeat("e", 40)
	opt1 := ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true}

	// 1. Stale version before claim transitions queued research to superseded and lets ready work proceed.
	readyReq := createStoreRequest(t, b.s, b.projectID, "Ready after stale research")
	// Serve readyReq once so stale research (served=0) is inspected first in the same ClaimProjectWork call.
	warm := mustClaimACPWork(t, b.s, b.projectID, opt1, readyReq, domain.Coordinator)
	mustStartAndFinishACP(t, b.s, warm, "swarm", func() {
		if _, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: readyReq, Actor: domain.Coordinator, Action: "start", Claim: warm.Claim}, uuid.NewV4().String(), RequestInput{}); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: readyReq, Actor: domain.RequestOwner, Action: "message"}, uuid.NewV4().String(), RequestInput{Recipient: domain.Coordinator, Text: "ready again"}); err != nil {
		t.Fatal(err)
	}
	staleGoalID, propIn := newEpicBrief(t, b)
	_, staleAtt := mustEnqueueEpicResearch(t, b.s, staleGoalID, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, staleGoalID, propIn)
	mustClaimACPWork(t, b.s, b.projectID, opt1, readyReq, domain.Coordinator)
	staleView, err := b.s.ReadEpicGoal(t.Context(), b.projectID, staleGoalID)
	if err != nil || staleView.Research == nil || staleView.Research.AttemptID != staleAtt.AttemptID ||
		staleView.Research.State != domain.EpicResearchSuperseded || staleView.Research.ReasonCode != "goal_version_changed" {
		t.Fatalf("stale queued research not superseded: %+v err=%v", staleView.Research, err)
	}

	// 2. Moved project root before claim transitions queued research to failed.
	sMove := openTest(t)
	root1 := t.TempDir()
	projMove := addStoreProject(t, sMove, root1, domain.ReviewModeCoordinator)
	moveGoal := mustCreateManagedBrief(t, sMove, projMove, "Root moves before claim")
	mustEnqueueEpicResearch(t, sMove, moveGoal.ID, "", sampleResearchInput(projMove, root1, sha, 0))
	moveStoreProjectRoot(t, sMove, projMove, t.TempDir())
	// Changing the root can remove the last worker. Invalidate before any new claim.
	moveView, err := sMove.ReadEpicGoal(t.Context(), projMove, moveGoal.ID)
	if err != nil || moveView.Research == nil || moveView.Research.State != domain.EpicResearchFailed || moveView.Research.ReasonCode != "project_root_changed" {
		t.Fatalf("moved root research not failed: %+v err=%v", moveView.Research, err)
	}
	moveStoreProjectRoot(t, sMove, projMove, root1)
	mustClaimNoWork(t, sMove, projMove, opt1, "moved root research must fail closed before claim")

	// 3. Live claimed research (state=setup) must NOT release its slot solely because goal version changed.
	bLive := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	liveGoalID, livePropIn := newEpicBrief(t, bLive)
	mustEnqueueEpicResearch(t, bLive.s, liveGoalID, "", sampleResearchInput(bLive.projectID, "/test-review", sha, 0))
	claimed := mustClaimResearchWork(t, bLive.s, bLive.projectID, opt1, liveGoalID)
	mustReviseEpicGoal(t, bLive.s, domain.RequestOwner, liveGoalID, livePropIn)
	createStoreRequest(t, bLive.s, bLive.projectID, "Must wait for live research slot")
	mustClaimNoWork(t, bLive.s, bLive.projectID, opt1, "version change must not release live research slot")
	liveView, err := bLive.s.ReadEpicGoal(t.Context(), bLive.projectID, liveGoalID)
	if err != nil || liveView.Research == nil || liveView.Research.AttemptID != claimed.AttemptID || liveView.Research.State != domain.EpicResearchSetup {
		t.Fatalf("live setup research state changed on version bump: %+v err=%v", liveView.Research, err)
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

func assertArchiveFailsQueuedResearch(t *testing.T, s *Store, sha string, opt1 ProjectWorkClaimOptions) {
	t.Helper()
	rootA := t.TempDir()
	projA := addStoreProject(t, s, rootA, domain.ReviewModeCoordinator)
	reqA := createStoreRequest(t, s, projA, "Occupy slot before archive")
	turnA := mustClaimACPWork(t, s, projA, opt1, reqA, domain.Coordinator)
	goalA := mustCreateManagedBrief(t, s, projA, "Queued before archive")
	_, queuedAtt := mustEnqueueEpicResearch(t, s, goalA.ID, "", sampleResearchInput(projA, rootA, sha, 0))

	setStoreProjectArchived(t, s, projA, true)

	archivedView, err := s.ReadEpicGoal(t.Context(), projA, goalA.ID)
	if err != nil || archivedView.Research == nil || archivedView.Research.AttemptID != queuedAtt.AttemptID ||
		archivedView.Research.State != domain.EpicResearchFailed || archivedView.Research.ReasonCode != "project_archived" {
		t.Fatalf("queued research not failed with project_archived on archive: %+v err=%v", archivedView.Research, err)
	}
	var activeFlag int
	if err := s.db.QueryRowContext(t.Context(), "SELECT active FROM epic_research_attempts WHERE operation_id=?", queuedAtt.AttemptID).Scan(&activeFlag); err != nil {
		t.Fatal(err)
	}
	if activeFlag != 0 {
		t.Fatalf("expected active=0 after archival failure, got %d", activeFlag)
	}

	// Unarchive and release the occupying ACP slot (waiting for owner decision):
	// stale archived research must NOT start automatically.
	setStoreProjectArchived(t, s, projA, false)
	mustStartAndFinishACP(t, s, turnA, "done-a", func() {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqA, Actor: domain.Coordinator, Action: "start", Claim: turnA.Claim}, uuid.NewV4().String(), RequestInput{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqA, Actor: domain.Coordinator, Action: "ask", Claim: turnA.Claim}, uuid.NewV4().String(), RequestInput{
			Question: "Wait?", Scope: "scope", Options: []string{"yes", "no"}, Recommendation: "yes",
		}); err != nil {
			t.Fatal(err)
		}
	})
	mustClaimNoWork(t, s, projA, opt1, "unarchiving must not resurrect failed queued research")

	// Because active=0 was cleared, an explicit new enqueue succeeds after unarchive.
	_, freshAtt := mustEnqueueEpicResearch(t, s, goalA.ID, "", sampleResearchInput(projA, rootA, sha, 0))
	if freshAtt.AttemptID == queuedAtt.AttemptID || freshAtt.State != domain.EpicResearchQueued {
		t.Fatalf("expected fresh queued attempt after unarchive, got %+v", freshAtt)
	}
}

func assertArchivePreservesClaimedResearchSlot(t *testing.T, s *Store, sha string, opt1 ProjectWorkClaimOptions) {
	t.Helper()
	rootB := t.TempDir()
	projB := addStoreProject(t, s, rootB, domain.ReviewModeCoordinator)
	goalB := mustCreateManagedBrief(t, s, projB, "Claimed before archive")
	mustEnqueueEpicResearch(t, s, goalB.ID, "", sampleResearchInput(projB, rootB, sha, 0))
	claimedB := mustClaimResearchWork(t, s, projB, opt1, goalB.ID)

	setStoreProjectArchived(t, s, projB, true)
	viewB, err := s.ReadEpicGoal(t.Context(), projB, goalB.ID)
	if err != nil || viewB.Research == nil || viewB.Research.AttemptID != claimedB.AttemptID ||
		viewB.Research.State != domain.EpicResearchSetup {
		t.Fatalf("claimed setup research must remain in setup until cleanup, got %+v err=%v", viewB.Research, err)
	}
	setStoreProjectArchived(t, s, projB, false)
	createStoreRequest(t, s, projB, "Must wait while setup slot held")
	mustClaimNoWork(t, s, projB, opt1, "claimed setup slot must stay held across archive/unarchive until cleanup")
	if err := s.FinishEpicResearch(t.Context(), claimedB, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "project_archived"); err != nil {
		t.Fatalf("finish claimed setup research after cleanup: %v", err)
	}
}

// TestArchiveProjectTerminatesQueuedResearchPreservingClaimedSlots verifies
// that archiving a project immediately fails queued research attempts with
// project_archived and active=0 (preventing resurrection on unarchive), while
// preserving active slots held by already-claimed setup attempts until cleanup.
func TestArchiveProjectTerminatesQueuedResearchPreservingClaimedSlots(t *testing.T) {
	s := openTest(t)
	sha := strings.Repeat("f", 40)
	opt1 := ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true}

	assertArchiveFailsQueuedResearch(t, s, sha, opt1)
	assertArchivePreservesClaimedResearchSlot(t, s, sha, opt1)

	// 3. Startup reconciliation also fails any leftover queued research on archived projects even if serviced.
	rootC := t.TempDir()
	projC := addStoreProject(t, s, rootC, domain.ReviewModeCoordinator)
	goalC := mustCreateManagedBrief(t, s, projC, "Reconcile archived project")
	_, attC := mustEnqueueEpicResearch(t, s, goalC.ID, "", sampleResearchInput(projC, rootC, sha, 0))
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET archived=1 WHERE id=?", projC); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileUnservicedBackgroundOperations(t.Context(), domain.BackgroundOperationEpicResearch, map[string]bool{projC: true}, "coordinator_profile_not_configured"); err != nil {
		t.Fatalf("reconcile archived queued research: %v", err)
	}
	viewC, err := s.ReadEpicGoal(t.Context(), projC, goalC.ID)
	if err != nil || viewC.Research == nil || viewC.Research.AttemptID != attC.AttemptID ||
		viewC.Research.State != domain.EpicResearchFailed || viewC.Research.ReasonCode != "project_archived" {
		t.Fatalf("expected startup reconciliation to fail archived queued research, got %+v err=%v", viewC.Research, err)
	}

	// 4. Archiving a project still works on legacy schemas without v30 background_operations tables.
	sLegacy := openTest(t)
	projLegacy := addStoreProject(t, sLegacy, t.TempDir(), domain.ReviewModeCoordinator)
	for _, stmt := range []string{"DROP TABLE epic_research_attempts", "DROP TABLE background_operations"} {
		if _, err := sLegacy.db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	setStoreProjectArchived(t, sLegacy, projLegacy, true)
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
	optStatic := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: repoDirs, WorkspaceRepoDirs: wsDirs, ReviewMaxRounds: 3, IncludeResearch: true}
	optBound := ProjectWorkClaimOptions{MaxConcurrent: 2, ProjectLimits: limits, ProjectRepoDirs: repoDirs, WorkspaceRepoDirs: wsDirs, ReviewMaxRounds: 3, IncludeResearch: true}
	optOther := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: repoDirs, WorkspaceRepoDirs: wsDirs, ReviewMaxRounds: 3, IncludeResearch: true}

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

	// Queue epic research on bound project -> must also wait while static turn holds the shared Git slot.
	sha := strings.Repeat("b", 40)
	goalBound := mustCreateManagedBrief(t, s, projBound, "Research on linked wt")
	inRes := sampleResearchInput(projBound, rootLinked, sha, 0)
	inRes.RepoCommonDir = sharedCommon
	mustEnqueueEpicResearch(t, s, goalBound.ID, "", inRes)
	mustClaimNoWork(t, s, projBound, optBound, "linked worktree research must wait while static ACP turn holds shared Git repo")

	// Release static turn -> bound project claims its queued research first (fair rowid order);
	// active research on linked wt blocks static main checkout AND bound's 2nd slot (min(1,2)=1).
	if err := s.FinishACP(t.Context(), aStatic, ""); err != nil {
		t.Fatal(err)
	}
	resClaim := mustClaimResearchWork(t, s, projBound, optBound, goalBound.ID)
	mustClaimNoWork(t, s, projBound, optBound, "strictest limit min(1,2)=1 blocks bound project 2nd slot during research")
	mustClaimNoWork(t, s, projStatic, optStatic, "active research on linked wt must block static main checkout")
	if err := s.FinishEpicResearch(t.Context(), resClaim, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "done"); err != nil {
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
// running turns), active revmux reviews, and active epic research continue to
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

	optLinkedInitial := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: initialRepoDirs, WorkspaceRepoDirs: initialWSDirs, ReviewMaxRounds: 3, IncludeResearch: true}
	optMainSwapped := ProjectWorkClaimOptions{MaxConcurrent: 2, ProjectLimits: limits, ProjectRepoDirs: swappedRepoDirs, WorkspaceRepoDirs: swappedWSDirs, ReviewMaxRounds: 3, IncludeResearch: true}
	optLinkedSwapped := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: swappedRepoDirs, WorkspaceRepoDirs: swappedWSDirs, ReviewMaxRounds: 3, IncludeResearch: true}
	optOtherSwapped := ProjectWorkClaimOptions{MaxConcurrent: 1, ProjectLimits: limits, ProjectRepoDirs: swappedRepoDirs, WorkspaceRepoDirs: swappedWSDirs, ReviewMaxRounds: 3, IncludeResearch: true}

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

	// 4. Active epic research pinned to sharedCommon also blocks main after snapshot swap.
	goal := mustCreateManagedBrief(t, s, projLinked, "Research pinned to old sharedCommon")
	inRes := sampleResearchInput(projLinked, rootLinked, strings.Repeat("c", 40), 0)
	inRes.RepoCommonDir = sharedCommon
	mustEnqueueEpicResearch(t, s, goal.ID, "", inRes)
	resClaim := mustClaimResearchWork(t, s, projLinked, optLinkedSwapped, goal.ID)
	mustClaimNoWork(t, s, projMain, optMainSwapped, "active epic research pinned to sharedCommon must block main after snapshot swap")
	if err := s.FinishEpicResearch(t.Context(), resClaim, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "done"); err != nil {
		t.Fatal(err)
	}

	// 5. Once old work on sharedCommon is completed, historical request_workspaces and
	//    epic_research_attempts MUST NOT merge newLinkedCommon with sharedCommon:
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

func TestResearchEnqueueChecksDurableProjectIdentity(t *testing.T) {
	s := openTest(t)
	root := t.TempDir()
	proj := addStoreProject(t, s, root, domain.ReviewModeCoordinator)
	in := sampleResearchInput(proj, root, strings.Repeat("e", 40), 0)
	bindStoreTestProject(t, s, proj, root, in.RepoCommonDir, 1)
	goal := mustCreateManagedBrief(t, s, proj, "Enqueue while refresh is delayed")
	moved := t.TempDir()
	moveStoreProjectRoot(t, s, proj, moved)
	stale := in
	stale.ProjectRoot = moved
	if _, err := s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), stale); err == nil {
		t.Fatal("queued research after root changed before profile refresh")
	}
	moveStoreProjectRoot(t, s, proj, root)
	stale = in
	stale.RepoCommonDir = moved
	if _, err := s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), stale); err == nil {
		t.Fatal("queued research after repository identity changed")
	}
	stale = in
	stale.BaseSHA = strings.Repeat("e", 64)
	if _, err := s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), stale); err == nil {
		t.Fatal("queued research after changing the bound Git object format")
	}
	mustEnqueueEpicResearch(t, s, goal.ID, "", in)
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
