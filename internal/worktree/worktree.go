// Package worktree prepares and validates per-request linked Git worktrees
// and local branches against daemon-owned SQLite workspace bindings.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const defaultGitTimeout = 10 * time.Second

var (
	ErrInvalidInput             = errors.New("invalid worktree input")
	ErrUnsafePath               = errors.New("unsafe worktree path")
	ErrInvalidRepository        = errors.New("invalid git repository")
	ErrRepositoryMismatch       = errors.New("repository mismatch")
	ErrBranchCollision          = errors.New("request branch already exists")
	ErrWorkspaceCollision       = errors.New("request worktree path already exists")
	ErrWorkspaceAmbiguous       = errors.New("request worktree state is ambiguous")
	ErrWorkspaceLost            = errors.New("request worktree missing")
	ErrWorkspaceReplaced        = errors.New("request worktree replaced or tampered")
	ErrBranchMismatch           = errors.New("request worktree branch mismatch")
	ErrAncestryViolation        = errors.New("revision violates pinned base ancestry")
	ErrRevisionMismatch         = errors.New("revision does not match verified request branch tip")
	ErrNoSubmittedWork          = errors.New("revision has no commits beyond pinned base")
	ErrWorkspaceNotReady        = errors.New("request workspace is not ready")
	ErrIgnoredCandidateFiles    = errors.New("ignored or excluded files present in candidate worktree")
	ErrCandidateStagingRejected = errors.New("candidate files failed git content or line-ending conversion")
)

// BindingStore persists and loads durable request workspace bindings.
type BindingStore interface {
	RequestWorkspace(ctx context.Context, requestID string) (store.RequestWorkspace, bool, error)
	PinRequestWorkspace(ctx context.Context, in store.RequestWorkspace) (store.RequestWorkspace, bool, error)
	MarkRequestWorkspaceReady(ctx context.Context, requestID string, id store.RequestWorkspaceIdentity) (store.RequestWorkspace, error)
}

// PinnedBaseStore is optionally implemented by BindingStore to supply a
// pre-pinned base commit (such as a follow-up request anchored to a parent's
// verified result.revision) so worktree creation never falls back to HEAD.
type PinnedBaseStore interface {
	RequestPinnedBase(ctx context.Context, requestID string) (baseRev, repoCommonDir string, pinned bool, err error)
}

// MergeTrainPredecessorStore is optionally implemented by BindingStore to supply
// all confirmed merged predecessor revisions and target branch for a merge-train
// dependent request so Manager can fetch missing commits and choose a base
// containing every predecessor by Git ancestry.
type MergeTrainPredecessorStore interface {
	RequestMergeTrainPredecessors(ctx context.Context, requestID string) ([]string, string, error)
}

// VerifiedWorkspace holds a validated workspace binding alongside its current
// verified worktree HEAD and branch tip commits.
type VerifiedWorkspace struct {
	Binding        store.RequestWorkspace
	HeadRevision   string
	BranchRevision string
}

// Manager prepares, verifies, and validates revisions for request worktrees.
type Manager struct {
	Store          BindingStore
	DataDir        string
	ForbiddenRoots []string
}

// WithForbiddenRoots returns a copy of Manager with additional protected paths
// that must never overlap any request worktree path or worktrees root.
func (m Manager) WithForbiddenRoots(paths ...string) Manager {
	combined := make([]string, 0, len(m.ForbiddenRoots)+len(paths))
	combined = append(combined, m.ForbiddenRoots...)
	combined = append(combined, paths...)
	m.ForbiddenRoots = combined
	return m
}

