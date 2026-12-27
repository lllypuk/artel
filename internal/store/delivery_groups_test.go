package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustCreateClosedRequestInProject(
	t *testing.T,
	s *Store,
	projectID, projectRoot, goal, baseRev, headRev string,
) (requestID string, cardID string) {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID,
		Goal:      goal,
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID:     req.ID,
		ProjectRoot:   projectRoot,
		RepoCommonDir: filepath.Join(projectRoot, ".git"),
		BaseRevision:  baseRev,
		Branch:        RequestWorkspaceBranchPrefix + req.ID,
		WorktreePath:  filepath.Join(projectRoot, ".wt", req.ID),
		State:         RequestWorkspaceBinding,
	}); err != nil {
		t.Fatalf("pin workspace: %v", err)
	}
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: filepath.Join(projectRoot, ".git", "worktrees", req.ID), AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatalf("mark workspace ready: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "Work item"})
	if err != nil {
		t.Fatalf("add card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatalf("move dev: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: 2, Revision: headRev}); err != nil {
		t.Fatalf("move review: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accepted"}); err != nil {
		t.Fatalf("move accept: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Revision:     headRev,
		Verification: "tests passed",
		Summary:      "Verified local change.",
	}); err != nil {
		t.Fatalf("close request: %v", err)
	}
	return req.ID, card.ID
}

func mustCreateBlockedRequestInProject(t *testing.T, s *Store, projectID, projectRoot, goal, baseRev string, byDecision bool) string {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID,
		Goal:      goal,
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID:     req.ID,
		ProjectRoot:   projectRoot,
		RepoCommonDir: filepath.Join(projectRoot, ".git"),
		BaseRevision:  baseRev,
		Branch:        RequestWorkspaceBranchPrefix + req.ID,
		WorktreePath:  filepath.Join(projectRoot, ".wt", req.ID),
		State:         RequestWorkspaceBinding,
	}); err != nil {
		t.Fatalf("pin workspace: %v", err)
	}
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: filepath.Join(projectRoot, ".git", "worktrees", req.ID), AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatalf("mark workspace ready: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	if byDecision {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "ask", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
			Question:       "Choose product behavior",
			Options:        []string{"Option A", "Option B"},
			Recommendation: "Option A",
			Scope:          "product",
		}); err != nil {
			t.Fatalf("ask decision: %v", err)
		}
		return req.ID
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant='coordinator'", req.ID); err != nil {
		t.Fatalf("block assignment: %v", err)
	}
	return req.ID
}

func assertDeliveryGroupErrCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != wantCode {
		t.Fatalf("expected domain error %q, got %v", wantCode, err)
	}
}

func decodeGroupDetail(t *testing.T, res Result) domain.DeliveryGroupDetail {
	t.Helper()
	var out domain.DeliveryGroupDetail
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode DeliveryGroupDetail: %v", err)
	}
	return out
}

func decodeUnitDetail(t *testing.T, res Result) domain.DeliveryUnitDetail {
	t.Helper()
	var out domain.DeliveryUnitDetail
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode DeliveryUnitDetail: %v", err)
	}
	return out
}

func TestDeliveryGroupModesAutoExplanationAndGrantIsolation(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	projB := seedSecondProject(t, s)
	base := strings.Repeat("1", 40)
	reqA, cardA := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Task A", base, strings.Repeat("a", 40))
	reqB, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Task B", base, strings.Repeat("b", 40))
	projBRec, ok, err := s.Project(t.Context(), projB)
	if err != nil || !ok {
		t.Fatalf("load project B: %v %v", ok, err)
	}
	reqOtherProj, _ := mustCreateClosedRequestInProject(t, s, projB, projBRec.RootPath, "Foreign task", base, strings.Repeat("c", 40))

	// Coordinator and developer grants are strictly isolated and rejected from delivery group mutations.
	for _, actor := range []string{domain.Coordinator, cardA} {
		_, err := s.SetProjectDeliveryGroupingPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryGroupingPolicyInput{
			Actor: actor, ExpectedVersion: 0, DefaultMode: domain.DeliveryGroupingModeSinglePR,
			AllowedModes: []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeSinglePR},
		})
		assertDeliveryGroupErrCode(t, err, "forbidden")

		_, err = s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
			Actor: actor, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
			Members: []domain.DeliveryGroupMemberSpec{{RequestID: reqA}},
		})
		assertDeliveryGroupErrCode(t, err, "forbidden")
	}

	// Cross-project request inclusion is rejected (no implicit cross-project grouping).
	_, err = s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal: "Explicit shared goal",
		Members: []domain.DeliveryGroupMemberSpec{
			{RequestID: reqA},
			{RequestID: reqOtherProj},
		},
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// Restrict project to auto + separate_prs (disallowing single_pr combining).
	if _, err := s.SetProjectDeliveryGroupingPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryGroupingPolicyInput{
		Actor:           domain.RequestOwner,
		ExpectedVersion: 0,
		DefaultMode:     domain.DeliveryGroupingModeAuto,
		AllowedModes:    []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeAuto, domain.DeliveryGroupingModeSeparatePRs},
	}); err != nil {
		t.Fatalf("set grouping policy: %v", err)
	}

	// Requesting disallowed single_pr mode is rejected.
	_, err = s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal: "Disallowed single PR", RequestedMode: domain.DeliveryGroupingModeSinglePR,
		Members: []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// Auto group starts in awaiting_decision (no implicit time-based guessing).
	createRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal: "Ship A and B cleanly", RequestedMode: domain.DeliveryGroupingModeAuto,
		Members: []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatalf("create auto group: %v", err)
	}
	group := decodeGroupDetail(t, createRes)
	if group.Status != domain.DeliveryGroupStatusAwaitingDecision || len(group.Units) != 0 {
		t.Fatalf("expected awaiting_decision with 0 units, got status=%s units=%d", group.Status, len(group.Units))
	}

	// Auto decision without explanation is rejected; combining into single_pr is rejected by project policy.
	_, err = s.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, DecidedBy: domain.DeliveryDecisionSourceAgent,
		Strategy: domain.DeliveryGroupingStrategySeparatePRs, Explanation: "   ",
	})
	assertDeliveryGroupErrCode(t, err, "invalid_request")

	_, err = s.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, DecidedBy: domain.DeliveryDecisionSourceAgent,
		AgentLabel: "coordinator", Strategy: domain.DeliveryGroupingStrategySinglePR,
		Explanation: "Attempt to combine despite project disallowing single_pr",
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// Agent decision choosing separate_prs with explanation succeeds and records rationale.
	decRes, err := s.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, DecidedBy: domain.DeliveryDecisionSourceAgent,
		AgentLabel: "coordinator", Strategy: domain.DeliveryGroupingStrategySeparatePRs,
		Explanation: "A and B touch independent modules and can be verified and rolled back separately.",
	})
	if err != nil {
		t.Fatalf("record agent decision: %v", err)
	}
	decided := decodeGroupDetail(t, decRes)
	if decided.Group.DecisionState != domain.DeliveryGroupDecisionDecided ||
		decided.Group.DecisionSource != domain.DeliveryDecisionSourceAgent ||
		decided.Group.DecisionExplanation == "" ||
		len(decided.Units) != 2 {
		t.Fatalf("unexpected decided group: %+v", decided.Group)
	}
}

func TestDeliveryGroupBlockedBAllowsIndependentAAndEnforcesOrder(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}

	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Independent A", base, revA)
	reqB := mustCreateBlockedRequestInProject(t, s, proj.ID, proj.RootPath, "Blocked B", base, true)

	verifySeparatePRsIndependentAWithBlockedB(t, s, proj.ID, reqA, reqB, base, revA)
	verifySinglePRBlockedByB(t, s, proj.ID, reqA, reqB, base)
	verifyDependentSeparatePRsOrder(t, s, proj.ID, proj.RootPath, reqA, base, revA)
}

