package app

import (
	"context"
	"time"

	"github.com/lllypuk/artel/internal/worktree"
)

// SetServiceAfterCommitHookForTest installs a test-only callback invoked
// strictly after an EditProject archive mutation commits in SQLite and before
// ACPRuntime.RefreshAfterCommit runs.
func SetServiceAfterCommitHookForTest(svc *Service, fn func(context.Context) error) {
	svc.testHookAfterCommit = fn
}

// HoldACPRuntimeRefreshLockForTest acquires rt's refresh semaphore until the
// returned release function is called so tests can verify context cancellation
// and bounded timeouts while waiting on concurrent refreshes.
func HoldACPRuntimeRefreshLockForTest(rt *ACPRuntime) func() {
	rt.refreshSem <- struct{}{}
	return func() { <-rt.refreshSem }
}

// SetTurnBindingLookupCtxHookForTest installs a test-only context wrapper used
// before ProjectACPBinding / Project reads in checkTurnProfilePreconditions so
// tests can simulate per-project binding-read timeouts on real SQLite.
func SetTurnBindingLookupCtxHookForTest(fn func(ctx context.Context, projectID string) (context.Context, context.CancelFunc)) func() {
	turnBindingHookMu.Lock()
	prev := turnBindingCtxHookFn
	turnBindingCtxHookFn = fn
	turnBindingHookMu.Unlock()
	return func() {
		turnBindingHookMu.Lock()
		turnBindingCtxHookFn = prev
		turnBindingHookMu.Unlock()
	}
}

// SetPoolSuperviseSyncHookForTest installs test-only hooks invoked before
// acpWorkerPool.sync and when a slot observes a project missing from a snapshot.
func SetPoolSuperviseSyncHookForTest(beforeSync func(context.Context), onMissing func(string)) func() {
	poolHooksMu.Lock()
	prevSync := beforeSuperviseSyncFn
	prevMissing := onSlotProjectMissingFn
	beforeSuperviseSyncFn = beforeSync
	onSlotProjectMissingFn = onMissing
	poolHooksMu.Unlock()
	return func() {
		poolHooksMu.Lock()
		beforeSuperviseSyncFn = prevSync
		onSlotProjectMissingFn = prevMissing
		poolHooksMu.Unlock()
	}
}

// SetPoolBeforeClaimAfterInspectHookForTest installs a test-only callback
// invoked strictly after live pre-claim workspace inspection and fairness wait,
// immediately before re-reading the runtime snapshot and claiming work.
func SetPoolBeforeClaimAfterInspectHookForTest(fn func(ctx context.Context, projectID string)) func() {
	poolHooksMu.Lock()
	prev := beforeClaimAfterInspectFn
	beforeClaimAfterInspectFn = fn
	poolHooksMu.Unlock()
	return func() {
		poolHooksMu.Lock()
		beforeClaimAfterInspectFn = prev
		poolHooksMu.Unlock()
	}
}

// SetRepoIdentityInspectorForTest overrides the Git repository identity
// inspector and per-inspection timeout used by runtime refresh and live claim
// checks so tests can simulate hung or counted Git inspections deterministically.
func SetRepoIdentityInspectorForTest(
	fn func(context.Context, string) (worktree.RepoIdentity, error),
	timeout time.Duration,
) func() {
	repoInspectHookMu.Lock()
	prevFn := inspectRepoIdentityFn
	prevTimeout := repoInspectTimeout
	if fn != nil {
		inspectRepoIdentityFn = fn
	}
	if timeout > 0 {
		repoInspectTimeout = timeout
	}
	repoInspectHookMu.Unlock()
	return func() {
		repoInspectHookMu.Lock()
		inspectRepoIdentityFn = prevFn
		repoInspectTimeout = prevTimeout
		repoInspectHookMu.Unlock()
	}
}

func ProbePeerForTest(ctx context.Context, workspace, common, peer string) (bool, error) {
	state := liveClaimRepoState{verifiedWorkspaces: map[string]string{workspace: common}, checkedUnresolved: map[string]bool{peer: true}}
	disjoint, err := state.proveDisjointRoots(ctx, []string{workspace})
	return disjoint[common][peer], err
}
func ProfileHomeOverlapsForTest(home string, roots []string) bool {
	return pathOverlapsAnyRoot(home, roots)
}
