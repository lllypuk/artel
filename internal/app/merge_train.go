package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

const (
	defaultMergeTrainPollInterval = 2 * time.Second
	mergeTrainRetryBackoffBase    = 5 * time.Second
	mergeTrainRetryBackoffMax     = 60 * time.Second
)

var errMergeTrainIntentFinishFailed = errors.New("merge train intent finish persistence failed")

// MergeTrainService coordinates the sequential per-(repo_queue_key, target_branch)
// task MR merge train: isolated re-assembly on fresh target_branch, trusted
// local checks & revmux, cross-task final plan checks, separate Epic 8
// permissions, atomic CAS merging, write-ahead intent fencing, and recovery.
type MergeTrainService struct {
	store           *store.Store
	workspaces      *RequestWorkspaces
	target          MergeTrainTarget
	checkRunner     DeliveryUnitCheckRunner
	reviewRunner    MergeTrainReviewRunner
	runtime         *ACPRuntime
	pollInterval    time.Duration
	checkAdmission  func() error
	afterChecksHook func(itemID string, candidateGen int64)

	queueMu            sync.Mutex
	queueLocks         map[string]*sync.Mutex
	inFlightMu         sync.Mutex
	inFlight           map[store.MergeTrainQueueKey]bool
	retryMu            sync.Mutex
	retryBase          time.Duration
	retryAfter         map[string]time.Time
	retryAttempts      map[string]int
	retryCloneAfter    map[string]time.Time
	retryCloneAttempts map[string]int
	retryItemClone     map[string]string
	wakeCh             chan struct{}
}

// NewMergeTrainService creates a MergeTrainService. When no target option is
// supplied, external delivery stays disabled (local-only mode).
func NewMergeTrainService(s *store.Store, w *RequestWorkspaces, opts ...MergeTrainServiceOption) *MergeTrainService {
	if w == nil && s != nil {
		w = NewRequestWorkspaces(s, s.DataDir())
	}
	svc := &MergeTrainService{
		store:              s,
		workspaces:         w,
		pollInterval:       defaultMergeTrainPollInterval,
		queueLocks:         make(map[string]*sync.Mutex),
		inFlight:           make(map[store.MergeTrainQueueKey]bool),
		retryAfter:         make(map[string]time.Time),
		retryAttempts:      make(map[string]int),
		retryCloneAfter:    make(map[string]time.Time),
		retryCloneAttempts: make(map[string]int),
		retryItemClone:     make(map[string]string),
		wakeCh:             make(chan struct{}, 1),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

// HasExternalTarget reports whether an external merge train recipient is wired.
func (s *MergeTrainService) HasExternalTarget() bool {
	return s != nil && s.target != nil
}

// Notify wakes the background merge train worker loop.
func (s *MergeTrainService) Notify() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

type mergeTrainFatalCollector struct {
	mu   sync.Mutex
	err  error
	wake chan struct{}
}

func newMergeTrainFatalCollector() *mergeTrainFatalCollector {
	return &mergeTrainFatalCollector{wake: make(chan struct{}, 1)}
}

func (c *mergeTrainFatalCollector) record(err error) {
	if err == nil {
		return
	}
	c.mu.Lock()
	if c.err == nil || (errors.Is(err, acp.ErrCleanupPending) && !errors.Is(c.err, acp.ErrCleanupPending)) {
		c.err = err
	}
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *mergeTrainFatalCollector) current() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Run serves all active merge train queues until ctx is canceled. Independent
// (repo_queue_key, target_branch) queues are dispatched asynchronously with at
// most one in-flight pass per queue so a slow verification in repo A never
// blocks scheduling or observation in repo B.
func (s *MergeTrainService) Run(ctx context.Context) error {
	if s == nil {
		return nil
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	var wg sync.WaitGroup
	fatal := newMergeTrainFatalCollector()
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	drain := func(primary error) error {
		cancelRun()
		wg.Wait()
		if recorded := fatal.current(); recorded != nil {
			if errors.Is(recorded, acp.ErrCleanupPending) || primary == nil {
				return recorded
			}
		}
		return primary
	}

	for {
		if s.checkAdmission != nil {
			if err := s.checkAdmission(); err != nil {
				return drain(err)
			}
		}
		s.dispatchActiveQueues(runCtx, &wg, fatal)
		select {
		case <-runCtx.Done():
			return drain(nil)
		case <-fatal.wake:
			return drain(fatal.current())
		case <-s.wakeCh:
		case <-ticker.C:
		}
	}
}

func (s *MergeTrainService) dispatchActiveQueues(ctx context.Context, wg *sync.WaitGroup, fatal *mergeTrainFatalCollector) {
	queues, err := s.store.ListDistinctMergeTrainQueues(ctx)
	if err != nil {
		return
	}
	for _, q := range queues {
		if !s.tryMarkQueueInFlight(q) {
			continue
		}
		wg.Add(1)
		go func(qk store.MergeTrainQueueKey) {
			defer wg.Done()
			defer s.clearQueueInFlight(qk)
			if err := s.TickQueue(ctx, qk.RepoQueueKey, qk.TargetBranch); err != nil {
				if errors.Is(err, acp.ErrCleanupPending) {
					fatal.record(err)
					return
				}
				if s.checkAdmission != nil {
					if admErr := s.checkAdmission(); admErr != nil {
						fatal.record(admErr)
					}
				}
			}
		}(q)
	}
}

func (s *MergeTrainService) tryMarkQueueInFlight(q store.MergeTrainQueueKey) bool {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if s.inFlight[q] {
		return false
	}
	s.inFlight[q] = true
	return true
}

func (s *MergeTrainService) clearQueueInFlight(q store.MergeTrainQueueKey) {
	s.inFlightMu.Lock()
	delete(s.inFlight, q)
	s.inFlightMu.Unlock()
}

func (s *MergeTrainService) lockQueue(repoQueueKey, targetBranch string) func() {
	key := repoQueueKey + "\x00" + targetBranch
	s.queueMu.Lock()
	mu, ok := s.queueLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		s.queueLocks[key] = mu
	}
	s.queueMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// EnqueueItem resolves the project's canonical repository queue key and
// enqueues one Request onto the merge train.
func (s *MergeTrainService) EnqueueItem(ctx context.Context, key string, in store.EnqueueMergeTrainItemInput) (store.Result, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return store.Result{}, err
	}
	if replay, ok, err := s.store.LookupEnqueueMergeTrainItemReceipt(ctx, key, in); err != nil || ok {
		return replay, err
	}
	repoID, rootPath, err := s.resolveProjectRepoIdentity(ctx, in.ProjectID)
	if err != nil {
		return store.Result{}, err
	}
	in.RepoQueueKey = repoID.QueueKey
	in.SourceProjectRoot = rootPath
	in.SourceRepoCommonDir = repoID.CommonDir
	in.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
	res, err := s.store.EnqueueMergeTrainItem(ctx, key, in)
	if err == nil {
		s.Notify()
	}
	return res, err
}

// EnqueueGroup enqueues every unit of a separate_prs DeliveryGroup onto the
// merge train preserving unit dependencies.
func (s *MergeTrainService) EnqueueGroup(ctx context.Context, key string, in store.EnqueueMergeTrainGroupInput) (store.Result, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return store.Result{}, err
	}
	if replay, ok, err := s.store.LookupEnqueueMergeTrainGroupReceipt(ctx, key, in); err != nil || ok {
		return replay, err
	}
	repoID, rootPath, err := s.resolveProjectRepoIdentity(ctx, in.ProjectID)
	if err != nil {
		return store.Result{}, err
	}
	in.RepoQueueKey = repoID.QueueKey
	in.SourceProjectRoot = rootPath
	in.SourceRepoCommonDir = repoID.CommonDir
	in.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
	res, err := s.store.EnqueueMergeTrainGroup(ctx, key, in)
	if err == nil {
		s.Notify()
	}
	return res, err
}

func (s *MergeTrainService) resolveProjectRepoIdentity(ctx context.Context, projectID string) (worktree.MergeTrainRepoIdentity, string, error) {
	if !validCanonicalUUID(projectID) {
		return worktree.MergeTrainRepoIdentity{}, "", domain.Invalid("canonical project UUID required")
	}
	proj, found, err := s.store.Project(ctx, projectID)
	if err != nil {
		return worktree.MergeTrainRepoIdentity{}, "", err
	}
	if !found {
		return worktree.MergeTrainRepoIdentity{}, "", &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if proj.Archived {
		return worktree.MergeTrainRepoIdentity{}, "", domain.Conflict("project is archived")
	}
	id, err := s.workspaces.InspectMergeTrainRepoIdentity(ctx, proj.RootPath)
	if err != nil {
		return worktree.MergeTrainRepoIdentity{}, "", MapWorkspaceAPIError(err)
	}
	return id, proj.RootPath, nil
}

// ListQueue returns the privacy-safe merge train queue view.
func (s *MergeTrainService) ListQueue(ctx context.Context, actor string, q store.MergeTrainQueueQuery) (domain.MergeTrainQueueView, error) {
	if err := domain.AuthorizeMergeTrainActor(actor); err != nil {
		return domain.MergeTrainQueueView{}, err
	}
	q.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
	return s.store.MergeTrainQueueView(ctx, q)
}

// ShowItem returns full inspection details for one merge train item.
func (s *MergeTrainService) ShowItem(ctx context.Context, actor, itemID string) (domain.MergeTrainItemDetail, error) {
	if err := domain.AuthorizeMergeTrainActor(actor); err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	return s.store.MergeTrainItemDetail(ctx, itemID, s.HasExternalTarget())
}

// SetRetryBackoffBase overrides the base retry backoff duration (primarily for tests).
func (s *MergeTrainService) SetRetryBackoffBase(base time.Duration) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	s.retryBase = base
}

func (s *MergeTrainService) nextRetryDelayLocked(attempts int) time.Duration {
	delay := mergeTrainRetryBackoffBase
	if s.retryBase > 0 {
		delay = s.retryBase
	}
	for i := 1; i < attempts && delay < mergeTrainRetryBackoffMax; i++ {
		delay *= 2
	}
	if delay > mergeTrainRetryBackoffMax {
		delay = mergeTrainRetryBackoffMax
	}
	return delay
}

func (s *MergeTrainService) isItemBackedOff(itemID string) bool {
	if itemID == "" {
		return false
	}
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	until, ok := s.retryAfter[itemID]
	if !ok {
		return false
	}
	if time.Now().Before(until) {
		return true
	}
	delete(s.retryAfter, itemID)
	return false
}

func (s *MergeTrainService) recordRetryableFailure(itemID, cloneRoot string) {
	if itemID == "" && cloneRoot == "" {
		return
	}
	now := time.Now()
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if s.retryAfter == nil {
		s.retryAfter = make(map[string]time.Time)
		s.retryAttempts = make(map[string]int)
		s.retryCloneAfter = make(map[string]time.Time)
		s.retryCloneAttempts = make(map[string]int)
		s.retryItemClone = make(map[string]string)
	}
	if itemID != "" {
		attempts := s.retryAttempts[itemID] + 1
		s.retryAttempts[itemID] = attempts
		s.retryAfter[itemID] = now.Add(s.nextRetryDelayLocked(attempts))
	}
	if cloneRoot != "" {
		cAttempts := s.retryCloneAttempts[cloneRoot] + 1
		s.retryCloneAttempts[cloneRoot] = cAttempts
		s.retryCloneAfter[cloneRoot] = now.Add(s.nextRetryDelayLocked(cAttempts))
		if itemID != "" {
			s.retryItemClone[itemID] = cloneRoot
		}
	}
}

func (s *MergeTrainService) clearRetryBackoff(itemID, cloneRoot string) {
	if itemID == "" && cloneRoot == "" {
		return
	}
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if itemID != "" {
		if cloneRoot == "" {
			cloneRoot = s.retryItemClone[itemID]
		}
		delete(s.retryAfter, itemID)
		delete(s.retryAttempts, itemID)
		delete(s.retryItemClone, itemID)
	}
	if cloneRoot != "" {
		delete(s.retryCloneAfter, cloneRoot)
		delete(s.retryCloneAttempts, cloneRoot)
	}
}

func (s *MergeTrainService) activeBackoffSkips() store.MergeTrainClaimSkip {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	now := time.Now()
	var skip store.MergeTrainClaimSkip
	for id, until := range s.retryAfter {
		if now.Before(until) {
			skip.ItemIDs = append(skip.ItemIDs, id)
			skip.BackedOffItemIDs = append(skip.BackedOffItemIDs, id)
		} else {
			delete(s.retryAfter, id)
		}
	}
	for root, until := range s.retryCloneAfter {
		if now.Before(until) {
			skip.ProjectRoots = append(skip.ProjectRoots, root)
		} else {
			delete(s.retryCloneAfter, root)
		}
	}
	return skip
}

// AttachFix binds a closed fix/follow-up Request to an existing merge train
// item, keeping its MR identity and invalidating prior verdicts.
func (s *MergeTrainService) AttachFix(ctx context.Context, itemID, key string, in store.AttachMergeTrainFixInput) (store.Result, error) {
	in.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
	res, err := s.store.AttachMergeTrainFix(ctx, itemID, key, in)
	if err == nil {
		s.clearRetryBackoff(itemID, "")
		s.Notify()
	}
	return res, err
}

// DecideItem applies an explicit owner decision on needs_decision items.
func (s *MergeTrainService) DecideItem(ctx context.Context, itemID, key string, in store.DecideMergeTrainItemInput) (store.Result, error) {
	in.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
	res, err := s.store.DecideMergeTrainItem(ctx, itemID, key, in)
	if err == nil {
		s.clearRetryBackoff(itemID, "")
		s.Notify()
	}
	return res, err
}

// CancelItem cancels a non-terminal merge train item.
func (s *MergeTrainService) CancelItem(ctx context.Context, itemID, key string, in store.CancelMergeTrainItemInput) (store.Result, error) {
	in.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
	res, err := s.store.CancelMergeTrainItem(ctx, itemID, key, in)
	if err == nil {
		s.clearRetryBackoff(itemID, "")
		s.Notify()
	}
	return res, err
}

// BumpApproval updates approval_version and invalidates stale verdicts.
func (s *MergeTrainService) BumpApproval(ctx context.Context, itemID, key string, in store.BumpMergeTrainApprovalInput) (store.Result, error) {
	in.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
	res, err := s.store.BumpMergeTrainApproval(ctx, itemID, key, in)
	if err == nil {
		s.clearRetryBackoff(itemID, "")
		s.Notify()
	}
	return res, err
}

// ResolveIntent applies explicit owner reconciliation of an unknown intent,
// serialized with the affected queue's observation and merge pass.
func (s *MergeTrainService) ResolveIntent(ctx context.Context, itemID, intentID, key string, in store.ResolveMergeTrainIntentInput) (store.Result, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return store.Result{}, err
	}
	if validCanonicalUUID(itemID) {
		if det, err := s.store.MergeTrainItemDetail(ctx, itemID, s.HasExternalTarget()); err == nil {
			unlock := s.lockQueue(det.Item.RepoQueueKey, det.Item.TargetBranch)
			defer unlock()
		}
	}
	in.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
	res, err := s.store.ResolveMergeTrainIntent(ctx, itemID, intentID, key, in)
	if err == nil {
		s.clearRetryBackoff(itemID, "")
		s.Notify()
	}
	return res, err
}

// TickAll advances every distinct active (repo_queue_key, target_branch) queue
// concurrently, keeping independent repositories and branches non-blocking.
func (s *MergeTrainService) TickAll(ctx context.Context) error {
	queues, err := s.store.ListDistinctMergeTrainQueues(ctx)
	if err != nil {
		return err
	}
	if len(queues) == 0 {
		return nil
	}
	var wg sync.WaitGroup
	errCh := make(chan error, len(queues))
	for _, q := range queues {
		wg.Add(1)
		go func(qk store.MergeTrainQueueKey) {
			defer wg.Done()
			if tickErr := s.TickQueue(ctx, qk.RepoQueueKey, qk.TargetBranch); tickErr != nil {
				errCh <- tickErr
			}
		}(q)
	}
	wg.Wait()
	close(errCh)
	var firstErr error
	for e := range errCh {
		if firstErr == nil {
			firstErr = e
		}
	}
	return firstErr
}

// TickQueue runs one sequential progression pass on a single
// (repoQueueKey, targetBranch) queue: first observing open MRs / manual waits,
// then claiming and advancing at most one ready queued candidate.
func (s *MergeTrainService) TickQueue(ctx context.Context, repoQueueKey, targetBranch string) error {
	unlock := s.lockQueue(repoQueueKey, targetBranch)
	defer unlock()

	if s.checkAdmission != nil {
		if err := s.checkAdmission(); err != nil {
			return err
		}
	}
	// Recover any orphaned active state (leftover in_progress intents,
	// interrupted running attempts, or stranded active items from an earlier
	// transient storage failure) now that we hold this queue's lock.
	if err := s.store.RecoverOrphanedMergeTrainQueue(ctx, repoQueueKey, targetBranch); err != nil {
		return err
	}
	// Always observe waiting items — even in local-only mode (target==nil) so
	// local target branch drift invalidates locally verified candidates.
	obsSkip, err := s.observeOpenMRItemsLocked(ctx, repoQueueKey, targetBranch)
	if err != nil {
		return err
	}
	skip := s.activeBackoffSkips()
	skip.ItemIDs = append(skip.ItemIDs, obsSkip.ItemIDs...)
	skip.DeliveryGroupIDs = append(skip.DeliveryGroupIDs, obsSkip.DeliveryGroupIDs...)
	skip.DeferredGroupCauses = obsSkip.DeferredGroupCauses
	cand, err := s.claimCandidateWithLiveReposLocked(ctx, repoQueueKey, targetBranch, skip)
	if err != nil || cand == nil {
		return err
	}
	return s.processClaimedCandidateLocked(ctx, cand)
}

