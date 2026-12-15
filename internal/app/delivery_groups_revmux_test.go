package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func (e *groupTestEnv) createPendingRequest(goal string) string {
	e.t.Helper()
	reqRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: e.projectID, Goal: goal})
	if err != nil {
		e.t.Fatalf("create pending request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		e.t.Fatal(err)
	}
	return req.ID
}

func (e *groupTestEnv) finishPendingRequest(reqID, fileRel, content string) closedGroupReq {
	e.t.Helper()
	startRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		e.t.Fatalf("start pending request: %v", err)
	}
	var started domain.Request
	if err := json.Unmarshal(startRes.Body, &started); err != nil {
		e.t.Fatal(err)
	}
	cardRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{Title: "Finish " + fileRel})
	if err != nil {
		e.t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		e.t.Fatal(err)
	}
	full := filepath.Join(started.Workspace.Path, fileRel)
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	runDeliveryGit(e.t, started.Workspace.Path, "add", "--", fileRel)
	runDeliveryGit(e.t, started.Workspace.Path, "commit", "-m", "implement "+fileRel)
	rev := runDeliveryGit(e.t, started.Workspace.Path, "rev-parse", "HEAD")

	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: rev}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"}); err != nil {
		e.t.Fatal(err)
	}
	if e.reviewMode == domain.ReviewModeRevmux {
		e.passRequestReview(reqID, rev)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: rev, Verification: "local tests ok", Summary: "Done " + fileRel,
	}); err != nil {
		e.t.Fatal(err)
	}
	return closedGroupReq{
		requestID: reqID, cardID: card.ID, worktreeDir: started.Workspace.Path,
		baseRev: started.Workspace.BaseRevision, verifiedRev: rev,
	}
}

func TestDeliveryGroupBatchIdempotencyPrepareAndDeliver(t *testing.T) {
	// Observable failures (bugs+impl-2, adversarial-4):
	// 1) Retrying PrepareGroup with the same key after a conflict got 409 on version
	//    bump, shifted to a moved base, or began preparing previously skipped units.
	// 2) Retrying DeliverGroup with the same key started delivering newly ready units
	//    or accepted a different action with the same key before rejecting.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	env.enableProjectPRPolicy(true, true)
	reqA := env.createAndCloseRequest("Conflict A", "shared.txt", "from A\n")
	reqB := env.createAndCloseRequest("Conflict B", "shared.txt", "from B\n")
	pendingC := env.createPendingRequest("Later C")

	recipient := newRecordingUnitTestRecipient()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))

	verifyPrepareGroupIdempotency(t, env, svc, reqA, reqB, pendingC)
	verifyDeliverGroupIdempotency(t, env, svc, recipient)
}

