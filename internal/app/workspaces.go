package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// RequestWorkspaces coordinates serialized preparation, verification, and
// revision-checked mutations for per-request Git worktrees across ACP workers
// and the local HTTP API.
type RequestWorkspaces struct {
	store                      *store.Store
	manager                    worktree.Manager
	runtime                    *ACPRuntime
	mu                         sync.Mutex
	locks                      map[string]chan struct{}
	policiesMu                 sync.RWMutex
	reviewPolicies             map[string]store.ReviewPolicy
	checkoutCleanupLockTimeout time.Duration
	beforeMutateLockHook       func(store.RequestTarget)
	beforeHandoffTipLockHook   func()
}

// NewRequestWorkspaces constructs a RequestWorkspaces backed by s and dataDir.
// When dataDir is empty, s.DataDir() is used.
func NewRequestWorkspaces(s *store.Store, dataDir string, forbiddenRoots ...string) *RequestWorkspaces {
	if dataDir == "" && s != nil {
		dataDir = s.DataDir()
	}
	return &RequestWorkspaces{
		store: s,
		manager: worktree.Manager{
			Store:          s,
			DataDir:        dataDir,
			ForbiddenRoots: slices.Clone(forbiddenRoots),
		},
		locks: make(map[string]chan struct{}),
	}
}

// NewRequestWorkspacesWithRuntime constructs a RequestWorkspaces that reads
// protected roots, review policies, and shared Git repository lock keys from
// runtime's immutable snapshots.
func NewRequestWorkspacesWithRuntime(s *store.Store, dataDir string, runtime *ACPRuntime) *RequestWorkspaces {
	ws := NewRequestWorkspaces(s, dataDir)
	ws.runtime = runtime
	return ws
}

func (w *RequestWorkspaces) currentRuntime() *ACPRuntime {
	w.policiesMu.RLock()
	rt := w.runtime
	w.policiesMu.RUnlock()
	return rt
}

func (w *RequestWorkspaces) currentManager() worktree.Manager {
	m := w.manager
	if rt := w.currentRuntime(); rt != nil {
		if snap := rt.Snapshot(); snap != nil {
			m.ForbiddenRoots = snap.ForbiddenRoots
		}
	}
	return m
}

func (w *RequestWorkspaces) lockKey(ctx context.Context, projectRoot string) string {
	if projectRoot == "" {
		return ""
	}
	if repo, err := worktree.InspectRepoIdentity(ctx, projectRoot); err == nil && repo.CommonDir != "" {
		if rt := w.currentRuntime(); rt != nil {
			rt.UpdateLiveRepoDirs(nil, map[string]string{projectRoot: repo.CommonDir})
		}
		return "repo:" + repo.CommonDir
	}
	if rt := w.currentRuntime(); rt != nil {
		if snap := rt.Snapshot(); snap != nil {
			if repoDir := snap.WorkspaceRepoDirs[projectRoot]; repoDir != "" {
				return "repo:" + repoDir
			}
		}
	}
	return projectRoot
}

// GrantDirectory returns the per-daemon temporary directory holding assignment
// credentials, scoped to dataDir and the store's unique instance ID.
func GrantDirectory(dataDir, instance string) string {
	key := sha256.Sum256([]byte(dataDir + "\x00" + instance))
	return filepath.Join(os.TempDir(), fmt.Sprintf("artel-acp-%x", key[:16]))
}

// WorkspaceTimeout bounds manual workspace operations, including queueing
// behind another operation on the same project.
const WorkspaceTimeout = 90 * time.Second

// WorkspaceActivityTimeout bounds on-demand read-only worktree path snapshots
// so slow or wedged Git state never stalls the owner API or TUI.
const WorkspaceActivityTimeout = worktree.DefaultActivityTimeout

const (
	maxSharedFilesSiblings  = 20
	maxSharedGoalPreviewLen = 160
)

// RequestSharedFilesPeer reports sanitized changed paths shared between the
// inspected request and one active sibling request in the same Git repository.
// Path overlap is strictly observational: it makes no claim about merge
// compatibility and creates no messages, inbox items, or blockers.
type RequestSharedFilesPeer struct {
	RequestID   string   `json:"request_id"`
	ProjectID   string   `json:"project_id"`
	ProjectName string   `json:"project_name"`
	RequestGoal string   `json:"request_goal"`
	ObservedAt  string   `json:"observed_at"`
	Files       []string `json:"files"`
	Incomplete  bool     `json:"incomplete,omitempty"`
}

// RequestWorkspaceFilesSnapshot is the owner-safe read-only snapshot of changed
// repository-relative paths in one active request's verified worktree.
type RequestWorkspaceFilesSnapshot struct {
	ObservedAt            string                   `json:"observed_at"`
	ProjectID             string                   `json:"project_id"`
	RequestID             string                   `json:"request_id"`
	BaseRevision          string                   `json:"base_revision,omitempty"`
	HeadRevision          string                   `json:"head_revision,omitempty"`
	Available             bool                     `json:"available"`
	UnavailableReason     string                   `json:"unavailable_reason,omitempty"`
	Incomplete            bool                     `json:"incomplete"`
	Truncated             bool                     `json:"truncated"`
	Hidden                bool                     `json:"hidden"`
	Files                 []string                 `json:"files"`
	SharedFiles           []RequestSharedFilesPeer `json:"shared_files,omitempty"`
	SharedFilesIncomplete bool                     `json:"shared_files_incomplete,omitempty"`
}

type activeWorkspaceBinding struct {
	req   domain.Request
	proj  domain.Project
	ws    store.RequestWorkspace
	hasWS bool
}

func unavailableRequestFilesSnapshot(now time.Time, projectID, requestID, reason string) RequestWorkspaceFilesSnapshot {
	return RequestWorkspaceFilesSnapshot{
		ObservedAt:        now.UTC().Format(time.RFC3339Nano),
		ProjectID:         projectID,
		RequestID:         requestID,
		Available:         false,
		UnavailableReason: reason,
		Files:             []string{},
	}
}

func (w *RequestWorkspaces) loadActiveWorkspaceBinding(ctx context.Context, requestID string) (activeWorkspaceBinding, string, error) {
	val, err := w.store.ReadRequest(ctx, store.RequestTarget{
		Actor:     domain.RequestOwner,
		Action:    "show",
		RequestID: requestID,
	}, store.RequestQuery{})
	if err != nil {
		return activeWorkspaceBinding{}, "", err
	}
	req, ok := val.(domain.Request)
	if !ok {
		return activeWorkspaceBinding{}, "", errors.New("unexpected request record")
	}
	proj, projFound, err := w.store.Project(ctx, req.ProjectID)
	if err != nil {
		return activeWorkspaceBinding{}, "", err
	}
	ws, hasWS, err := w.store.RequestWorkspace(ctx, requestID)
	if err != nil {
		return activeWorkspaceBinding{}, "", err
	}
	out := activeWorkspaceBinding{req: req, proj: proj, ws: ws, hasWS: hasWS}
	if !projFound || proj.Archived {
		return out, "project_archived", nil
	}
	if req.State != "in_progress" {
		return out, "request_not_active", nil
	}
	if !hasWS || ws.State != store.RequestWorkspaceReady {
		return out, "workspace_not_ready", nil
	}
	if ws.ProjectRoot != proj.RootPath {
		return out, "binding_changed", nil
	}
	return out, "", nil
}

func mapActivityUnavailableReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	case errors.Is(err, worktree.ErrActivityOutputLimit):
		return "output_limit_exceeded"
	case errors.Is(err, worktree.ErrWorkspaceNotReady):
		return "workspace_not_ready"
	case errors.Is(err, worktree.ErrRepositoryMismatch):
		return "binding_changed"
	case errors.Is(err, worktree.ErrUnsafeGitFilter),
		errors.Is(err, worktree.ErrWorkspaceLost),
		errors.Is(err, worktree.ErrWorkspaceReplaced),
		errors.Is(err, worktree.ErrBranchMismatch),
		errors.Is(err, worktree.ErrAncestryViolation),
		errors.Is(err, worktree.ErrUnsafePath),
		errors.Is(err, worktree.ErrInvalidRepository),
		errors.Is(err, worktree.ErrWorkspaceAmbiguous):
		return "workspace_invalid"
	default:
		return "inspection_failed"
	}
}

// ObserveRequestFiles returns a bounded, sanitized read-only snapshot of changed
// paths for one active request without waiting on the per-project mutation lock
// or running Git inside a SQLite transaction.
func (w *RequestWorkspaces) ObserveRequestFiles(ctx context.Context, requestID string) (RequestWorkspaceFilesSnapshot, error) {
	return w.observeRequestFilesWithOptions(ctx, requestID, worktree.ActivityOptions{
		Timeout:  WorkspaceActivityTimeout,
		MaxPaths: worktree.DefaultActivityMaxPaths,
		MaxBytes: worktree.DefaultActivityMaxBytes,
	})
}