// Prepare pins the registered HEAD once before side effects, creates or resumes
// the request's linked Git worktree and branch without altering dirty files,
// and returns the verified workspace. Once ready, Prepare delegates to Verify
// and never recreates a lost or replaced workspace.
func (m Manager) Prepare(ctx context.Context, requestID, projectRoot string) (VerifiedWorkspace, error) {
	if m.Store == nil {
		return VerifiedWorkspace{}, fmt.Errorf("%w: binding store required", ErrInvalidInput)
	}
	branch, err := branchName(requestID)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	expectedPath := filepath.Join(worktreesRoot, requestID)
	if err := local.CheckNoSymlinks(expectedPath); err != nil {
		return VerifiedWorkspace{}, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := validateProjectRootPath(projectRoot); err != nil {
		return VerifiedWorkspace{}, err
	}
	if err := rejectPathOverlaps(worktreesRoot, expectedPath, m.DataDir, projectRoot, "", m.ForbiddenRoots); err != nil {
		return VerifiedWorkspace{}, err
	}

	binding, found, err := m.Store.RequestWorkspace(ctx, requestID)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if found && binding.State == store.RequestWorkspaceReady {
		if binding.ProjectRoot != projectRoot {
			return VerifiedWorkspace{}, fmt.Errorf("%w: bound project root %s != %s", ErrRepositoryMismatch, binding.ProjectRoot, projectRoot)
		}
		if binding.Branch != branch || binding.WorktreePath != expectedPath {
			return VerifiedWorkspace{}, fmt.Errorf("%w: binding location mismatch", ErrWorkspaceReplaced)
		}
		return m.Verify(ctx, binding)
	}

	justPinned := false
	if !found {
		binding, justPinned, err = m.pinNewWorkspace(ctx, requestID, projectRoot, branch, worktreesRoot, expectedPath)
		if err != nil {
			return VerifiedWorkspace{}, err
		}
		if binding.State == store.RequestWorkspaceReady {
			if binding.ProjectRoot != projectRoot {
				return VerifiedWorkspace{}, fmt.Errorf("%w: bound project root %s != %s", ErrRepositoryMismatch, binding.ProjectRoot, projectRoot)
			}
			if binding.Branch != branch || binding.WorktreePath != expectedPath {
				return VerifiedWorkspace{}, fmt.Errorf("%w: binding location mismatch", ErrWorkspaceReplaced)
			}
			return m.Verify(ctx, binding)
		}
	}

	return m.preparePinnedBinding(ctx, binding, projectRoot, branch, worktreesRoot, expectedPath, justPinned)
}

func (m Manager) pinNewWorkspace(ctx context.Context, requestID, projectRoot, branch, worktreesRoot, expectedPath string) (store.RequestWorkspace, bool, error) {
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return store.RequestWorkspace{}, false, err
	}
	if err := rejectPathOverlaps(worktreesRoot, expectedPath, m.DataDir, projectRoot, repo.commonDir, m.ForbiddenRoots); err != nil {
		return store.RequestWorkspace{}, false, err
	}
	base, verifiedPreds, err := m.resolveWorkspaceBase(ctx, requestID, projectRoot, repo)
	if err != nil {
		return store.RequestWorkspace{}, false, err
	}
	if err := local.ValidatePrivateDir(worktreesRoot); err != nil && !errors.Is(err, os.ErrNotExist) {
		return store.RequestWorkspace{}, false, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := checkPrePinCollisions(ctx, projectRoot, branch, expectedPath); err != nil {
		return store.RequestWorkspace{}, false, err
	}
	return m.Store.PinRequestWorkspace(ctx, store.RequestWorkspace{
		RequestID:            requestID,
		ProjectRoot:          projectRoot,
		RepoCommonDir:        repo.commonDir,
		BaseRevision:         base,
		Branch:               branch,
		WorktreePath:         expectedPath,
		State:                store.RequestWorkspaceBinding,
		VerifiedPredecessors: store.CanonicalPredecessorSet(verifiedPreds),
	})
}

func (m Manager) resolveWorkspaceBase(ctx context.Context, requestID, projectRoot string, repo repoIdentity) (string, []string, error) {
	var singlePinned string
	if pbs, ok := m.Store.(PinnedBaseStore); ok {
		pinnedBase, pinnedCommonDir, pinned, pErr := pbs.RequestPinnedBase(ctx, requestID)
		if pErr != nil {
			return "", nil, pErr
		}
		if pinned && pinnedCommonDir != "" {
			if repo.commonDir != pinnedCommonDir {
				return "", nil, fmt.Errorf("%w: pinned continuation repo %s != %s", ErrRepositoryMismatch, pinnedCommonDir, repo.commonDir)
			}
			okCommit, cErr := isCommitObject(ctx, defaultGitTimeout, projectRoot, pinnedBase, repo.objectFormat)
			if cErr != nil {
				return "", nil, cErr
			}
			if !okCommit {
				return "", nil, fmt.Errorf("%w: pinned base commit %s unavailable", ErrInvalidRepository, pinnedBase)
			}
			return pinnedBase, nil, nil
		}
		if pinned {
			singlePinned = pinnedBase
		}
	}
	if mps, ok := m.Store.(MergeTrainPredecessorStore); ok {
		preds, targetBranch, predErr := mps.RequestMergeTrainPredecessors(ctx, requestID)
		if predErr != nil {
			return "", nil, predErr
		}
		if len(preds) > 0 {
			base, err := resolveMergeTrainPredecessorBase(ctx, projectRoot, repo.objectFormat, targetBranch, preds)
			if err != nil {
				return "", nil, err
			}
			return base, preds, nil
		}
	}
	if singlePinned != "" {
		base, err := resolveMergeTrainPredecessorBase(ctx, projectRoot, repo.objectFormat, "", []string{singlePinned})
		if err != nil {
			return "", nil, err
		}
		return base, []string{singlePinned}, nil
	}
	base, err := resolveHeadCommit(ctx, defaultGitTimeout, projectRoot, repo.objectFormat)
	return base, nil, err
}

// InspectCreateBase reads the live Git HEAD commit and canonical repository
// common directory for a project root at request-creation time without mutating
// any Git state or creating worktrees.
func (m Manager) InspectCreateBase(ctx context.Context, projectRoot string) (baseRev, repoCommonDir, objectFormat string, err error) {
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return "", "", "", err
	}
	base, err := resolveHeadCommit(ctx, defaultGitTimeout, projectRoot, repo.objectFormat)
	if err != nil {
		return "", "", "", err
	}
	return base, repo.commonDir, repo.objectFormat, nil
}

