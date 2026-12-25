package app_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"}); err != nil {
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
	// 1) Abruptly terminating a daemon process between real git update-ref and
	//    SQLite commit left an uncommitted delivery branch while SQLite stayed
	//    pending, permanently bricking retry with ErrBranchCollision unless the
	//    exact persisted publish intent is reconciled without touching foreign tips.
	// 2) Ignoring deleteBranchRefIfMatch failure on conflict left a stale branch
	//    that permanently bricked retry after the ref lock was cleared.
	verifyRealProcessCrashBetweenUpdateRefAndSQLite(t)

	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	reqA := env.createAndCloseRequest("Intent A", "shared.txt", "from A\n")
	verifyConflictDeleteLockAndRecovery(t, env, reqA)
}

func TestDeliveryGroupCrashSubprocessHelper(t *testing.T) {
	mode := os.Getenv("ARTEL_CRASH_HELPER_MODE")
	if mode == "" {
		return
	}
	dbPath := os.Getenv("ARTEL_CRASH_DB")
	dataDir := os.Getenv("ARTEL_CRASH_DATA_DIR")
	groupID := os.Getenv("ARTEL_CRASH_GROUP_ID")
	unitID := os.Getenv("ARTEL_CRASH_UNIT_ID")
	key := os.Getenv("ARTEL_CRASH_KEY")
	expectedVer, _ := strconv.ParseInt(os.Getenv("ARTEL_CRASH_EXPECTED_VER"), 10, 64)

	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("crash helper open store: %v", err)
	}
	defer func() { _ = s.Close() }()
	ws := app.NewRequestWorkspaces(s, dataDir)
	svc := app.NewDeliveryGroupService(s, ws)

	switch mode {
	case "prepare-unit-after-ref":
		svc.SetPrepareHooksForTest(nil, func(string) {
			os.Exit(99)
		})
		_, _ = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
			Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitID,
			IdempotencyKey: key, ExpectedVersion: expectedVer,
		})
		t.Fatal("prepare-unit-after-ref helper did not hit crash point")
	case "prepare-group-after-step0":
		svc.SetPrepareGroupStepHookForTest(func(stepIndex int, _ app.PrepareDeliveryUnitOutcome) error {
			if stepIndex == 0 {
				os.Exit(99)
			}
			return nil
		})
		_, _ = svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
			Actor: domain.RequestOwner, GroupID: groupID, IdempotencyKey: key,
		})
		t.Fatal("prepare-group-after-step0 helper did not hit crash point")
	default:
		t.Fatalf("unknown crash helper mode: %s", mode)
	}
}

func runCrashHelperSubprocess(t *testing.T, mode, dbPath, dataDir, groupID, unitID, key string, expectedVer int64) {
	t.Helper()
	// #nosec G204 G702 -- Re-executes current test binary in isolated temp workspace to exercise real process crash recovery.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDeliveryGroupCrashSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"ARTEL_CRASH_HELPER_MODE="+mode,
		"ARTEL_CRASH_DB="+dbPath,
		"ARTEL_CRASH_DATA_DIR="+dataDir,
		"ARTEL_CRASH_GROUP_ID="+groupID,
		"ARTEL_CRASH_UNIT_ID="+unitID,
		"ARTEL_CRASH_KEY="+key,
		"ARTEL_CRASH_EXPECTED_VER="+strconv.FormatInt(expectedVer, 10),
	)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 99 {
		t.Fatalf("expected crash helper %s to exit 99, got err=%v output=%s", mode, err, out)
	}
}

func verifyRealProcessCrashBetweenUpdateRefAndSQLite(t *testing.T) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	reqA := env.createAndCloseRequest("Real Crash A", "shared.txt", "from A\n")
	g1 := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	gForeign := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	u1 := g1.Units[0]
	uF := gForeign.Units[0]
	branch1 := "artel/delivery/" + g1.Group.ID + "/" + u1.Unit.UnitKey
	foreignBranch := "artel/delivery/" + gForeign.Group.ID + "/" + uF.Unit.UnitKey

	// Close parent DB handle so only the child process owns SQLite during the crash.
	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	runCrashHelperSubprocess(t, "prepare-unit-after-ref", env.dbPath, env.dataDir, g1.Group.ID, u1.Unit.ID, uuid.NewV4().String(), u1.Unit.Version)
	runCrashHelperSubprocess(t, "prepare-unit-after-ref", env.dbPath, env.dataDir, gForeign.Group.ID, uF.Unit.ID, uuid.NewV4().String(), uF.Unit.Version)

	// Verify the child's real git update-ref actually published branch1 before dying.
	crashedTip := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+branch1)

	// Reopen store after child termination (single active connection) and verify
	// SQLite still has unit pending + real publish RefIntent pointing to crashedTip.
	restarted, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	srcBefore, err := restarted.DeliveryUnitSources(t.Context(), g1.Group.ID, u1.Unit.ID)
	if err != nil {
		t.Fatal(err)
	}
	if srcBefore.UnitDetail.Unit.AssemblyState != domain.DeliveryUnitAssemblyPending ||
		srcBefore.RefIntent == nil ||
		srcBefore.RefIntent.Operation != store.DeliveryUnitRefIntentPublish ||
		srcBefore.RefIntent.TargetRevision != crashedTip {
		t.Fatalf("expected pending unit with real publish ref intent=%s after crash, got unit=%+v intent=%+v", crashedTip, srcBefore.UnitDetail.Unit, srcBefore.RefIntent)
	}
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	restartedSvc := app.NewDeliveryGroupService(restarted, app.NewRequestWorkspaces(restarted, env.dataDir))
	prepared, err := restartedSvc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g1.Group.ID, UnitID: u1.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u1.Unit.Version,
	})
	if err != nil || prepared.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		t.Fatalf("expected clean recovery after real child crash between update-ref and SQLite, got %+v err=%v", prepared.Unit, err)
	}

	// On gForeign (also crashed after real update-ref), an external actor replaces
	// the branch with a foreign commit -> recovery MUST fail closed and keep foreignTip.
	foreignTip := createStandaloneCommitOnBase(t, env.repoDir, reqA.baseRev, "foreign.txt", "keep\n", "foreign")
	runDeliveryGit(t, env.repoDir, "update-ref", "refs/heads/"+foreignBranch, foreignTip)
	_, err = restartedSvc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: gForeign.Group.ID, UnitID: uF.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uF.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	if got := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+foreignBranch); got != foreignTip {
		t.Fatalf("publish intent reconciliation must never overwrite foreign tip: got %s want %s", got, foreignTip)
	}
}

func createRefLockFile(t *testing.T, repoDir, branch string) string {
	t.Helper()
	lockPath := filepath.Join(repoDir, ".git", "refs", "heads", filepath.FromSlash(branch)+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	return lockPath
}

func assertBranchDeleted(t *testing.T, repoDir, branch, oldHead string) {
	t.Helper()
	// #nosec G204 -- Fixed git check on temporary test repository.
	checkCmd := exec.CommandContext(t.Context(), "git", "-C", repoDir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if checkCmd.Run() == nil {
		t.Fatalf("expected stale delivery branch %s (was %s) deleted after recovery", branch, oldHead)
	}
}

func verifyConflictDeleteLockAndRecovery(t *testing.T, env *groupTestEnv, reqA closedGroupReq) {
	t.Helper()
	// Observable failure: when conflict committed in SQLite (v2->v3) and
	// deleteBranchRefIfMatch failed on a temporary ref lock, PrepareUnit lacked a
	// durable resumable receipt tied to the original request, so retrying
	// PrepareUnit(same key, old expected_version) or PrepareGroup(same key) after
	// releasing the lock permanently failed with 409 version_conflict.
	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	reqB := env.createAndCloseRequest("Intent B", "other-b.txt", "from B\n")

	// Prepare three groups on base0 before moving main to a conflicting commit:
	// gUnit (single PrepareUnit retry), gBatch (PrepareGroup retry + remaining unit),
	// gNewer (newer branch must not be touched by retrying the older conflict key).
	gUnit := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})
	uUnit := mustPrepareGroup(t, svc, gUnit.Group.ID).Group.Units[0]

	gBatch := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	uBatch1, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: gBatch.Group.ID, UnitID: gBatch.Units[0].Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: gBatch.Units[0].Unit.Version,
	})
	if err != nil {
		t.Fatalf("initial prepare gBatch unit 1: %v", err)
	}

	gNewer := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})
	uNewer := mustPrepareGroup(t, svc, gNewer.Group.ID).Group.Units[0]

	// Advance main with a conflicting change on shared.txt.
	conflictBase := env.commitOnMain("shared.txt", "conflicting main\n", "conflict on main")

	verifySinglePrepareUnitConflictDeleteRetry(t, env, svc, gUnit.Group.ID, uUnit)
	verifyPrepareGroupConflictDeleteRetry(t, env, svc, gBatch.Group.ID, uBatch1)
	verifyConflictDeleteRetryProtectsNewerBranch(t, env, svc, gNewer.Group.ID, uNewer, reqA, conflictBase)
}