func (s *MergeTrainService) claimCandidateWithLiveReposLocked(ctx context.Context, repoQueueKey, targetBranch string, skip store.MergeTrainClaimSkip) (*store.ClaimedMergeTrainCandidate, error) {
	if s.runtime == nil {
		return s.store.ClaimMergeTrainCandidateWithOptions(ctx, repoQueueKey, targetBranch, nil, skip)
	}
	for attempt := 0; attempt < maxClaimRepoStateRetries; attempt++ {
		snap := s.runtime.Snapshot()
		if snap == nil || !snap.ACPLoaded {
			return s.store.ClaimMergeTrainCandidateWithOptions(ctx, repoQueueKey, targetBranch, nil, skip)
		}
		startGen := snap.Generation
		queuedRoots, allProjectRoots, activeWorkspaces, err := s.store.ListMergeTrainLiveInspectRoots(ctx, repoQueueKey, targetBranch)
		if err != nil || len(queuedRoots) == 0 {
			return nil, err
		}
		live, err := inspectLiveWorkspaces(ctx, "", "", queuedRoots, allProjectRoots, activeWorkspaces)
		if err != nil {
			return nil, err
		}
		claimOpts := store.ProjectWorkClaimOptions{
			ProjectLimits: maps.Clone(snap.ProjectLimits),
		}
		applyLiveClaimRepoState(&claimOpts, live, func() bool {
			cur := s.runtime.Snapshot()
			return cur != nil && cur.Generation == startGen
		})
		cand, claimErr := s.store.ClaimMergeTrainCandidateWithOptions(ctx, repoQueueKey, targetBranch, &claimOpts, skip)
		if errors.Is(claimErr, store.ErrClaimRepoStateStale) {
			continue
		}
		return cand, claimErr
	}
	return nil, nil
}

type pendingMergeObservation struct {
	src store.MergeTrainItemSource
	obs MergeTrainMRObservation
}

type singleMRObservationResult struct {
	pending        *pendingMergeObservation
	pendingPublish *store.MergeTrainItemSource
	failedGroup    string
	skipItemID     string
}

func recordFailedGroupCause(causes map[string][]string, groupID, itemID string) {
	if groupID == "" || itemID == "" {
		return
	}
	causes[groupID] = append(causes[groupID], itemID)
}

func (s *MergeTrainService) observeOpenMRItemsLocked(ctx context.Context, repoQueueKey, targetBranch string) (store.MergeTrainClaimSkip, error) {
	states := []domain.MergeTrainItemState{
		domain.MergeTrainStateMROpenCIPending,
		domain.MergeTrainStateAwaitingManualMerge,
		domain.MergeTrainStateQueued,
	}
	if s.target != nil {
		states = append(states,
			domain.MergeTrainStateNeedsRework,
			domain.MergeTrainStateNeedsDecision,
			domain.MergeTrainStateWaitingRequest,
			domain.MergeTrainStateWaitingDependency,
		)
	}
	ids, err := s.store.ListMergeTrainItemsByState(ctx, repoQueueKey, targetBranch, states...)
	if err != nil {
		return store.MergeTrainClaimSkip{}, err
	}
	// Pass 1: record all read-only observations (especially terminal merges/closures)
	// before triggering any atomic merge or resumed publish so sibling promotion runs first.
	var pendingMerges []pendingMergeObservation
	var pendingPublishes []store.MergeTrainItemSource
	var skip store.MergeTrainClaimSkip
	failedGroupCauses := make(map[string][]string)
	for _, id := range ids {
		obsRes, err := s.observeSingleMRItemLocked(ctx, id)
		if err != nil {
			return store.MergeTrainClaimSkip{}, err
		}
		recordFailedGroupCause(failedGroupCauses, obsRes.failedGroup, id)
		if obsRes.skipItemID != "" {
			skip.ItemIDs = append(skip.ItemIDs, obsRes.skipItemID)
		}
		if obsRes.pending != nil {
			pendingMerges = append(pendingMerges, *obsRes.pending)
		}
		if obsRes.pendingPublish != nil {
			pendingPublishes = append(pendingPublishes, *obsRes.pendingPublish)
		}
	}
	if err := s.runDeferredPassActionsLocked(ctx, pendingMerges, pendingPublishes, failedGroupCauses); err != nil {
		return store.MergeTrainClaimSkip{}, err
	}
	for gid := range failedGroupCauses {
		skip.DeliveryGroupIDs = append(skip.DeliveryGroupIDs, gid)
	}
	if len(failedGroupCauses) > 0 {
		skip.DeferredGroupCauses = failedGroupCauses
	}
	return skip, nil
}

func (s *MergeTrainService) runDeferredPassActionsLocked(
	ctx context.Context,
	pendingMerges []pendingMergeObservation,
	pendingPublishes []store.MergeTrainItemSource,
	failedGroupCauses map[string][]string,
) error {
	for _, p := range pendingMerges {
		if gid := p.src.Item.DeliveryGroupID; gid != "" && len(failedGroupCauses[gid]) > 0 {
			continue
		}
		deferGroup, err := s.handleCIPassedLocked(ctx, p.src, p.obs)
		if err != nil {
			return err
		}
		if deferGroup {
			recordFailedGroupCause(failedGroupCauses, p.src.Item.DeliveryGroupID, p.src.Item.ID)
		}
	}
	for _, pub := range pendingPublishes {
		if gid := pub.Item.DeliveryGroupID; gid != "" && len(failedGroupCauses[gid]) > 0 {
			continue
		}
		deferGroup, err := s.publishAndUpsertMRLocked(ctx, pub, failedGroupCauses)
		if err != nil {
			return err
		}
		if deferGroup {
			recordFailedGroupCause(failedGroupCauses, pub.Item.DeliveryGroupID, pub.Item.ID)
		}
	}
	return nil
}

func normalizeMRObservation(obs MergeTrainMRObservation) MergeTrainMRObservation {
	obs.MRID = strings.TrimSpace(obs.MRID)
	obs.MRIID = strings.TrimSpace(obs.MRIID)
	obs.MRURL = strings.TrimSpace(obs.MRURL)
	obs.HeadRevision = strings.TrimSpace(obs.HeadRevision)
	if !domain.ValidMergeTrainCIStatus(obs.CIStatus) {
		obs.CIStatus = domain.MergeTrainCIUnknown
	}
	if !domain.ValidMergeTrainMRState(obs.MRState) {
		obs.MRState = domain.MergeTrainMRStateNone
	}
	return obs
}

func mrObservationIdentityMatches(item domain.MergeTrainItem, intentMRID, intentMRIID, intentMRURL string, obs MergeTrainMRObservation) bool {
	knownID := firstNonEmptyStr(intentMRID, item.MRID)
	knownIID := firstNonEmptyStr(intentMRIID, item.MRIID)
	knownURL, _ := domain.CanonicalPublicMRURL(firstNonEmptyStr(intentMRURL, item.MRURL))
	cleanObsID := sanitizeDeliveryRef(obs.MRID)
	if cleanObsID == "" || (knownID != "" && cleanObsID != knownID) {
		return false
	}
	if strings.TrimSpace(obs.MRIID) != "" {
		cleanIID := sanitizeDeliveryRef(obs.MRIID)
		if cleanIID == "" || (knownIID != "" && cleanIID != knownIID) {
			return false
		}
	}
	obsURL, okURL := domain.CanonicalPublicMRURL(obs.MRURL)
	if !okURL {
		return false
	}
	if knownURL != "" && obsURL != "" && obsURL != knownURL {
		return false
	}
	return true
}

func validObservedMRForItem(item domain.MergeTrainItem, obs MergeTrainMRObservation) bool {
	return obs.Exists &&
		obs.MRID != "" &&
		mrObservationIdentityMatches(item, "", "", "", obs) &&
		obs.MRState != domain.MergeTrainMRStateNone &&
		(obs.MRState == domain.MergeTrainMRStateMerged || strings.TrimSpace(obs.MergedRevision) == "")
}

func retainedOpenMRHeadMatches(item domain.MergeTrainItem, lastPublishedHead string, obs MergeTrainMRObservation) bool {
	if obs.HeadRevision == "" {
		return false
	}
	if item.State == domain.MergeTrainStateNeedsDecision && item.BlockReason == domain.MergeTrainReasonMRHeadMismatch {
		return item.AssembledRevision != "" && obs.HeadRevision == item.AssembledRevision
	}
	if item.MRHeadRevision != "" && obs.HeadRevision == item.MRHeadRevision {
		return true
	}
	if item.AssembledRevision != "" && obs.HeadRevision == item.AssembledRevision {
		return true
	}
	if lastPublishedHead != "" && obs.HeadRevision == lastPublishedHead {
		return true
	}
	return item.MRHeadRevision == "" && item.AssembledRevision == "" && lastPublishedHead == ""
}

func (s *MergeTrainService) inspectMRNormalized(ctx context.Context, req MergeTrainInspectMRRequest) (MergeTrainMRObservation, error) {
	obs, err := s.target.InspectMR(ctx, req)
	if err != nil {
		return MergeTrainMRObservation{}, err
	}
	return normalizeMRObservation(obs), nil
}

func isRetainedMROnlyState(st domain.MergeTrainItemState) bool {
	return st == domain.MergeTrainStateQueued ||
		st == domain.MergeTrainStateNeedsDecision ||
		st == domain.MergeTrainStateWaitingRequest ||
		st == domain.MergeTrainStateWaitingDependency
}

func (s *MergeTrainService) verifyPinnedRepoForObservationLocked(ctx context.Context, src store.MergeTrainItemSource, lockedRoot string) (bool, singleMRObservationResult, error) {
	item := src.Item
	skipID := ""
	if item.State == domain.MergeTrainStateQueued {
		skipID = item.ID
	}
	if !src.ProjectRootMatchesCurrent {
		if item.State != domain.MergeTrainStateNeedsDecision {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonRepoIdentityChanged)
			return false, singleMRObservationResult{failedGroup: item.DeliveryGroupID, skipItemID: skipID}, ignoreStaleObservationConflict(trErr)
		}
		return false, singleMRObservationResult{failedGroup: item.DeliveryGroupID, skipItemID: skipID}, nil
	}
	workspaceLocked := lockedRoot != "" && src.ProjectRoot == lockedRoot
	if item.State == domain.MergeTrainStateNeedsDecision {
		if src.ProjectRoot != "" && item.RepoQueueKey != "" {
			var (
				curID worktree.MergeTrainRepoIdentity
				idErr error
			)
			if workspaceLocked {
				curID, idErr = s.workspaces.InspectMergeTrainRepoIdentityUnlocked(ctx, src.ProjectRoot)
			} else {
				curID, idErr = s.workspaces.InspectMergeTrainRepoIdentity(ctx, src.ProjectRoot)
			}
			if idErr != nil || curID.QueueKey != item.RepoQueueKey {
				return false, singleMRObservationResult{failedGroup: item.DeliveryGroupID}, nil
			}
		}
		return true, singleMRObservationResult{}, nil
	}
	ok, idErr := s.verifyPinnedRepoQueueIdentityWithLockState(ctx, src, workspaceLocked)
	if idErr != nil {
		if isPermanentMergeTrainAssemblyError(idErr) {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonPreparationFailed)
			return false, singleMRObservationResult{failedGroup: item.DeliveryGroupID, skipItemID: skipID}, ignoreStaleObservationConflict(trErr)
		}
		if ctx.Err() != nil {
			return false, singleMRObservationResult{failedGroup: item.DeliveryGroupID, skipItemID: skipID}, ctx.Err()
		}
		// Transient inspection error while tick context is active: back off this
		// item/clone and defer its group so unrelated clones in the shared queue advance.
		s.recordRetryableFailure(item.ID, src.ProjectRoot)
		return false, singleMRObservationResult{failedGroup: item.DeliveryGroupID, skipItemID: skipID}, nil
	}
	if !ok {
		return false, singleMRObservationResult{failedGroup: item.DeliveryGroupID, skipItemID: skipID}, nil
	}
	return true, singleMRObservationResult{}, nil
}

func needsObservationRepoIdentityCheck(item domain.MergeTrainItem, hasTarget bool) bool {
	if !hasTarget {
		return false
	}
	return item.MRID != "" || (item.State != domain.MergeTrainStateNeedsRework && !isRetainedMROnlyState(item.State))
}

func (s *MergeTrainService) observeSingleMRItemLocked(ctx context.Context, itemID string) (singleMRObservationResult, error) {
	initSrc, err := s.store.MergeTrainItemSource(ctx, itemID, s.HasExternalTarget())
	if err != nil {
		return singleMRObservationResult{}, err
	}
	if initSrc.Item.QueueFrozenByItemID != "" {
		return singleMRObservationResult{}, nil
	}
	var obsRes singleMRObservationResult
	runUnderPolicy := func(lockedRoot string) error {
		return s.store.WithDeliveryPolicyLock(ctx, initSrc.Item.ProjectID, func() error {
			freshSrc, srcErr := s.store.MergeTrainItemSource(ctx, itemID, s.HasExternalTarget())
			if srcErr != nil {
				return srcErr
			}
			var bodyErr error
			obsRes, bodyErr = s.observeSingleMRItemBodyLocked(ctx, freshSrc, lockedRoot)
			return bodyErr
		})
	}
	var lockErr error
	if initSrc.ProjectRoot != "" {
		lockErr = s.workspaces.WithProjectWorkspaceLock(ctx, initSrc.ProjectRoot, func() error {
			return runUnderPolicy(initSrc.ProjectRoot)
		})
	} else {
		lockErr = runUnderPolicy("")
	}
	if lockErr != nil {
		return singleMRObservationResult{}, lockErr
	}
	return obsRes, nil
}

func (s *MergeTrainService) observeSingleMRItemBodyLocked(ctx context.Context, src store.MergeTrainItemSource, lockedRoot string) (singleMRObservationResult, error) {
	item := src.Item
	if item.QueueFrozenByItemID != "" {
		return singleMRObservationResult{}, nil
	}
	if !src.ProjectRootMatchesCurrent {
		if item.State != domain.MergeTrainStateNeedsDecision {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonRepoIdentityChanged)
			return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, ignoreStaleObservationConflict(trErr)
		}
		return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, nil
	}
	if needsObservationRepoIdentityCheck(item, s.target != nil) {
		if ok, res, checkErr := s.verifyPinnedRepoForObservationLocked(ctx, src, lockedRoot); !ok || checkErr != nil {
			return res, checkErr
		}
	}
	if item.State == domain.MergeTrainStateNeedsRework {
		return s.observeNeedsReworkMRItemLocked(ctx, item, src.LastPublishedHeadRevision, src.ReviewRequiredNow)
	}
	if isRetainedMROnlyState(item.State) {
		return s.observeRetainedMRItemLocked(ctx, item, src.LastPublishedHeadRevision)
	}
	if src.ReviewRequiredNow && (!item.ReviewPassed || (item.EpicCheckRequired && !item.EpicReviewPassed)) {
		_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonCriteriaChanged)
		return singleMRObservationResult{}, ignoreStaleObservationConflict(invErr)
	}
	if s.target == nil ||
		item.MRID == "" ||
		item.WaitReason == domain.MergeTrainReasonPublishPermissionMissing ||
		item.WaitReason == domain.MergeTrainReasonCreateMRPermissionMiss {
		pub, failedGroup, err := s.recheckUnpublishedManualWaitLocked(ctx, src, lockedRoot)
		return singleMRObservationResult{pendingPublish: pub, failedGroup: failedGroup}, err
	}
	obs, err := s.inspectMRNormalized(ctx, MergeTrainInspectMRRequest{
		ProjectID:      item.ProjectID,
		ItemID:         item.ID,
		MRKey:          item.ID,
		MRID:           item.MRID,
		TargetBranch:   item.TargetBranch,
		DeliveryBranch: item.DeliveryBranch,
	})
	if err != nil || !validObservedMRForItem(item, obs) {
		return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, nil // Target unreachable or invalid/mismatched MR observation; defer same-group merges.
	}
	pending, failedGroup, err := s.applyMRObservationLocked(ctx, src, obs)
	return singleMRObservationResult{pending: pending, failedGroup: failedGroup}, err
}

