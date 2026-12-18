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

func sampleEpicGoalInput(projectID string, reqs ...EpicGoalRequestBinding) CreateEpicGoalInput {
	return CreateEpicGoalInput{
		ProjectID: projectID,
		EpicKey:   "epic-approval-1a",
		Goal:      "Ship two linked implementation features under one owner approval",
		Criteria: []domain.EpicGoalCriterion{
			{ID: "auth-cache", Description: "Revoked role loses access immediately", Required: true},
			{ID: "audit-log", Description: "Role transition is recorded", Required: false},
		},
		Boundaries: []string{
			"Local Git revision only; no push or remote PR",
		},
		DeliveryScope: []domain.EpicGoalDeliveryItem{
			{Key: "feature-a", Title: "Cache invalidation", CriteriaIDs: []string{"auth-cache"}},
			{Key: "feature-b", Title: "Role transition audit", CriteriaIDs: []string{"audit-log"}},
		},
		Requests: reqs,
	}
}

func mustCreateEpicGoal(t *testing.T, s *Store, actor string, in CreateEpicGoalInput) domain.EpicGoalView {
	t.Helper()
	res, err := s.CreateEpicGoal(t.Context(), actor, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("CreateEpicGoal: %v", err)
	}
	var view domain.EpicGoalView
	if err := json.Unmarshal(res.Body, &view); err != nil {
		t.Fatalf("decode epic goal view: %v", err)
	}
	return view
}

func mustReviseEpicGoal(t *testing.T, s *Store, actor, goalID string, in ReviseEpicGoalVersionInput) domain.EpicGoalVersion {
	t.Helper()
	res, err := s.ReviseEpicGoalVersion(t.Context(), actor, goalID, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("ReviseEpicGoalVersion: %v", err)
	}
	var ver domain.EpicGoalVersion
	if err := json.Unmarshal(res.Body, &ver); err != nil {
		t.Fatalf("decode epic goal version: %v", err)
	}
	return ver
}

func mustDecideEpicGoal(t *testing.T, s *Store, actor, goalID, key string, in DecideEpicGoalInput) domain.EpicGoalDecision {
	t.Helper()
	if key == "" {
		key = uuid.NewV4().String()
	}
	res, err := s.DecideEpicGoal(t.Context(), actor, goalID, key, in)
	if err != nil {
		t.Fatalf("DecideEpicGoal: %v", err)
	}
	var dec domain.EpicGoalDecision
	if err := json.Unmarshal(res.Body, &dec); err != nil {
		t.Fatalf("decode epic goal decision: %v", err)
	}
	return dec
}

func linkedPairDeliveryScope(titleA, titleB string) []domain.EpicGoalDeliveryItem {
	return []domain.EpicGoalDeliveryItem{
		{Key: "feature-a", Title: titleA, CriteriaIDs: []string{"auth-cache"}},
		{Key: "feature-b", Title: titleB, CriteriaIDs: []string{"auth-cache"}},
	}
}

func createLinkedPair(t *testing.T, s *Store, projectID string) (req1, req2 string, view domain.EpicGoalView) {
	t.Helper()
	req1 = createStoreRequest(t, s, projectID, "Feature A")
	req2 = createStoreRequest(t, s, projectID, "Feature B")
	view = mustCreateEpicGoal(t, s, domain.Coordinator, sampleEpicGoalInput(projectID,
		EpicGoalRequestBinding{RequestID: req1, DeliveryItemKey: "feature-a"},
		EpicGoalRequestBinding{RequestID: req2, DeliveryItemKey: "feature-b"},
	))
	return req1, req2, view
}

func mustAddStoreCard(t *testing.T, s *Store, reqID, claim, title string, dependsOn []string) domain.RequestCard {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "add-card", Claim: claim}, uuid.NewV4().String(), RequestInput{
		Title: title, DependsOn: dependsOn,
	})
	if err != nil {
		t.Fatal(err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEpicGoalApprovalPersistenceAndReplanning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epic_goal.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	proj := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	req1, req2, view := createLinkedPair(t, s, proj)

	// Safe owner decision replay with identical key returns the same decision;
	// reusing the key with a conflicting decision is rejected.
	decKey := uuid.NewV4().String()
	decIn := DecideEpicGoalInput{
		ProjectID:       proj,
		ExpectedVersion: 1,
		Decision:        domain.EpicGoalDecisionApproved,
		Comment:         "approved v1 for both features",
	}
	dec1 := mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, decKey, decIn)
	decReplay := mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, decKey, decIn)
	if dec1.ID != decReplay.ID || dec1.GoalVersion != 1 {
		t.Fatalf("expected idempotent decision replay, got %+v vs %+v", dec1, decReplay)
	}
	diffIn := decIn
	diffIn.Decision = domain.EpicGoalDecisionRejected
	_, conflictErr := s.DecideEpicGoal(t.Context(), domain.RequestOwner, view.Goal.ID, decKey, diffIn)
	assertStoreErrCode(t, conflictErr, "conflict")

	// Start both requests and verify technical replanning (add-card, dependencies,
	// SaveRequestPlan) does not invalidate owner approval.
	for _, reqID := range []string{req1, req2} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
			t.Fatalf("start %s after single approval: %v", reqID, err)
		}
	}
	c1 := mustAddStoreCard(t, s, req1, "", "step 1", nil)
	c2 := mustAddStoreCard(t, s, req1, "", "step 2", []string{c1.ID})
	if _, err := s.SaveRequestPlan(t.Context(), RequestTarget{RequestID: req1, Actor: domain.Coordinator}, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "Technical breakdown for feature A",
		CardIDs:         []string{c1.ID, c2.ID},
	}); err != nil {
		t.Fatalf("SaveRequestPlan after approval: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: c1.ID, CardID: c1.ID, Action: "move"}, uuid.NewV4().String(), RequestInput{
		State: "development", ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("move after SaveRequestPlan must stay approved: %v", err)
	}

	// Reopen DB and verify full immutable history persists.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := s.ReadEpicGoal(t.Context(), proj, view.Goal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Goal.CurrentVersion != 1 || len(reloaded.Versions) != 1 || len(reloaded.Decisions) != 1 || len(reloaded.Requests) != 2 {
		t.Fatalf("unexpected persisted epic goal history: %+v", reloaded)
	}
	if reloaded.Decisions[0].ID != dec1.ID || reloaded.Decisions[0].Decision != domain.EpicGoalDecisionApproved {
		t.Fatalf("unexpected persisted decision: %+v", reloaded.Decisions[0])
	}
}

