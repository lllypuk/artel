package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func setupBindingUpdateTestEnv(t *testing.T) (runtimeTestCatalog, *store.Store, local.Paths, string, *app.ACPRuntime, *app.ProjectReadiness, *app.ProjectAttachmentService) {
	t.Helper()
	cat, _ := makeSentinelCatalog(t)
	dataDir := makePrivateDir(t, t.TempDir(), "artel-data")
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: filepath.Join(dataDir, "owner.token")}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	svc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	return cat, st, paths, instance, rt, readiness, svc
}

func TestProjectBindingUpdateLiveRefreshReplayAndDurableInvalidRepair(t *testing.T) {
	cat, st, paths, instance, rt, readiness, svc := setupBindingUpdateTestEnv(t)

	repoDir, headSHA := initCleanGitRepoDir(t, t.TempDir(), "repo-upd")
	attachKey := uuid.NewV4().String()
	attachReq := app.AttachProjectRequest{
		Name:         "demo",
		RootPath:     repoDir,
		ExpectedHead: headSHA,
		Coordinator:  app.AttachProfileSelection{Name: "coord", Version: cat.coord.Version()},
		Developer:    app.AttachProfileSelection{Name: "dev", Version: cat.dev.Version()},
	}
	attRes, err := svc.Attach(t.Context(), attachKey, http.MethodPost, "/v1/projects/attach", attachReq)
	if err != nil || attRes.Status != http.StatusCreated {
		t.Fatalf("Attach failed: status=%d err=%v", attRes.Status, err)
	}
	var attReceipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(attRes.Body, &attReceipt); err != nil {
		t.Fatal(err)
	}
	projID := attReceipt.Project.ID

	repBefore, err := readiness.Check(t.Context(), projID)
	if err != nil || !repBefore.Ready || repBefore.Configured.BindingVersion == nil || *repBefore.Configured.BindingVersion != 1 {
		t.Fatalf("readiness before update: ready=%v cfg=%+v err=%v", repBefore.Ready, repBefore.Configured, err)
	}

	// Update binding live: enable revmux + review + delivery_checks without restarting arteld.
	revmuxMode := domain.ReviewModeRevmux
	updKey := uuid.NewV4().String()
	updRes, err := svc.UpdateBinding(t.Context(), updKey, http.MethodPatch, "/v1/projects/"+projID+"/binding", projID, app.UpdateProjectBindingRequest{
		ExpectedBindingVersion: 1,
		ExpectedProjectVersion: attReceipt.Project.Version,
		ReviewMode:             &revmuxMode,
		Review:                 &app.AttachProfileSelection{Name: "revmux", Version: cat.rev.Version()},
		DeliveryChecks:         &app.AttachProfileSelection{Name: "checks", Version: cat.checks.Version()},
	})
	if err != nil || updRes.Status != http.StatusOK {
		t.Fatalf("UpdateBinding failed: status=%d err=%v", updRes.Status, err)
	}
	snap := rt.Snapshot()
	liveProj, ok := snap.Resolved.Config.Projects[projID]
	if !ok || liveProj.Review == nil || liveProj.DeliveryChecks == nil {
		t.Fatalf("ACPRuntime did not activate updated review/delivery_checks live: ok=%v proj=%+v", ok, liveProj)
	}
	repAfter, err := readiness.Check(t.Context(), projID)
	if err != nil {
		t.Fatal(err)
	}
	assertUpdatedRevmuxReadiness(t, repAfter)

	// Replaying historical v1 Attach receipt after v1->v2 update must still succeed cleanly.
	if replayRes, err := svc.Attach(t.Context(), attachKey, http.MethodPost, "/v1/projects/attach", attachReq); err != nil || string(replayRes.Body) != string(attRes.Body) {
		t.Fatalf("historical attach replay failed after v1->v2 update: err=%v", err)
	}

	assertDurableInvalidRepairViaUpdateBinding(t, st, paths, instance, cat.cfg, projID)
}

