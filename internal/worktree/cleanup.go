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
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const cleanupQuarantineDirName = ".cleanup-quarantine"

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
// completely clean (including assume-unchanged/skip-worktree, untracked, AND
// ignored files), matches resultRev, and is strictly an ancestor of the
// verified local targetRev.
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

	// Run strict clean-workspace verification FIRST so unsafe filters,
	// tampered checkouts, assume-unchanged/skip-worktree, gitlinks, and Git
	// stderr fail closed before running any ignored-file probe.
	verified, err := m.VerifyCleanWorkspace(ctx, binding, ActivityOptions{
		Timeout:  defaultGitTimeout,
		MaxBytes: DefaultActivityMaxBytes,
	})
	if err != nil {
		addReason(classifyCleanupVerifyError(err))
		return out
	}

	// Use the FINAL verified HEAD/branch tip from VerifyCleanWorkspace.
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
	out.Clean = checkCleanupIgnoredClean(ctx, binding.Identity.AdminGitDir, binding.WorktreePath, addReason)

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
	case errors.Is(err, ErrWorktreeDirty), errors.Is(err, ErrWorkspaceAmbiguous):
		return "dirty_worktree"
	case errors.Is(err, ErrWorkspaceLost):
		return "workspace_missing"
	case errors.Is(err, ErrWorkspaceReplaced), errors.Is(err, ErrUnsafePath):
		return "workspace_tampered"
	default:
		return "workspace_invalid"
	}
}

func checkCleanupWorktreeEntry(ctx context.Context, binding store.RequestWorkspace, addReason func(string)) {
	entries, err := listWorktreesActivityRO(ctx, binding.ProjectRoot, DefaultActivityMaxBytes, rejectGitStderr)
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

func checkCleanupIgnoredClean(ctx context.Context, adminGitDir, worktreePath string, addReason func(string)) bool {
	// Run strictly through gitRunActivityStream (isolated env, core.hooksPath=/dev/null,
	// core.fsmonitor=false, bounded stdout, stderr rejected) so neither hooks
	// nor fsmonitor nor unbounded output can execute or leak during inspection.
	statusOut, _, err := gitRunActivityStream(
		ctx, worktreePath, adminGitDir, worktreePath, DefaultActivityMaxBytes, rejectGitStderr,
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching",
	)
	switch {
	case err != nil:
		addReason("workspace_invalid")
		return false
	case len(statusOut) == 0:
		return true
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
			if rec[0] == 'R' || rec[0] == 'C' || rec[1] == 'R' || rec[1] == 'C' {
				i++
			}
		}
	}
	return hasDirty, hasIgnored
}

// RemoveCleanedWorktreeFenced holds verify-only Git ref locks on BOTH
// refs/heads/<targetBranch> (at expectedTargetRev) AND refs/heads/<branch>
// (at expectedHeadRev), atomically renames the worktree into a private 0700
// quarantine directory on the same filesystem to close path-based ignored-draft
// races, re-verifies zero dirty/untracked/ignored files inside quarantine
// (restoring the directory intact if any late file appeared), and deletes ONLY
// the quarantined worktree and its verified worktree admin entry while leaving
// refs/heads/<branch> intact.
func (m Manager) RemoveCleanedWorktreeFenced(
	ctx context.Context,
	binding store.RequestWorkspace,
	targetBranch, expectedTargetRev, expectedHeadRev string,
) error {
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
	if err := verifyAdminDirOwnership(binding); err != nil {
		return err
	}

	// Acquire verify-only Git ref locks on BOTH target branch and request branch
	// so neither ref can move between final ancestry/clean verification and removal.
	releaseLocks, err := lockCleanupRefsVerifyOnly(ctx, binding.RepoCommonDir, targetBranch, expectedTargetRev, binding.Branch, expectedHeadRev)
	if err != nil {
		return err
	}
	defer releaseLocks()

	anc, err := isAncestor(ctx, defaultGitTimeout, binding.ProjectRoot, expectedHeadRev, expectedTargetRev)
	if err != nil || !anc {
		return fmt.Errorf("%w: request revision %s is not merged into %s", ErrAncestryViolation, expectedHeadRev, targetBranch)
	}

	// Atomically quarantine the worktree directory inside the 0700 worktreesRoot
	// before the final ignored/untracked scan so an external editor creating a
	// file at binding.WorktreePath cannot race with deletion.
	quarantineRoot := filepath.Join(worktreesRoot, cleanupQuarantineDirName)
	if err := local.EnsurePrivateDir(quarantineRoot); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	quarantinePath := filepath.Join(quarantineRoot, binding.RequestID+"-"+uuid.NewV4().String())
	if err := os.Rename(binding.WorktreePath, quarantinePath); err != nil {
		return fmt.Errorf("%w: failed to quarantine worktree: %w", ErrWorkspaceAmbiguous, err)
	}

	// Final strict clean + ignored scan on the quarantined directory!
	var lateReasons []string
	if !checkCleanupIgnoredClean(ctx, binding.Identity.AdminGitDir, quarantinePath, func(r string) {
		lateReasons = append(lateReasons, r)
	}) || len(lateReasons) > 0 {
		// Restore the quarantined worktree back to its original path untouched!
		_ = os.Rename(quarantinePath, binding.WorktreePath)
		return fmt.Errorf("%w: worktree changed before removal (%s)", ErrWorktreeDirty, strings.Join(lateReasons, ","))
	}

	// Delete the quarantined directory and the verified per-worktree admin dir.
	if err := os.RemoveAll(quarantinePath); err != nil {
		return fmt.Errorf("%w: remove quarantined worktree: %w", ErrInvalidRepository, err)
	}
	if err := os.RemoveAll(binding.Identity.AdminGitDir); err != nil {
		return fmt.Errorf("%w: remove worktree admin dir: %w", ErrInvalidRepository, err)
	}
	return nil
}

