package worktree

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
)

// WithLockedTip rechecks the verified commit under Git's own ref locks.
// Preparing a verify-only HEAD transaction also locks its referent. Check
// the symbolic target under that lock in case an equal-SHA branch was
// substituted. The transaction is always aborted, never changing a ref.
func (v VerifiedWorkspace) WithLockedTip(ctx context.Context, apply func() error) error {
	if !validAnyCommitSHA(v.BranchRevision) || v.HeadRevision != v.BranchRevision {
		return ErrRevisionMismatch
	}
	dir := v.Binding.WorktreePath
	// Bound startup and cleanup independently of client disconnects. Once
	// prepared, the transaction must outlive the SQLite commit or rollback.
	lockCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	cmd := gitCommand(lockCtx, dir, false, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--stdin")
	// Let Git remove its temporary lockfiles on cancellation. WaitDelay
	// still bounds a process which fails to exit after SIGTERM.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() {
		timer := time.AfterFunc(time.Second, cancel)
		defer timer.Stop()
		_, _ = io.WriteString(in, "abort\n")
		_ = in.Close()
		_ = cmd.Wait()
	}()
	prepareCtx, done := context.WithTimeout(ctx, defaultGitTimeout)
	defer done()
	stop := context.AfterFunc(prepareCtx, cancel)
	defer stop()
	if _, err = fmt.Fprintf(in, "start\nverify HEAD %s\nprepare\n", v.BranchRevision); err != nil {
		return gitFailure(prepareCtx.Err(), ErrRevisionMismatch)
	}
	scanner := bufio.NewScanner(out)
	if !scanner.Scan() || scanner.Text() != "start: ok" || !scanner.Scan() || scanner.Text() != "prepare: ok" || !stop() {
		return gitFailure(prepareCtx.Err(), ErrRevisionMismatch)
	}
	ref, _, err := gitRunString(ctx, defaultGitTimeout, dir, true, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	if err != nil || ref != "refs/heads/"+v.Binding.Branch {
		return gitFailure(err, ErrBranchMismatch)
	}
	return apply()
}