func TestEpicGoalValidationAndConflictRejections(t *testing.T) {
	s := openTest(t)
	projA := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	projB := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	reqA1 := createStoreRequest(t, s, projA, "A1")
	reqA2 := createStoreRequest(t, s, projA, "A2")
	reqB := createStoreRequest(t, s, projB, "B1")

	// Creating a goal with no required criterion is rejected.
	noReq := sampleEpicGoalInput(projA)
	noReq.Criteria = []domain.EpicGoalCriterion{{ID: "opt", Description: "optional only", Required: false}}
	_, err := s.CreateEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), noReq)
	assertStoreErrCode(t, err, "invalid_request")

	// Creating a goal linking a request from another project is rejected.
	crossIn := sampleEpicGoalInput(projA, EpicGoalRequestBinding{RequestID: reqB})
	_, err = s.CreateEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), crossIn)
	assertStoreErrCode(t, err, "forbidden")

	view := mustCreateEpicGoal(t, s, domain.Coordinator, sampleEpicGoalInput(projA,
		EpicGoalRequestBinding{RequestID: reqA1, DeliveryItemKey: "feature-a"},
	))

	// Foreign project link/read/revise/decide rejected.
	_, err = s.LinkRequestToEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), LinkRequestToEpicGoalInput{
		ProjectID: projA, GoalID: view.Goal.ID, ExpectedVersion: 1, RequestID: reqB,
	})
	assertStoreErrCode(t, err, "forbidden")
	_, err = s.ReadEpicGoal(t.Context(), projB, view.Goal.ID)
	assertStoreErrCode(t, err, "forbidden")
	_, err = s.DecideEpicGoal(t.Context(), domain.RequestOwner, view.Goal.ID, uuid.NewV4().String(), DecideEpicGoalInput{
		ProjectID: projB, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})
	assertStoreErrCode(t, err, "forbidden")

	// Request substitution (linking an already linked request to another goal) is rejected.
	otherGoal := mustCreateEpicGoal(t, s, domain.Coordinator, sampleEpicGoalInput(projA))
	_, err = s.LinkRequestToEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), LinkRequestToEpicGoalInput{
		ProjectID: projA, GoalID: otherGoal.Goal.ID, ExpectedVersion: 1, RequestID: reqA1,
	})
	assertStoreErrCode(t, err, "conflict")

	// Linking with stale expected_version or reusing an already-bound delivery_item_key is rejected.
	_, err = s.LinkRequestToEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), LinkRequestToEpicGoalInput{
		ProjectID: projA, GoalID: view.Goal.ID, ExpectedVersion: 0, RequestID: reqA2, DeliveryItemKey: "feature-b",
	})
	assertStoreErrCode(t, err, "conflict")
	_, err = s.LinkRequestToEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), LinkRequestToEpicGoalInput{
		ProjectID: projA, GoalID: view.Goal.ID, ExpectedVersion: 1, RequestID: reqA2, DeliveryItemKey: "feature-a",
	})
	assertStoreErrCode(t, err, "conflict")

	// Linking a second valid request succeeds before v1 is decided.
	if _, err := s.LinkRequestToEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), LinkRequestToEpicGoalInput{
		ProjectID: projA, GoalID: view.Goal.ID, ExpectedVersion: 1, RequestID: reqA2, DeliveryItemKey: "feature-b",
	}); err != nil {
		t.Fatalf("link second request: %v", err)
	}

	// Agent actors (coordinator or developer UUID) cannot decide approval.
	for _, actor := range []string{domain.Coordinator, uuid.NewV4().String()} {
		_, err := s.DecideEpicGoal(t.Context(), actor, view.Goal.ID, uuid.NewV4().String(), DecideEpicGoalInput{
			ProjectID: projA, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
		})
		assertStoreErrCode(t, err, "forbidden")
	}

	// Owner approves v1; agent cannot replay owner's receipt key; adding a new
	// request under the already-approved v1 is rejected.
	ownerKey := uuid.NewV4().String()
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, ownerKey, DecideEpicGoalInput{
		ProjectID: projA, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})
	_, err = s.DecideEpicGoal(t.Context(), domain.Coordinator, view.Goal.ID, ownerKey, DecideEpicGoalInput{
		ProjectID: projA, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})
	assertStoreErrCode(t, err, "forbidden")
	reqA3 := createStoreRequest(t, s, projA, "A3 smuggled post-approval")
	_, err = s.LinkRequestToEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), LinkRequestToEpicGoalInput{
		ProjectID: projA, GoalID: view.Goal.ID, ExpectedVersion: 1, RequestID: reqA3,
	})
	assertStoreErrCode(t, err, "conflict")

	// Second conflicting decision on v1 (new key) rejected.
	_, err = s.DecideEpicGoal(t.Context(), domain.RequestOwner, view.Goal.ID, uuid.NewV4().String(), DecideEpicGoalInput{
		ProjectID: projA, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionRejected,
	})
	assertStoreErrCode(t, err, "conflict")

	// Revising with stale expected_version rejected.
	baseRevise := ReviseEpicGoalVersionInput{
		ProjectID:       projA,
		ExpectedVersion: 0,
		Goal:            "Updated goal",
		Criteria: []domain.EpicGoalCriterion{
			{ID: "auth-cache", Description: "Updated mandatory criterion", Required: true},
		},
		Boundaries:    []string{"Local only"},
		DeliveryScope: linkedPairDeliveryScope("A v2", "B v2"),
	}
	_, err = s.ReviseEpicGoalVersion(t.Context(), domain.Coordinator, view.Goal.ID, uuid.NewV4().String(), baseRevise)
	assertStoreErrCode(t, err, "conflict")

	// Dropping a linked delivery_item_key ("feature-b") is rejected transactionally.
	dropLinkedItem := baseRevise
	dropLinkedItem.ExpectedVersion = 1
	dropLinkedItem.DeliveryScope = []domain.EpicGoalDeliveryItem{{Key: "feature-a", Title: "Only A", CriteriaIDs: []string{"auth-cache"}}}
	_, err = s.ReviseEpicGoalVersion(t.Context(), domain.Coordinator, view.Goal.ID, uuid.NewV4().String(), dropLinkedItem)
	assertStoreErrCode(t, err, "conflict")

	// Dropping a mandatory criterion or flipping Required=false is rejected.
	dropRequired := baseRevise
	dropRequired.ExpectedVersion = 1
	dropRequired.Criteria = []domain.EpicGoalCriterion{
		{ID: "other-crit", Description: "Replaced mandatory criterion", Required: true},
	}
	dropRequired.DeliveryScope = []domain.EpicGoalDeliveryItem{
		{Key: "feature-a", Title: "A", CriteriaIDs: []string{"other-crit"}},
		{Key: "feature-b", Title: "B", CriteriaIDs: []string{"other-crit"}},
	}
	_, err = s.ReviseEpicGoalVersion(t.Context(), domain.Coordinator, view.Goal.ID, uuid.NewV4().String(), dropRequired)
	assertStoreErrCode(t, err, "conflict")

	downgradeRequired := baseRevise
	downgradeRequired.ExpectedVersion = 1
	downgradeRequired.Criteria = []domain.EpicGoalCriterion{
		{ID: "auth-cache", Description: "Downgraded", Required: false},
		{ID: "other-crit", Description: "New required", Required: true},
	}
	downgradeRequired.DeliveryScope = []domain.EpicGoalDeliveryItem{
		{Key: "feature-a", Title: "A", CriteriaIDs: []string{"other-crit"}},
		{Key: "feature-b", Title: "B", CriteriaIDs: []string{"other-crit"}},
	}
	_, err = s.ReviseEpicGoalVersion(t.Context(), domain.Coordinator, view.Goal.ID, uuid.NewV4().String(), downgradeRequired)
	assertStoreErrCode(t, err, "conflict")

	// Valid revision to v2 preserves linked items and adds feature-c; stale v1 link is rejected
	// while linking reqA3 to undecided v2 succeeds; deciding v1 is rejected as stale.
	validV2 := baseRevise
	validV2.ExpectedVersion = 1
	validV2.DeliveryScope = append(linkedPairDeliveryScope("A v2", "B v2"), domain.EpicGoalDeliveryItem{Key: "feature-c", Title: "C v2", CriteriaIDs: []string{"auth-cache"}})
	v2 := mustReviseEpicGoal(t, s, domain.Coordinator, view.Goal.ID, validV2)
	if v2.Version != 2 {
		t.Fatalf("expected version 2, got %d", v2.Version)
	}
	_, err = s.LinkRequestToEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), LinkRequestToEpicGoalInput{
		ProjectID: projA, GoalID: view.Goal.ID, ExpectedVersion: 1, RequestID: reqA3, DeliveryItemKey: "feature-c",
	})
	assertStoreErrCode(t, err, "conflict")
	if _, err := s.LinkRequestToEpicGoal(t.Context(), domain.Coordinator, uuid.NewV4().String(), LinkRequestToEpicGoalInput{
		ProjectID: projA, GoalID: view.Goal.ID, ExpectedVersion: 2, RequestID: reqA3, DeliveryItemKey: "feature-c",
	}); err != nil {
		t.Fatalf("link to undecided v2 failed: %v", err)
	}
	_, err = s.DecideEpicGoal(t.Context(), domain.RequestOwner, view.Goal.ID, uuid.NewV4().String(), DecideEpicGoalInput{
		ProjectID: projA, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})
	assertStoreErrCode(t, err, "conflict")
}

