package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func boolVal(v bool) *bool { return &v }

func setupClosedDeliveryRequest(t *testing.T, s *Store, goal string) (projectID, requestID, verifiedRev string, ws RequestWorkspace) {
	t.Helper()
	proj, _ := seed(t, s)
	projectID = proj.ID
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:       projectID,
		Goal:            goal,
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	baseRev := "1111111111111111111111111111111111111111"
	verifiedRev = "2222222222222222222222222222222222222222"
	if _, _, err = s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID:     req.ID,
		ProjectRoot:   proj.RootPath,
		RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision:  baseRev,
		Branch:        RequestWorkspaceBranchPrefix + req.ID,
		WorktreePath:  "/tmp/worktrees/" + req.ID,
		State:         RequestWorkspaceBinding,
	}); err != nil {
		t.Fatalf("pin workspace: %v", err)
	}
	ws, err = s.MarkRequestWorkspaceReady(t.Context(), req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3", AdminGitDir: filepath.Join(proj.RootPath, ".git", "worktrees", req.ID), AdminMarker: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatalf("mark workspace ready: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "Implement change"})
	if err != nil {
		t.Fatalf("add card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatalf("dev start: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: 2, Revision: verifiedRev}); err != nil {
		t.Fatalf("dev submit: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"}); err != nil {
		t.Fatalf("coord accept: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Revision:     verifiedRev,
		Verification: "all tests pass",
		Summary:      "Implemented verified local revision.",
	}); err != nil {
		t.Fatalf("close request: %v", err)
	}
	return projectID, req.ID, verifiedRev, ws
}

func assertPrepareForbidden(t *testing.T, s *Store, requestID, verifiedRev string, actions ...domain.DeliveryAction) {
	t.Helper()
	for _, action := range actions {
		_, err := s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
			RequestID:        requestID,
			IdempotencyKey:   uuid.NewV4().String(),
			Action:           action,
			ExpectedRevision: verifiedRev,
		})
		var dErr *domain.Error
		if !errors.As(err, &dErr) || dErr.Code != "forbidden" {
			t.Fatalf("action %s: expected forbidden, got %v", action, err)
		}
	}
}

func assertBeginRejected(t *testing.T, s *Store, in BeginRevisionDeliveryInput, wantCode string) {
	t.Helper()
	_, err := s.BeginRevisionDelivery(t.Context(), in)
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != wantCode {
		t.Fatalf("begin %s: expected %s, got %v", in.Action, wantCode, err)
	}
}

