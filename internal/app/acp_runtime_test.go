package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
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

type runtimeTestCatalog struct {
	cfg    acp.Config
	coord  acp.Profile
	dev    acp.Profile
	rev    acp.ReviewConfig
	checks acp.DeliveryChecksConfig
}

func bindProjectInStore(t *testing.T, s *store.Store, b domain.ProjectACPBinding) {
	t.Helper()
	if _, err := s.CreateProjectACPBinding(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: b.ProjectID,
	}, b); err != nil {
		t.Fatalf("CreateProjectACPBinding(%s): %v", b.ProjectID, err)
	}
}

func runGitInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed local git executable in test-owned temporary directory.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + dir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initSHA256GitRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, dir, "init", "-q", "--object-format=sha256")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("sha256 repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, dir, "add", "README.md")
	runGitInDir(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "init sha256")
	return runGitInDir(t, dir, "rev-parse", "HEAD")
}

func replaceDirWithSHA256Repo(t *testing.T, root string) {
	t.Helper()
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	initSHA256GitRepo(t, root)
}

func makeRuntimeTestCatalog(t *testing.T) runtimeTestCatalog {
	t.Helper()
	baseDir := makePrivateDir(t, t.TempDir(), "rt-catalog")
	cliBin := makeExecutableStub(t, baseDir, "artelctl")
	adapterBin := makeExecutableStub(t, baseDir, "fake-acp")
	revmuxBin := makeExecutableStub(t, baseDir, "fake-revmux")
	checkBin := makeExecutableStub(t, baseDir, "fake-check")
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
	}
}

func makeFullProjectBinding(proj domain.Project, commonDir, objFmt string, cat runtimeTestCatalog, withRev, withChecks bool, limit int) domain.ProjectACPBinding {
	b := domain.ProjectACPBinding{
		ProjectID:             proj.ID,
		CanonicalRoot:         proj.RootPath,
		RepoCommonDir:         commonDir,
		ObjectFormat:          objFmt,
		Coordinator:           domain.ProfileRef{Name: "coord", Version: cat.coord.Version()},
		Developer:             domain.ProfileRef{Name: "dev", Version: cat.dev.Version()},
		MaxConcurrentRequests: limit,
	}
	if withRev {
		b.Review = &domain.ProfileRef{Name: "revmux", Version: cat.rev.Version()}
	}
	if withChecks {
		b.DeliveryChecks = &domain.ProfileRef{Name: "checks", Version: cat.checks.Version()}
	}
	return b
}

func setProjectReviewMode(t *testing.T, s *store.Store, projID string, mode domain.ReviewMode) {
	t.Helper()
	if _, err := s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == projID {
				snap.Projects[i].ReviewMode = mode
				snap.Projects[i].Version++
			}
		}
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{
			Action: "project.edit", ProjectID: projID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Changes: []store.Change{},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func createDetachCheckoutForCheck(t *testing.T, repoRoot, sha string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "detached-check")
	runGitInDir(t, repoRoot, "worktree", "add", "--detach", wt, sha)
	resolved, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// #nosec G204 -- Fixed local git worktree cleanup in test-owned directory.
		_ = exec.CommandContext(context.Background(), "git", "-C", repoRoot, "worktree", "remove", "--force", resolved).Run()
	})
	return resolved
}

func startAndAskCoordinator(ctx context.Context, s *store.Store, reqID, question string) error {
	_, _ = s.MutateRequest(ctx, store.RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), store.RequestInput{})
	_, err := s.MutateRequest(ctx, store.RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "ask"}, uuid.NewV4().String(), store.RequestInput{
		Question: question, Options: []string{"ok", "cancel"}, Scope: "test", Recommendation: "ok",
	})
	return err
}

func startRuntimeWorkersForTest(t *testing.T, w app.ACPWorkers) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("ACPWorkers.Run error: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func assertDynamicAttachBeforeAndAfterFirstRefresh(
	t *testing.T,
	f *fixture,
	runtime *app.ACPRuntime,
	readiness *app.ProjectReadiness,
	checkRunner *app.TrustedDeliveryUnitCheckRunner,
	cat runtimeTestCatalog,
) domain.Project {
	t.Helper()
	projA, shaA := createBoundTestProject(t, f, "dyn-proj-a")
	setProjectReviewMode(t, f.s, projA.ID, domain.ReviewModeRevmux)

	if rep, err := readiness.Check(t.Context(), projA.ID); err != nil || rep.Ready {
		t.Fatalf("expected unbound projA not ready, got %+v err=%v", rep, err)
	}
	if checkRunner.HasProjectCheck(projA.ID) {
		t.Fatal("expected unbound projA to have no delivery check before refresh")
	}
	if err := readiness.HasResearchCoordinator(projA.ID); err == nil {
		t.Fatal("expected unbound projA to lack research coordinator before refresh")
	}

	bindProjectInStore(t, f.s, makeFullProjectBinding(projA, filepath.Join(projA.RootPath, ".git"), "sha1", cat, true, true, 1))
	snap1, err := runtime.Refresh(t.Context())
	if err != nil || snap1.Generation != 2 {
		t.Fatalf("Refresh(0->1) failed: snap=%+v err=%v", snap1, err)
	}
	if rep, err := readiness.Check(t.Context(), projA.ID); err != nil || !rep.Ready || !rep.Configured.RevmuxConfigured {
		t.Fatalf("expected projA ready with revmux after refresh, got %+v err=%v", rep, err)
	}
	if err := readiness.HasResearchCoordinator(projA.ID); err != nil {
		t.Fatalf("expected projA research coordinator ready after refresh, got %v", err)
	}
	if !checkRunner.HasProjectCheck(projA.ID) {
		t.Fatal("expected projA delivery check enabled after refresh")
	}
	checkoutA := createDetachCheckoutForCheck(t, projA.RootPath, shaA)
	outA, err := checkRunner.RunChecks(t.Context(), app.DeliveryUnitVerifyRequest{
		ProjectID: projA.ID, ProjectRoot: projA.RootPath, Workdir: checkoutA, AssembledRevision: shaA,
	})
	if err != nil || !outA.Passed {
		t.Fatalf("expected projA delivery check to pass after refresh, got %+v err=%v", outA, err)
	}
	return projA
}

func assertDynamicAttachProjectBWhileActiveTurnRuns(
	t *testing.T,
	f *fixture,
	runtime *app.ACPRuntime,
	workspaces *app.RequestWorkspaces,
	cat runtimeTestCatalog,
	reqA string,
	runsB, revmuxRunsB *atomic.Int32,
) {
	t.Helper()
	// Unbound project U keeps a pending review to prove Refresh does NOT run global startup reconciliation.
	projU, _ := createBoundTestProject(t, f, "unbound-proj-u")
	setProjectReviewMode(t, f.s, projU.ID, domain.ReviewModeRevmux)
	reqU, cardU, revU := prepareRequestForManualReviewOnProject(t, f, workspaces, projU)
	queueManualRevmuxReview(t, f.s, reqU, cardU, revU)

	// Attach Project B while Project A is actively mid-turn.
	projB, _ := createBoundTestProject(t, f, "dyn-proj-b")
	setProjectReviewMode(t, f.s, projB.ID, domain.ReviewModeRevmux)
	reqBRev, cardBRev, headBRev := prepareRequestForManualReviewOnProject(t, f, workspaces, projB)
	bindProjectInStore(t, f.s, makeFullProjectBinding(projB, filepath.Join(projB.RootPath, ".git"), "sha1", cat, true, true, 1))
	if _, err := runtime.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh(1->2) failed: %v", err)
	}

	if _, err := workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqBRev, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: headBRev, Verification: "verified dynamic", CardVersions: []string{cardBRev + "@4"},
	}); err != nil {
		t.Fatalf("dynamic project request-review via RequestWorkspaces failed: %v", err)
	}
	_ = decode[domain.Request](t, mustMutateReq(t, f.s, projB.ID, "Dynamic Turn B")).ID
	acpEventually(t, func() bool {
		revs, e := f.s.ListRequestReviews(t.Context(), reqBRev)
		return runsB.Load() >= 1 && e == nil && len(revs) == 1 && revs[0].State == domain.RequestReviewPassed
	})
	if revmuxRunsB.Load() != 1 {
		t.Fatalf("expected 1 revmux run on dynamic projB, got %d", revmuxRunsB.Load())
	}

	turnsA, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqA})
	if err != nil || len(turnsA) != 1 || turnsA[0].Status != "open" || turnsA[0].Phase != "running" {
		t.Fatalf("expected active turn A uninterrupted while projB attached and ran, got %+v err=%v", turnsA, err)
	}
	revsU, err := f.s.ListRequestReviews(t.Context(), reqU)
	if err != nil || len(revsU) != 1 || revsU[0].State != domain.RequestReviewPending {
		t.Fatalf("expected Refresh not to run global startup review reconciliation on unbound projU, got %+v err=%v", revsU, err)
	}
}

// TestACPRuntimeZeroToDynamicAttachAndActiveTurnContinuity proves that starting
// from zero projects and refreshing the shared immutable snapshot dynamically
// activates ACP dispatch, readiness, workspaces/review policies, revmux, and
// delivery checks while an active turn on an already-running project continues
// uninterrupted without RecoverACP or global startup reconciliation.
func TestACPRuntimeZeroToDynamicAttachAndActiveTurnContinuity(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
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

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var runsA, runsB, revmuxRunsB atomic.Int32

	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("sess-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		val, err := f.s.ReadRequest(ctx, store.RequestTarget{Actor: domain.RequestOwner, Action: "show", RequestID: turn.RequestID}, store.RequestQuery{})
		if err != nil {
			return acp.TurnObservation{}, err
		}
		if val.(domain.Request).Goal == "Active Turn A" {
			runsA.Add(1)
			close(enteredA)
			select {
			case <-releaseA:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
			return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "Hold A")
		}
		runsB.Add(1)
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "Hold B")
	}))
	t.Cleanup(app.SetRunRevmuxForTest(func(_ context.Context, _ revmuxrun.Config, _ revmuxrun.RunInput) revmuxrun.RunResult {
		revmuxRunsB.Add(1)
		return revmuxrun.RunResult{
			Outcome: revmuxrun.OutcomePassed, ExitCode: 0, GatePassed: true,
			Sources: &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}}, Findings: []domain.RequestReviewFinding{},
		}
	}))

	startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: runtime, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})

	projA := assertDynamicAttachBeforeAndAfterFirstRefresh(t, f, runtime, readiness, checkRunner, cat)
	reqA := decode[domain.Request](t, mustMutateReq(t, f.s, projA.ID, "Active Turn A")).ID
	waitFenceSignal(t, enteredA, "enteredA")

	assertDynamicAttachProjectBWhileActiveTurnRuns(t, f, runtime, workspaces, cat, reqA, &runsB, &revmuxRunsB)

	close(releaseA)
	acpEventually(t, func() bool {
		turns, e := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqA})
		return e == nil && len(turns) == 1 && turns[0].Status == "closed" && !turns[0].Blocked
	})
	if runsA.Load() != 1 {
		t.Fatalf("expected exactly 1 uninterrupted turn on A, got %d", runsA.Load())
	}
}

func prepareRequestForManualReviewOnProject(t *testing.T, f *fixture, workspaces *app.RequestWorkspaces, proj domain.Project) (reqID, cardID, headRev string) {
	t.Helper()
	reqID = decode[domain.Request](t, mustMutateReq(t, f.s, proj.ID, "Review req "+proj.Name)).ID
	if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "start",
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	verified, err := workspaces.Prepare(t.Context(), reqID, proj.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verified.Binding.WorktreePath, "dyn.txt"), []byte("change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, verified.Binding.WorktreePath, "add", "dyn.txt")
	runGitInDir(t, verified.Binding.WorktreePath, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "commit", "--", "dyn.txt")
	headRev = runGitInDir(t, verified.Binding.WorktreePath, "rev-parse", "HEAD")

	cardRes, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "add-card",
	}, uuid.NewV4().String(), store.RequestInput{Title: "Card"})
	if err != nil {
		t.Fatal(err)
	}
	card := decode[domain.RequestCard](t, cardRes)
	for _, step := range []struct {
		actor string
		in    store.RequestInput
	}{
		{card.ID, store.RequestInput{State: "development", ExpectedVersion: 1}},
		{card.ID, store.RequestInput{State: "review", ExpectedVersion: 2, Revision: headRev}},
		{domain.Coordinator, store.RequestInput{State: "done", ExpectedVersion: 3, Reason: "checked"}},
	} {
		if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqID, Actor: step.actor, CardID: card.ID, Action: "move",
		}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatal(err)
		}
	}
	return reqID, card.ID, headRev
}

func assertRecoveryRejectsRepoSwap(t *testing.T, f *fixture, cat runtimeTestCatalog, projA, projB domain.Project) {
	t.Helper()
	foreignRepo := makePrivateDir(t, t.TempDir(), "foreign")
	initFixtureGitRepo(t, foreignRepo)
	if err := os.RemoveAll(projB.RootPath); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, foreignRepo, "worktree", "add", "-b", "hijack", projB.RootPath)

	resCommon, err := app.ResolveACPConfig(t.Context(), f.s, cat.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resCommon.Config.Projects[projA.ID]; !ok {
		t.Fatal("healthy projA should remain resolved when projB common dir mismatches")
	}
	if _, ok := resCommon.Config.Projects[projB.ID]; ok {
		t.Fatal("projB with mismatched Git common dir must fail closed at recovery")
	}
	if iss := resCommon.BindingIssues[projB.ID]; len(iss) == 0 || iss[0].Code != acp.BindingIssueRepoCommonDirMismatch {
		t.Fatalf("expected common dir mismatch issue for projB, got %+v", iss)
	}

	runGitInDir(t, foreignRepo, "worktree", "remove", "--force", projB.RootPath)
	initSHA256GitRepo(t, projB.RootPath)

	resFmt, err := app.ResolveACPConfig(t.Context(), f.s, cat.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resFmt.Config.Projects[projB.ID]; ok {
		t.Fatal("projB with sha256 instead of bound sha1 must fail closed at recovery")
	}
	if iss := resFmt.BindingIssues[projB.ID]; len(iss) == 0 || iss[0].Code != acp.BindingIssueObjectFormatMismatch {
		t.Fatalf("expected object format mismatch issue for projB, got %+v", iss)
	}
}

func assertPreDispatchBlocksSwappedRepos(
	t *testing.T,
	f *fixture,
	paths local.Paths,
	runtime *app.ACPRuntime,
	workspaces *app.RequestWorkspaces,
	projC, projD domain.Project,
	reqDRev string,
	goalD domain.EpicGoal,
) {
	t.Helper()
	reqC := decode[domain.Request](t, mustMutateReq(t, f.s, projC.ID, "Pre-dispatch swapped repo")).ID
	var adapterCalls, revmuxCalls atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(_ context.Context, _ acp.Turn) (acp.TurnObservation, error) {
		adapterCalls.Add(1)
		return acp.TurnObservation{}, nil
	}))
	t.Cleanup(app.SetRunRevmuxForTest(func(_ context.Context, _ revmuxrun.Config, _ revmuxrun.RunInput) revmuxrun.RunResult {
		revmuxCalls.Add(1)
		return revmuxrun.RunResult{Outcome: revmuxrun.OutcomePassed, GatePassed: true}
	}))
	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: runtime, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	acpEventually(t, func() bool {
		turns, e1 := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqC})
		revs, e2 := f.s.ListRequestReviews(t.Context(), reqDRev)
		gView, e3 := f.s.ReadEpicGoal(t.Context(), projD.ID, goalD.ID)
		return e1 == nil && len(turns) == 1 && turns[0].Status == "closed" && turns[0].Blocked &&
			e2 == nil && len(revs) == 1 && revs[0].State == domain.RequestReviewError &&
			e3 == nil && gView.Research != nil && gView.Research.State == domain.EpicResearchFailed
	})
	stop()
	if adapterCalls.Load() != 0 || revmuxCalls.Load() != 0 {
		t.Fatalf("expected 0 adapter/revmux launches for swapped repos, got adapter=%d revmux=%d", adapterCalls.Load(), revmuxCalls.Load())
	}
}

// TestACPRuntimeRepoIdentityVerificationAtRecoveryAndPreDispatch proves that
// path equality alone is insufficient: swapping Git common dir (linked worktree
// to another repo) or object format (sha1 -> sha256) at the same canonical root
// fails closed at recovery (ResolveACPConfig / Refresh), in readiness, and
// pre-dispatch for ACP turns, revmux reviews, epic research, and delivery checks.
func TestACPRuntimeRepoIdentityVerificationAtRecoveryAndPreDispatch(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	projA, _ := createBoundTestProject(t, f, "repo-ok-a")
	projB, _ := createBoundTestProject(t, f, "repo-swap-b")
	projC, shaC := createBoundTestProject(t, f, "repo-predispatch-c")
	projD, shaD := createBoundTestProject(t, f, "repo-predispatch-rev-d")
	setProjectReviewMode(t, f.s, projC.ID, domain.ReviewModeRevmux)
	setProjectReviewMode(t, f.s, projD.ID, domain.ReviewModeRevmux)

	for _, p := range []domain.Project{projA, projB, projC, projD} {
		bindProjectInStore(t, f.s, makeFullProjectBinding(p, filepath.Join(p.RootPath, ".git"), "sha1", cat, true, true, 1))
	}

	assertRecoveryRejectsRepoSwap(t, f, cat, projA, projB)

	runtime, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, runtime)
	checkRunner := app.NewDeliveryUnitCheckRunnerFromRuntime(f.s, runtime)
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, runtime)
	checkoutC := createDetachCheckoutForCheck(t, projC.RootPath, shaC)

	reqDRev, cardDRev, headDRev := prepareRequestForManualReviewOnProject(t, f, workspaces, projD)
	if _, err := workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqDRev, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: headDRev, Verification: "verified", CardVersions: []string{cardDRev + "@4"},
	}); err != nil {
		t.Fatal(err)
	}
	goalD := enqueueTestResearch(t, f.s, projD, shaD)

	// Tamper with projC and projD in-place AFTER snapshot resolution (same path, same .git path, sha256).
	replaceDirWithSHA256Repo(t, projC.RootPath)
	replaceDirWithSHA256Repo(t, projD.RootPath)

	repC, err := readiness.Check(t.Context(), projC.ID)
	if err != nil || repC.Ready {
		t.Fatalf("expected projC readiness to fail after live object format swap, got %+v err=%v", repC, err)
	}
	rawRepC, _ := json.Marshal(repC)
	if !strings.Contains(string(rawRepC), string(acp.BindingIssueObjectFormatMismatch)) {
		t.Fatalf("expected object format mismatch code in readiness report, got %s", rawRepC)
	}
	if _, err := checkRunner.RunChecks(t.Context(), app.DeliveryUnitVerifyRequest{
		ProjectID: projC.ID, ProjectRoot: projC.RootPath, Workdir: checkoutC, AssembledRevision: shaC,
	}); err == nil {
		t.Fatal("expected delivery check runner to reject projC after live repo identity swap")
	}

	assertPreDispatchBlocksSwappedRepos(t, f, paths, runtime, workspaces, projC, projD, reqDRev, goalD)
}

