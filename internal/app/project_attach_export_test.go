package app

import (
	"context"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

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

// NewProjectReadinessWithFrozenSnapshotForTest constructs a ProjectReadiness
// pinned to a single captured ACPRuntimeSnapshot without a live runtime
// refresher, allowing tests to observe fail-closed behavior if snapshot refresh
// fails or lags behind SQLite.
func NewProjectReadinessWithFrozenSnapshotForTest(st *store.Store, paths local.Paths, instance string, snap *ACPRuntimeSnapshot) *ProjectReadiness {
	return &ProjectReadiness{
		store:      st,
		paths:      paths,
		instance:   instance,
		staticSnap: snap,
	}
}
