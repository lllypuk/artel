package store

import (
	"context"
	"encoding/json"
	"errors"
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
	b.mutateExpectErr(child, domain.Coordinator, "", "start", RequestInput{ExpectedEpicVersion: int64Ptr(decision.ExpectedVersion)}, "conflict")
	opts := ProjectWorkClaimOptions{MaxConcurrent: 3}
	first := mustClaimACPWork(t, b.s, b.projectID, opts, a, domain.Coordinator)
	independent := mustClaimACPWork(t, b.s, b.projectID, opts, other, domain.Coordinator)
	mustClaimNoWork(t, b.s, b.projectID, opts, "unfinished prerequisite")
	mustStartAndFinishACP(t, b.s, first, "first", func() {
		b.mutate(a, domain.Coordinator, "", "start", RequestInput{ExpectedEpicVersion: int64Ptr(1)})
		sha := strings.Repeat("a", 40)
		card := b.addDoneCardForVersion(a, sha, int64Ptr(1))
		mustSaveRequestPlan(t, b.s, RequestTarget{Actor: domain.Coordinator, RequestID: a, Claim: first.Claim}, uuid.NewV4().String(), SaveRequestPlanInput{Text: "check role", CardIDs: []string{card.ID}})
		b.mutate(a, domain.Coordinator, "", "close", RequestInput{ExpectedEpicVersion: int64Ptr(1), Revision: sha, Verification: "passed", Summary: "done"})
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
	for _, link := range next.Requests {
		want := int64(0)
		if link.RequestID == other {
			want = 1
		}
		if link.GoalVersion != want {
			t.Fatalf("suspended version in proposal: %+v", link)
		}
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
	b.mutateExpectErr(child, domain.Coordinator, "", "start", RequestInput{ExpectedEpicVersion: int64Ptr(decision.ExpectedVersion)}, "conflict")
	target.RequestID, target.Claim = other, independent.Claim
	if _, err = b.s.MutateRequest(t.Context(), target, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	b.mutateExpectErr(other, domain.Coordinator, "", "add-card", RequestInput{Title: "audit", ExpectedEpicVersion: int64Ptr(3)}, "conflict")
	b.mutate(other, domain.Coordinator, "", "add-card", RequestInput{Title: "audit", ExpectedEpicVersion: int64Ptr(1)})
	view, err := b.s.ReadEpicGoal(t.Context(), b.projectID, id)
	if err != nil || !slices.Equal(view.Plans, []domain.EpicPlanRef{{RequestID: a, Version: 1, GoalVersion: 1}}) || len(view.Decisions) != 2 {
		t.Fatalf("history changed: %+v %v", view, err)
	}
	if !slices.Equal(view.Versions[1].Requests, reorder.Requests) || !slices.Equal(view.Versions[2].Requests, next.Requests) || !slices.Equal(view.Decisions[0].Requests, dec.Requests) {
		t.Fatal("old proposal or approval links mutated")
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
	sha := strings.Repeat("a", 40)
	mustEnqueueEpicResearch(t, b.s, id, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))
	claimed := mustClaimResearchWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true}, id)
	if err := b.s.StartEpicResearchPrompt(t.Context(), claimed); err != nil {
		t.Fatal(err)
	}
	turn := EpicResearchTurn{
		ProjectID: b.projectID, GoalID: id, TurnID: claimed.AttemptID, BaseSHA: sha,
		ExpectedVersion: 0, Claim: claimed.Claim, DecisionID: claimed.DecisionID, Binding: claimed.Binding,
	}
	if _, err := b.s.ReviseEpicGoalVersion(t.Context(), domain.Coordinator, id, turn.TurnID, in); err == nil {
		t.Fatal("unchecked proposal accepted")
	}
	f := researchFixture{turn, in}
	for _, bad := range []EpicResearchVerifier{nil, f} {
		badTurn := turn
		badTurn.BaseSHA = strings.Repeat("b", 40)
		if _, err := b.s.AcceptEpicResearch(t.Context(), badTurn, bad); err == nil {
			t.Fatal("unchecked or substituted research accepted")
		}
	}
	// Empty claim and foreign claim must both be rejected without creating a version.
	emptyClaim := turn
	emptyClaim.Claim = ""
	if _, err := b.s.AcceptEpicResearch(t.Context(), emptyClaim, researchFixture{emptyClaim, in}); err == nil {
		t.Fatal("empty claim accepted")
	}
	foreignClaim := turn
	foreignClaim.Claim = uuid.NewV4().String()
	if _, err := b.s.AcceptEpicResearch(t.Context(), foreignClaim, researchFixture{foreignClaim, in}); !errors.Is(err, ErrBackgroundOperationStateMismatch) {
		t.Fatalf("expected mismatch on foreign claim, got %v", err)
	}
	res1, err := b.s.AcceptEpicResearch(t.Context(), f.checked, f)
	if err != nil {
		t.Fatal(err)
	}
	// Exact replay returns the recorded receipt without duplicating versions.
	res2, err := b.s.AcceptEpicResearch(t.Context(), f.checked, f)
	if err != nil || string(res1.Body) != string(res2.Body) {
		t.Fatalf("expected exact replay after completion, got err=%v", err)
	}
	view, err := b.s.ReadEpicGoal(t.Context(), b.projectID, id)
	if err != nil || view.Goal.CurrentVersion != 1 || view.Research == nil ||
		view.Research.State != domain.EpicResearchProposed || view.Research.ProducedVersion != 1 {
		t.Fatalf("unexpected goal view after AcceptEpicResearch: %+v err=%v", view, err)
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

func TestExplicitGoalRejectsItemDependencies(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	id := createStoreRequest(t, b.s, b.projectID, "Explicit request")
	in := sampleEpicGoalInput(b.projectID, EpicGoalRequestBinding{RequestID: id, DeliveryItemKey: "feature-a"})
	in.DeliveryScope[1].DependsOn = []string{"feature-a"}
	_, err := b.s.CreateEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), in)
	assertStoreErrCode(t, err, "invalid_request")
	in.DeliveryScope[1].DependsOn = nil
	view := mustCreateEpicGoal(t, b.s, domain.RequestOwner, in)
	in.DeliveryScope[1].DependsOn = []string{"feature-a"}
	_, err = b.s.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, view.Goal.ID, uuid.NewV4().String(), ReviseEpicGoalVersionInput{
		ProjectID: b.projectID, ExpectedVersion: 1, Goal: in.Goal, Criteria: in.Criteria, Boundaries: in.Boundaries, DeliveryScope: in.DeliveryScope,
	})
	assertStoreErrCode(t, err, "invalid_request")
}

func TestManagedGoalStaleDelivery(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	if _, err := b.s.SetProjectDeliveryPolicy(t.Context(), b.projectID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{PublishBranch: boolVal(true), CreatePullRequest: boolVal(true)}); err != nil {
		t.Fatal(err)
	}
	id, in := newEpicBrief(t, b)
	in.DeliveryScope = in.DeliveryScope[:1]
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	approve := DecideEpicGoalInput{ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved}
	req := mustDecideEpicGoal(t, b.s, domain.RequestOwner, id, "", approve).Requests[0].RequestID
	b.startReadyRequest(req, int64Ptr(1))
	rev := strings.Repeat("a", 40)
	b.addDoneCardForVersion(req, rev, int64Ptr(1))
	b.mutate(req, domain.Coordinator, "", "close", RequestInput{ExpectedEpicVersion: int64Ptr(1), Revision: rev, Verification: "passed", Summary: "done"})
	prepare := func() error {
		_, err := b.s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{RequestID: req, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch, ExpectedRevision: rev})
		return err
	}
	if err := prepare(); err != nil {
		t.Fatalf("fresh result: %v", err)
	}
	group := mustCreateSeparatePRGroup(t, b.s, b.projectID, []domain.DeliveryGroupMemberSpec{{RequestID: req}})
	if group.Members[0].Readiness != domain.DeliveryMemberReadinessReady {
		t.Fatalf("fresh group member: %+v", group.Members[0])
	}
	in.ExpectedVersion = 1
	in.Criteria[0].Check = "also check replicas"
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	for _, reapproved := range []bool{false, true} {
		if reapproved {
			approve.ExpectedVersion = 2
			mustDecideEpicGoal(t, b.s, domain.RequestOwner, id, "", approve)
		}
		assertStoreErrCode(t, prepare(), "conflict")
		live, err := b.s.DeliveryGroupDetail(t.Context(), group.Group.ID)
		if err != nil || live.Members[0].Readiness != domain.DeliveryMemberReadinessBlocked || live.Members[0].BlockedReason != "stale_epic_result" || live.Units[0].ReadinessState != domain.DeliveryUnitReadinessBlockedMember {
			t.Fatalf("stale group reapproved=%v: %+v %v", reapproved, live.Members, err)
		}
	}
}