func TestDeliveryPolicyDefaultsNarrowingAndRevocationClamping(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	// Goal text explicitly asking for push/PR/merge/release must never widen permissions.
	projectID, requestID, verifiedRev, _ := setupClosedDeliveryRequest(t, s, "Push branch, open PR, merge to main and publish release immediately")

	projPol, err := s.ProjectDeliveryPolicy(t.Context(), projectID)
	if err != nil || !projPol.Permissions.IsLocalOnly() || projPol.Version != 0 || projPol.RuntimeExternalDeliveryEnabled {
		t.Fatalf("expected local-only default project policy, got %+v err=%v", projPol, err)
	}
	reqPol, err := s.RequestDeliveryPolicy(t.Context(), requestID)
	if err != nil || !reqPol.Effective.IsLocalOnly() {
		t.Fatalf("goal text must not widen effective permissions: %+v err=%v", reqPol, err)
	}

	assertPrepareForbidden(t, s, requestID, verifiedRev, domain.AllDeliveryActions()...)

	// Attempting to widen request beyond project policy fails conflict.
	if _, err := s.SetRequestDeliveryPolicy(t.Context(), requestID, uuid.NewV4().String(), SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0,
		PublishBranch:   boolVal(true),
	}); err == nil {
		t.Fatal("widening request policy beyond project policy must fail")
	}

	// Owner enables publish_branch and create_pull_request on project (leaving merge & release false).
	projKey := uuid.NewV4().String()
	res, err := s.SetProjectDeliveryPolicy(t.Context(), projectID, projKey, SetProjectDeliveryPolicyInput{
		ExpectedVersion:   0,
		PublishBranch:     boolVal(true),
		CreatePullRequest: boolVal(true),
	})
	if err != nil {
		t.Fatalf("set project policy: %v", err)
	}
	replay, err := s.SetProjectDeliveryPolicy(t.Context(), projectID, projKey, SetProjectDeliveryPolicyInput{
		ExpectedVersion:   0,
		PublishBranch:     boolVal(true),
		CreatePullRequest: boolVal(true),
	})
	if err != nil || string(replay.Body) != string(res.Body) {
		t.Fatalf("expected idempotent replay, got %v %s", err, replay.Body)
	}

	// Request narrows create_pull_request to false while keeping publish_branch true.
	if _, err := s.SetRequestDeliveryPolicy(t.Context(), requestID, uuid.NewV4().String(), SetRequestDeliveryPolicyInput{
		ExpectedVersion:   0,
		PublishBranch:     boolVal(true),
		CreatePullRequest: boolVal(false),
	}); err != nil {
		t.Fatalf("set request policy: %v", err)
	}
	if _, err := s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID:        requestID,
		IdempotencyKey:   uuid.NewV4().String(),
		Action:           domain.DeliveryActionPublishBranch,
		ExpectedRevision: verifiedRev,
	}); err != nil {
		t.Fatalf("expected publish_branch allowed, got %v", err)
	}
	assertPrepareForbidden(t, s, requestID, verifiedRev,
		domain.DeliveryActionCreatePullRequest,
		domain.DeliveryActionMergeTargetBranch,
		domain.DeliveryActionRelease,
	)

	// Owner revokes publish_branch on project -> stale request publish_branch=true is immediately clamped.
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), projectID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 1,
		PublishBranch:   boolVal(false),
	}); err != nil {
		t.Fatalf("revoke project publish_branch: %v", err)
	}
	afterRevoke, err := s.RequestDeliveryPolicy(t.Context(), requestID)
	if err != nil || !afterRevoke.Effective.IsLocalOnly() || !slices.Equal(afterRevoke.ClampedByProject, []domain.DeliveryAction{domain.DeliveryActionPublishBranch}) {
		t.Fatalf("expected publish_branch clamped after revocation, got %+v err=%v", afterRevoke, err)
	}
	assertPrepareForbidden(t, s, requestID, verifiedRev, domain.DeliveryActionPublishBranch)
}

func TestRevisionDeliveryRecoveryFenceAndReconciliation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "artel.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	projectID, requestID, verifiedRev, ws := setupClosedDeliveryRequest(t, s, "Deliver verified commit")
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), projectID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0,
		PublishBranch:   boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}

	assertBeginRejected(t, s, BeginRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch,
		ExpectedRevision: "3333333333333333333333333333333333333333", ExpectedWorkspace: ws,
	}, "conflict")

	firstKey := uuid.NewV4().String()
	validIn := BeginRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: firstKey, Action: domain.DeliveryActionPublishBranch,
		ExpectedRevision: verifiedRev, ExpectedWorkspace: ws,
	}
	claimed, err := s.BeginRevisionDelivery(t.Context(), validIn)
	if err != nil {
		t.Fatalf("begin delivery: %v", err)
	}
	assertBeginRejected(t, s, BeginRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch,
		ExpectedRevision: verifiedRev, ExpectedWorkspace: ws,
	}, "conflict")

	// Simulate daemon crash/restart while in_progress.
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

	detail, err := restarted.RevisionDeliveryDetail(t.Context(), requestID, claimed.Delivery.ID)
	if err != nil || detail.Delivery.State != domain.RevisionDeliveryStateUnknown || detail.Delivery.UnknownReason != domain.RevisionDeliveryUnknownDaemonRestart {
		t.Fatalf("expected unknown/daemon_restart after restart, got %+v err=%v", detail, err)
	}
	if detail.Recovery == nil || detail.Recovery.VerifyRevision != verifiedRev {
		t.Fatalf("expected recovery guide with verified revision, got %+v", detail.Recovery)
	}

	// Same key after restart replays recovered unknown receipt; new key is blocked.
	replayed, err := restarted.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: firstKey, Action: domain.DeliveryActionPublishBranch, ExpectedRevision: verifiedRev,
	})
	if err != nil || replayed.Replay == nil {
		t.Fatalf("expected recovered unknown receipt replay for original key, got %+v err=%v", replayed, err)
	}
	assertBeginRejected(t, restarted, BeginRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch,
		ExpectedRevision: verifiedRev, ExpectedWorkspace: ws,
	}, "conflict")

	verifyReconcileAndPaginationAfterRestart(t, restarted, requestID, claimed.Delivery.ID, detail.Delivery.Version, verifiedRev, ws)
}