func verifyPrepareGroupIdempotency(t *testing.T, env *groupTestEnv, svc *app.DeliveryGroupService, reqA, reqB closedGroupReq, pendingC string) {
	t.Helper()
	group := env.createGroup(domain.DeliveryGroupingModeAuto, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
		{RequestID: pendingC},
	})
	if _, err := env.store.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), store.RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: group.Group.Version,
		DecidedBy: domain.DeliveryDecisionSourceOwner, Strategy: domain.DeliveryGroupingStrategyPartitioned,
		Explanation: "Combine A+B and keep C separate",
		Units: []domain.DeliveryUnitPartitionSpec{
			{UnitKey: "pr-1", RequestIDs: []string{reqA.requestID, reqB.requestID}},
			{UnitKey: "pr-2", RequestIDs: []string{pendingC}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	prepKey := uuid.NewV4().String()
	rep1, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
	})
	if err != nil || rep1.Units[0].Outcome != "conflict" || rep1.Units[1].Outcome != "skipped_not_ready" {
		t.Fatalf("expected conflict + skipped_not_ready, got %+v err=%v", rep1.Units, err)
	}
	origConflictBase := rep1.Group.Units[0].Unit.BaseRevision

	// Advance main AND finish pending C so Unit 2 is now ready.
	base1 := env.commitOnMain("later.txt", "main moved\n", "advance main")
	env.finishPendingRequest(pendingC, "c.txt", "C done\n")

	// Identical retry with prepKey must return the exact original report without 409,
	// without shifting to base1, and without assembling previously skipped Unit 2.
	rep2, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
	})
	if err != nil || rep2.Units[0].Outcome != "conflict" || rep2.Units[1].Outcome != "skipped_not_ready" {
		t.Fatalf("PrepareGroup replay must preserve exact original report, got %+v err=%v", rep2.Units, err)
	}
	liveAfterReplay, err := env.store.DeliveryGroupDetail(t.Context(), group.Group.ID)
	if err != nil || liveAfterReplay.Units[0].Unit.BaseRevision != origConflictBase || liveAfterReplay.Units[1].Unit.AssemblyState != domain.DeliveryUnitAssemblyPending {
		t.Fatalf("PrepareGroup replay must not mutate live base or previously skipped unit: %+v err=%v", liveAfterReplay.Units, err)
	}

	// Reusing prepKey for DeliverGroup must fail 409 before any recipient call.
	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
		Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "conflict")

	// Conscious new key prepares Unit 2 on base1 cleanly.
	repNew, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	})
	if err != nil || repNew.Units[1].Outcome != "assembled" || repNew.Group.Units[1].Unit.BaseRevision != base1 {
		t.Fatalf("new PrepareGroup key should assemble newly ready Unit 2 on base1, got %+v err=%v", repNew, err)
	}
}

func verifyDeliverGroupIdempotency(t *testing.T, env *groupTestEnv, svc *app.DeliveryGroupService, recipient *recordingUnitTestRecipient) {
	t.Helper()
	req1 := env.createAndCloseRequest("Ready 1", "r1.txt", "1\n")
	pending2 := env.createPendingRequest("Pending 2")
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: req1.requestID},
		{RequestID: pending2},
	})
	mustPrepareGroup(t, svc, group.Group.ID)

	delKey := uuid.NewV4().String()
	rep1, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: delKey,
		Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || rep1.Units[0].Outcome != "succeeded" || rep1.Units[1].Outcome != "skipped_not_ready" || recipient.count() != 1 {
		t.Fatalf("expected 1 succeeded + 1 skipped_not_ready, got %+v calls=%d err=%v", rep1.Units, recipient.count(), err)
	}

	// Finish and prepare Unit 2 so it becomes ready.
	env.finishPendingRequest(pending2, "r2.txt", "2\n")
	mustPrepareGroup(t, svc, group.Group.ID)

	// Reusing delKey with a DIFFERENT action must fail 409 with 0 extra calls.
	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: delKey,
		Action: domain.DeliveryActionPublishBranch,
	})
	assertDomainErrCode(t, err, "conflict")
	if recipient.count() != 1 {
		t.Fatalf("different action with reused DeliverGroup key must make 0 extra calls, got %d", recipient.count())
	}

	// Identical replay with delKey must return exact original report and NOT deliver Unit 2.
	repReplay, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: delKey,
		Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || repReplay.Units[0].Outcome != "succeeded" || repReplay.Units[1].Outcome != "skipped_not_ready" || recipient.count() != 1 {
		t.Fatalf("DeliverGroup replay must not start newly ready Unit 2, got %+v calls=%d err=%v", repReplay.Units, recipient.count(), err)
	}

	// Conscious new key skips already-succeeded Unit 1 and delivers Unit 2 once.
	repNext, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || repNext.Units[0].Outcome != "already_succeeded" || repNext.Units[1].Outcome != "succeeded" || recipient.count() != 2 {
		t.Fatalf("new DeliverGroup key should deliver only remaining Unit 2, got %+v calls=%d err=%v", repNext.Units, recipient.count(), err)
	}
}

