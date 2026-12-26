package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

// CleanupGitInspection reports the read-only Git safety verdict for one
// request worktree relative to an explicit local target branch.
type CleanupGitInspection struct {
	Eligible       bool
	HeadRevision   string
	BranchRevision string
	Merged         bool
	Clean          bool
	Reasons        []string
}

// ResolveLocalTargetBranchHead resolves refs/heads/<targetBranch> strictly
// locally (never remote/tag/ambiguous refs) and verifies repository identity.
func (m Manager) ResolveLocalTargetBranchHead(
	ctx context.Context,
	projectRoot, expectedRepoCommonDir, targetBranch string,
) (targetRev, repoCommonDir string, err error) {
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return "", "", fmt.Errorf("%w: invalid target branch name", ErrInvalidInput)
	}
	if err := validateProjectRootPath(projectRoot); err != nil {
		return "", "", err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return "", "", err
	}
	if expectedRepoCommonDir != "" && repo.commonDir != expectedRepoCommonDir {
		return "", "", fmt.Errorf("%w: expected %s, got %s", ErrRepositoryMismatch, expectedRepoCommonDir, repo.commonDir)
	}
	sha, found, err := lookupBranchRef(ctx, defaultGitTimeout, projectRoot, targetBranch, repo.objectFormat)
	if err != nil {
		return "", "", err
	}
	if !found || !validSHAForFormat(sha, repo.objectFormat) {
		return "", "", fmt.Errorf("%w: local target branch refs/heads/%s not found", ErrInvalidRepository, targetBranch)
	}
	okCommit, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, sha, repo.objectFormat)
	if err != nil {
		return "", "", err
	}
	if !okCommit {
		return "", "", fmt.Errorf("%w: local target branch refs/heads/%s is not a commit", ErrInvalidRepository, targetBranch)
	}
	return sha, repo.commonDir, nil
}

// InspectWorktreeForCleanup performs fail-closed read-only verification that
// binding's worktree is intact, unlocked, free of in-progress Git operations,
// completely clean (including untracked AND ignored files), matches resultRev,
// and is strictly an ancestor of the verified local targetRev.
func (m Manager) InspectWorktreeForCleanup(
	ctx context.Context,
	binding store.RequestWorkspace,
	resultRev, targetBranch, targetRev string,
) CleanupGitInspection {
	out := CleanupGitInspection{Reasons: []string{}}
	addReason := func(code string) {
		if !slices.Contains(out.Reasons, code) {
			out.Reasons = append(out.Reasons, code)
		}
	}

	if targetBranch == binding.Branch {
		addReason("target_matches_request_branch")
	}
	verified, err := m.Verify(ctx, binding)
	if err != nil {
		addReason(classifyCleanupVerifyError(err))
		return out
	}

	out.HeadRevision = verified.HeadRevision
	out.BranchRevision = verified.BranchRevision
	if verified.HeadRevision != verified.BranchRevision {
		addReason("head_branch_mismatch")
	}
	if resultRev != "" && verified.HeadRevision != resultRev {
		addReason("head_result_mismatch")
	}

	checkCleanupWorktreeEntry(ctx, binding, addReason)
	if hasGitOperationInProgress(binding.Identity.AdminGitDir) {
		addReason("git_operation_in_progress")
	}
	out.Clean = checkCleanupTreeCleanliness(ctx, m, binding, addReason)

	anc, err := isAncestor(ctx, defaultGitTimeout, binding.ProjectRoot, verified.HeadRevision, targetRev)
	if err != nil || !anc {
		addReason("unmerged_commits")
	} else {
		out.Merged = true
	}

	slices.Sort(out.Reasons)
	out.Eligible = len(out.Reasons) == 0 && out.Clean && out.Merged
	return out
}

func classifyCleanupVerifyError(err error) string {
	switch {
	case errors.Is(err, ErrWorkspaceLost):
		return "workspace_missing"
	case errors.Is(err, ErrWorkspaceReplaced), errors.Is(err, ErrUnsafePath):
		return "workspace_tampered"
	default:
		return "workspace_invalid"
	}
}

func checkCleanupWorktreeEntry(ctx context.Context, binding store.RequestWorkspace, addReason func(string)) {
	entries, err := listWorktrees(ctx, defaultGitTimeout, binding.ProjectRoot)
	if err != nil {
		addReason("workspace_invalid")
		return
	}
	for _, e := range entries {
		if matchWorktreePath(e.path, binding.WorktreePath) {
			if e.locked {
				addReason("worktree_locked")
			}
			if e.detached {
				addReason("worktree_detached")
			}
			return
		}
	}
	addReason("workspace_invalid")
}