func (w *RequestWorkspaces) observeRequestFilesWithOptions(
	ctx context.Context,
	requestID string,
	opts worktree.ActivityOptions,
) (RequestWorkspaceFilesSnapshot, error) {
	now := time.Now().UTC()
	before, reason, err := w.loadActiveWorkspaceBinding(ctx, requestID)
	if err != nil {
		return RequestWorkspaceFilesSnapshot{}, err
	}
	if reason != "" {
		return unavailableRequestFilesSnapshot(now, before.req.ProjectID, before.req.ID, reason), nil
	}
	act, err := w.currentManager().ObserveActivity(ctx, before.ws, opts)
	if err != nil {
		return unavailableRequestFilesSnapshot(time.Now().UTC(), before.req.ProjectID, before.req.ID, mapActivityUnavailableReason(err)), nil
	}
	shared, sharedIncomplete := w.observeSharedFilesForRequest(ctx, before, act, opts)
	after, afterReason, err := w.loadActiveWorkspaceBinding(ctx, requestID)
	if err != nil {
		return RequestWorkspaceFilesSnapshot{}, err
	}
	if afterReason != "" {
		return unavailableRequestFilesSnapshot(time.Now().UTC(), before.req.ProjectID, before.req.ID, afterReason), nil
	}
	if after.req.ProjectID != before.req.ProjectID || after.proj.RootPath != before.proj.RootPath ||
		after.ws != before.ws {
		return unavailableRequestFilesSnapshot(time.Now().UTC(), before.req.ProjectID, before.req.ID, "binding_changed"), nil
	}
	return RequestWorkspaceFilesSnapshot{
		ObservedAt:            act.ObservedAt,
		ProjectID:             before.req.ProjectID,
		RequestID:             before.req.ID,
		BaseRevision:          act.BaseRevision,
		HeadRevision:          act.HeadRevision,
		Available:             true,
		Incomplete:            act.Incomplete,
		Truncated:             act.Truncated,
		Hidden:                act.Hidden,
		Files:                 act.Files,
		SharedFiles:           shared,
		SharedFilesIncomplete: sharedIncomplete,
	}, nil
}

func (w *RequestWorkspaces) observeSharedFilesForRequest(
	ctx context.Context,
	primary activeWorkspaceBinding,
	primaryAct worktree.WorkspaceActivity,
	opts worktree.ActivityOptions,
) ([]RequestSharedFilesPeer, bool) {
	if len(primaryAct.Files) == 0 || primary.ws.RepoCommonDir == "" {
		return nil, false
	}
	peers, truncated, err := w.store.ListActiveSiblingWorkspaces(ctx, primary.ws.RepoCommonDir, primary.req.ID, maxSharedFilesSiblings)
	if err != nil {
		return nil, true
	}
	if len(peers) == 0 {
		return nil, truncated
	}
	primarySet := make(map[string]struct{}, len(primaryAct.Files))
	for _, f := range primaryAct.Files {
		primarySet[f] = struct{}{}
	}
	budget := opts.Timeout
	if budget <= 0 {
		budget = WorkspaceActivityTimeout
	}
	sibCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	incomplete := truncated
	var shared []RequestSharedFilesPeer
	for _, peer := range peers {
		if sibCtx.Err() != nil {
			incomplete = true
			break
		}
		if peer.Workspace.ProjectRoot != peer.ProjectRoot {
			incomplete = true
			continue
		}
		sibAct, sibErr := w.currentManager().ObserveActivity(sibCtx, peer.Workspace, opts)
		if sibErr != nil {
			incomplete = true
			continue
		}
		after, afterReason, err := w.loadActiveWorkspaceBinding(sibCtx, peer.RequestID)
		if err != nil || afterReason != "" || after.ws != peer.Workspace || after.proj.RootPath != peer.ProjectRoot {
			incomplete = true
			continue
		}
		overlap := intersectSortedPaths(primarySet, sibAct.Files)
		if len(overlap) == 0 {
			if primaryAct.Incomplete || sibAct.Incomplete {
				incomplete = true
			}
			continue
		}
		shared = append(shared, RequestSharedFilesPeer{
			RequestID:   peer.RequestID,
			ProjectID:   peer.ProjectID,
			ProjectName: peer.ProjectName,
			RequestGoal: truncateSharedGoal(peer.RequestGoal, maxSharedGoalPreviewLen),
			ObservedAt:  sibAct.ObservedAt,
			Files:       overlap,
			Incomplete:  primaryAct.Incomplete || sibAct.Incomplete,
		})
	}
	return shared, incomplete
}