func TestEpicGoalConcurrentDecisionsAndRevisionsRace(t *testing.T) {
	s := openTest(t)
	proj := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	_, _, view := createLinkedPair(t, s, proj)

	// Competing owner decisions on v1: exactly one wins.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	decisions := []domain.EpicGoalDecisionKind{domain.EpicGoalDecisionApproved, domain.EpicGoalDecisionRejected}
	start := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			<-start
			_, errs[i] = s.DecideEpicGoal(t.Context(), domain.RequestOwner, view.Goal.ID, uuid.NewV4().String(), DecideEpicGoalInput{
				ProjectID: proj, ExpectedVersion: 1, Decision: decisions[i],
			})
		})
	}
	close(start)
	wg.Wait()
	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
		} else {
			assertStoreErrCode(t, err, "conflict")
		}
	}
	if succeeded != 1 {
		t.Fatalf("expected exactly 1 winning decision, got %d (%v)", succeeded, errs)
	}

	// Competing revisions from v1 -> v2 with expected_version=1: exactly one wins.
	revErrs := make([]error, 2)
	revStart := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			<-revStart
			_, revErrs[i] = s.ReviseEpicGoalVersion(t.Context(), domain.Coordinator, view.Goal.ID, uuid.NewV4().String(), ReviseEpicGoalVersionInput{
				ProjectID:       proj,
				ExpectedVersion: 1,
				Goal:            "Concurrent revision",
				Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "Keep required", Required: true}},
				Boundaries:      []string{"Local only"},
				DeliveryScope:   linkedPairDeliveryScope("A v2", "B v2"),
			})
		})
	}
	close(revStart)
	wg.Wait()
	revSucceeded := 0
	for _, err := range revErrs {
		if err == nil {
			revSucceeded++
		} else {
			assertStoreErrCode(t, err, "conflict")
		}
	}
	if revSucceeded != 1 {
		t.Fatalf("expected exactly 1 winning revision, got %d (%v)", revSucceeded, revErrs)
	}
}

