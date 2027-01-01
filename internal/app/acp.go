package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

var (
	runACP = acp.Run

	turnBindingHookMu         sync.RWMutex
	turnBindingCtxHookFn      func(ctx context.Context, projectID string) (context.Context, context.CancelFunc)
	poolHooksMu               sync.RWMutex
	beforeSuperviseSyncFn     func(ctx context.Context)
	onSlotProjectMissingFn    func(projectID string)
	beforeClaimAfterInspectFn func(ctx context.Context, projectID string)
)

func callBeforeSuperviseSync(ctx context.Context) {
	poolHooksMu.RLock()
	fn := beforeSuperviseSyncFn
	poolHooksMu.RUnlock()
	if fn != nil {
		fn(ctx)
	}
}

func callOnSlotProjectMissing(projectID string) {
	poolHooksMu.RLock()
	fn := onSlotProjectMissingFn
	poolHooksMu.RUnlock()
	if fn != nil {
		fn(projectID)
	}
}

func callBeforeClaimAfterInspect(ctx context.Context, projectID string) {
	poolHooksMu.RLock()
	fn := beforeClaimAfterInspectFn
	poolHooksMu.RUnlock()
	if fn != nil {
		fn(ctx, projectID)
	}
}

func turnBindingLookupContext(ctx context.Context, projectID string) (context.Context, context.CancelFunc) {
	turnBindingHookMu.RLock()
	fn := turnBindingCtxHookFn
	turnBindingHookMu.RUnlock()
	if fn != nil {
		return fn(ctx, projectID)
	}
	return ctx, func() {}
}

type ACPWorkers struct {
	Config         acp.Config
	AgyAutoRequest string
	// Runtime optionally supplies the shared immutable ACPRuntime snapshot
	// manager so dynamic project composition updates apply live without
	// restarting active projects or running global startup reconciliation.
	Runtime              *ACPRuntime
	Database             *store.Store
	Paths                local.Paths
	OwnerToken, Endpoint string
	Daemon               *local.DaemonRecord
	// CleanupLock optionally supplies an already-acquired ACP cleanup lock
	// after startup reconciliation; Run acquires, recovers, and closes its own
	// lock only when CleanupLock is nil.
	CleanupLock *os.File
	Workspaces  *RequestWorkspaces
	// ClaimActivity optionally tracks whether active turn claims reach arteld
	// over authenticated HTTP so stalled turns can distinguish channel failure
	// from ordinary no_handoff.
	ClaimActivity *ACPClaimActivityTracker
	// CheckAdmission fences new claims and launches when daemon ownership is lost.
	CheckAdmission func() error
}

// ReviewsRoot returns the private directory storing isolated revmux tasks
// and artifacts alongside dataDir.
func ReviewsRoot(dataDir string) string {
	return filepath.Clean(dataDir) + ".reviews"
}

// WorkspaceForbiddenRoots keeps HTTP and ACP workspace checks on the same paths.
func WorkspaceForbiddenRoots(paths local.Paths, instance string, config acp.Config) []string {
	grants := GrantDirectory(paths.DataDir, instance)
	roots := make([]string, 0, 4+5*len(config.Projects)+len(config.Profiles)+4*len(config.ReviewProfiles)+len(config.ResearchProfiles))
	for _, p := range []string{paths.TokenFile, grants, config.Artelctl, ReviewsRoot(paths.DataDir)} {
		if p != "" {
			roots = append(roots, p)
		}
	}
	for _, prof := range config.Profiles {
		if prof.Home != "" {
			roots = append(roots, prof.Home)
		}
	}
	for _, rev := range config.ReviewProfiles {
		for _, p := range []string{rev.Binary, rev.AgyBin, rev.ConfigDir, rev.Home} {
			if p != "" {
				roots = append(roots, p)
			}
		}
	}
	for _, res := range config.ResearchProfiles {
		if res.Profile != nil && res.Profile.Home != "" {
			roots = append(roots, res.Profile.Home)
		}
	}
	for _, proj := range config.Projects {
		if proj.Coordinator.Home != "" {
			roots = append(roots, proj.Coordinator.Home)
		}
		if proj.Developer.Home != "" {
			roots = append(roots, proj.Developer.Home)
		}
		if proj.Research != nil && proj.Research.Profile != nil {
			roots = append(roots, proj.Research.Profile.Home)
		}
		if proj.Review != nil {
			for _, p := range []string{proj.Review.Binary, proj.Review.AgyBin, proj.Review.ConfigDir, proj.Review.Home} {
				if p != "" {
					roots = append(roots, p)
				}
			}
		}
	}
	return roots
}

func (w *ACPWorkers) Run(ctx context.Context) error {
	instance, err := w.Database.RequestInstance(ctx)
	if err != nil {
		return err
	}
	runtime := w.Runtime
	if runtime == nil {
		runtime, err = NewACPRuntime(ctx, w.Database, w.Paths, instance, true, w.Config, w.CheckAdmission)
		if err != nil {
			return err
		}
	}
	runner := *w
	runner.Runtime = runtime
	if snap := runtime.Snapshot(); snap != nil {
		runner.Config = snap.Resolved.Config
	}
	return runner.runResolved(ctx, instance)
}

func (w *ACPWorkers) runResolved(ctx context.Context, instance string) error {
	lock := w.CleanupLock
	if lock == nil {
		var err error
		lock, err = acp.AcquireCleanupLock(ctx, w.Paths.DataDir)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
	}
	grants := w.grantDirectory(instance)
	if err := prepareGrantDirectory(grants); err != nil {
		return err
	}
	defer func() { _ = os.Remove(grants) }()
	workspaces := w.Workspaces
	if workspaces == nil {
		workspaces = NewRequestWorkspacesWithRuntime(w.Database, w.Paths.DataDir, w.Runtime)
	}
	initialSnap := w.Runtime.Snapshot()
	if w.CleanupLock == nil {
		reviewMaxRounds := ProjectReviewMaxRoundsMap(initialSnap)
		if err := workspaces.RecoverCandidateCommits(ctx); err != nil {
			return err
		}
		if err := w.Database.RecoverTechOps(ctx); err != nil {
			return err
		}
		if err := w.Database.RecoverACPWithReviewMaxRounds(ctx, reviewMaxRounds); err != nil {
			return err
		}
		if err := w.Database.ReconcileUnservicedReviewsWithMaxRounds(ctx, initialSnap.ServicedReviews, reviewMaxRounds); err != nil {
			return err
		}
		if err := w.Database.ReconcileUnservicedAcceptanceChecks(ctx, initialSnap.ServicedAcceptanceChecks); err != nil {
			return err
		}
		if err := w.Database.ReconcileUnservicedTechOps(ctx, initialSnap.ServicedAcceptanceChecks, initialSnap.ServicedReviews); err != nil {
			return err
		}
		if err := w.Database.ReconcileUnservicedRequestResearch(ctx, initialSnap.ServicedResearch); err != nil {
			return err
		}
	}
	if w.CheckAdmission != nil {
		if err := w.CheckAdmission(); err != nil {
			return err
		}
	}
	workersCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pool := newACPWorkerPool(w, instance, lock, workspaces, cancel)
	pool.wg.Go(func() { w.Runtime.retryUnavailableBindings(workersCtx) })
	pool.supervise(workersCtx)
	pool.wait()
	return pool.fatalErr()
}

type projectSlotHandle struct {
	stopClaim chan struct{}
}

type projectWorkerEntry struct {
	id                   string
	wake                 chan struct{}
	slots                []*projectSlotHandle
	activeSlots          int
	directMu             sync.Mutex
	directPrepareBackoff map[string]time.Time
}

type repoFairState struct {
	order      []string
	epoch      uint64
	triedEpoch map[string]uint64
	notify     chan struct{}
}

type acpWorkerPool struct {
	w          *ACPWorkers
	instance   string
	lock       *os.File
	workspaces *RequestWorkspaces
	cancel     context.CancelFunc

	mu       sync.Mutex
	projects map[string]*projectWorkerEntry
	repos    map[string]*repoFairState

	wg      sync.WaitGroup
	errOnce sync.Once
	errMu   sync.Mutex
	fatal   error
}

func newACPWorkerPool(
	w *ACPWorkers,
	instance string,
	lock *os.File,
	workspaces *RequestWorkspaces,
	cancel context.CancelFunc,
) *acpWorkerPool {
	return &acpWorkerPool{
		w:          w,
		instance:   instance,
		lock:       lock,
		workspaces: workspaces,
		cancel:     cancel,
		projects:   make(map[string]*projectWorkerEntry),
		repos:      make(map[string]*repoFairState),
	}
}

func (p *acpWorkerPool) recordFatal(err error) {
	if err == nil {
		return
	}
	p.errOnce.Do(func() {
		p.errMu.Lock()
		p.fatal = err
		p.errMu.Unlock()
		p.cancel()
	})
}

func (p *acpWorkerPool) fatalErr() error {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	return p.fatal
}

func (p *acpWorkerPool) wait() {
	p.wg.Wait()
}

func (p *acpWorkerPool) supervise(ctx context.Context) {
	var admissionTicker *time.Ticker
	var admissionC <-chan time.Time
	if p.w.CheckAdmission != nil {
		admissionTicker = time.NewTicker(250 * time.Millisecond)
		defer admissionTicker.Stop()
		admissionC = admissionTicker.C
	}
	for ctx.Err() == nil {
		changed := p.w.Runtime.WaitChanged()
		if p.w.CheckAdmission != nil {
			if err := p.w.CheckAdmission(); err != nil {
				p.recordFatal(err)
				return
			}
		}
		callBeforeSuperviseSync(ctx)
		if ctx.Err() != nil {
			return
		}
		p.sync(ctx, p.w.Runtime.Snapshot())
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-admissionC:
		}
	}
}

func (p *acpWorkerPool) sync(ctx context.Context, snap *ACPRuntimeSnapshot) {
	if snap == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	for id, entry := range p.projects {
		cfgProj, exists := snap.Resolved.Config.Projects[id]
		if !exists {
			for _, slot := range entry.slots {
				close(slot.stopClaim)
			}
			delete(p.projects, id)
			continue
		}
		want := cfgProj.EffectiveMaxConcurrentRequests()
		if want < len(entry.slots) {
			for _, slot := range entry.slots[want:] {
				close(slot.stopClaim)
			}
			entry.slots = entry.slots[:want]
		} else if want > len(entry.slots) {
			for range want - len(entry.slots) {
				p.spawnSlotLocked(ctx, entry)
			}
		}
	}
	for id, cfgProj := range snap.Resolved.Config.Projects {
		if _, exists := p.projects[id]; exists {
			continue
		}
		entry := &projectWorkerEntry{
			id:   id,
			wake: make(chan struct{}, 1),
		}
		p.projects[id] = entry
		for range cfgProj.EffectiveMaxConcurrentRequests() {
			p.spawnSlotLocked(ctx, entry)
		}
	}
	p.syncRepoFairnessLocked(snap)
}

func (p *acpWorkerPool) spawnSlotLocked(ctx context.Context, entry *projectWorkerEntry) {
	slot := &projectSlotHandle{stopClaim: make(chan struct{})}
	entry.slots = append(entry.slots, slot)
	p.wg.Go(func() {
		p.runSlot(ctx, entry, slot.stopClaim)
	})
}

func (p *acpWorkerPool) syncRepoFairnessLocked(snap *ACPRuntimeSnapshot) {
	byRepo := make(map[string][]string)
	for id := range p.projects {
		if repoDir := snap.ProjectRepoDirs[id]; repoDir != "" {
			byRepo[repoDir] = append(byRepo[repoDir], id)
		}
	}
	for repoDir, st := range p.repos {
		if len(byRepo[repoDir]) == 0 {
			close(st.notify)
			delete(p.repos, repoDir)
		}
	}
	for repoDir, ids := range byRepo {
		slices.Sort(ids)
		st := p.repos[repoDir]
		if st == nil {
			p.repos[repoDir] = &repoFairState{
				order:      ids,
				epoch:      1,
				triedEpoch: make(map[string]uint64, len(ids)),
				notify:     make(chan struct{}),
			}
			continue
		}
		present := make(map[string]bool, len(ids))
		for _, id := range ids {
			present[id] = true
		}
		nextOrder := make([]string, 0, len(ids))
		seen := make(map[string]bool, len(ids))
		for _, id := range st.order {
			if present[id] {
				nextOrder = append(nextOrder, id)
				seen[id] = true
			}
		}
		for _, id := range ids {
			if !seen[id] {
				nextOrder = append(nextOrder, id)
			}
		}
		st.order = nextOrder
		st.broadcastLocked()
	}
}

func (s *repoFairState) broadcastLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (p *acpWorkerPool) waitRepoFairTurn(ctx context.Context, stopClaim <-chan struct{}, projectID string, snap *ACPRuntimeSnapshot) uint64 {
	if snap == nil {
		return 0
	}
	repoDir := snap.ProjectRepoDirs[projectID]
	if repoDir == "" {
		return 0
	}
	for {
		p.mu.Lock()
		st := p.repos[repoDir]
		if st == nil || len(st.order) <= 1 {
			p.mu.Unlock()
			return 0
		}
		epoch := st.epoch
		var waitCh <-chan struct{}
		var wakePeers []chan struct{}
		for _, peerID := range st.order {
			if peerID == projectID {
				break
			}
			peer := p.projects[peerID]
			if peer == nil || peer.activeSlots >= len(peer.slots) {
				continue
			}
			if st.triedEpoch[peerID] < epoch {
				waitCh = st.notify
				wakePeers = append(wakePeers, peer.wake)
			}
		}
		p.mu.Unlock()
		if waitCh == nil {
			return epoch
		}
		for _, ch := range wakePeers {
			signalSlotWake(ch)
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
			return 0
		case <-stopClaim:
			return 0
		}
	}
}

func (p *acpWorkerPool) markRepoClaimAttempt(entry *projectWorkerEntry, snap *ACPRuntimeSnapshot, epoch uint64, claimed bool) {
	if snap == nil || entry == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if claimed {
		entry.activeSlots++
	}
	repoDir := snap.ProjectRepoDirs[entry.id]
	if repoDir == "" || epoch == 0 {
		return
	}
	if st := p.repos[repoDir]; st != nil && st.triedEpoch[entry.id] < epoch {
		st.triedEpoch[entry.id] = epoch
		st.broadcastLocked()
	}
}

func (p *acpWorkerPool) finishRepoWork(entry *projectWorkerEntry, snap *ACPRuntimeSnapshot, completedRepoDir string) {
	if entry == nil {
		return
	}
	projectID := entry.id
	p.mu.Lock()
	if entry.activeSlots > 0 {
		entry.activeSlots--
	}
	var wakePeers []chan struct{}
	currentRepoDir := ""
	if snap != nil {
		currentRepoDir = snap.ProjectRepoDirs[projectID]
	}
	if currentRepoDir != "" {
		if st := p.repos[currentRepoDir]; st != nil && len(st.order) > 1 {
			// Move projectID to the back of the shared-repo round-robin order.
			nextOrder := make([]string, 0, len(st.order))
			for _, id := range st.order {
				if id != projectID {
					nextOrder = append(nextOrder, id)
					if peer := p.projects[id]; peer != nil {
						wakePeers = append(wakePeers, peer.wake)
					}
				}
			}
			nextOrder = append(nextOrder, projectID)
			st.order = nextOrder
			st.epoch++
			st.broadcastLocked()
		}
	}
	if completedRepoDir != "" && completedRepoDir != currentRepoDir {
		if st := p.repos[completedRepoDir]; st != nil {
			for _, id := range st.order {
				if id != projectID {
					if peer := p.projects[id]; peer != nil {
						wakePeers = append(wakePeers, peer.wake)
					}
				}
			}
			st.epoch++
			st.broadcastLocked()
		}
	}
	p.mu.Unlock()
	for _, ch := range wakePeers {
		signalSlotWake(ch)
	}
}

func channelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func resolveProfileForAssignment(
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	participant string,
	override *domain.RequestProfileOverride,
) (acp.Profile, string, string, error) {
	if override != nil {
		if snap == nil {
			return acp.Profile{}, override.ProfileName, override.ProfileVersion, errors.New("ACP runtime snapshot unavailable for profile override")
		}
		prof, ok := snap.BaseConfig.Profiles[override.ProfileName]
		if !ok {
			prof, ok = snap.Resolved.Config.Profiles[override.ProfileName]
		}
		if !ok {
			return acp.Profile{}, override.ProfileName, override.ProfileVersion, errors.New("overridden ACP profile not found in loaded catalog")
		}
		ver := prof.Version()
		if override.ProfileVersion != "" && ver != override.ProfileVersion {
			return acp.Profile{}, override.ProfileName, override.ProfileVersion, errors.New("overridden ACP profile version changed in catalog")
		}
		return prof, override.ProfileName, ver, nil
	}
	if participant == domain.Coordinator {
		name := ""
		ver := proj.Coordinator.Version()
		if proj.ProfileRefs.Coordinator != nil {
			name = proj.ProfileRefs.Coordinator.Name
			ver = proj.ProfileRefs.Coordinator.Version
		}
		return proj.Coordinator, name, ver, nil
	}
	name := ""
	ver := proj.Developer.Version()
	if proj.ProfileRefs.Developer != nil {
		name = proj.ProfileRefs.Developer.Name
		ver = proj.ProfileRefs.Developer.Version
	}
	return proj.Developer, name, ver, nil
}