func verifySinglePrepareUnitConflictDeleteRetry(t *testing.T, env *groupTestEnv, svc *app.DeliveryGroupService, groupID string, u domain.DeliveryUnitDetail) {
	t.Helper()
	oldHead := u.Unit.AssembledRevision
	branch := u.Unit.DeliveryBranch
	origVer := u.Unit.Version

	lockPath := createRefLockFile(t, env.repoDir, branch)
	prepKey := uuid.NewV4().String()
	_, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: origVer,
	})
	assertDomainErrCode(t, err, "conflict")

	afterLock, err := env.store.DeliveryUnitDetail(t.Context(), groupID, u.Unit.ID)
	if err != nil || afterLock.Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict || afterLock.Unit.Version != origVer+1 {
		t.Fatalf("expected conflict at v=%d persisted with pending delete intent, got %+v err=%v", origVer+1, afterLock.Unit, err)
	}

	// While ref lock is still held: retrying with SAME key & origVer must still fail 409 (cleanup not done),
	// and reusing prepKey with DIFFERENT parameters (expected_version=v+1) must fail 409 conflict.
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: origVer,
	})
	assertDomainErrCode(t, err, "conflict")
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: afterLock.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")

	// Release lockfile and retry with ORIGINAL prepKey and ORIGINAL origVer:
	// must complete deferred delete, return v3 conflict WITHOUT another version bump, and delete oldHead.
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	repaired, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: origVer,
	})
	if err != nil || repaired.Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict || repaired.Unit.Version != afterLock.Unit.Version {
		t.Fatalf("expected clean retry with original key/version without version bump (want v=%d), got %+v err=%v", afterLock.Unit.Version, repaired.Unit, err)
	}
	assertBranchDeleted(t, env.repoDir, branch, oldHead)

	// Replaying prepKey again returns the exact promoted HTTP 200 receipt; mismatched params still fail 409.
	replayed, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: origVer,
	})
	if err != nil || replayed.Unit.Version != afterLock.Unit.Version {
		t.Fatalf("expected idempotent replay after recovery, got %+v err=%v", replayed.Unit, err)
	}
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: afterLock.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
}

func verifyPrepareGroupConflictDeleteRetry(t *testing.T, env *groupTestEnv, svc *app.DeliveryGroupService, groupID string, u1 domain.DeliveryUnitDetail) {
	t.Helper()
	oldHead := u1.Unit.AssembledRevision
	branch := u1.Unit.DeliveryBranch
	origVer := u1.Unit.Version

	lockPath := createRefLockFile(t, env.repoDir, branch)
	groupKey := uuid.NewV4().String()
	_, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID, IdempotencyKey: groupKey,
	})
	assertDomainErrCode(t, err, "conflict")

	// Unit 1 committed conflict (v+1); Unit 2 was not prepared yet.
	mid, err := env.store.DeliveryGroupDetail(t.Context(), groupID)
	if err != nil || mid.Units[0].Unit.Version != origVer+1 || mid.Units[0].Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict ||
		mid.Units[1].Unit.AssemblyState != domain.DeliveryUnitAssemblyPending {
		t.Fatalf("expected Unit 1 conflict (v=%d) and Unit 2 pending after lock failure, got %+v err=%v", origVer+1, mid.Units, err)
	}

	// Remove lock and retry the SAME PrepareGroup with the SAME groupKey:
	// must complete Unit 1's deferred delete without bumping version, delete oldHead, and assemble Unit 2!
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	rep, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID, IdempotencyKey: groupKey,
	})
	if err != nil {
		t.Fatalf("PrepareGroup retry with same key after lock release must succeed: %v", err)
	}
	if len(rep.Units) != 2 || rep.Units[0].Outcome != "conflict" || rep.Units[1].Outcome != "assembled" {
		t.Fatalf("expected conflict + assembled on resumed PrepareGroup, got %+v", rep.Units)
	}
	after, err := env.store.DeliveryGroupDetail(t.Context(), groupID)
	if err != nil || after.Units[0].Unit.Version != origVer+1 {
		t.Fatalf("Unit 1 version must not bump again on resumed PrepareGroup (want v=%d), got %+v err=%v", origVer+1, after.Units[0].Unit, err)
	}
	assertBranchDeleted(t, env.repoDir, branch, oldHead)

	// Reusing groupKey for DeliverGroup must still fail 409.
	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID, IdempotencyKey: groupKey,
		Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "conflict")
}

func verifyConflictDeleteRetryProtectsNewerBranch(t *testing.T, env *groupTestEnv, svc *app.DeliveryGroupService, groupID string, u domain.DeliveryUnitDetail, reqA closedGroupReq, conflictBase string) {
	t.Helper()
	branch := u.Unit.DeliveryBranch
	origVer := u.Unit.Version

	lockPath := createRefLockFile(t, env.repoDir, branch)
	oldKey := uuid.NewV4().String()
	_, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: oldKey, ExpectedVersion: origVer,
	})
	assertDomainErrCode(t, err, "conflict")
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	// Another request resolves the conflict onto a newer branch tip (v+2).
	resolvedNew := createMergeResolvedCommit(t, env.repoDir, conflictBase, []string{reqA.verifiedRev}, "shared.txt", "resolved newer\n")
	newer, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: origVer + 1, ResolvedRevision: resolvedNew,
	})
	if err != nil || newer.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled || newer.Unit.AssembledRevision != resolvedNew {
		t.Fatalf("expected newer resolution to succeed, got %+v err=%v", newer.Unit, err)
	}

	// Retrying oldKey returns oldKey's committed conflict (v+1) and MUST NOT delete or touch newer branch tip!
	oldReplay, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.Unit.ID,
		IdempotencyKey: oldKey, ExpectedVersion: origVer,
	})
	if err != nil || oldReplay.Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict || oldReplay.Unit.Version != origVer+1 {
		t.Fatalf("expected oldKey to return its own committed conflict receipt (v=%d), got %+v err=%v", origVer+1, oldReplay.Unit, err)
	}
	if got := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+branch); got != resolvedNew {
		t.Fatalf("retrying old conflict key must never touch newer branch tip: got %s want %s", got, resolvedNew)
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

func TestDeliveryUnitConcurrentPreparePreservesWinnerBranchAndReceipt(t *testing.T) {
	// Observable failure: a concurrent PrepareUnit B reading RefIntent before
	// acquiring the project lock waited until winner A committed and cleared its
	// intent, then executed stale reconcilePublishIntent and deleted A's branch.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	reqA := env.createAndCloseRequest("Race A", "shared.txt", "from A\n")
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	u := group.Units[0]

	aPublished := make(chan struct{})
	allowACommit := make(chan struct{})
	bSawIntentPreLock := make(chan struct{})

	svcA := app.NewDeliveryGroupService(env.store, env.workspaces)
	svcA.SetPrepareHooksForTest(nil, func(string) {
		close(aPublished)
		<-allowACommit
	})
	svcB := app.NewDeliveryGroupService(env.store, env.workspaces)
	svcB.SetPrepareHooksForTest(func(unitID string) {
		src, srcErr := env.store.DeliveryUnitSources(t.Context(), group.Group.ID, unitID)
		if srcErr != nil || src.RefIntent == nil || src.RefIntent.Operation != store.DeliveryUnitRefIntentPublish {
			t.Errorf("expected competitor B to observe A's in-flight publish RefIntent before lock, got %+v err=%v", src.RefIntent, srcErr)
		}
		close(bSawIntentPreLock)
	}, nil)

	keyA := uuid.NewV4().String()
	keyB := uuid.NewV4().String()
	var (
		wg         sync.WaitGroup
		resA       domain.DeliveryUnitDetail
		errA, errB error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resA, errA = svcA.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
			Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
			IdempotencyKey: keyA, ExpectedVersion: u.Unit.Version,
		})
	}()

	<-aPublished
	go func() {
		defer wg.Done()
		_, errB = svcB.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
			Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
			IdempotencyKey: keyB, ExpectedVersion: u.Unit.Version,
		})
	}()

	<-bSawIntentPreLock
	// Give B a brief moment to enter WithProjectLock wait queue before A commits.
	time.Sleep(25 * time.Millisecond)
	close(allowACommit)
	wg.Wait()

	if errA != nil || resA.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		t.Fatalf("expected winner A to succeed, got %+v err=%v", resA.Unit, errA)
	}
	assertDomainErrCode(t, errB, "conflict")

	// Winner A's branch, SQLite state, and idempotency receipt must all stay intact.
	liveTip := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+resA.Unit.DeliveryBranch)
	if liveTip != resA.Unit.AssembledRevision {
		t.Fatalf("competitor B must not roll back winner A's branch: live=%s want=%s", liveTip, resA.Unit.AssembledRevision)
	}
	liveSrc, err := env.store.DeliveryUnitSources(t.Context(), group.Group.ID, u.Unit.ID)
	if err != nil || liveSrc.RefIntent != nil || liveSrc.UnitDetail.Unit.Version != resA.Unit.Version ||
		liveSrc.UnitDetail.Unit.AssembledRevision != resA.Unit.AssembledRevision {
		t.Fatalf("expected winner state preserved with no intent, got unit=%+v intent=%+v err=%v", liveSrc.UnitDetail.Unit, liveSrc.RefIntent, err)
	}
	svcReplay := app.NewDeliveryGroupService(env.store, env.workspaces)
	replayed, err := svcReplay.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: keyA, ExpectedVersion: u.Unit.Version,
	})
	if err != nil || replayed.Unit.Version != resA.Unit.Version || replayed.Unit.AssembledRevision != resA.Unit.AssembledRevision {
		t.Fatalf("expected winner A receipt replay intact, got %+v err=%v", replayed.Unit, err)
	}
}