func (s *MergeTrainService) observeNeedsReworkMRItemLocked(ctx context.Context, item domain.MergeTrainItem, lastPublishedHead string, reviewRequiredNow bool) (singleMRObservationResult, error) {
	if s.target == nil || item.MRID == "" {
		return singleMRObservationResult{}, nil
	}
	obs, err := s.inspectMRNormalized(ctx, MergeTrainInspectMRRequest{
		ProjectID:      item.ProjectID,
		ItemID:         item.ID,
		MRKey:          item.ID,
		MRID:           item.MRID,
		TargetBranch:   item.TargetBranch,
		DeliveryBranch: item.DeliveryBranch,
	})
	if err != nil || !validObservedMRForItem(item, obs) {
		return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, nil
	}
	if obs.MRState == domain.MergeTrainMRStateOpen {
		if !retainedOpenMRHeadMatches(item, lastPublishedHead, obs) {
			return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, nil
		}
		return singleMRObservationResult{}, nil
	}
	if obs.MRState == domain.MergeTrainMRStateClosed && item.StaleReason == domain.MergeTrainReasonMRReopened {
		return singleMRObservationResult{}, nil
	}
	_, deferredGroup, handleErr := s.handleNonOpenMRObservationLocked(ctx, item, reviewRequiredNow, obs)
	return singleMRObservationResult{failedGroup: deferredGroup}, handleErr
}

func isAllowedRetainedMRState(item domain.MergeTrainItem, st domain.MergeTrainMRState) bool {
	return st == domain.MergeTrainMRStateOpen ||
		(st == domain.MergeTrainMRStateClosed && item.StaleReason == domain.MergeTrainReasonMRReopened)
}

func (s *MergeTrainService) observeRetainedMRItemLocked(ctx context.Context, item domain.MergeTrainItem, lastPublishedHead string) (singleMRObservationResult, error) {
	if s.target == nil || item.MRID == "" {
		return singleMRObservationResult{}, nil
	}
	if item.State == domain.MergeTrainStateNeedsDecision && item.MRState == domain.MergeTrainMRStateMerged {
		return singleMRObservationResult{}, nil
	}
	obs, err := s.inspectMRNormalized(ctx, MergeTrainInspectMRRequest{
		ProjectID:      item.ProjectID,
		ItemID:         item.ID,
		MRKey:          item.ID,
		MRID:           item.MRID,
		TargetBranch:   item.TargetBranch,
		DeliveryBranch: item.DeliveryBranch,
	})
	if err != nil || !validObservedMRForItem(item, obs) {
		skipID := ""
		if item.State == domain.MergeTrainStateQueued {
			skipID = item.ID
		}
		return singleMRObservationResult{failedGroup: item.DeliveryGroupID, skipItemID: skipID}, nil
	}
	if isAllowedRetainedMRState(item, obs.MRState) {
		if !retainedOpenMRHeadMatches(item, lastPublishedHead, obs) {
			if !validTargetHeadForItem(item, obs.HeadRevision) {
				skipID := ""
				if item.State == domain.MergeTrainStateQueued {
					skipID = item.ID
				}
				return singleMRObservationResult{failedGroup: item.DeliveryGroupID, skipItemID: skipID}, nil
			}
			if item.State != domain.MergeTrainStateNeedsDecision {
				_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRHeadMismatch)
				if err := ignoreStaleObservationConflict(trErr); err != nil {
					return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, err
				}
			}
			return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, nil
		}
		return singleMRObservationResult{}, nil
	}
	if obs.MRState == domain.MergeTrainMRStateMerged {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRAlreadyMerged)
		if trErr != nil {
			if ignoreStaleObservationConflict(trErr) == nil {
				return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, nil
			}
			return singleMRObservationResult{failedGroup: item.DeliveryGroupID}, trErr
		}
		return singleMRObservationResult{}, nil
	}
	if obs.MRState == domain.MergeTrainMRStateClosed && item.State != domain.MergeTrainStateNeedsDecision && item.StaleReason != domain.MergeTrainReasonMRReopened {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRClosedUnmerged)
		return singleMRObservationResult{}, ignoreStaleObservationConflict(trErr)
	}
	return singleMRObservationResult{}, nil
}

func (s *MergeTrainService) observeExistingMRDuringManualWaitLocked(ctx context.Context, src store.MergeTrainItemSource) (bool, string, error) {
	item := src.Item
	if s.target == nil || item.MRID == "" {
		return false, "", nil
	}
	obs, obsErr := s.inspectMRNormalized(ctx, MergeTrainInspectMRRequest{
		ProjectID:      item.ProjectID,
		ItemID:         item.ID,
		MRKey:          item.ID,
		MRID:           item.MRID,
		TargetBranch:   item.TargetBranch,
		DeliveryBranch: item.DeliveryBranch,
	})
	if obsErr != nil || !validObservedMRForItem(item, obs) {
		return true, item.DeliveryGroupID, nil
	}
	if isAllowedRetainedMRState(item, obs.MRState) {
		if !validTargetHeadForItem(item, obs.HeadRevision) {
			return true, item.DeliveryGroupID, nil
		}
		if !retainedOpenMRHeadMatches(item, src.LastPublishedHeadRevision, obs) {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRHeadMismatch)
			return true, item.DeliveryGroupID, ignoreStaleObservationConflict(trErr)
		}
	}
	if obs.MRState == domain.MergeTrainMRStateClosed && item.StaleReason != domain.MergeTrainReasonMRReopened {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRClosedUnmerged)
		return true, "", ignoreStaleObservationConflict(trErr)
	}
	if obs.MRState == domain.MergeTrainMRStateMerged {
		_, deferredGroup, err := s.applyMRObservationLocked(ctx, src, obs)
		return true, deferredGroup, err
	}
	return false, "", nil
}

func (s *MergeTrainService) targetReadBackoffCloneRoot(projectRoot string) string {
	if s.target == nil {
		return projectRoot
	}
	return ""
}

func canResumeManualWaitPublish(src store.MergeTrainItemSource) bool {
	item := src.Item
	if src.EffectivePolicy.PublishBranch && item.WaitReason == domain.MergeTrainReasonPublishPermissionMissing {
		return true
	}
	return item.WaitReason == domain.MergeTrainReasonCreateMRPermissionMiss &&
		src.EffectivePolicy.CreatePullRequest &&
		(src.EffectivePolicy.PublishBranch || src.CurrentCandidateBranchPublished)
}

func (s *MergeTrainService) recheckUnpublishedManualWaitLocked(ctx context.Context, src store.MergeTrainItemSource, lockedRoot string) (*store.MergeTrainItemSource, string, error) {
	item := src.Item
	if s.isItemBackedOff(item.ID) {
		return nil, item.DeliveryGroupID, nil
	}
	if handled, failedGroup, err := s.observeExistingMRDuringManualWaitLocked(ctx, src); handled || err != nil {
		return nil, failedGroup, err
	} else if failedGroup != "" {
		return nil, failedGroup, nil
	}
	liveBase, err := s.readLiveTargetHeadWithLockState(ctx, src, lockedRoot != "" && src.ProjectRoot == lockedRoot)
	if err != nil {
		if isPermanentMergeTrainAssemblyError(err) {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonPreparationFailed)
			return nil, item.DeliveryGroupID, ignoreStaleObservationConflict(trErr)
		}
		if ctx.Err() != nil {
			return nil, item.DeliveryGroupID, ctx.Err()
		}
		s.recordRetryableFailure(item.ID, s.targetReadBackoffCloneRoot(src.ProjectRoot))
		return nil, item.DeliveryGroupID, nil
	}
	if liveBase != item.BaseRevision {
		_, err = s.store.InvalidateMergeTrainCandidate(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonBaseDrifted)
		return nil, "", ignoreStaleObservationConflict(err)
	}
	if item.AssembledRevision != "" {
		if ok, failedGroup, err := s.recheckStagingBranchHeadLocked(ctx, src, lockedRoot); !ok || err != nil {
			return nil, failedGroup, err
		}
	}
	s.clearRetryBackoff(item.ID, src.ProjectRoot)
	if s.target != nil && canResumeManualWaitPublish(src) {
		pub := src
		return &pub, "", nil
	}
	return nil, "", nil
}

func (s *MergeTrainService) recheckStagingBranchHeadLocked(ctx context.Context, src store.MergeTrainItemSource, lockedRoot string) (bool, string, error) {
	item := src.Item
	var (
		liveDelivery string
		delErr       error
	)
	if lockedRoot != "" && src.ProjectRoot == lockedRoot {
		liveDelivery, delErr = s.workspaces.ReadMergeTrainTargetHeadUnlocked(ctx, src.ProjectRoot, src.RepoCommonDir, item.DeliveryBranch)
	} else {
		liveDelivery, delErr = s.workspaces.ReadMergeTrainTargetHead(ctx, src.ProjectRoot, src.RepoCommonDir, item.DeliveryBranch)
	}
	if delErr != nil && !isPermanentMergeTrainAssemblyError(delErr) {
		if ctx.Err() != nil {
			return false, item.DeliveryGroupID, ctx.Err()
		}
		// Scope staging-ref timeouts to this item so independent candidates in the
		// same clone are not excluded from claiming.
		s.recordRetryableFailure(item.ID, "")
		return false, item.DeliveryGroupID, nil
	}
	if delErr != nil || liveDelivery != item.AssembledRevision {
		if _, invErr := s.store.InvalidateMergeTrainCandidate(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonHeadChanged); invErr != nil {
			return false, item.DeliveryGroupID, ignoreStaleObservationConflict(invErr)
		}
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonHeadChanged)
		return false, item.DeliveryGroupID, ignoreStaleObservationConflict(trErr)
	}
	return true, "", nil
}

func mrObservationMatchesCandidate(item domain.MergeTrainItem, obs MergeTrainMRObservation) bool {
	if !obs.Exists || obs.MRID == "" {
		return false
	}
	if !mrObservationIdentityMatches(item, "", "", "", obs) {
		return false
	}
	if obs.BaseRevision == "" || obs.BaseRevision != item.BaseRevision {
		return false
	}
	if obs.HeadRevision == "" || obs.HeadRevision != item.AssembledRevision {
		return false
	}
	if obs.CandidateGen != item.CandidateGen || obs.ApprovalVersion != item.ApprovalVersion {
		return false
	}
	return true
}

func newObservationInput(item domain.MergeTrainItem, obs MergeTrainMRObservation) store.RecordMergeTrainObservationInput {
	return store.RecordMergeTrainObservationInput{
		ExpectedVersion:         item.Version,
		ExpectedRequestID:       item.CurrentRequestID,
		ExpectedApprovalVersion: item.ApprovalVersion,
		CandidateGen:            item.CandidateGen,
		BaseRevision:            item.BaseRevision,
		HeadRevision:            item.AssembledRevision,
		MRState:                 obs.MRState,
		CIStatus:                obs.CIStatus,
		CISummary:               safeCISummary(obs.CIStatus),
	}
}

func (s *MergeTrainService) applyMRObservationLocked(ctx context.Context, src store.MergeTrainItemSource, obs MergeTrainMRObservation) (*pendingMergeObservation, string, error) {
	item := src.Item
	if handled, deferredGroup, err := s.handleNonOpenMRObservationLocked(ctx, item, src.ReviewRequiredNow, obs); handled {
		return nil, deferredGroup, err
	}
	liveTargetHead := strings.TrimSpace(obs.TargetHead)
	if !validTargetHeadForItem(item, liveTargetHead) {
		var headErr error
		liveTargetHead, headErr = s.readLiveTargetHead(ctx, src)
		if headErr != nil {
			return nil, "", nil
		}
	}
	// Any target branch drift invalidates candidate checks & CI immediately (no patch-id shortcut!).
	if liveTargetHead != item.BaseRevision {
		_, err := s.store.InvalidateMergeTrainCandidate(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonBaseDrifted)
		return nil, "", ignoreStaleObservationConflict(err)
	}
	mrMatches := obs.MRState == domain.MergeTrainMRStateOpen && mrObservationMatchesCandidate(item, obs)
	ciExact := mrMatches &&
		obs.CIBaseRevision == item.BaseRevision &&
		obs.CIHeadRevision == item.AssembledRevision &&
		obs.CICandidateGen == item.CandidateGen &&
		obs.CIApprovalVersion == item.ApprovalVersion
	if ciExact && obs.CIStatus == domain.MergeTrainCIFailed {
		in := newObservationInput(item, obs)
		in.MRState = domain.MergeTrainMRStateOpen
		in.CIStatus = domain.MergeTrainCIFailed
		in.NextState = domain.MergeTrainStateNeedsRework
		in.BlockReason = domain.MergeTrainReasonCIFailed
		_, err := s.store.RecordMergeTrainObservation(ctx, item.ID, in)
		return nil, "", ignoreStaleObservationConflict(err)
	}
	if ciExact && obs.CIStatus == domain.MergeTrainCIPassed {
		return &pendingMergeObservation{src: src, obs: obs}, "", nil
	}
	// Still pending/running CI on current candidate.
	nextCI := obs.CIStatus
	if !ciExact || nextCI == domain.MergeTrainCINone {
		nextCI = domain.MergeTrainCIPending
	}
	in := newObservationInput(item, obs)
	in.MRState = domain.MergeTrainMRStateOpen
	in.CIStatus = nextCI
	in.CISummary = safeCISummary(nextCI)
	in.NextState = domain.MergeTrainStateMROpenCIPending
	in.WaitReason = domain.MergeTrainReasonCIPending
	_, err := s.store.RecordMergeTrainObservation(ctx, item.ID, in)
	return nil, "", ignoreStaleObservationConflict(err)
}

func isMergeTrainItemVerifiedLocally(item domain.MergeTrainItem, reviewRequiredNow bool) bool {
	reviewRequired := item.ReviewRequired || reviewRequiredNow
	if !item.ChecksPassed || (reviewRequired && !item.ReviewPassed) {
		return false
	}
	if item.EpicCheckRequired {
		if item.PlanFinalCheckProfile == "" && !reviewRequired {
			return false
		}
		if item.PlanFinalCheckProfile != "" && !item.EpicCheckPassed {
			return false
		}
		if reviewRequired && !item.EpicReviewPassed {
			return false
		}
	}
	return true
}

func (s *MergeTrainService) handleNonOpenMRObservationLocked(ctx context.Context, item domain.MergeTrainItem, reviewRequiredNow bool, obs MergeTrainMRObservation) (bool, string, error) {
	if !validObservedMRForItem(item, obs) {
		return true, item.DeliveryGroupID, nil
	}
	if obs.MRState == domain.MergeTrainMRStateMerged {
		in := newObservationInput(item, obs)
		in.MRState = domain.MergeTrainMRStateMerged
		if validMergedRevisionForItem(item, obs.MergedRevision) && mrObservationMatchesCandidate(item, obs) && isMergeTrainItemVerifiedLocally(item, reviewRequiredNow) {
			targetHead := strings.TrimSpace(obs.TargetHead)
			if targetHead == "" && s.target != nil {
				liveHead, headErr := s.target.ReadTargetHead(ctx, item.ProjectID, item.TargetBranch)
				if headErr != nil {
					return true, item.DeliveryGroupID, nil
				}
				targetHead = strings.TrimSpace(liveHead)
			}
			if !validMergedRevisionForItem(item, targetHead) {
				return true, item.DeliveryGroupID, nil
			}
			in.MergedRevision = obs.MergedRevision
			in.NextState = domain.MergeTrainStateMerged
		} else {
			in.NextState = domain.MergeTrainStateNeedsDecision
			in.BlockReason = domain.MergeTrainReasonMRHeadMismatch
		}
		_, err := s.store.RecordMergeTrainObservation(ctx, item.ID, in)
		if err != nil {
			if ignoreStaleObservationConflict(err) == nil {
				return true, item.DeliveryGroupID, nil
			}
			return true, item.DeliveryGroupID, err
		}
		return true, "", nil
	}
	if obs.MRState == domain.MergeTrainMRStateClosed {
		in := newObservationInput(item, obs)
		in.MRState = domain.MergeTrainMRStateClosed
		in.NextState = domain.MergeTrainStateNeedsDecision
		in.BlockReason = domain.MergeTrainReasonMRClosedUnmerged
		_, err := s.store.RecordMergeTrainObservation(ctx, item.ID, in)
		return true, "", ignoreStaleObservationConflict(err)
	}
	if !validTargetHeadForItem(item, obs.HeadRevision) {
		return true, item.DeliveryGroupID, nil
	}
	if obs.HeadRevision != item.AssembledRevision {
		in := newObservationInput(item, obs)
		in.MRState = item.MRState
		in.CIStatus = item.CIStatus
		in.CISummary = safeCISummary(item.CIStatus)
		in.NextState = domain.MergeTrainStateNeedsDecision
		in.BlockReason = domain.MergeTrainReasonMRHeadMismatch
		_, err := s.store.RecordMergeTrainObservation(ctx, item.ID, in)
		return true, item.DeliveryGroupID, ignoreStaleObservationConflict(err)
	}
	return false, "", nil
}