func assertSharedRepoWorkspaceLockSerialized(t *testing.T, workspaces *app.RequestWorkspaces, rootMain, rootLinked string) {
	t.Helper()
	unlockMain, err := workspaces.LockProject(t.Context(), rootMain)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockMain()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancelWait()
	if _, lockErr := workspaces.LockProject(waitCtx, rootLinked); !errors.Is(lockErr, context.DeadlineExceeded) {
		t.Fatalf("expected linked worktree to contend on shared repo lock, got err=%v", lockErr)
	}
}

func recordAtomicMax(cur int32, maxVal *atomic.Int32) {
	for {
		prev := maxVal.Load()
		if cur <= prev || maxVal.CompareAndSwap(prev, cur) {
			return
		}
	}
}

// TestACPWorkersSharedLinkedWorktreeLimitAndFairness proves that a static
// project and a dynamically bound linked-worktree project sharing one Git
// common dir never exceed the strictest shared limit, interleave fairly without
// starvation, serialize RequestWorkspaces locks on the shared repo, and run
// concurrently with an independent repository.
func TestACPWorkersSharedLinkedWorktreeLimitAndFairness(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	projStatic, _ := createBoundTestProject(t, f, "shared-main")
	linkedPath := filepath.Join(filepath.Dir(projStatic.RootPath), "shared-linked-wt")
	runGitInDir(t, projStatic.RootPath, "worktree", "add", "-b", "linked-branch", linkedPath)
	linkedPath, err = filepath.EvalSymlinks(linkedPath)
	if err != nil {
		t.Fatal(err)
	}
	projLinked := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("shared-linked"), RootPath: ptr(linkedPath)}))
	projIndep, _ := createBoundTestProject(t, f, "indep-repo")

	cat.cfg.Projects = map[string]acp.Project{
		projStatic.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}
	commonDir := filepath.Join(projStatic.RootPath, ".git")
	bindProjectInStore(t, f.s, makeFullProjectBinding(projLinked, commonDir, "sha1", cat, false, false, 2))
	bindProjectInStore(t, f.s, makeFullProjectBinding(projIndep, filepath.Join(projIndep.RootPath, ".git"), "sha1", cat, false, false, 1))

	runtime, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, runtime)
	assertSharedRepoWorkspaceLockSerialized(t, workspaces, projStatic.RootPath, projLinked.RootPath)

	var sharedInFlight, sharedMaxInFlight atomic.Int32
	var indepOverlappedShared atomic.Bool
	var orderMu sync.Mutex
	var sharedOrder []string
	indepEntered := make(chan struct{})
	releaseIndep := make(chan struct{})

	reqProjMap := make(map[string]string)
	for i := range 3 {
		reqProjMap[decode[domain.Request](t, mustMutateReq(t, f.s, projStatic.ID, "S-"+string(rune('1'+i)))).ID] = "S"
		reqProjMap[decode[domain.Request](t, mustMutateReq(t, f.s, projLinked.ID, "L-"+string(rune('1'+i)))).ID] = "L"
	}
	idI := decode[domain.Request](t, mustMutateReq(t, f.s, projIndep.ID, "I-1")).ID
	reqProjMap[idI] = "I"

	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		tag := reqProjMap[turn.RequestID]
		if tag == "I" {
			close(indepEntered)
			select {
			case <-releaseIndep:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
		} else {
			recordAtomicMax(sharedInFlight.Add(1), &sharedMaxInFlight)
			select {
			case <-indepEntered:
				indepOverlappedShared.Store(true)
			default:
			}
			orderMu.Lock()
			sharedOrder = append(sharedOrder, tag)
			orderMu.Unlock()
			time.Sleep(40 * time.Millisecond)
			sharedInFlight.Add(-1)
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "Done "+tag)
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: runtime, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	waitFenceSignal(t, indepEntered, "indepEntered")
	acpEventually(t, func() bool {
		orderMu.Lock()
		n := len(sharedOrder)
		orderMu.Unlock()
		return n == 6
	})
	close(releaseIndep)
	acpEventually(t, func() bool {
		turns, e := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: idI})
		return e == nil && len(turns) == 1 && turns[0].Status == "closed"
	})
	stop()

	if sharedMaxInFlight.Load() != 1 {
		t.Fatalf("shared linked worktree exceeded strictest limit=1: max concurrent=%d", sharedMaxInFlight.Load())
	}
	if !indepOverlappedShared.Load() {
		t.Fatal("independent project did not run concurrently alongside shared-repo projects")
	}
	orderMu.Lock()
	order := append([]string(nil), sharedOrder...)
	orderMu.Unlock()
	if len(order) != 6 || (order[0] == order[1] && order[1] == order[2]) {
		t.Fatalf("shared-repo fairness violated (starvation in first 3 turns): %v", order)
	}
}

func assertGlobalStorageFailureAbortsWorkers(t *testing.T, cat runtimeTestCatalog) {
	t.Helper()
	f2 := setup(t)
	paths2 := local.Paths{DataDir: filepath.Dir(f2.path), TokenFile: filepath.Join(t.TempDir(), "owner2.token")}
	inst2, err := f2.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	projStoreFail, _ := createBoundTestProject(t, f2, "store-fail")
	bindProjectInStore(t, f2.s, makeFullProjectBinding(projStoreFail, filepath.Join(projStoreFail.RootPath, ".git"), "sha1", cat, false, false, 1))
	rt2, err := app.NewACPRuntime(t.Context(), f2.s, paths2, inst2, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	warmReq := decode[domain.Request](t, mustMutateReq(t, f2.s, projStoreFail.ID, "warm successful cycle before DB close")).ID
	entered := make(chan string, 2)
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		entered <- turn.RequestID
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f2.s, turn.RequestID, "warm cycle ok")
	}))
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done2 := make(chan error, 1)
	workers2 := app.ACPWorkers{Runtime: rt2, Database: f2.s, Paths: paths2, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1"}
	go func() { done2 <- workers2.Run(ctx2) }()

	// Wait for an observable completed worker cycle before injecting the storage failure.
	waitTurnEntered(t, entered, warmReq)
	waitRequestTurnClosedUnblocked(t, f2.s, warmReq)
	select {
	case err := <-done2:
		t.Fatalf("ACPWorkers exited prematurely before DB close: %v", err)
	default:
	}

	if err := f2.s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done2:
		if err == nil || !strings.Contains(err.Error(), "database is closed") {
			t.Fatalf("expected SQLite database-closed storage error after DB close, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ACPWorkers did not abort after global SQLite storage failure")
	}
}

func waitIsolatedFailureResults(t *testing.T, s *store.Store, reqGit, reqAdp, reqRev, reqOk string, healthyDone *atomic.Bool) {
	t.Helper()
	acpEventually(t, func() bool {
		tGit, e1 := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqGit})
		tAdp, e2 := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqAdp})
		revs, e3 := s.ListRequestReviews(t.Context(), reqRev)
		tOk, e4 := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqOk})
		return e1 == nil && len(tGit) == 1 && tGit[0].Blocked &&
			e2 == nil && len(tAdp) == 1 && tAdp[0].Blocked &&
			e3 == nil && len(revs) == 1 && revs[0].State == domain.RequestReviewError &&
			e4 == nil && len(tOk) == 1 && tOk[0].Status == "closed" && !tOk[0].Blocked && healthyDone.Load()
	})
}

// TestACPWorkersFailureIsolationVsGlobalAdmissionAndStorageShutdown proves that
// Git, adapter, and review failures on one project stay isolated without
// interrupting independent healthy projects, whereas daemon ownership lock loss
// or SQLite storage failure immediately halts unsafe dispatch globally.
func TestACPWorkersFailureIsolationVsGlobalAdmissionAndStorageShutdown(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	projHealthy, _ := createBoundTestProject(t, f, "iso-healthy")
	projGitFail, _ := createBoundTestProject(t, f, "iso-git-fail")
	projAdapterFail, _ := createBoundTestProject(t, f, "iso-adapter-fail")
	projRevFail, _ := createBoundTestProject(t, f, "iso-rev-fail")
	setProjectReviewMode(t, f.s, projRevFail.ID, domain.ReviewModeRevmux)

	for _, p := range []domain.Project{projHealthy, projGitFail, projAdapterFail, projRevFail} {
		bindProjectInStore(t, f.s, makeFullProjectBinding(p, filepath.Join(p.RootPath, ".git"), "sha1", cat, p.ID == projRevFail.ID, false, 1))
	}

	var admissionErr atomic.Value
	checkAdmission := func() error {
		if v := admissionErr.Load(); v != nil {
			return v.(error)
		}
		return nil
	}
	runtime, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, checkAdmission)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, runtime)

	reqRev, cardRev, headRev := prepareRequestForManualReviewOnProject(t, f, workspaces, projRevFail)
	if _, err := workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqRev, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: headRev, Verification: "verified", CardVersions: []string{cardRev + "@4"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(projGitFail.RootPath, ".git")); err != nil {
		t.Fatal(err)
	}

	reqHealthy := decode[domain.Request](t, mustMutateReq(t, f.s, projHealthy.ID, "Healthy work")).ID
	reqGitFail := decode[domain.Request](t, mustMutateReq(t, f.s, projGitFail.ID, "Git fail work")).ID
	reqAdapterFail := decode[domain.Request](t, mustMutateReq(t, f.s, projAdapterFail.ID, "Adapter fail work")).ID

	var healthyDone atomic.Bool
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.RequestID == reqAdapterFail {
			return acp.TurnObservation{FailureKind: acp.FailureSpawn}, errors.New("synthetic adapter crash")
		}
		if err := turn.BeforePrompt("sess-healthy", acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		time.Sleep(60 * time.Millisecond)
		err := startAndAskCoordinator(ctx, f.s, turn.RequestID, "Healthy ok")
		healthyDone.Store(true)
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, err
	}))
	t.Cleanup(app.SetRunRevmuxForTest(func(_ context.Context, _ revmuxrun.Config, _ revmuxrun.RunInput) revmuxrun.RunResult {
		return revmuxrun.RunResult{Outcome: revmuxrun.OutcomeError, ExitCode: 2, Reason: "synthetic revmux failure"}
	}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	workers := app.ACPWorkers{
		Runtime: runtime, Database: f.s, Paths: paths, OwnerToken: "owner-token", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces, CheckAdmission: checkAdmission,
	}
	go func() { done <- workers.Run(ctx) }()

	waitIsolatedFailureResults(t, f.s, reqGitFail, reqAdapterFail, reqRev, reqHealthy, &healthyDone)
	select {
	case err := <-done:
		t.Fatalf("per-project failures aborted global ACPWorkers: %v", err)
	default:
	}

	// Simulate global daemon ownership lock loss -> Refresh refuses AND ACPWorkers stops immediately.
	errLost := errors.New("daemon ownership lock lost")
	admissionErr.Store(errLost)
	if _, err := runtime.Refresh(t.Context()); !errors.Is(err, errLost) {
		t.Fatalf("expected Refresh to fail on lock loss, got %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errLost) {
			t.Fatalf("expected ACPWorkers to stop with lock loss error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ACPWorkers did not stop after daemon ownership lock loss")
	}
	cancel()

	assertGlobalStorageFailureAbortsWorkers(t, cat)
}

func assertNoTurnEnteredWithin(t *testing.T, entered <-chan string, d time.Duration, msg string) {
	t.Helper()
	select {
	case id := <-entered:
		t.Fatalf("%s: unexpected turn entered for %s", msg, id)
	case <-time.After(d):
	}
}

func waitTurnEntered(t *testing.T, entered <-chan string, wantID string) {
	t.Helper()
	select {
	case id := <-entered:
		if id != wantID {
			t.Fatalf("entered turn for %s, want %s", id, wantID)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for turn %s to enter BeforePrompt", wantID)
	}
}

func waitRequestTurnClosedUnblocked(t *testing.T, s *store.Store, reqID string) {
	t.Helper()
	acpEventually(t, func() bool {
		turns, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqID})
		return err == nil && len(turns) == 1 && turns[0].Status == "closed" && !turns[0].Blocked
	})
}

func enqueueTestResearchWithCommonDir(t *testing.T, s *store.Store, proj domain.Project, commonDir, baseSHA string) domain.EpicGoal {
	t.Helper()
	goalRes, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: proj.ID, Brief: "Research on restored linked worktree",
	})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(goalRes.Body, &goal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), store.EnqueueEpicResearchInput{
		ProjectID: proj.ID, ExpectedVersion: 0, ProjectRoot: proj.RootPath, RepoCommonDir: commonDir, BaseSHA: baseSHA,
		Binding: store.EpicResearchBinding{Mode: "landlock", Fingerprint: strings.Repeat("a", 64)},
	}); err != nil {
		t.Fatal(err)
	}
	return goal
}

// TestACPWorkersRestoredLinkedWorktreeEnforcesSharedLimitAndResumesWithoutRestart
// is a regression test for a static linked-worktree project whose directory was
// temporarily absent during NewACPRuntime and restored before dispatch:
//   - RequestWorkspaces lock keys synchronize on the restored live Git common dir.
//   - No separate slot is granted by path while the main checkout holds the shared
//     Git slot (covering both ACP turns and queued background research).
//   - An independent project still executes in parallel.
//   - Once the main checkout releases its slot, the linked worktree's queued work
//     continues automatically without restarting arteld/ACPWorkers.
func TestACPWorkersRestoredLinkedWorktreeEnforcesSharedLimitAndResumesWithoutRestart(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	mainProj, shaMain := createBoundTestProject(t, f, "restored-common")
	linked := filepath.Join(filepath.Dir(mainProj.RootPath), "restored-linked")
	runGitInDir(t, mainProj.RootPath, "worktree", "add", "-b", "restored-linked", linked)
	linked, err = filepath.EvalSymlinks(linked)
	if err != nil {
		t.Fatal(err)
	}
	secondProj := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("static-linked"), RootPath: ptr(linked)}))
	indepProj, _ := createBoundTestProject(t, f, "restored-indep")

	cat.cfg.Projects = map[string]acp.Project{
		secondProj.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}
	bindProjectInStore(t, f.s, makeFullProjectBinding(mainProj, filepath.Join(mainProj.RootPath, ".git"), "sha1", cat, false, false, 1))
	bindProjectInStore(t, f.s, makeFullProjectBinding(indepProj, filepath.Join(indepProj.RootPath, ".git"), "sha1", cat, false, false, 1))

	// Hide linked worktree during NewACPRuntime so initial snapshot lacks its RepoCommonDir.
	if err = os.Rename(linked, linked+".away"); err != nil {
		t.Fatal(err)
	}
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(linked+".away", linked); err != nil {
		t.Fatal(err)
	}

	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)
	assertSharedRepoWorkspaceLockSerialized(t, workspaces, mainProj.RootPath, linked)

	firstReq := decode[domain.Request](t, mustMutateReq(t, f.s, mainProj.ID, "hold first")).ID
	entered := make(chan string, 4)
	releaseFirst := make(chan struct{})
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		entered <- turn.RequestID
		if turn.RequestID == firstReq {
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "Done")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	waitTurnEntered(t, entered, firstReq)

	// Queue both an ACP request and epic research on restored linked worktree -> both must wait while firstReq holds the shared repo.
	secondReq := decode[domain.Request](t, mustMutateReq(t, f.s, secondProj.ID, "second linked")).ID
	goalLinked := enqueueTestResearchWithCommonDir(t, f.s, secondProj, filepath.Join(mainProj.RootPath, ".git"), shaMain)

	// Independent project still runs concurrently while shared repo is busy.
	indepReq := decode[domain.Request](t, mustMutateReq(t, f.s, indepProj.ID, "independent parallel")).ID
	waitTurnEntered(t, entered, indepReq)
	waitRequestTurnClosedUnblocked(t, f.s, indepReq)

	assertNoTurnEnteredWithin(t, entered, 600*time.Millisecond, "restored linked worktree exceeded shared limit 1")
	gView, err := f.s.ReadEpicGoal(t.Context(), secondProj.ID, goalLinked.ID)
	if err != nil || gView.Research == nil || gView.Research.State != domain.EpicResearchQueued {
		t.Fatalf("expected linked research to stay queued while main checkout holds shared slot, got %+v err=%v", gView.Research, err)
	}

	// Release firstReq -> linked worktree automatically proceeds without restart.
	close(releaseFirst)
	waitRequestTurnClosedUnblocked(t, f.s, firstReq)
	waitTurnEntered(t, entered, secondReq)
	waitRequestTurnClosedUnblocked(t, f.s, secondReq)
}

