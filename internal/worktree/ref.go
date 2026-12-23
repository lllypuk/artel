package worktree

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

// LockedHeadTarget identifies one local Git worktree whose HEAD commit must
// remain pinned at ExpectedHead while a verify-only Git ref-lock transaction
// is held. RepoCommonDir is used alongside RootPath for deterministic ordering.
type LockedHeadTarget struct {
	RootPath      string
	RepoCommonDir string
	ExpectedHead  string
}

func lockHeadVerifyOnly(ctx context.Context, dir, expectedHead string, timeout time.Duration) (func(), error) {
	if !validAnyCommitSHA(expectedHead) {
		return nil, ErrRevisionMismatch
	}
	if err := validateProjectRootPath(dir); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = defaultGitTimeout
	}
	// Bound startup and cleanup independently of client disconnects. Once
	// prepared, the transaction must outlive the SQLite commit or rollback.
	lockCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cmd := gitCommand(lockCtx, dir, false, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--stdin")
	// Let Git remove its temporary lockfiles on cancellation. WaitDelay
	// still bounds a process which fails to exit after SIGTERM.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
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
	if _, err = fmt.Fprintf(in, "start\nverify HEAD %s\nprepare\n", expectedHead); err != nil {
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
	release, err := lockHeadVerifyOnly(ctx, dir, v.BranchRevision, defaultGitTimeout)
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
		release, lockErr := lockHeadVerifyOnly(ctx, target.RootPath, target.ExpectedHead, timeout)
		if lockErr != nil {
			return lockErr
		}
		releases = append(releases, release)
	}
	return apply()
}