func (s *MergeTrainService) handleCIPassedLocked(ctx context.Context, src store.MergeTrainItemSource, obs MergeTrainMRObservation) (bool, error) {
	item := src.Item
	// Re-check capabilities first: without AtomicMergeCAS, auto-merge is fail-closed disabled.
	if !s.target.Capabilities().AtomicMergeCAS {
		if item.State == domain.MergeTrainStateAwaitingManualMerge && item.WaitReason == domain.MergeTrainReasonAtomicMergeUnsupported {
			return false, nil
		}
		in := newObservationInput(item, obs)
		in.MRState = domain.MergeTrainMRStateOpen
		in.CIStatus = domain.MergeTrainCIPassed
		in.NextState = domain.MergeTrainStateAwaitingManualMerge
		in.WaitReason = domain.MergeTrainReasonAtomicMergeUnsupported
		_, err := s.store.RecordMergeTrainObservation(ctx, item.ID, in)
		return false, ignoreStaleObservationConflict(err)
	}
	// Re-check dynamic permissions under delivery policy lock before merging!
	var deferGroup bool
	var mergeErr error
	lockErr := s.store.WithDeliveryPolicyLock(ctx, item.ProjectID, func() error {
		freshSrc, err := s.store.MergeTrainItemSource(ctx, item.ID, true)
		if err != nil {
			return err
		}
		if freshSrc.Item.Version != item.Version ||
			freshSrc.Item.CurrentRequestID != item.CurrentRequestID ||
			freshSrc.Item.ApprovalVersion != item.ApprovalVersion ||
			freshSrc.Item.QueueFrozenByItemID != "" {
			return nil
		}
		if !freshSrc.ProjectRootMatchesCurrent {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonRepoIdentityChanged)
			return ignoreStaleObservationConflict(trErr)
		}
		if !freshSrc.GroupingPolicyAllowed {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonGroupingPolicyBlocked)
			return ignoreStaleObservationConflict(trErr)
		}
		if freshSrc.ReviewRequiredNow && (!freshSrc.Item.ReviewPassed || (freshSrc.Item.EpicCheckRequired && !freshSrc.Item.EpicReviewPassed)) {
			_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonCriteriaChanged)
			return ignoreStaleObservationConflict(invErr)
		}
		if !freshSrc.EffectivePolicy.MergeTargetBranch {
			if freshSrc.Item.State == domain.MergeTrainStateAwaitingManualMerge && freshSrc.Item.WaitReason == domain.MergeTrainReasonMergePermissionMissing {
				return nil
			}
			in := newObservationInput(freshSrc.Item, obs)
			in.MRState = domain.MergeTrainMRStateOpen
			in.CIStatus = domain.MergeTrainCIPassed
			in.NextState = domain.MergeTrainStateAwaitingManualMerge
			in.WaitReason = domain.MergeTrainReasonMergePermissionMissing
			_, obsErr := s.store.RecordMergeTrainObservation(ctx, item.ID, in)
			return ignoreStaleObservationConflict(obsErr)
		}
		// Persist ci_status=passed while keeping current non-active state;
		// BeginMergeTrainIntent atomically transitions to state='merging' after
		// validating all preconditions (so a precondition rejection never strands
		// the item in state='merging').
		in := newObservationInput(freshSrc.Item, obs)
		in.MRState = domain.MergeTrainMRStateOpen
		in.CIStatus = domain.MergeTrainCIPassed
		in.NextState = freshSrc.Item.State
		in.WaitReason = freshSrc.Item.WaitReason
		updated, err := s.store.RecordMergeTrainObservation(ctx, item.ID, in)
		if err != nil {
			return ignoreStaleObservationConflict(err)
		}
		deferGroup, mergeErr = s.executeAtomicMergeLocked(ctx, updated)
		return nil
	})
	if lockErr != nil {
		return deferGroup, lockErr
	}
	return deferGroup, mergeErr
}

func (s *MergeTrainService) executeAtomicMergeLocked(ctx context.Context, item domain.MergeTrainItem) (bool, error) {
	if s.checkAdmission != nil {
		if err := s.checkAdmission(); err != nil {
			return false, err
		}
	}
	retrySeq, err := s.store.CountMergeTrainNotAppliedIntents(ctx, item.ID, item.CandidateGen, domain.MergeTrainIntentMergeMR)
	if err != nil {
		return false, err
	}
	intentKey := deriveMergeTrainIntentKey(item.ID, item.CandidateGen, domain.MergeTrainIntentMergeMR, retrySeq)
	intent, existed, err := s.store.BeginMergeTrainIntent(ctx, store.BeginMergeTrainIntentInput{
		ItemID:               item.ID,
		Action:               domain.MergeTrainIntentMergeMR,
		IntentKey:            intentKey,
		CandidateGen:         item.CandidateGen,
		ExpectedVersion:      item.Version,
		ExpectedBaseRevision: item.BaseRevision,
		ExpectedHeadRevision: item.AssembledRevision,
		ExpectedApprovalVer:  item.ApprovalVersion,
		MRID:                 item.MRID,
		MRIID:                item.MRIID,
		MRURL:                item.MRURL,
	})
	if err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "forbidden" {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateAwaitingManualMerge, domain.MergeTrainReasonMergePermissionMissing, "")
			return false, trErr
		}
		return false, ignoreStaleObservationConflict(err)
	}
	if existed {
		return false, nil
	}
	// SQLite transaction is committed and closed before target I/O!
	receipt, callErr := s.target.MergeMR(ctx, MergeTrainMergeMRRequest{
		IntentKey:            intent.IntentKey,
		ProjectID:            item.ProjectID,
		ItemID:               item.ID,
		MRID:                 item.MRID,
		MRIID:                item.MRIID,
		TargetBranch:         item.TargetBranch,
		DeliveryBranch:       item.DeliveryBranch,
		ExpectedBaseRevision: item.BaseRevision,
		ExpectedHeadRevision: item.AssembledRevision,
		ApprovalVersion:      item.ApprovalVersion,
	})
	fin := classifyMergeIntentOutcome(item, receipt, callErr)
	_, _, finErr := s.finishIntentWithRecovery(intent, fin)
	deferGroup := finErr != nil || fin.StaleReason == domain.MergeTrainReasonHeadChanged || fin.State == domain.RevisionDeliveryStateUnknown
	return deferGroup, finErr
}

func (s *MergeTrainService) finishIntentWithRecovery(intent domain.MergeTrainIntent, fin store.FinishMergeTrainIntentInput) (domain.MergeTrainItem, domain.MergeTrainIntent, error) {
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updatedItem, updatedIntent, finErr := s.store.FinishMergeTrainIntent(persistCtx, intent.ID, fin)
	if finErr == nil {
		return updatedItem, updatedIntent, nil
	}
	// Post-I/O persistence failed: attempt to fence any still-in_progress intent
	// to unknown / reconcile_required so live reconciliation can resolve it
	// without waiting for daemon restart or repeating remote writes.
	fenceCtx, fenceCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer fenceCancel()
	_ = s.store.FenceOrphanedInProgressMergeTrainIntentByID(fenceCtx, intent.ID, "intent_finish_persist_failed")
	return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, fmt.Errorf("%w: %w", errMergeTrainIntentFinishFailed, finErr)
}

func classifyMergeIntentOutcome(item domain.MergeTrainItem, receipt MergeTrainMergeReceipt, callErr error) store.FinishMergeTrainIntentInput {
	if callErr == nil && validMergedRevisionForItem(item, receipt.MergedRevision) {
		return store.FinishMergeTrainIntentInput{
			State:          domain.RevisionDeliveryStateSucceeded,
			MergedRevision: receipt.MergedRevision,
			ExternalRef:    sanitizePublicMRURL(receipt.ExternalRef),
			OutcomeSummary: "merged atomically",
		}
	}
	if callErr == nil {
		return store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateUnknown,
			UnknownReason: "invalid_merged_revision",
			BlockReason:   domain.MergeTrainReasonUnknownMergeOutcome,
		}
	}
	if errors.Is(callErr, ErrMergeTrainBaseMismatch) || errors.Is(callErr, ErrMergeTrainHeadMismatch) {
		reason := domain.MergeTrainReasonBaseDrifted
		if errors.Is(callErr, ErrMergeTrainHeadMismatch) {
			reason = domain.MergeTrainReasonHeadChanged
		}
		return store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: reason,
			NextItemState: domain.MergeTrainStateQueued,
			StaleReason:   reason,
		}
	}
	if errors.Is(callErr, ErrMergeTrainMRClosed) {
		return store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: domain.MergeTrainReasonMRClosedUnmerged,
			NextItemState: domain.MergeTrainStateNeedsDecision,
			BlockReason:   domain.MergeTrainReasonMRClosedUnmerged,
		}
	}
	var notApplied *DeliveryNotAppliedError
	if errors.As(callErr, &notApplied) {
		return store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: domain.MergeTrainReasonMergeNotApplied,
			NextItemState: domain.MergeTrainStateNeedsDecision,
			BlockReason:   domain.MergeTrainReasonMergeNotApplied,
		}
	}
	return store.FinishMergeTrainIntentInput{
		State:         domain.RevisionDeliveryStateUnknown,
		UnknownReason: classifyDeliveryUnknownReason(callErr),
		BlockReason:   domain.MergeTrainReasonUnknownMergeOutcome,
	}
}

func (s *MergeTrainService) processClaimedCandidateLocked(ctx context.Context, cand *store.ClaimedMergeTrainCandidate) error {
	src, err := s.store.MergeTrainItemSource(ctx, cand.Item.ID, s.HasExternalTarget())
	if err != nil {
		return err
	}
	member, err := buildWorktreeMemberFromSource(src)
	if err != nil {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, cand.Item.ID, cand.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonPreparationFailed)
		return errors.Join(err, trErr)
	}
	if ok, idErr := s.verifyPinnedRepoQueueIdentityLocked(ctx, src); idErr != nil {
		if isPermanentMergeTrainAssemblyError(idErr) {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, cand.Item.ID, cand.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonPreparationFailed)
			return errors.Join(idErr, trErr)
		}
		s.recordRetryableFailure(cand.Item.ID, src.ProjectRoot)
		_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, cand.Item.ID, cand.CandidateGen, domain.MergeTrainReasonRepoIdentityChanged)
		return errors.Join(idErr, invErr)
	} else if !ok {
		return nil
	}
	if err := s.reconcilePendingMergeTrainRefIntentLocked(ctx, cand.Item, src, member); err != nil {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, cand.Item.ID, cand.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonPreparationFailed)
		return errors.Join(err, trErr)
	}
	baseRev, explicitBase, err := s.resolveBaseForAssemblyLocked(ctx, src)
	if err != nil {
		if isPermanentMergeTrainAssemblyError(err) {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, cand.Item.ID, cand.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonPreparationFailed)
			return errors.Join(err, trErr)
		}
		s.recordRetryableFailure(cand.Item.ID, src.ProjectRoot)
		_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, cand.Item.ID, cand.CandidateGen, domain.MergeTrainReasonRepoIdentityChanged)
		return errors.Join(err, invErr)
	}
	var assembledItem domain.MergeTrainItem
	var conflicted bool
	asmRes, err := s.workspaces.AssembleMergeTrainCandidate(ctx, worktree.AssembleMergeTrainCandidateInput{
		ProjectRoot:              src.ProjectRoot,
		ExpectedRepoCommonDir:    src.RepoCommonDir,
		TargetBranch:             cand.Item.TargetBranch,
		DeliveryBranch:           cand.Item.DeliveryBranch,
		ExplicitBaseRevision:     explicitBase,
		ExpectedPreviousRevision: cand.Item.AssembledRevision,
		Member:                   member,
		SavePublishIntent: func(prevRev, targetRev string) error {
			return s.store.SaveMergeTrainRefIntent(ctx, store.MergeTrainRefIntent{
				ItemID: cand.Item.ID, DeliveryBranch: cand.Item.DeliveryBranch,
				Operation: store.DeliveryUnitRefIntentPublish, PreviousRevision: prevRev, TargetRevision: targetRev,
			})
		},
		ClearPublishIntent: func(_, _ string) error {
			return s.store.ClearMergeTrainRefIntent(ctx, cand.Item.ID)
		},
	}, func(res worktree.AssembleDeliveryUnitResult) error {
		if res.Outcome == domain.DeliveryUnitAssemblyOutcomeConflict {
			conflicted = true
			_, cErr := s.store.RecordMergeTrainConflict(ctx, cand.Item.ID, cand.AttemptID, cand.CandidateGen, baseRev, res.ConflictSummary)
			return cErr
		}
		var aErr error
		assembledItem, aErr = s.store.RecordMergeTrainAssembled(ctx, cand.Item.ID, cand.AttemptID, cand.CandidateGen, res.BaseRevision, src.RequestResultRev, res.AssembledRevision)
		return aErr
	})
	if err != nil {
		if ignoreStaleObservationConflict(err) == nil {
			return nil
		}
		if isPermanentMergeTrainAssemblyError(err) {
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, cand.Item.ID, cand.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonPreparationFailed)
			return errors.Join(err, trErr)
		}
		// Candidate-specific assembly failure (e.g. cherry-pick timeout): back off
		// only this item so other items in the same clone can still advance.
		s.recordRetryableFailure(cand.Item.ID, "")
		_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, cand.Item.ID, cand.CandidateGen, domain.MergeTrainReasonRepoIdentityChanged)
		return errors.Join(err, invErr)
	}
	if clearErr := s.store.ClearMergeTrainRefIntent(ctx, cand.Item.ID); clearErr != nil {
		return clearErr
	}
	if conflicted || asmRes.Outcome == domain.DeliveryUnitAssemblyOutcomeConflict {
		return nil
	}
	return s.verifyAndPublishCandidateLocked(ctx, cand, src, member, assembledItem)
}

func (s *MergeTrainService) reconcilePendingMergeTrainRefIntentLocked(
	ctx context.Context,
	item domain.MergeTrainItem,
	src store.MergeTrainItemSource,
	member worktree.DeliverySourceMember,
) error {
	refIntent, hasIntent, err := s.store.MergeTrainRefIntent(ctx, item.ID)
	if err != nil || !hasIntent {
		return err
	}
	if refIntent.Operation == store.DeliveryUnitRefIntentPublish &&
		item.AssembledRevision != "" &&
		item.AssembledRevision == refIntent.TargetRevision {
		return s.store.ClearMergeTrainRefIntent(ctx, item.ID)
	}
	if err := s.workspaces.WithProjectWorkspaceLock(ctx, src.ProjectRoot, func() error {
		return s.workspaces.ReconcileDeliveryUnitRefIntentLocked(
			ctx,
			src.ProjectRoot,
			src.RepoCommonDir,
			[]worktree.DeliverySourceMember{member},
			store.DeliveryUnitRefIntent{
				UnitID:           item.ID,
				GroupID:          item.DeliveryGroupID,
				DeliveryBranch:   refIntent.DeliveryBranch,
				Operation:        refIntent.Operation,
				PreviousRevision: refIntent.PreviousRevision,
				TargetRevision:   refIntent.TargetRevision,
				UpdatedAt:        refIntent.UpdatedAt,
			},
		)
	}); err != nil {
		return err
	}
	return s.store.ClearMergeTrainRefIntent(ctx, item.ID)
}

func isPermanentMergeTrainAssemblyError(err error) bool {
	return errors.Is(err, worktree.ErrBranchCollision) ||
		errors.Is(err, worktree.ErrBranchMismatch) ||
		errors.Is(err, worktree.ErrInvalidRepository) ||
		errors.Is(err, worktree.ErrUnsafePath) ||
		errors.Is(err, worktree.ErrUnsafeGitFilter) ||
		errors.Is(err, worktree.ErrRepositoryMismatch) ||
		errors.Is(err, worktree.ErrAncestryViolation) ||
		errors.Is(err, worktree.ErrInvalidInput) ||
		errors.Is(err, worktree.ErrWorkspaceCollision) ||
		errors.Is(err, worktree.ErrWorkspaceAmbiguous) ||
		errors.Is(err, worktree.ErrWorkspaceLost) ||
		errors.Is(err, worktree.ErrWorkspaceReplaced) ||
		errors.Is(err, worktree.ErrRevisionMismatch) ||
		errors.Is(err, worktree.ErrWorkspaceNotReady) ||
		errors.Is(err, worktree.ErrNoSubmittedWork)
}