func resolveClaimedProfileForDispatch(snap *ACPRuntimeSnapshot, proj acp.Project, a *store.ACPAssignment) (acp.Profile, error) {
	var prof acp.Profile
	if a.ClaimedProfileName != "" {
		var ok bool
		if snap != nil {
			prof, ok = snap.BaseConfig.Profiles[a.ClaimedProfileName]
			if !ok {
				prof, ok = snap.Resolved.Config.Profiles[a.ClaimedProfileName]
			}
		}
		if !ok {
			return acp.Profile{}, errors.New("claimed ACP profile is not in loaded catalog")
		}
	} else {
		prof = proj.Developer
		if a.Participant == domain.Coordinator {
			prof = proj.Coordinator
		}
	}
	if a.ClaimedProfileVersion != "" && prof.Version() != a.ClaimedProfileVersion {
		return acp.Profile{}, errors.New("claimed ACP profile version mismatch before dispatch")
	}
	if a.ClaimedProfileKey != "" && prof.SafeMeta(a.Workspace).Key != a.ClaimedProfileKey {
		return acp.Profile{}, errors.New("claimed ACP profile key mismatch before dispatch")
	}
	return prof, nil
}

// ResolveSwitchExecutorProfile validates that name exists in the currently
// loaded trusted ACP profile catalog, matches expectedVersion when provided,
// and does not place its private HOME inside forbidden daemon roots.
func ResolveSwitchExecutorProfile(runtime *ACPRuntime, name, expectedVersion string) (store.SwitchExecutorResolvedProfile, error) {
	if runtime == nil {
		return store.SwitchExecutorResolvedProfile{}, domain.Conflict("ACP profile catalog is not loaded")
	}
	snap := runtime.Snapshot()
	if snap == nil || !snap.ACPLoaded {
		return store.SwitchExecutorResolvedProfile{}, domain.Conflict("ACP profile catalog is not loaded")
	}
	prof, ok := snap.BaseConfig.Profiles[name]
	if !ok {
		prof, ok = snap.Resolved.Config.Profiles[name]
	}
	if !ok {
		return store.SwitchExecutorResolvedProfile{}, &domain.Error{Code: "not_found", Message: "ACP profile not found in loaded catalog"}
	}
	ver := prof.Version()
	if expectedVersion != "" && ver != expectedVersion {
		return store.SwitchExecutorResolvedProfile{}, domain.Conflict("ACP profile version does not match loaded catalog")
	}
	if prof.Home != "" {
		resolvedHome, err := filepath.EvalSymlinks(prof.Home)
		if err != nil || resolvedHome != prof.Home {
			return store.SwitchExecutorResolvedProfile{}, domain.Conflict("ACP profile home is unavailable or symlinked")
		}
		if runtime.paths.DataDir != "" && (within(resolvedHome, runtime.paths.DataDir) || within(runtime.paths.DataDir, resolvedHome)) {
			return store.SwitchExecutorResolvedProfile{}, domain.Conflict("ACP profile home overlaps private daemon data directory")
		}
		if runtime.paths.TokenFile != "" && within(resolvedHome, runtime.paths.TokenFile) {
			return store.SwitchExecutorResolvedProfile{}, domain.Conflict("ACP profile home overlaps private daemon token file")
		}
		if pathWithinAnyRoot(runtime.extraForbiddenRoots, resolvedHome) {
			return store.SwitchExecutorResolvedProfile{}, domain.Conflict("ACP profile home overlaps forbidden daemon state")
		}
	}
	return store.SwitchExecutorResolvedProfile{
		Name:    name,
		Version: ver,
	}, nil
}

func profileResolverForProject(snap *ACPRuntimeSnapshot, p acp.Project) func(requestID, participant, workspace string, override *domain.RequestProfileOverride) store.ACPTurnProfile {
	return func(_, participant, workspace string, override *domain.RequestProfileOverride) store.ACPTurnProfile {
		attemptNo := int64(1)
		if override != nil && override.AttemptNo > 0 {
			attemptNo = override.AttemptNo
		}
		profile, name, ver, err := resolveProfileForAssignment(snap, p, participant, override)
		if err != nil {
			// Signal unresolved override cleanly so executeWork fails closed before spawn.
			return store.ACPTurnProfile{
				Name:      name,
				Version:   ver,
				AttemptNo: attemptNo,
			}
		}
		meta := profile.SafeMeta(workspace)
		return store.ACPTurnProfile{
			Key:        meta.Key,
			Name:       name,
			Version:    ver,
			AttemptNo:  attemptNo,
			Model:      meta.Model,
			LevelID:    meta.LevelID,
			LevelValue: meta.LevelValue,
		}
	}
}

func buildProjectClaimOptions(snap *ACPRuntimeSnapshot, projectID string, proj acp.Project) store.ProjectWorkClaimOptions {
	var expectedBindingVer int64
	if snap != nil {
		if bound, ok := snap.Resolved.BoundProjects[projectID]; ok && bound.Version > 0 {
			expectedBindingVer = bound.Version
		}
	}
	return store.ProjectWorkClaimOptions{
		MaxConcurrent:          proj.EffectiveMaxConcurrentRequests(),
		ProjectLimits:          maps.Clone(snap.ProjectLimits),
		VerifyRepoSnapshot:     true,
		ExpectedBindingVersion: expectedBindingVer,
		ReviewMaxRounds:        projectReviewMaxRounds(proj),
		Profile:                profileResolverForProject(snap, proj),
	}
}

func (p *acpWorkerPool) markRepoIdleCheck(projectID string, snap *ACPRuntimeSnapshot) {
	if snap == nil {
		return
	}
	repoDir := snap.ProjectRepoDirs[projectID]
	if repoDir == "" {
		return
	}
	p.mu.Lock()
	if st := p.repos[repoDir]; st != nil && st.triedEpoch[projectID] < st.epoch {
		st.triedEpoch[projectID] = st.epoch
		st.broadcastLocked()
	}
	p.mu.Unlock()
}

func projectsNeedingLiveRepoCheck(snap *ACPRuntimeSnapshot, excludeID string, projectLimit int) []string {
	if snap == nil {
		return nil
	}
	var ids []string
	for id, proj := range snap.Resolved.Config.Projects {
		if id == excludeID {
			continue
		}
		if snap.ProjectRepoDirs[id] == "" || proj.EffectiveMaxConcurrentRequests() < projectLimit {
			ids = append(ids, id)
		}
	}
	return ids
}

const maxClaimRepoStateRetries = 3

type liveClaimRepoState struct {
	snapGen            uint64
	verifiedProjects   map[string]store.VerifiedProjectRepo
	verifiedWorkspaces map[string]string
	checkedUnresolved  map[string]bool
	disjointRoots      map[string]map[string]bool
}

func applyLiveClaimRepoState(claimOpts *store.ProjectWorkClaimOptions, live liveClaimRepoState, checkFresh func() bool) {
	claimOpts.VerifyRepoSnapshot = true
	claimOpts.ProjectRepoDirs = nil
	claimOpts.VerifiedProjectRepos = maps.Clone(live.verifiedProjects)
	claimOpts.WorkspaceRepoDirs = maps.Clone(live.verifiedWorkspaces)
	claimOpts.CheckedUnresolvedRoots = live.checkedUnresolved
	claimOpts.DisjointRootsByRepo = live.disjointRoots
	claimOpts.CheckSnapshotFresh = checkFresh
}

func collectLiveWorkspaceInspectRoots(projectRoot string, openWorkspaces []string, extraRoots map[string]string, extraWorkspaces []string) []string {
	roots := make([]string, 0, len(openWorkspaces)+len(extraRoots)+len(extraWorkspaces)+1)
	roots = append(roots, openWorkspaces...)
	if projectRoot != "" {
		roots = append(roots, projectRoot)
	}
	for _, otherRoot := range extraRoots {
		if otherRoot != "" {
			roots = append(roots, otherRoot)
		}
	}
	for _, ws := range extraWorkspaces {
		if ws != "" {
			roots = append(roots, ws)
		}
	}
	return roots
}

// A slow candidate needs a verified identity before capacity is reserved.
// Give only unresolved candidates one longer pass, outside the transaction.
// A failed inspection cannot be replaced with a cached mapping.
func retryUnresolvedCandidates(ctx context.Context, inspected map[string]repoInspectOutcome, candidates []string) error {
	var retry []string
	for _, root := range candidates {
		if result := inspected[root]; root != "" && (result.err != nil || result.repo.CommonDir == "") {
			retry = append(retry, root)
		}
	}
	if len(retry) == 0 {
		return nil
	}
	fn, timeout := currentRepoInspector()
	resolved, err := inspectRepoBatch(ctx, retry, fn, 2*timeout)
	if err != nil {
		return err
	}
	maps.Copy(inspected, resolved)
	return nil
}

func inspectLiveWorkspaces(
	ctx context.Context,
	projectID, projectRoot string,
	openWorkspaces []string,
	extraRoots map[string]string,
	extraWorkspaces []string,
) (liveClaimRepoState, error) {
	inspected, err := inspectRepoIdentitiesConcurrent(ctx, collectLiveWorkspaceInspectRoots(projectRoot, openWorkspaces, extraRoots, extraWorkspaces))
	if err != nil {
		return liveClaimRepoState{}, err
	}
	if err := retryUnresolvedCandidates(ctx, inspected, openWorkspaces); err != nil {
		return liveClaimRepoState{}, err
	}

	live := liveClaimRepoState{
		verifiedProjects:   make(map[string]store.VerifiedProjectRepo, len(extraRoots)+1),
		verifiedWorkspaces: make(map[string]string, len(inspected)),
		checkedUnresolved:  make(map[string]bool),
	}
	for root, res := range inspected {
		if res.err == nil && res.repo.CommonDir != "" {
			live.verifiedWorkspaces[root] = res.repo.CommonDir
		} else {
			live.checkedUnresolved[root] = true
		}
	}
	recordProject := func(id, root string) {
		if dir := live.verifiedWorkspaces[root]; dir != "" {
			live.verifiedProjects[id] = store.VerifiedProjectRepo{RootPath: root, CommonDir: dir}
		}
	}
	recordProject(projectID, projectRoot)
	for id, root := range extraRoots {
		recordProject(id, root)
	}
	if len(live.checkedUnresolved) > 0 {
		live.disjointRoots, err = live.proveDisjointRoots(ctx, openWorkspaces)
	}
	return live, err
}

// A worktree listing proves disjointness only for the repository that
// provided it. Another candidate may still be pinned to a different,
// currently inaccessible repository. Keep missing proofs conservative.
func (live liveClaimRepoState) proveDisjointRoots(ctx context.Context, candidates []string) (map[string]map[string]bool, error) {
	_, perTimeout := currentRepoInspector()
	disjoint := make(map[string]map[string]bool)
	for _, workspace := range candidates {
		dir := live.verifiedWorkspaces[workspace]
		if dir == "" || disjoint[dir] != nil {
			continue
		}
		budget, err := boundedRepoInspectBudget(ctx, perTimeout)
		if err != nil {
			return nil, err
		}
		subCtx, cancel := context.WithTimeout(ctx, budget)
		roots, rootErr := collectRepositoryBoundaryRoots(subCtx, workspace, "", dir)
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if rootErr != nil || len(roots) == 0 {
			continue
		}
		disjoint[dir] = make(map[string]bool)
		for path := range live.checkedUnresolved {
			if !registeredRootMatchesWorktrees(path, roots) && !local.CheckoutAt(path, []string{dir}) {
				disjoint[dir][path] = true
			}
		}
	}
	return disjoint, nil
}

func registeredRootMatchesWorktrees(otherRoot string, candRoots []string) bool {
	if otherRoot == "" || len(candRoots) == 0 {
		return false
	}
	clean := filepath.Clean(otherRoot)
	if pathWithinAnyRoot(candRoots, clean) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		return pathWithinAnyRoot(candRoots, filepath.Clean(resolved))
	}
	return false
}

func (p *acpWorkerPool) resolveLiveRepoDirsForClaim(
	ctx context.Context,
	projectID string,
	snap *ACPRuntimeSnapshot,
	claimOpts store.ProjectWorkClaimOptions,
) (*ACPRuntimeSnapshot, liveClaimRepoState, bool, error) {
	startGen := uint64(0)
	if snap != nil {
		startGen = snap.Generation
	}
	extraIDs := projectsNeedingLiveRepoCheck(snap, projectID, claimOpts.MaxConcurrent)
	projectRoot, openWorkspaces, extraRoots, extraWorkspaces, err := p.w.Database.ListProjectOpenWorkspaces(ctx, projectID, claimOpts, extraIDs)
	if err != nil || len(openWorkspaces) == 0 {
		return snap, liveClaimRepoState{}, false, err
	}
	state, err := inspectLiveWorkspaces(ctx, projectID, projectRoot, openWorkspaces, extraRoots, extraWorkspaces)
	if err != nil {
		return snap, liveClaimRepoState{}, false, err
	}
	projUpdates, wsUpdates := state.verifiedProjects, state.verifiedWorkspaces
	liveSnapGen := startGen
	if len(projUpdates) > 0 || len(wsUpdates) > 0 {
		if updated, changed, genMatched := p.w.Runtime.updateLiveRepoDirsForGen(startGen, projUpdates, wsUpdates); updated != nil {
			if genMatched {
				snap = updated
				liveSnapGen = updated.Generation
			}
			if changed {
				p.mu.Lock()
				p.syncRepoFairnessLocked(updated)
				p.mu.Unlock()
			}
		}
	}
	state.snapGen = liveSnapGen
	return snap, state, true, nil
}

func waitForSlotWork(ctx context.Context, stopClaim, wake <-chan struct{}, tick <-chan time.Time) bool {
	select {
	case <-ctx.Done():
		return false
	case <-stopClaim:
		return false
	case <-wake:
		return true
	case <-tick:
		return true
	}
}

func claimedWorkWorkspace(work *store.ClaimedProjectWork) string {
	switch {
	case work == nil:
		return ""
	case work.Assignment != nil:
		return work.Assignment.Workspace
	case work.Review != nil:
		return work.Review.Workspace.ProjectRoot
	case work.AcceptanceCheck != nil:
		return work.AcceptanceCheck.Workspace.ProjectRoot
	case work.TechOp != nil:
		return work.TechOp.Workspace.ProjectRoot
	case work.RequestResearch != nil:
		return work.RequestResearch.Workspace
	default:
		return ""
	}
}

// waitLoadedProjectSnapshot returns the current runtime snapshot and project
// configuration when projectID is active. If projectID is temporarily absent
// from a snapshot, the slot pauses until either a new snapshot restores it, the
// supervisor closes stopClaim, or ctx is canceled—keeping slot count aligned
// with live goroutines even if supervise skips an intermediate snapshot.
func (p *acpWorkerPool) waitLoadedProjectSnapshot(ctx context.Context, stopClaim <-chan struct{}, projectID string) (*ACPRuntimeSnapshot, acp.Project, bool) {
	for {
		if ctx.Err() != nil || channelClosed(stopClaim) {
			return nil, acp.Project{}, false
		}
		changed := p.w.Runtime.WaitChanged()
		snap := p.w.Runtime.Snapshot()
		if proj, ok := loadedProjectFromSnapshot(snap, projectID); ok {
			return snap, proj, true
		}
		callOnSlotProjectMissing(projectID)
		select {
		case <-ctx.Done():
			return nil, acp.Project{}, false
		case <-stopClaim:
			return nil, acp.Project{}, false
		case <-changed:
		}
	}
}

