package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func setupMergeTrainStoreEnv(t *testing.T) (*Store, string, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(t.Context(), filepath.Join(dir, "artel.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	root := filepath.Join(dir, "repo")
	projID := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = s.Apply(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects", Hash: projID,
	}, func(snap *Snapshot) (Result, *Event, error) {
		p := domain.Project{ID: projID, Name: "mt-proj", RootPath: root, ReviewMode: domain.ReviewModeCoordinator, Version: 1}
		snap.Projects = append(snap.Projects, p)
		body, _ := json.Marshal(p)
		return Result{Status: 201, Body: body}, &Event{Action: "project_create", ProjectID: projID, Timestamp: now}, nil
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return s, projID, root
}

func createMTRequest(t *testing.T, s *Store, projID, goal, flowTarget string) domain.Request {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:        projID,
		Goal:             goal,
		FlowTargetBranch: flowTarget,
	})
	if err != nil {
		t.Fatalf("create request %q: %v", goal, err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func closeMTRequest(t *testing.T, s *Store, reqID, rev string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Title: "work"})
	if err != nil {
		t.Fatalf("add card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatalf("move dev: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: 2, Revision: rev}); err != nil {
		t.Fatalf("move review: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"}); err != nil {
		t.Fatalf("accept card: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: rev, Verification: "ok", Summary: "done",
	}); err != nil {
		t.Fatalf("close request: %v", err)
	}
}

func TestMergeTrainMigrationV41ToV42AndFailClosedFuture(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "artel.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	var ver int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("user_version=%d schemaVersion=%d err=%v", ver, schemaVersion, err)
	}
	// Simulate a clean v41 database by dropping v42+ tables and setting user_version=41.
	for _, tbl := range []string{"request_profile_overrides", "candidate_commit_intents", "project_smoke_runs", "request_pinned_bases", "merge_train_ref_intents", "merge_train_revisions", "merge_train_intents", "merge_train_attempts", "merge_train_items"} {
		if _, err := s.db.ExecContext(t.Context(), "DROP TABLE IF EXISTS "+tbl); err != nil {
			t.Fatalf("drop %s: %v", tbl, err)
		}
	}
	if _, err := s.db.ExecContext(t.Context(), "PRAGMA user_version=41"); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	upgraded, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("upgrade v41->v%d failed: %v", schemaVersion, err)
	}
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("after upgrade user_version=%d want %d err=%v", ver, schemaVersion, err)
	}
	futureVer := schemaVersion + 1
	if _, err := upgraded.db.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version=%d", futureVer)); err != nil {
		t.Fatal(err)
	}
	_ = upgraded.Close()

	if _, err := Open(t.Context(), dbPath); err == nil {
		t.Fatalf("expected future schema v%d to fail closed", futureVer)
	}
}

func mustEnqueueMTItem(t *testing.T, s *Store, projID, reqID, qk, root string, deps ...string) domain.MergeTrainItem {
	t.Helper()
	res, err := s.EnqueueMergeTrainItem(t.Context(), uuid.NewV4().String(), EnqueueMergeTrainItemInput{
		Actor: domain.RequestOwner, ProjectID: projID, RequestID: reqID,
		TargetBranch: "main", RepoQueueKey: qk, SourceProjectRoot: root, DependsOn: deps,
	})
	if err != nil {
		t.Fatalf("enqueue %s: %v", reqID, err)
	}
	var d domain.MergeTrainItemDetail
	if err := json.Unmarshal(res.Body, &d); err != nil {
		t.Fatal(err)
	}
	return d.Item
}

