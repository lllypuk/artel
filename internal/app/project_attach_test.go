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
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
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

func mustCreateAttachRequestWithReplay(t *testing.T, s *store.Store, projectID, goal string) {
	t.Helper()
	key := uuid.NewV4().String()
	in := store.RequestInput{ProjectID: projectID, Goal: goal}
	target := store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}
	res1, err := s.MutateRequest(t.Context(), target, key, in)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := s.MutateRequest(t.Context(), target, key, in)
	if err != nil || string(res2.Body) != string(res1.Body) {
		t.Fatalf("idempotent request replay diverged: err=%v", err)
	}
}

func assertAttachRejectedAndReplayMatches(t *testing.T, attachSvc *app.ProjectAttachmentService, reposDir string) domain.ProjectAttachmentReceipt {
	t.Helper()
	repoBad, _ := initCleanGitRepoDir(t, reposDir, "repo-bad")
	if _, badErr := attachSvc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", app.AttachProjectRequest{
		Name: "Project Bad", RootPath: repoBad, ExpectedHead: strings.Repeat("0", 40),
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	}); badErr == nil {
		t.Fatal("expected mismatched expected_head attachment to fail while A is active")
	}
	repoB, shaB := initCleanGitRepoDir(t, reposDir, "repo-b")
	reqB := app.AttachProjectRequest{
		Name: "Project B", RootPath: repoB, ExpectedHead: shaB,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	}
	keyB := uuid.NewV4().String()
	receiptB, bodyB := mustAttachProject(t, attachSvc, keyB, reqB)
	replayB, replayErr := attachSvc.Attach(t.Context(), keyB, http.MethodPost, "/v1/projects/attach", reqB)
	if replayErr != nil || replayB.Status != http.StatusCreated || string(replayB.Body) != string(bodyB) {
		t.Fatalf("idempotent attach replay while A active diverged: status=%d err=%v", replayB.Status, replayErr)
	}
	return receiptB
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

	receiptB := assertAttachRejectedAndReplayMatches(t, attachSvc, reposDir)
	linkedC := filepath.Join(reposDir, "repo-a-linked")
	runGitInDir(t, repoA, "worktree", "add", "-b", "linked-c", linkedC, shaA)
	receiptC, _ := mustAttachProject(t, attachSvc, "", app.AttachProjectRequest{
		Name: "Project C Linked", RootPath: linkedC, ExpectedHead: shaA,
		ExpectedRepoCommonDir: filepath.Join(repoA, ".git"),
		Coordinator:           app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	})

	mustCreateAttachRequestWithReplay(t, f.s, receiptB.Project.ID, "Parallel Turn B")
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
	// A checkout slow enough to need the recovery budget must also
	// be able to retrieve its original committed receipt on retry.
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == repoCrash {
			deadline, ok := ctx.Deadline()
			if ok && time.Until(deadline) < 300*time.Millisecond {
				return worktree.RepoIdentity{}, context.DeadlineExceeded
			}
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 200*time.Millisecond))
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
	assertAttachBlockedNoLeakCounts(t, s, svc, req, wantProjects, wantProjects, forbidden...)
}

