package worktree

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runTestGit(t *testing.T, dir string, args ...string) (string, error) {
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
	return strings.TrimSpace(string(out)), err
}

func mustRunTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runTestGit(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return out
}

func initRefTestRepo(t *testing.T, dir string) (string, string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	mustRunTestGit(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunTestGit(t, dir, "add", "f.txt")
	mustRunTestGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "init")
	return dir, mustRunTestGit(t, dir, "rev-parse", "HEAD")
}

func tryCommitFile(t *testing.T, dir, name, content string) error {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runTestGit(t, dir, "add", name); err != nil {
		return err
	}
	_, err := runTestGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "commit "+name)
	return err
}

func assertNoGitLockFiles(t *testing.T, commonDirs ...string) {
	t.Helper()
	for _, dir := range commonDirs {
		if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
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

func TestWithLockedHeadsBranchDetachedSharedRepoDedupPartialFailureAndCleanup(t *testing.T) {
	base := t.TempDir()
	repoA, headA := initRefTestRepo(t, filepath.Join(base, "repo-a"))
	commonA := filepath.Join(repoA, ".git")

	// Linked worktree of repo-a on a detached HEAD.
	linkedDetached := filepath.Join(base, "repo-a-detached")
	mustRunTestGit(t, repoA, "worktree", "add", "--detach", linkedDetached, headA)
	var err error
	linkedDetached, err = filepath.EvalSymlinks(linkedDetached)
	if err != nil {
		t.Fatal(err)
	}

	// Second independent repo on a normal branch.
	repoB, headB := initRefTestRepo(t, filepath.Join(base, "repo-b"))
	commonB := filepath.Join(repoB, ".git")

	targets := []LockedHeadTarget{
		{RootPath: repoB, RepoCommonDir: commonB, ExpectedHead: headB},
		{RootPath: linkedDetached, RepoCommonDir: commonA, ExpectedHead: headA},
		{RootPath: repoA, RepoCommonDir: commonA, ExpectedHead: headA},
		// Duplicate identical target must be deduplicated cleanly.
		{RootPath: repoA, RepoCommonDir: commonA, ExpectedHead: headA},
	}

	// 1. All targets (attached + detached + shared-repo linked worktree + duplicate) lock simultaneously,
	//    block commits on both attached and detached HEADs during apply, and release cleanly on success.
	called := false
	if err := WithLockedHeads(t.Context(), targets, 2*time.Second, func() error {
		called = true
		if err := tryCommitFile(t, repoA, "blocked-a.txt", "x\n"); err == nil {
			t.Fatal("commit on locked attached repoA unexpectedly succeeded")
		}
		if err := tryCommitFile(t, linkedDetached, "blocked-det.txt", "x\n"); err == nil {
			t.Fatal("commit on locked detached worktree unexpectedly succeeded")
		}
		if err := tryCommitFile(t, repoB, "blocked-b.txt", "x\n"); err == nil {
			t.Fatal("commit on locked repoB unexpectedly succeeded")
		}
		return nil
	}); err != nil {
		t.Fatalf("WithLockedHeads failed: %v", err)
	}
	if !called {
		t.Fatal("apply was not called")
	}
	assertNoGitLockFiles(t, commonA, commonB)
	if got := mustRunTestGit(t, repoA, "rev-parse", "HEAD"); got != headA {
		t.Fatalf("repoA HEAD changed: %s != %s", got, headA)
	}
	if got := mustRunTestGit(t, linkedDetached, "rev-parse", "HEAD"); got != headA {
		t.Fatalf("linkedDetached HEAD changed: %s != %s", got, headA)
	}
	if _, symErr := runTestGit(t, linkedDetached, "symbolic-ref", "-q", "HEAD"); symErr == nil {
		t.Fatal("linkedDetached unexpectedly became symbolic ref")
	}

	// 2. Rollback/error from apply releases every lock cleanly.
	wantErr := errors.New("rollback sentinel")
	if err := WithLockedHeads(t.Context(), targets, 2*time.Second, func() error { return wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("expected rollback sentinel, got %v", err)
	}
	assertNoGitLockFiles(t, commonA, commonB)

	// 3. Partial lock failure (repoA valid, repoB wrong SHA) releases repoA lock cleanly.
	badTargets := []LockedHeadTarget{
		{RootPath: repoA, RepoCommonDir: commonA, ExpectedHead: headA},
		{RootPath: repoB, RepoCommonDir: commonB, ExpectedHead: strings.Repeat("0", 40)},
	}
	if err := WithLockedHeads(t.Context(), badTargets, 2*time.Second, func() error {
		t.Fatal("apply must not run on partial lock failure")
		return nil
	}); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("expected ErrRevisionMismatch on partial failure, got %v", err)
	}
	assertNoGitLockFiles(t, commonA, commonB)

	// 4. Duplicate target with conflicting expected HEAD fails immediately.
	dupConflict := []LockedHeadTarget{
		{RootPath: repoA, RepoCommonDir: commonA, ExpectedHead: headA},
		{RootPath: repoA, RepoCommonDir: commonA, ExpectedHead: strings.Repeat("1", 40)},
	}
	if err := WithLockedHeads(t.Context(), dupConflict, 2*time.Second, func() error { return nil }); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("expected ErrRevisionMismatch on conflicting duplicate, got %v", err)
	}

	// 5. After release, commits succeed normally on attached and detached checkouts.
	if err := tryCommitFile(t, repoA, "after-a.txt", "ok\n"); err != nil {
		t.Fatalf("commit on repoA after release failed: %v", err)
	}
	if err := tryCommitFile(t, linkedDetached, "after-det.txt", "ok\n"); err != nil {
		t.Fatalf("commit on detached worktree after release failed: %v", err)
	}
	if err := tryCommitFile(t, repoB, "after-b.txt", "ok\n"); err != nil {
		t.Fatalf("commit on repoB after release failed: %v", err)
	}

	// 6. Cancelled context fails without leaving lockfiles.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WithLockedHeads(canceledCtx, []LockedHeadTarget{{
		RootPath: repoA, RepoCommonDir: commonA, ExpectedHead: mustRunTestGit(t, repoA, "rev-parse", "HEAD"),
	}}, 2*time.Second, func() error { return nil }); err == nil {
		t.Fatal("expected error on cancelled context")
	}
	assertNoGitLockFiles(t, commonA, commonB)
}