func TestDeliveryGroupPrepareMidBatchCrashAndFailureReplayWithoutCollision(t *testing.T) {
	// Observable failure (bugs+impl-2 after partial batch failure/crash):
	// When PrepareGroup committed conflict on Unit 1 (v1->v2) and then failed or
	// crashed before writing the final group receipt, deleting the group
	// reservation caused retrying with the same key to re-derive Unit 1's key
	// with v2 (409 collision) or assemble previously skipped units.
	verifyPrepareGroupRealCrashRecovery(t)
	verifyPrepareGroupInProcessFailureRecovery(t)
}

func setupThreeUnitConflictSkipReadyGroup(t *testing.T, env *groupTestEnv) (domain.DeliveryGroupDetail, string) {
	t.Helper()
	reqA := env.createAndCloseRequest("Mid A", "shared.txt", "from A\n")
	reqB := env.createAndCloseRequest("Mid B", "shared.txt", "from B\n")
	pendingC := env.createPendingRequest("Mid Pending C")
	reqD := env.createAndCloseRequest("Mid D", "d.txt", "from D\n")
	group := env.createGroup(domain.DeliveryGroupingModeAuto, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
		{RequestID: pendingC},
		{RequestID: reqD.requestID},
	})
	if _, err := env.store.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), store.RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: group.Group.Version,
		DecidedBy: domain.DeliveryDecisionSourceOwner, Strategy: domain.DeliveryGroupingStrategyPartitioned,
		Explanation: "Conflict A+B, pending C, independent D",
		Units: []domain.DeliveryUnitPartitionSpec{
			{UnitKey: "pr-1", RequestIDs: []string{reqA.requestID, reqB.requestID}},
			{UnitKey: "pr-2", RequestIDs: []string{pendingC}},
			{UnitKey: "pr-3", RequestIDs: []string{reqD.requestID}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	detail, err := env.store.DeliveryGroupDetail(t.Context(), group.Group.ID)
	if err != nil {
		t.Fatal(err)
	}
	return detail, pendingC
}

func verifyPrepareGroupRealCrashRecovery(t *testing.T) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	base0 := env.mainHead()
	group, pendingC := setupThreeUnitConflictSkipReadyGroup(t, env)
	prepKey := uuid.NewV4().String()

	// Close parent DB handle before spawning child process that crashes after Step 0 (conflict).
	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	runCrashHelperSubprocess(t, "prepare-group-after-step0", env.dbPath, env.dataDir, group.Group.ID, "", prepKey, 0)

	// Reopen fresh store after child exit, run RecoverACP, advance main AND finish pending C.
	restarted, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	env.store = restarted
	env.workspaces = app.NewRequestWorkspaces(restarted, env.dataDir)
	env.commitOnMain("later.txt", "base1\n", "advance main after crash")
	env.finishPendingRequest(pendingC, "c.txt", "C done after crash\n")

	svc := app.NewDeliveryGroupService(restarted, env.workspaces)
	rep, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
	})
	if err != nil {
		t.Fatalf("PrepareGroup retry after mid-batch crash must succeed without 409 collision: %v", err)
	}
	if len(rep.Units) != 3 || rep.Units[0].Outcome != "conflict" || rep.Units[1].Outcome != "skipped_not_ready" || rep.Units[2].Outcome != "assembled" {
		t.Fatalf("unexpected resumed outcomes after crash: %+v", rep.Units)
	}
	live, err := restarted.DeliveryGroupDetail(t.Context(), group.Group.ID)
	if err != nil || live.Units[0].Unit.BaseRevision != base0 || live.Units[1].Unit.AssemblyState != domain.DeliveryUnitAssemblyPending {
		t.Fatalf("resumed PrepareGroup must keep Unit 1 on base0 and leave skipped Unit 2 pending: %+v err=%v", live.Units, err)
	}
	// Reusing prepKey for DeliverGroup must still fail 409.
	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
		Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "conflict")
}

func verifyPrepareGroupInProcessFailureRecovery(t *testing.T) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	base0 := env.mainHead()
	group, pendingC := setupThreeUnitConflictSkipReadyGroup(t, env)
	prepKey := uuid.NewV4().String()

	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	svc.SetPrepareGroupStepHookForTest(func(stepIndex int, _ app.PrepareDeliveryUnitOutcome) error {
		if stepIndex == 0 {
			return errors.New("injected transient mid-batch failure")
		}
		return nil
	})
	if _, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
	}); err == nil {
		t.Fatal("expected injected mid-batch error")
	}

	// Advance main and make previously skipped Unit 2 ready, then clear hook and retry same key.
	env.commitOnMain("later2.txt", "base1\n", "advance main after failure")
	env.finishPendingRequest(pendingC, "c2.txt", "C done\n")
	svc.SetPrepareGroupStepHookForTest(nil)

	rep, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
	})
	if err != nil {
		t.Fatalf("PrepareGroup retry after mid-batch error must resume cleanly: %v", err)
	}
	if len(rep.Units) != 3 || rep.Units[0].Outcome != "conflict" || rep.Units[1].Outcome != "skipped_not_ready" || rep.Units[2].Outcome != "assembled" {
		t.Fatalf("unexpected resumed outcomes after in-process failure: %+v", rep.Units)
	}
	live, err := env.store.DeliveryGroupDetail(t.Context(), group.Group.ID)
	if err != nil || live.Units[0].Unit.BaseRevision != base0 || live.Units[1].Unit.AssemblyState != domain.DeliveryUnitAssemblyPending {
		t.Fatalf("resumed PrepareGroup must keep Unit 1 on base0 and leave skipped Unit 2 pending: %+v err=%v", live.Units, err)
	}
}

func execSQLiteTestStmt(t *testing.T, dbPath, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), query); err != nil {
		t.Fatalf("exec sqlite stmt: %v", err)
	}
}