func checkPrePinCollisions(ctx context.Context, projectRoot, branch, expectedPath string) error {
	pathExists, err := inspectTargetWorktreePath(expectedPath)
	if err != nil {
		return err
	}
	if pathExists {
		return fmt.Errorf("%w: %s", ErrWorkspaceCollision, expectedPath)
	}
	entries, err := listWorktrees(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return err
	}
	branchExists, err := branchNamespaceOccupied(ctx, projectRoot, branch)
	if err != nil {
		return err
	}
	if branchExists {
		return fmt.Errorf("%w: %s", ErrBranchCollision, branch)
	}
	return checkWorktreeEntriesFree(entries, branch, expectedPath)
}

func checkWorktreeEntriesFree(entries []worktreeEntry, branch, expectedPath string) error {
	wantRef := "refs/heads/" + branch
	for _, e := range entries {
		if matchWorktreePath(e.path, expectedPath) {
			return fmt.Errorf("%w: path %s already registered in Git", ErrWorkspaceAmbiguous, expectedPath)
		}
		if e.branch == wantRef {
			return fmt.Errorf("%w: branch %s checked out in %s", ErrBranchCollision, branch, e.path)
		}
	}
	return nil
}

func (m Manager) preparePinnedBinding(ctx context.Context, binding store.RequestWorkspace, projectRoot, branch, worktreesRoot, expectedPath string, justPinned bool) (VerifiedWorkspace, error) {
	if binding.ProjectRoot != projectRoot {
		return VerifiedWorkspace{}, fmt.Errorf("%w: bound project root %s != %s", ErrRepositoryMismatch, binding.ProjectRoot, projectRoot)
	}
	if binding.Branch != branch || binding.WorktreePath != expectedPath {
		return VerifiedWorkspace{}, fmt.Errorf("%w: binding location mismatch", ErrWorkspaceReplaced)
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, binding.ProjectRoot)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if repo.commonDir != binding.RepoCommonDir {
		return VerifiedWorkspace{}, fmt.Errorf("%w: expected %s, got %s", ErrRepositoryMismatch, binding.RepoCommonDir, repo.commonDir)
	}
	if err := rejectPathOverlaps(worktreesRoot, binding.WorktreePath, m.DataDir, binding.ProjectRoot, binding.RepoCommonDir, m.ForbiddenRoots); err != nil {
		return VerifiedWorkspace{}, err
	}
	baseValid, err := isCommitObject(ctx, defaultGitTimeout, binding.ProjectRoot, binding.BaseRevision, repo.objectFormat)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if !baseValid {
		return VerifiedWorkspace{}, fmt.Errorf("%w: pinned base commit %s unavailable", ErrInvalidRepository, binding.BaseRevision)
	}

	pathExists, err := inspectTargetWorktreePath(binding.WorktreePath)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	entries, err := listWorktrees(ctx, defaultGitTimeout, binding.ProjectRoot)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	_, branchExists, err := lookupBranchRef(ctx, defaultGitTimeout, binding.ProjectRoot, binding.Branch, repo.objectFormat)
	if err != nil {
		return VerifiedWorkspace{}, err
	}

	switch {
	case pathExists && branchExists:
		return m.resumeExistingWorktree(ctx, binding, repo.objectFormat, worktreesRoot, entries, justPinned)
	case !pathExists && branchExists:
		return VerifiedWorkspace{}, fmt.Errorf("%w: branch %s exists without worktree", ErrBranchCollision, binding.Branch)
	case pathExists && !branchExists:
		return VerifiedWorkspace{}, fmt.Errorf("%w: path %s exists without branch", ErrWorkspaceCollision, binding.WorktreePath)
	default:
		return m.createNewWorktree(ctx, binding, repo.objectFormat, worktreesRoot, entries)
	}
}