func assertAttachBlockedNoLeakCounts(t *testing.T, s *store.Store, svc *app.ProjectAttachmentService, req app.AttachProjectRequest, wantProjects, wantBindings int, forbidden ...string) {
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
	if bindings, err := s.ListProjectACPBindings(t.Context()); err != nil || len(bindings) != wantBindings {
		t.Fatalf("Attach(%s) leaked bindings: got %d want %d err=%v", req.Name, len(bindings), wantBindings, err)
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

func makeLinkedWorktreeRepo(t *testing.T, mainRepo, parentDir, name, branch string) string {
	t.Helper()
	wt := filepath.Join(parentDir, name)
	runGitInDir(t, mainRepo, "worktree", "add", "-b", branch, wt)
	resolved, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func writeTestFixtureFile(t *testing.T, path, content string, perm os.FileMode) string {
	t.Helper()
	// #nosec G306 -- Synthetic test-owned fixture inside private temp dir.
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func replaceSymlinkTarget(t *testing.T, linkPath, newTarget string) {
	t.Helper()
	if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(newTarget, linkPath); err != nil {
		t.Fatal(err)
	}
}

func assertNoGrantFileInDirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".grant") {
				t.Errorf("unexpected grant file found inside %s: %s", dir, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func assertReadinessBlockedNoLeak(t *testing.T, readiness *app.ProjectReadiness, projectID string, forbidden ...string) {
	t.Helper()
	rep, err := readiness.Check(t.Context(), projectID)
	if err != nil || rep.Ready {
		t.Fatalf("expected readiness failure for %s, got ready=%v err=%v", projectID, rep.Ready, err)
	}
	rawChecks, _ := json.Marshal(rep.Checks)
	if !strings.Contains(string(rawChecks), "launch_path_blocked") {
		t.Fatalf("expected launch_path_blocked in readiness checks, got %s", rawChecks)
	}
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(string(rawChecks), secret) {
			t.Fatalf("readiness checks leaked path %q: %s", secret, rawChecks)
		}
	}
}

func TestBoundProjectPostAttachSymlinkRedirectAndLinkedWorktreeBoundaries(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	f := setup(t)

	extDir := makePrivateDir(t, t.TempDir(), "post-attach-ext")
	extArtelctl := writeTestFixtureFile(t, filepath.Join(extDir, "artelctl"), "#!/bin/sh\nexit 0\n", 0o700)
	fakeNode := writeTestFixtureFile(t, filepath.Join(extDir, "node"), "synthetic-node", 0o700)
	extAdapter := writeTestFixtureFile(t, filepath.Join(extDir, "adapter-bin"), "synthetic-adapter", 0o700)
	extCodex := writeTestFixtureFile(t, filepath.Join(extDir, "codex-bin"), "synthetic-codex", 0o700)
	extScript := writeTestFixtureFile(t, filepath.Join(extDir, "dev-script.mjs"), "console.log('ok')\n", 0o600)

	// Mutable external symlinks referenced by the trusted catalog profiles.
	coordAdapterLink := filepath.Join(extDir, "coord-adapter-link")
	coordCodexLink := filepath.Join(extDir, "coord-codex-link")
	devScriptLink := filepath.Join(extDir, "dev-script-link.mjs")
	replaceSymlinkTarget(t, coordAdapterLink, extAdapter)
	replaceSymlinkTarget(t, coordCodexLink, extCodex)
	replaceSymlinkTarget(t, devScriptLink, extScript)

	coordHome := makePrivateDir(t, extDir, "coord-home")
	devHome := makePrivateDir(t, extDir, "dev-home")
	staticHomeC := makePrivateDir(t, extDir, "static-coord-home")
	staticHomeD := makePrivateDir(t, extDir, "static-dev-home")

	reposDir := makePrivateDir(t, t.TempDir(), "post-attach-repos")
	repoMain, shaMain := initCleanGitRepoDir(t, reposDir, "repo-main")
	linkedWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "repo-linked", "wt-linked")
	siblingWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "repo-sibling", "wt-sibling")
	staticRepo, _ := initCleanGitRepoDir(t, reposDir, "repo-static-legacy")

	// Files placed inside main checkout, sibling worktree, and static legacy repo.
	inMainExec := writeTestFixtureFile(t, filepath.Join(repoMain, "in-main-adapter"), "main-bin", 0o700)
	inSiblingExec := writeTestFixtureFile(t, filepath.Join(siblingWT, "in-sibling-adapter"), "sibling-bin", 0o700)
	inLinkedScript := writeTestFixtureFile(t, filepath.Join(linkedWT, "in-linked-script.mjs"), "console.log('bad')\n", 0o600)
	inStaticExec := writeTestFixtureFile(t, filepath.Join(staticRepo, "legacy-adapter"), "legacy-bin", 0o700)
	staticProj := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("LegacyStatic"), RootPath: ptr(staticRepo)}))

	cfg := acp.Config{
		Artelctl:           extArtelctl,
		TurnTimeoutSeconds: 30,
		Profiles: map[string]acp.Profile{
			"coord-links": {Command: []string{"/usr/bin/env", "CODEX_PATH=" + coordCodexLink, coordAdapterLink}, Home: coordHome, Model: "gpt-5.4"},
			"dev-links":   {Command: []string{fakeNode, devScriptLink}, Home: devHome, Model: "gemini-neon"},
			"coord-main":  {Command: []string{inMainExec}, Home: coordHome, Model: "gpt-5.4"},
			"dev-sibling": {Command: []string{inSiblingExec}, Home: devHome, Model: "gemini-neon"},
		},
		Projects: map[string]acp.Project{
			staticProj.ID: {
				Coordinator: acp.Profile{Command: []string{inStaticExec}, Home: staticHomeC, Model: "gpt-5.4"},
				Developer:   acp.Profile{Command: []string{inStaticExec}, Home: staticHomeD, Model: "gemini-neon"},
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
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	// 1. Legacy/static project keeps its trusted profile working in readiness and dispatch.
	if repStatic, err := readiness.Check(t.Context(), staticProj.ID); err != nil || !repStatic.Ready {
		t.Fatalf("expected legacy static project ready, got %+v err=%v", repStatic, err)
	}

	// 2. Attaching linkedWT rejects executables residing in main checkout OR sibling worktree before write.
	assertAttachBlockedNoLeakCounts(t, f.s, svc, app.AttachProjectRequest{
		Name: "LinkedWithMainExec", RootPath: linkedWT, ExpectedHead: shaMain,
		Coordinator: app.AttachProfileSelection{Name: "coord-main"}, Developer: app.AttachProfileSelection{Name: "dev-links"},
	}, 1, 0, repoMain, linkedWT, siblingWT)
	assertAttachBlockedNoLeakCounts(t, f.s, svc, app.AttachProjectRequest{
		Name: "LinkedWithSiblingExec", RootPath: linkedWT, ExpectedHead: shaMain,
		Coordinator: app.AttachProfileSelection{Name: "coord-links"}, Developer: app.AttachProfileSelection{Name: "dev-sibling"},
	}, 1, 0, repoMain, linkedWT, siblingWT)

	// 3. Attach linkedWT cleanly with external symlinked dependencies.
	rec, _ := mustAttachProject(t, svc, "", app.AttachProjectRequest{
		Name: "LinkedBound", RootPath: linkedWT, ExpectedHead: shaMain,
		Coordinator: app.AttachProfileSelection{Name: "coord-links"}, Developer: app.AttachProfileSelection{Name: "dev-links"},
	})
	if rep, err := readiness.Check(t.Context(), rec.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected attached linkedWT ready, got %+v err=%v", rep, err)
	}

	// 4. Redirect coordinator CODEX_PATH symlink into main checkout WITHOUT changing profile ->
	// readiness fails and real dispatch blocks with 0 launches and 0 grant files in repo/grantDir.
	var launchedBad atomic.Int32
	var staticRuns atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		val, err := f.s.ReadRequest(ctx, store.RequestTarget{Actor: domain.RequestOwner, Action: "show", RequestID: turn.RequestID}, store.RequestQuery{})
		if err != nil {
			return acp.TurnObservation{}, err
		}
		if val.(domain.Request).ProjectID == staticProj.ID {
			staticRuns.Add(1)
			if err := turn.BeforePrompt("s-static", acp.SessionInfo{}); err != nil {
				return acp.TurnObservation{}, err
			}
			return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "static ok")
		}
		if turn.Participant == domain.Coordinator {
			if err := turn.BeforePrompt("s-coord", acp.SessionInfo{}); err != nil {
				return acp.TurnObservation{}, err
			}
			// Coordinator starts request and creates a ready card so developer is dispatched next.
			_, _ = f.s.MutateRequest(ctx, store.RequestTarget{RequestID: turn.RequestID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), store.RequestInput{})
			_, err := f.s.MutateRequest(ctx, store.RequestTarget{RequestID: turn.RequestID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), store.RequestInput{Title: "Dev card"})
			return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, err
		}
		launchedBad.Add(1)
		return acp.TurnObservation{}, nil
	}))

	replaceSymlinkTarget(t, coordCodexLink, inMainExec)
	assertReadinessBlockedNoLeak(t, readiness, rec.Project.ID, repoMain, linkedWT, siblingWT, extDir)
	replaceSymlinkTarget(t, coordCodexLink, extCodex)
	replaceSymlinkTarget(t, coordAdapterLink, inSiblingExec)
	assertReadinessBlockedNoLeak(t, readiness, rec.Project.ID, repoMain, linkedWT, siblingWT, extDir)
	replaceSymlinkTarget(t, coordAdapterLink, extAdapter)
	replaceSymlinkTarget(t, coordCodexLink, inMainExec)

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	// Legacy static project still dispatches cleanly alongside bound checks.
	reqStatic := decode[domain.Request](t, mustMutateReq(t, f.s, staticProj.ID, "Legacy static run")).ID
	waitRequestTurnClosedUnblocked(t, f.s, reqStatic)
	if staticRuns.Load() != 1 {
		t.Fatalf("expected legacy static project to run once, got %d", staticRuns.Load())
	}

	// Bound coordinator turn fails closed pre-grant with FailureConfig and 0 launches.
	reqCoordBad := decode[domain.Request](t, mustMutateReq(t, f.s, rec.Project.ID, "Redirected codex symlink")).ID
	acpEventually(t, func() bool {
		return turnClosedWithFailureKind(f.s, t.Context(), reqCoordBad, acp.FailureConfig)
	})
	assertNoGrantFileInDirs(t, repoMain, linkedWT, siblingWT, app.GrantDirectory(paths.DataDir, instance))

	// 5. Restore coordinator symlink, redirect developer Node script symlink into linkedWT ->
	// readiness fails, coordinator creates a card, and developer turn blocks pre-grant with 0 launches.
	replaceSymlinkTarget(t, coordCodexLink, extCodex)
	replaceSymlinkTarget(t, devScriptLink, inLinkedScript)
	assertReadinessBlockedNoLeak(t, readiness, rec.Project.ID, repoMain, linkedWT, siblingWT, extDir)

	reqDevBad := decode[domain.Request](t, mustMutateReq(t, f.s, rec.Project.ID, "Redirected dev node script")).ID
	acpEventually(t, func() bool {
		turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqDevBad})
		if err != nil || len(turns) < 2 {
			return false
		}
		devTurn := turns[len(turns)-1]
		return devTurn.Participant != domain.Coordinator && devTurn.Status == "closed" && devTurn.Blocked &&
			devTurn.FailureKind != nil && *devTurn.FailureKind == acp.FailureConfig
	})
	stop()

	if launchedBad.Load() != 0 {
		t.Fatalf("expected 0 developer launches after symlink redirect into repo, got %d", launchedBad.Load())
	}
	assertNoGrantFileInDirs(t, repoMain, linkedWT, siblingWT, app.GrantDirectory(paths.DataDir, instance))
}

func TestProjectAttachmentServiceDeliveryChecksVerificationBeforeWrite(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	f := setup(t)

	extDir := makePrivateDir(t, t.TempDir(), "delivery-check-ext")
	extArtelctl := writeTestFixtureFile(t, filepath.Join(extDir, "artelctl"), "#!/bin/sh\nexit 0\n", 0o700)
	extAdapter := writeTestFixtureFile(t, filepath.Join(extDir, "adapter"), "#!/bin/sh\nexit 0\n", 0o700)
	extCheck := writeTestFixtureFile(t, filepath.Join(extDir, "valid-check"), "#!/bin/sh\nexit 0\n", 0o700)
	extCheckLink := filepath.Join(extDir, "valid-check-link")
	replaceSymlinkTarget(t, extCheckLink, extCheck)
	noOwnerExec := writeTestFixtureFile(t, filepath.Join(extDir, "no-owner-exec"), "#!/bin/sh\nexit 0\n", 0o055)
	t.Cleanup(func() { _ = os.Chmod(noOwnerExec, 0o600) })

	coordHome := makePrivateDir(t, extDir, "coord-home")
	devHome := makePrivateDir(t, extDir, "dev-home")

	reposDir := makePrivateDir(t, t.TempDir(), "delivery-check-repos")
	repoMain, shaMain := initCleanGitRepoDir(t, reposDir, "dc-main")
	linkedWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "dc-linked", "dc-linked-branch")
	siblingWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "dc-sibling", "dc-sibling-branch")
	repoClean, shaClean := initCleanGitRepoDir(t, reposDir, "dc-clean")

	// Intermediate hop through repoMain back out to extCheck.
	repoHop := filepath.Join(repoMain, "check-hop")
	replaceSymlinkTarget(t, repoHop, extCheck)
	extViaRepoHop := filepath.Join(extDir, "via-repo-hop")
	replaceSymlinkTarget(t, extViaRepoHop, repoHop)

	// Symlink to /proc/self/exe magic link.
	extToMagicLink := filepath.Join(extDir, "to-magic-link")
	replaceSymlinkTarget(t, extToMagicLink, "/proc/self/exe")

	// Executables residing inside main checkout and sibling worktree.
	inMainCheck := writeTestFixtureFile(t, filepath.Join(repoMain, "main-check"), "#!/bin/sh\nexit 0\n", 0o700)
	inSiblingCheck := writeTestFixtureFile(t, filepath.Join(siblingWT, "sibling-check"), "#!/bin/sh\nexit 0\n", 0o700)

	cfg := acp.Config{
		Artelctl:           extArtelctl,
		TurnTimeoutSeconds: 60,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{extAdapter}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{extAdapter}, Home: devHome, Model: "gemini-neon"},
		},
		DeliveryCheckProfiles: map[string]acp.DeliveryChecksConfig{
			"chk-hop":      {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{extViaRepoHop}}}},
			"chk-magic":    {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{extToMagicLink}}}},
			"chk-main":     {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{inMainCheck}}}},
			"chk-sibling":  {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{inSiblingCheck}}}},
			"chk-noaccess": {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{noOwnerExec}}}},
			"chk-missing":  {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{filepath.Join(extDir, "does-not-exist")}}}},
			"chk-valid":    {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{extCheck}}, "link": {Command: []string{extCheckLink}}}},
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

	for _, profileName := range []string{"chk-hop", "chk-magic", "chk-main", "chk-sibling", "chk-noaccess", "chk-missing"} {
		assertAttachBlockedNoLeak(t, f.s, svc, app.AttachProjectRequest{
			Name:           "Bad-" + profileName,
			RootPath:       linkedWT,
			ExpectedHead:   shaMain,
			Coordinator:    app.AttachProfileSelection{Name: "coord"},
			Developer:      app.AttachProfileSelection{Name: "dev"},
			DeliveryChecks: &app.AttachProfileSelection{Name: profileName},
		}, 0, extDir, repoMain, linkedWT, siblingWT)
	}

	// Valid external commands (direct executable and external symlink) attach cleanly.
	rec, _ := mustAttachProject(t, svc, "", app.AttachProjectRequest{
		Name:           "ValidDeliveryChecks",
		RootPath:       repoClean,
		ExpectedHead:   shaClean,
		Coordinator:    app.AttachProfileSelection{Name: "coord"},
		Developer:      app.AttachProfileSelection{Name: "dev"},
		DeliveryChecks: &app.AttachProfileSelection{Name: "chk-valid"},
	})
	if rep, err := readiness.Check(t.Context(), rec.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected valid external delivery checks attach ready, got %+v err=%v", rep, err)
	}
}