func verifySeparatePRsIndependentAWithBlockedB(t *testing.T, s *Store, projectID, reqA, reqB, base, revA string) {
	t.Helper()
	sepRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: projectID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatalf("create separate_prs group: %v", err)
	}
	sep := decodeGroupDetail(t, sepRes)
	if sep.Status != domain.DeliveryGroupStatusPartialReady {
		t.Fatalf("expected partial_ready when A is ready and B is blocked, got %s", sep.Status)
	}
	unitA, unitB := sep.Units[0], sep.Units[1]
	if unitA.ReadinessState != domain.DeliveryUnitReadinessReadyToAssemble {
		t.Fatalf("expected independent unit A ready_to_assemble, got %s", unitA.ReadinessState)
	}
	if unitB.ReadinessState != domain.DeliveryUnitReadinessBlockedMember || len(unitB.BlockingReasons) == 0 {
		t.Fatalf("expected unit B blocked_member with reasons, got %s %v", unitB.ReadinessState, unitB.BlockingReasons)
	}

	asmARes, err := s.RecordDeliveryUnitAssembly(t.Context(), sep.Group.ID, unitA.Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revA, DeliveryBranch: RequestWorkspaceBranchPrefix + reqA,
	})
	if err != nil {
		t.Fatalf("assemble A: %v", err)
	}
	asmA := decodeUnitDetail(t, asmARes)
	if !asmA.Verification.Satisfied || asmA.ReadinessState != domain.DeliveryUnitReadinessReady {
		t.Fatalf("direct unchanged A should be verified & ready, got %+v", asmA)
	}
	claimedA, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: sep.Group.ID, UnitID: unitA.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	if err != nil {
		t.Fatalf("begin PR for A: %v", err)
	}
	if _, err := s.FinishDeliveryUnitAction(t.Context(), claimedA.Delivery.ID, claimedA.Attempt.ID, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateSucceeded, ExternalRef: "pr:test-101", OutcomeSummary: "PR opened for A",
	}); err != nil {
		t.Fatalf("finish PR for A: %v", err)
	}
	updatedUnitA, err := s.DeliveryUnitDetail(t.Context(), sep.Group.ID, unitA.Unit.ID)
	if err != nil || len(updatedUnitA.Links) != 1 || updatedUnitA.Links[0].ExternalRef != "pr:test-101" {
		t.Fatalf("expected real confirmed PR link for A, got %+v err=%v", updatedUnitA.Links, err)
	}
}

func verifySinglePRBlockedByB(t *testing.T, s *Store, projectID, reqA, reqB, base string) {
	t.Helper()
	singleRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: projectID, SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal: "Combined PR", RequestedMode: domain.DeliveryGroupingModeSinglePR,
		Members: []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatalf("create single_pr group: %v", err)
	}
	single := decodeGroupDetail(t, singleRes)
	if single.Status != domain.DeliveryGroupStatusBlocked || single.Units[0].ReadinessState != domain.DeliveryUnitReadinessBlockedMember {
		t.Fatalf("expected single_pr blocked when B is blocked, got status=%s unit=%s", single.Status, single.Units[0].ReadinessState)
	}
	_, err = s.RecordDeliveryUnitAssembly(t.Context(), single.Group.ID, single.Units[0].Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: strings.Repeat("d", 40), DeliveryBranch: "artel/delivery/g/pr-1",
	})
	assertDeliveryGroupErrCode(t, err, "conflict")
}

func verifyDependentSeparatePRsOrder(t *testing.T, s *Store, projectID, projectRoot, reqA, base, revA string) {
	t.Helper()
	revC := strings.Repeat("c", 40)
	reqC, _ := mustCreateClosedRequestInProject(t, s, projectID, projectRoot, "Dependent C", base, revC)
	depRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: projectID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		Members: []domain.DeliveryGroupMemberSpec{
			{RequestID: reqC, DependsOn: []string{reqA}},
			{RequestID: reqA},
		},
	})
	if err != nil {
		t.Fatalf("create dependent separate_prs group: %v", err)
	}
	depGroup := decodeGroupDetail(t, depRes)
	uFirst, uSecond := depGroup.Units[0], depGroup.Units[1]
	if uFirst.Members[0].RequestID != reqA || uSecond.Members[0].RequestID != reqC || uFirst.Unit.MergeOrder != 1 || uSecond.Unit.MergeOrder != 2 || !slices.Equal(uSecond.Unit.DependsOnUnits, []string{uFirst.Unit.ID}) {
		t.Fatalf("unexpected topological dependency order: first=%+v second=%+v", uFirst.Unit, uSecond.Unit)
	}
	for _, item := range []struct{ unitID, rev, branch string }{
		{uFirst.Unit.ID, revA, RequestWorkspaceBranchPrefix + reqA},
		{uSecond.Unit.ID, revC, RequestWorkspaceBranchPrefix + reqC},
	} {
		if _, err := s.RecordDeliveryUnitAssembly(t.Context(), depGroup.Group.ID, item.unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
			Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
			BaseRevision: base, AssembledRevision: item.rev, DeliveryBranch: item.branch,
		}); err != nil {
			t.Fatalf("assemble %s: %v", item.unitID, err)
		}
	}
	_, err = s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: depGroup.Group.ID, UnitID: uSecond.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revC,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	cl1, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: depGroup.Group.ID, UnitID: uFirst.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	if _, err := s.FinishDeliveryUnitAction(t.Context(), cl1.Delivery.ID, cl1.Attempt.ID, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateSucceeded, ExternalRef: "pr:dep-1",
	}); err != nil {
		t.Fatalf("finish A: %v", err)
	}
	cl2, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: depGroup.Group.ID, UnitID: uSecond.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revC,
	})
	if err != nil {
		t.Fatalf("begin C after A succeeded: %v", err)
	}
	if _, err := s.FinishDeliveryUnitAction(t.Context(), cl2.Delivery.ID, cl2.Attempt.ID, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateSucceeded, ExternalRef: "pr:dep-2",
	}); err != nil {
		t.Fatalf("finish C: %v", err)
	}
}

