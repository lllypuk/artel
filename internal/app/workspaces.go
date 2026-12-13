package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// RequestWorkspaces coordinates serialized preparation, verification, and
// revision-checked mutations for per-request Git worktrees across ACP workers
// and the local HTTP API.
type RequestWorkspaces struct {
	store   *store.Store
	manager worktree.Manager
	mu      sync.Mutex
	locks   map[string]chan struct{}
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

// GrantDirectory returns the per-daemon temporary directory holding assignment
// credentials, scoped to dataDir and the store's unique instance ID.
func GrantDirectory(dataDir, instance string) string {
	key := sha256.Sum256([]byte(dataDir + "\x00" + instance))
	return filepath.Join(os.TempDir(), fmt.Sprintf("artel-acp-%x", key[:16]))
}

// WorkspaceTimeout bounds manual workspace operations, including queueing
// behind another operation on the same project.
const WorkspaceTimeout = 90 * time.Second

func (w *RequestWorkspaces) lockPath(ctx context.Context, projectRoot string) (func(), error) {
	w.mu.Lock()
	slot := w.locks[projectRoot]
	if slot == nil {
		slot = make(chan struct{}, 1)
		w.locks[projectRoot] = slot
	}
	w.mu.Unlock()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Prepare ensures the request's linked Git worktree and branch are pinned,
// created, and verified under a per-project lock without altering dirty edits.
func (w *RequestWorkspaces) Prepare(ctx context.Context, requestID, projectRoot string) (worktree.VerifiedWorkspace, error) {
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return worktree.VerifiedWorkspace{}, err
	}
	defer unlock()
	return w.manager.Prepare(ctx, requestID, projectRoot)
}

// MutateRequest executes a request API mutation, preserving authorization and
// receipt replay before Git side effects and enforcing worktree preparation and
// revision validation for start, move, and close.
func (w *RequestWorkspaces) MutateRequest(ctx context.Context, target store.RequestTarget, key string, in store.RequestInput) (store.Result, error) {
	plan, err := w.store.PrepareRequestMutation(ctx, target, key, in)
	if err != nil {
		return store.Result{}, err
	}
	if plan.Replay != nil {
		return *plan.Replay, nil
	}
	if !plan.NeedsWorkspaceOp {
		return w.store.MutateRequest(ctx, target, key, in)
	}
	unlock, err := w.lockPath(ctx, plan.ProjectRoot)
	if err != nil {
		return store.Result{}, MapWorkspaceAPIError(err)
	}
	defer unlock()
	plan, err = w.store.PrepareRequestMutation(ctx, target, key, in)
	if err != nil {
		return store.Result{}, err
	}
	if plan.Replay != nil {
		return *plan.Replay, nil
	}
	if !plan.NeedsWorkspaceOp {
		return w.store.MutateRequest(ctx, target, key, in)
	}
	return w.executeWorkspaceMutation(ctx, target, key, in, plan)
}

func (w *RequestWorkspaces) executeWorkspaceMutation(ctx context.Context, target store.RequestTarget, key string, in store.RequestInput, plan store.RequestMutationPlan) (store.Result, error) {
	switch plan.Action {
	case "start":
		verified, err := w.manager.Prepare(ctx, target.RequestID, plan.ProjectRoot)
		if err != nil {
			return store.Result{}, MapWorkspaceAPIError(err)
		}
		guard := &store.RequestCommitGuard{
			RequireReadyWorkspace: true,
			ExpectedWorkspace:     &verified.Binding,
		}
		return w.store.MutateRequestVerified(ctx, target, key, in, guard)
	case "move":
		verified, err := w.verifyMoveRevision(ctx, plan)
		if err != nil {
			return store.Result{}, MapWorkspaceAPIError(err)
		}
		guard := &store.RequestCommitGuard{
			RequireReadyWorkspace: true,
			ExpectedWorkspace:     &verified.Binding,
		}
		return w.store.MutateRequestVerified(ctx, target, key, in, guard)
	case "close":
		cardRevs := make([]string, len(plan.CloseCards))
		for i, c := range plan.CloseCards {
			cardRevs[i] = c.Revision
		}
		verified, err := w.manager.ValidateCloseRevisions(ctx, plan.Workspace, in.Revision, cardRevs)
		if err != nil {
			return store.Result{}, MapWorkspaceAPIError(err)
		}
		guard := &store.RequestCommitGuard{
			RequireReadyWorkspace: true,
			ExpectedWorkspace:     &verified.Binding,
			ExpectedCloseCards:    plan.CloseCards,
		}
		return w.store.MutateRequestVerified(ctx, target, key, in, guard)
	default:
		return w.store.MutateRequest(ctx, target, key, in)
	}
}

func (w *RequestWorkspaces) verifyMoveRevision(ctx context.Context, plan store.RequestMutationPlan) (worktree.VerifiedWorkspace, error) {
	if plan.RequireTip {
		return w.manager.ValidateResultRevision(ctx, plan.Workspace, plan.EffectiveRevision)
	}
	verified, err := w.manager.Verify(ctx, plan.Workspace)
	if err != nil {
		return worktree.VerifiedWorkspace{}, err
	}
	if err := w.manager.ValidateCardRevision(ctx, plan.Workspace, verified.BranchRevision, plan.EffectiveRevision); err != nil {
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
	{worktree.ErrUnsafePath, false, "request workspace path is unsafe or overlaps private state"},
	{worktree.ErrInvalidRepository, false, "project root is not a valid git repository with a committed base"},
	{worktree.ErrRepositoryMismatch, false, "project repository identity changed"},
	{worktree.ErrBranchCollision, false, "request git branch already exists or collides"},
	{worktree.ErrWorkspaceCollision, false, "request worktree path already exists"},
	{worktree.ErrWorkspaceLost, false, "request worktree is missing"},
	{worktree.ErrWorkspaceReplaced, false, "request worktree was replaced or tampered with"},
	{worktree.ErrBranchMismatch, false, "request worktree is not on its bound git branch"},
	{worktree.ErrAncestryViolation, false, "submitted revision does not belong to the request base ancestry"},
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