func TestManagedGoalDirectWriteRechecksAndReceipts(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	id, in := newEpicBrief(t, b)
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	approve := DecideEpicGoalInput{ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved}
	decision := mustDecideEpicGoal(t, b.s, domain.RequestOwner, id, "", approve)
	var req string
	for _, link := range decision.Requests {
		if link.DeliveryItemKey == "feature-a" {
			req = link.RequestID
		}
	}
	b.startReadyRequest(req, int64Ptr(1))
	var card domain.RequestCard
	if err := json.Unmarshal(b.mutate(req, domain.Coordinator, "", "add-card", RequestInput{ExpectedEpicVersion: int64Ptr(1), Title: "first"}).Body, &card); err != nil {
		t.Fatal(err)
	}
	coord := RequestTarget{Actor: domain.Coordinator, RequestID: req}
	planKey := uuid.NewV4().String()
	planInput := SaveRequestPlanInput{ExpectedEpicVersion: int64Ptr(1), Text: "first plan", CardIDs: []string{card.ID}}
	mustSaveRequestPlan(t, b.s, coord, planKey, planInput)
	dev := RequestTarget{Actor: card.ID, RequestID: req, CardID: card.ID, Action: "move"}
	devKey := uuid.NewV4().String()
	start := RequestInput{ExpectedEpicVersion: int64Ptr(1), State: "development", ExpectedVersion: 1}
	if _, err := b.s.MutateRequest(t.Context(), dev, devKey, start); err != nil {
		t.Fatal(err)
	}
	key := uuid.NewV4().String()
	submit := RequestInput{ExpectedEpicVersion: int64Ptr(1), State: "review", ExpectedVersion: 2, Revision: strings.Repeat("b", 40)}
	prepared, err := b.s.PrepareRequestMutationWithPolicy(t.Context(), dev, key, submit, nil)
	if err != nil || prepared.EpicGoalBinding == nil {
		t.Fatalf("prepare: %v", err)
	}
	in.ExpectedVersion = 1
	in.Goal = "changed conditions"
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	b.mutate(req, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "wait for approval"})
	approve.ExpectedVersion = 2
	mustDecideEpicGoal(t, b.s, domain.RequestOwner, id, "", approve)
	_, err = b.s.MutateRequestVerified(t.Context(), dev, key, submit, &RequestCommitGuard{ExpectedEpicGoalBinding: prepared.EpicGoalBinding})
	assertStoreErrCode(t, err, "conflict")
	for _, version := range []*int64{nil, int64Ptr(1)} {
		submit.ExpectedEpicVersion = version
		_, err = b.s.PrepareRequestMutationWithPolicy(t.Context(), dev, key, submit, nil)
		assertStoreErrCode(t, err, "conflict")
		_, err = b.s.MutateRequest(t.Context(), dev, key, submit)
		assertStoreErrCode(t, err, "conflict")
	}
	// The old pin cannot replay under new conditions. Changing the pin with
	// the old key must also conflict because it changes the payload.
	for _, version := range []int64{1, 2} {
		planInput.ExpectedEpicVersion = int64Ptr(version)
		start.ExpectedEpicVersion = int64Ptr(version)
		_, err = b.s.SaveRequestPlan(t.Context(), coord, planKey, planInput)
		assertStoreErrCode(t, err, "conflict")
		_, err = b.s.MutateRequest(t.Context(), dev, devKey, start)
		assertStoreErrCode(t, err, "conflict")
	}
}

