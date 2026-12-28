package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mustTickN(t *testing.T, svc *app.MergeTrainService, n int) {
	t.Helper()
	for range n {
		if err := svc.TickAll(t.Context()); err != nil {
			t.Fatalf("TickAll: %v", err)
		}
	}
}

func mustShowItem(t *testing.T, svc *app.MergeTrainService, itemID string) domain.MergeTrainItemDetail {
	t.Helper()
	d, err := svc.ShowItem(t.Context(), domain.RequestOwner, itemID)
	if err != nil {
		t.Fatalf("ShowItem %s: %v", itemID, err)
	}
	return d
}

// Pilot scenario 1: A and C are independent, B depends on A.
// A fails check -> C overtakes A and merges into main, B stays waiting.
// Fixed A is re-assembled on main containing C and merges -> B starts after A
// merges and gets its own accepted MR in main.
func TestMergeTrainPilot1DependencyOrderAndIndependentBypass(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	reqA := env.createClosedReq(env.projectID, "Task A", "a.txt", "broken-a\n")
	reqB := env.createPendingReq(env.projectID, "Task B depends on A")
	reqC := env.createClosedReq(env.projectID, "Task C independent", "c.txt", "good-c\n")

	itA := env.enqueueItem(env.projectID, reqA)
	itB := env.enqueueItem(env.projectID, reqB, itA.ID)
	itC := env.enqueueItem(env.projectID, reqC)

	env.checks.defaultFn = func(req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
		// #nosec G304 -- Isolated test workdir inside t.TempDir().
		data, err := os.ReadFile(filepath.Join(req.Workdir, "a.txt"))
		if err == nil && strings.Contains(string(data), "broken-a") {
			return app.DeliveryUnitCheckOutcome{Passed: false, Summary: "a.txt broken"}, nil
		}
		return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "ok"}, nil
	}

	mustTickN(t, env.svc, 1)
	detA := mustShowItem(t, env.svc, itA.ID)
	if detA.Item.State != domain.MergeTrainStateNeedsRework || detA.Item.BlockReason != domain.MergeTrainReasonCheckFailed {
		t.Fatalf("expected A needs_rework/check_failed, got %s/%s", detA.Item.State, detA.Item.BlockReason)
	}
	if _, err := env.workspaces.MutateRequest(t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqB}, uuid.NewV4().String(), store.RequestInput{}); err == nil {
		t.Fatal("B must not start while A is unmerged")
	}

	mustTickN(t, env.svc, 2)
	detC := mustShowItem(t, env.svc, itC.ID)
	if detC.Item.State != domain.MergeTrainStateMerged || detC.Item.MergedRevision == "" {
		t.Fatalf("expected C merged, got %+v", detC.Item)
	}

	reqAFix := env.createClosedReq(env.projectID, "Task A fix", "a.txt", "fixed-a\n")
	if _, err := env.svc.AttachFix(t.Context(), itA.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: detA.Item.Version, RequestID: reqAFix,
	}); err != nil {
		t.Fatalf("attach fix A: %v", err)
	}
	mustTickN(t, env.svc, 2)
	detAMerged := mustShowItem(t, env.svc, itA.ID)
	if detAMerged.Item.State != domain.MergeTrainStateMerged || detAMerged.Item.BaseRevision != detC.Item.MergedRevision {
		t.Fatalf("expected A merged on top of C (%s), got state=%s base=%s", detC.Item.MergedRevision, detAMerged.Item.State, detAMerged.Item.BaseRevision)
	}

	env.finishReq(reqB, "b.txt", "good-b\n")
	mustTickN(t, env.svc, 2)
	detBMerged := mustShowItem(t, env.svc, itB.ID)
	if detBMerged.Item.State != domain.MergeTrainStateMerged || detBMerged.Item.BaseRevision != detAMerged.Item.MergedRevision {
		t.Fatalf("expected B merged on top of A (%s), got state=%s base=%s", detAMerged.Item.MergedRevision, detBMerged.Item.State, detBMerged.Item.BaseRevision)
	}
	if env.recipient.successfulMerges != 3 || env.recipient.nextMRNum != 3 {
		t.Fatalf("want 3 MRs and 3 merges, got MRs=%d merges=%d", env.recipient.nextMRNum, env.recipient.successfulMerges)
	}
}

func assertMTItemState(t *testing.T, svc *app.MergeTrainService, itemID string, wantState domain.MergeTrainItemState, wantBase, wantMRIID string) domain.MergeTrainItemDetail {
	t.Helper()
	det := mustShowItem(t, svc, itemID)
	if det.Item.State != wantState || (wantBase != "" && det.Item.BaseRevision != wantBase) || (wantMRIID != "" && det.Item.MRIID != wantMRIID) {
		t.Fatalf("item %s got state=%s base=%s mr=%s; want state=%s base=%s mr=%s",
			itemID, det.Item.State, det.Item.BaseRevision, det.Item.MRIID, wantState, wantBase, wantMRIID)
	}
	return det
}

// Pilot scenario 2 + navigator #6 RISK:
//  1. Another author updates main while A is being verified -> old result invalidated, re-assembled on new main.
//  2. Inside MergeMR right before apply, main shifts A->B while MR head is unchanged ->
//     atomic CAS rejects merge without mutating main, re-assembles & re-checks on B in the SAME MR (even with identical patch-id!).
func TestMergeTrainPilot2BaseDriftDuringCheckAndInsideAtomicCASMerge(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	reqA := env.createClosedReq(env.projectID, "Task A", "a.txt", "feature-a\n")
	itA := env.enqueueItem(env.projectID, reqA)

	var baseB1 string
	pushedDuringCheck := false
	svcWithHook := app.NewMergeTrainService(env.store, env.workspaces,
		app.WithMergeTrainTarget(env.recipient),
		app.WithMergeTrainCheckRunner(env.checks),
		app.WithMergeTrainReviewRunner(env.reviews),
	)
	svcWithHook.SetAfterChecksHookForTest(func(_ string, gen int64) {
		if gen == 1 && !pushedDuringCheck {
			pushedDuringCheck = true
			baseB1 = env.pushExternalMainCommit("other1.txt", "external 1\n")
		}
	})

	mustTickN(t, svcWithHook, 1)
	detAfterDrift := assertMTItemState(t, svcWithHook, itA.ID, domain.MergeTrainStateQueued, "", "")
	if detAfterDrift.Item.StaleReason != domain.MergeTrainReasonBaseDrifted || env.recipient.upsertMRCount != 0 {
		t.Fatalf("expected base_drifted with 0 MRs, got stale=%s mrs=%d", detAfterDrift.Item.StaleReason, env.recipient.upsertMRCount)
	}

	mustTickN(t, svcWithHook, 1)
	assertMTItemState(t, svcWithHook, itA.ID, domain.MergeTrainStateMROpenCIPending, baseB1, "!1")

	var baseB2 string
	env.recipient.onBeforeMergeCAS = func(_ string, _ app.MergeTrainMergeMRRequest) {
		baseB2 = env.pushExternalMainCommit("other2.txt", "external 2 inside merge\n")
	}
	mustTickN(t, svcWithHook, 1)
	if env.recipient.successfulMerges != 0 || mustMTGit(t, env.bareRepo, "rev-parse", "refs/heads/main") != baseB2 {
		t.Fatalf("expected 0 merges and untouched B2 after CAS mismatch")
	}
	detCASRej := assertMTItemState(t, svcWithHook, itA.ID, domain.MergeTrainStateMROpenCIPending, baseB2, "!1")
	if detCASRej.Item.CandidateGen != 3 {
		t.Fatalf("expected gen 3, got %d", detCASRej.Item.CandidateGen)
	}
	mustTickN(t, svcWithHook, 1)
	assertMTItemState(t, svcWithHook, itA.ID, domain.MergeTrainStateMerged, baseB2, "!1")
	if env.checks.defaultCalls != 3 || env.recipient.nextMRNum != 1 || env.recipient.successfulMerges != 1 {
		t.Fatalf("expected 3 full check runs, 1 MR total, 1 merge; got checks=%d MRs=%d merges=%d",
			env.checks.defaultCalls, env.recipient.nextMRNum, env.recipient.successfulMerges)
	}
}

// Pilot scenario 3: Process drops response after MR creation and after merge
// before saving outcome -> reconcile recovers with exactly 1 MR and 1 merge,
// and performs ZERO retries while recipient is unavailable.
func TestMergeTrainPilot3CrashAfterMRAndMergeReconcilesWithoutDuplicates(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	reqA := env.createClosedReq(env.projectID, "Task A", "a.txt", "hello\n")
	itA := env.enqueueItem(env.projectID, reqA)

	// Drop response right after UpsertMR creates !1.
	env.recipient.dropAfterUpsertMR = true
	if err := env.svc.TickAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	detUnkMR, _ := env.svc.ShowItem(t.Context(), domain.RequestOwner, itA.ID)
	if detUnkMR.Item.State != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected reconcile_required after dropped MR response, got %s", detUnkMR.Item.State)
	}

	// While recipient is unavailable: reconcile fails and does NOT retry UpsertMR.
	env.recipient.unavailable = true
	if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, itA.ID, uuid.NewV4().String()); err == nil {
		t.Fatal("expected reconcile error while recipient unavailable")
	}
	if env.recipient.upsertMRCount != 1 {
		t.Fatalf("expected 1 upsert call (no blind retry), got %d", env.recipient.upsertMRCount)
	}

	// Recipient back online -> read-only reconcile confirms existing MR !1 without creating MR #2.
	env.recipient.unavailable = false
	recMR, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, itA.ID, uuid.NewV4().String())
	if err != nil || recMR.Item.State != domain.MergeTrainStateMROpenCIPending || recMR.Item.MRIID != "!1" {
		t.Fatalf("expected reconciled open MR !1, got %+v err=%v", recMR.Item, err)
	}

	// Now drop response right after MergeMR applies merge!
	env.recipient.dropAfterMergeMR = true
	if err := env.svc.TickAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	detUnkMerge, _ := env.svc.ShowItem(t.Context(), domain.RequestOwner, itA.ID)
	if detUnkMerge.Item.State != domain.MergeTrainStateReconcileRequired || detUnkMerge.Recovery == nil || !detUnkMerge.Recovery.FreezesQueue {
		t.Fatalf("expected reconcile_required freezing queue after dropped merge, got %+v", detUnkMerge)
	}
	// Reconcile confirms the merge succeeded -> 1 MR and 1 merge total!
	recMerge, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, itA.ID, uuid.NewV4().String())
	if err != nil || recMerge.Item.State != domain.MergeTrainStateMerged || recMerge.Item.MergedRevision == "" {
		t.Fatalf("expected reconciled merged state, got %+v err=%v", recMerge.Item, err)
	}
	if env.recipient.nextMRNum != 1 || env.recipient.mergeCalls != 1 || env.recipient.successfulMerges != 1 {
		t.Fatalf("expected 1 MR and 1 merge total, got MRs=%d mergeCalls=%d merges=%d",
			env.recipient.nextMRNum, env.recipient.mergeCalls, env.recipient.successfulMerges)
	}
}

// Pilot scenario 4:
// - Merge permission revoked after green CI -> MR stays open in awaiting_manual_merge, another branch continues.
// - AtomicMergeCAS=false disables automatic merge fail-closed even when merge_target_branch=true.
// - Local-only mode (target=nil) verifies locally with 0 external calls.
func TestMergeTrainPilot4PermissionRevocationNoCASAndLocalBoundary(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	reqA := env.createClosedReq(env.projectID, "Task A", "a.txt", "a\n")
	itA := env.enqueueItem(env.projectID, reqA)

	// Tick 1: opens MR !1 with CI pending.
	if err := env.svc.TickAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	// CI turns green, then owner revokes merge_target_branch!
	env.recipient.mu.Lock()
	env.recipient.mrsByID["mr-1"].ciStatus = domain.MergeTrainCIPassed
	env.recipient.mu.Unlock()
	env.setPermissions(env.projectID, 1, true, true, false)

	if err := env.svc.TickAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	detA, _ := env.svc.ShowItem(t.Context(), domain.RequestOwner, itA.ID)
	if detA.Item.State != domain.MergeTrainStateAwaitingManualMerge || detA.Item.WaitReason != domain.MergeTrainReasonMergePermissionMissing || detA.Item.MRState != domain.MergeTrainMRStateOpen {
		t.Fatalf("expected open MR awaiting manual merge after permission revoke, got %+v", detA.Item)
	}
	if env.recipient.mergeCalls != 0 {
		t.Fatalf("expected 0 merge calls when merge permission revoked, got %d", env.recipient.mergeCalls)
	}

	// Test AtomicMergeCAS=false fail-closed even with merge_target_branch=true!
	env.setPermissions(env.projectID, 2, true, true, true)
	env.recipient.mu.Lock()
	env.recipient.atomicMergeCAS = false
	env.recipient.mu.Unlock()
	if err := env.svc.TickAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	detNoCAS, _ := env.svc.ShowItem(t.Context(), domain.RequestOwner, itA.ID)
	if detNoCAS.Item.State != domain.MergeTrainStateAwaitingManualMerge || detNoCAS.Item.WaitReason != domain.MergeTrainReasonAtomicMergeUnsupported || env.recipient.mergeCalls != 0 {
		t.Fatalf("expected atomic_merge_unsupported with 0 merge calls, got state=%s wait=%s merges=%d",
			detNoCAS.Item.State, detNoCAS.Item.WaitReason, env.recipient.mergeCalls)
	}

	// Local-only mode (target==nil) verifies locally without external delivery.
	localEnv := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, false)
	reqL := localEnv.createClosedReq(localEnv.projectID, "Local task", "l.txt", "local\n")
	itL := localEnv.enqueueItem(localEnv.projectID, reqL)
	if err := localEnv.svc.TickAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	detL, _ := localEnv.svc.ShowItem(t.Context(), domain.RequestOwner, itL.ID)
	if detL.Item.State != domain.MergeTrainStateAwaitingManualMerge || detL.Item.WaitReason != domain.MergeTrainReasonExternalDeliveryDisabled || !detL.Item.ChecksPassed {
		t.Fatalf("expected local verified awaiting_manual_merge, got %+v", detL.Item)
	}
}

func enqueueThreeTaskPlanGroup(t *testing.T, env *mtAppEnv, r1, r2, r3 string) []domain.MergeTrainItem {
	t.Helper()
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main", Goal: "3-task plan",
		Members: []domain.DeliveryGroupMemberSpec{{RequestID: r1}, {RequestID: r2}, {RequestID: r3}},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
		PlanFinalCheckProfile: "epic-e2e",
	})
	if err != nil {
		t.Fatalf("enqueue group: %v", err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil {
		t.Fatal(err)
	}
	if len(enqPayload.Items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(enqPayload.Items))
	}
	return enqPayload.Items
}

func epicE2ECheckFn(req app.DeliveryUnitVerifyRequest, name string) (app.DeliveryUnitCheckOutcome, error) {
	if name != "epic-e2e" {
		return app.DeliveryUnitCheckOutcome{Passed: false, Summary: "unexpected profile"}, nil
	}
	for _, f := range []string{"t1.txt", "t2.txt"} {
		if _, err := os.Stat(filepath.Join(req.Workdir, f)); err != nil {
			return app.DeliveryUnitCheckOutcome{Passed: false, Summary: "missing " + f}, nil
		}
	}
	// #nosec G304 -- Isolated test workdir inside t.TempDir().
	data, _ := os.ReadFile(filepath.Join(req.Workdir, "t3.txt"))
	if strings.Contains(string(data), "bad-combo") {
		return app.DeliveryUnitCheckOutcome{Passed: false, Summary: "epic interaction failed"}, nil
	}
	return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "epic interaction passed"}, nil
}

// Pilot scenario 5: 3-task separate_prs DeliveryGroup plan.
// Tasks 1 & 2 merge ("2 of 3 in main" != plan_accepted).
// Task 3 passes its own check but fails cross-task epic check -> merge blocked.
// After fix attached to task 3, it passes epic check + interaction revmux and merges ->
// exactly 3 accepted MRs (no 4th MR) and plan_accepted=true!
func TestMergeTrainPilot5FinalPlanCrossTaskCheckBlocksThirdMergeUntilFixed(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	r1 := env.createClosedReq(env.projectID, "Plan Task 1", "t1.txt", "one\n")
	r2 := env.createClosedReq(env.projectID, "Plan Task 2", "t2.txt", "two\n")
	r3 := env.createClosedReq(env.projectID, "Plan Task 3", "t3.txt", "bad-combo\n")
	items := enqueueThreeTaskPlanGroup(t, env, r1, r2, r3)
	env.checks.namedFn = epicE2ECheckFn

	mustTickN(t, env.svc, 4)
	viewMid, err := env.svc.ListQueue(t.Context(), domain.RequestOwner, store.MergeTrainQueueQuery{ProjectID: env.projectID})
	if err != nil || len(viewMid.Plans) != 1 || viewMid.Plans[0].MergedTasks != 2 || viewMid.Plans[0].PlanAccepted {
		t.Fatalf("expected 2/3 merged and plan_accepted=false, got %+v err=%v", viewMid.Plans, err)
	}

	mustTickN(t, env.svc, 1)
	det3 := mustShowItem(t, env.svc, items[2].ID)
	if det3.Item.State != domain.MergeTrainStateNeedsRework || det3.Item.BlockReason != domain.MergeTrainReasonEpicCheckFailed {
		t.Fatalf("expected task 3 needs_rework/epic_check_failed, got %s/%s", det3.Item.State, det3.Item.BlockReason)
	}

	r3Fix := env.createClosedReq(env.projectID, "Plan Task 3 fix", "t3.txt", "good-combo\n")
	if _, err := env.svc.AttachFix(t.Context(), det3.Item.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: det3.Item.Version, RequestID: r3Fix,
	}); err != nil {
		t.Fatalf("attach fix task 3: %v", err)
	}
	mustTickN(t, env.svc, 2)
	viewDone, _ := env.svc.ListQueue(t.Context(), domain.RequestOwner, store.MergeTrainQueueQuery{ProjectID: env.projectID})
	if len(viewDone.Plans) != 1 || viewDone.Plans[0].MergedTasks != 3 || !viewDone.Plans[0].PlanAccepted {
		t.Fatalf("expected 3/3 merged and plan_accepted=true, got %+v", viewDone.Plans)
	}
	if env.recipient.nextMRNum != 3 || env.recipient.successfulMerges != 3 || env.reviews.interactionCalls == 0 {
		t.Fatalf("expected 3 MRs (no 4th MR), 3 merges, and interaction revmux; got MRs=%d merges=%d interaction=%d",
			env.recipient.nextMRNum, env.recipient.successfulMerges, env.reviews.interactionCalls)
	}
}

// Two clones of one repository share one queue; closed-unmerged MR requires owner decision.
func TestMergeTrainTwoClonesSharedQueueAndClosedUnmergedDecision(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.setPermissions(env.project2ID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req1 := env.createClosedReq(env.projectID, "Clone1 task", "c1.txt", "from clone1\n")
	req2 := env.createClosedReq(env.project2ID, "Clone2 task", "c2.txt", "from clone2\n")
	it1 := env.enqueueItem(env.projectID, req1)
	it2 := env.enqueueItem(env.project2ID, req2)
	if it1.RepoQueueKey != it2.RepoQueueKey {
		t.Fatalf("expected two clones to share RepoQueueKey, got %s vs %s", it1.RepoQueueKey, it2.RepoQueueKey)
	}

	// Open MR !1 for clone1 task, then externally close MR !1 without merging.
	if err := env.svc.TickAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	env.recipient.closeMRWithoutMerge("mr-1")
	if err := env.svc.TickAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	det1, _ := env.svc.ShowItem(t.Context(), domain.RequestOwner, it1.ID)
	if det1.Item.State != domain.MergeTrainStateNeedsDecision || det1.Item.BlockReason != domain.MergeTrainReasonMRClosedUnmerged {
		t.Fatalf("expected needs_decision/mr_closed_unmerged, got %s/%s", det1.Item.State, det1.Item.BlockReason)
	}
	// While MR is closed without owner decision, attach-fix and approval bump must be rejected.
	reqFix := env.createClosedReq(env.projectID, "Clone1 premature fix", "c1-fix.txt", "fix\n")
	if _, err := env.svc.AttachFix(t.Context(), it1.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: det1.Item.Version, RequestID: reqFix,
	}); err == nil {
		t.Fatal("expected attach-fix on closed MR before reopen_mr decision to fail")
	}
	if _, err := env.svc.BumpApproval(t.Context(), it1.ID, uuid.NewV4().String(), store.BumpMergeTrainApprovalInput{
		Actor: domain.RequestOwner, ExpectedVersion: det1.Item.Version, ApprovalVersion: det1.Item.ApprovalVersion + 1,
	}); err == nil {
		t.Fatal("expected approval bump on closed MR before reopen_mr decision to fail")
	}

	// Owner explicitly decides reopen_mr -> clears old MR, marks mr_reopened, and re-queues cleanly.
	if _, err := env.svc.DecideItem(t.Context(), it1.ID, uuid.NewV4().String(), store.DecideMergeTrainItemInput{
		Actor: domain.RequestOwner, ExpectedVersion: det1.Item.Version,
		Action: domain.MergeTrainDecisionReopenMR, Reason: "reopen after accidental close",
	}); err != nil {
		t.Fatalf("decide reopen_mr: %v", err)
	}
	detReopened, _ := env.svc.ShowItem(t.Context(), domain.RequestOwner, it1.ID)
	if detReopened.Item.State != domain.MergeTrainStateQueued || detReopened.Item.MRID != det1.Item.MRID || detReopened.Item.StaleReason != domain.MergeTrainReasonMRReopened {
		t.Fatalf("expected queued with preserved MR %q and stale_reason=mr_reopened, got %+v", det1.Item.MRID, detReopened.Item)
	}

	// Let clone2's MR pass CI and merge, then verify reopened MR !1 reopens as open and merges cleanly.
	env.recipient.mu.Lock()
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
	if mr2 := env.recipient.mrsByID["mr-2"]; mr2 != nil {
		mr2.ciStatus = domain.MergeTrainCIPassed
	}
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 3)
	detMerged := mustShowItem(t, env.svc, it1.ID)
	if detMerged.Item.State != domain.MergeTrainStateMerged || detMerged.Item.MRState != domain.MergeTrainMRStateMerged {
		t.Fatalf("expected reopened MR to reopen and merge cleanly, got state=%s mr_state=%s", detMerged.Item.State, detMerged.Item.MRState)
	}
}

// Observable failure (#12 navigator finding): if an unverified head H2 != AssembledRevision
// is pushed into the same MR and merged manually (or observed during crash reconciliation),
// the queue must never mark H1 as merged or unblock dependent tasks/frozen queues.
func TestMergeTrainRejectsUnverifiedHeadManualMergeAndReconcileMismatch(t *testing.T) {
	t.Run("manual_merge_with_unverified_head_h2", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, false)

		req1 := env.createClosedReq(env.projectID, "Task 1", "t1.txt", "v1\n")
		req2 := env.createClosedReq(env.projectID, "Task 2", "t2.txt", "v2\n")
		it1 := env.enqueueItem(env.projectID, req1)
		it2 := env.enqueueItem(env.projectID, req2, it1.ID)

		mustTickN(t, env.svc, 2)
		det1 := mustShowItem(t, env.svc, it1.ID)
		if det1.Item.State != domain.MergeTrainStateAwaitingManualMerge {
			t.Fatalf("expected awaiting_manual_merge, got %+v", det1.Item)
		}

		// Tamper MR head to unverified H2 and mark manually merged on recipient.
		env.recipient.mu.Lock()
		mr := env.recipient.mrsByID[det1.Item.MRID]
		mr.headRev = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		mr.mergedRev = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		mr.state = domain.MergeTrainMRStateMerged
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 1)
		det1 = mustShowItem(t, env.svc, it1.ID)
		if det1.Item.State != domain.MergeTrainStateNeedsDecision || det1.Item.BlockReason != domain.MergeTrainReasonMRHeadMismatch {
			t.Fatalf("expected needs_decision/mr_head_mismatch, got %s/%s", det1.Item.State, det1.Item.BlockReason)
		}
		det2 := mustShowItem(t, env.svc, it2.ID)
		if det2.Item.State != domain.MergeTrainStateWaitingDependency {
			t.Fatalf("dependent task must stay waiting_dependency, got %s", det2.Item.State)
		}
	})

	t.Run("reconcile_rejects_mismatched_merged_head", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)

		req3 := env.createClosedReq(env.projectID, "Task 3", "t3.txt", "v3\n")
		it3 := env.enqueueItem(env.projectID, req3)
		env.recipient.mu.Lock()
		env.recipient.dropAfterMergeMR = true
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 2)
		det3 := mustShowItem(t, env.svc, it3.ID)
		if det3.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %+v", det3.Item)
		}

		env.recipient.mu.Lock()
		env.recipient.mrsByID[det3.Item.MRID].headRev = "cafebabecafebabecafebabecafebabecafebabe"
		env.recipient.mu.Unlock()

		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it3.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to reject merged MR with mismatched head revision")
		}
		det3After := mustShowItem(t, env.svc, it3.ID)
		if det3After.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected item to remain reconcile_required, got %s", det3After.Item.State)
		}
	})

	t.Run("incomplete_missing_base_rejected_in_observation_and_reconcile", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, false)

		req := env.createClosedReq(env.projectID, "Task Missing Base", "mb.txt", "v1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 2)
		det := mustShowItem(t, env.svc, it.ID)
		if det.Item.State != domain.MergeTrainStateAwaitingManualMerge {
			t.Fatalf("expected awaiting_manual_merge, got %s", det.Item.State)
		}

		env.recipient.mu.Lock()
		mr := env.recipient.mrsByID[det.Item.MRID]
		mr.baseRev = ""
		mr.mergedRev = det.Item.AssembledRevision
		mr.state = domain.MergeTrainMRStateMerged
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 1)
		det = mustShowItem(t, env.svc, it.ID)
		if det.Item.State != domain.MergeTrainStateNeedsDecision || det.Item.BlockReason != domain.MergeTrainReasonMRHeadMismatch {
			t.Fatalf("expected needs_decision/mr_head_mismatch on empty base, got %s/%s", det.Item.State, det.Item.BlockReason)
		}

		env2 := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env2.setPermissions(env2.projectID, 0, true, true, true)
		req2 := env2.createClosedReq(env2.projectID, "Task Reconcile Empty Base", "mb2.txt", "v1\n")
		it2 := env2.enqueueItem(env2.projectID, req2)
		env2.recipient.mu.Lock()
		env2.recipient.dropAfterMergeMR = true
		env2.recipient.mu.Unlock()

		mustTickN(t, env2.svc, 2)
		det2 := mustShowItem(t, env2.svc, it2.ID)
		env2.recipient.mu.Lock()
		env2.recipient.mrsByID[det2.Item.MRID].baseRev = ""
		env2.recipient.mu.Unlock()

		if _, err := env2.svc.ReconcileItem(t.Context(), domain.RequestOwner, it2.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to fail closed when recipient omits BaseRevision")
		}
		if mustShowItem(t, env2.svc, it2.ID).Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatal("expected item to stay reconcile_required when recipient omits BaseRevision")
		}
	})
}

