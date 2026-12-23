package app

import "context"

// SetWaveAfterReceiptMissHookForTest installs a test-only callback invoked in
// WaveService.Revise and WaveService.Decide strictly after the initial
// LookupMutationReceipt misses and before the caller reads wave state from DB.
func SetWaveAfterReceiptMissHookForTest(svc *WaveService, fn func(context.Context)) {
	svc.testHookAfterReceiptMiss = fn
}