func intersectSortedPaths(primarySet map[string]struct{}, siblingFiles []string) []string {
	var out []string
	for _, f := range siblingFiles {
		if _, ok := primarySet[f]; ok {
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func truncateSharedGoal(goal string, maxRunes int) string {
	fields := strings.Fields(goal)
	clean := strings.Join(fields, " ")
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func (w *RequestWorkspaces) lockPath(ctx context.Context, projectRoot string) (func(), error) {
	key := w.lockKey(ctx, projectRoot)
	w.mu.Lock()
	slot := w.locks[key]
	if slot == nil {
		slot = make(chan struct{}, 1)
		w.locks[key] = slot
	}
	w.mu.Unlock()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// LockProject serializes per-project Git workspace operations on projectRoot.
func (w *RequestWorkspaces) LockProject(ctx context.Context, projectRoot string) (func(), error) {
	return w.lockPath(ctx, projectRoot)
}

// InspectProject checks projectRoot's Git repository identity, committed HEAD,
// and worktree constraints under the per-project lock without mutating Git state.
func (w *RequestWorkspaces) InspectProject(ctx context.Context, projectRoot string) (worktree.ProjectInspection, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return worktree.ProjectInspection{}, err
	}
	defer unlock()
	return w.currentManager().InspectProject(ctx, projectRoot), nil
}

// SetReviewPolicies sets per-project revmux policies loaded from trusted daemon config.
func (w *RequestWorkspaces) SetReviewPolicies(policies map[string]store.ReviewPolicy) {
	w.policiesMu.Lock()
	defer w.policiesMu.Unlock()
	w.reviewPolicies = maps.Clone(policies)
}

func (w *RequestWorkspaces) reviewPolicy(projectID string) *store.ReviewPolicy {
	w.policiesMu.RLock()
	rt := w.runtime
	policies := w.reviewPolicies
	w.policiesMu.RUnlock()
	if rt != nil {
		if snap := rt.Snapshot(); snap != nil {
			if p, ok := snap.ReviewPolicies[projectID]; ok {
				copyP := p
				return &copyP
			}
			return nil
		}
	}
	if policies == nil {
		return nil
	}
	p, ok := policies[projectID]
	if !ok {
		return nil
	}
	copyP := p
	return &copyP
}

// HasActiveNativeResearch reports whether projectID currently has an active
// loaded ACP runtime entry with a valid native research profile.
func (w *RequestWorkspaces) HasActiveNativeResearch(projectID string) bool {
	if w == nil {
		return false
	}
	w.policiesMu.RLock()
	rt := w.runtime
	w.policiesMu.RUnlock()
	if rt == nil {
		return false
	}
	snap := rt.Snapshot()
	if snap == nil || !snap.ACPLoaded {
		return false
	}
	proj, ok := loadedProjectFromSnapshot(snap, projectID)
	return ok && proj.Research != nil && proj.Research.ValidNative()
}

func (w *RequestWorkspaces) resolveSynchronizedResearchForCreate(ctx context.Context, projectID string, callerExpectedBindingVer int64) (researchUnavailable bool, observedBindingVer int64, err error) {
	if w == nil {
		return true, 0, nil
	}
	rt := w.currentRuntime()
	if rt == nil {
		return true, 0, nil
	}
	snap := rt.Snapshot()
	if snap == nil || !snap.ACPLoaded {
		return true, 0, nil
	}
	if w.store == nil {
		return snapshotResearchUnavailable(snap, projectID), 0, nil
	}
	dbBinding, hasBinding, bErr := w.store.ProjectACPBinding(ctx, projectID)
	if bErr != nil {
		return true, 0, bErr
	}
	if callerExpectedBindingVer > 0 && (!hasBinding || dbBinding.Version != callerExpectedBindingVer) {
		return true, 0, domain.Conflict("project ACP binding changed since inspection; re-check readiness and retry")
	}
	if !hasBinding {
		return snapshotResearchUnavailable(snap, projectID), 0, nil
	}
	snap, err = refreshSnapshotForResearchBinding(ctx, rt, snap, projectID, dbBinding.Version)
	if err != nil {
		return true, 0, err
	}
	return evalResearchFromSyncedSnapshot(snap, projectID, dbBinding.Version, callerExpectedBindingVer)
}

func snapshotResearchUnavailable(snap *ACPRuntimeSnapshot, projectID string) bool {
	proj, ok := loadedProjectFromSnapshot(snap, projectID)
	return !ok || proj.Research == nil || !proj.Research.ValidNative()
}

func refreshSnapshotForResearchBinding(ctx context.Context, rt *ACPRuntime, snap *ACPRuntimeSnapshot, projectID string, dbVer int64) (*ACPRuntimeSnapshot, error) {
	if snapBinding, inSnap := snap.Resolved.BoundProjects[projectID]; inSnap && snapBinding.Version == dbVer {
		return snap, nil
	}
	refreshed, rErr := rt.RefreshAfterCommit(ctx, DefaultPostCommitRefreshTimeout)
	if rErr != nil {
		return nil, rErr
	}
	if refreshed == nil || !refreshed.ACPLoaded {
		return nil, domain.Conflict("project ACP binding snapshot is not yet synchronized; retry request creation")
	}
	return refreshed, nil
}

func evalResearchFromSyncedSnapshot(snap *ACPRuntimeSnapshot, projectID string, dbVer, callerExpectedBindingVer int64) (researchUnavailable bool, observedBindingVer int64, err error) {
	snapBinding, inSnap := snap.Resolved.BoundProjects[projectID]
	if !inSnap {
		// After a fresh RefreshAfterCommit, absence from BoundProjects means
		// archived or durable_invalid; guard dbVer against concurrent repair.
		return true, dbVer, nil
	}
	if snapBinding.Version < dbVer {
		return true, 0, domain.Conflict("project ACP binding snapshot is not yet synchronized; retry request creation")
	}
	if callerExpectedBindingVer > 0 && snapBinding.Version != callerExpectedBindingVer {
		return true, 0, domain.Conflict("project ACP binding changed since inspection; re-check readiness and retry")
	}
	proj, ok := loadedProjectFromSnapshot(snap, projectID)
	available := ok && proj.Research != nil && proj.Research.ValidNative()
	return !available, snapBinding.Version, nil
}

func (w *RequestWorkspaces) acceptanceCheckPolicyForProject(projectID string) *store.AcceptanceCheckPolicy {
	w.policiesMu.RLock()
	rt := w.runtime
	w.policiesMu.RUnlock()
	if rt == nil {
		return &store.AcceptanceCheckPolicy{Unavailable: true}
	}
	snap := rt.Snapshot()
	if snap == nil || !snap.ACPLoaded {
		return &store.AcceptanceCheckPolicy{Unavailable: true}
	}
	projChecks, ok := snap.DeliveryChecks[projectID]
	if !ok || len(projChecks.Checks) == 0 {
		return &store.AcceptanceCheckPolicy{Unavailable: true}
	}
	profiles := make(map[string]bool, len(projChecks.Checks))
	digests := make(map[string]string, len(projChecks.Checks))
	for name, spec := range projChecks.Checks {
		profiles[name] = true
		digests[name] = acceptanceCheckConfigDigest(spec, projChecks.Timeout)
	}
	return &store.AcceptanceCheckPolicy{Profiles: profiles, ProfileDigests: digests}
}

func (w *RequestWorkspaces) reviewPolicyForProject(projectID string) *store.ReviewPolicy {
	if p := w.reviewPolicy(projectID); p != nil {
		return p
	}
	return &store.ReviewPolicy{Unavailable: true}
}

// ReviewPolicyForRequest returns the live review policy configured for
// requestID's project (or a non-nil policy with Unavailable=true when the
// project has no configured review worker). Returns nil only when workspaces
// are unset or requestID's project cannot be resolved.
func (w *RequestWorkspaces) ReviewPolicyForRequest(ctx context.Context, requestID string) *store.ReviewPolicy {
	if w == nil || w.store == nil || requestID == "" {
		return nil
	}
	projectID, err := w.store.RequestProjectID(ctx, requestID)
	if err != nil || projectID == "" {
		return nil
	}
	return w.reviewPolicyForProject(projectID)
}

// ServicedReviewProjectsFromACP returns the set of project IDs that have a
// trusted revmux worker configuration in cfg.
func ServicedReviewProjectsFromACP(cfg acp.Config) map[string]bool {
	out := make(map[string]bool)
	for id, proj := range cfg.Projects {
		if proj.Review != nil {
			out[id] = true
		}
	}
	return out
}

// ReviewPoliciesFromACP extracts trusted store review policies from an ACP config.
func ReviewPoliciesFromACP(cfg acp.Config) map[string]store.ReviewPolicy {
	out := make(map[string]store.ReviewPolicy)
	for id, proj := range cfg.Projects {
		if proj.Review == nil {
			continue
		}
		out[id] = store.ReviewPolicy{
			InitialProfile: proj.Review.InitialProfile,
			ConfirmProfile: proj.Review.ConfirmProfile,
			MaxRounds:      proj.Review.MaxRounds,
		}
	}
	return out
}

// VerifyCleanTurnWorkspace verifies a ready request workspace and clean tree
// read-only without creating or repairing a checkout. Any Git, binding, filter,
// or cleanliness deviation fails closed.
func (w *RequestWorkspaces) VerifyCleanTurnWorkspace(ctx context.Context, binding store.RequestWorkspace) (worktree.VerifiedWorkspace, error) {
	return w.currentManager().VerifyCleanWorkspace(ctx, binding, worktree.ActivityOptions{
		Timeout:  WorkspaceActivityTimeout,
		MaxBytes: worktree.DefaultActivityMaxBytes,
	})
}

// FinishVerifiedHandoffTurn serializes clean-turn verification, the ancestry
// check, the optional test hook, and the tip-locked finish callback under the
// same project workspace lock used by request mutations and delivery paths. It
// returns finished=false without calling apply when the lock, verification, or
// ancestry check fails, so the caller can keep the previous finish path.
func (w *RequestWorkspaces) FinishVerifiedHandoffTurn(
	ctx context.Context,
	ws store.RequestWorkspace,
	branch, startHead string,
	apply func(ev *store.ACPHandoffFinishEvidence) error,
) (bool, error) {
	unlock, err := w.lockPath(ctx, ws.ProjectRoot)
	if err != nil {
		return false, nil
	}
	defer unlock()
	verified, err := w.VerifyCleanTurnWorkspace(ctx, ws)
	if err != nil {
		return false, nil
	}
	if verified.BranchRevision != verified.HeadRevision || verified.Binding.Branch != branch || verified.HeadRevision == startHead {
		return false, nil
	}
	ancestor, err := verified.AncestorOfHead(ctx, startHead, handoffActivityOptions())
	if err != nil || !ancestor {
		return false, nil
	}
	if w.beforeHandoffTipLockHook != nil {
		w.beforeHandoffTipLockHook()
	}
	attempted := false
	lockErr := verified.WithLockedTip(ctx, func() error {
		rechecked, err := w.VerifyCleanTurnWorkspace(ctx, ws)
		if err != nil {
			return err
		}
		if rechecked.Binding != verified.Binding ||
			rechecked.HeadRevision != verified.HeadRevision ||
			rechecked.BranchRevision != verified.BranchRevision {
			return fmt.Errorf("%w: worktree changed before tip-locked finish", worktree.ErrWorkspaceAmbiguous)
		}
		attempted = true
		return apply(&store.ACPHandoffFinishEvidence{
			Branch:               branch,
			StartHead:            startHead,
			HeadRevision:         verified.HeadRevision,
			CleanTree:            true,
			StartHeadIsAncestor:  true,
			VerifiedUnderTipLock: true,
		})
	})
	if !attempted {
		return false, nil
	}
	return true, lockErr
}

// Prepare ensures the request's linked Git worktree and branch are pinned,
// created, and verified under a per-project lock without altering dirty edits.
func (w *RequestWorkspaces) Prepare(ctx context.Context, requestID, projectRoot string) (worktree.VerifiedWorkspace, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return worktree.VerifiedWorkspace{}, err
	}
	defer unlock()
	return w.currentManager().Prepare(ctx, requestID, projectRoot)
}

// VerifyReviewTarget serializes verification of a request worktree and its
// target review revision and contributing card revisions under the project lock.
func (w *RequestWorkspaces) VerifyReviewTarget(ctx context.Context, ws store.RequestWorkspace, headRevision string, cards []domain.VerifiedCard) (worktree.VerifiedWorkspace, error) {
	unlock, err := w.lockPath(ctx, ws.ProjectRoot)
	if err != nil {
		return worktree.VerifiedWorkspace{}, err
	}
	defer unlock()
	cardRevs := make([]string, len(cards))
	for i, c := range cards {
		cardRevs[i] = c.Revision
	}
	return w.currentManager().ValidateCloseRevisions(ctx, ws, headRevision, cardRevs)
}

// FinishVerifiedReview serializes post-review target verification and
// Git ref-locked store completion under the project lock so concurrent
// worktree operations on the same project cannot collide with ref locks.
func (w *RequestWorkspaces) FinishVerifiedReview(
	ctx context.Context,
	ws store.RequestWorkspace,
	headRevision string,
	cards []domain.VerifiedCard,
	apply func() error,
) (verifyErr, lockErr error) {
	unlock, err := w.lockPath(ctx, ws.ProjectRoot)
	if err != nil {
		return err, nil
	}
	defer unlock()
	cardRevs := make([]string, len(cards))
	for i, c := range cards {
		cardRevs[i] = c.Revision
	}
	verified, err := w.currentManager().ValidateCloseRevisions(ctx, ws, headRevision, cardRevs)
	if err != nil {
		return err, nil
	}
	return nil, verified.WithLockedTip(ctx, apply)
}

// WithVerifiedDeliveryTarget serializes live Git worktree and verified-revision
// validation under the project lock and invokes apply while holding the branch
// tip lock so the revision cannot change between verification and write-ahead
// persistence.
func (w *RequestWorkspaces) WithVerifiedDeliveryTarget(
	ctx context.Context,
	ws store.RequestWorkspace,
	headRevision string,
	cards []domain.VerifiedCard,
	apply func(worktree.VerifiedWorkspace) error,
) error {
	unlock, err := w.lockPath(ctx, ws.ProjectRoot)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	defer unlock()
	cardRevs := make([]string, len(cards))
	for i, c := range cards {
		cardRevs[i] = c.Revision
	}
	verified, err := w.currentManager().ValidateCloseRevisions(ctx, ws, headRevision, cardRevs)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	return MapWorkspaceAPIError(verified.WithLockedTip(ctx, func() error {
		return apply(verified)
	}))
}

// LookupTargetBranchHead reads the current target branch commit SHA under the
// project lock without mutating repository state.
func (w *RequestWorkspaces) LookupTargetBranchHead(ctx context.Context, projectRoot, targetBranch string) (string, error) {
	return w.LookupTargetBranchHeadVerified(ctx, projectRoot, "", targetBranch)
}

// LookupTargetBranchHeadVerified verifies the pinned source repository
// common-dir and reads the current target branch commit SHA under the project
// lock without mutating repository state.
func (w *RequestWorkspaces) LookupTargetBranchHeadVerified(ctx context.Context, projectRoot, expectedCommonDir, targetBranch string) (string, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return "", MapWorkspaceAPIError(err)
	}
	defer unlock()
	sha, err := w.currentManager().LookupTargetBranchHeadVerified(ctx, projectRoot, expectedCommonDir, targetBranch)
	return sha, MapWorkspaceAPIError(err)
}

// LookupTargetBranchHeadLocked reads the current target branch commit SHA
// while the caller already holds the project workspace lock.
func (w *RequestWorkspaces) LookupTargetBranchHeadLocked(ctx context.Context, projectRoot, targetBranch string) (string, error) {
	return w.LookupTargetBranchHeadVerifiedLocked(ctx, projectRoot, "", targetBranch)
}

// LookupTargetBranchHeadVerifiedLocked verifies the pinned source repository
// common-dir and reads the current target branch commit SHA while the caller
// already holds the project workspace lock.
func (w *RequestWorkspaces) LookupTargetBranchHeadVerifiedLocked(ctx context.Context, projectRoot, expectedCommonDir, targetBranch string) (string, error) {
	sha, err := w.currentManager().LookupTargetBranchHeadVerified(ctx, projectRoot, expectedCommonDir, targetBranch)
	return sha, MapWorkspaceAPIError(err)
}

// ListDeliveryRevisionChangedFiles returns sorted repository-relative paths
// modified in baseRev..headRev under the project workspace lock.
func (w *RequestWorkspaces) ListDeliveryRevisionChangedFiles(ctx context.Context, projectRoot, baseRev, headRev string) ([]string, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return nil, MapWorkspaceAPIError(err)
	}
	defer unlock()
	files, err := w.currentManager().ListRevisionChangedFiles(ctx, projectRoot, baseRev, headRev)
	return files, MapWorkspaceAPIError(err)
}

// ListDeliveryRevisionChangedFilesLocked returns sorted repository-relative
// paths modified in baseRev..headRev while the caller already holds the project
// workspace lock.
func (w *RequestWorkspaces) ListDeliveryRevisionChangedFilesLocked(ctx context.Context, projectRoot, baseRev, headRev string) ([]string, error) {
	return w.ListDeliveryRevisionChangedFilesVerifiedLocked(ctx, projectRoot, "", baseRev, headRev)
}

// ListDeliveryRevisionChangedFilesVerifiedLocked verifies the pinned source
// repository common-dir and returns sorted repository-relative paths modified
// in baseRev..headRev while the caller already holds the project lock.
func (w *RequestWorkspaces) ListDeliveryRevisionChangedFilesVerifiedLocked(
	ctx context.Context,
	projectRoot, expectedCommonDir, baseRev, headRev string,
) ([]string, error) {
	files, err := w.currentManager().ListRevisionChangedFilesVerified(ctx, projectRoot, expectedCommonDir, baseRev, headRev)
	return files, MapWorkspaceAPIError(err)
}

// WithLockedDeliveryTargetBranch serializes under the project workspace lock
// and holds Git's verify-only ref lock on refs/heads/<targetBranch> while apply
// executes.
func (w *RequestWorkspaces) WithLockedDeliveryTargetBranch(
	ctx context.Context,
	projectRoot, targetBranch string,
	apply func(liveTargetHead string) error,
) error {
	return w.WithLockedDeliveryTargetBranchVerified(ctx, projectRoot, "", targetBranch, nil, apply)
}

// WithLockedDeliveryTargetBranchVerified serializes under the project lock,
// verifies the pinned source repository identity and ready member bindings, and
// holds Git's verify-only ref lock on refs/heads/<targetBranch> while apply runs.
func (w *RequestWorkspaces) WithLockedDeliveryTargetBranchVerified(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch string,
	members []worktree.DeliverySourceMember,
	apply func(liveTargetHead string) error,
) error {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	defer unlock()
	err = w.currentManager().WithLockedTargetBranchRefVerified(ctx, projectRoot, expectedCommonDir, targetBranch, members, apply)
	return MapWorkspaceAPIError(err)
}

// InspectDeliveryUnitGit performs read-only live Git drift inspection for one
// delivery unit under the project lock.
func (w *RequestWorkspaces) InspectDeliveryUnitGit(
	ctx context.Context,
	projectRoot, targetBranch, deliveryBranch, recordedBase, recordedHead string,
) (worktree.DeliveryUnitGitStatus, error) {
	return w.InspectDeliveryUnitGitVerified(ctx, projectRoot, "", targetBranch, deliveryBranch, recordedBase, recordedHead)
}

// InspectDeliveryUnitGitVerified verifies the pinned source repository
// common-dir and performs read-only live Git drift inspection for one delivery
// unit under the project lock.
func (w *RequestWorkspaces) InspectDeliveryUnitGitVerified(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch, deliveryBranch, recordedBase, recordedHead string,
) (worktree.DeliveryUnitGitStatus, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return worktree.DeliveryUnitGitStatus{}, MapWorkspaceAPIError(err)
	}
	defer unlock()
	status, err := w.currentManager().InspectDeliveryUnitGitVerified(ctx, projectRoot, expectedCommonDir, targetBranch, deliveryBranch, recordedBase, recordedHead)
	return status, MapWorkspaceAPIError(err)
}