func TestDeliveryGroupCombinedBaseChangeConflictAndExactVerification(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	base1 := strings.Repeat("1", 40)
	base2 := strings.Repeat("2", 40)
	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)
	combined1 := strings.Repeat("e", 40)
	combined2 := strings.Repeat("f", 40)

	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Part A", base1, revA)
	reqB, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Part B", base1, revB)

	// Enable revmux review_mode on project so combined PR requires fresh checks + revmux review.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET review_mode='revmux' WHERE id=?", proj.ID); err != nil {
		t.Fatal(err)
	}

	groupRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal: "Combined A+B", RequestedMode: domain.DeliveryGroupingModeSinglePR,
		Members: []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	group := decodeGroupDetail(t, groupRes)
	unitID := group.Units[0].Unit.ID

	// 1. Assembly conflict puts unit into conflict state and blocks delivery.
	confRes, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeConflict,
		BaseRevision: base1, ConflictSummary: "merge conflict in internal/app/app.go",
	})
	if err != nil {
		t.Fatalf("record conflict: %v", err)
	}
	confUnit := decodeUnitDetail(t, confRes)
	if confUnit.ReadinessState != domain.DeliveryUnitReadinessConflict || !confUnit.Unit.HadConflict {
		t.Fatalf("expected conflict state, got %+v", confUnit)
	}

	// 2. Resolving conflict & assembling combined1 MUST NOT inherit individual request reviews -> awaiting_verification.
	asm1Res, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: confUnit.Unit.Version, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base1, AssembledRevision: combined1, DeliveryBranch: "artel/delivery/combined/pr-1",
		HadConflict: true, ConflictSummary: "resolved app.go conflict",
	})
	if err != nil {
		t.Fatalf("assemble combined1: %v", err)
	}
	asm1 := decodeUnitDetail(t, asm1Res)
	if asm1.Verification.Satisfied || asm1.Verification.State != domain.DeliveryUnitVerificationAwaiting ||
		asm1.ReadinessState != domain.DeliveryUnitReadinessAwaitingVerification ||
		asm1.Unit.AssemblyKind != domain.DeliveryUnitAssemblyKindConflictResolved {
		t.Fatalf("combined conflict-resolved unit must await fresh verification, got %+v", asm1)
	}
	// Attempting delivery without verification evidence fails conflict.
	_, err = s.PrepareDeliveryUnitAction(t.Context(), PrepareDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base1, ExpectedRevision: combined1,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// 3. Evidence for mismatched base/head is rejected.
	_, err = s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: asm1.Unit.Version,
		BaseRevision: base2, HeadRevision: combined1, ChecksPassed: true, ChecksSummary: "make check",
		ReviewPassed: true, ReviewRef: "revmux:wrong-base",
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// 4. Checks-only without mandatory revmux review keeps unit awaiting_verification.
	v1Res, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: asm1.Unit.Version,
		BaseRevision: base1, HeadRevision: combined1, ChecksPassed: true, ChecksSummary: "make lint test build passed",
	})
	if err != nil {
		t.Fatalf("record checks-only: %v", err)
	}
	v1 := decodeUnitDetail(t, v1Res)
	if v1.Verification.Satisfied || v1.Verification.State != domain.DeliveryUnitVerificationAwaiting {
		t.Fatalf("checks without mandatory review must stay awaiting_verification, got %+v", v1.Verification)
	}

	// 5. Real checks + revmux review for exact (base1, combined1) satisfies verification.
	v2Res, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: v1.Unit.Version,
		BaseRevision: base1, HeadRevision: combined1, ChecksPassed: true, ChecksSummary: "make check passed",
		ReviewPassed: true, ReviewRef: "revmux:run-1",
	})
	if err != nil {
		t.Fatalf("record full verification: %v", err)
	}
	v2 := decodeUnitDetail(t, v2Res)
	if !v2.Verification.Satisfied || v2.ReadinessState != domain.DeliveryUnitReadinessReady {
		t.Fatalf("expected verified & ready after exact checks+review, got %+v", v2)
	}

	verifyCombinedBaseChangeInvalidation(t, s, group.Group.ID, unitID, v2.Unit.Version, base2, combined2)
}

func verifyCombinedBaseChangeInvalidation(t *testing.T, s *Store, groupID, unitID string, unitVersion int64, base2, combined2 string) {
	t.Helper()
	asm2Res, err := s.RecordDeliveryUnitAssembly(t.Context(), groupID, unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: unitVersion, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base2, AssembledRevision: combined2, DeliveryBranch: "artel/delivery/combined/pr-1",
	})
	if err != nil {
		t.Fatalf("re-assemble onto base2: %v", err)
	}
	asm2 := decodeUnitDetail(t, asm2Res)
	if asm2.Verification.Satisfied || asm2.Verification.State != domain.DeliveryUnitVerificationStale || !asm2.Unit.BaseChanged {
		t.Fatalf("base change must invalidate prior verification as stale, got %+v", asm2)
	}
	_, err = s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base2, ExpectedRevision: combined2,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	v3Res, err := s.RecordDeliveryUnitVerification(t.Context(), groupID, unitID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: asm2.Unit.Version,
		BaseRevision: base2, HeadRevision: combined2, ChecksPassed: true, ChecksSummary: "make check passed on base2",
		ReviewPassed: true, ReviewRef: "revmux:run-2",
	})
	if err != nil {
		t.Fatalf("record base2 verification: %v", err)
	}
	v3 := decodeUnitDetail(t, v3Res)
	if !v3.Verification.Satisfied {
		t.Fatalf("expected verified on base2, got %+v", v3.Verification)
	}
	if _, err := s.PrepareDeliveryUnitAction(t.Context(), PrepareDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base2, ExpectedRevision: combined2,
	}); err != nil {
		t.Fatalf("expected prepare allowed after exact base2 verification, got %v", err)
	}
}

func TestDeliveryGroupPermissionIntersectionAndLiveRevocation(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)
	combined := strings.Repeat("e", 40)
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Push, open PR and merge to main", base, revA)
	reqB, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Push, open PR and merge to main", base, revB)

	// Narrow request B to disallow create_pull_request while keeping publish_branch allowed.
	if _, err := s.SetRequestDeliveryPolicy(t.Context(), reqB, uuid.NewV4().String(), SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(false),
	}); err != nil {
		t.Fatal(err)
	}

	groupRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal: "Open PR and merge to main immediately", RequestedMode: domain.DeliveryGroupingModeSinglePR,
		Members: []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	group := decodeGroupDetail(t, groupRes)
	unitID := group.Units[0].Unit.ID
	if !group.Permissions.Effective.PublishBranch || group.Permissions.Effective.CreatePullRequest || group.Permissions.Effective.MergeTargetBranch {
		t.Fatalf("unexpected intersected permissions: %+v", group.Permissions)
	}

	// Assemble & verify combined unit.
	asmRes, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: combined, DeliveryBranch: "artel/delivery/perm/pr-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	asm := decodeUnitDetail(t, asmRes)
	if _, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: asm.Unit.Version,
		BaseRevision: base, HeadRevision: combined, ChecksPassed: true, ChecksSummary: "make check",
	}); err != nil {
		t.Fatal(err)
	}

	// create_pull_request and merge_target_branch are forbidden; publish_branch is allowed.
	for _, forbiddenAction := range []domain.DeliveryAction{domain.DeliveryActionCreatePullRequest, domain.DeliveryActionMergeTargetBranch, domain.DeliveryActionRelease} {
		_, err = s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
			Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
			Action: forbiddenAction, ExpectedBaseRevision: base, ExpectedRevision: combined,
		})
		assertDeliveryGroupErrCode(t, err, "forbidden")
	}
	if _, err := s.PrepareDeliveryUnitAction(t.Context(), PrepareDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionPublishBranch, ExpectedBaseRevision: base, ExpectedRevision: combined,
	}); err != nil {
		t.Fatalf("publish_branch should be allowed before project revocation: %v", err)
	}

	// Revoking publish_branch on the project immediately blocks the unit too.
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 1, PublishBranch: boolVal(false),
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionPublishBranch, ExpectedBaseRevision: base, ExpectedRevision: combined,
	})
	assertDeliveryGroupErrCode(t, err, "forbidden")
}

func TestDeliveryUnitRestartRecoveryUnknownFenceAndReconciliation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "artel.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}

	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Recoverable A", base, revA)

	groupRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}},
	})
	if err != nil {
		t.Fatal(err)
	}
	group := decodeGroupDetail(t, groupRes)
	unitID := group.Units[0].Unit.ID
	if _, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revA, DeliveryBranch: RequestWorkspaceBranchPrefix + reqA,
	}); err != nil {
		t.Fatal(err)
	}

	firstKey := uuid.NewV4().String()
	claimed, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: firstKey,
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	if err != nil {
		t.Fatalf("begin unit PR: %v", err)
	}
	// Reusing the in-flight key on another mutation is rejected globally.
	_, err = s.SetProjectDeliveryPolicy(t.Context(), proj.ID, firstKey, SetProjectDeliveryPolicyInput{
		ExpectedVersion: 1, Release: boolVal(false),
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// Simulate daemon crash/restart during in_progress delivery.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatalf("RecoverACP: %v", err)
	}

	verifyRestartUnitReconciliation(t, restarted, group.Group.ID, unitID, claimed.Delivery.ID, firstKey, base, revA)
}