func TestDeliveryUnitVerifyAndPrepareInputKeyedIdempotency(t *testing.T) {
	// Observable failures (bugs+impl-3, bugs+impl-5):
	// 1) Retrying VerifyUnit with the same key failed version check or re-ran the
	//    check runner because receipts were keyed by runner output rather than inputs.
	// 2) PrepareUnit replay reconstructed hashes from current assembly and failed
	//    after later re-assembly or mishandled stale resolved_revision.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	base0 := env.mainHead()
	reqA := env.createAndCloseRequest("Conf A", "shared.txt", "A\n")
	reqB := env.createAndCloseRequest("Conf B", "shared.txt", "B\n")

	runnerCalls := 0
	svc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitCheckRunner(funcCheckRunner{fn: func(_ context.Context, _ app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
			runnerCalls++
			return app.DeliveryUnitCheckOutcome{Passed: true, Summary: fmt.Sprintf("run #%d", runnerCalls)}, nil
		}}),
	)
	group := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	u := mustPrepareGroup(t, svc, group.Group.ID).Group.Units[0]
	if u.Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict {
		t.Fatalf("expected conflict unit, got %+v", u.Unit)
	}

	// Resolve conflict with key P1 -> v3.
	resolved1 := createMergeResolvedCommit(t, env.repoDir, base0, []string{reqA.verifiedRev, reqB.verifiedRev}, "shared.txt", "A+B\n")
	p1Key := uuid.NewV4().String()
	conflictVer := u.Unit.Version
	uResolved, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: p1Key, ExpectedVersion: conflictVer, ResolvedRevision: resolved1,
	})
	if err != nil {
		t.Fatalf("resolve conflict with P1: %v", err)
	}

	// VerifyUnit with key V1 -> v4 (1 runner call).
	v1Key := uuid.NewV4().String()
	uVerified, err := svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uResolved.Unit.ID,
		IdempotencyKey: v1Key, ExpectedVersion: uResolved.Unit.Version,
	})
	if err != nil || !uVerified.Verification.Satisfied || runnerCalls != 1 {
		t.Fatalf("initial VerifyUnit failed: verified=%v calls=%d err=%v", uVerified.Verification.Satisfied, runnerCalls, err)
	}

	// Replay VerifyUnit with V1 and original expected_version -> returns cached v4 with 0 extra runner calls.
	uVerifiedReplay, err := svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uResolved.Unit.ID,
		IdempotencyKey: v1Key, ExpectedVersion: uResolved.Unit.Version,
	})
	if err != nil || uVerifiedReplay.Unit.Version != uVerified.Unit.Version || runnerCalls != 1 {
		t.Fatalf("VerifyUnit replay must skip version check and runner: ver=%d calls=%d err=%v", uVerifiedReplay.Unit.Version, runnerCalls, err)
	}
	// Reusing V1 with different expected_version -> 409 Conflict, 0 extra runner calls.
	_, err = svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uResolved.Unit.ID,
		IdempotencyKey: v1Key, ExpectedVersion: uVerified.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	if runnerCalls != 1 {
		t.Fatalf("mismatched VerifyUnit key reuse must not invoke runner, calls=%d", runnerCalls)
	}

	// Even after later version bump (v4), replaying P1 returns original v3 receipt cleanly.
	uP1Replay, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: p1Key, ExpectedVersion: conflictVer, ResolvedRevision: resolved1,
	})
	if err != nil || uP1Replay.Unit.Version != uResolved.Unit.Version || uP1Replay.Unit.AssembledRevision != resolved1 {
		t.Fatalf("PrepareUnit P1 replay should return exact original receipt, got %+v err=%v", uP1Replay.Unit, err)
	}

	// Reusing P1 with a different resolved_revision -> 409 Conflict; stale resolved_revision on new key -> 409 Conflict.
	otherRev := createStandaloneCommitOnBase(t, env.repoDir, base0, "other.txt", "x\n", "other")
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: p1Key, ExpectedVersion: conflictVer, ResolvedRevision: otherRev,
	})
	assertDomainErrCode(t, err, "conflict")
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uVerified.Unit.Version, ResolvedRevision: resolved1,
	})
	assertDomainErrCode(t, err, "conflict")
}