func assertAcceptEpicResearchRollbackOnReceiptFault(t *testing.T, b *reviewStoreBoard, sha string) {
	t.Helper()
	goalID, propIn := newEpicBrief(t, b)
	mustEnqueueEpicResearch(t, b.s, goalID, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))
	claimed := mustClaimResearchWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true}, goalID)
	if err := b.s.StartEpicResearchPrompt(t.Context(), claimed); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(t.Context(),
		`CREATE TRIGGER fail_research_receipt BEFORE INSERT ON mutation_receipts
 WHEN NEW.path='research' BEGIN SELECT raise(ABORT,'receipt fault'); END`); err != nil {
		t.Fatal(err)
	}
	turn := EpicResearchTurn{
		ProjectID: b.projectID, GoalID: goalID, TurnID: claimed.AttemptID,
		BaseSHA: sha, ExpectedVersion: 0, Claim: claimed.Claim, DecisionID: claimed.DecisionID, Binding: claimed.Binding,
	}
	if _, err := b.s.AcceptEpicResearch(t.Context(), turn, researchFixture{checked: turn, proposal: propIn}); err == nil || !strings.Contains(err.Error(), "receipt fault") {
		t.Fatalf("expected receipt fault rollback, got %v", err)
	}
	if _, err := b.s.db.ExecContext(t.Context(), "DROP TRIGGER fail_research_receipt"); err != nil {
		t.Fatal(err)
	}
	view, err := b.s.ReadEpicGoal(t.Context(), b.projectID, goalID)
	if err != nil || view.Goal.CurrentVersion != 0 || len(view.Versions) != 0 ||
		view.Research == nil || view.Research.State != domain.EpicResearchRunning {
		t.Fatalf("partial commit after receipt failure: %+v err=%v", view, err)
	}
	if err := b.s.FinishEpicResearch(t.Context(), claimed, domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, "cleanup"); err != nil {
		t.Fatal(err)
	}
}

