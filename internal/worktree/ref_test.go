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

	"github.com/lllypuk/artel/internal/store"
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

func verifiedTipTarget(worktreePath, commonDir, branch, head string) VerifiedWorkspace {
	return VerifiedWorkspace{
		Binding: store.RequestWorkspace{
			WorktreePath:  worktreePath,
			RepoCommonDir: commonDir,
			Branch:        branch,
		},
		HeadRevision:   head,
		BranchRevision: head,
	}
}

func TestWithLockedTipRenameCleanupPreservesForeignLocks(t *testing.T) {
	t.Run("main-repo-renamed-and-swapped", testWithLockedTipMainRepoRename)
	t.Run("linked-worktree-and-main-renamed-with-foreign-lock", testWithLockedTipLinkedWorktreeRename)
	t.Run("failure-paths-release-locks-and-reject-mismatch", testWithLockedTipFailurePaths)
}

func testWithLockedTipMainRepoRename(t *testing.T) {
	base := t.TempDir()
	repoA, headA := initRefTestRepo(t, filepath.Join(base, "repo-a"))
	branch := mustRunTestGit(t, repoA, "symbolic-ref", "--short", "HEAD")
	cloneA := filepath.Join(base, "clone-a")
	mustRunTestGit(t, base, "clone", "-q", "--no-hardlinks", repoA, cloneA)
	movedA := filepath.Join(base, "moved-a")

	foreignHeadLock := filepath.Join(repoA, ".git", "HEAD.lock")
	foreignRefLock := filepath.Join(repoA, ".git", "refs", "heads", branch+".lock")
	const foreignSentinel = "foreign-lock-owner\n"

	wantErr := errors.New("conflict after rename")
	verified := verifiedTipTarget(repoA, filepath.Join(repoA, ".git"), branch, headA)
	err := verified.WithLockedTip(t.Context(), func() error {
		if mvErr := os.Rename(repoA, movedA); mvErr != nil {
			return mvErr
		}
		// Lock must still be actively held on movedA while apply runs.
		if cErr := tryCommitFile(t, movedA, "blocked-in-moved.txt", "no\n"); cErr == nil {
			return errors.New("commit in movedA unexpectedly succeeded while ref lock held")
		}
		if mvErr := os.Rename(cloneA, repoA); mvErr != nil {
			return mvErr
		}
		// Place foreign lockfiles in the swapped-in replacement repo at the old path.
		if wErr := os.WriteFile(foreignHeadLock, []byte(foreignSentinel), 0o600); wErr != nil {
			return wErr
		}
		if wErr := os.WriteFile(foreignRefLock, []byte(foreignSentinel), 0o600); wErr != nil {
			return wErr
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected rollback sentinel, got %v", err)
	}

	// Original moved repository must have zero leftover lockfiles and accept normal Git writes.
	assertNoGitLockFiles(t, filepath.Join(movedA, ".git"))
	if commitErr := tryCommitFile(t, movedA, "after-move.txt", "ok\n"); commitErr != nil {
		t.Fatalf("commit in movedA failed after lock release: %v", commitErr)
	}

	// Foreign lockfiles in the swapped-in replacement repository must remain untouched.
	for _, lockPath := range []string{foreignHeadLock, foreignRefLock} {
		// #nosec G304 -- Test-owned temporary lockfile path.
		data, readErr := os.ReadFile(lockPath)
		if readErr != nil || string(data) != foreignSentinel {
			t.Fatalf("foreign lockfile %s altered or removed: data=%q err=%v", lockPath, string(data), readErr)
		}
	}
}

func testWithLockedTipLinkedWorktreeRename(t *testing.T) {
	base := t.TempDir()
	mainRepo, headMain := initRefTestRepo(t, filepath.Join(base, "main-repo"))
	linkedWT := filepath.Join(base, "linked-wt")
	mustRunTestGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt-branch", linkedWT, headMain)
	var err error
	linkedWT, err = filepath.EvalSymlinks(linkedWT)
	if err != nil {
		t.Fatal(err)
	}
	cloneMain := filepath.Join(base, "clone-main")
	mustRunTestGit(t, base, "clone", "-q", "--no-hardlinks", mainRepo, cloneMain)
	movedMain := filepath.Join(base, "moved-main")
	movedWT := filepath.Join(base, "moved-wt")

	foreignRefLock := filepath.Join(mainRepo, ".git", "refs", "heads", "wt-branch.lock")
	const foreignSentinel = "foreign-wt-lock\n"

	wantErr := errors.New("conflict after linked rename")
	verified := verifiedTipTarget(linkedWT, filepath.Join(mainRepo, ".git"), "wt-branch", headMain)
	err = verified.WithLockedTip(t.Context(), func() error {
		if cErr := tryCommitFile(t, linkedWT, "blocked-wt.txt", "no\n"); cErr == nil {
			return errors.New("commit in linkedWT unexpectedly succeeded while ref lock held")
		}
		if _, sErr := runTestGit(t, linkedWT, "symbolic-ref", "HEAD", "refs/heads/other"); sErr == nil {
			return errors.New("symbolic-ref HEAD in linkedWT unexpectedly succeeded while HEAD lock held")
		}
		if mvErr := os.Rename(mainRepo, movedMain); mvErr != nil {
			return mvErr
		}
		if mvErr := os.Rename(linkedWT, movedWT); mvErr != nil {
			return mvErr
		}
		if mvErr := os.Rename(cloneMain, mainRepo); mvErr != nil {
			return mvErr
		}
		if wErr := os.WriteFile(foreignRefLock, []byte(foreignSentinel), 0o600); wErr != nil {
			return wErr
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected rollback sentinel, got %v", err)
	}

	assertNoGitLockFiles(t, filepath.Join(movedMain, ".git"))
	if commitErr := tryCommitFile(t, movedMain, "after-move-main.txt", "ok\n"); commitErr != nil {
		t.Fatalf("commit in movedMain failed after lock release: %v", commitErr)
	}
	// #nosec G304 -- Test-owned temporary lockfile path.
	data, readErr := os.ReadFile(foreignRefLock)
	if readErr != nil || string(data) != foreignSentinel {
		t.Fatalf("foreign lockfile %s altered or removed: data=%q err=%v", foreignRefLock, string(data), readErr)
	}
}

func testWithLockedTipFailurePaths(t *testing.T) {
	base := t.TempDir()
	mainRepo, headMain := initRefTestRepo(t, filepath.Join(base, "main-repo"))
	commonDir := filepath.Join(mainRepo, ".git")
	linkedWT := filepath.Join(base, "linked-wt")
	mustRunTestGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt-branch", linkedWT, headMain)
	var err error
	linkedWT, err = filepath.EvalSymlinks(linkedWT)
	if err != nil {
		t.Fatal(err)
	}

	// Wrong expected common dir fails closed without invoking apply or leaking locks.
	wrongCommon := verifiedTipTarget(linkedWT, filepath.Join(base, "other", ".git"), "wt-branch", headMain)
	if err := wrongCommon.WithLockedTip(t.Context(), func() error {
		t.Fatal("apply must not run on mismatched RepoCommonDir")
		return nil
	}); !errors.Is(err, ErrInvalidRepository) {
		t.Fatalf("expected ErrInvalidRepository for mismatched common dir, got %v", err)
	}
	assertNoGitLockFiles(t, commonDir)

	// Cancelled context fails without leaking lockfiles.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	verified := verifiedTipTarget(linkedWT, commonDir, "wt-branch", headMain)
	if err := verified.WithLockedTip(canceledCtx, func() error {
		t.Fatal("apply must not run on cancelled context")
		return nil
	}); err == nil {
		t.Fatal("expected error on cancelled context")
	}
	assertNoGitLockFiles(t, commonDir)

	// Equal-SHA wrong branch while the bound branch still points to headMain
	// must fail with ErrBranchMismatch without running apply or leaking locks.
	mustRunTestGit(t, linkedWT, "checkout", "-q", "-b", "other-same-sha")
	if err := verified.WithLockedTip(t.Context(), func() error {
		t.Fatal("apply must not run on wrong branch with equal SHA")
		return nil
	}); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch for equal-SHA wrong branch, got %v", err)
	}
	assertNoGitLockFiles(t, commonDir)

	// Detached HEAD at headMain while the bound branch still points to headMain
	// must fail with ErrBranchMismatch without running apply or leaking locks.
	mustRunTestGit(t, linkedWT, "checkout", "-q", "--detach", headMain)
	if err := verified.WithLockedTip(t.Context(), func() error {
		t.Fatal("apply must not run on detached HEAD")
		return nil
	}); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch for detached HEAD, got %v", err)
	}
	assertNoGitLockFiles(t, commonDir)
	mustRunTestGit(t, linkedWT, "checkout", "-q", "wt-branch")

	// Pre-existing foreign branch lock blocks acquisition without leaking
	// HEAD.lock or removing the foreign lockfile.
	foreignBranchLock := filepath.Join(commonDir, "refs", "heads", "wt-branch.lock")
	const foreignSentinel = "existing-branch-lock\n"
	if err := os.WriteFile(foreignBranchLock, []byte(foreignSentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verified.WithLockedTip(t.Context(), func() error {
		t.Fatal("apply must not run when branch ref is already locked")
		return nil
	}); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("expected ErrRevisionMismatch for locked branch ref, got %v", err)
	}
	// #nosec G304 -- Test-owned temporary lockfile path.
	if data, readErr := os.ReadFile(foreignBranchLock); readErr != nil || string(data) != foreignSentinel {
		t.Fatalf("foreign branch lock altered or removed: data=%q err=%v", string(data), readErr)
	}
	if err := os.Remove(foreignBranchLock); err != nil {
		t.Fatal(err)
	}
	assertNoGitLockFiles(t, commonDir)
	if got := mustRunTestGit(t, mainRepo, "rev-parse", "refs/heads/wt-branch"); got != headMain {
		t.Fatalf("wt-branch moved unexpectedly: got %s want %s", got, headMain)
	}

	// After failed attempts, normal commits in the linked worktree still succeed.
	if err := tryCommitFile(t, linkedWT, "after-failure.txt", "ok\n"); err != nil {
		t.Fatalf("commit after failed lock attempts failed: %v", err)
	}
}