// InspectDeliveryUnitGitLocked performs read-only live Git drift inspection
// for one delivery unit while the caller already holds the project lock.
func (w *RequestWorkspaces) InspectDeliveryUnitGitLocked(
	ctx context.Context,
	projectRoot, targetBranch, deliveryBranch, recordedBase, recordedHead string,
) (worktree.DeliveryUnitGitStatus, error) {
	return w.InspectDeliveryUnitGitVerifiedLocked(ctx, projectRoot, "", targetBranch, deliveryBranch, recordedBase, recordedHead)
}

// InspectDeliveryUnitGitVerifiedLocked verifies the pinned source repository
// common-dir and performs read-only live Git drift inspection while the caller
// already holds the project lock.
func (w *RequestWorkspaces) InspectDeliveryUnitGitVerifiedLocked(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch, deliveryBranch, recordedBase, recordedHead string,
) (worktree.DeliveryUnitGitStatus, error) {
	status, err := w.currentManager().InspectDeliveryUnitGitVerified(ctx, projectRoot, expectedCommonDir, targetBranch, deliveryBranch, recordedBase, recordedHead)
	return status, MapWorkspaceAPIError(err)
}

// VerifyDeliveryGroupRepoLocked checks that projectRoot's canonical Git
// common-dir matches expectedCommonDir (when non-empty) and matches every
// ready member's pinned workspace identity while holding WithProjectLock.
func (w *RequestWorkspaces) VerifyDeliveryGroupRepoLocked(
	ctx context.Context,
	projectRoot, expectedCommonDir string,
	members []worktree.DeliverySourceMember,
) error {
	return MapWorkspaceAPIError(w.currentManager().VerifyDeliveryGroupRepoIdentity(ctx, projectRoot, expectedCommonDir, members))
}