func (m Manager) resumeExistingWorktree(ctx context.Context, binding store.RequestWorkspace, objectFormat, worktreesRoot string, entries []worktreeEntry, justPinned bool) (VerifiedWorkspace, error) {
	if justPinned {
		return VerifiedWorkspace{}, fmt.Errorf("%w: worktree path appeared concurrently", ErrWorkspaceCollision)
	}
	if err := local.ValidatePrivateDir(worktreesRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return VerifiedWorkspace{}, fmt.Errorf("%w: worktrees root missing", ErrWorkspaceLost)
		}
		return VerifiedWorkspace{}, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	info, err := os.Lstat(binding.WorktreePath)
	if err != nil || !info.IsDir() {
		return VerifiedWorkspace{}, fmt.Errorf("%w: worktree path is not a directory", ErrWorkspaceCollision)
	}
	verified, wtGitDir, err := verifyWorktreeGit(ctx, defaultGitTimeout, binding, objectFormat, entries, false)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if verified.HeadRevision != binding.BaseRevision || verified.BranchRevision != binding.BaseRevision {
		return VerifiedWorkspace{}, fmt.Errorf("%w: %w: binding worktree HEAD %s != pinned base %s",
			ErrWorkspaceAmbiguous, ErrBranchMismatch, verified.HeadRevision, binding.BaseRevision)
	}
	// Only a successful worktree add publishes this marker. A matching HEAD
	// alone cannot distinguish a failed checkout hook from a completed add.
	marker, exists, err := readAdminMarker(wtGitDir)
	if err == nil && !exists {
		return VerifiedWorkspace{}, ErrWorkspaceAmbiguous
	}
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	identity, err := captureCheckoutIdentity(binding.WorktreePath, wtGitDir, marker)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	ready, err := m.Store.MarkRequestWorkspaceReady(ctx, binding.RequestID, identity)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	verified.Binding = ready
	return verified, nil
}