// TestACPWorkersSwappedStaticRootEnforcesSharedLimitAndResumesWithoutRestart
// proves that when a static project initially resolved as an independent repo
// has its directory replaced on disk by a linked worktree of an active repo,
// live pre-claim Git inspection updates the shared repo group and lock keys so
// no second concurrent slot is granted, and work continues after release.
func TestACPWorkersSwappedStaticRootEnforcesSharedLimitAndResumesWithoutRestart(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	mainProj, _ := createBoundTestProject(t, f, "swap-common")
	secondProj, _ := createBoundTestProject(t, f, "swap-static-orig")
	cat.cfg.Projects = map[string]acp.Project{
		secondProj.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}
	bindProjectInStore(t, f.s, makeFullProjectBinding(mainProj, filepath.Join(mainProj.RootPath, ".git"), "sha1", cat, false, false, 1))

	// Initially secondProj is an independent Git repo in the snapshot.
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)

	firstReq := decode[domain.Request](t, mustMutateReq(t, f.s, mainProj.ID, "hold swap first")).ID
	entered := make(chan string, 2)
	releaseFirst := make(chan struct{})
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		entered <- turn.RequestID
		if turn.RequestID == firstReq {
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "Done")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	waitTurnEntered(t, entered, firstReq)

	// While firstReq is running, replace secondProj.RootPath with a linked worktree of mainProj.
	if err := os.RemoveAll(secondProj.RootPath); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, mainProj.RootPath, "worktree", "add", "-b", "swapped-linked", secondProj.RootPath)
	assertSharedRepoWorkspaceLockSerialized(t, workspaces, mainProj.RootPath, secondProj.RootPath)

	secondReq := decode[domain.Request](t, mustMutateReq(t, f.s, secondProj.ID, "swapped linked req")).ID
	assertNoTurnEnteredWithin(t, entered, 600*time.Millisecond, "swapped static linked worktree exceeded shared limit 1")

	close(releaseFirst)
	waitRequestTurnClosedUnblocked(t, f.s, firstReq)
	waitTurnEntered(t, entered, secondReq)
	waitRequestTurnClosedUnblocked(t, f.s, secondReq)
}

func closeRequestWithSingleCard(ctx context.Context, t *testing.T, s *store.Store, reqID, worktreeDir, summary string) error {
	t.Helper()
	headRev := runGitInDir(t, worktreeDir, "rev-parse", "HEAD")
	if _, err := s.MutateRequest(ctx, store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "start",
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		return err
	}
	cardRes, err := s.MutateRequest(ctx, store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "add-card",
	}, uuid.NewV4().String(), store.RequestInput{Title: "card-" + reqID})
	if err != nil {
		return err
	}
	card := decode[domain.RequestCard](t, cardRes)
	for _, step := range []struct {
		actor string
		input store.RequestInput
	}{
		{actor: card.ID, input: store.RequestInput{State: "development", ExpectedVersion: 1}},
		{actor: card.ID, input: store.RequestInput{State: "review", ExpectedVersion: 2, Revision: headRev}},
		{actor: domain.Coordinator, input: store.RequestInput{State: "done", ExpectedVersion: 3, Reason: "checked"}},
	} {
		if _, err := s.MutateRequest(ctx, store.RequestTarget{
			RequestID: reqID, Actor: step.actor, CardID: card.ID, Action: "move",
		}, uuid.NewV4().String(), step.input); err != nil {
			return err
		}
	}
	_, err = s.MutateRequest(ctx, store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "close",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: headRev, Verification: "verified", Summary: summary,
	})
	return err
}

// TestACPWorkersActiveLinkedReplacedEnforcesSharedLimitAndSeparatesAfterCompletion
// reproduces replacing an active static linked-worktree root with a new
// independent Git repository and calling Refresh while its turn is still
// running: the main checkout sharing the original Git common dir MUST wait
// until the active turn finishes, independent projects stay parallel, the main
// checkout resumes automatically without restart, and once the old request is
// closed a new request on the replaced directory runs independently in parallel
// without permanently merging the historical repository.
func TestACPWorkersActiveLinkedReplacedEnforcesSharedLimitAndSeparatesAfterCompletion(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	mainProj, _ := createBoundTestProject(t, f, "active-replace-common")
	indepProj, _ := createBoundTestProject(t, f, "active-replace-indep")
	linked := filepath.Join(filepath.Dir(mainProj.RootPath), "active-replace-linked")
	runGitInDir(t, mainProj.RootPath, "worktree", "add", "-b", "active-replace-linked", linked)
	secondProj := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("static-active-linked"), RootPath: ptr(linked)}))

	cat.cfg.Projects = map[string]acp.Project{
		secondProj.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}
	bindProjectInStore(t, f.s, makeFullProjectBinding(mainProj, filepath.Join(mainProj.RootPath, ".git"), "sha1", cat, false, false, 1))
	bindProjectInStore(t, f.s, makeFullProjectBinding(indepProj, filepath.Join(indepProj.RootPath, ".git"), "sha1", cat, false, false, 1))

	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	firstReq := decode[domain.Request](t, mustMutateReq(t, f.s, secondProj.ID, "hold active linked")).ID
	entered := make(chan string, 8)
	workDirs := make(chan string, 8)
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	var secondReqID, newLinkedReqID string
	var idsMu sync.Mutex
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		workDirs <- turn.Workspace
		entered <- turn.RequestID
		idsMu.Lock()
		secID := secondReqID
		idsMu.Unlock()
		switch turn.RequestID {
		case firstReq:
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
			// Close firstReq on release so historical completed work does not stay open.
			if err := closeRequestWithSingleCard(ctx, t, f.s, turn.RequestID, turn.Workspace, "done old linked"); err != nil {
				return acp.TurnObservation{}, err
			}
			return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, nil
		case secID:
			select {
			case <-releaseSecond:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
			return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "Done main")
		default:
			return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "Done")
		}
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1",
	})
	defer stop()

	waitTurnEntered(t, entered, firstReq)
	firstDir := <-workDirs
	if full := runGitInDir(t, firstDir, "rev-parse", "--path-format=absolute", "--git-common-dir"); full != filepath.Join(mainProj.RootPath, ".git") {
		t.Fatalf("unexpected first worktree common dir %q", full)
	}

	// Replace active linked directory with a brand-new independent Git repo and refresh snapshot.
	if err := os.Rename(linked, linked+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	initFixtureGitRepo(t, linked)
	if _, err := rt.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Main checkout sharing original Git common dir MUST wait while firstReq still holds it.
	secReq := decode[domain.Request](t, mustMutateReq(t, f.s, mainProj.ID, "second main")).ID
	idsMu.Lock()
	secondReqID = secReq
	idsMu.Unlock()

	// Independent project still runs concurrently while original shared repo is held.
	indepReq := decode[domain.Request](t, mustMutateReq(t, f.s, indepProj.ID, "indep parallel")).ID
	waitTurnEntered(t, entered, indepReq)
	<-workDirs
	waitRequestTurnClosedUnblocked(t, f.s, indepReq)

	assertNoTurnEnteredWithin(t, entered, 800*time.Millisecond, "main checkout exceeded shared limit 1 while replaced linked turn was still running")

	// Release and close firstReq -> main checkout resumes automatically without restart.
	close(releaseFirst)
	waitRequestTurnClosedUnblocked(t, f.s, firstReq)
	waitTurnEntered(t, entered, secReq)
	secDir := <-workDirs
	if full := runGitInDir(t, secDir, "rev-parse", "--path-format=absolute", "--git-common-dir"); full != filepath.Join(mainProj.RootPath, ".git") {
		t.Fatalf("unexpected second worktree common dir %q", full)
	}

	// While secReq holds main/.git, a new request on replaced linked/.git MUST run in parallel
	// (historical completed firstReq must not permanently merge linked/.git with main/.git).
	newLinkedReqID = decode[domain.Request](t, mustMutateReq(t, f.s, secondProj.ID, "new independent linked")).ID
	waitTurnEntered(t, entered, newLinkedReqID)
	newLinkedDir := <-workDirs
	if full := runGitInDir(t, newLinkedDir, "rev-parse", "--path-format=absolute", "--git-common-dir"); full != filepath.Join(linked, ".git") {
		t.Fatalf("unexpected replaced linked worktree common dir %q", full)
	}
	waitRequestTurnClosedUnblocked(t, f.s, newLinkedReqID)

	close(releaseSecond)
	waitRequestTurnClosedUnblocked(t, f.s, secReq)
}

func TestACPRuntimeUnloadedSnapshotLeavesServicedMapsNilForStartupReconciliation(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: filepath.Join(base, "owner.token")}

	unloaded, err := app.NewACPRuntime(t.Context(), st, paths, instance, false, acp.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	unloadedSnap := unloaded.Snapshot()
	if unloadedSnap.ServicedReviews != nil || unloadedSnap.ServicedCoordinators != nil {
		t.Fatalf("expected nil serviced maps when acpLoaded=false (so startup reconciliation reports acp_not_configured), got reviews=%#v coords=%#v",
			unloadedSnap.ServicedReviews, unloadedSnap.ServicedCoordinators)
	}

	loadedEmpty, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, acp.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	loadedSnap := loadedEmpty.Snapshot()
	if loadedSnap.ServicedReviews == nil || loadedSnap.ServicedCoordinators == nil {
		t.Fatalf("expected non-nil serviced maps when acpLoaded=true (so unconfigured projects report coordinator_profile_not_configured), got reviews=%#v coords=%#v",
			loadedSnap.ServicedReviews, loadedSnap.ServicedCoordinators)
	}
}

func assertRefreshAfterCommitBoundsAndAdmission(t *testing.T, rt *app.ACPRuntime, admissionErr *atomic.Pointer[error]) {
	t.Helper()
	release := app.HoldACPRuntimeRefreshLockForTest(rt)
	shortCtx, cancelShort := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancelShort()
	if _, err := rt.Refresh(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		release()
		t.Fatalf("expected Refresh to honor ctx deadline while waiting on refresh lock, got %v", err)
	}
	canceledCtx, cancelReq := context.WithCancel(t.Context())
	cancelReq()
	_, err := rt.RefreshAfterCommit(canceledCtx, 40*time.Millisecond)
	release()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "timeout" {
		t.Fatalf("expected domain timeout error from RefreshAfterCommit while lock held, got %v", err)
	}

	genBefore := rt.Snapshot().Generation
	lost := errors.New("owner lock lost")
	admissionErr.Store(&lost)
	_, err = rt.RefreshAfterCommit(t.Context(), time.Second)
	admissionErr.Store(nil)
	if !errors.As(err, &domErr) || domErr.Code != "daemon_unavailable" {
		t.Fatalf("expected daemon_unavailable from RefreshAfterCommit on lock loss, got %v", err)
	}
	if rt.Snapshot().Generation != genBefore {
		t.Fatalf("RefreshAfterCommit published snapshot after admission loss: gen %d -> %d", genBefore, rt.Snapshot().Generation)
	}
}

// TestACPRuntimeArchiveRestartUnarchiveAndPostCommitRefresh proves that after
// archiving a bound project and restarting the daemon runtime, unarchiving via
// EditProject (PATCH archived=false) refreshes ACPRuntime even if the caller's
// HTTP context is canceled immediately after SQLite commit, restoring readiness
// and live worker dispatch with the original durable binding without restart,
// RecoverACP, or re-attach; and verifies RefreshAfterCommit's bounded wait and
// daemon admission lock checks for reuse by project attachment.
func TestACPRuntimeArchiveRestartUnarchiveAndPostCommitRefresh(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	proj, _ := createBoundTestProject(t, f, "archive-unarchive-bound")
	bindProjectInStore(t, f.s, makeFullProjectBinding(proj, filepath.Join(proj.RootPath, ".git"), "sha1", cat, false, false, 1))

	// Archive the bound project before simulated daemon restart.
	archivedTrue := true
	if _, err := app.New(f.s).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+proj.ID, app.Command{
		Action: app.EditProject, ProjectID: proj.ID, Archived: &archivedTrue, ExpectedVersion: proj.Version,
	}); err != nil {
		t.Fatalf("archive project: %v", err)
	}

	// Simulate daemon restart: NewACPRuntime skips archived project so it is absent from runtime.
	var admissionErr atomic.Pointer[error]
	checkAdmission := func() error {
		if p := admissionErr.Load(); p != nil {
			return *p
		}
		return nil
	}
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, checkAdmission)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(f.s, paths, instance, rt)
	if _, ok := rt.Snapshot().Resolved.Config.Projects[proj.ID]; ok {
		t.Fatalf("archived project %s unexpectedly present in restarted runtime snapshot", proj.ID)
	}

	entered := make(chan string, 4)
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		entered <- turn.RequestID
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "unarchived ok")
	}))
	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1",
	})
	defer stop()

	// Unarchive via Service.Execute while simulating HTTP cancellation strictly after SQLite commit.
	svc := app.NewWithRuntime(f.s, rt)
	reqCtx, cancelReq := context.WithCancel(t.Context())
	app.SetServiceAfterCommitHookForTest(svc, func(context.Context) error {
		cancelReq()
		return nil
	})
	archivedFalse := false
	unarchiveKey := uuid.NewV4().String()
	res, err := svc.Execute(reqCtx, unarchiveKey, "PATCH", "/v1/projects/"+proj.ID, app.Command{
		Action: app.EditProject, ProjectID: proj.ID, Archived: &archivedFalse, ExpectedVersion: proj.Version + 1,
	})
	if err != nil {
		t.Fatalf("unarchive with post-commit canceled ctx failed: %v", err)
	}
	// Replay with identical Idempotency-Key (lost HTTP response recovery) succeeds cleanly.
	app.SetServiceAfterCommitHookForTest(svc, nil)
	replayRes, err := svc.Execute(t.Context(), unarchiveKey, "PATCH", "/v1/projects/"+proj.ID, app.Command{
		Action: app.EditProject, ProjectID: proj.ID, Archived: &archivedFalse, ExpectedVersion: proj.Version + 1,
	})
	if err != nil || string(replayRes.Body) != string(res.Body) {
		t.Fatalf("idempotent unarchive replay mismatch: err=%v body=%s want=%s", err, string(replayRes.Body), string(res.Body))
	}

	// Stored durable binding is immediately restored in runtime and readiness without restart or re-attach.
	if _, ok := rt.Snapshot().Resolved.BoundProjects[proj.ID]; !ok {
		t.Fatalf("expected restored durable binding for %s in runtime snapshot after unarchive", proj.ID)
	}
	rep, err := readiness.Check(t.Context(), proj.ID)
	if err != nil || !rep.Ready || !rep.Configured.ACPProjectConfigured {
		t.Fatalf("expected unarchived project ready without restart, got rep=%+v err=%v", rep, err)
	}

	// Live ACPWorkers dispatches new work on the unarchived project without restart.
	reqID := decode[domain.Request](t, mustMutateReq(t, f.s, proj.ID, "work after unarchive")).ID
	waitTurnEntered(t, entered, reqID)
	waitRequestTurnClosedUnblocked(t, f.s, reqID)

	// Re-archiving via PATCH removes the project from runtime without restart.
	if _, err := svc.Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+proj.ID, app.Command{
		Action: app.EditProject, ProjectID: proj.ID, Archived: &archivedTrue, ExpectedVersion: proj.Version + 2,
	}); err != nil {
		t.Fatalf("re-archive project: %v", err)
	}
	if _, ok := rt.Snapshot().Resolved.Config.Projects[proj.ID]; ok {
		t.Fatalf("re-archived project %s still present in runtime snapshot", proj.ID)
	}

	assertRefreshAfterCommitBoundsAndAdmission(t, rt, &admissionErr)
}

func makeResearchEnabledRuntimeCatalog(t *testing.T) (runtimeTestCatalog, acp.ResearchConfig, acp.ResearchConfig) {
	t.Helper()
	cat := makeRuntimeTestCatalog(t)
	resBase := makePrivateDir(t, t.TempDir(), "res-profiles")
	nativeHome := makePrivateDir(t, resBase, "native-home")
	policyFile := filepath.Join(nativeHome, "policy.json")
	if err := local.WritePrivateFile(policyFile, []byte(`{"sandbox":"read-only"}`), false); err != nil {
		t.Fatal(err)
	}
	nativeRes := acp.ResearchConfig{
		Mode:           acp.ResearchNative,
		TrustedAdapter: true,
		Profile: &acp.Profile{
			Command: []string{cat.coord.Command[0]},
			Home:    nativeHome,
			Model:   "gpt-5.4",
		},
		SandboxOption: &acp.Option{ID: "sandbox", Value: "read-only"},
		PolicyFile:    policyFile,
	}
	landlockRes := acp.ResearchConfig{Mode: acp.ResearchLandlock}
	// Landlock coordinator must reside in an allowed system path (/usr/bin/true).
	cat.coord.Command = []string{"/usr/bin/true"}
	cat.cfg.Profiles["coord"] = cat.coord
	cat.cfg.ResearchProfiles = map[string]acp.ResearchConfig{
		"res-native":   nativeRes,
		"res-landlock": landlockRes,
	}
	return cat, nativeRes, landlockRes
}

func enqueueBoundResearchForTest(t *testing.T, s *store.Store, readiness *app.ProjectReadiness, proj domain.Project, sha string) domain.EpicGoal {
	t.Helper()
	binding, err := readiness.ResearchBinding(proj.ID, proj.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: filepath.Join(proj.RootPath, ".git"), WorktreesRoot: s.DataDir() + ".worktrees"})
	if err != nil {
		t.Fatalf("ResearchBinding(%s): %v", proj.Name, err)
	}
	goalRes, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: proj.ID, Brief: "Optional research for " + proj.Name,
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
		RepoCommonDir: filepath.Join(proj.RootPath, ".git"), BaseSHA: sha, Binding: binding,
	}); err != nil {
		t.Fatal(err)
	}
	return goal
}

