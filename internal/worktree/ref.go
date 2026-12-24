package worktree

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lllypuk/artel/internal/local"
)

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

func expectedBranchRef(branch string) (string, bool) {
	if branch == "" || branch == ".invalid" || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") {
		return "", false
	}
	if strings.ContainsAny(branch, "\x00\r\n \t") || strings.Contains(branch, "//") || strings.Contains(branch, "..") {
		return "", false
	}
	return "refs/heads/" + branch, true
}

func readLockedHeadSymref(ctx context.Context, gitDirFile, commonDirFile *os.File) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, defaultGitTimeout)
	defer cancel()
	// #nosec G204 -- Fixed local Git executable and argument vector, no shell.
	cmd := exec.CommandContext(runCtx, "git", "-c", "core.hooksPath="+os.DevNull, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	cmd.Env = append(isolatedGitEnv(true), "GIT_DIR=/proc/self/fd/3", "GIT_COMMON_DIR=/proc/self/fd/4")
	cmd.ExtraFiles = []*os.File{gitDirFile, commonDirFile}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if cmd.Process != nil && errors.Is(err, exec.ErrWaitDelay) {
		_ = cmd.Cancel()
	}
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return strings.TrimSuffix(stdout.String(), "\n"), nil
	}
	if runCtx.Err() != nil {
		return "", runCtx.Err()
	}
	return "", err
}

func runVerifyOnlyRefTransaction(
	ctx context.Context,
	gitDirFile, commonDirFile *os.File,
	noDeref bool,
	verifyLine string,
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
	prepareCtx, done := context.WithTimeout(ctx, defaultGitTimeout)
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

func lockHeadVerifyOnly(ctx context.Context, dir, expectedCommonDir, expectedBranch, expectedHead string) (func(), error) {
	if !validAnyCommitSHA(expectedHead) {
		return nil, ErrRevisionMismatch
	}
	if err := validateProjectRootPath(dir); err != nil {
		return nil, err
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

	// For a linked worktree, Git expands GIT_COMMON_DIR via realpath when
	// locking the dereferenced branch ref, which would point at the old path if
	// the main repo is renamed before abort. Split into two standard verify-only
	// transactions compatible with Git 2.43+:
	//  1. update-ref --no-deref --stdin with "verify HEAD <sha>" on gitdir with
	//     GIT_COMMON_DIR (locks /proc/self/fd/3/HEAD.lock)
	//  2. under HEAD.lock, verify HEAD is directly refs/heads/<expectedBranch>,
	//     then run "verify refs/heads/<expectedBranch> <sha>" on commondir as
	//     GIT_DIR=/proc/self/fd/3 (no GIT_COMMON_DIR, so Git keeps the fd path).
	if commonDirFile != nil {
		expectedRef, ok := expectedBranchRef(expectedBranch)
		if !ok {
			return nil, ErrBranchMismatch
		}
		relHead, err := runVerifyOnlyRefTransaction(ctx, gitDirFile, commonDirFile, true, "verify HEAD "+expectedHead)
		if err != nil {
			return nil, err
		}
		ref, err := readLockedHeadSymref(ctx, gitDirFile, commonDirFile)
		if err != nil || ref != expectedRef {
			relHead()
			return nil, gitFailure(err, ErrBranchMismatch)
		}
		relBranch, err := runVerifyOnlyRefTransaction(ctx, commonDirFile, nil, false, "verify "+expectedRef+" "+expectedHead)
		if err != nil {
			relHead()
			return nil, err
		}
		return func() {
			relBranch()
			relHead()
		}, nil
	}
	return runVerifyOnlyRefTransaction(ctx, gitDirFile, commonDirFile, false, "verify HEAD "+expectedHead)
}

// WithLockedTip rechecks the verified commit under Git's own ref locks.
// Preparing a verify-only HEAD transaction also locks its referent on main
// repositories; linked worktrees hold separate HEAD and expected-branch
// verify-only transactions. Recheck the direct symbolic target under the held
// locks in case an equal-SHA branch was substituted. The transactions are
// always aborted, never changing a ref.
func (v VerifiedWorkspace) WithLockedTip(ctx context.Context, apply func() error) error {
	if !validAnyCommitSHA(v.BranchRevision) || v.HeadRevision != v.BranchRevision {
		return ErrRevisionMismatch
	}
	dir := v.Binding.WorktreePath
	release, err := lockHeadVerifyOnly(ctx, dir, v.Binding.RepoCommonDir, v.Binding.Branch, v.BranchRevision)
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