func mustStartPromptAndCheckGoal(t *testing.T, s *Store, a *ACPAssignment, wantGoalID string, wantVersion int64, sess, prof string) {
	t.Helper()
	if a.ApprovedGoalID != wantGoalID || a.ApprovedGoalVersion != wantVersion {
		t.Fatalf("expected claim pinned to goal %s v%d, got %+v", wantGoalID, wantVersion, a)
	}
	if err := s.StartACPPrompt(t.Context(), a, sess, prof); err != nil {
		t.Fatal(err)
	}
}

func TestEpicGoalStaleClaimBlockedAfterV2AndSessionSwitch(t *testing.T) {
	s := openTest(t)
	proj := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	req1, req2, view := createLinkedPair(t, s, proj)
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: proj, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})

	// Coordinator starts req1 and adds a card under v1.
	cTurn := mustClaimACPWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 1}, req1, domain.Coordinator)
	mustStartPromptAndCheckGoal(t, s, cTurn, view.Goal.ID, 1, "coord-sess-1", "prof-1")
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: domain.Coordinator, Action: "start", Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddStoreCard(t, s, req1, cTurn.Claim, "Implement A", nil)
	if err := s.FinishACP(t.Context(), cTurn, ""); err != nil {
		t.Fatal(err)
	}

	// Developer claims and starts running on v1 (with MaxConcurrent=2 so req2 is not blocking req1),
	// moves card to development, and records receipt key.
	_ = mustClaimACPWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 2}, req2, domain.Coordinator)
	devTurn := mustClaimACPWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 2}, req1, card.ID)
	mustStartPromptAndCheckGoal(t, s, devTurn, view.Goal.ID, 1, "dev-sess-v1", "prof-dev-1")
	devMoveKey := uuid.NewV4().String()
	devMoveIn := RequestInput{State: "development", ExpectedVersion: 1}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: card.ID, CardID: card.ID, Action: "move", Claim: devTurn.Claim}, devMoveKey, devMoveIn); err != nil {
		t.Fatal(err)
	}

	// Simulate conditions revision to v2, owner approval of v2, AND a session switch on the row.
	mustReviseEpicGoal(t, s, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
		ProjectID:       proj,
		ExpectedVersion: 1,
		Goal:            "Revised goal v2",
		Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "Stricter cache rule", Required: true}},
		Boundaries:      []string{"Local only"},
		DeliveryScope:   linkedPairDeliveryScope("A v2", "B v2"),
	})
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: proj, ExpectedVersion: 2, Decision: domain.EpicGoalDecisionApproved,
	})
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET session='dev-sess-switched' WHERE request_id=? AND participant=?", req1, card.ID); err != nil {
		t.Fatal(err)
	}

	// Stale v1 turn MUST NOT submit result, mutate, or even replay its earlier receipt key.
	sha := strings.Repeat("a", 40)
	assertStaleV1MoveRejected(t, s, req1, card.ID, devTurn.Claim, sha, devMoveKey, devMoveIn)

	// Stopping the stale v1 process via FinishACPWithObservation MUST succeed,
	// record turn outcome in acp_turns, free the slot (idle, not blocked), and
	// allow a fresh v2 claim on req1 immediately.
	if err := s.FinishACPWithObservation(t.Context(), devTurn, "stopped after goal v2", ACPTurnFinish{
		FailureKind:    "non_end_turn",
		PromptFinished: false,
	}); err != nil {
		t.Fatalf("FinishACPWithObservation on stale v1 turn: %v", err)
	}
	turnRec, err := s.ACPTurn(t.Context(), devTurn.Claim)
	if err != nil {
		t.Fatal(err)
	}
	if turnRec.Status != "closed" || turnRec.Blocked || turnRec.ApprovedGoalVersion == nil || *turnRec.ApprovedGoalVersion != 1 {
		t.Fatalf("unexpected closed stale turn record: %+v", turnRec)
	}

	// Fresh claim on req1 is pinned to v2 and can submit under v2.
	v2Turn := mustClaimACPWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 2}, req1, card.ID)
	mustStartPromptAndCheckGoal(t, s, v2Turn, view.Goal.ID, 2, "dev-sess-v2", "prof-dev-2")
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: card.ID, CardID: card.ID, Action: "move", Claim: v2Turn.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: 2, Revision: sha,
	}); err != nil {
		t.Fatalf("v2 turn submission failed: %v", err)
	}
	if err := s.FinishACP(t.Context(), v2Turn, ""); err != nil {
		t.Fatal(err)
	}
}

