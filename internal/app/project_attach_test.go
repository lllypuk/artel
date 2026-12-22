package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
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
)

func initCleanGitRepoDir(t *testing.T, parent, name string) (string, string) {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	sha := initFixtureGitRepo(t, resolved)
	return resolved, sha
}

func makeSentinelCatalog(t *testing.T) (runtimeTestCatalog, string) {
	t.Helper()
	baseDir := makePrivateDir(t, t.TempDir(), "attach-sentinel-cat")
	marker := filepath.Join(baseDir, "sentinel-executed.log")
	writeSentinel := func(name string) string {
		t.Helper()
		p := filepath.Join(baseDir, name)
		script := "#!/bin/sh\necho executed >> '" + marker + "'\nexit 0\n"
		// #nosec G306 -- Test-owned executable sentinel fixture.
		if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cliBin := writeSentinel("artelctl")
	adapterBin := writeSentinel("fake-acp")
	revmuxBin := writeSentinel("fake-revmux")
	checkBin := writeSentinel("fake-check")
	coordHome := makePrivateDir(t, baseDir, "coord-home")
	devHome := makePrivateDir(t, baseDir, "dev-home")
	revHome := makePrivateDir(t, baseDir, "rev-home")
	revCfgDir := makePrivateDir(t, baseDir, "rev-cfg")

	coord := acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"}
	dev := acp.Profile{Command: []string{adapterBin}, Home: devHome, Model: "gemini-neon"}
	rev := acp.ReviewConfig{
		Binary:         revmuxBin,
		ConfigDir:      revCfgDir,
		Home:           revHome,
		TimeoutSeconds: 30,
		InitialProfile: "hybrid",
		ConfirmProfile: "hybrid-final",
		MaxRounds:      3,
		CodexSandbox:   "read-only",
	}
	checks := acp.DeliveryChecksConfig{
		Default:        "unit",
		TimeoutSeconds: 30,
		Checks: map[string]acp.DeliveryCheck{
			"unit": {Command: []string{checkBin}},
		},
	}
	return runtimeTestCatalog{
		cfg: acp.Config{
			Artelctl:           cliBin,
			TurnTimeoutSeconds: 30,
			Profiles:           map[string]acp.Profile{"coord": coord, "dev": dev},
			ReviewProfiles:     map[string]acp.ReviewConfig{"revmux": rev},
			DeliveryCheckProfiles: map[string]acp.DeliveryChecksConfig{
				"checks": checks,
			},
		},
		coord:  coord,
		dev:    dev,
		rev:    rev,
		checks: checks,
	}, marker
}

func assertSentinelUntouched(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expected zero executable/model invocations during setup, marker exists: %v", err)
	}
}

func mustAttachProject(t *testing.T, svc *app.ProjectAttachmentService, key string, req app.AttachProjectRequest) (domain.ProjectAttachmentReceipt, []byte) {
	t.Helper()
	if key == "" {
		key = uuid.NewV4().String()
	}
	res, err := svc.Attach(t.Context(), key, http.MethodPost, "/v1/projects/attach", req)
	if err != nil || res.Status != http.StatusCreated {
		t.Fatalf("Attach(%s/%s) failed: status=%d err=%v", req.Name, req.ProjectID, res.Status, err)
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(res.Body, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt, res.Body
}

func waitForSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func mustCreateAttachRequest(t *testing.T, s *store.Store, projectID, goal string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projectID, Goal: goal,
	}); err != nil {
		t.Fatal(err)
	}
}

type attachMidTurnProbes struct {
	enteredA chan struct{}
	releaseA chan struct{}
	enteredB chan struct{}
	enteredC chan struct{}
	runsA    atomic.Int32
	runsB    atomic.Int32
	runsC    atomic.Int32
}

func installAttachMidTurnFakeACP(t *testing.T, s *store.Store) *attachMidTurnProbes {
	t.Helper()
	p := &attachMidTurnProbes{
		enteredA: make(chan struct{}),
		releaseA: make(chan struct{}),
		enteredB: make(chan struct{}),
		enteredC: make(chan struct{}),
	}
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("sess-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		val, err := s.ReadRequest(ctx, store.RequestTarget{Actor: domain.RequestOwner, Action: "show", RequestID: turn.RequestID}, store.RequestQuery{})
		if err != nil {
			return acp.TurnObservation{}, err
		}
		switch val.(domain.Request).Goal {
		case "Active Turn A":
			if p.runsA.Add(1) == 1 {
				close(p.enteredA)
			}
			select {
			case <-p.releaseA:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
		case "Parallel Turn B":
			if p.runsB.Add(1) == 1 {
				close(p.enteredB)
			}
		case "Shared Repo Turn C":
			if p.runsC.Add(1) == 1 {
				close(p.enteredC)
			}
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, s, turn.RequestID, "Hold")
	}))
	return p
}

