package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

type waveServiceFixture struct {
	st        *store.Store
	paths     local.Paths
	instance  string
	rt        *app.ACPRuntime
	readiness *app.ProjectReadiness
	attachSvc *app.ProjectAttachmentService
	waveSvc   *app.WaveService
	marker    string
	cat       acp.Config
}

func newWaveServiceFixture(t *testing.T) waveServiceFixture {
	t.Helper()
	dataDir := makePrivateDir(t, t.TempDir(), "wave-data")
	tokenFile := filepath.Join(dataDir, "token")
	if _, err := local.InitToken(tokenFile); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	testCat, marker := makeSentinelCatalog(t)
	paths := local.Paths{DataDir: dataDir, TokenFile: tokenFile}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, testCat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	waveSvc := app.NewWaveService(st, attachSvc, readiness, nil)
	return waveServiceFixture{
		st:        st,
		paths:     paths,
		instance:  instance,
		rt:        rt,
		readiness: readiness,
		attachSvc: attachSvc,
		waveSvc:   waveSvc,
		marker:    marker,
		cat:       testCat.cfg,
	}
}

func setupWaveServiceFixture(t *testing.T) (
	st *store.Store,
	attachSvc *app.ProjectAttachmentService,
	waveSvc *app.WaveService,
	marker string,
	cat acp.Config,
) {
	t.Helper()
	f := newWaveServiceFixture(t)
	return f.st, f.attachSvc, f.waveSvc, f.marker, f.cat
}

func registerUnboundWaveProject(t *testing.T, st *store.Store, name, root string, mode domain.ReviewMode) domain.Project {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	proj := domain.Project{
		ID:           uuid.NewV4().String(),
		Name:         name,
		RootPath:     root,
		ReviewMode:   mode,
		Version:      1,
		QueueVersion: 1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if _, err := st.Apply(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPost, Path: "/v1/projects", Hash: proj.ID,
	}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		snap.Projects = append(snap.Projects, proj)
		body, err := json.Marshal(proj)
		if err != nil {
			return store.Result{}, nil, err
		}
		return store.Result{Status: http.StatusCreated, Body: body}, &store.Event{
			Action: "project.create", ProjectID: proj.ID, Timestamp: now, Changes: []store.Change{},
		}, nil
	}); err != nil {
		t.Fatalf("register unbound project %s: %v", name, err)
	}
	return proj
}

func mustAttachWaveFixtureProject(t *testing.T, svc *app.ProjectAttachmentService, name, root string, limit int) domain.ProjectAttachmentReceipt {
	t.Helper()
	revmuxMode := domain.ReviewModeRevmux
	res, err := svc.Attach(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects/attach", app.AttachProjectRequest{
		Name:                  name,
		RootPath:              root,
		ReviewMode:            &revmuxMode,
		Coordinator:           app.AttachProfileSelection{Name: "coord"},
		Developer:             app.AttachProfileSelection{Name: "dev"},
		Review:                &app.AttachProfileSelection{Name: "revmux"},
		MaxConcurrentRequests: limit,
	})
	if err != nil {
		t.Fatalf("attach %s failed: %v", name, err)
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(res.Body, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

func TestWaveServicePreviewPartialBlockedWEBAndSelectiveReapproval(t *testing.T) {
	st, attachSvc, waveSvc, marker, cat := setupWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "wave-repos")

	hubRoot, hubHead := initCleanGitRepoDir(t, reposDir, "hub")
	dppRoot, dppHead := initCleanGitRepoDir(t, reposDir, "dpp")
	ffsRoot, ffsHead := initCleanGitRepoDir(t, reposDir, "ffs")
	webRoot, webHead := initCleanGitRepoDir(t, reposDir, "web")

	hubReceipt := mustAttachWaveFixtureProject(t, attachSvc, "HUB", hubRoot, 2)
	dppReceipt := mustAttachWaveFixtureProject(t, attachSvc, "DPP", dppRoot, 3)

	revmuxMode := domain.ReviewModeRevmux
	coordMode := domain.ReviewModeCoordinator
	specV1 := app.WaveSpecInput{
		Title:   "Cross-project wave 1",
		EpicKey: "wave-pilot-1",
		Projects: []app.WaveProjectInput{
			{Key: "HUB", ProjectID: hubReceipt.Project.ID},
			{Key: "DPP", ProjectID: dppReceipt.Project.ID},
			{
				Key:                   "FFS",
				Name:                  "FFS",
				RootPath:              ffsRoot,
				ReviewMode:            &revmuxMode,
				ExpectedHead:          ffsHead,
				Coordinator:           &app.AttachProfileSelection{Name: "coord"},
				Developer:             &app.AttachProfileSelection{Name: "dev"},
				Review:                &app.AttachProfileSelection{Name: "revmux"},
				MaxConcurrentRequests: 2,
			},
			{
				Key:         "WEB",
				Name:        "WEB",
				RootPath:    webRoot,
				ReviewMode:  &coordMode,
				Coordinator: &app.AttachProfileSelection{Name: "coord"},
				Developer:   &app.AttachProfileSelection{Name: "dev"},
			},
		},
		Items: []app.WaveItemInput{
			{Key: "HUB-2", ProjectKey: "HUB", Goal: "Implement HUB-2", ReviewRequired: true},
			{
				Key:            "DPP-2",
				ProjectKey:     "DPP",
				Goal:           "Implement DPP-2 after HUB-2 merges",
				ReviewRequired: true,
				DependsOn:      []string{"HUB-2"},
				MergeConditions: []app.WaveMergeConditionInput{
					{TargetBranch: "main", RequiredItemKeys: []string{"HUB-2"}, RequiredRevisions: []string{hubHead}},
				},
			},
			{Key: "FFS-1", ProjectKey: "FFS", Goal: "Implement FFS-1", ReviewRequired: true},
			{Key: "WEB-1", ProjectKey: "WEB", Goal: "Implement WEB-1", ReviewRequired: true},
		},
	}

	assertWaveV1PreviewAndNoLeaks(t, st, waveSvc, specV1, hubHead, dppHead, marker, cat)
	assertWaveV1ApproveAndV2Revision(t, st, waveSvc, specV1, webRoot, webHead, marker)
}

func assertWaveV1PreviewAndNoLeaks(
	t *testing.T,
	st *store.Store,
	waveSvc *app.WaveService,
	specV1 app.WaveSpecInput,
	hubHead, dppHead, marker string,
	cat acp.Config,
) {
	t.Helper()
	preview, err := waveSvc.Preview(t.Context(), specV1)
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}
	if preview.ReadyProjects != 4 || preview.BlockedProjects != 0 || preview.PendingAttachments != 1 {
		t.Fatalf("unexpected project preview counts: ready=%d blocked=%d pending=%d",
			preview.ReadyProjects, preview.BlockedProjects, preview.PendingAttachments)
	}
	if preview.ReadyItems != 3 || preview.BlockedItems != 1 {
		t.Fatalf("expected 3 ready items and 1 blocked (WEB-1), got ready=%d blocked=%d",
			preview.ReadyItems, preview.BlockedItems)
	}
	assertWavePreviewItems(t, preview, hubHead, dppHead)
	rawPreview, _ := json.Marshal(preview)
	for _, secret := range []string{"attach-sentinel-cat", "coord-home", "dev-home", "rev-home", "rev-cfg", "fake-acp", "fake-revmux"} {
		if strings.Contains(string(rawPreview), secret) {
			t.Fatalf("wave preview leaked secret %q", secret)
		}
	}
	if preview.Projects[2].Profiles.Coordinator == nil || preview.Projects[2].Profiles.Coordinator.Version != cat.Profiles["coord"].Version() {
		t.Fatalf("expected pinned coordinator profile version on FFS, got %+v", preview.Projects[2].Profiles)
	}
	projectsAfterPreview, err := st.ListProjects(t.Context())
	if err != nil || len(projectsAfterPreview) != 2 {
		t.Fatalf("preview mutated projects: len=%d err=%v", len(projectsAfterPreview), err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("preview executed sentinel executable: %v", err)
	}
}

func assertWavePreviewItems(t *testing.T, preview domain.WaveVersion, hubHead, dppHead string) {
	t.Helper()
	itemByKey := map[string]domain.WaveWorkItem{}
	for _, item := range preview.Items {
		itemByKey[item.Key] = item
	}
	if itemByKey["HUB-2"].Status != domain.WavePreviewReady || itemByKey["HUB-2"].ExpectedBaseRevision != hubHead {
		t.Fatalf("unexpected HUB-2 preview: %+v", itemByKey["HUB-2"])
	}
	if itemByKey["DPP-2"].Status != domain.WavePreviewReady || itemByKey["DPP-2"].ExpectedBaseRevision != dppHead {
		t.Fatalf("unexpected DPP-2 preview: %+v", itemByKey["DPP-2"])
	}
	if len(itemByKey["DPP-2"].MergeConditions) != 1 || itemByKey["DPP-2"].MergeConditions[0].GrantsMergeOrPush {
		t.Fatalf("merge condition must never grant merge/push: %+v", itemByKey["DPP-2"].MergeConditions)
	}
	if itemByKey["DPP-2"].Permissions.AllowsMerge || itemByKey["DPP-2"].Permissions.AllowsPush {
		t.Fatalf("merge condition elevated delivery permissions: %+v", itemByKey["DPP-2"].Permissions)
	}
	if itemByKey["FFS-1"].Status != domain.WavePreviewReady || !itemByKey["FFS-1"].Permissions.AllowsProjectAttach {
		t.Fatalf("unexpected FFS-1 preview: %+v", itemByKey["FFS-1"])
	}
	if itemByKey["WEB-1"].Status != domain.WavePreviewBlocked || len(itemByKey["WEB-1"].Blockers) == 0 || itemByKey["WEB-1"].Blockers[0].Code != "mandatory_review_unavailable" {
		t.Fatalf("expected WEB-1 blocked by mandatory_review_unavailable, got %+v", itemByKey["WEB-1"])
	}
}

func assertWaveV1ApproveAndV2Revision(
	t *testing.T,
	st *store.Store,
	waveSvc *app.WaveService,
	specV1 app.WaveSpecInput,
	webRoot, webHead, marker string,
) {
	t.Helper()
	createRes, err := waveSvc.Create(t.Context(), domain.RequestOwner, uuid.NewV4().String(), "POST", "/v1/waves", specV1)
	if err != nil {
		t.Fatalf("Create wave failed: %v", err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(createRes.Body, &created); err != nil {
		t.Fatal(err)
	}
	decRes, err := waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), "POST", "/v1/waves/"+created.Wave.ID+"/decisions", store.DecideWaveInput{
		ExpectedVersion: 1,
		ExpectedDigest:  created.Version.Digest,
		Decision:        domain.WaveDecisionApproved,
		Comment:         "approve ready parts, keep WEB blocked",
	})
	if err != nil {
		t.Fatalf("Decide v1 failed: %v", err)
	}
	var dec1 domain.WaveDecision
	if err := json.Unmarshal(decRes.Body, &dec1); err != nil {
		t.Fatal(err)
	}
	attachActionsV1 := map[string]domain.WaveAttachmentAction{}
	for _, a := range dec1.AuthorizedAttachments {
		attachActionsV1[a.ProjectKey] = a.Action
	}
	if attachActionsV1["FFS"] != domain.WaveAttachCreateNew || attachActionsV1["WEB"] != domain.WaveAttachBlockedSkipped {
		t.Fatalf("expected FFS=attach_new and blocked WEB=blocked_skipped, got %+v", attachActionsV1)
	}
	projectsAfterDecide, err := st.ListProjects(t.Context())
	if err != nil || len(projectsAfterDecide) != 2 {
		t.Fatalf("07 decide should not attach projects directly: len=%d err=%v", len(projectsAfterDecide), err)
	}
	assertWaveV2RevisionAfterWEBReady(t, waveSvc, created.Wave.ID, specV1, webRoot, webHead, marker)
}

func assertWaveV2RevisionAfterWEBReady(
	t *testing.T,
	waveSvc *app.WaveService,
	waveID string,
	specV1 app.WaveSpecInput,
	webRoot, webHead, marker string,
) {
	t.Helper()
	revmuxMode := domain.ReviewModeRevmux
	specV2 := specV1
	specV2.Projects = append([]app.WaveProjectInput(nil), specV1.Projects...)
	specV2.Projects[3] = app.WaveProjectInput{
		Key:          "WEB",
		Name:         "WEB",
		RootPath:     webRoot,
		ReviewMode:   &revmuxMode,
		ExpectedHead: webHead,
		Coordinator:  &app.AttachProfileSelection{Name: "coord"},
		Developer:    &app.AttachProfileSelection{Name: "dev"},
		Review:       &app.AttachProfileSelection{Name: "revmux"},
	}
	revRes, err := waveSvc.Revise(t.Context(), domain.RequestOwner, waveID, uuid.NewV4().String(), "POST", "/v1/waves/"+waveID+"/versions", app.ReviseWaveRequest{
		ExpectedVersion: 1,
		Title:           specV2.Title,
		EpicKey:         specV2.EpicKey,
		Projects:        specV2.Projects,
		Items:           specV2.Items,
	})
	if err != nil {
		t.Fatalf("Revise v2 failed: %v", err)
	}
	var v2 domain.WaveVersion
	if err := json.Unmarshal(revRes.Body, &v2); err != nil {
		t.Fatal(err)
	}
	if v2.ReadyItems != 4 || v2.BlockedItems != 0 || v2.UnchangedItems != 3 || v2.ChangedItems != 1 {
		t.Fatalf("expected 3 unchanged + 1 changed ready items in v2, got ready=%d blocked=%d unchanged=%d changed=%d",
			v2.ReadyItems, v2.BlockedItems, v2.UnchangedItems, v2.ChangedItems)
	}
	if v2.Diff == nil || v2.Diff.FromVersion != 1 || len(v2.Diff.ChangedItems) != 1 || v2.Diff.ChangedItems[0] != "WEB-1" {
		t.Fatalf("unexpected v2 diff: %+v", v2.Diff)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("wave lifecycle executed sentinel executable: %v", err)
	}
}

func TestWaveServiceRejectsInvalidRefsDuplicatesAndCycles(t *testing.T) {
	_, _, waveSvc, _, _ := setupWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "cycle-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "cycle-a")
	revmuxMode := domain.ReviewModeRevmux
	baseProj := app.WaveProjectInput{
		Key:         "A",
		Name:        "A",
		RootPath:    rootA,
		ReviewMode:  &revmuxMode,
		Coordinator: &app.AttachProfileSelection{Name: "coord"},
		Developer:   &app.AttachProfileSelection{Name: "dev"},
		Review:      &app.AttachProfileSelection{Name: "revmux"},
	}

	cases := []struct {
		name string
		spec app.WaveSpecInput
	}{
		{
			name: "unknown project_key",
			spec: app.WaveSpecInput{
				Title:    "Bad ref",
				Projects: []app.WaveProjectInput{baseProj},
				Items:    []app.WaveItemInput{{Key: "I1", ProjectKey: "MISSING", Goal: "work"}},
			},
		},
		{
			name: "unreferenced project",
			spec: app.WaveSpecInput{
				Title: "Orphan project",
				Projects: []app.WaveProjectInput{
					baseProj,
					{Key: "B", ProjectID: uuid.NewV4().String()},
				},
				Items: []app.WaveItemInput{{Key: "I1", ProjectKey: "A", Goal: "work"}},
			},
		},
		{
			name: "duplicate item key",
			spec: app.WaveSpecInput{
				Title:    "Dup item",
				Projects: []app.WaveProjectInput{baseProj},
				Items: []app.WaveItemInput{
					{Key: "I1", ProjectKey: "A", Goal: "work 1"},
					{Key: "I1", ProjectKey: "A", Goal: "work 2"},
				},
			},
		},
		{
			name: "direct dependency cycle",
			spec: app.WaveSpecInput{
				Title:    "Cycle",
				Projects: []app.WaveProjectInput{baseProj},
				Items: []app.WaveItemInput{
					{Key: "I1", ProjectKey: "A", Goal: "work 1", DependsOn: []string{"I2"}},
					{Key: "I2", ProjectKey: "A", Goal: "work 2", DependsOn: []string{"I1"}},
				},
			},
		},
		{
			name: "merge condition cycle",
			spec: app.WaveSpecInput{
				Title:    "Merge cycle",
				Projects: []app.WaveProjectInput{baseProj},
				Items: []app.WaveItemInput{
					{Key: "I1", ProjectKey: "A", Goal: "work 1", DependsOn: []string{"I2"}},
					{
						Key:        "I2",
						ProjectKey: "A",
						Goal:       "work 2",
						MergeConditions: []app.WaveMergeConditionInput{
							{TargetBranch: "main", RequiredItemKeys: []string{"I1"}},
						},
					},
				},
			},
		},
		{
			name: "empty merge condition targets",
			spec: app.WaveSpecInput{
				Title:    "Empty merge cond",
				Projects: []app.WaveProjectInput{baseProj},
				Items: []app.WaveItemInput{
					{
						Key:        "I1",
						ProjectKey: "A",
						Goal:       "work 1",
						MergeConditions: []app.WaveMergeConditionInput{
							{TargetBranch: "main"},
						},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := waveSvc.Preview(t.Context(), tc.spec); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestWaveServiceChangedPrerequisiteInvalidatesDependentsAndKeepsIndependent(t *testing.T) {
	_, attachSvc, waveSvc, _, _ := setupWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "prereq-repos")
	hubRoot, _ := initCleanGitRepoDir(t, reposDir, "hub")
	dppRoot, _ := initCleanGitRepoDir(t, reposDir, "dpp")

	hub := mustAttachWaveFixtureProject(t, attachSvc, "HUB", hubRoot, 2)
	dpp := mustAttachWaveFixtureProject(t, attachSvc, "DPP", dppRoot, 2)

	specV1 := app.WaveSpecInput{
		Title: "Prerequisite invalidation",
		Projects: []app.WaveProjectInput{
			{Key: "HUB", ProjectID: hub.Project.ID},
			{Key: "DPP", ProjectID: dpp.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "A", ProjectKey: "HUB", Goal: "Build A on HUB", ReviewRequired: true},
			{Key: "B", ProjectKey: "DPP", Goal: "Build B after A", ReviewRequired: true, DependsOn: []string{"A"}},
			{
				Key:            "C",
				ProjectKey:     "DPP",
				Goal:           "Build C after merging A",
				ReviewRequired: true,
				MergeConditions: []app.WaveMergeConditionInput{
					{TargetBranch: "main", RequiredItemKeys: []string{"A"}},
				},
			},
			{Key: "E", ProjectKey: "HUB", Goal: "Build E transitively after B", ReviewRequired: true, DependsOn: []string{"B"}},
			{Key: "D", ProjectKey: "DPP", Goal: "Build independent D", ReviewRequired: true},
		},
	}

	createRes, err := waveSvc.Create(t.Context(), domain.RequestOwner, uuid.NewV4().String(), "POST", "/v1/waves", specV1)
	if err != nil {
		t.Fatalf("Create v1 failed: %v", err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(createRes.Body, &created); err != nil {
		t.Fatal(err)
	}
	if _, err := waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), "POST", "/v1/waves/"+created.Wave.ID+"/decisions", store.DecideWaveInput{
		ExpectedVersion: 1,
		ExpectedDigest:  created.Version.Digest,
		Decision:        domain.WaveDecisionApproved,
	}); err != nil {
		t.Fatalf("Decide v1 failed: %v", err)
	}

	specV2 := specV1
	specV2.Items = append([]app.WaveItemInput(nil), specV1.Items...)
	specV2.Items[0] = app.WaveItemInput{Key: "A", ProjectKey: "DPP", Goal: "Replaced A on DPP", ReviewRequired: true}

	revRes, err := waveSvc.Revise(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), "POST", "/v1/waves/"+created.Wave.ID+"/versions", app.ReviseWaveRequest{
		ExpectedVersion: 1,
		Title:           specV2.Title,
		Projects:        specV2.Projects,
		Items:           specV2.Items,
	})
	if err != nil {
		t.Fatalf("Revise v2 failed: %v", err)
	}
	var v2 domain.WaveVersion
	if err := json.Unmarshal(revRes.Body, &v2); err != nil {
		t.Fatal(err)
	}
	assertChangedPrereqV2State(t, waveSvc, created.Wave.ID, v2)
}

func assertChangedPrereqV2State(t *testing.T, waveSvc *app.WaveService, waveID string, v2 domain.WaveVersion) {
	t.Helper()
	if v2.ChangedItems != 4 || v2.UnchangedItems != 1 {
		t.Fatalf("expected 4 changed (A,B,C,E) and 1 unchanged (D), got changed=%d unchanged=%d", v2.ChangedItems, v2.UnchangedItems)
	}
	if v2.Diff == nil || len(v2.Diff.UnchangedItems) != 1 || v2.Diff.UnchangedItems[0] != "D" || len(v2.Diff.ChangedItems) != 4 {
		t.Fatalf("unexpected v2 diff: %+v", v2.Diff)
	}
	decRes, err := waveSvc.Decide(t.Context(), domain.RequestOwner, waveID, uuid.NewV4().String(), "POST", "/v1/waves/"+waveID+"/decisions", store.DecideWaveInput{
		ExpectedVersion: 2,
		ExpectedDigest:  v2.Digest,
		Decision:        domain.WaveDecisionApproved,
	})
	if err != nil {
		t.Fatalf("Decide v2 failed: %v", err)
	}
	var dec2 domain.WaveDecision
	if err := json.Unmarshal(decRes.Body, &dec2); err != nil {
		t.Fatal(err)
	}
	scopes := make(map[string]domain.WaveAuthorizedItem, len(dec2.AuthorizedItems))
	for _, item := range dec2.AuthorizedItems {
		scopes[item.ItemKey] = item
	}
	for _, key := range []string{"A", "B", "C", "E"} {
		if scopes[key].Scope != domain.WaveAuthAdmit || scopes[key].CarryOverFromVersion != 0 {
			t.Fatalf("expected %s to require re-admission, got %+v", key, scopes[key])
		}
	}
	if scopes["D"].Scope != domain.WaveAuthKeepExisting || scopes["D"].CarryOverFromVersion != 1 {
		t.Fatalf("expected independent D to keep_existing from v1, got %+v", scopes["D"])
	}
}

func assertWaveSharedLimitPreview(t *testing.T, waveSvc *app.WaveService, spec app.WaveSpecInput, wantSharedLimit int) {
	t.Helper()
	preview, err := waveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatalf("Preview(wantSharedLimit=%d) failed: %v", wantSharedLimit, err)
	}
	if preview.Projects[0].Status != domain.WavePreviewReady ||
		preview.Projects[0].MaxConcurrentRequests != 4 ||
		preview.Projects[0].SharedRepoGroupLimit != wantSharedLimit {
		t.Fatalf("expected EXT ready with max=4 shared=%d, got %+v", wantSharedLimit, preview.Projects[0])
	}
	if preview.Projects[1].Status != domain.WavePreviewBlocked || !waveProjectHasBlocker(preview.Projects[1], "project_not_bound") {
		t.Fatalf("expected in-wave unbound sibling blocked by project_not_bound, got %+v", preview.Projects[1])
	}
	if preview.Items[0].Status != domain.WavePreviewReady || preview.Items[0].Limits.SharedRepoMaxConcurrent != wantSharedLimit {
		t.Fatalf("expected EXT-1 ready with shared_repo_max_concurrent=%d, got %+v", wantSharedLimit, preview.Items[0])
	}
	if preview.Items[1].Status != domain.WavePreviewBlocked {
		t.Fatalf("expected EXT-UNBOUND-1 blocked, got %+v", preview.Items[1])
	}
}

func TestWaveServiceSharedRepoLimitsAttachExistingOverlayAndNeighborCap(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "shared-limit-repos")
	extRoot, extHead := initCleanGitRepoDir(t, reposDir, "ext")

	revmuxMode := domain.ReviewModeRevmux
	extUnbound := registerUnboundWaveProject(t, f.st, "EXT", extRoot, revmuxMode)

	if _, err := f.rt.Refresh(t.Context()); err != nil {
		t.Fatalf("runtime refresh failed: %v", err)
	}
	snap := f.rt.Snapshot()
	if snap.ProjectRepoDirs[extUnbound.ID] == "" {
		t.Fatalf("expected unbound registered project in ProjectRepoDirs: %v", snap.ProjectRepoDirs)
	}
	if _, hasLimit := snap.ProjectLimits[extUnbound.ID]; hasLimit {
		t.Fatalf("expected unbound project %s absent from ProjectLimits, got %v", extUnbound.ID, snap.ProjectLimits)
	}

	extProjInput := app.WaveProjectInput{
		Key:                   "EXT",
		ProjectID:             extUnbound.ID,
		RootPath:              extRoot,
		ReviewMode:            &revmuxMode,
		ExpectedHead:          extHead,
		Coordinator:           &app.AttachProfileSelection{Name: "coord"},
		Developer:             &app.AttachProfileSelection{Name: "dev"},
		Review:                &app.AttachProfileSelection{Name: "revmux"},
		MaxConcurrentRequests: 4,
	}
	extOnlySpec := app.WaveSpecInput{
		Title:    "Attach existing alone with proposed limit 4",
		Projects: []app.WaveProjectInput{extProjInput},
		Items:    []app.WaveItemInput{{Key: "EXT-1", ProjectKey: "EXT", Goal: "Implement EXT-1", ReviewRequired: true}},
	}
	// 1. Proposed attach_existing overlay alone keeps limit 4 without re-applying pre-attachment default 1.
	prevAlone, err := f.waveSvc.Preview(t.Context(), extOnlySpec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, prevAlone, "EXT", "EXT-1", 4, "attach-existing-alone")

	// 2. Ready proposed attach_new neighbor on linked worktree overlays its stricter proposed limit (3).
	newCandRoot := makeLinkedWorktreeRepo(t, extRoot, reposDir, "ext-new-cand", "ext-new-cand-branch")
	overlaySpec := app.WaveSpecInput{
		Title: "Attach existing with proposed attach_new limit 3",
		Projects: []app.WaveProjectInput{
			extProjInput,
			{
				Key:                   "EXT-NEW",
				Name:                  "EXT-NEW",
				RootPath:              newCandRoot,
				ReviewMode:            &revmuxMode,
				ExpectedHead:          extHead,
				Coordinator:           &app.AttachProfileSelection{Name: "coord"},
				Developer:             &app.AttachProfileSelection{Name: "dev"},
				Review:                &app.AttachProfileSelection{Name: "revmux"},
				MaxConcurrentRequests: 3,
			},
		},
		Items: []app.WaveItemInput{
			{Key: "EXT-1", ProjectKey: "EXT", Goal: "Implement EXT-1", ReviewRequired: true},
			{Key: "EXT-NEW-1", ProjectKey: "EXT-NEW", Goal: "Implement EXT-NEW-1", ReviewRequired: true},
		},
	}
	prevOverlay, err := f.waveSvc.Preview(t.Context(), overlaySpec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, prevOverlay, "EXT", "EXT-1", 3, "proposed-attach-new-overlay")
	assertWaveProjectAndItemSharedLimit(t, prevOverlay, "EXT-NEW", "EXT-NEW-1", 3, "proposed-attach-new-overlay")

	// 3. Add a bound neighbor project on a linked worktree sharing the same Git common dir with a stricter cap (2).
	sibRoot := makeLinkedWorktreeRepo(t, extRoot, reposDir, "ext-sibling", "ext-sibling-branch")
	mustAttachWaveFixtureProject(t, f.attachSvc, "EXT-SIB", sibRoot, 2)
	prevBoundCap, err := f.waveSvc.Preview(t.Context(), extOnlySpec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, prevBoundCap, "EXT", "EXT-1", 2, "bound-neighbor-cap")

	// 4. Register an active unbound sibling worktree on the same Git common dir:
	// matching scheduler effectiveProjectLimit (default 1 for active registered projects
	// absent from ProjectLimits), it clamps EXT to 1 both outside and inside the wave.
	unboundSibRoot := makeLinkedWorktreeRepo(t, extRoot, reposDir, "ext-unbound-sibling", "ext-unbound-sib-branch")
	unboundSib := registerUnboundWaveProject(t, f.st, "EXT-UNBOUND-SIB", unboundSibRoot, revmuxMode)

	prevUnboundOutside, err := f.waveSvc.Preview(t.Context(), extOnlySpec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, prevUnboundOutside, "EXT", "EXT-1", 1, "unbound-neighbor-outside-wave")

	inWaveSpec := app.WaveSpecInput{
		Title: "Attach existing with in-wave unbound sibling",
		Projects: []app.WaveProjectInput{
			extProjInput,
			{Key: "EXT-UNBOUND-SIB", ProjectID: unboundSib.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "EXT-1", ProjectKey: "EXT", Goal: "Implement EXT-1", ReviewRequired: true},
			{Key: "EXT-UNBOUND-1", ProjectKey: "EXT-UNBOUND-SIB", Goal: "Blocked unbound sibling work"},
		},
	}
	assertWaveSharedLimitPreview(t, f.waveSvc, inWaveSpec, 1)
}

func assertWaveServiceDomainErr(t *testing.T, err error, wantCode string) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != wantCode {
		t.Fatalf("expected domain error %q, got %v", wantCode, err)
	}
}

func assertWaveServiceConflictVersion(t *testing.T, err error, wantVersion int64) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" || domErr.CurrentVersion != wantVersion {
		t.Fatalf("expected conflict with current_version=%d, got %v", wantVersion, err)
	}
}