// Observable failure: a slow verification in repo A must not block an independent
// repo B from progressing in MergeTrainService.Run, and local-only waiting items
// must detect local main drift on subsequent ticks.
func TestMergeTrainIndependentQueueNonBlockingAndLocalDrift(t *testing.T) {
	t.Run("slow_repo_a_does_not_block_repo_b", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		projB := env.addIndependentRepoProject("repo-b", domain.ReviewModeCoordinator)
		env.setPermissions(projB, 0, true, true, true)

		reqA := env.createClosedReq(env.projectID, "Slow A", "a.txt", "a\n")
		reqB := env.createClosedReq(projB, "Fast B", "b.txt", "b\n")

		startedA := make(chan struct{})
		releaseA := make(chan struct{})
		env.checks.defaultFn = func(req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
			if req.ProjectID == env.projectID {
				select {
				case <-startedA:
				default:
					close(startedA)
				}
				<-releaseA
			}
			return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "ok"}, nil
		}

		_ = env.enqueueItem(env.projectID, reqA)
		env.svc.SetPollIntervalForTest(25 * time.Millisecond)
		runCtx, cancel := context.WithCancel(t.Context())
		runDone := make(chan error, 1)
		go func() { runDone <- env.svc.Run(runCtx) }()

		select {
		case <-startedA:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("repo A check did not start")
		}

		itB := env.enqueueItem(projB, reqB)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if mustShowItem(t, env.svc, itB.ID).Item.State == domain.MergeTrainStateMerged {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if st := mustShowItem(t, env.svc, itB.ID).Item.State; st != domain.MergeTrainStateMerged {
			close(releaseA)
			cancel()
			runErr := <-runDone
			t.Fatalf("expected repo B to merge while repo A was blocked, got %s (runErr=%v)", st, runErr)
		}
		close(releaseA)
		cancel()
		if err := <-runDone; err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	})

	t.Run("local_only_redetects_main_drift", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, false, false)
		req := env.createClosedReq(env.projectID, "Local Task", "loc.txt", "v1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1)
		det1 := mustShowItem(t, env.svc, it.ID)
		if det1.Item.State != domain.MergeTrainStateAwaitingManualMerge || det1.Item.CandidateGen != 1 {
			t.Fatalf("expected local awaiting_manual_merge gen 1, got %+v", det1.Item)
		}

		if err := os.WriteFile(filepath.Join(env.clone1, "outside.txt"), []byte("new main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mustMTGit(t, env.clone1, "add", "outside.txt")
		mustMTGit(t, env.clone1, "commit", "-m", "advance local main")
		newMain := mustMTGit(t, env.clone1, "rev-parse", "refs/heads/main")

		mustTickN(t, env.svc, 1)
		det2 := mustShowItem(t, env.svc, it.ID)
		if det2.Item.State != domain.MergeTrainStateAwaitingManualMerge || det2.Item.CandidateGen != 2 || det2.Item.BaseRevision != newMain {
			t.Fatalf("expected local re-assembly on new main %s (gen 2), got state=%s gen=%d base=%s",
				newMain, det2.Item.State, det2.Item.CandidateGen, det2.Item.BaseRevision)
		}

		// Tamper with candidate delivery branch artel/mr/<id> directly -> next tick must
		// invalidate ChecksPassed and route to needs_decision/head_changed rather than
		// blindly overwriting an externally modified ref or advertising stale checks.
		mustMTGit(t, env.clone1, "update-ref", "refs/heads/"+det2.Item.DeliveryBranch, newMain)
		mustTickN(t, env.svc, 1)
		det3 := mustShowItem(t, env.svc, it.ID)
		if det3.Item.State != domain.MergeTrainStateNeedsDecision || det3.Item.BlockReason != domain.MergeTrainReasonHeadChanged || det3.Item.ChecksPassed {
			t.Fatalf("expected candidate branch tamper to clear checks and enter needs_decision/head_changed, got state=%s block=%s checks=%v",
				det3.Item.State, det3.Item.BlockReason, det3.Item.ChecksPassed)
		}
	})
}

func TestMergeTrainDeletedCloneStopsRequeueLoop(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.setPermissions(env.project2ID, 0, true, true, true)
	req1 := env.createClosedReq(env.projectID, "Clone1 broken later", "b1.txt", "v1\n")
	req2 := env.createClosedReq(env.project2ID, "Clone2 healthy", "b2.txt", "v2\n")
	it1 := env.enqueueItem(env.projectID, req1)
	it2 := env.enqueueItem(env.project2ID, req2)

	// Delete clone1 checkout after enqueue -> permanent ErrInvalidRepository must
	// transition item1 to needs_decision/preparation_failed and let clone2 merge.
	if err := os.RemoveAll(env.clone1); err != nil {
		t.Fatal(err)
	}
	_ = env.svc.TickAll(t.Context())
	det1 := mustShowItem(t, env.svc, it1.ID)
	if det1.Item.State != domain.MergeTrainStateNeedsDecision || det1.Item.BlockReason != domain.MergeTrainReasonPreparationFailed {
		t.Fatalf("expected deleted clone item in needs_decision/preparation_failed, got %s/%s", det1.Item.State, det1.Item.BlockReason)
	}
	mustTickN(t, env.svc, 3)
	if st2 := mustShowItem(t, env.svc, it2.ID).Item.State; st2 != domain.MergeTrainStateMerged {
		t.Fatalf("expected healthy clone2 item to merge without starvation, got %s", st2)
	}
}

func TestMergeTrainClosedMRBlocksReplacementPush(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIFailed
	req1 := env.createClosedReq(env.projectID, "Initial MR", "f1.txt", "v1\n")
	it := env.enqueueItem(env.projectID, req1)
	mustTickN(t, env.svc, 2)
	detRework := mustShowItem(t, env.svc, it.ID)
	if detRework.Item.State != domain.MergeTrainStateNeedsRework || detRework.Item.MRID == "" {
		t.Fatalf("expected needs_rework with open MR, got %s mr=%q", detRework.Item.State, detRework.Item.MRID)
	}
	pubBefore := env.recipient.publishCount

	// Close MR externally while item is in needs_rework, then attach fix.
	env.recipient.closeMRWithoutMerge(detRework.Item.MRID)
	reqFix := env.createClosedReq(env.projectID, "Fix after external close", "f1.txt", "v2\n")
	if _, err := env.svc.AttachFix(t.Context(), it.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: detRework.Item.Version, RequestID: reqFix,
	}); err != nil {
		t.Fatalf("attach fix: %v", err)
	}
	mustTickN(t, env.svc, 1)
	detBlocked := mustShowItem(t, env.svc, it.ID)
	if detBlocked.Item.State != domain.MergeTrainStateNeedsDecision ||
		detBlocked.Item.BlockReason != domain.MergeTrainReasonMRClosedUnmerged ||
		detBlocked.Item.MRState != domain.MergeTrainMRStateClosed {
		t.Fatalf("expected needs_decision/mr_closed_unmerged/closed, got %s/%s/%s",
			detBlocked.Item.State, detBlocked.Item.BlockReason, detBlocked.Item.MRState)
	}
	if env.recipient.publishCount != pubBefore {
		t.Fatalf("expected 0 replacement pushes onto closed MR, got %d -> %d", pubBefore, env.recipient.publishCount)
	}
}

func TestMergeTrainFinalPlanCheckUsesFreshCheckout(t *testing.T) {
	// Observable failure (adversarial-4): if default check mutates a tracked file
	// in its checkout without moving HEAD, the named final plan check must still
	// run on a clean detached checkout of AssembledRevision.
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	req := env.createClosedReq(env.projectID, "Single final task", "clean.txt", "committed\n")
	var firstDir string
	env.checks.defaultFn = func(r app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
		firstDir = r.Workdir
		if err := os.WriteFile(filepath.Join(r.Workdir, "clean.txt"), []byte("dirty-from-default\n"), 0o600); err != nil {
			return app.DeliveryUnitCheckOutcome{}, err
		}
		return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "default mutated workdir"}, nil
	}
	var finalSawClean bool
	env.checks.namedFn = func(r app.DeliveryUnitVerifyRequest, name string) (app.DeliveryUnitCheckOutcome, error) {
		if r.Workdir == firstDir {
			return app.DeliveryUnitCheckOutcome{}, errors.New("named final check reused default check workdir")
		}
		raw, err := os.ReadFile(filepath.Join(r.Workdir, "clean.txt"))
		if err != nil {
			return app.DeliveryUnitCheckOutcome{}, err
		}
		finalSawClean = string(raw) == "committed\n"
		return app.DeliveryUnitCheckOutcome{Passed: finalSawClean, Summary: "final checked " + name}, nil
	}
	res, err := env.svc.EnqueueItem(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainItemInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, RequestID: req,
		TargetBranch: "main", PlanFinalCheckProfile: "epic_final",
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	var det domain.MergeTrainItemDetail
	if err := json.Unmarshal(res.Body, &det); err != nil {
		t.Fatal(err)
	}
	mustTickN(t, env.svc, 3)
	got := mustShowItem(t, env.svc, det.Item.ID)
	if got.Item.State != domain.MergeTrainStateMerged || !finalSawClean {
		t.Fatalf("expected merged with clean final checkout, state=%s finalSawClean=%v", got.Item.State, finalSawClean)
	}
}

func TestMergeTrainGroupPolicyRevocationAndReconcileSiblingHold(t *testing.T) {
	// Observable failures (adversarial-1 & adversarial-2):
	// 1. Disallowing separate_prs in live grouping policy blocks enrollment and skips
	//    disallowed queued group items without starving standalone work.
	// 2. While sibling A is in reconcile_required (unknown upsert_mr), sibling B must
	//    not merge without final verification; once A merges, B is promoted and re-queued
	//    as final so it runs final verification before merging.
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	reqA := env.createClosedReq(env.projectID, "Group A", "ga.txt", "A\n")
	reqB := env.createClosedReq(env.projectID, "Group B", "gb.txt", "B\n")
	reqSolo := env.createClosedReq(env.projectID, "Standalone", "solo.txt", "S\n")

	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
		PlanFinalCheckProfile: "epic_final",
	})
	if err != nil {
		t.Fatalf("enqueue group: %v", err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 group items, got %d err=%v", len(enqPayload.Items), err)
	}
	items := enqPayload.Items
	itSolo := env.enqueueItem(env.projectID, reqSolo)

	// Revoke separate_prs -> group items must be skipped while standalone merges.
	if _, err := env.store.SetProjectDeliveryGroupingPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryGroupingPolicyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 0,
		DefaultMode:  domain.DeliveryGroupingModeSinglePR,
		AllowedModes: []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeSinglePR},
	}); err != nil {
		t.Fatalf("revoke separate_prs: %v", err)
	}
	mustTickN(t, env.svc, 3)
	if stSolo := mustShowItem(t, env.svc, itSolo.ID).Item.State; stSolo != domain.MergeTrainStateMerged {
		t.Fatalf("expected standalone item to merge while separate_prs group is disallowed, got %s", stSolo)
	}
	if stA := mustShowItem(t, env.svc, items[0].ID).Item.State; stA != domain.MergeTrainStateQueued {
		t.Fatalf("expected disallowed group item A to stay queued, got %s", stA)
	}

	// Re-enable separate_prs, drop A's upsert response (unknown upsert_mr -> reconcile_required),
	// let B open MR & pass CI -> B must wait (not merge without final verification) until A reconciles.
	if _, err := env.store.SetProjectDeliveryGroupingPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryGroupingPolicyInput{
		Actor: domain.RequestOwner, ExpectedVersion: 1,
		DefaultMode:  domain.DeliveryGroupingModeSeparatePRs,
		AllowedModes: []domain.DeliveryGroupingMode{domain.DeliveryGroupingModeSinglePR, domain.DeliveryGroupingModeSeparatePRs},
	}); err != nil {
		t.Fatalf("restore separate_prs: %v", err)
	}
	env.recipient.dropAfterUpsertMR = true
	mustTickN(t, env.svc, 1) // A hits unknown upsert_mr -> reconcile_required
	detA := mustShowItem(t, env.svc, items[0].ID)
	if detA.Item.State != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected A in reconcile_required, got %s", detA.Item.State)
	}
	mustTickN(t, env.svc, 3) // B builds, opens MR, CI passes, but must hold while A is reconcile_required
	detBHold := mustShowItem(t, env.svc, items[1].ID)
	if detBHold.Item.State == domain.MergeTrainStateMerged {
		t.Fatalf("sibling B must not merge without final verification while A is reconcile_required")
	}

	// Manually merge A's MR on recipient, reconcile A's unknown upsert as applied, and observe A merged.
	env.recipient.mu.Lock()
	mrA := env.recipient.mrByKey[items[0].ID]
	env.recipient.mu.Unlock()
	if mrA == nil {
		t.Fatal("expected recipient MR for A")
	}
	if _, err := env.svc.ResolveIntent(t.Context(), items[0].ID, detA.Intents[len(detA.Intents)-1].ID, uuid.NewV4().String(), store.ResolveMergeTrainIntentInput{
		Actor: domain.RequestOwner, ExpectedVersion: detA.Intents[len(detA.Intents)-1].Version,
		Resolution: domain.RevisionDeliveryResolveConfirmSucceeded, Reason: "verified MR exists",
		MRID: mrA.id, MRIID: mrA.iid, MRURL: mrA.url,
	}); err != nil {
		t.Fatalf("resolve A upsert: %v", err)
	}
	// Let A merge via normal tick -> A merges, promoting & requeueing B as final, then B runs epic_final and merges.
	mustTickN(t, env.svc, 6)
	detBFinal := mustShowItem(t, env.svc, items[1].ID)
	if detBFinal.Item.State != domain.MergeTrainStateMerged || !detBFinal.Item.EpicCheckRequired || !detBFinal.Item.EpicCheckPassed {
		t.Fatalf("expected B to be promoted to final, pass epic_final, and merge; got state=%s epicReq=%v epicPass=%v",
			detBFinal.Item.State, detBFinal.Item.EpicCheckRequired, detBFinal.Item.EpicCheckPassed)
	}
}

func TestMergeTrainUpsertReconcilePromotesAndRequeuesFinalSibling(t *testing.T) {
	// Observable failures (08-confirm bugs+impl-2 & adversarial-3):
	// When sibling A's unknown upsert MR is already merged on the recipient and sibling B
	// also has an unknown upsert, reconciling A must mark A merged immediately and promote B
	// to epic_check_required=1; then reconciling B's upsert must preserve B's MR ID while
	// requeueing B for mandatory final verification instead of stalling in mr_open_ci_pending.
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	reqA := env.createClosedReq(env.projectID, "Group2 A", "g2a.txt", "A\n")
	reqB := env.createClosedReq(env.projectID, "Group2 B", "g2b.txt", "B\n")
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
		PlanFinalCheckProfile: "epic_final",
	})
	if err != nil {
		t.Fatalf("enqueue group: %v", err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
	}
	itA, itB := enqPayload.Items[0], enqPayload.Items[1]

	// Open A's MR and fail CI -> needs_rework so sibling B is claimed on the next
	// tick and hits an unknown upsert_mr (reconcile_required) on the same base.
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending
	mustTickN(t, env.svc, 1) // A -> mr_open_ci_pending
	detAOpen := mustShowItem(t, env.svc, itA.ID)
	env.recipient.mu.Lock()
	env.recipient.mrsByID[detAOpen.Item.MRID].ciStatus = domain.MergeTrainCIFailed
	env.recipient.dropAfterUpsertMR = true
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1) // A -> needs_rework; B claimed -> reconcile_required
	if got := mustShowItem(t, env.svc, itB.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected B in reconcile_required, got %s", got)
	}

	// Manually merge A's MR on the recipient; next tick records A merged and promotes B to epic_check_required=1.
	env.recipient.mu.Lock()
	mrA := env.recipient.mrByKey[itA.ID]
	env.recipient.mu.Unlock()
	if mrA == nil {
		t.Fatal("expected recipient MR for A")
	}
	if _, err := env.recipient.MergeMR(t.Context(), app.MergeTrainMergeMRRequest{
		IntentKey: uuid.NewV4().String(), ProjectID: env.projectID, ItemID: itA.ID, MRID: mrA.id,
		TargetBranch: "main", ExpectedBaseRevision: mrA.baseRev, ExpectedHeadRevision: mrA.headRev,
	}); err != nil {
		t.Fatalf("manual merge A on recipient: %v", err)
	}
	mustTickN(t, env.svc, 1)
	if got := mustShowItem(t, env.svc, itA.ID).Item.State; got != domain.MergeTrainStateMerged {
		t.Fatalf("expected A observed as merged, got %s", got)
	}
	detBPromoted := mustShowItem(t, env.svc, itB.ID)
	if !detBPromoted.Item.EpicCheckRequired {
		t.Fatal("expected B to have epic_check_required=1 after A merged")
	}

	// Read-only reconcile of B must preserve B's MR ID and requeue B (not stall in mr_open_ci_pending).
	detBRec, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, itB.ID, uuid.NewV4().String())
	if err != nil {
		t.Fatalf("reconcile B: %v", err)
	}
	if detBRec.Item.State != domain.MergeTrainStateQueued || detBRec.Item.MRID == "" {
		t.Fatalf("expected B requeued with preserved MRID after reconcile, got state=%s mr=%q", detBRec.Item.State, detBRec.Item.MRID)
	}
	// Next ticks run epic_final on B and merge cleanly.
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
	mustTickN(t, env.svc, 3)
	detBFinal := mustShowItem(t, env.svc, itB.ID)
	if detBFinal.Item.State != domain.MergeTrainStateMerged || !detBFinal.Item.EpicCheckPassed {
		t.Fatalf("expected B to pass epic_final and merge cleanly, got state=%s epicPass=%v", detBFinal.Item.State, detBFinal.Item.EpicCheckPassed)
	}
}

func setupReworkAndOpenGroupMRs(t *testing.T, env *mtAppEnv) (domain.MergeTrainItem, domain.MergeTrainItem) {
	t.Helper()
	reqA := env.createClosedReq(env.projectID, "Group A", "ga.txt", "a\n")
	reqB := env.createClosedReq(env.projectID, "Group B", "gb.txt", "b\n")
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
		PlanFinalCheckProfile: "epic_final",
	})
	if err != nil {
		t.Fatal(err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
	}
	itA, itB := enqPayload.Items[0], enqPayload.Items[1]

	// A opens MR, fails CI -> needs_rework (keeping open MR), then B opens its MR.
	mustTickN(t, env.svc, 1) // A -> mr_open_ci_pending
	detAOpen := mustShowItem(t, env.svc, itA.ID)
	env.recipient.mu.Lock()
	env.recipient.mrsByID[detAOpen.Item.MRID].ciStatus = domain.MergeTrainCIFailed
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 2) // A -> needs_rework, B -> mr_open_ci_pending
	detA := mustShowItem(t, env.svc, itA.ID)
	detB := mustShowItem(t, env.svc, itB.ID)
	if detA.Item.State != domain.MergeTrainStateNeedsRework || detB.Item.State != domain.MergeTrainStateMROpenCIPending {
		t.Fatalf("expected A=needs_rework B=mr_open_ci_pending, got A=%s B=%s", detA.Item.State, detB.Item.State)
	}
	return detA.Item, detB.Item
}

func TestMergeTrainInvalidActiveMRObservationDefersGroupWithoutMutation(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	reqSolo := env.createClosedReq(env.projectID, "Active MR Solo", "solo-mr.txt", "s\n")
	itSolo := env.enqueueItem(env.projectID, reqSolo)
	mustTickN(t, env.svc, 1)
	detSolo := mustShowItem(t, env.svc, itSolo.ID)

	// Malformed merged observation (Exists=false, wrong MRID) must not mutate active open MR.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID == itSolo.ID {
			return app.MergeTrainMRObservation{Exists: false, MRID: "mr-wrong", MRState: domain.MergeTrainMRStateMerged}, true, nil
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1)
	if got := mustShowItem(t, env.svc, itSolo.ID).Item; got.State != domain.MergeTrainStateMROpenCIPending || got.MRState != domain.MergeTrainMRStateOpen {
		t.Fatalf("malformed observation must not mutate active MR, got state=%s mr_state=%s", got.State, got.MRState)
	}

	// Open MR observation with omitted HeadRevision must preserve state and CI status.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID == itSolo.ID {
			return app.MergeTrainMRObservation{Exists: true, MRID: detSolo.Item.MRID, MRState: domain.MergeTrainMRStateOpen, CIStatus: domain.MergeTrainCIPassed}, true, nil
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1)
	if got := mustShowItem(t, env.svc, itSolo.ID).Item; got.State != domain.MergeTrainStateMROpenCIPending || got.CIStatus == domain.MergeTrainCIPassed {
		t.Fatalf("omitted head observation must not mutate active MR, got state=%s ci=%s", got.State, got.CIStatus)
	}

	// Valid MR identity with mismatched head and CI=passed must enter needs_decision/mr_head_mismatch without copying passed.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID == itSolo.ID {
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detSolo.Item.MRID, MRState: domain.MergeTrainMRStateOpen,
				HeadRevision: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", CIStatus: domain.MergeTrainCIPassed,
			}, true, nil
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1)
	if got := mustShowItem(t, env.svc, itSolo.ID).Item; got.State != domain.MergeTrainStateNeedsDecision || got.BlockReason != domain.MergeTrainReasonMRHeadMismatch || got.CIStatus == domain.MergeTrainCIPassed {
		t.Fatalf("expected needs_decision/mr_head_mismatch preserving CI, got state=%s block=%s ci=%s", got.State, got.BlockReason, got.CIStatus)
	}

	// Sibling deferral: while A (needs_rework) reports malformed/omitted/mismatched head,
	// green open sibling B must stay deferred across repeated ticks AND release the queue
	// slot so unrelated item C can advance and merge cleanly.
	env2 := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env2.setPermissions(env2.projectID, 0, true, true, true)
	env2.recipient.ciDefaultStatus = domain.MergeTrainCIPending
	itA, itB := setupReworkAndOpenGroupMRs(t, env2)
	reqC := env2.createClosedReq(env2.projectID, "Unrelated Behind Deferred Open B", "udb.txt", "c\n")
	itC := env2.enqueueItem(env2.projectID, reqC)
	env2.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
	env2.recipient.mu.Lock()
	env2.recipient.mrsByID[itB.MRID].ciStatus = domain.MergeTrainCIPassed
	env2.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID == itA.ID {
			return app.MergeTrainMRObservation{Exists: true, MRID: itA.MRID, MRState: domain.MergeTrainMRStateOpen, HeadRevision: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}, true, nil
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env2.recipient.mu.Unlock()
	mustTickN(t, env2.svc, 3)
	if got := mustShowItem(t, env2.svc, itB.ID).Item; got.State == domain.MergeTrainStateMerged {
		t.Fatal("same-group sibling B must remain deferred across repeated ticks while A's head is mismatched")
	}
	if got := mustShowItem(t, env2.svc, itC.ID).Item; got.State != domain.MergeTrainStateMerged {
		t.Fatalf("unrelated C must advance and merge while deferred open sibling B waits on A, got C=%s", got.State)
	}
}

