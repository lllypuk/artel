package app_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func createBoundTestProject(t *testing.T, f *fixture, name string) (domain.Project, string) {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	sha := initFixtureGitRepo(t, repo)
	proj := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr(name), RootPath: ptr(repo)}))
	return proj, sha
}

func makeExecutableStub(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Synthetic test executable stub in private TempDir.
	if err := os.Chmod(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func makePrivateDir(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestACPWorkersZeroProjectsStaysAliveUntilCancelled(t *testing.T) {
	f := setup(t)
	baseDir := makePrivateDir(t, t.TempDir(), "profiles")
	cliBin := makeExecutableStub(t, baseDir, "artelctl")
	coordHome := makePrivateDir(t, baseDir, "coord-home")
	devHome := makePrivateDir(t, baseDir, "dev-home")

	cfg := acp.Config{
		Artelctl:           cliBin,
		TurnTimeoutSeconds: 30,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{cliBin}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{cliBin}, Home: devHome, Model: "gemini-neon"},
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	workers := app.ACPWorkers{
		Config:     cfg,
		Database:   f.s,
		Paths:      local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")},
		OwnerToken: "owner-token",
		Endpoint:   "https://127.0.0.1:1",
	}
	done := make(chan error, 1)
	go func() { done <- workers.Run(ctx) }()

	select {
	case err := <-done:
		t.Fatalf("ACPWorkers.Run with zero projects exited early: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ACPWorkers.Run returned error on cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ACPWorkers.Run did not stop after context cancel")
	}
}

func enqueueTestResearch(t *testing.T, s *store.Store, proj domain.Project, baseSHA string) domain.EpicGoal {
	t.Helper()
	goalRes, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: proj.ID, Brief: "Research on drifted binding",
	})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(goalRes.Body, &goal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), store.EnqueueEpicResearchInput{
		ProjectID: proj.ID, ExpectedVersion: 0, ProjectRoot: proj.RootPath, RepoCommonDir: filepath.Join(proj.RootPath, ".git"), BaseSHA: baseSHA,
		Binding: store.EpicResearchBinding{Mode: "landlock", Fingerprint: strings.Repeat("a", 64)},
	}); err != nil {
		t.Fatal(err)
	}
	return goal
}

func assertDriftedReadinessSanitized(t *testing.T, r *app.ProjectReadiness, projA, projB string, forbidden ...string) {
	t.Helper()
	repA, err := r.Check(t.Context(), projA)
	if err != nil || !repA.Ready {
		t.Fatalf("expected healthy project A ready, got %+v err=%v", repA, err)
	}
	if repA.Configured.CoordinatorProfile == nil || repA.Configured.DeveloperProfile == nil {
		t.Fatalf("expected healthy project A named profile refs, got %+v", repA.Configured)
	}
	repB, err := r.Check(t.Context(), projB)
	if err != nil || repB.Ready {
		t.Fatalf("expected drifted project B not ready, got %+v err=%v", repB, err)
	}
	if repB.Configured.BindingSource != app.BindingSourceDurableInvalid || repB.Configured.CoordinatorProfile != nil || repB.Configured.DeveloperProfile != nil {
		t.Fatalf("expected drifted project B binding_source=durable_invalid with no leaked profile refs, got %+v", repB.Configured)
	}
	rawRepB, _ := json.Marshal(repB)
	if !strings.Contains(string(rawRepB), string(acp.BindingIssueProfileVersionMismatch)) {
		t.Fatalf("expected version mismatch code in readiness report, got %s", rawRepB)
	}
	for _, secret := range forbidden {
		if strings.Contains(string(rawRepB), secret) {
			t.Fatalf("readiness report leaked secret %q: %s", secret, rawRepB)
		}
	}
}