func lockCleanupRefsVerifyOnly(ctx context.Context, repoCommonDir, targetBranch, expectedTargetRev, reqBranch, expectedHeadRev string) (func(), error) {
	if !validAnyCommitSHA(expectedTargetRev) || !validAnyCommitSHA(expectedHeadRev) {
		return nil, ErrRevisionMismatch
	}
	targetRef, ok := expectedBranchRef(targetBranch)
	if !ok {
		return nil, ErrInvalidInput
	}
	reqRef, ok := expectedBranchRef(reqBranch)
	if !ok {
		return nil, ErrBranchMismatch
	}
	commonDirFile, err := openVerifiedDirFD(repoCommonDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = commonDirFile.Close() }()

	verifyLines := fmt.Sprintf("verify %s %s\nverify %s %s", targetRef, expectedTargetRev, reqRef, expectedHeadRev)
	return runVerifyOnlyRefTransaction(ctx, commonDirFile, nil, false, verifyLines)
}

func verifyAdminDirOwnership(binding store.RequestWorkspace) error {
	adminDir := binding.Identity.AdminGitDir
	if adminDir == "" || !filepath.IsAbs(adminDir) || filepath.Clean(adminDir) != adminDir {
		return fmt.Errorf("%w: invalid admin git dir", ErrWorkspaceReplaced)
	}
	expectedParent := filepath.Join(binding.RepoCommonDir, "worktrees")
	if filepath.Dir(adminDir) != expectedParent {
		return fmt.Errorf("%w: admin git dir outside repository worktrees dir", ErrWorkspaceReplaced)
	}
	marker, exists, err := readAdminMarker(adminDir)
	if err != nil || !exists || marker != binding.Identity.AdminMarker {
		return fmt.Errorf("%w: admin marker mismatch", ErrWorkspaceReplaced)
	}
	return nil
}

// ReconcileInterruptedCleanup inspects a workspace left in 'cleaning' state
// after a daemon crash: restores any quarantined checkout back to WorktreePath,
// returns intact=true if the live checkout still verifies cleanly, or gone=true
// if both the checkout and its verified admin dir were already removed.
func (m Manager) ReconcileInterruptedCleanup(ctx context.Context, binding store.RequestWorkspace) (intact, gone bool) {
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return false, false
	}
	quarantineRoot := filepath.Join(worktreesRoot, cleanupQuarantineDirName)
	prefix := binding.RequestID + "-"
	if entries, rErr := os.ReadDir(quarantineRoot); rErr == nil {
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), prefix) {
				qPath := filepath.Join(quarantineRoot, ent.Name())
				if !WorktreePathExists(binding.WorktreePath) {
					_ = os.Rename(qPath, binding.WorktreePath)
				}
			}
		}
	}
	readyView := binding
	readyView.State = store.RequestWorkspaceReady
	if _, vErr := m.Verify(ctx, readyView); vErr == nil {
		return true, false
	}
	if !WorktreePathExists(binding.WorktreePath) && !WorktreePathExists(binding.Identity.AdminGitDir) {
		return false, true
	}
	return false, false
}

// WorktreePathExists reports whether path still exists on disk.
func WorktreePathExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}
