package app

import (
	"context"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// SetCheckoutCleanupLockTimeoutForTest overrides the project-lock wait timeout
// used during WithDeliveryUnitCheckout cleanup for a test.
func (w *RequestWorkspaces) SetCheckoutCleanupLockTimeoutForTest(d time.Duration) {
	w.checkoutCleanupLockTimeout = d
}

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

// SetPrepareHooksForTest installs deterministic synchronization/crash hooks
// around PrepareUnit's project-lock entry and post-update-ref commit boundary.
func (s *DeliveryGroupService) SetPrepareHooksForTest(beforeLock, afterRefPublish func(unitID string)) {
	s.beforePrepareLockHook = beforeLock
	s.afterPrepareRefPublishHook = afterRefPublish
}

// SetPrepareGroupStepHookForTest installs a deterministic test hook invoked
// right after each PrepareGroup unit step is checkpointed.
func (s *DeliveryGroupService) SetPrepareGroupStepHookForTest(fn func(stepIndex int, outcome PrepareDeliveryUnitOutcome) error) {
	s.afterPrepareGroupStepHook = fn
}

// SetBeforeLiveGitEnrichHookForTest installs a deterministic test hook invoked
// after a delivery group snapshot is loaded and immediately before live Git
// inspection runs, allowing tests to interleave concurrent re-assembly.
func (s *DeliveryGroupService) SetBeforeLiveGitEnrichHookForTest(fn func(detail domain.DeliveryGroupDetail)) {
	s.beforeLiveGitEnrichHook = fn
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

// SetAfterChecksHookForTest installs a deterministic test hook invoked right
// after candidate verification completes and before the post-check drift check.
func (s *MergeTrainService) SetAfterChecksHookForTest(fn func(itemID string, candidateGen int64)) {
	s.afterChecksHook = fn
}

// SetPollIntervalForTest overrides the MergeTrainService background poll cadence.
func (s *MergeTrainService) SetPollIntervalForTest(d time.Duration) {
	if d > 0 {
		s.pollInterval = d
	}
}