func TestBoundProjectReadinessAndRestartProfileMismatchFailsClosed(t *testing.T) {
	f := setup(t)
	projA, _ := createBoundTestProject(t, f, "proj-a")
	projB, shaB := createBoundTestProject(t, f, "proj-b")

	baseDir := makePrivateDir(t, t.TempDir(), "catalog")
	cliBin := makeExecutableStub(t, baseDir, "artelctl")
	adapterBin := makeExecutableStub(t, baseDir, "fake-acp")
	coordHome := makePrivateDir(t, baseDir, "coord-home")
	devAHome := makePrivateDir(t, baseDir, "dev-a-home")
	devBHome := makePrivateDir(t, baseDir, "dev-b-home")

	coord := acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"}
	devA := acp.Profile{Command: []string{adapterBin}, Home: devAHome, Model: "gemini-neon"}
	devB := acp.Profile{Command: []string{adapterBin}, Home: devBHome, Model: "claude-opus"}

	bindProject := func(p domain.Project, devName string, dev acp.Profile) {
		t.Helper()
		b := domain.ProjectACPBinding{
			ProjectID:             p.ID,
			CanonicalRoot:         p.RootPath,
			RepoCommonDir:         filepath.Join(p.RootPath, ".git"),
			ObjectFormat:          "sha1",
			Coordinator:           domain.ProfileRef{Name: "coord-secret", Version: coord.Version()},
			Developer:             domain.ProfileRef{Name: devName, Version: dev.Version()},
			MaxConcurrentRequests: 1,
		}
		if _, err := f.s.CreateProjectACPBinding(t.Context(), store.Mutation{
			Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: p.ID,
		}, b); err != nil {
			t.Fatal(err)
		}
	}
	bindProject(projA, "dev-a-secret", devA)
	bindProject(projB, "dev-b-secret", devB)

	catalog := acp.Config{
		Artelctl:           cliBin,
		TurnTimeoutSeconds: 30,
		Profiles: map[string]acp.Profile{
			"coord-secret": coord,
			"dev-a-secret": devA,
			"dev-b-secret": devB,
		},
	}

	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}

	rtOK, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, catalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	readinessOK := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rtOK)
	for _, id := range []string{projA.ID, projB.ID} {
		rep, checkErr := readinessOK.Check(t.Context(), id)
		if checkErr != nil || !rep.Ready {
			t.Fatalf("expected project %s ready, got ready=%v issues=%+v err=%v", id, rep.Ready, rep.Checks.ACP.Issues, checkErr)
		}
	}

	goal := enqueueTestResearch(t, f.s, projB, shaB)
	reqARes, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: projA.ID, Goal: "Work A"})
	if err != nil {
		t.Fatal(err)
	}
	var reqA domain.Request
	if err := json.Unmarshal(reqARes.Body, &reqA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: projB.ID, Goal: "Work B"}); err != nil {
		t.Fatal(err)
	}

	changedCatalog := acp.CloneConfig(catalog)
	changedDevB := devB
	changedDevB.Model = "claude-opus-changed"
	changedCatalog.Profiles["dev-b-secret"] = changedDevB

	rtDrifted, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, changedCatalog, nil)
	if err != nil {
		t.Fatal(err)
	}
	readinessDrifted := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rtDrifted)
	assertDriftedReadinessSanitized(t, readinessDrifted, projA.ID, projB.ID, "dev-b-secret", devBHome, adapterBin, "claude-opus-changed")

	var runCountA, runCountB atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.RequestID == reqA.ID {
			runCountA.Add(1)
			if err := turn.BeforePrompt("sess-a", acp.SessionInfo{}); err != nil {
				return acp.TurnObservation{}, err
			}
			_, err := f.s.MutateRequest(ctx, store.RequestTarget{RequestID: reqA.ID, Actor: domain.Coordinator, Action: "ask"}, uuid.NewV4().String(), store.RequestInput{
				Question: "Hold A", Options: []string{"ok"}, Scope: "test", Recommendation: "ok",
			})
			return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, err
		}
		runCountB.Add(1)
		return acp.TurnObservation{}, nil
	}))

	ctx, cancel := context.WithCancel(t.Context())
	workers := app.ACPWorkers{
		Config:     changedCatalog,
		Database:   f.s,
		Paths:      paths,
		OwnerToken: "owner-token",
		Endpoint:   "https://127.0.0.1:1",
	}
	done := make(chan error, 1)
	go func() { done <- workers.Run(ctx) }()

	acpEventually(t, func() bool {
		v, err := f.s.ReadEpicGoal(t.Context(), projB.ID, goal.ID)
		return runCountA.Load() == 1 && err == nil && v.Research != nil && v.Research.State == domain.EpicResearchFailed
	})
	time.Sleep(150 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if runCountB.Load() != 0 {
		t.Fatalf("drifted project B was dispatched %d times; expected 0", runCountB.Load())
	}
}

