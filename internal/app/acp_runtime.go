package app

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

// DefaultPostCommitRefreshTimeout bounds post-commit runtime snapshot
// activation so committed durable changes converge even when the initiating
// HTTP request context is canceled, without blocking indefinitely.
const DefaultPostCommitRefreshTimeout = 5 * time.Second

type runtimeAdmissionError struct {
	err error
}

func (e *runtimeAdmissionError) Error() string { return e.err.Error() }
func (e *runtimeAdmissionError) Unwrap() error { return e.err }

// ACPRuntimeSnapshot is an immutable, point-in-time view of the daemon's
// verified ACP configuration, concurrency limits, Git repository identity
// groups, protected paths, review policies, and delivery checks.
//
// Consumers read the current pointer lock-free and must never mutate maps or
// slices exposed by a snapshot.
type ACPRuntimeSnapshot struct {
	bindingGeneration        uint64 // unchanged when only live repository mappings advance
	Generation               uint64
	ACPLoaded                bool
	BaseConfig               acp.Config
	Resolved                 acp.ResolvedConfig
	ProjectLimits            map[string]int
	ProjectRoots             map[string]string
	ProjectRepoDirs          map[string]string
	WorkspaceRepoDirs        map[string]string
	ForbiddenRoots           []string
	ResearchDeniedPaths      []string
	ReviewPolicies           map[string]store.ReviewPolicy
	DeliveryChecks           map[string]ProjectDeliveryChecks
	ServicedReviews          map[string]bool
	ServicedAcceptanceChecks map[string]bool
	ServicedResearch         map[string]bool
}

// ACPRuntime manages atomic publication of immutable ACPRuntimeSnapshot values
// shared across ACPWorkers, RequestWorkspaces, ProjectReadiness, revmux review
// workers, and TrustedDeliveryUnitCheckRunner without restarting active
// projects or running global startup reconciliation.
type ACPRuntime struct {
	db                  *store.Store
	paths               local.Paths
	instance            string
	acpLoaded           bool
	baseConfig          acp.Config
	extraForbiddenRoots []string
	checkAdmission      func() error

	refreshSem chan struct{}
	current    atomic.Pointer[ACPRuntimeSnapshot]

	notifyMu sync.Mutex
	changed  chan struct{}
}

// NewACPRuntime resolves the initial immutable runtime snapshot from baseConfig
// and SQLite durable project bindings, verifying live Git repository identities.
func NewACPRuntime(
	ctx context.Context,
	db *store.Store,
	paths local.Paths,
	instance string,
	acpLoaded bool,
	baseConfig acp.Config,
	checkAdmission func() error,
	extraForbiddenRoots ...string,
) (*ACPRuntime, error) {
	if paths.DataDir == "" && db != nil {
		paths.DataDir = db.DataDir()
	}
	baseClone := acp.CloneConfig(baseConfig)
	extras := slices.Clone(extraForbiddenRoots)
	var (
		resolved          acp.ResolvedConfig
		projectRoots      map[string]string
		projectRepoDirs   map[string]string
		workspaceRepoDirs map[string]string
		err               error
	)
	if acpLoaded {
		resolved, projectRoots, projectRepoDirs, workspaceRepoDirs, err = resolveACPConfigWithRepoDirs(ctx, db, baseClone)
		if err != nil {
			return nil, err
		}
	} else {
		resolved = acp.ResolvedConfig{}
		projectRoots = map[string]string{}
		projectRepoDirs = map[string]string{}
		workspaceRepoDirs = map[string]string{}
	}
	rt := &ACPRuntime{
		db:                  db,
		paths:               paths,
		instance:            instance,
		acpLoaded:           acpLoaded,
		baseConfig:          baseClone,
		extraForbiddenRoots: extras,
		checkAdmission:      checkAdmission,
		refreshSem:          make(chan struct{}, 1),
		changed:             make(chan struct{}),
	}
	snap := buildACPRuntimeSnapshot(1, acpLoaded, paths, instance, baseClone, resolved, projectRoots, projectRepoDirs, workspaceRepoDirs, extras)
	rt.current.Store(snap)
	return rt, nil
}