func TestProjectAttachmentServiceZeroToActiveAndMidTurnWithoutRestart(t *testing.T) {
	f := setup(t)
	cat, marker := makeSentinelCatalog(t)
	paths := local.Paths{DataDir: f.s.DataDir(), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	runtime, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, runtime)
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, runtime)
	checkRunner := app.NewDeliveryUnitCheckRunnerFromRuntime(f.s, runtime)
	attachSvc := app.NewProjectAttachmentService(f.s, runtime, readiness, paths, instance, nil)

	probes := installAttachMidTurnFakeACP(t, f.s)
	startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: runtime, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})

	catalog := attachSvc.Catalog()
	if !catalog.ACPConfigLoaded || len(catalog.Profiles) != 2 || len(catalog.ReviewProfiles) != 1 || len(catalog.DeliveryCheckProfiles) != 1 {
		t.Fatalf("unexpected catalog summary: %+v", catalog)
	}
	assertSentinelUntouched(t, marker)

	reposDir := makePrivateDir(t, t.TempDir(), "repos")
	repoA, shaA := initCleanGitRepoDir(t, reposDir, "repo-a")
	modeRevmux := domain.ReviewModeRevmux
	receiptA, _ := mustAttachProject(t, attachSvc, "", app.AttachProjectRequest{
		Name:                  "Project A",
		RootPath:              repoA,
		ReviewMode:            &modeRevmux,
		ExpectedHead:          shaA,
		ExpectedObjectFormat:  "sha1",
		ExpectedRepoCommonDir: filepath.Join(repoA, ".git"),
		Coordinator:           app.AttachProfileSelection{Name: "coord", Version: cat.coord.Version()},
		Developer:             app.AttachProfileSelection{Name: "dev", Version: cat.dev.Version()},
		Review:                &app.AttachProfileSelection{Name: "revmux", Version: cat.rev.Version()},
		DeliveryChecks:        &app.AttachProfileSelection{Name: "checks", Version: cat.checks.Version()},
		MaxConcurrentRequests: 1,
	})
	if !receiptA.CreatedProject || receiptA.HeadRevision != shaA || !checkRunner.HasProjectCheck(receiptA.Project.ID) {
		t.Fatalf("unexpected receiptA: %+v", receiptA)
	}
	if repA, err := readiness.Check(t.Context(), receiptA.Project.ID); err != nil || !repA.Ready || !repA.Configured.RevmuxConfigured {
		t.Fatalf("expected A ready immediately after attach, got %+v err=%v", repA, err)
	}
	assertSentinelUntouched(t, marker)

	mustCreateAttachRequest(t, f.s, receiptA.Project.ID, "Active Turn A")
	waitForSignal(t, probes.enteredA, "Project A turn")

	repoB, shaB := initCleanGitRepoDir(t, reposDir, "repo-b")
	receiptB, _ := mustAttachProject(t, attachSvc, "", app.AttachProjectRequest{
		Name: "Project B", RootPath: repoB, ExpectedHead: shaB,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	})
	linkedC := filepath.Join(reposDir, "repo-a-linked")
	runGitInDir(t, repoA, "worktree", "add", "-b", "linked-c", linkedC, shaA)
	receiptC, _ := mustAttachProject(t, attachSvc, "", app.AttachProjectRequest{
		Name: "Project C Linked", RootPath: linkedC, ExpectedHead: shaA,
		ExpectedRepoCommonDir: filepath.Join(repoA, ".git"),
		Coordinator:           app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	})

	mustCreateAttachRequest(t, f.s, receiptB.Project.ID, "Parallel Turn B")
	waitForSignal(t, probes.enteredB, "independent Project B turn while A running")

	mustCreateAttachRequest(t, f.s, receiptC.Project.ID, "Shared Repo Turn C")
	select {
	case <-probes.enteredC:
		t.Fatal("linked Project C ran concurrently with active Project A on same Git common dir")
	case <-time.After(250 * time.Millisecond):
	}

	close(probes.releaseA)
	waitForSignal(t, probes.enteredC, "linked Project C turn after A released shared slot")
	if probes.runsA.Load() != 1 || probes.runsB.Load() != 1 || probes.runsC.Load() != 1 {
		t.Fatalf("unexpected run counts: A=%d B=%d C=%d", probes.runsA.Load(), probes.runsB.Load(), probes.runsC.Load())
	}
	assertSentinelUntouched(t, marker)
}