type bindingTimeoutAndResearchFixture struct {
	f                                  *fixture
	paths                              local.Paths
	rt                                 *app.ACPRuntime
	readiness                          *app.ProjectReadiness
	workspaces                         *app.RequestWorkspaces
	projHealthy, projTimeout           domain.Project
	projStale, projNative              domain.Project
	projLandlock                       domain.Project
	shaNative, shaLandlock             string
	supervisionErr, isolationErr       atomic.Pointer[error]
	nativeResearchRan, badAdapterCalls atomic.Int32
}

func setupBindingTimeoutAndResearchFixture(t *testing.T) *bindingTimeoutAndResearchFixture {
	t.Helper()
	f := setup(t)
	cat, nativeRes, landlockRes := makeResearchEnabledRuntimeCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	fx := &bindingTimeoutAndResearchFixture{f: f, paths: paths}
	fx.projHealthy, _ = createBoundTestProject(t, f, "neighbor-healthy")
	fx.projTimeout, _ = createBoundTestProject(t, f, "binding-timeout")
	fx.projStale, _ = createBoundTestProject(t, f, "stale-root-toctou")
	fx.projNative, fx.shaNative = createBoundTestProject(t, f, "research-native")
	fx.projLandlock, fx.shaLandlock = createBoundTestProject(t, f, "research-landlock")

	for _, p := range []domain.Project{fx.projHealthy, fx.projTimeout, fx.projStale} {
		bindProjectInStore(t, f.s, makeFullProjectBinding(p, filepath.Join(p.RootPath, ".git"), "sha1", cat, false, false, 1))
	}
	bNative := makeFullProjectBinding(fx.projNative, filepath.Join(fx.projNative.RootPath, ".git"), "sha1", cat, false, false, 1)
	bNative.Research = &domain.ProfileRef{Name: "res-native", Version: nativeRes.Version()}
	bindProjectInStore(t, f.s, bNative)

	bLandlock := makeFullProjectBinding(fx.projLandlock, filepath.Join(fx.projLandlock.RootPath, ".git"), "sha1", cat, false, false, 1)
	bLandlock.Research = &domain.ProfileRef{Name: "res-landlock", Version: landlockRes.Version()}
	bindProjectInStore(t, f.s, bLandlock)

	fx.rt, err = app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	fx.readiness = app.NewProjectReadinessWithRuntime(f.s, paths, instance, fx.rt)
	fx.workspaces = app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, fx.rt)

	installBindingTimeoutAndResearchHooks(t, fx)
	return fx
}

func installBindingTimeoutAndResearchHooks(t *testing.T, fx *bindingTimeoutAndResearchFixture) {
	t.Helper()
	t.Cleanup(app.SetTurnBindingLookupCtxHookForTest(func(ctx context.Context, projectID string) (context.Context, context.CancelFunc) {
		if projectID == fx.projTimeout.ID {
			return context.WithDeadline(ctx, time.Now().Add(-time.Second))
		}
		return ctx, func() {}
	}))
	supFail := acp.ErrResearchSupervisionUnavailable
	isoFail := acp.ErrIsolationUnavailable
	fx.supervisionErr.Store(&supFail)
	fx.isolationErr.Store(&isoFail)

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
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.Mode == acp.ResearchNative {
			fx.nativeResearchRan.Add(1)
		}
		return acp.ResearchTurnResult{Observation: acp.TurnObservation{FailureKind: acp.FailureRPCError}}, errors.New("synthetic research stop")
	}))
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		val, err := fx.f.s.ReadRequest(ctx, store.RequestTarget{Actor: domain.RequestOwner, Action: "show", RequestID: turn.RequestID}, store.RequestQuery{})
		if err != nil {
			return acp.TurnObservation{}, err
		}
		if pid := val.(domain.Request).ProjectID; pid == fx.projTimeout.ID || pid == fx.projStale.ID {
			fx.badAdapterCalls.Add(1)
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, fx.f.s, turn.RequestID, "ok")
	}))
}

func turnClosedWithFailureKind(s *store.Store, ctx context.Context, reqID, wantKind string) bool {
	turns, err := s.ListACPTurns(ctx, store.ACPTurnFilter{RequestID: reqID})
	return err == nil && len(turns) == 1 && turns[0].Status == "closed" && turns[0].FailureKind != nil && *turns[0].FailureKind == wantKind
}

func researchFailedWithReason(s *store.Store, ctx context.Context, projID, goalID, wantReason string) bool {
	view, err := s.ReadEpicGoal(ctx, projID, goalID)
	return err == nil && view.Research != nil && view.Research.State == domain.EpicResearchFailed && view.Research.ReasonCode == wantReason
}

// TestACPWorkersBindingReadTimeoutStaleBindingAndOptionalResearchIsolation verifies:
//   - DeadlineExceeded while reading ProjectACPBinding on one project fails only
//     that turn locally with FailureTimeout without stopping healthy neighbors.
//   - A stale durable binding (project root changed or archived without refresh)
//     does not consume a turn or launch an adapter.
//   - Research supervision is required for BOTH Native and Landlock modes, Landlock
//     isolation is required ONLY for Landlock mode, and optional research failure
//     never blocks ordinary ACP work on the same or neighboring projects.
func TestACPWorkersBindingReadTimeoutStaleBindingAndOptionalResearchIsolation(t *testing.T) {
	fx := setupBindingTimeoutAndResearchFixture(t)
	s := fx.f.s

	reqTimeout := decode[domain.Request](t, mustMutateReq(t, s, fx.projTimeout.ID, "Timeout binding read")).ID
	reqStale := decode[domain.Request](t, mustMutateReq(t, s, fx.projStale.ID, "Stale binding")).ID
	altRoot := makePrivateDir(t, t.TempDir(), "stale-moved-root")
	// Mutate projStale's root_path via manual Service WITHOUT refreshing rt to reproduce TOCTOU stale binding.
	if _, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+fx.projStale.ID, app.Command{
		Action: app.EditProject, ProjectID: fx.projStale.ID, RootPath: &altRoot, ExpectedVersion: fx.projStale.Version,
	}); err != nil {
		t.Fatalf("mutate stale root_path: %v", err)
	}

	reqHealthy := decode[domain.Request](t, mustMutateReq(t, s, fx.projHealthy.ID, "Live neighbor")).ID
	reqNativeOrd := decode[domain.Request](t, mustMutateReq(t, s, fx.projNative.ID, "Ordinary work despite failed research")).ID
	goalNativeSup := enqueueBoundResearchForTest(t, s, fx.readiness, fx.projNative, fx.shaNative)
	goalLandlockSup := enqueueBoundResearchForTest(t, s, fx.readiness, fx.projLandlock, fx.shaLandlock)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	workers := app.ACPWorkers{
		Runtime: fx.rt, Database: s, Paths: fx.paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: fx.workspaces,
	}
	go func() { done <- workers.Run(ctx) }()

	acpEventually(t, func() bool {
		return turnClosedWithFailureKind(s, t.Context(), reqTimeout, acp.FailureTimeout) &&

			researchFailedWithReason(s, t.Context(), fx.projNative.ID, goalNativeSup.ID, "isolation_unavailable") &&
			researchFailedWithReason(s, t.Context(), fx.projLandlock.ID, goalLandlockSup.ID, "isolation_unavailable")
	})
	waitRequestTurnClosedUnblocked(t, s, reqHealthy)
	waitRequestTurnClosedUnblocked(t, s, reqNativeOrd)
	select {
	case err := <-done:
		t.Fatalf("binding timeout or research failure unexpectedly stopped ACPWorkers: %v", err)
	default:
	}
	if turns, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqStale}); err != nil || len(turns) != 0 {
		t.Fatalf("issued a turn after root changed: %v %v", turns, err)
	}
	if fx.badAdapterCalls.Load() != 0 || fx.nativeResearchRan.Load() != 0 {
		t.Fatalf("unexpected launches: adapter=%d nativeResearch=%d", fx.badAdapterCalls.Load(), fx.nativeResearchRan.Load())
	}

	// Enable supervision while keeping Landlock unavailable: Landlock still fails, Native proceeds.
	fx.supervisionErr.Store(nil)
	goalNativeOK := enqueueBoundResearchForTest(t, s, fx.readiness, fx.projNative, fx.shaNative)
	goalLandlockFail := enqueueBoundResearchForTest(t, s, fx.readiness, fx.projLandlock, fx.shaLandlock)
	acpEventually(t, func() bool {
		return researchFailedWithReason(s, t.Context(), fx.projNative.ID, goalNativeOK.ID, "research_execution_failed") &&
			researchFailedWithReason(s, t.Context(), fx.projLandlock.ID, goalLandlockFail.ID, "isolation_unavailable")
	})
	if fx.nativeResearchRan.Load() != 1 {
		t.Fatalf("expected Native research to run when supervision is available even without Landlock, got %d", fx.nativeResearchRan.Load())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("ACPWorkers.Run exited with error on clean shutdown: %v", err)
	}
}

func setProjectArchivedAndRefresh(t *testing.T, s *store.Store, rt *app.ACPRuntime, projectID string, archived bool, expectedVersion int64) {
	t.Helper()
	if _, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+projectID, app.Command{
		Action: app.EditProject, ProjectID: projectID, Archived: &archived, ExpectedVersion: expectedVersion,
	}); err != nil {
		t.Fatalf("PATCH archived=%v: %v", archived, err)
	}
	if _, err := rt.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh after archived=%v: %v", archived, err)
	}
}

// TestACPWorkersSlotResumesWhenSuperviseSkipsIntermediateAbsentSnapshot reproduces
// the exact slot-vs-supervisor race: a project's slot observes an intermediate
// snapshot where the project is absent (e.g. archived), while supervise is delayed
// until after a second refresh restores the project and skips the intermediate
// snapshot. The slot must remain live and resume real dispatch without double
// execution, while enforcing both per-project and shared-Git-repo concurrency
// limits during an active turn.
func TestACPWorkersSlotResumesWhenSuperviseSkipsIntermediateAbsentSnapshot(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	projP, _ := createBoundTestProject(t, f, "slot-race-main")
	linkedPath := filepath.Join(filepath.Dir(projP.RootPath), "slot-race-linked")
	runGitInDir(t, projP.RootPath, "worktree", "add", "-b", "slot-race-linked", linkedPath)
	linkedPath, err = filepath.EvalSymlinks(linkedPath)
	if err != nil {
		t.Fatal(err)
	}
	projL := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("slot-race-linked"), RootPath: ptr(linkedPath)}))
	commonDir := filepath.Join(projP.RootPath, ".git")
	bindProjectInStore(t, f.s, makeFullProjectBinding(projP, commonDir, "sha1", cat, false, false, 1))
	bindProjectInStore(t, f.s, makeFullProjectBinding(projL, commonDir, "sha1", cat, false, false, 1))

	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)

	initialSynced := make(chan struct{})
	superviseBlocked := make(chan struct{})
	releaseSupervise := make(chan struct{})
	slotSawMissing := make(chan struct{})
	var syncCalls atomic.Int32
	var missingOnce sync.Once
	t.Cleanup(app.SetPoolSuperviseSyncHookForTest(func(ctx context.Context) {
		switch syncCalls.Add(1) {
		case 1:
			close(initialSynced)
		case 2:
			close(superviseBlocked)
			select {
			case <-releaseSupervise:
			case <-ctx.Done():
			}
		}
	}, func(projectID string) {
		if projectID == projP.ID {
			missingOnce.Do(func() { close(slotSawMissing) })
		}
	}))

	entered := make(chan string, 8)
	firstTurnInBarrier := make(chan string, 1)
	releaseP1 := make(chan struct{})
	var inFlight, maxInFlight atomic.Int32
	var runsMu sync.Mutex
	runs := make(map[string]int)
	var blockFirstTurn atomic.Bool
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		recordAtomicMax(inFlight.Add(1), &maxInFlight)
		defer inFlight.Add(-1)
		runsMu.Lock()
		runs[turn.RequestID]++
		runsMu.Unlock()
		entered <- turn.RequestID
		if blockFirstTurn.CompareAndSwap(true, false) {
			firstTurnInBarrier <- turn.RequestID
			select {
			case <-releaseP1:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ok")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	waitFenceSignal(t, initialSynced, "initial supervise sync")

	// 1. Snapshot gen 2 removes projP; supervise blocks before reading it while projP's slot observes it absent.
	setProjectArchivedAndRefresh(t, f.s, rt, projP.ID, true, projP.Version)
	waitFenceSignal(t, superviseBlocked, "supervise blocked before sync")
	waitFenceSignal(t, slotSawMissing, "slot observed intermediate absent snapshot")

	// 2. Snapshot gen 3 restores projP BEFORE supervise resumes, so supervise skips gen 2 completely.
	setProjectArchivedAndRefresh(t, f.s, rt, projP.ID, false, projP.Version+1)
	close(releaseSupervise)

	// 3. Arm the first-turn barrier BEFORE publishing P1 so P1 cannot finish
	// before entering the barrier, then wait for P1 inside the barrier.
	blockFirstTurn.Store(true)
	reqP1 := decode[domain.Request](t, mustMutateReq(t, f.s, projP.ID, "Resumed P1")).ID
	waitTurnEntered(t, entered, reqP1)
	waitTurnEntered(t, firstTurnInBarrier, reqP1)

	reqP2 := decode[domain.Request](t, mustMutateReq(t, f.s, projP.ID, "Queued P2")).ID
	reqL1 := decode[domain.Request](t, mustMutateReq(t, f.s, projL.ID, "Shared Repo L1")).ID

	// Rapid archive+restore refresh while reqP1 is actively running must not cause double dispatch or exceed limits.
	setProjectArchivedAndRefresh(t, f.s, rt, projP.ID, true, projP.Version+2)
	setProjectArchivedAndRefresh(t, f.s, rt, projP.ID, false, projP.Version+3)
	assertNoTurnEnteredWithin(t, entered, 500*time.Millisecond, "exceeded project or shared Git repo limit during active turn")

	close(releaseP1)
	waitRequestTurnClosedUnblocked(t, f.s, reqP1)
	waitRequestTurnClosedUnblocked(t, f.s, reqP2)
	waitRequestTurnClosedUnblocked(t, f.s, reqL1)
	stop()

	if maxInFlight.Load() != 1 {
		t.Fatalf("expected max concurrent turns across project and shared Git repo == 1, got %d", maxInFlight.Load())
	}
	runsMu.Lock()
	defer runsMu.Unlock()
	for _, id := range []string{reqP1, reqP2, reqL1} {
		if runs[id] != 1 {
			t.Fatalf("expected exactly 1 execution for %s, got %d (runs=%v)", id, runs[id], runs)
		}
	}
}

func assertHungNeighborSnapshotIsolated(t *testing.T, snap *app.ACPRuntimeSnapshot, healthyID, activeID string, hungBoundIDs []string) {
	t.Helper()
	if _, ok := snap.Resolved.Config.Projects[healthyID]; !ok {
		t.Fatalf("healthy project %s missing from published snapshot despite isolated hung neighbors", healthyID)
	}
	if _, ok := snap.Resolved.Config.Projects[activeID]; !ok {
		t.Fatalf("active project %s missing from published snapshot", activeID)
	}
	for _, hungID := range hungBoundIDs {
		if _, ok := snap.Resolved.Config.Projects[hungID]; ok {
			t.Fatalf("hung bound project %s unexpectedly active in snapshot", hungID)
		}
		if iss := snap.Resolved.BindingIssues[hungID]; len(iss) == 0 || iss[0].Code != acp.BindingIssueRepoIdentityUnavailable {
			t.Fatalf("expected repo identity unavailable issue for hung project %s, got %+v", hungID, iss)
		}
	}
}

func assertBindingRecovery(t *testing.T, snap *app.ACPRuntimeSnapshot, healthy, replaced string) {
	t.Helper()
	if _, ok := snap.Resolved.BoundProjects[healthy]; !ok {
		t.Fatal("resumed without a verified binding")
	}

	if _, ok := snap.Resolved.Config.Projects[replaced]; ok {
		t.Fatal("restored a binding whose Git identity changed during the outage")
	}
}

func assertOwnershipLossStopsWorkers(t *testing.T, rt *app.ACPRuntime, admissionErr *atomic.Pointer[error], done <-chan error) {
	t.Helper()
	errLost := errors.New("ownership lost")
	admissionErr.Store(&errLost)
	if _, err := rt.Refresh(t.Context()); !errors.Is(err, errLost) {
		t.Fatalf("expected Refresh error on ownership loss, got %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errLost) {
			t.Fatalf("expected ACPWorkers to stop with ownership loss, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ACPWorkers did not stop after ownership loss")
	}
}

func TestACPRuntimeHungGitNeighborsIsolatedWithinRefreshDeadline(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	projActive, _ := createBoundTestProject(t, f, "hung-active")
	projHealthy, _ := createBoundTestProject(t, f, "hung-healthy")
	hungRoots := make(map[string]bool)
	hungBoundIDs := make([]string, 0, 4)
	for i := range 4 {
		p, _ := createBoundTestProject(t, f, "hung-bound-"+string(rune('a'+i)))
		bindProjectInStore(t, f.s, makeFullProjectBinding(p, filepath.Join(p.RootPath, ".git"), "sha1", cat, false, false, 1))
		hungRoots[p.RootPath] = true
		hungBoundIDs = append(hungBoundIDs, p.ID)
	}
	cat.cfg.Projects = make(map[string]acp.Project, 2)
	for i := range 2 {
		p, _ := createBoundTestProject(t, f, "hung-static-"+string(rune('a'+i)))
		cat.cfg.Projects[p.ID] = acp.Project{Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1}
		hungRoots[p.RootPath] = true
	}
	bindProjectInStore(t, f.s, makeFullProjectBinding(projActive, filepath.Join(projActive.RootPath, ".git"), "sha1", cat, false, false, 1))

	var recoverGit atomic.Bool
	var admissionErr atomic.Pointer[error]
	checkAdmission := func() error {
		if p := admissionErr.Load(); p != nil {
			return *p
		}
		return nil
	}
	// Start cleanly before injecting hangs so projActive begins an active turn.
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, checkAdmission)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)

	entered := make(chan string, 4)
	releaseActive := make(chan struct{})
	var blockFirst atomic.Bool
	blockFirst.Store(true)
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		entered <- turn.RequestID
		if blockFirst.CompareAndSwap(true, false) {
			select {
			case <-releaseActive:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ok")
	}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	workers := app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces, CheckAdmission: checkAdmission,
	}
	go func() { done <- workers.Run(ctx) }()

	reqActive := decode[domain.Request](t, mustMutateReq(t, f.s, projActive.ID, "Active turn during hung refresh")).ID
	waitTurnEntered(t, entered, reqActive)

	mismatchedRoot := rt.Snapshot().ProjectRoots[hungBoundIDs[1]]
	// Now hang ALL 6 neighbor Git repositories (4 bound + 2 static) until their per-inspection context expires,
	// bind projHealthy, and call RefreshAfterCommit with a 450ms deadline (strictly shorter than 6 * 200ms).
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == mismatchedRoot && recoverGit.Load() {
			return worktree.RepoIdentity{CommonDir: filepath.Join(root, "replacement.git"), ObjectFormat: "sha1"}, nil
		}
		if hungRoots[root] && !recoverGit.Load() {
			<-ctx.Done()
			return worktree.RepoIdentity{}, ctx.Err()
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 200*time.Millisecond))

	bindProjectInStore(t, f.s, makeFullProjectBinding(projHealthy, filepath.Join(projHealthy.RootPath, ".git"), "sha1", cat, false, false, 1))
	snap, err := rt.RefreshAfterCommit(t.Context(), 450*time.Millisecond)
	if err != nil {
		t.Fatalf("RefreshAfterCommit failed when 6 neighbors hung: %v", err)
	}
	assertHungNeighborSnapshotIsolated(t, snap, projHealthy.ID, projActive.ID, hungBoundIDs)

	// Healthy newly published project dispatches while projActive's turn continues uninterrupted.
	reqHealthy := decode[domain.Request](t, mustMutateReq(t, f.s, projHealthy.ID, "Healthy dispatch during hung neighbors")).ID
	waitTurnEntered(t, entered, reqHealthy)
	waitRequestTurnClosedUnblocked(t, f.s, reqHealthy)

	// A transiently excluded project must resume on its own. No new
	// attach, manual refresh or global recovery should be necessary.
	queued := decode[domain.Request](t, mustMutateReq(t, f.s, hungBoundIDs[0], "Resume after Git recovers")).ID
	recoverGit.Store(true)
	waitTurnEntered(t, entered, queued)
	waitRequestTurnClosedUnblocked(t, f.s, queued)
	assertBindingRecovery(t, rt.Snapshot(), hungBoundIDs[0], hungBoundIDs[1])

	turnsActive, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqActive})
	if err != nil || len(turnsActive) != 1 || turnsActive[0].Status != "open" || turnsActive[0].Phase != "running" {
		t.Fatalf("active turn was interrupted during hung neighbor refresh: %+v err=%v", turnsActive, err)
	}
	close(releaseActive)
	waitRequestTurnClosedUnblocked(t, f.s, reqActive)

	assertOwnershipLossStopsWorkers(t, rt, &admissionErr, done)
	cancel()
}