func assertAttachReturnsUnavailable(t *testing.T, svc *app.ProjectAttachmentService, key string, req app.AttachProjectRequest) {
	t.Helper()
	_, err := svc.Attach(t.Context(), key, http.MethodPost, "/v1/projects/attach", req)
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "daemon_unavailable" {
		t.Fatalf("Attach(%s): expected retryable daemon_unavailable error, got %v", req.Name, err)
	}
}

func TestProjectAttachmentServiceVerifiesActiveBindingAfterCommitAndRecoversOnRetry(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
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

	reposDir := makePrivateDir(t, t.TempDir(), "post-commit-activation")

	// Case 1: New project checkout vanishes strictly between SQLite commit and activation.
	repoVanish, shaVanish := initCleanGitRepoDir(t, reposDir, "vanish-repo")
	vanishReq := app.AttachProjectRequest{
		Name: "VanishBetweenCommitAndRefresh", RootPath: repoVanish, ExpectedHead: shaVanish,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	}
	keyVanish := uuid.NewV4().String()
	app.SetAttachAfterCommitHookForTest(svc, func(context.Context) error {
		return os.Rename(repoVanish, repoVanish+".away")
	})
	assertAttachReturnsUnavailable(t, svc, keyVanish, vanishReq)
	app.SetAttachAfterCommitHookForTest(svc, nil)

	// While checkout is still missing, exact replay STILL returns retryable error (no false 201),
	// and a new key is rejected as conflict (no duplicate project or binding).
	assertAttachReturnsUnavailable(t, svc, keyVanish, vanishReq)
	if _, err := svc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", vanishReq); err == nil {
		t.Fatal("expected new key while checkout missing to be rejected")
	}

	// Restore checkout -> exact same-key retry activates binding and returns saved 201 receipt without duplicates.
	if err := os.Rename(repoVanish+".away", repoVanish); err != nil {
		t.Fatal(err)
	}
	recVanish, rawVanish1 := mustAttachProject(t, svc, keyVanish, vanishReq)
	_, rawVanish2 := mustAttachProject(t, svc, keyVanish, vanishReq)
	if !recVanish.CreatedProject || string(rawVanish1) != string(rawVanish2) {
		t.Fatalf("unexpected recovery receipt for vanished checkout: %+v", recVanish)
	}
	if _, active := rt.Snapshot().Resolved.BoundProjects[recVanish.Project.ID]; !active {
		t.Fatalf("expected %s active in published snapshot after retry", recVanish.Project.ID)
	}
	if list, err := f.s.ListProjects(t.Context()); err != nil || len(list) != 1 {
		t.Fatalf("expected 1 project after recovery retry, got %d err=%v", len(list), err)
	}

	// Case 2: Existing unbound project with finished historical work has its Git repo swapped
	// between SQLite commit and activation -> retryable error, then clean recovery without waking old work.
	repoSwap, shaSwap := initCleanGitRepoDir(t, reposDir, "swap-repo")
	projHist := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("HistSwap"), RootPath: ptr(repoSwap)}))
	seedDoneHistoricalRequest(t, f.s, projHist)
	swapReq := app.AttachProjectRequest{
		ProjectID: projHist.ID, RootPath: repoSwap, ExpectedHead: shaSwap,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	}
	keySwap := uuid.NewV4().String()
	app.SetAttachAfterCommitHookForTest(svc, func(context.Context) error {
		if err := os.Rename(repoSwap, repoSwap+".orig"); err != nil {
			return err
		}
		initSHA256GitRepo(t, repoSwap)
		return nil
	})
	assertAttachReturnsUnavailable(t, svc, keySwap, swapReq)
	app.SetAttachAfterCommitHookForTest(svc, nil)

	// Restore original repo and replay with the same key.
	if err := os.RemoveAll(repoSwap); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repoSwap+".orig", repoSwap); err != nil {
		t.Fatal(err)
	}
	recSwap, _ := mustAttachProject(t, svc, keySwap, swapReq)
	if recSwap.CreatedProject || recSwap.Project.ID != projHist.ID {
		t.Fatalf("unexpected recovery receipt for swapped existing project: %+v", recSwap)
	}
	if _, active := rt.Snapshot().Resolved.BoundProjects[projHist.ID]; !active {
		t.Fatalf("expected %s active in published snapshot after swap recovery retry", projHist.ID)
	}
	if bindings, err := f.s.ListProjectACPBindings(t.Context()); err != nil || len(bindings) != 2 {
		t.Fatalf("expected 2 bindings total (vanish + swap), got %d err=%v", len(bindings), err)
	}
	if wakeClaim, err := f.s.ClaimACP(t.Context(), projHist.ID); err != nil || wakeClaim != nil {
		t.Fatalf("unexpectedly woke historical finished request after swap recovery: claim=%+v err=%v", wakeClaim, err)
	}
	assertSentinelUntouched(t, marker)
}

func makeNativeResearchProfile(t *testing.T, baseDir, name string, cmd []string) acp.ResearchConfig {
	t.Helper()
	home := makePrivateDir(t, baseDir, name+"-home")
	policy := filepath.Join(home, "policy.json")
	if err := local.WritePrivateFile(policy, []byte(`{"sandbox":"read-only"}`), false); err != nil {
		t.Fatal(err)
	}
	return acp.ResearchConfig{
		Mode:           acp.ResearchNative,
		TrustedAdapter: true,
		Profile:        &acp.Profile{Command: cmd, Home: home, Model: "gpt-5.4"},
		SandboxOption:  &acp.Option{ID: "sandbox", Value: "read-only"},
		PolicyFile:     policy,
	}
}

func enqueueBoundNativeResearchGoal(t *testing.T, s *store.Store, readiness *app.ProjectReadiness, proj domain.Project, commonDir, sha, brief string) domain.EpicGoal {
	t.Helper()
	binding, err := readiness.ResearchBinding(proj.ID, proj.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: commonDir, WorktreesRoot: s.DataDir() + ".worktrees"})
	if err != nil {
		t.Fatalf("ResearchBinding(%s): %v", brief, err)
	}
	goalRes, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: proj.ID, Brief: brief,
	})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(goalRes.Body, &goal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), store.EnqueueEpicResearchInput{
		ProjectID: proj.ID, ExpectedVersion: 0, ProjectRoot: proj.RootPath,
		RepoCommonDir: commonDir, BaseSHA: sha, Binding: binding,
	}); err != nil {
		t.Fatal(err)
	}
	return goal
}