func assertUpdatedRevmuxReadiness(t *testing.T, rep app.ProjectReadinessReport) {
	t.Helper()
	if !rep.Ready || rep.Configured.ReviewMode != domain.ReviewModeRevmux || !rep.Configured.RevmuxConfigured {
		t.Fatalf("expected ready revmux after update, got ready=%v cfg=%+v", rep.Ready, rep.Configured)
	}
	if rep.Configured.BindingVersion == nil || *rep.Configured.BindingVersion != 2 || rep.Configured.DeliveryChecksProfile == nil {
		t.Fatalf("expected binding_version=2 and delivery_checks profile, got %+v", rep.Configured)
	}
}

func assertDurableInvalidRepairViaUpdateBinding(t *testing.T, st *store.Store, paths local.Paths, instance string, baseCfg acp.Config, projID string) {
	t.Helper()
	brokenCfg := acp.CloneConfig(baseCfg)
	delete(brokenCfg.ReviewProfiles, "revmux")
	rtBroken, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, brokenCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readinessBroken := app.NewProjectReadinessWithRuntime(st, paths, instance, rtBroken)
	svcBroken := app.NewProjectAttachmentService(st, rtBroken, readinessBroken, paths, instance, nil)
	repBroken, err := readinessBroken.Check(t.Context(), projID)
	if err != nil {
		t.Fatal(err)
	}
	if repBroken.Ready || repBroken.Configured.BindingSource != app.BindingSourceDurableInvalid {
		t.Fatalf("expected durable_invalid, got ready=%v src=%s", repBroken.Ready, repBroken.Configured.BindingSource)
	}
	if repBroken.Configured.BindingVersion == nil || *repBroken.Configured.BindingVersion != 2 {
		t.Fatalf("expected binding_version=2 on durable_invalid, got %+v", repBroken.Configured.BindingVersion)
	}
	coordMode := domain.ReviewModeCoordinator
	repairRes, err := svcBroken.UpdateBinding(t.Context(), uuid.NewV4().String(), http.MethodPatch, "/v1/projects/"+projID+"/binding", projID, app.UpdateProjectBindingRequest{
		ExpectedBindingVersion: 2,
		ExpectedProjectVersion: repBroken.Project.Version,
		ReviewMode:             &coordMode,
		ClearReview:            true,
	})
	if err != nil || repairRes.Status != http.StatusOK {
		t.Fatalf("durable_invalid repair failed: status=%d err=%v", repairRes.Status, err)
	}
	repRepaired, err := readinessBroken.Check(t.Context(), projID)
	if err != nil || !repRepaired.Ready || repRepaired.Configured.BindingSource != app.BindingSourceDurable {
		t.Fatalf("expected repaired durable binding, got ready=%v src=%s err=%v", repRepaired.Ready, repRepaired.Configured.BindingSource, err)
	}
	if repRepaired.Configured.BindingVersion == nil || *repRepaired.Configured.BindingVersion != 3 {
		t.Fatalf("expected binding_version=3 after repair, got %+v", repRepaired.Configured.BindingVersion)
	}
}

