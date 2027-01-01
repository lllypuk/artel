package store

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func pinReadyCardWorkspaceForTest(t *testing.T, s *Store, proj domain.Project, reqID, cardID, baseSHA string) RequestWorkspace {
	t.Helper()
	ctx := t.Context()
	wtPath := filepath.Join(t.TempDir(), "task-"+cardID)
	ws := RequestWorkspace{
		RequestID:     reqID,
		CardID:        cardID,
		ProjectRoot:   proj.RootPath,
		RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision:  baseSHA,
		Branch:        CardWorkspaceBranchPrefix + cardID,
		WorktreePath:  wtPath,
		State:         RequestWorkspaceBinding,
	}
	if _, _, err := s.PinCardWorkspace(ctx, ws); err != nil {
		t.Fatalf("PinCardWorkspace(%s): %v", cardID, err)
	}
	ready, err := s.MarkCardWorkspaceReady(ctx, cardID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "10",
		GitFileDev: "1", GitFileIno: "11",
		AdminGitDir: filepath.Join(proj.RootPath, ".git", "worktrees", "task-"+cardID),
		AdminMarker: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatalf("MarkCardWorkspaceReady(%s): %v", cardID, err)
	}
	return ready
}

func mustAddTaskResultCard(t *testing.T, s *Store, reqID, title string, deps []string, spec *domain.TaskSpec) domain.RequestCard {
	t.Helper()
	if spec == nil {
		spec = &domain.TaskSpec{
			Subject:            title,
			DeliverableKind:    domain.DeliverableKindGit,
			DeliveryTarget:     domain.DeliveryTargetLocal,
			ExpectedResult:     "Verified deliverable for " + title,
			AcceptanceCriteria: "All requirements met and verified",
			VerificationMethod: "go test ./...",
		}
	}
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Title: title, DependsOn: deps, Spec: spec,
	})
	if err != nil {
		t.Fatalf("add-card %s: %v", title, err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func mustMoveTaskResultCard(t *testing.T, s *Store, reqID, actor, cardID string, in RequestInput) domain.RequestCard {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: actor, RequestID: reqID, CardID: cardID}, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("move card=%s state=%s action=%s: %v", cardID, in.State, in.ReviewAction, err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func createStartedTaskResultRequest(t *testing.T, s *Store, projectID, goal string) domain.Request {
	t.Helper()
	ctx := t.Context()
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID, Goal: goal, ProtocolVersion: domain.RequestProtocolTaskResult,
	})
	if err != nil {
		t.Fatalf("create task_result_v1: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	return req
}

func assertDoneDependentInvalidationAndReverify(t *testing.T, s *Store, proj domain.Project, reqID string, cardB, cardC domain.RequestCard, baseSHA string) (domain.RequestCard, domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	shaB1 := strings.Repeat("b", 40)
	shaB2 := strings.Repeat("2", 40)
	shaC1 := strings.Repeat("c", 40)
	shaC2 := strings.Repeat("3", 40)

	pinReadyCardWorkspaceForTest(t, s, proj, reqID, cardB.ID, baseSHA)
	cardB = mustMoveTaskResultCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cardB = mustMoveTaskResultCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB1, Reason: "impl B v1"})
	cardB = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept B v1"})
	if cardB.State != "done" || cardB.ResultState == nil || cardB.ResultState.AcceptedResultVersion != 1 {
		t.Fatalf("expected B done with result v1, got %+v", cardB)
	}

	pinReadyCardWorkspaceForTest(t, s, proj, reqID, cardC.ID, shaB1)
	cardC = mustMoveTaskResultCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cardC = mustMoveTaskResultCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "review", ExpectedVersion: cardC.Version, Revision: shaC1, Reason: "impl C v1"})
	cardC = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardC.ID, RequestInput{State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept C v1"})
	if cardC.State != "done" || cardC.ResultState == nil || cardC.ResultState.AcceptedResultVersion != 1 {
		t.Fatalf("expected C done with result v1, got %+v", cardC)
	}

	// Rework already-done B -> already-done C is invalidated to review/reverify_required.
	cardB = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{State: "done", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix edge case"})
	cReadVal, err := s.ReadRequest(ctx, RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardC.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	cardC = cReadVal.(domain.RequestCard)
	if cardC.State != "review" || cardC.ReviewStatus != domain.CardReviewStatusReverifyRequired || cardC.ResultState == nil || cardC.ResultState.AcceptanceState != domain.CardAcceptanceStateReverifyRequired {
		t.Fatalf("expected already-done dependent C invalidated to review/reverify_required, got %+v", cardC)
	}

	cardB = mustMoveTaskResultCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaB2, Reason: "impl B v2"})
	cardB = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept B v2"})

	// Stale C@v1 (pinned to B@v1) cannot be rubber-stamped against B@v2.
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: cardC.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "rubber stamp stale C",
	}); err == nil {
		t.Fatal("expected accepting C@v1 pinned to stale B@v1 to fail closed")
	}

	cardC = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardC.ID, RequestInput{State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionRework, Reason: "update C for B v2"})
	cardC = mustMoveTaskResultCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaC2, Reason: "impl C v2"})
	cardC = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardC.ID, RequestInput{State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept C v2"})

	resVal, err := s.ReadRequest(ctx, RequestTarget{Action: "card-results", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardC.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	resBytes, _ := json.Marshal(resVal)
	var resList struct {
		Items []domain.CardResult `json:"items"`
	}
	_ = json.Unmarshal(resBytes, &resList)
	if len(resList.Items) != 2 || resList.Items[0].Dependencies[0].ResultVersion != 1 || resList.Items[1].Dependencies[0].ResultVersion != 2 {
		t.Fatalf("expected immutable C history [B@v1, B@v2], got %+v", resList.Items)
	}
	return cardB, cardC
}

// Observable failure: in task_result_v1, mandatory revmux gates must fail closed
// on card acceptance, delivery_target=mr must never pretend a local commit is
// published or close the request, and reworking an upstream card must invalidate
// even already-done downstream cards while keeping immutable card_results intact.
func TestTaskResultV1StoreLifecycleGatesMRBoundaryAndDoneInvalidation(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateProject(t, s, "tr-local")
	baseSHA := strings.Repeat("1", 40)
	shaMR := strings.Repeat("d", 40)

	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "bad direct", ProtocolVersion: domain.RequestProtocolTaskResult, ExecutionMode: domain.ExecutionModeDirect,
	}); err == nil {
		t.Fatal("expected task_result_v1 + direct mode to fail")
	}

	req := createStartedTaskResultRequest(t, s, proj.ID, "Deliver B, dependent C, and MR task M")
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Title: "Missing executable spec",
	}); err == nil {
		t.Fatal("expected add-card without executable spec to fail closed in task_result_v1")
	}
	cardB := mustAddTaskResultCard(t, s, req.ID, "Feature B", nil, &domain.TaskSpec{
		Subject: "Feature B", DeliverableKind: domain.DeliverableKindGit, DeliveryTarget: domain.DeliveryTargetLocal,
		ExpectedResult: "Feature B implemented with unit tests", AcceptanceCriteria: "Tests pass", VerificationMethod: "go test ./...",
	})
	cardC := mustAddTaskResultCard(t, s, req.ID, "Dependent C", []string{cardB.ID}, &domain.TaskSpec{
		Subject: "Task C", DeliverableKind: domain.DeliverableKindGit, DeliveryTarget: domain.DeliveryTargetLocal,
		ExpectedResult: "Dependent C built on B", AcceptanceCriteria: "C matches B contract", VerificationMethod: "go test ./...",
	})
	cardM := mustAddTaskResultCard(t, s, req.ID, "MR task M", nil, &domain.TaskSpec{
		Subject: "Task M", DeliverableKind: domain.DeliverableKindGit, DeliveryTarget: domain.DeliveryTargetMR,
		ExpectedResult: "MR-ready fix M", AcceptanceCriteria: "Fix verified locally before publish", VerificationMethod: "go test ./...",
	})

	cardB, cardC = assertDoneDependentInvalidationAndReverify(t, s, proj, req.ID, cardB, cardC, baseSHA)

	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardM.ID, baseSHA)
	cardM = mustMoveTaskResultCard(t, s, req.ID, cardM.ID, cardM.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cardM = mustMoveTaskResultCard(t, s, req.ID, cardM.ID, cardM.ID, RequestInput{State: "review", ExpectedVersion: cardM.Version, Revision: shaMR, Reason: "impl M"})
	cardM = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardM.ID, RequestInput{State: "review", ExpectedVersion: cardM.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept M locally"})
	if cardM.State != "pull_request" || cardM.ResultState == nil || cardM.ResultState.PublicationState != domain.CardPublicationStateAwaitingPublishApproval {
		t.Fatalf("expected M awaiting_publish_approval in pull_request, got %+v", cardM)
	}
	showVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	tp := showVal.(domain.Request).TaskProgress
	if tp == nil || tp.Total != 3 || tp.Completed != 2 || tp.AcceptedLocally != 3 || tp.AwaitingPublication != 1 || tp.Remaining != 1 {
		t.Fatalf("unexpected task_progress: %+v", tp)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Verification: "ok", Summary: "premature close",
		CardVersions: []string{cardB.ID + "@8", cardC.ID + "@8", cardM.ID + "@4"},
	}); err == nil {
		t.Fatal("expected close to fail while MR task M is awaiting_publish_approval")
	}

	assertTaskResultRevmuxGateFailsClosed(t, s, baseSHA)
}

func assertTaskResultRevmuxGateFailsClosed(t *testing.T, s *Store, baseSHA string) {
	t.Helper()
	ctx := t.Context()
	revmuxProj := mustCreateRevmuxProject(t, s, "tr-revmux")
	rRev := createStartedTaskResultRequest(t, s, revmuxProj.ID, "Mandatory revmux gate")
	cRev := mustAddTaskResultCard(t, s, rRev.ID, "gated card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, revmuxProj, rRev.ID, cRev.ID, baseSHA)
	cRev = mustMoveTaskResultCard(t, s, rRev.ID, cRev.ID, cRev.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cRev = mustMoveTaskResultCard(t, s, rRev.ID, cRev.ID, cRev.ID, RequestInput{State: "review", ExpectedVersion: cRev.Version, Revision: strings.Repeat("b", 40)})
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: rRev.ID, CardID: cRev.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: cRev.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "try bypass revmux",
	}); err == nil || !strings.Contains(err.Error(), "passed review") {
		t.Fatalf("expected fail-closed mandatory review gate error, got %v", err)
	}
}