func verifyReconcileAndPaginationAfterRestart(t *testing.T, s *Store, requestID, deliveryID string, version int64, verifiedRev string, ws RequestWorkspace) {
	t.Helper()
	if _, err := s.ResolveRevisionDelivery(t.Context(), requestID, deliveryID, uuid.NewV4().String(), ResolveRevisionDeliveryInput{
		ExpectedVersion: version,
		Resolution:      domain.RevisionDeliveryResolveConfirmNotApplied,
		Reason:          "Verified remote repository does not contain the branch",
	}); err != nil {
		t.Fatalf("resolve confirm_not_applied: %v", err)
	}

	second, err := s.BeginRevisionDelivery(t.Context(), BeginRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch,
		ExpectedRevision: verifiedRev, ExpectedWorkspace: ws,
	})
	if err != nil {
		t.Fatalf("second begin after confirm_not_applied: %v", err)
	}
	done, err := s.FinishRevisionDelivery(t.Context(), second.Delivery.ID, second.Attempt.ID, FinishRevisionDeliveryInput{
		State:          domain.RevisionDeliveryStateSucceeded,
		ExternalRef:    "refs/heads/artel/request/" + requestID,
		OutcomeSummary: "published verified revision",
	})
	if err != nil || done.State != domain.RevisionDeliveryStateSucceeded {
		t.Fatalf("finish delivery: %+v err=%v", done, err)
	}
	assertBeginRejected(t, s, BeginRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch,
		ExpectedRevision: verifiedRev, ExpectedWorkspace: ws,
	}, "conflict")

	page, err := s.ListRevisionDeliveries(t.Context(), requestID, 0, 10)
	if err != nil || len(page.Deliveries) != 2 {
		t.Fatalf("expected 2 delivery records, got %+v err=%v", page, err)
	}
	emptyPage, err := s.ListRevisionDeliveries(t.Context(), requestID, page.NextAfter, 10)
	if err != nil || len(emptyPage.Deliveries) != 0 || emptyPage.NextAfter != page.NextAfter || emptyPage.HasMore {
		t.Fatalf("empty page must preserve NextAfter=%d, got %+v err=%v", page.NextAfter, emptyPage, err)
	}
}

func TestBeginRevisionDeliveryRejectsWithoutRowAfterRevocationBetweenPrepareAndBegin(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	projectID, requestID, verifiedRev, ws := setupClosedDeliveryRequest(t, s, "Revoke between prepare and begin")
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), projectID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	key := uuid.NewV4().String()
	if _, err := s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: key, Action: domain.DeliveryActionPublishBranch, ExpectedRevision: verifiedRev,
	}); err != nil {
		t.Fatalf("prepare should succeed before revocation: %v", err)
	}
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), projectID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 1, PublishBranch: boolVal(false),
	}); err != nil {
		t.Fatalf("revoke policy: %v", err)
	}

	assertBeginRejected(t, s, BeginRevisionDeliveryInput{
		RequestID: requestID, IdempotencyKey: key, Action: domain.DeliveryActionPublishBranch,
		ExpectedRevision: verifiedRev, ExpectedWorkspace: ws,
	}, "forbidden")

	page, err := s.ListRevisionDeliveries(t.Context(), requestID, 0, 10)
	if err != nil || len(page.Deliveries) != 0 {
		t.Fatalf("revoked BeginRevisionDelivery must not persist any row, got %+v err=%v", page, err)
	}
}