func verifyRestartUnitReconciliation(t *testing.T, restarted *Store, groupID, unitID, firstDeliveryID, firstKey, base, revA string) {
	t.Helper()
	det, err := restarted.DeliveryUnitDeliveryDetail(t.Context(), groupID, unitID, firstDeliveryID)
	if err != nil || det.Delivery.State != domain.RevisionDeliveryStateUnknown || det.Delivery.UnknownReason != domain.RevisionDeliveryUnknownDaemonRestart || det.Recovery == nil {
		t.Fatalf("expected unknown/daemon_restart with recovery guide after restart, got %+v err=%v", det, err)
	}
	unitAfterRestart, err := restarted.DeliveryUnitDetail(t.Context(), groupID, unitID)
	if err != nil || len(unitAfterRestart.Links) != 0 {
		t.Fatalf("unknown delivery must not expose fake links: %+v err=%v", unitAfterRestart.Links, err)
	}
	replayPlan, err := restarted.PrepareDeliveryUnitAction(t.Context(), PrepareDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID, IdempotencyKey: firstKey,
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	if err != nil || replayPlan.Replay == nil || replayPlan.Replay.Status != 200 {
		t.Fatalf("expected 200 replay for original key after restart, got %+v err=%v", replayPlan, err)
	}
	_, err = restarted.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	if _, err := restarted.ResolveDeliveryUnitDelivery(t.Context(), groupID, unitID, firstDeliveryID, uuid.NewV4().String(), ResolveDeliveryUnitDeliveryInput{
		Actor: domain.RequestOwner, ExpectedVersion: det.Delivery.Version,
		Resolution: domain.RevisionDeliveryResolveConfirmNotApplied, Reason: "Verified no PR exists on target",
	}); err != nil {
		t.Fatalf("resolve confirm_not_applied: %v", err)
	}
	second, err := restarted.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	if err != nil {
		t.Fatalf("second attempt after confirm_not_applied: %v", err)
	}
	if _, err := restarted.FinishDeliveryUnitAction(t.Context(), second.Delivery.ID, second.Attempt.ID, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateUnknown, UnknownReason: domain.RevisionDeliveryUnknownResponseLost,
	}); err != nil {
		t.Fatalf("finish unknown: %v", err)
	}
	secondDet, err := restarted.DeliveryUnitDeliveryDetail(t.Context(), groupID, unitID, second.Delivery.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.ResolveDeliveryUnitDelivery(t.Context(), groupID, unitID, second.Delivery.ID, uuid.NewV4().String(), ResolveDeliveryUnitDeliveryInput{
		Actor: domain.RequestOwner, ExpectedVersion: secondDet.Delivery.Version,
		Resolution: domain.RevisionDeliveryResolveConfirmSucceeded, ExternalRef: "pr:reconciled-42",
		Reason: "Confirmed PR #42 exists on target with exact SHA",
	}); err != nil {
		t.Fatalf("resolve confirm_succeeded: %v", err)
	}
	_, err = restarted.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")
	finalUnit, err := restarted.DeliveryUnitDetail(t.Context(), groupID, unitID)
	if err != nil || len(finalUnit.Links) != 1 || finalUnit.Links[0].ExternalRef != "pr:reconciled-42" {
		t.Fatalf("expected reconciled PR link, got %+v err=%v", finalUnit.Links, err)
	}
}

func TestDeliveryGroupsV19MigrationPreservesDataAndRollsBackFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v19.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	downgradeDeliveryGroupsToV19(t, path)

	// Failed v20 migration rolls back cleanly without altering user_version or v19 data.
	orig := deliveryGroupsSchema
	deliveryGroupsSchema = orig + "\nTHIS IS AN INJECTED V20 MIGRATION ERROR;"
	bad, err := Open(t.Context(), path)
	deliveryGroupsSchema = orig
	if err == nil {
		_ = bad.Close()
		t.Fatal("injected v20 migration error unexpectedly succeeded")
	}
	assertV19StateAfterRollback(t, path)

	// Clean v19 -> v20 upgrade preserves existing v19 policy and enables delivery groups.
	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade v19 -> v20: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	pol, err := upgraded.ProjectDeliveryPolicy(t.Context(), proj.ID)
	if err != nil || !pol.Permissions.PublishBranch || pol.Version != 1 {
		t.Fatalf("existing v19 project delivery policy changed after upgrade: %+v err=%v", pol, err)
	}
	page, err := upgraded.ListDeliveryGroups(t.Context(), proj.ID, 0, 10)
	if err != nil || len(page.Groups) != 0 {
		t.Fatalf("expected empty delivery groups page after v20 upgrade, got %+v err=%v", page, err)
	}
}

func TestDeliveryGroupFailedRecheckAndLatchedReviewPreventBypass(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Direct A", base, revA)
	reqB, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Latched Review B", base, revB)

	verifyDirectFailedRecheckBlocksBegin(t, s, proj.ID, reqA, base, revA)
	verifyLatchedRevmuxReviewCannotBeBypassed(t, s, proj.ID, reqB, base, revB)
}

func verifyDirectFailedRecheckBlocksBegin(t *testing.T, s *Store, projectID, reqA, base, revA string) {
	t.Helper()
	groupRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: projectID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}},
	})
	if err != nil {
		t.Fatal(err)
	}
	group := decodeGroupDetail(t, groupRes)
	unitID := group.Units[0].Unit.ID

	asmRes, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revA, DeliveryBranch: RequestWorkspaceBranchPrefix + reqA,
	})
	if err != nil {
		t.Fatal(err)
	}
	asm := decodeUnitDetail(t, asmRes)
	if !asm.Verification.Satisfied {
		t.Fatalf("expected direct unit initially verified, got %+v", asm.Verification)
	}

	// Recording a failed re-check on the same (base, revA) must block Prepare and Begin.
	failRes, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: asm.Unit.Version,
		BaseRevision: base, HeadRevision: revA, ChecksPassed: false, ChecksSummary: "make check failed on re-run",
	})
	if err != nil {
		t.Fatalf("record failed recheck: %v", err)
	}
	failed := decodeUnitDetail(t, failRes)
	if failed.Verification.Satisfied || failed.ReadinessState != domain.DeliveryUnitReadinessAwaitingVerification {
		t.Fatalf("failed recheck must invalidate direct unit, got ver=%+v readiness=%s", failed.Verification, failed.ReadinessState)
	}
	_, err = s.PrepareDeliveryUnitAction(t.Context(), PrepareDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")
	_, err = s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// Fresh passing verification restores readiness and allows Begin.
	if _, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: failed.Unit.Version,
		BaseRevision: base, HeadRevision: revA, ChecksPassed: true, ChecksSummary: "make check passed on re-run",
	}); err != nil {
		t.Fatalf("record passing recheck: %v", err)
	}
	if _, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	}); err != nil {
		t.Fatalf("expected begin allowed after fresh passing recheck, got %v", err)
	}
}