func waveProjectHasBlocker(p domain.WaveProjectSpec, code string) bool {
	for _, b := range p.Blockers {
		if b.Code == code {
			return true
		}
	}
	return false
}

func TestWaveServiceDecideDigestIdempotencyStaleVersionActorAndNoSideEffects(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "decide-repos")
	hubRoot, _ := initCleanGitRepoDir(t, reposDir, "hub")
	hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 2)

	specV1 := app.WaveSpecInput{
		Title:    "Wave decide guards",
		Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hub.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "HUB-1", ProjectKey: "HUB", Goal: "Do HUB-1", ReviewRequired: true}},
	}
	for _, actor := range []string{domain.Coordinator, uuid.NewV4().String()} {
		_, err := f.waveSvc.Create(t.Context(), actor, uuid.NewV4().String(), http.MethodPost, "/v1/waves", specV1)
		assertWaveServiceDomainErr(t, err, "forbidden")
	}

	createKey := uuid.NewV4().String()
	createRes, err := f.waveSvc.Create(t.Context(), domain.RequestOwner, createKey, http.MethodPost, "/v1/waves", specV1)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	replayCreate, err := f.waveSvc.Create(t.Context(), domain.RequestOwner, createKey, http.MethodPost, "/v1/waves", specV1)
	if err != nil || string(replayCreate.Body) != string(createRes.Body) {
		t.Fatalf("Create exact UUID replay mismatch: err=%v", err)
	}
	modifiedCreate := specV1
	modifiedCreate.Title = "Modified title"
	_, err = f.waveSvc.Create(t.Context(), domain.RequestOwner, createKey, http.MethodPost, "/v1/waves", modifiedCreate)
	assertWaveServiceDomainErr(t, err, "conflict")

	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(createRes.Body, &created); err != nil {
		t.Fatal(err)
	}
	assertWaveServiceDecideGuardsAndRace(t, f, created)
	assertWaveServiceReviseReplayAndStaleDecision(t, f, created, specV1)

	hasOpen, err := f.st.HasOpenAutonomousWork(t.Context(), hub.Project.ID)
	if err != nil || hasOpen {
		t.Fatalf("wave approval unexpectedly queued autonomous work: hasOpen=%v err=%v", hasOpen, err)
	}
	assertSentinelUntouched(t, f.marker)
}

func assertWaveServiceDecideGuardsAndRace(t *testing.T, f waveServiceFixture, created domain.WaveCreateReceipt) {
	t.Helper()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"

	for _, actor := range []string{domain.Coordinator, uuid.NewV4().String()} {
		_, err := f.waveSvc.Decide(t.Context(), actor, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
			ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
		})
		assertWaveServiceDomainErr(t, err, "forbidden")
	}
	_, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: "", Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceDomainErr(t, err, "invalid_request")
	_, err = f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: strings.Repeat("0", 64), Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceDomainErr(t, err, "conflict")

	var wg sync.WaitGroup
	var mu sync.Mutex
	wins, conflicts := 0, 0
	var winningKey string
	var winningBody []byte
	for _, key := range []string{uuid.NewV4().String(), uuid.NewV4().String()} {
		wg.Add(1)
		go func(k string) {
			defer wg.Done()
			res, decErr := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, k, http.MethodPost, decPath, store.DecideWaveInput{
				ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved, Comment: "dialog",
			})
			mu.Lock()
			defer mu.Unlock()
			if decErr == nil {
				wins++
				winningKey = k
				winningBody = res.Body
				return
			}
			var domErr *domain.Error
			if errors.As(decErr, &domErr) && domErr.Code == "conflict" {
				conflicts++
			} else {
				t.Errorf("unexpected dialog error: %v", decErr)
			}
		}(key)
	}
	wg.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected 1 dialog win and 1 conflict, got wins=%d conflicts=%d", wins, conflicts)
	}

	replayDec, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, winningKey, http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved, Comment: "dialog",
	})
	if err != nil || string(replayDec.Body) != string(winningBody) {
		t.Fatalf("Decide exact UUID replay mismatch: err=%v", err)
	}
	_, err = f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, winningKey, http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved, Comment: "changed",
	})
	assertWaveServiceDomainErr(t, err, "conflict")
}

func assertWaveServiceReviseReplayAndStaleDecision(t *testing.T, f waveServiceFixture, created domain.WaveCreateReceipt, specV1 app.WaveSpecInput) {
	t.Helper()
	revPath := "/v1/waves/" + created.Wave.ID + "/versions"
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	revReq := app.ReviseWaveRequest{
		ExpectedVersion: 1, Title: "Wave decide guards v2", Projects: specV1.Projects, Items: specV1.Items,
	}
	_, err := f.waveSvc.Revise(t.Context(), domain.Coordinator, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, revPath, revReq)
	assertWaveServiceDomainErr(t, err, "forbidden")

	revKey := uuid.NewV4().String()
	revRes, err := f.waveSvc.Revise(t.Context(), domain.RequestOwner, created.Wave.ID, revKey, http.MethodPost, revPath, revReq)
	if err != nil {
		t.Fatalf("Revise v2 failed: %v", err)
	}
	replayRev, err := f.waveSvc.Revise(t.Context(), domain.RequestOwner, created.Wave.ID, revKey, http.MethodPost, revPath, revReq)
	if err != nil || string(replayRev.Body) != string(revRes.Body) {
		t.Fatalf("Revise exact UUID replay mismatch: err=%v", err)
	}
	badRevReq := revReq
	badRevReq.Title = "Modified v2 title"
	_, err = f.waveSvc.Revise(t.Context(), domain.RequestOwner, created.Wave.ID, revKey, http.MethodPost, revPath, badRevReq)
	assertWaveServiceDomainErr(t, err, "conflict")

	_, err = f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 2)
}

func TestWaveServiceConditionDriftInvalidatesUnchangedItemApprovals(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "drift-repos")
	hubRoot, _ := initCleanGitRepoDir(t, reposDir, "hub")
	dppRoot, _ := initCleanGitRepoDir(t, reposDir, "dpp")

	hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 2)
	dpp := mustAttachWaveFixtureProject(t, f.attachSvc, "DPP", dppRoot, 3)

	spec := app.WaveSpecInput{
		Title: "Drift invalidation",
		Projects: []app.WaveProjectInput{
			{Key: "HUB", ProjectID: hub.Project.ID},
			{Key: "DPP", ProjectID: dpp.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "HUB-1", ProjectKey: "HUB", Goal: "Unchanged goal HUB", ReviewRequired: true},
			{Key: "DPP-1", ProjectKey: "DPP", Goal: "Unchanged goal DPP", ReviewRequired: true},
		},
	}

	createRes, err := f.waveSvc.Create(t.Context(), domain.RequestOwner, uuid.NewV4().String(), http.MethodPost, "/v1/waves", spec)
	if err != nil {
		t.Fatal(err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(createRes.Body, &created); err != nil {
		t.Fatal(err)
	}
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	revPath := "/v1/waves/" + created.Wave.ID + "/versions"
	if _, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Advance HUB HEAD on disk without changing the item specification -> HUB-1 must require re-approval.
	if err := os.WriteFile(filepath.Join(hubRoot, "drift.txt"), []byte("new head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, hubRoot, "add", "drift.txt")
	runGitInDir(t, hubRoot, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "advance hub head")

	v2 := mustReviseAndApproveWave(t, f.waveSvc, created.Wave.ID, revPath, decPath, 1, spec, map[string]domain.WaveAuthorizationScope{
		"HUB-1": domain.WaveAuthAdmit,
		"DPP-1": domain.WaveAuthKeepExisting,
	})
	if v2.ChangedItems != 1 || v2.UnchangedItems != 1 {
		t.Fatalf("expected HEAD drift to mark HUB-1 changed and DPP-1 unchanged, got changed=%d unchanged=%d", v2.ChangedItems, v2.UnchangedItems)
	}

	// 2. Attach a sibling worktree on DPP with stricter limit 1 -> DPP-1 shared repo limit drops 3->1 and must require re-approval.
	dppSibRoot := filepath.Join(reposDir, "dpp-sibling")
	runGitInDir(t, dppRoot, "worktree", "add", "-b", "dpp-sib-branch", dppSibRoot)
	dppSibRoot, err = filepath.EvalSymlinks(dppSibRoot)
	if err != nil {
		t.Fatal(err)
	}
	mustAttachWaveFixtureProject(t, f.attachSvc, "DPP-SIB", dppSibRoot, 1)

	v3 := mustReviseAndApproveWave(t, f.waveSvc, created.Wave.ID, revPath, decPath, 2, spec, map[string]domain.WaveAuthorizationScope{
		"HUB-1": domain.WaveAuthKeepExisting,
		"DPP-1": domain.WaveAuthAdmit,
	})
	if v3.ChangedItems != 1 || v3.UnchangedItems != 1 {
		t.Fatalf("expected shared-repo limit drift to mark DPP-1 changed and HUB-1 unchanged, got changed=%d unchanged=%d", v3.ChangedItems, v3.UnchangedItems)
	}

	// 3. Profile drift in catalog blocks durable project cleanly with no silent substitution.
	driftedCat := acp.CloneConfig(f.cat)
	devProf := driftedCat.Profiles["dev"]
	devProf.Model = "gemini-neon-drifted"
	driftedCat.Profiles["dev"] = devProf
	driftedRT, err := app.NewACPRuntime(t.Context(), f.st, f.paths, f.instance, true, driftedCat, nil)
	if err != nil {
		t.Fatal(err)
	}
	driftedReadiness := app.NewProjectReadinessWithRuntime(f.st, f.paths, f.instance, driftedRT)
	driftedAttach := app.NewProjectAttachmentService(f.st, driftedRT, driftedReadiness, f.paths, f.instance, nil)
	driftedWaveSvc := app.NewWaveService(f.st, driftedAttach, driftedReadiness, nil)

	driftedPreview, err := driftedWaveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if driftedPreview.BlockedProjects != 2 || driftedPreview.BlockedItems != 2 {
		t.Fatalf("expected catalog profile drift to block both durable projects and items, got %+v", driftedPreview)
	}
	for _, p := range driftedPreview.Projects {
		if p.BindingSource != string(app.BindingSourceDurableInvalid) || !waveProjectHasBlocker(p, string(acp.BindingIssueProfileVersionMismatch)) {
			t.Fatalf("expected durable_invalid + version mismatch on %s, got %+v", p.Key, p)
		}
	}
	assertStaticProfileDriftInvalidatesWaveItem(t, f, reposDir)
	assertDecideRejectsPreApprovalDriftAndKeepsReplayAndCancel(t, f, reposDir)
	assertSentinelUntouched(t, f.marker)
}

func commitWaveTestFile(t *testing.T, repoRoot, name, content, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repoRoot, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, repoRoot, "add", name)
	runGitInDir(t, repoRoot, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", msg)
}

func mustCreateWaveReceipt(t *testing.T, waveSvc *app.WaveService, spec app.WaveSpecInput) domain.WaveCreateReceipt {
	t.Helper()
	res, err := waveSvc.Create(t.Context(), domain.RequestOwner, uuid.NewV4().String(), http.MethodPost, "/v1/waves", spec)
	if err != nil {
		t.Fatalf("Create wave failed: %v", err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(res.Body, &created); err != nil {
		t.Fatal(err)
	}
	return created
}

func assertNoWaveDecisionRecorded(t *testing.T, waveSvc *app.WaveService, waveID string) {
	t.Helper()
	view, err := waveSvc.Get(t.Context(), waveID)
	if err != nil {
		t.Fatalf("Get wave failed: %v", err)
	}
	if len(view.Decisions) != 0 || view.Wave.LatestDecisionID != "" {
		t.Fatalf("expected zero decisions after stale approval rejection, got %+v", view)
	}
}

func assertDecideRejectsPreApprovalDriftAndKeepsReplayAndCancel(t *testing.T, f waveServiceFixture, reposDir string) {
	t.Helper()
	headRoot, _ := initCleanGitRepoDir(t, reposDir, "pre-approve-head")
	headProj := mustAttachWaveFixtureProject(t, f.attachSvc, "HEADP", headRoot, 3)

	// 1. HEAD shift between Create and first approved without Revise -> conflict with zero decision written; reject still succeeds.
	headSpec := app.WaveSpecInput{
		Title:    "Pre-approval HEAD drift",
		Projects: []app.WaveProjectInput{{Key: "HEADP", ProjectID: headProj.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "H-1", ProjectKey: "HEADP", Goal: "Work on HEADP", ReviewRequired: true}},
	}
	headWave := mustCreateWaveReceipt(t, f.waveSvc, headSpec)
	headDecPath := "/v1/waves/" + headWave.Wave.ID + "/decisions"
	commitWaveTestFile(t, headRoot, "moved.txt", "drifted\n", "shift HEAD before approval")

	_, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, headWave.Wave.ID, uuid.NewV4().String(), http.MethodPost, headDecPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: headWave.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, headWave.Wave.ID)

	if _, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, headWave.Wave.ID, uuid.NewV4().String(), http.MethodPost, headDecPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: headWave.Version.Digest, Decision: domain.WaveDecisionRejected, Comment: "stale HEAD",
	}); err != nil {
		t.Fatalf("expected reject to succeed on drifted wave: %v", err)
	}

	// 2. Shared-repo limit drop between Create and first approved without Revise -> conflict; cancel still succeeds.
	limitWave := mustCreateWaveReceipt(t, f.waveSvc, headSpec)
	limitDecPath := "/v1/waves/" + limitWave.Wave.ID + "/decisions"
	sibRoot := filepath.Join(reposDir, "pre-approve-head-sib")
	runGitInDir(t, headRoot, "worktree", "add", "-b", "pre-approve-sib-branch", sibRoot)
	sibRoot, err = filepath.EvalSymlinks(sibRoot)
	if err != nil {
		t.Fatal(err)
	}
	mustAttachWaveFixtureProject(t, f.attachSvc, "HEADP-SIB", sibRoot, 1)

	_, err = f.waveSvc.Decide(t.Context(), domain.RequestOwner, limitWave.Wave.ID, uuid.NewV4().String(), http.MethodPost, limitDecPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: limitWave.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, limitWave.Wave.ID)

	if _, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, limitWave.Wave.ID, uuid.NewV4().String(), http.MethodPost, limitDecPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: limitWave.Version.Digest, Decision: domain.WaveDecisionCancelled, Comment: "limit dropped",
	}); err != nil {
		t.Fatalf("expected cancel to succeed on drifted wave: %v", err)
	}

	// 3. Profile drift between Create and first approved without Revise -> conflict with zero decision written.
	profWave := mustCreateWaveReceipt(t, f.waveSvc, headSpec)
	profDecPath := "/v1/waves/" + profWave.Wave.ID + "/decisions"
	driftedCat := acp.CloneConfig(f.cat)
	devProf := driftedCat.Profiles["dev"]
	devProf.Model = "gemini-neon-pre-approve-drift"
	driftedCat.Profiles["dev"] = devProf
	driftedRT, err := app.NewACPRuntime(t.Context(), f.st, f.paths, f.instance, true, driftedCat, nil)
	if err != nil {
		t.Fatal(err)
	}
	driftedReadiness := app.NewProjectReadinessWithRuntime(f.st, f.paths, f.instance, driftedRT)
	driftedAttach := app.NewProjectAttachmentService(f.st, driftedRT, driftedReadiness, f.paths, f.instance, nil)
	driftedWaveSvc := app.NewWaveService(f.st, driftedAttach, driftedReadiness, nil)
	_, err = driftedWaveSvc.Decide(t.Context(), domain.RequestOwner, profWave.Wave.ID, uuid.NewV4().String(), http.MethodPost, profDecPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: profWave.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoWaveDecisionRecorded(t, driftedWaveSvc, profWave.Wave.ID)

	// 4. Already-recorded approval UUID replays identically even after subsequent HEAD drift; modified payload still conflicts.
	replayWave := mustCreateWaveReceipt(t, f.waveSvc, headSpec)
	replayDecPath := "/v1/waves/" + replayWave.Wave.ID + "/decisions"
	approveKey := uuid.NewV4().String()
	approveIn := store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: replayWave.Version.Digest, Decision: domain.WaveDecisionApproved, Comment: "approved while fresh",
	}
	firstDec, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, replayWave.Wave.ID, approveKey, http.MethodPost, replayDecPath, approveIn)
	if err != nil {
		t.Fatalf("fresh approval failed: %v", err)
	}
	commitWaveTestFile(t, headRoot, "after-approve.txt", "post-drift\n", "shift HEAD after approval")

	replayedDec, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, replayWave.Wave.ID, approveKey, http.MethodPost, replayDecPath, approveIn)
	if err != nil || string(replayedDec.Body) != string(firstDec.Body) {
		t.Fatalf("exact UUID replay after drift mismatch: err=%v", err)
	}
	modifiedIn := approveIn
	modifiedIn.Comment = "tampered after drift"
	_, err = f.waveSvc.Decide(t.Context(), domain.RequestOwner, replayWave.Wave.ID, approveKey, http.MethodPost, replayDecPath, modifiedIn)
	assertWaveServiceDomainErr(t, err, "conflict")

	hasOpen, err := f.st.HasOpenAutonomousWork(t.Context(), headProj.Project.ID)
	if err != nil || hasOpen {
		t.Fatalf("pre-approval checks unexpectedly queued work: hasOpen=%v err=%v", hasOpen, err)
	}
}