func seedSecondProject(t *testing.T, s *Store) string {
	t.Helper()
	projID := uuid.NewV4().String()
	root := filepath.Join(t.TempDir(), "project-b")
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects", Hash: projID}, func(snap *Snapshot) (Result, *Event, error) {
		p := domain.Project{
			ID:           projID,
			Name:         "ProjectB",
			RootPath:     root,
			ReviewMode:   domain.ReviewModeCoordinator,
			Version:      1,
			QueueVersion: 1,
			CreatedAt:    "2026-12-15T00:00:00Z",
			UpdatedAt:    "2026-12-15T00:00:00Z",
		}
		snap.Projects = append(snap.Projects, p)
		body, marshalErr := json.Marshal(p)
		return Result{Status: 201, Body: body}, &Event{Action: "project.create", ProjectID: projID, Timestamp: p.CreatedAt, Changes: []Change{}}, marshalErr
	})
	if err != nil {
		t.Fatalf("seed project B: %v", err)
	}
	return projID
}

func assertForeignPolicyConflictUnchanged(t *testing.T, s *Store, projectB, key string) {
	t.Helper()
	_, err := s.SetProjectDeliveryPolicy(t.Context(), projectB, key, SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true),
	})
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != "conflict" {
		t.Fatalf("expected conflict reusing in-flight delivery key on project B, got %v", err)
	}
	polB, err := s.ProjectDeliveryPolicy(t.Context(), projectB)
	if err != nil || !polB.Permissions.IsLocalOnly() || polB.Version != 0 {
		t.Fatalf("project B policy must remain unchanged after rejected key reuse, got %+v err=%v", polB, err)
	}
}

func TestDeliveryIdempotencyReservationBlocksForeignMutationAndPreservesReceipt(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "artel.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	projectA, requestA, verifiedRev, wsA := setupClosedDeliveryRequest(t, s, "Reserve idempotency key globally")
	projectB := seedSecondProject(t, s)
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), projectA, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true), CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Begin delivery on project A with key K; foreign mutation on project B with K
	// must be rejected (409) leaving B unchanged, while identical retry on A gets 409 in-progress.
	keyA := uuid.NewV4().String()
	claimed, err := s.BeginRevisionDelivery(t.Context(), BeginRevisionDeliveryInput{
		RequestID: requestA, IdempotencyKey: keyA, Action: domain.DeliveryActionPublishBranch,
		ExpectedRevision: verifiedRev, ExpectedWorkspace: wsA,
	})
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	assertForeignPolicyConflictUnchanged(t, s, projectB, keyA)
	if _, err := s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID: requestA, IdempotencyKey: keyA, Action: domain.DeliveryActionPublishBranch, ExpectedRevision: verifiedRev,
	}); err == nil {
		t.Fatal("identical retry while in_progress must return conflict, not status 0")
	}

	// Finish A replaces reservation with final receipt; replay returns saved succeeded receipt.
	done, err := s.FinishRevisionDelivery(t.Context(), claimed.Delivery.ID, claimed.Attempt.ID, FinishRevisionDeliveryInput{
		State: domain.RevisionDeliveryStateSucceeded, ExternalRef: "refs/heads/artel/request/" + requestA, OutcomeSummary: "ok",
	})
	if err != nil || done.State != domain.RevisionDeliveryStateSucceeded {
		t.Fatalf("finish A: %+v err=%v", done, err)
	}
	plan, err := s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID: requestA, IdempotencyKey: keyA, Action: domain.DeliveryActionPublishBranch, ExpectedRevision: verifiedRev,
	})
	if err != nil || plan.Replay == nil || plan.Replay.Status != 200 {
		t.Fatalf("expected 200 replay of finalized receipt for key A, got %+v err=%v", plan, err)
	}
	assertForeignPolicyConflictUnchanged(t, s, projectB, keyA)

	// 2. Interrupted delivery with key K2: foreign mutation on B rejected before restart,
	// RecoverRevisionDeliveries atomically replaces reservation with unknown/daemon_restart receipt.
	keyA2 := uuid.NewV4().String()
	if _, err := s.BeginRevisionDelivery(t.Context(), BeginRevisionDeliveryInput{
		RequestID: requestA, IdempotencyKey: keyA2, Action: domain.DeliveryActionCreatePullRequest,
		ExpectedRevision: verifiedRev, ExpectedWorkspace: wsA,
	}); err != nil {
		t.Fatalf("begin A PR: %v", err)
	}
	assertForeignPolicyConflictUnchanged(t, s, projectB, keyA2)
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
	plan2, err := restarted.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID: requestA, IdempotencyKey: keyA2, Action: domain.DeliveryActionCreatePullRequest, ExpectedRevision: verifiedRev,
	})
	if err != nil || plan2.Replay == nil || plan2.Replay.Status != 200 {
		t.Fatalf("expected 200 replay of recovered unknown receipt after restart, got %+v err=%v", plan2, err)
	}
	var recovered domain.RevisionDelivery
	if err := json.Unmarshal(plan2.Replay.Body, &recovered); err != nil || recovered.State != domain.RevisionDeliveryStateUnknown || recovered.UnknownReason != domain.RevisionDeliveryUnknownDaemonRestart {
		t.Fatalf("unexpected recovered receipt body: %s err=%v", plan2.Replay.Body, err)
	}
	assertForeignPolicyConflictUnchanged(t, restarted, projectB, keyA2)
}

