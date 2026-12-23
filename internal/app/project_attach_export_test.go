package app

import "context"

// SetAttachAfterCommitHookForTest installs a test-only callback invoked
// strictly after Store.AttachProject commits and before ACPRuntime.RefreshAfterCommit.
func SetAttachAfterCommitHookForTest(svc *ProjectAttachmentService, fn func(context.Context) error) {
	svc.testHookAfterCommit = fn
}

// SetAttachBeforeRefreshHookForTest installs a test-only callback invoked
// strictly before ACPRuntime.RefreshAfterCommit on both fresh attach commits
// and idempotent receipt replays.
func SetAttachBeforeRefreshHookForTest(svc *ProjectAttachmentService, fn func(context.Context) error) {
	svc.testHookBeforeRefresh = fn
}