// WithProjectLock serializes a multi-step local Git + SQLite preparation
// sequence (such as re-reading/reconciling crash-recovery ref intents and
// assembling a delivery unit) under one continuous per-project workspace lock.
func (w *RequestWorkspaces) WithProjectLock(ctx context.Context, projectRoot string, fn func() error) error {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	defer unlock()
	return fn()
}

// AssembleDeliveryUnitLocked runs worktree.Manager.AssembleDeliveryUnit while
// the caller already holds the project workspace lock via WithProjectLock.
func (w *RequestWorkspaces) AssembleDeliveryUnitLocked(
	ctx context.Context,
	in worktree.AssembleDeliveryUnitInput,
	commit func(worktree.AssembleDeliveryUnitResult) error,
) (worktree.AssembleDeliveryUnitResult, error) {
	res, err := w.currentManager().AssembleDeliveryUnit(ctx, in, commit)
	return res, MapWorkspaceAPIError(err)
}

// ReconcileDeliveryUnitRefIntentLocked verifies the pinned source repository
// identity and reconciles a persisted crash-recovery ref transition intent
// while the caller already holds WithProjectLock.
func (w *RequestWorkspaces) ReconcileDeliveryUnitRefIntentLocked(
	ctx context.Context,
	projectRoot, expectedCommonDir string,
	members []worktree.DeliverySourceMember,
	intent store.DeliveryUnitRefIntent,
) error {
	return MapWorkspaceAPIError(w.currentManager().ReconcileDeliveryUnitRefIntentVerified(ctx, projectRoot, expectedCommonDir, members, intent))
}

// AssembleDeliveryUnit serializes isolated local Git preparation for one
// delivery unit under the project lock and commits SQLite state under Git
// verify-only ref locks.
func (w *RequestWorkspaces) AssembleDeliveryUnit(
	ctx context.Context,
	in worktree.AssembleDeliveryUnitInput,
	commit func(worktree.AssembleDeliveryUnitResult) error,
) (worktree.AssembleDeliveryUnitResult, error) {
	var res worktree.AssembleDeliveryUnitResult
	err := w.WithProjectLock(ctx, in.ProjectRoot, func() error {
		var asmErr error
		res, asmErr = w.AssembleDeliveryUnitLocked(ctx, in, commit)
		return asmErr
	})
	return res, err
}

// VerifyDeliveryUnit serializes live Git validation of target branch base,
// delivery branch tip, ancestry, and member request worktrees under the
// project lock.
func (w *RequestWorkspaces) VerifyDeliveryUnit(
	ctx context.Context,
	projectRoot, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []worktree.DeliverySourceMember,
) (worktree.VerifiedDeliveryUnitGit, error) {
	return w.VerifyDeliveryUnitWithBinding(ctx, projectRoot, "", targetBranch, deliveryBranch, expectedBase, expectedHead, members)
}

// VerifyDeliveryUnitWithBinding verifies the pinned source repository
// common-dir and validates target branch base, delivery branch tip, ancestry,
// and member request worktrees under the project lock.
func (w *RequestWorkspaces) VerifyDeliveryUnitWithBinding(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []worktree.DeliverySourceMember,
) (worktree.VerifiedDeliveryUnitGit, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return worktree.VerifiedDeliveryUnitGit{}, MapWorkspaceAPIError(err)
	}
	defer unlock()
	verified, err := w.currentManager().VerifyDeliveryUnitWithBinding(ctx, projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead, members, nil)
	return verified, MapWorkspaceAPIError(err)
}

// ReconcileDeliveryUnitRefIntent reconciles a persisted crash-recovery ref
// transition intent under the project workspace lock without touching foreign
// branch tips or symbolic refs.
func (w *RequestWorkspaces) ReconcileDeliveryUnitRefIntent(ctx context.Context, projectRoot string, intent store.DeliveryUnitRefIntent) error {
	return w.WithProjectLock(ctx, projectRoot, func() error {
		return w.ReconcileDeliveryUnitRefIntentLocked(ctx, projectRoot, "", nil, intent)
	})
}

// WithVerifiedDeliveryUnit serializes live delivery unit Git verification under
// the project lock and invokes apply while holding verify-only Git ref locks on
// both target_branch and delivery_branch.
func (w *RequestWorkspaces) WithVerifiedDeliveryUnit(
	ctx context.Context,
	projectRoot, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []worktree.DeliverySourceMember,
	apply func(worktree.VerifiedDeliveryUnitGit) error,
) error {
	return w.WithVerifiedDeliveryUnitWithBinding(
		ctx, projectRoot, "", targetBranch, deliveryBranch, expectedBase, expectedHead, members, nil, apply,
	)
}

// WithVerifiedDeliveryUnitAndPrerequisites serializes live Git verification of
// the target unit AND its entire transitive prerequisite dependency chain under
// the project lock and invokes apply while holding verify-only Git ref locks on
// target_branch, delivery_branch, and every prerequisite delivery branch.
func (w *RequestWorkspaces) WithVerifiedDeliveryUnitAndPrerequisites(
	ctx context.Context,
	projectRoot, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []worktree.DeliverySourceMember,
	prereqs []worktree.DeliveryUnitPrerequisiteRef,
	apply func(worktree.VerifiedDeliveryUnitGit) error,
) error {
	return w.WithVerifiedDeliveryUnitWithBinding(
		ctx, projectRoot, "", targetBranch, deliveryBranch, expectedBase, expectedHead, members, prereqs, apply,
	)
}

// WithVerifiedDeliveryUnitWithBinding verifies the pinned source repository
// common-dir and serializes live Git verification of the target unit AND its
// entire transitive prerequisite dependency chain under the project lock,
// invoking apply while holding verify-only Git ref locks on target_branch,
// delivery_branch, and every prerequisite delivery branch.
func (w *RequestWorkspaces) WithVerifiedDeliveryUnitWithBinding(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []worktree.DeliverySourceMember,
	prereqs []worktree.DeliveryUnitPrerequisiteRef,
	apply func(worktree.VerifiedDeliveryUnitGit) error,
) error {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	defer unlock()
	verified, err := w.currentManager().VerifyDeliveryUnitWithBinding(
		ctx, projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead, members, prereqs,
	)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	return MapWorkspaceAPIError(verified.WithLockedRefs(ctx, func() error {
		return apply(verified)
	}))
}

// WithDeliveryUnitCheckout creates a clean ephemeral detached checkout for
// running verification checks/review without holding the project lock while
// checks execute, serializing both checkout creation and owned cleanup strictly
// under the project lock. If re-acquiring the project lock times out, cleanup
// is skipped rather than running unlocked.
func (w *RequestWorkspaces) WithDeliveryUnitCheckout(
	ctx context.Context,
	verified worktree.VerifiedDeliveryUnitGit,
	fn func(workdir string) error,
) error {
	unlock, err := w.lockPath(ctx, verified.ProjectRoot)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	workdir, cleanup, err := w.currentManager().CreateDeliveryUnitCheckout(ctx, verified)
	unlock()
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	fnErr := fn(workdir)
	if errors.Is(fnErr, acp.ErrCleanupPending) {
		return fnErr
	}
	timeout := w.checkoutCleanupLockTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	cleanCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	relock, lockErr := w.lockPath(cleanCtx, verified.ProjectRoot)
	if lockErr == nil {
		cleanup()
		relock()
	}
	return fnErr
}