func TestProjectBindingUpdateRejectsRepoIdentityChangeAndHandlesConcurrentIdempotentReplay(t *testing.T) {
	cat, st, _, _, _, _, svc := setupBindingUpdateTestEnv(t)

	repoA, headA := initCleanGitRepoDir(t, t.TempDir(), "repo-a")
	repoB, _ := initCleanGitRepoDir(t, t.TempDir(), "repo-b")
	attRes, err := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		Name:         "identity-test",
		RootPath:     repoA,
		ExpectedHead: headA,
		Developer:    app.AttachProfileSelection{Name: "dev", Version: cat.dev.Version()},
	})
	if err != nil {
		t.Fatalf("Attach failed: %v", err)
	}
	var att domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(attRes.Body, &att); err != nil {
		t.Fatal(err)
	}

	// Concurrent identical PATCH calls with the SAME Idempotency-Key must both
	// succeed via in-lock receipt replay instead of the second failing with stale version.
	sameKey := uuid.NewV4().String()
	maxC := 2
	req := app.UpdateProjectBindingRequest{
		ExpectedBindingVersion: 1,
		MaxConcurrentRequests:  &maxC,
	}
	var (
		wg   sync.WaitGroup
		res1 store.Result
		res2 store.Result
		err1 error
		err2 error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		res1, err1 = svc.UpdateBinding(t.Context(), sameKey, http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", att.Project.ID, req)
	}()
	go func() {
		defer wg.Done()
		res2, err2 = svc.UpdateBinding(t.Context(), sameKey, http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", att.Project.ID, req)
	}()
	wg.Wait()
	if err1 != nil || err2 != nil {
		t.Fatalf("concurrent identical UpdateBinding failed: err1=%v err2=%v", err1, err2)
	}
	if string(res1.Body) != string(res2.Body) || res1.Status != http.StatusOK || res2.Status != http.StatusOK {
		t.Fatalf("concurrent identical UpdateBinding returned divergent receipts: %d/%s vs %d/%s", res1.Status, res1.Body, res2.Status, res2.Body)
	}

	// If project root_path moves to a different repository, update-binding MUST NOT
	// silently overwrite CanonicalRoot/RepoCommonDir and re-activate the new repo.
	if _, err := app.New(st).Execute(t.Context(), uuid.NewV4().String(), http.MethodPatch, "/v1/projects/"+att.Project.ID, app.Command{
		Action:          app.EditProject,
		ProjectID:       att.Project.ID,
		ExpectedVersion: att.Project.Version,
		RootPath:        &repoB,
	}); err != nil {
		t.Fatalf("EditProject root_path to repoB failed: %v", err)
	}
	maxC3 := 3
	_, err = svc.UpdateBinding(t.Context(), uuid.NewV4().String(), http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", att.Project.ID, app.UpdateProjectBindingRequest{
		ExpectedBindingVersion: 2,
		MaxConcurrentRequests:  &maxC3,
	})
	if err == nil || !strings.Contains(err.Error(), "project repository identity changed") {
		t.Fatalf("expected repo identity change conflict on UpdateBinding, got %v", err)
	}
	curBinding, ok, err := st.ProjectACPBinding(t.Context(), att.Project.ID)
	if err != nil || !ok || curBinding.Version != 2 || curBinding.CanonicalRoot != repoA {
		t.Fatalf("binding must remain unchanged after repo identity rejection: ok=%v binding=%+v err=%v", ok, curBinding, err)
	}
}