func TestDeliveryGroupCancelPreservesUnknownReportAndLocalOnlyRejectsSkipped(t *testing.T) {
	// Observable failures (arch+quality-1, adversarial-7):
	// 1) Canceling ctx during DeliverGroup caused DeliveryGroupDetail(ctx) to fail
	//    silently and return an empty Group{} instead of the known group + unknown guide.
	// 2) In local-only mode (target==nil), a group of only skipped_not_ready units
	//    returned 200 instead of 409 conflict while preserving policy denials and replays.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	reqA := env.createAndCloseRequest("Cancel A", "a.txt", "A\n")
	blockedB := env.createBlockedRequest("Blocked B")

	// 1. Local-only mode: policy disabled -> 403 forbidden even when unit is skipped_not_ready.
	localSvc := app.NewDeliveryGroupService(env.store, env.workspaces)
	blockedGroup := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{
		{RequestID: blockedB},
	})
	_, err := localSvc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: blockedGroup.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "forbidden")

	// Enable policy: local-only mode with all skipped_not_ready units MUST return 409 conflict!
	env.enableProjectPRPolicy(true, true)
	_, err = localSvc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: blockedGroup.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "conflict")

	// 2. Canceled ctx during DeliverGroup must still return populated Group + unknown + recovery guide.
	recipient := newRecordingUnitTestRecipient()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	mustPrepareGroup(t, svc, group.Group.ID)

	callCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	recipient.deliverHook = func(_ context.Context, _ app.DeliveryUnitTargetRequest, create func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error) {
		_ = create()
		cancel()
		return app.DeliveryTargetReceipt{}, context.Canceled
	}
	cancelKey := uuid.NewV4().String()
	rep, err := svc.DeliverGroup(callCtx, app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID,
		IdempotencyKey: cancelKey, Action: domain.DeliveryActionCreatePullRequest,
	})
	var uncertain *app.DeliveryUnitUncertainError
	if !errors.As(err, &uncertain) {
		t.Fatalf("expected DeliveryUnitUncertainError on cancel, got %v", err)
	}
	if rep.Group.Group.ID != group.Group.ID || rep.Group.Status != domain.DeliveryGroupStatusUnknown ||
		len(rep.Units) != 1 || rep.Units[0].Delivery == nil || rep.Units[0].Delivery.Recovery == nil {
		t.Fatalf("canceled DeliverGroup must return populated group + unknown + recovery guide, got %+v", rep)
	}

	// Replaying cancelKey even on a local-only (target==nil) service replays the original unknown report.
	replayed, err := localSvc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID,
		IdempotencyKey: cancelKey, Action: domain.DeliveryActionCreatePullRequest,
	})
	if !errors.As(err, &uncertain) || replayed.Group.Group.ID != group.Group.ID || recipient.count() != 1 {
		t.Fatalf("local-only service must still replay committed DeliverGroup receipt, calls=%d err=%v", recipient.count(), err)
	}
}