func assertStaticProfileDriftInvalidatesWaveItem(t *testing.T, f waveServiceFixture, reposDir string) {
	t.Helper()
	staticRoot, _ := initCleanGitRepoDir(t, reposDir, "static-drift")
	staticProj := registerUnboundWaveProject(t, f.st, "STATIC", staticRoot, domain.ReviewModeCoordinator)

	makeStaticWaveSvc := func(devModel string) *app.WaveService {
		cfg := acp.CloneConfig(f.cat)
		dev := cfg.Profiles["dev"]
		dev.Model = devModel
		cfg.Projects = map[string]acp.Project{
			staticProj.ID: {Coordinator: cfg.Profiles["coord"], Developer: dev, MaxConcurrentRequests: 1},
		}
		rt, err := app.NewACPRuntime(t.Context(), f.st, f.paths, f.instance, true, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		readiness := app.NewProjectReadinessWithRuntime(f.st, f.paths, f.instance, rt)
		attach := app.NewProjectAttachmentService(f.st, rt, readiness, f.paths, f.instance, nil)
		return app.NewWaveService(f.st, attach, readiness, nil)
	}

	svcV1 := makeStaticWaveSvc("gemini-neon-v1")
	spec := app.WaveSpecInput{
		Title:    "Static profile drift",
		Projects: []app.WaveProjectInput{{Key: "STATIC", ProjectID: staticProj.ID}},
		Items:    []app.WaveItemInput{{Key: "ST-1", ProjectKey: "STATIC", Goal: "Unchanged static item"}},
	}
	createRes, err := svcV1.Create(t.Context(), domain.RequestOwner, uuid.NewV4().String(), http.MethodPost, "/v1/waves", spec)
	if err != nil {
		t.Fatal(err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(createRes.Body, &created); err != nil {
		t.Fatal(err)
	}
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	revPath := "/v1/waves/" + created.Wave.ID + "/versions"
	if _, err := svcV1.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}); err != nil {
		t.Fatal(err)
	}

	// Change only the static developer profile model -> ConfigFingerprint changes -> ST-1 must require re-approval.
	svcV2 := makeStaticWaveSvc("gemini-neon-v2")
	v2 := mustReviseAndApproveWave(t, svcV2, created.Wave.ID, revPath, decPath, 1, spec, map[string]domain.WaveAuthorizationScope{
		"ST-1": domain.WaveAuthAdmit,
	})
	if v2.ChangedItems != 1 || v2.UnchangedItems != 0 {
		t.Fatalf("expected static profile drift to invalidate ST-1, got changed=%d unchanged=%d", v2.ChangedItems, v2.UnchangedItems)
	}
}

func mustReviseAndApproveWave(
	t *testing.T,
	waveSvc *app.WaveService,
	waveID, revPath, decPath string,
	expectedVersion int64,
	spec app.WaveSpecInput,
	wantScopes map[string]domain.WaveAuthorizationScope,
) domain.WaveVersion {
	t.Helper()
	revRes, err := waveSvc.Revise(t.Context(), domain.RequestOwner, waveID, uuid.NewV4().String(), http.MethodPost, revPath, app.ReviseWaveRequest{
		ExpectedVersion: expectedVersion, Title: spec.Title, Projects: spec.Projects, Items: spec.Items,
	})
	if err != nil {
		t.Fatalf("Revise from v%d failed: %v", expectedVersion, err)
	}
	var ver domain.WaveVersion
	if err := json.Unmarshal(revRes.Body, &ver); err != nil {
		t.Fatal(err)
	}
	decRes, err := waveSvc.Decide(t.Context(), domain.RequestOwner, waveID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: ver.Version, ExpectedDigest: ver.Digest, Decision: domain.WaveDecisionApproved,
	})
	if err != nil {
		t.Fatalf("Decide v%d failed: %v", ver.Version, err)
	}
	var dec domain.WaveDecision
	if err := json.Unmarshal(decRes.Body, &dec); err != nil {
		t.Fatal(err)
	}
	for _, item := range dec.AuthorizedItems {
		if want, ok := wantScopes[item.ItemKey]; ok && item.Scope != want {
			t.Fatalf("v%d item %s: got scope=%s want=%s (%+v)", ver.Version, item.ItemKey, item.Scope, want, item)
		}
	}
	return ver
}

func TestWaveServiceWorktreeBoundariesProfileSpoofingStaticConflictAndSHA256(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "bounds-repos")
	mainRepo, mainHead := initCleanGitRepoDir(t, reposDir, "main-repo")
	linkedWT := filepath.Join(reposDir, "linked-wt")
	runGitInDir(t, mainRepo, "worktree", "add", "-b", "linked-branch", linkedWT)
	linkedWT, err := filepath.EvalSymlinks(linkedWT)
	if err != nil {
		t.Fatal(err)
	}
	siblingWT := filepath.Join(reposDir, "sibling-wt")
	runGitInDir(t, mainRepo, "worktree", "add", "-b", "sibling-branch", siblingWT)
	siblingWT, err = filepath.EvalSymlinks(siblingWT)
	if err != nil {
		t.Fatal(err)
	}

	// Build a catalog containing profiles whose HOME or revmux binary live inside siblingWT (20.4 boundary check).
	sibHome := makePrivateDir(t, siblingWT, "evil-home")
	sibRevBin := filepath.Join(siblingWT, "evil-revmux")
	// #nosec G306 -- Test-owned executable fixture inside private temp dir.
	if err := os.WriteFile(sibRevBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Seed a static+durable conflict project to verify BindingIssues takes precedence over static.
	conflictRoot, _ := initCleanGitRepoDir(t, reposDir, "static-conflict")
	conflictProj := registerUnboundWaveProject(t, f.st, "CONFLICT", conflictRoot, domain.ReviewModeCoordinator)
	bindProjectInStore(t, f.st, domain.ProjectACPBinding{
		ProjectID:             conflictProj.ID,
		CanonicalRoot:         conflictRoot,
		RepoCommonDir:         filepath.Join(conflictRoot, ".git"),
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord", Version: f.cat.Profiles["coord"].Version()},
		Developer:             domain.ProfileRef{Name: "dev", Version: f.cat.Profiles["dev"].Version()},
		MaxConcurrentRequests: 1,
	})

	cfg := acp.CloneConfig(f.cat)
	badDev := cfg.Profiles["dev"]
	badDev.Home = sibHome
	cfg.Profiles["dev-in-sibling"] = badDev
	badRev := cfg.ReviewProfiles["revmux"]
	badRev.Binary = sibRevBin
	cfg.ReviewProfiles["revmux-in-sibling"] = badRev
	cfg.Projects = map[string]acp.Project{
		conflictProj.ID: {Coordinator: cfg.Profiles["coord"], Developer: cfg.Profiles["dev"], MaxConcurrentRequests: 1},
	}

	rt, err := app.NewACPRuntime(t.Context(), f.st, f.paths, f.instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.st, f.paths, f.instance, rt)
	attachSvc := app.NewProjectAttachmentService(f.st, rt, readiness, f.paths, f.instance, nil)
	waveSvc := app.NewWaveService(f.st, attachSvc, readiness, nil)

	assertWaveBoundaryAndSpoofingBlocked(t, waveSvc, linkedWT, mainHead, conflictProj.ID, sibHome, sibRevBin)
	assertWaveBindingRootMismatchBlocksWorkAndDependent(t, f, reposDir)
	assertWaveSHA256RevisionsValidated(t, waveSvc, reposDir)
	assertSentinelUntouched(t, f.marker)
}

func assertWaveBindingRootMismatchBlocksWorkAndDependent(t *testing.T, f waveServiceFixture, reposDir string) {
	t.Helper()
	movedRoot1, _ := initCleanGitRepoDir(t, reposDir, "moved-root-1")
	movedRoot2, _ := initCleanGitRepoDir(t, reposDir, "moved-root-2")
	okRoot, _ := initCleanGitRepoDir(t, reposDir, "independent-ok")

	movedProj := mustAttachWaveFixtureProject(t, f.attachSvc, "MOVED", movedRoot1, 2)
	okProj := mustAttachWaveFixtureProject(t, f.attachSvc, "OK", okRoot, 2)

	// Move MOVED's registered root_path in SQLite while durable project_acp_bindings still pins movedRoot1.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := f.st.Apply(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + movedProj.Project.ID, Hash: movedRoot2,
	}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == movedProj.Project.ID {
				snap.Projects[i].RootPath = movedRoot2
				snap.Projects[i].Version++
				snap.Projects[i].UpdatedAt = now
			}
		}
		return store.Result{Status: http.StatusOK, Body: []byte(`{}`)}, &store.Event{
			Action: "project.edit", ProjectID: movedProj.Project.ID, Timestamp: now, Changes: []store.Change{},
		}, nil
	}); err != nil {
		t.Fatalf("update MOVED root_path: %v", err)
	}

	spec := app.WaveSpecInput{
		Title: "Binding root mismatch isolation",
		Projects: []app.WaveProjectInput{
			{Key: "MOVED", ProjectID: movedProj.Project.ID},
			{Key: "OK", ProjectID: okProj.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "MOVED-1", ProjectKey: "MOVED", Goal: "Work on moved root", ReviewRequired: true},
			{Key: "DEP-1", ProjectKey: "OK", Goal: "Dependent on MOVED-1", ReviewRequired: true, DependsOn: []string{"MOVED-1"}},
			{Key: "OK-1", ProjectKey: "OK", Goal: "Independent work on OK", ReviewRequired: true},
		},
	}

	checkMismatch := func(stage string) {
		t.Helper()
		preview, err := f.waveSvc.Preview(t.Context(), spec)
		if err != nil {
			t.Fatalf("%s Preview failed: %v", stage, err)
		}
		if preview.BlockedProjects != 1 || preview.ReadyProjects != 1 {
			t.Fatalf("%s expected 1 blocked (MOVED) and 1 ready (OK), got %+v", stage, preview)
		}
		if preview.Projects[0].Status != domain.WavePreviewBlocked ||
			!waveProjectHasBlocker(preview.Projects[0], string(acp.BindingIssueRootMismatch)) {
			t.Fatalf("%s expected MOVED blocked with acp_binding_root_mismatch, got %+v", stage, preview.Projects[0])
		}
		if preview.Projects[1].Status != domain.WavePreviewReady {
			t.Fatalf("%s expected OK project ready, got %+v", stage, preview.Projects[1])
		}
		if preview.ReadyItems != 1 || preview.BlockedItems != 2 {
			t.Fatalf("%s expected 1 ready (OK-1) and 2 blocked (MOVED-1, DEP-1), got ready=%d blocked=%d", stage, preview.ReadyItems, preview.BlockedItems)
		}
		itemByKey := map[string]domain.WaveWorkItem{}
		for _, item := range preview.Items {
			itemByKey[item.Key] = item
		}
		if itemByKey["MOVED-1"].Status != domain.WavePreviewBlocked {
			t.Fatalf("%s expected MOVED-1 blocked, got %+v", stage, itemByKey["MOVED-1"])
		}
		if itemByKey["DEP-1"].Status != domain.WavePreviewBlocked {
			t.Fatalf("%s expected DEP-1 blocked, got %+v", stage, itemByKey["DEP-1"])
		}
		if itemByKey["OK-1"].Status != domain.WavePreviewReady {
			t.Fatalf("%s expected independent OK-1 ready, got %+v", stage, itemByKey["OK-1"])
		}
	}

	// Verify both before runtime refresh (stale snapshot) and after refresh (durable_invalid).
	checkMismatch("stale-snapshot")
	if _, err := f.rt.Refresh(t.Context()); err != nil {
		t.Fatalf("runtime refresh after root move: %v", err)
	}
	checkMismatch("refreshed-snapshot")
}