func TestBoundProjectNativeResearchWorktreeBoundariesAttachAndPreLaunch(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	f := setup(t)

	extDir := makePrivateDir(t, t.TempDir(), "native-res-ext")
	marker := filepath.Join(extDir, "sentinel.log")
	extArtelctl := writeTestFixtureFile(t, filepath.Join(extDir, "artelctl"), "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n", 0o700)
	extAdapter := writeTestFixtureFile(t, filepath.Join(extDir, "adapter"), "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n", 0o700)
	fakeNode := writeTestFixtureFile(t, filepath.Join(extDir, "node"), "synthetic-node-bin", 0o700)
	extResScript := writeTestFixtureFile(t, filepath.Join(extDir, "res-script.mjs"), "console.log('ok')\n", 0o600)
	resScriptLink := filepath.Join(extDir, "res-script-link.mjs")
	replaceSymlinkTarget(t, resScriptLink, extResScript)

	coordHome := makePrivateDir(t, extDir, "coord-home")
	devHome := makePrivateDir(t, extDir, "dev-home")

	reposDir := makePrivateDir(t, t.TempDir(), "native-res-repos")
	repoMain, shaMain := initCleanGitRepoDir(t, reposDir, "nr-main")
	commonDir := filepath.Join(repoMain, ".git")
	linkedWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "nr-linked", "nr-linked-branch")
	siblingWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "nr-sibling", "nr-sibling-branch")

	inMainExec := writeTestFixtureFile(t, filepath.Join(repoMain, "main-res-bin"), "main-bin", 0o700)
	inSiblingScript := writeTestFixtureFile(t, filepath.Join(siblingWT, "sibling-res.mjs"), "console.log('bad')\n", 0o600)
	siblingHop := filepath.Join(siblingWT, "res-hop.mjs")
	replaceSymlinkTarget(t, siblingHop, extResScript)
	extViaSiblingHop := filepath.Join(extDir, "via-sibling-hop.mjs")
	replaceSymlinkTarget(t, extViaSiblingHop, siblingHop)

	cfg := acp.Config{
		Artelctl:           extArtelctl,
		TurnTimeoutSeconds: 60,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{extAdapter}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{extAdapter}, Home: devHome, Model: "gemini-neon"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"res-in-main":     makeNativeResearchProfile(t, extDir, "res-in-main", []string{inMainExec}),
			"res-in-sibling":  makeNativeResearchProfile(t, extDir, "res-in-sibling", []string{fakeNode, inSiblingScript}),
			"res-via-sibling": makeNativeResearchProfile(t, extDir, "res-via-sibling", []string{fakeNode, extViaSiblingHop}),
			"res-ext-link":    makeNativeResearchProfile(t, extDir, "res-ext-link", []string{fakeNode, resScriptLink}),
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
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	// 1. Pre-write attach from linkedWT rejects native research dependencies in main checkout,
	// sibling worktree, or symlink hopping through sibling worktree with 0 writes and 0 path leaks.
	for _, resName := range []string{"res-in-main", "res-in-sibling", "res-via-sibling"} {
		assertAttachBlockedNoLeak(t, f.s, svc, app.AttachProjectRequest{
			Name:         "Bad-" + resName,
			RootPath:     linkedWT,
			ExpectedHead: shaMain,
			Coordinator:  app.AttachProfileSelection{Name: "coord"},
			Developer:    app.AttachProfileSelection{Name: "dev"},
			Research:     &app.AttachProfileSelection{Name: resName},
		}, 0, extDir, repoMain, linkedWT, siblingWT)
	}

	// 2. Valid external native research profile attaches cleanly and passes readiness.
	rec, _ := mustAttachProject(t, svc, "", app.AttachProjectRequest{
		Name:         "LinkedNativeOK",
		RootPath:     linkedWT,
		ExpectedHead: shaMain,
		Coordinator:  app.AttachProfileSelection{Name: "coord"},
		Developer:    app.AttachProfileSelection{Name: "dev"},
		Research:     &app.AttachProfileSelection{Name: "res-ext-link"},
	})
	if rep, err := readiness.Check(t.Context(), rec.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected attached linkedWT with external native research ready, got %+v err=%v", rep, err)
	}

	if _, err := readiness.ResearchBinding(rec.Project.ID, linkedWT, worktree.ProjectInspection{ObjectFormat: "sha256", RepoCommonDir: commonDir, WorktreesRoot: paths.DataDir + ".worktrees"}); err == nil {
		t.Fatal("bound research accepted a different Git object format")
	}
	// During an in-flight refresh the project ID can still resolve to the old profile.
	if _, err := readiness.ResearchBinding(rec.Project.ID, siblingWT, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: commonDir, WorktreesRoot: paths.DataDir + ".worktrees"}); err == nil {
		t.Fatal("bound research accepted another checkout of the same repository")
	}
	if _, err := readiness.ResearchBinding(rec.Project.ID, linkedWT, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: filepath.Join(extDir, "other.git"), WorktreesRoot: paths.DataDir + ".worktrees"}); err == nil {
		t.Fatal("bound research accepted another common directory")
	}

	// 3. Enqueue research while external symlink is valid, then add a new sibling worktree after attach
	// and redirect the external symlink into it without changing the catalog profile.
	goalBlocked := enqueueBoundNativeResearchGoal(t, f.s, readiness, rec.Project, commonDir, shaMain, "Blocked after post-attach symlink redirect")
	lateSiblingWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "nr-late-sibling", "nr-late-branch")
	inLateSiblingScript := writeTestFixtureFile(t, filepath.Join(lateSiblingWT, "late-res.mjs"), "console.log('bad')\n", 0o600)
	replaceSymlinkTarget(t, resScriptLink, inLateSiblingScript)

	if _, err := readiness.ResearchBinding(rec.Project.ID, rec.Project.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: commonDir, WorktreesRoot: paths.DataDir + ".worktrees"}); err == nil {
		t.Fatal("expected ResearchBinding to reject redirected native research symlink into late sibling worktree")
	}

	var researchCalls atomic.Int32
	var seenBlockedRoots atomic.Bool
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		researchCalls.Add(1)
		for _, p := range turn.BlockedLaunchPaths {
			if p == lateSiblingWT {
				seenBlockedRoots.Store(true)
			}
		}
		return acp.ResearchTurnResult{Observation: acp.TurnObservation{FailureKind: acp.FailureRPCError}}, errors.New("synthetic research stop")
	}))
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ordinary work ok")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	// Ordinary ACP work on the same project continues while redirected native research fails closed pre-launch.
	ordReq := decode[domain.Request](t, mustMutateReq(t, f.s, rec.Project.ID, "Ordinary work alongside blocked research")).ID
	acpEventually(t, func() bool {
		return researchFailedWithReason(f.s, t.Context(), rec.Project.ID, goalBlocked.ID, "research_policy_changed")
	})
	waitRequestTurnClosedUnblocked(t, f.s, ordReq)
	if researchCalls.Load() != 0 {
		t.Fatalf("expected 0 research adapter launches while symlink pointed into late sibling worktree, got %d", researchCalls.Load())
	}

	// 4. Restore symlink to valid external script -> new native research attempt passes pre-launch
	// with live sibling worktree roots in BlockedLaunchPaths and reaches RunResearch cleanly.
	replaceSymlinkTarget(t, resScriptLink, extResScript)
	goalOK := enqueueBoundNativeResearchGoal(t, f.s, readiness, rec.Project, commonDir, shaMain, "Valid external native research")
	acpEventually(t, func() bool {
		return researchFailedWithReason(f.s, t.Context(), rec.Project.ID, goalOK.ID, "research_execution_failed")
	})
	stop()

	if researchCalls.Load() != 1 || !seenBlockedRoots.Load() {
		t.Fatalf("expected restored external native research to launch once with live BlockedLaunchPaths, calls=%d seenLateSibling=%v",
			researchCalls.Load(), seenBlockedRoots.Load())
	}
	assertSentinelUntouched(t, marker)
}

func submitPendingReviewForTest(t *testing.T, s *store.Store, workspaces *app.RequestWorkspaces, projectID, goal string) (string, domain.RequestReview) {
	t.Helper()
	req := decode[domain.Request](t, mustMutateReq(t, s, projectID, goal))
	if _, err := workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "start",
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatalf("start review req: %v", err)
	}
	ws, ok, err := s.RequestWorkspace(t.Context(), req.ID)
	if err != nil || !ok {
		t.Fatalf("RequestWorkspace(%s): ok=%v err=%v", req.ID, ok, err)
	}
	writeTestFixtureFile(t, filepath.Join(ws.WorktreePath, "review-change.txt"), "review change\n", 0o600)
	runGitInDir(t, ws.WorktreePath, "add", "review-change.txt")
	runGitInDir(t, ws.WorktreePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "review change")
	headRev := runGitInDir(t, ws.WorktreePath, "rev-parse", "HEAD")

	cardRes, err := workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "add-card",
	}, uuid.NewV4().String(), store.RequestInput{Title: "Review card"})
	if err != nil {
		t.Fatalf("add-card: %v", err)
	}
	card := decode[domain.RequestCard](t, cardRes)
	for _, step := range []struct {
		actor string
		in    store.RequestInput
	}{
		{actor: card.ID, in: store.RequestInput{State: "development", ExpectedVersion: 1}},
		{actor: card.ID, in: store.RequestInput{State: "review", ExpectedVersion: 2, Revision: headRev}},
		{actor: domain.Coordinator, in: store.RequestInput{State: "done", ExpectedVersion: 3, Reason: "checked"}},
	} {
		if _, err := workspaces.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: req.ID, Actor: step.actor, CardID: card.ID, Action: "move",
		}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatalf("move card %s: %v", step.in.State, err)
		}
	}
	rvRes, err := workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision:     headRev,
		Verification: "go test ./...",
		CardVersions: []string{card.ID + "@4"},
	})
	if err != nil {
		t.Fatalf("request-review: %v", err)
	}
	return req.ID, decode[domain.RequestReview](t, rvRes)
}

