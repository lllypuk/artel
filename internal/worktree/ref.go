package worktree

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lllypuk/artel/internal/local"
)

// LockedHeadTarget identifies one local Git worktree whose HEAD commit must
// remain pinned at ExpectedHead while a verify-only Git ref-lock transaction
// is held. RepoCommonDir is used alongside RootPath for deterministic ordering.
type LockedHeadTarget struct {
	RootPath      string
	RepoCommonDir string
	ExpectedHead  string
}

func openVerifiedDirFD(path string) (*os.File, error) {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, ErrUnsafePath
	}
	if err := local.CheckNoSymlinks(path); err != nil {
		return nil, ErrUnsafePath
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return nil, ErrUnsafePath
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrInvalidRepository
	}
	// #nosec G115 -- Successful syscall.Open returns a nonnegative descriptor.
	return os.NewFile(uintptr(fd), path), nil
}

const maxLockPointerFileBytes = 8192

func readBoundedLockPointerFile(path string) (string, error) {
	if err := local.CheckNoSymlinks(path); err != nil {
		return "", ErrUnsafePath
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", os.ErrNotExist
		}
		return "", ErrInvalidRepository
	}
	// #nosec G115 -- Successful syscall.Open returns a nonnegative descriptor.
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxLockPointerFileBytes {
		return "", ErrInvalidRepository
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLockPointerFileBytes+1))
	if err != nil || len(data) > maxLockPointerFileBytes {
		return "", ErrInvalidRepository
	}
	return string(data), nil
}

func resolveGitDirsForLock(dir string) (gitDirPath, commonDirPath string, err error) {
	dotGit := filepath.Join(dir, ".git")
	if symErr := local.CheckNoSymlinks(dotGit); symErr != nil {
		return "", "", ErrUnsafePath
	}
	info, err := os.Lstat(dotGit)
	if err != nil {
		return "", "", ErrInvalidRepository
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", "", ErrUnsafePath
	}
	if info.IsDir() {
		return dotGit, "", nil
	}
	if !info.Mode().IsRegular() {
		return "", "", ErrInvalidRepository
	}
	gitDir, ok := local.ReadGitDirPointer(dir)
	if !ok {
		return "", "", ErrInvalidRepository
	}
	if symErr := local.CheckNoSymlinks(gitDir); symErr != nil {
		return "", "", ErrUnsafePath
	}
	commonDirFile := filepath.Join(gitDir, "commondir")
	rawCD, readErr := readBoundedLockPointerFile(commonDirFile)
	if errors.Is(readErr, os.ErrNotExist) {
		return gitDir, "", nil
	}
	if readErr != nil {
		return "", "", readErr
	}
	rel := strings.TrimSpace(rawCD)
	if rel == "" {
		return "", "", ErrInvalidRepository
	}
	if !filepath.IsAbs(rel) {
		rel = filepath.Clean(filepath.Join(gitDir, rel))
	} else {
		rel = filepath.Clean(rel)
	}
	if rel == gitDir {
		return gitDir, "", nil
	}
	return gitDir, rel, nil
}

func readLinkedWorktreeSymrefTarget(gitDirPath string) (string, bool) {
	raw, err := readBoundedLockPointerFile(filepath.Join(gitDirPath, "HEAD"))
	if err != nil {
		return "", false
	}
	line := strings.TrimRight(raw, "\r\n")
	target, ok := strings.CutPrefix(line, "ref: ")
	if !ok || target == "" || target == "refs/heads/.invalid" || !strings.HasPrefix(target, "refs/") {
		return "", false
	}
	if strings.ContainsAny(target, "\x00\r\n \t") {
		return "", false
	}
	return target, true
}