func assertWaveBoundaryAndSpoofingBlocked(t *testing.T, waveSvc *app.WaveService, linkedWT, mainHead, conflictProjID, sibHome, sibRevBin string) {
	t.Helper()
	revmuxMode := domain.ReviewModeRevmux
	preview, err := waveSvc.Preview(t.Context(), app.WaveSpecInput{
		Title: "20.4 boundary and spoofing checks",
		Projects: []app.WaveProjectInput{
			{
				Key:          "BAD-HOME",
				Name:         "BadHome",
				RootPath:     linkedWT,
				ExpectedHead: mainHead,
				Coordinator:  &app.AttachProfileSelection{Name: "coord"},
				Developer:    &app.AttachProfileSelection{Name: "dev-in-sibling"},
			},
			{
				Key:        "CONFLICT",
				ProjectID:  conflictProjID,
				ReviewMode: nil,
			},
		},
		Items: []app.WaveItemInput{
			{Key: "I1", ProjectKey: "BAD-HOME", Goal: "Blocked home"},
			{Key: "I2", ProjectKey: "CONFLICT", Goal: "Blocked conflict"},
		},
	})
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}
	if preview.BlockedProjects != 2 || preview.BlockedItems != 2 {
		t.Fatalf("expected both unsafe projects blocked, got %+v", preview)
	}
	if preview.Projects[1].BindingSource != string(app.BindingSourceDurableInvalid) ||
		!waveProjectHasBlocker(preview.Projects[1], string(acp.BindingIssueStaticConflict)) {
		t.Fatalf("expected static+durable conflict reported as durable_invalid, got %+v", preview.Projects[1])
	}
	raw, _ := json.Marshal(preview)
	for _, secret := range []string{sibHome, sibRevBin} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("wave preview leaked sensitive path %q", secret)
		}
	}

	// Revmux binary in sibling worktree and spoofed/drifted profile version must both block cleanly.
	preview2, err := waveSvc.Preview(t.Context(), app.WaveSpecInput{
		Title: "Revmux boundary and version spoof",
		Projects: []app.WaveProjectInput{
			{
				Key:          "BAD-REV",
				Name:         "BadRev",
				RootPath:     linkedWT,
				ReviewMode:   &revmuxMode,
				ExpectedHead: mainHead,
				Coordinator:  &app.AttachProfileSelection{Name: "coord", Version: strings.Repeat("f", 64)},
				Developer:    &app.AttachProfileSelection{Name: "dev"},
				Review:       &app.AttachProfileSelection{Name: "revmux-in-sibling"},
			},
		},
		Items: []app.WaveItemInput{{Key: "I1", ProjectKey: "BAD-REV", Goal: "Blocked rev", ReviewRequired: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if preview2.BlockedProjects != 1 || !waveProjectHasBlocker(preview2.Projects[0], "coordinator_profile_unavailable") {
		t.Fatalf("expected spoofed profile version blocked, got %+v", preview2.Projects[0])
	}

	preview3, err := waveSvc.Preview(t.Context(), app.WaveSpecInput{
		Title: "Revmux binary in sibling worktree",
		Projects: []app.WaveProjectInput{
			{
				Key:          "BAD-REV-BIN",
				Name:         "BadRevBin",
				RootPath:     linkedWT,
				ReviewMode:   &revmuxMode,
				ExpectedHead: mainHead,
				Coordinator:  &app.AttachProfileSelection{Name: "coord"},
				Developer:    &app.AttachProfileSelection{Name: "dev"},
				Review:       &app.AttachProfileSelection{Name: "revmux-in-sibling"},
			},
		},
		Items: []app.WaveItemInput{{Key: "I1", ProjectKey: "BAD-REV-BIN", Goal: "Blocked rev bin", ReviewRequired: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if preview3.BlockedProjects != 1 || !waveProjectHasBlocker(preview3.Projects[0], "review_profile_not_ready") {
		t.Fatalf("expected revmux binary inside sibling worktree blocked, got %+v", preview3.Projects[0])
	}
}

func assertWaveSHA256RevisionsValidated(t *testing.T, waveSvc *app.WaveService, reposDir string) {
	t.Helper()
	sha256Root := filepath.Join(reposDir, "repo-sha256")
	sha256Head := initSHA256GitRepo(t, sha256Root)
	var err error
	sha256Root, err = filepath.EvalSymlinks(sha256Root)
	if err != nil {
		t.Fatal(err)
	}
	revmuxMode := domain.ReviewModeRevmux
	preview, err := waveSvc.Preview(t.Context(), app.WaveSpecInput{
		Title: "SHA-256 wave",
		Projects: []app.WaveProjectInput{
			{
				Key:                  "S256",
				Name:                 "S256",
				RootPath:             sha256Root,
				ReviewMode:           &revmuxMode,
				ExpectedHead:         sha256Head,
				ExpectedObjectFormat: "sha256",
				Coordinator:          &app.AttachProfileSelection{Name: "coord"},
				Developer:            &app.AttachProfileSelection{Name: "dev"},
				Review:               &app.AttachProfileSelection{Name: "revmux"},
			},
		},
		Items: []app.WaveItemInput{
			{
				Key:                  "S256-1",
				ProjectKey:           "S256",
				Goal:                 "Work on SHA-256 repo",
				ExpectedBaseRevision: sha256Head,
				ReviewRequired:       true,
				MergeConditions: []app.WaveMergeConditionInput{
					{TargetBranch: "main", RequiredRevisions: []string{sha256Head}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("SHA-256 Preview failed: %v", err)
	}
	if preview.ReadyProjects != 1 || preview.ReadyItems != 1 || preview.Projects[0].ObjectFormat != "sha256" {
		t.Fatalf("expected ready SHA-256 preview, got %+v", preview)
	}

	// Malformed revision must be rejected by domain.ValidGitRevision.
	_, err = waveSvc.Preview(t.Context(), app.WaveSpecInput{
		Title: "Bad revision",
		Projects: []app.WaveProjectInput{
			{
				Key:          "S256",
				Name:         "S256",
				RootPath:     sha256Root,
				ExpectedHead: "not-a-valid-sha",
				Coordinator:  &app.AttachProfileSelection{Name: "coord"},
				Developer:    &app.AttachProfileSelection{Name: "dev"},
			},
		},
		Items: []app.WaveItemInput{{Key: "S256-1", ProjectKey: "S256", Goal: "Bad rev"}},
	})
	assertWaveServiceDomainErr(t, err, "invalid_request")
}

func updateWaveProjectRow(t *testing.T, st *store.Store, projectID string, mutate func(*domain.Project)) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.Apply(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: http.MethodPatch, Path: "/v1/projects/" + projectID, Hash: uuid.NewV4().String(),
	}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == projectID {
				mutate(&snap.Projects[i])
				snap.Projects[i].Version++
				snap.Projects[i].UpdatedAt = now
			}
		}
		return store.Result{Status: http.StatusOK, Body: []byte(`{}`)}, &store.Event{
			Action: "project.edit", ProjectID: projectID, Timestamp: now, Changes: []store.Change{},
		}, nil
	}); err != nil {
		t.Fatalf("update project %s: %v", projectID, err)
	}
}

func TestWaveServiceDecideCommitGuardTOCTOUViaAdmissionCallback(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "toctou-repos")
	hubRoot, _ := initCleanGitRepoDir(t, reposDir, "hub")
	candRoot, candHead := initCleanGitRepoDir(t, reposDir, "cand")

	hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 2)
	allowPublish := true
	if _, err := f.st.SetProjectDeliveryPolicy(t.Context(), hub.Project.ID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &allowPublish,
	}); err != nil {
		t.Fatal(err)
	}
	revmuxMode := domain.ReviewModeRevmux
	cand := registerUnboundWaveProject(t, f.st, "CAND", candRoot, revmuxMode)

	spec := app.WaveSpecInput{
		Title: "TOCTOU guarded wave",
		Projects: []app.WaveProjectInput{
			{Key: "HUB", ProjectID: hub.Project.ID},
			{
				Key:          "CAND",
				ProjectID:    cand.ID,
				RootPath:     candRoot,
				ReviewMode:   &revmuxMode,
				ExpectedHead: candHead,
				Coordinator:  &app.AttachProfileSelection{Name: "coord"},
				Developer:    &app.AttachProfileSelection{Name: "dev"},
				Review:       &app.AttachProfileSelection{Name: "revmux"},
			},
		},
		Items: []app.WaveItemInput{
			{Key: "HUB-1", ProjectKey: "HUB", Goal: "HUB work", ReviewRequired: true},
			{Key: "CAND-1", ProjectKey: "CAND", Goal: "CAND work", ReviewRequired: true},
		},
	}

	// 1. Revoke HUB delivery permissions strictly between freshness check and DecideWave write.
	assertTOCTOURejection(t, f, spec, func() {
		revoke := false
		if _, err := f.st.SetProjectDeliveryPolicy(t.Context(), hub.Project.ID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
			ExpectedVersion: 1, PublishBranch: &revoke,
		}); err != nil {
			t.Errorf("revoke delivery policy: %v", err)
		}
	})

	// 2. Refresh ACPRuntime (advancing snapshot generation) strictly between freshness check and write.
	assertTOCTOURejection(t, f, spec, func() {
		if _, err := f.rt.Refresh(t.Context()); err != nil {
			t.Errorf("refresh runtime: %v", err)
		}
	})

	// 3. Enqueue open work on attach_existing candidate strictly between freshness check and write.
	assertTOCTOURejection(t, f, spec, func() {
		mustCreateAttachRequest(t, f.st, cand.ID, "late open work on candidate")
	})

	// 4. Archive existing project strictly between freshness check and write; also verify an already-committed UUID still replays after drift.
	hubOnlySpec := app.WaveSpecInput{
		Title:    "HUB only archive TOCTOU",
		Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hub.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "HUB-1", ProjectKey: "HUB", Goal: "HUB work", ReviewRequired: true}},
	}
	savedWave := mustCreateWaveReceipt(t, f.waveSvc, hubOnlySpec)
	savedKey := uuid.NewV4().String()
	savedIn := store.DecideWaveInput{ExpectedVersion: 1, ExpectedDigest: savedWave.Version.Digest, Decision: domain.WaveDecisionApproved}
	savedPath := "/v1/waves/" + savedWave.Wave.ID + "/decisions"
	savedRes, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, savedWave.Wave.ID, savedKey, http.MethodPost, savedPath, savedIn)
	if err != nil {
		t.Fatalf("initial HUB-only approve failed: %v", err)
	}

	assertTOCTOURejection(t, f, hubOnlySpec, func() {
		updateWaveProjectRow(t, f.st, hub.Project.ID, func(p *domain.Project) { p.Archived = true })
	})

	// Already-recorded UUID still returns exact receipt even after HUB was archived.
	replayed, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, savedWave.Wave.ID, savedKey, http.MethodPost, savedPath, savedIn)
	if err != nil || string(replayed.Body) != string(savedRes.Body) {
		t.Fatalf("expected exact UUID replay after archive drift, err=%v", err)
	}
	assertSentinelUntouched(t, f.marker)
}

func TestWaveServiceDecidePreWriteGitDriftAndSameHeadRepoSwap(t *testing.T) {
	t.Run("head-moved-in-admission-callback", func(t *testing.T) {
		f := newWaveServiceFixture(t)
		reposDir := makePrivateDir(t, t.TempDir(), "git-toctou-head")
		hubRoot, _ := initCleanGitRepoDir(t, reposDir, "hub")
		hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 2)
		spec := app.WaveSpecInput{
			Title:    "HEAD move after inspect",
			Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hub.Project.ID}},
			Items:    []app.WaveItemInput{{Key: "HUB-1", ProjectKey: "HUB", Goal: "Work", ReviewRequired: true}},
		}

		// Record one valid approval first to verify exact replay survives later HEAD drift.
		saved := mustCreateWaveReceipt(t, f.waveSvc, spec)
		savedKey := uuid.NewV4().String()
		savedPath := "/v1/waves/" + saved.Wave.ID + "/decisions"
		savedIn := store.DecideWaveInput{ExpectedVersion: 1, ExpectedDigest: saved.Version.Digest, Decision: domain.WaveDecisionApproved}
		savedRes, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, saved.Wave.ID, savedKey, http.MethodPost, savedPath, savedIn)
		if err != nil {
			t.Fatal(err)
		}

		// Move HEAD strictly inside the 2nd checkAdmission callback (after verifyWaveApprovalFreshness, before write).
		assertTOCTOURejection(t, f, spec, func() {
			commitWaveTestFile(t, hubRoot, "late-head.txt", "drifted after inspect\n", "late head drift")
		})

		// Exact UUID replay still succeeds after HEAD drift; modified payload returns conflict.
		replayed, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, saved.Wave.ID, savedKey, http.MethodPost, savedPath, savedIn)
		if err != nil || string(replayed.Body) != string(savedRes.Body) {
			t.Fatalf("expected exact UUID replay after HEAD drift, err=%v", err)
		}
		badIn := savedIn
		badIn.Comment = "tampered"
		_, err = f.waveSvc.Decide(t.Context(), domain.RequestOwner, saved.Wave.ID, savedKey, http.MethodPost, savedPath, badIn)
		assertWaveServiceDomainErr(t, err, "conflict")

		// Reject and cancel remain available on drifted waves.
		for _, kind := range []domain.WaveDecisionKind{domain.WaveDecisionRejected, domain.WaveDecisionCancelled} {
			w := mustCreateWaveReceipt(t, f.waveSvc, spec)
			commitWaveTestFile(t, hubRoot, "drift-"+string(kind)+".txt", "more drift\n", "drift "+string(kind))
			if _, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, w.Wave.ID, uuid.NewV4().String(), http.MethodPost, "/v1/waves/"+w.Wave.ID+"/decisions", store.DecideWaveInput{
				ExpectedVersion: 1, ExpectedDigest: w.Version.Digest, Decision: kind,
			}); err != nil {
				t.Fatalf("expected %s to succeed after HEAD drift, got %v", kind, err)
			}
		}
	})

	t.Run("same-head-linked-worktree-repo-swap", func(t *testing.T) {
		f := newWaveServiceFixture(t)
		reposDir := makePrivateDir(t, t.TempDir(), "git-toctou-swap-wt")
		hubRoot, hubHead := initCleanGitRepoDir(t, reposDir, "hub")
		otherRepo := filepath.Join(reposDir, "other-clone")
		runGitInDir(t, reposDir, "clone", "-q", hubRoot, otherRepo)
		if got := runGitInDir(t, otherRepo, "rev-parse", "HEAD"); got != hubHead {
			t.Fatalf("expected clone HEAD %s, got %s", hubHead, got)
		}
		hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 2)
		spec := app.WaveSpecInput{
			Title:    "Same-HEAD repo swap (different common dir)",
			Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hub.Project.ID}},
			Items:    []app.WaveItemInput{{Key: "HUB-1", ProjectKey: "HUB", Goal: "Work", ReviewRequired: true}},
		}
		assertTOCTOURejection(t, f, spec, func() {
			if err := os.RemoveAll(hubRoot); err != nil {
				t.Errorf("remove hubRoot: %v", err)
				return
			}
			runGitInDir(t, otherRepo, "worktree", "add", "--detach", hubRoot, hubHead)
		})
	})

	t.Run("same-head-in-place-clone-swap", func(t *testing.T) {
		f := newWaveServiceFixture(t)
		reposDir := makePrivateDir(t, t.TempDir(), "git-toctou-swap-clone")
		hubRoot, hubHead := initCleanGitRepoDir(t, reposDir, "hub")
		cloneStaging := filepath.Join(reposDir, "clone-staging")
		runGitInDir(t, reposDir, "clone", "-q", "--no-hardlinks", hubRoot, cloneStaging)
		if got := runGitInDir(t, cloneStaging, "rev-parse", "HEAD"); got != hubHead {
			t.Fatalf("expected clone HEAD %s, got %s", hubHead, got)
		}
		hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 2)
		spec := app.WaveSpecInput{
			Title:    "Same-HEAD in-place clone swap",
			Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hub.Project.ID}},
			Items:    []app.WaveItemInput{{Key: "HUB-1", ProjectKey: "HUB", Goal: "Work", ReviewRequired: true}},
		}
		assertTOCTOURejection(t, f, spec, func() {
			if err := os.RemoveAll(hubRoot); err != nil {
				t.Errorf("remove hubRoot: %v", err)
				return
			}
			if err := os.Rename(cloneStaging, hubRoot); err != nil {
				t.Errorf("rename cloneStaging to hubRoot: %v", err)
			}
		})
	})

	t.Run("neighbor-root-swapped-to-linked-worktree-in-admission-callback", func(t *testing.T) {
		f := newWaveServiceFixture(t)
		reposDir := makePrivateDir(t, t.TempDir(), "git-toctou-neighbor-swap")
		hubRoot, _ := initCleanGitRepoDir(t, reposDir, "hub")
		neighborRoot, _ := initCleanGitRepoDir(t, reposDir, "neighbor")
		hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 4)
		_ = registerUnboundWaveProject(t, f.st, "NEIGHBOR", neighborRoot, domain.ReviewModeCoordinator)

		spec := app.WaveSpecInput{
			Title:    "Neighbor root swapped after inspect",
			Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hub.Project.ID}},
			Items:    []app.WaveItemInput{{Key: "HUB-1", ProjectKey: "HUB", Goal: "Work", ReviewRequired: true}},
		}
		assertTOCTOURejection(t, f, spec, func() {
			if err := os.RemoveAll(neighborRoot); err != nil {
				t.Errorf("remove neighborRoot: %v", err)
				return
			}
			runGitInDir(t, hubRoot, "worktree", "add", "-b", "late-neighbor-linked", neighborRoot)
		})
	})
}

func assertTOCTOURejection(t *testing.T, f waveServiceFixture, spec app.WaveSpecInput, injectBetween func()) {
	t.Helper()
	created := mustCreateWaveReceipt(t, f.waveSvc, spec)
	var calls atomic.Int32
	svc := app.NewWaveService(f.st, f.attachSvc, f.readiness, func() error {
		if calls.Add(1) == 2 {
			injectBetween()
		}
		return nil
	})
	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	_, err := svc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, decKey, http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)

	view, err := f.waveSvc.Get(t.Context(), created.Wave.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Decisions) != 0 || len(view.Events) != 1 || view.Wave.LatestDecisionID != "" {
		t.Fatalf("TOCTOU conflict leaked decision/event: %+v", view)
	}
	_, found, err := f.st.LookupMutationReceipt(t.Context(), store.Mutation{Key: decKey, Method: http.MethodPost, Path: decPath, Hash: "any"})
	if err != nil || found {
		t.Fatalf("TOCTOU conflict leaked mutation receipt: found=%v err=%v", found, err)
	}
}

func TestWaveServiceConcurrentSameUUIDReviseAndDecide(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "same-uuid-repos")
	hubRoot, _ := initCleanGitRepoDir(t, reposDir, "hub")
	hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 2)

	spec := app.WaveSpecInput{
		Title:    "Concurrent same UUID",
		Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hub.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "HUB-1", ProjectKey: "HUB", Goal: "Work 1", ReviewRequired: true}},
	}
	created := mustCreateWaveReceipt(t, f.waveSvc, spec)

	// Deterministically force both Revise callers with the SAME UUID to miss the
	// initial LookupMutationReceipt, then let caller 0 commit AppendWaveVersion
	// completely before caller 1 reads wave state from DB (hitting CheckWaveVersion
	// -> replayReceiptOrError).
	revKey := uuid.NewV4().String()
	revPath := "/v1/waves/" + created.Wave.ID + "/versions"
	revReq := app.ReviseWaveRequest{
		ExpectedVersion: 1, Title: "Concurrent same UUID v2", Projects: spec.Projects, Items: spec.Items,
	}
	revSvc := app.NewWaveService(f.st, f.attachSvc, f.readiness, nil)
	revBodies := runPostReceiptMissSameUUIDRace(t, revSvc, func(ctx context.Context) (store.Result, error) {
		return revSvc.Revise(ctx, domain.RequestOwner, created.Wave.ID, revKey, http.MethodPost, revPath, revReq)
	})
	if revBodies[0] != revBodies[1] {
		t.Fatalf("concurrent same-UUID Revise diverged: %s vs %s", revBodies[0], revBodies[1])
	}
	var v2 domain.WaveVersion
	if err := json.Unmarshal([]byte(revBodies[0]), &v2); err != nil {
		t.Fatal(err)
	}
	modifiedRev := revReq
	modifiedRev.Title = "Tampered same UUID"
	_, err := f.waveSvc.Revise(t.Context(), domain.RequestOwner, created.Wave.ID, revKey, http.MethodPost, revPath, modifiedRev)
	assertWaveServiceDomainErr(t, err, "conflict")

	// Repeat the exact post-receipt-miss window for Decide(approved): both callers
	// miss initial LookupMutationReceipt, caller 0 commits DecideWaveWithGuard
	// completely before caller 1 enters verifyWaveApprovalFreshness (hitting early
	// already-decided conflict -> replayReceiptOrError).
	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	decIn := store.DecideWaveInput{
		ExpectedVersion: 2, ExpectedDigest: v2.Digest, Decision: domain.WaveDecisionApproved, Comment: "same uuid approve",
	}
	decSvc := app.NewWaveService(f.st, f.attachSvc, f.readiness, nil)
	decBodies := runPostReceiptMissSameUUIDRace(t, decSvc, func(ctx context.Context) (store.Result, error) {
		return decSvc.Decide(ctx, domain.RequestOwner, created.Wave.ID, decKey, http.MethodPost, decPath, decIn)
	})
	if decBodies[0] != decBodies[1] {
		t.Fatalf("concurrent same-UUID Decide diverged: %s vs %s", decBodies[0], decBodies[1])
	}
	modifiedDec := decIn
	modifiedDec.Comment = "different payload same uuid"
	_, err = f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, decKey, http.MethodPost, decPath, modifiedDec)
	assertWaveServiceDomainErr(t, err, "conflict")

	view, err := f.waveSvc.Get(t.Context(), created.Wave.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Versions) != 2 || len(view.Decisions) != 1 || len(view.Events) != 3 {
		t.Fatalf("expected single history entry per concurrent same-UUID op, got versions=%d decisions=%d events=%d",
			len(view.Versions), len(view.Decisions), len(view.Events))
	}
}

func runPostReceiptMissSameUUIDRace(t *testing.T, svc *app.WaveService, callFn func(context.Context) (store.Result, error)) [2]string {
	t.Helper()
	type roleKey struct{}
	firstMissed := make(chan struct{})
	secondMissed := make(chan struct{})
	firstDone := make(chan struct{})
	var hookCalls atomic.Int32

	app.SetWaveAfterReceiptMissHookForTest(svc, func(ctx context.Context) {
		hookCalls.Add(1)
		if ctx.Value(roleKey{}).(int) == 0 {
			close(firstMissed)
			select {
			case <-secondMissed:
			case <-ctx.Done():
			}
			return
		}
		close(secondMissed)
		select {
		case <-firstDone:
		case <-ctx.Done():
		}
	})
	defer app.SetWaveAfterReceiptMissHookForTest(svc, nil)

	var wg sync.WaitGroup
	var bodies [2]string
	var errs [2]error
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(firstDone)
		res, err := callFn(context.WithValue(t.Context(), roleKey{}, 0))
		errs[0] = err
		bodies[0] = string(res.Body)
	}()
	go func() {
		defer wg.Done()
		<-firstMissed
		res, err := callFn(context.WithValue(t.Context(), roleKey{}, 1))
		errs[1] = err
		bodies[1] = string(res.Body)
	}()
	wg.Wait()
	if got := hookCalls.Load(); got != 2 {
		t.Fatalf("expected both callers to miss initial receipt lookup (hookCalls=2), got %d", got)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent call[%d] failed: %v", i, err)
		}
	}
	return bodies
}