func TestReadinessStaleSnapshotAttachUpgradeAcceptanceGuardAndCreateVersionPin(t *testing.T) {
	cat, st, paths, instance, rt, readiness, svc := setupBindingUpdateTestEnv(t)

	// 1. Existing unbound project with required acceptance_checks cannot attach+upgrade without compatible delivery_checks.
	repo1, head1 := initCleanGitRepoDir(t, t.TempDir(), "repo-acc-attach")
	pName := "acc-unbound"
	pRes, err := app.New(st).Execute(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     &pName,
		RootPath: &repo1,
		AcceptanceChecks: &[]domain.AcceptanceCheckSpec{
			{ID: "unit", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var regProj domain.Project
	if err := json.Unmarshal(pRes.Body, &regProj); err != nil {
		t.Fatal(err)
	}
	revMode := domain.ReviewModeRevmux
	_, attachErr := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		ProjectID:              regProj.ID,
		ExpectedProjectVersion: regProj.Version,
		RootPath:               repo1,
		ExpectedHead:           head1,
		ReviewMode:             &revMode,
		UpgradeReviewMode:      true,
		Developer:              app.AttachProfileSelection{Name: "dev", Version: cat.dev.Version()},
		Review:                 &app.AttachProfileSelection{Name: "revmux", Version: cat.rev.Version()},
	})
	if attachErr == nil {
		t.Fatal("expected first-attachment upgrade without compatible delivery_checks to fail closed")
	}
	stillUnbound, _, err := st.Project(t.Context(), regProj.ID)
	if err != nil || stillUnbound.ReviewMode != domain.ReviewModeCoordinator || stillUnbound.Version != 1 {
		t.Fatalf("failed attach upgrade must leave project untouched, got %+v err=%v", stillUnbound, err)
	}

	// 2. Attach with compatible delivery_checks succeeds; then test stale snapshot detection & create policy version pinning.
	attRes, err := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		ProjectID:              regProj.ID,
		ExpectedProjectVersion: regProj.Version,
		RootPath:               repo1,
		ExpectedHead:           head1,
		ReviewMode:             &revMode,
		UpgradeReviewMode:      true,
		Developer:              app.AttachProfileSelection{Name: "dev", Version: cat.dev.Version()},
		Review:                 &app.AttachProfileSelection{Name: "revmux", Version: cat.rev.Version()},
		DeliveryChecks:         &app.AttachProfileSelection{Name: "checks", Version: cat.checks.Version()},
	})
	if err != nil {
		t.Fatalf("Attach with compatible delivery_checks failed: %v", err)
	}
	var att domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(attRes.Body, &att); err != nil {
		t.Fatal(err)
	}

	assertReadinessStaleSnapshotAndCreateVersionPins(t, st, paths, instance, rt, readiness, svc, att, head1)
	assertPreflightUsesSynchronizedBindingInPostCommitGap(t, readiness, svc, cat)
}

