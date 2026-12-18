package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func newEpicBrief(t *testing.T, b *reviewStoreBoard) (string, ReviseEpicGoalVersionInput) {
	t.Helper()
	in := sampleEpicGoalInput(b.projectID)
	res, err := b.s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{ProjectID: b.projectID, Brief: "Revoke live access", EpicKey: in.EpicKey})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err = json.Unmarshal(res.Body, &goal); err != nil {
		t.Fatal(err)
	}
	in.Criteria[0].Check = "Existing session is denied"
	in.Criteria[1].Check = "Read recorded audit entry"
	in.DeliveryScope[1].DependsOn = []string{"feature-a"}
	return goal.ID, ReviseEpicGoalVersionInput{ProjectID: b.projectID, Goal: in.Goal, Criteria: in.Criteria, Boundaries: in.Boundaries, DeliveryScope: in.DeliveryScope}
}

func TestManagedGoalValidationAndRollback(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	id, in := newEpicBrief(t, b)
	propose := func() {
		t.Helper()
		if _, err := b.s.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, id, uuid.NewV4().String(), in); err == nil {
			t.Fatal("invalid proposal accepted")
		}
	}
	in.DeliveryScope[0].DependsOn = []string{"feature-b"}
	propose()
	in.DeliveryScope[0].DependsOn = []string{"missing"}
	propose()
	in.DeliveryScope[0].DependsOn = nil
	in.DeliveryScope[0].CriteriaIDs = []string{"audit-log"}
	propose()
	in.DeliveryScope[0].CriteriaIDs = []string{"auth-cache"}
	in.Criteria[0].Check = ""
	propose()
	in.Criteria[0].Check = "deny"
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	_, err := b.s.db.ExecContext(t.Context(), `CREATE TRIGGER fail_second BEFORE INSERT ON work_requests
 WHEN (SELECT count(*) FROM work_requests)=1 BEGIN SELECT raise(ABORT,'second insert'); END`)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.NewV4().String()
	decision := DecideEpicGoalInput{ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved}
	if _, err = b.s.DecideEpicGoal(t.Context(), domain.RequestOwner, id, key, decision); err == nil || !strings.Contains(err.Error(), "second insert") {
		t.Fatalf("expected failure during second request: %v", err)
	}
	var total int
	err = b.s.db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM work_requests)+(SELECT count(*) FROM epic_goal_requests)+
 (SELECT count(*) FROM acp_assignments)+(SELECT count(*) FROM acp_request_queue)+(SELECT count(*) FROM epic_goal_decisions)+
 (SELECT count(*) FROM mutation_receipts WHERE key=?)`, key).Scan(&total)
	if err != nil || total != 0 {
		t.Fatalf("partial approval: %d %v", total, err)
	}
	if _, err = b.s.db.ExecContext(t.Context(), "DROP TRIGGER fail_second"); err != nil {
		t.Fatal(err)
	}
	if len(mustDecideEpicGoal(t, b.s, domain.RequestOwner, id, key, decision).Requests) != 2 {
		t.Fatal("retry did not create both requests")
	}
}

func TestManagedGoalDependencyAndResultVersions(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	id, in := newEpicBrief(t, b)
	in.DeliveryScope = append(in.DeliveryScope, domain.EpicGoalDeliveryItem{Key: "independent", Title: "Separate audit", CriteriaIDs: []string{"audit-log"}})
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	decision := DecideEpicGoalInput{ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved}
	dec := mustDecideEpicGoal(t, b.s, domain.RequestOwner, id, "", decision)
	ids := map[string]string{}
	for _, l := range dec.Requests {
		ids[l.DeliveryItemKey] = l.RequestID
	}
	a, child, other := ids["feature-a"], ids["feature-b"], ids["independent"]
	b.mutateExpectErr(child, domain.Coordinator, "", "start", RequestInput{}, "conflict")
	opts := ProjectWorkClaimOptions{MaxConcurrent: 3}
	first := mustClaimACPWork(t, b.s, b.projectID, opts, a, domain.Coordinator)
	independent := mustClaimACPWork(t, b.s, b.projectID, opts, other, domain.Coordinator)
	mustClaimNoWork(t, b.s, b.projectID, opts, "unfinished prerequisite")
	mustStartAndFinishACP(t, b.s, first, "first", func() {
		b.mutate(a, domain.Coordinator, "", "start", RequestInput{})
		sha := strings.Repeat("a", 40)
		card := b.addDoneCard(a, sha)
		mustSaveRequestPlan(t, b.s, RequestTarget{Actor: domain.Coordinator, RequestID: a}, uuid.NewV4().String(), SaveRequestPlanInput{Text: "check role", CardIDs: []string{card.ID}})
		b.mutate(a, domain.Coordinator, "", "close", RequestInput{Revision: sha, Verification: "passed", Summary: "done"})
	})
	dependent := mustClaimACPWork(t, b.s, b.projectID, opts, child, domain.Coordinator)
	in.ExpectedVersion = 1
	slices.Reverse(in.DeliveryScope)
	reorder := mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	if len(reorder.Diff.AffectedItems) != 0 {
		t.Fatal("reordering changed conditions")
	}
	mustStartPromptAndCheckGoal(t, b.s, dependent, id, 1, "child", "pk")
	in.ExpectedVersion = 2
	in.Criteria[0].Check = "deny even on replica"
	next := mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	if !slices.Equal(next.Diff.AffectedItems, []string{"feature-a", "feature-b"}) {
		t.Fatalf("wrong impact %+v", next.Diff)
	}
	mustStartPromptAndCheckGoal(t, b.s, independent, id, 1, "other", "pk")
	decision.ExpectedVersion = 3
	newer := mustDecideEpicGoal(t, b.s, domain.RequestOwner, id, "", decision)
	for _, link := range newer.Requests {
		if ids[link.DeliveryItemKey] != link.RequestID {
			t.Fatal("request replaced")
		}
	}
	target := RequestTarget{Actor: domain.Coordinator, Action: "start", RequestID: child, Claim: dependent.Claim}
	_, err := b.s.MutateRequest(t.Context(), target, uuid.NewV4().String(), RequestInput{})
	assertStoreErrCode(t, err, "conflict")
	b.mutateExpectErr(child, domain.Coordinator, "", "start", RequestInput{}, "conflict")
	target.RequestID, target.Claim = other, independent.Claim
	if _, err = b.s.MutateRequest(t.Context(), target, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	view, err := b.s.ReadEpicGoal(t.Context(), b.projectID, id)
	if err != nil || !slices.Equal(view.Plans, []domain.EpicPlanRef{{RequestID: a, Version: 1, GoalVersion: 1}}) || len(view.Decisions) != 2 {
		t.Fatalf("history changed: %+v %v", view, err)
	}
}

type researchFixture struct {
	checked  EpicResearchTurn
	proposal ReviseEpicGoalVersionInput
}

func (f researchFixture) VerifiedProposal(context.Context, EpicResearchTurn) (EpicResearchTurn, ReviseEpicGoalVersionInput, error) {
	return f.checked, f.proposal, nil
}

func TestManagedGoalResearchBinding(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	id, in := newEpicBrief(t, b)
	turn := EpicResearchTurn{ProjectID: b.projectID, GoalID: id, TurnID: uuid.NewV4().String(), BaseSHA: strings.Repeat("a", 40)}
	if _, err := b.s.ReviseEpicGoalVersion(t.Context(), domain.Coordinator, id, turn.TurnID, in); err == nil {
		t.Fatal("unchecked proposal accepted")
	}
	f := researchFixture{turn, in}
	for _, bad := range []EpicResearchVerifier{nil, f} {
		turn.BaseSHA = strings.Repeat("b", 40)
		if _, err := b.s.AcceptEpicResearch(t.Context(), turn, bad); err == nil {
			t.Fatal("unchecked or substituted research accepted")
		}
	}
	if _, err := b.s.AcceptEpicResearch(t.Context(), f.checked, f); err != nil {
		t.Fatal(err)
	}
	mustClaimNoWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 1}, "research started implementation")
}

func TestManagedGoalConcurrentApproval(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	id, in := newEpicBrief(t, b)
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	var wg sync.WaitGroup
	var errs [2]error
	start := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			<-start
			_, errs[i] = b.s.DecideEpicGoal(t.Context(), domain.RequestOwner, id, uuid.NewV4().String(), DecideEpicGoalInput{ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved})
		})
	}
	close(start)
	wg.Wait()
	if errs[0] == nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	assertStoreErrCode(t, errs[0], "conflict")
	view, err := b.s.ReadEpicGoal(t.Context(), b.projectID, id)
	if errs[1] != nil || err != nil || len(view.Decisions) != 1 || len(view.Requests) != 2 {
		t.Fatalf("concurrent approvals: %v %v %+v", errs, err, view)
	}
}