func (s *MergeTrainService) verifyAndPublishCandidateLocked(
	ctx context.Context,
	cand *store.ClaimedMergeTrainCandidate,
	src store.MergeTrainItemSource,
	member worktree.DeliverySourceMember,
	assembledItem domain.MergeTrainItem,
) error {
	verifiedGit, err := s.workspaces.VerifyMergeTrainCandidate(
		ctx, src.ProjectRoot, src.RepoCommonDir, assembledItem.TargetBranch, assembledItem.DeliveryBranch,
		assembledItem.BaseRevision, assembledItem.AssembledRevision, member, s.target == nil,
	)
	if err != nil {
		s.recordRetryableFailure(assembledItem.ID, "")
		_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, assembledItem.ID, cand.CandidateGen, domain.MergeTrainReasonBaseDrifted)
		return errors.Join(err, invErr)
	}

	verIn, fatalErr := s.runCandidateVerifications(ctx, cand, src, assembledItem, verifiedGit)
	if fatalErr != nil {
		return fatalErr
	}
	if s.afterChecksHook != nil {
		s.afterChecksHook(assembledItem.ID, cand.CandidateGen)
	}
	if s.checkAdmission != nil {
		if err := s.checkAdmission(); err != nil {
			return err
		}
	}
	// Re-check local delivery branch AND live target head AFTER verification:
	// - If artel/mr/<id> definitively moved/missing, fail closed immediately.
	// - If staging branch read hits a transient Git timeout while tick context is
	//   active, preserve completed checks/review and defer publication until conclusive.
	// - If target head confirmedly moved away from BaseRevision, invalidate immediately.
	// - If remote target head read is inconclusive (transient/blank/invalid), persist
	//   completed checks/review so spent review rounds are not discarded, then defer
	//   publication until a fresh target read succeeds.
	stagingCheckInconclusive, handled, stageErr := s.checkPostVerifyStagingBranchLocked(ctx, src, cand.CandidateGen, assembledItem)
	if handled || stageErr != nil {
		return stageErr
	}
	targetFreshnessInconclusive, targetHandled, targetErr := s.checkPostVerifyTargetHeadLocked(ctx, src, cand.CandidateGen, assembledItem)
	if targetHandled || targetErr != nil {
		return targetErr
	}
	if s.checkAdmission != nil {
		if err := s.checkAdmission(); err != nil {
			return err
		}
	}

	updated, err := s.store.RecordMergeTrainVerification(ctx, assembledItem.ID, verIn)
	if err != nil {
		return ignoreStaleObservationConflict(err)
	}
	if updated.State != domain.MergeTrainStatePublishing {
		s.finalizeNonPublishingBackoff(assembledItem.ID, src.ProjectRoot, targetFreshnessInconclusive, stagingCheckInconclusive)
		return nil
	}
	if targetFreshnessInconclusive || stagingCheckInconclusive {
		freshSrc, srcErr := s.store.MergeTrainItemSource(ctx, updated.ID, true)
		if srcErr != nil {
			return s.recoverStrandedPublishingLocked(ctx, updated.ID, updated.CandidateGen, domain.MergeTrainReasonPublishPermissionMissing, srcErr)
		}
		return s.deferPublishOnTargetReadErrorLocked(ctx, freshSrc)
	}
	s.clearRetryBackoff(assembledItem.ID, src.ProjectRoot)
	freshSrc, err := s.store.MergeTrainItemSource(ctx, updated.ID, true)
	if err != nil {
		return s.recoverStrandedPublishingLocked(ctx, updated.ID, updated.CandidateGen, domain.MergeTrainReasonPublishPermissionMissing, err)
	}
	_, pubErr := s.publishAndUpsertMRLocked(ctx, freshSrc, nil)
	return pubErr
}

func (s *MergeTrainService) finalizeNonPublishingBackoff(itemID, projectRoot string, targetInconclusive, stagingInconclusive bool) {
	if !targetInconclusive && !stagingInconclusive {
		s.clearRetryBackoff(itemID, projectRoot)
		return
	}
	cloneRoot := ""
	if targetInconclusive {
		cloneRoot = s.targetReadBackoffCloneRoot(projectRoot)
	}
	s.recordRetryableFailure(itemID, cloneRoot)
}

func (s *MergeTrainService) checkPostVerifyTargetHeadLocked(
	ctx context.Context,
	src store.MergeTrainItemSource,
	candidateGen int64,
	assembledItem domain.MergeTrainItem,
) (inconclusive, handled bool, err error) {
	liveHead, headErr := s.readLiveTargetHead(ctx, src)
	if headErr != nil {
		if ctx.Err() != nil {
			return false, true, ctx.Err()
		}
		if s.target == nil && isPermanentMergeTrainAssemblyError(headErr) {
			s.recordRetryableFailure(assembledItem.ID, src.ProjectRoot)
			_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, assembledItem.ID, candidateGen, domain.MergeTrainReasonRepoIdentityChanged)
			return false, true, errors.Join(headErr, invErr)
		}
		return true, false, nil
	}
	if liveHead != assembledItem.BaseRevision {
		_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, assembledItem.ID, candidateGen, domain.MergeTrainReasonBaseDrifted)
		return false, true, invErr
	}
	return false, false, nil
}

func (s *MergeTrainService) checkPostVerifyStagingBranchLocked(
	ctx context.Context,
	src store.MergeTrainItemSource,
	candidateGen int64,
	assembledItem domain.MergeTrainItem,
) (inconclusive, handled bool, err error) {
	liveDelivery, delErr := s.workspaces.ReadMergeTrainTargetHead(ctx, src.ProjectRoot, src.RepoCommonDir, assembledItem.DeliveryBranch)
	if delErr != nil {
		if isPermanentMergeTrainAssemblyError(delErr) {
			_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, assembledItem.ID, candidateGen, domain.MergeTrainReasonHeadChanged)
			_, trErr := s.store.TransitionMergeTrainWaiting(ctx, assembledItem.ID, candidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonHeadChanged)
			return false, true, errors.Join(delErr, invErr, trErr)
		}
		if ctx.Err() != nil {
			return false, true, ctx.Err()
		}
		return true, false, nil
	}
	if liveDelivery != assembledItem.AssembledRevision {
		_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, assembledItem.ID, candidateGen, domain.MergeTrainReasonHeadChanged)
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, assembledItem.ID, candidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonHeadChanged)
		return false, true, errors.Join(invErr, trErr)
	}
	return false, false, nil
}

func (s *MergeTrainService) isFatalVerificationError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, acp.ErrCleanupPending) {
		return err
	}
	if s.checkAdmission != nil {
		if admErr := s.checkAdmission(); admErr != nil {
			return admErr
		}
	}
	return nil
}

func (s *MergeTrainService) runCandidateVerifications(
	ctx context.Context,
	cand *store.ClaimedMergeTrainCandidate,
	src store.MergeTrainItemSource,
	item domain.MergeTrainItem,
	verifiedGit worktree.VerifiedDeliveryUnitGit,
) (store.RecordMergeTrainVerificationInput, error) {
	verIn := store.RecordMergeTrainVerificationInput{
		CandidateGen: cand.CandidateGen,
		AttemptID:    cand.AttemptID,
		HasTarget:    s.HasExternalTarget(),
	}
	if !s.hasCheckRunnerForProject(item.ProjectID) {
		verIn.ChecksPassed = false
		verIn.ChecksSummary = "trusted delivery_checks runner is not configured for project"
		verIn.BlockReason = domain.MergeTrainReasonCheckUnavailable
		return verIn, nil
	}
	if item.ReviewRequired && s.reviewRunner == nil {
		verIn.ChecksPassed = false
		verIn.ChecksSummary = "mandatory revmux review runner is unavailable"
		verIn.BlockReason = domain.MergeTrainReasonReviewUnavailable
		return verIn, nil
	}
	if ok, err := s.runDefaultCheckInFreshCheckout(ctx, item, verifiedGit, &verIn); err != nil || !ok {
		return verIn, err
	}
	if item.ReviewRequired {
		if ok, err := s.runTaskReviewInFreshCheckout(ctx, cand, src, item, verifiedGit, &verIn); err != nil || !ok {
			return verIn, err
		}
	}
	if cand.IsFinalPlanCandidate {
		if err := s.runFinalPlanVerificationInFreshCheckouts(ctx, cand, src, item, verifiedGit, &verIn); err != nil {
			return verIn, err
		}
	}
	return verIn, nil
}

func buildVerifyRequest(item domain.MergeTrainItem, projectRoot, workdir string) DeliveryUnitVerifyRequest {
	return DeliveryUnitVerifyRequest{
		ProjectID:         item.ProjectID,
		ProjectRoot:       projectRoot,
		GroupID:           item.DeliveryGroupID,
		UnitID:            item.ID,
		UnitKey:           item.ID,
		TargetBranch:      item.TargetBranch,
		DeliveryBranch:    item.DeliveryBranch,
		BaseRevision:      item.BaseRevision,
		AssembledRevision: item.AssembledRevision,
		Workdir:           workdir,
		ReviewRequired:    item.ReviewRequired,
		MemberRequestIDs:  []string{item.CurrentRequestID},
	}
}

func (s *MergeTrainService) runDefaultCheckInFreshCheckout(
	ctx context.Context,
	item domain.MergeTrainItem,
	verifiedGit worktree.VerifiedDeliveryUnitGit,
	verIn *store.RecordMergeTrainVerificationInput,
) (bool, error) {
	err := s.workspaces.WithDeliveryUnitCheckout(ctx, verifiedGit, func(workdir string) error {
		req := buildVerifyRequest(item, verifiedGit.ProjectRoot, workdir)
		t0 := time.Now()
		chkOut, chkErr := s.checkRunner.RunChecks(ctx, req)
		verIn.ChecksMS = time.Since(t0).Milliseconds()
		if fatalErr := s.isFatalVerificationError(chkErr); fatalErr != nil {
			return fatalErr
		}
		if chkErr != nil {
			verIn.ChecksPassed = false
			verIn.ChecksSummary = sanitizeVerificationSummary(chkErr.Error(), false)
			verIn.BlockReason = domain.MergeTrainReasonCheckFailed
			return nil
		}
		verIn.ChecksPassed = chkOut.Passed
		verIn.ChecksSummary = sanitizeVerificationSummary(chkOut.Summary, chkOut.Passed)
		if !chkOut.Passed {
			verIn.BlockReason = domain.MergeTrainReasonCheckFailed
		}
		return nil
	})
	if fatalErr := s.isFatalVerificationError(err); fatalErr != nil {
		return false, fatalErr
	}
	if err != nil {
		verIn.ChecksPassed = false
		verIn.ChecksSummary = "failed to prepare isolated verification checkout"
		verIn.BlockReason = domain.MergeTrainReasonCheckFailed
		return false, nil
	}
	return verIn.ChecksPassed, nil
}

func (s *MergeTrainService) runTaskReviewInFreshCheckout(
	ctx context.Context,
	cand *store.ClaimedMergeTrainCandidate,
	src store.MergeTrainItemSource,
	item domain.MergeTrainItem,
	verifiedGit worktree.VerifiedDeliveryUnitGit,
	verIn *store.RecordMergeTrainVerificationInput,
) (bool, error) {
	err := s.workspaces.WithDeliveryUnitCheckout(ctx, verifiedGit, func(workdir string) error {
		return s.runTaskReviewStep(ctx, cand, src, item, workdir, verifiedGit.ProjectRoot, verIn)
	})
	if fatalErr := s.isFatalVerificationError(err); fatalErr != nil {
		return false, fatalErr
	}
	if err != nil {
		verIn.ReviewRan = true
		verIn.ReviewPassed = false
		verIn.BlockReason = domain.MergeTrainReasonReviewFailed
		return false, nil
	}
	return verIn.ReviewPassed, nil
}

func (s *MergeTrainService) runTaskReviewStep(
	ctx context.Context,
	cand *store.ClaimedMergeTrainCandidate,
	src store.MergeTrainItemSource,
	item domain.MergeTrainItem,
	workdir, projectRoot string,
	verIn *store.RecordMergeTrainVerificationInput,
) error {
	verIn.ReviewRan = true
	focusInteraction := cand.IsFinalPlanCandidate && item.DeliveryGroupID == ""
	var planCtx *store.MergeTrainPlanReviewContext
	if pCtx, err := s.store.MergeTrainPlanReviewContext(ctx, item.ID); err == nil {
		planCtx = &pCtx
	} else if focusInteraction {
		verIn.ReviewPassed = false
		verIn.BlockReason = domain.MergeTrainReasonReviewFailed
		return nil
	}
	t0 := time.Now()
	revOut, revErr := s.reviewRunner.RunMergeTrainReview(ctx, MergeTrainReviewRequest{
		ProjectID: item.ProjectID, ProjectRoot: projectRoot, RepoCommonDir: src.RepoCommonDir, ItemID: item.ID,
		RequestID: item.CurrentRequestID, DeliveryGroupID: item.DeliveryGroupID,
		TargetBranch: item.TargetBranch, DeliveryBranch: item.DeliveryBranch,
		BaseRevision: item.BaseRevision, AssembledRevision: item.AssembledRevision,
		Workdir: workdir, AttemptID: cand.AttemptID, CandidateGen: cand.CandidateGen, AttemptNumber: cand.AttemptNumber,
		HasPriorReview:   cand.HasPriorReview,
		FocusInteraction: focusInteraction,
		PlanContext:      planCtx,
	})
	verIn.ReviewMS += time.Since(t0).Milliseconds()
	if fatalErr := s.isFatalVerificationError(revErr); fatalErr != nil {
		return fatalErr
	}
	if revErr != nil {
		verIn.ReviewPassed = false
		verIn.BlockReason = domain.MergeTrainReasonReviewFailed
		return nil
	}
	verIn.ReviewPassed = revOut.Passed && sanitizeDeliveryRef(revOut.ReviewRef) != ""
	verIn.ReviewRef = sanitizeDeliveryRef(revOut.ReviewRef)
	if !verIn.ReviewPassed {
		verIn.BlockReason = domain.MergeTrainReasonReviewFailed
	}
	return nil
}

func (s *MergeTrainService) runFinalPlanVerificationInFreshCheckouts(
	ctx context.Context,
	cand *store.ClaimedMergeTrainCandidate,
	src store.MergeTrainItemSource,
	item domain.MergeTrainItem,
	verifiedGit worktree.VerifiedDeliveryUnitGit,
	verIn *store.RecordMergeTrainVerificationInput,
) error {
	if item.PlanFinalCheckProfile != "" {
		if err := s.runFinalPlanNamedCheck(ctx, item, verifiedGit, verIn); err != nil || !verIn.EpicCheckPassed {
			return err
		}
	}
	if item.ReviewRequired {
		return s.runFinalPlanInteractionReview(ctx, cand, src, item, verifiedGit, verIn)
	}
	return nil
}

func (s *MergeTrainService) runFinalPlanNamedCheck(
	ctx context.Context,
	item domain.MergeTrainItem,
	verifiedGit worktree.VerifiedDeliveryUnitGit,
	verIn *store.RecordMergeTrainVerificationInput,
) error {
	verIn.EpicCheckRan = true
	named, ok := s.checkRunner.(namedDeliveryUnitCheckRunner)
	if !ok {
		verIn.EpicCheckPassed = false
		verIn.EpicCheckSummary = "named cross-task plan check runner unavailable"
		verIn.BlockReason = domain.MergeTrainReasonEpicCheckFailed
		return nil
	}
	err := s.workspaces.WithDeliveryUnitCheckout(ctx, verifiedGit, func(workdir string) error {
		req := buildVerifyRequest(item, verifiedGit.ProjectRoot, workdir)
		t0 := time.Now()
		out, chkErr := named.RunNamedCheck(ctx, req, item.PlanFinalCheckProfile)
		verIn.ChecksMS += time.Since(t0).Milliseconds()
		if fatalErr := s.isFatalVerificationError(chkErr); fatalErr != nil {
			return fatalErr
		}
		if chkErr != nil {
			verIn.EpicCheckPassed = false
			verIn.EpicCheckSummary = sanitizeVerificationSummary(chkErr.Error(), false)
			verIn.BlockReason = domain.MergeTrainReasonEpicCheckFailed
			return nil
		}
		verIn.EpicCheckPassed = out.Passed
		verIn.EpicCheckSummary = sanitizeVerificationSummary(out.Summary, out.Passed)
		if !out.Passed {
			verIn.BlockReason = domain.MergeTrainReasonEpicCheckFailed
		}
		return nil
	})
	if fatalErr := s.isFatalVerificationError(err); fatalErr != nil {
		return fatalErr
	}
	if err != nil {
		verIn.EpicCheckPassed = false
		verIn.EpicCheckSummary = "failed to prepare isolated final plan check checkout"
		verIn.BlockReason = domain.MergeTrainReasonEpicCheckFailed
	}
	return nil
}