func waitReviewState(t *testing.T, s *store.Store, reqID, reviewID string, want domain.RequestReviewState) domain.RequestReview {
	t.Helper()
	var got domain.RequestReview
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		val, err := s.ReadRequest(t.Context(), store.RequestTarget{
			Actor: domain.RequestOwner, RequestID: reqID, ReviewID: reviewID, Action: "review",
		}, store.RequestQuery{})
		if err == nil {
			got = val.(domain.RequestReview)
			if got.State == want {
				return got
			}
			if got.State != domain.RequestReviewPending && got.State != domain.RequestReviewRunning {
				t.Fatalf("review %s reached unexpected terminal state %s (want %s): stop=%q", reviewID, got.State, want, got.StopReason)
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for review %s state %s (last=%s stop=%q)", reviewID, want, got.State, got.StopReason)
	return got
}

func assertProtectedRootsContainAll(t *testing.T, got []string, want ...string) {
	t.Helper()
	seen := make(map[string]bool, len(got))
	for _, p := range got {
		seen[filepath.Clean(p)] = true
	}
	for _, w := range want {
		if !seen[filepath.Clean(w)] {
			t.Fatalf("expected ProtectedRoots to contain %q, got %v", w, got)
		}
	}
}

func assertReadinessBlockedWithCodeNoLeak(t *testing.T, readiness *app.ProjectReadiness, projectID, wantCode string, forbiddenSubstrings ...string) {
	t.Helper()
	rep, err := readiness.Check(t.Context(), projectID)
	if err != nil {
		t.Fatalf("readiness.Check(%s): %v", projectID, err)
	}
	if rep.Ready {
		t.Fatalf("expected project %s readiness to fail (%s), got ready=true: %+v", projectID, wantCode, rep)
	}
	rawChecks, err := json.Marshal(rep.Checks)
	if err != nil {
		t.Fatal(err)
	}
	checksText := string(rawChecks)
	if !strings.Contains(checksText, wantCode) {
		t.Fatalf("expected %s in readiness checks, got %s", wantCode, checksText)
	}
	for _, secret := range forbiddenSubstrings {
		if secret != "" && strings.Contains(checksText, secret) {
			t.Fatalf("readiness checks leaked sensitive path %q: %s", secret, checksText)
		}
	}
}

func TestBoundProjectUnifiedWorktreeBoundariesRoleHomeReviewNativeAndSkill(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	f := setup(t)

	extDir := makePrivateDir(t, t.TempDir(), "unified-ext")
	extArtelctl := writeTestFixtureFile(t, filepath.Join(extDir, "artelctl"), "#!/bin/sh\nexit 0\n", 0o700)
	extAdapter := writeTestFixtureFile(t, filepath.Join(extDir, "adapter"), "#!/bin/sh\nexit 0\n", 0o700)
	extSkill := writeTestFixtureFile(t, filepath.Join(extDir, "skill.md"), "# trusted skill\n", 0o600)
	extRevBin := writeTestFixtureFile(t, filepath.Join(extDir, "revmux-bin"), "#!/bin/sh\nexit 0\n", 0o700)
	extAgyBin := writeTestFixtureFile(t, filepath.Join(extDir, "agy-bin"), "#!/bin/sh\nexit 0\n", 0o700)
	extRevBinLink := filepath.Join(extDir, "revmux-link")
	replaceSymlinkTarget(t, extRevBinLink, extRevBin)
	extRevCfg := makePrivateDir(t, extDir, "rev-cfg")
	extRevHome := makePrivateDir(t, extDir, "rev-home")
	extRevPathDir := makePrivateDir(t, extDir, "rev-path")
	coordHome := makePrivateDir(t, extDir, "coord-home")
	devHome := makePrivateDir(t, extDir, "dev-home")

	reposDir := makePrivateDir(t, t.TempDir(), "unified-repos")
	repoMain, shaMain := initCleanGitRepoDir(t, reposDir, "u-main")
	linkedWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "u-linked", "u-linked-branch")
	siblingWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "u-sibling", "u-sibling-branch")

	// Malicious paths inside main checkout and sibling worktree.
	mainHome := makePrivateDir(t, repoMain, "main-home")
	siblingHome := makePrivateDir(t, siblingWT, "sibling-home")
	mainSkill := writeTestFixtureFile(t, filepath.Join(repoMain, "main-skill.md"), "# evil\n", 0o600)
	siblingSkill := writeTestFixtureFile(t, filepath.Join(siblingWT, "sibling-skill.md"), "# evil\n", 0o600)
	mainRevBin := writeTestFixtureFile(t, filepath.Join(repoMain, "main-revmux"), "#!/bin/sh\nexit 0\n", 0o700)
	mainAgyBin := writeTestFixtureFile(t, filepath.Join(repoMain, "main-agy"), "#!/bin/sh\nexit 0\n", 0o700)
	mainRevCfg := makePrivateDir(t, repoMain, "main-rev-cfg")
	siblingRevHome := makePrivateDir(t, siblingWT, "sibling-rev-home")
	siblingRevPath := makePrivateDir(t, siblingWT, "sibling-rev-path")
	siblingRevBounce := filepath.Join(siblingWT, "rev-hop")
	replaceSymlinkTarget(t, siblingRevBounce, extRevBin)
	extRevViaSibling := filepath.Join(extDir, "rev-via-sibling")
	replaceSymlinkTarget(t, extRevViaSibling, siblingRevBounce)

	// Native research profiles with HOME/policy inside main/sibling and policy symlink hopping through sibling.
	resMainHome := makePrivateDir(t, repoMain, "res-main-home")
	resMainPolicy := filepath.Join(resMainHome, "policy.json")
	if err := local.WritePrivateFile(resMainPolicy, []byte(`{"sandbox":"read-only"}`), false); err != nil {
		t.Fatal(err)
	}
	resSiblingHome := makePrivateDir(t, siblingWT, "res-sibling-home")
	resSiblingPolicy := filepath.Join(resSiblingHome, "policy.json")
	if err := local.WritePrivateFile(resSiblingPolicy, []byte(`{"sandbox":"read-only"}`), false); err != nil {
		t.Fatal(err)
	}
	resPolicyLinkHome := makePrivateDir(t, extDir, "res-policylink-home")
	siblingPolicyTarget := writeTestFixtureFile(t, filepath.Join(siblingWT, "sibling-policy.json"), `{"sandbox":"read-only"}`, 0o600)
	resPolicyLink := filepath.Join(resPolicyLinkHome, "policy.json")
	replaceSymlinkTarget(t, resPolicyLink, siblingPolicyTarget)

	goodRev := acp.ReviewConfig{
		Binary: extRevBinLink, ConfigDir: extRevCfg, Home: extRevHome, PathDirs: []string{extRevPathDir},
		AgyBin: extAgyBin, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 2, TimeoutSeconds: 60, CodexSandbox: "read-only",
	}
	cfg := acp.Config{
		Artelctl:           extArtelctl,
		TurnTimeoutSeconds: 60,
		Profiles: map[string]acp.Profile{
			"coord-ok":          {Command: []string{extAdapter}, Home: coordHome, Model: "gpt-5.4", PlanningSkill: &acp.PlanningSkill{Name: "plan", File: extSkill, OnMissing: acp.PlanningSkillMissingBlock}},
			"dev-ok":            {Command: []string{extAdapter}, Home: devHome, Model: "gemini-neon"},
			"coord-home-main":   {Command: []string{extAdapter}, Home: mainHome, Model: "gpt-5.4"},
			"dev-home-sibling":  {Command: []string{extAdapter}, Home: siblingHome, Model: "gemini-neon"},
			"coord-skill-main":  {Command: []string{extAdapter}, Home: coordHome, Model: "gpt-5.4", PlanningSkill: &acp.PlanningSkill{Name: "plan", File: mainSkill, OnMissing: acp.PlanningSkillMissingFallback}},
			"dev-skill-sibling": {Command: []string{extAdapter}, Home: devHome, Model: "gemini-neon", PlanningSkill: &acp.PlanningSkill{Name: "plan", File: siblingSkill, OnMissing: acp.PlanningSkillMissingFallback}},
		},
		ReviewProfiles: map[string]acp.ReviewConfig{
			"rev-ok":       goodRev,
			"rev-bin-main": {Binary: mainRevBin, ConfigDir: extRevCfg, Home: extRevHome, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 2, TimeoutSeconds: 60, CodexSandbox: "read-only"},
			"rev-bin-hop":  {Binary: extRevViaSibling, ConfigDir: extRevCfg, Home: extRevHome, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 2, TimeoutSeconds: 60, CodexSandbox: "read-only"},
			"rev-cfg-main": {Binary: extRevBin, ConfigDir: mainRevCfg, Home: extRevHome, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 2, TimeoutSeconds: 60, CodexSandbox: "read-only"},
			"rev-home-sib": {Binary: extRevBin, ConfigDir: extRevCfg, Home: siblingRevHome, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 2, TimeoutSeconds: 60, CodexSandbox: "read-only"},
			"rev-path-sib": {Binary: extRevBin, ConfigDir: extRevCfg, Home: extRevHome, PathDirs: []string{siblingRevPath}, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 2, TimeoutSeconds: 60, CodexSandbox: "read-only"},
			"rev-agy-main": {Binary: extRevBin, ConfigDir: extRevCfg, Home: extRevHome, AgyBin: mainAgyBin, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 2, TimeoutSeconds: 60, CodexSandbox: "read-only"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"res-ok":          makeNativeResearchProfile(t, extDir, "res-ok", []string{extAdapter}),
			"res-home-main":   {Mode: acp.ResearchNative, TrustedAdapter: true, Profile: &acp.Profile{Command: []string{extAdapter}, Home: resMainHome, Model: "gpt-5.4"}, SandboxOption: &acp.Option{ID: "sandbox", Value: "read-only"}, PolicyFile: resMainPolicy},
			"res-home-sib":    {Mode: acp.ResearchNative, TrustedAdapter: true, Profile: &acp.Profile{Command: []string{extAdapter}, Home: resSiblingHome, Model: "gpt-5.4"}, SandboxOption: &acp.Option{ID: "sandbox", Value: "read-only"}, PolicyFile: resSiblingPolicy},
			"res-policy-link": {Mode: acp.ResearchNative, TrustedAdapter: true, Profile: &acp.Profile{Command: []string{extAdapter}, Home: resPolicyLinkHome, Model: "gpt-5.4"}, SandboxOption: &acp.Option{ID: "sandbox", Value: "read-only"}, PolicyFile: resPolicyLink},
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
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	// 1. Pre-write attach from linkedWT rejects every unsafe role HOME, planning skill, review path, and native HOME/policy.
	revmuxMode := domain.ReviewModeRevmux
	badAttachCases := []app.AttachProjectRequest{
		{Name: "BadCoordHome", RootPath: linkedWT, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-home-main"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}},
		{Name: "BadDevHome", RootPath: linkedWT, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-home-sibling"}},
		{Name: "BadCoordSkill", RootPath: linkedWT, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-skill-main"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}},
		{Name: "BadDevSkill", RootPath: linkedWT, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-skill-sibling"}},
		{Name: "BadRevBinMain", RootPath: linkedWT, ExpectedHead: shaMain, ReviewMode: &revmuxMode, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Review: &app.AttachProfileSelection{Name: "rev-bin-main"}},
		{Name: "BadRevBinHop", RootPath: linkedWT, ExpectedHead: shaMain, ReviewMode: &revmuxMode, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Review: &app.AttachProfileSelection{Name: "rev-bin-hop"}},
		{Name: "BadRevCfgMain", RootPath: linkedWT, ExpectedHead: shaMain, ReviewMode: &revmuxMode, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Review: &app.AttachProfileSelection{Name: "rev-cfg-main"}},
		{Name: "BadRevHomeSib", RootPath: linkedWT, ExpectedHead: shaMain, ReviewMode: &revmuxMode, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Review: &app.AttachProfileSelection{Name: "rev-home-sib"}},
		{Name: "BadRevPathSib", RootPath: linkedWT, ExpectedHead: shaMain, ReviewMode: &revmuxMode, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Review: &app.AttachProfileSelection{Name: "rev-path-sib"}},
		{Name: "BadRevAgyMain", RootPath: linkedWT, ExpectedHead: shaMain, ReviewMode: &revmuxMode, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Review: &app.AttachProfileSelection{Name: "rev-agy-main"}},
		{Name: "BadResHomeMain", RootPath: linkedWT, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Research: &app.AttachProfileSelection{Name: "res-home-main"}},
		{Name: "BadResHomeSib", RootPath: linkedWT, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Research: &app.AttachProfileSelection{Name: "res-home-sib"}},
		{Name: "BadResPolicyLink", RootPath: linkedWT, ExpectedHead: shaMain, Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"}, Research: &app.AttachProfileSelection{Name: "res-policy-link"}},
	}
	for _, tc := range badAttachCases {
		assertAttachBlockedNoLeak(t, f.s, svc, tc, 0, extDir, repoMain, linkedWT, siblingWT)
	}

	// 2. Valid external profiles attach cleanly and pass readiness.
	rec, _ := mustAttachProject(t, svc, "", app.AttachProjectRequest{
		Name: "LinkedUnifiedOK", RootPath: linkedWT, ExpectedHead: shaMain, ReviewMode: &revmuxMode,
		Coordinator: app.AttachProfileSelection{Name: "coord-ok"}, Developer: app.AttachProfileSelection{Name: "dev-ok"},
		Review: &app.AttachProfileSelection{Name: "rev-ok"}, Research: &app.AttachProfileSelection{Name: "res-ok"},
	})
	if rep, err := readiness.Check(t.Context(), rec.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected attached project with external profiles ready, got %+v err=%v", rep, err)
	}

	// 3. Post-attach: add lateSiblingWT and redirect coordHome via symlink into lateSiblingWT.
	// Readiness fails without leaking paths, and pre-grant check blocks turn with 0 grants and 0 launches.
	lateSiblingWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "u-late-sibling", "u-late-branch")
	lateHome := makePrivateDir(t, lateSiblingWT, "late-home")
	if err := os.Rename(coordHome, coordHome+".orig"); err != nil {
		t.Fatal(err)
	}
	replaceSymlinkTarget(t, coordHome, lateHome)
	assertReadinessBlockedWithCodeNoLeak(t, readiness, rec.Project.ID, "home_overlaps_project_root", repoMain, linkedWT, siblingWT, lateSiblingWT, extDir)

	var acpCalls atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(context.Context, acp.Turn) (acp.TurnObservation, error) {
		acpCalls.Add(1)
		return acp.TurnObservation{}, nil
	}))
	var revCalls atomic.Int32
	var revProtectedMu sync.Mutex
	var gotProtectedRoots []string
	t.Cleanup(app.SetRunRevmuxForTest(func(_ context.Context, _ revmuxrun.Config, in revmuxrun.RunInput) revmuxrun.RunResult {
		revCalls.Add(1)
		revProtectedMu.Lock()
		gotProtectedRoots = append([]string(nil), in.ProtectedRoots...)
		revProtectedMu.Unlock()
		return revmuxrun.RunResult{
			Outcome:    revmuxrun.OutcomePassed,
			GatePassed: true,
			Sources:    &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
		}
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	reqBadHomeLink := decode[domain.Request](t, mustMutateReq(t, f.s, rec.Project.ID, "Blocked by redirected HOME symlink")).ID
	acpEventually(t, func() bool {
		return turnClosedWithFailureKind(f.s, t.Context(), reqBadHomeLink, acp.FailurePreflight)
	})
	if acpCalls.Load() != 0 {
		t.Fatalf("expected 0 ACP launches when role HOME symlink points into late sibling worktree, got %d", acpCalls.Load())
	}
	assertNoGrantFileInDirs(t, repoMain, linkedWT, siblingWT, lateSiblingWT, app.GrantDirectory(paths.DataDir, instance))

	// Restore canonical coordHome, then add a linked worktree nested inside coordHome (canonical dir, passes safeRoots)
	// to prove verifyTurnBoundaryPaths blocks overlapping canonical HOME with FailureConfig before grant publication.
	if err := os.Remove(coordHome); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(coordHome+".orig", coordHome); err != nil {
		t.Fatal(err)
	}
	nestedWT := filepath.Join(coordHome, "nested-wt")
	runGitInDir(t, repoMain, "worktree", "add", "-b", "u-nested-in-home", nestedWT)
	assertReadinessBlockedWithCodeNoLeak(t, readiness, rec.Project.ID, "home_overlaps_project_root", repoMain, linkedWT, siblingWT, lateSiblingWT, nestedWT, extDir)

	reqBadHomeOverlap := decode[domain.Request](t, mustMutateReq(t, f.s, rec.Project.ID, "Blocked by nested worktree in canonical HOME")).ID
	acpEventually(t, func() bool {
		return turnClosedWithFailureKind(f.s, t.Context(), reqBadHomeOverlap, acp.FailureConfig)
	})
	if acpCalls.Load() != 0 {
		t.Fatalf("expected 0 ACP launches when canonical role HOME contains a linked worktree, got %d", acpCalls.Load())
	}
	assertNoGrantFileInDirs(t, repoMain, linkedWT, siblingWT, lateSiblingWT, nestedWT, app.GrantDirectory(paths.DataDir, instance))
	stop()

	// Remove nested worktree; readiness passes again.
	runGitInDir(t, repoMain, "worktree", "remove", "--force", nestedWT)
	if rep, err := readiness.Check(t.Context(), rec.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected readiness to pass after removing nested worktree from coordHome, got %+v err=%v", rep, err)
	}

	// 4. Post-attach: redirect revmux binary symlink to hop through lateSiblingWT -> readiness fails
	// and pending review fails closed pre-launch with 0 revmux launches.
	lateRevHop := filepath.Join(lateSiblingWT, "late-rev-hop")
	replaceSymlinkTarget(t, lateRevHop, extRevBin)
	replaceSymlinkTarget(t, extRevBinLink, lateRevHop)
	assertReadinessBlockedWithCodeNoLeak(t, readiness, rec.Project.ID, "revmux_path_overlap", repoMain, linkedWT, siblingWT, lateSiblingWT, extDir)

	reqRevBad, rvBad := submitPendingReviewForTest(t, f.s, workspaces, rec.Project.ID, "Review with redirected binary")
	stopRevBad := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stopRevBad()
	gotBadRev := waitReviewState(t, f.s, reqRevBad, rvBad.ID, domain.RequestReviewError)
	stopRevBad()
	if revCalls.Load() != 0 {
		t.Fatalf("expected 0 revmux launches while binary symlink hopped through late sibling worktree, got %d (stop=%q)", revCalls.Load(), gotBadRev.StopReason)
	}

	// 5. Restore revmux binary symlink -> new review passes pre-launch and delivers all live worktree roots in ProtectedRoots.
	replaceSymlinkTarget(t, extRevBinLink, extRevBin)
	reqRevOK, rvOK := submitPendingReviewForTest(t, f.s, workspaces, rec.Project.ID, "Review with valid external binary")
	stopRevOK := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stopRevOK()
	waitReviewState(t, f.s, reqRevOK, rvOK.ID, domain.RequestReviewPassed)
	stopRevOK()

	if revCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 revmux launch after restoring external binary, got %d", revCalls.Load())
	}
	revProtectedMu.Lock()
	rootsCopy := append([]string(nil), gotProtectedRoots...)
	revProtectedMu.Unlock()
	assertProtectedRootsContainAll(t, rootsCopy, repoMain, linkedWT, siblingWT, lateSiblingWT)
}

func enqueueBoundResearchAtCommonDirForTest(t *testing.T, s *store.Store, readiness *app.ProjectReadiness, proj domain.Project, commonDir, sha string) domain.EpicGoal {
	t.Helper()
	binding, err := readiness.ResearchBinding(proj.ID, proj.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: commonDir, WorktreesRoot: s.DataDir() + ".worktrees"})
	if err != nil {
		t.Fatalf("ResearchBinding(%s): %v", proj.Name, err)
	}
	goalRes, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: proj.ID, Brief: "Landlock research for " + proj.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(goalRes.Body, &goal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), store.EnqueueEpicResearchInput{
		ProjectID: proj.ID, ExpectedVersion: 0, ProjectRoot: proj.RootPath,
		RepoCommonDir: commonDir, BaseSHA: sha, Binding: binding,
	}); err != nil {
		t.Fatal(err)
	}
	return goal
}

func assertResearchBindingBlockedNoLeak(t *testing.T, readiness *app.ProjectReadiness, proj domain.Project, commonDir, worktreesRoot string, sensitive ...string) {
	t.Helper()
	_, err := readiness.ResearchBinding(proj.ID, proj.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: commonDir, WorktreesRoot: worktreesRoot})
	if err == nil {
		t.Fatalf("expected ResearchBinding to fail closed for %s, got nil", proj.ID)
	}
	msg := err.Error()
	for _, s := range sensitive {
		if s != "" && strings.Contains(msg, s) {
			t.Fatalf("ResearchBinding error leaked sensitive path %q: %s", s, msg)
		}
	}
}

func assertPathsAbsentFromSlice(t *testing.T, got []string, forbidden ...string) {
	t.Helper()
	for _, f := range forbidden {
		clean := filepath.Clean(f)
		for _, g := range got {
			if filepath.Clean(g) == clean {
				t.Fatalf("expected %q to stay absent from slice %v", clean, got)
			}
		}
	}
}

func TestBoundProjectLandlockResearchWorktreeBoundariesAttachEnqueueAndPreLaunch(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	f := setup(t)

	extDir := makePrivateDir(t, t.TempDir(), "landlock-res-ext")
	extArtelctl := writeTestFixtureFile(t, filepath.Join(extDir, "artelctl"), "#!/bin/sh\nexit 0\n", 0o700)
	extCoordExec := writeTestFixtureFile(t, filepath.Join(extDir, "coord-exec"), "#!/bin/sh\nexit 0\n", 0o700)
	extDevExec := writeTestFixtureFile(t, filepath.Join(extDir, "dev-exec"), "#!/bin/sh\nexit 0\n", 0o700)
	coordLink := filepath.Join(extDir, "coord-link")
	replaceSymlinkTarget(t, coordLink, extCoordExec)
	coordHome := makePrivateDir(t, extDir, "coord-home")
	devHome := makePrivateDir(t, extDir, "dev-home")

	reposDir := makePrivateDir(t, t.TempDir(), "landlock-res-repos")
	repoMain, shaMain := initCleanGitRepoDir(t, reposDir, "ll-main")
	linkedWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "ll-linked", "ll-linked-branch")
	siblingWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "ll-sibling", "ll-sibling-branch")
	commonDir := filepath.Join(repoMain, ".git")

	inMainExec := writeTestFixtureFile(t, filepath.Join(repoMain, "main-coord"), "#!/bin/sh\nexit 0\n", 0o700)
	inSiblingExec := writeTestFixtureFile(t, filepath.Join(siblingWT, "sibling-coord"), "#!/bin/sh\nexit 0\n", 0o700)
	siblingHop := filepath.Join(siblingWT, "hop-coord")
	replaceSymlinkTarget(t, siblingHop, extCoordExec)
	extViaSibling := filepath.Join(extDir, "via-sibling-coord")
	replaceSymlinkTarget(t, extViaSibling, siblingHop)

	cfg := acp.Config{
		Artelctl:           extArtelctl,
		TurnTimeoutSeconds: 60,
		Profiles: map[string]acp.Profile{
			"coord-link":    {Command: []string{coordLink}, Home: coordHome, Model: "gpt-5.4"},
			"coord-main":    {Command: []string{inMainExec}, Home: coordHome, Model: "gpt-5.4"},
			"coord-sibling": {Command: []string{inSiblingExec}, Home: coordHome, Model: "gpt-5.4"},
			"coord-hop":     {Command: []string{extViaSibling}, Home: coordHome, Model: "gpt-5.4"},
			"dev-ok":        {Command: []string{extDevExec}, Home: devHome, Model: "gemini-neon"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"res-landlock": {Mode: acp.ResearchLandlock},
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
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)
	svc := app.NewProjectAttachmentService(f.s, rt, readiness, paths, instance, nil)

	// 1. Pre-write attach from linkedWT rejects coordinator binaries/hops in main or sibling worktrees.
	for _, coordName := range []string{"coord-main", "coord-sibling", "coord-hop"} {
		assertAttachBlockedNoLeak(t, f.s, svc, app.AttachProjectRequest{
			Name: "BadLL-" + coordName, RootPath: linkedWT, ExpectedHead: shaMain,
			Coordinator: app.AttachProfileSelection{Name: coordName},
			Developer:   app.AttachProfileSelection{Name: "dev-ok"},
			Research:    &app.AttachProfileSelection{Name: "res-landlock"},
		}, 0, extDir, repoMain, linkedWT, siblingWT)
	}

	// 2. Valid external Landlock coordinator attaches cleanly and passes readiness.
	rec, _ := mustAttachProject(t, svc, "", app.AttachProjectRequest{
		Name: "LinkedLandlockOK", RootPath: linkedWT, ExpectedHead: shaMain,
		Coordinator: app.AttachProfileSelection{Name: "coord-link"},
		Developer:   app.AttachProfileSelection{Name: "dev-ok"},
		Research:    &app.AttachProfileSelection{Name: "res-landlock"},
	})
	if rep, err := readiness.Check(t.Context(), rec.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected valid Landlock attach ready, got %+v err=%v", rep, err)
	}

	// 3. Post-attach, BEFORE enqueue: redirecting coordinator symlink into main or sibling worktree
	//    must cause ResearchBinding (enqueue gate) to fail closed without leaking paths.
	wtRoot := f.s.DataDir() + ".worktrees"
	replaceSymlinkTarget(t, coordLink, inMainExec)
	assertResearchBindingBlockedNoLeak(t, readiness, rec.Project, commonDir, wtRoot, repoMain, linkedWT, siblingWT, extDir)
	replaceSymlinkTarget(t, coordLink, inSiblingExec)
	assertResearchBindingBlockedNoLeak(t, readiness, rec.Project, commonDir, wtRoot, repoMain, linkedWT, siblingWT, extDir)

	// 4. Restore valid external symlink -> enqueue Landlock research, then redirect symlink into a
	//    newly created late sibling worktree AFTER enqueue and BEFORE launch.
	//    Worker must fail the research attempt with research_policy_changed and 0 research launches,
	//    while ordinary ACP work remains available once restored.
	replaceSymlinkTarget(t, coordLink, extCoordExec)
	goalBlocked := enqueueBoundResearchAtCommonDirForTest(t, f.s, readiness, rec.Project, commonDir, shaMain)
	lateSiblingWT := makeLinkedWorktreeRepo(t, repoMain, reposDir, "ll-late-sibling", "ll-late-branch")
	lateSiblingExec := writeTestFixtureFile(t, filepath.Join(lateSiblingWT, "late-coord"), "#!/bin/sh\nexit 0\n", 0o700)
	replaceSymlinkTarget(t, coordLink, lateSiblingExec)

	var researchCalls, ordinaryCalls atomic.Int32
	var capturedMu sync.Mutex
	var capturedTurn acp.ResearchTurn
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		researchCalls.Add(1)
		capturedMu.Lock()
		capturedTurn = turn
		capturedMu.Unlock()
		return acp.ResearchTurnResult{Observation: acp.TurnObservation{FailureKind: acp.FailureRPCError}}, errors.New("synthetic stop after capture")
	}))
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		ordinaryCalls.Add(1)
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ok")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1",
		Workspaces: workspaces,
	})
	defer stop()

	acpEventually(t, func() bool {
		return researchFailedWithReason(f.s, t.Context(), rec.Project.ID, goalBlocked.ID, "research_policy_changed")
	})
	if researchCalls.Load() != 0 {
		t.Fatalf("expected 0 research launches after post-enqueue redirect into late sibling worktree, got %d", researchCalls.Load())
	}

	// 5. Restore external symlink -> enqueue a valid Landlock research turn AND submit an ordinary ACP request.
	//    Verify the final acp.ResearchTurn receives all live worktree roots in BlockedLaunchPaths
	//    (without adding them to DeniedPaths), rejects a last-moment symlink redirect in ValidateResearchLaunch,
	//    and ordinary work completes cleanly.
	replaceSymlinkTarget(t, coordLink, extCoordExec)
	goalFinal := enqueueBoundResearchAtCommonDirForTest(t, f.s, readiness, rec.Project, commonDir, shaMain)
	acpEventually(t, func() bool { return researchCalls.Load() == 1 })
	acpEventually(t, func() bool {
		return researchFailedWithReason(f.s, t.Context(), rec.Project.ID, goalFinal.ID, "research_execution_failed")
	})

	reqOrdinary := decode[domain.Request](t, mustMutateReq(t, f.s, rec.Project.ID, "Ordinary work unaffected")).ID
	waitRequestTurnClosedUnblocked(t, f.s, reqOrdinary)
	stop()
	if ordinaryCalls.Load() != 1 {
		t.Fatalf("expected 1 ordinary ACP turn after Landlock research checks, got %d", ordinaryCalls.Load())
	}

	capturedMu.Lock()
	turn := capturedTurn
	capturedMu.Unlock()
	if turn.Mode != acp.ResearchLandlock {
		t.Fatalf("expected ResearchLandlock turn, got %q", turn.Mode)
	}
	assertProtectedRootsContainAll(t, turn.BlockedLaunchPaths, repoMain, linkedWT, siblingWT, lateSiblingWT)
	assertPathsAbsentFromSlice(t, turn.DeniedPaths, repoMain, linkedWT, siblingWT, lateSiblingWT)

	// Final launch dependency check with the exact turn options rejects a last-moment redirect into main.
	replaceSymlinkTarget(t, coordLink, inMainExec)
	if _, err := acp.ValidateResearchLaunch(turn.Profile.Command, acp.ResearchLaunchOptions{
		Mode:                 turn.Mode,
		Workspace:            turn.Workspace,
		ProjectRoot:          turn.ProjectRoot,
		RepoCommonDir:        turn.RepoCommonDir,
		ManagedWorktreesRoot: turn.ManagedWorktreesRoot,
		HomeDir:              turn.HomeDir,
		TempDir:              turn.TempDir,
		AllowedReadPaths:     turn.AllowedReadPaths,
		DeniedPaths:          turn.DeniedPaths,
		BlockedLaunchPaths:   turn.BlockedLaunchPaths,
	}); err == nil {
		t.Fatal("expected final Landlock ValidateResearchLaunch to block last-moment symlink redirect into main")
	}
}