func TestProjectAttachmentServiceValidationRejectsSpoofingAndUnsafeInputs(t *testing.T) {
	f := setup(t)
	cat, marker := makeSentinelCatalog(t)
	ownerDir := makePrivateDir(t, t.TempDir(), "owner-dir")
	tokenFile := filepath.Join(makePrivateDir(t, t.TempDir(), "tok-dir"), "owner.token")
	paths := local.Paths{DataDir: f.s.DataDir(), TokenFile: tokenFile}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// Manual mode (acpLoaded=false): Catalog reports false and Attach rejects cleanly.
	manualRT, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, false, acp.Config{}, nil, ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	manualSvc := app.NewProjectAttachmentService(f.s, manualRT, app.NewProjectReadinessWithRuntime(f.s, paths, instance, manualRT), paths, instance, nil)
	if manualCat := manualSvc.Catalog(); manualCat.ACPConfigLoaded || len(manualCat.Profiles) != 0 {
		t.Fatalf("expected manual catalog false/empty, got %+v", manualCat)
	}
	reposDir := makePrivateDir(t, t.TempDir(), "val-repos")
	validRepo, validSHA := initCleanGitRepoDir(t, reposDir, "valid-repo")
	if _, err := manualSvc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		Name: "ManualReject", RootPath: validRepo,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	}); err == nil {
		t.Fatal("expected manual-mode attach to fail")
	}

	// Seed a statically configured project in base catalog to verify static conflict protection.
	staticProj, _ := createBoundTestProject(t, f, "static-proj")
	cfgWithStatic := acp.CloneConfig(cat.cfg)
	cfgWithStatic.Projects = map[string]acp.Project{
		staticProj.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}

	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cfgWithStatic, nil, ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	// Prepare invalid filesystem / Git targets.
	symlinkRoot := filepath.Join(reposDir, "symlink-repo")
	if err := os.Symlink(validRepo, symlinkRoot); err != nil {
		t.Fatal(err)
	}
	nonGitDir := makePrivateDir(t, reposDir, "not-git")
	subDir := filepath.Join(validRepo, "nested")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	noCommitDir := makePrivateDir(t, reposDir, "no-commit")
	runGitInDir(t, noCommitDir, "init", "-q")
	protectedRepo := makePrivateDir(t, ownerDir, "inside-owner-dir")
	initFixtureGitRepo(t, protectedRepo)

	modeRevmux := domain.ReviewModeRevmux
	cases := []struct {
		name string
		req  app.AttachProjectRequest
	}{
		{
			name: "symlinked root rejected",
			req: app.AttachProjectRequest{
				Name: "Sym", RootPath: symlinkRoot,
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "non-git directory rejected",
			req: app.AttachProjectRequest{
				Name: "NonGit", RootPath: nonGitDir,
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "git subdirectory (not toplevel) rejected",
			req: app.AttachProjectRequest{
				Name: "SubDir", RootPath: subDir,
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "repo with no HEAD commit rejected",
			req: app.AttachProjectRequest{
				Name: "NoHead", RootPath: noCommitDir,
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "protected ownerDir overlap rejected",
			req: app.AttachProjectRequest{
				Name: "Protected", RootPath: protectedRepo,
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "expected HEAD mismatch rejected",
			req: app.AttachProjectRequest{
				Name: "BadHead", RootPath: validRepo, ExpectedHead: strings.Repeat("0", 40),
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "expected object format mismatch rejected",
			req: app.AttachProjectRequest{
				Name: "BadFmt", RootPath: validRepo, ExpectedObjectFormat: "sha256",
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "expected repo common dir mismatch rejected",
			req: app.AttachProjectRequest{
				Name: "BadCommon", RootPath: validRepo, ExpectedRepoCommonDir: filepath.Join(nonGitDir, ".git"),
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "missing profile rejected",
			req: app.AttachProjectRequest{
				Name: "MissingProf", RootPath: validRepo,
				Coordinator: app.AttachProfileSelection{Name: "nope"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "drifted expected profile version rejected",
			req: app.AttachProjectRequest{
				Name: "DriftedVer", RootPath: validRepo,
				Coordinator: app.AttachProfileSelection{Name: "coord", Version: strings.Repeat("f", 64)},
				Developer:   app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "revmux without review profile rejected",
			req: app.AttachProjectRequest{
				Name: "NoRevmux", RootPath: validRepo, ReviewMode: &modeRevmux,
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
		{
			name: "static project rebind conflict rejected",
			req: app.AttachProjectRequest{
				ProjectID:   staticProj.ID,
				Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
			},
		},
	}

	for _, tc := range cases {
		if _, err := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", tc.req); err == nil {
			t.Fatalf("case %q: expected attach to fail", tc.name)
		}
	}
	// Verify zero extra projects were leaked by failed validations.
	list, err := f.s.ListProjects(t.Context())
	if err != nil || len(list) != 1 || list[0].ID != staticProj.ID {
		t.Fatalf("failed validations leaked projects: %+v err=%v", list, err)
	}

	// SHA-256 repository attaches cleanly with matching expected_object_format and 64-hex HEAD.
	sha256Repo := filepath.Join(reposDir, "repo-sha256")
	sha256Head := initSHA256GitRepo(t, sha256Repo)
	sha256Repo, err = filepath.EvalSymlinks(sha256Repo)
	if err != nil {
		t.Fatal(err)
	}
	res256, err := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		Name:                 "SHA256 Repo",
		RootPath:             sha256Repo,
		ExpectedHead:         sha256Head,
		ExpectedObjectFormat: "sha256",
		Coordinator:          app.AttachProfileSelection{Name: "coord"},
		Developer:            app.AttachProfileSelection{Name: "dev"},
	})
	if err != nil || res256.Status != http.StatusCreated {
		t.Fatalf("expected sha256 repo attach to succeed, got status=%d err=%v", res256.Status, err)
	}
	var receipt256 domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(res256.Body, &receipt256); err != nil {
		t.Fatal(err)
	}
	if receipt256.Binding.ObjectFormat != "sha256" || receipt256.HeadRevision != sha256Head {
		t.Fatalf("unexpected sha256 receipt: %+v", receipt256)
	}
	assertSentinelUntouched(t, marker)
	_ = validSHA
}

func runParallelAttachBurst(t *testing.T, workers int, call func(idx int) (store.Result, error)) ([]store.Result, []error) {
	t.Helper()
	results := make([]store.Result, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = call(idx)
		}(i)
	}
	close(start)
	wg.Wait()
	return results, errs
}

func assertParallelAttachOutcomes(t *testing.T, svc *app.ProjectAttachmentService, repoSameKey, shaSameKey, repoDiffKey, shaDiffKey string) {
	t.Helper()
	const workers = 6
	sameKey := uuid.NewV4().String()
	results, errs := runParallelAttachBurst(t, workers, func(_ int) (store.Result, error) {
		return svc.Attach(t.Context(), sameKey, http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
			Name: "SameKey", RootPath: repoSameKey, ExpectedHead: shaSameKey,
			Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
		})
	})
	for i := range workers {
		if errs[i] != nil || results[i].Status != http.StatusCreated || string(results[i].Body) != string(results[0].Body) {
			t.Fatalf("parallel same-key[%d] failed/diverged: status=%d err=%v", i, results[i].Status, errs[i])
		}
	}

	diffResults, diffErrs := runParallelAttachBurst(t, workers, func(_ int) (store.Result, error) {
		return svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
			Name: "DiffKey", RootPath: repoDiffKey, ExpectedHead: shaDiffKey,
			Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
		})
	})
	wins, conflicts := 0, 0
	for i := range workers {
		if diffErrs[i] == nil && diffResults[i].Status == http.StatusCreated {
			wins++
			continue
		}
		var domErr *domain.Error
		if errors.As(diffErrs[i], &domErr) && domErr.Code == "conflict" {
			conflicts++
			continue
		}
		t.Fatalf("parallel diff-key[%d] unexpected outcome: status=%d err=%v", i, diffResults[i].Status, diffErrs[i])
	}
	if wins != 1 || conflicts != workers-1 {
		t.Fatalf("expected 1 win and %d conflicts, got wins=%d conflicts=%d", workers-1, wins, conflicts)
	}
}

func TestProjectAttachmentServiceParallelRetryAndRecoveryBetweenCommitAndActivation(t *testing.T) {
	f := setup(t)
	cat, marker := makeSentinelCatalog(t)
	paths := local.Paths{DataDir: f.s.DataDir(), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	reposDir := makePrivateDir(t, t.TempDir(), "race-repos")
	repoSameKey, shaSameKey := initCleanGitRepoDir(t, reposDir, "same-key")
	repoDiffKey, shaDiffKey := initCleanGitRepoDir(t, reposDir, "diff-key")
	repoCrash, shaCrash := initCleanGitRepoDir(t, reposDir, "crash-between")

	assertParallelAttachOutcomes(t, svc, repoSameKey, shaSameKey, repoDiffKey, shaDiffKey)

	injectedErr := errors.New("simulated crash between commit and refresh")
	app.SetAttachAfterCommitHookForTest(svc, func(context.Context) error { return injectedErr })
	crashKey := uuid.NewV4().String()
	crashReq := app.AttachProjectRequest{
		Name: "CrashRecover", RootPath: repoCrash, ExpectedHead: shaCrash,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	}
	if _, err := svc.Attach(t.Context(), crashKey, http.MethodPost, "/v1/projects/attach", crashReq); !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected post-commit error, got %v", err)
	}

	bindings, err := f.s.ListProjectACPBindings(t.Context())
	if err != nil || len(bindings) != 3 {
		t.Fatalf("expected 3 durable bindings in SQLite, got %d err=%v", len(bindings), err)
	}
	var crashProjectID string
	for _, b := range bindings {
		if b.CanonicalRoot == repoCrash {
			crashProjectID = b.ProjectID
		}
	}
	if crashProjectID == "" {
		t.Fatal("missing committed CrashRecover binding in SQLite")
	}
	if _, activeBefore := rt.Snapshot().Resolved.Config.Projects[crashProjectID]; activeBefore {
		t.Fatal("expected CrashRecover not yet active in pre-refresh snapshot")
	}

	restartedRT, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := restartedRT.Snapshot().Resolved.Config.Projects[crashProjectID]; !ok {
		t.Fatal("restarted ACPRuntime failed to activate committed binding")
	}

	app.SetAttachAfterCommitHookForTest(svc, nil)
	replayReceipt, _ := mustAttachProject(t, svc, crashKey, crashReq)
	if replayReceipt.Project.ID != crashProjectID {
		t.Fatalf("retry created duplicate project %s instead of replaying %s", replayReceipt.Project.ID, crashProjectID)
	}
	if _, activeAfter := rt.Snapshot().Resolved.Config.Projects[crashProjectID]; !activeAfter {
		t.Fatal("same-key retry did not activate live runtime via Refresh")
	}
	if finalBindings, err := f.s.ListProjectACPBindings(t.Context()); err != nil || len(finalBindings) != 3 {
		t.Fatalf("expected still exactly 3 bindings after recovery, got %d err=%v", len(finalBindings), err)
	}
	assertSentinelUntouched(t, marker)
}

func TestProjectAttachmentServiceVerifiesRoleAndResearchLaunchDependencies(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	f := setup(t)
	baseDir := makePrivateDir(t, t.TempDir(), "attach-launch-deps")
	marker := filepath.Join(baseDir, "sentinel.log")
	artelctlDir := makePrivateDir(t, baseDir, "custom-cli-dir")
	adapterDir := makePrivateDir(t, baseDir, "adapters")
	coordHome := makePrivateDir(t, baseDir, "coord-home")
	devHome := makePrivateDir(t, baseDir, "dev-home")
	resHome := makePrivateDir(t, baseDir, "res-home")
	badResHome := makePrivateDir(t, baseDir, "bad-res-home")

	writeSentinel := func(dir, name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		// #nosec G306 -- Test-owned executable fixture inside private temp dir.
		if err := os.WriteFile(p, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	artelctlBin := writeSentinel(artelctlDir, "artelctl", "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n")
	// Symlink a real non-shebang binary into dirname(artelctl) to verify RoleLaunchPATH uses snap.Resolved.Config.Artelctl.
	customInterp := filepath.Join(artelctlDir, "artel-custom-test-interp")
	if err := os.Symlink("/usr/bin/true", customInterp); err != nil {
		t.Fatal(err)
	}
	shebangAdapter := writeSentinel(adapterDir, "shebang-adapter", "#!/usr/bin/env artel-custom-test-interp\necho invoked >> '"+marker+"'\n")
	plainAdapter := writeSentinel(adapterDir, "plain-adapter", "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n")
	externalCodex := writeSentinel(adapterDir, "codex-cli", "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n")

	policyFile := filepath.Join(resHome, "policy.json")
	if err := local.WritePrivateFile(policyFile, []byte(`{"sandbox":"read-only"}`), false); err != nil {
		t.Fatal(err)
	}
	badPolicyFile := filepath.Join(badResHome, "policy.json")
	if err := local.WritePrivateFile(badPolicyFile, []byte(`{"sandbox":"read-only"}`), false); err != nil {
		t.Fatal(err)
	}

	reposDir := makePrivateDir(t, t.TempDir(), "dep-repos")
	repoOK, shaOK := initCleanGitRepoDir(t, reposDir, "repo-ok")
	repoBad, shaBad := initCleanGitRepoDir(t, reposDir, "repo-bad")
	inRepoCLI := writeSentinel(repoBad, "evil-cli", "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n")

	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 60,
		Profiles: map[string]acp.Profile{
			"coord-custom-path": {Command: []string{shebangAdapter}, Home: coordHome, Model: "gpt-5.4"},
			"dev-plain":         {Command: []string{plainAdapter}, Home: devHome, Model: "gemini-neon"},
			"dev-missing-codex": {Command: []string{"/usr/bin/env", "CODEX_PATH=" + filepath.Join(adapterDir, "missing-codex"), plainAdapter}, Home: devHome, Model: "gemini-neon"},
			"dev-repo-codex":    {Command: []string{"/usr/bin/env", "CODEX_PATH=" + inRepoCLI, plainAdapter}, Home: devHome, Model: "gemini-neon"},
			"dev-forbidden-env": {Command: []string{"/usr/bin/env", "HOME=" + devHome, plainAdapter}, Home: devHome, Model: "gemini-neon"},
			"coord-good-env":    {Command: []string{"/usr/bin/env", "CODEX_PATH=" + externalCodex, plainAdapter}, Home: coordHome, Model: "gpt-5.4"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"native-ok": {
				Mode:           acp.ResearchNative,
				TrustedAdapter: true,
				Profile:        &acp.Profile{Command: []string{"/usr/bin/env", "CODEX_PATH=" + externalCodex, plainAdapter}, Home: resHome, Model: "gpt-5.4"},
				SandboxOption:  &acp.Option{ID: "sandbox", Value: "read-only"},
				PolicyFile:     policyFile,
			},
			"native-repo-dep": {
				Mode:           acp.ResearchNative,
				TrustedAdapter: true,
				Profile:        &acp.Profile{Command: []string{"/usr/bin/env", "CODEX_PATH=" + inRepoCLI, plainAdapter}, Home: badResHome, Model: "gpt-5.4"},
				SandboxOption:  &acp.Option{ID: "sandbox", Value: "read-only"},
				PolicyFile:     badPolicyFile,
			},
			"landlock-only": {
				Mode: acp.ResearchLandlock,
			},
		},
	}

	paths := local.Paths{DataDir: f.s.DataDir(), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	// 1. Role profile using an interpreter from dirname(artelctl) passes runtime-backed Attach and Readiness.
	receiptOK, _ := mustAttachProject(t, svc, "", app.AttachProjectRequest{
		Name: "Custom Artelctl PATH OK", RootPath: repoOK, ExpectedHead: shaOK,
		Coordinator: app.AttachProfileSelection{Name: "coord-custom-path"},
		Developer:   app.AttachProfileSelection{Name: "dev-plain"},
		Research:    &app.AttachProfileSelection{Name: "native-ok"},
	})
	if rep, err := readiness.Check(t.Context(), receiptOK.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected runtime-backed readiness to resolve interpreter on dirname(artelctl), got %+v err=%v", rep, err)
	}

	// 2. Broken/unsafe role and research launch dependencies are rejected before any DB write.
	rejectCases := []struct {
		name string
		req  app.AttachProjectRequest
	}{
		{
			name: "missing CODEX_PATH dependency",
			req: app.AttachProjectRequest{
				Name: "Bad1", RootPath: repoBad, ExpectedHead: shaBad,
				Coordinator: app.AttachProfileSelection{Name: "coord-good-env"},
				Developer:   app.AttachProfileSelection{Name: "dev-missing-codex"},
			},
		},
		{
			name: "role dependency inside attached repo",
			req: app.AttachProjectRequest{
				Name: "Bad2", RootPath: repoBad, ExpectedHead: shaBad,
				Coordinator: app.AttachProfileSelection{Name: "coord-good-env"},
				Developer:   app.AttachProfileSelection{Name: "dev-repo-codex"},
			},
		},
		{
			name: "forbidden env wrapper HOME override",
			req: app.AttachProjectRequest{
				Name: "Bad3", RootPath: repoBad, ExpectedHead: shaBad,
				Coordinator: app.AttachProfileSelection{Name: "coord-good-env"},
				Developer:   app.AttachProfileSelection{Name: "dev-forbidden-env"},
			},
		},
		{
			name: "native research dependency inside attached repo",
			req: app.AttachProjectRequest{
				Name: "Bad4", RootPath: repoBad, ExpectedHead: shaBad,
				Coordinator: app.AttachProfileSelection{Name: "coord-good-env"},
				Developer:   app.AttachProfileSelection{Name: "dev-plain"},
				Research:    &app.AttachProfileSelection{Name: "native-repo-dep"},
			},
		},
		{
			name: "landlock research coordinator outside allowed Landlock paths",
			req: app.AttachProjectRequest{
				Name: "Bad5", RootPath: repoBad, ExpectedHead: shaBad,
				Coordinator: app.AttachProfileSelection{Name: "coord-good-env"},
				Developer:   app.AttachProfileSelection{Name: "dev-plain"},
				Research:    &app.AttachProfileSelection{Name: "landlock-only"},
			},
		},
	}
	for _, tc := range rejectCases {
		if _, err := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", tc.req); err == nil {
			t.Fatalf("case %q: expected attach to fail before write", tc.name)
		}
	}
	if list, err := f.s.ListProjects(t.Context()); err != nil || len(list) != 1 || list[0].ID != receiptOK.Project.ID {
		t.Fatalf("rejected dependency checks leaked projects: %+v err=%v", list, err)
	}
	assertSentinelUntouched(t, marker)
}

func seedDoneHistoricalRequest(t *testing.T, s *store.Store, proj domain.Project) {
	t.Helper()
	reqID := decode[domain.Request](t, mustMutateReq(t, s, proj.ID, "Old completed request")).ID
	claimed, err := s.ClaimACP(t.Context(), proj.ID)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimACP: claimed=%+v err=%v", claimed, err)
	}
	if err := s.StartACPPrompt(t.Context(), claimed, "old-sess", "coord"); err != nil {
		t.Fatal(err)
	}
	if err := closeRequestWithSingleCard(t.Context(), t, s, reqID, proj.RootPath, "historically done"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), claimed, ""); err != nil {
		t.Fatal(err)
	}
}

func assertNoHistoricalWakeAndSingleBinding(t *testing.T, s *store.Store, projectID string) {
	t.Helper()
	if bindings, err := s.ListProjectACPBindings(t.Context()); err != nil || len(bindings) != 1 {
		t.Fatalf("expected exactly 1 binding, got %d err=%v", len(bindings), err)
	}
	if wakeClaim, err := s.ClaimACP(t.Context(), projectID); err != nil || wakeClaim != nil {
		t.Fatalf("unexpectedly woke historical finished request: claim=%+v err=%v", wakeClaim, err)
	}
}

func TestProjectAttachmentServiceLostResponseAfterCommitNoWakeOldWork(t *testing.T) {
	f := setup(t)
	cat, marker := makeSentinelCatalog(t)
	paths := local.Paths{DataDir: f.s.DataDir(), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	proj, sha := createBoundTestProject(t, f, "historical-finished")
	seedDoneHistoricalRequest(t, f.s, proj)

	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	injected := errors.New("connection lost after SQLite commit")
	app.SetAttachAfterCommitHookForTest(svc, func(context.Context) error { return injected })
	key := uuid.NewV4().String()
	attachReq := app.AttachProjectRequest{
		ProjectID: proj.ID, RootPath: proj.RootPath, ExpectedHead: sha,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	}
	if _, err := svc.Attach(t.Context(), key, http.MethodPost, "/v1/projects/attach", attachReq); !errors.Is(err, injected) {
		t.Fatalf("expected injected post-commit error, got %v", err)
	}

	// Simulated daemon restart recovers the committed binding without waking old finished work.
	restartedRT, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := restartedRT.Snapshot().Resolved.Config.Projects[proj.ID]; !ok {
		t.Fatal("restarted runtime did not recover committed binding")
	}
	assertNoHistoricalWakeAndSingleBinding(t, f.s, proj.ID)

	// Same-key retry on the original live service recovers the original receipt and activates runtime with 1 binding.
	app.SetAttachAfterCommitHookForTest(svc, nil)
	receipt, raw1 := mustAttachProject(t, svc, key, attachReq)
	_, raw2 := mustAttachProject(t, svc, key, attachReq)
	if receipt.CreatedProject || receipt.Project.ID != proj.ID || string(raw1) != string(raw2) {
		t.Fatalf("unexpected lost-response retry receipt: %+v", receipt)
	}
	if rep, err := readiness.Check(t.Context(), proj.ID); err != nil || !rep.Ready {
		t.Fatalf("expected attached historical project ready after retry, got %+v err=%v", rep, err)
	}
	assertNoHistoricalWakeAndSingleBinding(t, f.s, proj.ID)
	assertSentinelUntouched(t, marker)
}

type attachResearchProbeFixture struct {
	f                            *fixture
	paths                        local.Paths
	rt                           *app.ACPRuntime
	workspaces                   *app.RequestWorkspaces
	readiness                    *app.ProjectReadiness
	svc                          *app.ProjectAttachmentService
	marker                       string
	supervisionErr, isolationErr atomic.Pointer[error]
}

func setupAttachResearchProbeFixture(t *testing.T) *attachResearchProbeFixture {
	t.Helper()
	f := setup(t)
	baseDir := makePrivateDir(t, t.TempDir(), "attach-res-probes")
	marker := filepath.Join(baseDir, "sentinel.log")
	writeSentinel := func(name string) string {
		t.Helper()
		p := filepath.Join(baseDir, name)
		// #nosec G306 -- Test-owned executable sentinel fixture.
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	artelctlBin := writeSentinel("artelctl")
	devBin := writeSentinel("dev-adapter")
	nativeResBin := writeSentinel("native-res-adapter")
	coordHome := makePrivateDir(t, baseDir, "coord-home")
	devHome := makePrivateDir(t, baseDir, "dev-home")
	nativeResHome := makePrivateDir(t, baseDir, "native-res-home")
	policyFile := filepath.Join(nativeResHome, "policy.json")
	if err := local.WritePrivateFile(policyFile, []byte(`{"sandbox":"read-only"}`), false); err != nil {
		t.Fatal(err)
	}

	// Coordinator uses /usr/bin/true so it satisfies both ordinary role checks and Landlock allowed system paths.
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 60,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{"/usr/bin/true"}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{devBin}, Home: devHome, Model: "gemini-neon"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"res-native": {
				Mode:           acp.ResearchNative,
				TrustedAdapter: true,
				Profile:        &acp.Profile{Command: []string{nativeResBin}, Home: nativeResHome, Model: "gpt-5.4"},
				SandboxOption:  &acp.Option{ID: "sandbox", Value: "read-only"},
				PolicyFile:     policyFile,
			},
			"res-landlock": {
				Mode: acp.ResearchLandlock,
			},
		},
	}
	paths := local.Paths{DataDir: f.s.DataDir(), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	fx := &attachResearchProbeFixture{
		f: f, paths: paths, rt: rt, workspaces: workspaces, readiness: readiness, svc: svc, marker: marker,
	}
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error {
		if p := fx.supervisionErr.Load(); p != nil {
			return *p
		}
		return nil
	}))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error {
		if p := fx.isolationErr.Load(); p != nil {
			return *p
		}
		return nil
	}))
	return fx
}

func (fx *attachResearchProbeFixture) setProbes(sup, iso error) {
	if sup != nil {
		fx.supervisionErr.Store(&sup)
	} else {
		fx.supervisionErr.Store(nil)
	}
	if iso != nil {
		fx.isolationErr.Store(&iso)
	} else {
		fx.isolationErr.Store(nil)
	}
}

func assertAttachRejectedNoSideEffects(t *testing.T, fx *attachResearchProbeFixture, wantProjects, wantBindings int, req app.AttachProjectRequest) {
	t.Helper()
	key := uuid.NewV4().String()
	_, err := fx.svc.Attach(t.Context(), key, http.MethodPost, "/v1/projects/attach", req)
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" {
		t.Fatalf("Attach(%s): expected conflict error, got %v", req.Name, err)
	}
	if projects, err := fx.f.s.ListProjects(t.Context()); err != nil || len(projects) != wantProjects {
		t.Fatalf("Attach(%s) leaked project rows: got %d want %d err=%v", req.Name, len(projects), wantProjects, err)
	}
	if bindings, err := fx.f.s.ListProjectACPBindings(t.Context()); err != nil || len(bindings) != wantBindings {
		t.Fatalf("Attach(%s) leaked bindings: got %d want %d err=%v", req.Name, len(bindings), wantBindings, err)
	}
	if _, found, err := fx.f.s.LookupMutationReceipt(t.Context(), store.Mutation{
		Key: key, Method: http.MethodPost, Path: "/v1/projects/attach", Hash: "unused",
	}); err != nil || found {
		t.Fatalf("Attach(%s) persisted mutation receipt on rejection: found=%v err=%v", req.Name, found, err)
	}
}

func TestProjectAttachmentServiceResearchProbesGateRegistration(t *testing.T) {
	fx := setupAttachResearchProbeFixture(t)
	reposDir := makePrivateDir(t, t.TempDir(), "probe-repos")
	repoReject, shaReject := initCleanGitRepoDir(t, reposDir, "repo-reject")
	repoNative, shaNative := initCleanGitRepoDir(t, reposDir, "repo-native")
	repoNoRes, shaNoRes := initCleanGitRepoDir(t, reposDir, "repo-no-research")
	repoNeighbor, shaNeighbor := initCleanGitRepoDir(t, reposDir, "repo-neighbor")
	repoLandlock, shaLandlock := initCleanGitRepoDir(t, reposDir, "repo-landlock")

	// 1. Supervision unavailable -> BOTH Native and Landlock attach fail closed with 0 projects, 0 bindings, 0 receipts.
	fx.setProbes(acp.ErrResearchSupervisionUnavailable, nil)
	assertAttachRejectedNoSideEffects(t, fx, 0, 0, app.AttachProjectRequest{
		Name: "NativeNoSup", RootPath: repoReject, ExpectedHead: shaReject,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
		Research: &app.AttachProfileSelection{Name: "res-native"},
	})
	assertAttachRejectedNoSideEffects(t, fx, 0, 0, app.AttachProjectRequest{
		Name: "LandlockNoSup", RootPath: repoReject, ExpectedHead: shaReject,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
		Research: &app.AttachProfileSelection{Name: "res-landlock"},
	})

	// 2. Supervision OK, Landlock unavailable -> Landlock attach fails closed, Native attach succeeds.
	fx.setProbes(nil, acp.ErrIsolationUnavailable)
	assertAttachRejectedNoSideEffects(t, fx, 0, 0, app.AttachProjectRequest{
		Name: "LandlockNoIso", RootPath: repoReject, ExpectedHead: shaReject,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
		Research: &app.AttachProfileSelection{Name: "res-landlock"},
	})
	recNative, _ := mustAttachProject(t, fx.svc, "", app.AttachProjectRequest{
		Name: "NativeWithoutLandlock", RootPath: repoNative, ExpectedHead: shaNative,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
		Research: &app.AttachProfileSelection{Name: "res-native"},
	})
	if rep, err := fx.readiness.Check(t.Context(), recNative.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected Native project ready without Landlock, got %+v err=%v", rep, err)
	}

	// 3. Both probes failing -> attach WITHOUT research succeeds and ordinary ACP work + neighbors keep running.
	fx.setProbes(acp.ErrResearchSupervisionUnavailable, acp.ErrIsolationUnavailable)
	recNoRes, _ := mustAttachProject(t, fx.svc, "", app.AttachProjectRequest{
		Name: "OrdinaryNoResearch", RootPath: repoNoRes, ExpectedHead: shaNoRes,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	})
	recNeighbor, _ := mustAttachProject(t, fx.svc, "", app.AttachProjectRequest{
		Name: "OrdinaryNeighbor", RootPath: repoNeighbor, ExpectedHead: shaNeighbor,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	})
	for _, id := range []string{recNoRes.Project.ID, recNeighbor.Project.ID} {
		if rep, err := fx.readiness.Check(t.Context(), id); err != nil || !rep.Ready {
			t.Fatalf("expected non-research project %s ready when research probes fail, got %+v err=%v", id, rep, err)
		}
	}

	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, fx.f.s, turn.RequestID, "ok")
	}))
	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: fx.rt, Database: fx.f.s, Paths: fx.paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: fx.workspaces,
	})
	reqNoRes := decode[domain.Request](t, mustMutateReq(t, fx.f.s, recNoRes.Project.ID, "Ordinary work without research")).ID
	reqNeighbor := decode[domain.Request](t, mustMutateReq(t, fx.f.s, recNeighbor.Project.ID, "Neighbor ordinary work")).ID
	waitRequestTurnClosedUnblocked(t, fx.f.s, reqNoRes)
	waitRequestTurnClosedUnblocked(t, fx.f.s, reqNeighbor)
	stop()

	// 4. Both probes OK -> Landlock attach succeeds cleanly.
	fx.setProbes(nil, nil)
	recLandlock, _ := mustAttachProject(t, fx.svc, "", app.AttachProjectRequest{
		Name: "LandlockOK", RootPath: repoLandlock, ExpectedHead: shaLandlock,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
		Research: &app.AttachProfileSelection{Name: "res-landlock"},
	})
	if rep, err := fx.readiness.Check(t.Context(), recLandlock.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected Landlock project ready when both probes succeed, got %+v err=%v", rep, err)
	}
	assertSentinelUntouched(t, fx.marker)
}