func (s *MergeTrainService) runFinalPlanInteractionReview(
	ctx context.Context,
	cand *store.ClaimedMergeTrainCandidate,
	src store.MergeTrainItemSource,
	item domain.MergeTrainItem,
	verifiedGit worktree.VerifiedDeliveryUnitGit,
	verIn *store.RecordMergeTrainVerificationInput,
) error {
	verIn.EpicReviewRan = true
	// For a single-task plan without a group, the single interaction-focused
	// revmux above already satisfies the condition per task-merge-train.md.
	if item.DeliveryGroupID == "" {
		verIn.EpicReviewPassed = verIn.ReviewPassed
		verIn.EpicReviewRef = verIn.ReviewRef
		return nil
	}
	planCtx, ctxErr := s.store.MergeTrainPlanReviewContext(ctx, item.ID)
	if ctxErr != nil || strings.TrimSpace(planCtx.PlanGoal) == "" {
		verIn.EpicReviewPassed = false
		verIn.BlockReason = domain.MergeTrainReasonEpicReviewFailed
		return nil
	}
	err := s.workspaces.WithDeliveryUnitCheckout(ctx, verifiedGit, func(workdir string) error {
		t0 := time.Now()
		revOut, revErr := s.reviewRunner.RunMergeTrainReview(ctx, MergeTrainReviewRequest{
			ProjectID: item.ProjectID, ProjectRoot: verifiedGit.ProjectRoot, RepoCommonDir: src.RepoCommonDir, ItemID: item.ID,
			RequestID: item.CurrentRequestID, DeliveryGroupID: item.DeliveryGroupID,
			TargetBranch: item.TargetBranch, DeliveryBranch: item.DeliveryBranch,
			BaseRevision: item.BaseRevision, AssembledRevision: item.AssembledRevision,
			Workdir: workdir, AttemptID: cand.AttemptID, CandidateGen: cand.CandidateGen, AttemptNumber: cand.AttemptNumber,
			FocusInteraction: true,
			PlanContext:      &planCtx,
		})
		verIn.ReviewMS += time.Since(t0).Milliseconds()
		if fatalErr := s.isFatalVerificationError(revErr); fatalErr != nil {
			return fatalErr
		}
		if revErr != nil || !revOut.Passed || sanitizeDeliveryRef(revOut.ReviewRef) == "" {
			verIn.EpicReviewPassed = false
			verIn.BlockReason = domain.MergeTrainReasonEpicReviewFailed
			return nil
		}
		verIn.EpicReviewPassed = true
		verIn.EpicReviewRef = sanitizeDeliveryRef(revOut.ReviewRef)
		return nil
	})
	if fatalErr := s.isFatalVerificationError(err); fatalErr != nil {
		return fatalErr
	}
	if err != nil {
		verIn.EpicReviewPassed = false
		verIn.BlockReason = domain.MergeTrainReasonEpicReviewFailed
	}
	return nil
}

func (s *MergeTrainService) validateFreshPublishPreconditionsLocked(ctx context.Context, fresh store.MergeTrainItemSource, lockedRoot string) (bool, error) {
	item := fresh.Item
	if item.State != domain.MergeTrainStatePublishing && item.State != domain.MergeTrainStateAwaitingManualMerge {
		return false, nil
	}
	if item.QueueFrozenByItemID != "" {
		return false, nil
	}
	if !fresh.ProjectRootMatchesCurrent {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonRepoIdentityChanged)
		return false, ignoreStaleObservationConflict(trErr)
	}
	if ok, idErr := s.verifyPinnedRepoQueueIdentityWithLockState(ctx, fresh, lockedRoot != "" && fresh.ProjectRoot == lockedRoot); idErr != nil {
		return false, idErr
	} else if !ok {
		return false, nil
	}
	if !fresh.GroupingPolicyAllowed {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonGroupingPolicyBlocked)
		return false, ignoreStaleObservationConflict(trErr)
	}
	if fresh.ReviewRequiredNow && (!item.ReviewPassed || (item.EpicCheckRequired && !item.EpicReviewPassed)) {
		_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonCriteriaChanged)
		return false, ignoreStaleObservationConflict(invErr)
	}
	if !fresh.EffectivePolicy.PublishBranch && !fresh.CurrentCandidateBranchPublished {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateAwaitingManualMerge, domain.MergeTrainReasonPublishPermissionMissing, "")
		return false, ignoreStaleObservationConflict(trErr)
	}
	if s.target != nil {
		liveBase, baseErr := s.readLiveTargetHead(ctx, fresh)
		if baseErr != nil {
			return false, s.deferPublishOnTargetReadErrorLocked(ctx, fresh)
		}
		if liveBase != item.BaseRevision {
			_, invErr := s.store.InvalidateMergeTrainCandidate(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonBaseDrifted)
			return false, ignoreStaleObservationConflict(invErr)
		}
	}
	return true, nil
}

func (s *MergeTrainService) deferPublishOnTargetReadErrorLocked(ctx context.Context, fresh store.MergeTrainItemSource) error {
	item := fresh.Item
	if item.State == domain.MergeTrainStateAwaitingManualMerge {
		return nil
	}
	waitReason := domain.MergeTrainReasonPublishPermissionMissing
	if fresh.CurrentCandidateBranchPublished {
		waitReason = domain.MergeTrainReasonCreateMRPermissionMiss
	}
	s.recordRetryableFailure(item.ID, "")
	_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateAwaitingManualMerge, waitReason, "")
	return ignoreStaleObservationConflict(trErr)
}

func (s *MergeTrainService) publishAndUpsertMRLocked(ctx context.Context, src store.MergeTrainItemSource, deferredGroupCauses map[string][]string) (bool, error) {
	item := src.Item
	var deferGroup bool
	var stepErr error
	// Follow the canonical lock order shared with delivery-group preparation and
	// verification: workspace lock -> delivery policy lock.
	runUnderPolicy := func() error {
		return s.store.WithDeliveryPolicyLock(ctx, item.ProjectID, func() error {
			fresh, err := s.store.MergeTrainItemSource(ctx, item.ID, true)
			if err != nil {
				return err
			}
			okPre, preCheckErr := s.validateFreshPublishPreconditionsLocked(ctx, fresh, src.ProjectRoot)
			if preCheckErr != nil || !okPre {
				return preCheckErr
			}
			canPublish, preDefer, preErr := s.checkExistingMRBeforePublishLocked(ctx, fresh)
			if preDefer {
				deferGroup = true
			}
			if preErr != nil {
				return preErr
			}
			if !canPublish {
				return nil
			}
			pubItem := fresh.Item
			if !fresh.CurrentCandidateBranchPublished {
				var ok bool
				var pubErr error
				pubItem, ok, pubErr = s.executePublishBranchLocked(ctx, fresh, deferredGroupCauses)
				if pubErr != nil {
					stepErr = s.recoverStrandedPublishingLocked(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonPublishPermissionMissing, pubErr)
					return nil
				}
				if !ok {
					return nil
				}
			}
			if !fresh.EffectivePolicy.CreatePullRequest {
				_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateAwaitingManualMerge, domain.MergeTrainReasonCreateMRPermissionMiss, "")
				return ignoreStaleObservationConflict(trErr)
			}
			if upErr := s.executeUpsertMRLocked(ctx, pubItem, deferredGroupCauses); upErr != nil {
				stepErr = s.recoverStrandedPublishingLocked(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonCreateMRPermissionMiss, upErr)
			}
			return nil
		})
	}
	var lockErr error
	if src.ProjectRoot != "" {
		lockErr = s.workspaces.WithProjectWorkspaceLock(ctx, src.ProjectRoot, runUnderPolicy)
	} else {
		lockErr = runUnderPolicy()
	}
	if lockErr != nil {
		return deferGroup, s.recoverStrandedPublishingLocked(ctx, item.ID, item.CandidateGen, domain.MergeTrainReasonPublishPermissionMissing, lockErr)
	}
	return deferGroup, stepErr
}

func prePublishMRHeadMatches(item domain.MergeTrainItem, lastPublishedHead string, obs MergeTrainMRObservation) bool {
	return item.MRHeadRevision == "" ||
		obs.HeadRevision == item.MRHeadRevision ||
		obs.HeadRevision == item.AssembledRevision ||
		(lastPublishedHead != "" && obs.HeadRevision == lastPublishedHead)
}

func classifyPrePublishInconclusive(rawObs, obs MergeTrainMRObservation) (string, bool) {
	if !rawObs.Exists {
		if !unambiguousMRAbsence(rawObs) {
			return "inconclusive MR absence with extra metadata", true
		}
		return "", false
	}
	if strings.TrimSpace(obs.MRID) == "" {
		return "MR ID omitted by recipient", true
	}
	if obs.MRState == domain.MergeTrainMRStateNone {
		return "indeterminate MR state", true
	}
	if obs.MRState != domain.MergeTrainMRStateMerged && strings.TrimSpace(obs.MergedRevision) != "" {
		return "contradictory non-merged MR with merged_revision", true
	}
	return "", false
}

func (s *MergeTrainService) deferPrePublishInconclusiveLocked(ctx context.Context, src store.MergeTrainItemSource) error {
	if src.Item.State == domain.MergeTrainStateAwaitingManualMerge {
		return store.ErrMergeTrainPublishDeferred
	}
	if trErr := s.deferPublishOnTargetReadErrorLocked(ctx, src); trErr != nil {
		return trErr
	}
	return nil
}

func (s *MergeTrainService) checkExistingMRBeforePublishLocked(ctx context.Context, src store.MergeTrainItemSource) (bool, bool, error) {
	item := src.Item
	if item.MRID == "" {
		return true, false, nil
	}
	rawObs, err := s.target.InspectMR(ctx, MergeTrainInspectMRRequest{
		ProjectID:      item.ProjectID,
		ItemID:         item.ID,
		MRKey:          item.ID,
		MRID:           item.MRID,
		TargetBranch:   item.TargetBranch,
		DeliveryBranch: item.DeliveryBranch,
	})
	if err != nil {
		return false, true, s.deferPrePublishInconclusiveLocked(ctx, src)
	}
	obs := normalizeMRObservation(rawObs)
	if _, inconclusive := classifyPrePublishInconclusive(rawObs, obs); inconclusive {
		return false, true, s.deferPrePublishInconclusiveLocked(ctx, src)
	}
	if !obs.Exists {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRHeadMismatch)
		return false, true, ignoreStaleObservationConflict(trErr)
	}
	if !mrObservationIdentityMatches(item, "", "", "", obs) {
		return false, true, s.deferPrePublishInconclusiveLocked(ctx, src)
	}
	if obs.MRState == domain.MergeTrainMRStateMerged {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRAlreadyMerged)
		return false, false, ignoreStaleObservationConflict(trErr)
	}
	if obs.MRState == domain.MergeTrainMRStateClosed && item.StaleReason != domain.MergeTrainReasonMRReopened {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRClosedUnmerged)
		return false, false, ignoreStaleObservationConflict(trErr)
	}
	allowedState := isAllowedRetainedMRState(item, obs.MRState)
	if allowedState && !validTargetHeadForItem(item, obs.HeadRevision) {
		return false, true, s.deferPrePublishInconclusiveLocked(ctx, src)
	}
	if !allowedState || !prePublishMRHeadMatches(item, src.LastPublishedHeadRevision, obs) {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, item.ID, item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonMRHeadMismatch)
		return false, true, ignoreStaleObservationConflict(trErr)
	}
	return true, false, nil
}

// recoverStrandedPublishingLocked ensures an item never remains stranded in
// state='publishing' when publication setup or BeginMergeTrainIntent fails,
// while checking SQLite atomically so a candidate with a succeeded
// publish_branch receipt is preserved in awaiting_manual_merge instead of requeued.
func (s *MergeTrainService) recoverStrandedPublishingLocked(ctx context.Context, itemID string, candidateGen int64, permReason string, origErr error) error {
	if errors.Is(origErr, store.ErrMergeTrainPublishDeferred) {
		return nil
	}
	if errors.Is(origErr, errMergeTrainIntentFinishFailed) {
		return origErr
	}
	var dErr *domain.Error
	if errors.As(origErr, &dErr) && dErr.Code == "forbidden" {
		trErr := s.store.RecoverStrandedPublishingMergeTrainItem(ctx, itemID, candidateGen, permReason)
		return ignoreStaleObservationConflict(trErr)
	}
	if isPermanentMergeTrainAssemblyError(origErr) {
		_, trErr := s.store.TransitionMergeTrainWaiting(ctx, itemID, candidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonPreparationFailed)
		if trErr != nil && ignoreStaleObservationConflict(trErr) != nil {
			return errors.Join(origErr, trErr)
		}
		return origErr
	}
	// Atomically check receipt status in SQLite before transitioning:
	// published candidates move to awaiting_manual_merge/create_mr_permission_missing,
	// unpublished publishing items requeue, and already-waiting items stay untouched.
	// If SQLite cannot be read, leave the item for receipt-aware queue recovery.
	s.recordRetryableFailure(itemID, "")
	if trErr := s.store.RecoverStrandedPublishingMergeTrainItem(ctx, itemID, candidateGen, ""); trErr != nil {
		if ignoreStaleObservationConflict(trErr) != nil {
			return errors.Join(origErr, trErr)
		}
	}
	return origErr
}

func (s *MergeTrainService) executePublishBranchLocked(ctx context.Context, src store.MergeTrainItemSource, deferredGroupCauses map[string][]string) (domain.MergeTrainItem, bool, error) {
	if s.checkAdmission != nil {
		if err := s.checkAdmission(); err != nil {
			return domain.MergeTrainItem{}, false, err
		}
	}
	item := src.Item
	retrySeq, err := s.store.CountMergeTrainNotAppliedIntents(ctx, item.ID, item.CandidateGen, domain.MergeTrainIntentPublishBranch)
	if err != nil {
		return domain.MergeTrainItem{}, false, err
	}
	intentKey := deriveMergeTrainIntentKey(item.ID, item.CandidateGen, domain.MergeTrainIntentPublishBranch, retrySeq)
	intent, existed, err := s.store.BeginMergeTrainIntent(ctx, store.BeginMergeTrainIntentInput{
		ItemID: item.ID, Action: domain.MergeTrainIntentPublishBranch, IntentKey: intentKey,
		CandidateGen: item.CandidateGen, ExpectedVersion: item.Version,
		ExpectedBaseRevision: item.BaseRevision, ExpectedHeadRevision: item.AssembledRevision,
		ExpectedApprovalVer: item.ApprovalVersion,
		DeferredGroupCauses: deferredGroupCauses,
		BackedOffItemIDs:    s.activeBackoffSkips().BackedOffItemIDs,
	})
	if err != nil {
		return domain.MergeTrainItem{}, false, err
	}
	if existed {
		stillEligible := item.State == domain.MergeTrainStatePublishing || item.State == domain.MergeTrainStateAwaitingManualMerge
		return item, intent.State == domain.RevisionDeliveryStateSucceeded && stillEligible, nil
	}
	receipt, callErr := s.target.PublishBranch(ctx, MergeTrainPublishBranchRequest{
		IntentKey: intent.IntentKey, ProjectID: item.ProjectID, ProjectRoot: src.ProjectRoot,
		ItemID: item.ID, ExistingMRID: item.MRID, AllowReopen: item.StaleReason == domain.MergeTrainReasonMRReopened,
		TargetBranch: item.TargetBranch, DeliveryBranch: item.DeliveryBranch,
		ExpectedBaseRevision: item.BaseRevision, ExpectedHeadRevision: item.AssembledRevision,
	})
	fin := classifyPublishOutcome(item.AssembledRevision, receipt, callErr)
	updatedItem, updatedIntent, finErr := s.finishIntentWithRecovery(intent, fin)
	if finErr != nil {
		return domain.MergeTrainItem{}, false, finErr
	}
	return updatedItem, updatedIntent.State == domain.RevisionDeliveryStateSucceeded && updatedItem.State == domain.MergeTrainStatePublishing, nil
}

func classifyPublishOutcome(expectedHead string, receipt MergeTrainPublishBranchReceipt, callErr error) store.FinishMergeTrainIntentInput {
	if callErr == nil {
		if receipt.HeadRevision == "" || receipt.HeadRevision != expectedHead {
			return store.FinishMergeTrainIntentInput{
				State:         domain.RevisionDeliveryStateUnknown,
				UnknownReason: "publish_head_mismatch",
				BlockReason:   domain.MergeTrainReasonUnknownPublishOutcome,
			}
		}
		return store.FinishMergeTrainIntentInput{
			State:          domain.RevisionDeliveryStateSucceeded,
			ExternalRef:    sanitizeDeliveryRef(receipt.ExternalRef),
			OutcomeSummary: "branch published",
			NextItemState:  domain.MergeTrainStatePublishing,
		}
	}
	if errors.Is(callErr, ErrMergeTrainMRClosed) {
		return store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: domain.MergeTrainReasonMRClosedUnmerged,
			NextItemState: domain.MergeTrainStateNeedsDecision,
			BlockReason:   domain.MergeTrainReasonMRClosedUnmerged,
		}
	}
	var notApplied *DeliveryNotAppliedError
	if errors.As(callErr, &notApplied) {
		return store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: domain.MergeTrainReasonPublishNotApplied,
			NextItemState: domain.MergeTrainStateNeedsDecision,
			BlockReason:   domain.MergeTrainReasonPublishNotApplied,
		}
	}
	return store.FinishMergeTrainIntentInput{
		State:         domain.RevisionDeliveryStateUnknown,
		UnknownReason: classifyDeliveryUnknownReason(callErr),
		BlockReason:   domain.MergeTrainReasonUnknownPublishOutcome,
	}
}