func assertReadinessStaleSnapshotAndCreateVersionPins(
	t *testing.T,
	st *store.Store,
	paths local.Paths,
	instance string,
	rt *app.ACPRuntime,
	readiness *app.ProjectReadiness,
	svc *app.ProjectAttachmentService,
	att domain.ProjectAttachmentReceipt,
	head1 string,
) {
	t.Helper()
	// Capture frozen v1 runtime snapshot before bumping binding to v2.
	staleSnap := rt.Snapshot()
	var midGapRep app.ProjectReadinessReport
	app.SetAttachAfterCommitHookForTest(svc, func(hookCtx context.Context) error {
		var rErr error
		midGapRep, rErr = readiness.Check(hookCtx, att.Project.ID)
		return rErr
	})
	maxC := 2
	if _, err := svc.UpdateBinding(t.Context(), uuid.NewV4().String(), http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", att.Project.ID, app.UpdateProjectBindingRequest{
		ExpectedBindingVersion: 1,
		MaxConcurrentRequests:  &maxC,
	}); err != nil {
		t.Fatalf("UpdateBinding v1->v2 failed: %v", err)
	}
	app.SetAttachAfterCommitHookForTest(svc, nil)
	// During the post-commit gap, live readiness auto-synchronizes and returns consistent v2 config + v2 version.
	if !midGapRep.Ready || midGapRep.Configured.BindingVersion == nil || *midGapRep.Configured.BindingVersion != 2 ||
		midGapRep.Configured.MaxConcurrentRequests == nil || *midGapRep.Configured.MaxConcurrentRequests != 2 {
		t.Fatalf("mid-gap live readiness must sync v2 config + v2 version, got ready=%v cfg=%+v", midGapRep.Ready, midGapRep.Configured)
	}
	// If runtime refresh is unavailable/lagged (frozen v1 snapshot vs SQLite v2 binding),
	// readiness MUST fail closed (ready=false, binding_snapshot_stale) and never report ready=true.
	staleReadiness := app.NewProjectReadinessWithFrozenSnapshotForTest(st, paths, instance, staleSnap)
	staleRep, err := staleReadiness.Check(t.Context(), att.Project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if staleRep.Ready {
		t.Fatalf("readiness with stale v1 snapshot and SQLite v2 binding MUST NOT report ready=true: %+v", staleRep)
	}
	hasStaleIssue := false
	for _, iss := range staleRep.Checks.ACP.Issues {
		if iss.Code == "binding_snapshot_stale" {
			hasStaleIssue = true
			break
		}
	}
	if !hasStaleIssue {
		t.Fatalf("expected binding_snapshot_stale issue on frozen v1 snapshot, got %+v", staleRep.Checks.ACP.Issues)
	}

	// 3. CreateRequest pinning stale ExpectedProjectVersion or ExpectedBindingVersion fails closed with conflict.
	ws := app.NewRequestWorkspaces(st, paths.DataDir)
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:              att.Project.ID,
		Goal:                   "Stale binding version",
		ExpectedHead:           head1,
		ExpectedProjectVersion: att.Project.Version,
		ExpectedBindingVersion: 1, // stale (now 2)
	}); err == nil || !strings.Contains(err.Error(), "binding changed") {
		t.Fatalf("expected conflict on stale ExpectedBindingVersion, got %v", err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:              att.Project.ID,
		Goal:                   "Stale project version",
		ExpectedHead:           head1,
		ExpectedProjectVersion: 1, // stale (now 2 after upgrade)
		ExpectedBindingVersion: 2,
	}); err == nil || !strings.Contains(err.Error(), "project policy changed") {
		t.Fatalf("expected conflict on stale ExpectedProjectVersion, got %v", err)
	}

	// 4. Committed create with ExpectedProjectVersion/ExpectedBindingVersion MUST replay cleanly
	//    with the same Idempotency-Key even when the caller omits those precondition fields on retry.
	createKey := uuid.NewV4().String()
	createdRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey, store.RequestInput{
		ProjectID:              att.Project.ID,
		Goal:                   "Pinned create replay",
		ExecutionMode:          domain.ExecutionModeDirect,
		ExpectedHead:           head1,
		ExpectedProjectVersion: att.Project.Version,
		ExpectedBindingVersion: 2,
	})
	if err != nil {
		t.Fatalf("pinned create failed: %v", err)
	}
	replayedRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey, store.RequestInput{
		ProjectID:     att.Project.ID,
		Goal:          "Pinned create replay",
		ExecutionMode: domain.ExecutionModeDirect,
		ExpectedHead:  head1,
	})
	if err != nil || string(replayedRes.Body) != string(createdRes.Body) {
		t.Fatalf("committed replay without version pins failed or diverged: err=%v got=%s want=%s", err, replayedRes.Body, createdRes.Body)
	}
}

func assertPreflightUsesSynchronizedBindingInPostCommitGap(
	t *testing.T,
	readiness *app.ProjectReadiness,
	svc *app.ProjectAttachmentService,
	cat runtimeTestCatalog,
) {
	t.Helper()
	repo2, head2 := initCleanGitRepoDir(t, t.TempDir(), "repo-preflight-gap")
	attRes, err := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		Name:           "preflight-gap",
		RootPath:       repo2,
		ExpectedHead:   head2,
		Developer:      app.AttachProfileSelection{Name: "dev", Version: cat.dev.Version()},
		DeliveryChecks: &app.AttachProfileSelection{Name: "checks", Version: cat.checks.Version()},
	})
	if err != nil {
		t.Fatalf("Attach preflight-gap: %v", err)
	}
	var att domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(attRes.Body, &att); err != nil {
		t.Fatal(err)
	}
	var gapPreflight app.ProjectPreflightReport
	app.SetAttachAfterCommitHookForTest(svc, func(hookCtx context.Context) error {
		var pErr error
		gapPreflight, pErr = readiness.Preflight(hookCtx, att.Project.ID, []string{"unit"})
		return pErr
	})
	if _, err := svc.UpdateBinding(t.Context(), uuid.NewV4().String(), http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", att.Project.ID, app.UpdateProjectBindingRequest{
		ExpectedBindingVersion: 1,
		ClearDeliveryChecks:    true,
	}); err != nil {
		t.Fatalf("UpdateBinding clear delivery_checks: %v", err)
	}
	app.SetAttachAfterCommitHookForTest(svc, nil)
	if gapPreflight.Ready {
		t.Fatalf("Preflight --check unit during post-commit gap after clearing delivery_checks MUST NOT report ready=true: %+v", gapPreflight)
	}
}