func TestDeliveryGroupDeliverReceiptPersistFailurePreservesFence(t *testing.T) {
	// Observable failure: ignoring CompleteDeliveryGroupOperation errors in
	// persistDeliverGroupReceipt reported batch receipt success on DB failure,
	// and releasing the reservation dropped duplicate-dispatch protection on retry.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	env.enableProjectPRPolicy(true, true)
	req1 := env.createAndCloseRequest("Deliver Fault 1", "f1.txt", "1\n")
	pending2 := env.createPendingRequest("Deliver Fault Pending 2")
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: req1.requestID},
		{RequestID: pending2},
	})
	recipient := newRecordingUnitTestRecipient()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	mustPrepareGroup(t, svc, group.Group.ID)

	// Inject a trigger that fails ONLY the final DeliverGroup receipt UPDATE
	// (CompleteDeliveryGroupOperation) right after Unit 1 succeeds.
	execSQLiteTestStmt(t, env.dbPath, `CREATE TRIGGER fail_deliver_group_receipt_complete
 BEFORE UPDATE ON mutation_receipts
 WHEN NEW.method='DELIVERY_GROUP_OP' AND NEW.path LIKE '%/deliver' AND NEW.status=200
 BEGIN SELECT RAISE(ABORT,'injected deliver receipt persist fault'); END`)

	delKey := uuid.NewV4().String()
	_, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: delKey,
		Action: domain.DeliveryActionCreatePullRequest,
	})
	if err == nil {
		t.Fatal("DeliverGroup must return error when CompleteDeliveryGroupOperation fails")
	}
	if recipient.count() != 1 {
		t.Fatalf("expected Unit 1 delivered once before receipt persist fault, got calls=%d", recipient.count())
	}

	// Remove the trigger and make Unit 2 ready. Retrying delKey MUST remain
	// fenced (409 conflict, 0 extra calls) instead of releasing protection.
	execSQLiteTestStmt(t, env.dbPath, `DROP TRIGGER fail_deliver_group_receipt_complete`)
	env.finishPendingRequest(pending2, "f2.txt", "2\n")
	mustPrepareGroup(t, svc, group.Group.ID)

	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: delKey,
		Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "conflict")
	if recipient.count() != 1 {
		t.Fatalf("retrying fenced delKey must make 0 extra calls, got %d", recipient.count())
	}

	// After restart + RecoverACP, delKey stays permanently fenced as 409 (0 calls),
	// while a conscious new key skips Unit 1 (already_succeeded) and delivers Unit 2 once.
	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	restartedSvc := app.NewDeliveryGroupService(restarted, app.NewRequestWorkspaces(restarted, env.dataDir), app.WithDeliveryUnitTarget(recipient))
	_, err = restartedSvc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: delKey,
		Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "conflict")
	if recipient.count() != 1 {
		t.Fatalf("post-restart retry of interrupted delKey must make 0 extra calls, got %d", recipient.count())
	}

	repNext, err := restartedSvc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || repNext.Units[0].Outcome != "already_succeeded" || repNext.Units[1].Outcome != "succeeded" || recipient.count() != 2 {
		t.Fatalf("conscious new key should skip Unit 1 and deliver Unit 2 once, got %+v calls=%d err=%v", repNext.Units, recipient.count(), err)
	}
}

func TestDeliveryGroupPrepareBaseChangeDefersDependentChainAndCompletesIndependent(t *testing.T) {
	// Observable failure (bugs+impl-1): when A, dependent B (depends on A),
	// transitive dependent C (depends on B), and independent V were already ready
	// on base0, advancing main caused PrepareGroup to freeze B/C as planned;
	// reassembling A moved A to awaiting_verification or conflict, making B/C
	// waiting_dependency/blocked_dependency so PrepareUnit(B) failed 409, lost A's
	// report, never prepared V, and left retries with the same key stuck.
	verifyBaseChangeDependentDeferral(t, false)
	verifyBaseChangeDependentDeferral(t, true)
}

func verifyBaseChangeDependentDeferral(t *testing.T, conflictOnA bool) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	svc := app.NewDeliveryGroupService(env.store, env.workspaces)

	reqA := env.createAndCloseRequest("Chain A", "shared.txt", "A change\n")
	reqB := env.createAndCloseRequest("Chain B", "b.txt", "B change\n")
	reqC := env.createAndCloseRequest("Chain C", "c.txt", "C change\n")
	reqV := env.createAndCloseRequest("Independent V", "v.txt", "V change\n")
	pendingS := env.createPendingRequest("Independent Pending S")

	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID, DependsOn: []string{reqA.requestID}},
		{RequestID: reqC.requestID, DependsOn: []string{reqB.requestID}},
		{RequestID: reqV.requestID},
		{RequestID: pendingS},
	})
	initRep := mustPrepareGroup(t, svc, group.Group.ID)
	if len(initRep.Units) != 5 || initRep.Units[0].Outcome != "assembled" || initRep.Units[1].Outcome != "assembled" ||
		initRep.Units[2].Outcome != "assembled" || initRep.Units[3].Outcome != "assembled" || initRep.Units[4].Outcome != "skipped_not_ready" {
		t.Fatalf("expected A,B,C,V assembled and S skipped_not_ready on base0, got %+v", initRep.Units)
	}

	var base1 string
	if conflictOnA {
		base1 = env.commitOnMain("shared.txt", "conflicting main\n", "conflicting advance on main")
	} else {
		base1 = env.commitOnMain("unrelated.txt", "clean main move\n", "non-conflicting advance on main")
	}

	prepKey := uuid.NewV4().String()
	rep, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
	})
	if err != nil {
		t.Fatalf("PrepareGroup after base change (conflictOnA=%v) must not fail 409: %v", conflictOnA, err)
	}
	assertBaseChangeDependentReport(t, rep, conflictOnA, base1)

	// Finish independent pending S so S becomes ready, then replay with prepKey:
	// must return exact original report without touching previously skipped S.
	env.finishPendingRequest(pendingS, "s.txt", "S finished\n")
	replayed, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: prepKey,
	})
	if err != nil {
		t.Fatalf("PrepareGroup replay after base change failed: %v", err)
	}
	assertBaseChangeDependentReport(t, replayed, conflictOnA, base1)
	live, err := env.store.DeliveryGroupDetail(t.Context(), group.Group.ID)
	if err != nil || live.Units[4].Unit.AssemblyState != domain.DeliveryUnitAssemblyPending {
		t.Fatalf("replay must not assemble previously skipped independent S: %+v err=%v", live.Units[4].Unit, err)
	}
}

func assertBaseChangeDependentReport(t *testing.T, rep app.PrepareDeliveryGroupReport, conflictOnA bool, base1 string) {
	t.Helper()
	if len(rep.Units) != 5 {
		t.Fatalf("expected 5 unit outcomes, got %+v", rep.Units)
	}
	wantA := "assembled"
	wantDepReadiness := domain.DeliveryUnitReadinessWaitingDependency
	if conflictOnA {
		wantA = "conflict"
		wantDepReadiness = domain.DeliveryUnitReadinessBlockedDependency
	}
	if rep.Units[0].Outcome != wantA {
		t.Fatalf("expected A outcome=%s, got %+v", wantA, rep.Units[0])
	}
	for _, idx := range []int{1, 2} {
		u := rep.Units[idx]
		if u.Outcome != "skipped_not_ready" || u.ReadinessState != wantDepReadiness || len(u.BlockingReasons) == 0 {
			t.Fatalf("expected dependent step %d skipped_not_ready (%s) with blocking reasons, got %+v", idx, wantDepReadiness, u)
		}
	}
	if rep.Units[3].Outcome != "assembled" || rep.Group.Units[3].Unit.BaseRevision != base1 {
		t.Fatalf("expected independent V assembled on base1=%s, got outcome=%+v unit=%+v", base1, rep.Units[3], rep.Group.Units[3].Unit)
	}
	if rep.Units[4].Outcome != "skipped_not_ready" {
		t.Fatalf("expected independent pending S skipped_not_ready, got %+v", rep.Units[4])
	}
}