// WithProjectWorkspaceLock acquires the per-project workspace lock around fn
// so callers that also acquire the per-project delivery policy lock follow the
// canonical lock order: workspace lock -> delivery policy lock.
func (w *RequestWorkspaces) WithProjectWorkspaceLock(ctx context.Context, projectRoot string, fn func() error) error {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// InspectMergeTrainRepoIdentityUnlocked inspects projectRoot when the caller
// already holds WithProjectWorkspaceLock(projectRoot).
func (w *RequestWorkspaces) InspectMergeTrainRepoIdentityUnlocked(ctx context.Context, projectRoot string) (worktree.MergeTrainRepoIdentity, error) {
	return worktree.InspectMergeTrainRepoIdentity(ctx, projectRoot)
}

// InspectMergeTrainRepoIdentity resolves canonical repo_common_dir and
// privacy-safe QueueKey for projectRoot under the per-project workspace lock.
// Returns underlying worktree errors intact so worker-side callers can classify
// permanent repository errors; API callers map them via MapWorkspaceAPIError.
func (w *RequestWorkspaces) InspectMergeTrainRepoIdentity(ctx context.Context, projectRoot string) (worktree.MergeTrainRepoIdentity, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return worktree.MergeTrainRepoIdentity{}, err
	}
	defer unlock()
	return worktree.InspectMergeTrainRepoIdentity(ctx, projectRoot)
}

// ReadMergeTrainTargetHead returns the live refs/heads/<targetBranch> SHA under
// the per-project workspace lock. Returns underlying worktree errors intact so
// MergeTrainService can classify permanent preparation failures vs transient errors.
func (w *RequestWorkspaces) ReadMergeTrainTargetHead(ctx context.Context, projectRoot, expectedCommonDir, targetBranch string) (string, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return "", err
	}
	defer unlock()
	return w.currentManager().ReadMergeTrainTargetHead(ctx, projectRoot, expectedCommonDir, targetBranch)
}

// ReadMergeTrainTargetHeadUnlocked reads targetBranch head when the caller
// already holds WithProjectWorkspaceLock(projectRoot).
func (w *RequestWorkspaces) ReadMergeTrainTargetHeadUnlocked(ctx context.Context, projectRoot, expectedCommonDir, targetBranch string) (string, error) {
	return w.currentManager().ReadMergeTrainTargetHead(ctx, projectRoot, expectedCommonDir, targetBranch)
}

// FetchMergeTrainRemoteBranch fetches remote targetBranch into projectRoot's
// object store without mutating any local branch or working tree, preserving
// underlying worktree errors for permanent-vs-transient classification.
func (w *RequestWorkspaces) FetchMergeTrainRemoteBranch(ctx context.Context, projectRoot, expectedCommonDir, remote, targetBranch string) (string, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return "", err
	}
	defer unlock()
	return w.currentManager().FetchRemoteBranchIntoObjectDB(ctx, projectRoot, expectedCommonDir, remote, targetBranch)
}

// AssembleMergeTrainCandidate serializes isolated candidate assembly under the
// per-project workspace lock, preserving worktree sentinel errors for internal
// permanent-vs-transient error classification in MergeTrainService.
func (w *RequestWorkspaces) AssembleMergeTrainCandidate(
	ctx context.Context,
	in worktree.AssembleMergeTrainCandidateInput,
	commit func(worktree.AssembleDeliveryUnitResult) error,
) (worktree.AssembleDeliveryUnitResult, error) {
	unlock, err := w.lockPath(ctx, in.ProjectRoot)
	if err != nil {
		return worktree.AssembleDeliveryUnitResult{}, err
	}
	defer unlock()
	return w.currentManager().AssembleMergeTrainCandidate(ctx, in, commit)
}

// VerifyMergeTrainCandidate validates live candidate branch and member
// provenance under the per-project workspace lock.
func (w *RequestWorkspaces) VerifyMergeTrainCandidate(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	member worktree.DeliverySourceMember,
	checkLocalTargetBranch bool,
) (worktree.VerifiedDeliveryUnitGit, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return worktree.VerifiedDeliveryUnitGit{}, MapWorkspaceAPIError(err)
	}
	defer unlock()
	verified, err := w.currentManager().VerifyMergeTrainCandidate(
		ctx, projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead, member, checkLocalTargetBranch,
	)
	return verified, MapWorkspaceAPIError(err)
}

// ReadRequest executes a request read, verifying the live bound branch tip in
// Git for open all-cards-accepted requests and attaching the project's live
// verifier policy so close and check readiness match Git ValidateCloseRevisions
// and run-checks admission.
func (w *RequestWorkspaces) ReadRequest(ctx context.Context, target store.RequestTarget, q store.RequestQuery) (any, error) {
	switch target.Action {
	case "show", "result", "checks", "review-budget":
		if hint, ok := w.ResolveVerifiedCandidateHint(ctx, target.RequestID); ok {
			q.ResolvedCandidate = hint
		}
		if projectID, err := w.store.RequestProjectID(ctx, target.RequestID); err == nil && projectID != "" {
			if target.Action != "review-budget" {
				q.AcceptancePolicy = w.acceptanceCheckPolicyForProject(projectID)
			}
			if target.Action == "show" || target.Action == "review-budget" {
				q.ReviewPolicy = w.reviewPolicyForProject(projectID)
			}
		}
	case "list":
		if q.ProjectID != "" {
			q.AcceptancePolicy = w.acceptanceCheckPolicyForProject(q.ProjectID)
		}
		if probes, err := w.store.ListCandidateRevisionProbeInputs(ctx, q.ProjectID); err == nil && len(probes) > 0 {
			m := w.currentManager()
			resolved := make(map[string]store.CandidateRevisionHint, len(probes))
			for _, p := range probes {
				if tip, vErr := m.VerifyCandidateTipForCards(ctx, p.Workspace, p.CardRevs); vErr == nil && tip != "" {
					resolved[p.RequestID] = store.CandidateRevisionHint{Revision: tip}
				} else {
					resolved[p.RequestID] = store.CandidateRevisionHint{Invalid: true}
				}
			}
			if len(resolved) > 0 {
				q.ResolvedCandidates = resolved
			}
		}
	}
	return w.store.ReadRequest(ctx, target, q)
}

// ResolveVerifiedCandidateHint returns the Git-verified bound branch tip (or
// Invalid=true when the bound branch fails candidate-tip verification) for an
// open all-cards-accepted request.
func (w *RequestWorkspaces) ResolveVerifiedCandidateHint(ctx context.Context, requestID string) (store.CandidateRevisionHint, bool) {
	probe, needed, err := w.store.CandidateRevisionProbeInput(ctx, requestID)
	if err != nil || !needed {
		return store.CandidateRevisionHint{}, false
	}
	tip, err := w.currentManager().VerifyCandidateTipForCards(ctx, probe.Workspace, probe.CardRevs)
	if err != nil || tip == "" {
		return store.CandidateRevisionHint{Invalid: true}, true
	}
	return store.CandidateRevisionHint{Revision: tip}, true
}

func needsReviewPolicyForMutation(target store.RequestTarget, in store.RequestInput) bool {
	switch target.Action {
	case "request-review", "review-continue", "review-pause", "review-pause-clear":
		return true
	case "move":
		return target.Actor == domain.RequestOwner || in.ReviewAction == domain.CardReviewActionAccept
	default:
		return false
	}
}

func (w *RequestWorkspaces) resolveInitialMutatePolicies(ctx context.Context, target store.RequestTarget, in *store.RequestInput) (*store.ReviewPolicy, *store.AcceptanceCheckPolicy) {
	if target.Action == "create" && in.RequirePlanApproval && !w.HasActiveNativeResearch(in.ProjectID) {
		in.ResearchUnavailable = true
	}
	var policy *store.ReviewPolicy
	var checksPolicy *store.AcceptanceCheckPolicy
	if needsReviewPolicyForMutation(target, *in) {
		if projectID, err := w.store.RequestProjectID(ctx, target.RequestID); err == nil {
			policy = w.reviewPolicyForProject(projectID)
		} else {
			policy = &store.ReviewPolicy{Unavailable: true}
		}
	}
	if target.Action == "run-checks" {
		if projectID, err := w.store.RequestProjectID(ctx, target.RequestID); err == nil {
			checksPolicy = w.acceptanceCheckPolicyForProject(projectID)
		} else {
			checksPolicy = &store.AcceptanceCheckPolicy{Unavailable: true}
		}
	}
	return policy, checksPolicy
}