func TestMergeTrainRemoteFetchFailureBackoffAllowsHealthyCloneToAdvance(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.setPermissions(env.project2ID, 0, true, true, true)

	// Queue multiple ready items on the broken clone before the healthy clone to
	// verify clone-level cooldown skips all broken-clone items on the next tick.
	req1a := env.createClosedReq(env.projectID, "Broken Remote Clone 1a", "c1a.txt", "1a\n")
	req1b := env.createClosedReq(env.projectID, "Broken Remote Clone 1b", "c1b.txt", "1b\n")
	req1c := env.createClosedReq(env.projectID, "Broken Remote Clone 1c", "c1c.txt", "1c\n")
	req2 := env.createClosedReq(env.project2ID, "Healthy Remote Clone", "c2.txt", "2\n")
	it1a := env.enqueueItem(env.projectID, req1a)
	_ = env.enqueueItem(env.projectID, req1b)
	_ = env.enqueueItem(env.projectID, req1c)
	it2 := env.enqueueItem(env.project2ID, req2)
	if it1a.RepoQueueKey != it2.RepoQueueKey {
		t.Fatalf("expected two clones of same bare repo to share QueueKey, got %s vs %s", it1a.RepoQueueKey, it2.RepoQueueKey)
	}

	// Simulate broken remote auth/transport on clone 1 without changing its origin URL.
	mustMTGit(t, env.clone1, "config", "remote.origin.uploadpack", "/bin/false")

	// Tick 1 claims item 1a, hits remote fetch error, puts clone 1 into cooldown.
	if err := env.svc.TickAll(t.Context()); err == nil {
		t.Fatal("expected retryable remote fetch error on broken clone 1")
	}
	det1 := mustShowItem(t, env.svc, it1a.ID)
	if det1.Item.State != domain.MergeTrainStateQueued {
		t.Fatalf("expected item 1a back in queued with cooldown, got %s", det1.Item.State)
	}

	// Next ticks skip all backed-off clone 1 items immediately and merge healthy clone 2.
	mustTickN(t, env.svc, 2)
	det2 := mustShowItem(t, env.svc, it2.ID)
	if det2.Item.State != domain.MergeTrainStateMerged {
		t.Fatalf("expected healthy clone item 2 to merge without starvation, got %s", det2.Item.State)
	}
}

func TestMergeTrainAtomicHeadMismatchDefersSibling(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	reqA := env.createClosedReq(env.projectID, "CAS Mismatch A", "cma.txt", "a\n")
	reqB := env.createClosedReq(env.projectID, "CAS Mismatch B", "cmb.txt", "b\n")
	reqC := env.createClosedReq(env.projectID, "Unrelated After CAS", "cmc.txt", "c\n")
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
		PlanFinalCheckProfile: "epic_final",
	})
	if err != nil {
		t.Fatal(err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
	}
	itA, itB := enqPayload.Items[0], enqPayload.Items[1]
	itC := env.enqueueItem(env.projectID, reqC)

	mustTickN(t, env.svc, 1) // A opens MR
	detAOpen := mustShowItem(t, env.svc, itA.ID)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
	env.recipient.mu.Lock()
	env.recipient.mrsByID[detAOpen.Item.MRID].ciStatus = domain.MergeTrainCIPassed
	env.recipient.onBeforeMergeCAS = func(_ string, req app.MergeTrainMergeMRRequest) {
		if req.ItemID == itA.ID {
			env.recipient.mrsByID[detAOpen.Item.MRID].headRev = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		}
	}
	env.recipient.mu.Unlock()

	// Tick 1: A hits ErrMergeTrainHeadMismatch -> defers group so B is NOT claimed.
	// Tick 2: retained MR observer surfaces needs_decision/mr_head_mismatch on A, keeps B deferred, and merges unrelated C.
	mustTickN(t, env.svc, 3)
	detA := mustShowItem(t, env.svc, itA.ID)
	detB := mustShowItem(t, env.svc, itB.ID)
	detC := mustShowItem(t, env.svc, itC.ID)
	if detA.Item.State != domain.MergeTrainStateNeedsDecision || detA.Item.BlockReason != domain.MergeTrainReasonMRHeadMismatch {
		t.Fatalf("expected A needs_decision/mr_head_mismatch, got %s/%s", detA.Item.State, detA.Item.BlockReason)
	}
	if detB.Item.State != domain.MergeTrainStateQueued || detB.Item.MRID != "" {
		t.Fatalf("same-group sibling B must stay queued without opening MR while A is mismatched, got %s/%q", detB.Item.State, detB.Item.MRID)
	}
	if detC.Item.State != domain.MergeTrainStateMerged {
		t.Fatalf("unrelated C must advance and merge cleanly, got %s", detC.Item.State)
	}
}

func TestMergeTrainReviewUsesInitialProfileUntilPriorReviewCompleted(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
	env.setPermissions(env.projectID, 0, true, true, false)

	req := env.createClosedReq(env.projectID, "Review Profile History", "rev.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)

	var seen []app.MergeTrainReviewRequest
	env.reviews.fn = func(r app.MergeTrainReviewRequest) (app.DeliveryUnitReviewOutcome, error) {
		seen = append(seen, r)
		return app.DeliveryUnitReviewOutcome{Passed: true, ReviewRef: "revmux-ok"}, nil
	}

	// Force attempt 1 to fail remote fetch before review runs (increments candidate_gen to 1).
	mustMTGit(t, env.clone1, "config", "remote.origin.uploadpack", "/bin/false")
	if err := env.svc.TickAll(t.Context()); err == nil {
		t.Fatal("expected remote fetch error on attempt 1")
	}
	if len(seen) != 0 {
		t.Fatalf("expected 0 review calls after failed fetch, got %d", len(seen))
	}

	// Restore remote access and clear backoff via approval bump so attempt 2 (candidate_gen=2) runs first review.
	mustMTGit(t, env.clone1, "config", "--unset", "remote.origin.uploadpack")
	det1 := mustShowItem(t, env.svc, it.ID)
	if _, err := env.svc.BumpApproval(t.Context(), it.ID, uuid.NewV4().String(), store.BumpMergeTrainApprovalInput{
		Actor: domain.RequestOwner, ExpectedVersion: det1.Item.Version, ApprovalVersion: det1.Item.ApprovalVersion + 1, Reason: "retry after remote fix",
	}); err != nil {
		t.Fatalf("bump approval: %v", err)
	}
	mustTickN(t, env.svc, 1)
	if len(seen) != 1 || seen[0].CandidateGen != 2 || seen[0].HasPriorReview {
		t.Fatalf("first actual review on gen=2 must have HasPriorReview=false (initial profile), got %+v", seen)
	}

	// Drift target branch so attempt 3 (candidate_gen=3) runs a follow-up review -> must now report HasPriorReview=true.
	env.pushExternalMainCommit("drift.txt", "drift\n")
	mustTickN(t, env.svc, 2)
	if len(seen) < 2 || !seen[1].HasPriorReview {
		t.Fatalf("subsequent review after completed review must have HasPriorReview=true (confirm profile), got %+v", seen)
	}
}

func TestMergeTrainAttachFixDoesNotDeadlockOpenSiblingInGroup(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	itA, itB := setupReworkAndOpenGroupMRs(t, env)

	// Attach a fix to A (which sets stale_reason=head_changed) while B's CI passes.
	// B must NOT deadlock and must merge cleanly, allowing A to proceed next.
	fixReq := env.createClosedReq(env.projectID, "Fix for A", "ga-fix.txt", "fixed\n")
	if _, err := env.svc.AttachFix(t.Context(), itA.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: itA.Version, RequestID: fixReq,
	}); err != nil {
		t.Fatalf("attach fix to A: %v", err)
	}

	env.recipient.mu.Lock()
	env.recipient.mrsByID[itB.MRID].ciStatus = domain.MergeTrainCIPassed
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 1)
	detB := mustShowItem(t, env.svc, itB.ID)
	if detB.Item.State != domain.MergeTrainStateMerged {
		t.Fatalf("attaching a fix to A must not deadlock open sibling B, got B=%s", detB.Item.State)
	}
}

func TestMergeTrainStandaloneManualWaitInconclusiveInspectionDoesNotPublish(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, false)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Standalone Permission Wait", "sp.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // Opens MR

	// Revoke publish permission and drift base so item re-assembles into awaiting_manual_merge/publish_permission_missing with retained MRID.
	env.setPermissions(env.projectID, 1, false, false, false)
	env.pushExternalMainCommit("drift-sp.txt", "d\n")
	mustTickN(t, env.svc, 2)
	det := mustShowItem(t, env.svc, it.ID)
	if det.Item.State != domain.MergeTrainStateAwaitingManualMerge || det.Item.WaitReason != domain.MergeTrainReasonPublishPermissionMissing {
		t.Fatalf("expected awaiting_manual_merge/publish_permission_missing, got %s/%s", det.Item.State, det.Item.WaitReason)
	}

	// Restore publish permission while InspectMR returns omitted head -> must NOT publish or requeue.
	env.setPermissions(env.projectID, 2, true, true, false)
	env.recipient.mu.Lock()
	pubBefore := env.recipient.publishCount
	env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if r.ItemID == it.ID {
			return app.MergeTrainMRObservation{Exists: true, MRID: det.Item.MRID, MRState: domain.MergeTrainMRStateOpen}, true, nil
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 1)
	detAfter := mustShowItem(t, env.svc, it.ID)
	env.recipient.mu.Lock()
	pubAfter := env.recipient.publishCount
	env.recipient.mu.Unlock()
	if pubAfter != pubBefore {
		t.Fatalf("inconclusive inspection must not trigger publish, publishCount %d -> %d", pubBefore, pubAfter)
	}
	if detAfter.Item.State != domain.MergeTrainStateAwaitingManualMerge {
		t.Fatalf("standalone item must stay awaiting_manual_merge on inconclusive inspection, got %s", detAfter.Item.State)
	}

	// Definite non-empty head mismatch during permission wait must move the item to
	// needs_decision/mr_head_mismatch so it stops blocking unrelated items on the queue.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if r.ItemID == it.ID {
			return app.MergeTrainMRObservation{
				Exists:       true,
				MRID:         det.Item.MRID,
				MRState:      domain.MergeTrainMRStateOpen,
				HeadRevision: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			}, true, nil
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 1)
	detMismatch := mustShowItem(t, env.svc, it.ID)
	if detMismatch.Item.State != domain.MergeTrainStateNeedsDecision || detMismatch.Item.BlockReason != domain.MergeTrainReasonMRHeadMismatch {
		t.Fatalf("definite mismatch during permission wait must enter needs_decision/mr_head_mismatch, got %s/%s", detMismatch.Item.State, detMismatch.Item.BlockReason)
	}
}

func TestMergeTrainFailedInspectionGroupSkipsQueuedSiblingAndAllowsUnrelatedItem(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, false)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	reqA := env.createClosedReq(env.projectID, "Group Sibling A", "gsa.txt", "a\n")
	reqB := env.createClosedReq(env.projectID, "Group Sibling B", "gsb.txt", "b\n")
	reqC := env.createClosedReq(env.projectID, "Unrelated C", "uc.txt", "c\n")

	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
		PlanFinalCheckProfile: "epic_final",
	})
	if err != nil {
		t.Fatal(err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 group items, got %d err=%v", len(enqPayload.Items), err)
	}
	itA, itB := enqPayload.Items[0], enqPayload.Items[1]
	itC := env.enqueueItem(env.projectID, reqC)

	// Open A's MR, then revoke publish permission and drift base so A re-assembles into
	// awaiting_manual_merge/publish_permission_missing with retained MRID.
	mustTickN(t, env.svc, 1)
	env.setPermissions(env.projectID, 1, false, false, false)
	env.pushExternalMainCommit("drift-grp.txt", "d\n")
	mustTickN(t, env.svc, 2)
	detA := mustShowItem(t, env.svc, itA.ID)
	if detA.Item.State != domain.MergeTrainStateAwaitingManualMerge || detA.Item.WaitReason != domain.MergeTrainReasonPublishPermissionMissing {
		t.Fatalf("expected A awaiting_manual_merge/publish_permission_missing, got %s/%s", detA.Item.State, detA.Item.WaitReason)
	}

	// Restore full permissions while A reports a definite head mismatch.
	// A must enter needs_decision, sibling B must NOT be claimed (stays queued), and unrelated C must advance and merge.
	env.setPermissions(env.projectID, 2, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if r.ItemID == itA.ID {
			return app.MergeTrainMRObservation{
				Exists:       true,
				MRID:         detA.Item.MRID,
				MRState:      domain.MergeTrainMRStateOpen,
				HeadRevision: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			}, true, nil
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 2)
	detAAfter := mustShowItem(t, env.svc, itA.ID)
	detBAfter := mustShowItem(t, env.svc, itB.ID)
	detCAfter := mustShowItem(t, env.svc, itC.ID)
	if detAAfter.Item.State != domain.MergeTrainStateNeedsDecision || detAAfter.Item.BlockReason != domain.MergeTrainReasonMRHeadMismatch {
		t.Fatalf("expected A needs_decision/mr_head_mismatch, got %s/%s", detAAfter.Item.State, detAAfter.Item.BlockReason)
	}
	if detBAfter.Item.State != domain.MergeTrainStateQueued || detBAfter.Item.MRID != "" {
		t.Fatalf("expected deferred sibling B to stay queued without opening MR, got state=%s mr=%q", detBAfter.Item.State, detBAfter.Item.MRID)
	}
	if detCAfter.Item.State != domain.MergeTrainStateMerged {
		t.Fatalf("expected unrelated C to advance and merge cleanly, got %s", detCAfter.Item.State)
	}
}

func TestMergeTrainBlockedGroupSiblingDoesNotBlockUnrelatedItem(t *testing.T) {
	t.Run("reconcile_required_sibling_skips_group_and_merges_unrelated", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)

		reqA := env.createClosedReq(env.projectID, "Rec A", "reca.txt", "a\n")
		reqB := env.createClosedReq(env.projectID, "Rec B", "recb.txt", "b\n")
		reqC := env.createClosedReq(env.projectID, "Unrel C", "recc.txt", "c\n")
		grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID,
			SelectionKind: domain.DeliveryGroupSelectionRequestList,
			RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
			TargetBranch:  "main",
			Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var grp domain.DeliveryGroupDetail
		if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
			t.Fatal(err)
		}
		enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
			PlanFinalCheckProfile: "epic_final",
		})
		if err != nil {
			t.Fatal(err)
		}
		var enqPayload struct {
			Items []domain.MergeTrainItem `json:"items"`
		}
		if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
			t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
		}
		itA, itB := enqPayload.Items[0], enqPayload.Items[1]
		itC := env.enqueueItem(env.projectID, reqC)

		env.recipient.dropAfterUpsertMR = true
		mustTickN(t, env.svc, 3) // Tick 1: A -> reconcile_required; Ticks 2-3: skip B, merge C!
		if got := mustShowItem(t, env.svc, itA.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected A reconcile_required, got %s", got)
		}
		if got := mustShowItem(t, env.svc, itB.ID).Item; got.State != domain.MergeTrainStateQueued || got.MRID != "" {
			t.Fatalf("expected sibling B skipped while A reconcile_required, got %s/%q", got.State, got.MRID)
		}
		if got := mustShowItem(t, env.svc, itC.ID).Item.State; got != domain.MergeTrainStateMerged {
			t.Fatalf("expected unrelated C merged, got %s", got)
		}
	})

	t.Run("unresolved_merged_mr_sibling_skips_group_and_merges_unrelated", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		reqA := env.createClosedReq(env.projectID, "UM A", "uma.txt", "a\n")
		reqB := env.createClosedReq(env.projectID, "UM B", "umb.txt", "b\n")
		reqC := env.createClosedReq(env.projectID, "Unrel UM C", "umc.txt", "c\n")
		grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID,
			SelectionKind: domain.DeliveryGroupSelectionRequestList,
			RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
			TargetBranch:  "main",
			Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var grp domain.DeliveryGroupDetail
		if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
			t.Fatal(err)
		}
		enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
			PlanFinalCheckProfile: "epic_final",
		})
		if err != nil {
			t.Fatal(err)
		}
		var enqPayload struct {
			Items []domain.MergeTrainItem `json:"items"`
		}
		if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
			t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
		}
		itA, itB := enqPayload.Items[0], enqPayload.Items[1]
		itC := env.enqueueItem(env.projectID, reqC)

		mustTickN(t, env.svc, 1) // A opens MR
		detA := mustShowItem(t, env.svc, itA.ID)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
		env.recipient.mu.Lock()
		mrA := env.recipient.mrsByID[detA.Item.MRID]
		mrA.headRev = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		mrA.mergedRev = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		mrA.state = domain.MergeTrainMRStateMerged
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 3) // A -> needs_decision/mr_state=merged; skip B; merge C!
		if got := mustShowItem(t, env.svc, itA.ID).Item; got.State != domain.MergeTrainStateNeedsDecision || got.MRState != domain.MergeTrainMRStateMerged {
			t.Fatalf("expected A needs_decision/mr_state=merged, got %s/%s", got.State, got.MRState)
		}
		if got := mustShowItem(t, env.svc, itB.ID).Item; got.State != domain.MergeTrainStateQueued || got.MRID != "" {
			t.Fatalf("expected sibling B skipped while A has unresolved merged MR, got %s/%q", got.State, got.MRID)
		}
		if got := mustShowItem(t, env.svc, itC.ID).Item.State; got != domain.MergeTrainStateMerged {
			t.Fatalf("expected unrelated C merged, got %s", got)
		}
	})
}

func TestMergeTrainReconcileRejectsContradictoryAbsenceObservation(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	req := env.createClosedReq(env.projectID, "Initial Upsert Contradictory Absence", "ca.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	env.recipient.dropAfterUpsertMR = true
	mustTickN(t, env.svc, 1)
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected reconcile_required, got %s", got)
	}

	// Contradictory absence cases must NOT confirm_not_applied:
	// 1) Exists=false paired with MRID/MRState=merged
	// 2) Exists=false paired with unsupported raw MRState="opened"
	// 3) Exists=false paired with candidate-specific CI evidence
	badCases := []app.MergeTrainMRObservation{
		{Exists: false, MRID: "mr-contradiction", MRState: domain.MergeTrainMRStateMerged},
		{Exists: false, MRState: domain.MergeTrainMRState("opened")},
		{Exists: false, CIStatus: domain.MergeTrainCIPassed, CIBaseRevision: "1111111111111111111111111111111111111111", CIHeadRevision: "2222222222222222222222222222222222222222", CICandidateGen: 1},
	}
	for i, badObs := range badCases {
		obsCopy := badObs
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if r.ItemID == it.ID {
				return obsCopy, true, nil
			}
			return app.MergeTrainMRObservation{}, false, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatalf("case %d: expected ReconcileItem to reject contradictory Exists=false observation", i)
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("case %d: item must remain fenced in reconcile_required, got %s", i, got)
		}
	}

	// Replaying a committed reconcile receipt must still succeed after restarting with no external target.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = nil
	env.recipient.mu.Unlock()
	reconcileKey := uuid.NewV4().String()
	recDet, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, reconcileKey)
	if err != nil {
		t.Fatalf("valid reconcile failed: %v", err)
	}
	localOnlySvc := app.NewMergeTrainService(env.store, env.workspaces)
	replayDet, err := localOnlySvc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, reconcileKey)
	if err != nil {
		t.Fatalf("expected committed reconcile receipt replay without external target, got err=%v", err)
	}
	if replayDet.Item.ID != recDet.Item.ID || replayDet.Item.State != recDet.Item.State {
		t.Fatalf("replayed reconcile receipt mismatch: got %+v want %+v", replayDet.Item, recDet.Item)
	}
}

func TestMergeTrainSelfTransientInspectionErrorPreservesQueueSlot(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	reqA := env.createClosedReq(env.projectID, "Active Group A", "aga.txt", "a\n")
	reqB := env.createClosedReq(env.projectID, "Group Sibling B", "agb.txt", "b\n")
	reqC := env.createClosedReq(env.projectID, "Unrelated C", "agc.txt", "c\n")
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
		PlanFinalCheckProfile: "epic_final",
	})
	if err != nil {
		t.Fatal(err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
	}
	itA := enqPayload.Items[0]
	itC := env.enqueueItem(env.projectID, reqC)

	mustTickN(t, env.svc, 1) // A opens MR -> mr_open_ci_pending

	// Transient InspectMR error on A itself must NOT release A's sequential queue slot to unrelated C.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if r.ItemID == itA.ID {
			return app.MergeTrainMRObservation{}, true, errors.New("transient inspect timeout")
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 2)
	if got := mustShowItem(t, env.svc, itC.ID).Item; got.State != domain.MergeTrainStateQueued || got.MRID != "" {
		t.Fatalf("unrelated C must not cut ahead while active group item A has a transient inspect error, got C=%s/%q", got.State, got.MRID)
	}
}

func TestMergeTrainReconcileRejectsOpenMRWithMergedRevision(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	req := env.createClosedReq(env.projectID, "Merge Contradictory Open", "mco.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	env.recipient.dropAfterMergeMR = true
	mustTickN(t, env.svc, 2)
	det := mustShowItem(t, env.svc, it.ID)
	if det.Item.State != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected reconcile_required, got %s", det.Item.State)
	}

	env.recipient.mu.Lock()
	mr := env.recipient.mrsByID[det.Item.MRID]
	mr.state = domain.MergeTrainMRStateOpen
	// Keep mr.mergedRev non-empty (contradictory open MR carrying a merged revision).
	env.recipient.mu.Unlock()

	if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
		t.Fatal("expected ReconcileItem to reject open MR carrying non-empty MergedRevision")
	}
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected item to stay fenced in reconcile_required, got %s", got)
	}

	// Exact-match open MR carrying non-empty MergedRevision during upsert_mr reconciliation must also be rejected.
	env2 := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env2.setPermissions(env2.projectID, 0, true, true, true)
	req2 := env2.createClosedReq(env2.projectID, "Upsert Contradictory Open", "uco.txt", "1\n")
	it2 := env2.enqueueItem(env2.projectID, req2)
	env2.recipient.dropAfterUpsertMR = true
	mustTickN(t, env2.svc, 1)
	env2.recipient.mu.Lock()
	mr2 := env2.recipient.mrByKey[it2.ID]
	mr2.mergedRev = mr2.headRev // Contradictory: MRState is still open while MergedRevision is populated.
	env2.recipient.mu.Unlock()
	if _, err := env2.svc.ReconcileItem(t.Context(), domain.RequestOwner, it2.ID, uuid.NewV4().String()); err == nil {
		t.Fatal("expected upsert_mr ReconcileItem to reject exact-match open MR carrying non-empty MergedRevision")
	}
	if got := mustShowItem(t, env2.svc, it2.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected item 2 to stay fenced in reconcile_required, got %s", got)
	}
}

func TestMergeTrainCreateMRResumesAfterPublishPermissionRevoked(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	// Grant only publish_branch initially -> candidate publishes branch and enters create_mr_permission_missing.
	env.setPermissions(env.projectID, 0, true, false, false)

	req := env.createClosedReq(env.projectID, "Independent CreateMR Resume", "icm.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1)

	det := mustShowItem(t, env.svc, it.ID)
	if det.Item.State != domain.MergeTrainStateAwaitingManualMerge || det.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("expected awaiting_manual_merge/create_mr_permission_missing, got %s/%s", det.Item.State, det.Item.WaitReason)
	}
	env.recipient.mu.Lock()
	pubBefore := env.recipient.publishCount
	env.recipient.mu.Unlock()

	// Grant create_pull_request while revoking publish_branch -> must resume UpsertMR without pushing again!
	env.setPermissions(env.projectID, 1, false, true, false)
	mustTickN(t, env.svc, 1)

	detAfter := mustShowItem(t, env.svc, it.ID)
	env.recipient.mu.Lock()
	pubAfter := env.recipient.publishCount
	env.recipient.mu.Unlock()
	if detAfter.Item.State != domain.MergeTrainStateMROpenCIPending || detAfter.Item.MRID == "" {
		t.Fatalf("expected MR created under create_pull_request alone, got state=%s mr=%q wait=%s", detAfter.Item.State, detAfter.Item.MRID, detAfter.Item.WaitReason)
	}
	if pubAfter != pubBefore {
		t.Fatalf("resuming MR creation must not push again, publishCount %d -> %d", pubBefore, pubAfter)
	}
}

