package app_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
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

	// Register an unrelated unbound sibling worktree on the same Git common dir;
	// absent from ProjectLimits, it must NOT artificially clamp EXT down to 1 even when included in the wave as existing.
	unboundSibRoot := filepath.Join(reposDir, "ext-unbound-sibling")
	runGitInDir(t, extRoot, "worktree", "add", "-b", "ext-unbound-sib-branch", unboundSibRoot)
	var err error
	unboundSibRoot, err = filepath.EvalSymlinks(unboundSibRoot)
	if err != nil {
		t.Fatal(err)
	}
	unboundSib := registerUnboundWaveProject(t, f.st, "EXT-UNBOUND-SIB", unboundSibRoot, revmuxMode)

	if _, err := f.rt.Refresh(t.Context()); err != nil {
		t.Fatalf("runtime refresh failed: %v", err)
	}
	snap := f.rt.Snapshot()
	if snap.ProjectRepoDirs[extUnbound.ID] == "" || snap.ProjectRepoDirs[unboundSib.ID] == "" {
		t.Fatalf("expected unbound registered projects in ProjectRepoDirs: %v", snap.ProjectRepoDirs)
	}
	if _, hasLimit := snap.ProjectLimits[extUnbound.ID]; hasLimit {
		t.Fatalf("expected unbound project %s absent from ProjectLimits, got %v", extUnbound.ID, snap.ProjectLimits)
	}
	if _, hasLimit := snap.ProjectLimits[unboundSib.ID]; hasLimit {
		t.Fatalf("expected unbound sibling %s absent from ProjectLimits, got %v", unboundSib.ID, snap.ProjectLimits)
	}

	spec := app.WaveSpecInput{
		Title: "Attach existing with proposed limit 4",
		Projects: []app.WaveProjectInput{
			{
				Key:                   "EXT",
				ProjectID:             extUnbound.ID,
				RootPath:              extRoot,
				ReviewMode:            &revmuxMode,
				ExpectedHead:          extHead,
				Coordinator:           &app.AttachProfileSelection{Name: "coord"},
				Developer:             &app.AttachProfileSelection{Name: "dev"},
				Review:                &app.AttachProfileSelection{Name: "revmux"},
				MaxConcurrentRequests: 4,
			},
			{
				Key:       "EXT-UNBOUND-SIB",
				ProjectID: unboundSib.ID,
			},
		},
		Items: []app.WaveItemInput{
			{Key: "EXT-1", ProjectKey: "EXT", Goal: "Implement EXT-1", ReviewRequired: true},
			{Key: "EXT-UNBOUND-1", ProjectKey: "EXT-UNBOUND-SIB", Goal: "Blocked unbound sibling work"},
		},
	}

	assertWaveSharedLimitPreview(t, f.waveSvc, spec, 4)

	// Add a bound neighbor project on a linked worktree sharing the same Git common dir with a stricter cap (2).
	sibRoot := filepath.Join(reposDir, "ext-sibling")
	runGitInDir(t, extRoot, "worktree", "add", "-b", "ext-sibling-branch", sibRoot)
	sibRoot, err = filepath.EvalSymlinks(sibRoot)
	if err != nil {
		t.Fatal(err)
	}
	mustAttachWaveFixtureProject(t, f.attachSvc, "EXT-SIB", sibRoot, 2)

	assertWaveSharedLimitPreview(t, f.waveSvc, spec, 2)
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