func TestACPWorkersRefreshBetweenInspectAndClaimEnforcesSharedLimit(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	mainProj, _ := createBoundTestProject(t, f, "claim-refresh-main")
	linkedPath := filepath.Join(filepath.Dir(mainProj.RootPath), "claim-refresh-linked")
	runGitInDir(t, mainProj.RootPath, "worktree", "add", "-b", "claim-refresh-linked", linkedPath)
	linkedPath, err = filepath.EvalSymlinks(linkedPath)
	if err != nil {
		t.Fatal(err)
	}
	linkedProj := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("claim-refresh-linked"), RootPath: ptr(linkedPath)}))
	cat.cfg.Projects = map[string]acp.Project{
		linkedProj.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}
	bindProjectInStore(t, f.s, makeFullProjectBinding(mainProj, filepath.Join(mainProj.RootPath, ".git"), "sha1", cat, false, false, 1))

	// Hide linkedPath during NewACPRuntime so snapshot has no repoDir for linkedProj.
	if err := os.Rename(linkedPath, linkedPath+".away"); err != nil {
		t.Fatal(err)
	}
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(linkedPath+".away", linkedPath); err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)

	var failLinkedRefresh atomic.Bool
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == linkedPath && failLinkedRefresh.Load() {
			return worktree.RepoIdentity{}, errors.New("transient inspect miss during concurrent refresh")
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second))

	refreshInjected := make(chan struct{})
	var refreshOnce sync.Once
	t.Cleanup(app.SetPoolBeforeClaimAfterInspectHookForTest(func(ctx context.Context, projectID string) {
		if projectID == linkedProj.ID {
			refreshOnce.Do(func() {
				failLinkedRefresh.Store(true)
				_, _ = rt.Refresh(ctx)
				failLinkedRefresh.Store(false)
				close(refreshInjected)
			})
		}
	}))

	entered := make(chan string, 4)
	releaseMain := make(chan struct{})
	var inFlight, maxInFlight atomic.Int32
	var blockFirst atomic.Bool
	blockFirst.Store(true)
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		recordAtomicMax(inFlight.Add(1), &maxInFlight)
		defer inFlight.Add(-1)
		entered <- turn.RequestID
		if blockFirst.CompareAndSwap(true, false) {
			select {
			case <-releaseMain:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ok")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	// Main checkout holds the shared repo slot inside the barrier.
	reqMain := decode[domain.Request](t, mustMutateReq(t, f.s, mainProj.ID, "Hold main")).ID
	waitTurnEntered(t, entered, reqMain)

	// Submit work on linkedProj: its slot inspects live linkedPath, then a concurrent Refresh wipes
	// linkedPath from snapshot right before ClaimProjectWork. Preserving verifiedByWS keeps limit=1 enforced.
	reqLinked := decode[domain.Request](t, mustMutateReq(t, f.s, linkedProj.ID, "Wait on busy main")).ID
	waitFenceSignal(t, refreshInjected, "concurrent refresh between inspect and claim")
	assertNoTurnEnteredWithin(t, entered, 500*time.Millisecond, "linked worktree violated shared limit after refresh between inspect and claim")

	close(releaseMain)
	waitRequestTurnClosedUnblocked(t, f.s, reqMain)
	waitTurnEntered(t, entered, reqLinked)
	waitRequestTurnClosedUnblocked(t, f.s, reqLinked)
	stop()

	if maxInFlight.Load() != 1 {
		t.Fatalf("expected max shared concurrency 1, got %d", maxInFlight.Load())
	}
}

func TestACPWorkersMovedProjectOldRequestDoesNotOverwriteNewProjectRepoDir(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	projX, _ := createBoundTestProject(t, f, "moved-repo-x")
	repoY := makePrivateDir(t, t.TempDir(), "moved-repo-y")
	initFixtureGitRepo(t, repoY)
	commonY := filepath.Join(repoY, ".git")

	cat.cfg.Projects = map[string]acp.Project{
		projX.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}

	// Create old request R1 while project root is still X (so queue workspace == X).
	reqOld := decode[domain.Request](t, mustMutateReq(t, f.s, projX.ID, "Old request in X")).ID

	// Move project root_path from X to Y before starting runtime.
	if _, err := app.New(f.s).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+projX.ID, app.Command{
		Action: app.EditProject, ProjectID: projX.ID, RootPath: &repoY, ExpectedVersion: projX.Version,
	}); err != nil {
		t.Fatalf("move project to Y: %v", err)
	}

	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rt.Snapshot().ProjectRepoDirs[projX.ID]; got != commonY {
		t.Fatalf("expected initial ProjectRepoDirs[%s]=%q, got %q", projX.ID, commonY, got)
	}

	// The first probe misses. The extended probe returns a stale identity.
	// Dispatch must still release and retry without overwriting Y's mapping.
	var probes atomic.Int32
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == projX.RootPath {
			switch probes.Add(1) {
			case 1:
				return worktree.RepoIdentity{}, errors.New("synthetic pre-claim miss for X")
			case 2:
				return worktree.RepoIdentity{CommonDir: commonY, ObjectFormat: "sha1"}, nil
			}
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second))

	var runCount atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		runCount.Add(1)
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ok")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1",
	})
	defer stop()

	acpEventually(t, func() bool {
		turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqOld})
		return err == nil && len(turns) == 2 &&
			turns[0].Status == "closed" && turns[0].Outcome != nil && *turns[0].Outcome == "released" && !turns[0].Blocked &&
			turns[1].Status == "closed" && turns[1].Outcome != nil && *turns[1].Outcome == "completed" && !turns[1].Blocked
	})
	stop()

	if runCount.Load() != 1 {
		t.Fatalf("expected exactly 1 launch after safe release+retry, got %d", runCount.Load())
	}
	if got := rt.Snapshot().ProjectRepoDirs[projX.ID]; got != commonY {
		t.Fatalf("old request X overwrote ProjectRepoDirs[%s]: got %q want %q", projX.ID, got, commonY)
	}
}

func TestACPWorkersSkipsPeriodicGitChecksForBlockedAndOwnerWaitingRequests(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	proj, _ := createBoundTestProject(t, f, "idle-no-git-poll")
	bindProjectInStore(t, f.s, makeFullProjectBinding(proj, filepath.Join(proj.RootPath, ".git"), "sha1", cat, false, false, 1))
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	var gitChecks atomic.Int32
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		gitChecks.Add(1)
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second))

	reqWait := decode[domain.Request](t, mustMutateReq(t, f.s, proj.ID, "Wait for owner")).ID
	reqBlock := decode[domain.Request](t, mustMutateReq(t, f.s, proj.ID, "Block immediately")).ID
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.RequestID == reqBlock {
			return acp.TurnObservation{FailureKind: acp.FailureConfig}, errors.New("permanent config error")
		}
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "Waiting for owner")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1",
	})
	defer stop()

	waitRequestTurnClosedUnblocked(t, f.s, reqWait)
	acpEventually(t, func() bool {
		return turnClosedWithFailureKind(f.s, t.Context(), reqBlock, acp.FailureConfig)
	})

	// Once both requests are settled (1 waiting for owner decision, 1 blocked),
	// worker polling MUST perform 0 Git repo inspections across multiple 250ms ticks.
	time.Sleep(150 * time.Millisecond)
	gitChecks.Store(0)
	time.Sleep(800 * time.Millisecond)
	if n := gitChecks.Load(); n != 0 {
		t.Fatalf("expected 0 periodic Git inspections while requests are blocked/waiting for owner, got %d", n)
	}

	// When a new ready request arrives, live Git inspection runs before claiming and dispatches cleanly.
	reqReady := decode[domain.Request](t, mustMutateReq(t, f.s, proj.ID, "Ready work resumes live check")).ID
	waitRequestTurnClosedUnblocked(t, f.s, reqReady)
	if n := gitChecks.Load(); n == 0 {
		t.Fatal("expected live Git inspection before claiming ready request, got 0")
	}
	stop()
}

func replaceDirWithLinkedWorktreeOfNewRepo(t *testing.T, dir string) string {
	t.Helper()
	otherRepo := makePrivateDir(t, t.TempDir(), "other-git-base")
	initFixtureGitRepo(t, otherRepo)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, otherRepo, "worktree", "add", "-b", "swapped-other-base", dir)
	return filepath.Join(otherRepo, ".git")
}

func assertChannelContainsText(t *testing.T, s *store.Store, reqID, want string) {
	t.Helper()
	raw, err := s.ReadRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "channel", RequestID: reqID,
	}, store.RequestQuery{})
	if err != nil {
		t.Fatalf("read channel(%s): %v", reqID, err)
	}
	page := raw.(store.RequestPage)
	for _, item := range page.Items {
		if strings.Contains(string(item), want) {
			return
		}
	}
	t.Fatalf("expected channel(%s) to contain %q, items=%d", reqID, want, len(page.Items))
}

func waitTurnsReleasedThenCompleted(t *testing.T, s *store.Store, reqID string) {
	t.Helper()
	acpEventually(t, func() bool {
		turns, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqID})
		return err == nil && len(turns) == 2 &&
			turns[0].Status == "closed" && turns[0].Outcome != nil && *turns[0].Outcome == "released" && !turns[0].Blocked &&
			turns[1].Status == "closed" && turns[1].Outcome != nil && *turns[1].Outcome == "completed" && !turns[1].Blocked
	})
}

func swapPinnedCheckoutToDifferentGitBase(t *testing.T, workspaces *app.RequestWorkspaces, reqID, rootPath string) {
	t.Helper()
	pinnedWS, err := workspaces.Prepare(t.Context(), reqID, rootPath)
	if err != nil {
		t.Fatalf("Prepare pinned workspace: %v", err)
	}
	otherCommonDir := replaceDirWithLinkedWorktreeOfNewRepo(t, rootPath)
	liveAfterSwap, err := worktree.InspectRepoIdentity(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("InspectRepoIdentity after swap: %v", err)
	}
	if liveAfterSwap.CommonDir != otherCommonDir || liveAfterSwap.CommonDir == pinnedWS.Binding.RepoCommonDir {
		t.Fatalf("expected distinct live commonDir after swap: pinned=%q live=%q want=%q",
			pinnedWS.Binding.RepoCommonDir, liveAfterSwap.CommonDir, otherCommonDir)
	}
}

func TestACPWorkersStaticCheckoutSwapBlocksPinnedAssignmentWithoutLoopAndRecoversCacheMismatch(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	projSwap, _ := createBoundTestProject(t, f, "static-swap-pinned")
	projNeighbor, _ := createBoundTestProject(t, f, "static-swap-neighbor")
	projTemp, _ := createBoundTestProject(t, f, "static-swap-temp")
	cat.cfg.Projects = map[string]acp.Project{
		projSwap.ID:     {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
		projNeighbor.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
		projTemp.ID:     {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}

	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)

	// Part A: Pin reqPinned's workspace to projSwap's original repo, then permanently replace projSwap.RootPath
	// with a linked worktree of a DIFFERENT Git base so pinned commonDir != live commonDir.
	// verifyClaimedTurnRepo must detect the mandatory persisted binding mismatch and block ONLY reqPinned
	// with ErrRepositoryMismatch without looping claim/release or blocking projNeighbor.
	reqPinned := decode[domain.Request](t, mustMutateReq(t, f.s, projSwap.ID, "Pinned static request")).ID
	swapPinnedCheckoutToDifferentGitBase(t, workspaces, reqPinned, projSwap.RootPath)

	// Keep the stale result through any pre-claim retries caused by the
	// concurrent checkout swap. Only the longer dispatch probe sees the
	// replacement and triggers a release followed by one successful turn.
	var dispatched atomic.Bool
	stale := filepath.Join(t.TempDir(), "stale.git")
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == projTemp.RootPath && !dispatched.Load() {
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 2*time.Second {
				return worktree.RepoIdentity{CommonDir: stale, ObjectFormat: "sha1"}, nil
			}
			dispatched.Store(true)
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second))

	var pinnedLaunches, neighborLaunches, tempLaunches atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.RequestID == reqPinned {
			pinnedLaunches.Add(1)
			return acp.TurnObservation{}, nil
		}
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		val, err := f.s.ReadRequest(ctx, store.RequestTarget{Actor: domain.RequestOwner, Action: "show", RequestID: turn.RequestID}, store.RequestQuery{})
		if err == nil {
			switch val.(domain.Request).ProjectID {
			case projNeighbor.ID:
				neighborLaunches.Add(1)
			case projTemp.ID:
				tempLaunches.Add(1)
			}
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ok")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	reqNeighbor := decode[domain.Request](t, mustMutateReq(t, f.s, projNeighbor.ID, "Healthy neighbor")).ID
	reqTemp := decode[domain.Request](t, mustMutateReq(t, f.s, projTemp.ID, "Recoverable cache mismatch")).ID

	acpEventually(t, func() bool {
		return turnClosedWithFailureKind(f.s, t.Context(), reqPinned, acp.FailurePreflight)
	})
	waitRequestTurnClosedUnblocked(t, f.s, reqNeighbor)
	waitTurnsReleasedThenCompleted(t, f.s, reqTemp)

	// Wait across multiple worker ticks to prove reqPinned does NOT re-claim or grow acp_turns.
	time.Sleep(650 * time.Millisecond)
	stop()

	pinnedTurns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqPinned})
	if err != nil {
		t.Fatal(err)
	}
	if len(pinnedTurns) != 1 || !pinnedTurns[0].Blocked || pinnedLaunches.Load() != 0 {
		t.Fatalf("expected exactly 1 blocked turn and 0 launches for permanently mismatched pinned request, turns=%+v launches=%d", pinnedTurns, pinnedLaunches.Load())
	}
	assertChannelContainsText(t, f.s, reqPinned, app.SafeWorkspaceReason(worktree.ErrRepositoryMismatch))
	if neighborLaunches.Load() != 1 || tempLaunches.Load() != 1 {
		t.Fatalf("expected neighbor=1 and recoverable temp=1 launches, got neighbor=%d temp=%d", neighborLaunches.Load(), tempLaunches.Load())
	}
	if got := rt.Snapshot().ProjectRepoDirs[projTemp.ID]; got != filepath.Join(projTemp.RootPath, ".git") {
		t.Fatalf("expected projTemp runtime repo dir updated after recoverable mismatch, got %q", got)
	}
}