func TestMergeTrainRepublishPreflightRejectsContradictoryOpenAndAcceptsIntermediatePublishedHead(t *testing.T) {
	t.Run("preflight_rejects_open_mr_with_merged_revision", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, false)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Preflight Contradictory Open", "pco.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // Opens MR on head A
		detOpen := mustShowItem(t, env.svc, it.ID)

		// First call (Pass 1 observation detecting base drift) sees clean open MR;
		// second call (pre-publish preflight on reassembled candidate) sees contradictory mergedRev.
		calls := 0
		env.recipient.mu.Lock()
		pubBefore := env.recipient.publishCount
		env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if r.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			calls++
			if calls == 1 {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRState: domain.MergeTrainMRStateOpen,
				BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				MergedRevision: detOpen.Item.AssembledRevision,
			}, true, nil
		}
		env.recipient.mu.Unlock()

		// Drift target so this single tick invalidates -> re-assembles -> hits preflight!
		env.pushExternalMainCommit("drift-pco.txt", "d\n")
		if err := env.svc.TickAll(t.Context()); err != nil {
			t.Fatalf("TickAll: %v", err)
		}
		detAfter := mustShowItem(t, env.svc, it.ID)
		if detAfter.Item.State != domain.MergeTrainStateAwaitingManualMerge || !detAfter.Item.ChecksPassed {
			t.Fatalf("contradictory preflight must defer preserving verification in awaiting_manual_merge, got %s checks=%v", detAfter.Item.State, detAfter.Item.ChecksPassed)
		}
		env.recipient.mu.Lock()
		pubAfter := env.recipient.publishCount
		env.recipient.mu.Unlock()
		if pubAfter != pubBefore {
			t.Fatalf("contradictory preflight must block PublishBranch, publishCount %d -> %d", pubBefore, pubAfter)
		}
	})

	t.Run("republish_accepts_intermediate_published_head_after_base_drift", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, false)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Intermediate Published Head", "iph.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // Opens MR with MRHeadRevision=A
		detA := mustShowItem(t, env.svc, it.ID)

		// Revoke create_pull_request (keeping publish_branch), drift base to B -> publishes branch B and waits in create_mr_permission_missing.
		env.setPermissions(env.projectID, 1, true, false, false)
		env.pushExternalMainCommit("drift-iph-1.txt", "d1\n")
		mustTickN(t, env.svc, 2)
		detB := mustShowItem(t, env.svc, it.ID)
		if detB.Item.State != domain.MergeTrainStateAwaitingManualMerge || detB.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
			t.Fatalf("expected awaiting_manual_merge/create_mr_permission_missing on head B, got %s/%s", detB.Item.State, detB.Item.WaitReason)
		}

		// Simulate host MR following pushed branch head to B while Artel's recorded MRHeadRevision is still A.
		env.recipient.mu.Lock()
		env.recipient.mrsByID[detA.Item.MRID].headRev = detB.Item.AssembledRevision
		env.recipient.mu.Unlock()

		// Now restore create_pull_request and drift base again to C -> reassembly produces C, and preflight sees live MR head B!
		// Preflight must recognize Artel's previously published head B and cleanly push/upsert C instead of mr_head_mismatch.
		env.setPermissions(env.projectID, 2, true, true, false)
		env.pushExternalMainCommit("drift-iph-2.txt", "d2\n")
		mustTickN(t, env.svc, 2)

		detC := mustShowItem(t, env.svc, it.ID)
		if detC.Item.State != domain.MergeTrainStateMROpenCIPending || detC.Item.MRID != detA.Item.MRID {
			t.Fatalf("expected seamless republish & upsert onto head C keeping MRID %q, got state=%s block=%s mr=%q",
				detA.Item.MRID, detC.Item.State, detC.Item.BlockReason, detC.Item.MRID)
		}
	})
}

func TestMergeTrainProjectSwitchToRevmuxEnforcesMandatoryReview(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, false, false, false)

	// Enqueue closed request created under coordinator mode; verify without review -> awaiting_manual_merge.
	req := env.createClosedReq(env.projectID, "Coord Closed Req", "ccr.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1)
	detBefore := mustShowItem(t, env.svc, it.ID)
	if detBefore.Item.State != domain.MergeTrainStateAwaitingManualMerge || detBefore.Item.ReviewPassed {
		t.Fatalf("expected awaiting_manual_merge without review, got %s reviewPassed=%v", detBefore.Item.State, detBefore.Item.ReviewPassed)
	}

	// Switch project to mandatory revmux and enable full delivery permissions.
	if _, err := env.store.Apply(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: "PATCH", Path: "/v1/projects/" + env.projectID, Hash: "switch-revmux",
	}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == env.projectID {
				snap.Projects[i].ReviewMode = domain.ReviewModeRevmux
				snap.Projects[i].Version++
			}
		}
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{Action: "project_edit", ProjectID: env.projectID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano)}, nil
	}); err != nil {
		t.Fatalf("switch project review_mode to revmux: %v", err)
	}
	env.setPermissions(env.projectID, 1, true, true, true)

	// Next ticks must invalidate the unreviewed candidate, run revmux, and only then merge.
	mustTickN(t, env.svc, 2)
	detAfter := mustShowItem(t, env.svc, it.ID)
	if detAfter.Item.State != domain.MergeTrainStateMerged || !detAfter.Item.ReviewPassed || !detAfter.Item.ReviewRequired {
		t.Fatalf("expected item to run mandatory revmux before merge, got state=%s revReq=%v revPassed=%v",
			detAfter.Item.State, detAfter.Item.ReviewRequired, detAfter.Item.ReviewPassed)
	}
	env.reviews.mu.Lock()
	revCalls := env.reviews.calls
	env.reviews.mu.Unlock()
	if revCalls == 0 {
		t.Fatal("expected mandatory revmux review to run after project switched to revmux")
	}
}

func TestMergeTrainCumulativeFixIntersectsContributorPermissions(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	// Create request A with request-level publish_branch=false denial.
	reqA := env.createClosedReq(env.projectID, "Original A", "orig-a.txt", "a\n")
	if _, err := env.store.SetRequestDeliveryPolicy(t.Context(), reqA, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolPtr(false),
	}); err != nil {
		t.Fatalf("deny publish on A: %v", err)
	}
	it := env.enqueueItem(env.projectID, reqA)
	mustTickN(t, env.svc, 1) // A verifies locally -> awaiting_manual_merge/publish_permission_missing
	detA := mustShowItem(t, env.svc, it.ID)
	if detA.Item.State != domain.MergeTrainStateAwaitingManualMerge || detA.Item.WaitReason != domain.MergeTrainReasonPublishPermissionMissing {
		t.Fatalf("expected A waiting on publish permission, got %s/%s", detA.Item.State, detA.Item.WaitReason)
	}

	// Create follow-up continuation fix B of A, grant publish_branch=true on B, and attach B to the item.
	contRes, err := env.store.MutateRequest(t.Context(), store.RequestTarget{Action: "follow-up", Actor: domain.RequestOwner, RequestID: reqA}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: env.projectID, Goal: "Continuation Fix B",
	})
	if err != nil {
		t.Fatalf("create follow-up B: %v", err)
	}
	var fu domain.FollowUpCreateResult
	if err := json.Unmarshal(contRes.Body, &fu); err != nil {
		t.Fatal(err)
	}
	reqB := fu.Request.ID
	if _, err := env.store.SetRequestDeliveryPolicy(t.Context(), reqB, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion: 1, PublishBranch: boolPtr(true), CreatePullRequest: boolPtr(true), MergeTargetBranch: boolPtr(true),
	}); err != nil {
		t.Fatalf("grant publish on B: %v", err)
	}
	env.finishReq(reqB, "fix-b.txt", "b\n")

	if _, err := env.svc.AttachFix(t.Context(), it.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: detA.Item.Version, RequestID: reqB,
	}); err != nil {
		t.Fatalf("attach continuation fix B: %v", err)
	}

	// Cumulative A+B candidate must intersect A's denial and NOT publish.
	mustTickN(t, env.svc, 2)
	detAfter := mustShowItem(t, env.svc, it.ID)
	env.recipient.mu.Lock()
	pubCalls := env.recipient.publishCount
	env.recipient.mu.Unlock()
	if pubCalls != 0 {
		t.Fatalf("cumulative A+B must respect A's publish_branch=false denial, got publishCount=%d", pubCalls)
	}
	if detAfter.Item.State != domain.MergeTrainStateAwaitingManualMerge || detAfter.Item.WaitReason != domain.MergeTrainReasonPublishPermissionMissing {
		t.Fatalf("expected awaiting_manual_merge/publish_permission_missing on cumulative A+B, got %s/%s", detAfter.Item.State, detAfter.Item.WaitReason)
	}
}

func TestMergeTrainTransientPreflightErrorPreservesPublishedManualWaiter(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, false)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Published Manual Waiter Preflight", "pmwp.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // Opens MR (gen=1)

	// Revoke create_pull_request (keeping publish_branch), drift base -> publishes gen=2 branch and waits in create_mr_permission_missing.
	env.setPermissions(env.projectID, 1, true, false, false)
	env.pushExternalMainCommit("drift-pmwp.txt", "d\n")
	mustTickN(t, env.svc, 2)
	detWait := mustShowItem(t, env.svc, it.ID)
	if detWait.Item.State != domain.MergeTrainStateAwaitingManualMerge || detWait.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("expected awaiting_manual_merge/create_mr_permission_missing, got %s/%s", detWait.Item.State, detWait.Item.WaitReason)
	}
	genBefore := detWait.Item.CandidateGen

	// Grant create_pull_request while revoking publish_branch; fail ONLY the second (preflight) InspectMR transiently.
	env.setPermissions(env.projectID, 2, false, true, false)
	calls := 0
	env.recipient.mu.Lock()
	pubBefore := env.recipient.publishCount
	env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if r.ItemID != it.ID {
			return app.MergeTrainMRObservation{}, false, nil
		}
		calls++
		if calls == 2 {
			return app.MergeTrainMRObservation{}, true, errors.New("transient preflight inspect error")
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 1)
	detMid := mustShowItem(t, env.svc, it.ID)
	if detMid.Item.State != domain.MergeTrainStateAwaitingManualMerge || detMid.Item.CandidateGen != genBefore {
		t.Fatalf("transient preflight error must keep awaiting_manual_merge and CandidateGen=%d, got state=%s gen=%d",
			genBefore, detMid.Item.State, detMid.Item.CandidateGen)
	}

	// Next tick recovers cleanly using the preserved publication receipt without pushing again!
	mustTickN(t, env.svc, 1)
	detFinal := mustShowItem(t, env.svc, it.ID)
	env.recipient.mu.Lock()
	pubAfter := env.recipient.publishCount
	env.recipient.mu.Unlock()
	if detFinal.Item.State != domain.MergeTrainStateMROpenCIPending || pubAfter != pubBefore {
		t.Fatalf("expected clean MR upsert without re-push, got state=%s pub %d->%d", detFinal.Item.State, pubBefore, pubAfter)
	}
}

func TestMergeTrainNeedsReworkExternalMergeRejectedAfterSwitchToRevmux(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, false)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIFailed

	req := env.createClosedReq(env.projectID, "NeedsRework Revmux Switch", "nrrs.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 2) // Opens MR -> CI failed -> needs_rework without review
	det := mustShowItem(t, env.svc, it.ID)
	if det.Item.State != domain.MergeTrainStateNeedsRework || det.Item.ReviewPassed {
		t.Fatalf("expected needs_rework without review, got %s revPassed=%v", det.Item.State, det.Item.ReviewPassed)
	}

	// Owner switches project to mandatory revmux, then MR is merged externally without review.
	if _, err := env.store.Apply(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: "PATCH", Path: "/v1/projects/" + env.projectID, Hash: "switch-revmux-nr",
	}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == env.projectID {
				snap.Projects[i].ReviewMode = domain.ReviewModeRevmux
				snap.Projects[i].Version++
			}
		}
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{Action: "project_edit", ProjectID: env.projectID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano)}, nil
	}); err != nil {
		t.Fatalf("switch review_mode: %v", err)
	}
	env.recipient.mu.Lock()
	mr := env.recipient.mrsByID[det.Item.MRID]
	mr.state = domain.MergeTrainMRStateMerged
	mr.mergedRev = det.Item.AssembledRevision
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 1)
	detAfter := mustShowItem(t, env.svc, it.ID)
	if detAfter.Item.State != domain.MergeTrainStateNeedsDecision {
		t.Fatalf("external merge of unreviewed candidate after switch to revmux must enter needs_decision, got %s", detAfter.Item.State)
	}
	// ReconcileItem must also refuse to mark the unreviewed merged MR as merged.
	if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
		t.Fatal("expected ReconcileItem to reject confirming unreviewed manual merge after switch to revmux")
	}
}

func TestMergeTrainReconciledPublishPreservesReceiptWithoutRepush(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, false, false)

	req := env.createClosedReq(env.projectID, "Reconciled Publish Receipt", "rpr.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	env.recipient.dropAfterPublishBranch = true
	mustTickN(t, env.svc, 1) // Publish succeeds on remote, response lost -> reconcile_required
	detRec := mustShowItem(t, env.svc, it.ID)
	if detRec.Item.State != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected reconcile_required after lost publish response, got %s", detRec.Item.State)
	}
	env.recipient.mu.Lock()
	pubBefore := env.recipient.publishCount
	env.recipient.mu.Unlock()

	// Read-only reconcile confirms remote head and preserves the published generation in awaiting_manual_merge.
	detResolved, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String())
	if err != nil {
		t.Fatalf("reconcile publish: %v", err)
	}
	if detResolved.Item.State != domain.MergeTrainStateAwaitingManualMerge || detResolved.Item.CandidateGen != detRec.Item.CandidateGen {
		t.Fatalf("expected awaiting_manual_merge keeping gen=%d, got state=%s gen=%d",
			detRec.Item.CandidateGen, detResolved.Item.State, detResolved.Item.CandidateGen)
	}

	// Owner revokes publish_branch and grants create_pull_request -> next tick creates MR without pushing again!
	env.setPermissions(env.projectID, 1, false, true, false)
	mustTickN(t, env.svc, 1)
	detMR := mustShowItem(t, env.svc, it.ID)
	env.recipient.mu.Lock()
	pubAfter := env.recipient.publishCount
	env.recipient.mu.Unlock()
	if detMR.Item.State != domain.MergeTrainStateMROpenCIPending || detMR.Item.MRID == "" {
		t.Fatalf("expected MR created using reconciled publish receipt, got state=%s mr=%q", detMR.Item.State, detMR.Item.MRID)
	}
	if pubAfter != pubBefore {
		t.Fatalf("reconciled publish must not push again, publishCount %d -> %d", pubBefore, pubAfter)
	}
}

func TestMergeTrainUnknownMergeReconcileRespectsLiveRevmuxRequirement(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	req1 := env.createClosedReq(env.projectID, "Unknown Merge Revmux 1", "umr1.txt", "1\n")
	req2 := env.createClosedReq(env.projectID, "Dependent On 1", "umr2.txt", "2\n")
	it1 := env.enqueueItem(env.projectID, req1)
	it2 := env.enqueueItem(env.projectID, req2, it1.ID)

	env.recipient.dropAfterMergeMR = true
	mustTickN(t, env.svc, 2) // Merge applied on recipient, response lost -> reconcile_required
	if got := mustShowItem(t, env.svc, it1.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected reconcile_required, got %s", got)
	}

	// Owner switches project to mandatory revmux before reconciliation.
	if _, err := env.store.Apply(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: "PATCH", Path: "/v1/projects/" + env.projectID, Hash: "switch-revmux-umr",
	}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == env.projectID {
				snap.Projects[i].ReviewMode = domain.ReviewModeRevmux
				snap.Projects[i].Version++
			}
		}
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{Action: "project_edit", ProjectID: env.projectID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano)}, nil
	}); err != nil {
		t.Fatalf("switch review_mode: %v", err)
	}

	detRec, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it1.ID, uuid.NewV4().String())
	if err != nil {
		t.Fatalf("reconcile item 1: %v", err)
	}
	if detRec.Item.State != domain.MergeTrainStateNeedsDecision || detRec.Item.MRState != domain.MergeTrainMRStateMerged || detRec.Item.MergedRevision == "" {
		t.Fatalf("reconciled unreviewed merge must stay needs_decision preserving merged receipt, got state=%s mr_state=%s merged=%q",
			detRec.Item.State, detRec.Item.MRState, detRec.Item.MergedRevision)
	}
	if got := mustShowItem(t, env.svc, it2.ID).Item.State; got != domain.MergeTrainStateWaitingDependency {
		t.Fatalf("dependent item 2 must remain waiting_dependency, got %s", got)
	}
}

func TestMergeTrainUnappliedUpsertAndMergeReconcilePreserveGenerationWithFreshRetryKey(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	req := env.createClosedReq(env.projectID, "Unapplied Upsert And Merge", "uuam.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	env.recipient.dropAfterUpsertMR = true
	mustTickN(t, env.svc, 1) // Publish succeeds, upsert response lost -> reconcile_required
	detUpRec := mustShowItem(t, env.svc, it.ID)
	gen1 := detUpRec.Item.CandidateGen

	// Remove the MR on recipient so read-only reconcile confirms upsert_mr was NOT applied.
	env.recipient.mu.Lock()
	pubBefore := env.recipient.publishCount
	if mr := env.recipient.mrByKey[it.ID]; mr != nil {
		delete(env.recipient.mrsByID, mr.id)
		delete(env.recipient.mrByKey, it.ID)
	}
	env.recipient.mu.Unlock()

	detUpResolved, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String())
	if err != nil {
		t.Fatalf("reconcile unapplied upsert: %v", err)
	}
	if detUpResolved.Item.State != domain.MergeTrainStateAwaitingManualMerge || detUpResolved.Item.CandidateGen != gen1 {
		t.Fatalf("expected awaiting_manual_merge preserving gen=%d, got %s gen=%d", gen1, detUpResolved.Item.State, detUpResolved.Item.CandidateGen)
	}

	// Revoke publish_branch (keep create_pull_request + merge) -> next tick retries UpsertMR with fresh key without pushing again!
	env.setPermissions(env.projectID, 1, false, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending
	mustTickN(t, env.svc, 1)
	detOpen := mustShowItem(t, env.svc, it.ID)
	env.recipient.mu.Lock()
	pubAfterUpsert := env.recipient.publishCount
	env.recipient.mu.Unlock()
	if detOpen.Item.State != domain.MergeTrainStateMROpenCIPending || detOpen.Item.MRID == "" || pubAfterUpsert != pubBefore {
		t.Fatalf("expected MR created via fresh retry key without re-push, got state=%s mr=%q pub %d->%d",
			detOpen.Item.State, detOpen.Item.MRID, pubBefore, pubAfterUpsert)
	}

	// Now simulate an unapplied unknown merge_mr (crash before recipient merged -> MR still open).
	env.recipient.mu.Lock()
	env.recipient.mrsByID[detOpen.Item.MRID].ciStatus = domain.MergeTrainCIPassed
	env.recipient.dropAfterMergeMR = true
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1) // MergeMR unknown -> reconcile_required
	// Roll back recipient MR to open (simulating merge did not apply on remote).
	env.recipient.mu.Lock()
	mr := env.recipient.mrsByID[detOpen.Item.MRID]
	mr.state = domain.MergeTrainMRStateOpen
	mr.mergedRev = ""
	env.recipient.mu.Unlock()
	mustMTGit(t, env.bareRepo, "update-ref", "refs/heads/main", detOpen.Item.BaseRevision)

	detMergeResolved, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String())
	if err != nil {
		t.Fatalf("reconcile unapplied merge: %v", err)
	}
	if detMergeResolved.Item.State != domain.MergeTrainStateMROpenCIPending || detMergeResolved.Item.CandidateGen != gen1 {
		t.Fatalf("expected mr_open_ci_pending preserving gen=%d, got %s gen=%d", gen1, detMergeResolved.Item.State, detMergeResolved.Item.CandidateGen)
	}
	// Next tick retries MergeMR with fresh retry key and merges cleanly without re-pushing!
	mustTickN(t, env.svc, 1)
	detMerged := mustShowItem(t, env.svc, it.ID)
	env.recipient.mu.Lock()
	pubFinal := env.recipient.publishCount
	env.recipient.mu.Unlock()
	if detMerged.Item.State != domain.MergeTrainStateMerged || pubFinal != pubBefore {
		t.Fatalf("expected clean merge via fresh retry key without re-push, got state=%s pub %d->%d", detMerged.Item.State, pubBefore, pubFinal)
	}
}

func TestMergeTrainOrphanedInProgressMergeIntentReconcilesLiveWithoutRestart(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Orphaned InProgress Merge", "oim.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // Opens MR
	detOpen := mustShowItem(t, env.svc, it.ID)

	// Record CI passed and begin a merge_mr intent without finishing it (simulating FinishMergeTrainIntent failure after recipient applied merge).
	if _, err := env.store.RecordMergeTrainObservation(t.Context(), it.ID, store.RecordMergeTrainObservationInput{
		ExpectedVersion: detOpen.Item.Version, ExpectedRequestID: detOpen.Item.CurrentRequestID,
		ExpectedApprovalVersion: detOpen.Item.ApprovalVersion, CandidateGen: detOpen.Item.CandidateGen,
		BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
		MRState: domain.MergeTrainMRStateOpen, CIStatus: domain.MergeTrainCIPassed,
		NextState: domain.MergeTrainStateMROpenCIPending,
	}); err != nil {
		t.Fatalf("record ci passed: %v", err)
	}
	detGreen := mustShowItem(t, env.svc, it.ID)
	if _, existed, err := env.store.BeginMergeTrainIntent(t.Context(), store.BeginMergeTrainIntentInput{
		ItemID: it.ID, Action: domain.MergeTrainIntentMergeMR, IntentKey: uuid.NewV4().String(),
		CandidateGen: detGreen.Item.CandidateGen, ExpectedVersion: detGreen.Item.Version,
		ExpectedBaseRevision: detGreen.Item.BaseRevision, ExpectedHeadRevision: detGreen.Item.AssembledRevision,
		ExpectedApprovalVer: detGreen.Item.ApprovalVersion, MRID: detGreen.Item.MRID, MRIID: detGreen.Item.MRIID, MRURL: detGreen.Item.MRURL,
	}); err != nil || existed {
		t.Fatalf("begin merge intent: existed=%v err=%v", existed, err)
	}
	// Apply the merge on the recipient (simulating post-I/O FinishMergeTrainIntent failure).
	if _, err := env.recipient.MergeMR(t.Context(), app.MergeTrainMergeMRRequest{
		IntentKey: uuid.NewV4().String(), ProjectID: env.projectID, ItemID: it.ID, MRID: detGreen.Item.MRID,
		TargetBranch: "main", ExpectedBaseRevision: detGreen.Item.BaseRevision, ExpectedHeadRevision: detGreen.Item.AssembledRevision,
	}); err != nil {
		t.Fatalf("apply remote merge: %v", err)
	}

	// ReconcileItem must live-fence the orphaned in_progress intent and confirm the merge without daemon restart.
	detRec, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String())
	if err != nil {
		t.Fatalf("live reconcile orphaned in_progress merge intent: %v", err)
	}
	if detRec.Item.State != domain.MergeTrainStateMerged || detRec.Item.MergedRevision == "" {
		t.Fatalf("expected item reconciled to merged, got state=%s merged=%q", detRec.Item.State, detRec.Item.MergedRevision)
	}
}

func TestMergeTrainFinalInteractionReviewReceivesApprovedPlanGoalAndMergedTasks(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	req1 := env.createClosedReq(env.projectID, "Task 1 Auth", "auth.txt", "auth\n")
	req2 := env.createClosedReq(env.projectID, "Task 2 Billing", "billing.txt", "billing\n")
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		Goal:          "Ship unified auth + billing plan",
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: req1}, {RequestID: req2}},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	// Omit plan_final_check_profile so mandatory interaction review is the sole cross-task acceptance gate.
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
	})
	if err != nil {
		t.Fatalf("enqueue group: %v", err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
	}
	it1, it2 := enqPayload.Items[0], enqPayload.Items[1]

	var finalReq *app.MergeTrainReviewRequest
	env.reviews.fn = func(r app.MergeTrainReviewRequest) (app.DeliveryUnitReviewOutcome, error) {
		if r.FocusInteraction {
			cp := r
			finalReq = &cp
		}
		return app.DeliveryUnitReviewOutcome{Passed: true, ReviewRef: "revmux-plan-ok"}, nil
	}

	mustTickN(t, env.svc, 4) // Task 1 merges, Task 2 runs interaction review and merges.
	det1 := mustShowItem(t, env.svc, it1.ID)
	det2 := mustShowItem(t, env.svc, it2.ID)
	if det1.Item.State != domain.MergeTrainStateMerged || det2.Item.State != domain.MergeTrainStateMerged {
		t.Fatalf("expected both tasks merged, got 1=%s 2=%s", det1.Item.State, det2.Item.State)
	}
	if finalReq == nil || finalReq.PlanContext == nil {
		t.Fatalf("expected final interaction review to receive non-nil PlanContext, got %+v", finalReq)
	}
	pc := finalReq.PlanContext
	if pc.PlanGoal != "Ship unified auth + billing plan" || pc.CurrentGoal != "Task 2 Billing" {
		t.Fatalf("unexpected PlanContext goals: %+v", pc)
	}
	if len(pc.MergedTasks) != 1 || pc.MergedTasks[0].ItemID != it1.ID || pc.MergedTasks[0].Goal != "Task 1 Auth" || pc.MergedTasks[0].MergedRevision != det1.Item.MergedRevision {
		t.Fatalf("unexpected PlanContext MergedTasks: %+v (want rev %s)", pc.MergedTasks, det1.Item.MergedRevision)
	}
}

