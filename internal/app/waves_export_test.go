package app

import "context"

// SetWaveAfterReceiptMissHookForTest installs a test-only callback invoked in
// WaveService.Revise and WaveService.Decide strictly after the initial
// LookupMutationReceipt misses and before the caller reads wave state from DB.
func SetWaveAfterReceiptMissHookForTest(svc *WaveService, fn func(context.Context)) {
	svc.testHookAfterReceiptMiss = fn
}

// HoldWaveApproveSemForTest acquires svc's approval semaphore until the
// returned release closure is invoked so tests can deterministically inject
// filesystem or executable permission drift while Decide waits on approveSem.
func HoldWaveApproveSemForTest(svc *WaveService) func() {
	svc.approveSem <- struct{}{}
	return func() { <-svc.approveSem }
}

// SetWaveBeforeDecideWriteHookForTest installs a test-only callback invoked in
// WaveService.approveWaveWithLockedHeads strictly after all pre-write Git and
// environment rechecks have passed and immediately before DecideWaveWithGuard
// opens its SQLite write transaction.
func SetWaveBeforeDecideWriteHookForTest(svc *WaveService, fn func(context.Context)) {
	svc.testHookBeforeDecideWrite = fn
}