func (p *acpWorkerPool) claimAndRunSlotWork(
	ctx context.Context,
	entry *projectWorkerEntry,
	stopClaim <-chan struct{},
	snap *ACPRuntimeSnapshot,
	liveState liveClaimRepoState,
	fairEpoch uint64,
	tick <-chan time.Time,
) (keepRunning, staleRetry bool, fatalErr error) {
	prevSnap := snap
	snap = p.w.Runtime.Snapshot()
	proj, ok := loadedProjectFromSnapshot(snap, entry.id)
	if !ok {
		p.markRepoClaimAttempt(entry, prevSnap, fairEpoch, false)
		return true, false, nil
	}
	if snap == nil || snap.Generation != liveState.snapGen {
		p.markRepoClaimAttempt(entry, prevSnap, fairEpoch, false)
		return true, true, nil
	}
	expectedGen := liveState.snapGen
	claimOpts := buildProjectClaimOptions(snap, entry.id, proj)
	applyLiveClaimRepoState(&claimOpts, liveState, func() bool {
		cur := p.w.Runtime.Snapshot()
		return cur != nil && cur.Generation == expectedGen
	})
	work, err := p.w.claimProjectWork(ctx, entry.id, claimOpts)
	p.markRepoClaimAttempt(entry, snap, fairEpoch, err == nil && work != nil)
	if errors.Is(err, store.ErrClaimRepoStateStale) {
		return true, true, nil
	}
	if err != nil {
		return false, false, err
	}
	if work == nil {
		return waitForSlotWork(ctx, stopClaim, entry.wake, tick), false, nil
	}
	signalSlotWake(entry.wake)
	execErr := p.executeWork(ctx, snap, proj, work, work.RepoDir)
	completedRepoDir := work.RepoDir
	if completedRepoDir == "" {
		completedRepoDir = liveState.verifiedWorkspaces[claimedWorkWorkspace(work)]
	}
	p.finishRepoWork(entry, p.w.Runtime.Snapshot(), completedRepoDir)
	if execErr != nil {
		return false, false, execErr
	}
	signalSlotWake(entry.wake)
	return true, false, nil
}

func (p *acpWorkerPool) stepSlotDirectRequests(ctx context.Context, entry *projectWorkerEntry, snap *ACPRuntimeSnapshot, proj acp.Project) bool {
	if !entry.directMu.TryLock() {
		return true
	}
	defer entry.directMu.Unlock()
	if entry.directPrepareBackoff == nil {
		entry.directPrepareBackoff = make(map[string]time.Time)
	}
	progressed, dErr := p.w.stepDirectProjectRequests(ctx, snap, entry.id, proj, p.workspaces, entry.directPrepareBackoff)
	if dErr != nil {
		if ctx.Err() == nil {
			p.recordFatal(dErr)
		}
		return false
	}
	if progressed {
		signalSlotWake(entry.wake)
	}
	return true
}

func (p *acpWorkerPool) runSlot(ctx context.Context, entry *projectWorkerEntry, stopClaim <-chan struct{}) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	staleRetries := 0

	for ctx.Err() == nil && !channelClosed(stopClaim) {
		snap, proj, ok := p.waitLoadedProjectSnapshot(ctx, stopClaim, entry.id)
		if !ok {
			return
		}
		if !p.stepSlotDirectRequests(ctx, entry, snap, proj) {
			return
		}
		claimOpts := buildProjectClaimOptions(snap, entry.id, proj)
		snap, liveState, hasOpen, err := p.resolveLiveRepoDirsForClaim(ctx, entry.id, snap, claimOpts)
		if err != nil {
			if ctx.Err() == nil {
				p.recordFatal(err)
			}
			return
		}
		if !hasOpen {
			staleRetries = 0
			p.markRepoIdleCheck(entry.id, snap)
			if !waitForSlotWork(ctx, stopClaim, entry.wake, ticker.C) {
				return
			}
			continue
		}
		fairEpoch := p.waitRepoFairTurn(ctx, stopClaim, entry.id, snap)
		if ctx.Err() != nil || channelClosed(stopClaim) {
			return
		}
		callBeforeClaimAfterInspect(ctx, entry.id)
		if ctx.Err() != nil || channelClosed(stopClaim) {
			return
		}
		keepRunning, staleRetry, fatalErr := p.claimAndRunSlotWork(ctx, entry, stopClaim, snap, liveState, fairEpoch, ticker.C)
		if fatalErr != nil {
			if ctx.Err() == nil {
				p.recordFatal(fatalErr)
			}
			return
		}
		if staleRetry {
			staleRetries++
			if staleRetries < maxClaimRepoStateRetries {
				continue
			}
			staleRetries = 0
			if !waitForSlotWork(ctx, stopClaim, entry.wake, ticker.C) {
				return
			}
			continue
		}
		staleRetries = 0
		if !keepRunning {
			return
		}
	}
}

func (p *acpWorkerPool) executeWork(ctx context.Context, snap *ACPRuntimeSnapshot, proj acp.Project, work *store.ClaimedProjectWork, claimedRepoDir string) error {
	if work.Review != nil {
		return p.w.runReview(ctx, snap, work.Review, proj.Review, p.lock, p.workspaces)
	}
	if work.AcceptanceCheck != nil {
		return p.w.runAcceptanceCheck(ctx, snap, work.AcceptanceCheck, proj.DeliveryChecks, p.lock)
	}
	if work.TechOp != nil {
		return p.w.runTechOp(ctx, snap, proj, work.TechOp, p.lock, p.workspaces)
	}
	if work.RequestResearch != nil {
		return p.w.runRequestResearch(ctx, p.instance, snap, proj, work.RequestResearch, claimedRepoDir, p.lock, p.workspaces)
	}
	a := work.Assignment
	profile, profErr := resolveClaimedProfileForDispatch(snap, proj, a)
	if profErr != nil {
		if err := p.w.checkAdmission(); err != nil {
			return err
		}
		return p.w.Database.FinishACPWithObservation(ctx, a, profErr.Error(), store.ACPTurnFinish{
			FailureKind:  "config",
			FailureStage: "preflight",
		})
	}
	timeoutSec := snap.Resolved.Config.TurnTimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 900
	}
	turnCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	reason, obs, releaseKey, releaseMeta, err := p.w.turn(turnCtx, p.instance, snap, a, profile, claimedRepoDir, p.lock, p.workspaces)
	// Capture turn deadline expiry after supervised cleanup and before cancelling
	// the turn context. A successful prompt whose cleanup crossed the deadline
	// must not authorize server-side handoff recovery on the live daemon context.
	turnExpired := turnCtx.Err() != nil
	cancel()
	// On daemon shutdown leave the exact durable phase for startup reconciliation.
	if ctx.Err() != nil {
		return nil
	}
	if errors.Is(err, store.ErrACPNoLongerReady) {
		if err = p.w.checkAdmission(); err != nil {
			return err
		}
		// Release only after runACP has returned with confirmed adapter/descendant cleanup.
		return p.w.Database.ReleaseACPSetup(ctx, a, releaseKey, releaseMeta)
	}
	if err != nil {
		return err
	}
	if err = p.w.checkAdmission(); err != nil {
		return err
	}
	if turnExpired {
		obs.HandoffClearance = store.HandoffClearanceVeto
	}
	if handled, err := p.finalizeOpenCandidateCommitIntent(ctx, a, reason, turnExpired, obs); handled || err != nil {
		return err
	}
	return p.w.finishACPWork(ctx, p.workspaces, a, profile, reason, obs, releaseKey, releaseMeta)
}

func (p *acpWorkerPool) finalizeOpenCandidateCommitIntent(
	ctx context.Context,
	a *store.ACPAssignment,
	reason string,
	turnExpired bool,
	obs store.ACPTurnFinish,
) (bool, error) {
	if p.workspaces == nil {
		return false, nil
	}
	intent, iErr := p.w.Database.OpenCandidateCommitIntentForClaim(ctx, a.Claim)
	if iErr != nil {
		return false, iErr
	}
	if intent == nil {
		return false, nil
	}
	if reason != "" || turnExpired || obs.FailureKind != "" {
		abortMsg := reason
		if abortMsg == "" && turnExpired {
			abortMsg = "developer turn timed out after candidate submission"
		} else if abortMsg == "" {
			abortMsg = "developer turn failed after candidate submission (" + obs.FailureKind + ")"
		}
		_, aErr := p.w.Database.AbortCandidateCommitIntent(ctx, intent.ID, abortMsg, obs)
		return true, aErr
	}
	_, fErr := p.workspaces.FinalizeSubmittedCandidateCommit(ctx, *intent, obs, nil)
	return true, fErr
}

