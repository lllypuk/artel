package app_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
)

type detachedCheckRepoFixture struct {
	repoDir     string
	checkoutDir string
	baseSHA     string
	headSHA     string
}

func setupDetachedCheckRepo(t *testing.T) detachedCheckRepoFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(root, "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, repoDir, "init", "-b", "main")
	runDeliveryGit(t, repoDir, "config", "user.name", "Artel Test")
	runDeliveryGit(t, repoDir, "config", "user.email", "test@artel.local")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, repoDir, "add", "README.md")
	runDeliveryGit(t, repoDir, "commit", "-m", "base")
	baseSHA := strings.TrimSpace(runDeliveryGit(t, repoDir, "rev-parse", "HEAD"))

	if err := os.WriteFile(filepath.Join(repoDir, "combined.txt"), []byte("a+b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, repoDir, "add", "combined.txt")
	runDeliveryGit(t, repoDir, "commit", "-m", "assembled")
	headSHA := strings.TrimSpace(runDeliveryGit(t, repoDir, "rev-parse", "HEAD"))
	runDeliveryGit(t, repoDir, "branch", "other", headSHA)

	checkoutDir := filepath.Join(root, "detached-checkout")
	runDeliveryGit(t, repoDir, "worktree", "add", "--detach", checkoutDir, headSHA)
	t.Cleanup(func() {
		// #nosec G204 -- Fixed local git command removing temporary test worktree.
		cmd := exec.CommandContext(context.Background(), "git", "-C", repoDir, "worktree", "remove", "--force", checkoutDir)
		_ = cmd.Run()
	})
	return detachedCheckRepoFixture{
		repoDir:     repoDir,
		checkoutDir: checkoutDir,
		baseSHA:     baseSHA,
		headSHA:     headSHA,
	}
}

func writeCheckScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	// #nosec G306 -- Test fixture executable check script inside private temp dir.
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTrustedDeliveryUnitCheckRunnerRejectionAndIntegrity(t *testing.T) {
	// Observable failure: an unconfigured/foreign project, unknown check name,
	// repo-local executable, attached HEAD, broken Git checkout, or a check that
	// switches HEAD back to BaseRevision and exits 0 could falsely produce
	// ChecksPassed=true or launch an untrusted binary.
	fx := setupDetachedCheckRepo(t)
	scriptsDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(scriptsDir, "ran.marker")
	okScript := writeCheckScript(t, scriptsDir, "ok.sh", `printf ran >> "`+marker+`"`)
	tamperScript := writeCheckScript(t, scriptsDir, "tamper-head.sh", `git checkout --detach "`+fx.baseSHA+`" && exit 0`)
	attachScript := writeCheckScript(t, scriptsDir, "attach-head.sh", `git checkout other && exit 0`)
	repoScript := writeCheckScript(t, fx.repoDir, "in-repo.sh", `printf repo >> "`+marker+`"`)
	symlinkToRepo := filepath.Join(scriptsDir, "link-to-repo.sh")
	if err := os.Symlink(repoScript, symlinkToRepo); err != nil {
		t.Fatal(err)
	}

	projectID := uuid.NewV4().String()
	foreignProjectID := uuid.NewV4().String()
	runner := app.NewTrustedDeliveryUnitCheckRunner(map[string]app.ProjectDeliveryChecks{
		projectID: {
			Default: "smoke",
			Timeout: 5 * time.Second,
			Checks: map[string]app.DeliveryUnitCheckSpec{
				"smoke":        {Command: []string{okScript}},
				"tamper":       {Command: []string{tamperScript}},
				"attach":       {Command: []string{attachScript}},
				"in_repo":      {Command: []string{repoScript}},
				"link_in_repo": {Command: []string{symlinkToRepo}},
			},
		},
	})
	baseReq := app.DeliveryUnitVerifyRequest{
		ProjectID:         projectID,
		ProjectRoot:       fx.repoDir,
		BaseRevision:      fx.baseSHA,
		AssembledRevision: fx.headSHA,
		Workdir:           fx.checkoutDir,
	}

	// Foreign project and unknown check name fail closed without running any script.
	foreignReq := baseReq
	foreignReq.ProjectID = foreignProjectID
	_, err = runner.RunChecks(t.Context(), foreignReq)
	assertDomainErrCode(t, err, "conflict")

	_, err = runner.RunNamedCheck(t.Context(), baseReq, "unknown_check")
	assertDomainErrCode(t, err, "conflict")

	// Executables inside the repository or symlinked into it fail closed before launch.
	_, err = runner.RunNamedCheck(t.Context(), baseReq, "in_repo")
	assertDomainErrCode(t, err, "conflict")
	_, err = runner.RunNamedCheck(t.Context(), baseReq, "link_in_repo")
	assertDomainErrCode(t, err, "conflict")

	// Pre-run revision mismatch rejects before launch.
	wrongSHA := baseReq
	wrongSHA.AssembledRevision = fx.baseSHA
	_, err = runner.RunChecks(t.Context(), wrongSHA)
	assertDomainErrCode(t, err, "conflict")

	// Attached branch checkout (not detached) rejects before launch.
	attachedReq := baseReq
	attachedReq.Workdir = fx.repoDir
	_, err = runner.RunChecks(t.Context(), attachedReq)
	assertDomainErrCode(t, err, "conflict")

	// Non-git / broken git directory fails as a Git verification conflict, not detached HEAD.
	notGitDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	brokenReq := baseReq
	brokenReq.Workdir = notGitDir
	_, err = runner.RunChecks(t.Context(), brokenReq)
	assertDomainErrCode(t, err, "conflict")

	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("rejected checks must never execute script; marker stat err=%v", statErr)
	}

	// A check that switches HEAD to BaseRevision and exits 0 must never pass.
	out, err := runner.RunNamedCheck(t.Context(), baseReq, "tamper")
	assertDomainErrCode(t, err, "conflict")
	if out.Passed {
		t.Fatalf("HEAD-tampering check must never return Passed=true")
	}
	// Restore detached checkout to headSHA and also verify attaching HEAD to a branch fails.
	runDeliveryGit(t, fx.checkoutDir, "checkout", "--detach", fx.headSHA)
	out, err = runner.RunNamedCheck(t.Context(), baseReq, "attach")
	assertDomainErrCode(t, err, "conflict")
	if out.Passed {
		t.Fatalf("branch-attaching check must never return Passed=true")
	}
}