func verifyLatchedRevmuxReviewCannotBeBypassed(t *testing.T, s *Store, projectID, reqB, base, revB string) {
	t.Helper()
	// Project switches to revmux before assembling B (which was closed under coordinator without revmux review).
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET review_mode='revmux' WHERE id=?", projectID); err != nil {
		t.Fatal(err)
	}
	groupRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: projectID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	group := decodeGroupDetail(t, groupRes)
	unitID := group.Units[0].Unit.ID

	asm1Res, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revB, DeliveryBranch: RequestWorkspaceBranchPrefix + reqB,
	})
	if err != nil {
		t.Fatal(err)
	}
	asm1 := decodeUnitDetail(t, asm1Res)
	if !asm1.ReviewRequired || asm1.Verification.Satisfied || !asm1.Members[0].SourceReviewRequired {
		t.Fatalf("expected latched review_required and awaiting verification, got %+v", asm1)
	}

	// Switching project back to coordinator and re-recording the exact same assembly must NOT clear the latched review requirement.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET review_mode='coordinator' WHERE id=?", projectID); err != nil {
		t.Fatal(err)
	}
	asm2Res, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: asm1.Unit.Version, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revB, DeliveryBranch: RequestWorkspaceBranchPrefix + reqB,
	})
	if err != nil {
		t.Fatal(err)
	}
	asm2 := decodeUnitDetail(t, asm2Res)
	if !asm2.ReviewRequired || !asm2.Members[0].SourceReviewRequired || asm2.Verification.Satisfied {
		t.Fatalf("re-assembly under coordinator must preserve latched review requirement without bypassing verification: %+v", asm2)
	}
	_, err = s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revB,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// Only real checks + genuine revmux review_ref satisfies the latched requirement.
	if _, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, unitID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: asm2.Unit.Version,
		BaseRevision: base, HeadRevision: revB, ChecksPassed: true, ChecksSummary: "make check passed",
		ReviewPassed: true, ReviewRef: "revmux:latched-run-1",
	}); err != nil {
		t.Fatalf("record latched review verification: %v", err)
	}
	if _, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revB,
	}); err != nil {
		t.Fatalf("expected begin allowed after genuine revmux review evidence, got %v", err)
	}
}

func TestDeliveryGroupDependentBlockedOnUnreadyPrerequisiteWhileIndependentProceeds(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)
	revC := strings.Repeat("c", 40)
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Base A", base, revA)
	reqB, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Dependent B", base, revB)
	reqC, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Independent C", base, revC)

	groupRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		Members: []domain.DeliveryGroupMemberSpec{
			{RequestID: reqA},
			{RequestID: reqB, DependsOn: []string{reqA}},
			{RequestID: reqC},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	group := decodeGroupDetail(t, groupRes)
	unitByReq := map[string]domain.DeliveryUnitDetail{}
	for _, u := range group.Units {
		unitByReq[u.Members[0].RequestID] = u
	}
	uA, uB, uC := unitByReq[reqA], unitByReq[reqB], unitByReq[reqC]

	for _, item := range []struct{ unitID, rev, branch string }{
		{uA.Unit.ID, revA, RequestWorkspaceBranchPrefix + reqA},
		{uB.Unit.ID, revB, RequestWorkspaceBranchPrefix + reqB},
		{uC.Unit.ID, revC, RequestWorkspaceBranchPrefix + reqC},
	} {
		if _, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, item.unitID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
			Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
			BaseRevision: base, AssembledRevision: item.rev, DeliveryBranch: item.branch,
		}); err != nil {
			t.Fatalf("assemble %s: %v", item.unitID, err)
		}
	}

	// A completes create_pull_request, then receives a failing re-verification.
	clA, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uA.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishDeliveryUnitAction(t.Context(), clA.Delivery.ID, clA.Attempt.ID, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateSucceeded, ExternalRef: "pr:a-1",
	}); err != nil {
		t.Fatal(err)
	}
	failARes, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, uA.Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: 2,
		BaseRevision: base, HeadRevision: revA, ChecksPassed: false, ChecksSummary: "post-check failed on A",
	})
	if err != nil {
		t.Fatal(err)
	}
	failA := decodeUnitDetail(t, failARes)

	// B is now waiting_dependency: Prepare and Begin for B must be rejected, while independent C succeeds.
	bDetail, err := s.DeliveryUnitDetail(t.Context(), group.Group.ID, uB.Unit.ID)
	if err != nil || bDetail.ReadinessState != domain.DeliveryUnitReadinessWaitingDependency {
		t.Fatalf("expected B in waiting_dependency, got %+v err=%v", bDetail, err)
	}
	_, err = s.PrepareDeliveryUnitAction(t.Context(), PrepareDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uB.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revB,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")
	_, err = s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uB.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revB,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	clC, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uC.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revC,
	})
	if err != nil {
		t.Fatalf("independent unit C must not be blocked by A's failed recheck: %v", err)
	}
	if _, err := s.FinishDeliveryUnitAction(t.Context(), clC.Delivery.ID, clC.Attempt.ID, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateSucceeded, ExternalRef: "pr:c-1",
	}); err != nil {
		t.Fatal(err)
	}

	// Once A gets a fresh passing verification, B becomes ready and Begin succeeds.
	if _, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, uA.Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: failA.Unit.Version,
		BaseRevision: base, HeadRevision: revA, ChecksPassed: true, ChecksSummary: "recheck passed on A",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uB.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revB,
	}); err != nil {
		t.Fatalf("expected B allowed once prerequisite A recovered readiness, got %v", err)
	}
}