func TestDeliveryGroupPrerequisiteChainLiveRefVerificationAndBaseAlignment(t *testing.T) {
	// Observable failures (adversarial-1):
	// 1) After A succeeded, deleting/tampering A's live delivery branch still allowed
	//    dependent B to ship because only B's branch was checked and locked.
	// 2) Moving B to a new base while prerequisite A stayed on an old base allowed B
	//    to ship across mismatched bases; independent D must remain unaffected.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	env.enableProjectPRPolicy(true, true)
	base0 := env.mainHead()
	reqA := env.createAndCloseRequest("Chain A", "a.txt", "A\n")
	reqB := env.createAndCloseRequest("Chain B", "b.txt", "B\n")
	reqC := env.createAndCloseRequest("Chain C", "c.txt", "C\n")
	reqD := env.createAndCloseRequest("Independent D", "d.txt", "D\n")

	recipient := newRecordingUnitTestRecipient()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(passingCheckRunner("ok")),
	)
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID, DependsOn: []string{reqA.requestID}},
		{RequestID: reqC.requestID, DependsOn: []string{reqB.requestID}},
		{RequestID: reqD.requestID},
	})
	prep := mustPrepareGroup(t, svc, group.Group.ID)
	uA, uB, uC, uD := prep.Group.Units[0], prep.Group.Units[1], prep.Group.Units[2], prep.Group.Units[3]

	// Deliver A cleanly.
	if _, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uA.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: uA.Unit.BaseRevision, AssembledRevision: uA.Unit.AssembledRevision,
	}); err != nil {
		t.Fatalf("deliver A: %v", err)
	}

	// Delete A's live delivery branch -> B MUST be rejected (0 calls), while independent D SUCCEEDS!
	runDeliveryGit(t, env.repoDir, "update-ref", "-d", "refs/heads/"+uA.Unit.DeliveryBranch, uA.Unit.AssembledRevision)
	mustDeliverUnitErrCode(t, svc, group.Group.ID, uB.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	if _, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uD.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: uD.Unit.BaseRevision, AssembledRevision: uD.Unit.AssembledRevision,
	}); err != nil {
		t.Fatalf("independent D must succeed even when A's branch is missing: %v", err)
	}

	// Restore A's branch, deliver B, then verify delivering C locks transitive prerequisite A's ref too!
	runDeliveryGit(t, env.repoDir, "update-ref", "refs/heads/"+uA.Unit.DeliveryBranch, uA.Unit.AssembledRevision)
	if _, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uB.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: uB.Unit.BaseRevision, AssembledRevision: uB.Unit.AssembledRevision,
	}); err != nil {
		t.Fatalf("deliver B: %v", err)
	}

	recipient.deliverHook = func(_ context.Context, req app.DeliveryUnitTargetRequest, create func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error) {
		if req.UnitID == uC.Unit.ID {
			// While C is delivering, transitive prerequisite A's branch MUST be ref-locked!
			// #nosec G204 -- Test verifies transitive prerequisite ref lock during delivery.
			cmd := exec.CommandContext(t.Context(), "git", "-C", env.repoDir, "update-ref", "refs/heads/"+uA.Unit.DeliveryBranch, base0)
			cmd.Env = isolatedGitEnv(t)
			if out, refErr := cmd.CombinedOutput(); refErr == nil {
				t.Errorf("expected transitive prerequisite A branch to be ref-locked during C delivery, out=%s", out)
			}
		}
		return create(), nil
	}
	if _, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: uC.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: uC.Unit.BaseRevision, AssembledRevision: uC.Unit.AssembledRevision,
	}); err != nil {
		t.Fatalf("deliver C with locked prerequisite chain: %v", err)
	}

	// Base mismatch: new group with A2 -> B2 and independent D2. Deliver A2 on base0,
	// advance main to base1, re-prepare+verify B2 and D2 on base1 -> B2 MUST fail while D2 succeeds!
	recipient.deliverHook = nil
	verifyPrerequisiteBaseMismatchBlocksDependent(t, env, svc, recipient, reqA, reqB, reqD)
}

