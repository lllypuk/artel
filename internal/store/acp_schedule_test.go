package store

import (
	"encoding/json"
	"strings"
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