func TestACPWorkersPreDispatchBlocksDriftedBindingVersion(t *testing.T) {
	f := setup(t)
	proj, _ := createBoundTestProject(t, f, "pre-dispatch")

	baseDir := makePrivateDir(t, t.TempDir(), "pre")
	cliBin := makeExecutableStub(t, baseDir, "artelctl")
	adapterBin := makeExecutableStub(t, baseDir, "fake-acp")
	coordHome := makePrivateDir(t, baseDir, "coord-home")
	devHome := makePrivateDir(t, baseDir, "dev-home")

	coordBound := acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"}
	coordStale := acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4-tampered"}
	dev := acp.Profile{Command: []string{adapterBin}, Home: devHome, Model: "gemini-neon"}

	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	// Initialize ACPRuntime with coordStale BEFORE storing the durable binding
	// for coordBound so the published snapshot holds a drifted coordinator profile
	// relative to SQLite without calling Refresh.
	staleRT, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, acp.Config{
		Artelctl:           cliBin,
		TurnTimeoutSeconds: 30,
		Projects: map[string]acp.Project{
			proj.ID: {Coordinator: coordStale, Developer: dev},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	b := domain.ProjectACPBinding{
		ProjectID:             proj.ID,
		CanonicalRoot:         proj.RootPath,
		RepoCommonDir:         filepath.Join(proj.RootPath, ".git"),
		Coordinator:           domain.ProfileRef{Name: "coord", Version: coordBound.Version()},
		Developer:             domain.ProfileRef{Name: "dev", Version: dev.Version()},
		MaxConcurrentRequests: 1,
	}
	if _, err := f.s.CreateProjectACPBinding(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: proj.ID,
	}, b); err != nil {
		t.Fatal(err)
	}
	reqRes, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: "Pre-dispatch test"})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}

	var adapterCalls atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(_ context.Context, _ acp.Turn) (acp.TurnObservation, error) {
		adapterCalls.Add(1)
		return acp.TurnObservation{}, nil
	}))

	ctx, cancel := context.WithCancel(t.Context())
	workers := app.ACPWorkers{
		Runtime:    staleRT,
		Database:   f.s,
		Paths:      paths,
		OwnerToken: "owner-token",
		Endpoint:   "https://127.0.0.1:1",
	}
	done := make(chan error, 1)
	go func() { done <- workers.Run(ctx) }()

	acpEventually(t, func() bool {
		turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: req.ID})
		return err == nil && len(turns) == 1 && turns[0].Status == "closed" && turns[0].Blocked
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if adapterCalls.Load() != 0 {
		t.Fatalf("expected 0 adapter launches when binding version mismatches, got %d", adapterCalls.Load())
	}
}

func TestCatalogProtectedPathsIncludedInWorkspaceAndResearchChecks(t *testing.T) {
	paths := local.Paths{DataDir: "/srv/artel/data", TokenFile: filepath.Join("/srv/artel", "owner-cred")}
	cfg := acp.Config{
		Artelctl: "/srv/artel/artelctl",
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{"/opt/bin/codex"}, Home: "/srv/private/coord-home", Model: "m"},
		},
		ReviewProfiles: map[string]acp.ReviewConfig{
			"rev": {Binary: "/opt/bin/revmux", AgyBin: "/opt/bin/agy", ConfigDir: "/srv/private/rev-cfg", Home: "/srv/private/rev-home"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"res": {
				Mode:           acp.ResearchNative,
				TrustedAdapter: true,
				Profile:        &acp.Profile{Command: []string{"/opt/bin/codex"}, Home: "/srv/private/res-home", Model: "m"},
				SandboxOption:  &acp.Option{ID: "mode", Value: "read-only"},
				PolicyFile:     "/srv/private/res-home/policy.toml",
			},
		},
	}

	wsRoots := app.WorkspaceForbiddenRoots(paths, "inst-1", cfg)
	for _, want := range []string{"/srv/private/coord-home", "/opt/bin/revmux", "/opt/bin/agy", "/srv/private/rev-cfg", "/srv/private/rev-home", "/srv/private/res-home"} {
		if !containsString(wsRoots, want) {
			t.Fatalf("WorkspaceForbiddenRoots missing catalog path %s: %v", want, wsRoots)
		}
	}

	resRoots := app.ResearchPrivateDeniedPaths(paths, "inst-1", cfg)
	for _, want := range []string{"/srv/private/coord-home", "/srv/private/rev-cfg", "/srv/private/rev-home", "/srv/private/res-home"} {
		if !containsString(resRoots, want) {
			t.Fatalf("ResearchPrivateDeniedPaths missing catalog path %s: %v", want, resRoots)
		}
	}
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}