// Observable failure: delivery policy validation for a closed review_flow_v1
// request must match RequestResult.Cards against the passed revmux review's
// pre-close card versions, NOT the post-close final done card versions.
func TestDeliveryPolicyReviewFlowMatchesPreClosePassedReviewCards(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startReviewFlowWithReadyWorkspace()
	headRev := "2222222222222222222222222222222222222222"
	card := b.addAcceptedReviewFlowCard(reqID, "Deliverable card", headRev)
	preCloseVersion := card.Version // accepted version (4)

	zero := 0
	passedReview := runReviewFlowRevmuxRound(t, b, reqID, headRev, "verified", cardVersionTokens(card), ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources(),
	})
	closeRes := b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{
		Revision: headRev, Verification: "verified", Summary: "ready for delivery",
	})
	var closed domain.Request
	if err := json.Unmarshal(closeRes.Body, &closed); err != nil {
		t.Fatal(err)
	}
	postCloseCard := readStoreCard(t, b.s, reqID, card.ID)
	if postCloseCard.State != "done" || postCloseCard.Version != preCloseVersion+1 {
		t.Fatalf("expected post-close done card at version %d, got %+v", preCloseVersion+1, postCloseCard)
	}

	if _, err := b.s.SetProjectDeliveryPolicy(t.Context(), b.projectID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := b.s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID:        reqID,
		IdempotencyKey:   uuid.NewV4().String(),
		Action:           domain.DeliveryActionPublishBranch,
		ExpectedRevision: headRev,
	})
	if err != nil {
		t.Fatalf("PrepareRevisionDelivery must succeed against pre-close passed review snapshot: %v", err)
	}
	if !slices.Equal(plan.Cards, passedReview.Cards) || len(plan.Cards) != 1 || plan.Cards[0].Version != preCloseVersion {
		t.Fatalf("PrepareRevisionDelivery cards mismatch: got %+v want passed review pre-close %+v", plan.Cards, passedReview.Cards)
	}

	// Prove negative boundary: if Result.Cards mistakenly carried post-close
	// final card versions, PrepareRevisionDelivery must reject as stale review.
	if _, err := b.s.db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.result.cards[0].version',?) WHERE id=?`, postCloseCard.Version, reqID); err != nil {
		t.Fatal(err)
	}
	_, err = b.s.PrepareRevisionDelivery(t.Context(), PrepareRevisionDeliveryInput{
		RequestID:        reqID,
		IdempotencyKey:   uuid.NewV4().String(),
		Action:           domain.DeliveryActionPublishBranch,
		ExpectedRevision: headRev,
	})
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != "conflict" {
		t.Fatalf("expected conflict when Result.Cards carries post-close version instead of passed review version, got %v", err)
	}
}
