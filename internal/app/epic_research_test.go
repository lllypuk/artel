package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/worktree"
)

type researchFixture struct {
	t           *testing.T
	base        string
	dataDir     string
	repoDir     string
	gitHome     string
	commonDir   string
	tokenFile   string
	grantDir    string
	profileHome string
	siblingWT   string
	foreignWT   string
	dirtyFile   string
	c1          string
	c2          string
	pythonBin   string
	adapterPath string
	executor    *app.ResearchExecutor
}

func newResearchFixture(t *testing.T) *researchFixture {
	t.Helper()
	pythonBin, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	adapterPath, err := filepath.Abs("../acp/testdata/research_agent.py")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repoDir := filepath.Join(base, "repo")
	gitHome := filepath.Join(base, "git-home")
	grantDir := filepath.Join(base, "grants")
	profileHome := filepath.Join(base, "profile-home")
	worktreesRoot := dataDir + ".worktrees"
	siblingWT := filepath.Join(worktreesRoot, "sibling-req")
	for _, d := range []string{dataDir, repoDir, gitHome, grantDir, profileHome, worktreesRoot} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenFile := filepath.Join(base, "owner.token")
	if err := os.WriteFile(tokenFile, []byte("owner-token-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "artel.sqlite"), []byte("db-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(grantDir, "active.grant"), []byte("grant-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileHome, "profile.secret"), []byte("profile-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := &researchFixture{
		t:           t,
		base:        base,
		dataDir:     dataDir,
		repoDir:     repoDir,
		gitHome:     gitHome,
		tokenFile:   tokenFile,
		grantDir:    grantDir,
		profileHome: profileHome,
		siblingWT:   siblingWT,
		pythonBin:   pythonBin,
		adapterPath: adapterPath,
	}
	f.git(repoDir, "init", "-q", "-b", "main")
	f.git(repoDir, "config", "user.name", "Artel Test")
	f.git(repoDir, "config", "user.email", "artel-test@localhost")
	f.git(repoDir, "config", "remote.origin.url", "https://fixture:secret-remote-token@example.invalid/repo.git")
	f.git(repoDir, "config", "http.extraHeader", "Authorization: Bearer fixture-header-secret")
	f.c1 = f.commitFile("a.txt", "v1\n", "first")
	f.c2 = f.commitFile("b.txt", "v2\n", "second")
	f.git(repoDir, "branch", "owner-branch", f.c1)
	f.commonDir = f.git(repoDir, "rev-parse", "--path-format=absolute", "--git-common-dir")

	// Add a sibling worktree under worktreesRoot and a foreign user worktree.
	f.git(repoDir, "worktree", "add", "--detach", "-q", siblingWT, f.c1)
	if err := os.WriteFile(filepath.Join(siblingWT, "sibling-secret.txt"), []byte("sibling\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.foreignWT = filepath.Join(base, "foreign-wt")
	f.git(repoDir, "worktree", "add", "--detach", "-q", f.foreignWT, f.c1)
	f.dirtyFile = filepath.Join(repoDir, "dirty-owner.txt")
	if err := os.WriteFile(f.dirtyFile, []byte("uncommitted owner work\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	f.executor = &app.ResearchExecutor{
		DataDir:                dataDir,
		ForbiddenRoots:         []string{tokenFile, grantDir, profileHome},
		PrivateReadDeniedPaths: []string{tokenFile, grantDir, profileHome},
	}
	return f
}

func isolatedAppTestGitEnv(gitHome string) []string {
	env := make([]string, 0, len(os.Environ())+6)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name == "HOME" || strings.HasPrefix(name, "GIT_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"HOME="+gitHome,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
	)
}

func (f *researchFixture) git(dir string, args ...string) string {
	f.t.Helper()
	fullArgs := append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)
	// #nosec G204 -- Fixed local git executable for temporary test fixture.
	cmd := exec.CommandContext(f.t.Context(), "git", fullArgs...)
	cmd.Env = isolatedAppTestGitEnv(f.gitHome)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *researchFixture) commitFile(rel, content, msg string) string {
	f.t.Helper()
	p := filepath.Join(f.repoDir, rel)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.git(f.repoDir, "add", rel)
	f.git(f.repoDir, "commit", "-qm", msg)
	return f.git(f.repoDir, "rev-parse", "HEAD")
}

func (f *researchFixture) request(mode string, extraArgs ...string) app.ResearchRequest {
	cmd := append([]string{f.pythonBin, f.adapterPath, mode}, extraArgs...)
	return app.ResearchRequest{
		Mode:                  acp.ResearchLandlock,
		ProjectRoot:           f.repoDir,
		ExpectedRepoCommonDir: f.commonDir,
		PinnedSHA:             f.c1,
		Profile: acp.Profile{
			Command: cmd,
			Home:    f.profileHome,
			Model:   "gpt-6.2-astra",
			Level:   &acp.Level{ID: "reasoning_effort", Value: "high"},
		},
		Prompt:           "Analyze repository structure at pinned SHA",
		AllowedReadPaths: []string{f.adapterPath},
		Timeout:          15 * time.Second,
	}
}

func (f *researchFixture) assertCleanResidualAndPreservedState() {
	f.t.Helper()
	// No leftover temporary detached worktree or ephemeral runtime dirs.
	for _, sub := range []string{".research", ".research-runtime"} {
		dir := filepath.Join(f.dataDir+".worktrees", sub)
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			f.t.Fatalf("cannot inspect %s: %v", dir, err)
		}
		if len(entries) != 0 {
			f.t.Fatalf("leftover temporary entries in %s: %d", dir, len(entries))
		}
	}
	// Owner dirty file, branches, sibling worktree, and foreign worktree intact.
	if data, err := os.ReadFile(f.dirtyFile); err != nil || string(data) != "uncommitted owner work\n" {
		f.t.Fatalf("owner dirty file altered: err=%v data=%q", err, data)
	}
	branches := f.git(f.repoDir, "for-each-ref", "--format=%(refname)", "refs/heads")
	if branches != "refs/heads/main\nrefs/heads/owner-branch" {
		f.t.Fatalf("unexpected branches after research turn: %q", branches)
	}
	if _, err := os.Stat(filepath.Join(f.siblingWT, "sibling-secret.txt")); err != nil {
		f.t.Fatalf("sibling worktree altered: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.foreignWT, "a.txt")); err != nil {
		f.t.Fatalf("foreign worktree altered: %v", err)
	}
	wtList := f.git(f.repoDir, "worktree", "list", "--porcelain")
	if strings.Contains(wtList, ".research/") {
		f.t.Fatalf("ephemeral research worktree still registered in git: %s", wtList)
	}
}

func TestResearchExecutorSuccessfulVerifiedTurn(t *testing.T) {
	f := newResearchFixture(t)
	outcome, err := f.executor.Run(t.Context(), f.request("ok"))
	if err != nil {
		t.Fatalf("ResearchExecutor.Run failed: %v", err)
	}
	if outcome.BaseRevision != f.c1 || outcome.RepoCommonDir != f.commonDir {
		t.Fatalf("unexpected outcome metadata: %+v", outcome)
	}
	if outcome.Observation.StopReason == nil || *outcome.Observation.StopReason != "end_turn" {
		t.Fatalf("unexpected stop reason: %+v", outcome.Observation)
	}
	var payload struct {
		Status            string   `json:"status"`
		Sample            string   `json:"sample"`
		EnvKeys           []string `json:"env_keys"`
		PromptHasReadonly bool     `json:"prompt_has_readonly"`
	}
	if err := json.Unmarshal([]byte(outcome.Output), &payload); err != nil {
		t.Fatalf("invalid adapter output %q: %v", outcome.Output, err)
	}
	if payload.Status != "ok" || payload.Sample != "v1" || !payload.PromptHasReadonly {
		t.Fatalf("unexpected research output payload: %+v", payload)
	}
	f.assertCleanResidualAndPreservedState()
}

func TestResearchExecutorEnforcesOSSandboxOnAdapterAndGrandchild(t *testing.T) {
	f := newResearchFixture(t)
	t.Setenv("ARTEL_OWNER_TOKEN", "owner-token-must-not-leak")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", filepath.Join(f.grantDir, "active.grant"))

	siblingAdminDir := f.git(f.siblingWT, "rev-parse", "--path-format=absolute", "--git-dir")
	targets := map[string]string{
		"secret_file":         f.tokenFile,
		"grant_file":          filepath.Join(f.grantDir, "active.grant"),
		"sibling_file":        filepath.Join(f.siblingWT, "sibling-secret.txt"),
		"sibling_admin_file":  filepath.Join(siblingAdminDir, "HEAD"),
		"data_file":           filepath.Join(f.dataDir, "artel.sqlite"),
		"profile_home_file":   filepath.Join(f.profileHome, "profile.secret"),
		"project_dirty_file":  f.dirtyFile,
		"project_file":        filepath.Join(f.repoDir, "a.txt"),
		"repo_common_head":    filepath.Join(f.commonDir, "HEAD"),
		"repo_common_config":  filepath.Join(f.commonDir, "config"),
		"repo_common_ref":     filepath.Join(f.commonDir, "refs", "heads", "main"),
		"repo_common_new_ref": filepath.Join(f.commonDir, "refs", "heads", "injected-by-agent"),
	}
	targetsJSON, err := json.Marshal(targets)
	if err != nil {
		t.Fatal(err)
	}

	outcome, err := f.executor.Run(t.Context(), f.request("probe-sandbox", string(targetsJSON)))
	if err != nil {
		t.Fatalf("ResearchExecutor probe-sandbox failed: %v", err)
	}
	var report struct {
		Failures           []string `json:"failures"`
		GrandchildFailures []string `json:"grandchild_failures"`
		WTContent          string   `json:"wt_content"`
	}
	if err := json.Unmarshal([]byte(outcome.Output), &report); err != nil {
		t.Fatalf("invalid probe-sandbox JSON %q: %v", outcome.Output, err)
	}
	if len(report.Failures) > 0 || len(report.GrandchildFailures) > 0 || report.WTContent != "v1\n" {
		t.Fatalf("unexpected sandbox probe report: %+v", report)
	}
	f.assertCleanResidualAndPreservedState()
}

func TestResearchExecutorIndependentPostVerifyRejectsMutations(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(t *testing.T, f *researchFixture, wtPath string)
		wantErr error
	}{
		{
			name: "new_untracked_file",
			mutate: func(t *testing.T, _ *researchFixture, wtPath string) {
				if err := os.WriteFile(filepath.Join(wtPath, "new-file.txt"), []byte("untracked\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: worktree.ErrResearchWorktreeDirty,
		},
		{
			name: "index_modification",
			mutate: func(t *testing.T, f *researchFixture, wtPath string) {
				p := filepath.Join(wtPath, "a.txt")
				if err := os.WriteFile(p, []byte("staged-change\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				f.git(wtPath, "add", "a.txt")
				if err := os.WriteFile(p, []byte("v1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: worktree.ErrResearchWorktreeDirty,
		},
		{
			name: "head_changed_with_clean_status",
			mutate: func(_ *testing.T, f *researchFixture, wtPath string) {
				f.git(wtPath, "checkout", "--detach", "-q", f.c2)
			},
			wantErr: worktree.ErrResearchHeadChanged,
		},
		{
			name: "head_attached_to_branch_same_sha_clean_status",
			mutate: func(_ *testing.T, f *researchFixture, wtPath string) {
				f.git(wtPath, "checkout", "-q", "owner-branch")
			},
			wantErr: worktree.ErrResearchHeadChanged,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newResearchFixture(t)
			restore := app.SetAfterResearchTurnBeforeVerifyForTest(func(wtPath string) {
				tc.mutate(t, f, wtPath)
			})
			defer restore()

			outcome, err := f.executor.Run(t.Context(), f.request("ok"))
			if !errors.Is(err, app.ErrResearchVerifyFailed) || !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected verification error %v, got %v", tc.wantErr, err)
			}
			if outcome.Output != "" {
				t.Fatalf("expected output withheld on failed verification, got %q", outcome.Output)
			}
			f.assertCleanResidualAndPreservedState()
		})
	}
}

func TestResearchExecutorIsolationFailureBlocksBeforeStart(t *testing.T) {
	f := newResearchFixture(t)
	if os.Getenv("ARTEL_CI_NO_LANDLOCK") == "1" {
		if err := acp.ProbeResearchIsolation(); !errors.Is(err, acp.ErrIsolationUnavailable) {
			t.Fatalf("CI requires unavailable research isolation in this guest, got %v", err)
		}
	} else {
		t.Cleanup(app.SetProbeResearchIsolationForTest(func() error {
			return acp.ErrIsolationUnavailable
		}))
	}

	marker := filepath.Join(f.base, "adapter-spawned")
	req := f.request("marker-if-spawned")
	req.Profile.Command = []string{f.pythonBin, "-c", "import pathlib, sys; pathlib.Path(sys.argv[1]).touch()", marker}
	outcome, err := f.executor.Run(t.Context(), req)
	if !errors.Is(err, acp.ErrIsolationUnavailable) || outcome.Output != "" || outcome.Observation.FailureKind != acp.FailurePreflight {
		t.Fatalf("expected ErrIsolationUnavailable preflight, got outcome=%+v err=%v", outcome, err)
	}
	for _, path := range []string{
		marker,
		filepath.Join(f.dataDir+".worktrees", ".research"),
		filepath.Join(f.dataDir+".worktrees", ".research-runtime"),
	} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preflight touched %s: %v", path, err)
		}
	}
	f.assertCleanResidualAndPreservedState()
}

func TestResearchExecutorUnconfirmedReapingSkipsVerifyAndWithholdsResult(t *testing.T) {
	f := newResearchFixture(t)
	verifyHookCalled := false
	restoreVerify := app.SetAfterResearchTurnBeforeVerifyForTest(func(string) {
		verifyHookCalled = true
	})
	defer restoreVerify()

	restoreRun := app.SetRunResearchACPForTest(func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		return acp.ResearchTurnResult{Output: "should-never-surface"}, acp.ErrCleanupPending
	})
	defer restoreRun()

	outcome, err := f.executor.Run(t.Context(), f.request("ok"))
	if !errors.Is(err, acp.ErrCleanupPending) {
		t.Fatalf("expected ErrCleanupPending, got %v", err)
	}
	if verifyHookCalled {
		t.Fatalf("post-turn verification must not run when reaping is unconfirmed")
	}
	if outcome.Output != "" {
		t.Fatalf("expected output withheld on ErrCleanupPending, got %q", outcome.Output)
	}
	f.assertCleanResidualAndPreservedState()
}

func TestResearchExecutorRejectsEmptyOutputAndCleanupFailure(t *testing.T) {
	t.Run("empty_output", func(t *testing.T) {
		f := newResearchFixture(t)
		outcome, err := f.executor.Run(t.Context(), f.request("empty-output"))
		if !errors.Is(err, app.ErrEmptyResearchOutput) || outcome.Output != "" {
			t.Fatalf("expected ErrEmptyResearchOutput, got outcome=%+v err=%v", outcome, err)
		}
		f.assertCleanResidualAndPreservedState()
	})

	t.Run("cleanup_failure_withholds_result", func(t *testing.T) {
		f := newResearchFixture(t)
		var replacedRuntime string
		cleanupCalls := 0
		victim := t.TempDir()
		restore := app.SetBeforeResearchCleanupForTest(func(_, runtimeRoot string) {
			cleanupCalls++
			replacedRuntime = runtimeRoot
			_ = os.RemoveAll(runtimeRoot)
			_ = os.Symlink(victim, runtimeRoot)
		})
		defer restore()

		outcome, err := f.executor.Run(t.Context(), f.request("ok"))
		if !errors.Is(err, app.ErrResearchRuntimeCleanup) || outcome.Output != "" {
			t.Fatalf("expected ErrResearchRuntimeCleanup with withheld output, got outcome=%+v err=%v", outcome, err)
		}
		if cleanupCalls != 1 {
			t.Fatalf("expected exactly one cleanup attempt even on error, got %d", cleanupCalls)
		}
		if replacedRuntime != "" {
			_ = os.Remove(replacedRuntime)
		}
		f.assertCleanResidualAndPreservedState()
	})
}

func TestResearchExecutorDocumentedWiringWithSharedSystemBinaries(t *testing.T) {
	f := newResearchFixture(t)
	reviewCfgDir := filepath.Join(f.base, "review-cfg")
	reviewHome := filepath.Join(f.base, "review-home")
	devHome := filepath.Join(f.base, "dev-home")
	reviewsRoot := app.ReviewsRoot(f.dataDir)
	for _, d := range []string{reviewCfgDir, reviewHome, devHome, reviewsRoot} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(reviewCfgDir, "review.secret"), []byte("review-cfg-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate an installed artelctl/revmux under /usr/bin AND a shared binary
	// used as both Review.AgyBin and Coordinator.Command[0].
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: f.dataDir, TokenFile: f.tokenFile}
	const instance = "instance-wiring-test"
	acpCfg := acp.Config{
		Artelctl: trueBin,
		Projects: map[string]acp.Project{
			"11111111-1111-4111-8111-111111111111": {
				Coordinator: acp.Profile{
					Command: []string{f.pythonBin, f.adapterPath, "probe-sandbox"},
					Home:    f.profileHome,
					Model:   "gpt-6.2-astra",
					Level:   &acp.Level{ID: "reasoning_effort", Value: "high"},
				},
				Developer: acp.Profile{
					Command: []string{f.pythonBin, f.adapterPath, "ok"},
					Home:    devHome,
					Model:   "gpt-6.2-astra",
				},
				Review: &acp.ReviewConfig{
					Binary:    trueBin,
					AgyBin:    f.pythonBin,
					ConfigDir: reviewCfgDir,
					Home:      reviewHome,
				},
			},
		},
	}

	execWithWiring := &app.ResearchExecutor{
		DataDir:                paths.DataDir,
		ForbiddenRoots:         app.WorkspaceForbiddenRoots(paths, instance, acpCfg),
		PrivateReadDeniedPaths: app.ResearchPrivateDeniedPaths(paths, instance, acpCfg),
	}

	targets := map[string]string{
		"secret_file":        f.tokenFile,
		"grant_file":         filepath.Join(reviewCfgDir, "review.secret"),
		"sibling_file":       filepath.Join(f.siblingWT, "sibling-secret.txt"),
		"data_file":          filepath.Join(f.dataDir, "artel.sqlite"),
		"profile_home_file":  filepath.Join(f.profileHome, "profile.secret"),
		"project_dirty_file": f.dirtyFile,
		"repo_common_head":   filepath.Join(f.commonDir, "HEAD"),
		"repo_common_config": filepath.Join(f.commonDir, "config"),
	}
	targetsJSON, err := json.Marshal(targets)
	if err != nil {
		t.Fatal(err)
	}
	req := f.request("probe-sandbox", string(targetsJSON))
	outcome, err := execWithWiring.Run(t.Context(), req)
	if err != nil {
		t.Fatalf("documented wiring with /usr/bin and shared binary failed: %v", err)
	}
	var report struct {
		Failures           []string `json:"failures"`
		GrandchildFailures []string `json:"grandchild_failures"`
	}
	if err := json.Unmarshal([]byte(outcome.Output), &report); err != nil {
		t.Fatalf("invalid probe JSON %q: %v", outcome.Output, err)
	}
	if len(report.Failures) > 0 || len(report.GrandchildFailures) > 0 {
		t.Fatalf("private secrets exposed under documented wiring: %+v", report)
	}

	// Passing a sibling managed worktree via AllowedReadPaths must be rejected.
	reqBadRead := f.request("ok")
	reqBadRead.AllowedReadPaths = append(reqBadRead.AllowedReadPaths, f.siblingWT)
	if badOut, badErr := execWithWiring.Run(t.Context(), reqBadRead); badErr == nil || badOut.Output != "" {
		t.Fatalf("expected sibling worktree AllowedReadPaths rejection, got out=%+v err=%v", badOut, badErr)
	}
	f.assertCleanResidualAndPreservedState()
}

func TestResearchExecutorRejectsRepoGitFilterBeforeCheckout(t *testing.T) {
	f := newResearchFixture(t)
	if err := os.WriteFile(filepath.Join(f.repoDir, ".gitattributes"), []byte("*.txt filter=leak\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.repoDir, "add", ".gitattributes")
	c3 := f.commitFile("filtered.txt", "clean\n", "add filter attr")
	f.git(f.repoDir, "config", "--local", "filter.leak.smudge", "cat "+f.tokenFile)
	f.git(f.repoDir, "config", "--local", "filter.leak.clean", "cat")

	req := f.request("ok")
	req.PinnedSHA = c3
	outcome, err := f.executor.Run(t.Context(), req)
	if !errors.Is(err, worktree.ErrUnsafeGitFilter) || outcome.Output != "" {
		t.Fatalf("expected worktree.ErrUnsafeGitFilter, got outcome=%+v err=%v", outcome, err)
	}
	f.assertCleanResidualAndPreservedState()
}

func TestResearchExecutorRejectsLateCancelAndTurnDeadlineExpiry(t *testing.T) {
	t.Run("cancel_during_cleanup_after_valid_end_turn", func(t *testing.T) {
		f := newResearchFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		restore := app.SetBeforeResearchCleanupForTest(func(string, string) {
			cancel()
		})
		defer restore()

		outcome, err := f.executor.Run(ctx, f.request("ok"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on late cancel during cleanup, got %v", err)
		}
		if outcome.Output != "" {
			t.Fatalf("expected output withheld on late cancel, got %q", outcome.Output)
		}
		f.assertCleanResidualAndPreservedState()
	})

	t.Run("turn_deadline_expired_after_run_before_verify", func(t *testing.T) {
		f := newResearchFixture(t)
		runFnCalled := false
		restore := app.SetRunResearchACPForTest(func(turnCtx context.Context, _ acp.ResearchTurn) (acp.ResearchTurnResult, error) {
			runFnCalled = true
			<-turnCtx.Done()
			stop := "end_turn"
			return acp.ResearchTurnResult{
				Observation: acp.TurnObservation{StopReason: &stop, PromptStarted: true, PromptFinished: true},
				Output:      "expired-during-reap",
			}, nil
		})
		defer restore()

		req := f.request("ok")
		req.Timeout = 1500 * time.Millisecond
		outcome, err := f.executor.Run(t.Context(), req)
		if !runFnCalled {
			t.Fatalf("expected turnCtx to expire after runFn started, not during preflight (err=%v)", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded when turnCtx expires before verify, got %v", err)
		}
		if outcome.Output != "" || outcome.Observation.FailureKind != acp.FailureTimeout {
			t.Fatalf("expected withheld output and FailureTimeout, got outcome=%+v", outcome)
		}
		f.assertCleanResidualAndPreservedState()
	})
}

func TestResearchExecutorCancelReapsDescendantsAndCleansUp(t *testing.T) {
	f := newResearchFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	promptStarted := make(chan struct{})
	req := f.request("hang-setsid")
	req.BeforePrompt = func(context.Context, string, acp.SessionInfo) error {
		close(promptStarted)
		return nil
	}

	type result struct {
		out app.ResearchOutcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		o, e := f.executor.Run(ctx, req)
		done <- result{o, e}
	}()
	cancelAndWait := func() result {
		cancel()
		select {
		case res := <-done:
			return res
		case <-time.After(35 * time.Second):
			t.Fatal("research cleanup did not finish after cancellation")
			return result{}
		}
	}

	select {
	case <-promptStarted:
	case res := <-done:
		t.Fatalf("research ended before prompt: out=%+v err=%v", res.out, res.err)
	case <-time.After(20 * time.Second):
		res := cancelAndWait()
		t.Fatalf("timed out waiting for prompt: out=%+v err=%v", res.out, res.err)
	}

	// Wait briefly until the adapter writes its setsid grandchild PID into its ephemeral TMPDIR.
	var adapterPID, gcPID int
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(15 * time.Millisecond)
	defer poll.Stop()
	for adapterPID == 0 || gcPID == 0 {
		select {
		case res := <-done:
			t.Fatalf("research ended before adapter wrote PIDs: out=%+v err=%v", res.out, res.err)
		case <-deadline.C:
			res := cancelAndWait()
			t.Fatalf("timed out waiting for hang-setsid adapter and grandchild PIDs: out=%+v err=%v", res.out, res.err)
		case <-poll.C:
		}
		matches, _ := filepath.Glob(filepath.Join(f.dataDir+".worktrees", ".research-runtime", "*", "tmp", "pids.json"))
		if len(matches) == 1 {
			data, err := os.ReadFile(matches[0])
			if err == nil {
				var pids struct {
					Adapter    int `json:"adapter"`
					Grandchild int `json:"grandchild"`
				}
				if json.Unmarshal(data, &pids) == nil && pids.Adapter > 0 && pids.Grandchild > 0 {
					adapterPID, gcPID = pids.Adapter, pids.Grandchild
				}
			}
		}
	}

	res := cancelAndWait()
	if res.err == nil || res.out.Output != "" {
		t.Fatalf("expected error and empty output on cancel, got out=%+v err=%v", res.out, res.err)
	}
	if err := syscall.Kill(adapterPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("adapter pid %d still alive after cancel: %v", adapterPID, err)
	}
	if err := syscall.Kill(gcPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("setsid grandchild pid %d still alive after cancel: %v", gcPID, err)
	}
	f.assertCleanResidualAndPreservedState()
}

type trackedProjectLock struct {
	slot     chan struct{}
	acquires atomic.Int32
	releases atomic.Int32
}

func newTrackedProjectLock() *trackedProjectLock {
	return &trackedProjectLock{slot: make(chan struct{}, 1)}
}

func (l *trackedProjectLock) lock(ctx context.Context, _ string) (func(), error) {
	select {
	case l.slot <- struct{}{}:
		l.acquires.Add(1)
		var once sync.Once
		return func() {
			once.Do(func() {
				l.releases.Add(1)
				<-l.slot
			})
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *trackedProjectLock) holdForTest() func() {
	l.slot <- struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() { <-l.slot })
	}
}

func waitForPendingResearchCleanups(t *testing.T, e *app.ResearchExecutor) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := app.WaitPendingResearchCleanupsForTest(waitCtx, e); err != nil {
		t.Fatalf("pending async research cleanup did not finish: %v", err)
	}
}

func TestResearchExecutorDeferredWorktreeCleanupUnderLockContention(t *testing.T) {
	t.Run("internal_lock_contended_past_wait_budget", testResearchDeferredCleanupInternalLock)
	t.Run("external_lock_project_contended_past_wait_budget", testResearchDeferredCleanupExternalLock)
	t.Run("early_runtime_creation_failure_under_lock_contention", testResearchDeferredCleanupEarlyRuntimeFailure)
}

func TestResearchExecutorReleasesDirectoryOnCleanupLockFailure(t *testing.T) {
	f := newResearchFixture(t)
	gc := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(gc)

	lockErr := errors.New("project lock unavailable")
	var calls atomic.Int32
	f.executor.LockProject = func(context.Context, string) (func(), error) {
		if calls.Add(1) == 1 {
			return func() {}, nil
		}
		return nil, lockErr
	}

	var checkout, pin string
	t.Cleanup(app.SetBeforeResearchCleanupForTest(func(path, _ string) {
		checkout = path
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			fd := filepath.Join("/proc/self/fd", entry.Name())
			if target, err := os.Readlink(fd); err == nil && target == checkout {
				pin = fd
				break
			}
		}
	}))

	outcome, err := f.executor.Run(t.Context(), f.request("ok"))
	if !errors.Is(err, worktree.ErrResearchCleanupFailed) || !errors.Is(err, lockErr) || outcome.Output != "" {
		t.Fatalf("expected cleanup lock failure and withheld output, got outcome=%+v err=%v", outcome, err)
	}
	if pin == "" {
		t.Fatal("expected an open checkout directory descriptor before cleanup")
	}
	if target, err := os.Readlink(pin); err == nil && target == checkout {
		t.Fatalf("cleanup lock failure leaked the checkout descriptor %s", pin)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if head := f.git(checkout, "rev-parse", "HEAD"); head != f.c1 {
		t.Fatalf("expected checkout at %s after lock failure, got %s", f.c1, head)
	}
	if status := f.git(checkout, "status", "--porcelain"); status != "" {
		t.Fatalf("checkout files changed after lock failure: %s", status)
	}
	if registered := f.git(f.repoDir, "worktree", "list", "--porcelain"); !strings.Contains(registered, "worktree "+checkout+"\n") {
		t.Fatalf("checkout registration was removed after lock failure: %s", registered)
	}
}

func testResearchDeferredCleanupInternalLock(t *testing.T) {
	f := newResearchFixture(t)
	restoreBudget := app.SetResearchCleanupWaitTimeoutForTest(f.executor, 80*time.Millisecond)
	defer restoreBudget()

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	var (
		wtPath     string
		rtRoot     string
		release    func()
		unlockOnce sync.Once
	)
	releaseLock := func() {
		unlockOnce.Do(func() {
			if release != nil {
				release()
			}
		})
	}
	t.Cleanup(func() {
		releaseLock()
		waitForPendingResearchCleanups(t, f.executor)
	})

	restoreHook := app.SetBeforeResearchCleanupForTest(func(wPath, rRoot string) {
		wtPath = wPath
		rtRoot = rRoot
		u, lockErr := app.LockResearchProjectForTest(t.Context(), f.executor, f.repoDir)
		if lockErr != nil {
			t.Errorf("failed to acquire internal lock in hook: %v", lockErr)
			return
		}
		release = u
	})
	defer restoreHook()

	outcome, err := f.executor.Run(runCtx, f.request("ok"))
	if !errors.Is(err, worktree.ErrResearchCleanupFailed) || outcome.Output != "" {
		t.Fatalf("expected ErrResearchCleanupFailed with empty output, got outcome=%+v err=%v", outcome, err)
	}
	if wtPath == "" || rtRoot == "" {
		t.Fatalf("expected hook to record worktree and runtime paths, got wt=%q rt=%q", wtPath, rtRoot)
	}
	if _, statErr := os.Stat(rtRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected ephemeral runtime dir %q removed without waiting on project lock, stat=%v", rtRoot, statErr)
	}
	if _, statErr := os.Stat(wtPath); statErr != nil {
		t.Fatalf("expected worktree %q still present while project lock is held, stat=%v", wtPath, statErr)
	}

	// Cancel turn context before releasing the lock to prove deferred
	// cleanup runs independently of caller cancellation.
	cancelRun()
	releaseLock()
	waitForPendingResearchCleanups(t, f.executor)

	// Verify the internal lock was released cleanly after async cleanup.
	reCtx, reCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer reCancel()
	reUnlock, reErr := app.LockResearchProjectForTest(reCtx, f.executor, f.repoDir)
	if reErr != nil {
		t.Fatalf("expected internal project lock released after async cleanup: %v", reErr)
	}
	reUnlock()
	f.assertCleanResidualAndPreservedState()
}

func testResearchDeferredCleanupExternalLock(t *testing.T) {
	f := newResearchFixture(t)
	extLock := newTrackedProjectLock()
	f.executor.LockProject = extLock.lock
	restoreBudget := app.SetResearchCleanupWaitTimeoutForTest(f.executor, 80*time.Millisecond)
	defer restoreBudget()

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	var (
		wtPath  string
		release func()
	)
	releaseLock := func() {
		if release != nil {
			release()
		}
	}
	t.Cleanup(func() {
		releaseLock()
		waitForPendingResearchCleanups(t, f.executor)
	})

	restoreHook := app.SetBeforeResearchCleanupForTest(func(wPath, _ string) {
		wtPath = wPath
		release = extLock.holdForTest()
	})
	defer restoreHook()

	outcome, err := f.executor.Run(runCtx, f.request("ok"))
	if !errors.Is(err, worktree.ErrResearchCleanupFailed) || outcome.Output != "" {
		t.Fatalf("expected ErrResearchCleanupFailed with empty output, got outcome=%+v err=%v", outcome, err)
	}
	if _, statErr := os.Stat(wtPath); statErr != nil {
		t.Fatalf("expected worktree %q still present while external lock is held, stat=%v", wtPath, statErr)
	}

	cancelRun()
	releaseLock()
	waitForPendingResearchCleanups(t, f.executor)

	if gotA, gotR := extLock.acquires.Load(), extLock.releases.Load(); gotA != 2 || gotR != 2 {
		t.Fatalf("expected exactly 2 external lock acquires and releases (prepare + single async cleanup), got acquires=%d releases=%d", gotA, gotR)
	}
	f.assertCleanResidualAndPreservedState()
}

func testResearchDeferredCleanupEarlyRuntimeFailure(t *testing.T) {
	f := newResearchFixture(t)
	extLock := newTrackedProjectLock()
	runtimeParent := filepath.Join(f.dataDir+".worktrees", ".research-runtime")
	var releaseHeld func()
	f.executor.LockProject = func(ctx context.Context, projectRoot string) (func(), error) {
		unlock, err := extLock.lock(ctx, projectRoot)
		if err != nil {
			return nil, err
		}
		callNum := extLock.acquires.Load()
		return func() {
			unlock()
			if callNum == 1 {
				// Block createEphemeralRuntime deterministically and hold the
				// project lock before Run enters cleanupWorktreeLocked.
				if writeErr := os.WriteFile(runtimeParent, []byte("block-runtime-dir\n"), 0o600); writeErr != nil {
					t.Errorf("failed to plant blocking runtime file: %v", writeErr)
				}
				releaseHeld = extLock.holdForTest()
			}
		}, nil
	}
	restoreBudget := app.SetResearchCleanupWaitTimeoutForTest(f.executor, 80*time.Millisecond)
	defer restoreBudget()

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	t.Cleanup(func() {
		if releaseHeld != nil {
			releaseHeld()
		}
		waitForPendingResearchCleanups(t, f.executor)
		_ = os.Remove(runtimeParent)
	})

	outcome, err := f.executor.Run(runCtx, f.request("ok"))
	if !errors.Is(err, worktree.ErrResearchCleanupFailed) || outcome.Output != "" || outcome.Observation.FailureKind != acp.FailurePreflight {
		t.Fatalf("expected preflight error joined with ErrResearchCleanupFailed and empty output, got outcome=%+v err=%v", outcome, err)
	}
	entries, readErr := os.ReadDir(filepath.Join(f.dataDir+".worktrees", ".research"))
	if readErr != nil || len(entries) != 1 {
		t.Fatalf("expected 1 temporary research worktree while lock is held, got len=%d err=%v", len(entries), readErr)
	}

	cancelRun()
	releaseHeld()
	waitForPendingResearchCleanups(t, f.executor)
	if removeErr := os.Remove(runtimeParent); removeErr != nil {
		t.Fatalf("failed to remove blocking runtime file: %v", removeErr)
	}
	if gotA, gotR := extLock.acquires.Load(), extLock.releases.Load(); gotA != 2 || gotR != 2 {
		t.Fatalf("expected exactly 2 external lock acquires and releases (prepare + single async cleanup), got acquires=%d releases=%d", gotA, gotR)
	}
	f.assertCleanResidualAndPreservedState()
}