func TestWaveServiceBlockedAndSkippedCandidatesDoNotClampReadySibling(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "skip-clamp-repos")
	rootA, headA := initCleanGitRepoDir(t, reposDir, "repo-a")
	rootB := filepath.Join(reposDir, "repo-b-linked")
	runGitInDir(t, rootA, "worktree", "add", "-b", "b-linked", rootB)
	var err error
	rootB, err = filepath.EvalSymlinks(rootB)
	if err != nil {
		t.Fatal(err)
	}
	rootX, _ := initCleanGitRepoDir(t, reposDir, "repo-x")

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
	revmuxMode := domain.ReviewModeRevmux
	coordMode := domain.ReviewModeCoordinator

	// 1. bugs+impl-1: B (limit 1 on linked worktree) blocked by violated expected_head / common_dir / format.
	// Preview and Create keep A limit=4, and Decide(approved) succeeds without resurrecting B into a false 409.
	blockedBSpec := app.WaveSpecInput{
		Title: "Blocked B expectations must not clamp A or cause false 409",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{
				Key:                   "B",
				Name:                  "B",
				RootPath:              rootB,
				ReviewMode:            &revmuxMode,
				ExpectedHead:          strings.Repeat("0", 40),
				ExpectedObjectFormat:  "sha256",
				Coordinator:           &app.AttachProfileSelection{Name: "coord"},
				Developer:             &app.AttachProfileSelection{Name: "dev"},
				Review:                &app.AttachProfileSelection{Name: "revmux"},
				MaxConcurrentRequests: 1,
			},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A-1", ReviewRequired: true},
			{Key: "B-1", ProjectKey: "B", Goal: "Blocked B-1", ReviewRequired: true},
		},
	}
	assertReadyALimit4AndApproves(t, f.waveSvc, blockedBSpec, "bugs+impl-1")

	// 2. adversarial-4 (revmux): B project is ready (limit 1, coordinator mode), but its sole item B-1
	// is blocked by mandatory_review_unavailable -> skipped B must not clamp A from 4 to 1.
	revmuxBlockedBSpec := app.WaveSpecInput{
		Title: "Skipped B (revmux blocker) must not clamp A",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{
				Key:                   "B",
				Name:                  "B",
				RootPath:              rootB,
				ReviewMode:            &coordMode,
				ExpectedHead:          headA,
				Coordinator:           &app.AttachProfileSelection{Name: "coord"},
				Developer:             &app.AttachProfileSelection{Name: "dev"},
				MaxConcurrentRequests: 1,
			},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A-1", ReviewRequired: true},
			{Key: "B-1", ProjectKey: "B", Goal: "Revmux blocked B-1", ReviewRequired: true},
		},
	}
	assertReadyALimit4AndApproves(t, f.waveSvc, revmuxBlockedBSpec, "adversarial-4-revmux")

	// 3. adversarial-4 (dependency): B project is ready with revmux (limit 1), but its sole item B-1
	// depends on blocked item X-1 -> skipped B must not clamp A from 4 to 1.
	depBlockedBSpec := app.WaveSpecInput{
		Title: "Skipped B (dependency blocker) must not clamp A",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{
				Key:                   "B",
				Name:                  "B",
				RootPath:              rootB,
				ReviewMode:            &revmuxMode,
				ExpectedHead:          headA,
				Coordinator:           &app.AttachProfileSelection{Name: "coord"},
				Developer:             &app.AttachProfileSelection{Name: "dev"},
				Review:                &app.AttachProfileSelection{Name: "revmux"},
				MaxConcurrentRequests: 1,
			},
			{
				Key:         "X",
				Name:        "X",
				RootPath:    rootX,
				ReviewMode:  &coordMode,
				Coordinator: &app.AttachProfileSelection{Name: "coord"},
				Developer:   &app.AttachProfileSelection{Name: "dev"},
			},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A-1", ReviewRequired: true},
			{Key: "X-1", ProjectKey: "X", Goal: "Blocked X-1", ReviewRequired: true},
			{Key: "B-1", ProjectKey: "B", Goal: "Dep blocked B-1", ReviewRequired: true, DependsOn: []string{"X-1"}},
		},
	}
	assertReadyALimit4AndApproves(t, f.waveSvc, depBlockedBSpec, "adversarial-4-dep")
}

func assertReadyALimit4AndApproves(t *testing.T, waveSvc *app.WaveService, spec app.WaveSpecInput, label string) {
	t.Helper()
	created := mustCreateWaveReceipt(t, waveSvc, spec)
	if created.Version.Projects[0].SharedRepoGroupLimit != 4 || created.Version.Items[0].Limits.SharedRepoMaxConcurrent != 4 {
		t.Fatalf("%s: expected A shared limit=4, got proj=%d item=%d",
			label, created.Version.Projects[0].SharedRepoGroupLimit, created.Version.Items[0].Limits.SharedRepoMaxConcurrent)
	}
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	decRes, err := waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	if err != nil {
		t.Fatalf("%s: Decide(approved) failed unexpectedly: %v", label, err)
	}
	var dec domain.WaveDecision
	if err := json.Unmarshal(decRes.Body, &dec); err != nil {
		t.Fatal(err)
	}
	for _, a := range dec.AuthorizedAttachments {
		if a.ProjectKey == "B" && a.Action != domain.WaveAttachBlockedSkipped {
			t.Fatalf("%s: expected B action=blocked_skipped, got %+v", label, a)
		}
	}
}

func TestWaveServiceSharedRepoLimitsMatchSchedulerAcrossRootMovesAndOpenWork(t *testing.T) {
	t.Run("move-in-and-move-away", testWaveSharedRepoLimitsMoveInAndMoveAway)
	t.Run("same-path-swap-inspect-timeout-and-stale-decide", testWaveSharedRepoLimitsSamePathSwapTimeout)
	t.Run("pinned-work-precedence-after-checkout-move", testWaveSharedRepoLimitsPinnedWorkPrecedence)
	t.Run("unbound-neighbor-registered-before-decide", testWaveSharedRepoLimitsUnboundNeighborRegisteredBeforeDecide)
}

func testWaveSharedRepoLimitsUnboundNeighborRegisteredBeforeDecide(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "unbound-before-decide-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	rootIndep, _ := initCleanGitRepoDir(t, reposDir, "repo-indep")
	linkedA := makeLinkedWorktreeRepo(t, rootA, reposDir, "linked-a", "unbound-linked-a")

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
	projIndep := mustAttachWaveFixtureProject(t, f.attachSvc, "INDEP", rootIndep, 3)

	spec := app.WaveSpecInput{
		Title: "Wave A(4) before unbound neighbor B is registered",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{Key: "INDEP", ProjectID: projIndep.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true},
			{Key: "INDEP-1", ProjectKey: "INDEP", Goal: "Work Indep", ReviewRequired: true},
		},
	}
	v1 := mustCreateWaveReceipt(t, f.waveSvc, spec)
	assertWaveProjectAndItemSharedLimit(t, v1.Version, "A", "A-1", 4, "before-unbound-B-A")
	assertWaveProjectAndItemSharedLimit(t, v1.Version, "INDEP", "INDEP-1", 3, "before-unbound-B-INDEP")

	// Register active unbound B (no profile binding, outside the wave) on linkedA before Decide(approved).
	_ = registerUnboundWaveProject(t, f.st, "B-UNBOUND", linkedA, domain.ReviewModeCoordinator)

	// Stale v1 approval MUST be rejected with conflict and zero recorded decision/event/receipt.
	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + v1.Wave.ID + "/decisions"
	_, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, v1.Wave.ID, decKey, http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: v1.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, v1.Wave.ID)
	if _, found, err := f.st.LookupMutationReceipt(t.Context(), store.Mutation{Key: decKey, Method: http.MethodPost, Path: decPath, Hash: "any"}); err != nil || found {
		t.Fatalf("stale unbound-neighbor conflict leaked receipt: found=%v err=%v", found, err)
	}

	// Fresh Preview clamps A to 1 while independent INDEP retains limit 3.
	afterReg, err := f.waveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, afterReg, "A", "A-1", 1, "after-unbound-B-A")
	assertWaveProjectAndItemSharedLimit(t, afterReg, "INDEP", "INDEP-1", 3, "after-unbound-B-INDEP")
}

func TestWaveServiceArchivedNeighborAndAdmittedAttachmentOverlay(t *testing.T) {
	t.Run("archived-bound-neighbor-in-wave-does-not-clamp-or-false-409", func(t *testing.T) {
		f := newWaveServiceFixture(t)
		reposDir := makePrivateDir(t, t.TempDir(), "archived-neighbor-repos")
		rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
		linkedB := makeLinkedWorktreeRepo(t, rootA, reposDir, "linked-b", "archived-b-branch")

		projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
		projB := mustAttachWaveFixtureProject(t, f.attachSvc, "B", linkedB, 1)

		// Archive bound project B (limit 1) and refresh runtime.
		updateWaveProjectRow(t, f.st, projB.Project.ID, func(p *domain.Project) { p.Archived = true })
		if _, err := f.rt.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		spec := app.WaveSpecInput{
			Title: "Archived bound B in wave must not clamp ready A",
			Projects: []app.WaveProjectInput{
				{Key: "A", ProjectID: projA.Project.ID},
				{Key: "B", ProjectID: projB.Project.ID},
			},
			Items: []app.WaveItemInput{
				{Key: "A-1", ProjectKey: "A", Goal: "Ready work on A", ReviewRequired: true},
				{Key: "B-1", ProjectKey: "B", Goal: "Blocked work on archived B", ReviewRequired: true},
			},
		}

		prev, err := f.waveSvc.Preview(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		assertWaveProjectAndItemSharedLimit(t, prev, "A", "A-1", 4, "preview-archived-B")
		if prev.Projects[1].Status != domain.WavePreviewBlocked || !waveProjectHasBlocker(prev.Projects[1], "project_archived") {
			t.Fatalf("expected archived B blocked with project_archived, got %+v", prev.Projects[1])
		}

		created := mustCreateWaveReceipt(t, f.waveSvc, spec)
		assertWaveProjectAndItemSharedLimit(t, created.Version, "A", "A-1", 4, "create-archived-B")

		decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
		decRes, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
			ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
		})
		if err != nil {
			t.Fatalf("Decide(approved) falsely failed with archived B in wave: %v", err)
		}
		var dec domain.WaveDecision
		if err := json.Unmarshal(decRes.Body, &dec); err != nil {
			t.Fatal(err)
		}
		for _, item := range dec.AuthorizedItems {
			if item.ItemKey == "A-1" && item.Scope != domain.WaveAuthAdmit {
				t.Fatalf("expected A-1 admit, got %+v", item)
			}
			if item.ItemKey == "B-1" && item.Scope != domain.WaveAuthBlockedSkipped {
				t.Fatalf("expected B-1 blocked_skipped, got %+v", item)
			}
		}
	})

	t.Run("admitted-attach-existing-overlays-proposed-limit-without-prior-default-1", func(t *testing.T) {
		f := newWaveServiceFixture(t)
		reposDir := makePrivateDir(t, t.TempDir(), "overlay-admitted-repos")
		rootA, headA := initCleanGitRepoDir(t, reposDir, "repo-a")
		linkedU := makeLinkedWorktreeRepo(t, rootA, reposDir, "linked-u", "overlay-u-branch")

		revmuxMode := domain.ReviewModeRevmux
		projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
		projU := registerUnboundWaveProject(t, f.st, "U", linkedU, revmuxMode)

		// 1. Admitted attach_existing U proposing limit 4 replaces U's pre-attachment default 1 -> both A and U get 4 and approve cleanly.
		specU4 := app.WaveSpecInput{
			Title: "Overlay admitted U with limit 4",
			Projects: []app.WaveProjectInput{
				{Key: "A", ProjectID: projA.Project.ID},
				{
					Key:                   "U",
					ProjectID:             projU.ID,
					RootPath:              linkedU,
					ReviewMode:            &revmuxMode,
					ExpectedHead:          headA,
					Coordinator:           &app.AttachProfileSelection{Name: "coord"},
					Developer:             &app.AttachProfileSelection{Name: "dev"},
					Review:                &app.AttachProfileSelection{Name: "revmux"},
					MaxConcurrentRequests: 4,
				},
			},
			Items: []app.WaveItemInput{
				{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true},
				{Key: "U-1", ProjectKey: "U", Goal: "Work U", ReviewRequired: true},
			},
		}
		w4 := mustCreateWaveReceipt(t, f.waveSvc, specU4)
		assertWaveProjectAndItemSharedLimit(t, w4.Version, "A", "A-1", 4, "overlay-U4-A")
		assertWaveProjectAndItemSharedLimit(t, w4.Version, "U", "U-1", 4, "overlay-U4-U")
		if _, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, w4.Wave.ID, uuid.NewV4().String(), http.MethodPost, "/v1/waves/"+w4.Wave.ID+"/decisions", store.DecideWaveInput{
			ExpectedVersion: 1, ExpectedDigest: w4.Version.Digest, Decision: domain.WaveDecisionApproved,
		}); err != nil {
			t.Fatalf("Decide(approved) failed for overlay U=4: %v", err)
		}

		// 2. Admitted attach_existing U proposing limit 2 clamps both A and U to 2 and approves cleanly.
		specU2 := specU4
		specU2.Projects = slices.Clone(specU4.Projects)
		specU2.Projects[1].MaxConcurrentRequests = 2
		w2 := mustCreateWaveReceipt(t, f.waveSvc, specU2)
		assertWaveProjectAndItemSharedLimit(t, w2.Version, "A", "A-1", 2, "overlay-U2-A")
		assertWaveProjectAndItemSharedLimit(t, w2.Version, "U", "U-1", 2, "overlay-U2-U")
		if _, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, w2.Wave.ID, uuid.NewV4().String(), http.MethodPost, "/v1/waves/"+w2.Wave.ID+"/decisions", store.DecideWaveInput{
			ExpectedVersion: 1, ExpectedDigest: w2.Version.Digest, Decision: domain.WaveDecisionApproved,
		}); err != nil {
			t.Fatalf("Decide(approved) failed for overlay U=2: %v", err)
		}

		// 3. Blocked attach_existing U (violated expected_head) is NOT admitted, so U remains an active unbound DB project (limit 1)
		// consistently across Preview, Create, and Decide(approved).
		specUBlocked := specU4
		specUBlocked.Projects = slices.Clone(specU4.Projects)
		specUBlocked.Projects[1].ExpectedHead = strings.Repeat("0", 40)
		wBlocked := mustCreateWaveReceipt(t, f.waveSvc, specUBlocked)
		assertWaveProjectAndItemSharedLimit(t, wBlocked.Version, "A", "A-1", 1, "blocked-attach-existing-U")
		if _, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, wBlocked.Wave.ID, uuid.NewV4().String(), http.MethodPost, "/v1/waves/"+wBlocked.Wave.ID+"/decisions", store.DecideWaveInput{
			ExpectedVersion: 1, ExpectedDigest: wBlocked.Version.Digest, Decision: domain.WaveDecisionApproved,
		}); err != nil {
			t.Fatalf("Decide(approved) failed for blocked attach_existing U: %v", err)
		}
	})
}

func newStaticNeighborWaveService(t *testing.T, f waveServiceFixture, staticProjects map[string]acp.Project) (*app.ACPRuntime, *app.WaveService) {
	t.Helper()
	cfg := acp.CloneConfig(f.cat)
	cfg.Projects = staticProjects
	rt, err := app.NewACPRuntime(t.Context(), f.st, f.paths, f.instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.st, f.paths, f.instance, rt)
	attachSvc := app.NewProjectAttachmentService(f.st, rt, readiness, f.paths, f.instance, nil)
	return rt, app.NewWaveService(f.st, attachSvc, readiness, nil)
}

func assertWaveProjectAndItemSharedLimit(t *testing.T, ver domain.WaveVersion, projKey, itemKey string, want int, label string) {
	t.Helper()
	foundProj, foundItem := false, false
	for _, p := range ver.Projects {
		if p.Key == projKey {
			foundProj = true
			if p.SharedRepoGroupLimit != want {
				t.Fatalf("%s: project %s SharedRepoGroupLimit=%d, want %d", label, projKey, p.SharedRepoGroupLimit, want)
			}
		}
	}
	for _, item := range ver.Items {
		if item.Key == itemKey {
			foundItem = true
			if item.Limits.SharedRepoMaxConcurrent != want {
				t.Fatalf("%s: item %s SharedRepoMaxConcurrent=%d, want %d", label, itemKey, item.Limits.SharedRepoMaxConcurrent, want)
			}
		}
	}
	if !foundProj || !foundItem {
		t.Fatalf("%s: missing project %s (%v) or item %s (%v)", label, projKey, foundProj, itemKey, foundItem)
	}
}

func testWaveSharedRepoLimitsMoveInAndMoveAway(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "sched-align-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	rootOther, _ := initCleanGitRepoDir(t, reposDir, "repo-other")
	linkedA := makeLinkedWorktreeRepo(t, rootA, reposDir, "repo-a-linked", "sched-linked")

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
	projN := registerUnboundWaveProject(t, f.st, "N", rootOther, domain.ReviewModeCoordinator)
	rt, waveSvc := newStaticNeighborWaveService(t, f, map[string]acp.Project{
		projN.ID: {Coordinator: f.cat.Profiles["coord"], Developer: f.cat.Profiles["dev"], MaxConcurrentRequests: 1},
	})

	specA := app.WaveSpecInput{
		Title:    "Scheduler aligned shared limit",
		Projects: []app.WaveProjectInput{{Key: "A", ProjectID: projA.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "A-1", ProjectKey: "A", Goal: "Work on A", ReviewRequired: true}},
	}
	beforeMove := mustCreateWaveReceipt(t, waveSvc, specA)
	assertWaveProjectAndItemSharedLimit(t, beforeMove.Version, "A", "A-1", 4, "before-move")

	// 1. Move stricter neighbor N into linkedA WITHOUT refreshing ACPRuntime -> live root check clamps A to 1 and blocks stale approval.
	updateWaveProjectRow(t, f.st, projN.ID, func(p *domain.Project) { p.RootPath = linkedA })
	afterMoveIn, err := waveSvc.Preview(t.Context(), specA)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, afterMoveIn, "A", "A-1", 1, "after-move-in")
	_, err = waveSvc.Decide(t.Context(), domain.RequestOwner, beforeMove.Wave.ID, uuid.NewV4().String(), http.MethodPost, "/v1/waves/"+beforeMove.Wave.ID+"/decisions", store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: beforeMove.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)

	// 2. Create an open unpinned request on N while at linkedA, then move N away to rootOther and refresh runtime.
	mustCreateAttachRequest(t, f.st, projN.ID, "Open work left on linkedA")
	updateWaveProjectRow(t, f.st, projN.ID, func(p *domain.Project) { p.RootPath = rootOther })
	if _, err := rt.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	afterMoveAway, err := waveSvc.Preview(t.Context(), specA)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, afterMoveAway, "A", "A-1", 1, "after-move-away")
}