func runIdleStricterLinkedWorktreeLimitScenario(t *testing.T, failLinkedBInspect bool) {
	t.Helper()
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	projA, _ := createBoundTestProject(t, f, "idle-limit-a")
	projB, _ := createBoundTestProject(t, f, "idle-limit-b")
	projIndep, _ := createBoundTestProject(t, f, "idle-limit-indep")
	projHung, _ := createBoundTestProject(t, f, "idle-limit-hung")

	cat.cfg.Projects = map[string]acp.Project{
		projA.ID:     {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 2},
		projB.ID:     {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
		projIndep.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
		projHung.ID:  {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rt.Snapshot().ProjectRepoDirs[projB.ID]; got != filepath.Join(projB.RootPath, ".git") {
		t.Fatalf("expected non-empty initial cache for idle projB, got %q", got)
	}
	workspaces := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)

	var faultArmed atomic.Bool
	var gitInspectCount atomic.Int32
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		gitInspectCount.Add(1)
		if faultArmed.Load() {
			if root == projHung.RootPath || (failLinkedBInspect && root == projB.RootPath) {
				<-ctx.Done()
				return worktree.RepoIdentity{}, ctx.Err()
			}
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 150*time.Millisecond))

	entered := make(chan string, 8)
	releaseA1 := make(chan struct{})
	var inFlightA, maxInFlightA, runsA2 atomic.Int32
	var reqA1ID, reqA2ID string
	var idsMu sync.Mutex
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
			return acp.TurnObservation{}, err
		}
		idsMu.Lock()
		a1, a2 := reqA1ID, reqA2ID
		idsMu.Unlock()
		if turn.RequestID == a1 || turn.RequestID == a2 {
			recordAtomicMax(inFlightA.Add(1), &maxInFlightA)
			defer inFlightA.Add(-1)
		}
		if turn.RequestID == a2 {
			runsA2.Add(1)
		}
		entered <- turn.RequestID
		if turn.RequestID == a1 {
			select {
			case <-releaseA1:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ok")
	}))

	stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	defer stop()

	// 1. Start and hold first turn on A (limit=2).
	a1 := decode[domain.Request](t, mustMutateReq(t, f.s, projA.ID, "Hold A first")).ID
	idsMu.Lock()
	reqA1ID = a1
	idsMu.Unlock()
	waitTurnEntered(t, entered, a1)

	// 2. Replace idle B (limit=1, non-empty stale cache of repoB, ZERO requests) with a linked worktree of A,
	// and arm Git timeout on unrelated projHung (and on B itself when failLinkedBInspect is true).
	if err := os.RemoveAll(projB.RootPath); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, projA.RootPath, "worktree", "add", "-b", "idle-b-linked-to-a", projB.RootPath)
	faultArmed.Store(true)

	// 3. Submit second request on A and one on independent projIndep.
	// Indep must proceed while A2 waits behind A1 due to idle B's stricter limit=1.
	a2 := decode[domain.Request](t, mustMutateReq(t, f.s, projA.ID, "Wait behind A1 via idle B")).ID
	idsMu.Lock()
	reqA2ID = a2
	idsMu.Unlock()
	reqIndep := decode[domain.Request](t, mustMutateReq(t, f.s, projIndep.ID, "Independent repo runs concurrently")).ID

	waitTurnEntered(t, entered, reqIndep)
	waitRequestTurnClosedUnblocked(t, f.s, reqIndep)
	assertNoTurnEnteredWithin(t, entered, 600*time.Millisecond, "A2 violated shared limit=1 from idle linked project B")

	// 4. Release A1 -> A2 runs exactly once and completes cleanly.
	close(releaseA1)
	waitRequestTurnClosedUnblocked(t, f.s, a1)
	waitTurnEntered(t, entered, a2)
	waitRequestTurnClosedUnblocked(t, f.s, a2)

	if maxInFlightA.Load() != 1 || runsA2.Load() != 1 {
		t.Fatalf("expected maxInFlightA=1 and runsA2=1, got max=%d runsA2=%d", maxInFlightA.Load(), runsA2.Load())
	}

	// 5. Confirm zero periodic Git inspections once all projects are idle/waiting for owner.
	time.Sleep(200 * time.Millisecond)
	gitInspectCount.Store(0)
	time.Sleep(700 * time.Millisecond)
	if n := gitInspectCount.Load(); n != 0 {
		t.Fatalf("expected 0 periodic Git inspections while idle, got %d", n)
	}
	stop()
}

func TestACPWorkersIdleStricterProjectSwappedToLinkedWorktreeEnforcesSharedLimit(t *testing.T) {
	t.Run("unrelated-neighbor-timeout", func(t *testing.T) {
		runIdleStricterLinkedWorktreeLimitScenario(t, false)
	})
	t.Run("linked-b-inspect-timeout", func(t *testing.T) {
		runIdleStricterLinkedWorktreeLimitScenario(t, true)
	})
}

func assertSnapshotRepoMapEntry(t *testing.T, label string, m map[string]string, key, want string) {
	t.Helper()
	if got := m[key]; got != want {
		t.Fatalf("%s[%q] = %q, want %q", label, key, got, want)
	}
}

func assertNoRequestWorkspacePin(t *testing.T, s *store.Store, reqID string) {
	t.Helper()
	if _, found, err := s.RequestWorkspace(t.Context(), reqID); err != nil || found {
		t.Fatalf("expected request %s to have no persisted request_workspaces pin, found=%v err=%v", reqID, found, err)
	}
}

type movedNeighborUnpinnedHarness struct {
	f            *fixture
	rt           *app.ACPRuntime
	attachSvc    *app.ProjectAttachmentService
	projA        domain.Project
	projB        domain.Project
	projC        domain.Project
	repoA        string
	linkedA      string
	repoB2       string
	repoAttach   string
	shaAttach    string
	commonA      string
	commonB2     string
	gitInspects  atomic.Int32
	entered      chan string
	releaseA1    chan struct{}
	releaseBNew  chan struct{}
	inFlightA    atomic.Int32
	maxInFlightA atomic.Int32
	runsA2       atomic.Int32
	runsBOld     atomic.Int32
	idsMu        sync.Mutex
	reqA1ID      string
	reqA2ID      string
	reqBOldID    string
	reqBNewID    string
	stopWorkers  func()
}

func setupMovedNeighborUnpinnedHarness(t *testing.T) *movedNeighborUnpinnedHarness {
	t.Helper()
	h := &movedNeighborUnpinnedHarness{
		f:           setup(t),
		entered:     make(chan string, 16),
		releaseA1:   make(chan struct{}),
		releaseBNew: make(chan struct{}),
	}
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(h.f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := h.f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	reposDir := makePrivateDir(t, t.TempDir(), "moved-neighbor-repos")
	h.repoA, _ = initCleanGitRepoDir(t, reposDir, "repo-a")
	h.linkedA = makeLinkedWorktreeRepo(t, h.repoA, reposDir, "linked-a", "linked-a-branch")
	h.repoB2, _ = initCleanGitRepoDir(t, reposDir, "repo-b2")
	repoC, _ := initCleanGitRepoDir(t, reposDir, "repo-c")
	h.repoAttach, h.shaAttach = initCleanGitRepoDir(t, reposDir, "repo-unrelated-attach")
	h.commonA = filepath.Join(h.repoA, ".git")
	h.commonB2 = filepath.Join(h.repoB2, ".git")

	h.projA = decode[domain.Project](t, h.f.run(app.Command{Action: app.CreateProject, Name: ptr("ProjA"), RootPath: ptr(h.repoA)}))
	h.projB = decode[domain.Project](t, h.f.run(app.Command{Action: app.CreateProject, Name: ptr("ProjB"), RootPath: ptr(h.linkedA)}))
	h.projC = decode[domain.Project](t, h.f.run(app.Command{Action: app.CreateProject, Name: ptr("ProjC"), RootPath: ptr(repoC)}))

	cat.cfg.Projects = map[string]acp.Project{
		h.projA.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 2},
		h.projB.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
		h.projC.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}
	h.rt, err = app.NewACPRuntime(t.Context(), h.f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(h.f.s, paths, instance, h.rt)
	workspaces := app.NewRequestWorkspacesWithRuntime(h.f.s, paths.DataDir, h.rt)
	h.attachSvc = app.NewProjectAttachmentService(h.f.s, h.rt, readiness, paths, instance, nil)

	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		h.gitInspects.Add(1)
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second))
	t.Cleanup(app.SetRunACPForTest(h.runTurn))

	h.stopWorkers = startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: h.rt, Database: h.f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	t.Cleanup(h.stopWorkers)
	return h
}

func (h *movedNeighborUnpinnedHarness) runTurn(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
	if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
		return acp.TurnObservation{}, err
	}
	h.idsMu.Lock()
	a1, a2, bOld, bNew := h.reqA1ID, h.reqA2ID, h.reqBOldID, h.reqBNewID
	h.idsMu.Unlock()
	if turn.RequestID == a1 || turn.RequestID == a2 {
		recordAtomicMax(h.inFlightA.Add(1), &h.maxInFlightA)
		defer h.inFlightA.Add(-1)
	}
	if turn.RequestID == a2 {
		h.runsA2.Add(1)
	}
	if turn.RequestID == bOld {
		h.runsBOld.Add(1)
	}
	h.entered <- turn.RequestID
	switch turn.RequestID {
	case a1:
		select {
		case <-h.releaseA1:
		case <-ctx.Done():
			return acp.TurnObservation{}, ctx.Err()
		}
	case bNew:
		select {
		case <-h.releaseBNew:
		case <-ctx.Done():
			return acp.TurnObservation{}, ctx.Err()
		}
	}
	return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, h.f.s, turn.RequestID, "ok")
}

func TestACPWorkersMovedNeighborUnpinnedOpenQueuePreservesSharedLimitAfterRefresh(t *testing.T) {
	h := setupMovedNeighborUnpinnedHarness(t)

	// 1. Project A (limit=2) holds first turn A1 on repoA.
	a1 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projA.ID, "Hold A1")).ID
	h.idsMu.Lock()
	h.reqA1ID = a1
	h.idsMu.Unlock()
	waitTurnEntered(t, h.entered, a1)

	// 2. Static Project B (limit=1, root_path=linkedA) gets an unstarted open request R_B_old
	//    with workspace=linkedA and NO request_workspaces row (blocked behind A1 on shared repoA).
	bOld := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projB.ID, "Unstarted B in linkedA")).ID
	h.idsMu.Lock()
	h.reqBOldID = bOld
	h.idsMu.Unlock()
	assertNoRequestWorkspacePin(t, h.f.s, bOld)

	// 3. Move Project B's root_path to a DIFFERENT Git repo (repoB2) and occupy B's sole slot
	//    with a new request R_B_new in repoB2 (held in barrier).
	if _, err := app.New(h.f.s).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+h.projB.ID, app.Command{
		Action: app.EditProject, ProjectID: h.projB.ID, RootPath: &h.repoB2, ExpectedVersion: h.projB.Version,
	}); err != nil {
		t.Fatalf("move projB root_path to repoB2: %v", err)
	}
	bNew := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projB.ID, "Occupy B slot in repoB2")).ID
	h.idsMu.Lock()
	h.reqBNewID = bNew
	h.idsMu.Unlock()
	waitTurnEntered(t, h.entered, bNew)
	assertNoRequestWorkspacePin(t, h.f.s, bOld)

	// 4. Trigger an unrelated project attach so rt.Refresh rebuilds snapshot maps from current
	//    project roots, dropping WorkspaceRepoDirs[linkedA] while ProjectRepoDirs[B]==commonB2.
	mustAttachProject(t, h.attachSvc, "", app.AttachProjectRequest{
		Name: "UnrelatedAttach", RootPath: h.repoAttach, ExpectedHead: h.shaAttach,
		Coordinator: app.AttachProfileSelection{Name: "coord"}, Developer: app.AttachProfileSelection{Name: "dev"},
	})
	snapAfterRefresh := h.rt.Snapshot()
	assertSnapshotRepoMapEntry(t, "ProjectRepoDirs after refresh", snapAfterRefresh.ProjectRepoDirs, h.projB.ID, h.commonB2)
	assertSnapshotRepoMapEntry(t, "WorkspaceRepoDirs after refresh", snapAfterRefresh.WorkspaceRepoDirs, h.linkedA, "")

	// 5. Submit A2 on Project A (limit=2) and C1 on independent Project C.
	//    While A1 and B's slot in repoB2 are busy, A2 MUST wait (shared limit=1 from B's unpinned R_B_old)
	//    while independent C1 executes and completes in parallel.
	a2 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projA.ID, "Wait behind A1 via unpinned B queue")).ID
	h.idsMu.Lock()
	h.reqA2ID = a2
	h.idsMu.Unlock()
	c1 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projC.ID, "Independent C proceeds")).ID
	waitTurnEntered(t, h.entered, c1)
	waitRequestTurnClosedUnblocked(t, h.f.s, c1)
	assertNoTurnEnteredWithin(t, h.entered, 600*time.Millisecond, "A2 violated shared limit=1 from moved neighbor B's unpinned open queue workspace")

	// 6. Verify strict separation between ProjectRepoDirs and WorkspaceRepoDirs and no fabricated pin.
	snapAfterPreClaim := h.rt.Snapshot()
	assertSnapshotRepoMapEntry(t, "ProjectRepoDirs after pre-claim", snapAfterPreClaim.ProjectRepoDirs, h.projB.ID, h.commonB2)
	assertSnapshotRepoMapEntry(t, "WorkspaceRepoDirs[linkedA] after pre-claim", snapAfterPreClaim.WorkspaceRepoDirs, h.linkedA, h.commonA)
	assertSnapshotRepoMapEntry(t, "WorkspaceRepoDirs[repoB2] after pre-claim", snapAfterPreClaim.WorkspaceRepoDirs, h.repoB2, h.commonB2)
	assertNoRequestWorkspacePin(t, h.f.s, bOld)

	// 7. Release A1 -> A2 runs once and completes; then release B_new -> R_B_old also progresses cleanly.
	close(h.releaseA1)
	waitRequestTurnClosedUnblocked(t, h.f.s, a1)
	waitTurnEntered(t, h.entered, a2)
	waitRequestTurnClosedUnblocked(t, h.f.s, a2)
	close(h.releaseBNew)
	waitRequestTurnClosedUnblocked(t, h.f.s, bNew)
	waitTurnEntered(t, h.entered, bOld)
	waitRequestTurnClosedUnblocked(t, h.f.s, bOld)

	if h.maxInFlightA.Load() != 1 || h.runsA2.Load() != 1 || h.runsBOld.Load() != 1 {
		t.Fatalf("unexpected execution counts: maxInFlightA=%d runsA2=%d runsBOld=%d", h.maxInFlightA.Load(), h.runsA2.Load(), h.runsBOld.Load())
	}
	assertSnapshotRepoMapEntry(t, "ProjectRepoDirs after completion", h.rt.Snapshot().ProjectRepoDirs, h.projB.ID, h.commonB2)

	// 8. Confirm zero periodic Git inspections once all projects are idle.
	time.Sleep(200 * time.Millisecond)
	h.gitInspects.Store(0)
	time.Sleep(700 * time.Millisecond)
	if n := h.gitInspects.Load(); n != 0 {
		t.Fatalf("expected 0 periodic Git inspections while idle, got %d", n)
	}
	h.stopWorkers()
}

type patchRaceHarness struct {
	f            *fixture
	rt           *app.ACPRuntime
	svc          *app.Service
	projA        domain.Project
	projB        domain.Project
	projC        domain.Project
	repoA        string
	linkedA      string
	repoB        string
	repoB2       string
	commonA      string
	commonB      string
	commonB2     string
	gitInspects  atomic.Int32
	entered      chan string
	releaseA1    chan struct{}
	inFlightA    atomic.Int32
	maxInFlightA atomic.Int32
	runsA2       atomic.Int32
	runsBOld     atomic.Int32
	idsMu        sync.Mutex
	reqA1ID      string
	reqA2ID      string
	reqBOldID    string
	stopWorkers  func()
}

type patchRaceOptions struct {
	initialBRootKind       string
	archiveBInitially      bool
	seedOldBReq            bool
	seedArchivedBindingAtA bool
	seedStaleWSCacheAtA    bool
	wantPostRefreshBRepo   string
}

func setupPatchRaceHarness(t *testing.T, opts patchRaceOptions) *patchRaceHarness {
	t.Helper()
	h := &patchRaceHarness{
		f:         setup(t),
		entered:   make(chan string, 16),
		releaseA1: make(chan struct{}),
	}
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(h.f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := h.f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	reposDir := makePrivateDir(t, t.TempDir(), "patch-race-repos")
	h.repoA, _ = initCleanGitRepoDir(t, reposDir, "repo-a")
	if opts.seedArchivedBindingAtA {
		oldRepoD, _ := initCleanGitRepoDir(t, reposDir, "linked-a")
		projD := decode[domain.Project](t, h.f.run(app.Command{Action: app.CreateProject, Name: ptr("ArchivedBoundD"), RootPath: ptr(oldRepoD)}))
		bindProjectInStore(t, h.f.s, makeFullProjectBinding(projD, filepath.Join(oldRepoD, ".git"), "sha1", cat, false, false, 1))
		archivedTrue := true
		_ = h.f.run(app.Command{Action: app.EditProject, ProjectID: projD.ID, Archived: &archivedTrue, ExpectedVersion: projD.Version})
		if err := os.Rename(oldRepoD, filepath.Join(reposDir, "linked-a-archived-orig")); err != nil {
			t.Fatal(err)
		}
	}
	h.linkedA = makeLinkedWorktreeRepo(t, h.repoA, reposDir, "linked-a", "linked-a-branch")
	h.repoB, _ = initCleanGitRepoDir(t, reposDir, "repo-b")
	h.repoB2, _ = initCleanGitRepoDir(t, reposDir, "repo-b2")
	repoC, _ := initCleanGitRepoDir(t, reposDir, "repo-c")
	h.commonA = filepath.Join(h.repoA, ".git")
	h.commonB = filepath.Join(h.repoB, ".git")
	h.commonB2 = filepath.Join(h.repoB2, ".git")

	initBRoot := h.repoB
	if opts.initialBRootKind == "linkedA" {
		initBRoot = h.linkedA
	}
	h.projA = decode[domain.Project](t, h.f.run(app.Command{Action: app.CreateProject, Name: ptr("RaceProjA"), RootPath: ptr(h.repoA)}))
	h.projB = decode[domain.Project](t, h.f.run(app.Command{Action: app.CreateProject, Name: ptr("RaceProjB"), RootPath: ptr(initBRoot)}))
	h.projC = decode[domain.Project](t, h.f.run(app.Command{Action: app.CreateProject, Name: ptr("RaceProjC"), RootPath: ptr(repoC)}))
	if opts.archiveBInitially {
		archivedTrue := true
		res := h.f.run(app.Command{Action: app.EditProject, ProjectID: h.projB.ID, Archived: &archivedTrue, ExpectedVersion: h.projB.Version})
		h.projB = decode[domain.Project](t, res)
	}

	cat.cfg.Projects = map[string]acp.Project{
		h.projA.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 2},
		h.projB.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
		h.projC.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 1},
	}
	h.rt, err = app.NewACPRuntime(t.Context(), h.f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if opts.seedStaleWSCacheAtA {
		h.rt.UpdateLiveRepoDirs(nil, map[string]string{h.linkedA: filepath.Join(h.linkedA, ".git")})
	}
	h.svc = app.NewWithRuntime(h.f.s, h.rt)
	workspaces := app.NewRequestWorkspacesWithRuntime(h.f.s, paths.DataDir, h.rt)

	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		h.gitInspects.Add(1)
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second))
	t.Cleanup(app.SetRunACPForTest(h.runTurn))

	h.stopWorkers = startRuntimeWorkersForTest(t, app.ACPWorkers{
		Runtime: h.rt, Database: h.f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: workspaces,
	})
	t.Cleanup(h.stopWorkers)
	return h
}