func TestDeliveryGroupAutoDecisionBlockedDuringPendingRefIntentAfterRealCrash(t *testing.T) {
	// Observable failure (adversarial-1): if a daemon process crashed in an auto
	// group right after git update-ref for pr-1 and before SQLite commit, unit
	// remained pending while delivery_unit_ref_intents recorded the live branch.
	// Replacing the decision (owner or agent import) succeeded and blindly wiped
	// delivery_unit_ref_intents and units, stranding pr-1 and bricking recovery.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base\n",
	})
	reqA := env.createAndCloseRequest("Auto Crash A", "a.txt", "A\n")
	reqB := env.createAndCloseRequest("Auto Crash B", "b.txt", "B\n")
	group := env.createGroup(domain.DeliveryGroupingModeAuto, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	if _, err := env.store.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), store.RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: group.Group.Version,
		DecidedBy: domain.DeliveryDecisionSourceOwner, Strategy: domain.DeliveryGroupingStrategySeparatePRs,
		Explanation: "Initial separate PRs decision before preparation",
	}); err != nil {
		t.Fatal(err)
	}
	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	decided, err := env.store.DeliveryGroupDetail(t.Context(), group.Group.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Export a valid agent decision packet BEFORE preparation starts so we test
	// that transactional import rejects replacement once a crash leaves a ref intent.
	packet, err := svc.BuildDecisionPacket(t.Context(), domain.RequestOwner, group.Group.ID)
	if err != nil {
		t.Fatalf("build decision packet: %v", err)
	}
	u1 := decided.Units[0]
	branch1 := "artel/delivery/" + group.Group.ID + "/" + u1.Unit.UnitKey

	// Close parent DB handle and crash a real child process between update-ref and SQLite commit.
	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	runCrashHelperSubprocess(t, "prepare-unit-after-ref", env.dbPath, env.dataDir, group.Group.ID, u1.Unit.ID, uuid.NewV4().String(), u1.Unit.Version)
	crashedTip := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+branch1)

	restarted, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	restartedSvc := app.NewDeliveryGroupService(restarted, app.NewRequestWorkspaces(restarted, env.dataDir))

	// 1. Owner decision replacement MUST fail 409 without deleting intents or units.
	_, err = restarted.RecordDeliveryGroupDecision(t.Context(), group.Group.ID, uuid.NewV4().String(), store.RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: decided.Group.Version,
		DecidedBy: domain.DeliveryDecisionSourceOwner, Strategy: domain.DeliveryGroupingStrategySinglePR,
		Explanation: "Attempted replacement during pending ref intent",
	})
	assertDomainErrCode(t, err, "conflict")

	// 2. Agent decision import using the pre-exported valid packet MUST also fail 409.
	_, err = restartedSvc.ImportAgentDecision(t.Context(), app.ImportDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: uuid.NewV4().String(),
		Response: domain.DeliveryGroupDecisionResponse{
			SchemaVersion:         domain.DeliveryGroupDecisionResponseSchema,
			GroupID:               packet.GroupID,
			GroupVersion:          packet.GroupVersion,
			GroupingPolicyVersion: packet.GroupingPolicy.Version,
			PacketDigest:          packet.PacketDigest,
			AgentLabel:            "planner-agent",
			Strategy:              domain.DeliveryGroupingStrategySinglePR,
			Explanation:           "Attempted agent replacement during pending ref intent",
		},
	})
	assertDomainErrCode(t, err, "conflict")

	// 3. Original units, ref intent, and Git branch must all stay intact.
	srcAfterReject, err := restarted.DeliveryUnitSources(t.Context(), group.Group.ID, u1.Unit.ID)
	if err != nil || srcAfterReject.RefIntent == nil || srcAfterReject.RefIntent.TargetRevision != crashedTip ||
		len(srcAfterReject.GroupDetail.Units) != 2 || srcAfterReject.GroupDetail.Group.Version != decided.Group.Version {
		t.Fatalf("expected original units and ref intent preserved after rejected decision replacement, got src=%+v err=%v", srcAfterReject, err)
	}
	if got := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+branch1); got != crashedTip {
		t.Fatalf("rejected decision replacement must not touch live branch: got %s want %s", got, crashedTip)
	}

	// 4. Resuming original preparation reconciles the crashed ref intent and completes both units cleanly.
	rep, err := restartedSvc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	})
	if err != nil || len(rep.Units) != 2 || rep.Units[0].Outcome != "assembled" || rep.Units[1].Outcome != "assembled" {
		t.Fatalf("expected original preparation to recover cleanly after restart, got %+v err=%v", rep, err)
	}
}

func initSeparateGitRepo(t *testing.T, dir, fileName, content string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, dir, "add", "--", fileName)
	runDeliveryGit(t, dir, "commit", "-m", "init "+fileName)
	return runDeliveryGit(t, dir, "rev-parse", "refs/heads/main")
}

func TestDeliveryGroupPinnedSourceRepoRecoveryDeliveryAndTamperRejection(t *testing.T) {
	// Observable failures (adversarial-1):
	// 1) After changing project root_path from X to Y, crash recovery or ordinary
	//    preparation/delivery read mutable projects.root_path (Y) instead of the
	//    group's pinned source repo (X), risking clearing intents from Y's view or
	//    mutating Y while leaving crashed refs stranded in X.
	// 2) Replacing directory X on disk with a different Git repository was not
	//    rejected before reconciling/clearing delivery_unit_ref_intents, or leaked
	//    host filesystem paths in error messages.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{
		"shared.txt": "base in X\n",
	})
	env.enableProjectPRPolicy(true, true)
	reqA := env.createAndCloseRequest("Pinned X A", "a.txt", "from X\n")

	gCrash := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})
	gNormal := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})
	gTamper := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})

	uCrash := gCrash.Units[0]
	uTamper := gTamper.Units[0]
	branchCrash := "artel/delivery/" + gCrash.Group.ID + "/" + uCrash.Unit.UnitKey
	branchTamper := "artel/delivery/" + gTamper.Group.ID + "/" + uTamper.Unit.UnitKey

	// Close parent DB and crash real child processes after update-ref in X.
	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	runCrashHelperSubprocess(t, "prepare-unit-after-ref", env.dbPath, env.dataDir, gCrash.Group.ID, uCrash.Unit.ID, uuid.NewV4().String(), uCrash.Unit.Version)
	runCrashHelperSubprocess(t, "prepare-unit-after-ref", env.dbPath, env.dataDir, gTamper.Group.ID, uTamper.Unit.ID, uuid.NewV4().String(), uTamper.Unit.Version)

	// Create a distinct temp Git repository Y and switch project root_path from X -> Y.
	repoY := filepath.Join(t.TempDir(), "repo-y")
	initSeparateGitRepo(t, repoY, "y.txt", "repo Y\n")
	refsYBefore := runDeliveryGit(t, repoY, "show-ref")

	restarted, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := app.New(restarted).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+env.projectID, app.Command{
		Action:          app.EditProject,
		ProjectID:       env.projectID,
		ExpectedVersion: 1,
		RootPath:        &repoY,
	}); err != nil {
		t.Fatalf("update project root_path X -> Y: %v", err)
	}

	recipient := newRecordingUnitTestRecipient()
	ws := app.NewRequestWorkspaces(restarted, env.dataDir)
	svc := app.NewDeliveryGroupService(restarted, ws, app.WithDeliveryUnitTarget(recipient))

	// 1. Crash recovery on gCrash MUST run in pinned X while leaving Y untouched.
	recovered, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: gCrash.Group.ID, UnitID: uCrash.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uCrash.Unit.Version,
	})
	if err != nil || recovered.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		t.Fatalf("expected crash recovery in pinned X after root_path changed to Y, got %+v err=%v", recovered.Unit, err)
	}
	if got := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+branchCrash); got != recovered.Unit.AssembledRevision {
		t.Fatalf("expected recovered branch in X at %s, got %s", recovered.Unit.AssembledRevision, got)
	}

	// 2. Ordinary PrepareGroup + DeliverGroup on gNormal MUST run in X and invoke test recipient, leaving Y untouched.
	mustPrepareGroup(t, svc, gNormal.Group.ID)
	delRep, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: gNormal.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || len(delRep.Units) != 1 || delRep.Units[0].Outcome != "succeeded" || recipient.count() != 1 {
		t.Fatalf("expected normal delivery in pinned X after root_path changed to Y, got %+v calls=%d err=%v", delRep.Units, recipient.count(), err)
	}
	if refsYAfter := runDeliveryGit(t, repoY, "show-ref"); refsYAfter != refsYBefore {
		t.Fatalf("Y repository must remain untouched: before=%q after=%q", refsYBefore, refsYAfter)
	}

	// 3. Tamper with X on disk: move X aside and place a distinct Git repo at path X.
	// Recovery MUST fail closed without mutating Git, without clearing RefIntent, and without leaking paths.
	verifyTamperedRepoXRejectedWithoutMutationOrIntentClear(t, restarted, svc, env.repoDir, repoY, gTamper.Group.ID, uTamper, branchTamper)
}