func (m Manager) createNewWorktree(ctx context.Context, binding store.RequestWorkspace, objectFormat, worktreesRoot string, entries []worktreeEntry) (VerifiedWorkspace, error) {
	if err := checkWorktreeEntriesFree(entries, binding.Branch, binding.WorktreePath); err != nil {
		return VerifiedWorkspace{}, err
	}
	if err := local.EnsurePrivateDir(worktreesRoot); err != nil {
		return VerifiedWorkspace{}, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if _, _, err := gitRun(ctx, time.Minute, binding.ProjectRoot, false,
		"worktree", "add", "--no-track", "--no-guess-remote", "-b", binding.Branch, "--", binding.WorktreePath, binding.BaseRevision); err != nil {
		return VerifiedWorkspace{}, fmt.Errorf("%w: %w", ErrInvalidRepository, err)
	}
	updatedEntries, err := listWorktrees(ctx, defaultGitTimeout, binding.ProjectRoot)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	verified, wtGitDir, err := verifyWorktreeGit(ctx, defaultGitTimeout, binding, objectFormat, updatedEntries, false)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if verified.HeadRevision != binding.BaseRevision || verified.BranchRevision != binding.BaseRevision {
		return VerifiedWorkspace{}, fmt.Errorf("%w: created worktree HEAD %s != pinned base %s", ErrBranchMismatch, verified.HeadRevision, binding.BaseRevision)
	}
	marker, err := createAdminMarker(wtGitDir)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	identity, err := captureCheckoutIdentity(binding.WorktreePath, wtGitDir, marker)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	ready, err := m.Store.MarkRequestWorkspaceReady(ctx, binding.RequestID, identity)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	verified.Binding = ready
	return verified, nil
}

// Verify performs read-only validation of a ready workspace binding and its
// linked Git worktree, branch, and pinned-base ancestry without mutating disk
// or Git state.
func (m Manager) Verify(ctx context.Context, binding store.RequestWorkspace) (VerifiedWorkspace, error) {
	if binding.State != store.RequestWorkspaceReady {
		return VerifiedWorkspace{}, ErrWorkspaceNotReady
	}
	if !canonicalUUID(binding.RequestID) || binding.Branch != store.RequestWorkspaceBranchPrefix+binding.RequestID || !validAnyCommitSHA(binding.BaseRevision) {
		return VerifiedWorkspace{}, fmt.Errorf("%w: invalid workspace binding metadata", ErrInvalidInput)
	}
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if binding.WorktreePath != filepath.Join(worktreesRoot, binding.RequestID) {
		return VerifiedWorkspace{}, fmt.Errorf("%w: binding worktree path mismatch", ErrWorkspaceReplaced)
	}
	if err := rejectPathOverlaps(worktreesRoot, binding.WorktreePath, m.DataDir, binding.ProjectRoot, binding.RepoCommonDir, m.ForbiddenRoots); err != nil {
		return VerifiedWorkspace{}, err
	}
	if err := local.ValidatePrivateDir(worktreesRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return VerifiedWorkspace{}, fmt.Errorf("%w: worktrees root missing", ErrWorkspaceLost)
		}
		return VerifiedWorkspace{}, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := verifyCheckoutFSIdentity(binding); err != nil {
		return VerifiedWorkspace{}, err
	}
	if err := validateProjectRootPath(binding.ProjectRoot); err != nil {
		return VerifiedWorkspace{}, err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, binding.ProjectRoot)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if repo.commonDir != binding.RepoCommonDir {
		return VerifiedWorkspace{}, fmt.Errorf("%w: expected %s, got %s", ErrRepositoryMismatch, binding.RepoCommonDir, repo.commonDir)
	}
	if !validSHAForFormat(binding.BaseRevision, repo.objectFormat) {
		return VerifiedWorkspace{}, fmt.Errorf("%w: base revision length does not match repository object format", ErrInvalidInput)
	}
	entries, err := listWorktrees(ctx, defaultGitTimeout, binding.ProjectRoot)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	verified, _, err := verifyWorktreeGit(ctx, defaultGitTimeout, binding, repo.objectFormat, entries, true)
	return verified, err
}

// ValidateResultRevision verifies that revision is a full commit SHA matching
// both the verified worktree HEAD and bound branch tip, and strictly descends
// from the pinned base revision.
func (m Manager) ValidateResultRevision(ctx context.Context, binding store.RequestWorkspace, revision string) (VerifiedWorkspace, error) {
	if !validAnyCommitSHA(revision) {
		return VerifiedWorkspace{}, fmt.Errorf("%w: canonical commit SHA required", ErrInvalidInput)
	}
	verified, err := m.Verify(ctx, binding)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if len(revision) != len(verified.HeadRevision) {
		return VerifiedWorkspace{}, fmt.Errorf("%w: commit SHA length does not match repository object format", ErrInvalidInput)
	}
	if revision != verified.HeadRevision || revision != verified.BranchRevision {
		return VerifiedWorkspace{}, fmt.Errorf("%w: revision %s != worktree HEAD %s / branch tip %s",
			ErrRevisionMismatch, revision, verified.HeadRevision, verified.BranchRevision)
	}
	if revision == binding.BaseRevision {
		return VerifiedWorkspace{}, fmt.Errorf("%w: %w", ErrAncestryViolation, ErrNoSubmittedWork)
	}
	return verified, nil
}

// ValidateCardRevision verifies that cardRevision lies strictly after the
// pinned base and is reachable from tipRevision: cardRevision in (base, tipRevision].
func (m Manager) ValidateCardRevision(ctx context.Context, binding store.RequestWorkspace, tipRevision, cardRevision string) error {
	if binding.State != store.RequestWorkspaceReady {
		return ErrWorkspaceNotReady
	}
	if !canonicalUUID(binding.RequestID) || binding.Branch != store.RequestWorkspaceBranchPrefix+binding.RequestID {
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
	if !validSHAForFormat(binding.BaseRevision, repo.objectFormat) ||
		!validSHAForFormat(tipRevision, repo.objectFormat) ||
		!validSHAForFormat(cardRevision, repo.objectFormat) {
		return fmt.Errorf("%w: canonical commit SHA required", ErrInvalidInput)
	}
	return validateRevisionInRange(ctx, defaultGitTimeout, binding.ProjectRoot, repo.objectFormat, binding.BaseRevision, tipRevision, cardRevision)
}

// ValidateCloseRevisions validates a request close against its verified worktree
// tip and all contributing card revisions: resultRevision must satisfy
// ValidateResultRevision, a single card revision must equal resultRevision, and
// every contributing card revision must lie in (base, resultRevision].
func (m Manager) ValidateCloseRevisions(ctx context.Context, binding store.RequestWorkspace, resultRevision string, cardRevisions []string) (VerifiedWorkspace, error) {
	if len(cardRevisions) == 0 {
		return VerifiedWorkspace{}, fmt.Errorf("%w: at least one card revision required", ErrInvalidInput)
	}
	verified, err := m.ValidateResultRevision(ctx, binding, resultRevision)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	objectFormat := "sha1"
	if len(verified.HeadRevision) == 64 {
		objectFormat = "sha256"
	}
	for _, rev := range cardRevisions {
		if !validSHAForFormat(rev, objectFormat) {
			return VerifiedWorkspace{}, fmt.Errorf("%w: canonical card commit SHA required", ErrInvalidInput)
		}
	}
	if len(cardRevisions) == 1 && cardRevisions[0] != resultRevision {
		return VerifiedWorkspace{}, fmt.Errorf("%w: single-card close revision %s != result %s", ErrRevisionMismatch, cardRevisions[0], resultRevision)
	}
	seen := make(map[string]bool, len(cardRevisions))
	for _, rev := range cardRevisions {
		if seen[rev] {
			continue
		}
		seen[rev] = true
		if err := validateRevisionInRange(ctx, defaultGitTimeout, binding.ProjectRoot, objectFormat, binding.BaseRevision, resultRevision, rev); err != nil {
			return VerifiedWorkspace{}, err
		}
	}
	return verified, nil
}