func TestMergeTrainPass2FreezeAndDualPublishWaiterFIFO(t *testing.T) {
	t.Run("pass2_unknown_merge_freeze_blocks_resumed_publish", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.setPermissions(env.project2ID, 0, false, false, false)

		// Put group item A into reconcile_required so unrelated B (project2, no publish perm)
		// enters awaiting_manual_merge/publish_permission_missing.
		reqA := env.createClosedReq(env.projectID, "Group Freeze A", "gfa.txt", "a\n")
		reqASib := env.createClosedReq(env.projectID, "Group Freeze Sib", "gfs.txt", "s\n")
		grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID,
			SelectionKind: domain.DeliveryGroupSelectionRequestList,
			RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
			TargetBranch:  "main",
			Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqASib}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var grp domain.DeliveryGroupDetail
		if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
			t.Fatal(err)
		}
		enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
			PlanFinalCheckProfile: "epic_final",
		})
		if err != nil {
			t.Fatal(err)
		}
		var enqPayload struct {
			Items []domain.MergeTrainItem `json:"items"`
		}
		if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
			t.Fatal("expected 2 group items")
		}
		itA := enqPayload.Items[0]
		reqB := env.createClosedReq(env.project2ID, "Perm Wait B", "pwb.txt", "b\n")
		itB := env.enqueueItem(env.project2ID, reqB)

		env.recipient.dropAfterUpsertMR = true
		mustTickN(t, env.svc, 2) // Tick 1: A -> reconcile_required; Tick 2: B -> awaiting_manual_merge/publish_permission_missing
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, itA.ID, uuid.NewV4().String()); err != nil {
			t.Fatalf("reconcile A back to mr_open_ci_pending: %v", err)
		}

		// Now restore B's publish permission while A's Pass 2 merge drops its response (freezing queue!).
		env.setPermissions(env.project2ID, 1, true, true, true)
		env.recipient.dropAfterMergeMR = true
		mustTickN(t, env.svc, 1)

		detA := mustShowItem(t, env.svc, itA.ID)
		detB := mustShowItem(t, env.svc, itB.ID)
		if detA.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected A in reconcile_required (queue frozen), got %s", detA.Item.State)
		}
		if detB.Item.State != domain.MergeTrainStateAwaitingManualMerge || detB.Item.MRID != "" {
			t.Fatalf("B must NOT publish during queue freeze, got state=%s mr=%q", detB.Item.State, detB.Item.MRID)
		}
	})

	t.Run("two_publish_permission_waiters_advance_in_fifo_order_without_deadlock", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, false, false, false)
		env.setPermissions(env.project2ID, 0, false, false, false)

		// Put group item A into awaiting_manual_merge/publish_permission_missing while its sibling is in reconcile_required,
		// so unrelated B also reaches awaiting_manual_merge/publish_permission_missing.
		reqA1 := env.createClosedReq(env.projectID, "Waiter Group 1", "wg1.txt", "1\n")
		reqA2 := env.createClosedReq(env.projectID, "Waiter Group 2", "wg2.txt", "2\n")
		grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID,
			SelectionKind: domain.DeliveryGroupSelectionRequestList,
			RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
			TargetBranch:  "main",
			Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA1}, {RequestID: reqA2}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var grp domain.DeliveryGroupDetail
		if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
			t.Fatal(err)
		}
		enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
			PlanFinalCheckProfile: "epic_final",
		})
		if err != nil {
			t.Fatal(err)
		}
		var enqPayload struct {
			Items []domain.MergeTrainItem `json:"items"`
		}
		if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
			t.Fatal("expected 2 group items")
		}
		itA1, itA2 := enqPayload.Items[0], enqPayload.Items[1]
		reqB := env.createClosedReq(env.project2ID, "Second Waiter B", "swb.txt", "b\n")
		itB := env.enqueueItem(env.project2ID, reqB)

		// Open A1 with perm=true, fail CI -> needs_rework, then revoke publish perm on project1 so A2 enters publish_permission_missing.
		env.setPermissions(env.projectID, 1, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending
		mustTickN(t, env.svc, 1) // A1 opens MR
		detA1 := mustShowItem(t, env.svc, itA1.ID)
		env.recipient.mu.Lock()
		env.recipient.mrsByID[detA1.Item.MRID].ciStatus = domain.MergeTrainCIFailed
		env.recipient.mu.Unlock()
		env.setPermissions(env.projectID, 2, false, false, false)
		mustTickN(t, env.svc, 1) // A1 -> needs_rework; A2 -> awaiting_manual_merge/publish_permission_missing

		// Temporarily tamper A1's head so A2's group defers and B also enters awaiting_manual_merge/publish_permission_missing.
		env.recipient.mu.Lock()
		origHead := env.recipient.mrsByID[detA1.Item.MRID].headRev
		env.recipient.mrsByID[detA1.Item.MRID].headRev = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1) // B -> awaiting_manual_merge/publish_permission_missing

		// Restore A1's head AND restore publish/merge permissions on both projects: A2 (earlier FIFO) must publish & merge without deadlocking against B!
		env.recipient.mu.Lock()
		env.recipient.mrsByID[detA1.Item.MRID].headRev = origHead
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
		env.recipient.mu.Unlock()
		env.setPermissions(env.projectID, 3, true, true, true)
		env.setPermissions(env.project2ID, 1, true, true, true)

		mustTickN(t, env.svc, 2)
		if got := mustShowItem(t, env.svc, itA2.ID).Item.State; got != domain.MergeTrainStateMerged {
			t.Fatalf("earlier FIFO permission waiter A2 must advance and merge without mutual deadlock, got %s", got)
		}
		mustTickN(t, env.svc, 3)
		if got := mustShowItem(t, env.svc, itB.ID).Item.State; got != domain.MergeTrainStateMerged {
			t.Fatalf("second permission waiter B must then reassemble on moved base and merge, got %s", got)
		}
	})
}

func TestMergeTrainNotAppliedRoutesToNeedsDecisionWithoutStarvation(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	req1 := env.createClosedReq(env.projectID, "Rejected First", "r1.txt", "1\n")
	req2 := env.createClosedReq(env.projectID, "Ready Second", "r2.txt", "2\n")
	it1 := env.enqueueItem(env.projectID, req1)
	it2 := env.enqueueItem(env.projectID, req2)

	env.recipient.mu.Lock()
	env.recipient.rejectPublishItemID = it1.ID
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 3)
	det1 := mustShowItem(t, env.svc, it1.ID)
	det2 := mustShowItem(t, env.svc, it2.ID)
	if det1.Item.State != domain.MergeTrainStateNeedsDecision || det1.Item.BlockReason != domain.MergeTrainReasonPublishNotApplied {
		t.Fatalf("expected item 1 in needs_decision/publish_not_applied, got %s/%s", det1.Item.State, det1.Item.BlockReason)
	}
	if det2.Item.State != domain.MergeTrainStateMerged {
		t.Fatalf("expected independent item 2 to merge without starvation, got %s", det2.Item.State)
	}
}

func TestMergeTrainStrandedActiveItemsRecoverLiveWithoutRestart(t *testing.T) {
	t.Run("stranded_verifying_requeues_and_merges", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		req := env.createClosedReq(env.projectID, "Stranded verifying item", "sv.txt", "v\n")
		it := env.enqueueItem(env.projectID, req)

		cand, err := env.store.ClaimMergeTrainCandidateWithOptions(t.Context(), it.RepoQueueKey, it.TargetBranch, nil, store.MergeTrainClaimSkip{})
		if err != nil || cand == nil {
			t.Fatalf("claim: cand=%v err=%v", cand, err)
		}
		baseRev := mustMTGit(t, env.clone1, "rev-parse", "main")
		if _, err := env.store.RecordMergeTrainAssembled(t.Context(), it.ID, cand.AttemptID, cand.CandidateGen, baseRev, baseRev, baseRev); err != nil {
			t.Fatalf("record assembled: %v", err)
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateVerifying {
			t.Fatalf("expected verifying before live recovery, got %s", got)
		}

		// Without calling RecoverMergeTrain (no daemon restart), live TickAll must
		// interrupt the orphaned running attempt, requeue, verify, publish, and merge.
		mustTickN(t, env.svc, 3)
		det := mustShowItem(t, env.svc, it.ID)
		if det.Item.State != domain.MergeTrainStateMerged {
			t.Fatalf("expected live recovery to merge stranded verifying item, got %s (block=%s)", det.Item.State, det.Item.BlockReason)
		}
		if len(det.Attempts) < 2 || det.Attempts[0].Outcome != "interrupted" {
			t.Fatalf("expected orphaned verifying attempt interrupted, got %+v", det.Attempts)
		}
	})

	t.Run("stranded_publishing_with_receipt_preserves_publish_and_completes_upsert", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, false, false)
		req := env.createClosedReq(env.projectID, "Stranded publishing item", "sp.txt", "p\n")
		it := env.enqueueItem(env.projectID, req)

		// Tick 1 verifies and executes publish_branch (pushing the delivery branch),
		// then pauses in awaiting_manual_merge/create_mr_permission_missing.
		mustTickN(t, env.svc, 1)
		detWait := mustShowItem(t, env.svc, it.ID)
		if detWait.Item.State != domain.MergeTrainStateAwaitingManualMerge || detWait.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
			t.Fatalf("expected awaiting_manual_merge/create_mr_permission_missing, got %s/%s", detWait.Item.State, detWait.Item.WaitReason)
		}
		env.recipient.mu.Lock()
		publishCountBefore := env.recipient.publishCount
		env.recipient.mu.Unlock()

		// Simulate a transient post-publish failure that leaves the item stranded in
		// state='publishing' with a succeeded publish_branch receipt and no open intent.
		intent, _, err := env.store.BeginMergeTrainIntent(t.Context(), store.BeginMergeTrainIntentInput{
			ItemID:               detWait.Item.ID,
			Action:               domain.MergeTrainIntentPublishBranch,
			IntentKey:            uuid.NewV4().String(),
			CandidateGen:         detWait.Item.CandidateGen,
			ExpectedVersion:      detWait.Item.Version,
			ExpectedBaseRevision: detWait.Item.BaseRevision,
			ExpectedHeadRevision: detWait.Item.AssembledRevision,
			ExpectedApprovalVer:  detWait.Item.ApprovalVersion,
		})
		if err != nil {
			t.Fatalf("begin publish intent: %v", err)
		}
		if _, _, err := env.store.FinishMergeTrainIntent(t.Context(), intent.ID, store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateSucceeded,
			NextItemState: domain.MergeTrainStatePublishing,
		}); err != nil {
			t.Fatalf("finish publish intent leaving publishing: %v", err)
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStatePublishing {
			t.Fatalf("expected stranded publishing state, got %s", got)
		}

		// Enable create_mr + merge permissions and tick without daemon restart.
		// Live recovery must preserve the publish_branch receipt and proceed directly
		// to upsert_mr and merge without re-invoking PublishBranch.
		env.setPermissions(env.projectID, 1, true, true, true)
		mustTickN(t, env.svc, 3)

		det := mustShowItem(t, env.svc, it.ID)
		if det.Item.State != domain.MergeTrainStateMerged {
			t.Fatalf("expected live recovery to preserve publish receipt and merge, got %s (wait=%s block=%s)", det.Item.State, det.Item.WaitReason, det.Item.BlockReason)
		}
		env.recipient.mu.Lock()
		publishCountAfter := env.recipient.publishCount
		env.recipient.mu.Unlock()
		if publishCountAfter != publishCountBefore {
			t.Fatalf("expected publish_branch receipt preserved without re-pushing: before=%d after=%d", publishCountBefore, publishCountAfter)
		}
	})
}

func TestMergeTrainGroupedFinalReviewRejectsEmptyPlanGoalEndToEnd(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	req1 := env.createClosedReq(env.projectID, "Task 1", "e1.txt", "1\n")
	req2 := env.createClosedReq(env.projectID, "Task 2", "e2.txt", "2\n")
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		Goal:          "", // omitted plan goal
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: req1}, {RequestID: req2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
	}
	it1, it2 := enqPayload.Items[0], enqPayload.Items[1]

	mustTickN(t, env.svc, 5)
	if got := mustShowItem(t, env.svc, it1.ID).Item.State; got != domain.MergeTrainStateMerged {
		t.Fatalf("expected item 1 merged, got %s", got)
	}
	det2 := mustShowItem(t, env.svc, it2.ID)
	if det2.Item.State != domain.MergeTrainStateNeedsRework || det2.Item.BlockReason != domain.MergeTrainReasonEpicReviewFailed {
		t.Fatalf("expected item 2 blocked in needs_rework/epic_review_failed when group plan goal is empty, got %s/%s", det2.Item.State, det2.Item.BlockReason)
	}
	env.reviews.mu.Lock()
	finalCalls := env.reviews.interactionCalls
	env.reviews.mu.Unlock()
	if finalCalls != 0 {
		t.Fatalf("expected final interaction review not dispatched without plan goal, got %d calls", finalCalls)
	}
}

func TestMergeTrainArchivedProjectStrandedItemRecoversOnTick(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	req := env.createClosedReq(env.projectID, "Archived stranded item", "arch.txt", "a\n")
	it := env.enqueueItem(env.projectID, req)

	cand, err := env.store.ClaimMergeTrainCandidateWithOptions(t.Context(), it.RepoQueueKey, it.TargetBranch, nil, store.MergeTrainClaimSkip{})
	if err != nil || cand == nil {
		t.Fatalf("claim: cand=%v err=%v", cand, err)
	}
	baseRev := mustMTGit(t, env.clone1, "rev-parse", "main")
	if _, err := env.store.RecordMergeTrainAssembled(t.Context(), it.ID, cand.AttemptID, cand.CandidateGen, baseRev, baseRev, baseRev); err != nil {
		t.Fatalf("record assembled: %v", err)
	}
	// Archive the project while the item is stranded in verifying.
	snap, err := env.store.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var projVer int64
	for _, p := range snap.Projects {
		if p.ID == env.projectID {
			projVer = p.Version
			break
		}
	}
	archTrue := true
	if _, err := app.New(env.store).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v3/projects/"+env.projectID, app.Command{
		Action:          app.EditProject,
		ProjectID:       env.projectID,
		Archived:        &archTrue,
		ExpectedVersion: projVer,
	}); err != nil {
		t.Fatalf("archive project: %v", err)
	}

	// TickAll must discover the queue despite archival, interrupt the orphaned
	// attempt, move the item out of verifying (releasing repo capacity), and NOT
	// re-claim the archived project's item.
	mustTickN(t, env.svc, 1)
	det := mustShowItem(t, env.svc, it.ID)
	if det.Item.State != domain.MergeTrainStateQueued {
		t.Fatalf("expected archived stranded verifying item recovered to queued (not active), got %s", det.Item.State)
	}
	if len(det.Attempts) != 1 || det.Attempts[0].Outcome != "interrupted" {
		t.Fatalf("expected orphaned verifying attempt interrupted and no new claim on archived project, got %+v", det.Attempts)
	}
}

func TestMergeTrainPublishErrorFallbackPreservesSucceededPublishReceipt(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, false, false)
	req := env.createClosedReq(env.projectID, "Published fallback item", "pf.txt", "pf\n")
	it := env.enqueueItem(env.projectID, req)

	// Verify and execute publish_branch; pause on missing create_pull_request permission.
	mustTickN(t, env.svc, 1)
	detWait := mustShowItem(t, env.svc, it.ID)
	if detWait.Item.State != domain.MergeTrainStateAwaitingManualMerge || detWait.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("expected awaiting_manual_merge/create_mr_permission_missing, got %s/%s", detWait.Item.State, detWait.Item.WaitReason)
	}

	// A transient recovery on an already-awaiting_manual_merge item must NOT requeue it.
	if err := env.store.RecoverStrandedPublishingMergeTrainItem(t.Context(), detWait.Item.ID, detWait.Item.CandidateGen, ""); err != nil {
		t.Fatalf("recover awaiting item: %v", err)
	}
	if got := mustShowItem(t, env.svc, it.ID).Item; got.State != domain.MergeTrainStateAwaitingManualMerge || got.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("expected awaiting_manual_merge preserved, got %s/%s", got.State, got.WaitReason)
	}

	// Simulate an item left in state='publishing' with a succeeded publish_branch receipt.
	intent, _, err := env.store.BeginMergeTrainIntent(t.Context(), store.BeginMergeTrainIntentInput{
		ItemID:               detWait.Item.ID,
		Action:               domain.MergeTrainIntentPublishBranch,
		IntentKey:            uuid.NewV4().String(),
		CandidateGen:         detWait.Item.CandidateGen,
		ExpectedVersion:      detWait.Item.Version,
		ExpectedBaseRevision: detWait.Item.BaseRevision,
		ExpectedHeadRevision: detWait.Item.AssembledRevision,
		ExpectedApprovalVer:  detWait.Item.ApprovalVersion,
	})
	if err != nil {
		t.Fatalf("begin publish intent: %v", err)
	}
	if _, _, err := env.store.FinishMergeTrainIntent(t.Context(), intent.ID, store.FinishMergeTrainIntentInput{
		State:         domain.RevisionDeliveryStateSucceeded,
		NextItemState: domain.MergeTrainStatePublishing,
	}); err != nil {
		t.Fatalf("finish publish intent: %v", err)
	}

	// Even when the caller's fallback passes empty reason (transient error) or
	// publish_permission_missing, SQLite receipt check must preserve awaiting_manual_merge/create_mr_permission_missing.
	if err := env.store.RecoverStrandedPublishingMergeTrainItem(t.Context(), detWait.Item.ID, detWait.Item.CandidateGen, ""); err != nil {
		t.Fatalf("recover stranded publishing with receipt: %v", err)
	}
	detAfter := mustShowItem(t, env.svc, it.ID)
	if detAfter.Item.State != domain.MergeTrainStateAwaitingManualMerge || detAfter.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("expected receipt-preserving awaiting_manual_merge/create_mr_permission_missing, got %s/%s", detAfter.Item.State, detAfter.Item.WaitReason)
	}
	if err := env.store.RecoverStrandedPublishingMergeTrainItem(t.Context(), detWait.Item.ID, detWait.Item.CandidateGen, domain.MergeTrainReasonPublishPermissionMissing); err != nil {
		t.Fatalf("recover forbidden with receipt: %v", err)
	}
	detForbidden := mustShowItem(t, env.svc, it.ID)
	if detForbidden.Item.State != domain.MergeTrainStateAwaitingManualMerge || detForbidden.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("expected forbidden fallback to keep create_mr_permission_missing when branch receipt exists, got %s/%s", detForbidden.Item.State, detForbidden.Item.WaitReason)
	}
}

func attachFixAndMergeMTItem(t *testing.T, env *mtAppEnv, itemID, goal, fileName, content string) string {
	t.Helper()
	mustTickN(t, env.svc, 1)
	detFail := mustShowItem(t, env.svc, itemID)
	fixReq := env.createClosedReq(env.projectID, goal, fileName, content)
	if _, err := env.svc.AttachFix(t.Context(), itemID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: detFail.Item.Version, RequestID: fixReq,
	}); err != nil {
		t.Fatalf("attach fix %s: %v", itemID, err)
	}
	mustTickN(t, env.svc, 3)
	if got := mustShowItem(t, env.svc, itemID).Item.State; got != domain.MergeTrainStateMerged {
		t.Fatalf("expected item %s merged after fix, got %s", itemID, got)
	}
	return fixReq
}

func TestMergeTrainFinalReviewPreservesOriginalMemberGoalsAfterAttachedFix(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	var capturedFinal *store.MergeTrainPlanReviewContext
	env.reviews.fn = func(req app.MergeTrainReviewRequest) (app.DeliveryUnitReviewOutcome, error) {
		if req.FocusInteraction && req.PlanContext != nil {
			cp := *req.PlanContext
			capturedFinal = &cp
		}
		return app.DeliveryUnitReviewOutcome{Passed: true, ReviewRef: "rev-" + req.ItemID}, nil
	}
	env.checks.defaultFn = func(req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
		for _, name := range []string{"m1.txt", "m2.txt"} {
			// #nosec G304 -- Isolated test workdir inside t.TempDir().
			if data, err := os.ReadFile(filepath.Join(req.Workdir, name)); err == nil && strings.Contains(string(data), "broken") {
				return app.DeliveryUnitCheckOutcome{Passed: false, Summary: name + " broken"}, nil
			}
		}
		return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "ok"}, nil
	}

	req1Orig := env.createClosedReq(env.projectID, "Original member 1 criterion: enforce auth token rotation", "m1.txt", "broken-1\n")
	req2Orig := env.createClosedReq(env.projectID, "Original member 2 criterion: audit billing webhooks", "m2.txt", "broken-2\n")
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		Goal:          "Approved plan: auth rotation plus billing audit",
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: req1Orig}, {RequestID: req2Orig}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
	}
	it1, it2 := enqPayload.Items[0], enqPayload.Items[1]

	req1Fix := attachFixAndMergeMTItem(t, env, it1.ID, "Fix member 1 lint issue", "m1.txt", "fixed-1\n")
	req2Fix := attachFixAndMergeMTItem(t, env, it2.ID, "Fix member 2 typo", "m2.txt", "fixed-2\n")
	if capturedFinal == nil {
		t.Fatal("expected final interaction review to capture PlanContext")
	}
	assertPlanRequestPair(t, "CurrentRequests", capturedFinal.CurrentRequests, req2Orig, "audit billing webhooks", req2Fix)
	if len(capturedFinal.MergedTasks) != 1 {
		t.Fatalf("expected 1 merged sibling task, got %+v", capturedFinal.MergedTasks)
	}
	assertPlanRequestPair(t, "MergedTasks[0].Requests", capturedFinal.MergedTasks[0].Requests, req1Orig, "enforce auth token rotation", req1Fix)
}

func assertPlanRequestPair(t *testing.T, label string, got []store.MergeTrainPlanRequestContext, origID, origGoalSubstr, fixID string) {
	t.Helper()
	if len(got) != 2 || got[0].RequestID != origID || !strings.Contains(got[0].Goal, origGoalSubstr) || got[1].RequestID != fixID {
		t.Fatalf("expected %s to preserve original member %s (%q) and fix %s, got %+v", label, origID, origGoalSubstr, fixID, got)
	}
}