func verifyTamperedRepoXRejectedWithoutMutationOrIntentClear(
	t *testing.T,
	restarted *store.Store,
	svc *app.DeliveryGroupService,
	repoX, repoY, groupID string,
	uTamper domain.DeliveryUnitDetail,
	branchTamper string,
) {
	t.Helper()
	backupX := repoX + ".orig"
	if err := os.Rename(repoX, backupX); err != nil {
		t.Fatal(err)
	}
	restored := false
	t.Cleanup(func() {
		if !restored {
			_ = os.RemoveAll(repoX)
			_ = os.Rename(backupX, repoX)
		}
	})
	initSeparateGitRepo(t, repoX, "impostor.txt", "impostor\n")
	impostorRefsBefore := runDeliveryGit(t, repoX, "show-ref")

	_, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: uTamper.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uTamper.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	if strings.Contains(err.Error(), repoX) || strings.Contains(err.Error(), repoY) || strings.Contains(err.Error(), ".git") {
		t.Fatalf("repo mismatch error must not leak host filesystem paths: %q", err.Error())
	}
	if impostorRefsAfter := runDeliveryGit(t, repoX, "show-ref"); impostorRefsAfter != impostorRefsBefore {
		t.Fatalf("impostor repo at X must not be mutated: before=%q after=%q", impostorRefsBefore, impostorRefsAfter)
	}
	srcStillPending, err := restarted.DeliveryUnitSources(t.Context(), groupID, uTamper.Unit.ID)
	if err != nil || srcStillPending.RefIntent == nil || srcStillPending.RefIntent.Operation != store.DeliveryUnitRefIntentPublish {
		t.Fatalf("tampered X must never clear delivery_unit_ref_intents, got %+v err=%v", srcStillPending.RefIntent, err)
	}

	// Restore real X -> recovery on gTamper now completes cleanly.
	if err := os.RemoveAll(repoX); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backupX, repoX); err != nil {
		t.Fatal(err)
	}
	restored = true
	tamperRecovered, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: uTamper.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uTamper.Unit.Version,
	})
	if err != nil || tamperRecovered.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		t.Fatalf("expected recovery after restoring real X, got %+v err=%v", tamperRecovered.Unit, err)
	}
	if got := runDeliveryGit(t, repoX, "rev-parse", "refs/heads/"+branchTamper); got != tamperRecovered.Unit.AssembledRevision {
		t.Fatalf("expected recovered tamper branch in X at %s, got %s", tamperRecovered.Unit.AssembledRevision, got)
	}
}

func attachOwnerWorktreeWithStagedChange(t *testing.T, repoDir, branch string) (string, string, func()) {
	t.Helper()
	ownerDir := filepath.Join(t.TempDir(), "owner-wt")
	runDeliveryGit(t, repoDir, "worktree", "add", ownerDir, branch)
	head := runDeliveryGit(t, ownerDir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(ownerDir, "owner-wip.txt"), []byte("staged wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, ownerDir, "add", "--", "owner-wip.txt")
	detach := func() {
		runDeliveryGit(t, repoDir, "worktree", "remove", "--force", ownerDir)
	}
	return ownerDir, head, detach
}

func assertOwnerWorktreePreserved(t *testing.T, repoDir, ownerDir, branch, wantHead string) {
	t.Helper()
	if got := runDeliveryGit(t, ownerDir, "rev-parse", "HEAD"); got != wantHead {
		t.Fatalf("owner worktree HEAD mutated: got %s want %s", got, wantHead)
	}
	if got := runDeliveryGit(t, repoDir, "rev-parse", "refs/heads/"+branch); got != wantHead {
		t.Fatalf("checked-out branch %s mutated: got %s want %s", branch, got, wantHead)
	}
	status := runDeliveryGit(t, ownerDir, "status", "--porcelain")
	if !strings.Contains(status, "A  owner-wip.txt") {
		t.Fatalf("owner worktree staged index lost: status=%q", status)
	}
}

func TestDeliveryUnitRecoveryAndDeferredDeletePreserveOwnerCheckedOutWorktree(t *testing.T) {
	// Observable failure (adversarial-4): reconcilePublishIntent,
	// reconcileDeleteIntent, rollbackBranchRefErr, and deleteBranchRefIfMatch did
	// not check checkDeliveryBranchAvailable before update-ref; if an owner opened
	// the delivery branch in a linked worktree after a crash (first write,
	// replacement, or conflict deletion), recovery silently mutated/deleted the
	// checked-out branch and corrupted the owner's HEAD and staged index.
	verifyCheckedOutWorktreeBlocksFirstWriteRecovery(t)
	verifyCheckedOutWorktreeBlocksReplacementRecovery(t)
	verifyCheckedOutWorktreeBlocksDeferredConflictDelete(t)
}

func verifyCheckedOutWorktreeBlocksFirstWriteRecovery(t *testing.T) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{"shared.txt": "base\n"})
	reqA := env.createAndCloseRequest("CheckedOut First A", "a.txt", "A\n")
	g := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})
	u := g.Units[0]
	branch := "artel/delivery/" + g.Group.ID + "/" + u.Unit.UnitKey

	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	runCrashHelperSubprocess(t, "prepare-unit-after-ref", env.dbPath, env.dataDir, g.Group.ID, u.Unit.ID, uuid.NewV4().String(), u.Unit.Version)

	restarted, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	svc := app.NewDeliveryGroupService(restarted, app.NewRequestWorkspaces(restarted, env.dataDir))

	ownerDir, crashedHead, detach := attachOwnerWorktreeWithStagedChange(t, env.repoDir, branch)
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	assertOwnerWorktreePreserved(t, env.repoDir, ownerDir, branch, crashedHead)
	src, err := restarted.DeliveryUnitSources(t.Context(), g.Group.ID, u.Unit.ID)
	if err != nil || src.RefIntent == nil || src.RefIntent.Operation != store.DeliveryUnitRefIntentPublish {
		t.Fatalf("first-write publish intent must stay preserved while branch is checked out, got %+v err=%v", src.RefIntent, err)
	}

	detach()
	recovered, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	if err != nil || recovered.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		t.Fatalf("first-write recovery should succeed once owner worktree detaches, got %+v err=%v", recovered.Unit, err)
	}
}

func verifyCheckedOutWorktreeBlocksReplacementRecovery(t *testing.T) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{"shared.txt": "base\n"})
	reqA := env.createAndCloseRequest("CheckedOut Replace A", "a.txt", "A\n")
	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	g := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})
	u := mustPrepareGroup(t, svc, g.Group.ID).Group.Units[0]
	branch := u.Unit.DeliveryBranch
	base1 := env.commitOnMain("unrelated.txt", "main moved\n", "advance main")

	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	runCrashHelperSubprocess(t, "prepare-unit-after-ref", env.dbPath, env.dataDir, g.Group.ID, u.Unit.ID, uuid.NewV4().String(), u.Unit.Version)

	restarted, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	restartedSvc := app.NewDeliveryGroupService(restarted, app.NewRequestWorkspaces(restarted, env.dataDir))

	ownerDir, crashedNewHead, detach := attachOwnerWorktreeWithStagedChange(t, env.repoDir, branch)
	_, err = restartedSvc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	assertOwnerWorktreePreserved(t, env.repoDir, ownerDir, branch, crashedNewHead)
	src, err := restarted.DeliveryUnitSources(t.Context(), g.Group.ID, u.Unit.ID)
	if err != nil || src.RefIntent == nil || src.RefIntent.Operation != store.DeliveryUnitRefIntentPublish || src.RefIntent.PreviousRevision != u.Unit.AssembledRevision {
		t.Fatalf("replacement publish intent must stay preserved while branch is checked out, got %+v err=%v", src.RefIntent, err)
	}

	detach()
	recovered, err := restartedSvc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	if err != nil || recovered.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled || recovered.Unit.BaseRevision != base1 {
		t.Fatalf("replacement recovery should succeed on base1 once owner worktree detaches, got %+v err=%v", recovered.Unit, err)
	}
}