func TestClaimSkipsStaleBindingVersionAndCreateRecomputesResearchAfterBindingUpdate(t *testing.T) {
	cat, nativeRes := makeResearchEnabledRuntimeCatalog(t)
	dataDir := makePrivateDir(t, t.TempDir(), "artel-data-res")
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: filepath.Join(dataDir, "owner.token")}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	svc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)

	repo, head := initCleanGitRepoDir(t, t.TempDir(), "repo-claim-research")
	attRes, err := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		Name:         "claim-research",
		RootPath:     repo,
		ExpectedHead: head,
		Coordinator:  app.AttachProfileSelection{Name: "coord", Version: cat.coord.Version()},
		Developer:    app.AttachProfileSelection{Name: "dev", Version: cat.dev.Version()},
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	var att domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(attRes.Body, &att); err != nil {
		t.Fatal(err)
	}

	// 1. Live UpdateBinding enables native research right before create acquires workspace lock:
	//    create with RequirePlanApproval=true must recompute ResearchUnavailable=false (NOT stick to research_blocked).
	ws := app.NewRequestWorkspacesWithRuntime(st, paths.DataDir, rt)
	ws.SetBeforeMutateLockHookForTest(func(target store.RequestTarget) {
		if target.Action != "create" {
			return
		}
		_, _ = svc.UpdateBinding(t.Context(), uuid.NewV4().String(), http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", att.Project.ID, app.UpdateProjectBindingRequest{
			ExpectedBindingVersion: 1,
			Research:               &app.AttachProfileSelection{Name: "res-native", Version: nativeRes.Version()},
		})
	})
	resCreate, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:           att.Project.ID,
		Goal:                "Plan approval with newly enabled research",
		RequirePlanApproval: true,
		ExpectedHead:        head,
	})
	if err != nil {
		t.Fatalf("create with concurrent research enablement failed: %v", err)
	}
	var created domain.Request
	if err := json.Unmarshal(resCreate.Body, &created); err != nil {
		t.Fatal(err)
	}
	if created.PlanApproval == nil || created.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("expected pending_proposal after concurrent research enablement, got %+v", created.PlanApproval)
	}
	// Caller pinning stale ExpectedBindingVersion=1 when SQLite is at v2 MUST fail closed (409).
	ws.SetBeforeMutateLockHookForTest(nil)
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:              att.Project.ID,
		Goal:                   "Stale research pin",
		RequirePlanApproval:    true,
		ExpectedHead:           head,
		ExpectedBindingVersion: 1,
	}); err == nil || !strings.Contains(err.Error(), "binding changed") {
		t.Fatalf("expected 409 binding changed on stale pin with RequirePlanApproval, got %v", err)
	}

	// 2. ClaimProjectWork with stale ExpectedBindingVersion=1 (when SQLite is at v2)
	//    MUST skip cleanly without claiming or blocking the queued work.
	if w, err := st.ClaimProjectWork(t.Context(), att.Project.ID, store.ProjectWorkClaimOptions{
		MaxConcurrent:          1,
		ExpectedBindingVersion: 1,
	}); err != nil || w != nil {
		t.Fatalf("stale ExpectedBindingVersion=1 must skip claim cleanly, got w=%+v err=%v", w, err)
	}
	if w, err := st.ClaimProjectWork(t.Context(), att.Project.ID, store.ProjectWorkClaimOptions{
		MaxConcurrent:          1,
		ExpectedBindingVersion: 2,
	}); err != nil || w == nil {
		t.Fatalf("matching ExpectedBindingVersion=2 must claim queued work, got w=%+v err=%v", w, err)
	}
}