func assertAttachBlockedNoLeak(t *testing.T, s *store.Store, svc *app.ProjectAttachmentService, req app.AttachProjectRequest, wantProjects int, forbidden ...string) {
	t.Helper()
	key := uuid.NewV4().String()
	_, err := svc.Attach(t.Context(), key, http.MethodPost, "/v1/projects/attach", req)
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" {
		t.Fatalf("Attach(%s): expected conflict error, got %v", req.Name, err)
	}
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(domErr.Message, secret) {
			t.Fatalf("Attach(%s) error leaked path %q: %q", req.Name, secret, domErr.Message)
		}
	}
	if list, err := s.ListProjects(t.Context()); err != nil || len(list) != wantProjects {
		t.Fatalf("Attach(%s) leaked projects: got %d want %d err=%v", req.Name, len(list), wantProjects, err)
	}
	if bindings, err := s.ListProjectACPBindings(t.Context()); err != nil || len(bindings) != wantProjects {
		t.Fatalf("Attach(%s) leaked bindings: got %d want %d err=%v", req.Name, len(bindings), wantProjects, err)
	}
	if _, found, err := s.LookupMutationReceipt(t.Context(), store.Mutation{
		Key: key, Method: http.MethodPost, Path: "/v1/projects/attach", Hash: "unused",
	}); err != nil || found {
		t.Fatalf("Attach(%s) wrote receipt on rejection: found=%v err=%v", req.Name, found, err)
	}
}