func checkCleanupTreeCleanliness(ctx context.Context, m Manager, binding store.RequestWorkspace, addReason func(string)) bool {
	clean := true
	// Run the strict clean-workspace check first so hidden index flags
	// (assume-unchanged / skip-worktree), gitlinks, unsafe filters, and Git
	// stderr warnings always fail closed.
	if _, err := m.VerifyCleanWorkspace(ctx, binding, ActivityOptions{
		Timeout:  defaultGitTimeout,
		MaxBytes: DefaultActivityMaxBytes,
	}); err != nil {
		addReason("dirty_worktree")
		clean = false
	}
	// Also inspect ALL untracked AND ignored files: even without --force,
	// `git worktree remove` deletes ignored drafts inside the worktree.
	statusOut, _, err := gitRun(ctx, defaultGitTimeout, binding.WorktreePath, true,
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching")
	switch {
	case err != nil:
		addReason("workspace_invalid")
		return false
	case len(statusOut) == 0:
		return clean
	default:
		hasDirty, hasIgnored := classifyPorcelainZ(statusOut)
		if hasDirty {
			addReason("dirty_worktree")
		}
		if hasIgnored {
			addReason("ignored_files_present")
		}
		if !hasDirty && !hasIgnored {
			addReason("dirty_worktree")
		}
		return false
	}
}

func hasGitOperationInProgress(adminGitDir string) bool {
	if adminGitDir == "" {
		return true
	}
	markers := []string{
		"MERGE_HEAD",
		"REBASE_HEAD",
		"CHERRY_PICK_HEAD",
		"REVERT_HEAD",
		"BISECT_LOG",
		"rebase-merge",
		"rebase-apply",
		"sequencer",
	}
	for _, name := range markers {
		if _, err := os.Lstat(filepath.Join(adminGitDir, name)); err == nil {
			return true
		}
	}
	return false
}

func classifyPorcelainZ(out []byte) (hasDirty, hasIgnored bool) {
	entries := bytes.Split(out, []byte{0})
	for i := 0; i < len(entries); i++ {
		rec := entries[i]
		if len(rec) < 2 {
			continue
		}
		if rec[0] == '!' && rec[1] == '!' {
			hasIgnored = true
		} else {
			hasDirty = true
			// Renames/copies emit an extra NUL-terminated path token.
			if rec[0] == 'R' || rec[0] == 'C' || rec[1] == 'R' || rec[1] == 'C' {
				i++
			}
		}
	}
	return hasDirty, hasIgnored
}

// RemoveCleanedWorktree removes ONLY the verified linked worktree directory
// without --force and preserves the local request branch refs/heads/<branch>.
func (m Manager) RemoveCleanedWorktree(ctx context.Context, binding store.RequestWorkspace) error {
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return err
	}
	expectedPath := filepath.Join(worktreesRoot, binding.RequestID)
	if binding.WorktreePath != expectedPath {
		return fmt.Errorf("%w: binding worktree path mismatch", ErrWorkspaceReplaced)
	}
	if err := local.CheckNoSymlinks(binding.WorktreePath); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := verifyCheckoutFSIdentity(binding); err != nil {
		return err
	}
	// Strictly WITHOUT --force so Git refuses if anything became dirty concurrently.
	if _, _, err := gitRun(ctx, time.Minute, binding.ProjectRoot, false,
		"worktree", "remove", "--", binding.WorktreePath); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRepository, err)
	}
	if _, err := os.Lstat(binding.WorktreePath); err == nil {
		return fmt.Errorf("%w: worktree path still exists after remove", ErrWorkspaceAmbiguous)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Confirm the local request branch was preserved intact.
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, binding.ProjectRoot)
	if err != nil {
		return err
	}
	_, branchExists, err := lookupBranchRef(ctx, defaultGitTimeout, binding.ProjectRoot, binding.Branch, repo.objectFormat)
	if err != nil {
		return err
	}
	if !branchExists {
		return fmt.Errorf("%w: local request branch %s missing after worktree removal", ErrBranchMismatch, binding.Branch)
	}
	return nil
}

// WorktreePathExists reports whether path still exists on disk (used to decide
// whether a failed cleanup can safely roll back from cleaning to ready).
func WorktreePathExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}
