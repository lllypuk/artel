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

const (
	cleanupQuarantineDirName = ".cleanup-quarantine"
	cleanupStageSuffix       = ".staged"
	cleanupDeleteSuffix      = ".deleting"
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
	if isSymbolicBranchRef(ctx, projectRoot, "refs/heads/"+targetBranch) {
		return "", "", fmt.Errorf("%w: local target branch refs/heads/%s must not be a symbolic ref", ErrInvalidRepository, targetBranch)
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
	// before final HEAD/lock/clean verification so an external editor creating a
	// file or switching HEAD at binding.WorktreePath cannot race with deletion.
	quarantineRoot := filepath.Join(worktreesRoot, cleanupQuarantineDirName)
	if err := local.EnsurePrivateDir(quarantineRoot); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	baseToken := binding.RequestID + "-" + uuid.NewV4().String()
	stagedPath := filepath.Join(quarantineRoot, baseToken+cleanupStageSuffix)
	if err := os.Rename(binding.WorktreePath, stagedPath); err != nil {
		return fmt.Errorf("%w: failed to quarantine worktree: %w", ErrWorkspaceAmbiguous, err)
	}

	// Final strict verification inside reversible .staged quarantine:
	// - linked worktree HEAD is STILL symbolic ref refs/heads/<branch> at expectedHeadRev (not detached!)
	// - worktree is NOT locked and has NO in-progress Git operation
	// - zero dirty/untracked/ignored files, zero hidden index flags, zero gitlinks, zero unsafe filters
	if verifyErr := verifyQuarantinedWorktreeBeforeDelete(ctx, binding, stagedPath, expectedHeadRev); verifyErr != nil {
		_ = os.Rename(stagedPath, binding.WorktreePath)
		return verifyErr
	}

	// Point-of-no-return marker: rename .staged -> .deleting BEFORE removing any
	// byte so interrupted recovery NEVER restores a partially deleted checkout.
	deletingPath := filepath.Join(quarantineRoot, baseToken+cleanupDeleteSuffix)
	if err := os.Rename(stagedPath, deletingPath); err != nil {
		_ = os.Rename(stagedPath, binding.WorktreePath)
		return fmt.Errorf("%w: failed to mark worktree for deletion: %w", ErrWorkspaceAmbiguous, err)
	}

	// Delete the quarantined directory and the verified per-worktree admin dir.
	if err := os.RemoveAll(deletingPath); err != nil {
		return fmt.Errorf("%w: remove quarantined worktree: %w", ErrInvalidRepository, err)
	}
	if err := os.RemoveAll(binding.Identity.AdminGitDir); err != nil {
		return fmt.Errorf("%w: remove worktree admin dir: %w", ErrInvalidRepository, err)
	}
	return nil
}

func verifyQuarantinedWorktreeBeforeDelete(ctx context.Context, binding store.RequestWorkspace, stagedPath, expectedHeadRev string) error {
	adminDir := binding.Identity.AdminGitDir
	if hasGitOperationInProgress(adminDir) {
		return fmt.Errorf("%w: git operation started before removal", ErrWorktreeDirty)
	}
	if _, err := os.Lstat(filepath.Join(adminDir, "locked")); err == nil {
		return fmt.Errorf("%w: worktree locked before removal", ErrWorktreeDirty)
	}
	headSym, _, err := gitRunActivityString(ctx, stagedPath, adminDir, stagedPath, DefaultActivityMaxBytes, rejectGitStderr,
		"symbolic-ref", "--quiet", "HEAD")
	if err != nil || headSym != "refs/heads/"+binding.Branch {
		return fmt.Errorf("%w: linked worktree HEAD detached or switched before removal", ErrBranchMismatch)
	}
	headSHA, _, err := gitRunActivityString(ctx, stagedPath, adminDir, stagedPath, DefaultActivityMaxBytes, rejectGitStderr,
		"rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || headSHA != expectedHeadRev {
		return fmt.Errorf("%w: linked worktree HEAD changed before removal", ErrRevisionMismatch)
	}
	if err := rejectUnsafeActivityGitFilters(ctx, stagedPath, DefaultActivityMaxBytes, rejectGitStderr); err != nil {
		return err
	}
	stagedBinding := binding
	stagedBinding.WorktreePath = stagedPath
	if hidden, hErr := worktreeHasHiddenIndexFlags(ctx, stagedBinding); hErr != nil || hidden {
		return fmt.Errorf("%w: hidden index flags detected before removal", ErrWorkspaceAmbiguous)
	}
	if hasSubs, sErr := worktreeHasGitlinkEntries(ctx, stagedBinding, rejectGitStderr); sErr != nil || hasSubs {
		return fmt.Errorf("%w: submodule entries detected before removal", ErrWorkspaceAmbiguous)
	}
	var lateReasons []string
	if !checkCleanupIgnoredClean(ctx, adminDir, stagedPath, func(r string) {
		lateReasons = append(lateReasons, r)
	}) || len(lateReasons) > 0 {
		return fmt.Errorf("%w: worktree changed before removal (%s)", ErrWorktreeDirty, strings.Join(lateReasons, ","))
	}
	return nil
}

func isSymbolicBranchRef(ctx context.Context, gitDirOrRepo, fullRef string) bool {
	_, _, err := gitRunActivityString(ctx, gitDirOrRepo, "", "", DefaultActivityMaxBytes, false,
		"symbolic-ref", "--quiet", fullRef)
	return err == nil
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
	release, err := runVerifyOnlyRefTransaction(ctx, commonDirFile, nil, false, verifyLines)
	if err != nil {
		return nil, err
	}
	// Under the held verify-only ref locks, confirm neither ref is symbolic.
	if isSymbolicBranchRef(ctx, repoCommonDir, targetRef) || isSymbolicBranchRef(ctx, repoCommonDir, reqRef) {
		release()
		return nil, fmt.Errorf("%w: cleanup target and request branches must be direct local refs", ErrInvalidRepository)
	}
	return release, nil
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
// after a daemon crash:
//   - Any '.deleting' quarantine entry is past the point of no return: finish
//     deleting it and the verified admin dir, returning gone=true (NEVER restore).
//   - Any '.staged' quarantine entry has zero bytes deleted: restore it back to
//     WorktreePath and verify intact, returning intact=true.
//   - If the live WorktreePath is already gone and only the verified admin dir
//     remains, remove the verified admin dir and return gone=true.
func (m Manager) ReconcileInterruptedCleanup(ctx context.Context, binding store.RequestWorkspace) (intact, gone bool) {
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return false, false
	}
	quarantineRoot := filepath.Join(worktreesRoot, cleanupQuarantineDirName)
	prefix := binding.RequestID + "-"
	var stagedPaths, deletingPaths []string
	if entries, rErr := os.ReadDir(quarantineRoot); rErr == nil {
		for _, ent := range entries {
			name := ent.Name()
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			full := filepath.Join(quarantineRoot, name)
			if strings.HasSuffix(name, cleanupDeleteSuffix) {
				deletingPaths = append(deletingPaths, full)
			} else if strings.HasSuffix(name, cleanupStageSuffix) {
				stagedPaths = append(stagedPaths, full)
			}
		}
	}

	// Past point of no return: finish forward, never roll back!
	if len(deletingPaths) > 0 {
		for _, dp := range deletingPaths {
			_ = os.RemoveAll(dp)
		}
		removeVerifiedAdminDirIfPresent(binding)
		return false, !WorktreePathExists(binding.WorktreePath) && !WorktreePathExists(binding.Identity.AdminGitDir) && !anyPathExists(deletingPaths)
	}

	// Reversible pre-delete stage: restore intact checkout if live path is absent.
	if len(stagedPaths) > 0 && !WorktreePathExists(binding.WorktreePath) {
		_ = os.Rename(stagedPaths[0], binding.WorktreePath)
	}

	if WorktreePathExists(binding.WorktreePath) {
		readyView := binding
		readyView.State = store.RequestWorkspaceReady
		if _, vErr := m.Verify(ctx, readyView); vErr == nil {
			return true, false
		}
		return false, false
	}

	// Checkout and quarantine are gone; finish removing verified admin dir if left behind.
	removeVerifiedAdminDirIfPresent(binding)
	if !WorktreePathExists(binding.WorktreePath) && !WorktreePathExists(binding.Identity.AdminGitDir) {
		return false, true
	}
	return false, false
}

func removeVerifiedAdminDirIfPresent(binding store.RequestWorkspace) {
	if !WorktreePathExists(binding.Identity.AdminGitDir) {
		return
	}
	if verifyAdminDirOwnership(binding) == nil {
		_ = os.RemoveAll(binding.Identity.AdminGitDir)
	}
}

func anyPathExists(paths []string) bool {
	for _, p := range paths {
		if WorktreePathExists(p) {
			return true
		}
	}
	return false
}

// WorktreePathExists reports whether path still exists on disk.
func WorktreePathExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}