func verifyPrerequisiteBaseMismatchBlocksDependent(t *testing.T, env *groupTestEnv, svc *app.DeliveryGroupService, recipient *recordingUnitTestRecipient, reqA, reqB, reqD closedGroupReq) {
	t.Helper()
	g2 := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID, DependsOn: []string{reqA.requestID}},
		{RequestID: reqD.requestID},
	})
	p2 := mustPrepareGroup(t, svc, g2.Group.ID)
	uA2, uB2, uD2 := p2.Group.Units[0], p2.Group.Units[1], p2.Group.Units[2]
	if _, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g2.Group.ID, UnitID: uA2.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: uA2.Unit.BaseRevision, AssembledRevision: uA2.Unit.AssembledRevision,
	}); err != nil {
		t.Fatalf("deliver A2 on base0: %v", err)
	}

	// Move main to base1; re-prepare & verify B2 and D2 on base1 (A2 stays delivered on base0).
	env.commitOnMain("drift.txt", "base1\n", "advance main to base1")
	uB2, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g2.Group.ID, UnitID: uB2.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uB2.Unit.Version,
	})
	if err != nil {
		t.Fatalf("re-prepare B2 on base1: %v", err)
	}
	uB2, err = svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g2.Group.ID, UnitID: uB2.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uB2.Unit.Version,
	})
	if err != nil {
		t.Fatalf("verify B2 on base1: %v", err)
	}
	uD2, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g2.Group.ID, UnitID: uD2.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uD2.Unit.Version,
	})
	if err != nil {
		t.Fatalf("re-prepare D2 on base1: %v", err)
	}
	uD2, err = svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g2.Group.ID, UnitID: uD2.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uD2.Unit.Version,
	})
	if err != nil {
		t.Fatalf("verify D2 on base1: %v", err)
	}

	callsBefore := recipient.count()
	mustDeliverUnitErrCode(t, svc, g2.Group.ID, uB2.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	if recipient.count() != callsBefore {
		t.Fatalf("B2 with prerequisite A2 on old base must make 0 calls")
	}
	if _, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g2.Group.ID, UnitID: uD2.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: uD2.Unit.BaseRevision, AssembledRevision: uD2.Unit.AssembledRevision,
	}); err != nil {
		t.Fatalf("independent D2 on base1 must succeed: %v", err)
	}
}

func TestDeliveryUnitRefIntentCrashRecoveryAndConflictDeleteLock(t *testing.T) {
	// Observable failures (adversarial-2, arch+quality-5):
	// 1) Crashing after update-ref and before SQLite commit permanently bricked
	//    future preparation with ErrBranchCollision instead of rolling back the
	//    exact intended ref while still protecting foreign tips.
	// 2) Ignoring deleteBranchRefIfMatch failure on conflict left a stale branch
	//    that permanently bricked retry after the ref lock was cleared.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	reqA := env.createAndCloseRequest("Intent A", "shared.txt", "from A\n")

	verifyForwardPublishIntentRecovery(t, env, reqA)
	verifyConflictDeleteLockAndRecovery(t, env, reqA)
}

func verifyForwardPublishIntentRecovery(t *testing.T, env *groupTestEnv, reqA closedGroupReq) {
	t.Helper()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	u := group.Units[0]
	branch := "artel/delivery/" + group.Group.ID + "/" + u.Unit.UnitKey

	// Simulate real crash right after update-ref created `branch -> reqA.verifiedRev`
	// while SQLite unit is still `pending`, with write-ahead publish intent persisted.
	if err := env.store.SaveDeliveryUnitRefIntent(t.Context(), store.DeliveryUnitRefIntent{
		UnitID: u.Unit.ID, GroupID: group.Group.ID, DeliveryBranch: branch,
		Operation: store.DeliveryUnitRefIntentPublish, PreviousRevision: "", TargetRevision: reqA.verifiedRev,
	}); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, env.repoDir, "update-ref", "refs/heads/"+branch, reqA.verifiedRev)

	// Reopen store + RecoverACP, then retry PrepareUnit -> reconciles exact interrupted intent and succeeds!
	restarted, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	restartedSvc := app.NewDeliveryGroupService(restarted, app.NewRequestWorkspaces(restarted, env.dataDir))
	prepared, err := restartedSvc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	if err != nil || prepared.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		t.Fatalf("expected clean recovery after interrupted publish intent, got %+v err=%v", prepared.Unit, err)
	}

	// Verify foreign tip is STILL protected even when a publish intent exists.
	gForeign := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	uF := gForeign.Units[0]
	foreignBranch := "artel/delivery/" + gForeign.Group.ID + "/" + uF.Unit.UnitKey
	foreignTip := createStandaloneCommitOnBase(t, env.repoDir, reqA.baseRev, "foreign.txt", "keep\n", "foreign")
	if err := env.store.SaveDeliveryUnitRefIntent(t.Context(), store.DeliveryUnitRefIntent{
		UnitID: uF.Unit.ID, GroupID: gForeign.Group.ID, DeliveryBranch: foreignBranch,
		Operation: store.DeliveryUnitRefIntentPublish, PreviousRevision: "", TargetRevision: reqA.verifiedRev,
	}); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, env.repoDir, "update-ref", "refs/heads/"+foreignBranch, foreignTip)
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: gForeign.Group.ID, UnitID: uF.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uF.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	if got := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+foreignBranch); got != foreignTip {
		t.Fatalf("publish intent reconciliation must never overwrite foreign tip: got %s want %s", got, foreignTip)
	}
}