func TestProjectAttachmentServiceRejectsInRepoSymlinksToExternalDependencies(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	f := setup(t)

	extDir := makePrivateDir(t, t.TempDir(), "ext-deps")
	marker := filepath.Join(extDir, "sentinel.log")
	writeFile := func(path, content string, perm os.FileMode) string {
		t.Helper()
		// #nosec G306 -- Synthetic test-owned fixture inside private temp dir.
		if err := os.WriteFile(path, []byte(content), perm); err != nil {
			t.Fatal(err)
		}
		return path
	}
	extArtelctl := writeFile(filepath.Join(extDir, "artelctl"), "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n", 0o700)
	fakeNode := writeFile(filepath.Join(extDir, "node"), "synthetic-node-binary", 0o700)
	extScript := writeFile(filepath.Join(extDir, "adapter.mjs"), "console.log('ok')\n", 0o600)
	extCodex := writeFile(filepath.Join(extDir, "codex"), "synthetic-codex-binary", 0o700)
	extAdapter := writeFile(filepath.Join(extDir, "codex-acp"), "synthetic-adapter-binary", 0o700)
	coordHome := makePrivateDir(t, extDir, "coord-home")
	devHome := makePrivateDir(t, extDir, "dev-home")

	reposDir := makePrivateDir(t, t.TempDir(), "symlink-attach-repos")
	repoMain, shaMain := initCleanGitRepoDir(t, reposDir, "repo-main")
	linkedWT := filepath.Join(reposDir, "repo-linked")
	runGitInDir(t, repoMain, "worktree", "add", "-b", "linked-wt", linkedWT)
	linkedWT, err := filepath.EvalSymlinks(linkedWT)
	if err != nil {
		t.Fatal(err)
	}
	repoClean, shaClean := initCleanGitRepoDir(t, reposDir, "repo-clean")

	makeLink := func(link, target string) string {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return link
	}
	repoScriptLink := makeLink(filepath.Join(repoMain, "script-link.mjs"), extScript)
	commonScriptLink := makeLink(filepath.Join(repoMain, ".git", "common-script-link.mjs"), extScript)
	repoCodexLink := makeLink(filepath.Join(repoMain, "codex-link"), extCodex)
	repoAdapterLink := makeLink(filepath.Join(repoMain, "adapter-link"), extAdapter)
	repoArtelctlLink := makeLink(filepath.Join(repoMain, "artelctl-link"), extArtelctl)
	repoHop := makeLink(filepath.Join(repoMain, "hop.mjs"), extScript)
	extTwoHopLink := makeLink(filepath.Join(extDir, "two-hop.mjs"), repoHop)
	if err := os.MkdirAll(filepath.Join(repoMain, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := acp.Config{
		Artelctl:           extArtelctl,
		TurnTimeoutSeconds: 60,
		Profiles: map[string]acp.Profile{
			"coord-ext-env":   {Command: []string{"/usr/bin/env", "CODEX_PATH=" + extCodex, extAdapter}, Home: coordHome, Model: "gpt-5.4"},
			"dev-ext-node":    {Command: []string{fakeNode, extScript}, Home: devHome, Model: "gemini-neon"},
			"dev-repo-node":   {Command: []string{fakeNode, repoScriptLink}, Home: devHome, Model: "gemini-neon"},
			"dev-common-node": {Command: []string{fakeNode, commonScriptLink}, Home: devHome, Model: "gemini-neon"},
			"coord-repo-cdx":  {Command: []string{"/usr/bin/env", "CODEX_PATH=" + repoCodexLink, extAdapter}, Home: coordHome, Model: "gpt-5.4"},
			"dev-repo-exec":   {Command: []string{repoAdapterLink}, Home: devHome, Model: "gemini-neon"},
			"dev-repo-path":   {Command: []string{"/usr/bin/env", "PATH=" + filepath.Join(repoMain, "bin") + ":/usr/bin:/bin", extAdapter}, Home: devHome, Model: "gemini-neon"},
			"dev-two-hop":     {Command: []string{fakeNode, extTwoHopLink}, Home: devHome, Model: "gemini-neon"},
		},
	}

	paths := local.Paths{DataDir: f.s.DataDir(), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	for _, req := range []app.AttachProjectRequest{
		{Name: "InRepoNodeLink", RootPath: repoMain, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ext-env"}, Developer: app.AttachProfileSelection{Name: "dev-repo-node"}},
		{Name: "InCommonDirNodeLink", RootPath: linkedWT, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ext-env"}, Developer: app.AttachProfileSelection{Name: "dev-common-node"}},
		{Name: "InRepoCodexLink", RootPath: repoMain, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-repo-cdx"}, Developer: app.AttachProfileSelection{Name: "dev-ext-node"}},
		{Name: "InRepoExecLink", RootPath: repoMain, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ext-env"}, Developer: app.AttachProfileSelection{Name: "dev-repo-exec"}},
		{Name: "InRepoEnvPath", RootPath: repoMain, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ext-env"}, Developer: app.AttachProfileSelection{Name: "dev-repo-path"}},
		{Name: "TwoHopViaRepo", RootPath: repoMain, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ext-env"}, Developer: app.AttachProfileSelection{Name: "dev-two-hop"}},
	} {
		assertAttachBlockedNoLeak(t, f.s, svc, req, 0, extDir, repoMain, linkedWT)
	}

	// Symlinked artelctl inside repoMain pointing to external artelctl is also rejected before write.
	badArtelctlCfg := acp.CloneConfig(cfg)
	badArtelctlCfg.Artelctl = repoArtelctlLink
	rtBadCLI, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, badArtelctlCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	svcBadCLI := app.NewProjectAttachmentService(f.s, rtBadCLI, app.NewProjectReadinessWithRuntime(f.s, paths, instance, rtBadCLI), paths, instance, nil)
	assertAttachBlockedNoLeak(t, f.s, svcBadCLI, app.AttachProjectRequest{
		Name: "InRepoArtelctlLink", RootPath: repoMain, ExpectedHead: shaMain,
		Coordinator: app.AttachProfileSelection{Name: "coord-ext-env"}, Developer: app.AttachProfileSelection{Name: "dev-ext-node"},
	}, 0, extDir, repoMain)

	// Normal external env/CODEX_PATH and Node/script commands attach cleanly and pass readiness.
	receipt, _ := mustAttachProject(t, svc, "", app.AttachProjectRequest{
		Name: "ExternalCommandsOK", RootPath: repoClean, ExpectedHead: shaClean,
		Coordinator: app.AttachProfileSelection{Name: "coord-ext-env"}, Developer: app.AttachProfileSelection{Name: "dev-ext-node"},
	})
	if rep, err := readiness.Check(t.Context(), receipt.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected clean external commands attach ready, got %+v err=%v", rep, err)
	}
	assertSentinelUntouched(t, marker)
}