func TestMergeTrainContradictoryClosedMRWithMergedRevisionDefersGroup(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	reqA := env.createClosedReq(env.projectID, "Group task A", "ca.txt", "a\n")
	reqB := env.createClosedReq(env.projectID, "Group task B", "cb.txt", "b\n")
	grpRes, err := env.store.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		Goal:          "Two-task plan requiring final check",
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqA}, {RequestID: reqB}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	enqRes, err := env.svc.EnqueueGroup(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: env.projectID, GroupID: grp.Group.ID,
		PlanFinalCheckProfile: "epic_final",
	})
	if err != nil {
		t.Fatal(err)
	}
	var enqPayload struct {
		Items []domain.MergeTrainItem `json:"items"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil || len(enqPayload.Items) != 2 {
		t.Fatalf("expected 2 items, got %d err=%v", len(enqPayload.Items), err)
	}
	itA, itB := enqPayload.Items[0], enqPayload.Items[1]

	mustTickN(t, env.svc, 1) // A opens MR
	detA := mustShowItem(t, env.svc, itA.ID)
	if detA.Item.State != domain.MergeTrainStateMROpenCIPending || detA.Item.MRID == "" {
		t.Fatalf("expected A open, got %s mr=%q", detA.Item.State, detA.Item.MRID)
	}

	// Recipient returns contradictory closed state WITH non-empty merged_revision.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID != itA.ID {
			return app.MergeTrainMRObservation{}, false, nil
		}
		return app.MergeTrainMRObservation{
			Exists:          true,
			MRID:            detA.Item.MRID,
			MRIID:           detA.Item.MRIID,
			MRURL:           detA.Item.MRURL,
			MRState:         domain.MergeTrainMRStateClosed,
			BaseRevision:    detA.Item.BaseRevision,
			HeadRevision:    detA.Item.AssembledRevision,
			MergedRevision:  strings.Repeat("a", 40),
			CandidateGen:    detA.Item.CandidateGen,
			ApprovalVersion: detA.Item.ApprovalVersion,
		}, true, nil
	}
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 2)
	detAAfter := mustShowItem(t, env.svc, itA.ID)
	detBAfter := mustShowItem(t, env.svc, itB.ID)
	if detAAfter.Item.State != domain.MergeTrainStateMROpenCIPending {
		t.Fatalf("contradictory closed+merged_revision must stay inconclusive (mr_open_ci_pending), got %s/%s", detAAfter.Item.State, detAAfter.Item.BlockReason)
	}
	if detBAfter.Item.State != domain.MergeTrainStateQueued {
		t.Fatalf("sibling B must stay deferred in queued while A's observation is contradictory, got %s", detBAfter.Item.State)
	}
}

func mustMutateMTReq(t *testing.T, env *mtAppEnv, target store.RequestTarget, in store.RequestInput) domain.Request {
	t.Helper()
	res, err := env.workspaces.MutateRequest(t.Context(), target, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("mutate request %s: %v", target.Action, err)
	}
	if target.Action == "follow-up" {
		var fu domain.FollowUpCreateResult
		if err := json.Unmarshal(res.Body, &fu); err != nil {
			t.Fatal(err)
		}
		return fu.Request
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestMergeTrainMergedContinuationFixSynchronizesOriginalTargetBranchFlowUnit(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.checks.defaultFn = func(req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
		// #nosec G304 -- Isolated test workdir inside t.TempDir().
		if data, err := os.ReadFile(filepath.Join(req.Workdir, "flowfix.txt")); err == nil && strings.Contains(string(data), "broken") {
			return app.DeliveryUnitCheckOutcome{Passed: false, Summary: "broken"}, nil
		}
		return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "ok"}, nil
	}

	// Create A with target_branch flow boundary on main.
	reqA := mustMutateMTReq(t, env, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, store.RequestInput{
		ProjectID:        env.projectID,
		Goal:             "Original target-branch flow task",
		FlowTargetBranch: "main",
	})
	env.finishReq(reqA.ID, "flowfix.txt", "broken\n")

	unitABefore, ok, err := env.store.FlowUnitForRequest(t.Context(), reqA.ID)
	if err != nil || !ok || unitABefore.Boundary != domain.FlowBoundaryTargetBranch || unitABefore.Outcome != domain.FlowOutcomeOpen {
		t.Fatalf("expected open target_branch flow unit for A, ok=%v err=%v unit=%+v", ok, err, unitABefore)
	}

	it := env.enqueueItem(env.projectID, reqA.ID)
	mustTickN(t, env.svc, 1) // A fails check -> needs_rework
	detFail := mustShowItem(t, env.svc, it.ID)
	if detFail.Item.State != domain.MergeTrainStateNeedsRework {
		t.Fatalf("expected needs_rework, got %s", detFail.Item.State)
	}

	// Create continuation follow-up B WITHOUT flow_previous_request (gets its own local_acceptance unit).
	reqB := mustMutateMTReq(t, env, store.RequestTarget{
		Action: "follow-up", Actor: domain.RequestOwner, RequestID: reqA.ID,
	}, store.RequestInput{
		Goal: "Fix flowfix.txt without flow_previous_request",
	})
	env.finishReq(reqB.ID, "flowfix.txt", "fixed\n")
	allow := true
	if _, err := env.store.SetRequestDeliveryPolicy(t.Context(), reqB.ID, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion:   1,
		PublishBranch:     &allow,
		CreatePullRequest: &allow,
		MergeTargetBranch: &allow,
	}); err != nil {
		t.Fatalf("grant delivery policy on follow-up B: %v", err)
	}

	if _, err := env.svc.AttachFix(t.Context(), it.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: detFail.Item.Version, RequestID: reqB.ID,
	}); err != nil {
		t.Fatalf("attach continuation fix B: %v", err)
	}
	mustTickN(t, env.svc, 3)
	detMerged := mustShowItem(t, env.svc, it.ID)
	if detMerged.Item.State != domain.MergeTrainStateMerged || detMerged.Item.MergedRevision == "" {
		t.Fatalf("expected merged after continuation fix, got %s/%s", detMerged.Item.State, detMerged.Item.BlockReason)
	}

	unitAAfter, ok, err := env.store.FlowUnitForRequest(t.Context(), reqA.ID)
	if err != nil || !ok {
		t.Fatalf("load flow unit for A after merge: ok=%v err=%v", ok, err)
	}
	if unitAAfter.Outcome != domain.FlowOutcomeDelivered ||
		unitAAfter.DeliveredRequestID == nil || *unitAAfter.DeliveredRequestID != reqA.ID ||
		unitAAfter.DeliveredTargetBranch != "main" ||
		unitAAfter.DeliveredTargetRevision != detMerged.Item.MergedRevision {
		t.Fatalf("expected original target_branch flow unit delivered on merge, got %+v", unitAAfter)
	}
}

func TestMergeTrainPrePublishContradictoryAbsenceWithMergedRevisionStaysInconclusive(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Retained MR candidate", "ret.txt", "v1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // opens MR (mr_open_ci_pending)
	detOpen := mustShowItem(t, env.svc, it.ID)

	// Fail CI -> needs_rework retaining MRID, then attach fix and publish branch with create_mr denied.
	env.recipient.mu.Lock()
	env.recipient.mrsByID[detOpen.Item.MRID].ciStatus = domain.MergeTrainCIFailed
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1) // -> needs_rework
	detRework := mustShowItem(t, env.svc, it.ID)
	fixReq := env.createClosedReq(env.projectID, "Retained MR fix", "ret.txt", "v2\n")
	if _, err := env.svc.AttachFix(t.Context(), it.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: detRework.Item.Version, RequestID: fixReq,
	}); err != nil {
		t.Fatalf("attach fix: %v", err)
	}
	env.setPermissions(env.projectID, 1, true, false, false)
	mustTickN(t, env.svc, 1) // publishes branch -> awaiting_manual_merge/create_mr_permission_missing
	detWait := mustShowItem(t, env.svc, it.ID)
	if detWait.Item.State != domain.MergeTrainStateAwaitingManualMerge || detWait.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("expected awaiting_manual_merge/create_mr_permission_missing, got %s/%s", detWait.Item.State, detWait.Item.WaitReason)
	}

	// Revoke publish permission and enable create_mr+merge (so resume relies on the
	// preserved publish receipt!). Inject three inconclusive 2nd inspections in a row:
	// 1) Exists=false with unsupported raw state "opened" (must be caught before normalization)
	// 2) Exists=false with leftover CI metadata
	// 3) Exists=true with omitted MRID
	// Each must stay inconclusive in awaiting_manual_merge without transitioning to mr_head_mismatch.
	env.setPermissions(env.projectID, 2, false, true, true)
	inconclusiveObs := []app.MergeTrainMRObservation{
		{Exists: false, MRState: domain.MergeTrainMRState("opened")},
		{Exists: false, CIStatus: domain.MergeTrainCIPassed, CIBaseRevision: detWait.Item.BaseRevision},
		{Exists: true, MRID: "", MRState: domain.MergeTrainMRStateOpen, HeadRevision: detWait.Item.AssembledRevision},
	}
	var calls int
	env.recipient.mu.Lock()
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
	env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID != it.ID {
			return app.MergeTrainMRObservation{}, false, nil
		}
		calls++
		// Calls 2, 4, 6 are the 2nd inspections inside checkExistingMRBeforePublishLocked.
		if calls%2 == 0 {
			idx := calls/2 - 1
			if idx < len(inconclusiveObs) {
				return inconclusiveObs[idx], true, nil
			}
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()

	for i := range inconclusiveObs {
		mustTickN(t, env.svc, 1)
		detAfter := mustShowItem(t, env.svc, it.ID)
		if detAfter.Item.State != domain.MergeTrainStateAwaitingManualMerge || detAfter.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
			t.Fatalf("inconclusive pre-publish case %d must preserve awaiting_manual_merge, got %s/%s (block=%s)",
				i, detAfter.Item.State, detAfter.Item.WaitReason, detAfter.Item.BlockReason)
		}
	}

	// Next ticks see consistent open MR and complete upsert + merge using preserved publish receipt!
	mustTickN(t, env.svc, 2)
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateMerged {
		t.Fatalf("expected item to complete merge on next consistent tick without re-publishing, got %s", got)
	}
}

func TestMergeTrainRejectsNullOIDAndWrongObjectFormatMergedRevision(t *testing.T) {
	badRevs := []struct {
		name      string
		rev       string
		useBaseID bool
	}{
		{"null_sha1_oid", strings.Repeat("0", 40), false},
		{"wrong_sha256_format", strings.Repeat("a", 64), false},
		{"equal_to_premerge_base", "", true},
	}
	for _, tc := range badRevs {
		t.Run("observation_"+tc.name, func(t *testing.T) {
			env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
			env.setPermissions(env.projectID, 0, true, true, true)
			env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

			req1 := env.createClosedReq(env.projectID, "Task 1", "o1.txt", "1\n")
			req2 := env.createClosedReq(env.projectID, "Task 2 dep", "o2.txt", "2\n")
			it1 := env.enqueueItem(env.projectID, req1)
			it2 := env.enqueueItem(env.projectID, req2, it1.ID)

			mustTickN(t, env.svc, 1) // opens MR for it1
			det1 := mustShowItem(t, env.svc, it1.ID)
			badRev := tc.rev
			if tc.useBaseID {
				badRev = det1.Item.BaseRevision
			}
			env.recipient.mu.Lock()
			env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
				if req.ItemID != it1.ID {
					return app.MergeTrainMRObservation{}, false, nil
				}
				return app.MergeTrainMRObservation{
					Exists: true, MRID: det1.Item.MRID, MRIID: det1.Item.MRIID, MRURL: det1.Item.MRURL,
					MRState: domain.MergeTrainMRStateMerged, BaseRevision: det1.Item.BaseRevision,
					HeadRevision: det1.Item.AssembledRevision, MergedRevision: badRev,
					CandidateGen: det1.Item.CandidateGen, ApprovalVersion: det1.Item.ApprovalVersion,
				}, true, nil
			}
			env.recipient.mu.Unlock()

			mustTickN(t, env.svc, 1)
			det1After := mustShowItem(t, env.svc, it1.ID)
			det2After := mustShowItem(t, env.svc, it2.ID)
			if det1After.Item.State == domain.MergeTrainStateMerged {
				t.Fatalf("item must not mark merged with %s (%q)", tc.name, badRev)
			}
			if det2After.Item.State != domain.MergeTrainStateWaitingDependency {
				t.Fatalf("dependent item must remain waiting_dependency, got %s", det2After.Item.State)
			}
		})

		t.Run("resolve_store_guard_"+tc.name, func(t *testing.T) {
			env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
			env.setPermissions(env.projectID, 0, true, true, true)
			env.recipient.dropAfterMergeMR = true

			req := env.createClosedReq(env.projectID, "Fenced merge", "fm.txt", "f\n")
			it := env.enqueueItem(env.projectID, req)
			mustTickN(t, env.svc, 2) // fences merge_mr in unknown / reconcile_required
			det := mustShowItem(t, env.svc, it.ID)
			if det.Item.State != domain.MergeTrainStateReconcileRequired || len(det.Intents) == 0 {
				t.Fatalf("expected reconcile_required with intent, got %s", det.Item.State)
			}
			badRev := tc.rev
			if tc.useBaseID {
				badRev = det.Item.BaseRevision
			}
			unknownIntent := det.Intents[len(det.Intents)-1]
			_, err := env.svc.ResolveIntent(t.Context(), it.ID, unknownIntent.ID, uuid.NewV4().String(), store.ResolveMergeTrainIntentInput{
				Actor:           domain.RequestOwner,
				ExpectedVersion: unknownIntent.Version,
				Resolution:      domain.RevisionDeliveryResolveConfirmSucceeded,
				Reason:          "attempt invalid merged revision",
				MergedRevision:  badRev,
			})
			if err == nil {
				t.Fatalf("expected ResolveIntent to reject %s (%q)", tc.name, badRev)
			}
		})
	}
}

func TestMergeTrainReopenedClosedMROmittedHeadPreservesPublishReceipt(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Reopened MR candidate", "reopen.txt", "v1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // opens MR
	detOpen := mustShowItem(t, env.svc, it.ID)

	// External close -> needs_decision/mr_closed_unmerged, then owner authorizes reopen_mr.
	env.recipient.mu.Lock()
	env.recipient.mrsByID[detOpen.Item.MRID].state = domain.MergeTrainMRStateClosed
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1) // -> needs_decision/mr_closed_unmerged
	detClosed := mustShowItem(t, env.svc, it.ID)
	if _, err := env.svc.DecideItem(t.Context(), it.ID, uuid.NewV4().String(), store.DecideMergeTrainItemInput{
		Actor: domain.RequestOwner, ExpectedVersion: detClosed.Item.Version,
		Action: domain.MergeTrainDecisionReopenMR, Reason: "reopen after accidental close",
	}); err != nil {
		t.Fatalf("decide reopen_mr: %v", err)
	}

	// Publish branch with create_mr denied -> awaiting_manual_merge/create_mr_permission_missing.
	env.setPermissions(env.projectID, 1, true, false, false)
	mustTickN(t, env.svc, 1)
	detWait := mustShowItem(t, env.svc, it.ID)
	if detWait.Item.State != domain.MergeTrainStateAwaitingManualMerge || detWait.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("expected awaiting_manual_merge/create_mr_permission_missing, got %s/%s", detWait.Item.State, detWait.Item.WaitReason)
	}

	// Revoke publish_branch, grant create_mr+merge, and return closed MR with omitted HeadRevision
	// on the 2nd inspection (pre-publish check) — must stay inconclusive, preserving publish receipt.
	env.setPermissions(env.projectID, 2, false, true, true)
	var calls int
	env.recipient.mu.Lock()
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
	env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID != it.ID {
			return app.MergeTrainMRObservation{}, false, nil
		}
		calls++
		if calls == 2 {
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detWait.Item.MRID, MRIID: detWait.Item.MRIID, MRURL: detWait.Item.MRURL,
				MRState: domain.MergeTrainMRStateClosed, BaseRevision: detWait.Item.BaseRevision, HeadRevision: "",
			}, true, nil
		}
		return app.MergeTrainMRObservation{}, false, nil
	}
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 1)
	detStillWait := mustShowItem(t, env.svc, it.ID)
	if detStillWait.Item.State != domain.MergeTrainStateAwaitingManualMerge || detStillWait.Item.WaitReason != domain.MergeTrainReasonCreateMRPermissionMiss {
		t.Fatalf("omitted head on reopened closed MR must stay inconclusive, got %s/%s (block=%s)",
			detStillWait.Item.State, detStillWait.Item.WaitReason, detStillWait.Item.BlockReason)
	}
	mustTickN(t, env.svc, 2)
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateMerged {
		t.Fatalf("expected reopened MR to merge on next consistent tick using preserved publish receipt, got %s", got)
	}
}

func TestMergeTrainReconcileKeepsFencedOnTargetHeadAlreadyAtCandidateAndContradictoryBranchAbsence(t *testing.T) {
	t.Run("merge_mr_open_with_target_head_equal_candidate_stays_fenced", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.dropAfterMergeMR = true

		req := env.createClosedReq(env.projectID, "FF merge lost response", "ff.txt", "ff\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 2) // fences merge_mr in unknown / reconcile_required
		det := mustShowItem(t, env.svc, it.ID)
		if det.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", det.Item.State)
		}

		// Stale recipient reports MR still open with empty merged_revision, while
		// TargetHead moved (either to candidate, a non-FF merge commit, or whitespace/unknown).
		for _, badTarget := range []string{det.Item.AssembledRevision, strings.Repeat("c", 40), "   "} {
			th := badTarget
			env.recipient.mu.Lock()
			env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
				if req.ItemID != it.ID {
					return app.MergeTrainMRObservation{}, false, nil
				}
				return app.MergeTrainMRObservation{
					Exists: true, MRID: det.Item.MRID, MRIID: det.Item.MRIID, MRURL: det.Item.MRURL,
					MRState: domain.MergeTrainMRStateOpen, BaseRevision: det.Item.BaseRevision,
					HeadRevision: det.Item.AssembledRevision, TargetHead: th,
					CandidateGen: det.Item.CandidateGen, ApprovalVersion: det.Item.ApprovalVersion,
				}, true, nil
			}
			env.recipient.mu.Unlock()

			if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
				t.Fatalf("expected ReconcileItem to keep merge_mr fenced when open MR has TargetHead=%q (not ExpectedBaseRevision)", th)
			}
			if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
				t.Fatalf("expected item to remain reconcile_required, got %s", got)
			}
		}

		// Merged MR observation whose TargetHead is still equal to pre-merge BaseRevision
		// must also stay fenced and never mark the item merged.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: det.Item.MRID, MRIID: det.Item.MRIID, MRURL: det.Item.MRURL,
				MRState: domain.MergeTrainMRStateMerged, BaseRevision: det.Item.BaseRevision,
				HeadRevision: det.Item.AssembledRevision, MergedRevision: det.Item.AssembledRevision,
				TargetHead:   det.Item.BaseRevision,
				CandidateGen: det.Item.CandidateGen, ApprovalVersion: det.Item.ApprovalVersion,
			}, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to keep merge_mr fenced when merged MR reports TargetHead == BaseRevision")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected item to remain reconcile_required, got %s", got)
		}
	})

	t.Run("ordinary_merged_observation_with_target_head_at_base_defers", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req1 := env.createClosedReq(env.projectID, "Task 1", "t1.txt", "1\n")
		req2 := env.createClosedReq(env.projectID, "Task 2 dep", "t2.txt", "2\n")
		it1 := env.enqueueItem(env.projectID, req1)
		it2 := env.enqueueItem(env.projectID, req2, it1.ID)

		mustTickN(t, env.svc, 1) // opens MR for it1
		det1 := mustShowItem(t, env.svc, it1.ID)

		// Recipient reports matching merged MR while TargetHead is still at BaseRevision.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it1.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: det1.Item.MRID, MRIID: det1.Item.MRIID, MRURL: det1.Item.MRURL,
				MRState: domain.MergeTrainMRStateMerged, BaseRevision: det1.Item.BaseRevision,
				HeadRevision: det1.Item.AssembledRevision, MergedRevision: det1.Item.AssembledRevision,
				TargetHead:   det1.Item.BaseRevision,
				CandidateGen: det1.Item.CandidateGen, ApprovalVersion: det1.Item.ApprovalVersion,
			}, true, nil
		}
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 1)
		if got := mustShowItem(t, env.svc, it1.ID).Item.State; got != domain.MergeTrainStateMROpenCIPending {
			t.Fatalf("expected ordinary merged observation with TargetHead==BaseRevision deferred in mr_open_ci_pending, got %s", got)
		}
		if got := mustShowItem(t, env.svc, it2.ID).Item.State; got != domain.MergeTrainStateWaitingDependency {
			t.Fatalf("dependent item must remain waiting_dependency, got %s", got)
		}
	})

	t.Run("publish_branch_contradictory_absence_with_nonempty_head_stays_fenced", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.dropAfterPublishBranch = true

		req := env.createClosedReq(env.projectID, "Lost publish response", "pb.txt", "pb\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // fences publish_branch in unknown / reconcile_required
		det := mustShowItem(t, env.svc, it.ID)
		if det.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", det.Item.State)
		}

		env.recipient.mu.Lock()
		env.recipient.inspectBranchOverride = func(string, string) (string, bool, error) {
			return det.Item.AssembledRevision, false, nil // contradictory exists=false with non-empty head
		}
		env.recipient.mu.Unlock()

		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to keep publish_branch fenced on contradictory exists=false with non-empty head")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected item to remain reconcile_required, got %s", got)
		}
	})
}

func TestMergeTrainTargetHeadWhitespaceAndBlankReadsPreserveVerification(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Whitespace target head", "ws.txt", "ws\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // opens MR (candidate_gen=1)
	det1 := mustShowItem(t, env.svc, it.ID)

	// 1) Whitespace-padded BaseRevision on open MR must NOT trigger false base_drifted.
	// 2) Whitespace-only TargetHead with blank ReadTargetHead fallback must stay inconclusive.
	for _, tc := range []struct {
		obsHead  string
		fallback string
	}{
		{"  " + det1.Item.BaseRevision + "\n", ""},
		{"   ", "  \n"},
	} {
		oHead, fHead := tc.obsHead, tc.fallback
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: det1.Item.MRID, MRIID: det1.Item.MRIID, MRURL: det1.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: det1.Item.BaseRevision,
				HeadRevision: det1.Item.AssembledRevision, TargetHead: oHead,
				CIStatus: domain.MergeTrainCIPending, CIBaseRevision: det1.Item.BaseRevision,
				CIHeadRevision: det1.Item.AssembledRevision, CICandidateGen: det1.Item.CandidateGen,
				CIApprovalVersion: det1.Item.ApprovalVersion, CandidateGen: det1.Item.CandidateGen,
				ApprovalVersion: det1.Item.ApprovalVersion,
			}, true, nil
		}
		env.recipient.readTargetHeadOverride = func(string, string) (string, bool, error) {
			return fHead, true, nil
		}
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 1)
		after := mustShowItem(t, env.svc, it.ID)
		if after.Item.State != domain.MergeTrainStateMROpenCIPending || after.Item.CandidateGen != det1.Item.CandidateGen || !after.Item.ChecksPassed {
			t.Fatalf("expected verification preserved without false drift (obs=%q fallback=%q), got state=%s gen=%d checks=%v",
				oHead, fHead, after.Item.State, after.Item.CandidateGen, after.Item.ChecksPassed)
		}
	}
}

func TestMergeTrainMergedObservationRejectsNullOrMalformedTargetHeadAndReconcileChecksRepoIdentity(t *testing.T) {
	t.Run("merged_observation_defers_on_null_or_malformed_target_head", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Null target head", "nt.txt", "nt\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1)
		det1 := mustShowItem(t, env.svc, it.ID)

		for _, badTH := range []string{strings.Repeat("0", 40), "not-a-sha", strings.Repeat("b", 64)} {
			th := badTH
			env.recipient.mu.Lock()
			env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
				if req.ItemID != it.ID {
					return app.MergeTrainMRObservation{}, false, nil
				}
				return app.MergeTrainMRObservation{
					Exists: true, MRID: det1.Item.MRID, MRIID: det1.Item.MRIID, MRURL: det1.Item.MRURL,
					MRState: domain.MergeTrainMRStateMerged, BaseRevision: det1.Item.BaseRevision,
					HeadRevision: det1.Item.AssembledRevision, MergedRevision: det1.Item.AssembledRevision,
					TargetHead:   th,
					CandidateGen: det1.Item.CandidateGen, ApprovalVersion: det1.Item.ApprovalVersion,
				}, true, nil
			}
			env.recipient.mu.Unlock()
			mustTickN(t, env.svc, 1)
			if got := mustShowItem(t, env.svc, it.ID).Item.State; got == domain.MergeTrainStateMerged {
				t.Fatalf("merged observation must not finalize with invalid TargetHead=%q", th)
			}
		}
	})

	t.Run("unknown_intent_reconcile_stays_fenced_when_repo_identity_changed", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.dropAfterPublishBranch = true

		req := env.createClosedReq(env.projectID, "Repo switched before reconcile", "rs.txt", "rs\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // fences publish_branch in unknown / reconcile_required
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", got)
		}

		// Point clone1's origin to a different bare repository AND have recipient report branch absent.
		otherBare := filepath.Join(env.tmp, "other-origin.git")
		mustMTGit(t, env.tmp, "init", "--bare", "--initial-branch=main", otherBare)
		mustMTGit(t, env.clone1, "remote", "set-url", "origin", otherBare)
		env.recipient.mu.Lock()
		env.recipient.inspectBranchOverride = func(string, string) (string, bool, error) {
			return "", false, nil // absent in replacement repo
		}
		env.recipient.mu.Unlock()

		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to refuse confirming absence after pinned repo identity changed")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected item to stay fenced in reconcile_required, got %s", got)
		}
	})
}

func TestMergeTrainNeedsReworkAndRetainedMRCheckPinnedRepoIdentityBeforeInspect(t *testing.T) {
	t.Run("needs_rework_blocks_on_repo_identity_change_without_calling_inspect", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Needs rework repo drift", "nrd.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // opens MR
		detOpen := mustShowItem(t, env.svc, it.ID)
		env.recipient.mu.Lock()
		env.recipient.mrsByID[detOpen.Item.MRID].ciStatus = domain.MergeTrainCIFailed
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1) // -> needs_rework

		// Switch origin to another bare repo and arm inspect override returning merged.
		otherBare := filepath.Join(env.tmp, "other-nrd.git")
		mustMTGit(t, env.tmp, "init", "--bare", "--initial-branch=main", otherBare)
		mustMTGit(t, env.clone1, "remote", "set-url", "origin", otherBare)

		var inspectCalled bool
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			inspectCalled = true
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRState: domain.MergeTrainMRStateMerged,
				BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				MergedRevision: detOpen.Item.AssembledRevision, TargetHead: detOpen.Item.AssembledRevision,
				CandidateGen: detOpen.Item.CandidateGen, ApprovalVersion: detOpen.Item.ApprovalVersion,
			}, true, nil
		}
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 1)
		if inspectCalled {
			t.Fatal("expected InspectMR not called after pinned repo identity changed")
		}
		detAfter := mustShowItem(t, env.svc, it.ID)
		if detAfter.Item.State != domain.MergeTrainStateNeedsDecision || detAfter.Item.BlockReason != domain.MergeTrainReasonRepoIdentityChanged {
			t.Fatalf("expected needs_decision/repo_identity_changed, got %s/%s", detAfter.Item.State, detAfter.Item.BlockReason)
		}
	})

	t.Run("needs_decision_does_not_rewrite_or_inspect_after_repo_identity_change", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Needs decision repo drift", "ndd.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // opens MR
		detOpen := mustShowItem(t, env.svc, it.ID)
		env.recipient.mu.Lock()
		env.recipient.mrsByID[detOpen.Item.MRID].state = domain.MergeTrainMRStateClosed
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1) // -> needs_decision/mr_closed_unmerged
		detDec := mustShowItem(t, env.svc, it.ID)

		otherBare := filepath.Join(env.tmp, "other-ndd.git")
		mustMTGit(t, env.tmp, "init", "--bare", "--initial-branch=main", otherBare)
		mustMTGit(t, env.clone1, "remote", "set-url", "origin", otherBare)

		var inspectCalled bool
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			inspectCalled = true
			return app.MergeTrainMRObservation{}, false, nil
		}
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 2)
		if inspectCalled {
			t.Fatal("expected InspectMR not called for needs_decision item after repo identity change")
		}
		detAfter := mustShowItem(t, env.svc, it.ID)
		if detAfter.Item.Version != detDec.Item.Version || detAfter.Item.BlockReason != domain.MergeTrainReasonMRClosedUnmerged {
			t.Fatalf("expected needs_decision item untouched without repeated rewrites: before v=%d after v=%d reason=%s",
				detDec.Item.Version, detAfter.Item.Version, detAfter.Item.BlockReason)
		}
	})
}

func TestMergeTrainInvalidTargetHeadAndPostVerifyBlankPreserveVerificationAndReview(t *testing.T) {
	t.Run("invalid_target_heads_do_not_trigger_false_base_drift", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Invalid target head", "ith.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1)
		det1 := mustShowItem(t, env.svc, it.ID)

		for _, badTH := range []string{strings.Repeat("0", 40), "not-a-sha", strings.Repeat("d", 64)} {
			th := badTH
			env.recipient.mu.Lock()
			env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
				if req.ItemID != it.ID {
					return app.MergeTrainMRObservation{}, false, nil
				}
				return app.MergeTrainMRObservation{
					Exists: true, MRID: det1.Item.MRID, MRIID: det1.Item.MRIID, MRURL: det1.Item.MRURL,
					MRState: domain.MergeTrainMRStateOpen, BaseRevision: det1.Item.BaseRevision,
					HeadRevision: det1.Item.AssembledRevision, TargetHead: th,
					CIStatus: domain.MergeTrainCIPending, CIBaseRevision: det1.Item.BaseRevision,
					CIHeadRevision: det1.Item.AssembledRevision, CICandidateGen: det1.Item.CandidateGen,
					CIApprovalVersion: det1.Item.ApprovalVersion, CandidateGen: det1.Item.CandidateGen,
					ApprovalVersion: det1.Item.ApprovalVersion,
				}, true, nil
			}
			env.recipient.readTargetHeadOverride = func(string, string) (string, bool, error) {
				return th, true, nil
			}
			env.recipient.mu.Unlock()

			mustTickN(t, env.svc, 1)
			after := mustShowItem(t, env.svc, it.ID)
			if after.Item.State != domain.MergeTrainStateMROpenCIPending || after.Item.CandidateGen != det1.Item.CandidateGen || !after.Item.ChecksPassed {
				t.Fatalf("invalid target head %q must not falsely invalidate candidate, got state=%s gen=%d checks=%v",
					th, after.Item.State, after.Item.CandidateGen, after.Item.ChecksPassed)
			}
		}
	})

	t.Run("blank_post_verification_target_read_preserves_review_round", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
		env.svc.SetRetryBackoffBase(250 * time.Millisecond)
		env.setPermissions(env.projectID, 0, true, true, true)

		req := env.createClosedReq(env.projectID, "Post-verify blank target", "pvb.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)

		var blankOnce bool
		var targetReadsWhileBackedOff int
		env.reviews.fn = func(req app.MergeTrainReviewRequest) (app.DeliveryUnitReviewOutcome, error) {
			if !blankOnce {
				blankOnce = true
				env.recipient.mu.Lock()
				env.recipient.readTargetHeadOverride = func(string, string) (string, bool, error) {
					targetReadsWhileBackedOff++
					return "   \n", true, nil
				}
				env.recipient.mu.Unlock()
			}
			return app.DeliveryUnitReviewOutcome{Passed: true, ReviewRef: "rev-" + req.ItemID}, nil
		}

		mustTickN(t, env.svc, 1)
		detAfterBlank := mustShowItem(t, env.svc, it.ID)
		if detAfterBlank.Item.State != domain.MergeTrainStateAwaitingManualMerge ||
			!detAfterBlank.Item.ChecksPassed || !detAfterBlank.Item.ReviewPassed || detAfterBlank.Item.CandidateGen != 1 {
			t.Fatalf("expected checks+review preserved in awaiting_manual_merge on blank post-verify read, got state=%s checks=%v review=%v gen=%d",
				detAfterBlank.Item.State, detAfterBlank.Item.ChecksPassed, detAfterBlank.Item.ReviewPassed, detAfterBlank.Item.CandidateGen)
		}

		// Immediate tick during backoff must NOT repeat the failing target read.
		readsBefore := targetReadsWhileBackedOff
		mustTickN(t, env.svc, 1)
		if targetReadsWhileBackedOff != readsBefore {
			t.Fatalf("expected retry backoff to delay repeated freshness read: reads %d -> %d", readsBefore, targetReadsWhileBackedOff)
		}

		// Wait for backoff to expire and clear blank override -> publishes & merges WITHOUT a 2nd revmux round!
		time.Sleep(280 * time.Millisecond)
		env.recipient.mu.Lock()
		env.recipient.readTargetHeadOverride = nil
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 3)

		detMerged := mustShowItem(t, env.svc, it.ID)
		if detMerged.Item.State != domain.MergeTrainStateMerged || detMerged.Item.CandidateGen != 1 {
			t.Fatalf("expected merged on same generation without re-verification, got state=%s gen=%d", detMerged.Item.State, detMerged.Item.CandidateGen)
		}
		env.reviews.mu.Lock()
		revCalls := env.reviews.calls
		env.reviews.mu.Unlock()
		if revCalls != 1 {
			t.Fatalf("expected exactly 1 revmux review call (no discarded round), got %d", revCalls)
		}
	})
}

func TestMergeTrainObservationRejectsReplacedProjectRoot(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Root replaced during observation", "rr.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // opens MR
	det := mustShowItem(t, env.svc, it.ID)

	// Switch registered project root_path to another directory via EditProject.
	otherRoot := filepath.Join(env.tmp, "replacement-root")
	if err := os.MkdirAll(otherRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	snap, err := env.store.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var projVer int64
	for _, p := range snap.Projects {
		if p.ID == env.projectID {
			projVer = p.Version
			break
		}
	}
	if _, err := app.New(env.store).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v3/projects/"+env.projectID, app.Command{
		Action: app.EditProject, ProjectID: env.projectID, RootPath: &otherRoot, ExpectedVersion: projVer,
	}); err != nil {
		t.Fatalf("edit project root_path: %v", err)
	}

	// Both RecordMergeTrainObservation and InvalidateMergeTrainCandidate must reject
	// mutations after root_path diverged from the pinned source_project_root.
	if _, err := env.store.RecordMergeTrainObservation(t.Context(), it.ID, store.RecordMergeTrainObservationInput{
		ExpectedVersion: det.Item.Version, ExpectedRequestID: det.Item.CurrentRequestID,
		ExpectedApprovalVersion: det.Item.ApprovalVersion, CandidateGen: det.Item.CandidateGen,
		BaseRevision: det.Item.BaseRevision, HeadRevision: det.Item.AssembledRevision,
		MRState: domain.MergeTrainMRStateMerged, MergedRevision: det.Item.AssembledRevision,
		NextState: domain.MergeTrainStateMerged,
	}); err == nil {
		t.Fatal("expected RecordMergeTrainObservation to reject after project root_path changed")
	}
	if _, err := env.store.InvalidateMergeTrainCandidate(t.Context(), it.ID, det.Item.CandidateGen, domain.MergeTrainReasonBaseDrifted); err == nil {
		t.Fatal("expected InvalidateMergeTrainCandidate to reject after project root_path changed")
	}
}

func TestMergeTrainTransientPreflightAndUnappliedPublishPreserveReviewRound(t *testing.T) {
	t.Run("transient_preflight_inspect_error_on_replacement_preserves_review_round", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
		env.svc.SetRetryBackoffBase(25 * time.Millisecond)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req1 := env.createClosedReq(env.projectID, "Initial candidate", "tp.txt", "v1\n")
		it := env.enqueueItem(env.projectID, req1)
		mustTickN(t, env.svc, 1) // opens MR (review call #1, candidate_gen=1)
		detOpen := mustShowItem(t, env.svc, it.ID)

		env.recipient.mu.Lock()
		env.recipient.mrsByID[detOpen.Item.MRID].ciStatus = domain.MergeTrainCIFailed
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1) // -> needs_rework
		detRework := mustShowItem(t, env.svc, it.ID)

		reqFix := env.createClosedReq(env.projectID, "Fix candidate", "tp.txt", "v2\n")
		if _, err := env.svc.AttachFix(t.Context(), it.ID, uuid.NewV4().String(), store.AttachMergeTrainFixInput{
			Actor: domain.RequestOwner, ExpectedVersion: detRework.Item.Version, RequestID: reqFix,
		}); err != nil {
			t.Fatalf("attach fix: %v", err)
		}

		// Right after replacement review passes (call #2), inject a transient InspectMR error
		// in checkExistingMRBeforePublishLocked while item is in state='publishing'.
		env.reviews.fn = func(req app.MergeTrainReviewRequest) (app.DeliveryUnitReviewOutcome, error) {
			env.recipient.mu.Lock()
			env.recipient.inspectMROverride = func(app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
				return app.MergeTrainMRObservation{}, true, errors.New("transient inspect timeout")
			}
			env.recipient.mu.Unlock()
			return app.DeliveryUnitReviewOutcome{Passed: true, ReviewRef: "rev-" + req.ItemID}, nil
		}

		mustTickN(t, env.svc, 1)
		detDeferred := mustShowItem(t, env.svc, it.ID)
		if detDeferred.Item.State != domain.MergeTrainStateAwaitingManualMerge ||
			!detDeferred.Item.ChecksPassed || !detDeferred.Item.ReviewPassed || detDeferred.Item.CandidateGen != 2 {
			t.Fatalf("expected verified replacement preserved in awaiting_manual_merge gen=2, got state=%s checks=%v review=%v gen=%d",
				detDeferred.Item.State, detDeferred.Item.ChecksPassed, detDeferred.Item.ReviewPassed, detDeferred.Item.CandidateGen)
		}

		// Wait for backoff to expire, clear transient error -> resumes publication and merges on gen=2 WITHOUT a 3rd revmux call!
		time.Sleep(35 * time.Millisecond)
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = nil
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 3)

		detMerged := mustShowItem(t, env.svc, it.ID)
		if detMerged.Item.State != domain.MergeTrainStateMerged || detMerged.Item.CandidateGen != 2 {
			t.Fatalf("expected merged on gen=2, got state=%s gen=%d", detMerged.Item.State, detMerged.Item.CandidateGen)
		}
		env.reviews.mu.Lock()
		revCalls := env.reviews.calls
		env.reviews.mu.Unlock()
		if revCalls != 2 {
			t.Fatalf("expected exactly 2 review calls total (1 initial + 1 replacement), got %d", revCalls)
		}
	})

	t.Run("confirmed_not_applied_publish_branch_preserves_review_round", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.dropAfterPublishBranch = true

		req := env.createClosedReq(env.projectID, "Unapplied publish preserves review", "up.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // passes checks+review (call #1), fences publish_branch
		detFenced := mustShowItem(t, env.svc, it.ID)
		if detFenced.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", detFenced.Item.State)
		}

		// Simulate crash before actual push: branch is absent on remote.
		env.recipient.mu.Lock()
		env.recipient.dropAfterPublishBranch = false
		env.recipient.inspectBranchOverride = func(string, string) (string, bool, error) {
			return "", false, nil
		}
		env.recipient.mu.Unlock()

		recDet, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String())
		if err != nil {
			t.Fatalf("reconcile unapplied publish: %v", err)
		}
		if recDet.Item.State != domain.MergeTrainStateAwaitingManualMerge ||
			recDet.Item.WaitReason != domain.MergeTrainReasonPublishPermissionMissing ||
			!recDet.Item.ChecksPassed || !recDet.Item.ReviewPassed || recDet.Item.CandidateGen != 1 {
			t.Fatalf("expected confirmed not_applied publish to preserve verified gen=1 in awaiting_manual_merge, got state=%s wait=%s checks=%v review=%v gen=%d",
				recDet.Item.State, recDet.Item.WaitReason, recDet.Item.ChecksPassed, recDet.Item.ReviewPassed, recDet.Item.CandidateGen)
		}

		// Clear inspectBranchOverride -> next ticks push with fresh retry key and merge WITHOUT spending a 2nd review round!
		env.recipient.mu.Lock()
		env.recipient.inspectBranchOverride = nil
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 3)

		detMerged := mustShowItem(t, env.svc, it.ID)
		if detMerged.Item.State != domain.MergeTrainStateMerged || detMerged.Item.CandidateGen != 1 {
			t.Fatalf("expected merged on gen=1 after unapplied publish recovery, got state=%s gen=%d", detMerged.Item.State, detMerged.Item.CandidateGen)
		}
		env.reviews.mu.Lock()
		revCalls := env.reviews.calls
		env.reviews.mu.Unlock()
		if revCalls != 1 {
			t.Fatalf("expected exactly 1 revmux review call (preserved across unapplied publish), got %d", revCalls)
		}
	})
}

func TestMergeTrainStartupRecoveryPreservesVerifiedPublishingWithoutIntent(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)

	req := env.createClosedReq(env.projectID, "Interrupted right before publish intent", "rpi.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	cand, err := env.store.ClaimMergeTrainCandidateWithOptions(t.Context(), it.RepoQueueKey, it.TargetBranch, nil, store.MergeTrainClaimSkip{})
	if err != nil || cand == nil {
		t.Fatalf("claim: cand=%v err=%v", cand, err)
	}
	baseRev := mustMTGit(t, env.clone1, "rev-parse", "main")
	// Assemble real commit onto delivery branch so freshness recheck passes on resume.
	mustMTGit(t, env.clone1, "checkout", "-B", it.DeliveryBranch, baseRev)
	if err := os.WriteFile(filepath.Join(env.clone1, "rpi-assembled.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustMTGit(t, env.clone1, "add", "rpi-assembled.txt")
	mustMTGit(t, env.clone1, "commit", "-m", "assembled")
	asmRev := mustMTGit(t, env.clone1, "rev-parse", "HEAD")
	mustMTGit(t, env.clone1, "checkout", "main")

	if _, err := env.store.RecordMergeTrainAssembled(t.Context(), it.ID, cand.AttemptID, cand.CandidateGen, baseRev, asmRev, asmRev); err != nil {
		t.Fatalf("record assembled: %v", err)
	}
	if _, err := env.store.RecordMergeTrainVerification(t.Context(), it.ID, store.RecordMergeTrainVerificationInput{
		CandidateGen: cand.CandidateGen, AttemptID: cand.AttemptID,
		ChecksPassed: true, ChecksSummary: "ok",
		ReviewRan: true, ReviewPassed: true, ReviewRef: "rev-1",
		HasTarget: true,
	}); err != nil {
		t.Fatalf("record verification: %v", err)
	}
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStatePublishing {
		t.Fatalf("expected publishing before recovery, got %s", got)
	}

	// Startup recovery (RecoverMergeTrain) must preserve verified candidate in
	// awaiting_manual_merge/publish_permission_missing rather than requeuing.
	if err := env.store.RecoverMergeTrain(t.Context()); err != nil {
		t.Fatalf("RecoverMergeTrain: %v", err)
	}
	detRec := mustShowItem(t, env.svc, it.ID)
	if detRec.Item.State != domain.MergeTrainStateAwaitingManualMerge ||
		detRec.Item.WaitReason != domain.MergeTrainReasonPublishPermissionMissing ||
		!detRec.Item.ChecksPassed || !detRec.Item.ReviewPassed || detRec.Item.CandidateGen != 1 {
		t.Fatalf("expected startup recovery to preserve verified publishing in awaiting_manual_merge, got state=%s wait=%s checks=%v review=%v gen=%d",
			detRec.Item.State, detRec.Item.WaitReason, detRec.Item.ChecksPassed, detRec.Item.ReviewPassed, detRec.Item.CandidateGen)
	}

	// Subsequent ticks resume publication and merge WITHOUT running revmux again!
	mustTickN(t, env.svc, 3)
	detMerged := mustShowItem(t, env.svc, it.ID)
	if detMerged.Item.State != domain.MergeTrainStateMerged || detMerged.Item.CandidateGen != 1 {
		t.Fatalf("expected merged on gen=1 without re-verification, got state=%s gen=%d", detMerged.Item.State, detMerged.Item.CandidateGen)
	}
	env.reviews.mu.Lock()
	revCalls := env.reviews.calls
	env.reviews.mu.Unlock()
	if revCalls != 0 {
		t.Fatalf("expected 0 additional revmux review calls after startup recovery, got %d", revCalls)
	}
}

func TestMergeTrainLocalOnlyObservationDetectsProjectRootChangeWithoutStarvingQueue(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, false) // target == nil (local-only mode)
	req1 := env.createClosedReq(env.projectID, "Local item 1", "l1.txt", "1\n")
	it1 := env.enqueueItem(env.projectID, req1)
	mustTickN(t, env.svc, 1) // locally verified -> awaiting_manual_merge/external_delivery_disabled
	if got := mustShowItem(t, env.svc, it1.ID).Item.State; got != domain.MergeTrainStateAwaitingManualMerge {
		t.Fatalf("expected awaiting_manual_merge in local-only mode, got %s", got)
	}

	// Move project1 root_path to a replacement directory.
	otherRoot := filepath.Join(env.tmp, "local-replacement-root")
	if err := os.MkdirAll(otherRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	snap, err := env.store.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var projVer int64
	for _, p := range snap.Projects {
		if p.ID == env.projectID {
			projVer = p.Version
			break
		}
	}
	if _, err := app.New(env.store).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v3/projects/"+env.projectID, app.Command{
		Action: app.EditProject, ProjectID: env.projectID, RootPath: &otherRoot, ExpectedVersion: projVer,
	}); err != nil {
		t.Fatalf("edit project root: %v", err)
	}

	// Enqueue an unrelated item on project2 sharing the same queue: TickAll must
	// transition it1 to needs_decision/repo_identity_changed and still advance it2!
	req2 := env.createClosedReq(env.project2ID, "Local item 2 unaffected", "l2.txt", "2\n")
	it2 := env.enqueueItem(env.project2ID, req2)
	mustTickN(t, env.svc, 1)

	det1 := mustShowItem(t, env.svc, it1.ID)
	det2 := mustShowItem(t, env.svc, it2.ID)
	if det1.Item.State != domain.MergeTrainStateNeedsDecision || det1.Item.BlockReason != domain.MergeTrainReasonRepoIdentityChanged {
		t.Fatalf("expected local-only item 1 fenced in needs_decision/repo_identity_changed, got %s/%s", det1.Item.State, det1.Item.BlockReason)
	}
	if det2.Item.State != domain.MergeTrainStateAwaitingManualMerge || !det2.Item.ChecksPassed {
		t.Fatalf("expected unrelated clone item 2 to advance and verify locally, got %s checks=%v", det2.Item.State, det2.Item.ChecksPassed)
	}
}

func TestMergeTrainLocalOnlyDetectsRootChangeOnQueuedItemBeforeClaim(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, false) // target == nil
	req := env.createClosedReq(env.projectID, "Queued local item before root change", "ql.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	if it.State != domain.MergeTrainStateQueued {
		t.Fatalf("expected queued, got %s", it.State)
	}

	otherRoot := filepath.Join(env.tmp, "local-queued-replacement-root")
	if err := os.MkdirAll(otherRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	snap, err := env.store.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var projVer int64
	for _, p := range snap.Projects {
		if p.ID == env.projectID {
			projVer = p.Version
			break
		}
	}
	if _, err := app.New(env.store).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v3/projects/"+env.projectID, app.Command{
		Action: app.EditProject, ProjectID: env.projectID, RootPath: &otherRoot, ExpectedVersion: projVer,
	}); err != nil {
		t.Fatalf("edit project root: %v", err)
	}

	mustTickN(t, env.svc, 1)
	det := mustShowItem(t, env.svc, it.ID)
	if det.Item.State != domain.MergeTrainStateNeedsDecision || det.Item.BlockReason != domain.MergeTrainReasonRepoIdentityChanged {
		t.Fatalf("expected queued local-only item fenced in needs_decision/repo_identity_changed, got %s/%s", det.Item.State, det.Item.BlockReason)
	}
}

func TestMergeTrainMalformedHeadRevisionDefersAndBackedOffUnpublishedAllowsIndependentClaim(t *testing.T) {
	t.Run("malformed_head_revision_on_open_mr_defers_preserving_verification", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeRevmux, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Malformed head open MR", "mho.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // opens MR (review call #1)
		detOpen := mustShowItem(t, env.svc, it.ID)

		for _, badHead := range []string{"   ", strings.Repeat("0", 40), "bad-head", strings.Repeat("e", 64)} {
			h := badHead
			env.recipient.mu.Lock()
			env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
				if req.ItemID != it.ID {
					return app.MergeTrainMRObservation{}, false, nil
				}
				return app.MergeTrainMRObservation{
					Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
					MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision,
					HeadRevision: h, TargetHead: detOpen.Item.BaseRevision,
					CandidateGen: detOpen.Item.CandidateGen, ApprovalVersion: detOpen.Item.ApprovalVersion,
				}, true, nil
			}
			env.recipient.mu.Unlock()

			mustTickN(t, env.svc, 1)
			after := mustShowItem(t, env.svc, it.ID)
			if after.Item.State != domain.MergeTrainStateMROpenCIPending || !after.Item.ReviewPassed {
				t.Fatalf("malformed HeadRevision=%q must defer in mr_open_ci_pending preserving review, got %s/%s", h, after.Item.State, after.Item.BlockReason)
			}
		}

		// Once recipient returns consistent open MR with CI passed, item merges cleanly without extra review.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = nil
		env.recipient.mrsByID[detOpen.Item.MRID].ciStatus = domain.MergeTrainCIPassed
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 2)
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateMerged {
			t.Fatalf("expected clean merge after malformed head cleared, got %s", got)
		}
		env.reviews.mu.Lock()
		revCalls := env.reviews.calls
		env.reviews.mu.Unlock()
		if revCalls != 1 {
			t.Fatalf("expected 1 review call total, got %d", revCalls)
		}
	})

	t.Run("backed_off_unpublished_waiter_does_not_block_independent_item_in_same_clone", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.svc.SetRetryBackoffBase(5 * time.Second)
		env.setPermissions(env.projectID, 0, true, true, true)

		reqA := env.createClosedReq(env.projectID, "Unpublished backed-off A", "uba.txt", "a\n")
		reqB := env.createClosedReq(env.projectID, "Independent B in same clone", "ubb.txt", "b\n")
		itA := env.enqueueItem(env.projectID, reqA)
		itB := env.enqueueItem(env.projectID, reqB)

		// Force blank ReadTargetHead right after A's checks pass so A enters
		// awaiting_manual_merge/publish_permission_missing with active retry backoff
		// and NO published branch or MR.
		var blanked bool
		env.checks.defaultFn = func(req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
			if !blanked && req.UnitID == itA.ID {
				blanked = true
				env.recipient.mu.Lock()
				env.recipient.readTargetHeadOverride = func(string, string) (string, bool, error) {
					return "  \n", true, nil
				}
				env.recipient.mu.Unlock()
			}
			return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "ok"}, nil
		}

		mustTickN(t, env.svc, 1) // A verifies -> deferred into awaiting_manual_merge with backoff
		detA := mustShowItem(t, env.svc, itA.ID)
		if detA.Item.State != domain.MergeTrainStateAwaitingManualMerge || detA.Item.WaitReason != domain.MergeTrainReasonPublishPermissionMissing {
			t.Fatalf("expected A in awaiting_manual_merge/publish_permission_missing, got %s/%s", detA.Item.State, detA.Item.WaitReason)
		}

		// Clear target override for B while A is still backed off: B must be claimed and merge!
		env.recipient.mu.Lock()
		env.recipient.readTargetHeadOverride = nil
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 3)
		detB := mustShowItem(t, env.svc, itB.ID)
		if detB.Item.State != domain.MergeTrainStateMerged {
			t.Fatalf("independent item B in same clone must advance and merge while unpublished A is backed off, got %s", detB.Item.State)
		}
	})

	t.Run("upsert_reconcile_rejects_malformed_older_gen_revisions", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Upsert malformed reconcile", "umr.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // gen=1 opens MR
		detOpen := mustShowItem(t, env.svc, it.ID)

		// Drift target and drop response on gen=2 upsert_mr -> reconcile_required.
		env.pushExternalMainCommit("drift-umr.txt", "d\n")
		env.recipient.mu.Lock()
		env.recipient.dropAfterUpsertMR = true
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1)
		detFenced := mustShowItem(t, env.svc, it.ID)
		if detFenced.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", detFenced.Item.State)
		}

		// Older gen=1 observation carrying all-zero or wrong-format head/base must stay fenced.
		for _, tc := range []struct {
			base, head string
		}{
			{detOpen.Item.BaseRevision, strings.Repeat("0", 40)},
			{strings.Repeat("0", 40), detOpen.Item.AssembledRevision},
			{detOpen.Item.BaseRevision, strings.Repeat("a", 64)},
		} {
			bRev, hRev := tc.base, tc.head
			env.recipient.mu.Lock()
			env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
				if req.ItemID != it.ID {
					return app.MergeTrainMRObservation{}, false, nil
				}
				return app.MergeTrainMRObservation{
					Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
					MRState: domain.MergeTrainMRStateOpen, BaseRevision: bRev, HeadRevision: hRev,
					CandidateGen: 1, ApprovalVersion: detOpen.Item.ApprovalVersion,
				}, true, nil
			}
			env.recipient.mu.Unlock()
			if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
				t.Fatalf("expected ReconcileItem to stay fenced on malformed older-gen revisions base=%q head=%q", bRev, hRev)
			}
			if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
				t.Fatalf("expected item to stay reconcile_required, got %s", got)
			}
		}

		// Older gen=1 MR metadata paired with gen=2 CI evidence for the fenced generation
		// is contradictory and must also keep the intent fenced.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				CandidateGen: 1, ApprovalVersion: detOpen.Item.ApprovalVersion,
				CIStatus: domain.MergeTrainCIPending, CIBaseRevision: detFenced.Item.BaseRevision,
				CIHeadRevision: detFenced.Item.AssembledRevision, CICandidateGen: detFenced.Item.CandidateGen,
				CIApprovalVersion: detFenced.Item.ApprovalVersion,
			}, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to stay fenced when older-gen MR carries CI evidence for fenced generation")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected item to stay reconcile_required, got %s", got)
		}
	})
}

func TestMergeTrainUpsertReconcileRejectsConflictingApprovalCIWhenCommitReused(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Approval bump reused commit", "abr.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // gen=1, approval=1 opens MR
	detOpen := mustShowItem(t, env.svc, it.ID)

	// Bump approval_version to 2 (reusing same base+head commit!) and drop upsert response.
	if _, err := env.svc.BumpApproval(t.Context(), it.ID, uuid.NewV4().String(), store.BumpMergeTrainApprovalInput{
		Actor: domain.RequestOwner, ExpectedVersion: detOpen.Item.Version, ApprovalVersion: 2, Reason: "re-approve",
	}); err != nil {
		t.Fatalf("bump approval: %v", err)
	}
	env.recipient.mu.Lock()
	env.recipient.dropAfterUpsertMR = true
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1) // gen=2, approval=2 fenced in reconcile_required
	detFenced := mustShowItem(t, env.svc, it.ID)
	if detFenced.Item.State != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected reconcile_required, got %s", detFenced.Item.State)
	}

	// Older gen=1/approval=1 MR metadata paired with CI carrying approval=2 (with CICandidateGen omitted!)
	// must stay fenced even though both generations share the exact same Git head.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID != it.ID {
			return app.MergeTrainMRObservation{}, false, nil
		}
		return app.MergeTrainMRObservation{
			Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
			MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
			CandidateGen: 1, ApprovalVersion: 1,
			CIStatus: domain.MergeTrainCIPending, CIBaseRevision: detFenced.Item.BaseRevision,
			CIHeadRevision: detFenced.Item.AssembledRevision, CICandidateGen: 0, CIApprovalVersion: 2,
		}, true, nil
	}
	env.recipient.mu.Unlock()
	if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
		t.Fatal("expected ReconcileItem to stay fenced when CI carries approval=2 despite older MR metadata and reused head")
	}
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected item to stay reconcile_required, got %s", got)
	}

	// Same approval-bump scenario: conflicting approval/generation observations must stay fenced.
	for _, tc := range []struct {
		name string
		obs  app.MergeTrainMRObservation
	}{
		{
			name: "older_gen_with_bumped_approval",
			obs: app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				CandidateGen: 1, ApprovalVersion: 2,
				CIStatus: domain.MergeTrainCIPending, CICandidateGen: 0, CIApprovalVersion: 2,
			},
		},
		{
			name: "older_gen_with_future_approval",
			obs: app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				CandidateGen: 1, ApprovalVersion: 3,
				CIStatus: domain.MergeTrainCIPending, CICandidateGen: 0, CIApprovalVersion: 3,
			},
		},
		{
			name: "fenced_gen_with_older_approval",
			obs: app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detFenced.Item.BaseRevision, HeadRevision: detFenced.Item.AssembledRevision,
				CandidateGen: 2, ApprovalVersion: 1,
				CIStatus: domain.MergeTrainCIPending, CICandidateGen: 2, CIApprovalVersion: 0,
			},
		},
	} {
		obs := tc.obs
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return obs, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatalf("%s: expected ReconcileItem to stay fenced", tc.name)
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("%s: expected item to stay reconcile_required, got %s", tc.name, got)
		}
	}

	// Coherent prior gen=1/approval=1 MR with matching CI confirms non-application cleanly.
	env.recipient.mu.Lock()
	env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if req.ItemID != it.ID {
			return app.MergeTrainMRObservation{}, false, nil
		}
		return app.MergeTrainMRObservation{
			Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
			MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
			CandidateGen: 1, ApprovalVersion: 1,
			CIStatus: domain.MergeTrainCIPending, CIBaseRevision: detOpen.Item.BaseRevision,
			CIHeadRevision: detOpen.Item.AssembledRevision, CICandidateGen: 1, CIApprovalVersion: 1,
		}, true, nil
	}
	env.recipient.mu.Unlock()
	recDet, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String())
	if err != nil {
		t.Fatalf("expected coherent prior MR observation to confirm_not_applied, got err=%v", err)
	}
	if recDet.Item.State != domain.MergeTrainStateAwaitingManualMerge {
		t.Fatalf("expected awaiting_manual_merge preserving verified gen after confirm_not_applied, got %s", recDet.Item.State)
	}
	if len(recDet.Intents) == 0 || recDet.Intents[len(recDet.Intents)-1].Resolution != domain.RevisionDeliveryResolveConfirmNotApplied {
		t.Fatalf("expected latest intent resolved as confirm_not_applied, got %+v", recDet.Intents)
	}
}

func TestMergeTrainUpsertReconcileRejectsUpdatedRevisionsOrConflictingCIBase(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Upsert rebase reconcile guard", "urr.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // gen=1 opens MR on (B1, H1)
	detOpen := mustShowItem(t, env.svc, it.ID)

	env.pushExternalMainCommit("drift-urr.txt", "d\n")
	env.recipient.mu.Lock()
	env.recipient.dropAfterUpsertMR = true
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1) // gen=2 fenced on (B2, H2)
	detFenced := mustShowItem(t, env.svc, it.ID)
	if detFenced.Item.State != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected reconcile_required, got %s", detFenced.Item.State)
	}

	for _, tc := range []struct {
		name string
		obs  app.MergeTrainMRObservation
	}{
		{
			name: "stale_gen_with_updated_revisions",
			obs: app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detFenced.Item.BaseRevision, HeadRevision: detFenced.Item.AssembledRevision,
				CandidateGen: 1, ApprovalVersion: 1,
			},
		},
		{
			name: "prior_revisions_with_conflicting_ci_base_and_empty_ci_head",
			obs: app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				CandidateGen: 1, ApprovalVersion: 1,
				CIStatus: domain.MergeTrainCIPending, CIBaseRevision: detFenced.Item.BaseRevision,
			},
		},
	} {
		obs := tc.obs
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return obs, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatalf("%s: expected ReconcileItem to stay fenced", tc.name)
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("%s: expected item to stay reconcile_required, got %s", tc.name, got)
		}
	}
}

func TestMergeTrainUpsertReconcileRejectsLowerCIApprovalAndClosedToOpenReopen(t *testing.T) {
	t.Run("lower_ci_approval_for_prior_gen_stays_fenced", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Approval 2->3 lower CI guard", "lci.txt", "1\n")
		res, err := env.svc.EnqueueItem(t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainItemInput{
			Actor: domain.RequestOwner, ProjectID: env.projectID, RequestID: req, ApprovalVersion: 2,
		})
		if err != nil {
			t.Fatalf("enqueue with approval=2: %v", err)
		}
		var enqDet domain.MergeTrainItemDetail
		if err := json.Unmarshal(res.Body, &enqDet); err != nil {
			t.Fatal(err)
		}
		it := enqDet.Item
		mustTickN(t, env.svc, 1) // gen=1, approval=2 opens MR
		detOpen := mustShowItem(t, env.svc, it.ID)

		if _, err := env.svc.BumpApproval(t.Context(), it.ID, uuid.NewV4().String(), store.BumpMergeTrainApprovalInput{
			Actor: domain.RequestOwner, ExpectedVersion: detOpen.Item.Version, ApprovalVersion: 3, Reason: "bump to 3",
		}); err != nil {
			t.Fatalf("bump approval to 3: %v", err)
		}
		env.recipient.mu.Lock()
		env.recipient.dropAfterUpsertMR = true
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1) // gen=2, approval=3 fenced in reconcile_required

		// Prior gen=1/approval=2 MR paired with conflicting lower CIApprovalVersion=1 must stay fenced.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				CandidateGen: 1, ApprovalVersion: 2,
				CIStatus: domain.MergeTrainCIPending, CIBaseRevision: detOpen.Item.BaseRevision,
				CIHeadRevision: detOpen.Item.AssembledRevision, CICandidateGen: 1, CIApprovalVersion: 1,
			}, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to stay fenced when CIApprovalVersion=1 conflicts with confirmed prior approval=2")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", got)
		}
	})

	t.Run("closed_mr_reopen_upsert_stays_fenced_when_observed_open_with_prior_meta", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Closed MR reopen reconcile guard", "cmr.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // gen=1 opens MR
		detOpen := mustShowItem(t, env.svc, it.ID)

		// Externally close MR -> needs_decision with mr_state=closed.
		env.recipient.mu.Lock()
		env.recipient.mrsByID[detOpen.Item.MRID].state = domain.MergeTrainMRStateClosed
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1)
		detClosed := mustShowItem(t, env.svc, it.ID)
		if detClosed.Item.State != domain.MergeTrainStateNeedsDecision || detClosed.Item.MRState != domain.MergeTrainMRStateClosed {
			t.Fatalf("expected needs_decision/closed, got %s/%s", detClosed.Item.State, detClosed.Item.MRState)
		}

		// Owner authorizes reopen_mr -> gen=2 upsert_mr with AllowReopen=true drops response -> reconcile_required.
		if _, err := env.svc.DecideItem(t.Context(), it.ID, uuid.NewV4().String(), store.DecideMergeTrainItemInput{
			Actor: domain.RequestOwner, ExpectedVersion: detClosed.Item.Version,
			Action: domain.MergeTrainDecisionReopenMR, Reason: "reopen closed MR",
		}); err != nil {
			t.Fatalf("decide reopen_mr: %v", err)
		}
		env.recipient.mu.Lock()
		env.recipient.dropAfterUpsertMR = true
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1)
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", got)
		}

		// Inspection reporting MR open with prior gen=1 metadata means closed->open state changed -> must stay fenced.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: detOpen.Item.MRIID, MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				CandidateGen: 1, ApprovalVersion: 1,
				CIStatus: domain.MergeTrainCIPending, CIBaseRevision: detOpen.Item.BaseRevision,
				CIHeadRevision: detOpen.Item.AssembledRevision, CICandidateGen: 1, CIApprovalVersion: 1,
			}, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to keep reopen upsert_mr fenced when previously closed MR is observed open with prior metadata")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", got)
		}
	})
}

func TestMergeTrainPublishReconcileUsesLastPublishedHead(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, false)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

	req := env.createClosedReq(env.projectID, "Intermediate publish reconcile", "ipr.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	mustTickN(t, env.svc, 1) // Opens MR at head A
	detA := mustShowItem(t, env.svc, it.ID)
	headA := detA.Item.MRHeadRevision

	// Revoke create_pull_request (retain publish_branch), drift main -> publishes head B while MR stays at A.
	env.setPermissions(env.projectID, 1, true, false, false)
	env.pushExternalMainCommit("drift-ipr-b.txt", "b\n")
	mustTickN(t, env.svc, 1)
	detB := mustShowItem(t, env.svc, it.ID)
	headB := detB.Item.AssembledRevision
	if headB == headA || detB.Item.MRHeadRevision != headA {
		t.Fatalf("expected intermediate publish B != A with MR still at A, got A=%s B=%s mrHead=%s", headA, headB, detB.Item.MRHeadRevision)
	}

	// Drift main again -> publish_branch(C) drops response -> reconcile_required.
	env.pushExternalMainCommit("drift-ipr-c.txt", "c\n")
	env.recipient.mu.Lock()
	env.recipient.dropAfterPublishBranch = true
	env.recipient.mu.Unlock()
	mustTickN(t, env.svc, 1)
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected reconcile_required after dropped publish_branch(C), got %s", got)
	}

	// Branch rolled back to older MR head A contradicts confirmed publication B -> must stay fenced!
	env.recipient.mu.Lock()
	env.recipient.inspectBranchOverride = func(_, _ string) (string, bool, error) {
		return headA, true, nil
	}
	env.recipient.mu.Unlock()
	if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
		t.Fatal("expected ReconcileItem to keep publish_branch fenced when remote branch rolled back from B to A")
	}
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
		t.Fatalf("expected item to stay reconcile_required on rollback to A, got %s", got)
	}

	// Branch unchanged at last confirmed published head B confirms non-application cleanly.
	env.recipient.mu.Lock()
	env.recipient.inspectBranchOverride = func(_, _ string) (string, bool, error) {
		return headB, true, nil
	}
	env.recipient.mu.Unlock()
	recDet, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String())
	if err != nil {
		t.Fatalf("expected unchanged published head B to confirm_not_applied, got err=%v", err)
	}
	if recDet.Item.State != domain.MergeTrainStateAwaitingManualMerge {
		t.Fatalf("expected awaiting_manual_merge after publish confirm_not_applied, got %s", recDet.Item.State)
	}
}

func TestMergeTrainReconcileRejectsConflictingObservedMRIID(t *testing.T) {
	t.Run("merge_mr_not_applied_rejects_conflicting_iid", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed

		req := env.createClosedReq(env.projectID, "Merge MR conflicting IID", "miid.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // Opens MR !1
		detOpen := mustShowItem(t, env.svc, it.ID)

		env.recipient.mu.Lock()
		env.recipient.dropAfterMergeMR = true
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1) // merge_mr -> unknown / reconcile_required
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", got)
		}

		// Open observation with matching MRID/revisions/gen/approval/target head but conflicting MRIID="!999" must stay fenced.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: "!999", MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				TargetHead: detOpen.Item.BaseRevision, CandidateGen: 1, ApprovalVersion: 1,
			}, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected merge_mr ReconcileItem to reject open MR observation with conflicting MRIID")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected item to stay reconcile_required, got %s", got)
		}
	})

	t.Run("upsert_mr_not_applied_rejects_conflicting_iid", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, true)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Upsert MR conflicting IID", "uiid.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // gen=1 opens MR !1
		detOpen := mustShowItem(t, env.svc, it.ID)

		env.pushExternalMainCommit("drift-uiid.txt", "d\n")
		env.recipient.mu.Lock()
		env.recipient.dropAfterUpsertMR = true
		env.recipient.mu.Unlock()
		mustTickN(t, env.svc, 1) // gen=2 upsert_mr -> reconcile_required
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required, got %s", got)
		}

		// Prior gen=1 observation with matching MRID/revisions but conflicting MRIID="!999" must stay fenced.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if req.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: detOpen.Item.MRID, MRIID: "!999", MRURL: detOpen.Item.MRURL,
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				CandidateGen: 1, ApprovalVersion: 1,
			}, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected upsert_mr ReconcileItem to reject prior-gen observation with conflicting MRIID")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected item to stay reconcile_required, got %s", got)
		}
	})
}

func TestMergeTrainPreflightAndUpsertReceiptRejectConflictingMRIID(t *testing.T) {
	t.Run("preflight_defers_on_conflicting_iid_without_publishing_or_marking_closed", func(t *testing.T) {
		for _, badState := range []domain.MergeTrainMRState{domain.MergeTrainMRStateOpen, domain.MergeTrainMRStateClosed} {
			env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
			env.setPermissions(env.projectID, 0, true, true, false)
			env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

			req := env.createClosedReq(env.projectID, "Preflight conflicting IID "+string(badState), "pci.txt", "1\n")
			it := env.enqueueItem(env.projectID, req)
			mustTickN(t, env.svc, 1) // Opens MR !1
			detOpen := mustShowItem(t, env.svc, it.ID)

			calls := 0
			env.recipient.mu.Lock()
			pubBefore := env.recipient.publishCount
			env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
				if r.ItemID != it.ID {
					return app.MergeTrainMRObservation{}, false, nil
				}
				calls++
				if calls == 1 {
					return app.MergeTrainMRObservation{}, false, nil
				}
				return app.MergeTrainMRObservation{
					Exists: true, MRID: detOpen.Item.MRID, MRIID: "!999", MRURL: detOpen.Item.MRURL,
					MRState: badState, BaseRevision: detOpen.Item.BaseRevision, HeadRevision: detOpen.Item.AssembledRevision,
				}, true, nil
			}
			env.recipient.mu.Unlock()

			env.pushExternalMainCommit("drift-pci-"+string(badState)+".txt", "d\n")
			if err := env.svc.TickAll(t.Context()); err != nil {
				t.Fatalf("TickAll: %v", err)
			}
			detAfter := mustShowItem(t, env.svc, it.ID)
			if detAfter.Item.State != domain.MergeTrainStateAwaitingManualMerge || detAfter.Item.MRState != domain.MergeTrainMRStateOpen {
				t.Fatalf("state=%s: preflight conflicting IID must defer preserving open MR, got state=%s mr_state=%s", badState, detAfter.Item.State, detAfter.Item.MRState)
			}
			env.recipient.mu.Lock()
			pubAfter := env.recipient.publishCount
			env.recipient.mu.Unlock()
			if pubAfter != pubBefore {
				t.Fatalf("state=%s: preflight conflicting IID must block PublishBranch (%d -> %d)", badState, pubBefore, pubAfter)
			}
		}
	})

	t.Run("upsert_receipt_conflicting_iid_fences_without_overwriting_pinned_identity", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, false)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "Upsert receipt conflicting IID", "urc.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		mustTickN(t, env.svc, 1) // Opens MR !1
		detOpen := mustShowItem(t, env.svc, it.ID)

		env.recipient.mu.Lock()
		env.recipient.upsertMROverride = func(r app.MergeTrainUpsertMRRequest) (app.MergeTrainMRReceipt, bool, error) {
			if r.ItemID != it.ID {
				return app.MergeTrainMRReceipt{}, false, nil
			}
			return app.MergeTrainMRReceipt{
				MRID: detOpen.Item.MRID, MRIID: "!999", MRURL: "https://test/mr/other",
			}, true, nil
		}
		env.recipient.mu.Unlock()

		env.pushExternalMainCommit("drift-urc.txt", "d\n")
		mustTickN(t, env.svc, 1)
		detAfter := mustShowItem(t, env.svc, it.ID)
		if detAfter.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required when UpsertMR receipt conflicts with pinned IID/URL, got %s", detAfter.Item.State)
		}
		if detAfter.Item.MRIID != detOpen.Item.MRIID || detAfter.Item.MRURL != detOpen.Item.MRURL {
			t.Fatalf("pinned MR identity must not be overwritten, got iid=%q url=%q want iid=%q url=%q",
				detAfter.Item.MRIID, detAfter.Item.MRURL, detOpen.Item.MRIID, detOpen.Item.MRURL)
		}
	})

	t.Run("first_time_upsert_receipt_and_reconcile_reject_invalid_mr_url", func(t *testing.T) {
		env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
		env.setPermissions(env.projectID, 0, true, true, false)
		env.recipient.ciDefaultStatus = domain.MergeTrainCIPending

		req := env.createClosedReq(env.projectID, "First-time invalid MR URL", "fiu.txt", "1\n")
		it := env.enqueueItem(env.projectID, req)
		env.recipient.mu.Lock()
		env.recipient.upsertMROverride = func(r app.MergeTrainUpsertMRRequest) (app.MergeTrainMRReceipt, bool, error) {
			if r.ItemID != it.ID {
				return app.MergeTrainMRReceipt{}, false, nil
			}
			return app.MergeTrainMRReceipt{
				MRID: "mr-first", MRIID: "!1", MRURL: "ftp://git.example/mr/1",
			}, true, nil
		}
		env.recipient.mu.Unlock()

		mustTickN(t, env.svc, 1)
		detFenced := mustShowItem(t, env.svc, it.ID)
		if detFenced.Item.State != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected reconcile_required when first-time UpsertMR receipt returns invalid MRURL, got %s", detFenced.Item.State)
		}

		// Read-only reconciliation observing the same invalid URL must also stay fenced.
		env.recipient.mu.Lock()
		env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
			if r.ItemID != it.ID {
				return app.MergeTrainMRObservation{}, false, nil
			}
			return app.MergeTrainMRObservation{
				Exists: true, MRID: "mr-first", MRIID: "!1", MRURL: "ftp://git.example/mr/1",
				MRState: domain.MergeTrainMRStateOpen, BaseRevision: detFenced.Item.BaseRevision, HeadRevision: detFenced.Item.AssembledRevision,
				CandidateGen: detFenced.Item.CandidateGen, ApprovalVersion: detFenced.Item.ApprovalVersion,
			}, true, nil
		}
		env.recipient.mu.Unlock()
		if _, err := env.svc.ReconcileItem(t.Context(), domain.RequestOwner, it.ID, uuid.NewV4().String()); err == nil {
			t.Fatal("expected ReconcileItem to stay fenced when observed MRURL is non-HTTP(S)")
		}
		if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateReconcileRequired {
			t.Fatalf("expected item to stay reconcile_required, got %s", got)
		}
	})
}

func TestMergeTrainTrailingNewlineMRIDNormalizedConsistently(t *testing.T) {
	env := setupMTAppEnv(t, domain.ReviewModeCoordinator, true, true)
	env.setPermissions(env.projectID, 0, true, true, true)
	env.recipient.ciDefaultStatus = domain.MergeTrainCIPassed

	req := env.createClosedReq(env.projectID, "Trimmed MRID", "tmr.txt", "1\n")
	it := env.enqueueItem(env.projectID, req)
	var realMRID string
	env.recipient.mu.Lock()
	env.recipient.upsertMROverride = func(r app.MergeTrainUpsertMRRequest) (app.MergeTrainMRReceipt, bool, error) {
		if r.ItemID != it.ID {
			return app.MergeTrainMRReceipt{}, false, nil
		}
		mr := env.recipient.mrByKey[r.MRKey]
		realMRID = mr.id
		return app.MergeTrainMRReceipt{MRID: mr.id + "\n", MRIID: mr.iid + "\n", MRURL: mr.url + "\n"}, true, nil
	}
	env.recipient.inspectMROverride = func(r app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error) {
		if r.ItemID != it.ID || realMRID == "" {
			return app.MergeTrainMRObservation{}, false, nil
		}
		mr := env.recipient.mrsByID[realMRID]
		return app.MergeTrainMRObservation{
			Exists: true, MRID: mr.id + "\n", MRIID: mr.iid + "\n", MRURL: mr.url + "\n",
			MRState: mr.state, BaseRevision: mr.baseRev, HeadRevision: mr.headRev,
			CandidateGen: mr.candidateGen, ApprovalVersion: mr.approvalVersion,
			CIStatus: mr.ciStatus, CIBaseRevision: mr.ciBase, CIHeadRevision: mr.ciHead,
			CICandidateGen: mr.ciCandidateGen, CIApprovalVersion: mr.ciApprovalVersion,
		}, true, nil
	}
	env.recipient.mu.Unlock()

	mustTickN(t, env.svc, 2) // Tick 1 opens MR with trailing \n; Tick 2 observes CI passed and merges.
	if got := mustShowItem(t, env.svc, it.ID).Item.State; got != domain.MergeTrainStateMerged {
		t.Fatalf("expected merged item when recipient pads MRID with trailing newline, got %s", got)
	}
}