func testWaveSharedRepoLimitsSamePathSwapTimeout(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "swap-timeout-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	rootIndep, _ := initCleanGitRepoDir(t, reposDir, "repo-indep")
	rootB, _ := initCleanGitRepoDir(t, reposDir, "repo-b")
	rootHung, _ := initCleanGitRepoDir(t, reposDir, "repo-hung")
	rootOther, _ := initCleanGitRepoDir(t, reposDir, "repo-other")

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
	projIndep := mustAttachWaveFixtureProject(t, f.attachSvc, "INDEP", rootIndep, 3)
	projB := registerUnboundWaveProject(t, f.st, "B", rootB, domain.ReviewModeCoordinator)
	projHung := registerUnboundWaveProject(t, f.st, "HUNG", rootHung, domain.ReviewModeCoordinator)

	rt, waveSvc := newStaticNeighborWaveService(t, f, map[string]acp.Project{
		projB.ID:    {Coordinator: f.cat.Profiles["coord"], Developer: f.cat.Profiles["dev"], MaxConcurrentRequests: 1},
		projHung.ID: {Coordinator: f.cat.Profiles["coord"], Developer: f.cat.Profiles["dev"], MaxConcurrentRequests: 1},
	})
	if got := rt.Snapshot().ProjectRepoDirs[projB.ID]; got != filepath.Join(rootB, ".git") {
		t.Fatalf("expected non-empty initial cache for B, got %q", got)
	}

	spec := app.WaveSpecInput{
		Title: "Shared limit across same-path swap timeout",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{Key: "INDEP", ProjectID: projIndep.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true},
			{Key: "INDEP-1", ProjectKey: "INDEP", Goal: "Work Indep", ReviewRequired: true},
		},
	}
	v1 := mustCreateWaveReceipt(t, waveSvc, spec)
	assertWaveProjectAndItemSharedLimit(t, v1.Version, "A", "A-1", 4, "initial-A")
	assertWaveProjectAndItemSharedLimit(t, v1.Version, "INDEP", "INDEP-1", 3, "initial-INDEP")

	// Replace idle B at the SAME rootB path with a linked worktree of A (without refreshing runtime),
	// and make Git inspection time out on BOTH rootB and unrelated rootHung.
	if err := os.RemoveAll(rootB); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, rootA, "worktree", "add", "-b", "swapped-b-linked", rootB)

	var failB, failHung atomic.Bool
	failB.Store(true)
	failHung.Store(true)
	restoreInspector := app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if (failB.Load() && root == rootB) || (failHung.Load() && root == rootHung) {
			<-ctx.Done()
			return worktree.RepoIdentity{}, ctx.Err()
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 150*time.Millisecond)
	t.Cleanup(restoreInspector)

	// Stale v1 (A limit=4) MUST be rejected with conflict and zero recorded decision/event/receipt.
	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + v1.Wave.ID + "/decisions"
	_, err := waveSvc.Decide(t.Context(), domain.RequestOwner, v1.Wave.ID, decKey, http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: v1.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoWaveDecisionRecorded(t, waveSvc, v1.Wave.ID)
	if _, found, err := f.st.LookupMutationReceipt(t.Context(), store.Mutation{Key: decKey, Method: http.MethodPost, Path: decPath, Hash: "any"}); err != nil || found {
		t.Fatalf("stale timeout conflict leaked receipt: found=%v err=%v", found, err)
	}

	// Fresh Preview clamps A to 1 (cannot use stale cached repo-b/.git on timeout),
	// while proven-disjoint INDEP keeps its own limit 3 even though B and HUNG timed out.
	afterSwap, err := waveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, afterSwap, "A", "A-1", 1, "swapped-timeout-A")
	assertWaveProjectAndItemSharedLimit(t, afterSwap, "INDEP", "INDEP-1", 3, "swapped-timeout-INDEP")

	// Seed an open unpinned request on B at rootB, move B away to rootOther, and refresh runtime
	// while rootB still times out: A remains clamped to 1 via B's open unpinned work, INDEP keeps 3.
	mustCreateAttachRequest(t, f.st, projB.ID, "Open unpinned work left on timed-out linked rootB")
	updateWaveProjectRow(t, f.st, projB.ID, func(p *domain.Project) { p.RootPath = rootOther })
	failHung.Store(false)
	if _, err := rt.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	failHung.Store(true)
	afterMovedOpenTimeout, err := waveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, afterMovedOpenTimeout, "A", "A-1", 1, "moved-open-timeout-A")
	assertWaveProjectAndItemSharedLimit(t, afterMovedOpenTimeout, "INDEP", "INDEP-1", 3, "moved-open-timeout-INDEP")
}

func testWaveSharedRepoLimitsPinnedWorkPrecedence(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "pinned-prec-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	rootIndep, _ := initCleanGitRepoDir(t, reposDir, "repo-indep")
	linkedA := makeLinkedWorktreeRepo(t, rootA, reposDir, "linked-a", "pinned-linked-a")
	rootOther, _ := initCleanGitRepoDir(t, reposDir, "repo-other")

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
	projIndep := mustAttachWaveFixtureProject(t, f.attachSvc, "INDEP", rootIndep, 3)
	projB := registerUnboundWaveProject(t, f.st, "B", linkedA, domain.ReviewModeCoordinator)

	rt, waveSvc := newStaticNeighborWaveService(t, f, map[string]acp.Project{
		projB.ID: {Coordinator: f.cat.Profiles["coord"], Developer: f.cat.Profiles["dev"], MaxConcurrentRequests: 1},
	})
	workspaces := app.NewRequestWorkspacesWithRuntime(f.st, f.paths.DataDir, rt)

	// Create and durably pin a request on B while B is on linkedA (pinning repo-a/.git).
	reqRes, err := f.st.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projB.ID, Goal: "Pinned work on linkedA",
	})
	if err != nil {
		t.Fatal(err)
	}
	reqB := decode[domain.Request](t, reqRes).ID
	if _, err := workspaces.Prepare(t.Context(), reqB, linkedA); err != nil {
		t.Fatalf("Prepare pinned workspace: %v", err)
	}

	// Move B away to rootOther, refresh runtime, and replace linkedA on disk with an unrelated repo.
	// The durable repo_common_dir pin (repo-a/.git) must still take precedence over the moved checkout.
	updateWaveProjectRow(t, f.st, projB.ID, func(p *domain.Project) { p.RootPath = rootOther })
	if _, err := rt.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, rootA, "worktree", "remove", "--force", linkedA)
	_, _ = initCleanGitRepoDir(t, reposDir, "linked-a")

	spec := app.WaveSpecInput{
		Title: "Durable pin precedence",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{Key: "INDEP", ProjectID: projIndep.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true},
			{Key: "INDEP-1", ProjectKey: "INDEP", Goal: "Work Indep", ReviewRequired: true},
		},
	}
	prev, err := waveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, prev, "A", "A-1", 1, "pinned-precedence-A")
	assertWaveProjectAndItemSharedLimit(t, prev, "INDEP", "INDEP-1", 3, "pinned-precedence-INDEP")
}

func TestWaveServiceGitErrorNoDuplicateEmptyHeadDiffVsReapprovalAndInlineStaticVersions(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "minor-repos")
	hubRoot, _ := initCleanGitRepoDir(t, reposDir, "hub")
	hub := mustAttachWaveFixtureProject(t, f.attachSvc, "HUB", hubRoot, 2)

	// 1. arch+quality-1: live RepoIdentity error is surfaced as repo_identity_unavailable (not swallowed).
	restoreInspector := app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == hubRoot {
			return worktree.RepoIdentity{}, errors.New("simulated git error")
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, time.Second)
	t.Cleanup(restoreInspector)
	gitErrPrev, err := f.waveSvc.Preview(t.Context(), app.WaveSpecInput{
		Title:    "Git inspect error",
		Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hub.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "HUB-1", ProjectKey: "HUB", Goal: "Work"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gitErrPrev.Projects[0].Status != domain.WavePreviewBlocked ||
		!waveProjectHasBlocker(gitErrPrev.Projects[0], "repo_identity_unavailable") ||
		gitErrPrev.Projects[0].RepoCommonDir != "" {
		t.Fatalf("expected repo_identity_unavailable and empty RepoCommonDir, got %+v", gitErrPrev.Projects[0])
	}
	restoreInspector()

	// 2. arch+quality-2: empty-HEAD repo reports head_commit_missing without duplicate workspace_not_ready/expected_head_mismatch.
	emptyRepo := makePrivateDir(t, reposDir, "empty-head")
	runGitInDir(t, emptyRepo, "init", "-q")
	emptyPrev, err := f.waveSvc.Preview(t.Context(), app.WaveSpecInput{
		Title: "Empty HEAD no duplicate blockers",
		Projects: []app.WaveProjectInput{{
			Key:          "EMPTY",
			Name:         "EMPTY",
			RootPath:     emptyRepo,
			ExpectedHead: strings.Repeat("a", 40),
			Coordinator:  &app.AttachProfileSelection{Name: "coord"},
			Developer:    &app.AttachProfileSelection{Name: "dev"},
		}},
		Items: []app.WaveItemInput{{Key: "E-1", ProjectKey: "EMPTY", Goal: "Work"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyPrev.Projects[0].Blockers) != 1 || emptyPrev.Projects[0].Blockers[0].Code != "head_commit_missing" {
		t.Fatalf("expected single head_commit_missing blocker on empty HEAD, got %+v", emptyPrev.Projects[0].Blockers)
	}

	// 3. docs+tests-6: v3 diff is strictly against v2 (previous), while reapproval is strictly against v1 (latest approved).
	assertWaveThreeVersionDiffVsReapproval(t, f.waveSvc, hub.Project.ID)

	// 4. adversarial-7: inline static roles without catalog refs expose canonical privacy-safe InlineRoleVersions.
	assertWaveInlineStaticRoleVersions(t, f, reposDir)
	assertSentinelUntouched(t, f.marker)
}

func assertWaveThreeVersionDiffVsReapproval(t *testing.T, waveSvc *app.WaveService, hubProjID string) {
	t.Helper()
	specV1 := app.WaveSpecInput{
		Title:    "Diff vs Reapproval",
		Projects: []app.WaveProjectInput{{Key: "HUB", ProjectID: hubProjID}},
		Items: []app.WaveItemInput{
			{Key: "A", ProjectKey: "HUB", Goal: "A v1", ReviewRequired: true},
			{Key: "B", ProjectKey: "HUB", Goal: "B v1", ReviewRequired: true},
			{Key: "C", ProjectKey: "HUB", Goal: "C v1", ReviewRequired: true},
		},
	}
	created := mustCreateWaveReceipt(t, waveSvc, specV1)
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	revPath := "/v1/waves/" + created.Wave.ID + "/versions"
	if _, err := waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}); err != nil {
		t.Fatal(err)
	}

	// v2 changes A only, NOT approved.
	specV2 := specV1
	specV2.Items = slices.Clone(specV1.Items)
	specV2.Items[0].Goal = "A v2"
	if _, err := waveSvc.Revise(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, revPath, app.ReviseWaveRequest{
		ExpectedVersion: 1, Title: specV2.Title, Projects: specV2.Projects, Items: specV2.Items,
	}); err != nil {
		t.Fatal(err)
	}

	// v3 keeps A v2 and changes B -> diff vs v2 shows only B changed, while reapproval vs approved v1 marks A & B changed and C unchanged.
	specV3 := specV2
	specV3.Items = slices.Clone(specV2.Items)
	specV3.Items[1].Goal = "B v3"
	v3Res, err := waveSvc.Revise(t.Context(), domain.RequestOwner, created.Wave.ID, uuid.NewV4().String(), http.MethodPost, revPath, app.ReviseWaveRequest{
		ExpectedVersion: 2, Title: specV3.Title, Projects: specV3.Projects, Items: specV3.Items,
	})
	if err != nil {
		t.Fatal(err)
	}
	var v3 domain.WaveVersion
	if err := json.Unmarshal(v3Res.Body, &v3); err != nil {
		t.Fatal(err)
	}
	if v3.Diff == nil || v3.Diff.FromVersion != 2 || !slices.Equal(v3.Diff.ChangedItems, []string{"B"}) ||
		!slices.Equal(v3.Diff.UnchangedItems, []string{"A", "C"}) {
		t.Fatalf("expected v3 diff vs v2 to show changed=[B] unchanged=[A,C], got %+v", v3.Diff)
	}
	if v3.ChangedItems != 2 || v3.UnchangedItems != 1 {
		t.Fatalf("expected v3 reapproval vs approved v1 to count changed=2 (A,B) unchanged=1 (C), got changed=%d unchanged=%d",
			v3.ChangedItems, v3.UnchangedItems)
	}
}

func assertWaveInlineStaticRoleVersions(t *testing.T, f waveServiceFixture, reposDir string) {
	t.Helper()
	staticRoot, _ := initCleanGitRepoDir(t, reposDir, "inline-static")
	staticProj := registerUnboundWaveProject(t, f.st, "STATIC", staticRoot, domain.ReviewModeRevmux)

	cfg := acp.CloneConfig(f.cat)
	coord := cfg.Profiles["coord"]
	dev := cfg.Profiles["dev"]
	rev := cfg.ReviewProfiles["revmux"]
	checks := cfg.DeliveryCheckProfiles["checks"]
	cfg.Projects = map[string]acp.Project{
		staticProj.ID: {
			Coordinator:           coord,
			Developer:             dev,
			Review:                &rev,
			DeliveryChecks:        &checks,
			MaxConcurrentRequests: 2,
		},
	}
	rt, err := app.NewACPRuntime(t.Context(), f.st, f.paths, f.instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.st, f.paths, f.instance, rt)
	attach := app.NewProjectAttachmentService(f.st, rt, readiness, f.paths, f.instance, nil)
	waveSvc := app.NewWaveService(f.st, attach, readiness, nil)

	prev, err := waveSvc.Preview(t.Context(), app.WaveSpecInput{
		Title:    "Inline static role versions",
		Projects: []app.WaveProjectInput{{Key: "STATIC", ProjectID: staticProj.ID}},
		Items:    []app.WaveItemInput{{Key: "ST-1", ProjectKey: "STATIC", Goal: "Static work", ReviewRequired: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sp := prev.Projects[0]
	if sp.Status != domain.WavePreviewReady || sp.Profiles.Coordinator != nil || sp.Profiles.Developer != nil {
		t.Fatalf("expected inline static project ready without catalog ProfileRefs, got %+v", sp)
	}
	if sp.InlineRoleVersions == nil ||
		sp.InlineRoleVersions.Coordinator != coord.Version() ||
		sp.InlineRoleVersions.Developer != dev.Version() ||
		sp.InlineRoleVersions.Review != rev.Version() ||
		sp.InlineRoleVersions.DeliveryChecks != checks.Version() {
		t.Fatalf("unexpected InlineRoleVersions: %+v", sp.InlineRoleVersions)
	}
	raw, _ := json.Marshal(prev)
	for _, secret := range []string{coord.Home, dev.Home, rev.Home, rev.Binary, "gpt-5.4", "gemini-neon"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("inline static wave preview leaked secret %q", secret)
		}
	}
}

func assertNoWaveGitLockFiles(t *testing.T, commonDirs ...string) {
	t.Helper()
	for _, dir := range commonDirs {
		if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".lock") {
				t.Errorf("leaked git lock file: %s", path)
			}
			return nil
		}); err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
}

func tryGitCommitInWaveTest(t *testing.T, repoRoot, name, content string) error {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repoRoot, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- Fixed local git executable in test-owned temporary directory.
	addCmd := exec.CommandContext(t.Context(), "git", "-C", repoRoot, "add", name)
	addCmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + repoRoot, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	if err := addCmd.Run(); err != nil {
		return err
	}
	// #nosec G204 -- Fixed local git executable in test-owned temporary directory.
	commitCmd := exec.CommandContext(t.Context(), "git", "-C", repoRoot, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "try "+name)
	commitCmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + repoRoot, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	return commitCmd.Run()
}

func TestWaveServiceWithLockedHeadsGuardsMultiProjectChecksSQLiteWaitDetachedAndReplay(t *testing.T) {
	t.Run("head-a-shifts-while-b-evaluated-rejected-cleanly", testWaveLockedHeadsShiftDuringBCheck)
	t.Run("heads-locked-during-recheck-and-sqlite-wait-then-released-with-replay", testWaveLockedHeadsSQLiteWaitAndReplay)
}

func testWaveLockedHeadsShiftDuringBCheck(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "locked-head-shift-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	rootB, headB := initCleanGitRepoDir(t, reposDir, "repo-b")
	// Put repo-b on a detached HEAD to cover detached HEAD handling too.
	runGitInDir(t, rootB, "checkout", "-q", "--detach", headB)

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 2)
	projB := mustAttachWaveFixtureProject(t, f.attachSvc, "B", rootB, 2)
	spec := app.WaveSpecInput{
		Title: "Multi-project HEAD A shift during B check",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{Key: "B", ProjectID: projB.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true},
			{Key: "B-1", ProjectKey: "B", Goal: "Work B", ReviewRequired: true},
		},
	}
	created := mustCreateWaveReceipt(t, f.waveSvc, spec)

	// Deterministically commit to A strictly when B is inspected during Decide(approved).
	var shifted atomic.Bool
	restore := app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == rootB && shifted.CompareAndSwap(false, true) {
			commitWaveTestFile(t, rootA, "shift-during-b.txt", "drifted\n", "shift A during B check")
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second)
	t.Cleanup(restore)

	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	_, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, decKey, http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)
	if !shifted.Load() {
		t.Fatal("expected HEAD A shift hook to fire during B inspection")
	}
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	if _, found, err := f.st.LookupMutationReceipt(t.Context(), store.Mutation{Key: decKey, Method: http.MethodPost, Path: decPath, Hash: "any"}); err != nil || found {
		t.Fatalf("conflict leaked receipt: found=%v err=%v", found, err)
	}
	assertNoWaveGitLockFiles(t, filepath.Join(rootA, ".git"), filepath.Join(rootB, ".git"))
	if err := tryGitCommitInWaveTest(t, rootA, "post-a.txt", "ok\n"); err != nil {
		t.Fatalf("rootA remained locked after conflict: %v", err)
	}
	if err := tryGitCommitInWaveTest(t, rootB, "post-b.txt", "ok\n"); err != nil {
		t.Fatalf("detached rootB remained locked after conflict: %v", err)
	}
}

func testWaveLockedHeadsSQLiteWaitAndReplay(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "locked-sqlite-wait-repos")
	rootA, headA := initCleanGitRepoDir(t, reposDir, "repo-a")
	// Linked worktree on detached HEAD sharing repo-a/.git.
	rootB := filepath.Join(reposDir, "repo-a-detached")
	runGitInDir(t, rootA, "worktree", "add", "--detach", rootB, headA)
	var err error
	rootB, err = filepath.EvalSymlinks(rootB)
	if err != nil {
		t.Fatal(err)
	}
	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 2)
	projB := mustAttachWaveFixtureProject(t, f.attachSvc, "B", rootB, 2)
	spec := app.WaveSpecInput{
		Title: "Attached A + Detached linked B locked across recheck and SQLite wait",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{Key: "B", ProjectID: projB.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true},
			{Key: "B-1", ProjectKey: "B", Goal: "Work B", ReviewRequired: true},
		},
	}
	created := mustCreateWaveReceipt(t, f.waveSvc, spec)

	txEntered := make(chan struct{})
	releaseTx := make(chan struct{})
	recheckHitB := make(chan struct{})
	applyDone := make(chan error, 1)
	var recheckCommitAFailed atomic.Bool
	var inspectBCount atomic.Int32
	var inRecheck atomic.Bool

	restore := app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == rootB && inRecheck.Load() && inspectBCount.Add(1) == 1 {
			if commitErr := tryGitCommitInWaveTest(t, rootA, "blocked-during-recheck-a.txt", "no\n"); commitErr != nil {
				recheckCommitAFailed.Store(true)
			}
			// Hold the sole SQLite connection strictly AFTER WithLockedHeads has locked
			// both A and B and strictly BEFORE DecideWaveWithGuard opens its write tx.
			go func() {
				_, applyErr := f.st.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(_ *store.Snapshot) (store.Result, *store.Event, error) {
					close(txEntered)
					<-releaseTx
					return store.Result{Status: http.StatusOK, Body: []byte(`{}`)}, &store.Event{
						Action: "noop.hold", ProjectID: projA.Project.ID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Changes: []store.Change{},
					}, nil
				})
				applyDone <- applyErr
			}()
			<-txEntered
			close(recheckHitB)
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second)
	t.Cleanup(restore)

	var admCalls atomic.Int32
	svc := app.NewWaveService(f.st, f.attachSvc, f.readiness, func() error {
		if admCalls.Add(1) == 2 {
			inRecheck.Store(true)
		}
		return nil
	})

	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	decIn := store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}
	type decOut struct {
		res store.Result
		err error
	}
	decCh := make(chan decOut, 1)
	go func() {
		r, e := svc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, decKey, http.MethodPost, decPath, decIn)
		decCh <- decOut{res: r, err: e}
	}()

	<-recheckHitB
	if !recheckCommitAFailed.Load() {
		t.Fatal("HEAD A was NOT protected by Git ref lock during B recheck")
	}
	if commitErr := tryGitCommitInWaveTest(t, rootA, "blocked-during-sql-a.txt", "no\n"); commitErr == nil {
		t.Fatal("attached HEAD A was NOT locked while waiting on SQLite write lock")
	}
	if commitErr := tryGitCommitInWaveTest(t, rootB, "blocked-during-sql-b.txt", "no\n"); commitErr == nil {
		t.Fatal("detached HEAD B was NOT locked while waiting on SQLite write lock")
	}

	close(releaseTx)
	if applyErr := <-applyDone; applyErr != nil {
		t.Fatalf("holding SQLite tx failed: %v", applyErr)
	}
	got := <-decCh
	if got.err != nil {
		t.Fatalf("Decide(approved) failed: %v", got.err)
	}
	assertNoWaveGitLockFiles(t, filepath.Join(rootA, ".git"))

	if curA := runGitInDir(t, rootA, "rev-parse", "HEAD"); curA != headA {
		t.Fatalf("rootA HEAD mutated during approval: %s != %s", curA, headA)
	}
	if err := tryGitCommitInWaveTest(t, rootA, "after-commit-a.txt", "ok\n"); err != nil {
		t.Fatalf("rootA still locked after commit: %v", err)
	}
	if err := tryGitCommitInWaveTest(t, rootB, "after-commit-b.txt", "ok\n"); err != nil {
		t.Fatalf("detached rootB still locked after commit: %v", err)
	}
	replayed, err := svc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, decKey, http.MethodPost, decPath, decIn)
	if err != nil || string(replayed.Body) != string(got.res.Body) {
		t.Fatalf("exact UUID replay after drift failed: err=%v", err)
	}
}