func TestTrustedDeliveryUnitCheckRunnerFailureVsLaunchEnvAndSecrets(t *testing.T) {
	// Observable failure: a normal nonzero check exit could be confused with a
	// missing-binary launch failure, owner environment variables could leak into
	// the check process, or secrets printed to stdout/stderr could be stored in
	// ChecksSummary.
	fx := setupDetachedCheckRepo(t)
	scriptsDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const ownerEnvName = "ARTEL_TEST_OWNER_ENV"
	const ownerEnvVal = "owner-sentinel-env-value"
	const outputMarker = "REDACTED_OUTPUT_MARKER_987654"
	t.Setenv(ownerEnvName, ownerEnvVal)

	envDump := filepath.Join(scriptsDir, "env.dump")
	okWithSecretOut := writeCheckScript(t, scriptsDir, "ok-secret.sh", `
env > "`+envDump+`"
printf 'stdout %s\n' "`+outputMarker+`"
printf 'stderr %s\n' "`+outputMarker+`" >&2
exit 0
`)
	failCheck := writeCheckScript(t, scriptsDir, "fail.sh", `
printf 'fail marker %s\n' "`+outputMarker+`" >&2
exit 7
`)
	signalCheck := writeCheckScript(t, scriptsDir, "sig.sh", `kill -9 $$`)
	nonExec := filepath.Join(scriptsDir, "not-exec.sh")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	projectID := uuid.NewV4().String()
	runner := app.NewTrustedDeliveryUnitCheckRunner(map[string]app.ProjectDeliveryChecks{
		projectID: {
			Default: "ok",
			Timeout: 5 * time.Second,
			Checks: map[string]app.DeliveryUnitCheckSpec{
				"ok":       {Command: []string{okWithSecretOut}},
				"fail":     {Command: []string{failCheck}},
				"missing":  {Command: []string{filepath.Join(scriptsDir, "does-not-exist")}},
				"non_exec": {Command: []string{nonExec}},
				"signal":   {Command: []string{signalCheck}},
			},
		},
	})
	req := app.DeliveryUnitVerifyRequest{
		ProjectID:         projectID,
		ProjectRoot:       fx.repoDir,
		BaseRevision:      fx.baseSHA,
		AssembledRevision: fx.headSHA,
		Workdir:           fx.checkoutDir,
	}

	// Passing check hides stdout/stderr secrets and strips owner env vars.
	out, err := runner.RunNamedCheck(t.Context(), req, "ok")
	if err != nil || !out.Passed {
		t.Fatalf("expected passing check, got %+v err=%v", out, err)
	}
	if strings.Contains(out.Summary, outputMarker) {
		t.Fatalf("marker from stdout/stderr leaked into ChecksSummary: %q", out.Summary)
	}
	envBytes, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envBytes)
	if strings.Contains(envText, ownerEnvName) || strings.Contains(envText, ownerEnvVal) {
		t.Fatalf("owner environment variable leaked into check process:\n%s", envText)
	}
	if strings.Contains(envText, "HOME="+os.Getenv("HOME")+"\n") {
		t.Fatalf("owner HOME leaked into check process:\n%s", envText)
	}

	// Nonzero exit code is a clean negative check outcome (err == nil, Passed == false) without raw output.
	failOut, err := runner.RunNamedCheck(t.Context(), req, "fail")
	if err != nil || failOut.Passed {
		t.Fatalf("expected clean negative outcome for exit 7, got %+v err=%v", failOut, err)
	}
	if strings.Contains(failOut.Summary, outputMarker) || !strings.Contains(failOut.Summary, "exit 7") {
		t.Fatalf("unexpected failing summary: %q", failOut.Summary)
	}

	// Missing binary, non-executable file, and external signal termination return ErrDeliveryCheckLaunch.
	for _, name := range []string{"missing", "non_exec", "signal"} {
		res, launchErr := runner.RunNamedCheck(t.Context(), req, name)
		if !errors.Is(launchErr, app.ErrDeliveryCheckLaunch) || res.Passed {
			t.Fatalf("case %s: expected ErrDeliveryCheckLaunch, got out=%+v err=%v", name, res, launchErr)
		}
	}
}