func verifyCheckedOutWorktreeBlocksDeferredConflictDelete(t *testing.T) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{"shared.txt": "base\n"})
	reqA := env.createAndCloseRequest("CheckedOut Conflict A", "shared.txt", "from A\n")
	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	g := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})
	u := mustPrepareGroup(t, svc, g.Group.ID).Group.Units[0]
	branch := u.Unit.DeliveryBranch
	oldHead := u.Unit.AssembledRevision
	origVer := u.Unit.Version

	env.commitOnMain("shared.txt", "conflicting main\n", "conflict on main")
	lockPath := createRefLockFile(t, env.repoDir, branch)
	prepKey := uuid.NewV4().String()
	_, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: origVer,
	})
	assertDomainErrCode(t, err, "conflict")
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	// Owner opens the stale branch in a linked worktree before deferred delete runs.
	ownerDir, checkedOutHead, detach := attachOwnerWorktreeWithStagedChange(t, env.repoDir, branch)
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: origVer,
	})
	assertDomainErrCode(t, err, "conflict")
	assertOwnerWorktreePreserved(t, env.repoDir, ownerDir, branch, checkedOutHead)
	src, err := env.store.DeliveryUnitSources(t.Context(), g.Group.ID, u.Unit.ID)
	if err != nil || src.RefIntent == nil || src.RefIntent.Operation != store.DeliveryUnitRefIntentDelete {
		t.Fatalf("conflict delete intent must stay preserved while branch is checked out, got %+v err=%v", src.RefIntent, err)
	}

	detach()
	repaired, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: origVer,
	})
	if err != nil || repaired.Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict || repaired.Unit.Version != origVer+1 {
		t.Fatalf("deferred conflict delete should succeed without version bump once owner worktree detaches, got %+v err=%v", repaired.Unit, err)
	}
	assertBranchDeleted(t, env.repoDir, branch, oldHead)
}

func TestDeliveryUnitModeRevokedBetweenPrecheckAndCommitRollsBackRefAndAllowsAutoReplacement(t *testing.T) {
	// Observable failure (adversarial-3): if project grouping policy revokes a
	// mode deterministically between PrepareUnit's precheck and
	// RecordDeliveryUnitAssembly (after git update-ref already created or
	// replaced the delivery branch), the newly created branch must be deleted, a
	// replaced branch must be restored to its prior tip, SQLite state and ref
	// intents must stay clean, and an auto group must allow replacing its
	// decision with a still-permitted shape.
	verifyModeRevokedRollsBackNewAutoBranchAndAllowsReplacement(t)
	verifyModeRevokedRollsBackReplacedBranch(t)
}

func verifyModeRevokedRollsBackNewAutoBranchAndAllowsReplacement(t *testing.T) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{"shared.txt": "base\n"})
	reqA := env.createAndCloseRequest("Revoke Auto A", "a.txt", "A\n")
	reqB := env.createAndCloseRequest("Revoke Auto B", "b.txt", "B\n")
	g := env.createGroup(domain.DeliveryGroupingModeAuto, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	if _, err := env.store.RecordDeliveryGroupDecision(t.Context(), g.Group.ID, uuid.NewV4().String(), store.RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: g.Group.Version,
		DecidedBy: domain.DeliveryDecisionSourceOwner, Strategy: domain.DeliveryGroupingStrategySinglePR,
		Explanation: "Combined single PR before policy revocation",
	}); err != nil {
		t.Fatal(err)
	}
	decided, err := env.store.DeliveryGroupDetail(t.Context(), g.Group.ID)
	if err != nil {
		t.Fatal(err)
	}
	u := decided.Units[0]
	branch := "artel/delivery/" + g.Group.ID + "/" + u.Unit.UnitKey

	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	revokedInHook := false
	svc.SetPrepareHooksForTest(nil, func(string) {
		// Confirm the new delivery branch was already published before revocation.
		_ = runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+branch)
		if _, polErr := env.store.SetProjectDeliveryGroupingPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryGroupingPolicyInput{
			Actor:           domain.RequestOwner,
			ExpectedVersion: 0,
			DefaultMode:     domain.DeliveryGroupingModeSeparatePRs,
			AllowedModes:    []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeSeparatePRs, domain.DeliveryGroupingModeAuto},
		}); polErr != nil {
			t.Errorf("revoke single_pr policy in hook: %v", polErr)
			return
		}
		revokedInHook = true
	})

	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	if !revokedInHook {
		t.Fatal("expected policy revocation hook to execute after ref publish")
	}

	// New branch must be rolled back (deleted) and DB/ref intent must stay cleanly pending.
	assertBranchDeleted(t, env.repoDir, branch, "newly-published")
	src, err := env.store.DeliveryUnitSources(t.Context(), g.Group.ID, u.Unit.ID)
	if err != nil || src.RefIntent != nil || src.UnitDetail.Unit.AssemblyState != domain.DeliveryUnitAssemblyPending ||
		src.UnitDetail.Unit.Version != u.Unit.Version || src.UnitDetail.Unit.DeliveryBranch != "" {
		t.Fatalf("expected clean pending DB state and cleared intent after rollback, got unit=%+v intent=%+v err=%v", src.UnitDetail.Unit, src.RefIntent, err)
	}

	// Replacing the auto decision to the still-permitted separate_prs shape must succeed and prepare cleanly.
	svc.SetPrepareHooksForTest(nil, nil)
	if _, err := env.store.RecordDeliveryGroupDecision(t.Context(), g.Group.ID, uuid.NewV4().String(), store.RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: decided.Group.Version,
		DecidedBy: domain.DeliveryDecisionSourceOwner, Strategy: domain.DeliveryGroupingStrategySeparatePRs,
		Explanation: "Switch to allowed separate PRs after single_pr was revoked",
	}); err != nil {
		t.Fatalf("expected valid auto decision replacement after rollback, got %v", err)
	}
	rep := mustPrepareGroup(t, svc, g.Group.ID)
	if len(rep.Units) != 2 || rep.Units[0].Outcome != "assembled" || rep.Units[1].Outcome != "assembled" {
		t.Fatalf("expected replacement separate PR units to assemble cleanly, got %+v", rep.Units)
	}
}

func verifyModeRevokedRollsBackReplacedBranch(t *testing.T) {
	t.Helper()
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, map[string]string{"shared.txt": "base\n"})
	reqA := env.createAndCloseRequest("Revoke Replace A", "a.txt", "A\n")
	svc := app.NewDeliveryGroupService(env.store, env.workspaces)
	g := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{{RequestID: reqA.requestID}})
	u := mustPrepareGroup(t, svc, g.Group.ID).Group.Units[0]
	oldHead := u.Unit.AssembledRevision
	oldBase := u.Unit.BaseRevision
	branch := u.Unit.DeliveryBranch

	env.commitOnMain("unrelated.txt", "main moved\n", "advance main")
	revokedInHook := false
	svc.SetPrepareHooksForTest(nil, func(string) {
		curTip := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+branch)
		if curTip == oldHead {
			t.Errorf("expected branch %s to have been replaced before RecordDeliveryUnitAssembly", branch)
		}
		if _, polErr := env.store.SetProjectDeliveryGroupingPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryGroupingPolicyInput{
			Actor:           domain.RequestOwner,
			ExpectedVersion: 0,
			DefaultMode:     domain.DeliveryGroupingModeSeparatePRs,
			AllowedModes:    []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeSeparatePRs, domain.DeliveryGroupingModeAuto},
		}); polErr != nil {
			t.Errorf("revoke single_pr policy in hook: %v", polErr)
			return
		}
		revokedInHook = true
	})

	_, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: g.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	if !revokedInHook {
		t.Fatal("expected policy revocation hook to execute after replaced ref publish")
	}

	// Replaced branch must be restored to oldHead and DB state/intent must stay intact at oldBase/oldHead.
	if got := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+branch); got != oldHead {
		t.Fatalf("replaced branch must roll back to oldHead=%s, got %s", oldHead, got)
	}
	src, err := env.store.DeliveryUnitSources(t.Context(), g.Group.ID, u.Unit.ID)
	if err != nil || src.RefIntent != nil || src.UnitDetail.Unit.Version != u.Unit.Version ||
		src.UnitDetail.Unit.BaseRevision != oldBase || src.UnitDetail.Unit.AssembledRevision != oldHead {
		t.Fatalf("expected DB unit restored intact at v=%d base=%s head=%s with nil intent, got unit=%+v intent=%+v err=%v",
			u.Unit.Version, oldBase, oldHead, src.UnitDetail.Unit, src.RefIntent, err)
	}
}