// MutateRequest executes a request API mutation, preserving authorization and
// receipt replay before Git side effects and enforcing worktree preparation and
// revision validation for start, move, request-review, and close.
func (w *RequestWorkspaces) MutateRequest(ctx context.Context, target store.RequestTarget, key string, in store.RequestInput) (store.Result, error) {
	callerPinnedBinding := in.ExpectedBindingVersion > 0
	policy, checksPolicy := w.resolveInitialMutatePolicies(ctx, target, &in)
	plan, err := w.store.PrepareRequestMutationWithPolicies(ctx, target, key, in, policy, checksPolicy)
	if err != nil {
		return store.Result{}, err
	}
	if plan.Replay != nil {
		return *plan.Replay, nil
	}
	if !plan.NeedsWorkspaceOp {
		if policy != nil || checksPolicy != nil {
			return w.store.MutateRequestVerified(ctx, target, key, in, &store.RequestCommitGuard{
				ReviewPolicy:     policy,
				AcceptancePolicy: checksPolicy,
			})
		}
		return w.store.MutateRequest(ctx, target, key, in)
	}
	if w.beforeMutateLockHook != nil {
		w.beforeMutateLockHook(target)
	}
	unlock, err := w.lockPath(ctx, plan.ProjectRoot)
	if err != nil {
		return store.Result{}, MapWorkspaceAPIError(err)
	}
	defer unlock()
	if target.Action == "create" && in.RequirePlanApproval {
		unavail, observedBindingVer, rErr := w.resolveSynchronizedResearchForCreate(ctx, in.ProjectID, in.ExpectedBindingVersion)
		if rErr != nil {
			return store.Result{}, MapWorkspaceAPIError(rErr)
		}
		in.ResearchUnavailable = unavail
		if !callerPinnedBinding && observedBindingVer > 0 {
			in.ExpectedBindingVersion = observedBindingVer
		}
	}
	if needsReviewPolicyForMutation(target, in) {
		policy = w.reviewPolicyForProject(plan.ProjectID)
	}
	if target.Action == "run-checks" {
		checksPolicy = w.acceptanceCheckPolicyForProject(plan.ProjectID)
	}
	plan, err = w.store.PrepareRequestMutationWithPolicies(ctx, target, key, in, policy, checksPolicy)
	if err != nil {
		return store.Result{}, err
	}
	if plan.Replay != nil {
		return *plan.Replay, nil
	}
	if !plan.NeedsWorkspaceOp {
		return w.store.MutateRequestVerified(ctx, target, key, in, &store.RequestCommitGuard{
			ReviewPolicy:     policy,
			AcceptancePolicy: checksPolicy,
		})
	}
	return w.executeWorkspaceMutation(ctx, target, key, in, plan, policy, checksPolicy)
}

func (w *RequestWorkspaces) executeWorkspaceMutation(
	ctx context.Context,
	target store.RequestTarget,
	key string,
	in store.RequestInput,
	plan store.RequestMutationPlan,
	policy *store.ReviewPolicy,
	checksPolicy *store.AcceptanceCheckPolicy,
) (store.Result, error) {
	var verified worktree.VerifiedWorkspace
	var err error
	switch plan.Action {
	case "create":
		return w.executeCreateWithBasePin(ctx, target, key, in, plan, policy, checksPolicy)
	case "follow-up":
		repoCommonDir, vErr := w.currentManager().VerifyFollowUpParentRevision(
			ctx, plan.ProjectRoot, plan.Workspace.RepoCommonDir, plan.Workspace.BaseRevision, plan.EffectiveRevision,
		)
		if vErr != nil {
			return store.Result{}, MapWorkspaceAPIError(vErr)
		}
		hasACPDev := plan.HasACPBinding || w.hasConfiguredACPProject(plan.ProjectID)
		return w.store.MutateRequestVerified(ctx, target, key, in, &store.RequestCommitGuard{
			ProjectDirectOnly:      w.isProjectDirectOnly(plan.ProjectID),
			ProjectHasACPDeveloper: &hasACPDev,
			VerifiedFollowUpParent: &store.VerifiedFollowUpParent{
				ParentRequestID: target.RequestID,
				ProjectID:       plan.ProjectID,
				ResultRevision:  plan.EffectiveRevision,
				BaseRevision:    plan.Workspace.BaseRevision,
				RepoCommonDir:   repoCommonDir,
				ProjectRoot:     plan.ProjectRoot,
			},
		})
	case "start":
		verified, err = w.currentManager().Prepare(ctx, target.RequestID, plan.ProjectRoot)
	case "move":
		verified, err = w.verifyMoveRevision(ctx, plan)
	case "review-pause", "review-pause-clear":
		return w.executeReviewPauseWorkspaceMutation(ctx, target, key, in, plan, policy, checksPolicy)
	case "close", "request-review", "review-continue", "run-checks":
		cardRevs := make([]string, len(plan.CloseCards))
		for i, c := range plan.CloseCards {
			cardRevs[i] = c.Revision
		}
		verified, err = w.currentManager().ValidateCloseRevisions(ctx, plan.Workspace, in.Revision, cardRevs)
	default:
		return w.store.MutateRequestVerified(ctx, target, key, in, &store.RequestCommitGuard{
			ReviewPolicy:     policy,
			AcceptancePolicy: checksPolicy,
		})
	}
	if err != nil {
		return store.Result{}, MapWorkspaceAPIError(err)
	}
	guard := &store.RequestCommitGuard{
		RequireReadyWorkspace: true,
		ExpectedWorkspace:     &verified.Binding,
		ExpectedMoveRevision:  plan.EffectiveRevision,
		ExpectedCloseCards:    plan.CloseCards,
		ReviewPolicy:          policy,
		AcceptancePolicy:      checksPolicy,
	}
	if plan.Action == "start" {
		return w.store.MutateRequestVerified(ctx, target, key, in, guard)
	}
	var result store.Result
	err = verified.WithLockedTip(ctx, func() error {
		if plan.Action == "move" && plan.VerifyCandidateTip && len(plan.CloseCards) > 0 {
			cardRevs := make([]string, len(plan.CloseCards))
			for i, c := range plan.CloseCards {
				cardRevs[i] = c.Revision
			}
			tip, tipErr := w.currentManager().VerifyCandidateTipForCards(ctx, verified.Binding, cardRevs)
			if tipErr != nil {
				return tipErr
			}
			if tip == "" {
				return worktree.ErrWorkspaceNotReady
			}
			guard.VerifiedCandidateHead = tip
			guard.ExpectedAcceptedCards = plan.CloseCards
		}
		var writeErr error
		result, writeErr = w.store.MutateRequestVerified(ctx, target, key, in, guard)
		return writeErr
	})
	return result, MapWorkspaceAPIError(err)
}

func (w *RequestWorkspaces) executeReviewPauseWorkspaceMutation(
	ctx context.Context,
	target store.RequestTarget,
	key string,
	in store.RequestInput,
	plan store.RequestMutationPlan,
	policy *store.ReviewPolicy,
	checksPolicy *store.AcceptanceCheckPolicy,
) (store.Result, error) {
	guard := &store.RequestCommitGuard{
		ReviewPolicy:     policy,
		AcceptancePolicy: checksPolicy,
	}
	verified, err := w.currentManager().Verify(ctx, plan.Workspace)
	if err != nil {
		guard.VerifiedCandidateHeadInvalid = true
		res, mErr := w.store.MutateRequestVerified(ctx, target, key, in, guard)
		return res, MapWorkspaceAPIError(mErr)
	}
	var result store.Result
	err = verified.WithLockedTip(ctx, func() error {
		if plan.VerifyCandidateTip {
			liveCards, allReady, cErr := w.store.ReadyCandidateCardsForPause(ctx, target.RequestID)
			if cErr != nil {
				return cErr
			}
			if allReady && len(liveCards) > 0 {
				cardRevs := make([]string, len(liveCards))
				for i, c := range liveCards {
					cardRevs[i] = c.Revision
				}
				if tip, tipErr := w.currentManager().VerifyCandidateTipForCards(ctx, verified.Binding, cardRevs); tipErr == nil && tip != "" {
					guard.VerifiedCandidateHead = tip
					guard.ExpectedAcceptedCards = liveCards
				} else {
					guard.VerifiedCandidateHeadInvalid = true
				}
			}
		}
		var writeErr error
		result, writeErr = w.store.MutateRequestVerified(ctx, target, key, in, guard)
		return writeErr
	})
	return result, MapWorkspaceAPIError(err)
}

// ProjectReviewMaxRounds returns a read-only map of configured revmux max_rounds
// by project ID for compact Kanban budget projections without Git calls,
// matching reviewPolicy's runtime snapshot and SetReviewPolicies precedence.
func (w *RequestWorkspaces) ProjectReviewMaxRounds() map[string]int {
	if w == nil {
		return nil
	}
	w.policiesMu.RLock()
	rt := w.runtime
	policies := w.reviewPolicies
	w.policiesMu.RUnlock()
	var src map[string]store.ReviewPolicy
	if rt != nil {
		if snap := rt.Snapshot(); snap != nil {
			src = snap.ReviewPolicies
		}
	}
	if src == nil {
		src = policies
	}
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]int, len(src))
	for projID, p := range src {
		if p.MaxRounds > 0 {
			out[projID] = p.MaxRounds
		}
	}
	return out
}

