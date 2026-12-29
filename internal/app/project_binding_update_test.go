package app_test

import (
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