func assertAcceptEpicResearchRejectsStaleAndWrongClaim(t *testing.T, b *reviewStoreBoard, sha string) {
	t.Helper()
	goalID, propIn := newEpicBrief(t, b)
	mustEnqueueEpicResearch(t, b.s, goalID, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))
	claimed := mustClaimResearchWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true}, goalID)
	if err := b.s.StartEpicResearchPrompt(t.Context(), claimed); err != nil {
		t.Fatal(err)
	}
	// Wrong claim must fail without creating a version.
	wrongClaimTurn := EpicResearchTurn{
		ProjectID: b.projectID, GoalID: goalID, TurnID: claimed.AttemptID,
		BaseSHA: sha, ExpectedVersion: 0, Claim: uuid.NewV4().String(), DecisionID: claimed.DecisionID, Binding: claimed.Binding,
	}
	if _, err := b.s.AcceptEpicResearch(t.Context(), wrongClaimTurn, researchFixture{checked: wrongClaimTurn, proposal: propIn}); !errors.Is(err, ErrBackgroundOperationStateMismatch) {
		t.Fatalf("expected mismatch on wrong claim, got %v", err)
	}
	// Concurrent manual proposal makes the running research stale before acceptance.
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, goalID, propIn)
	liveTurn := EpicResearchTurn{
		ProjectID: b.projectID, GoalID: goalID, TurnID: claimed.AttemptID,
		BaseSHA: sha, ExpectedVersion: 0, Claim: claimed.Claim, DecisionID: claimed.DecisionID, Binding: claimed.Binding,
	}
	var staleErr *EpicResearchStaleError
	_, err := b.s.AcceptEpicResearch(t.Context(), liveTurn, researchFixture{checked: liveTurn, proposal: propIn})
	if !errors.As(err, &staleErr) || staleErr.State != domain.BackgroundOperationSuperseded || staleErr.ReasonCode != "goal_version_changed" {
		t.Fatalf("expected stale version error, got %v", err)
	}
	view, err := b.s.ReadEpicGoal(t.Context(), b.projectID, goalID)
	if err != nil || view.Goal.CurrentVersion != 1 || view.Versions[0].CreatedBy != domain.RequestOwner {
		t.Fatalf("manual version overwritten by stale research: %+v err=%v", view, err)
	}
}