func TestWaveServiceExcludedStaticConflictNeighborMatchesSchedulerLimit(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "excluded-static-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	linkedB := makeLinkedWorktreeRepo(t, rootA, reposDir, "linked-b", "excluded-b-branch")
	commonA := filepath.Join(rootA, ".git")

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
	projB := registerUnboundWaveProject(t, f.st, "B", linkedB, domain.ReviewModeCoordinator)

	// Start with B statically configured at limit 4 (no durable binding yet) -> both A and B resolve at 4.
	rt, waveSvc := newStaticNeighborWaveService(t, f, map[string]acp.Project{
		projB.ID: {Coordinator: f.cat.Profiles["coord"], Developer: f.cat.Profiles["dev"], MaxConcurrentRequests: 4},
	})
	spec := app.WaveSpecInput{
		Title:    "Excluded static conflict neighbor",
		Projects: []app.WaveProjectInput{{Key: "A", ProjectID: projA.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true}},
	}
	v1 := mustCreateWaveReceipt(t, waveSvc, spec)
	assertWaveProjectAndItemSharedLimit(t, v1.Version, "A", "A-1", 4, "before-static-durable-conflict")

	// Insert a conflicting durable binding (limit 4) for static project B and refresh runtime:
	// ResolveACPConfig excludes B from snap.Resolved.Config.Projects and snap.ProjectLimits.
	bindProjectInStore(t, f.st, domain.ProjectACPBinding{
		ProjectID:             projB.ID,
		CanonicalRoot:         linkedB,
		RepoCommonDir:         commonA,
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord", Version: f.cat.Profiles["coord"].Version()},
		Developer:             domain.ProfileRef{Name: "dev", Version: f.cat.Profiles["dev"].Version()},
		MaxConcurrentRequests: 4,
	})
	snap, err := rt.Refresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, stillResolved := snap.ProjectLimits[projB.ID]; stillResolved {
		t.Fatalf("expected conflicting static/durable B excluded from snap.ProjectLimits, got %v", snap.ProjectLimits)
	}

	// Scheduler enforces limit 1 on A (second request cannot claim while first is active).
	rA1 := decode[domain.Request](t, mustMutateReq(t, f.st, projA.Project.ID, "Sched A1")).ID
	_ = decode[domain.Request](t, mustMutateReq(t, f.st, projA.Project.ID, "Sched A2")).ID
	claimOpts := store.ProjectWorkClaimOptions{
		MaxConcurrent:     4,
		ProjectLimits:     maps.Clone(snap.ProjectLimits),
		ProjectRepoDirs:   map[string]string{projA.Project.ID: commonA, projB.ID: commonA},
		WorkspaceRepoDirs: map[string]string{rootA: commonA, linkedB: commonA},
	}
	w1, err := f.st.ClaimProjectWork(t.Context(), projA.Project.ID, claimOpts)
	if err != nil || w1 == nil || w1.Assignment == nil || w1.Assignment.RequestID != rA1 {
		t.Fatalf("expected first claim on A, got %+v err=%v", w1, err)
	}
	if w2, err := f.st.ClaimProjectWork(t.Context(), projA.Project.ID, claimOpts); err != nil || w2 != nil {
		t.Fatalf("expected scheduler to enforce limit 1 on A when B is excluded, got %+v err=%v", w2, err)
	}
	if err := f.st.ReleaseACPSetup(t.Context(), w1.Assignment, "", store.ACPTurnStart{}); err != nil {
		t.Fatal(err)
	}

	// Wave Preview MUST match scheduler with limit 1, and stale v1 (limit 4) approval MUST be rejected.
	prev, err := waveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, prev, "A", "A-1", 1, "after-static-durable-conflict")

	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + v1.Wave.ID + "/decisions"
	_, err = waveSvc.Decide(t.Context(), domain.RequestOwner, v1.Wave.ID, decKey, http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: v1.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoWaveDecisionRecorded(t, waveSvc, v1.Wave.ID)
	if _, found, err := f.st.LookupMutationReceipt(t.Context(), store.Mutation{Key: decKey, Method: http.MethodPost, Path: decPath, Hash: "any"}); err != nil || found {
		t.Fatalf("stale excluded-conflict approval leaked receipt: found=%v err=%v", found, err)
	}
}

func TestWaveServiceActiveSetupClaimPinSurvivesRootSwap(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "active-claim-pin-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	rootIndep, _ := initCleanGitRepoDir(t, reposDir, "repo-indep")
	linkedA := makeLinkedWorktreeRepo(t, rootA, reposDir, "linked-a", "claim-pin-linked")
	rootOther, _ := initCleanGitRepoDir(t, reposDir, "repo-other")
	commonA := filepath.Join(rootA, ".git")
	commonIndep := filepath.Join(rootIndep, ".git")

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 4)
	projIndep := mustAttachWaveFixtureProject(t, f.attachSvc, "INDEP", rootIndep, 3)
	projB := registerUnboundWaveProject(t, f.st, "B", linkedA, domain.ReviewModeCoordinator)

	rt, waveSvc := newStaticNeighborWaveService(t, f, map[string]acp.Project{
		projB.ID: {Coordinator: f.cat.Profiles["coord"], Developer: f.cat.Profiles["dev"], MaxConcurrentRequests: 1},
	})

	reqB := decode[domain.Request](t, mustMutateReq(t, f.st, projB.ID, "Active setup before workspace binding")).ID
	claimB, err := f.st.ClaimProjectWork(t.Context(), projB.ID, store.ProjectWorkClaimOptions{
		MaxConcurrent:     1,
		ProjectLimits:     map[string]int{projA.Project.ID: 4, projB.ID: 1, projIndep.Project.ID: 3},
		ProjectRepoDirs:   map[string]string{projA.Project.ID: commonA, projB.ID: commonA, projIndep.Project.ID: commonIndep},
		WorkspaceRepoDirs: map[string]string{rootA: commonA, linkedA: commonA, rootIndep: commonIndep},
	})
	if err != nil || claimB == nil || claimB.Assignment == nil || claimB.Assignment.RequestID != reqB {
		t.Fatalf("claim setup on B failed: %+v err=%v", claimB, err)
	}
	// Replace linkedA on disk with an unrelated repo AND move B's root_path to rootOther + refresh runtime.
	// Only the in-memory active claim pin knows the active setup turn occupies commonA.
	updateWaveProjectRow(t, f.st, projB.ID, func(p *domain.Project) { p.RootPath = rootOther })
	if _, err := rt.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, rootA, "worktree", "remove", "--force", linkedA)
	_, _ = initCleanGitRepoDir(t, reposDir, "linked-a")

	spec := app.WaveSpecInput{
		Title: "Active in-memory claim pin survives root swap",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{Key: "INDEP", ProjectID: projIndep.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true},
			{Key: "INDEP-1", ProjectKey: "INDEP", Goal: "Work Indep", ReviewRequired: true},
		},
	}
	prev, err := waveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, prev, "A", "A-1", 1, "active-claim-pin-A")
	assertWaveProjectAndItemSharedLimit(t, prev, "INDEP", "INDEP-1", 3, "active-claim-pin-INDEP")

	if err := f.st.ReleaseACPSetup(t.Context(), claimB.Assignment, "", store.ACPTurnStart{}); err != nil {
		t.Fatal(err)
	}
	closeWaveCoordRequest(t, f.st, reqB)
	afterRelease, err := waveSvc.Preview(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveProjectAndItemSharedLimit(t, afterRelease, "A", "A-1", 4, "after-claim-release-A")
}

func closeWaveCoordRequest(t *testing.T, s *store.Store, reqID string) {
	t.Helper()
	rev := strings.Repeat("c", 40)
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), store.RequestInput{Title: "card"})
	if err != nil {
		t.Fatal(err)
	}
	card := decode[domain.RequestCard](t, cardRes)
	for _, step := range []struct {
		actor string
		in    store.RequestInput
	}{
		{card.ID, store.RequestInput{State: "development", ExpectedVersion: 1}},
		{card.ID, store.RequestInput{State: "review", ExpectedVersion: 2, Revision: rev}},
		{domain.Coordinator, store.RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"}},
	} {
		if _, err := s.MutateRequest(t.Context(), store.RequestTarget{RequestID: reqID, Actor: step.actor, CardID: card.ID, Action: "move"}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), store.RequestInput{
		Revision: rev, Verification: "ok", Summary: "done", CardVersions: []string{card.ID + "@4"},
	}); err != nil {
		t.Fatal(err)
	}
}

func restoreWaveTestMode(path string, mode os.FileMode) {
	// #nosec G302 -- Restore mode on test-owned temporary path during t.Cleanup.
	_ = os.Chmod(path, mode)
}

func chmodWaveTestPath(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	// #nosec G302 -- Test-owned temporary directory or executable inside t.TempDir().
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func cloneSameSHARepoDir(t *testing.T, srcRoot, parentDir, name string) string {
	t.Helper()
	dst := filepath.Join(parentDir, name)
	runGitInDir(t, parentDir, "clone", "-q", "--no-hardlinks", srcRoot, dst)
	chmodWaveTestPath(t, dst, 0o700)
	return dst
}

func assertNoLeakedReceipt(t *testing.T, st *store.Store, key, path string) {
	t.Helper()
	if _, found, err := st.LookupMutationReceipt(t.Context(), store.Mutation{
		Key: key, Method: http.MethodPost, Path: path, Hash: "any",
	}); err != nil || found {
		t.Fatalf("conflict leaked receipt: found=%v err=%v", found, err)
	}
}

func assertWaveSQLiteGuardConflict(t *testing.T, err error, wantVersion int64) {
	t.Helper()
	assertWaveServiceConflictVersion(t, err, wantVersion)
	if !strings.Contains(err.Error(), "before commit") {
		t.Fatalf("expected conflict from in-transaction DecideWaveWithGuard commit guard, got: %v", err)
	}
}

// runWaveApprovalUnderSQLiteHold runs Decide(approved) strictly past all
// external Git and environment rechecks (testHookBeforeDecideWrite), holds the
// sole SQLite connection so DecideWaveWithGuard blocks on BeginTx, invokes
// onSQLiteHold, releases SQLite, and returns Decide's result and error.
func runWaveApprovalUnderSQLiteHold(
	t *testing.T,
	f waveServiceFixture,
	waveID, decKey string,
	decIn store.DecideWaveInput,
	onSQLiteHold func(),
) (store.Result, error) {
	t.Helper()
	txEntered := make(chan struct{})
	releaseTx := make(chan struct{})
	holding := make(chan struct{})
	applyDone := make(chan error, 1)
	holdDoneErr := errors.New("hold complete")
	var releaseOnce sync.Once
	releaseSQLite := func() { releaseOnce.Do(func() { close(releaseTx) }) }
	defer releaseSQLite()

	var beforeWriteReached atomic.Bool
	svc := app.NewWaveService(f.st, f.attachSvc, f.readiness, nil)
	app.SetWaveBeforeDecideWriteHookForTest(svc, func(hookCtx context.Context) {
		beforeWriteReached.Store(true)
		go func() {
			_, applyErr := f.st.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(_ *store.Snapshot) (store.Result, *store.Event, error) {
				close(txEntered)
				select {
				case <-releaseTx:
				case <-time.After(5 * time.Second):
				}
				return store.Result{}, nil, holdDoneErr
			})
			applyDone <- applyErr
		}()
		select {
		case <-txEntered:
		case <-hookCtx.Done():
			return
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for SQLite hold transaction to enter")
			return
		}
		close(holding)
	})

	decPath := "/v1/waves/" + waveID + "/decisions"
	type decOut struct {
		res store.Result
		err error
	}
	decCh := make(chan decOut, 1)
	go func() {
		r, e := svc.Decide(t.Context(), domain.RequestOwner, waveID, decKey, http.MethodPost, decPath, decIn)
		decCh <- decOut{res: r, err: e}
	}()

	select {
	case <-holding:
	case got := <-decCh:
		t.Fatalf("Decide exited before reaching DecideWaveWithGuard SQLite barrier: res=%+v err=%v", got.res, got.err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Decide to reach DecideWaveWithGuard SQLite barrier")
	}
	onSQLiteHold()
	releaseSQLite()
	select {
	case applyErr := <-applyDone:
		if !errors.Is(applyErr, holdDoneErr) {
			t.Fatalf("holding SQLite tx failed: %v", applyErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for holding SQLite tx to exit")
	}
	var got decOut
	select {
	case got = <-decCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Decide to finish after releasing SQLite hold")
	}
	if !beforeWriteReached.Load() {
		t.Fatal("expected Decide to pass external rechecks and reach DecideWaveWithGuard barrier")
	}
	return got.res, got.err
}

// runWaveApprovalUnderApproveSemHold blocks Decide(approved) right after
// verifyWaveApprovalFreshness on approveSem, invokes onSemHold, releases
// approveSem, and returns Decide's result and error.
func runWaveApprovalUnderApproveSemHold(
	t *testing.T,
	f waveServiceFixture,
	waveID, decKey string,
	decIn store.DecideWaveInput,
	onSemHold func(),
) (store.Result, error) {
	t.Helper()
	beforeSem := make(chan struct{})
	var admCalls atomic.Int32
	svc := app.NewWaveService(f.st, f.attachSvc, f.readiness, func() error {
		if admCalls.Add(1) == 2 {
			close(beforeSem)
		}
		return nil
	})
	releaseSemRaw := app.HoldWaveApproveSemForTest(svc)
	var releaseOnce sync.Once
	releaseSem := func() { releaseOnce.Do(releaseSemRaw) }
	defer releaseSem()

	decPath := "/v1/waves/" + waveID + "/decisions"
	type decOut struct {
		res store.Result
		err error
	}
	decCh := make(chan decOut, 1)
	go func() {
		r, e := svc.Decide(t.Context(), domain.RequestOwner, waveID, decKey, http.MethodPost, decPath, decIn)
		decCh <- decOut{res: r, err: e}
	}()
	select {
	case <-beforeSem:
	case got := <-decCh:
		t.Fatalf("Decide exited before reaching approveSem barrier: res=%+v err=%v", got.res, got.err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Decide to reach approveSem barrier")
	}
	onSemHold()
	releaseSem()
	select {
	case got := <-decCh:
		return got.res, got.err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Decide to finish after releasing approveSem")
		return store.Result{}, nil
	}
}

func TestWaveServiceApprovalRejectsCheckoutSwapSymlinkAndPointerDrift(t *testing.T) {
	for _, change := range []string{"before-lock", "during-write", "peer", "open-workspace"} {
		t.Run("topology-"+change, func(t *testing.T) { testWaveApprovalTopologyDrift(t, change) })
	}
	t.Run("same-sha-swap-during-b-eval-never-adopts-swapped-path", testWaveApprovalSameSHASwapDuringBEval)
	t.Run("symlink-substitution-while-waiting-on-approveSem", testWaveApprovalSymlinkSubDuringApproveSem)
	t.Run("same-sha-swap-while-waiting-on-sqlite-write-lock", testWaveApprovalSameSHASwapDuringSQLiteWait)
	t.Run("linked-worktree-git-pointer-inplace-edit-during-sqlite-wait", testWaveApprovalLinkedWorktreePointerEditDuringSQLiteWait)
}

func testWaveApprovalSameSHASwapDuringBEval(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "swap-during-b-repos")
	rootA, headA := initCleanGitRepoDir(t, reposDir, "repo-a")
	rootB, _ := initCleanGitRepoDir(t, reposDir, "repo-b")
	cloneA := cloneSameSHARepoDir(t, rootA, reposDir, "clone-a")
	if got := runGitInDir(t, cloneA, "rev-parse", "HEAD"); got != headA {
		t.Fatalf("expected cloneA same HEAD %s, got %s", headA, got)
	}
	movedA := filepath.Join(reposDir, "moved-a")

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 2)
	projB := mustAttachWaveFixtureProject(t, f.attachSvc, "B", rootB, 2)
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title: "Same-SHA swap A during B evaluation",
		Projects: []app.WaveProjectInput{
			{Key: "A", ProjectID: projA.Project.ID},
			{Key: "B", ProjectID: projB.Project.ID},
		},
		Items: []app.WaveItemInput{
			{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true},
			{Key: "B-1", ProjectKey: "B", Goal: "Work B", ReviewRequired: true},
		},
	})

	var swapped atomic.Bool
	restore := app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == rootB && swapped.CompareAndSwap(false, true) {
			if err := os.Rename(rootA, movedA); err != nil {
				t.Errorf("rename rootA -> movedA: %v", err)
			}
			if err := os.Rename(cloneA, rootA); err != nil {
				t.Errorf("rename cloneA -> rootA: %v", err)
			}
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second)
	t.Cleanup(restore)

	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	_, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, decKey, http.MethodPost, decPath, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	})
	assertWaveServiceConflictVersion(t, err, 1)
	if !swapped.Load() {
		t.Fatal("expected swap hook to run while inspecting B")
	}
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, decKey, decPath)
	assertNoWaveGitLockFiles(t, filepath.Join(movedA, ".git"), filepath.Join(rootA, ".git"), filepath.Join(rootB, ".git"))
	assertSentinelUntouched(t, f.marker)
}

func testWaveApprovalSymlinkSubDuringApproveSem(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "symlink-sem-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	movedA := filepath.Join(reposDir, "moved-a")
	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 2)
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Symlink substitution while waiting on approveSem",
		Projects: []app.WaveProjectInput{{Key: "A", ProjectID: projA.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true}},
	})

	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	_, err := runWaveApprovalUnderApproveSemHold(t, f, created.Wave.ID, decKey, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}, func() {
		if err := os.Rename(rootA, movedA); err != nil {
			t.Errorf("rename rootA -> movedA: %v", err)
		}
		if err := os.Symlink(movedA, rootA); err != nil {
			t.Errorf("symlink rootA -> movedA: %v", err)
		}
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, decKey, decPath)
	assertNoWaveGitLockFiles(t, filepath.Join(movedA, ".git"))
	assertSentinelUntouched(t, f.marker)
}

func testWaveApprovalSameSHASwapDuringSQLiteWait(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "swap-sqlite-repos")
	rootA, headA := initCleanGitRepoDir(t, reposDir, "repo-a")
	branchA := runGitInDir(t, rootA, "symbolic-ref", "--short", "HEAD")
	cloneA := cloneSameSHARepoDir(t, rootA, reposDir, "clone-a")
	if got := runGitInDir(t, cloneA, "rev-parse", "HEAD"); got != headA {
		t.Fatalf("expected cloneA same HEAD %s, got %s", headA, got)
	}
	movedA := filepath.Join(reposDir, "moved-a")
	foreignHeadLock := filepath.Join(rootA, ".git", "HEAD.lock")
	foreignRefLock := filepath.Join(rootA, ".git", "refs", "heads", branchA+".lock")
	const foreignSentinel = "foreign-swapped-lock\n"

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 2)
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Same-SHA swap while waiting on SQLite write lock",
		Projects: []app.WaveProjectInput{{Key: "A", ProjectID: projA.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true}},
	})

	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	_, err := runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, decKey, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}, func() {
		if err := os.Rename(rootA, movedA); err != nil {
			t.Errorf("rename rootA -> movedA: %v", err)
			return
		}
		if err := os.Rename(cloneA, rootA); err != nil {
			t.Errorf("rename cloneA -> rootA: %v", err)
			return
		}
		if err := os.WriteFile(foreignHeadLock, []byte(foreignSentinel), 0o600); err != nil {
			t.Errorf("write foreign HEAD.lock: %v", err)
		}
		if err := os.WriteFile(foreignRefLock, []byte(foreignSentinel), 0o600); err != nil {
			t.Errorf("write foreign ref lock: %v", err)
		}
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, decKey, decPath)
	assertNoWaveGitLockFiles(t, filepath.Join(movedA, ".git"))
	if commitErr := tryGitCommitInWaveTest(t, movedA, "after-move.txt", "ok\n"); commitErr != nil {
		t.Fatalf("normal Git write in movedA failed after rollback: %v", commitErr)
	}
	for _, lockPath := range []string{foreignHeadLock, foreignRefLock} {
		// #nosec G304 -- Test-owned temporary lockfile path inside t.TempDir().
		data, readErr := os.ReadFile(lockPath)
		if readErr != nil || string(data) != foreignSentinel {
			t.Fatalf("foreign lockfile %s in swapped rootA was modified or removed: data=%q err=%v", lockPath, string(data), readErr)
		}
	}
	assertSentinelUntouched(t, f.marker)
}