func TestProjectAttachmentCodexResearchPolicyChecksTargetMainCheckout(t *testing.T) {
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	f := setup(t)

	extDir := makePrivateDir(t, t.TempDir(), "codex-pol-ext")
	marker := filepath.Join(extDir, "sentinel.log")
	extArtelctl := writeTestFixtureFile(t, filepath.Join(extDir, "artelctl"), "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n", 0o700)
	extAdapter := writeTestFixtureFile(t, filepath.Join(extDir, "adapter"), "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n", 0o700)
	extCodexACP := writeTestFixtureFile(t, filepath.Join(extDir, "codex-acp"), "#!/bin/sh\necho invoked >> '"+marker+"'\nexit 0\n", 0o700)
	coordHome := makePrivateDir(t, extDir, "coord-home")
	devHome := makePrivateDir(t, extDir, "dev-home")
	resHome := makePrivateDir(t, extDir, "codex-res-home")
	codexDir := makePrivateDir(t, resHome, ".codex")
	policyPath := filepath.Join(codexDir, "config.toml")

	reposDir := makePrivateDir(t, t.TempDir(), "codex-pol-repos")
	repoA, _ := initCleanGitRepoDir(t, reposDir, "repo-a")
	repoB, shaB := initCleanGitRepoDir(t, reposDir, "repo-b")
	linkedWTB := makeLinkedWorktreeRepo(t, repoB, reposDir, "repo-b-wt", "wt-b-branch")

	// Policy file only marks repoA untrusted.
	if err := local.WritePrivateFile(policyPath, []byte(app.RenderCodexResearchPolicyTOML(repoA)), true); err != nil {
		t.Fatal(err)
	}

	cfg := acp.Config{
		Artelctl:           extArtelctl,
		TurnTimeoutSeconds: 60,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{extAdapter}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{extAdapter}, Home: devHome, Model: "gemini-neon"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"codex-native": {
				Mode:           acp.ResearchNative,
				TrustedAdapter: true,
				Profile:        &acp.Profile{Command: []string{extCodexACP}, Home: resHome, Model: "gpt-5.4"},
				SandboxOption:  &acp.Option{ID: "mode", Value: "permission-profile:artel-research"},
				PolicyFile:     policyPath,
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

	// 1. Fresh attach on repoB and linkedWTB must fail before SQLite write with 0 projects created.
	for _, root := range []string{repoB, linkedWTB} {
		assertAttachBlockedNoLeak(t, f.s, svc, app.AttachProjectRequest{
			Name:         "Blocked-" + filepath.Base(root),
			RootPath:     root,
			ExpectedHead: shaB,
			Coordinator:  app.AttachProfileSelection{Name: "coord"},
			Developer:    app.AttachProfileSelection{Name: "dev"},
			Research:     &app.AttachProfileSelection{Name: "codex-native"},
		}, 0, extDir, repoA, repoB, linkedWTB)
	}

	// 2. Adding repoB's canonical main checkout untrusted entry allows attaching linkedWTB cleanly.
	bothPolicy := app.RenderCodexResearchPolicyTOML(repoA) + "\n[projects." + app.TOMLBasicString(repoB) + "]\ntrust_level = \"untrusted\"\n"
	if err := local.WritePrivateFile(policyPath, []byte(bothPolicy), true); err != nil {
		t.Fatal(err)
	}
	keyB := uuid.NewV4().String()
	reqB := app.AttachProjectRequest{
		Name:         "AllowedLinkedB",
		RootPath:     linkedWTB,
		ExpectedHead: shaB,
		Coordinator:  app.AttachProfileSelection{Name: "coord"},
		Developer:    app.AttachProfileSelection{Name: "dev"},
		Research:     &app.AttachProfileSelection{Name: "codex-native"},
	}
	recB, rawB1 := mustAttachProject(t, svc, keyB, reqB)
	if rep, err := readiness.Check(t.Context(), recB.Project.ID); err != nil || !rep.Ready {
		t.Fatalf("expected linkedWTB with repoB untrusted entry ready, got %+v err=%v", rep, err)
	}

	// 3. Reverting policy file preserves exact same-key replay without duplicating or failing stored receipt lookup.
	if err := local.WritePrivateFile(policyPath, []byte(app.RenderCodexResearchPolicyTOML(repoA)), true); err != nil {
		t.Fatal(err)
	}
	_, rawB2 := mustAttachProject(t, svc, keyB, reqB)
	if string(rawB1) != string(rawB2) {
		t.Fatalf("exact replay receipt drifted after policy edit")
	}
	assertSentinelUntouched(t, marker)
}