func (s *MergeTrainService) executeUpsertMRLocked(ctx context.Context, item domain.MergeTrainItem, deferredGroupCauses map[string][]string) error {
	if s.checkAdmission != nil {
		if err := s.checkAdmission(); err != nil {
			return err
		}
	}
	retrySeq, err := s.store.CountMergeTrainNotAppliedIntents(ctx, item.ID, item.CandidateGen, domain.MergeTrainIntentUpsertMR)
	if err != nil {
		return err
	}
	intentKey := deriveMergeTrainIntentKey(item.ID, item.CandidateGen, domain.MergeTrainIntentUpsertMR, retrySeq)
	intent, existed, err := s.store.BeginMergeTrainIntent(ctx, store.BeginMergeTrainIntentInput{
		ItemID: item.ID, Action: domain.MergeTrainIntentUpsertMR, IntentKey: intentKey,
		CandidateGen: item.CandidateGen, ExpectedVersion: item.Version,
		ExpectedBaseRevision: item.BaseRevision, ExpectedHeadRevision: item.AssembledRevision,
		ExpectedApprovalVer: item.ApprovalVersion, MRID: item.MRID, MRIID: item.MRIID, MRURL: item.MRURL,
		DeferredGroupCauses: deferredGroupCauses,
		BackedOffItemIDs:    s.activeBackoffSkips().BackedOffItemIDs,
	})
	if err != nil {
		return err
	}
	if existed {
		return nil
	}
	receipt, callErr := s.target.UpsertMR(ctx, MergeTrainUpsertMRRequest{
		IntentKey: intent.IntentKey, MRKey: item.ID, ExistingMRID: item.MRID,
		ProjectID: item.ProjectID, ItemID: item.ID, RequestID: item.CurrentRequestID,
		DeliveryGroupID: item.DeliveryGroupID, TargetBranch: item.TargetBranch, DeliveryBranch: item.DeliveryBranch,
		ExpectedBaseRevision: item.BaseRevision, ExpectedHeadRevision: item.AssembledRevision,
		CandidateGen: item.CandidateGen, ApprovalVersion: item.ApprovalVersion,
		AllowReopen: item.StaleReason == domain.MergeTrainReasonMRReopened,
	})
	fin := classifyUpsertMROutcome(item, receipt, callErr)
	_, _, finErr := s.finishIntentWithRecovery(intent, fin)
	return finErr
}

func upsertReceiptMatchesPinnedIdentity(item domain.MergeTrainItem, cleanID, rawIID, cleanIID, rawURL, cleanURL string) bool {
	if item.MRID != "" && cleanID != item.MRID {
		return false
	}
	if item.MRIID != "" && strings.TrimSpace(rawIID) != "" && cleanIID != item.MRIID {
		return false
	}
	knownURL := sanitizePublicMRURL(item.MRURL)
	if knownURL != "" && strings.TrimSpace(rawURL) != "" && cleanURL != knownURL {
		return false
	}
	return true
}

func classifyUpsertMROutcome(item domain.MergeTrainItem, receipt MergeTrainMRReceipt, callErr error) store.FinishMergeTrainIntentInput {
	cleanID := sanitizeDeliveryRef(receipt.MRID)
	if callErr == nil && cleanID != "" {
		cleanIID := sanitizeDeliveryRef(receipt.MRIID)
		okIID := strings.TrimSpace(receipt.MRIID) == "" || cleanIID != ""
		cleanURL, okURL := domain.CanonicalPublicMRURL(receipt.MRURL)
		if !okIID || !okURL || !upsertReceiptMatchesPinnedIdentity(item, cleanID, receipt.MRIID, cleanIID, receipt.MRURL, cleanURL) {
			return store.FinishMergeTrainIntentInput{
				State:         domain.RevisionDeliveryStateUnknown,
				UnknownReason: "mr_identity_mismatch",
				BlockReason:   domain.MergeTrainReasonUnknownMROutcome,
			}
		}
		return store.FinishMergeTrainIntentInput{
			State:          domain.RevisionDeliveryStateSucceeded,
			MRID:           cleanID,
			MRIID:          cleanIID,
			MRURL:          cleanURL,
			ExternalRef:    cleanURL,
			OutcomeSummary: "mr upserted",
			NextItemState:  domain.MergeTrainStateMROpenCIPending,
			WaitReason:     domain.MergeTrainReasonCIPending,
		}
	}
	if errors.Is(callErr, ErrMergeTrainMRClosed) {
		return store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: domain.MergeTrainReasonMRClosedUnmerged,
			NextItemState: domain.MergeTrainStateNeedsDecision,
			BlockReason:   domain.MergeTrainReasonMRClosedUnmerged,
		}
	}
	var notApplied *DeliveryNotAppliedError
	if errors.As(callErr, &notApplied) {
		return store.FinishMergeTrainIntentInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: domain.MergeTrainReasonUpsertMRNotApplied,
			NextItemState: domain.MergeTrainStateNeedsDecision,
			BlockReason:   domain.MergeTrainReasonUpsertMRNotApplied,
		}
	}
	return store.FinishMergeTrainIntentInput{
		State:         domain.RevisionDeliveryStateUnknown,
		UnknownReason: classifyDeliveryUnknownReason(callErr),
		BlockReason:   domain.MergeTrainReasonUnknownMROutcome,
	}
}

func (s *MergeTrainService) lookupReconcileReplayDetail(ctx context.Context, itemID, key string) (domain.MergeTrainItemDetail, bool, error) {
	replay, ok, err := s.store.LookupMergeTrainReconcileReceipt(ctx, itemID, key)
	if err != nil || !ok {
		return domain.MergeTrainItemDetail{}, false, err
	}
	var out domain.MergeTrainItemDetail
	if err := json.Unmarshal(replay.Body, &out); err != nil {
		return domain.MergeTrainItemDetail{}, false, err
	}
	return out, true, nil
}

// ReconcileItem performs read-only recipient inspection to resolve an unknown
// external intent without blind retries. If the recipient is unavailable or
// returns indeterminate data, the item stays fenced in reconcile_required.
func (s *MergeTrainService) ReconcileItem(ctx context.Context, actor, itemID, key string) (domain.MergeTrainItemDetail, error) {
	if err := domain.AuthorizeMergeTrainActor(actor); err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	if !validCanonicalUUID(itemID) || !validCanonicalUUID(key) {
		return domain.MergeTrainItemDetail{}, domain.Invalid("canonical item and idempotency UUIDs required")
	}
	if out, ok, err := s.lookupReconcileReplayDetail(ctx, itemID, key); err != nil || ok {
		return out, err
	}
	if s.target == nil {
		return domain.MergeTrainItemDetail{}, domain.Conflict("merge train reconciliation target is unavailable; use merge-train resolve")
	}
	detail, err := s.store.MergeTrainItemDetail(ctx, itemID, true)
	if err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	unlock := s.lockQueue(detail.Item.RepoQueueKey, detail.Item.TargetBranch)
	defer unlock()
	if out, ok, err := s.lookupReconcileReplayDetail(ctx, itemID, key); err != nil || ok {
		return out, err
	}
	if err := s.store.RecoverOrphanedMergeTrainQueue(ctx, detail.Item.RepoQueueKey, detail.Item.TargetBranch); err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	detail, err = s.store.MergeTrainItemDetail(ctx, itemID, true)
	if err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	unknown, ok := findLatestUnknownMTIntent(detail.Intents)
	if !ok {
		return s.reconcileNoUnknownIntentLocked(ctx, detail, key)
	}
	var out domain.MergeTrainItemDetail
	err = s.withReconcileBindingLock(ctx, detail.Item, func(freshSrc store.MergeTrainItemSource) error {
		prior := priorConfirmedUpsertMRState(freshSrc.Item, detail.Intents, detail.Attempts, unknown)
		resolveIn, inspErr := s.inspectUnknownIntentReadOnly(ctx, freshSrc.Item, unknown, freshSrc.LastPublishedHeadRevision, prior)
		if inspErr != nil {
			return inspErr
		}
		resolveIn.Actor = actor
		resolveIn.ExpectedVersion = unknown.Version
		resolveIn.RuntimeExternalDeliveryEnabled = s.HasExternalTarget()
		resolveIn.PublicReconcileReceipt = true
		res, resErr := s.store.ResolveMergeTrainIntent(ctx, itemID, unknown.ID, key, resolveIn)
		if resErr != nil {
			return resErr
		}
		return json.Unmarshal(res.Body, &out)
	})
	if err != nil {
		return detail, err
	}
	s.clearRetryBackoff(itemID, "")
	s.Notify()
	return out, nil
}

func (s *MergeTrainService) withReconcileBindingLock(ctx context.Context, item domain.MergeTrainItem, fn func(freshSrc store.MergeTrainItemSource) error) error {
	initSrc, err := s.store.MergeTrainItemSource(ctx, item.ID, true)
	if err != nil {
		return err
	}
	runUnderPolicy := func(lockedRoot string) error {
		return s.store.WithDeliveryPolicyLock(ctx, item.ProjectID, func() error {
			freshSrc, srcErr := s.store.MergeTrainItemSource(ctx, item.ID, true)
			if srcErr != nil {
				return srcErr
			}
			if err := s.verifyPinnedRepoIdentityLocked(ctx, freshSrc, lockedRoot); err != nil {
				return err
			}
			return fn(freshSrc)
		})
	}
	if initSrc.ProjectRoot != "" {
		return s.workspaces.WithProjectWorkspaceLock(ctx, initSrc.ProjectRoot, func() error {
			return runUnderPolicy(initSrc.ProjectRoot)
		})
	}
	return runUnderPolicy("")
}

func (s *MergeTrainService) verifyPinnedRepoIdentityLocked(ctx context.Context, src store.MergeTrainItemSource, lockedRoot string) error {
	if !src.ProjectRootMatchesCurrent {
		return domain.Conflict("project root changed since intent was queued; resolve explicitly after verifying repository")
	}
	if src.ProjectRoot == "" || src.Item.RepoQueueKey == "" {
		return nil
	}
	var (
		curID worktree.MergeTrainRepoIdentity
		idErr error
	)
	if lockedRoot != "" && src.ProjectRoot == lockedRoot {
		curID, idErr = s.workspaces.InspectMergeTrainRepoIdentityUnlocked(ctx, src.ProjectRoot)
	} else {
		curID, idErr = s.workspaces.InspectMergeTrainRepoIdentity(ctx, src.ProjectRoot)
	}
	if idErr != nil {
		return domain.Conflict("cannot verify pinned repository identity before reconciliation; use merge-train resolve")
	}
	if curID.QueueKey != src.Item.RepoQueueKey {
		return domain.Conflict("pinned repository identity changed since intent was queued; use merge-train resolve")
	}
	return nil
}

func (s *MergeTrainService) reconcileNoUnknownIntentLocked(ctx context.Context, detail domain.MergeTrainItemDetail, key string) (domain.MergeTrainItemDetail, error) {
	if detail.Item.State == domain.MergeTrainStateNeedsDecision &&
		detail.Item.MRState == domain.MergeTrainMRStateMerged &&
		detail.Item.MRID != "" {
		return s.reconcileObservedManualMergeLocked(ctx, detail, key)
	}
	res, recErr := s.store.RecordMergeTrainReconcileNoOpReceipt(ctx, detail.Item.ID, key, s.HasExternalTarget())
	if recErr != nil {
		return domain.MergeTrainItemDetail{}, recErr
	}
	var out domain.MergeTrainItemDetail
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	return out, nil
}

func (s *MergeTrainService) reconcileObservedManualMergeLocked(ctx context.Context, detail domain.MergeTrainItemDetail, key string) (domain.MergeTrainItemDetail, error) {
	var out domain.MergeTrainItemDetail
	err := s.withReconcileBindingLock(ctx, detail.Item, func(src store.MergeTrainItemSource) error {
		item := src.Item
		obs, inspErr := s.inspectMRNormalized(ctx, MergeTrainInspectMRRequest{
			ProjectID:      item.ProjectID,
			ItemID:         item.ID,
			MRKey:          item.ID,
			MRID:           item.MRID,
			TargetBranch:   item.TargetBranch,
			DeliveryBranch: item.DeliveryBranch,
		})
		if inspErr != nil {
			return fmt.Errorf("%w: %w", ErrMergeTrainTargetUnavailable, inspErr)
		}
		targetHead := strings.TrimSpace(obs.TargetHead)
		if targetHead == "" {
			liveHead, headErr := s.target.ReadTargetHead(ctx, item.ProjectID, item.TargetBranch)
			if headErr != nil {
				return fmt.Errorf("%w: %w", ErrMergeTrainTargetUnavailable, headErr)
			}
			targetHead = strings.TrimSpace(liveHead)
		}
		if obs.MRState != domain.MergeTrainMRStateMerged ||
			!validMergedRevisionForItem(item, obs.MergedRevision) ||
			!mrObservationMatchesCandidate(item, obs) ||
			!isMergeTrainItemVerifiedLocally(item, src.ReviewRequiredNow) ||
			!validMergedRevisionForItem(item, targetHead) {
			return domain.Conflict("reconciliation observed incomplete, mismatched, or unverified merged MR evidence")
		}
		res, cErr := s.store.ConfirmMergeTrainManualMergeWithReceipt(ctx, item.ID, key, item.Version, item.CandidateGen, obs.MergedRevision, s.HasExternalTarget())
		if cErr != nil {
			return cErr
		}
		return json.Unmarshal(res.Body, &out)
	})
	if err != nil {
		return detail, err
	}
	s.clearRetryBackoff(detail.Item.ID, "")
	s.Notify()
	return out, nil
}

func (s *MergeTrainService) inspectUnknownIntentReadOnly(
	ctx context.Context,
	item domain.MergeTrainItem,
	unknown domain.MergeTrainIntent,
	lastPublishedHead string,
	prior priorConfirmedMRState,
) (store.ResolveMergeTrainIntentInput, error) {
	if unknown.Action == domain.MergeTrainIntentPublishBranch {
		insp, ok := s.target.(MergeTrainBranchInspector)
		if !ok {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("recipient does not support read-only branch inspection; use merge-train resolve")
		}
		head, exists, err := insp.InspectBranch(ctx, item.ProjectID, item.DeliveryBranch)
		if err != nil {
			return store.ResolveMergeTrainIntentInput{}, fmt.Errorf("%w: %w", ErrMergeTrainTargetUnavailable, err)
		}
		if exists && head == unknown.ExpectedHeadRevision {
			return store.ResolveMergeTrainIntentInput{
				Resolution:  domain.RevisionDeliveryResolveConfirmSucceeded,
				ExternalRef: item.DeliveryBranch,
				Reason:      "read-only reconciliation confirmed published branch head",
			}, nil
		}
		priorBranchHead := strings.TrimSpace(firstNonEmptyStr(lastPublishedHead, item.MRHeadRevision))
		if (!exists && strings.TrimSpace(head) == "" && priorBranchHead == "") || (exists && priorBranchHead != "" && head == priorBranchHead) {
			return store.ResolveMergeTrainIntentInput{
				Resolution: domain.RevisionDeliveryResolveConfirmNotApplied,
				Reason:     "read-only reconciliation confirmed branch head not published",
			}, nil
		}
		return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed unexpected remote branch state for publish_branch; resolve explicitly")
	}
	rawObs, err := s.target.InspectMR(ctx, MergeTrainInspectMRRequest{
		ProjectID: item.ProjectID, ItemID: item.ID, MRKey: item.ID, MRID: firstNonEmptyStr(unknown.MRID, item.MRID),
		TargetBranch: item.TargetBranch, DeliveryBranch: item.DeliveryBranch,
	})
	if err != nil {
		return store.ResolveMergeTrainIntentInput{}, fmt.Errorf("%w: %w", ErrMergeTrainTargetUnavailable, err)
	}
	normObs := normalizeMRObservation(rawObs)
	normObs.TargetHead = strings.TrimSpace(normObs.TargetHead)
	needTargetHead := unknown.Action == domain.MergeTrainIntentMergeMR ||
		(unknown.Action == domain.MergeTrainIntentUpsertMR && normObs.MRState == domain.MergeTrainMRStateMerged)
	if needTargetHead && normObs.TargetHead == "" {
		liveTarget, headErr := s.target.ReadTargetHead(ctx, item.ProjectID, item.TargetBranch)
		if headErr != nil {
			return store.ResolveMergeTrainIntentInput{}, fmt.Errorf("%w: %w", ErrMergeTrainTargetUnavailable, headErr)
		}
		normObs.TargetHead = strings.TrimSpace(liveTarget)
	}
	return resolveUnknownMRIntent(item, unknown, prior, normObs, unambiguousMRAbsence(rawObs))
}

type priorConfirmedMRState struct {
	Known           bool
	BaseRevision    string
	HeadRevision    string
	CandidateGen    int64
	ApprovalVersion int64
}

func priorConfirmedUpsertMRState(
	item domain.MergeTrainItem,
	intents []domain.MergeTrainIntent,
	attempts []domain.MergeTrainAttempt,
	unknown domain.MergeTrainIntent,
) priorConfirmedMRState {
	prior := priorConfirmedMRState{
		BaseRevision: strings.TrimSpace(item.MRBaseRevision),
		HeadRevision: strings.TrimSpace(item.MRHeadRevision),
	}
	var latestIntent domain.MergeTrainIntent
	for _, in := range intents {
		if in.Action != domain.MergeTrainIntentUpsertMR || in.State != domain.RevisionDeliveryStateSucceeded {
			continue
		}
		if in.CandidateGen >= unknown.CandidateGen {
			continue
		}
		if !prior.Known || in.Seq > latestIntent.Seq {
			prior.Known = true
			latestIntent = in
		}
	}
	if !prior.Known {
		return prior
	}
	prior.CandidateGen = latestIntent.CandidateGen
	if prior.BaseRevision == "" {
		prior.BaseRevision = strings.TrimSpace(latestIntent.ExpectedBaseRevision)
	}
	if prior.HeadRevision == "" {
		prior.HeadRevision = strings.TrimSpace(latestIntent.ExpectedHeadRevision)
	}
	var latestAttemptNum int
	for _, a := range attempts {
		if a.CandidateGen == latestIntent.CandidateGen && a.ApprovalVersion > 0 && a.AttemptNumber >= latestAttemptNum {
			latestAttemptNum = a.AttemptNumber
			prior.ApprovalVersion = a.ApprovalVersion
		}
	}
	return prior
}