func (h *patchRaceHarness) runTurn(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
	if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
		return acp.TurnObservation{}, err
	}
	h.idsMu.Lock()
	a1, a2, bOld := h.reqA1ID, h.reqA2ID, h.reqBOldID
	h.idsMu.Unlock()
	if turn.RequestID == a1 || turn.RequestID == a2 {
		recordAtomicMax(h.inFlightA.Add(1), &h.maxInFlightA)
		defer h.inFlightA.Add(-1)
	}
	if turn.RequestID == a2 {
		h.runsA2.Add(1)
	}
	if turn.RequestID == bOld {
		h.runsBOld.Add(1)
	}
	h.entered <- turn.RequestID
	if turn.RequestID == a1 {
		select {
		case <-h.releaseA1:
		case <-ctx.Done():
			return acp.TurnObservation{}, ctx.Err()
		}
	}
	return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, h.f.s, turn.RequestID, "ok")
}

func assertZeroACPTurns(t *testing.T, s *store.Store, reqID string) {
	t.Helper()
	turns, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 0 {
		t.Fatalf("expected 0 acp_turns rows (no consumed attempt) for %s, got %d: %+v", reqID, len(turns), turns)
	}
}

func armPatchInPreClaimWindow(
	t *testing.T,
	h *patchRaceHarness,
	buildPatch func(*patchRaceHarness) app.Command,
) (arm func(), patchCommitted <-chan struct{}, releaseRefresh chan<- struct{}, patchDone <-chan error) {
	t.Helper()
	committed := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	app.SetServiceAfterCommitHookForTest(h.svc, func(ctx context.Context) error {
		close(committed)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	var armed, injected atomic.Bool
	t.Cleanup(app.SetPoolBeforeClaimAfterInspectHookForTest(func(ctx context.Context, projectID string) {
		if projectID != h.projA.ID || !armed.Load() || !injected.CompareAndSwap(false, true) {
			return
		}
		go func() {
			_, err := h.svc.Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+h.projB.ID, buildPatch(h))
			done <- err
		}()
		select {
		case <-committed:
		case <-ctx.Done():
		}
	}))
	return func() { armed.Store(true) }, committed, release, done
}

func runPatchRaceVariant(t *testing.T, opts patchRaceOptions, buildPatch func(*patchRaceHarness) app.Command) {
	t.Helper()
	h := setupPatchRaceHarness(t, opts)

	// 1. Project A (limit=2) holds first turn A1.
	a1 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projA.ID, "Hold A1")).ID
	h.idsMu.Lock()
	h.reqA1ID = a1
	h.idsMu.Unlock()
	waitTurnEntered(t, h.entered, a1)

	var bOld string
	if opts.seedOldBReq {
		bOld = decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projB.ID, "Unpinned B old queue in linkedA")).ID
		h.idsMu.Lock()
		h.reqBOldID = bOld
		h.idsMu.Unlock()
		assertNoRequestWorkspacePin(t, h.f.s, bOld)
	}

	// 2. Arm delayed post-commit refresh on Service and trigger PATCH strictly
	//    after A2's Git inspect and strictly before A2's ClaimProjectWork.
	armPatch, patchCommitted, releaseRefresh, patchDone := armPatchInPreClaimWindow(t, h, buildPatch)

	// 3. Submit A2 on A and C1 on independent C.
	armPatch()
	a2 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projA.ID, "A2 must wait after PATCH in race window")).ID
	h.idsMu.Lock()
	h.reqA2ID = a2
	h.idsMu.Unlock()
	c1 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projC.ID, "Independent C proceeds during delayed refresh")).ID

	select {
	case <-patchCommitted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PATCH commit inside pre-claim race window")
	}

	// Independent C completes even while B's post-commit refresh is still delayed;
	// A2 MUST wait with 0 consumed attempts/turns.
	waitTurnEntered(t, h.entered, c1)
	waitRequestTurnClosedUnblocked(t, h.f.s, c1)
	assertNoTurnEnteredWithin(t, h.entered, 600*time.Millisecond, "A2 violated shared limit=1 during PATCH pre-claim race window")
	assertZeroACPTurns(t, h.f.s, a2)

	// 4. Release delayed refresh and confirm PATCH completes cleanly and maps converge.
	close(releaseRefresh)
	select {
	case err := <-patchDone:
		if err != nil {
			t.Fatalf("PATCH after delayed refresh failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for delayed PATCH refresh to finish")
	}
	wantRepoDir := h.commonA
	if opts.wantPostRefreshBRepo == "repoB2" {
		wantRepoDir = h.commonB2
	}
	assertSnapshotRepoMapEntry(t, "ProjectRepoDirs[B] after refresh", h.rt.Snapshot().ProjectRepoDirs, h.projB.ID, wantRepoDir)
	if opts.seedOldBReq {
		assertNoRequestWorkspacePin(t, h.f.s, bOld)
	}
	assertNoTurnEnteredWithin(t, h.entered, 300*time.Millisecond, "A2 violated shared limit=1 after refresh completed")
	assertZeroACPTurns(t, h.f.s, a2)

	// 5. Release A1 -> A2 executes exactly once (and R_B_old completes if seeded, strictly serialized).
	close(h.releaseA1)
	waitRequestTurnClosedUnblocked(t, h.f.s, a1)
	waitRequestTurnClosedUnblocked(t, h.f.s, a2)
	if opts.seedOldBReq {
		waitRequestTurnClosedUnblocked(t, h.f.s, bOld)
		if h.runsBOld.Load() != 1 {
			t.Fatalf("expected runsBOld=1, got %d", h.runsBOld.Load())
		}
	}

	if h.maxInFlightA.Load() != 1 || h.runsA2.Load() != 1 {
		t.Fatalf("expected maxInFlightA=1 and runsA2=1, got max=%d runsA2=%d", h.maxInFlightA.Load(), h.runsA2.Load())
	}
	turnsA2, err := h.f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: a2})
	if err != nil || len(turnsA2) != 1 {
		t.Fatalf("expected exactly 1 acp_turn for A2, got len=%d err=%v", len(turnsA2), err)
	}

	// 6. Confirm zero periodic Git inspections once all projects are idle.
	time.Sleep(200 * time.Millisecond)
	h.gitInspects.Store(0)
	time.Sleep(600 * time.Millisecond)
	if n := h.gitInspects.Load(); n != 0 {
		t.Fatalf("expected 0 periodic Git inspections while idle, got %d", n)
	}
	h.stopWorkers()
}

func TestACPWorkersPatchRootRaceBeforeClaimWithDelayedRefreshEnforcesSharedLimit(t *testing.T) {
	patchBToLinkedA := func(h *patchRaceHarness) app.Command {
		return app.Command{Action: app.EditProject, ProjectID: h.projB.ID, RootPath: &h.linkedA, ExpectedVersion: h.projB.Version}
	}
	t.Run("patch-idle-b-root-to-linked-a", func(t *testing.T) {
		runPatchRaceVariant(t, patchRaceOptions{initialBRootKind: "repoB"}, patchBToLinkedA)
	})
	t.Run("patch-idle-b-root-to-linked-a-reused-archived-binding-path", func(t *testing.T) {
		runPatchRaceVariant(t, patchRaceOptions{initialBRootKind: "repoB", seedArchivedBindingAtA: true}, patchBToLinkedA)
	})
	t.Run("patch-idle-b-root-to-linked-a-stale-workspace-cache", func(t *testing.T) {
		runPatchRaceVariant(t, patchRaceOptions{initialBRootKind: "repoB", seedStaleWSCacheAtA: true}, patchBToLinkedA)
	})
	t.Run("unarchive-stricter-b-on-linked-a", func(t *testing.T) {
		runPatchRaceVariant(t, patchRaceOptions{initialBRootKind: "linkedA", archiveBInitially: true}, func(h *patchRaceHarness) app.Command {
			archivedFalse := false
			return app.Command{Action: app.EditProject, ProjectID: h.projB.ID, Archived: &archivedFalse, ExpectedVersion: h.projB.Version}
		})
	})
	t.Run("patch-b-root-away-preserving-unpinned-queue", func(t *testing.T) {
		runPatchRaceVariant(t, patchRaceOptions{initialBRootKind: "linkedA", seedOldBReq: true, wantPostRefreshBRepo: "repoB2"}, func(h *patchRaceHarness) app.Command {
			return app.Command{Action: app.EditProject, ProjectID: h.projB.ID, RootPath: &h.repoB2, ExpectedVersion: h.projB.Version}
		})
	})
}

func swapBToLinkedAAndRefreshSameRoot(t *testing.T, h *patchRaceHarness) uint64 {
	t.Helper()
	genBefore := h.rt.Snapshot().Generation
	if err := os.Rename(h.repoB, h.repoB+"-orig"); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, h.repoA, "worktree", "add", "-b", "gen-race-b-linked", h.repoB)
	newName := "RaceProjB-Swapped"
	if _, err := h.svc.Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+h.projB.ID, app.Command{
		Action:          app.EditProject,
		ProjectID:       h.projB.ID,
		Name:            &newName,
		RootPath:        &h.repoB,
		ExpectedVersion: h.projB.Version,
	}); err != nil {
		t.Fatalf("PATCH B with same root_path after swap: %v", err)
	}
	snap := h.rt.Snapshot()
	if snap.Generation <= genBefore {
		t.Fatalf("expected snapshot generation to advance after PATCH refresh: before=%d after=%d", genBefore, snap.Generation)
	}
	assertSnapshotRepoMapEntry(t, "ProjectRepoDirs[B] after same-root swap refresh", snap.ProjectRepoDirs, h.projB.ID, h.commonA)
	return snap.Generation
}

func armGenerationRaceMode(
	t *testing.T,
	h *patchRaceHarness,
	mode string,
) (arm func(), paused <-chan struct{}, resume chan<- struct{}) {
	t.Helper()
	pausedCh := make(chan struct{})
	resumeCh := make(chan struct{})
	var armed, pausedOnce atomic.Bool

	switch mode {
	case "inspect-return-delayed":
		t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
			h.gitInspects.Add(1)
			repo, err := worktree.InspectRepoIdentity(ctx, root)
			if err == nil && root == h.repoB && armed.Load() && pausedOnce.CompareAndSwap(false, true) {
				close(pausedCh)
				select {
				case <-resumeCh:
				case <-ctx.Done():
					return worktree.RepoIdentity{}, ctx.Err()
				}
			}
			return repo, err
		}, 5*time.Second))
	case "before-claim-hook-delayed":
		t.Cleanup(app.SetPoolBeforeClaimAfterInspectHookForTest(func(ctx context.Context, projectID string) {
			if projectID != h.projA.ID || !armed.Load() || !pausedOnce.CompareAndSwap(false, true) {
				return
			}
			close(pausedCh)
			select {
			case <-resumeCh:
			case <-ctx.Done():
			}
		}))
	case "control-before-a2":
		swapBToLinkedAAndRefreshSameRoot(t, h)
	default:
		t.Fatalf("unknown mode %q", mode)
	}
	return func() { armed.Store(true) }, pausedCh, resumeCh
}

func runGenerationChangeRaceVariant(t *testing.T, mode string) {
	t.Helper()
	h := setupPatchRaceHarness(t, patchRaceOptions{initialBRootKind: "repoB"})

	// 1. Project A (limit=2) holds first turn A1.
	a1 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projA.ID, "Hold A1")).ID
	h.idsMu.Lock()
	h.reqA1ID = a1
	h.idsMu.Unlock()
	waitTurnEntered(t, h.entered, a1)

	arm, paused, resume := armGenerationRaceMode(t, h, mode)

	// 2. Submit A2 on A (and for race modes, wait until A2 pauses on Gen 1, then swap B and publish Gen 2).
	arm()
	a2 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projA.ID, "A2 generation race "+mode)).ID
	h.idsMu.Lock()
	h.reqA2ID = a2
	h.idsMu.Unlock()

	if mode != "control-before-a2" {
		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for A2 to pause in %s", mode)
		}
		swapBToLinkedAAndRefreshSameRoot(t, h)
		close(resume)
	}

	// 3. Independent C completes in parallel while A2 waits behind A1 with 0 acp_turns rows.
	c1 := decode[domain.Request](t, mustMutateReq(t, h.f.s, h.projC.ID, "Independent C "+mode)).ID
	waitTurnEntered(t, h.entered, c1)
	waitRequestTurnClosedUnblocked(t, h.f.s, c1)
	assertNoTurnEnteredWithin(t, h.entered, 600*time.Millisecond, "A2 violated shared limit=1 after snapshot generation change ("+mode+")")
	assertZeroACPTurns(t, h.f.s, a2)

	// 4. Release A1 -> A2 runs exactly once and completes cleanly.
	close(h.releaseA1)
	waitRequestTurnClosedUnblocked(t, h.f.s, a1)
	waitRequestTurnClosedUnblocked(t, h.f.s, a2)
	if h.maxInFlightA.Load() != 1 || h.runsA2.Load() != 1 {
		t.Fatalf("expected maxInFlightA=1 and runsA2=1, got max=%d runsA2=%d", h.maxInFlightA.Load(), h.runsA2.Load())
	}
	turnsA2, err := h.f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: a2})
	if err != nil || len(turnsA2) != 1 {
		t.Fatalf("expected exactly 1 acp_turn for A2, got len=%d err=%v", len(turnsA2), err)
	}

	// 5. Confirm zero periodic Git inspections once all projects are idle.
	time.Sleep(200 * time.Millisecond)
	h.gitInspects.Store(0)
	time.Sleep(600 * time.Millisecond)
	if n := h.gitInspects.Load(); n != 0 {
		t.Fatalf("expected 0 periodic Git inspections while idle, got %d", n)
	}
	h.stopWorkers()
}

func TestACPWorkersSnapshotGenerationChangeRaceBeforeClaimEnforcesSharedLimit(t *testing.T) {
	t.Run("inspect-return-delayed", func(t *testing.T) {
		runGenerationChangeRaceVariant(t, "inspect-return-delayed")
	})
	t.Run("before-claim-hook-delayed", func(t *testing.T) {
		runGenerationChangeRaceVariant(t, "before-claim-hook-delayed")
	})
	t.Run("control-before-a2", func(t *testing.T) {
		runGenerationChangeRaceVariant(t, "control-before-a2")
	})
}

func TestACPWorkersSlowCandidateDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		latency time.Duration
		blocked bool
	}{
		{"slow", 150 * time.Millisecond, false},
		{"exhausted", 5 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			cat := makeRuntimeTestCatalog(t)
			paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
			instance, err := f.s.RequestInstance(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			proj, _ := createBoundTestProject(t, f, "slow-repo")
			cat.cfg.Projects = map[string]acp.Project{
				proj.ID: {Coordinator: cat.coord, Developer: cat.dev, MaxConcurrentRequests: 2},
			}
			// Even an uninspectable stricter neighbor must not suppress a terminal timeout.
			f.run(app.Command{Action: app.CreateProject, Name: ptr("manual"), RootPath: ptr(t.TempDir())})
			rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			var misses, launches atomic.Int32
			t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
				// Model a repository that always exceeds short discovery deadlines
				// but can be inspected with the full turn budget.
				if deadline, ok := ctx.Deadline(); root == proj.RootPath && ok && time.Until(deadline) < tc.latency {
					misses.Add(1)
					return worktree.RepoIdentity{}, context.DeadlineExceeded
				}
				return worktree.InspectRepoIdentity(ctx, root)
			}, 100*time.Millisecond))
			t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
				launches.Add(1)
				if err := turn.BeforePrompt("s-"+turn.RequestID, acp.SessionInfo{}); err != nil {
					return acp.TurnObservation{}, err
				}
				return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, startAndAskCoordinator(ctx, f.s, turn.RequestID, "ok")
			}))
			req := decode[domain.Request](t, mustMutateReq(t, f.s, proj.ID, "Slow Git")).ID
			stop := startRuntimeWorkersForTest(t, app.ACPWorkers{
				Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1",
				Workspaces: app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt),
			})
			acpEventually(t, func() bool {
				turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: req})
				return err == nil && len(turns) > 0 && turns[0].Status == "closed"
			})
			stop()
			turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: req})
			if err != nil || len(turns) != 1 || misses.Load() == 0 || turns[0].Blocked != tc.blocked {
				t.Fatalf("want one settled turn, blocked=%t; misses=%d turns=%+v err=%v", tc.blocked, misses.Load(), turns, err)
			}
			if tc.blocked {
				if launches.Load() != 0 || !turnClosedWithFailureKind(f.s, t.Context(), req, acp.FailureTimeout) {
					t.Fatalf("expected a timeout before adapter launch, launches=%d", launches.Load())
				}
			} else if launches.Load() != 1 || turns[0].Outcome == nil || *turns[0].Outcome != "completed" {
				t.Fatalf("expected one successful launch, got %d", launches.Load())
			}
		})
	}
}