func runVerifyOnlyRefTransaction(
	ctx context.Context,
	gitDirFile, commonDirFile *os.File,
	noDeref bool,
	verifyLine string,
	timeout time.Duration,
) (func(), error) {
	// Bound startup and cleanup independently of client disconnects. Once
	// prepared, the transaction must outlive the SQLite commit or rollback.
	lockCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	args := []string{"-c", "core.hooksPath=" + os.DevNull, "update-ref"}
	if noDeref {
		args = append(args, "--no-deref")
	}
	args = append(args, "--stdin")
	// #nosec G204 -- Fixed local Git executable and argument vector, no shell.
	cmd := exec.CommandContext(lockCtx, "git", args...)
	env := append(isolatedGitEnv(false), "GIT_DIR=/proc/self/fd/3")
	extraFiles := []*os.File{gitDirFile}
	if commonDirFile != nil {
		env = append(env, "GIT_COMMON_DIR=/proc/self/fd/4")
		extraFiles = append(extraFiles, commonDirFile)
	}
	cmd.Env = env
	cmd.ExtraFiles = extraFiles
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Let Git remove its temporary lockfiles on cancellation. WaitDelay
	// still bounds a process which fails to exit after SIGTERM.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		cancel()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		_ = in.Close()
		cancel()
		return nil, fmt.Errorf("%w: %w", ErrInvalidRepository, err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			timer := time.AfterFunc(time.Second, cancel)
			defer timer.Stop()
			_, _ = io.WriteString(in, "abort\n")
			_ = in.Close()
			_ = cmd.Wait()
			cancel()
		})
	}
	prepareCtx, done := context.WithTimeout(ctx, timeout)
	defer done()
	stop := context.AfterFunc(prepareCtx, cancel)
	if _, err = fmt.Fprintf(in, "start\n%s\nprepare\n", verifyLine); err != nil {
		stop()
		release()
		return nil, gitFailure(prepareCtx.Err(), ErrRevisionMismatch)
	}
	scanner := bufio.NewScanner(out)
	if !scanner.Scan() || scanner.Text() != "start: ok" || !scanner.Scan() || scanner.Text() != "prepare: ok" || !stop() {
		stop()
		release()
		return nil, gitFailure(prepareCtx.Err(), ErrRevisionMismatch)
	}
	return release, nil
}

func lockHeadVerifyOnly(ctx context.Context, dir, expectedCommonDir, expectedHead string, timeout time.Duration) (func(), error) {
	if !validAnyCommitSHA(expectedHead) {
		return nil, ErrRevisionMismatch
	}
	if err := validateProjectRootPath(dir); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = defaultGitTimeout
	}
	gitDirPath, commonDirPath, err := resolveGitDirsForLock(dir)
	if err != nil {
		return nil, err
	}
	resolvedCommon := gitDirPath
	if commonDirPath != "" {
		resolvedCommon = commonDirPath
	}
	if expectedCommonDir != "" && filepath.Clean(expectedCommonDir) != resolvedCommon {
		return nil, ErrInvalidRepository
	}
	gitDirFile, err := openVerifiedDirFD(gitDirPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = gitDirFile.Close() }()
	var commonDirFile *os.File
	if commonDirPath != "" {
		commonDirFile, err = openVerifiedDirFD(commonDirPath)
		if err != nil {
			return nil, err
		}
		defer func() { _ = commonDirFile.Close() }()
	}

	// For a branch-attached linked worktree, Git expands GIT_COMMON_DIR via
	// realpath when locking the dereferenced branch ref, which would point at
	// the old path if the main repo is renamed before abort. Split into:
	//  1. symref-verify HEAD on gitdir (locks /proc/self/fd/3/HEAD.lock)
	//  2. verify <branch> <sha> on commondir directly as GIT_DIR=/proc/self/fd/3
	//     (no GIT_COMMON_DIR, so Git keeps /proc/self/fd/3 verbatim).
	if commonDirFile != nil {
		if targetRef, isSym := readLinkedWorktreeSymrefTarget(gitDirPath); isSym {
			relHead, err := runVerifyOnlyRefTransaction(ctx, gitDirFile, commonDirFile, true, "symref-verify HEAD "+targetRef, timeout)
			if err != nil {
				return nil, err
			}
			relBranch, err := runVerifyOnlyRefTransaction(ctx, commonDirFile, nil, false, "verify "+targetRef+" "+expectedHead, timeout)
			if err != nil {
				relHead()
				return nil, err
			}
			return func() {
				relBranch()
				relHead()
			}, nil
		}
	}
	return runVerifyOnlyRefTransaction(ctx, gitDirFile, commonDirFile, false, "verify HEAD "+expectedHead, timeout)
}