func TestTrustedDeliveryUnitCheckRunnerTimeoutKillsDescendants(t *testing.T) {
	// Observable failure: a check that exceeds timeout leaves a background child
	// process alive or fails to report a timeout (unknown outcome).
	fx := setupDetachedCheckRepo(t)
	scriptsDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(scriptsDir, "child.pid")
	slowScript := writeCheckScript(t, scriptsDir, "slow.sh", `
sleep 60 &
child=$!
printf '%s\n' "$child" > "`+pidFile+`"
wait "$child"
`)

	projectID := uuid.NewV4().String()
	runner := app.NewTrustedDeliveryUnitCheckRunner(map[string]app.ProjectDeliveryChecks{
		projectID: {
			Default: "slow",
			Timeout: 300 * time.Millisecond,
			Checks: map[string]app.DeliveryUnitCheckSpec{
				"slow": {Command: []string{slowScript}},
			},
		},
	})
	req := app.DeliveryUnitVerifyRequest{
		ProjectID:         projectID,
		ProjectRoot:       fx.repoDir,
		BaseRevision:      fx.baseSHA,
		AssembledRevision: fx.headSHA,
		Workdir:           fx.checkoutDir,
	}

	out, err := runner.RunChecks(t.Context(), req)
	if out.Passed || !errors.Is(err, app.ErrDeliveryCheckTimeout) {
		t.Fatalf("expected ErrDeliveryCheckTimeout, got out=%+v err=%v", out, err)
	}
	assertDomainErrCode(t, err, "timeout")

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("expected child PID file written before timeout: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child PID %q: %v", string(rawPID), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		sigErr := syscall.Kill(childPID, 0)
		if errors.Is(sigErr, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("descendant process %d survived check timeout (kill 0 err=%v)", childPID, sigErr)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestNewDeliveryUnitCheckRunnerFromACPNilWhenUnconfigured(t *testing.T) {
	// Observable failure: wiring a non-nil check runner when no project declares
	// delivery_checks would change unconfigured daemon behavior.
	p := acp.Profile{Command: []string{"/test/adapter"}, Home: "/test/home", Model: "m"}
	cfg := acp.Config{
		Artelctl: "/test/artelctl",
		Projects: map[string]acp.Project{
			uuid.NewV4().String(): {Coordinator: p, Developer: p},
		},
	}
	if runner := app.NewDeliveryUnitCheckRunnerFromACP(cfg); runner != nil {
		t.Fatalf("expected nil runner when no project configures delivery_checks, got %+v", runner)
	}
}

func assertOutsideRepoBoundary(t *testing.T, projectRoot, checkoutDir, baseSHA, headSHA string) {
	t.Helper()
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(outsideDir, "ran.marker")
	inProjectScript := writeCheckScript(t, projectRoot, "repo-check.sh", `printf ran >> "`+marker+`"`)
	symlinkToProject := filepath.Join(outsideDir, "link-to-project.sh")
	if err := os.Symlink(inProjectScript, symlinkToProject); err != nil {
		t.Fatal(err)
	}
	symlinkedDir := filepath.Join(outsideDir, "link-dir")
	if err := os.Symlink(projectRoot, symlinkedDir); err != nil {
		t.Fatal(err)
	}
	outsideScript := writeCheckScript(t, outsideDir, "outside-ok.sh", `exit 0`)

	projectID := uuid.NewV4().String()
	runner := app.NewTrustedDeliveryUnitCheckRunner(map[string]app.ProjectDeliveryChecks{
		projectID: {
			Default: "outside",
			Timeout: 5 * time.Second,
			Checks: map[string]app.DeliveryUnitCheckSpec{
				"in_project":      {Command: []string{inProjectScript}},
				"symlink_file":    {Command: []string{symlinkToProject}},
				"symlink_dir_bin": {Command: []string{filepath.Join(symlinkedDir, "repo-check.sh")}},
				"outside":         {Command: []string{outsideScript}},
			},
		},
	})
	req := app.DeliveryUnitVerifyRequest{
		ProjectID:         projectID,
		ProjectRoot:       projectRoot,
		BaseRevision:      baseSHA,
		AssembledRevision: headSHA,
		Workdir:           checkoutDir,
	}

	for _, name := range []string{"in_project", "symlink_file", "symlink_dir_bin"} {
		out, runErr := runner.RunNamedCheck(t.Context(), req, name)
		assertDomainErrCode(t, runErr, "conflict")
		if out.Passed {
			t.Fatalf("%s must not pass", name)
		}
	}
	// Missing ProjectRoot must fail closed without launching even an outside script.
	reqNoRoot := req
	reqNoRoot.ProjectRoot = ""
	_, runErr := runner.RunChecks(t.Context(), reqNoRoot)
	assertDomainErrCode(t, runErr, "conflict")
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("in-project check must never execute; marker stat err=%v", statErr)
	}

	// Genuine executable outside repository still succeeds.
	out, err := runner.RunChecks(t.Context(), req)
	if err != nil || !out.Passed {
		t.Fatalf("expected outside check to pass, got %+v err=%v", out, err)
	}
}

func TestTrustedDeliveryUnitCheckRunnerRejectsLinkedWorktreeAndSeparateGitDirExecutables(t *testing.T) {
	// Observable failure: deriving the repository root only from filepath.Dir(commonDir)
	// when Base(commonDir) == ".git" misses linked worktrees and --separate-git-dir
	// checkouts, allowing command[0] or a symlink pointing into ProjectRoot to execute.
	t.Run("linked_worktree_project_root", func(t *testing.T) {
		fx := setupDetachedCheckRepo(t)
		linkedParent, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		linkedRoot := filepath.Join(linkedParent, "owner-linked-wt")
		runDeliveryGit(t, fx.repoDir, "worktree", "add", "-b", "owner-wt", linkedRoot, fx.baseSHA)
		t.Cleanup(func() {
			// #nosec G204 -- Fixed local git command removing temporary test worktree.
			_ = exec.CommandContext(context.Background(), "git", "-C", fx.repoDir, "worktree", "remove", "--force", linkedRoot).Run()
		})
		assertOutsideRepoBoundary(t, linkedRoot, fx.checkoutDir, fx.baseSHA, fx.headSHA)
	})

	t.Run("separate_git_dir_project_root", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		projectRoot := filepath.Join(root, "project-checkout")
		gitDir := filepath.Join(root, "external-git-storage")
		// #nosec G204 -- Fixed local git init with --separate-git-dir in temp dir.
		initCmd := exec.CommandContext(t.Context(), "git", "init", "--separate-git-dir="+gitDir, "-b", "main", projectRoot)
		if out, initErr := initCmd.CombinedOutput(); initErr != nil {
			t.Fatalf("git init --separate-git-dir: %v\n%s", initErr, out)
		}
		runDeliveryGit(t, projectRoot, "config", "user.name", "Artel Test")
		runDeliveryGit(t, projectRoot, "config", "user.email", "test@artel.local")
		if err := os.WriteFile(filepath.Join(projectRoot, "README.md"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runDeliveryGit(t, projectRoot, "add", "README.md")
		runDeliveryGit(t, projectRoot, "commit", "-m", "base")
		baseSHA := strings.TrimSpace(runDeliveryGit(t, projectRoot, "rev-parse", "HEAD"))

		if err := os.WriteFile(filepath.Join(projectRoot, "combined.txt"), []byte("a+b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runDeliveryGit(t, projectRoot, "add", "combined.txt")
		runDeliveryGit(t, projectRoot, "commit", "-m", "assembled")
		headSHA := strings.TrimSpace(runDeliveryGit(t, projectRoot, "rev-parse", "HEAD"))

		checkoutDir := filepath.Join(root, "detached-verify")
		runDeliveryGit(t, projectRoot, "worktree", "add", "--detach", checkoutDir, headSHA)
		t.Cleanup(func() {
			// #nosec G204 -- Fixed local git command removing temporary test worktree.
			_ = exec.CommandContext(context.Background(), "git", "-C", projectRoot, "worktree", "remove", "--force", checkoutDir).Run()
		})
		assertOutsideRepoBoundary(t, projectRoot, checkoutDir, baseSHA, headSHA)
	})

	t.Run("separate_git_dir_with_linked_project_root", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		mainCheckout := filepath.Join(root, "main")
		gitDir := filepath.Join(root, "storage.git")
		// #nosec G204 -- Fixed local git init with --separate-git-dir in temp dir.
		initCmd := exec.CommandContext(t.Context(), "git", "init", "--separate-git-dir="+gitDir, "-b", "main", mainCheckout)
		if out, initErr := initCmd.CombinedOutput(); initErr != nil {
			t.Fatalf("git init --separate-git-dir: %v\n%s", initErr, out)
		}
		runDeliveryGit(t, mainCheckout, "config", "user.name", "Artel Test")
		runDeliveryGit(t, mainCheckout, "config", "user.email", "test@artel.local")
		if err := os.WriteFile(filepath.Join(mainCheckout, "README.md"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runDeliveryGit(t, mainCheckout, "add", "README.md")
		runDeliveryGit(t, mainCheckout, "commit", "-m", "base")
		baseSHA := strings.TrimSpace(runDeliveryGit(t, mainCheckout, "rev-parse", "HEAD"))

		if err := os.WriteFile(filepath.Join(mainCheckout, "combined.txt"), []byte("a+b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runDeliveryGit(t, mainCheckout, "add", "combined.txt")
		runDeliveryGit(t, mainCheckout, "commit", "-m", "assembled")
		headSHA := strings.TrimSpace(runDeliveryGit(t, mainCheckout, "rev-parse", "HEAD"))

		linkedProjectRoot := filepath.Join(root, "project")
		runDeliveryGit(t, mainCheckout, "worktree", "add", "-b", "owner-linked", linkedProjectRoot, baseSHA)
		t.Cleanup(func() {
			// #nosec G204 -- Fixed local git command removing temporary test worktree.
			_ = exec.CommandContext(context.Background(), "git", "-C", mainCheckout, "worktree", "remove", "--force", linkedProjectRoot).Run()
		})

		verifyCheckout := filepath.Join(root, "verification")
		runDeliveryGit(t, linkedProjectRoot, "worktree", "add", "--detach", verifyCheckout, headSHA)
		t.Cleanup(func() {
			// #nosec G204 -- Fixed local git command removing temporary test worktree.
			_ = exec.CommandContext(context.Background(), "git", "-C", linkedProjectRoot, "worktree", "remove", "--force", verifyCheckout).Run()
		})

		t.Run("profile_and_peer_identity", func(t *testing.T) {
			blocked := []string{linkedProjectRoot, gitDir}
			adapter := writeTestFixtureFile(t, filepath.Join(mainCheckout, "adapter"), "fixture", 0o700)
			tools := t.TempDir()
			external := writeTestFixtureFile(t, filepath.Join(tools, "adapter"), "fixture", 0o700)
			hop := filepath.Join(mainCheckout, "link")
			link := filepath.Join(tools, "external-link")
			replaceSymlinkTarget(t, hop, external)
			replaceSymlinkTarget(t, link, hop)
			for _, cmd := range []string{adapter, link} {
				if _, err := acp.VerifyRoleLaunchWithBlockedPaths([]string{cmd}, external, blocked...); err == nil {
					t.Errorf("role allowed repository-controlled dependency %s", cmd)
				}
			}
			if !app.ProfileHomeOverlapsForTest(filepath.Join(mainCheckout, "private-home"), blocked) {
				t.Error("accepted a role HOME inside the separate main checkout")
			}
			if _, err := acp.VerifyRoleLaunchWithBlockedPaths([]string{external}, external, blocked...); err != nil {
				t.Errorf("rejected external adapter: %v", err)
			}
			if disjoint, err := app.ProbePeerForTest(t.Context(), linkedProjectRoot, gitDir, mainCheckout); err != nil || disjoint {
				t.Errorf("main checkout omitted from capacity calculation: disjoint=%v err=%v", disjoint, err)
			}
		})
		assertSeparateGitDirMainCheckoutBlocked(t, mainCheckout, gitDir, linkedProjectRoot, verifyCheckout, baseSHA, headSHA)
	})
}

func mustWriteTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustMkdirTestDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func assertSeparateGitDirMainCheckoutBlocked(t *testing.T, mainCheckout, gitDir, projectRoot, checkoutDir, baseSHA, headSHA string) {
	t.Helper()
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(outsideDir, "main-checkout.marker")
	externalWithMarker := writeCheckScript(t, outsideDir, "external-marked.sh", `
set -eu
printf ran >> "`+marker+`"
exit 0
`)
	mainDirectScript := writeCheckScript(t, mainCheckout, "main-check.sh", `
set -eu
printf ran >> "`+marker+`"
exit 0
`)
	// External symlink -> symlink in main checkout -> external passing script.
	mainRedirect := filepath.Join(mainCheckout, "redirect.sh")
	mustSymlink(t, externalWithMarker, mainRedirect)
	extViaMainLink := filepath.Join(outsideDir, "ext-via-main.sh")
	mustSymlink(t, mainRedirect, extViaMainLink)

	// External dir symlink -> subdir in main checkout -> symlink to external passing script.
	mainSubDir := filepath.Join(mainCheckout, "sub")
	mustMkdirTestDir(t, mainSubDir)
	mustSymlink(t, externalWithMarker, filepath.Join(mainSubDir, "check.sh"))
	extViaMainDir := filepath.Join(outsideDir, "ext-via-main-dir")
	mustSymlink(t, mainSubDir, extViaMainDir)

	// Safe external scripts: plain, next to a FIFO .git, and inside an unrelated git repo.
	safeScript := writeCheckScript(t, outsideDir, "safe-ok.sh", `exit 0`)
	fifoDir := filepath.Join(outsideDir, "fifo-dir")
	mustMkdirTestDir(t, fifoDir)
	if err := syscall.Mkfifo(filepath.Join(fifoDir, ".git"), 0o600); err != nil {
		t.Fatal(err)
	}
	safeFifoSibling := writeCheckScript(t, fifoDir, "safe-next-to-fifo.sh", `exit 0`)
	unrelatedRepo := filepath.Join(outsideDir, "unrelated-repo")
	mustMkdirTestDir(t, unrelatedRepo)
	runDeliveryGit(t, unrelatedRepo, "init", "-b", "main")
	safeUnrelatedRepo := writeCheckScript(t, unrelatedRepo, "safe-in-other-repo.sh", `exit 0`)

	projectID := uuid.NewV4().String()
	runner := app.NewTrustedDeliveryUnitCheckRunner(map[string]app.ProjectDeliveryChecks{
		projectID: {
			Default: "safe",
			Timeout: 5 * time.Second,
			Checks: map[string]app.DeliveryUnitCheckSpec{
				"main_direct":     {Command: []string{mainDirectScript}},
				"via_main":        {Command: []string{extViaMainLink}},
				"via_main_dir":    {Command: []string{filepath.Join(extViaMainDir, "check.sh")}},
				"safe":            {Command: []string{safeScript}},
				"safe_fifo":       {Command: []string{safeFifoSibling}},
				"safe_other_repo": {Command: []string{safeUnrelatedRepo}},
			},
		},
	})
	req := app.DeliveryUnitVerifyRequest{
		ProjectID:         projectID,
		ProjectRoot:       projectRoot,
		BaseRevision:      baseSHA,
		AssembledRevision: headSHA,
		Workdir:           checkoutDir,
	}
	assertAllMainBlocked := func(label string) {
		t.Helper()
		for _, name := range []string{"main_direct", "via_main", "via_main_dir"} {
			out, runErr := runner.RunNamedCheck(t.Context(), req, name)
			assertDomainErrCode(t, runErr, "conflict")
			if out.Passed {
				t.Fatalf("%s (%s) must not pass", name, label)
			}
		}
	}
	mainDotGit := filepath.Join(mainCheckout, ".git")
	t.Cleanup(func() {
		_ = os.WriteFile(mainDotGit, []byte("gitdir: "+gitDir+"\n"), 0o600)
	})
	assertGitRecognizesCommonDir := func(label string) {
		t.Helper()
		got := strings.TrimSuffix(runDeliveryGit(t, mainCheckout, "rev-parse", "--path-format=absolute", "--git-common-dir"), "\n")
		if got != gitDir {
			t.Fatalf("%s: expected git common-dir %q, got %q", label, gitDir, got)
		}
	}

	// 1. Default absolute gitdir pointer (from git init --separate-git-dir).
	assertAllMainBlocked("absolute gitdir")

	// 2. Relative gitdir pointer.
	mustWriteTestFile(t, mainDotGit, "gitdir: ../storage.git\n")
	assertGitRecognizesCommonDir("relative gitdir")
	assertAllMainBlocked("relative gitdir")

	// 3. Relative gitdir traversing a symlink before ".." (gitdir: jump/.., where main/jump -> storage.git/objects).
	mustSymlink(t, filepath.Join(gitDir, "objects"), filepath.Join(mainCheckout, "jump"))
	mustWriteTestFile(t, mainDotGit, "gitdir: jump/..\n")
	assertGitRecognizesCommonDir("symlink-dotdot gitdir")
	assertAllMainBlocked("symlink-dotdot gitdir")

	// 4. Meaningful trailing space in gitdir target (must not be lost to TrimSpace).
	mustSymlink(t, gitDir, filepath.Join(mainCheckout, "space link "))
	mustWriteTestFile(t, mainDotGit, "gitdir: space link \n")
	assertGitRecognizesCommonDir("trailing-space gitdir")
	assertAllMainBlocked("trailing-space gitdir")

	// 5. External gitdir whose commondir traverses a symlink before ".." (commondir: jump2/..).
	subGitDir := filepath.Join(outsideDir, "sub-gitdir")
	mustMkdirTestDir(t, subGitDir)
	mustWriteTestFile(t, filepath.Join(subGitDir, "HEAD"), "ref: refs/heads/main\n")
	mustWriteTestFile(t, filepath.Join(subGitDir, "gitdir"), mainDotGit+"\n")
	mustSymlink(t, filepath.Join(gitDir, "objects"), filepath.Join(subGitDir, "jump2"))
	mustWriteTestFile(t, filepath.Join(subGitDir, "commondir"), "jump2/..\n")
	mustWriteTestFile(t, mainDotGit, "gitdir: "+subGitDir+"\n")
	assertGitRecognizesCommonDir("symlink-dotdot commondir")
	assertAllMainBlocked("symlink-dotdot commondir")

	// 6. Oversized or ambiguous (.git symlink loop) pointers fail closed without treating main as external.
	mustWriteTestFile(t, mainDotGit, "gitdir: "+strings.Repeat("./", 2100)+"../storage.git\n")
	assertAllMainBlocked("oversized gitdir")

	mustSymlink(t, "self-loop", filepath.Join(mainCheckout, "self-loop"))
	mustWriteTestFile(t, mainDotGit, "gitdir: self-loop\n")
	assertAllMainBlocked("ambiguous symlink-loop gitdir")

	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("main-checkout script or symlink chain executed; marker stat err=%v", statErr)
	}

	// Legitimate external commands (plain, next to FIFO .git, inside unrelated repo) still pass cleanly.
	for _, name := range []string{"safe", "safe_fifo", "safe_other_repo"} {
		out, runErr := runner.RunNamedCheck(t.Context(), req, name)
		if runErr != nil || !out.Passed {
			t.Fatalf("expected %s to pass, got %+v err=%v", name, out, runErr)
		}
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}

func assertAbsoluteCheckEnvDump(t *testing.T, dumpFile, wantArgv0 string) {
	t.Helper()
	// #nosec G304 -- Test-owned temporary dump file created inside t.TempDir.
	rawDump, err := os.ReadFile(dumpFile)
	if err != nil {
		t.Fatal(err)
	}
	dump := string(rawDump)
	if !strings.Contains(dump, "argv0="+wantArgv0+"\n") {
		t.Fatalf("expected verified stable executable path %q, got:\n%s", wantArgv0, dump)
	}
	for _, line := range strings.Split(strings.TrimSpace(dump), "\n") {
		if val, ok := strings.CutPrefix(line, "HOME="); ok && !filepath.IsAbs(val) {
			t.Fatalf("check HOME must be absolute even under relative daemon TMPDIR, got %q", val)
		}
		if val, ok := strings.CutPrefix(line, "TMPDIR="); ok && !filepath.IsAbs(val) {
			t.Fatalf("check TMPDIR must be absolute even under relative daemon TMPDIR, got %q", val)
		}
	}
}

func TestTrustedDeliveryUnitCheckRunnerMagicLinksStablePathAndRelativeTMPDIR(t *testing.T) {
	// Observable failure: a process-dependent magic link like /proc/self/cwd/...,
	// an external symlink chain traversing a symlink or directory inside ProjectRoot
	// before ending at an external passing script, a .. bounce through ProjectRoot,
	// or a relative daemon TMPDIR could bypass the repo trust boundary or leak
	// relative HOME/TMPDIR into the check.
	fx := setupDetachedCheckRepo(t)
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dumpFile := filepath.Join(outsideDir, "exec.dump")
	realScript := writeCheckScript(t, outsideDir, "real-check.sh", `
set -eu
printf 'argv0=%s\nHOME=%s\nTMPDIR=%s\n' "$0" "$HOME" "$TMPDIR" > "`+dumpFile+`"
`)
	// Safe multi-hop external symlink (relative + absolute) must still pass and execute canonical target.
	safeHop2 := filepath.Join(outsideDir, "safe-hop-2.sh")
	mustSymlink(t, realScript, safeHop2)
	symlinkOutside := filepath.Join(outsideDir, "symlink-outside.sh")
	mustSymlink(t, "./safe-hop-2.sh", symlinkOutside)

	// External passing script with marker used as final target of forbidden project-traversing chains.
	marker := filepath.Join(outsideDir, "forbidden-chain.marker")
	externalWithMarker := writeCheckScript(t, outsideDir, "external-ok.sh", `
set -eu
printf ran >> "`+marker+`"
exit 0
`)
	// 1) external symlink -> symlink inside ProjectRoot -> external passing script
	repoRedirect := filepath.Join(fx.repoDir, "repo-redirect.sh")
	mustSymlink(t, externalWithMarker, repoRedirect)
	extViaProjectLink := filepath.Join(outsideDir, "ext-via-project-link.sh")
	mustSymlink(t, repoRedirect, extViaProjectLink)

	// 2) external dir symlink -> dir inside ProjectRoot -> symlink to external passing script
	repoLinksDir := filepath.Join(fx.repoDir, "links")
	if err := os.Mkdir(repoLinksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, externalWithMarker, filepath.Join(repoLinksDir, "check.sh"))
	extDirToProject := filepath.Join(outsideDir, "ext-dir-to-project")
	mustSymlink(t, repoLinksDir, extDirToProject)

	// 3) symlink target bouncing through ProjectRoot with .. before exiting back to external script
	relBackToExternal, err := filepath.Rel(fx.repoDir, externalWithMarker)
	if err != nil {
		t.Fatal(err)
	}
	extBounceViaProject := filepath.Join(outsideDir, "ext-bounce-project.sh")
	mustSymlink(t, fx.repoDir+"/links/../"+relBackToExternal, extBounceViaProject)

	// 4) symlink loop exceeds chain limit
	loopA := filepath.Join(outsideDir, "loop-a.sh")
	loopB := filepath.Join(outsideDir, "loop-b.sh")
	mustSymlink(t, loopB, loopA)
	mustSymlink(t, loopA, loopB)

	// 5) ENOTDIR broken symlink targets to an external passing script must fail with ErrDeliveryCheckLaunch.
	regularFile := filepath.Join(outsideDir, "plain-file")
	if err := os.WriteFile(regularFile, []byte("not-a-dir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	brokenTrailingSlash := filepath.Join(outsideDir, "broken-slash.sh")
	mustSymlink(t, externalWithMarker+"/", brokenTrailingSlash)
	brokenTrailingDot := filepath.Join(outsideDir, "broken-dot.sh")
	mustSymlink(t, filepath.Base(externalWithMarker)+"/.", brokenTrailingDot)
	brokenDotDotAfterFile := filepath.Join(outsideDir, "broken-dotdot-file.sh")
	mustSymlink(t, "plain-file/../"+filepath.Base(externalWithMarker), brokenDotDotAfterFile)

	t.Setenv("TMPDIR", "relative-daemon-tmpdir")

	projectID := uuid.NewV4().String()
	runner := app.NewTrustedDeliveryUnitCheckRunner(map[string]app.ProjectDeliveryChecks{
		projectID: {
			Default: "symlink_outside",
			Timeout: 5 * time.Second,
			Checks: map[string]app.DeliveryUnitCheckSpec{
				"symlink_outside":  {Command: []string{symlinkOutside}},
				"proc_cwd":         {Command: []string{"/proc/self/cwd/combined.txt"}},
				"proc_exe":         {Command: []string{"/proc/self/exe"}},
				"dev_fd":           {Command: []string{"/dev/fd/3"}},
				"via_project_link": {Command: []string{extViaProjectLink}},
				"via_project_dir":  {Command: []string{filepath.Join(extDirToProject, "check.sh")}},
				"via_dotdot":       {Command: []string{extBounceViaProject}},
				"symlink_loop":     {Command: []string{loopA}},
				"enotdir_slash":    {Command: []string{brokenTrailingSlash}},
				"enotdir_dot":      {Command: []string{brokenTrailingDot}},
				"enotdir_file_up":  {Command: []string{brokenDotDotAfterFile}},
			},
		},
	})
	if !runner.HasProjectCheck(projectID) || runner.HasProjectCheck(uuid.NewV4().String()) {
		t.Fatal("HasProjectCheck returned unexpected availability")
	}
	req := app.DeliveryUnitVerifyRequest{
		ProjectID:         projectID,
		ProjectRoot:       fx.repoDir,
		BaseRevision:      fx.baseSHA,
		AssembledRevision: fx.headSHA,
		Workdir:           fx.checkoutDir,
	}

	for _, name := range []string{"proc_cwd", "proc_exe", "dev_fd", "via_project_link", "via_project_dir", "via_dotdot", "symlink_loop"} {
		res, runErr := runner.RunNamedCheck(t.Context(), req, name)
		assertDomainErrCode(t, runErr, "conflict")
		if res.Passed {
			t.Fatalf("case %s must never pass", name)
		}
	}
	for _, name := range []string{"enotdir_slash", "enotdir_dot", "enotdir_file_up"} {
		res, runErr := runner.RunNamedCheck(t.Context(), req, name)
		if !errors.Is(runErr, app.ErrDeliveryCheckLaunch) || res.Passed {
			t.Fatalf("case %s: expected ErrDeliveryCheckLaunch, got out=%+v err=%v", name, res, runErr)
		}
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("forbidden or ENOTDIR symlink chain executed external script; marker stat err=%v", statErr)
	}

	out, err := runner.RunChecks(t.Context(), req)
	if err != nil || !out.Passed {
		t.Fatalf("expected safe external multi-hop symlink to run verified stable target, got %+v err=%v", out, err)
	}
	assertAbsoluteCheckEnvDump(t, dumpFile, realScript)
}