// Observable failure & coverage gap (revmux 02 adversarial-3):
// Previously enrichGroupWithLiveGit called InspectGroupGit, which reloaded a
// newer SQLite snapshot after a concurrent re-assembly onto base2/rev2 and
// attached base_drifted=false/delivery_branch_matches=true by unit ID onto the
// older base1/rev1 snapshot, falsely showing verified/ready alongside different
// live SHAs. Existing drift tests only advanced main sequentially without a
// concurrent re-assembly interleaving between snapshot load and live Git check.
func TestDeliveryGroupLiveGitConcurrentReassemblyNeverMixesSnapshots(t *testing.T) {
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	reqA := env.createAndCloseRequest("Feature A", "a.txt", "alpha\n")
	reqB := env.createAndCloseRequest("Feature B", "b.txt", "beta\n")
	grp := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID, DependsOn: []string{reqA.requestID}},
	})
	verifier := funcCheckRunner{fn: func(_ context.Context, _ app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
		return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "unit checks passed"}, nil
	}}
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitCheckRunner(verifier))
	helperSvc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitCheckRunner(verifier))

	prep0, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: grp.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	})
	if err != nil || prep0.Group.Status != domain.DeliveryGroupStatusReady {
		t.Fatalf("initial prepare failed: %+v %v", prep0.Group.Status, err)
	}
	unitAID := prep0.Group.Units[0].Unit.ID

	reassembleAOnNewMain := func(tag string) (newBase, newHead string) {
		t.Helper()
		newBase = env.commitOnMain("main-"+tag+".txt", "advance "+tag+"\n", "advance "+tag)
		curA, err := env.store.DeliveryUnitDetail(t.Context(), grp.Group.ID, unitAID)
		if err != nil {
			t.Fatalf("load unit A before reassembly %s: %v", tag, err)
		}
		updatedA, err := helperSvc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
			Actor: domain.RequestOwner, GroupID: grp.Group.ID, UnitID: unitAID,
			IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: curA.Unit.Version,
		})
		if err != nil {
			t.Fatalf("concurrent PrepareUnit(%s) failed: %v", tag, err)
		}
		return newBase, updatedA.Unit.AssembledRevision
	}

	verifyShowGroupConcurrentReassembly(t, svc, grp.Group.ID, reassembleAOnNewMain)
	verifyShowUnitDoubleConcurrentReassembly(t, env, svc, helperSvc, grp.Group.ID, unitAID, reassembleAOnNewMain)
	verifyReportPathConcurrentReassembly(t, env, svc, helperSvc, grp.Group.ID, unitAID, reassembleAOnNewMain)
}

func verifyShowGroupConcurrentReassembly(
	t *testing.T,
	svc *app.DeliveryGroupService,
	groupID string,
	reassembleA func(tag string) (string, string),
) {
	t.Helper()
	var triggered bool
	var base2, head2 string
	svc.SetBeforeLiveGitEnrichHookForTest(func(detail domain.DeliveryGroupDetail) {
		if triggered {
			return
		}
		triggered = true
		base2, head2 = reassembleA("show-group")
	})
	defer svc.SetBeforeLiveGitEnrichHookForTest(nil)

	shown, err := svc.ShowGroup(t.Context(), domain.RequestOwner, groupID)
	if err != nil {
		t.Fatalf("ShowGroup failed: %v", err)
	}
	u0 := shown.Units[0]
	if shown.Status == domain.DeliveryGroupStatusReady || u0.ReadinessState == domain.DeliveryUnitReadinessReady || u0.Verification.Satisfied {
		t.Fatalf("ShowGroup must never report ready/verified after concurrent re-assembly: status=%s unit0=%+v", shown.Status, u0)
	}
	if u0.Unit.BaseRevision != base2 || u0.Unit.AssembledRevision != head2 ||
		u0.Git == nil || u0.Git.LiveTargetHead != base2 || u0.Git.LiveDeliveryHead != head2 ||
		u0.Git.BaseDrifted || !u0.Git.DeliveryBranchMatches ||
		u0.Verification.State != domain.DeliveryUnitVerificationAwaiting {
		t.Fatalf("ShowGroup should reload coherent reassembled snapshot (base2=%s head2=%s), got unit=%+v git=%+v ver=%+v",
			base2, head2, u0.Unit, u0.Git, u0.Verification)
	}
	if shown.Units[1].ReadinessState != domain.DeliveryUnitReadinessWaitingDependency {
		t.Fatalf("dependent unit B should wait on reassembled unverified A, got %s", shown.Units[1].ReadinessState)
	}
}

func verifyShowUnitDoubleConcurrentReassembly(
	t *testing.T,
	env *groupTestEnv,
	svc, helperSvc *app.DeliveryGroupService,
	groupID, unitAID string,
	reassembleA func(tag string) (string, string),
) {
	t.Helper()
	// Verify current unit A so it starts verified/ready before the double-interleave test.
	curA, err := env.store.DeliveryUnitDetail(t.Context(), groupID, unitAID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := helperSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitAID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: curA.Unit.Version,
	}); err != nil {
		t.Fatalf("verify unit A before ShowUnit test: %v", err)
	}

	calls := 0
	var lastBase, lastHead string
	svc.SetBeforeLiveGitEnrichHookForTest(func(detail domain.DeliveryGroupDetail) {
		calls++
		lastBase, lastHead = reassembleA("show-unit-" + strconv.Itoa(calls))
	})
	defer svc.SetBeforeLiveGitEnrichHookForTest(nil)

	u, err := svc.ShowUnit(t.Context(), domain.RequestOwner, groupID, unitAID)
	if err != nil {
		t.Fatalf("ShowUnit failed: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 ShowGroup attempts before safe downgrade fallback, got %d", calls)
	}
	if u.ReadinessState == domain.DeliveryUnitReadinessReady || u.Verification.Satisfied || u.Verification.State != domain.DeliveryUnitVerificationStale {
		t.Fatalf("ShowUnit must safely downgrade mismatched snapshot on continuous re-assembly: %+v", u)
	}
	if u.Git == nil || u.Git.LiveTargetHead != lastBase || u.Git.LiveDeliveryHead != lastHead ||
		!u.Git.BaseDrifted || u.Git.DeliveryBranchMatches {
		t.Fatalf("ShowUnit live Git flags must reflect mismatch against rendered unit SHAs: unit=%+v git=%+v", u.Unit, u.Git)
	}
}

func verifyReportPathConcurrentReassembly(
	t *testing.T,
	env *groupTestEnv,
	svc, helperSvc *app.DeliveryGroupService,
	groupID, unitAID string,
	reassembleA func(tag string) (string, string),
) {
	t.Helper()
	// Bring both units to verified/ready on current main (verify A first, then prepare+verify dependent B),
	// then interleave concurrent re-assembly right before enrichGroupWithLiveGit runs on the report.
	curA, err := env.store.DeliveryUnitDetail(t.Context(), groupID, unitAID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := helperSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unitAID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: curA.Unit.Version,
	}); err != nil {
		t.Fatalf("verify pr-1: %v", err)
	}
	prepClean, err := helperSvc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID, IdempotencyKey: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	uB := prepClean.Group.Units[1]
	if !uB.Verification.Satisfied {
		if _, err := helperSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
			Actor: domain.RequestOwner, GroupID: groupID, UnitID: uB.Unit.ID,
			IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uB.Unit.Version,
		}); err != nil {
			t.Fatalf("verify pr-2: %v", err)
		}
	}

	var triggered bool
	var baseNext, headNext string
	svc.SetBeforeLiveGitEnrichHookForTest(func(detail domain.DeliveryGroupDetail) {
		if triggered {
			return
		}
		triggered = true
		baseNext, headNext = reassembleA("report-path")
	})
	defer svc.SetBeforeLiveGitEnrichHookForTest(nil)

	rep, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID, IdempotencyKey: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatalf("PrepareGroup failed: %v", err)
	}
	if !triggered {
		t.Fatal("expected enrichGroupWithLiveGit hook to trigger on PrepareGroup report")
	}
	u0 := rep.Group.Units[0]
	if rep.Group.Status == domain.DeliveryGroupStatusReady || u0.ReadinessState != domain.DeliveryUnitReadinessGitDrift ||
		u0.Verification.Satisfied || u0.Verification.State != domain.DeliveryUnitVerificationStale {
		t.Fatalf("report path must safely downgrade stale snapshot on concurrent re-assembly: status=%s unit0=%+v", rep.Group.Status, u0)
	}
	if u0.Git == nil || u0.Git.LiveTargetHead != baseNext || u0.Git.LiveDeliveryHead != headNext ||
		!u0.Git.BaseDrifted || u0.Git.DeliveryBranchMatches {
		t.Fatalf("report path Git flags must match rendered snapshot vs live heads: unit=%+v git=%+v", u0.Unit, u0.Git)
	}
	if rep.Group.Units[1].ReadinessState != domain.DeliveryUnitReadinessBlockedDependency {
		t.Fatalf("dependent unit B in report must propagate blocked_dependency, got %s", rep.Group.Units[1].ReadinessState)
	}
}