func normalizeLockedHeadTargets(targets []LockedHeadTarget) ([]LockedHeadTarget, error) {
	byRoot := make(map[string]LockedHeadTarget, len(targets))
	ordered := make([]LockedHeadTarget, 0, len(targets))
	for _, t := range targets {
		if t.RootPath == "" || !validAnyCommitSHA(t.ExpectedHead) {
			return nil, ErrRevisionMismatch
		}
		cleanRoot := filepath.Clean(t.RootPath)
		cleanCommon := ""
		if t.RepoCommonDir != "" {
			cleanCommon = filepath.Clean(t.RepoCommonDir)
		}
		if prev, dup := byRoot[cleanRoot]; dup {
			if prev.ExpectedHead != t.ExpectedHead {
				return nil, ErrRevisionMismatch
			}
			continue
		}
		norm := LockedHeadTarget{
			RootPath:      cleanRoot,
			RepoCommonDir: cleanCommon,
			ExpectedHead:  t.ExpectedHead,
		}
		byRoot[cleanRoot] = norm
		ordered = append(ordered, norm)
	}
	slices.SortFunc(ordered, func(a, b LockedHeadTarget) int {
		if c := cmp.Compare(a.RepoCommonDir, b.RepoCommonDir); c != 0 {
			return c
		}
		return cmp.Compare(a.RootPath, b.RootPath)
	})
	return ordered, nil
}

// WithLockedTip rechecks the verified commit under Git's own ref locks.
// Preparing a verify-only HEAD transaction also locks its referent. Check
// the symbolic target under that lock in case an equal-SHA branch was
// substituted. The transaction is always aborted, never changing a ref.
func (v VerifiedWorkspace) WithLockedTip(ctx context.Context, apply func() error) error {
	if !validAnyCommitSHA(v.BranchRevision) || v.HeadRevision != v.BranchRevision {
		return ErrRevisionMismatch
	}
	dir := v.Binding.WorktreePath
	release, err := lockHeadVerifyOnly(ctx, dir, v.Binding.RepoCommonDir, v.BranchRevision, defaultGitTimeout)
	if err != nil {
		return err
	}
	defer release()
	ref, _, err := gitRunString(ctx, defaultGitTimeout, dir, true, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	if err != nil || ref != "refs/heads/"+v.Binding.Branch {
		return gitFailure(err, ErrBranchMismatch)
	}
	return apply()
}

// WithLockedHeads acquires verify-only Git ref locks on HEAD for every target
// in deterministic sorted order (by RepoCommonDir, then RootPath), supports
// both branch-attached and detached HEADs, runs apply while all locks are held,
// and always aborts and releases every acquired lock on partial failure,
// cancellation, rollback, or success without modifying any Git ref.
func WithLockedHeads(ctx context.Context, targets []LockedHeadTarget, timeout time.Duration, apply func() error) error {
	ordered, err := normalizeLockedHeadTargets(targets)
	if err != nil {
		return err
	}
	releases := make([]func(), 0, len(ordered))
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for _, target := range ordered {
		release, lockErr := lockHeadVerifyOnly(ctx, target.RootPath, target.RepoCommonDir, target.ExpectedHead, timeout)
		if lockErr != nil {
			return lockErr
		}
		releases = append(releases, release)
	}
	return apply()
}
