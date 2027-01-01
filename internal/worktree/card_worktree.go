package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

// CardBindingStore is implemented by stores supporting per-card task worktrees
// in task_result_v1.
type CardBindingStore interface {
	CardWorkspace(ctx context.Context, cardID string) (store.RequestWorkspace, bool, error)
	CardWorkspaceBaseCandidates(ctx context.Context, requestID, cardID string) (pinnedBase, pinnedCommonDir string, depRevs []string, err error)
	PinCardWorkspace(ctx context.Context, in store.RequestWorkspace) (store.RequestWorkspace, bool, error)
	MarkCardWorkspaceReady(ctx context.Context, cardID string, id store.RequestWorkspaceIdentity) (store.RequestWorkspace, error)
}

func cardBranchName(cardID string) (string, error) {
	if !canonicalUUID(cardID) {
		return "", fmt.Errorf("%w: canonical card UUID required", ErrInvalidInput)
	}
	return store.CardWorkspaceBranchPrefix + cardID, nil
}

func validWorkspaceBindingIdentity(binding store.RequestWorkspace) bool {
	if !canonicalUUID(binding.RequestID) {
		return false
	}
	if binding.IsCardWorkspace() && !canonicalUUID(binding.CardID) {
		return false
	}
	return binding.Branch == binding.ExpectedBranch()
}

func (m Manager) verifyReadyCardBinding(ctx context.Context, binding store.RequestWorkspace, requestID, projectRoot, branch, expectedPath string) (VerifiedWorkspace, error) {
	if binding.RequestID != requestID || binding.ProjectRoot != projectRoot {
		return VerifiedWorkspace{}, fmt.Errorf("%w: bound card project root %s != %s", ErrRepositoryMismatch, binding.ProjectRoot, projectRoot)
	}
	if binding.Branch != branch || binding.WorktreePath != expectedPath {
		return VerifiedWorkspace{}, fmt.Errorf("%w: card binding location mismatch", ErrWorkspaceReplaced)
	}
	return m.Verify(ctx, binding)
}