func mrObservationMatchesIntent(item domain.MergeTrainItem, unknown domain.MergeTrainIntent, obs MergeTrainMRObservation) bool {
	if !obs.Exists || obs.MRID == "" {
		return false
	}
	if !mrObservationIdentityMatches(item, unknown.MRID, unknown.MRIID, unknown.MRURL, obs) {
		return false
	}
	if obs.BaseRevision == "" || obs.BaseRevision != unknown.ExpectedBaseRevision {
		return false
	}
	if obs.HeadRevision == "" || obs.HeadRevision != unknown.ExpectedHeadRevision {
		return false
	}
	if obs.CandidateGen != unknown.CandidateGen || obs.ApprovalVersion != item.ApprovalVersion {
		return false
	}
	return true
}

func unambiguousMRAbsence(raw MergeTrainMRObservation) bool {
	return !raw.Exists &&
		raw.MRID == "" &&
		raw.MRIID == "" &&
		raw.MRURL == "" &&
		raw.MRState == domain.MergeTrainMRStateNone &&
		raw.BaseRevision == "" &&
		raw.HeadRevision == "" &&
		raw.MergedRevision == "" &&
		raw.CandidateGen == 0 &&
		raw.ApprovalVersion == 0 &&
		raw.CIStatus == domain.MergeTrainCINone &&
		raw.CIBaseRevision == "" &&
		raw.CIHeadRevision == "" &&
		raw.CICandidateGen == 0 &&
		raw.CIApprovalVersion == 0 &&
		raw.CISummary == ""
}

func hasConflictingUpsertCIEvidence(obs MergeTrainMRObservation) bool {
	if obs.CICandidateGen != 0 && obs.CICandidateGen != obs.CandidateGen {
		return true
	}
	if obs.CIApprovalVersion != 0 && obs.CIApprovalVersion != obs.ApprovalVersion {
		return true
	}
	obsBase := strings.TrimSpace(obs.BaseRevision)
	obsHead := strings.TrimSpace(obs.HeadRevision)
	if ciBase := strings.TrimSpace(obs.CIBaseRevision); ciBase != "" && ciBase != obsBase {
		return true
	}
	if ciHead := strings.TrimSpace(obs.CIHeadRevision); ciHead != "" && ciHead != obsHead {
		return true
	}
	return false
}

func matchesPriorConfirmedMR(prior priorConfirmedMRState, obsBase, obsHead string, obs MergeTrainMRObservation) bool {
	if !prior.Known || prior.BaseRevision == "" || prior.HeadRevision == "" || prior.ApprovalVersion <= 0 {
		return false
	}
	return obsBase == prior.BaseRevision &&
		obsHead == prior.HeadRevision &&
		obs.CandidateGen == prior.CandidateGen &&
		obs.ApprovalVersion == prior.ApprovalVersion
}

func upsertMRConfirmedNotApplied(
	item domain.MergeTrainItem,
	unknown domain.MergeTrainIntent,
	prior priorConfirmedMRState,
	obs MergeTrainMRObservation,
	unambiguousAbsence bool,
) bool {
	if !obs.Exists {
		return unknown.MRID == "" && item.MRID == "" && unambiguousAbsence
	}
	if item.MRState != domain.MergeTrainMRStateOpen ||
		item.StaleReason == domain.MergeTrainReasonMRReopened ||
		obs.MRState != domain.MergeTrainMRStateOpen ||
		strings.TrimSpace(obs.MergedRevision) != "" {
		return false
	}
	if unknown.MRID == "" || !mrObservationIdentityMatches(item, unknown.MRID, unknown.MRIID, unknown.MRURL, obs) {
		return false
	}
	obsBase := strings.TrimSpace(obs.BaseRevision)
	obsHead := strings.TrimSpace(obs.HeadRevision)
	if !validTargetHeadForItem(item, obsBase) ||
		!validTargetHeadForItem(item, obsHead) ||
		obs.CandidateGen <= 0 || obs.ApprovalVersion <= 0 {
		return false
	}
	if obs.CandidateGen >= unknown.CandidateGen || obs.ApprovalVersion > item.ApprovalVersion {
		return false
	}
	if !matchesPriorConfirmedMR(prior, obsBase, obsHead, obs) {
		return false
	}
	return !hasConflictingUpsertCIEvidence(obs)
}

func resolveUnknownUpsertMRIntent(
	item domain.MergeTrainItem,
	unknown domain.MergeTrainIntent,
	prior priorConfirmedMRState,
	obs MergeTrainMRObservation,
	unambiguousAbsence bool,
) (store.ResolveMergeTrainIntentInput, error) {
	if mrObservationMatchesIntent(item, unknown, obs) {
		if obs.MRState != domain.MergeTrainMRStateOpen && obs.MRState != domain.MergeTrainMRStateMerged {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed closed or indeterminate MR state for upsert_mr; resolve explicitly")
		}
		if obs.MRState == domain.MergeTrainMRStateOpen && strings.TrimSpace(obs.MergedRevision) != "" {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed contradictory open MR with merged_revision for upsert_mr; resolve explicitly")
		}
		cleanURL, okURL := domain.CanonicalPublicMRURL(obs.MRURL)
		if !okURL {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed invalid MR URL for upsert_mr; resolve explicitly")
		}
		res := store.ResolveMergeTrainIntentInput{
			Resolution:  domain.RevisionDeliveryResolveConfirmSucceeded,
			MRID:        sanitizeDeliveryRef(obs.MRID),
			MRIID:       sanitizeDeliveryRef(obs.MRIID),
			MRURL:       cleanURL,
			ExternalRef: cleanURL,
			Reason:      "read-only reconciliation confirmed existing MR on recipient",
		}
		if obs.MRState == domain.MergeTrainMRStateMerged {
			if !validMergedRevisionForItem(item, obs.MergedRevision) {
				return store.ResolveMergeTrainIntentInput{}, ErrMergeTrainTargetUnavailable
			}
			th := strings.TrimSpace(obs.TargetHead)
			if !validMergedRevisionForItem(item, th) || (unknown.ExpectedBaseRevision != "" && th == unknown.ExpectedBaseRevision) {
				return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed merged MR without valid advanced target head; resolve explicitly")
			}
			res.MergedRevision = obs.MergedRevision
			res.Reason = "read-only reconciliation confirmed MR already merged on recipient"
		}
		return res, nil
	}
	if upsertMRConfirmedNotApplied(item, unknown, prior, obs, unambiguousAbsence) {
		return store.ResolveMergeTrainIntentInput{
			Resolution: domain.RevisionDeliveryResolveConfirmNotApplied,
			Reason:     "read-only reconciliation confirmed MR was not created or updated",
		}, nil
	}
	return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed ambiguous MR state for upsert_mr; resolve explicitly")
}

func resolveUnknownMRIntent(
	item domain.MergeTrainItem,
	unknown domain.MergeTrainIntent,
	prior priorConfirmedMRState,
	obs MergeTrainMRObservation,
	unambiguousAbsence bool,
) (store.ResolveMergeTrainIntentInput, error) {
	if unknown.Action == domain.MergeTrainIntentUpsertMR {
		return resolveUnknownUpsertMRIntent(item, unknown, prior, obs, unambiguousAbsence)
	}
	// merge_mr reconciliation: require an existing MR matching exact MRID, base,
	// and head before resolving EITHER confirm_succeeded or confirm_not_applied.
	// Ambiguous, absent, closed, or mismatched observations keep the queue fenced.
	if !mrObservationMatchesIntent(item, unknown, obs) {
		return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed MR whose existence, identity, base, or head revision disagrees with fenced intent")
	}
	if obs.MRState == domain.MergeTrainMRStateMerged {
		if !validMergedRevisionForItem(item, obs.MergedRevision) {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed merged MR without canonical merged_revision matching candidate object format")
		}
		th := strings.TrimSpace(obs.TargetHead)
		if !validMergedRevisionForItem(item, th) || (unknown.ExpectedBaseRevision != "" && th == unknown.ExpectedBaseRevision) {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed merged MR without valid advanced target head; resolve explicitly")
		}
		cleanURL, okURL := domain.CanonicalPublicMRURL(obs.MRURL)
		if !okURL {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed invalid MR URL for upsert_mr; resolve explicitly")
		}
		return store.ResolveMergeTrainIntentInput{
			Resolution:     domain.RevisionDeliveryResolveConfirmSucceeded,
			MRID:           sanitizeDeliveryRef(obs.MRID),
			MRIID:          sanitizeDeliveryRef(obs.MRIID),
			MRURL:          cleanURL,
			MergedRevision: obs.MergedRevision,
			Reason:         "read-only reconciliation confirmed MR merged into target branch",
		}, nil
	}
	if obs.MRState == domain.MergeTrainMRStateOpen {
		if strings.TrimSpace(obs.MergedRevision) != "" {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed contradictory open MR with merged_revision; resolve explicitly")
		}
		th := strings.TrimSpace(obs.TargetHead)
		if th == "" || th != unknown.ExpectedBaseRevision {
			return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed open MR without target head still at expected base; resolve explicitly")
		}
		return store.ResolveMergeTrainIntentInput{
			Resolution: domain.RevisionDeliveryResolveConfirmNotApplied,
			Reason:     "read-only reconciliation confirmed MR is still open and not merged",
		}, nil
	}
	return store.ResolveMergeTrainIntentInput{}, domain.Conflict("reconciliation observed closed or indeterminate MR state; resolve explicitly")
}

func (s *MergeTrainService) resolveBaseForAssemblyLocked(ctx context.Context, src store.MergeTrainItemSource) (string, string, error) {
	if s.target == nil {
		rev, err := s.workspaces.ReadMergeTrainTargetHead(ctx, src.ProjectRoot, src.RepoCommonDir, src.Item.TargetBranch)
		return rev, "", err
	}
	remote := s.target.RemoteName()
	if remote != "" {
		rev, err := s.workspaces.FetchMergeTrainRemoteBranch(ctx, src.ProjectRoot, src.RepoCommonDir, remote, src.Item.TargetBranch)
		return rev, rev, err
	}
	rev, err := s.readLiveTargetHead(ctx, src)
	return rev, rev, err
}

func (s *MergeTrainService) readLiveTargetHead(ctx context.Context, src store.MergeTrainItemSource) (string, error) {
	return s.readLiveTargetHeadWithLockState(ctx, src, false)
}

func (s *MergeTrainService) readLiveTargetHeadWithLockState(ctx context.Context, src store.MergeTrainItemSource, workspaceLocked bool) (string, error) {
	var (
		rev string
		err error
	)
	switch {
	case s.target != nil:
		rev, err = s.target.ReadTargetHead(ctx, src.Item.ProjectID, src.Item.TargetBranch)
	case workspaceLocked:
		rev, err = s.workspaces.ReadMergeTrainTargetHeadUnlocked(ctx, src.ProjectRoot, src.RepoCommonDir, src.Item.TargetBranch)
	default:
		rev, err = s.workspaces.ReadMergeTrainTargetHead(ctx, src.ProjectRoot, src.RepoCommonDir, src.Item.TargetBranch)
	}
	if err != nil {
		return "", err
	}
	rev = strings.TrimSpace(rev)
	if !validTargetHeadForItem(src.Item, rev) {
		return "", ErrMergeTrainTargetUnavailable
	}
	return rev, nil
}

func (s *MergeTrainService) hasCheckRunnerForProject(projectID string) bool {
	if s.checkRunner == nil {
		return false
	}
	if scoped, ok := s.checkRunner.(projectScopedDeliveryUnitCheckRunner); ok {
		return scoped.HasProjectCheck(projectID)
	}
	return true
}

func buildWorktreeMemberFromSource(src store.MergeTrainItemSource) (worktree.DeliverySourceMember, error) {
	if !src.HasRequestWorkspace || src.RequestWorkspace.State != store.RequestWorkspaceReady {
		return worktree.DeliverySourceMember{}, domain.Conflict("request workspace is not ready for merge train assembly")
	}
	if src.RequestResultRev == "" {
		return worktree.DeliverySourceMember{}, domain.Conflict("request has no verified result revision")
	}
	return worktree.DeliverySourceMember{
		RequestID:        src.Item.CurrentRequestID,
		Workspace:        src.RequestWorkspace,
		VerifiedRevision: src.RequestResultRev,
		Cards:            src.RequestCards,
	}, nil
}

func findLatestUnknownMTIntent(intents []domain.MergeTrainIntent) (domain.MergeTrainIntent, bool) {
	for i := len(intents) - 1; i >= 0; i-- {
		if intents[i].State == domain.RevisionDeliveryStateUnknown {
			return intents[i], true
		}
	}
	return domain.MergeTrainIntent{}, false
}

func deriveMergeTrainIntentKey(itemID string, candidateGen int64, action domain.MergeTrainIntentAction, retrySeq int) string {
	if retrySeq <= 0 {
		return deriveUnitIdempotencyKey(itemID, fmt.Sprintf("mt-gen-%d-%s", candidateGen, action), itemID)
	}
	return deriveUnitIdempotencyKey(itemID, fmt.Sprintf("mt-gen-%d-%s-r%d", candidateGen, action, retrySeq), itemID)
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func ignoreStaleObservationConflict(err error) error {
	if err == nil {
		return nil
	}
	var dErr *domain.Error
	if errors.As(err, &dErr) && dErr.Code == "conflict" {
		return nil
	}
	return err
}

func safeCISummary(st domain.MergeTrainCIStatus) string {
	if st == domain.MergeTrainCINone {
		return ""
	}
	return "ci_" + string(st)
}

func sanitizePublicMRURL(raw string) string {
	clean, ok := domain.CanonicalPublicMRURL(raw)
	if !ok {
		return ""
	}
	return clean
}

func isAllZeroHex(rev string) bool {
	for i := range len(rev) {
		if rev[i] != '0' {
			return false
		}
	}
	return len(rev) > 0
}

func validCanonicalGitSHA(rev string) bool {
	if (len(rev) != 40 && len(rev) != 64) || strings.ToLower(rev) != rev || isAllZeroHex(rev) {
		return false
	}
	_, err := hex.DecodeString(rev)
	return err == nil
}

func validTargetHeadForItem(item domain.MergeTrainItem, targetRev string) bool {
	if !validCanonicalGitSHA(targetRev) {
		return false
	}
	for _, ref := range []string{item.AssembledRevision, item.BaseRevision, item.SourceRequestRevision} {
		if len(ref) == 40 || len(ref) == 64 {
			return len(targetRev) == len(ref)
		}
	}
	return true
}

func validMergedRevisionForItem(item domain.MergeTrainItem, mergedRev string) bool {
	if !validTargetHeadForItem(item, mergedRev) {
		return false
	}
	if item.BaseRevision != "" && mergedRev == item.BaseRevision {
		return false
	}
	return true
}

// verifyPinnedRepoQueueIdentityLocked revalidates that the clone's current
// canonical repository/origin QueueKey still matches the item's pinned
// RepoQueueKey before remote assembly or external writes. Any drift moves the
// item to needs_decision without touching the remote recipient.
func (s *MergeTrainService) verifyPinnedRepoQueueIdentityLocked(ctx context.Context, src store.MergeTrainItemSource) (bool, error) {
	return s.verifyPinnedRepoQueueIdentityWithLockState(ctx, src, false)
}

func (s *MergeTrainService) verifyPinnedRepoQueueIdentityWithLockState(ctx context.Context, src store.MergeTrainItemSource, workspaceLocked bool) (bool, error) {
	if src.ProjectRoot == "" || src.Item.RepoQueueKey == "" {
		return true, nil
	}
	var (
		curID worktree.MergeTrainRepoIdentity
		err   error
	)
	if workspaceLocked {
		curID, err = s.workspaces.InspectMergeTrainRepoIdentityUnlocked(ctx, src.ProjectRoot)
	} else {
		curID, err = s.workspaces.InspectMergeTrainRepoIdentity(ctx, src.ProjectRoot)
	}
	if err != nil {
		return false, err
	}
	if curID.QueueKey == src.Item.RepoQueueKey {
		return true, nil
	}
	_, trErr := s.store.TransitionMergeTrainWaiting(ctx, src.Item.ID, src.Item.CandidateGen, domain.MergeTrainStateNeedsDecision, "", domain.MergeTrainReasonRepoIdentityChanged)
	return false, trErr
}