// TestAcceptEpicResearchAtomicCompletionReceiptIsolationAndRollback verifies
// that a client reusing the visible attempt_id as its own Idempotency-Key
// cannot block AcceptEpicResearch, that version + receipt + attempt completion
// commit atomically, and that receipt faults, claim mismatches, or concurrent
// manual revisions roll back without creating a version.
func TestAcceptEpicResearchAtomicCompletionReceiptIsolationAndRollback(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	sha := strings.Repeat("a", 40)

	goalID, propIn := newEpicBrief(t, b)
	_, att := mustEnqueueEpicResearch(t, b.s, goalID, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))

	// A client observes att.AttemptID in show and reuses that exact UUID as an
	// idempotency key on an unrelated mutation before research finishes.
	if _, err := b.s.RequestEpicGoal(t.Context(), domain.RequestOwner, att.AttemptID, RequestEpicGoalInput{
		ProjectID: b.projectID, Brief: "Unrelated client goal reusing attempt_id key",
	}); err != nil {
		t.Fatal(err)
	}

	claimed := mustClaimResearchWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true}, goalID)
	if err := b.s.StartEpicResearchPrompt(t.Context(), claimed); err != nil {
		t.Fatal(err)
	}
	turn := EpicResearchTurn{
		ProjectID: b.projectID, GoalID: goalID, TurnID: claimed.AttemptID,
		BaseSHA: sha, ExpectedVersion: 0, Claim: claimed.Claim, DecisionID: claimed.DecisionID, Binding: claimed.Binding,
	}
	res1, err := b.s.AcceptEpicResearch(t.Context(), turn, researchFixture{checked: turn, proposal: propIn})
	if err != nil {
		t.Fatalf("AcceptEpicResearch blocked by client key collision: %v", err)
	}
	// Replaying AcceptEpicResearch with the same turn returns the cached receipt without adding a second version.
	res2, err := b.s.AcceptEpicResearch(t.Context(), turn, researchFixture{checked: turn, proposal: propIn})
	if err != nil || string(res1.Body) != string(res2.Body) {
		t.Fatalf("AcceptEpicResearch replay mismatch: err=%v", err)
	}
	view, err := b.s.ReadEpicGoal(t.Context(), b.projectID, goalID)
	if err != nil || view.Goal.CurrentVersion != 1 || len(view.Versions) != 1 ||
		view.Versions[0].ResearchTurnID != att.AttemptID || view.Versions[0].ResearchBaseSHA != sha ||
		view.Research == nil || view.Research.State != domain.EpicResearchProposed || view.Research.ProducedVersion != 1 {
		t.Fatalf("unexpected atomic research result view: %+v err=%v", view, err)
	}

	assertAcceptEpicResearchRollbackOnReceiptFault(t, b, sha)
	assertAcceptEpicResearchRejectsStaleAndWrongClaim(t, b, sha)
}
