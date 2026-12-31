package app

import (
	"context"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// LockProjectRootForTest acquires the per-project workspace lock directly so
// tests can deterministically exercise lock-contention and timeout behavior.
func (w *RequestWorkspaces) LockProjectRootForTest(ctx context.Context, projectRoot string) (func(), error) {
	return w.lockPath(ctx, projectRoot)
}

// SetBeforeMutateLockHookForTest installs a deterministic test hook invoked
// after MutateRequest's initial prepare and immediately before awaiting the
// project workspace lock.
func (w *RequestWorkspaces) SetBeforeMutateLockHookForTest(fn func(store.RequestTarget)) {
	w.beforeMutateLockHook = fn
}

// SetBeforeHandoffTipLockHookForTest installs a deterministic test hook invoked
// after finish workspace verification and immediately before WithLockedTip, so
// tests can interleave a HEAD or tree change at that boundary.
func (w *RequestWorkspaces) SetBeforeHandoffTipLockHookForTest(fn func()) {
	w.beforeHandoffTipLockHook = fn
}

// ObserveRequestFilesWithOptionsForTest invokes observeRequestFilesWithOptions
// with explicit bounds and test hooks from external app_test tests.
func (w *RequestWorkspaces) ObserveRequestFilesWithOptionsForTest(
	ctx context.Context,
	requestID string,
	opts worktree.ActivityOptions,
) (RequestWorkspaceFilesSnapshot, error) {
	return w.observeRequestFilesWithOptions(ctx, requestID, opts)
}

// SetRunRevmuxForTest replaces the revmux runner hook used by ACPWorkers for the
// duration of a test and returns a restore function.
func SetRunRevmuxForTest(fn func(context.Context, revmuxrun.Config, revmuxrun.RunInput) revmuxrun.RunResult) func() {
	prev := runRevmux
	runRevmux = fn
	return func() {
		runRevmux = prev
	}
}

// SetRunACPForTest replaces the ACP turn runner hook used by ACPWorkers for the
// duration of a test and returns a restore function.
func SetRunACPForTest(fn func(context.Context, acp.Turn) (acp.TurnObservation, error)) func() {
	prev := runACP
	runACP = fn
	return func() {
		runACP = prev
	}
}