func driveMTItemToCIPassed(t *testing.T, s *Store, qk, itemID, reqRev, baseSHA, asmSHA, mrID, mrIID string) *ClaimedMergeTrainCandidate {
	t.Helper()
	cand, err := s.ClaimMergeTrainCandidate(t.Context(), qk, "main")
	if err != nil || cand == nil || cand.Item.ID != itemID {
		t.Fatalf("claim %s: cand=%+v err=%v", itemID, cand, err)
	}
	if _, err := s.RecordMergeTrainAssembled(t.Context(), itemID, cand.AttemptID, cand.CandidateGen, baseSHA, reqRev, asmSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordMergeTrainVerification(t.Context(), itemID, RecordMergeTrainVerificationInput{
		CandidateGen: cand.CandidateGen, AttemptID: cand.AttemptID, ChecksPassed: true, ChecksSummary: "ok", HasTarget: true,
	}); err != nil {
		t.Fatal(err)
	}
	mrIntent, _, err := s.BeginMergeTrainIntent(t.Context(), BeginMergeTrainIntentInput{
		ItemID: itemID, Action: domain.MergeTrainIntentUpsertMR, IntentKey: uuid.NewV4().String(),
		CandidateGen: cand.CandidateGen, ExpectedBaseRevision: baseSHA, ExpectedHeadRevision: asmSHA, ExpectedApprovalVer: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.FinishMergeTrainIntent(t.Context(), mrIntent.ID, FinishMergeTrainIntentInput{
		State: domain.RevisionDeliveryStateSucceeded, MRID: mrID, MRIID: mrIID, MRURL: "https://test/mr/" + mrID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordMergeTrainObservation(t.Context(), itemID, RecordMergeTrainObservationInput{
		CandidateGen: cand.CandidateGen, BaseRevision: baseSHA, HeadRevision: asmSHA,
		MRState: domain.MergeTrainMRStateOpen, CIStatus: domain.MergeTrainCIPassed,
		NextState: domain.MergeTrainStateMerging,
	}); err != nil {
		t.Fatal(err)
	}
	return cand
}

func enableAllMTPerms(t *testing.T, s *Store, projID string) {
	t.Helper()
	tr := true
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), projID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &tr, CreatePullRequest: &tr, MergeTargetBranch: &tr,
	}); err != nil {
		t.Fatalf("set policy: %v", err)
	}
}

func TestMergeTrainDependentStartGatingAndFlowSync(t *testing.T) {
	// Observable failure: a dependent todo request B could start before A was
	// confirmed merged into main, or merging A could fail to unblock B and sync
	// A's target_branch flow unit.
	s, projID, root := setupMergeTrainStoreEnv(t)
	queueKey := domain.CanonicalRepoQueueKey(root)

	reqA := createMTRequest(t, s, projID, "Task A", "main")
	revA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	closeMTRequest(t, s, reqA.ID, revA)
	reqB := createMTRequest(t, s, projID, "Task B depends on A", "main")

	itA := mustEnqueueMTItem(t, s, projID, reqA.ID, queueKey, root)
	itB := mustEnqueueMTItem(t, s, projID, reqB.ID, queueKey, root, itA.ID)
	if itA.State != domain.MergeTrainStateQueued || itB.State != domain.MergeTrainStateWaitingDependency {
		t.Fatalf("unexpected initial states A=%q B=%q", itA.State, itB.State)
	}

	// While A is unmerged, B cannot be started or claimed by ACP.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqB.ID}, uuid.NewV4().String(), RequestInput{}); err == nil {
		t.Fatal("expected dependent todo request B start to fail before A merges")
	}
	if claimedACP, err := s.ClaimACP(t.Context(), projID); err != nil || claimedACP != nil {
		t.Fatalf("expected nil ACP claim while B waits for A merge, got %+v err=%v", claimedACP, err)
	}

	enableAllMTPerms(t, s, projID)
	baseSHA := "1111111111111111111111111111111111111111"
	asmSHA := "2222222222222222222222222222222222222222"
	mergedSHA := "3333333333333333333333333333333333333333"
	cand := driveMTItemToCIPassed(t, s, queueKey, itA.ID, revA, baseSHA, asmSHA, "mr-1", "!1")
	mergeIntent, _, err := s.BeginMergeTrainIntent(t.Context(), BeginMergeTrainIntentInput{
		ItemID: itA.ID, Action: domain.MergeTrainIntentMergeMR, IntentKey: uuid.NewV4().String(),
		CandidateGen: cand.CandidateGen, ExpectedBaseRevision: baseSHA, ExpectedHeadRevision: asmSHA, ExpectedApprovalVer: 1,
		MRID: "mr-1", MRIID: "!1", MRURL: "https://test/mr/mr-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.FinishMergeTrainIntent(t.Context(), mergeIntent.ID, FinishMergeTrainIntentInput{
		State: domain.RevisionDeliveryStateSucceeded, MergedRevision: mergedSHA,
	}); err != nil {
		t.Fatal(err)
	}

	fu, found, err := s.FlowUnitForRequest(t.Context(), reqA.ID)
	if err != nil || !found || fu.Outcome != domain.FlowOutcomeDelivered || fu.DeliveredTargetRevision != mergedSHA {
		t.Fatalf("expected delivered flow unit with %s, got found=%v %+v err=%v", mergedSHA, found, fu, err)
	}
	detBAfter, err := s.MergeTrainItemDetail(t.Context(), itB.ID, true)
	if err != nil || detBAfter.Item.State != domain.MergeTrainStateWaitingRequest {
		t.Fatalf("B state after A merge=%q want waiting_request err=%v", detBAfter.Item.State, err)
	}
	if claimedACP, err := s.ClaimACP(t.Context(), projID); err != nil || claimedACP == nil || claimedACP.RequestID != reqB.ID {
		t.Fatalf("expected B to be claimable by ACP after A merge, got %+v err=%v", claimedACP, err)
	}
}

func findMTIntent(t *testing.T, intents []domain.MergeTrainIntent, id string) domain.MergeTrainIntent {
	t.Helper()
	for _, in := range intents {
		if in.ID == id {
			return in
		}
	}
	t.Fatalf("intent %s not found", id)
	return domain.MergeTrainIntent{}
}

func assertMTAttachFixPreservesMR(t *testing.T, s *Store, projID string, it1 domain.MergeTrainItem, mergeIntID string) {
	t.Helper()
	det1, err := s.MergeTrainItemDetail(t.Context(), it1.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	unknownIntent := findMTIntent(t, det1.Intents, mergeIntID)
	if _, err := s.ResolveMergeTrainIntent(t.Context(), it1.ID, unknownIntent.ID, uuid.NewV4().String(), ResolveMergeTrainIntentInput{
		Actor: domain.RequestOwner, ExpectedVersion: unknownIntent.Version,
		Resolution: domain.RevisionDeliveryResolveConfirmNotApplied, Reason: "verified not merged",
	}); err != nil {
		t.Fatalf("resolve not_applied: %v", err)
	}
	det1Resolved, err := s.MergeTrainItemDetail(t.Context(), it1.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	reqFix := createMTRequest(t, s, projID, "Fix for Q1 Task 1", "")
	closeMTRequest(t, s, reqFix.ID, "4444444444444444444444444444444444444444")
	resFix, err := s.AttachMergeTrainFix(t.Context(), it1.ID, uuid.NewV4().String(), AttachMergeTrainFixInput{
		Actor: domain.RequestOwner, ExpectedVersion: det1Resolved.Item.Version, RequestID: reqFix.ID,
	})
	if err != nil {
		t.Fatalf("attach fix: %v", err)
	}
	var detFix domain.MergeTrainItemDetail
	if err := json.Unmarshal(resFix.Body, &detFix); err != nil {
		t.Fatal(err)
	}
	if detFix.Item.MRIID != "!42" || detFix.Item.ChecksPassed || detFix.Item.CIStatus != domain.MergeTrainCIStale || detFix.Item.RevisionSeq != 2 {
		t.Fatalf("attach fix unexpected state: %+v", detFix.Item)
	}
	var cnt int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM merge_train_revisions WHERE item_id=?", it1.ID).Scan(&cnt); err != nil || cnt != 2 {
		t.Fatalf("revisions count=%d err=%v", cnt, err)
	}
}

func TestMergeTrainRecoveryFreezesOnlyAffectedQueueAndAttachFixKeepsMR(t *testing.T) {
	// Observable failure: daemon restart with an in_progress merge_mr intent must
	// fence the intent in unknown, freeze its (repo, target_branch) queue, keep
	// neighboring queues unblocked, and after resolution + attach-fix keep the same MR.
	s, projID, root := setupMergeTrainStoreEnv(t)
	enableAllMTPerms(t, s, projID)
	q1 := domain.CanonicalRepoQueueKey(root + "/one")
	q2 := domain.CanonicalRepoQueueKey(root + "/two")

	req1 := createMTRequest(t, s, projID, "Q1 Task 1", "")
	req2 := createMTRequest(t, s, projID, "Q1 Task 2", "")
	reqOther := createMTRequest(t, s, projID, "Q2 Task 1", "")
	rev1 := "1111111111111111111111111111111111111111"
	closeMTRequest(t, s, req1.ID, rev1)
	closeMTRequest(t, s, req2.ID, "2222222222222222222222222222222222222222")
	closeMTRequest(t, s, reqOther.ID, "3333333333333333333333333333333333333333")

	it1 := mustEnqueueMTItem(t, s, projID, req1.ID, q1, root)
	_ = mustEnqueueMTItem(t, s, projID, req2.ID, q1, root)
	itOther := mustEnqueueMTItem(t, s, projID, reqOther.ID, q2, root)

	baseSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	asmSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cand := driveMTItemToCIPassed(t, s, q1, it1.ID, rev1, baseSHA, asmSHA, "mr-42", "!42")
	mergeInt, _, err := s.BeginMergeTrainIntent(t.Context(), BeginMergeTrainIntentInput{
		ItemID: it1.ID, Action: domain.MergeTrainIntentMergeMR, IntentKey: uuid.NewV4().String(),
		CandidateGen: cand.CandidateGen, ExpectedBaseRevision: baseSHA, ExpectedHeadRevision: asmSHA, MRID: "mr-42", MRIID: "!42",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverACP(t.Context()); err != nil {
		t.Fatalf("RecoverACP: %v", err)
	}
	det1, err := s.MergeTrainItemDetail(t.Context(), it1.ID, true)
	if err != nil || det1.Item.State != domain.MergeTrainStateReconcileRequired || det1.Recovery == nil || !det1.Recovery.FreezesQueue {
		t.Fatalf("expected reconcile_required freezing queue, got state=%q recovery=%+v err=%v", det1.Item.State, det1.Recovery, err)
	}
	if c1, err := s.ClaimMergeTrainCandidate(t.Context(), q1, "main"); err != nil || c1 != nil {
		t.Fatalf("expected q1 frozen, got %+v err=%v", c1, err)
	}
	if c2, err := s.ClaimMergeTrainCandidate(t.Context(), q2, "main"); err != nil || c2 == nil || c2.Item.ID != itOther.ID {
		t.Fatalf("expected q2 unblocked, got %+v err=%v", c2, err)
	}
	assertMTAttachFixPreservesMR(t, s, projID, it1, mergeInt.ID)
	_ = sql.ErrNoRows
}

func TestMergeTrainPredecessorPinnedBaseAndTerminalUnitsPolicy(t *testing.T) {
	// Observable failures:
	// 1. Lexicographical timestamp comparison picks ".9Z" over ".123456Z" incorrectly or vice versa,
	//    or PinRequestWorkspace accepts a stale base_revision instead of the latest merged predecessor.
	// 2. Enqueueing a multi-terminal separate_prs group without review_required or plan_final_check_profile
	//    must reject when any terminal unit lacks verification policy.
	s, projID, root := setupMergeTrainStoreEnv(t)
	qKey := domain.CanonicalRepoQueueKey(root)

	reqA := createMTRequest(t, s, projID, "Pred A", "")
	reqB := createMTRequest(t, s, projID, "Pred B", "")
	reqC := createMTRequest(t, s, projID, "Dependent C", "")
	revA := "1111111111111111111111111111111111111111"
	revB := "2222222222222222222222222222222222222222"
	closeMTRequest(t, s, reqA.ID, revA)
	closeMTRequest(t, s, reqB.ID, revB)

	itA := mustEnqueueMTItem(t, s, projID, reqA.ID, qKey, root)
	itB := mustEnqueueMTItem(t, s, projID, reqB.ID, qKey, root)
	_ = mustEnqueueMTItem(t, s, projID, reqC.ID, qKey, root, itA.ID, itB.ID)

	// Mark A merged later in wall-clock time than B, verifying RequestMergeTrainPredecessorRevisions
	// returns BOTH revisions (so worktree selects by Git ancestry) and PinRequestWorkspace rejects
	// any binding that fails to verify every merged predecessor.
	if _, err := s.db.ExecContext(t.Context(),
		"UPDATE merge_train_items SET state='merged', merged_revision=?, merged_at='2026-12-27T10:00:05Z' WHERE id=?",
		revA, itA.ID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(),
		"UPDATE merge_train_items SET state='merged', merged_revision=?, merged_at='2026-12-27T10:00:01Z' WHERE id=?",
		revB, itB.ID,
	); err != nil {
		t.Fatal(err)
	}
	preds, err := s.RequestMergeTrainPredecessorRevisions(t.Context(), reqC.ID)
	if err != nil || len(preds) != 2 {
		t.Fatalf("expected 2 merged predecessor revisions, got %v err=%v", preds, err)
	}
	wsIn := RequestWorkspace{
		RequestID: reqC.ID, ProjectRoot: root, RepoCommonDir: filepath.Join(root, ".git"),
		BaseRevision: revA, Branch: RequestWorkspaceBranchPrefix + reqC.ID, WorktreePath: filepath.Join(root, ".wt-c"),
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), wsIn); err == nil {
		t.Fatal("expected PinRequestWorkspace without verified predecessor ancestry to fail")
	}
	wsIn.BaseRevision = revB
	wsIn.VerifiedPredecessors = CanonicalPredecessorSet([]string{revA})
	if _, _, err := s.PinRequestWorkspace(t.Context(), wsIn); err == nil {
		t.Fatal("expected PinRequestWorkspace with incomplete verified predecessors to fail")
	}
	wsIn.VerifiedPredecessors = CanonicalPredecessorSet([]string{revA, revB})
	if _, created, err := s.PinRequestWorkspace(t.Context(), wsIn); err != nil || !created {
		t.Fatalf("expected PinRequestWorkspace with all predecessors verified to succeed, created=%v err=%v", created, err)
	}

	// Invalid plan_final_check_profile identifiers rejected at enrollment (matching acp.ValidDeliveryCheckName).
	for _, badProfile := range []string{"_final", "epic..check", ".leadingdot", "-dash"} {
		if domain.ValidMergeTrainProfileName(badProfile) {
			t.Fatalf("expected ValidMergeTrainProfileName(%q) to be false", badProfile)
		}
	}
	if !domain.ValidMergeTrainProfileName("epic_final-1.2") {
		t.Fatal("expected valid delivery check name to pass ValidMergeTrainProfileName")
	}

	// Multi-terminal separate_prs group without project review_mode and without plan_final_check_profile must fail.
	if _, err := s.db.ExecContext(t.Context(),
		"UPDATE projects SET record=json_set(record,'$.review_mode','none') WHERE id=?", projID,
	); err != nil {
		t.Fatal(err)
	}
	reqU1 := createMTRequest(t, s, projID, "Leaf 1", "")
	reqU2 := createMTRequest(t, s, projID, "Leaf 2", "")
	closeMTRequest(t, s, reqU1.ID, "3333333333333333333333333333333333333333")
	closeMTRequest(t, s, reqU2.ID, "4444444444444444444444444444444444444444")
	gRes, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), CreateDeliveryGroupInput{
		Actor: domain.RequestOwner, ProjectID: projID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		RequestedMode: domain.DeliveryGroupingModeSeparatePRs,
		TargetBranch:  "main",
		Members: []domain.DeliveryGroupMemberSpec{
			{RequestID: reqU1.ID},
			{RequestID: reqU2.ID},
		},
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(gRes.Body, &grp); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueMergeTrainGroup(t.Context(), uuid.NewV4().String(), EnqueueMergeTrainGroupInput{
		Actor: domain.RequestOwner, ProjectID: projID, GroupID: grp.Group.ID,
		RepoQueueKey: qKey, SourceProjectRoot: root,
	}); err == nil {
		t.Fatal("expected multi-terminal group without final check or review_required to be rejected")
	}
}

func TestMergeTrainReserveReviewRoundEnforcesDurableBudgetAcrossDrift(t *testing.T) {
	s, projID, root := setupMergeTrainStoreEnv(t)
	qKey := domain.CanonicalRepoQueueKey(root)

	req := createMTRequest(t, s, projID, "Budgeted Task", "")
	closeMTRequest(t, s, req.ID, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	item := mustEnqueueMTItem(t, s, projID, req.ID, qKey, root)

	// Attempt 1 reserves 1 ordinary review round with maxRounds=1, then drifts before verification persists.
	c1, err := s.ClaimMergeTrainCandidate(t.Context(), qKey, "main")
	if err != nil || c1 == nil {
		t.Fatalf("claim 1: %+v err=%v", c1, err)
	}
	ok1, err := s.ReserveMergeTrainReviewRound(t.Context(), item.ID, c1.AttemptID, false, 1)
	if err != nil || !ok1 {
		t.Fatalf("expected first ordinary reservation allowed, ok=%v err=%v", ok1, err)
	}
	if _, err := s.InvalidateMergeTrainCandidate(t.Context(), item.ID, c1.CandidateGen, domain.MergeTrainReasonBaseDrifted); err != nil {
		t.Fatalf("invalidate after drift: %v", err)
	}

	// Attempt 2 must NOT receive another ordinary review round when maxRounds=1 is already exhausted.
	c2, err := s.ClaimMergeTrainCandidate(t.Context(), qKey, "main")
	if err != nil || c2 == nil {
		t.Fatalf("claim 2: %+v err=%v", c2, err)
	}
	if c2.HasPriorReview {
		t.Fatal("drift before verification receipt must not flip HasPriorReview to true")
	}
	ok2, err := s.ReserveMergeTrainReviewRound(t.Context(), item.ID, c2.AttemptID, false, 1)
	if err != nil || ok2 {
		t.Fatalf("expected second ordinary reservation rejected after budget=1 exhausted, ok=%v err=%v", ok2, err)
	}

	// Final interaction review has its own round budget of 1.
	okEpic1, err := s.ReserveMergeTrainReviewRound(t.Context(), item.ID, c2.AttemptID, true, 1)
	if err != nil || !okEpic1 {
		t.Fatalf("expected first interaction reservation allowed, ok=%v err=%v", okEpic1, err)
	}
	okEpic2, err := s.ReserveMergeTrainReviewRound(t.Context(), item.ID, c2.AttemptID, true, 1)
	if err != nil || okEpic2 {
		t.Fatalf("expected second interaction reservation rejected after budget=1 exhausted, ok=%v err=%v", okEpic2, err)
	}
}

func TestMergeTrainActiveItemBlocksWorktreeCleanup(t *testing.T) {
	s, projID, root := setupMergeTrainStoreEnv(t)
	qKey := domain.CanonicalRepoQueueKey(root)

	req := createMTRequest(t, s, projID, "Release Train Req", "")
	rev := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ws := RequestWorkspace{
		RequestID: req.ID, ProjectRoot: root, RepoCommonDir: filepath.Join(root, ".git"),
		BaseRevision: "1111111111111111111111111111111111111111",
		Branch:       RequestWorkspaceBranchPrefix + req.ID,
		WorktreePath: filepath.Join(root, ".wt-rel"),
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), ws); err != nil {
		t.Fatalf("pin workspace: %v", err)
	}
	pinned, err := s.MarkRequestWorkspaceReady(t.Context(), req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: filepath.Join(root, ".git", "worktrees", "rel"), AdminMarker: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatalf("mark workspace ready: %v", err)
	}
	closeMTRequest(t, s, req.ID, rev)
	item := mustEnqueueMTItem(t, s, projID, req.ID, qKey, root)

	// Cleanup preview and BeginWorktreeCleanup must both block while the merge train item is active.
	cands, _, err := s.ListProjectWorkspacesForCleanup(t.Context(), projID, nil)
	if err != nil || len(cands) != 1 {
		t.Fatalf("expected 1 cleanup candidate, got %d err=%v", len(cands), err)
	}
	foundBlocker := false
	for _, r := range cands[0].StoreReasons {
		if r == "referenced_by_merge_train" {
			foundBlocker = true
		}
	}
	if !foundBlocker {
		t.Fatalf("expected referenced_by_merge_train blocker, got %v", cands[0].StoreReasons)
	}
	if err := s.BeginWorktreeCleanup(t.Context(), projID, req.ID, uuid.NewV4().String(), pinned); err == nil {
		t.Fatal("expected BeginWorktreeCleanup to reject workspace referenced by active merge train item")
	}

	// Once the merge train item is cancelled (terminal), cleanup blocker clears.
	if _, err := s.CancelMergeTrainItem(t.Context(), item.ID, uuid.NewV4().String(), CancelMergeTrainItemInput{
		Actor: domain.RequestOwner, ExpectedVersion: item.Version, Reason: "no longer needed",
	}); err != nil {
		t.Fatalf("cancel item: %v", err)
	}
	candsAfter, _, err := s.ListProjectWorkspacesForCleanup(t.Context(), projID, nil)
	if err != nil || len(candsAfter) != 1 || len(candsAfter[0].StoreReasons) != 0 {
		t.Fatalf("expected 0 store blockers after terminal cancel, got %+v err=%v", candsAfter, err)
	}
}

func TestResolveMergeTrainIntentRejectsContradictoryNotAppliedMetadata(t *testing.T) {
	s, projID, root := setupMergeTrainStoreEnv(t)
	qKey := domain.CanonicalRepoQueueKey(root)

	req := createMTRequest(t, s, projID, "Resolve Guard Req", "")
	baseRev := "1111111111111111111111111111111111111111"
	headRev := "2222222222222222222222222222222222222222"
	mergeRev := "3333333333333333333333333333333333333333"
	closeMTRequest(t, s, req.ID, headRev)
	it := mustEnqueueMTItem(t, s, projID, req.ID, qKey, root)
	enableAllMTPerms(t, s, projID)
	cand := driveMTItemToCIPassed(t, s, qKey, it.ID, headRev, baseRev, headRev, "mr-a", "!1")

	mg, _, err := s.BeginMergeTrainIntent(t.Context(), BeginMergeTrainIntentInput{
		ItemID: it.ID, Action: domain.MergeTrainIntentMergeMR, IntentKey: uuid.NewV4().String(),
		CandidateGen: cand.CandidateGen, ExpectedBaseRevision: baseRev, ExpectedHeadRevision: headRev, ExpectedApprovalVer: 1,
		MRID: "mr-a", MRIID: "!1", MRURL: "https://test/mr/mr-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.FinishMergeTrainIntent(t.Context(), mg.ID, FinishMergeTrainIntentInput{
		State: domain.RevisionDeliveryStateUnknown, UnknownReason: domain.RevisionDeliveryUnknownResponseLost,
	}); err != nil {
		t.Fatal(err)
	}
	det, err := s.MergeTrainItemDetail(t.Context(), it.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	unk := findMTIntent(t, det.Intents, mg.ID)

	// Contradictory MRID, MRIID, MRURL, merged_revision, or external_ref must be rejected on both resolutions.
	for _, bad := range []ResolveMergeTrainIntentInput{
		{Actor: domain.RequestOwner, ExpectedVersion: unk.Version, Resolution: domain.RevisionDeliveryResolveConfirmNotApplied, Reason: "wrong mr", MRID: "mr-b"},
		{Actor: domain.RequestOwner, ExpectedVersion: unk.Version, Resolution: domain.RevisionDeliveryResolveConfirmNotApplied, Reason: "wrong iid", MRIID: "!2"},
		{Actor: domain.RequestOwner, ExpectedVersion: unk.Version, Resolution: domain.RevisionDeliveryResolveConfirmNotApplied, Reason: "has merged rev", MergedRevision: mergeRev},
		{Actor: domain.RequestOwner, ExpectedVersion: unk.Version, Resolution: domain.RevisionDeliveryResolveConfirmNotApplied, Reason: "has external ref", ExternalRef: "https://git.example/mr/2"},
		{Actor: domain.RequestOwner, ExpectedVersion: unk.Version, Resolution: domain.RevisionDeliveryResolveConfirmSucceeded, Reason: "wrong iid on succeeded", MRIID: "!2", MergedRevision: mergeRev},
		{Actor: domain.RequestOwner, ExpectedVersion: unk.Version, Resolution: domain.RevisionDeliveryResolveConfirmSucceeded, Reason: "wrong url on succeeded", MRURL: "https://test/mr/other", MergedRevision: mergeRev},
	} {
		if _, err := s.ResolveMergeTrainIntent(t.Context(), it.ID, unk.ID, uuid.NewV4().String(), bad); err == nil {
			t.Fatalf("expected ResolveMergeTrainIntent to reject contradictory input %+v", bad)
		}
	}

	// Clean confirm_not_applied succeeds and preserves fenced mr-a with empty merged_revision.
	if _, err := s.ResolveMergeTrainIntent(t.Context(), it.ID, unk.ID, uuid.NewV4().String(), ResolveMergeTrainIntentInput{
		Actor: domain.RequestOwner, ExpectedVersion: unk.Version,
		Resolution: domain.RevisionDeliveryResolveConfirmNotApplied, Reason: "verified MR still open",
	}); err != nil {
		t.Fatalf("clean confirm_not_applied failed: %v", err)
	}
	detAfter, err := s.MergeTrainItemDetail(t.Context(), it.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	resolved := findMTIntent(t, detAfter.Intents, mg.ID)
	if resolved.MRID != "mr-a" || resolved.MergedRevision != "" || resolved.State != domain.RevisionDeliveryStateNotApplied {
		t.Fatalf("expected preserved mr-a and empty merged_revision, got %+v", resolved)
	}
}

func TestMergeTrainMRURLCanonicalizationAndFinishIdentityGuard(t *testing.T) {
	s, projID, root := setupMergeTrainStoreEnv(t)
	qKey := domain.CanonicalRepoQueueKey(root)

	req := createMTRequest(t, s, projID, "URL Canonicalization Req", "")
	baseRev := "1111111111111111111111111111111111111111"
	headRev := "2222222222222222222222222222222222222222"
	closeMTRequest(t, s, req.ID, headRev)
	it := mustEnqueueMTItem(t, s, projID, req.ID, qKey, root)
	enableAllMTPerms(t, s, projID)

	cand, err := s.ClaimMergeTrainCandidate(t.Context(), qKey, "main")
	if err != nil || cand == nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.RecordMergeTrainAssembled(t.Context(), it.ID, cand.AttemptID, cand.CandidateGen, baseRev, headRev, headRev); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordMergeTrainVerification(t.Context(), it.ID, RecordMergeTrainVerificationInput{
		CandidateGen: cand.CandidateGen, AttemptID: cand.AttemptID, ChecksPassed: true, ChecksSummary: "ok", HasTarget: true,
	}); err != nil {
		t.Fatal(err)
	}
	up, _, err := s.BeginMergeTrainIntent(t.Context(), BeginMergeTrainIntentInput{
		ItemID: it.ID, Action: domain.MergeTrainIntentUpsertMR, IntentKey: uuid.NewV4().String(),
		CandidateGen: cand.CandidateGen, ExpectedBaseRevision: baseRev, ExpectedHeadRevision: headRev, ExpectedApprovalVer: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.FinishMergeTrainIntent(t.Context(), up.ID, FinishMergeTrainIntentInput{
		State: domain.RevisionDeliveryStateUnknown, UnknownReason: domain.RevisionDeliveryUnknownResponseLost,
	}); err != nil {
		t.Fatal(err)
	}
	det, err := s.MergeTrainItemDetail(t.Context(), it.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	unk := findMTIntent(t, det.Intents, up.ID)

	// Scheme-less, empty-hostname, non-HTTP(S), and out-of-range port MR URLs must be rejected.
	for _, badURL := range []string{
		"git.example/mr/1",
		"https://:443/mr/1",
		"ftp://git.example/mr/1",
		"https://git.example:99999/mr/1",
		"https://git.example:0/mr/1",
	} {
		if _, err := s.ResolveMergeTrainIntent(t.Context(), it.ID, unk.ID, uuid.NewV4().String(), ResolveMergeTrainIntentInput{
			Actor: domain.RequestOwner, ExpectedVersion: unk.Version,
			Resolution: domain.RevisionDeliveryResolveConfirmSucceeded, Reason: "manual confirm",
			MRID: "mr-1", MRIID: "!1", MRURL: badURL,
		}); err == nil {
			t.Fatalf("expected invalid mr_url %q to be rejected", badURL)
		}
	}

	// Browser MR URL with mixed hostname case, default port, userinfo, query, and fragment must canonicalize.
	rawBrowserURL := "HTTPS://" + "alice" + ":" + "tok" + "@GIT.EXAMPLE:443/mr/1?tab=changes#overview"
	if _, err := s.ResolveMergeTrainIntent(t.Context(), it.ID, unk.ID, uuid.NewV4().String(), ResolveMergeTrainIntentInput{
		Actor: domain.RequestOwner, ExpectedVersion: unk.Version,
		Resolution: domain.RevisionDeliveryResolveConfirmSucceeded, Reason: "manual confirm",
		MRID: "mr-1", MRIID: "!1", MRURL: rawBrowserURL,
	}); err != nil {
		t.Fatalf("expected valid browser mr_url to succeed and canonicalize, got %v", err)
	}
	detAfter, err := s.MergeTrainItemDetail(t.Context(), it.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if detAfter.Item.MRURL != "https://git.example/mr/1" {
		t.Fatalf("expected canonical mr_url https://git.example/mr/1, got %q", detAfter.Item.MRURL)
	}

	// FinishMergeTrainIntent must reject a conflicting MRIID or MRURL against the pinned MR identity.
	if _, err := s.RecordMergeTrainObservation(t.Context(), it.ID, RecordMergeTrainObservationInput{
		CandidateGen: cand.CandidateGen, BaseRevision: baseRev, HeadRevision: headRev,
		MRState: domain.MergeTrainMRStateOpen, CIStatus: domain.MergeTrainCIPassed,
		NextState: domain.MergeTrainStateMerging,
	}); err != nil {
		t.Fatal(err)
	}
	mg, _, err := s.BeginMergeTrainIntent(t.Context(), BeginMergeTrainIntentInput{
		ItemID: it.ID, Action: domain.MergeTrainIntentMergeMR, IntentKey: uuid.NewV4().String(),
		CandidateGen: cand.CandidateGen, ExpectedBaseRevision: baseRev, ExpectedHeadRevision: headRev, ExpectedApprovalVer: 1,
		MRID: "mr-1", MRIID: "!1", MRURL: "https://git.example/mr/1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.FinishMergeTrainIntent(t.Context(), mg.ID, FinishMergeTrainIntentInput{
		State: domain.RevisionDeliveryStateSucceeded, MRID: "mr-1", MRIID: "!999",
		MergedRevision: "3333333333333333333333333333333333333333",
	}); err == nil {
		t.Fatal("expected FinishMergeTrainIntent to reject conflicting MRIID against pinned MR identity")
	}
}

func TestCanonicalPublicMRURL(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://[2001:0DB8:0:0:0:0:0:1]:443/mr/1", "https://[2001:db8::1]/mr/1"},
		{"https://[fe80:0::1%25Eth0]:443/mr/1", "https://[fe80::1%25Eth0]/mr/1"},
		{"https://GIT.EXAMPLE:8443/mr/1", "https://git.example:8443/mr/1"},
		{"https://git.local/mr/%31", "https://git.local/mr/1"},
		{"https://git.local/group%2fsub/%7euser/mr/%31", "https://git.local/group%2Fsub/~user/mr/1"},
		{"https://git.local/café%2Fsub/mr/%31", "https://git.local/caf%C3%A9%2Fsub/mr/1"},
		{"https://git.local/caf%c3%a9%2fsub/mr/1", "https://git.local/caf%C3%A9%2Fsub/mr/1"},
	} {
		if got, ok := domain.CanonicalPublicMRURL(tc.raw); !ok || got != tc.want {
			t.Fatalf("CanonicalPublicMRURL(%q) = %q, ok=%v; want %q", tc.raw, got, ok, tc.want)
		}
	}
}