func TestExternalClosureDoesNotReleaseDependentDelivery(t *testing.T) {
	s := openTest(t)
	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	base, revision := strings.Repeat("1", 40), strings.Repeat("a", 40)
	parent := mustCreateBlockedRequestInProject(t, s, proj.ID, proj.RootPath, "Externally completed parent", base, false)
	child, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Verified dependent", base, strings.Repeat("b", 40))
	group := mustCreateSeparatePRGroup(t, s, proj.ID, []domain.DeliveryGroupMemberSpec{
		{RequestID: parent}, {RequestID: child, DependsOn: []string{parent}},
	})
	eventID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO request_events(event_id,request_id,project_id,kind,occurred_at,record)
 VALUES(?,?,?,'work_blocked',?,'{"block_source":"acp","participant":"coordinator"}')`,
		eventID, parent, proj.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordExternalCompletion(t.Context(), parent, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: revision}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseExternalRequest(t.Context(), parent, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "Work finished outside Artel", Revision: revision, BlockEventID: eventID,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID: parent, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch, ExpectedRevision: revision,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")
	after, err := s.DeliveryGroupDetail(t.Context(), group.Group.ID)
	if err != nil || len(after.Units) != 2 {
		t.Fatalf("cannot read group after parent closure: %+v, %v", after, err)
	}
	if after.Units[0].Members[0].BlockedReason != "request_closed_external" ||
		after.Units[1].ReadinessState != domain.DeliveryUnitReadinessBlockedDependency {
		t.Fatalf("external closure released a delivery dependency: %+v", after.Units)
	}
}

func TestDeliveryGroupPolicyRevocationAndRestorationStatus(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Ready A", base, revA)
	reqB := mustCreateBlockedRequestInProject(t, s, proj.ID, proj.RootPath, "Blocked B", base, true)

	// 1. Ready separate_prs group, partial_ready separate_prs group, completed group, and unknown group.
	readyGroup := mustCreateSeparatePRGroup(t, s, proj.ID, []domain.DeliveryGroupMemberSpec{{RequestID: reqA}})
	partialGroup := mustCreateSeparatePRGroup(t, s, proj.ID, []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}})
	completedGroup := mustCreateSeparatePRGroup(t, s, proj.ID, []domain.DeliveryGroupMemberSpec{{RequestID: reqA}})
	unknownGroup := mustCreateSeparatePRGroup(t, s, proj.ID, []domain.DeliveryGroupMemberSpec{{RequestID: reqA}})

	for _, g := range []domain.DeliveryGroupDetail{readyGroup, partialGroup, completedGroup, unknownGroup} {
		if _, err := s.RecordDeliveryUnitAssembly(t.Context(), g.Group.ID, g.Units[0].Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
			Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
			BaseRevision: base, AssembledRevision: revA, DeliveryBranch: RequestWorkspaceBranchPrefix + reqA,
		}); err != nil {
			t.Fatal(err)
		}
	}
	mustFinishSingleUnitPR(t, s, completedGroup.Group.ID, completedGroup.Units[0].Unit.ID, base, revA, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateSucceeded, ExternalRef: "pr:done-1",
	})
	mustFinishSingleUnitPR(t, s, unknownGroup.Group.ID, unknownGroup.Units[0].Unit.ID, base, revA, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateUnknown, UnknownReason: domain.RevisionDeliveryUnknownResponseLost,
	})

	assertGroupStatusAndModeAllowed(t, s, readyGroup.Group.ID, domain.DeliveryGroupStatusReady, true)
	assertGroupStatusAndModeAllowed(t, s, partialGroup.Group.ID, domain.DeliveryGroupStatusPartialReady, true)
	assertGroupStatusAndModeAllowed(t, s, completedGroup.Group.ID, domain.DeliveryGroupStatusCompleted, true)
	assertGroupStatusAndModeAllowed(t, s, unknownGroup.Group.ID, domain.DeliveryGroupStatusUnknown, true)

	// Revoke separate_prs on project: ready and partial_ready MUST become blocked; completed and unknown stay visible.
	if _, err := s.SetProjectDeliveryGroupingPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryGroupingPolicyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 0,
		DefaultMode:  domain.DeliveryGroupingModeSinglePR,
		AllowedModes: []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeSinglePR},
	}); err != nil {
		t.Fatalf("revoke separate_prs: %v", err)
	}
	assertGroupStatusAndModeAllowed(t, s, readyGroup.Group.ID, domain.DeliveryGroupStatusBlocked, false)
	assertGroupStatusAndModeAllowed(t, s, partialGroup.Group.ID, domain.DeliveryGroupStatusBlocked, false)
	assertGroupStatusAndModeAllowed(t, s, completedGroup.Group.ID, domain.DeliveryGroupStatusCompleted, false)
	assertGroupStatusAndModeAllowed(t, s, unknownGroup.Group.ID, domain.DeliveryGroupStatusUnknown, false)

	// Restore separate_prs on project: ready and partial_ready recover cleanly.
	if _, err := s.SetProjectDeliveryGroupingPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryGroupingPolicyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1,
		DefaultMode:  domain.DeliveryGroupingModeAuto,
		AllowedModes: domain.AllDeliveryGroupingModes(),
	}); err != nil {
		t.Fatalf("restore separate_prs: %v", err)
	}
	assertGroupStatusAndModeAllowed(t, s, readyGroup.Group.ID, domain.DeliveryGroupStatusReady, true)
	assertGroupStatusAndModeAllowed(t, s, partialGroup.Group.ID, domain.DeliveryGroupStatusPartialReady, true)
}

func mustCreateSeparatePRGroup(t *testing.T, s *Store, projectID string, members []domain.DeliveryGroupMemberSpec) domain.DeliveryGroupDetail {
	t.Helper()
	res, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: projectID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs, Members: members,
	})
	if err != nil {
		t.Fatalf("create separate_prs group: %v", err)
	}
	return decodeGroupDetail(t, res)
}

func mustFinishSingleUnitPR(t *testing.T, s *Store, groupID, unitID, base, rev string, finish FinishRevisionDeliveryInput) {
	t.Helper()
	cl, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: rev,
	})
	if err != nil {
		t.Fatalf("begin PR: %v", err)
	}
	if _, err := s.FinishDeliveryUnitAction(t.Context(), cl.Delivery.ID, cl.Attempt.ID, finish); err != nil {
		t.Fatalf("finish PR: %v", err)
	}
}

func assertGroupStatusAndModeAllowed(t *testing.T, s *Store, groupID, wantStatus string, wantModeAllowed bool) {
	t.Helper()
	det, err := s.DeliveryGroupDetail(t.Context(), groupID)
	if err != nil {
		t.Fatalf("load group %s: %v", groupID, err)
	}
	if det.Status != wantStatus || det.ModeAllowedNow != wantModeAllowed {
		t.Fatalf("group %s: status=%s (want %s) mode_allowed_now=%t (want %t) reasons=%v",
			groupID, det.Status, wantStatus, det.ModeAllowedNow, wantModeAllowed, det.BlockingReasons)
	}
	if !wantModeAllowed && !slices.Contains(det.BlockingReasons, "group mode is currently disallowed by project grouping policy") {
		t.Fatalf("group %s: missing revoked-mode blocking reason in %v", groupID, det.BlockingReasons)
	}
}

func TestDeliveryGroupPinnedSourceRepoSurvivesProjectRootChangeAndRejectsMix(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "artel.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	repoX := proj.RootPath
	commonX := filepath.Join(repoX, ".git")
	repoY := filepath.Join(t.TempDir(), "repo-y")
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)

	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}

	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, repoX, "Closed on X", base, revA)
	// Unstarted todo member queued at X (no request_workspaces row yet) remains supported.
	reqBRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Pending on X",
	})
	if err != nil {
		t.Fatal(err)
	}
	var reqB domain.Request
	if err := json.Unmarshal(reqBRes.Body, &reqB); err != nil {
		t.Fatal(err)
	}

	group := mustCreateSeparatePRGroup(t, s, proj.ID, []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB.ID}})
	unitAID := group.Units[0].Unit.ID
	if _, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitAID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revA, DeliveryBranch: RequestWorkspaceBranchPrefix + reqA,
	}); err != nil {
		t.Fatalf("assemble A on X: %v", err)
	}

	// Owner changes project root from X to Y.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET root_path=? WHERE id=?", repoY, proj.ID); err != nil {
		t.Fatal(err)
	}

	assertGroupReadsPinnedRepoX(t, s, group.Group.ID, unitAID, repoX, commonX, base, revA)

	// Live project permissions still apply after root_path change.
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 1, CreatePullRequest: boolVal(false),
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.PrepareDeliveryUnitAction(t.Context(), PrepareDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitAID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	assertDeliveryGroupErrCode(t, err, "forbidden")

	assertMixedAndTamperedRepoRejected(t, s, proj.ID, reqA, group.Group.ID, unitAID, repoX, repoY)
}

func assertGroupReadsPinnedRepoX(t *testing.T, s *Store, groupID, unitID, repoX, commonX, base, revA string) {
	t.Helper()
	gotRoot, err := s.DeliveryGroupProjectRoot(t.Context(), groupID)
	if err != nil || gotRoot != repoX {
		t.Fatalf("DeliveryGroupProjectRoot: got %q err=%v, want %q", gotRoot, err, repoX)
	}
	binding, err := s.DeliveryGroupRepoBinding(t.Context(), groupID)
	if err != nil || binding.ProjectRoot != repoX || binding.RepoCommonDir != commonX {
		t.Fatalf("DeliveryGroupRepoBinding: got %+v err=%v, want (%q,%q)", binding, err, repoX, commonX)
	}
	_, wsRoot, err := s.DeliveryGroupWorkspaceContext(t.Context(), groupID)
	if err != nil || wsRoot != repoX {
		t.Fatalf("DeliveryGroupWorkspaceContext: got %q err=%v, want %q", wsRoot, err, repoX)
	}
	_, repoCtx, err := s.DeliveryGroupRepoContext(t.Context(), groupID)
	if err != nil || repoCtx.ProjectRoot != repoX || repoCtx.RepoCommonDir != commonX {
		t.Fatalf("DeliveryGroupRepoContext: got %+v err=%v, want (%q,%q)", repoCtx, err, repoX, commonX)
	}
	sources, err := s.DeliveryUnitSources(t.Context(), groupID, unitID)
	if err != nil || sources.ProjectRoot != repoX || sources.RepoCommonDir != commonX {
		t.Fatalf("DeliveryUnitSources: got (%q,%q) err=%v, want (%q,%q)", sources.ProjectRoot, sources.RepoCommonDir, err, repoX, commonX)
	}
	plan, err := s.PrepareDeliveryUnitAction(t.Context(), PrepareDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	if err != nil || plan.ProjectRoot != repoX || plan.RepoCommonDir != commonX {
		t.Fatalf("PrepareDeliveryUnitAction: got (%q,%q) err=%v, want (%q,%q)", plan.ProjectRoot, plan.RepoCommonDir, err, repoX, commonX)
	}
}

func assertMixedAndTamperedRepoRejected(t *testing.T, s *Store, projectID, reqA, groupID, unitID, repoX, repoY string) {
	t.Helper()
	// New request created after project moved to Y is queued at Y; mixing A(X) + C(Y) must fail without leaking paths.
	reqCRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID, Goal: "Created on Y",
	})
	if err != nil {
		t.Fatal(err)
	}
	var reqC domain.Request
	if err := json.Unmarshal(reqCRes.Body, &reqC); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: projectID, SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqC.ID}},
	})
	assertDeliveryGroupErrCode(t, err, "conflict")
	if strings.Contains(err.Error(), repoX) || strings.Contains(err.Error(), repoY) {
		t.Fatalf("conflict error must not leak internal repository paths: %v", err)
	}

	// Creating a new group solely for A(X) after project moved to Y still pins X, never silently Y.
	onlyA := mustCreateSeparatePRGroup(t, s, projectID, []domain.DeliveryGroupMemberSpec{{RequestID: reqA}})
	onlyABinding, err := s.DeliveryGroupRepoBinding(t.Context(), onlyA.Group.ID)
	if err != nil || onlyABinding.ProjectRoot != repoX {
		t.Fatalf("expected new group for A to stay pinned to X, got %+v err=%v", onlyABinding, err)
	}

	// Tampering A's workspace repo_common_dir to another repo identity must fail-closed on read/sources without leaking paths.
	fakeCommon := filepath.Join(repoY, ".git")
	if _, err := s.db.ExecContext(t.Context(), "UPDATE request_workspaces SET repo_common_dir=? WHERE request_id=?", fakeCommon, reqA); err != nil {
		t.Fatal(err)
	}
	_, err = s.DeliveryUnitSources(t.Context(), groupID, unitID)
	assertDeliveryGroupErrCode(t, err, "conflict")
	if strings.Contains(err.Error(), repoX) || strings.Contains(err.Error(), repoY) {
		t.Fatalf("identity mismatch error must not leak paths: %v", err)
	}
}

func TestDeliveryGroupAutoDecisionReplacementPreservesLatchedReviewRequirement(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)
	// Both requests closed in coordinator mode (no revmux review).
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Coord A", base, revA)
	reqB, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Coord B", base, revB)

	createRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal: "Auto latched review", RequestedMode: domain.DeliveryGroupingModeAuto,
		Members: []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	group := decodeGroupDetail(t, createRes)

	// Switch project to revmux for the first auto decision (single_pr combining A and B).
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET review_mode='revmux' WHERE id=?", proj.ID); err != nil {
		t.Fatal(err)
	}
	dec1Res, err := s.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, DecidedBy: domain.DeliveryDecisionSourceOwner,
		Strategy: domain.DeliveryGroupingStrategySinglePR, Explanation: "Initially combine under revmux",
	})
	if err != nil {
		t.Fatalf("first auto decision: %v", err)
	}
	dec1 := decodeGroupDetail(t, dec1Res)

	// Switch project back to coordinator, then replace decision moving A and B into separate units.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET review_mode='coordinator' WHERE id=?", proj.ID); err != nil {
		t.Fatal(err)
	}
	dec2Res, err := s.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: dec1.Group.Version, DecidedBy: domain.DeliveryDecisionSourceOwner,
		Strategy: domain.DeliveryGroupingStrategyPartitioned,
		Units: []domain.DeliveryUnitPartitionSpec{
			{UnitKey: "u-b", RequestIDs: []string{reqB}},
			{UnitKey: "u-a", RequestIDs: []string{reqA}},
		},
		Explanation: "Move A and B into separate PR units before assembly",
	})
	if err != nil {
		t.Fatalf("replace auto decision: %v", err)
	}
	dec2 := decodeGroupDetail(t, dec2Res)
	var unitA domain.DeliveryUnitDetail
	for _, u := range dec2.Units {
		if !u.ReviewRequired || !u.Members[0].SourceReviewRequired {
			t.Fatalf("replaced unit %s lost latched review requirement: %+v", u.Unit.UnitKey, u)
		}
		if u.Members[0].RequestID == reqA {
			unitA = u
		}
	}

	// Direct assembly of A on the same base MUST still await genuine revmux review and reject Begin.
	asmRes, err := s.RecordDeliveryUnitAssembly(t.Context(), group.Group.ID, unitA.Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: unitA.Unit.Version, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revA, DeliveryBranch: RequestWorkspaceBranchPrefix + reqA,
	})
	if err != nil {
		t.Fatalf("assemble direct A: %v", err)
	}
	asmA := decodeUnitDetail(t, asmRes)
	if !asmA.ReviewRequired || asmA.Verification.Satisfied || asmA.Verification.State != domain.DeliveryUnitVerificationAwaiting {
		t.Fatalf("direct A after decision replacement must await real revmux review, got %+v", asmA)
	}
	_, err = s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitA.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")

	// Recording real checks + revmux review_ref satisfies the latched requirement and unlocks Begin.
	if _, err := s.RecordDeliveryUnitVerification(t.Context(), group.Group.ID, unitA.Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitVerificationInput{
		Actor: domain.RequestOwner, ExpectedVersion: asmA.Unit.Version,
		BaseRevision: base, HeadRevision: revA, ChecksPassed: true, ChecksSummary: "make check passed",
		ReviewPassed: true, ReviewRef: "revmux:post-replace-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginDeliveryUnitAction(t.Context(), BeginDeliveryUnitActionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unitA.Unit.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedBaseRevision: base, ExpectedRevision: revA,
	}); err != nil {
		t.Fatalf("expected Begin allowed after real revmux verification, got %v", err)
	}
}

func TestRecordDeliveryUnitAssemblyRechecksLiveGroupingPolicyAndPreservesReplay(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)
	combined := strings.Repeat("e", 40)
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Part A", base, revA)
	reqB, _ := mustCreateClosedRequestInProject(t, s, proj.ID, proj.RootPath, "Part B", base, revB)

	// 1. Fixed separate_prs group and auto group resolved to single_pr (combined {A, B}).
	sep := mustCreateSeparatePRGroup(t, s, proj.ID, []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}})
	autoRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: proj.ID, SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal: "Auto combined", RequestedMode: domain.DeliveryGroupingModeAuto,
		Members: []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	autoGrp := decodeGroupDetail(t, autoRes)
	decRes, err := s.RecordDeliveryGroupDecision(t.Context(), autoGrp.Group.ID, uuid.NewV4().String(), RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, DecidedBy: domain.DeliveryDecisionSourceOwner,
		Strategy: domain.DeliveryGroupingStrategySinglePR, Explanation: "Combine A and B",
	})
	if err != nil {
		t.Fatal(err)
	}
	autoGrp = decodeGroupDetail(t, decRes)

	// Assemble unit 1 of separate_prs while allowed so we can verify exact replay after revocation.
	replayKey := uuid.NewV4().String()
	replayIn := RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revA, DeliveryBranch: RequestWorkspaceBranchPrefix + reqA,
	}
	firstRes, err := s.RecordDeliveryUnitAssembly(t.Context(), sep.Group.ID, sep.Units[0].Unit.ID, replayKey, replayIn)
	if err != nil {
		t.Fatalf("initial assembly of sep unit 0: %v", err)
	}

	// Narrow project to auto + separate_prs (disallowing combined auto outcome): auto single_pr assembly MUST fail without mutating DB.
	if _, err := s.SetProjectDeliveryGroupingPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryGroupingPolicyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 0,
		DefaultMode:  domain.DeliveryGroupingModeAuto,
		AllowedModes: []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeAuto, domain.DeliveryGroupingModeSeparatePRs},
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.RecordDeliveryUnitAssembly(t.Context(), autoGrp.Group.ID, autoGrp.Units[0].Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: combined, DeliveryBranch: "artel/delivery/auto/pr-1",
	})
	assertDeliveryGroupErrCode(t, err, "conflict")
	afterAuto, err := s.DeliveryUnitDetail(t.Context(), autoGrp.Group.ID, autoGrp.Units[0].Unit.ID)
	if err != nil || afterAuto.Unit.AssemblyState != domain.DeliveryUnitAssemblyPending || afterAuto.Unit.Version != 1 {
		t.Fatalf("disallowed auto assembly must not mutate DB, got %+v err=%v", afterAuto.Unit, err)
	}

	// Narrow project to single_pr only (disallowing separate_prs): new assembly of sep unit 1 fails, while exact replay of sep unit 0 succeeds!
	if _, err := s.SetProjectDeliveryGroupingPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryGroupingPolicyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1,
		DefaultMode:  domain.DeliveryGroupingModeSinglePR,
		AllowedModes: []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeSinglePR},
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.RecordDeliveryUnitAssembly(t.Context(), sep.Group.ID, sep.Units[1].Unit.ID, uuid.NewV4().String(), RecordDeliveryUnitAssemblyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1, Outcome: domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision: base, AssembledRevision: revB, DeliveryBranch: RequestWorkspaceBranchPrefix + reqB,
	})
	assertDeliveryGroupErrCode(t, err, "conflict")
	afterSep1, err := s.DeliveryUnitDetail(t.Context(), sep.Group.ID, sep.Units[1].Unit.ID)
	if err != nil || afterSep1.Unit.AssemblyState != domain.DeliveryUnitAssemblyPending || afterSep1.Unit.Version != 1 {
		t.Fatalf("disallowed separate_prs assembly must not mutate DB, got %+v err=%v", afterSep1.Unit, err)
	}
	replayed, err := s.RecordDeliveryUnitAssembly(t.Context(), sep.Group.ID, sep.Units[0].Unit.ID, replayKey, replayIn)
	if err != nil || string(replayed.Body) != string(firstRes.Body) {
		t.Fatalf("exact assembly replay must remain intact after policy revocation: err=%v", err)
	}
}

func TestDeliveryGroupsV20BackfillRepoBindingAndLatchedReview(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v20-backfill.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj, _ := seed(t, s)
	repoX := proj.RootPath
	commonX := filepath.Join(repoX, ".git")
	repoY := filepath.Join(t.TempDir(), "repo-y")
	base := strings.Repeat("1", 40)
	revA := strings.Repeat("a", 40)
	reqA, _ := mustCreateClosedRequestInProject(t, s, proj.ID, repoX, "Backfill A", base, revA)
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET review_mode='revmux' WHERE id=?", proj.ID); err != nil {
		t.Fatal(err)
	}
	grp := mustCreateSeparatePRGroup(t, s, proj.ID, []domain.DeliveryGroupMemberSpec{{RequestID: reqA}})
	// Simulate pre-backfill v20 row state + project root moved to Y + review_mode returned to coordinator.
	if _, err := s.db.ExecContext(t.Context(), `
UPDATE delivery_groups SET source_project_root='', source_repo_common_dir='' WHERE id=?;
UPDATE delivery_group_members SET review_required=0 WHERE group_id=?;
UPDATE projects SET root_path=?, review_mode='coordinator' WHERE id=?;`, grp.Group.ID, grp.Group.ID, repoY, proj.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("reopen for v20 backfill: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	binding, err := reopened.DeliveryGroupRepoBinding(t.Context(), grp.Group.ID)
	if err != nil || binding.ProjectRoot != repoX || binding.RepoCommonDir != commonX {
		t.Fatalf("backfill must recover pinned repo X (%q,%q), got %+v err=%v", repoX, commonX, binding, err)
	}
	var latched int
	if err := reopened.db.QueryRowContext(t.Context(), "SELECT review_required FROM delivery_group_members WHERE group_id=? AND request_id=?", grp.Group.ID, reqA).Scan(&latched); err != nil || latched != 1 {
		t.Fatalf("backfill must recover latched review_required=1, got %d err=%v", latched, err)
	}
}

func downgradeDeliveryGroupsToV19(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TABLE delivery_unit_delivery_attempts",
		"DROP TABLE delivery_unit_deliveries",
		"DROP TABLE delivery_unit_verifications",
		"DROP TABLE delivery_unit_members",
		"DROP TABLE delivery_units",
		"DROP TABLE delivery_group_members",
		"DROP TABLE delivery_groups",
		"DROP TABLE project_delivery_group_policies",
		"DROP TABLE legacy_request_epic_keys",
		"PRAGMA user_version=19",
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertV19StateAfterRollback(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var ver, v20Tables int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != 19 {
		t.Fatalf("expected user_version=19 after rollback, got %d err=%v", ver, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='delivery_groups'").Scan(&v20Tables); err != nil || v20Tables != 0 {
		t.Fatalf("expected no partial v20 tables after rollback, got %d err=%v", v20Tables, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// Observable failure: delivery group member evaluation for a closed
// review_flow_v1 request must match RequestResult.Cards against the passed
// revmux review's pre-close card versions, NOT post-close final card versions.
func TestDeliveryGroupReviewFlowMatchesPreClosePassedReviewCards(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startReviewFlowWithReadyWorkspace()
	headRev := strings.Repeat("e", 40)
	card := b.addAcceptedReviewFlowCard(reqID, "Group member card", headRev)
	preCloseVersion := card.Version

	zero := 0
	passedReview := runReviewFlowRevmuxRound(t, b, reqID, headRev, "verified", cardVersionTokens(card), ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources(),
	})
	b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{
		Revision: headRev, Verification: "verified", Summary: "closed for group delivery",
	})
	postCloseCard := readStoreCard(t, b.s, reqID, card.ID)
	if postCloseCard.State != "done" || postCloseCard.Version != preCloseVersion+1 {
		t.Fatalf("expected post-close done card at version %d, got %+v", preCloseVersion+1, postCloseCard)
	}
	if _, err := b.s.SetProjectDeliveryPolicy(t.Context(), b.projectID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}

	grp := mustCreateSeparatePRGroup(t, b.s, b.projectID, []domain.DeliveryGroupMemberSpec{{RequestID: reqID}})
	if len(grp.Members) != 1 || grp.Members[0].Readiness != domain.DeliveryMemberReadinessReady ||
		!grp.Members[0].ReviewSatisfied || grp.Members[0].BlockedReason != "" {
		t.Fatalf("expected ready & review_satisfied member for closed review_flow_v1 request, got %+v", grp.Members)
	}
	readRes, err := b.s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.Coordinator, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatalf("read closed request: %v", err)
	}
	closedReq, ok := readRes.(domain.Request)
	if !ok {
		t.Fatalf("unexpected ReadRequest result type: %T", readRes)
	}
	if closedReq.Result == nil || !slices.Equal(closedReq.Result.Cards, passedReview.Cards) {
		t.Fatalf("closed RequestResult.Cards must match passed review pre-close snapshot: got %+v want %+v", closedReq.Result, passedReview.Cards)
	}

	// Prove negative boundary: if Result.Cards mistakenly carried post-close
	// final card versions, DeliveryGroupDetail must flag missing_verified_review.
	if _, err := b.s.db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.result.cards[0].version',?) WHERE id=?`, postCloseCard.Version, reqID); err != nil {
		t.Fatal(err)
	}
	after, err := b.s.DeliveryGroupDetail(t.Context(), grp.Group.ID)
	if err != nil {
		t.Fatalf("DeliveryGroupDetail: %v", err)
	}
	if len(after.Members) != 1 || after.Members[0].ReviewSatisfied || after.Members[0].BlockedReason != "missing_verified_review" {
		t.Fatalf("expected missing_verified_review when Result.Cards carries post-close version, got %+v", after.Members)
	}
}