func signalSlotWake(wake chan<- struct{}) {
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (w *ACPWorkers) checkAdmission() error {
	if w.CheckAdmission == nil {
		return nil
	}
	return w.CheckAdmission()
}

func (w *ACPWorkers) claimProjectWork(ctx context.Context, id string, opts store.ProjectWorkClaimOptions) (*store.ClaimedProjectWork, error) {
	if err := w.checkAdmission(); err != nil {
		return nil, err
	}
	work, err := w.Database.ClaimProjectWork(ctx, id, opts)
	if err == nil && work != nil {
		err = w.checkAdmission()
	}
	return work, err
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func (w *ACPWorkers) safeRoots(workspace, home string) bool {
	for _, root := range []string{workspace, home} {
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil || resolved != root || within(root, w.Paths.DataDir) || within(w.Paths.DataDir, root) || within(root, w.Paths.TokenFile) {
			return false
		}
	}
	return true
}

// Keep grants outside the project, profile home and database. Scope the
// runtime directory to the exclusively locked store, even for a copied DB.
func (w *ACPWorkers) grantDirectory(instance string) string {
	return GrantDirectory(w.Paths.DataDir, instance)
}

func prepareGrantDirectory(dir string) error {
	if err := local.ValidatePrivateFileDestination(filepath.Join(dir, "grant")); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// Endpoints, grants, and per-turn MCP status files from a previous daemon are stale.
		if strings.HasSuffix(entry.Name(), ".grant") ||
			strings.HasSuffix(entry.Name(), ".mcp-status.json") ||
			strings.HasPrefix(entry.Name(), ".artel-") {
			if err = root.Remove(entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}

func toStoreTurnCost(c *acp.Cost) *store.ACPTurnCost {
	if c == nil {
		return nil
	}
	return &store.ACPTurnCost{Amount: c.Amount, Currency: c.Currency}
}

func toStoreTurnFinish(obs acp.TurnObservation) store.ACPTurnFinish {
	return store.ACPTurnFinish{
		Adapter:                 obs.Adapter,
		AdapterVersion:          obs.AdapterVersion,
		FailureKind:             obs.FailureKind,
		FailureStage:            obs.FailureStage,
		RPCCode:                 obs.RPCCode,
		RPCErrorCategory:        obs.RPCErrorCategory,
		SetupRetryable:          obs.SetupRetryable && !obs.PromptStarted,
		SetupMissingModelOption: obs.SetupMissingModelOption && !obs.PromptStarted,
		StopReason:              obs.StopReason,
		SessionReused:           obs.SessionReused,
		PromptFinished:          obs.PromptFinished,
		Usage: store.ACPTurnUsage{
			ModelCalls:        obs.Usage.ModelCalls,
			InputTokens:       obs.Usage.InputTokens,
			OutputTokens:      obs.Usage.OutputTokens,
			CachedReadTokens:  obs.Usage.CachedReadTokens,
			CachedWriteTokens: obs.Usage.CachedWriteTokens,
			ThoughtTokens:     obs.Usage.ThoughtTokens,
			TotalTokens:       obs.Usage.TotalTokens,
			Cost:              toStoreTurnCost(obs.Usage.Cost),
		},
		PrePromptSessionCost:      toStoreTurnCost(obs.PrePromptSessionCost),
		SessionCost:               toStoreTurnCost(obs.SessionCost),
		ExplicitTurnCost:          obs.ExplicitTurnCost,
		HandoffClearance:          obs.HandoffClearance.String(),
		ArtelTransport:            obs.ArtelTransport,
		LoadFallback:              obs.LoadFallback,
		PermissionApprovals:       obs.PermissionApprovals,
		PermissionDenials:         obs.PermissionDenials,
		PermissionConnectDenials:  obs.PermissionConnectDenials,
		PermissionPromptDenials:   obs.PermissionPromptDenials,
		PermissionDeniedArtelMCP:  obs.PermissionDeniedArtelMCP,
		PermissionDeniedNonArtel:  obs.PermissionDeniedNonArtel,
		AdapterPermissionDenials:  obs.AdapterPermissionDenials,
		AdapterPermissionTimeouts: obs.AdapterPermissionTimeouts,
		ToolCallsObserved:         obs.ToolCallsObserved,
		FailedToolCalls:           obs.FailedToolCalls,
		MCPAttached:               obs.MCPAttached,
	}
}

func pendingMissingModelProfileMismatch(a *store.ACPAssignment, key string) bool {
	return a.SetupMissingModelRetries > 0 && (a.ProfileKey == "" || key != a.ProfileKey)
}

func (w *ACPWorkers) validateTurnPrerequisites(a *store.ACPAssignment, p acp.Profile, artelctl string) string {
	if !w.safeRoots(a.Workspace, p.Home) {
		return "workspace or profile home unavailable, changed, or overlaps private daemon state"
	}
	if transport, _ := p.EffectiveArtelTransport(); acp.ProfileUsesSandbox(p.Command) && transport == acp.ArtelTransportCLI {
		return "terminal sandbox (--sandbox) blocks host artelctl CLI and loopback TCP; configure artel_transport=mcp or use an externally isolated environment"
	}
	info, err := os.Stat(artelctl)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return "configured artelctl executable unavailable"
	}
	return ""
}

// Only an explicit owner opt-in can change the session mode of a pinned
// legacy profile. Keep the catalog and its signed-off version intact.
func (w *ACPWorkers) enableLegacyAgyAuto(requestID string, p *acp.Profile) bool {
	if w.AgyAutoRequest == "" || requestID != w.AgyAutoRequest || len(p.Options) != 0 ||
		(p.Level != nil && p.Level.ID != "thought_level") || len(p.Command) == 0 ||
		filepath.Base(p.Command[0]) != "agy" || !slices.Equal(p.Command, acp.SandboxedAgyCommand(p.Command[0])) {
		return false
	}
	p.Options = acp.AgyAutoOptions()
	return true
}

func turnPreviousSession(a *store.ACPAssignment, key string, isolated bool) string {
	if isolated || key != a.ProfileKey {
		return ""
	}
	return a.Session
}

func turnPersistedSession(sessionID string, isolated bool) string {
	if isolated {
		return ""
	}
	return sessionID
}

const (
	acpActivityInterval   = 200 * time.Millisecond
	acpActivityWriteLimit = 25 * time.Millisecond
)

type observedACPActivity struct {
	activity domain.ACPActivity
	at       time.Time
}

// bufferACPActivity keeps one sample and a wake signal. The reader never
// acquires a SQLite connection or waits for the writer to finish.
func bufferACPActivity(ctx context.Context, write func(context.Context, observedACPActivity)) func(domain.ACPActivity) {
	var latest atomic.Pointer[observedACPActivity]
	wake := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			if ctx.Err() != nil {
				return
			}
			if sample := latest.Swap(nil); sample != nil {
				writeCtx, cancel := context.WithTimeout(ctx, acpActivityWriteLimit)
				write(writeCtx, *sample)
				cancel()
			}
			timer := time.NewTimer(acpActivityInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return func(activity domain.ACPActivity) {
		latest.Store(&observedACPActivity{activity: activity, at: time.Now().UTC()})
		signalSlotWake(wake)
	}
}

// Check after slow worktree preparation and immediately before handing
// an assignment credential or checkout to an external process.
func (w *ACPWorkers) dispatchBindingCurrent(ctx context.Context, snap *ACPRuntimeSnapshot, id string) (bool, error) {
	expected, bound := snap.Resolved.BoundProjects[id]
	if !bound {
		return true, nil
	}
	current, active, err := w.Database.DispatchProjectACPBinding(ctx, id, expected.CanonicalRoot)
	if errors.Is(err, store.ErrACPNoLongerReady) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return active && sameProjectACPBinding(current, expected), nil
}

func (w *ACPWorkers) publishAssignmentGrant(ctx context.Context, snap *ACPRuntimeSnapshot, instance string, a *store.ACPAssignment) (string, func(), string, error) {
	if err := w.checkAdmission(); err != nil {
		return "", nil, "", err
	}
	if current, err := w.dispatchBindingCurrent(ctx, snap, a.ProjectID); err != nil {
		return "", nil, "", err
	} else if !current {
		return "", nil, "", store.ErrACPNoLongerReady
	}
	file := filepath.Join(w.grantDirectory(instance), a.Claim+".grant")
	credential := NewClaimCredential(w.OwnerToken, instance, a.RequestID, a.Participant, a.Claim)
	if a.ExecutionMode == domain.ExecutionModeDirect {
		credential.ExecutionMode = domain.ExecutionModeDirect
	}
	credential.Daemon = w.Daemon
	grant, err := json.Marshal(credential)
	if err != nil || local.WritePrivateFile(file, grant, false) != nil {
		return "", nil, "could not publish assignment credential", nil
	}
	cleanup := func() { _ = os.Remove(file) }
	if err = w.checkAdmission(); err != nil {
		cleanup()
		return "", nil, "", err
	}
	return file, cleanup, "", nil
}

func mapTurnLookupError(ctx, lookupCtx context.Context, err error, timeoutMsg string) (string, string, error) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(lookupCtx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return timeoutMsg, acp.FailureTimeout, nil
	}
	if ctx.Err() != nil {
		return "", "", nil
	}
	return "", "", err
}

func (w *ACPWorkers) verifyBoundTurnProfileMatch(
	ctx, lookupCtx context.Context,
	snap *ACPRuntimeSnapshot,
	a *store.ACPAssignment,
	p acp.Profile,
	binding domain.ProjectACPBinding,
) (string, string, error) {
	const changedMsg = "bound ACP profile or repository identity changed before dispatch"
	if snap != nil {
		if snapBinding, ok := snap.Resolved.BoundProjects[a.ProjectID]; ok && snapBinding.Version != binding.Version {
			return changedMsg, acp.FailureConfig, nil
		}
	}
	if !a.ClaimedFromOverride {
		if acp.VerifyRoleProfileBinding(a.Participant, p, binding) != nil {
			return changedMsg, acp.FailureConfig, nil
		}
		return "", "", nil
	}
	ov, ovErr := w.Database.EffectiveProfileOverride(lookupCtx, a.RequestID, a.Participant)
	if ovErr != nil {
		return mapTurnLookupError(ctx, lookupCtx, ovErr, "ACP turn timed out during profile override verification")
	}
	if ov == nil || ov.ProfileName != a.ClaimedProfileName || ov.ProfileVersion != a.ClaimedProfileVersion || ov.AttemptNo != a.AttemptNo || p.Version() != ov.ProfileVersion {
		return changedMsg, acp.FailureConfig, nil
	}
	return "", "", nil
}

func (w *ACPWorkers) verifyBoundTurnProject(
	ctx, lookupCtx context.Context,
	snap *ACPRuntimeSnapshot,
	a *store.ACPAssignment,
	p acp.Profile,
	binding domain.ProjectACPBinding,
) (string, string, error) {
	const changedMsg = "bound ACP profile or repository identity changed before dispatch"
	projRow, projFound, projErr := w.Database.Project(lookupCtx, a.ProjectID)
	if projErr != nil {
		return mapTurnLookupError(ctx, lookupCtx, projErr, "ACP turn timed out during profile binding verification")
	}
	if projFound && (projRow.Archived || projRow.RootPath != binding.CanonicalRoot) {
		return "", "", store.ErrACPNoLongerReady
	}
	if !projFound || projRow.RootPath != a.Workspace || binding.CanonicalRoot != a.Workspace {
		return changedMsg, acp.FailureConfig, nil
	}
	if reason, kind, err := w.verifyBoundTurnProfileMatch(ctx, lookupCtx, snap, a, p, binding); err != nil || reason != "" || ctx.Err() != nil {
		return reason, kind, err
	}
	_, matched, repoErr := verifyLiveBoundRepo(ctx, a.Workspace, binding)
	if repoErr != nil {
		if reason, kind, err := mapTurnLookupError(ctx, ctx, repoErr, "ACP turn timed out during repository verification"); err == nil && (reason != "" || ctx.Err() != nil) {
			return reason, kind, nil
		}
		return changedMsg, acp.FailureConfig, nil
	}
	if !matched {
		return changedMsg, acp.FailureConfig, nil
	}
	return "", "", nil
}

func (w *ACPWorkers) checkTurnProfilePreconditions(ctx context.Context, snap *ACPRuntimeSnapshot, a *store.ACPAssignment, p acp.Profile, key string) (*domain.ProjectACPBinding, string, string, error) {
	lookupCtx, cancelLookup := turnBindingLookupContext(ctx, a.ProjectID)
	defer cancelLookup()
	binding, bound, err := w.Database.ProjectACPBinding(lookupCtx, a.ProjectID)
	if err != nil {
		reason, kind, mappedErr := mapTurnLookupError(ctx, lookupCtx, err, "ACP turn timed out during profile binding verification")
		return nil, reason, kind, mappedErr
	}
	if !bound {
		if snap != nil {
			if _, wasBound := snap.Resolved.BoundProjects[a.ProjectID]; wasBound {
				return nil, "bound ACP profile or repository identity changed before dispatch", acp.FailureConfig, nil
			}
		}
	} else {
		reason, kind, verifyErr := w.verifyBoundTurnProject(ctx, lookupCtx, snap, a, p, binding)
		if verifyErr != nil || reason != "" || ctx.Err() != nil {
			return nil, reason, kind, verifyErr
		}
	}
	if pendingMissingModelProfileMismatch(a, key) {
		return nil, "ACP profile changed before pending missing-model-option retry", acp.FailureConfig, nil
	}
	if bound {
		copied := binding
		return &copied, "", "", nil
	}
	return nil, "", "", nil
}

func (w *ACPWorkers) updateVerifiedWorkspaceRepoDir(ctx context.Context, projectID, workspace, commonDir string) {
	if w.Runtime == nil || commonDir == "" {
		return
	}
	var projUpdates map[string]store.VerifiedProjectRepo
	if projectID != "" && workspace != "" && w.Database != nil {
		if projRow, found, err := w.Database.Project(ctx, projectID); err == nil && found && !projRow.Archived && projRow.RootPath == workspace {
			projUpdates = map[string]store.VerifiedProjectRepo{projectID: {RootPath: workspace, CommonDir: commonDir}}
		}
	}
	var wsUpdates map[string]string
	if workspace != "" {
		wsUpdates = map[string]string{workspace: commonDir}
	}
	w.Runtime.UpdateLiveRepoDirs(projUpdates, wsUpdates)
}

func (w *ACPWorkers) isNonGitProject(ctx context.Context, projectID string) (bool, error) {
	if w.Database == nil || projectID == "" {
		return false, nil
	}
	proj, found, err := w.Database.Project(ctx, projectID)
	if err != nil || !found {
		return false, err
	}
	return proj.EffectiveWorkspaceMode() == domain.ProjectWorkspaceModeNone, nil
}

func (w *ACPWorkers) verifyClaimedTurnRepo(ctx context.Context, a *store.ACPAssignment, claimedRepoDir string) (string, string, error) {
	if nonGit, err := w.isNonGitProject(ctx, a.ProjectID); err != nil {
		return mapTurnLookupError(ctx, ctx, err, "ACP turn timed out during project lookup")
	} else if nonGit {
		info, statErr := os.Stat(a.Workspace)
		if statErr != nil || !info.IsDir() {
			return "non-git project workspace directory unavailable", acp.FailurePreflight, nil
		}
		return "", "", nil
	}
	fn, _ := currentRepoInspector()
	liveRepo, repoErr := fn(ctx, a.Workspace)
	if repoErr != nil {
		if errors.Is(repoErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "ACP turn timed out during repository verification", acp.FailureTimeout, nil
		}
		if ctx.Err() != nil {
			return "", "", nil
		}
		return SafeWorkspaceReason(repoErr), acp.FailurePreflight, nil
	}
	// Even if the longer turn deadline allows Git to finish, this claim
	// reserved no shared capacity. Releasing would repeat the short
	// discovery indefinitely. Surface one terminal preflight failure.
	if claimedRepoDir == "" {
		return "ACP repository discovery exceeded the pre-claim budget", acp.FailureTimeout, nil
	}
	if liveRepo.CommonDir != claimedRepoDir {
		w.updateVerifiedWorkspaceRepoDir(ctx, a.ProjectID, a.Workspace, liveRepo.CommonDir)
		if w.Database != nil {
			ws, hasWS, wsErr := w.Database.RequestWorkspace(ctx, a.RequestID)
			if wsErr != nil {
				return mapTurnLookupError(ctx, ctx, wsErr, "ACP turn timed out during workspace verification")
			}
			if hasWS && ((ws.RepoCommonDir != "" && liveRepo.CommonDir != ws.RepoCommonDir) ||
				(ws.ProjectRoot != "" && ws.ProjectRoot != a.Workspace)) {
				return SafeWorkspaceReason(worktree.ErrRepositoryMismatch), acp.FailurePreflight, nil
			}
		}
		return "", "", store.ErrACPNoLongerReady
	}
	return "", "", nil
}

func (w *ACPWorkers) prepareArtifactCardWorkspaceInGitProject(ctx context.Context, a *store.ACPAssignment, card domain.RequestCard, workspaces *RequestWorkspaces) (worktree.VerifiedWorkspace, func(), error) {
	if w.Database == nil {
		ws, err := workspaces.Prepare(ctx, a.RequestID, a.Workspace)
		return ws, nil, err
	}
	inputs, err := w.Database.LoadArtifactTurnInputs(ctx, a.RequestID, card.ID)
	if err != nil {
		return worktree.VerifiedWorkspace{}, nil, err
	}
	gitBin, err := resolveTrustedGitBinary()
	if err != nil {
		return worktree.VerifiedWorkspace{}, nil, err
	}
	parentDir := filepath.Join(filepath.Clean(w.Paths.DataDir)+".worktrees", "artifact-inputs")
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return worktree.VerifiedWorkspace{}, nil, err
	}
	rawSnapDir, err := os.MkdirTemp(parentDir, card.ID+"-*")
	if err != nil {
		return worktree.VerifiedWorkspace{}, nil, err
	}
	snapDir := rawSnapDir
	if resolved, evalErr := filepath.EvalSymlinks(rawSnapDir); evalErr == nil && filepath.IsAbs(resolved) {
		snapDir = resolved
	}
	cleanup := func() { removeReadOnlyTree(snapDir) }
	// #nosec G302 -- Private ephemeral snapshot directory for artifact task inputs.
	if err := os.Chmod(snapDir, 0o700); err != nil {
		cleanup()
		return worktree.VerifiedWorkspace{}, nil, err
	}
	if err := exportArtifactTurnInputsSnapshot(ctx, gitBin, inputs, snapDir); err != nil {
		cleanup()
		return worktree.VerifiedWorkspace{}, nil, err
	}
	projectRoot := inputs.ProjectRoot
	if projectRoot == "" {
		projectRoot = a.Workspace
	}
	return worktree.VerifiedWorkspace{
		Binding: store.RequestWorkspace{
			RequestID:     a.RequestID,
			ProjectRoot:   projectRoot,
			RepoCommonDir: inputs.RepoCommonDir,
			BaseRevision:  inputs.BaseRevision,
			WorktreePath:  snapDir,
			State:         store.RequestWorkspaceReady,
		},
	}, cleanup, nil
}

func exportArtifactTurnInputsSnapshot(ctx context.Context, gitBin string, inputs store.ArtifactTurnInputs, destRoot string) error {
	switch len(inputs.GitDeps) {
	case 0:
		if inputs.BaseRevision == "" || inputs.ProjectRoot == "" {
			return nil
		}
		if err := exportExactRevisionTreeSnapshot(ctx, gitBin, inputs.ProjectRoot, inputs.BaseRevision, destRoot); err != nil {
			return err
		}
	case 1:
		dep := inputs.GitDeps[0]
		sourceDir := dep.WorktreePath
		if sourceDir == "" {
			sourceDir = inputs.ProjectRoot
		}
		if err := exportExactRevisionTreeSnapshot(ctx, gitBin, sourceDir, dep.HeadRevision, destRoot); err != nil {
			return err
		}
	default:
		for _, dep := range inputs.GitDeps {
			depDest := filepath.Join(destRoot, "deps", dep.CardID)
			if err := os.MkdirAll(depDest, 0o700); err != nil {
				return err
			}
			sourceDir := dep.WorktreePath
			if sourceDir == "" {
				sourceDir = inputs.ProjectRoot
			}
			if err := exportExactRevisionTreeSnapshot(ctx, gitBin, sourceDir, dep.HeadRevision, depDest); err != nil {
				return err
			}
		}
	}
	if err := writeArtifactDepSnapshots(destRoot, inputs.ArtifactDeps); err != nil {
		return err
	}
	return chmodArtifactSnapshotFilesReadOnly(destRoot)
}

func chmodArtifactSnapshotFilesReadOnly(destRoot string) error {
	root, err := os.OpenRoot(destRoot)
	if err != nil {
		return err
	}
	err = chmodArtifactSnapshotDir(root, ".")
	closeErr := root.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// Protect the root directory itself against unlink/rename replacement.
	// #nosec G302 -- Read-only owner-only directory mode for immutable snapshot inputs.
	return os.Chmod(destRoot, 0o500)
}

func chmodArtifactSnapshotDir(root *os.Root, dir string) error {
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return readErr
	}
	for _, entry := range entries {
		rel := entry.Name()
		if dir != "." {
			rel = filepath.Join(dir, rel)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if entry.IsDir() {
			if err := chmodArtifactSnapshotDir(root, rel); err != nil {
				return err
			}
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		perm := os.FileMode(0o400)
		if info.Mode().Perm()&0o100 != 0 {
			perm = 0o500
		}
		rf, err := root.Open(rel)
		if err != nil {
			return err
		}
		chErr := rf.Chmod(perm)
		_ = rf.Close()
		if chErr != nil {
			return chErr
		}
	}
	if dir != "." {
		df, err := root.Open(dir)
		if err != nil {
			return err
		}
		chErr := df.Chmod(0o500)
		_ = df.Close()
		if chErr != nil {
			return chErr
		}
	}
	return nil
}

func runOptionalCleanup(fn func()) {
	if fn != nil {
		fn()
	}
}

func (w *ACPWorkers) prepareTaskResultOrRequestWorkspace(
	ctx context.Context,
	a *store.ACPAssignment,
	workspaces *RequestWorkspaces,
) (worktree.VerifiedWorkspace, func(), error) {
	if !domain.ProtocolUsesTaskResult(a.ProtocolVersion) || a.Participant == domain.Coordinator {
		verified, err := workspaces.Prepare(ctx, a.RequestID, a.Workspace)
		return verified, nil, err
	}
	if w.Database != nil {
		val, rErr := w.Database.ReadRequest(ctx, store.RequestTarget{
			Action: "card", Actor: domain.RequestOwner, RequestID: a.RequestID, CardID: a.Participant,
		}, store.RequestQuery{})
		if rErr != nil {
			return worktree.VerifiedWorkspace{}, nil, rErr
		}
		if c, ok := val.(domain.RequestCard); ok {
			if c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact {
				return w.prepareArtifactCardWorkspaceInGitProject(ctx, a, c, workspaces)
			}
			// Do not permanently pin a per-card worktree while a planned card
			// is still held in consultation=pending or waiting on unaccepted
			// dependencies (directed message-only turns must reply without
			// blocking on PrepareCard before dependencies are accepted).
			if c.State == "planned" && (c.InConsultation() || (c.DependenciesReady != nil && !*c.DependenciesReady)) {
				verified, err := workspaces.Prepare(ctx, a.RequestID, a.Workspace)
				return verified, nil, err
			}
		}
	}
	verified, err := workspaces.PrepareCard(ctx, a.RequestID, a.Participant, a.Workspace)
	return verified, nil, err
}

func (w *ACPWorkers) prepareVerifiedNonGitTurnWorkspace(
	ctx context.Context,
	a *store.ACPAssignment,
	p acp.Profile,
) (worktree.VerifiedWorkspace, func(), string, store.ACPTurnFinish, error) {
	if !w.safeRoots(a.Workspace, p.Home) {
		return worktree.VerifiedWorkspace{}, nil, "workspace or profile home unavailable, changed, or overlaps private daemon state", store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, nil
	}
	if domain.ProtocolUsesTaskResult(a.ProtocolVersion) {
		verified, cleanupWS, prepErr := w.prepareNonGitArtifactTurnWorkspace(ctx, a)
		if prepErr != nil {
			runOptionalCleanup(cleanupWS)
			if errors.Is(prepErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return worktree.VerifiedWorkspace{}, nil, "ACP turn timed out during workspace preparation", store.ACPTurnFinish{FailureKind: acp.FailureTimeout}, nil
			}
			if ctx.Err() != nil {
				return worktree.VerifiedWorkspace{}, nil, "", store.ACPTurnFinish{}, nil
			}
			return worktree.VerifiedWorkspace{}, nil, SafeWorkspaceReason(prepErr), store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, nil
		}
		if !w.safeRoots(verified.Binding.WorktreePath, p.Home) {
			runOptionalCleanup(cleanupWS)
			return worktree.VerifiedWorkspace{}, nil, "workspace or profile home unavailable, changed, or overlaps private daemon state", store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, nil
		}
		return verified, cleanupWS, "", store.ACPTurnFinish{}, nil
	}
	verified := worktree.VerifiedWorkspace{
		Binding: store.RequestWorkspace{
			RequestID:    a.RequestID,
			ProjectRoot:  a.Workspace,
			WorktreePath: a.Workspace,
			State:        store.RequestWorkspaceReady,
		},
	}
	return verified, nil, "", store.ACPTurnFinish{}, nil
}

func (w *ACPWorkers) prepareVerifiedTurnWorkspace(
	ctx context.Context,
	a *store.ACPAssignment,
	p acp.Profile,
	key string,
	boundBinding *domain.ProjectACPBinding,
	claimedRepoDir string,
	workspaces *RequestWorkspaces,
) (worktree.VerifiedWorkspace, func(), string, store.ACPTurnFinish, error) {
	if nonGit, err := w.isNonGitProject(ctx, a.ProjectID); err != nil {
		reason, kind, mappedErr := mapTurnLookupError(ctx, ctx, err, "ACP turn timed out during project lookup")
		if mappedErr != nil {
			return worktree.VerifiedWorkspace{}, nil, "", store.ACPTurnFinish{}, mappedErr
		}
		if reason != "" {
			return worktree.VerifiedWorkspace{}, nil, reason, store.ACPTurnFinish{FailureKind: kind}, nil
		}
		return worktree.VerifiedWorkspace{}, nil, "", store.ACPTurnFinish{}, nil
	} else if nonGit {
		return w.prepareVerifiedNonGitTurnWorkspace(ctx, a, p)
	}
	verified, cleanupWS, err := w.prepareTaskResultOrRequestWorkspace(ctx, a, workspaces)
	if err != nil {
		runOptionalCleanup(cleanupWS)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return worktree.VerifiedWorkspace{}, nil, "ACP turn timed out during workspace preparation", store.ACPTurnFinish{FailureKind: acp.FailureTimeout}, nil
		}
		if ctx.Err() != nil {
			return worktree.VerifiedWorkspace{}, nil, "", store.ACPTurnFinish{}, nil
		}
		return worktree.VerifiedWorkspace{}, nil, SafeWorkspaceReason(err), store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, nil
	}
	if boundBinding != nil && (verified.Binding.ProjectRoot != boundBinding.CanonicalRoot || verified.Binding.RepoCommonDir != boundBinding.RepoCommonDir) {
		runOptionalCleanup(cleanupWS)
		return worktree.VerifiedWorkspace{}, nil, "bound ACP profile or repository identity changed before dispatch", store.ACPTurnFinish{ProfileKey: key, FailureKind: acp.FailureConfig}, nil
	}
	if verified.Binding.RepoCommonDir != claimedRepoDir {
		runOptionalCleanup(cleanupWS)
		w.updateVerifiedWorkspaceRepoDir(ctx, a.ProjectID, a.Workspace, verified.Binding.RepoCommonDir)
		return worktree.VerifiedWorkspace{}, nil, "", store.ACPTurnFinish{}, store.ErrACPNoLongerReady
	}
	if !w.safeRoots(verified.Binding.WorktreePath, p.Home) {
		runOptionalCleanup(cleanupWS)
		return worktree.VerifiedWorkspace{}, nil, "workspace or profile home unavailable, changed, or overlaps private daemon state", store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, nil
	}
	return verified, cleanupWS, "", store.ACPTurnFinish{}, nil
}

func (w *ACPWorkers) verifyTurnBoundaryPaths(
	ctx context.Context,
	instance string,
	artelctl string,
	p acp.Profile,
	boundBinding *domain.ProjectACPBinding,
	verified worktree.VerifiedWorkspace,
) (repoRoots, launchBlockedPaths []string, reason, failureKind string) {
	var repoRootsErr error
	if verified.Binding.RepoCommonDir == "" {
		repoRoots = []string{verified.Binding.ProjectRoot}
		if verified.Binding.WorktreePath != "" && verified.Binding.WorktreePath != verified.Binding.ProjectRoot {
			repoRoots = append(repoRoots, verified.Binding.WorktreePath)
		}
	} else {
		repoRoots, repoRootsErr = collectRepositoryBoundaryRoots(ctx, verified.Binding.ProjectRoot, verified.Binding.WorktreePath, verified.Binding.RepoCommonDir)
	}
	if repoRootsErr != nil {
		if errors.Is(repoRootsErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, "ACP turn timed out during repository verification", acp.FailureTimeout
		}
		if ctx.Err() != nil {
			return nil, nil, "", ""
		}
		if boundBinding != nil {
			return nil, nil, "bound project repository worktree roots could not be verified", acp.FailureConfig
		}
		repoRoots = repositoryBoundaryRoots(verified.Binding.ProjectRoot, verified.Binding.RepoCommonDir, verified.Binding.WorktreePath)
	}
	worktreesRoot := filepath.Clean(w.Paths.DataDir) + ".worktrees"
	var homeIssues []ReadinessIssue
	if !verifyRoleHomeAgainstRoots(p.Home, w.Paths.DataDir, w.Paths.TokenFile, worktreesRoot, repoRoots, &homeIssues) {
		return nil, nil, firstIssueMessage(homeIssues, "profile HOME unavailable, non-canonical, or overlaps repository or daemon state"), acp.FailureConfig
	}
	if pathOverlapsAnyRoot(w.grantDirectory(instance), repoRoots) {
		return nil, nil, "assignment credential directory overlaps project repository", acp.FailureConfig
	}
	if boundBinding != nil {
		if _, launchErr := acp.VerifyRoleLaunchWithBlockedPaths(p.Command, artelctl, repoRoots...); launchErr != nil {
			_, msg := launchIssue(launchErr)
			return nil, nil, msg, acp.FailureConfig
		}
		launchBlockedPaths = repoRoots
	}
	return repoRoots, launchBlockedPaths, "", ""
}

func (w *ACPWorkers) preflightTurn(
	ctx context.Context,
	instance string,
	snap *ACPRuntimeSnapshot,
	artelctl string,
	a *store.ACPAssignment,
	p acp.Profile,
	key string,
	claimedRepoDir string,
	workspaces *RequestWorkspaces,
) (worktree.VerifiedWorkspace, func(), *planningSkillTurn, []string, string, store.ACPTurnFinish, error) {
	boundBinding, reason, failureKind, err := w.checkTurnProfilePreconditions(ctx, snap, a, p, key)
	if err != nil {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, "", store.ACPTurnFinish{}, err
	}
	if ctx.Err() != nil && reason == "" {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, "", store.ACPTurnFinish{}, nil
	}
	if reason != "" {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, reason, store.ACPTurnFinish{ProfileKey: key, FailureKind: failureKind}, nil
	}
	if reason := w.validateTurnPrerequisites(a, p, artelctl); reason != "" {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, reason, store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, nil
	}
	if err := w.checkAdmission(); err != nil {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, "", store.ACPTurnFinish{}, err
	}
	if reason, failureKind, err := w.verifyClaimedTurnRepo(ctx, a, claimedRepoDir); err != nil {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, "", store.ACPTurnFinish{}, err
	} else if ctx.Err() != nil && reason == "" {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, "", store.ACPTurnFinish{}, nil
	} else if reason != "" {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, reason, store.ACPTurnFinish{FailureKind: failureKind}, nil
	}
	verified, cleanupWS, reason, failObs, err := w.prepareVerifiedTurnWorkspace(ctx, a, p, key, boundBinding, claimedRepoDir, workspaces)
	if err != nil || reason != "" || (ctx.Err() != nil && verified.Binding.WorktreePath == "") {
		return worktree.VerifiedWorkspace{}, nil, nil, nil, reason, failObs, err
	}
	repoRoots, blockedPaths, reason, failureKind := w.verifyTurnBoundaryPaths(ctx, instance, artelctl, p, boundBinding, verified)
	if reason != "" {
		runOptionalCleanup(cleanupWS)
		return worktree.VerifiedWorkspace{}, nil, nil, nil, reason, store.ACPTurnFinish{ProfileKey: key, FailureKind: failureKind}, nil
	}
	if ctx.Err() != nil {
		runOptionalCleanup(cleanupWS)
		return worktree.VerifiedWorkspace{}, nil, nil, nil, "", store.ACPTurnFinish{}, nil
	}
	planningSkill, blockReason, failureKind, cancelled := w.resolveTurnPlanningSkill(ctx, instance, a, verified.Binding, p.PlanningSkill, repoRoots)
	if cancelled {
		runOptionalCleanup(cleanupWS)
		return worktree.VerifiedWorkspace{}, nil, nil, nil, "", store.ACPTurnFinish{}, nil
	}
	if blockReason != "" {
		runOptionalCleanup(cleanupWS)
		return worktree.VerifiedWorkspace{}, nil, nil, nil, blockReason, store.ACPTurnFinish{ProfileKey: key, FailureKind: failureKind}, nil
	}
	return verified, cleanupWS, planningSkill, blockedPaths, "", store.ACPTurnFinish{}, nil
}

func (w *ACPWorkers) persistPromptStart(
	ctx context.Context,
	a *store.ACPAssignment,
	session, key string,
	info acp.SessionInfo,
	verified worktree.VerifiedWorkspace,
	workspaces *RequestWorkspaces,
) (store.ACPTurnStart, error) {
	reused := info.SessionReused
	meta := store.ACPTurnStart{
		Adapter:        info.Adapter,
		AdapterVersion: info.AdapterVersion,
		SessionReused:  &reused,
	}
	if verified.BranchRevision != "" {
		headCopy := verified.BranchRevision
		meta.TurnStartHead = &headCopy
	}
	if handoffRecoveryCandidate(a) {
		if branch, head, ok := w.verifyHandoffTurnStart(ctx, workspaces, verified); ok {
			meta.VerifiedBranch = &branch
			meta.VerifiedHead = &head
		}
	}
	return meta, w.Database.StartACPPromptWithMeta(ctx, a, session, key, meta)
}

func (w *ACPWorkers) turn(ctx context.Context, instance string, snap *ACPRuntimeSnapshot, a *store.ACPAssignment, p acp.Profile, claimedRepoDir string, lock *os.File, workspaces *RequestWorkspaces) (string, store.ACPTurnFinish, string, store.ACPTurnStart, error) {
	artelctl := snap.Resolved.Config.Artelctl
	key := p.Key(a.Workspace)
	verified, cleanupWS, planningSkill, blockedPaths, reason, failObs, err := w.preflightTurn(ctx, instance, snap, artelctl, a, p, key, claimedRepoDir, workspaces)
	if err != nil || reason != "" || (ctx.Err() != nil && verified.Binding.WorktreePath == "") {
		return reason, failObs, key, store.ACPTurnStart{}, err
	}
	defer runOptionalCleanup(cleanupWS)
	file, cleanupGrant, publishReason, err := w.publishAssignmentGrant(ctx, snap, instance, a)
	if err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return "ACP turn timed out before credential publication", store.ACPTurnFinish{FailureKind: acp.FailureTimeout}, key, store.ACPTurnStart{}, nil
	}
	if err != nil {
		return "", store.ACPTurnFinish{}, "", store.ACPTurnStart{}, err
	}
	if publishReason != "" {
		return publishReason, store.ACPTurnFinish{FailureKind: acp.FailurePreflight}, "", store.ACPTurnStart{}, nil
	}
	defer cleanupGrant()
	var persistErr error
	var startMeta store.ACPTurnStart
	var observe func(domain.ACPActivity)
	activityCtx, cancelActivity := context.WithCancel(ctx)
	defer cancelActivity()
	// Never resume or export a session with a request-only mode override.
	isolated := w.enableLegacyAgyAuto(a.RequestID, &p) || planningSkill != nil
	var acpProjPtr *acp.Project
	if snap != nil {
		if resolvedProj, ok := snap.Resolved.Config.Projects[a.ProjectID]; ok {
			acpProjPtr = &resolvedProj
		}
	}
	cliPrompt := appendCoordinatorProjectTechOpsCapabilities(
		assignmentPromptWithPlanningSkill(a, artelctl, w.Endpoint, file, planningSkill),
		a, acpProjPtr, false,
	)
	turn := acp.Turn{Profile: p, CleanupLock: lock, BlockedPaths: blockedPaths, Workspace: verified.Binding.WorktreePath, Endpoint: w.Endpoint, Artelctl: artelctl, CredentialFile: file, RequestID: a.RequestID, Participant: a.Participant, PreviousSession: turnPreviousSession(a, key, isolated), Prompt: cliPrompt,
		BeforePrompt: func(s string, info acp.SessionInfo) error {
			if err := w.checkAdmission(); err != nil {
				persistErr = err
				return err
			}
			startMeta, persistErr = w.persistPromptStart(ctx, a, turnPersistedSession(s, isolated), key, info, verified, workspaces)
			if persistErr == nil {
				observe = bufferACPActivity(activityCtx, func(ctx context.Context, sample observedACPActivity) {
					_, _ = w.Database.RecordACPActivity(ctx, a, sample.activity, sample.at)
				})
			}
			return persistErr
		},
		OnActivity: func(activity domain.ACPActivity) {
			if observe != nil {
				observe(activity)
			}
		}}
	transportCfg := configureTurnMCPBridge(&turn, p, artelctl, w.Endpoint, file, a, planningSkill)
	if turn.MCPPrompt != "" {
		turn.MCPPrompt = appendCoordinatorProjectTechOpsCapabilities(turn.MCPPrompt, a, acpProjPtr, true)
	}
	defer cleanupTurnMCPStatus(transportCfg.statusFile)
	if errMsg := w.injectApprovedProposalForTurn(ctx, a, &turn); errMsg != "" {
		return errMsg, store.ACPTurnFinish{
			ProfileKey:  key,
			FailureKind: acp.FailurePreflight,
		}, key, store.ACPTurnStart{}, nil
	}
	if w.ClaimActivity != nil {
		w.ClaimActivity.Begin(a.Claim)
		defer w.ClaimActivity.Cancel(a.Claim)
	}
	runObs, err := runACP(ctx, turn)
	obs := finishTurnObservation(runObs, key, transportCfg, w.ClaimActivity, a.Claim)
	if err != nil {
		return finalizeFailedTurn(err, persistErr, ctx.Err(), obs, key, startMeta)
	}
	return "", obs, key, startMeta, nil
}

func cleanupTurnMCPStatus(statusFile string) {
	if statusFile == "" {
		return
	}
	_ = os.Remove(statusFile)
}

func finalizeFailedTurn(err, persistErr, ctxErr error, obs store.ACPTurnFinish, key string, startMeta store.ACPTurnStart) (string, store.ACPTurnFinish, string, store.ACPTurnStart, error) {
	reason, fErr := acpTurnFailure(err, persistErr, ctxErr)
	if persistErr != nil || ctxErr != nil {
		obs.SetupRetryable = false
		obs.SetupMissingModelOption = false
	}
	if persistErr != nil && errors.Is(ctxErr, context.DeadlineExceeded) {
		obs.FailureKind = acp.FailureTimeout
	}
	return reason, obs, key, startMeta, fErr
}

type turnTransportConfig struct {
	transport  string
	sandboxed  bool
	statusFile string
}

type turnMCPBridgeStatus struct {
	Started     bool `json:"started"`
	Initialized bool `json:"initialized"`
	ToolsListed bool `json:"tools_listed"`
	ToolCalls   int  `json:"tool_calls"`
}

func configureTurnMCPBridge(turn *acp.Turn, p acp.Profile, artelctl, endpoint, grantFile string, a *store.ACPAssignment, skill *planningSkillTurn) turnTransportConfig {
	sandboxed := acp.ProfileUsesSandbox(p.Command)
	transport, source := p.EffectiveArtelTransport()
	cfg := turnTransportConfig{
		transport: transport,
		sandboxed: sandboxed,
	}
	if transport != acp.ArtelTransportMCP {
		return cfg
	}
	statusFile := grantFile + ".mcp-status.json"
	cfg.statusFile = statusFile
	turn.MCPServer = &acp.MCPStdioServer{
		Name:    "artel",
		Command: artelctl,
		Args:    []string{"mcp", "--endpoint", endpoint, "--agent-file", grantFile, "--status-file", statusFile},
	}
	turn.MCPAllowedTools = acp.ArtelMCPToolsForParticipantWithMode(a.Participant, a.ExecutionMode)
	if source == "explicit" {
		// Owner explicitly selected MCP transport (with or without --sandbox).
		// Fail closed if MCP cannot be attached; never fall back to CLI prompt.
		turn.MCPRequired = true
		turn.MCPTargetAdapter = ""
		turn.MCPAllowUnknownAdapter = true
	} else {
		// Automatic default attaches only to canonical "agy" (or known sandboxed
		// Agy command shape when adapter identity is omitted).
		turn.MCPTargetAdapter = acp.AdapterAgy
		turn.MCPAllowUnknownAdapter = acp.SupportsArtelStdioMCP(p.Command)
	}
	turn.MCPPrompt = assignmentMCPPromptWithPlanningSkill(a, skill)
	return cfg
}

func readTurnMCPBridgeStatus(statusFile string) (turnMCPBridgeStatus, bool) {
	if statusFile == "" {
		return turnMCPBridgeStatus{}, false
	}
	raw, err := local.ReadPrivateFile(statusFile)
	if err != nil {
		return turnMCPBridgeStatus{}, false
	}
	var st turnMCPBridgeStatus
	if json.Unmarshal(raw, &st) != nil {
		return turnMCPBridgeStatus{}, false
	}
	return st, true
}

func finishTurnObservation(runObs acp.TurnObservation, key string, transportCfg turnTransportConfig, tracker *ACPClaimActivityTracker, claim string) store.ACPTurnFinish {
	obs := toStoreTurnFinish(runObs)
	obs.ProfileKey = key
	obs.ProfileSandboxed = transportCfg.sandboxed
	obs.ArtelTransport = transportCfg.transport
	if obs.ArtelTransport == acp.ArtelTransportMCP && runObs.PromptStarted && !obs.MCPAttached {
		// Auto mode vetoed by non-Agy adapter identity fell back to CLI.
		obs.ArtelTransport = acp.ArtelTransportCLI
	}
	if transportCfg.statusFile != "" && obs.MCPAttached {
		if st, ok := readTurnMCPBridgeStatus(transportCfg.statusFile); ok {
			obs.MCPStatusObserved = true
			obs.MCPStarted = st.Started
			obs.MCPInitialized = st.Initialized
			obs.MCPToolsListed = st.ToolsListed
			obs.MCPToolCalls = st.ToolCalls
		}
	}
	if tracker != nil {
		if stats, tracked := tracker.ConsumeStats(claim); tracked {
			obs.APICalls = stats.Calls
			obs.APIErrors = stats.Errors
			if stats.Calls > 0 {
				obs.ChannelState = store.ACPChannelReached
			} else {
				obs.ChannelState = store.ACPChannelUnreachable
			}
		}
	}
	return obs
}

func acpTurnFailure(runErr, persistErr, ctxErr error) (string, error) {
	switch {
	case errors.Is(runErr, acp.ErrCleanupPending):
		return "", runErr
	case errors.Is(persistErr, store.ErrACPNoLongerReady):
		return "", persistErr
	case persistErr != nil && errors.Is(ctxErr, context.DeadlineExceeded):
		return "ACP turn timed out during prompt setup", nil
	case persistErr != nil:
		return "", persistErr
	default:
		return runErr.Error(), nil
	}
}

func shellLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

const (
	coordinatorAutonomyGuidance = `Choose the scope and whether to decompose based on the goal, project data, active constraints and already confirmed decisions: an unambiguous request can use one card; split dependent work via add-card --title TITLE [--depends-on UUID] in your chosen priority order. Decide reversible technical details yourself within the goal, project constraints and existing authority boundaries, without changing permissions, review rules, limits or delivery boundaries. Reuse explicitly confirmed owner decisions already available in this request's decisions, goal, channel or active project documents when they match the same project, meaning, scope and current context. When applying a confirmed decision, finish creating any needed cards and dependencies via add-card first (or use an already-created ready card without duplicating it) and briefly record the applied decision and its rationale in the request channel for a ready card in the same turn (without waking a dependency-blocked card); an informational message to owner does not wake any agent and is never a reason to end the turn by itself—continue in the same turn until a completed handoff, a legitimate owner wait via ask, or close. Do not ask again or pause for an already decided question within its valid scope. Never transfer decisions across projects or to a different meaning or scope; matching wording or an unanswered prior recommendation is not sufficient. When a genuine new owner choice is needed, especially for public behavior changes in a project with users, ask the owner with ask, concise options, scope and recommendation, then end the turn and wait only for the recorded answer (never treat silence as consent).`

	coordinatorPlanningConsultationGuidance = `For a simple, clear request, create ready cards directly with add-card without adding a consultation turn. For a complex or risky request where codebase verification of the design helps before implementation, selectively consult one developer instead of polling every developer: create the planned card with add-card --title TITLE --consultation (holding consultation="pending" so development cannot start yet), send one focused message --recipient CARD_ID stating the goal, constraints, your initial assumption/hypothesis and concrete questions about risks, stages, dependencies or checks, and end the turn. Prefer one consultation turn without extra phases or loops. When the developer replies in the channel, explicitly account for their proposal in the work plan and cards: you decide decomposition (adding any prerequisite or follow-up cards via add-card) and authorize the consulted card for development via approve-card --card CARD_ID --expected-version VERSION --reason TEXT [--title UPDATED_TITLE] [--depends-on UUID ...]. Keep technical choices within the team and use ask only for a genuine product choice for the owner with options and a recommendation.`

	coordinatorRequestPlanGuidance = `Shared request plan versions are optional and do not approve cards, start development, wake participants, complete a handoff or expand permissions. Read the latest plan and its diff with requests plan (or plan --version N), especially after session switches. When recording an agreed plan helps keep sessions aligned after creating cards while in_progress and outside review (and never before stopping for an active planning skill on_missing=block rule), save an immutable version with save-plan --expected-version N --text TEXT --card UUID [--card UUID ...] (0 for the first version, then the latest saved version; reuse --request-id only when retrying an unknown outcome with the same payload). The server snapshots card_id and depends_on atomically. On a plan version conflict (HTTP 409 with current_version), re-read plan, reconcile your update, and retry with a new --request-id and the current expected version.`

	coordinatorMCPRequestPlanGuidance = `Shared request plan versions are optional and do not approve cards, start development, wake participants, complete a handoff or expand permissions. Read the latest plan and its diff with artel_plan (optional version), especially after session switches. When recording an agreed plan helps keep sessions aligned after creating cards while in_progress and outside review (and never before stopping for an active planning skill on_missing=block rule), save an immutable version with artel_save_plan passing expected_version (0 for the first version, then the latest saved version), text, and card_ids (list of card UUIDs); if a call returns outcome_unknown, reuse the returned idempotency_key only when retrying the exact unchanged payload. The server snapshots card_id and depends_on atomically. On a plan version conflict (code="conflict" with current_version), re-read artel_plan, reconcile your update, and retry with a fresh call (new idempotency_key) and the current expected_version.`

	developerPlanningConsultationGuidance = `If the card has consultation="pending", this is a pre-implementation planning consultation turn, not development: inspect the goal, channel, decisions and local repository code, do NOT edit files, commit code or move the card (moving to development is rejected until coordinator approval), send one grounded proposal via message --recipient coordinator covering stages, risks, dependencies or verification checks, and end the turn.`

	developerRequestPlanGuidance = `Shared request plan versions are optional and coordinator-authored; developers are read-only on plans and do not write them. Inspect the latest agreed plan and its diff with requests plan (or plan --version N), especially after plan updates or session switches; current is null when no plan was recorded. Plan versions do not approve pending cards or start development, and do not expose private fields of other cards.`

	developerDirectExecutionGuidance = `Move planned work to development using --card, --state and --expected-version. When the goal, card, channel, decisions and local repository make the task clear, implement the local change, test it, and either record a local commit and submit via move to review with --revision (the full commit SHA) and the current --expected-version, or (especially if git commit is unavailable inside a sandbox) remove any untracked ignored/excluded artifacts you created (without deleting unrelated files; or stage intentional ones explicitly), call submit-candidate --card CARD_ID --expected-version VERSION --summary TEXT (HTTP 202), and end this turn without another move so arteld atomically commits and submits the candidate after turn exit. If a real ambiguity or conflict blocks implementation, ask your coordinator using message --recipient coordinator and end the turn; on the addressed reply implement or revise the local change, test it, and submit via move or submit-candidate.`
	coordinatorTechOpsCLIGuidance    = `For intermediate verification of a submitted card revision (such as host tests or browser checks unavailable inside a sandboxed developer session), inspect existing operations first with tech-ops list (do not duplicate an already queued or running candidate_check or candidate_review for the same revision). When trusted host verifiers are configured, run tech-ops run --card CARD_ID --expected-version VERSION --revision SHA --kind candidate_check [--profile NAME] (or --kind candidate_review selectively when revmux is configured) and end the turn immediately so arteld executes the check. Never route routine technical verification, host tests, or code review through ask (ask is strictly for genuine owner product or policy choices). Do not run heavy named profiles or candidate_review on every minor intermediate edit, and never spend the final remaining review round on intermediate candidate_review because candidate_review shares the request review round budget with the mandatory final request-review; intermediate tech-ops never replace required final acceptance_checks (run-checks) or mandatory final request-review. On unavailable or interrupted tech-ops, inspect the recorded error/diagnosis instead of blindly retrying in a loop, and use tech-ops retry --op OP_ID only when safe.`

	coordinatorTechOpsMCPGuidance = `For intermediate verification of a submitted card revision (such as host tests or browser checks unavailable inside a sandboxed developer session), inspect existing operations first with artel_tech_ops (do not duplicate an already queued or running candidate_check or candidate_review for the same revision). When trusted host verifiers are configured, call artel_run_tech_op (card, expected_version, revision, kind="candidate_check" with optional profile, or kind="candidate_review" selectively when revmux is configured) and end the turn immediately so arteld executes the check. Never route routine technical verification, host tests, or code review through artel_ask (artel_ask is strictly for genuine owner product or policy choices). Do not run heavy named profiles or candidate_review on every minor intermediate edit, and never spend the final remaining review round on intermediate candidate_review because candidate_review shares the request review round budget with the mandatory final artel_request_review; intermediate tech-ops never replace required final acceptance_checks (artel_run_checks) or mandatory final artel_request_review. On unavailable or interrupted tech-ops, inspect the recorded error/diagnosis instead of blindly retrying in a loop, and call artel_retry_tech_op only when safe.`

	coordinatorTaskResultTechOpsCLIGuidance = `For intermediate verification of a submitted card revision (such as host tests or browser checks unavailable inside a sandboxed developer session), inspect existing operations first with tech-ops list (do not duplicate an already queued or running candidate_check or candidate_review for the same card revision). When trusted host verifiers are configured, run tech-ops run --card CARD_ID --expected-version VERSION --revision SHA --kind candidate_check [--profile NAME] (or --kind candidate_review selectively when revmux is configured) and end the turn immediately so arteld executes the check. Never route routine technical verification, host tests, or code review through ask. Do not spend the final remaining review round of a card on intermediate candidate_review because candidate_review shares THAT CARD's per-card review round budget with that card's mandatory request-review (sibling card budgets are isolated); intermediate tech-ops never replace required per-card acceptance_checks (run-checks --card) or mandatory per-card request-review (--card). On unavailable or interrupted tech-ops, inspect the recorded error/diagnosis instead of blindly retrying in a loop, and use tech-ops retry --op OP_ID only when safe.`

	coordinatorTaskResultTechOpsMCPGuidance = `For intermediate verification of a submitted card revision (such as host tests or browser checks unavailable inside a sandboxed developer session), inspect existing operations first with artel_tech_ops (do not duplicate an already queued or running candidate_check or candidate_review for the same card revision). When trusted host verifiers are configured, call artel_run_tech_op (card, expected_version, revision, kind="candidate_check" with optional profile, or kind="candidate_review" selectively when revmux is configured) and end the turn immediately so arteld executes the check. Never route routine technical verification, host tests, or code review through artel_ask. Do not spend the final remaining review round of a card on intermediate candidate_review because candidate_review shares THAT CARD's per-card review round budget with that card's mandatory artel_request_review (sibling card budgets are isolated); intermediate tech-ops never replace required per-card acceptance_checks (artel_run_checks with card) or mandatory per-card artel_request_review (with card). On unavailable or interrupted tech-ops, inspect the recorded error/diagnosis instead of blindly retrying in a loop, and call artel_retry_tech_op only when safe.`

	coordinatorReviewBudgetExhaustedCLIGuidance = `If a review round already passed for the current revision and card versions, close normally via close regardless of review_budget.exhausted; otherwise when review_budget.exhausted is true in show (or review-budget), do not call request-review and do not ask the owner about follow-up because follow-up requires state=done: first check review_budget.pause—if review_budget.pause is present (mode="local_rework" or "paused"), do NOT call ask with --review-id or ask to authorize review-continue on new revisions (under local_rework perform owner-requested rework, accept cards when ready, optionally post one brief factual summary message to owner, and end the turn cleanly because arteld emits review_candidate_ready and waits for the owner's explicit review-continue or next command; genuine product/scope questions remain allowed via ask without --review-id). When review_budget.pause is absent, inspect review_budget.latest_review_state and review_budget.available_actions: if owner_review_continue_on_new_revision is available once fixes are verified on a new commit SHA and review_budget.latest_review_state is not "passed" (and owner_review_pause is available), ask the owner via ask passing --review-id <review_budget.latest_review_id> with clear options (+1 via review-continue on that SHA, local rework without repeated review asks via review-pause --mode local_rework, or pause via review-pause --mode paused); if review_budget.latest_review_state is "passed" (rework changed the candidate after the final allowed review passed) and owner_review_continue_on_new_revision is available, ask an ordinary owner decision via ask WITHOUT --review-id and without pause options explaining how the owner can authorize review-continue on the new SHA; otherwise report review_budget.unavailable_reasons and wait for an actionable owner decision.`

	coordinatorReviewBudgetExhaustedMCPGuidance = `If a review round already passed for the current revision and card versions, close normally via artel_close regardless of review_budget.exhausted; otherwise when review_budget.exhausted is true in artel_show, do not call artel_request_review and do not ask the owner about follow-up because follow-up requires state=done: first check review_budget.pause—if review_budget.pause is present (mode="local_rework" or "paused"), do NOT call artel_ask with review_id or ask to authorize review-continue on new revisions (under local_rework perform owner-requested rework, accept cards when ready, optionally post one brief factual summary artel_message to owner, and end the turn cleanly because arteld emits review_candidate_ready and waits for the owner's explicit review-continue or next command; genuine product/scope questions remain allowed via artel_ask without review_id). When review_budget.pause is absent, inspect review_budget.latest_review_state and review_budget.available_actions: if owner_review_continue_on_new_revision is available once fixes are verified on a new commit SHA and review_budget.latest_review_state is not "passed" (and owner_review_pause is available), ask the owner via artel_ask passing review_id set to review_budget.latest_review_id with clear options (+1 via review-continue on that SHA, local rework without repeated review asks via review-pause --mode local_rework, or pause via review-pause --mode paused); if review_budget.latest_review_state is "passed" (rework changed the candidate after the final allowed review passed) and owner_review_continue_on_new_revision is available, ask an ordinary owner decision via artel_ask WITHOUT review_id and without pause options explaining how the owner can authorize review-continue on the new SHA; otherwise report review_budget.unavailable_reasons and wait for an actionable owner decision.`

	coordinatorCloseSummaryGuidance = `Write --summary only on close, in the owner's language (matching the request goal), as one concise coherent summary across all cards (at most 8192 UTF-8 bytes): explain what changed relative to the original goal, how to use the result, what was verified, what limitations remain, and what action (if any) is required from the owner. Do not duplicate the exact local revision SHA, workspace/branch path, or unpublished local-delivery status in --summary because the CLI displays those structured fields separately from the recorded request data.`

	coordinatorTaskResultDecompositionGuidance = `You are operating under task_result_v1: decompose the request yourself into the minimal set of independently valuable, independently acceptable tasks (no epics or intermediate groups). Apply the independence test before creating any task: can this task's result be accepted and used even if a subsequent task fails verification? If not, they are steps of ONE task. NEVER split one indivisible feature into separate analysis, code, testing, review, or internal documentation tasks; one request may legitimately produce a single task. Only create a separate test, research, or report task when that test or report is itself a separately ordered deliverable. For every task card, you MUST declare its executable deliverable contract via add-card (title, optional depends_on, and required spec fields: expected_result, acceptance_criteria, verification_method, plus optional subject, deliverable_kind="git"|"artifact", delivery_target="local"|"mr", manual_fallback, exclusions). Each Git task runs in its own isolated branch (artel/task/<card-id>) and worktree so independent tasks never mix commits; inspect each card's own diff/revision rather than stacking unrelated sibling commits. Verification, review round budgets, pauses, and blocks are strictly per-task: when review_required is true on a deliverable_kind="git" task, request per-card revmux review via request-review --card CARD_ID --revision SHA --verification TEXT (scope "task" default or "chain") and end the turn so arteld executes revmux on that card without consuming sibling card budgets (revmux does not apply to deliverable_kind="artifact" tasks); when acceptance_criteria is set, run per-card checks via run-checks --card CARD_ID --revision SHA for Git tasks or run-checks --card CARD_ID (without --revision) for artifact tasks when kind="artifact" checks apply. A blocked or budget-exhausted task does NOT block ready independent sibling tasks—continue accepting and finishing independent tasks while the blocked task awaits explicit owner +1 grant (review-continue --card CARD_ID) or guidance. Accept each task independently once its candidate result satisfies all criteria and required per-card checks/reviews via move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action accept --reason TEXT (without changing --revision): local tasks transition straight to done with an immutable CardResult version, while delivery_target="mr" tasks transition to pull_request with publication_state tracking publication separately from local acceptance (never treat a local commit as a published MR). For fixes call move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action rework --reason TEXT (without --revision); reworking an upstream task invalidates affected dependents (including already done ones) to reverify_required while preserving immutable prior result history. Close the request only after ALL tasks are complete (all cards done and delivery targets met) with close --verification TEXT --summary TEXT (and every --card-version ID@VERSION for multi-card requests; pass --revision SHA for a single-card Git request, or omit --revision for independent multi-branch or artifact deliverables). `

	developerTaskResultGuidance = `You are working under task_result_v1. Move planned work to development via move --card CARD_ID --state development --expected-version VERSION. For deliverable_kind="git", work only in your own isolated per-task branch (artel/task/<card-id>) and worktree (never edit sibling tasks or share another task's branch; inspect accepted upstream artifact dependencies via card-results --card DEP_CARD_ID), implement the complete deliverable including its own unit/integration tests when it is a feature/fix, verify it locally, and submit your candidate commit via move --card CARD_ID --state review --expected-version NEW_VERSION --revision FULL_SHA [--evidence TEXT] (or submit-candidate --card CARD_ID --expected-version NEW_VERSION --summary TEXT and end the turn without another move when sandboxed without .git write access). For deliverable_kind="artifact", produce the verified artifact content without any Git commit/revision (accepted upstream artifact dependencies are mounted read-only under deps/artifacts/<dep-card-id>/ and readable via card-results --card DEP_CARD_ID) and submit via move --card CARD_ID --state review --expected-version NEW_VERSION --artifact-content TEXT --evidence TEXT [--artifact-media-type text/markdown]. Each submission creates a new immutable result_version pinned to your current accepted dependency result versions. When review_status="rework_requested", inspect the transition reason and channel messages, update against current accepted dependencies, verify locally, and resubmit inside the current stage via move --card CARD_ID --state CURRENT_STAGE --review-action resubmit --expected-version VERSION (--revision NEW_SHA or --artifact-content TEXT --evidence TEXT, or submit-candidate for Git tasks). When review_status="reverify_required", do NOT call resubmit directly; wait for the coordinator to either re-accept or explicitly request rework (and reply via message --recipient coordinator --text TEXT if addressed).`

	coordinatorReviewFlowGuidance = `The card ID is its developer address. Reply to real developer questions via message. Only the responsible developer starts development, submits a full commit SHA to review, and resubmits after rework. Do not confuse intermediate review acceptance with approve-card: approve-card is strictly for authorizing a planned card held in consultation="pending", never for reviewing submitted work. Do not manually move cards to done or roll a card back from review to development; in review_flow_v1, cards stay in their post-submission stage (review, testing, pull_request, or release) and transition to done atomically only on successful close. Review the submitted local revision (review_status="pending_review" or "reverify_required") and act inside the card's current stage by passing --state matching that current stage and --review-action: for intermediate acceptance call move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action accept --reason TEXT (without changing --revision) to confirm the presented revision and current dependencies, setting review_status="accepted" so dependent cards may proceed; for a correction call move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action rework --reason TEXT (without --revision) to clear the submitted revision, invalidate accepted dependents to reverify_required, and wake the developer via a work-wake, and send any detailed review findings via message when its prerequisites are accepted; when requesting rework on a card whose prerequisites are not yet accepted (for example, when both a prerequisite and a dependent card need rework), put the findings in the rework move's --reason and defer sending an addressed message to that dependency-blocked card until its prerequisites are accepted again so a directed message does not preempt the runnable prerequisite. If woken solely by a waiting acknowledgment from a dependency-blocked card while a prerequisite card can still run, do not reply back to the blocked card and do not end the turn without a handoff; direct your handoff message to the runnable prerequisite card (or perform the next actionable step on it) so the prerequisite proceeds. When a dependent card enters reverify_required after a prerequisite changed, inspect its saved revision against the updated base once prerequisites are accepted again and either confirm it without a dummy commit via move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action accept --reason TEXT or request fixes via move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action rework --reason TEXT (without --revision). Once all cards have valid intermediate acceptance (review_status="accepted" with no pending rework or reverify_required), verify the original scenario on the final or integrated revision. If close reports "wait for developer turn before close", yield to the named card: end this turn after your acceptance or other handoff. If you have not recorded a handoff this turn, first send that card one addressed message asking it to handle the pending channel messages. Do not retry close in this turn. If review_required is false, close with the exact --revision, --verification, --summary and every --card-version ID@VERSION for integrated work; close atomically records the verified snapshot and moves all cards to done. If review_required is true, request an external revmux review via request-review --revision SHA --verification TEXT (and every --card-version ID@VERSION for integrated work; without --summary), then end this turn immediately to release the project slot so the daemon executes revmux. When woken after a review round, inspect reviews and review --review UUID: if passed for the current revision and card versions, close with --revision, --verification, --summary (and every --card-version ID@VERSION for integrated work) to finish and atomically move cards to done; if failed, assign fixes on affected cards with move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action rework --reason TEXT (without --revision) and send findings via message only to cards whose prerequisites are accepted (putting findings in --reason and deferring addressed messages to dependency-blocked cards until their prerequisites are accepted again), then after developer resubmit re-accept affected cards, re-verify the original scenario, and (if review_budget.exhausted is false) call request-review again; if degraded, inspect the incomplete sources without treating the round as passed and do not auto-retry in a loop (if retrying within round limits, issue one explicit request-review with --retry-of REVIEW_ID and end the turn); on error, interrupted, or reached round limits, do not retry blindly and wait for explicit owner instructions. ` + coordinatorReviewBudgetExhaustedCLIGuidance + ` `

	developerReviewFlowGuidance = `Only the coordinator can accept a card or request rework (do not confuse approve-card with review acceptance), and cards move to done atomically only when the coordinator runs close. Do not attempt to move a card from a review stage back to development or to done. When your card is in a review stage (review, testing, pull_request, or release) with review_status="rework_requested", check dependencies_ready on card --card CARD_ID first: if dependencies_ready is false, send an addressed reply via message --recipient coordinator --text TEXT (answering any addressed question or acknowledging the findings and waiting state before ending the turn) without editing files, committing code, or resubmitting; when dependencies_ready is true, inspect the transition reason and channel messages, implement the requested corrections, test them, and either record a new local commit and resubmit inside the same stage via move --card CARD_ID --state CURRENT_STAGE --review-action resubmit --expected-version VERSION --revision NEW_SHA, or (especially inside a sandbox without .git write access) remove any untracked ignored/excluded artifacts you created (without deleting unrelated files; or stage intentional ones explicitly), call submit-candidate --card CARD_ID --expected-version VERSION --summary TEXT (HTTP 202), and end this turn without another move so arteld atomically commits and resubmits inside the current stage. For questions about submitted or accepted work, reply without redoing it.`
)

func assignmentPrompt(a *store.ACPAssignment, cli, endpoint, grant string) string {
	common := fmt.Sprintf(`You are Artel's assigned %s for request %s. Work only in this project's local workspace. The delivery boundary is a locally verified git revision. Do not push, publish the branch, open remote PRs, deploy or perform network delivery. Inspect recorded state and local git before acting, especially after interruption. Never repeat an external action with unknown outcome.
Use shell tools to run %s requests COMMAND --endpoint %s --agent-file %s [flags]. This private assignment file determines the request. Never read or print its contents. Start by reading show, cards, channel and decisions. Follow next_after with --after on paginated lists. Read COMMAND --help for exact options. Record all decisions, addressed questions, answers and results with these commands, not in ACP chat. A message uses --recipient ADDRESS --text TEXT. End this turn and release the slot once your handoff to another participant is complete (including any dependent cards, approve-card decisions and accompanying messages), after asking a question or replying to a planning consultation (ask or an addressed message to coordinator or a card), after tech-ops run/retry, after request-review, or after close; a developer starting their own approved card (planned to development) continues the same turn, and an informational message to owner does not wake an agent and must not end the turn without a real handoff, wait or close.
`, a.Participant, a.RequestID, shellLiteral(cli), shellLiteral(endpoint), shellLiteral(grant))
	return assignmentPromptWithCommon(a, common, coordinatorRequestPlanGuidance)
}

func assignmentMCPPrompt(a *store.ACPAssignment) string {
	common := fmt.Sprintf(`You are Artel's assigned %s for request %s. Work only in this project's local workspace. The delivery boundary is a locally verified git revision. Do not push, publish the branch, open remote PRs, deploy or perform network delivery. Inspect recorded state and local git before acting, especially after interruption. Never repeat an external action with unknown outcome.
Use the attached "artel" MCP tools (artel_show, artel_cards, artel_card, artel_transitions, artel_move, artel_submit_candidate, artel_channel, artel_message, artel_decisions, artel_plan, artel_checks, and for coordinator artel_start, artel_add_card, artel_approve_card, artel_save_plan, artel_ask, artel_tech_ops, artel_run_tech_op, artel_retry_tech_op, artel_reviews, artel_review, artel_request_review, artel_run_checks, artel_close) for all Artel request state, cards, transitions, plans, checks, decisions, and channel messages. Do NOT invoke artelctl via shell, do NOT request sandbox escape, and do NOT search for or read grant/credential files. The "artel" MCP server is already authenticated and strictly scoped to this assignment. Use shell tools only for local workspace code edits, tests, and local git commits inside the sandbox (or remove any untracked ignored/excluded artifacts you created—never deleting unrelated files—or stage intentional ones explicitly, call artel_submit_candidate with card, expected_version, and summary, and end the turn so arteld commits atomically when sandboxed without .git write access). Start by reading artel_show, artel_cards, artel_channel, and artel_decisions. Follow nonzero next_after by passing the integer after argument on paginated lists. If a mutating tool returns code="outcome_unknown", inspect recorded state or reuse the returned idempotency_key only when retrying the exact unchanged payload. Record all decisions, addressed questions, answers and results with the artel_* MCP tools, not in ACP chat. A message uses artel_message with recipient and text. End this turn and release the slot once your handoff to another participant is complete (including any dependent cards, artel_approve_card decisions and accompanying messages), after artel_submit_candidate (HTTP 202), after asking a question or replying to a planning consultation (artel_ask or an addressed artel_message to coordinator or a card), after artel_run_checks, after artel_run_tech_op, after artel_retry_tech_op, after artel_request_review, or after artel_close; a developer starting their own approved card (planned to development) continues the same turn, and an informational message to owner does not wake an agent and must not end the turn without a real handoff, wait or close.
`, a.Participant, a.RequestID)
	return common + assignmentMCPRoleGuidance(a)
}

func assignmentMCPRoleGuidance(a *store.ACPAssignment) string {
	if a.Participant != domain.Coordinator && a.ExecutionMode == domain.ExecutionModeDirect {
		return "You are the responsible developer running in direct execution mode (no LLM coordinator; arteld handles verification, review, and close automatically). Your card ID is " + a.Participant + `. Inspect artel_show, artel_card (card=CARD_ID), artel_transitions (card=CARD_ID), artel_channel, and artel_decisions. Move planned work to development via artel_move (card=CARD_ID, state="development", expected_version=VERSION), implement and verify the local change, and either record a local git commit and submit via artel_move (card=CARD_ID, state="review", expected_version=NEW_VERSION, revision=FULL_SHA) or call artel_submit_candidate (card=CARD_ID, expected_version=NEW_VERSION, summary=TEXT) and end the turn without another artel_move so arteld atomically commits and runs automated checks/review. When in a review stage with review_status="rework_requested", inspect the transition reason and channel findings, implement the fixes, test them, and resubmit via artel_move (state=CURRENT_STAGE, review_action="resubmit", expected_version=VERSION, revision=NEW_SHA) or artel_submit_candidate (card=CARD_ID, expected_version=VERSION, summary=TEXT) and end the turn. Do NOT attempt to accept, close, or message a coordinator; use artel_ask_owner (question, scope, options, recommendation) ONLY when a genuine product/policy choice requires the owner's decision, then end the turn and wait for the answer.`
	}
	if a.ProtocolVersion == domain.RequestProtocolTaskResult {
		if a.Participant == domain.Coordinator {
			return `You are the coordinator operating under task_result_v1. Check review_required, acceptance_criteria, progress, task_progress, and continuation in artel_show. ` + coordinatorTaskResultDecompositionGuidance + ` Start a todo request with artel_start. Create task cards via artel_add_card (title, optional depends_on, optional consultation, required spec: expected_result, acceptance_criteria, verification_method, optional subject, deliverable_kind, delivery_target, manual_fallback, exclusions). For per-card revmux reviews and acceptance checks, pass card=CARD_ID to artel_request_review, artel_reviews, artel_review, artel_run_checks, and artel_checks. Reuse explicitly confirmed owner decisions within the same project and scope; use artel_ask only for genuine new owner choices. ` + coordinatorMCPRequestPlanGuidance + ` ` + coordinatorTaskResultTechOpsMCPGuidance + ` Review each task's submitted immutable CardResult independently via artel_move (review_action="accept" or "rework") and close the request via artel_close only when every task is complete.`
		}
		return "You are the responsible developer under task_result_v1. Your card ID is " + a.Participant + `. Inspect artel_card (card=CARD_ID), artel_transitions (card=CARD_ID), and artel_plan (read-only). If consultation="pending", do not edit files, commit, or move the card; send one grounded proposal via artel_message (recipient="coordinator", text) and end the turn. If dependencies_ready is false, do not edit files or start development; reply via artel_message (recipient="coordinator", text) and end the turn. Otherwise move planned work to development via artel_move (card=CARD_ID, state="development", expected_version=VERSION). For deliverable_kind="git", work only in your own isolated per-task branch/worktree (inspect accepted upstream artifact dependencies via artel_card_results with card=DEP_CARD_ID), implement the complete deliverable including its tests, verify locally, and submit via artel_move (state="review", expected_version=NEW_VERSION, revision=FULL_SHA, evidence=TEXT) or artel_submit_candidate. For deliverable_kind="artifact", produce the verified artifact content without any Git commit/revision (accepted upstream artifact dependencies are mounted read-only under deps/artifacts/<dep-card-id>/ and readable via artel_card_results) and submit via artel_move (state="review", expected_version=NEW_VERSION, artifact_content=TEXT, artifact_media_type="text/markdown", evidence=TEXT). When review_status="rework_requested", fix and resubmit via artel_move (state=CURRENT_STAGE, review_action="resubmit", expected_version=VERSION, ...). When review_status="reverify_required", do NOT call resubmit directly; wait for the coordinator to re-accept or request rework (replying via artel_message if addressed).`
	}
	if a.ProtocolVersion == domain.RequestProtocolReviewFlow {
		if a.Participant == domain.Coordinator {
			return `You are the coordinator. Check review_required, acceptance_criteria, progress, and continuation in artel_show (when continuation is present, inspect parent_request_id, pinned_base_revision, carried_unmet_checks, and carried_notes before planning; waivers and remote delivery permissions are never inherited), inspect artel_checks when acceptance_criteria is set, and inspect artel_reviews (and artel_review with review UUID for findings or stop reasons). When acceptance_criteria is set, artel_close requires all required trusted verifier checks to pass (or have an explicit owner waiver) on the exact final revision: once all cards are ready/accepted, inspect artel_checks for that exact revision—if any required check is missing or stale call artel_run_checks (revision, plus card_versions with every CARD_UUID@VERSION for multi-card requests) and end the turn so arteld executes the isolated checks; if any check is queued or running end the turn and wait; if any check failed assign developer rework and re-run artel_run_checks on the new revision; if every required check is already passed or waived for that exact revision, do NOT call artel_run_checks again and proceed directly to artel_close (if review_required is false) or inspect artel_reviews to close if a review round already passed for that exact revision and card_versions (otherwise follow the artel_request_review rules below). Start a todo request with artel_start. Choose scope and decomposition via artel_add_card (title, optional depends_on array, optional consultation boolean). Reuse explicitly confirmed owner decisions within the same project and scope; when applying a confirmed decision, finish creating any needed cards and dependencies first and briefly record the applied decision in the request channel for a ready card (an informational artel_message to owner does not wake any agent and is never a reason to end the turn by itself). Use artel_ask (question, scope, options array, recommendation) only for genuine new product/policy choices for the owner. For complex/risky work, selectively create one consultation=true card, message that card via artel_message (recipient=CARD_ID, text), end the turn, and after the developer replies authorize via artel_approve_card (card, expected_version, reason, optional title, depends_on or clear_depends_on). ` + coordinatorMCPRequestPlanGuidance + ` ` + coordinatorTechOpsMCPGuidance + ` The card ID is its developer address. Reply to real developer questions via artel_message. Only the responsible developer starts development, submits a full commit SHA to review, and resubmits after rework. Do not confuse intermediate review acceptance with artel_approve_card: artel_approve_card is strictly for authorizing a planned card held in consultation="pending", never for reviewing submitted work. In review_flow_v1, never move cards manually to done or roll back from review to development; cards stay in their post-submission stage (review, testing, pull_request, or release) and transition to done atomically only on successful artel_close. Review submitted revisions (review_status="pending_review" or "reverify_required") inside the card's current stage via artel_move passing card, state (current stage), expected_version, review_action ("accept" without revision, or "rework" without revision to clear the submitted revision, invalidate accepted dependents to reverify_required, and wake the developer), and reason. On rework for a card whose prerequisites are not yet accepted, put findings in reason and defer addressed artel_message until prerequisites are accepted again so a directed message does not preempt the runnable prerequisite. If woken solely by a waiting acknowledgment from a dependency-blocked card while a prerequisite card can still run, do not reply back to the blocked card and do not end the turn without a handoff; direct your handoff message to the runnable prerequisite card (or perform the next actionable step on it) so the prerequisite proceeds. When a dependent card enters reverify_required after a prerequisite changed, inspect its saved revision against the updated base once prerequisites are accepted again and either confirm it without a dummy commit via artel_move (review_action="accept", reason, without changing revision) or request fixes via artel_move (review_action="rework", reason, without revision). Once all cards have review_status="accepted" with no pending rework or reverify_required, verify the original scenario on the final/integrated revision. If artel_close reports "wait for developer turn before close", yield to the named card: end this turn after your acceptance or other handoff; if you have not recorded a handoff this turn, first send that card one addressed artel_message asking it to handle the pending channel messages, and do not retry artel_close in this turn. If review_required is false, finish via artel_close passing revision, verification, summary (in the owner's language, <= 8192 UTF-8 bytes, without duplicating SHA/path/delivery status), and card_versions (array of "CARD_UUID@VERSION"). If review_required is true, check artel_reviews first: if there is no passed round for the current revision and card_versions, do NOT request another review of an already-failed unchanged revision—for a failed round, inspect artel_review findings, assign fixes on affected cards via artel_move (state=current stage, expected_version, review_action="rework", reason, without revision) and send findings via artel_message only to cards whose prerequisites are accepted (putting findings in reason and deferring addressed messages to dependency-blocked cards), then after developer resubmit re-accept affected cards, re-verify the original scenario, and (if review_budget.exhausted is false) call artel_request_review on the new revision; for a fresh verified revision call artel_request_review (revision, verification, card_versions) and end the turn immediately so arteld runs revmux; for a degraded round inspect incomplete sources without treating the round as passed and do not auto-retry in a loop (if retrying within round limits, issue one explicit artel_request_review with retry_of set to the degraded review UUID and end the turn); on error, interrupted, or reached round limits, do not retry blindly and wait for explicit owner instructions (` + coordinatorReviewBudgetExhaustedMCPGuidance + `); once a round passes for the current revision and card_versions, call artel_close.`
		}
		return "You are the responsible developer. Your card ID is " + a.Participant + `. Inspect artel_card (card=CARD_ID: state, version, review_status, review_round, acceptance, dependencies_ready, unsatisfied_dependencies), artel_transitions (card=CARD_ID), and artel_plan (read-only). If consultation="pending", do not edit files, commit, or move the card; send one grounded proposal via artel_message (recipient="coordinator", text) and end the turn. If dependencies_ready is false, do not edit files, commit, start development, or resubmit; send an addressed reply via artel_message (recipient="coordinator", text) answering any addressed question or acknowledging the findings and waiting state before ending the turn. Otherwise move planned work to development via artel_move (card=CARD_ID, state="development", expected_version=VERSION), implement and verify the local change inside the sandbox, and either record a local git commit and submit via artel_move (card=CARD_ID, state="review", expected_version=NEW_VERSION, revision=FULL_SHA) in the same turn, or call artel_submit_candidate (card=CARD_ID, expected_version=NEW_VERSION, summary=TEXT) and end the turn without another artel_move so arteld atomically commits and submits the candidate (or ask coordinator via artel_message if genuinely blocked). When in a review stage with review_status="rework_requested" and dependencies_ready=true, inspect the transition reason and channel messages, fix, test, and either commit locally and resubmit inside the same stage via artel_move (card=CARD_ID, state=CURRENT_STAGE, review_action="resubmit", expected_version=VERSION, revision=NEW_SHA), or call artel_submit_candidate (card=CARD_ID, expected_version=VERSION, summary=TEXT) and end the turn without another artel_move so arteld atomically commits and resubmits inside the current stage. Do not move cards to done or roll back from review to development. For questions about submitted or accepted work, reply via artel_message without redoing it.`
	}
	if a.Participant == domain.Coordinator {
		return `You are the coordinator. Check review_required and acceptance_criteria in artel_show, inspect artel_checks when acceptance_criteria is set, and inspect artel_reviews (and artel_review with review UUID for findings or stop reasons). When acceptance_criteria is set, artel_close requires all required trusted verifier checks to pass (or have an explicit owner waiver) on the exact final revision: once all cards are done, inspect artel_checks for that exact revision—if any required check is missing or stale call artel_run_checks (revision, plus card_versions with every CARD_UUID@VERSION for multi-card requests) and end the turn so arteld executes the isolated checks; if any check is queued or running end the turn and wait; if any check failed return affected cards to development and re-run artel_run_checks on the new revision; if every required check is already passed or waived for that exact revision, do NOT call artel_run_checks again and proceed directly to artel_close (if review_required is false) or inspect artel_reviews to close if a review round already passed for that exact revision and card_versions (otherwise follow the artel_request_review rules below). Start a todo request with artel_start. Create cards via artel_add_card (title, optional depends_on array, optional consultation boolean) and approve consulted cards via artel_approve_card (card, expected_version, reason, optional title, depends_on or clear_depends_on). Reuse explicitly confirmed owner decisions within the same project and scope (an informational artel_message to owner does not wake any agent and is never a reason to end the turn by itself); use artel_ask (question, scope, options array, recommendation) only for genuine owner choices. ` + coordinatorMCPRequestPlanGuidance + ` Reply to developer questions via artel_message (recipient=CARD_ID, text). For a correction move a submitted card back to development via artel_move (card, state="development", expected_version, reason, without revision) and send findings via artel_message. For verified acceptance move to done via artel_move (card, state="done", expected_version, reason, without revision). Once all cards are done, verify the original scenario on the final revision. If artel_close reports "wait for developer turn before close", yield to the named card (end this turn after your handoff, or send that card one addressed artel_message if no handoff was recorded yet, and do not retry artel_close in this turn). If review_required is false, call artel_close (revision, verification, summary in owner's language <= 8192 UTF-8 bytes without duplicating SHA/path/delivery status, card_versions array of "CARD_UUID@VERSION"). If review_required is true, check artel_reviews first: do NOT request another review of an already-failed unchanged revision—for a failed round, inspect artel_review findings, return affected cards from done to development via artel_move (card, state="development", expected_version, reason, without revision) and send findings via artel_message, then after developer resubmit re-accept to done, re-verify the original scenario, and (if review_budget.exhausted is false) call artel_request_review on the new revision; for a fresh verified revision call artel_request_review (revision, verification, card_versions) and end the turn immediately so arteld runs revmux; for a degraded round inspect incomplete sources without treating the round as passed and do not auto-retry in a loop (if retrying within round limits, issue one explicit artel_request_review with retry_of set to the degraded review UUID and end the turn); on error, interrupted, or reached round limits, do not retry blindly and wait for explicit owner instructions (` + coordinatorReviewBudgetExhaustedMCPGuidance + `); once a round passes for the current revision and card_versions, call artel_close.`
	}
	return "You are the responsible developer. Your card ID is " + a.Participant + `. Inspect artel_card (card=CARD_ID), artel_transitions (card=CARD_ID), and artel_plan (read-only). If consultation="pending" or a dependency is unfinished, do not edit files or start development; reply via artel_message (recipient="coordinator", text) and end the turn. Otherwise move planned work to development via artel_move (card=CARD_ID, state="development", expected_version=VERSION), implement and verify the local change inside the sandbox, and either record a local git commit and submit via artel_move (card=CARD_ID, state="review", expected_version=NEW_VERSION, revision=FULL_SHA) in the same turn, or call artel_submit_candidate (card=CARD_ID, expected_version=NEW_VERSION, summary=TEXT) and end the turn without another artel_move so arteld atomically commits and submits the candidate (or ask coordinator via artel_message if genuinely blocked). When returned to development, inspect the transition reason and channel messages, fix, test, and submit via artel_move or artel_submit_candidate (ending the turn without another artel_move). For questions about completed work, reply via artel_message without redoing it.`
}

func assignmentPromptWithCommon(a *store.ACPAssignment, common, coordPlanGuidance string) string {
	if a.Participant != domain.Coordinator && a.ExecutionMode == domain.ExecutionModeDirect {
		return common + "You are the responsible developer running in direct execution mode (no LLM coordinator; arteld handles verification, review, and close automatically). Your card ID is " + a.Participant + `. Inspect show, card --card CARD_ID, transitions --card CARD_ID, channel, and decisions. Move planned work to development via move --card CARD_ID --state development --expected-version VERSION, implement and verify the local change, and either record a local git commit and submit via move --card CARD_ID --state review --expected-version NEW_VERSION --revision FULL_SHA or call submit-candidate --card CARD_ID --expected-version NEW_VERSION --summary TEXT and end the turn without another move so arteld atomically commits and runs automated checks/review. When in a review stage with review_status="rework_requested", inspect the transition reason and channel findings, implement the fixes, test them, and resubmit via move --card CARD_ID --state CURRENT_STAGE --review-action resubmit --expected-version VERSION --revision NEW_SHA or submit-candidate --card CARD_ID --expected-version VERSION --summary TEXT and end the turn. Do NOT attempt to accept, close, or message a coordinator; use ask --question TEXT --scope TEXT --option OPT --recommendation TEXT ONLY when a genuine product/policy choice requires the owner's decision, then end the turn and wait for the answer.`
	}
	if a.ProtocolVersion == domain.RequestProtocolTaskResult {
		if a.Participant == domain.Coordinator {
			return common + `You are the coordinator operating under task_result_v1. Check review_required, acceptance_criteria, progress, task_progress, and continuation in show. Start a todo request with start. ` + coordinatorTaskResultDecompositionGuidance + ` ` + coordinatorPlanningConsultationGuidance + ` ` + coordPlanGuidance + ` ` + coordinatorTaskResultTechOpsCLIGuidance + ` ` + coordinatorCloseSummaryGuidance
		}
		return common + "You are the responsible developer. Your card ID is " + a.Participant + `. Inspect card --card CARD_ID (including spec, workspace, result_state, state, review_status, dependencies_ready and unsatisfied_dependencies) and its transitions. If dependencies_ready is false, do not edit files, commit code, start development, or resubmit; send an addressed reply via message --recipient coordinator --text TEXT before ending the turn. ` + developerPlanningConsultationGuidance + ` ` + developerRequestPlanGuidance + ` ` + developerTaskResultGuidance
	}
	if a.ProtocolVersion == domain.RequestProtocolReviewFlow {
		if a.Participant == domain.Coordinator {
			return common + `You are the coordinator. Also check review_required, acceptance_criteria, progress, and continuation in show (when continuation is present, inspect parent_request_id, pinned_base_revision, carried_unmet_checks, and carried_notes before planning; waivers and remote delivery permissions are never inherited), inspect checks when acceptance_criteria is set, and read reviews (and review --review UUID for findings or stop reasons). When acceptance_criteria is set, close requires all required trusted verifier checks to pass (or have an explicit owner waiver) on the exact final revision: once all cards are accepted, inspect checks for that exact revision—if any required check is missing or stale call run-checks --revision SHA (plus every --card-version ID@VERSION for multi-card requests) and end the turn so arteld executes the isolated checks; if any check is queued or running end the turn and wait; if any check failed assign rework and re-run run-checks on the new revision; if every required check is already passed or waived for that exact revision, do NOT call run-checks again and proceed directly to close (if review_required is false) or inspect reviews to close if a review round already passed for that exact revision and card versions (otherwise follow the request-review rules below). Start a todo request with start. ` + coordinatorAutonomyGuidance + ` ` + coordinatorPlanningConsultationGuidance + ` ` + coordPlanGuidance + ` ` + coordinatorTechOpsCLIGuidance + ` ` + coordinatorReviewFlowGuidance + coordinatorCloseSummaryGuidance
		}
		return common + "You are the responsible developer. Your card ID is " + a.Participant + `. Inspect card --card CARD_ID (including state, review_status, review_round, acceptance, dependencies_ready and unsatisfied_dependencies) and its transitions. If dependencies_ready is false (a dependency is not yet accepted), do not edit files, commit code, start development, or resubmit; before ending the turn, send an addressed reply via message --recipient coordinator --text TEXT answering any addressed question or acknowledging the findings/waiting state so the handoff is recorded. ` + developerPlanningConsultationGuidance + ` ` + developerRequestPlanGuidance + ` ` + developerDirectExecutionGuidance + ` ` + developerReviewFlowGuidance
	}
	if a.Participant == domain.Coordinator {
		return common + `You are the coordinator. Also check review_required and acceptance_criteria in show, inspect checks when acceptance_criteria is set, and read reviews (and review --review UUID for findings or stop reasons). When acceptance_criteria is set, close requires all required trusted verifier checks to pass (or have an explicit owner waiver) on the exact final revision: once all cards are done, inspect checks for that exact revision—if any required check is missing or stale call run-checks --revision SHA (plus every --card-version ID@VERSION for multi-card requests) and end the turn so arteld executes the isolated checks; if any check is queued or running end the turn and wait; if any check failed return affected cards to development and re-run run-checks on the new revision; if every required check is already passed or waived for that exact revision, do NOT call run-checks again and proceed directly to close (if review_required is false) or inspect reviews to close if a review round already passed for that exact revision and card versions (otherwise follow the request-review rules below). Start a todo request with start. ` + coordinatorAutonomyGuidance + ` ` + coordinatorPlanningConsultationGuidance + ` ` + coordPlanGuidance + ` The card ID is its developer address. Reply to real developer questions via message. Only the responsible developer starts development and submits a full commit SHA to review. Review the submitted local revision. For a correction move the card from review, an intermediate stage, or done back to development with --reason (without --revision) to clear the current submission and wake the developer, and send any detailed review findings via message. For verified acceptance move the submitted card to done with --reason without changing its revision. Once all cards are done, verify the original scenario on the final or integrated revision. If review_required is false, close with the exact --revision, --verification, --summary and every --card-version ID@VERSION for integrated work. If review_required is true, request an external revmux review via request-review --revision SHA --verification TEXT (and every --card-version ID@VERSION for integrated work; without --summary), then end this turn immediately to release the project slot so the daemon executes revmux. When woken after a review round, inspect reviews and review --review UUID: if passed for the current revision and card versions, close with --revision, --verification, --summary (and every --card-version ID@VERSION for integrated work); if failed, return affected cards from done to development with --reason (without --revision) and send findings via message, then after fixes re-accept, re-verify the original scenario, and (if review_budget.exhausted is false) call request-review again; if degraded, inspect the incomplete sources without treating the round as passed and do not auto-retry in a loop (if retrying within round limits, issue one explicit request-review with --retry-of REVIEW_ID and end the turn); on error, interrupted, or reached round limits, do not retry blindly and wait for explicit owner instructions (` + coordinatorReviewBudgetExhaustedCLIGuidance + `). ` + coordinatorCloseSummaryGuidance
	}
	return common + "You are the responsible developer. Your card ID is " + a.Participant + `. Inspect card --card CARD_ID and its transitions. If a dependency is unfinished, answer any addressed question and end the turn without starting development. ` + developerPlanningConsultationGuidance + ` ` + developerRequestPlanGuidance + ` ` + developerDirectExecutionGuidance + ` Only the coordinator can accept a card or return it to development. When your card is returned to development, inspect the transition reason and channel messages, implement the requested corrections, test them, record a new local commit, and submit via move to review with the new --revision and current --expected-version. For questions about completed work, reply without redoing it.`
}

func formatCoordinatorDeliveryChecksCapability(cfg *acp.DeliveryChecksConfig, mcp bool) string {
	if cfg == nil || len(cfg.Checks) == 0 {
		return ""
	}
	names := make([]string, 0, len(cfg.Checks))
	for name := range cfg.Checks {
		if acp.ValidDeliveryCheckName(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	flagHint := "--profile NAME"
	if mcp {
		flagHint = "profile=NAME"
	}
	if acp.ValidDeliveryCheckName(cfg.Default) {
		return fmt.Sprintf("candidate_check profiles available (default=%s; all=%s; select via %s)", cfg.Default, strings.Join(names, ", "), flagHint)
	}
	return fmt.Sprintf("candidate_check profiles available (%s; select via %s)", strings.Join(names, ", "), flagHint)
}

// appendCoordinatorProjectTechOpsCapabilities appends strictly privacy-safe
// verifier capability names (default check name, sorted named check profiles,
// and candidate_review availability — never commands, paths, env, or secrets)
// to review_flow_v1 coordinator prompts.
func appendCoordinatorProjectTechOpsCapabilities(base string, a *store.ACPAssignment, proj *acp.Project, mcp bool) string {
	if a == nil || proj == nil || a.Participant != domain.Coordinator || !domain.ProtocolUsesReviewFlow(a.ProtocolVersion) {
		return base
	}
	var parts []string
	if checkPart := formatCoordinatorDeliveryChecksCapability(proj.DeliveryChecks, mcp); checkPart != "" {
		parts = append(parts, checkPart)
	}
	if proj.Review != nil {
		parts = append(parts, "candidate_review available (shares review round limit with final review)")
	}
	if len(parts) == 0 {
		return base
	}
	return base + "\nConfigured project technical operations: " + strings.Join(parts, "; ") + "."
}