// PrepareCard pins and creates or verifies an isolated per-card linked Git
// worktree on branch artel/task/<card-id> at <dataDir>.worktrees/task-<card-id>.
// Independent cards start from the request's pinned base; dependent Git cards
// start from the verified upstream accepted revision (and fail closed if
// multiple Git dependencies have divergent bases without a common containing
// commit).
func (m Manager) PrepareCard(ctx context.Context, requestID, cardID, projectRoot string) (VerifiedWorkspace, error) {
	if m.Store == nil {
		return VerifiedWorkspace{}, fmt.Errorf("%w: binding store required", ErrInvalidInput)
	}
	cardStore, ok := m.Store.(CardBindingStore)
	if !ok {
		return VerifiedWorkspace{}, fmt.Errorf("%w: store does not support card workspaces", ErrInvalidInput)
	}
	if !canonicalUUID(requestID) {
		return VerifiedWorkspace{}, fmt.Errorf("%w: canonical request UUID required", ErrInvalidInput)
	}
	branch, err := cardBranchName(cardID)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	expectedPath := filepath.Join(worktreesRoot, "task-"+cardID)
	if err := local.CheckNoSymlinks(expectedPath); err != nil {
		return VerifiedWorkspace{}, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := validateProjectRootPath(projectRoot); err != nil {
		return VerifiedWorkspace{}, err
	}
	if err := rejectPathOverlaps(worktreesRoot, expectedPath, m.DataDir, projectRoot, "", m.ForbiddenRoots); err != nil {
		return VerifiedWorkspace{}, err
	}

	binding, found, err := cardStore.CardWorkspace(ctx, cardID)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if found && binding.State == store.RequestWorkspaceReady {
		return m.verifyReadyCardBinding(ctx, binding, requestID, projectRoot, branch, expectedPath)
	}

	justPinned := false
	if !found {
		binding, justPinned, err = m.pinNewCardWorkspace(ctx, cardStore, requestID, cardID, projectRoot, branch, worktreesRoot, expectedPath)
		if err != nil {
			return VerifiedWorkspace{}, err
		}
		if binding.State == store.RequestWorkspaceReady {
			return m.verifyReadyCardBinding(ctx, binding, requestID, projectRoot, branch, expectedPath)
		}
	}

	return m.preparePinnedBinding(ctx, binding, projectRoot, branch, worktreesRoot, expectedPath, justPinned)
}

func (m Manager) pinNewCardWorkspace(
	ctx context.Context,
	cardStore CardBindingStore,
	requestID, cardID, projectRoot, branch, worktreesRoot, expectedPath string,
) (store.RequestWorkspace, bool, error) {
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return store.RequestWorkspace{}, false, err
	}
	if err := rejectPathOverlaps(worktreesRoot, expectedPath, m.DataDir, projectRoot, repo.commonDir, m.ForbiddenRoots); err != nil {
		return store.RequestWorkspace{}, false, err
	}
	base, err := m.resolveCardWorkspaceBase(ctx, cardStore, requestID, cardID, projectRoot, repo)
	if err != nil {
		return store.RequestWorkspace{}, false, err
	}
	if err := local.ValidatePrivateDir(worktreesRoot); err != nil && !errors.Is(err, os.ErrNotExist) {
		return store.RequestWorkspace{}, false, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := checkPrePinCollisions(ctx, projectRoot, branch, expectedPath); err != nil {
		return store.RequestWorkspace{}, false, err
	}
	return cardStore.PinCardWorkspace(ctx, store.RequestWorkspace{
		RequestID:     requestID,
		CardID:        cardID,
		ProjectRoot:   projectRoot,
		RepoCommonDir: repo.commonDir,
		BaseRevision:  base,
		Branch:        branch,
		WorktreePath:  expectedPath,
		State:         store.RequestWorkspaceBinding,
	})
}

func (m Manager) resolveCardWorkspaceBase(
	ctx context.Context,
	cardStore CardBindingStore,
	requestID, cardID, projectRoot string,
	repo repoIdentity,
) (string, error) {
	pinnedBase, pinnedCommonDir, depRevs, err := cardStore.CardWorkspaceBaseCandidates(ctx, requestID, cardID)
	if err != nil {
		return "", err
	}
	if pinnedCommonDir != "" && repo.commonDir != pinnedCommonDir {
		return "", fmt.Errorf("%w: pinned repo %s != %s", ErrRepositoryMismatch, pinnedCommonDir, repo.commonDir)
	}
	if len(depRevs) == 1 {
		okCommit, cErr := isCommitObject(ctx, defaultGitTimeout, projectRoot, depRevs[0], repo.objectFormat)
		if cErr != nil {
			return "", cErr
		}
		if !okCommit {
			return "", fmt.Errorf("%w: dependency base commit %s unavailable", ErrInvalidRepository, depRevs[0])
		}
		return depRevs[0], nil
	}
	if len(depRevs) > 1 {
		for _, rev := range depRevs {
			okCommit, cErr := isCommitObject(ctx, defaultGitTimeout, projectRoot, rev, repo.objectFormat)
			if cErr != nil {
				return "", cErr
			}
			if !okCommit {
				return "", fmt.Errorf("%w: dependency base commit %s unavailable", ErrInvalidRepository, rev)
			}
		}
		// Only select a multi-dependency base when one dependency commit
		// provably contains all other dependency commits in its ancestry.
		// Never silently pick an arbitrary last commit on divergent branches.
		for _, cand := range depRevs {
			containsAll := true
			for _, other := range depRevs {
				if cand == other {
					continue
				}
				anc, aErr := isAncestor(ctx, defaultGitTimeout, projectRoot, other, cand)
				if aErr != nil {
					return "", aErr
				}
				if !anc {
					containsAll = false
					break
				}
			}
			if containsAll {
				return cand, nil
			}
		}
		return "", fmt.Errorf("%w: dependent git tasks have divergent bases; explicit integration required", ErrAncestryViolation)
	}
	if pinnedBase != "" {
		okCommit, cErr := isCommitObject(ctx, defaultGitTimeout, projectRoot, pinnedBase, repo.objectFormat)
		if cErr != nil {
			return "", cErr
		}
		if !okCommit {
			return "", fmt.Errorf("%w: pinned base commit %s unavailable", ErrInvalidRepository, pinnedBase)
		}
		return pinnedBase, nil
	}
	return resolveHeadCommit(ctx, defaultGitTimeout, projectRoot, repo.objectFormat)
}

// ValidateCardDependenciesAncestry verifies read-only that every accepted Git
// dependency revision in depRevisions is a real commit in the repository and
// an ancestor of headRevision (preventing stale-base resubmissions when an
// upstream dependency advanced to a newer result version).
func (m Manager) ValidateCardDependenciesAncestry(ctx context.Context, binding store.RequestWorkspace, headRevision string, depRevisions []string) error {
	if len(depRevisions) == 0 {
		return nil
	}
	if binding.State != store.RequestWorkspaceReady {
		return ErrWorkspaceNotReady
	}
	if !validWorkspaceBindingIdentity(binding) {
		return fmt.Errorf("%w: invalid workspace binding metadata", ErrInvalidInput)
	}
	if err := validateProjectRootPath(binding.ProjectRoot); err != nil {
		return err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, binding.ProjectRoot)
	if err != nil {
		return err
	}
	if repo.commonDir != binding.RepoCommonDir {
		return fmt.Errorf("%w: expected %s, got %s", ErrRepositoryMismatch, binding.RepoCommonDir, repo.commonDir)
	}
	if !validSHAForFormat(headRevision, repo.objectFormat) {
		return fmt.Errorf("%w: canonical commit SHA required", ErrInvalidInput)
	}
	for _, depRev := range depRevisions {
		if !validSHAForFormat(depRev, repo.objectFormat) {
			return fmt.Errorf("%w: canonical dependency commit SHA required", ErrInvalidInput)
		}
		okCommit, cErr := isCommitObject(ctx, defaultGitTimeout, binding.ProjectRoot, depRev, repo.objectFormat)
		if cErr != nil {
			return cErr
		}
		if !okCommit {
			return fmt.Errorf("%w: dependency revision %s missing from repository", ErrAncestryViolation, depRev)
		}
		anc, aErr := isAncestor(ctx, defaultGitTimeout, binding.ProjectRoot, depRev, headRevision)
		if aErr != nil {
			return aErr
		}
		if !anc {
			return fmt.Errorf("%w: revision %s does not contain accepted dependency revision %s", ErrAncestryViolation, headRevision, depRev)
		}
	}
	return nil
}

func (m Manager) markWorkspaceReady(ctx context.Context, binding store.RequestWorkspace, id store.RequestWorkspaceIdentity) (store.RequestWorkspace, error) {
	if binding.IsCardWorkspace() {
		cardStore, ok := m.Store.(CardBindingStore)
		if !ok {
			return store.RequestWorkspace{}, fmt.Errorf("%w: store does not support card workspaces", ErrInvalidInput)
		}
		return cardStore.MarkCardWorkspaceReady(ctx, binding.CardID, id)
	}
	return m.Store.MarkRequestWorkspaceReady(ctx, binding.RequestID, id)
}