func TestACPStartupPreservesQueuesDuringBindingProbeTimeout(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := f.s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, sha := createBoundTestProject(t, f, "queued-during-restart")
	setProjectReviewMode(t, f.s, p.ID, domain.ReviewModeRevmux)
	bindProjectInStore(t, f.s, makeFullProjectBinding(p, filepath.Join(p.RootPath, ".git"), "sha1", cat, true, false, 1))
	coordinatorOnly, _ := createBoundTestProject(t, f, "coordinator-no-review")
	bindProjectInStore(t, f.s, makeFullProjectBinding(coordinatorOnly, filepath.Join(coordinatorOnly.RootPath, ".git"), "sha1", cat, false, false, 1))
	rt, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)
	req, card, head := prepareRequestForManualReviewOnProject(t, f, ws, p)
	queueManualRevmuxReview(t, f.s, req, card, head)
	goal := enqueueTestResearch(t, f.s, p, sha)
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(context.Context, string) (worktree.RepoIdentity, error) {
		return worktree.RepoIdentity{}, context.DeadlineExceeded
	}, 100*time.Millisecond))
	restarted, err := app.NewACPRuntime(t.Context(), f.s, paths, instance, true, cat.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := restarted.Snapshot()
	if len(snap.Resolved.Config.Projects) != 0 || snap.ServicedReviews[coordinatorOnly.ID] {
		t.Fatal("unverified binding became eligible or gained a review role")
	}
	if err = f.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = f.s.ReconcileUnservicedReviews(t.Context(), snap.ServicedReviews); err != nil {
		t.Fatal(err)
	}
	if err = f.s.ReconcileUnservicedEpicResearch(t.Context(), snap.ServicedCoordinators); err != nil {
		t.Fatal(err)
	}
	reviews, err := f.s.ListRequestReviews(t.Context(), req)
	if err != nil || len(reviews) != 1 || reviews[0].State != domain.RequestReviewPending {
		t.Errorf("startup lost pending review: %+v %v", reviews, err)
	}
	view, err := f.s.ReadEpicGoal(t.Context(), p.ID, goal.ID)
	if err != nil || view.Research == nil || view.Research.State != domain.EpicResearchQueued {
		t.Errorf("startup lost queued research: %+v %v", view.Research, err)
	}
}

func installPendingResearchRefresh(t *testing.T, fx *bindingTimeoutAndResearchFixture, stage, policyFile string) func() bool {
	t.Helper()
	ctx, p := t.Context(), fx.projNative
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if root == p.RootPath {
			return worktree.RepoIdentity{}, context.DeadlineExceeded
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, time.Second))
	refresh := func() error {
		snap, err := fx.rt.Refresh(ctx)
		if err != nil {
			return err
		}
		if _, pending := snap.Resolved.PendingIdentity[p.ID]; !pending {
			return errors.New("expected pending inspection")
		}
		return nil
	}
	if stage == "setup" {
		if err := refresh(); err != nil {
			t.Fatal(err)
		}
	}
	var sent bool
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if stage != "setup" {
			if err := refresh(); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		if stage == "policy-changed" {
			if err := os.WriteFile(policyFile, []byte("changed"), 0o600); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		if err := turn.BeforePrompt("pending", acp.SessionInfo{}); err != nil {
			return acp.ResearchTurnResult{}, err
		}
		sent = true
		return acp.ResearchTurnResult{Output: validProposalJSON("Research during refresh", "Verify proposal")}, nil
	}))
	return func() bool { return sent }
}

func TestClaimedResearchDuringPendingIdentity(t *testing.T) {
	for _, stage := range []string{"setup", "prompt", "policy-changed"} {
		t.Run(stage, func(t *testing.T) {
			fx := setupBindingTimeoutAndResearchFixture(t)
			fx.supervisionErr.Store(nil)
			ctx := t.Context()
			s, p := fx.f.s, fx.projNative
			goal := enqueueBoundResearchForTest(t, s, fx.readiness, p, fx.shaNative)
			proj := fx.rt.Snapshot().Resolved.Config.Projects[p.ID]
			work, err := s.ClaimProjectWork(ctx, p.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true})
			if err != nil || work == nil || work.Research == nil {
				t.Fatalf("claim: %v %v", work, err)
			}
			sent := installPendingResearchRefresh(t, fx, stage, proj.Research.PolicyFile)
			instance, err := s.RequestInstance(ctx)
			if err != nil {
				t.Fatal(err)
			}
			handler := app.NewEpicResearchQueueHandlerWithRuntime(s, fx.paths, instance, fx.rt)
			if err := handler.Run(ctx, proj, work.Research, nil, fx.workspaces); err != nil {
				t.Fatal(err)
			}
			view, err := s.ReadEpicGoal(ctx, p.ID, goal.ID)
			if err != nil || view.Research == nil {
				t.Fatalf("research missing: %v", err)
			}
			if stage == "policy-changed" {
				if sent() || view.Research.ReasonCode != "research_policy_changed" {
					t.Fatalf("changed policy permitted: %v %+v", sent(), view.Research)
				}
			} else if !sent() || view.Research.State != domain.EpicResearchProposed {
				t.Fatalf("lost research: %s %s", view.Research.State, view.Research.ReasonCode)
			}
			if _, ok := fx.rt.Snapshot().Resolved.Config.Projects[p.ID]; ok {
				t.Fatal("claim reactivated pending project")
			}
		})
	}
}

func TestProjectReviewModeRequiresBoundReviewer(t *testing.T) {
	f := setup(t)
	cat := makeRuntimeTestCatalog(t)
	ctx := t.Context()
	mode := domain.ReviewModeRevmux
	for _, stage := range []string{"without-reviewer", "with-reviewer", "unbound"} {
		t.Run(stage, func(t *testing.T) {
			p, _ := createBoundTestProject(t, f, stage)
			binding := makeFullProjectBinding(p, filepath.Join(p.RootPath, ".git"), "sha1", cat, stage == "with-reviewer", false, 1)
			if stage != "unbound" {
				bindProjectInStore(t, f.s, binding)
			}
			key := uuid.NewV4().String()
			_, err := app.New(f.s).Execute(ctx, key, "PATCH", "/v1/projects/"+p.ID, app.Command{
				Action: app.EditProject, ProjectID: p.ID, ExpectedVersion: p.Version, ReviewMode: &mode, Description: ptr("edited"),
			})
			var problem *domain.Error
			blocked := stage == "without-reviewer"
			if blocked {
				if !errors.As(err, &problem) || problem.Code != "conflict" {
					t.Fatalf("expected review profile conflict: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			saved, found, err := f.s.Project(ctx, p.ID)
			if err != nil || !found {
				t.Fatalf("project missing: %v", err)
			}
			if blocked {
				if saved != p {
					t.Fatalf("partial edit after conflict: %+v", saved)
				}
				if _, found, err := f.s.LookupMutationReceipt(ctx, store.Mutation{Key: key}); err != nil || found {
					t.Fatalf("rejected edit recorded: %v %v", found, err)
				}
			} else if saved.EffectiveReviewMode() != mode {
				t.Fatal("failed to enable review")
			}
			if stage == "unbound" {
				_, err := f.s.CreateProjectACPBinding(ctx, store.Mutation{Key: uuid.NewV4().String()}, binding)
				if !errors.As(err, &problem) || problem.Code != "conflict" {
					t.Fatalf("accepted binding after review enabled: %v", err)
				}
			}
		})
	}
}

func TestBoundProjectDispatchChanges(t *testing.T) {
	for _, stage := range []string{"archived-review", "moved-review", "review", "agent", "prompt"} {
		t.Run(stage, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			cat := makeRuntimeTestCatalog(t)
			paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}
			instance, err := f.s.RequestInstance(ctx)
			if err != nil {
				t.Fatal(err)
			}
			p, _ := createBoundTestProject(t, f, "dispatch")
			review := strings.Contains(stage, "review")
			if review {
				setProjectReviewMode(t, f.s, p.ID, domain.ReviewModeRevmux)
				p.Version++
			}
			bindProjectInStore(t, f.s, makeFullProjectBinding(p, filepath.Join(p.RootPath, ".git"), "sha1", cat, review, false, 1))
			rt, err := app.NewACPRuntime(ctx, f.s, paths, instance, true, cat.cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			ws := app.NewRequestWorkspacesWithRuntime(f.s, paths.DataDir, rt)
			var req string
			if review {
				id, card, head := prepareRequestForManualReviewOnProject(t, f, ws, p)
				queueManualRevmuxReview(t, f.s, id, card, head)
				req = id
			} else {
				req = decode[domain.Request](t, mustMutateReq(t, f.s, p.ID, "dispatch")).ID
			}
			if stage == "archived-review" {
				setProjectArchivedAndRefresh(t, f.s, rt, p.ID, true, p.Version)
				// A stale static entry must not make an archived binding runnable.
				cat.cfg.Projects = map[string]acp.Project{p.ID: {Coordinator: cat.coord, Developer: cat.dev}}
				restarted, err := app.NewACPRuntime(ctx, f.s, paths, instance, true, cat.cfg, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := restarted.Snapshot().Resolved.Config.Projects[p.ID]; ok {
					t.Error("duplicate static worker survived restart")
				}
				if !restarted.Snapshot().ServicedReviews[p.ID] {
					t.Error("lost archived reviewer")
				}
				assertArchivedReviewPaused(t, f.s, rt, p, req)
				return
			}
			other := makePrivateDir(t, t.TempDir(), "other")
			move := func() error {
				_, err := app.New(f.s).Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+p.ID, app.Command{Action: app.EditProject, ProjectID: p.ID, RootPath: &other, ExpectedVersion: p.Version})
				return err
			}
			if stage == "moved-review" {
				if err := move(); err != nil {
					t.Fatal(err)
				}
				assertMovedReviewPaused(t, f.s, rt, p, req)
				return
			}
			if stage == "prompt" {
				a, err := f.s.ClaimACP(ctx, p.ID)
				if err != nil || a == nil {
					t.Fatalf("claim: %v", err)
				}
				if err := move(); err != nil {
					t.Fatal(err)
				}
				if err := f.s.StartACPPrompt(ctx, a, "session", "profile"); !errors.Is(err, store.ErrACPNoLongerReady) {
					t.Fatalf("prompt after root edit: %v", err)
				}
				return
			}
			assertRootChangeStopsDispatch(t, app.ACPWorkers{Runtime: rt, Database: f.s, Paths: paths, OwnerToken: "test", Endpoint: "https://127.0.0.1:1", Workspaces: ws}, req, review, move)
		})
	}
}

func assertArchivedReviewPaused(t *testing.T, s *store.Store, rt *app.ACPRuntime, p domain.Project, req string) {
	t.Helper()
	ctx := t.Context()
	snap := rt.Snapshot()
	if _, ok := snap.Resolved.Config.Projects[p.ID]; ok {
		t.Fatal("archived project runnable")
	}
	if err := s.ReconcileUnservicedReviews(ctx, snap.ServicedReviews); err != nil {
		t.Fatal(err)
	}
	reviews, err := s.ListRequestReviews(ctx, req)
	if err != nil || len(reviews) != 1 || reviews[0].State != domain.RequestReviewPending {
		t.Fatalf("archived review lost: %v %v", reviews, err)
	}
	if claim, err := s.ClaimReview(ctx, p.ID, 1); err != nil || claim != nil {
		t.Fatalf("archived review claimed: %v %v", claim, err)
	}
	setProjectArchivedAndRefresh(t, s, rt, p.ID, false, p.Version+1)
	if claim, err := s.ClaimReview(ctx, p.ID, 1); err != nil || claim == nil || claim.Review.ID != reviews[0].ID {
		t.Fatalf("round not restored: %v %v", claim, err)
	}
}

func assertRootChangeStopsDispatch(t *testing.T, w app.ACPWorkers, req string, review bool, move func() error) {
	t.Helper()
	s := w.Database
	claimed := func(ctx context.Context) bool {
		if review {
			rows, err := s.ListRequestReviews(ctx, req)
			return err == nil && len(rows) == 1 && rows[0].State == domain.RequestReviewRunning
		}
		turns, err := s.ListACPTurns(ctx, store.ACPTurnFilter{RequestID: req})
		return err == nil && len(turns) == 1 && turns[0].Status == "open"
	}
	var changed, launched atomic.Bool
	// Change the registration during Git verification, after the first
	// binding lookup. Keep the published runtime stale until dispatch.
	t.Cleanup(app.SetRepoIdentityInspectorForTest(func(ctx context.Context, root string) (worktree.RepoIdentity, error) {
		if claimed(ctx) && changed.CompareAndSwap(false, true) {
			if err := move(); err != nil {
				t.Errorf("edit root: %v", err)
			}
		}
		return worktree.InspectRepoIdentity(ctx, root)
	}, 2*time.Second))
	t.Cleanup(app.SetRunACPForTest(func(context.Context, acp.Turn) (acp.TurnObservation, error) {
		launched.Store(true)
		return acp.TurnObservation{}, errors.New("unexpected agent")
	}))
	t.Cleanup(app.SetRunRevmuxForTest(func(context.Context, revmuxrun.Config, revmuxrun.RunInput) revmuxrun.RunResult {
		launched.Store(true)
		return revmuxrun.RunResult{Outcome: revmuxrun.OutcomePassed, GatePassed: true}
	}))
	stop := startRuntimeWorkersForTest(t, w)
	defer stop()
	acpEventually(t, func() bool { return launched.Load() || (changed.Load() && !claimed(t.Context())) })
	if !changed.Load() || launched.Load() {
		t.Fatal("dispatched against stale registered root")
	}
	if !review {
		turns, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: req})
		if err != nil || len(turns) != 1 || turns[0].Blocked || turns[0].Outcome == nil || *turns[0].Outcome != "released" {
			t.Fatalf("stale claim not released: %v %v", turns, err)
		}
	}
}

func assertMovedReviewPaused(t *testing.T, s *store.Store, rt *app.ACPRuntime, p domain.Project, req string) {
	t.Helper()
	ctx := t.Context()
	opts := store.ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 1}
	if w, err := s.ClaimProjectWork(ctx, p.ID, opts); err != nil || w != nil {
		t.Fatalf("claimed pending round for moved project: %v %v", w, err)
	}
	if claim, err := s.ClaimReview(ctx, p.ID, 1); err != nil || claim != nil {
		t.Fatalf("direct stale claim: %v %v", claim, err)
	}
	snap, err := rt.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileUnservicedReviews(ctx, snap.ServicedReviews); err != nil {
		t.Fatal(err)
	}
	reviews, err := s.ListRequestReviews(ctx, req)
	if err != nil || len(reviews) != 1 || reviews[0].State != domain.RequestReviewPending {
		t.Fatalf("pending round lost after restart: %v %v", reviews, err)
	}
	if _, err := app.New(s).Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+p.ID, app.Command{Action: app.EditProject, ProjectID: p.ID, RootPath: &p.RootPath, ExpectedVersion: p.Version + 1}); err != nil {
		t.Fatal(err)
	}
	if w, err := s.ClaimProjectWork(ctx, p.ID, opts); err != nil || w == nil || w.Review == nil || w.Review.Review.ID != reviews[0].ID {
		t.Fatalf("pending round not restored: %v %v", w, err)
	}
}

func TestResearchRegistrationChangeBeforeLaunch(t *testing.T) {
	for _, stage := range []string{"archive", "root"} {
		t.Run(stage, func(t *testing.T) {
			fx := setupBindingTimeoutAndResearchFixture(t)
			fx.supervisionErr.Store(nil)
			ctx := t.Context()
			s, p := fx.f.s, fx.projNative
			goal := enqueueBoundResearchForTest(t, s, fx.readiness, p, fx.shaNative)
			proj := fx.rt.Snapshot().Resolved.Config.Projects[p.ID]
			work, err := s.ClaimProjectWork(ctx, p.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true})
			if err != nil || work == nil || work.Research == nil {
				t.Fatalf("claim: %v %v", work, err)
			}
			instance, err := s.RequestInstance(ctx)
			if err != nil {
				t.Fatal(err)
			}
			handler := app.NewEpicResearchQueueHandlerWithRuntime(s, fx.paths, instance, fx.rt)
			edit := app.Command{Action: app.EditProject, ProjectID: p.ID, ExpectedVersion: p.Version}
			if stage == "archive" {
				edit.Archived = ptr(true)
			} else {
				edit.RootPath = ptr(t.TempDir())
			}
			// Third admission check is at launch, after isolated checkout setup.
			checks := 0
			handler.CheckAdmission = func() error {
				checks++
				if checks != 3 {
					return nil
				}
				_, err := app.New(s).Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+p.ID, edit)
				return err
			}
			if err := handler.Run(ctx, proj, work.Research, nil, fx.workspaces); err != nil {
				t.Fatal(err)
			}
			if checks < 3 || fx.nativeResearchRan.Load() != 0 {
				t.Fatal("launched research after registration changed")
			}
			view, err := s.ReadEpicGoal(ctx, p.ID, goal.ID)
			if err != nil || view.Research == nil || view.Research.State != domain.EpicResearchFailed {
				t.Fatalf("left claim open: %v %v", view.Research, err)
			}
		})
	}
}