func verifyConflictDeleteLockAndRecovery(t *testing.T, env *groupTestEnv, reqA closedGroupReq) {
	t.Helper()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	u := mustPrepareGroup(t, svc, group.Group.ID).Group.Units[0]
	oldHead := u.Unit.AssembledRevision
	branch := u.Unit.DeliveryBranch

	// Move main to a conflicting change on shared.txt.
	env.commitOnMain("shared.txt", "conflicting main\n", "conflict on main")

	// Hold a real Git ref lockfile on refs/heads/<branch>.lock so deleteBranchRefIfMatch fails!
	lockPath := filepath.Join(env.repoDir, ".git", "refs", "heads", filepath.FromSlash(branch)+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}

	prepKey := uuid.NewV4().String()
	_, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: u.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")

	// Release lockfile and retry with current version -> pending delete intent cleans stale ref and records conflict cleanly!
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	afterLock, err := env.store.DeliveryUnitDetail(t.Context(), group.Group.ID, u.Unit.ID)
	if err != nil || afterLock.Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict {
		t.Fatalf("expected conflict persisted with pending delete intent, got %+v err=%v", afterLock.Unit, err)
	}
	repaired, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: afterLock.Unit.Version,
	})
	if err != nil || repaired.Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict {
		t.Fatalf("expected clean retry after ref lock removal, got %+v err=%v", repaired.Unit, err)
	}
	// Stale pre-conflict branch ref must now be deleted!
	// #nosec G204 -- Fixed git check on temporary test repository.
	checkCmd := exec.CommandContext(t.Context(), "git", "-C", env.repoDir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if checkCmd.Run() == nil {
		t.Fatalf("expected stale delivery branch %s (was %s) deleted after recovery", branch, oldHead)
	}
}

func TestDeliveryUnitCheckoutCleanupSkipsUnlockedOnLockTimeout(t *testing.T) {
	// Observable failure (arch+quality-4): if re-acquiring the project lock times
	// out during WithDeliveryUnitCheckout cleanup, running cleanup anyway mutated
	// Git worktree state without holding the project lock.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	reqA := env.createAndCloseRequest("Lock timeout A", "a.txt", "A\n")
	env.workspaces.SetCheckoutCleanupLockTimeoutForTest(40 * time.Millisecond)

	var observedWorkdir string
	var heldUnlock func()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitCheckRunner(funcCheckRunner{fn: func(_ context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
			observedWorkdir = req.Workdir
			unlock, lockErr := env.workspaces.LockProjectRootForTest(t.Context(), env.repoDir)
			if lockErr != nil {
				return app.DeliveryUnitCheckOutcome{}, lockErr
			}
			heldUnlock = unlock
			return app.DeliveryUnitCheckOutcome{}, errors.New("abort after acquiring lock")
		}}),
	)
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	u := mustPrepareGroup(t, svc, group.Group.ID).Group.Units[0]

	_, err := svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	if err == nil {
		t.Fatal("expected runner error")
	}
	if heldUnlock == nil || observedWorkdir == "" {
		t.Fatal("expected check runner to acquire project lock and capture workdir")
	}
	// Because the project lock stayed held past cleanup timeout, workdir must NOT have been removed unlocked!
	if _, statErr := os.Stat(observedWorkdir); statErr != nil {
		heldUnlock()
		t.Fatalf("cleanup must not remove checkout while project lock is held: %v", statErr)
	}
	heldUnlock()
	_ = os.RemoveAll(observedWorkdir)
}