func assertStaleV1MoveRejected(t *testing.T, s *Store, reqID, cardID, claim, sha, replayKey string, replayIn RequestInput) {
	t.Helper()
	reviewTarget := RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move", Claim: claim}
	reviewIn := RequestInput{State: "review", ExpectedVersion: 2, Revision: sha}
	_, err := s.MutateRequest(t.Context(), reviewTarget, uuid.NewV4().String(), reviewIn)
	assertStoreErrCode(t, err, "conflict")
	_, err = s.PrepareRequestMutationWithPolicy(t.Context(), reviewTarget, uuid.NewV4().String(), reviewIn, nil)
	assertStoreErrCode(t, err, "conflict")
	_, err = s.MutateRequest(t.Context(), reviewTarget, replayKey, replayIn)
	assertStoreErrCode(t, err, "conflict")
}

func TestEpicGoalStaleSubmissionAndReviewBlockedWithoutClaim(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := createStoreRequest(t, b.s, b.projectID, "Feature with review")
	reqReviewCard := createStoreRequest(t, b.s, b.projectID, "Card in review under v1")
	view := mustCreateEpicGoal(t, b.s, domain.Coordinator, sampleEpicGoalInput(b.projectID,
		EpicGoalRequestBinding{RequestID: reqID, DeliveryItemKey: "feature-a"},
		EpicGoalRequestBinding{RequestID: reqReviewCard, DeliveryItemKey: "feature-b"},
	))
	mustDecideEpicGoal(t, b.s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})

	// Under v1, start request, pin workspace, submit card1 and card2 to done, and queue revmux review.
	b.mutate(reqID, domain.Coordinator, "", "start", RequestInput{})
	if _, _, err := b.s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID:     reqID,
		ProjectRoot:   "/test-review",
		RepoCommonDir: "/test-review/.git",
		BaseRevision:  b.baseSHA,
		Branch:        RequestWorkspaceBranchPrefix + reqID,
		WorktreePath:  "/tmp/wt-" + reqID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.MarkRequestWorkspaceReady(t.Context(), reqID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: "/test-review/.git/worktrees/" + reqID, AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	card1 := b.addCard(reqID, "Done under v1")
	card2 := b.addCard(reqID, "Review under v1")
	sha1 := strings.Repeat("1", 40)
	b.mutate(reqID, card1.ID, card1.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqID, card1.ID, card1.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	b.mutate(reqID, domain.Coordinator, card1.ID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "v1 ok"})
	b.mutate(reqID, card2.ID, card2.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqID, card2.ID, card2.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	b.mutate(reqID, domain.Coordinator, card2.ID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "v1 ok"})
	b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{
		Revision: sha1, Verification: "v1 tests",
		CardVersions: []string{card1.ID + "@4", card2.ID + "@4"},
	})
	// Leave cardR in review state under v1 on the sibling linked request.
	b.mutate(reqReviewCard, domain.Coordinator, "", "start", RequestInput{})
	cardR := b.addCard(reqReviewCard, "Submitted under v1")
	b.mutate(reqReviewCard, cardR.ID, cardR.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqReviewCard, cardR.ID, cardR.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})

	// Revise to v2 -> pending v1 review must be marked error immediately (not stuck pending).
	mustReviseEpicGoal(t, b.s, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
		ProjectID:       b.projectID,
		ExpectedVersion: 1,
		Goal:            "Goal v2",
		Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "v2 criterion", Required: true}},
		Boundaries:      []string{"Local only"},
		DeliveryScope:   linkedPairDeliveryScope("A v2", "B v2"),
	})
	reviews, err := b.s.ListRequestReviews(t.Context(), reqID)
	if err != nil || len(reviews) != 1 || reviews[0].State != domain.RequestReviewError {
		t.Fatalf("expected stale pending review immediately marked error, got %+v err=%v", reviews, err)
	}

	// Approve v2 -> direct calls WITHOUT claim MUST NOT accept v1 card (review->done), request-review, or close.
	mustDecideEpicGoal(t, b.s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: b.projectID, ExpectedVersion: 2, Decision: domain.EpicGoalDecisionApproved,
	})
	_, err = b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqReviewCard, Actor: domain.Coordinator, CardID: cardR.ID, Action: "move"}, uuid.NewV4().String(), RequestInput{
		State: "done", ExpectedVersion: 3, Reason: "try accept v1 under v2",
	})
	assertStoreErrCode(t, err, "conflict")
	_, err = b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "stale v1",
		CardVersions: []string{card1.ID + "@4", card2.ID + "@4"},
	})
	assertStoreErrCode(t, err, "conflict")
	_, err = b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "stale v1", Summary: "stale v1 summary",
		CardVersions: []string{card1.ID + "@4", card2.ID + "@4"},
	})
	assertStoreErrCode(t, err, "conflict")

	// Coordinator CAN return stale v1 cards to development, developer re-submits under v2,
	// coordinator accepts and queues review.
	b.mutate(reqReviewCard, domain.Coordinator, cardR.ID, "move", RequestInput{State: "development", ExpectedVersion: 3, Reason: "return v1 submission for v2"})
	b.mutate(reqID, domain.Coordinator, card1.ID, "move", RequestInput{State: "development", ExpectedVersion: 4, Reason: "redo card1 for goal v2"})
	b.mutate(reqID, domain.Coordinator, card2.ID, "move", RequestInput{State: "development", ExpectedVersion: 4, Reason: "redo card2 for goal v2"})
	sha2 := strings.Repeat("2", 40)
	b.mutate(reqID, card1.ID, card1.ID, "move", RequestInput{State: "review", ExpectedVersion: 5, Revision: sha2})
	b.mutate(reqID, domain.Coordinator, card1.ID, "move", RequestInput{State: "done", ExpectedVersion: 6, Reason: "v2 ok"})
	b.mutate(reqID, card2.ID, card2.ID, "move", RequestInput{State: "review", ExpectedVersion: 5, Revision: sha2})
	b.mutate(reqID, domain.Coordinator, card2.ID, "move", RequestInput{State: "done", ExpectedVersion: 6, Reason: "v2 ok"})
	b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{
		Revision: sha2, Verification: "v2 tests",
		CardVersions: []string{card1.ID + "@7", card2.ID + "@7"},
	})

	claimedRev := mustClaimReviewWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 3}, reqID)

	// Revise to v3 while v2 review is running: FinishReview succeeds (freeing slot)
	// but downgrades passed review to error so it cannot satisfy close.
	mustReviseEpicGoal(t, b.s, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
		ProjectID:       b.projectID,
		ExpectedVersion: 2,
		Goal:            "Goal v3",
		Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "v3 criterion", Required: true}},
		Boundaries:      []string{"Local only"},
		DeliveryScope:   linkedPairDeliveryScope("A v3", "B v3"),
	})
	finishedRev, err := b.s.FinishReview(t.Context(), claimedRev, ReviewFinish{
		State:      domain.RequestReviewPassed,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
	}, 3)
	if err != nil {
		t.Fatalf("FinishReview on superseded running review: %v", err)
	}
	if finishedRev.State != domain.RequestReviewError {
		t.Fatalf("expected superseded running review downgraded to error, got %s", finishedRev.State)
	}
}

