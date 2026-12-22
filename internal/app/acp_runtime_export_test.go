package app

import "context"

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