func testWaveApprovalLinkedWorktreePointerEditDuringSQLiteWait(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "wt-pointer-edit-repos")
	mainRoot, _ := initCleanGitRepoDir(t, reposDir, "main-repo")
	linkedA := makeLinkedWorktreeRepo(t, mainRoot, reposDir, "linked-a", "wt-branch-a")
	linkedAlt := makeLinkedWorktreeRepo(t, mainRoot, reposDir, "linked-alt", "wt-branch-alt")
	// #nosec G304 -- Test-owned temporary worktree path inside t.TempDir().
	altDotGit, err := os.ReadFile(filepath.Join(linkedAlt, ".git"))
	if err != nil {
		t.Fatal(err)
	}

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", linkedA, 2)
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Linked worktree in-place .git pointer edit during SQLite wait",
		Projects: []app.WaveProjectInput{{Key: "A", ProjectID: projA.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true}},
	})

	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	_, err = runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, decKey, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}, func() {
		// Overwrite .git pointer in place (preserving inode) to point to linkedAlt's gitdir.
		dotGitPath := filepath.Join(linkedA, ".git")
		// #nosec G304 -- Test-owned temporary worktree path.
		file, openErr := os.OpenFile(dotGitPath, os.O_WRONLY|os.O_TRUNC, 0o600)
		if openErr != nil {
			t.Errorf("open .git in place: %v", openErr)
			return
		}
		_, writeErr := file.Write(altDotGit)
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			t.Errorf("overwrite .git in place: write=%v close=%v", writeErr, closeErr)
		}
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, decKey, decPath)
	assertNoWaveGitLockFiles(t, filepath.Join(mainRoot, ".git"))
	assertSentinelUntouched(t, f.marker)
}

func TestWaveServiceApprovalRejectsExecutableAndRevmuxLossWithoutRuntimeChange(t *testing.T) {
	t.Run("existing-revmux-chmod-lost-during-approveSem-and-sqlite-wait-with-replay", testWaveApprovalExistingRevmuxLoss)
	t.Run("attach-new-adapter-revmux-and-artelctl-loss", testWaveApprovalAttachNewExecutableLoss)
	t.Run("coordinator-mode-does-not-require-revmux", testWaveApprovalCoordinatorModeOptionalRevmux)
}

func testWaveApprovalExistingRevmuxLoss(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "revmux-loss-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 2)
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Existing project revmux executable loss",
		Projects: []app.WaveProjectInput{{Key: "A", ProjectID: projA.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true}},
	})
	revmuxBin := f.cat.ReviewProfiles["revmux"].Binary
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	decIn := store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}

	// 1. Revoke execute permission on revmux while waiting on approveSem (no ACPRuntime refresh).
	semKey := uuid.NewV4().String()
	_, err := runWaveApprovalUnderApproveSemHold(t, f, created.Wave.ID, semKey, decIn, func() {
		if chmodErr := os.Chmod(revmuxBin, 0o600); chmodErr != nil {
			t.Errorf("chmod revmux 0600: %v", chmodErr)
		}
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, semKey, decPath)
	assertNoWaveGitLockFiles(t, filepath.Join(rootA, ".git"))
	chmodWaveTestPath(t, revmuxBin, 0o700)

	// 2. Revoke execute permission on revmux while waiting on SQLite write lock (no ACPRuntime refresh).
	sqlKey := uuid.NewV4().String()
	_, err = runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, sqlKey, decIn, func() {
		if chmodErr := os.Chmod(revmuxBin, 0o600); chmodErr != nil {
			t.Errorf("chmod revmux 0600: %v", chmodErr)
		}
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, sqlKey, decPath)
	assertNoWaveGitLockFiles(t, filepath.Join(rootA, ".git"))
	chmodWaveTestPath(t, revmuxBin, 0o700)

	// 3. Healthy approval succeeds, and exact UUID replay remains intact after revmux removal and root swap.
	winKey := uuid.NewV4().String()
	winRes, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, winKey, http.MethodPost, decPath, decIn)
	if err != nil {
		t.Fatalf("healthy Decide(approved) failed: %v", err)
	}
	if err := os.Remove(revmuxBin); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(rootA, filepath.Join(reposDir, "gone-a")); err != nil {
		t.Fatal(err)
	}
	replayRes, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, winKey, http.MethodPost, decPath, decIn)
	if err != nil || string(replayRes.Body) != string(winRes.Body) {
		t.Fatalf("exact UUID replay after revmux removal and root move failed: err=%v", err)
	}
	assertSentinelUntouched(t, f.marker)
}

func testWaveApprovalAttachNewExecutableLoss(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "attach-exec-loss-repos")
	rootNew, _ := initCleanGitRepoDir(t, reposDir, "repo-new")
	revmuxMode := domain.ReviewModeRevmux
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title: "Attach-new project executable loss",
		Projects: []app.WaveProjectInput{{
			Key:                   "NEW",
			Name:                  "NEW",
			RootPath:              rootNew,
			ReviewMode:            &revmuxMode,
			Coordinator:           &app.AttachProfileSelection{Name: "coord"},
			Developer:             &app.AttachProfileSelection{Name: "dev"},
			Review:                &app.AttachProfileSelection{Name: "revmux"},
			MaxConcurrentRequests: 2,
		}},
		Items: []app.WaveItemInput{{Key: "NEW-1", ProjectKey: "NEW", Goal: "Work NEW", ReviewRequired: true}},
	})
	devBin := f.cat.Profiles["dev"].Command[0]
	revmuxBin := f.cat.ReviewProfiles["revmux"].Binary
	artelctlBin := f.cat.Artelctl
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	decIn := store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}

	// 1. Developer adapter loses execute bit while waiting on SQLite write lock.
	k1 := uuid.NewV4().String()
	_, err := runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, k1, decIn, func() {
		if chmodErr := os.Chmod(devBin, 0o600); chmodErr != nil {
			t.Errorf("chmod dev adapter: %v", chmodErr)
		}
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoLeakedReceipt(t, f.st, k1, decPath)
	assertNoWaveGitLockFiles(t, filepath.Join(rootNew, ".git"))
	chmodWaveTestPath(t, devBin, 0o700)

	// 2. artelctl loses execute bit while waiting on approveSem.
	k2 := uuid.NewV4().String()
	_, err = runWaveApprovalUnderApproveSemHold(t, f, created.Wave.ID, k2, decIn, func() {
		if chmodErr := os.Chmod(artelctlBin, 0o600); chmodErr != nil {
			t.Errorf("chmod artelctl: %v", chmodErr)
		}
	})
	assertWaveServiceConflictVersion(t, err, 1)
	assertNoLeakedReceipt(t, f.st, k2, decPath)
	chmodWaveTestPath(t, artelctlBin, 0o700)

	// 3. revmux binary removed while waiting on SQLite write lock.
	k3 := uuid.NewV4().String()
	_, err = runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, k3, decIn, func() {
		if rmErr := os.Remove(revmuxBin); rmErr != nil {
			t.Errorf("remove revmux: %v", rmErr)
		}
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, k3, decPath)
	assertNoWaveGitLockFiles(t, filepath.Join(rootNew, ".git"))
	assertSentinelUntouched(t, f.marker)
}

func testWaveApprovalCoordinatorModeOptionalRevmux(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "coord-optional-revmux-repos")
	rootC, _ := initCleanGitRepoDir(t, reposDir, "repo-coord")
	coordMode := domain.ReviewModeCoordinator
	res, err := f.attachSvc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		Name:                  "COORD",
		RootPath:              rootC,
		ReviewMode:            &coordMode,
		Coordinator:           app.AttachProfileSelection{Name: "coord"},
		Developer:             app.AttachProfileSelection{Name: "dev"},
		MaxConcurrentRequests: 2,
	})
	if err != nil {
		t.Fatalf("attach coordinator-mode project: %v", err)
	}
	projC := decode[domain.ProjectAttachmentReceipt](t, res)
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Coordinator-mode project does not require revmux",
		Projects: []app.WaveProjectInput{{Key: "COORD", ProjectID: projC.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "C-1", ProjectKey: "COORD", Goal: "Work C", ReviewRequired: false}},
	})

	// Removing revmux binary while waiting on SQLite must NOT block a coordinator-mode project.
	revmuxBin := f.cat.ReviewProfiles["revmux"].Binary
	decKey := uuid.NewV4().String()
	_, err = runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, decKey, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}, func() {
		if rmErr := os.Remove(revmuxBin); rmErr != nil {
			t.Errorf("remove optional revmux: %v", rmErr)
		}
	})
	if err != nil {
		t.Fatalf("coordinator-mode approval unexpectedly rejected when optional revmux removed: %v", err)
	}
	assertNoWaveGitLockFiles(t, filepath.Join(rootC, ".git"))
	assertSentinelUntouched(t, f.marker)
}

func TestWaveServiceApprovalRejectsWorktreesRootAndGitMetadataDrift(t *testing.T) {
	t.Run("existing-worktrees-root-nonprivate-and-commondir-worktrees-readonly-with-replay", testWaveApprovalExistingWorktreesAndMetadataDrift)
	t.Run("attach-new-absent-worktrees-root-parent-and-commondir-metadata", testWaveApprovalAttachNewAbsentRootAndMetadataDrift)
	t.Run("reflog-dir-checked-only-when-enabled", testWaveApprovalReflogMetadataConditionallyChecked)
}

func testWaveApprovalExistingWorktreesAndMetadataDrift(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "wt-meta-existing-repos")
	rootA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	wtRoot := f.paths.DataDir + ".worktrees"
	if err := os.MkdirAll(wtRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restoreWaveTestMode(wtRoot, 0o700) })
	commonWTDir := filepath.Join(rootA, ".git", "worktrees")
	if err := os.MkdirAll(commonWTDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restoreWaveTestMode(commonWTDir, 0o700) })

	projA := mustAttachWaveFixtureProject(t, f.attachSvc, "A", rootA, 2)
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Existing project worktrees root and Git metadata drift",
		Projects: []app.WaveProjectInput{{Key: "A", ProjectID: projA.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "A-1", ProjectKey: "A", Goal: "Work A", ReviewRequired: true}},
	})
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	decIn := store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}

	// 1. Managed worktrees root made non-private (0755) while waiting on SQLite.
	k1 := uuid.NewV4().String()
	_, err := runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, k1, decIn, func() {
		chmodWaveTestPath(t, wtRoot, 0o755)
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, k1, decPath)
	chmodWaveTestPath(t, wtRoot, 0o700)

	// 2. commonDir/worktrees made read-only (0500) while waiting on SQLite (inodes/HEAD/runtime/DB unchanged).
	k2 := uuid.NewV4().String()
	_, err = runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, k2, decIn, func() {
		chmodWaveTestPath(t, commonWTDir, 0o500)
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, k2, decPath)
	chmodWaveTestPath(t, commonWTDir, 0o700)

	// 3. Healthy environment commits cleanly, and exact UUID replay still succeeds after later drift.
	winKey := uuid.NewV4().String()
	winRes, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, winKey, http.MethodPost, decPath, decIn)
	if err != nil {
		t.Fatalf("healthy Decide(approved) failed: %v", err)
	}
	chmodWaveTestPath(t, wtRoot, 0o755)
	chmodWaveTestPath(t, commonWTDir, 0o500)
	replayRes, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, winKey, http.MethodPost, decPath, decIn)
	if err != nil || string(replayRes.Body) != string(winRes.Body) {
		t.Fatalf("exact UUID replay after worktrees/metadata drift failed: err=%v", err)
	}
	assertNoWaveGitLockFiles(t, filepath.Join(rootA, ".git"))
	assertSentinelUntouched(t, f.marker)
}

func testWaveApprovalAttachNewAbsentRootAndMetadataDrift(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "wt-meta-attach-repos")
	rootNew, _ := initCleanGitRepoDir(t, reposDir, "repo-new")
	wtRoot := f.paths.DataDir + ".worktrees"
	if _, err := os.Lstat(wtRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected managed worktrees root %s legitimately absent, err=%v", wtRoot, err)
	}
	wtParent := filepath.Dir(wtRoot)
	t.Cleanup(func() { restoreWaveTestMode(wtParent, 0o700) })
	commonWTDir := filepath.Join(rootNew, ".git", "worktrees")
	if err := os.MkdirAll(commonWTDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restoreWaveTestMode(commonWTDir, 0o700) })

	revmuxMode := domain.ReviewModeRevmux
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title: "Attach-new absent worktrees root parent and Git metadata drift",
		Projects: []app.WaveProjectInput{{
			Key:                   "NEW",
			Name:                  "NEW",
			RootPath:              rootNew,
			ReviewMode:            &revmuxMode,
			Coordinator:           &app.AttachProfileSelection{Name: "coord"},
			Developer:             &app.AttachProfileSelection{Name: "dev"},
			Review:                &app.AttachProfileSelection{Name: "revmux"},
			MaxConcurrentRequests: 2,
		}},
		Items: []app.WaveItemInput{{Key: "NEW-1", ProjectKey: "NEW", Goal: "Work NEW", ReviewRequired: true}},
	})
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	decIn := store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}

	// 1. With worktreesRoot legitimately absent, losing write permission on its parent rejects inside SQLite.
	k1 := uuid.NewV4().String()
	_, err := runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, k1, decIn, func() {
		chmodWaveTestPath(t, wtParent, 0o500)
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, k1, decPath)
	chmodWaveTestPath(t, wtParent, 0o700)

	// 2. commonDir/worktrees made read-only while waiting on SQLite rejects inside SQLite.
	k2 := uuid.NewV4().String()
	_, err = runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, k2, decIn, func() {
		chmodWaveTestPath(t, commonWTDir, 0o500)
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, k2, decPath)
	chmodWaveTestPath(t, commonWTDir, 0o700)

	// 3. Restoring permissions allows approval to succeed even with worktreesRoot legitimately absent.
	winKey := uuid.NewV4().String()
	if _, err := f.waveSvc.Decide(t.Context(), domain.RequestOwner, created.Wave.ID, winKey, http.MethodPost, decPath, decIn); err != nil {
		t.Fatalf("healthy attach_new Decide(approved) with absent worktrees root failed: %v", err)
	}
	assertNoWaveGitLockFiles(t, filepath.Join(rootNew, ".git"))
	assertSentinelUntouched(t, f.marker)
}

func testWaveApprovalReflogMetadataConditionallyChecked(t *testing.T) {
	f := newWaveServiceFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "wt-meta-reflog-repos")

	// Repo 1: reflog disabled (core.logAllRefUpdates=false) -> read-only logs/refs/heads dir must NOT block approval.
	rootNoLog, _ := initCleanGitRepoDir(t, reposDir, "repo-nolog")
	runGitInDir(t, rootNoLog, "config", "core.logAllRefUpdates", "false")
	noLogDir := filepath.Join(rootNoLog, ".git", "logs", "refs", "heads")
	if err := os.MkdirAll(noLogDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restoreWaveTestMode(noLogDir, 0o700) })
	projNoLog := mustAttachWaveFixtureProject(t, f.attachSvc, "NOLOG", rootNoLog, 2)
	waveNoLog := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Reflog disabled skips logs writability",
		Projects: []app.WaveProjectInput{{Key: "NOLOG", ProjectID: projNoLog.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "NL-1", ProjectKey: "NOLOG", Goal: "Work", ReviewRequired: true}},
	})
	_, err := runWaveApprovalUnderSQLiteHold(t, f, waveNoLog.Wave.ID, uuid.NewV4().String(), store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: waveNoLog.Version.Digest, Decision: domain.WaveDecisionApproved,
	}, func() {
		chmodWaveTestPath(t, noLogDir, 0o500)
	})
	if err != nil {
		t.Fatalf("approval unexpectedly rejected when reflog disabled and logs read-only: %v", err)
	}

	// Repo 2: reflog enabled (default) -> read-only logs/refs/heads dir MUST reject inside SQLite guard.
	rootWithLog, _ := initCleanGitRepoDir(t, reposDir, "repo-withlog")
	withLogDir := filepath.Join(rootWithLog, ".git", "logs", "refs", "heads")
	if err := os.MkdirAll(withLogDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restoreWaveTestMode(withLogDir, 0o700) })
	projWithLog := mustAttachWaveFixtureProject(t, f.attachSvc, "WITHLOG", rootWithLog, 2)
	waveWithLog := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Reflog enabled enforces logs writability",
		Projects: []app.WaveProjectInput{{Key: "WITHLOG", ProjectID: projWithLog.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "WL-1", ProjectKey: "WITHLOG", Goal: "Work", ReviewRequired: true}},
	})
	kFail := uuid.NewV4().String()
	_, err = runWaveApprovalUnderSQLiteHold(t, f, waveWithLog.Wave.ID, kFail, store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: waveWithLog.Version.Digest, Decision: domain.WaveDecisionApproved,
	}, func() {
		chmodWaveTestPath(t, withLogDir, 0o500)
	})
	assertWaveSQLiteGuardConflict(t, err, 1)
	assertNoWaveDecisionRecorded(t, f.waveSvc, waveWithLog.Wave.ID)
	assertNoLeakedReceipt(t, f.st, kFail, "/v1/waves/"+waveWithLog.Wave.ID+"/decisions")
	assertSentinelUntouched(t, f.marker)
}

func testWaveApprovalTopologyDrift(t *testing.T, change string) {
	t.Helper()
	f := newWaveServiceFixture(t)
	repos := makePrivateDir(t, t.TempDir(), "topology")
	root, head := initCleanGitRepoDir(t, repos, "primary")
	project := mustAttachWaveFixtureProject(t, f.attachSvc, "PRIMARY", root, 4)
	peer := filepath.Join(repos, "peer")
	staged := filepath.Join(repos, "staged")
	if change == "peer" || change == "open-workspace" {
		peer, _ = initCleanGitRepoDir(t, repos, "peer")
		neighbor := registerUnboundWaveProject(t, f.st, "PEER", peer, domain.ReviewModeCoordinator)
		if change == "open-workspace" {
			mustCreateAttachRequest(t, f.st, neighbor.ID, "Outstanding work in the old checkout")
			other, _ := initCleanGitRepoDir(t, repos, "other")
			updateWaveProjectRow(t, f.st, neighbor.ID, func(p *domain.Project) { p.RootPath = other })
			if _, err := f.rt.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		// Prepare before preview so the worktree registry itself stays unchanged
		// during the swap. Only a check of the peer at its registered path can catch it.
		runGitInDir(t, root, "worktree", "add", "--detach", staged, head)
	}
	created := mustCreateWaveReceipt(t, f.waveSvc, app.WaveSpecInput{
		Title:    "Approval during topology change",
		Projects: []app.WaveProjectInput{{Key: "PRIMARY", ProjectID: project.Project.ID}},
		Items:    []app.WaveItemInput{{Key: "TASK", ProjectKey: "PRIMARY", Goal: "Work", ReviewRequired: true}},
	})
	if got := created.Version.Projects[0].SharedRepoGroupLimit; got != 4 {
		t.Fatalf("initial shared limit = %d, want 4", got)
	}
	key := uuid.NewV4().String()
	input := store.DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}
	mutate := func() {
		if change == "peer" || change == "open-workspace" {
			if err := os.Rename(peer, peer+"-original"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(staged, peer); err != nil {
				t.Fatal(err)
			}
			return
		}
		nested := filepath.Join(f.cat.Profiles["coord"].Home, "nested")
		runGitInDir(t, root, "worktree", "add", "--detach", nested, head)
	}
	if change == "before-lock" {
		_, err := runWaveApprovalUnderApproveSemHold(t, f, created.Wave.ID, key, input, mutate)
		assertWaveServiceConflictVersion(t, err, 1)
	} else {
		_, err := runWaveApprovalUnderSQLiteHold(t, f, created.Wave.ID, key, input, mutate)
		assertWaveSQLiteGuardConflict(t, err, 1)
	}
	assertNoWaveDecisionRecorded(t, f.waveSvc, created.Wave.ID)
	assertNoLeakedReceipt(t, f.st, key, "/v1/waves/"+created.Wave.ID+"/decisions")
	assertNoWaveGitLockFiles(t, filepath.Join(root, ".git"))
}