func TestEpicGoalConcurrentClaimStartAndRevisionRace(t *testing.T) {
	s := openTest(t)
	proj := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	req1, _, view := createLinkedPair(t, s, proj)
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: proj, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})

	// Claim on v1, then race StartACPPromptWithMeta against revising AND approving v2.
	a, err := s.ClaimACPWithProfile(t.Context(), proj, nil)
	if err != nil || a == nil || a.ApprovedGoalVersion != 1 {
		t.Fatalf("expected v1 claim, got %+v err=%v", a, err)
	}
	var wg sync.WaitGroup
	var startErr error
	gate := make(chan struct{})
	wg.Go(func() {
		<-gate
		startErr = s.StartACPPromptWithMeta(t.Context(), a, "race-sess", "race-prof", ACPTurnStart{})
	})
	wg.Go(func() {
		<-gate
		mustReviseEpicGoal(t, s, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
			ProjectID:       proj,
			ExpectedVersion: 1,
			Goal:            "Race v2",
			Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "v2", Required: true}},
			Boundaries:      []string{"Local only"},
			DeliveryScope:   linkedPairDeliveryScope("A v2", "B v2"),
		})
		mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
			ProjectID: proj, ExpectedVersion: 2, Decision: domain.EpicGoalDecisionApproved,
		})
	})
	close(gate)
	wg.Wait()

	switch {
	case errors.Is(startErr, ErrACPNoLongerReady):
		if err := s.ReleaseACPSetup(t.Context(), a, "race-prof", ACPTurnStart{}); err != nil {
			t.Fatalf("ReleaseACPSetup after race: %v", err)
		}
	case startErr != nil:
		t.Fatalf("unexpected startErr: %v", startErr)
	default:
		// If StartACPPromptWithMeta won the race before v2 committed, the running
		// v1 turn still cannot mutate after v2 and releases cleanly on FinishACP.
		_, mutErr := s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: domain.Coordinator, Action: "start", Claim: a.Claim}, uuid.NewV4().String(), RequestInput{})
		assertStoreErrCode(t, mutErr, "conflict")
		if err := s.FinishACP(t.Context(), a, "stopped after v2"); err != nil {
			t.Fatalf("FinishACP after race: %v", err)
		}
	}

	// Regardless of race winner, slot is free and both linked requests receive v2 claims.
	opt2 := ProjectWorkClaimOptions{MaxConcurrent: 2}
	firstV2, err := s.ClaimProjectWork(t.Context(), proj, opt2)
	if err != nil || firstV2 == nil || firstV2.Assignment == nil || firstV2.Assignment.ApprovedGoalVersion != 2 {
		t.Fatalf("expected first v2 claim after race reconciliation, got %+v err=%v", firstV2, err)
	}
	secondV2, err := s.ClaimProjectWork(t.Context(), proj, opt2)
	if err != nil || secondV2 == nil || secondV2.Assignment == nil || secondV2.Assignment.ApprovedGoalVersion != 2 {
		t.Fatalf("expected second v2 claim after race reconciliation, got %+v err=%v", secondV2, err)
	}
	for _, claim := range []*ACPAssignment{firstV2.Assignment, secondV2.Assignment} {
		if err := s.ReleaseACPSetup(t.Context(), claim, "", ACPTurnStart{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEpicGoalApprovalPreservesIndependentBlock(t *testing.T) {
	s := openTest(t)
	proj := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	req1, req2, view := createLinkedPair(t, s, proj)
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: proj, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})

	// req1 becomes independently blocked (stalled turn with no handoff under v1).
	c1 := mustClaimACPWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 1}, req1, domain.Coordinator)
	if err := s.StartACPPrompt(t.Context(), c1, "sess-block", "prof-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), c1, ""); err != nil {
		t.Fatal(err)
	}
	var phase string
	if err := s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", req1).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("expected req1 blocked, got %q err=%v", phase, err)
	}

	// Revising and approving v2 MUST NOT clear req1's independent block, while req2 remains claimable on v2.
	mustReviseEpicGoal(t, s, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
		ProjectID:       proj,
		ExpectedVersion: 1,
		Goal:            "Goal v2 preserving independent blocks",
		Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "v2", Required: true}},
		Boundaries:      []string{"Local only"},
		DeliveryScope:   linkedPairDeliveryScope("A v2", "B v2"),
	})
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: proj, ExpectedVersion: 2, Decision: domain.EpicGoalDecisionApproved,
	})
	if err := s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", req1).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("v2 approval cleared an independent block: phase=%q err=%v", phase, err)
	}
	opt2 := ProjectWorkClaimOptions{MaxConcurrent: 2}
	c2 := mustClaimACPWork(t, s, proj, opt2, req2, domain.Coordinator)
	if c2.ApprovedGoalVersion != 2 {
		t.Fatalf("expected req2 claimed on v2, got %+v", c2)
	}
	mustClaimNoWork(t, s, proj, opt2, "blocked req1 must remain excluded after v2 approval")
}