func (w *RequestWorkspaces) isProjectDirectOnly(projectID string) bool {
	rt := w.currentRuntime()
	if rt == nil {
		return false
	}
	snap := rt.Snapshot()
	if snap == nil || !snap.ACPLoaded {
		return false
	}
	if proj, ok := snap.Resolved.Config.Projects[projectID]; ok {
		return !proj.HasCoordinator()
	}
	if proj, ok := snap.BaseConfig.Projects[projectID]; ok {
		return !proj.HasCoordinator()
	}
	return false
}

func (w *RequestWorkspaces) hasConfiguredACPProject(projectID string) bool {
	rt := w.currentRuntime()
	if rt == nil {
		return false
	}
	snap := rt.Snapshot()
	if snap == nil {
		return false
	}
	if _, ok := snap.Resolved.Config.Projects[projectID]; ok {
		return true
	}
	_, ok := snap.BaseConfig.Projects[projectID]
	return ok
}

func dirLooksLikeGitRepository(dir string) bool {
	// Bare repository markers inside dir itself.
	if _, err := os.Lstat(filepath.Join(dir, "HEAD")); err == nil {
		if st, err := os.Stat(filepath.Join(dir, "objects")); err == nil && st.IsDir() {
			return true
		}
	}
	// Walk upward for any .git file/dir marker so nested subdirectories inside a
	// broken/unborn Git checkout are never misclassified as non-Git directories.
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func (w *RequestWorkspaces) allowUnpinnedManualNonGitCreate(in store.RequestInput, plan store.RequestMutationPlan, vErr error) bool {
	if in.ExecutionMode == domain.ExecutionModeDirect {
		return false
	}
	if in.ExpectedHead != "" || plan.HasACPBinding || w.hasConfiguredACPProject(plan.ProjectID) {
		return false
	}
	if !errors.Is(vErr, worktree.ErrInvalidRepository) {
		return false
	}
	st, statErr := os.Stat(plan.ProjectRoot)
	if statErr != nil || !st.IsDir() {
		return false
	}
	// Reject Git checkouts whose HEAD/metadata could not be verified (unborn HEAD,
	// damaged .git, unreadable objects); allow unpinned fallback ONLY for
	// positively non-Git directories.
	return !dirLooksLikeGitRepository(plan.ProjectRoot)
}

func (w *RequestWorkspaces) executeCreateWithBasePin(
	ctx context.Context,
	target store.RequestTarget,
	key string,
	in store.RequestInput,
	plan store.RequestMutationPlan,
	policy *store.ReviewPolicy,
	checksPolicy *store.AcceptanceCheckPolicy,
) (store.Result, error) {
	if in.ExecutionMode == domain.ExecutionModeDirect && !plan.HasACPBinding && !w.hasConfiguredACPProject(plan.ProjectID) {
		return store.Result{}, domain.Conflict("direct execution mode requires a configured ACP developer profile for the project")
	}
	baseRev, repoCommonDir, _, vErr := w.currentManager().InspectCreateBase(ctx, plan.ProjectRoot)
	guard := &store.RequestCommitGuard{
		ReviewPolicy:      policy,
		AcceptancePolicy:  checksPolicy,
		ProjectDirectOnly: w.isProjectDirectOnly(plan.ProjectID),
	}
	if vErr != nil {
		if !w.allowUnpinnedManualNonGitCreate(in, plan, vErr) {
			return store.Result{}, MapWorkspaceAPIError(vErr)
		}
		guard.ExpectedUnpinnedRoot = plan.ProjectRoot
	} else {
		if plan.HasACPBinding && plan.BoundRepoCommonDir != "" && repoCommonDir != plan.BoundRepoCommonDir {
			return store.Result{}, domain.Conflict("project repository identity changed")
		}
		if in.ExpectedHead != "" && baseRev != in.ExpectedHead {
			return store.Result{}, domain.Conflict("repository HEAD does not match expected_head")
		}
		guard.VerifiedCreateBase = &store.VerifiedCreateBase{
			ProjectID:     plan.ProjectID,
			ProjectRoot:   plan.ProjectRoot,
			BaseRevision:  baseRev,
			RepoCommonDir: repoCommonDir,
		}
	}
	return w.store.MutateRequestVerified(ctx, target, key, in, guard)
}

func (w *RequestWorkspaces) VerifyCandidateReviewTip(ctx context.Context, requestID, revision string) error {
	if w == nil || w.store == nil || !domain.ValidGitRevision(revision) {
		return nil
	}
	ws, ok, err := w.store.RequestWorkspace(ctx, requestID)
	if err != nil {
		return err
	}
	if !ok || ws.State != store.RequestWorkspaceReady {
		return nil
	}
	unlock, err := w.lockPath(ctx, ws.ProjectRoot)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	defer unlock()
	verified, err := w.currentManager().Verify(ctx, ws)
	if err != nil {
		return MapWorkspaceAPIError(err)
	}
	if verified.BranchRevision != revision {
		return domain.Conflict("candidate_review requires the card revision to match the current worktree branch tip")
	}
	return nil
}

func (w *RequestWorkspaces) verifyMoveRevision(ctx context.Context, plan store.RequestMutationPlan) (worktree.VerifiedWorkspace, error) {
	if plan.RequireTip {
		return w.currentManager().ValidateResultRevision(ctx, plan.Workspace, plan.EffectiveRevision)
	}
	verified, err := w.currentManager().Verify(ctx, plan.Workspace)
	if err != nil {
		return worktree.VerifiedWorkspace{}, err
	}
	if err := w.currentManager().ValidateCardRevision(ctx, plan.Workspace, verified.BranchRevision, plan.EffectiveRevision); err != nil {
		return worktree.VerifiedWorkspace{}, err
	}
	return verified, nil
}

var workspaceErrorMappings = []struct {
	sentinel error
	invalid  bool
	message  string
}{
	{worktree.ErrInvalidInput, true, "invalid request workspace or revision"},
	{worktree.ErrNoSubmittedWork, false, "submitted revision has no commits beyond pinned base"},
	{worktree.ErrWorkspaceAmbiguous, false, "request worktree state is ambiguous"},
	{worktree.ErrActivityOutputLimit, false, "candidate worktree has too many untracked files to inspect safely; clean your build artifacts or reduce untracked files before submit-candidate"},
	{worktree.ErrIgnoredCandidateFiles, false, "candidate worktree contains ignored or excluded files; remove ignored artifacts or stage them explicitly before submit-candidate"},
	{worktree.ErrCandidateStagingRejected, false, "candidate worktree contains files that failed git line-ending or encoding conversion; fix line endings or encoding before submit-candidate"},
	{worktree.ErrUnsafePath, false, "request workspace path is unsafe or overlaps private state"},
	{worktree.ErrInvalidRepository, false, "project root is not a valid git repository with a committed base"},
	{worktree.ErrRepositoryMismatch, false, "project repository identity changed"},
	{worktree.ErrBranchCollision, false, "request git branch already exists or collides"},
	{worktree.ErrWorkspaceCollision, false, "request worktree path already exists"},
	{worktree.ErrWorkspaceLost, false, "request worktree is missing"},
	{worktree.ErrWorkspaceReplaced, false, "request worktree was replaced or tampered with"},
	{worktree.ErrBranchMismatch, false, "request worktree is not on its bound git branch"},
	{worktree.ErrAncestryViolation, false, "submitted revision does not belong to the request base ancestry"},
	{worktree.ErrBaseRevisionChanged, false, "target branch base revision changed; re-prepare and re-verify delivery unit"},
	{worktree.ErrRevisionMismatch, false, "submitted revision does not match the verified request branch tip"},
	{worktree.ErrWorkspaceNotReady, false, "request workspace is not ready"},
}

// MapWorkspaceAPIError maps internal worktree errors into sanitized public
// domain errors without leaking filesystem paths or repository internals.
func MapWorkspaceAPIError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &domain.Error{Code: "timeout", Message: "request workspace operation timed out"}
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var dErr *domain.Error
	if errors.As(err, &dErr) {
		return err
	}
	for _, m := range workspaceErrorMappings {
		if errors.Is(err, m.sentinel) {
			if m.invalid {
				return domain.Invalid(m.message)
			}
			return domain.Conflict(m.message)
		}
	}
	return err
}

// SafeWorkspaceReason maps a worktree error into a path-free, secret-free
// owner-visible explanation suitable for request channel block notices.
func SafeWorkspaceReason(err error) string {
	if err == nil {
		return ""
	}
	var dErr *domain.Error
	if errors.As(err, &dErr) {
		return dErr.Message
	}
	for _, m := range workspaceErrorMappings {
		if errors.Is(err, m.sentinel) {
			return m.message
		}
	}
	return "request workspace verification failed"
}