// Snapshot returns the currently published immutable ACPRuntimeSnapshot.
func (r *ACPRuntime) Snapshot() *ACPRuntimeSnapshot {
	if r == nil {
		return nil
	}
	return r.current.Load()
}

// WaitChanged returns a channel that closes when the next snapshot is published.
// Callers must obtain WaitChanged before inspecting Snapshot to avoid missing
// concurrent publications.
func (r *ACPRuntime) WaitChanged() <-chan struct{} {
	r.notifyMu.Lock()
	ch := r.changed
	r.notifyMu.Unlock()
	return ch
}

func (r *ACPRuntime) acquireRefresh(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.refreshSem == nil {
		return func() {}, nil
	}
	select {
	case r.refreshSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-r.refreshSem
			return nil, err
		}
		return func() { <-r.refreshSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *ACPRuntime) checkRuntimeAdmission() error {
	if r.checkAdmission == nil {
		return nil
	}
	if err := r.checkAdmission(); err != nil {
		return &runtimeAdmissionError{err: err}
	}
	return nil
}

// Refresh resolves the current registered projects and durable ACP bindings
// from SQLite against the immutable base catalog, verifies live Git repository
// identities, and atomically publishes a new immutable ACPRuntimeSnapshot.
//
// Refresh never calls RecoverACP, never runs global startup reconciliation, and
// never interrupts already-running project turns.
func (r *ACPRuntime) Refresh(ctx context.Context) (*ACPRuntimeSnapshot, error) {
	if r == nil {
		return nil, nil
	}
	if err := r.checkRuntimeAdmission(); err != nil {
		return nil, err
	}
	release, err := r.acquireRefresh(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if err := r.checkRuntimeAdmission(); err != nil {
		return nil, err
	}
	prev := r.current.Load()
	if !r.acpLoaded || r.db == nil {
		return prev, nil
	}
	resolved, projectRoots, projectRepoDirs, workspaceRepoDirs, err := resolveACPConfigWithRepoDirs(ctx, r.db, r.baseConfig)
	if err != nil {
		return nil, err
	}
	if err := r.checkRuntimeAdmission(); err != nil {
		return nil, err
	}
	nextGen := uint64(1)
	if prev != nil {
		nextGen = prev.Generation + 1
	}
	next := buildACPRuntimeSnapshot(
		nextGen,
		r.acpLoaded,
		r.paths,
		r.instance,
		r.baseConfig,
		resolved,
		projectRoots,
		projectRepoDirs,
		workspaceRepoDirs,
		r.extraForbiddenRoots,
	)
	r.publish(next)
	return next, nil
}

// RefreshAfterCommit activates committed SQLite project/binding state in the
// runtime snapshot independently of caller/HTTP request cancellation, bounded
// by timeout (defaulting to DefaultPostCommitRefreshTimeout) and guarded by
// daemon admission/lock checks without calling RecoverACP.
func (r *ACPRuntime) RefreshAfterCommit(ctx context.Context, timeout time.Duration) (*ACPRuntimeSnapshot, error) {
	if r == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultPostCommitRefreshTimeout
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	snap, err := r.Refresh(refreshCtx)
	if err == nil {
		return snap, nil
	}
	var admErr *runtimeAdmissionError
	if errors.As(err, &admErr) || (r.checkAdmission != nil && r.checkAdmission() != nil) {
		return nil, &domain.Error{Code: "daemon_unavailable", Message: "daemon is shutting down"}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, &domain.Error{Code: "timeout", Message: "runtime snapshot refresh timed out"}
	}
	return nil, err
}

func repoDirUpdatesNeeded(cur *ACPRuntimeSnapshot, projectUpdates map[string]store.VerifiedProjectRepo, workspaceUpdates map[string]string) bool {
	if cur == nil {
		return false
	}
	for pid, upd := range projectUpdates {
		if pid != "" && upd.RootPath != "" && upd.CommonDir != "" && cur.ProjectRoots[pid] == upd.RootPath && cur.ProjectRepoDirs[pid] != upd.CommonDir {
			return true
		}
	}
	for ws, dir := range workspaceUpdates {
		if ws != "" && dir != "" && cur.WorkspaceRepoDirs[ws] != dir {
			return true
		}
	}
	return false
}

// UpdateLiveRepoDirs merges newly verified live Git common directories into a
// fresh immutable ACPRuntimeSnapshot (preserving all other fields) so
// ACPWorkers, RequestWorkspaces, and shared-repo fairness immediately converge
// when a temporarily absent or changed repository becomes available without
// restarting arteld. ProjectRepoDirs entries are updated only when the verified
// RootPath still matches the snapshot's ProjectRoots[pid], and a concurrent
// Refresh is never waited on so delayed refreshes cannot stall independent work.
func (r *ACPRuntime) UpdateLiveRepoDirs(projectUpdates map[string]store.VerifiedProjectRepo, workspaceUpdates map[string]string) (*ACPRuntimeSnapshot, bool) {
	snap, changed, _ := r.updateLiveRepoDirsForGen(0, projectUpdates, workspaceUpdates)
	return snap, changed
}

func cloneSnapshotWithLiveRepoDirs(
	cur *ACPRuntimeSnapshot,
	projectUpdates map[string]store.VerifiedProjectRepo,
	workspaceUpdates map[string]string,
) ACPRuntimeSnapshot {
	next := *cur
	next.Generation = cur.Generation + 1
	next.ProjectRepoDirs = maps.Clone(cur.ProjectRepoDirs)
	if next.ProjectRepoDirs == nil {
		next.ProjectRepoDirs = make(map[string]string, len(projectUpdates))
	}
	for pid, upd := range projectUpdates {
		if pid != "" && upd.RootPath != "" && upd.CommonDir != "" && cur.ProjectRoots[pid] == upd.RootPath {
			next.ProjectRepoDirs[pid] = upd.CommonDir
		}
	}
	next.WorkspaceRepoDirs = maps.Clone(cur.WorkspaceRepoDirs)
	if next.WorkspaceRepoDirs == nil {
		next.WorkspaceRepoDirs = make(map[string]string, len(workspaceUpdates))
	}
	for ws, dir := range workspaceUpdates {
		if ws != "" && dir != "" {
			next.WorkspaceRepoDirs[ws] = dir
		}
	}
	return next
}

// updateLiveRepoDirsForGen merges live-verified repo dirs only when expectedGen
// is 0 or still matches the currently published snapshot generation. It returns
// the resulting snapshot, whether a new snapshot was published, and whether the
// snapshot generation remained aligned with expectedGen (no concurrent Refresh).
func (r *ACPRuntime) updateLiveRepoDirsForGen(
	expectedGen uint64,
	projectUpdates map[string]store.VerifiedProjectRepo,
	workspaceUpdates map[string]string,
) (*ACPRuntimeSnapshot, bool, bool) {
	if r == nil {
		return nil, false, false
	}
	cur := r.current.Load()
	if cur == nil || (expectedGen != 0 && cur.Generation != expectedGen) {
		return cur, false, false
	}
	if !repoDirUpdatesNeeded(cur, projectUpdates, workspaceUpdates) {
		return cur, false, true
	}
	if r.refreshSem != nil {
		select {
		case r.refreshSem <- struct{}{}:
			defer func() { <-r.refreshSem }()
		default:
			cur = r.current.Load()
			return cur, false, cur != nil && (expectedGen == 0 || cur.Generation == expectedGen)
		}
	}

	cur = r.current.Load()
	if cur == nil || (expectedGen != 0 && cur.Generation != expectedGen) {
		return cur, false, false
	}
	if !repoDirUpdatesNeeded(cur, projectUpdates, workspaceUpdates) {
		return cur, false, true
	}
	next := cloneSnapshotWithLiveRepoDirs(cur, projectUpdates, workspaceUpdates)
	r.publish(&next)
	return &next, true, true
}

func (r *ACPRuntime) publish(next *ACPRuntimeSnapshot) {
	r.current.Store(next)
	r.notifyMu.Lock()
	old := r.changed
	r.changed = make(chan struct{})
	close(old)
	r.notifyMu.Unlock()
}

func buildACPRuntimeSnapshot(
	generation uint64,
	acpLoaded bool,
	paths local.Paths,
	instance string,
	baseConfig acp.Config,
	resolved acp.ResolvedConfig,
	projectRoots map[string]string,
	projectRepoDirs map[string]string,
	workspaceRepoDirs map[string]string,
	extraForbiddenRoots []string,
) *ACPRuntimeSnapshot {
	cfg := acp.CloneConfig(resolved.Config)
	if !acpLoaded {
		cfg = acp.Config{}
	}
	forbidden := WorkspaceForbiddenRoots(paths, instance, cfg)
	for _, extra := range extraForbiddenRoots {
		if extra != "" {
			forbidden = append(forbidden, extra)
		}
	}
	researchDenied := ResearchPrivateDeniedPaths(paths, instance, cfg)
	limits := make(map[string]int, len(cfg.Projects))
	for id, proj := range cfg.Projects {
		limits[id] = proj.EffectiveMaxConcurrentRequests()
	}
	projectRootsCopy := make(map[string]string, len(projectRoots))
	maps.Copy(projectRootsCopy, projectRoots)
	repoDirsCopy := make(map[string]string, len(projectRepoDirs))
	maps.Copy(repoDirsCopy, projectRepoDirs)
	wsRepoDirsCopy := make(map[string]string, len(workspaceRepoDirs))
	maps.Copy(wsRepoDirsCopy, workspaceRepoDirs)

	var servicedReviews map[string]bool
	var servicedAcceptanceChecks map[string]bool
	var servicedResearch map[string]bool
	if acpLoaded {
		servicedReviews = ServicedReviewProjectsFromACP(cfg)
		maps.Copy(servicedReviews, resolved.CatalogReviews)
		servicedAcceptanceChecks = make(map[string]bool, len(cfg.Projects)+len(resolved.CatalogDeliveryChecks)+len(resolved.PendingIdentity))
		servicedResearch = make(map[string]bool, len(cfg.Projects)+len(resolved.PendingIdentity))
		for id, proj := range cfg.Projects {
			if proj.DeliveryChecks != nil {
				servicedAcceptanceChecks[id] = true
			}
			if proj.Research != nil && proj.Research.ValidNative() {
				servicedResearch[id] = true
			}
		}
		maps.Copy(servicedAcceptanceChecks, resolved.CatalogDeliveryChecks)
		// ServicedReviews, ServicedAcceptanceChecks, and ServicedResearch are only for startup
		// reconciliation, in both arteld and standalone workers. Claims use
		// the verified cfg above.
		for id, binding := range resolved.PendingIdentity {
			if binding.Review != nil {
				servicedReviews[id] = true
			}
			if binding.DeliveryChecks != nil {
				servicedAcceptanceChecks[id] = true
			}
			if binding.Research != nil {
				servicedResearch[id] = true
			}
		}
	}

	return &ACPRuntimeSnapshot{
		bindingGeneration: generation,
		Generation:        generation,
		ACPLoaded:         acpLoaded,
		BaseConfig:        acp.CloneConfig(baseConfig),
		Resolved: acp.ResolvedConfig{
			Config:                cfg,
			BoundProjects:         maps.Clone(resolved.BoundProjects),
			CatalogReviews:        maps.Clone(resolved.CatalogReviews),
			CatalogDeliveryChecks: maps.Clone(resolved.CatalogDeliveryChecks),
			PendingIdentity:       maps.Clone(resolved.PendingIdentity),
			BindingIssues:         acp.CloneBindingIssues(resolved.BindingIssues),
		},
		ProjectLimits:            limits,
		ProjectRoots:             projectRootsCopy,
		ProjectRepoDirs:          repoDirsCopy,
		WorkspaceRepoDirs:        wsRepoDirsCopy,
		ForbiddenRoots:           forbidden,
		ResearchDeniedPaths:      researchDenied,
		ReviewPolicies:           ReviewPoliciesFromACP(cfg),
		DeliveryChecks:           buildProjectDeliveryChecks(cfg),
		ServicedReviews:          servicedReviews,
		ServicedAcceptanceChecks: servicedAcceptanceChecks,
		ServicedResearch:         servicedResearch,
	}
}