func createEpicKeyRequest(t *testing.T, s *Store, projectID, goal, epicKey string) string {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID, Goal: goal, EpicKey: epicKey,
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

// TestEpicGoalStaleClaimBlockedOnEpicChannelMutations guards against a stale v1
// running claim on an explicitly linked request with epic_key publishing or
// advancing the epic channel read cursor after conditions revise to v2 (which
// would hide unread sibling decisions from the replacement v2 turn), while
// keeping read-only ReadEpicChannel, unlinked epic_key-only requests, and safe
// FinishACPWithObservation working.
func TestEpicGoalStaleClaimBlockedOnEpicChannelMutations(t *testing.T) {
	s := openTest(t)
	proj := addStoreProject(t, s, t.TempDir(), domain.ReviewModeCoordinator)
	const epicKey = "epic-channel-guard"
	reqLinked := createEpicKeyRequest(t, s, proj, "Linked feature A", epicKey)
	reqPlain := createEpicKeyRequest(t, s, proj, "Unlinked epic_key-only sibling", epicKey)

	view := mustCreateEpicGoal(t, s, domain.Coordinator, CreateEpicGoalInput{
		ProjectID:  proj,
		EpicKey:    epicKey,
		Goal:       "Linked goal with epic channel",
		Criteria:   []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "required", Required: true}},
		Boundaries: []string{"Local only"},
		DeliveryScope: []domain.EpicGoalDeliveryItem{
			{Key: "feature-a", Title: "A", CriteriaIDs: []string{"auth-cache"}},
		},
		Requests: []EpicGoalRequestBinding{{RequestID: reqLinked, DeliveryItemKey: "feature-a"}},
	})
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: proj, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})

	opt2 := ProjectWorkClaimOptions{MaxConcurrent: 2}
	linkedV1 := mustClaimACPWork(t, s, proj, opt2, reqLinked, domain.Coordinator)
	mustStartPromptAndCheckGoal(t, s, linkedV1, view.Goal.ID, 1, "linked-v1", "prof-1")
	plainTurn := mustClaimACPWork(t, s, proj, opt2, reqPlain, domain.Coordinator)
	if err := s.StartACPPrompt(t.Context(), plainTurn, "plain-sess", "prof-1"); err != nil {
		t.Fatal(err)
	}

	// Linked v1 publishes seq 1 (recording receipt key), unlinked sibling publishes seq 2.
	pubKey := uuid.NewV4().String()
	pubIn := PublishEpicChannelInput{Text: "v1 decision"}
	linkedTarget := RequestTarget{RequestID: reqLinked, Actor: domain.Coordinator, Claim: linkedV1.Claim}
	if _, err := s.PublishEpicChannelMessage(t.Context(), linkedTarget, pubKey, pubIn); err != nil {
		t.Fatalf("v1 publish: %v", err)
	}
	plainTarget := RequestTarget{RequestID: reqPlain, Actor: domain.Coordinator, Claim: plainTurn.Claim}
	if _, err := s.PublishEpicChannelMessage(t.Context(), plainTarget, uuid.NewV4().String(), PublishEpicChannelInput{Text: "sibling decision seq 2"}); err != nil {
		t.Fatalf("plain publish: %v", err)
	}

	// Revise to v2 and approve v2 while linkedV1 is still running.
	mustReviseEpicGoal(t, s, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
		ProjectID:       proj,
		ExpectedVersion: 1,
		Goal:            "Linked goal v2",
		Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "required v2", Required: true}},
		Boundaries:      []string{"Local only"},
		DeliveryScope:   []domain.EpicGoalDeliveryItem{{Key: "feature-a", Title: "A v2", CriteriaIDs: []string{"auth-cache"}}},
	})
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: proj, ExpectedVersion: 2, Decision: domain.EpicGoalDecisionApproved,
	})

	// Stale v1 claim MUST NOT publish (new key or receipt replay) or ack (hiding seq 2),
	// while ReadEpicChannel remains allowed and unlinked epic_key-only sibling is unaffected.
	_, err := s.PublishEpicChannelMessage(t.Context(), linkedTarget, uuid.NewV4().String(), PublishEpicChannelInput{Text: "stale v1 publish"})
	assertStoreErrCode(t, err, "conflict")
	_, err = s.PublishEpicChannelMessage(t.Context(), linkedTarget, pubKey, pubIn)
	assertStoreErrCode(t, err, "conflict")
	_, err = s.AckEpicChannel(t.Context(), linkedTarget, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 2})
	assertStoreErrCode(t, err, "conflict")
	page, err := s.ReadEpicChannel(t.Context(), linkedTarget, EpicChannelQuery{Mode: domain.EpicChannelModeUnread})
	if err != nil || page.ReadSeq != 0 || len(page.Items) != 2 {
		t.Fatalf("stale claim ReadEpicChannel must stay read-only with cursor untouched, got %+v err=%v", page, err)
	}
	if _, err := s.AckEpicChannel(t.Context(), plainTarget, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 2}); err != nil {
		t.Fatalf("unlinked epic_key-only ack must stay allowed: %v", err)
	}
	if _, err := s.PublishEpicChannelMessage(t.Context(), plainTarget, uuid.NewV4().String(), PublishEpicChannelInput{Text: "plain seq 3"}); err != nil {
		t.Fatalf("unlinked epic_key-only publish must stay allowed: %v", err)
	}

	// Safe FinishACPWithObservation releases slot and next v2 turn still sees all unread decisions.
	if err := s.FinishACPWithObservation(t.Context(), linkedV1, "stopped after v2", ACPTurnFinish{FailureKind: "non_end_turn"}); err != nil {
		t.Fatalf("FinishACPWithObservation on stale v1: %v", err)
	}
	linkedV2 := mustClaimACPWork(t, s, proj, opt2, reqLinked, domain.Coordinator)
	mustStartPromptAndCheckGoal(t, s, linkedV2, view.Goal.ID, 2, "linked-v2", "prof-2")
	v2Target := RequestTarget{RequestID: reqLinked, Actor: domain.Coordinator, Claim: linkedV2.Claim}
	v2Page, err := s.ReadEpicChannel(t.Context(), v2Target, EpicChannelQuery{Mode: domain.EpicChannelModeUnread})
	if err != nil || v2Page.ReadSeq != 0 || len(v2Page.Items) != 3 {
		t.Fatalf("v2 turn must observe all 3 unread messages untouched, got %+v err=%v", v2Page, err)
	}
	if _, err := s.AckEpicChannel(t.Context(), v2Target, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 3}); err != nil {
		t.Fatalf("v2 ack failed: %v", err)
	}
	if _, err := s.PublishEpicChannelMessage(t.Context(), v2Target, uuid.NewV4().String(), PublishEpicChannelInput{Text: "v2 decision"}); err != nil {
		t.Fatalf("v2 publish failed: %v", err)
	}
}
