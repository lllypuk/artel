package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	cleanupLockTempPrefix    = ".artel-cleanup-lock-"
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
	if _, err := verifyDirectBranchRef(ctx, projectRoot, "refs/heads/"+targetBranch); err != nil {
		return "", "", fmt.Errorf("%w: local target branch refs/heads/%s must be a direct ref: %w", ErrInvalidRepository, targetBranch, err)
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
	if hasRetainedAdminData(binding.Identity.AdminGitDir) {
		addReason("retained_submodule_repository")
	}
	if nested, nErr := hasNestedGitMetadata(binding.WorktreePath); nErr != nil || nested {
		addReason("nested_git_repository")
	}
	out.Clean = checkCleanupIgnoredClean(ctx, binding.Identity.AdminGitDir, binding.WorktreePath, addReason) &&
		!slices.Contains(out.Reasons, "nested_git_repository") &&
		!slices.Contains(out.Reasons, "retained_submodule_repository")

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
		"index.lock",
		"HEAD.lock",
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
		_, err := os.Lstat(filepath.Join(adminGitDir, name))
		if err == nil || !errors.Is(err, os.ErrNotExist) {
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
	// - worktree is NOT locked and has NO in-progress Git operation / index.lock / HEAD.lock
	// - zero dirty/untracked/ignored files, zero hidden index flags, zero gitlinks, zero unsafe filters
	if verifyErr := verifyQuarantinedWorktreeBeforeDelete(ctx, binding, stagedPath, expectedHeadRev); verifyErr != nil {
		_ = os.Rename(stagedPath, binding.WorktreePath)
		return verifyErr
	}

	// Acquire exclusive per-worktree index.lock & HEAD.lock via atomic hardlink
	// of a sentinel-stamped file so (a) no concurrent Git process can hold or
	// acquire a live lock during deletion and (b) crash recovery of a .staged
	// checkout removes ONLY Artel's own cleanup locks, never another Git process's.
	releaseWTLocks, wtLockErr := acquireCleanupWorktreeLocks(binding.Identity.AdminGitDir, binding.Identity.AdminMarker)
	if wtLockErr != nil {
		_ = os.Rename(stagedPath, binding.WorktreePath)
		return fmt.Errorf("%w: active worktree lock detected before removal: %w", ErrWorktreeDirty, wtLockErr)
	}

	// Point-of-no-return marker: rename .staged -> .deleting BEFORE removing any
	// byte so interrupted recovery NEVER restores a partially deleted checkout.
	deletingPath := filepath.Join(quarantineRoot, baseToken+cleanupDeleteSuffix)
	if err := os.Rename(stagedPath, deletingPath); err != nil {
		releaseWTLocks()
		_ = os.Rename(stagedPath, binding.WorktreePath)
		return fmt.Errorf("%w: failed to mark worktree for deletion: %w", ErrWorkspaceAmbiguous, err)
	}

	// Delete the quarantined directory and the verified per-worktree admin dir
	// (removing artel-workspace-id LAST so a mid-delete crash keeps ownership verifiable).
	if err := os.RemoveAll(deletingPath); err != nil {
		return fmt.Errorf("%w: remove quarantined worktree: %w", ErrInvalidRepository, err)
	}
	if err := removeAdminDirMarkerLast(binding.Identity.AdminGitDir); err != nil {
		return fmt.Errorf("%w: remove worktree admin dir: %w", ErrInvalidRepository, err)
	}
	return nil
}

func cleanupLockSentinel(adminMarker string) []byte {
	return []byte("artel-cleanup-lock:" + adminMarker + "\n")
}

func acquireCleanupWorktreeLocks(adminDir, adminMarker string) (func(), error) {
	sentinel := cleanupLockSentinel(adminMarker)
	tmpPath := filepath.Join(adminDir, cleanupLockTempPrefix+uuid.NewV4().String())
	if err := os.WriteFile(tmpPath, sentinel, 0o600); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	indexLock := filepath.Join(adminDir, "index.lock")
	headLock := filepath.Join(adminDir, "HEAD.lock")
	// Hardlink provides atomic O_EXCL creation with sentinel content present from nanosecond zero.
	if err := os.Link(tmpPath, indexLock); err != nil {
		return nil, err
	}
	if err := os.Link(tmpPath, headLock); err != nil {
		_ = os.Remove(indexLock)
		return nil, err
	}
	return func() {
		_ = os.Remove(headLock)
		_ = os.Remove(indexLock)
	}, nil
}

// removeOwnedCleanupWorktreeLocks deletes index.lock, HEAD.lock, and temp lock
// files in adminDir ONLY when their content matches this workspace's cleanup
// sentinel (never touching another Git process's real lock).
func removeOwnedCleanupWorktreeLocks(adminDir, adminMarker string) {
	if adminDir == "" || adminMarker == "" {
		return
	}
	sentinel := cleanupLockSentinel(adminMarker)
	for _, name := range []string{"HEAD.lock", "index.lock"} {
		p := filepath.Join(adminDir, name)
		// #nosec G304 -- verified private worktree admin directory
		raw, err := os.ReadFile(p)
		if err == nil && bytes.Equal(raw, sentinel) {
			_ = os.Remove(p)
		}
	}
	if entries, err := os.ReadDir(adminDir); err == nil {
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), cleanupLockTempPrefix) {
				_ = os.Remove(filepath.Join(adminDir, ent.Name()))
			}
		}
	}
}

func removeAdminDirMarkerLast(adminDir string) error {
	entries, err := os.ReadDir(adminDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, ent := range entries {
		if ent.Name() == adminMarkerFile {
			continue
		}
		if err := os.RemoveAll(filepath.Join(adminDir, ent.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(adminDir, adminMarkerFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(adminDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func verifyQuarantinedWorktreeBeforeDelete(ctx context.Context, binding store.RequestWorkspace, stagedPath, expectedHeadRev string) error {
	adminDir := binding.Identity.AdminGitDir
	if hasGitOperationInProgress(adminDir) {
		return fmt.Errorf("%w: git operation started before removal", ErrWorktreeDirty)
	}
	if _, err := os.Lstat(filepath.Join(adminDir, "locked")); err == nil || !errors.Is(err, os.ErrNotExist) {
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
	if nested, nErr := hasNestedGitMetadata(stagedPath); nErr != nil || nested {
		return fmt.Errorf("%w: nested git repository detected before removal", ErrWorktreeDirty)
	}
	if hasRetainedAdminData(adminDir) {
		return fmt.Errorf("%w: retained submodule repository detected in worktree admin dir", ErrWorkspaceAmbiguous)
	}
	var lateReasons []string
	if !checkCleanupIgnoredClean(ctx, adminDir, stagedPath, func(r string) {
		lateReasons = append(lateReasons, r)
	}) || len(lateReasons) > 0 {
		return fmt.Errorf("%w: worktree changed before removal (%s)", ErrWorktreeDirty, strings.Join(lateReasons, ","))
	}
	return nil
}

// verifyDirectBranchRef proves via `git for-each-ref` with strict stderr
// rejection that fullRef exists, is NOT a symbolic ref, and returns its exact
// object OID. Any Git error, cancellation, timeout, or symref fails closed.
func verifyDirectBranchRef(ctx context.Context, gitDirOrRepo, fullRef string) (string, error) {
	raw, _, err := gitRunActivityStream(ctx, gitDirOrRepo, "", "", DefaultActivityMaxBytes, rejectGitStderr,
		"for-each-ref", "--format=%(symref)%00%(objectname)", "--", fullRef)
	if err != nil {
		return "", err
	}
	trimmed := bytes.TrimSuffix(raw, []byte{'\n'})
	if len(trimmed) == 0 || bytes.Contains(trimmed, []byte{'\n'}) {
		return "", fmt.Errorf("%w: branch ref %s not found or ambiguous", ErrInvalidRepository, fullRef)
	}
	parts := bytes.Split(trimmed, []byte{0})
	if len(parts) != 2 {
		return "", fmt.Errorf("%w: unexpected ref format for %s", ErrInvalidRepository, fullRef)
	}
	if len(parts[0]) > 0 {
		return "", fmt.Errorf("%w: branch ref %s is a symbolic ref", ErrInvalidRepository, fullRef)
	}
	oid := string(parts[1])
	if !validAnyCommitSHA(oid) {
		return "", fmt.Errorf("%w: invalid oid for %s", ErrInvalidRepository, fullRef)
	}
	return oid, nil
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
	// Under the held verify-only ref locks, strictly prove neither ref is symbolic
	// and both still point directly to the expected commits.
	targetOID, tErr := verifyDirectBranchRef(ctx, repoCommonDir, targetRef)
	reqOID, rErr := verifyDirectBranchRef(ctx, repoCommonDir, reqRef)
	if tErr != nil || rErr != nil || targetOID != expectedTargetRev || reqOID != expectedHeadRev {
		release()
		return nil, fmt.Errorf("%w: cleanup target and request branches must be direct local refs at verified revisions", ErrInvalidRepository)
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
// after a daemon crash with strict filesystem error handling:
//   - Any non-ErrNotExist filesystem error fails closed (intact=false, gone=false).
//   - Any '.deleting' quarantine entry is past the point of no return: finish
//     deleting it and the verified admin dir, returning gone=true only when every
//     path is strictly ErrNotExist.
//   - Any '.staged' quarantine entry restores back to WorktreePath (never falling
//     through to deletion if restore fails).
//   - If WorktreePath is strictly absent and no quarantine exists, removes the
//     admin dir ONLY if its gitdir backpointer still matches binding.WorktreePath
//     (never deleting a moved live checkout's registration) or it is an already-
//     emptied admin dir left after marker-last removal.
func (m Manager) ReconcileInterruptedCleanup(ctx context.Context, binding store.RequestWorkspace) (intact, gone bool) {
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return false, false
	}
	stagedPaths, deletingPaths, qErr := scanCleanupQuarantineStrict(filepath.Join(worktreesRoot, cleanupQuarantineDirName), binding.RequestID)
	if qErr != nil {
		return false, false
	}

	// Past point of no return: finish forward, never roll back!
	if len(deletingPaths) > 0 {
		for _, dp := range deletingPaths {
			if err := os.RemoveAll(dp); err != nil {
				return false, false
			}
		}
		if err := removeVerifiedAdminDirForRecovery(binding, true); err != nil {
			return false, false
		}
		return false, allCleanupPathsAbsentStrict(binding, deletingPaths)
	}

	wtExists, err := pathExistsStrict(binding.WorktreePath)
	if err != nil {
		return false, false
	}

	// Reversible pre-delete stage: remove any Artel-owned pre-delete sentinel
	// locks and restore the intact checkout; NEVER fall through on error.
	if len(stagedPaths) > 0 {
		removeOwnedCleanupWorktreeLocks(binding.Identity.AdminGitDir, binding.Identity.AdminMarker)
		if !wtExists {
			if err := os.Rename(stagedPaths[0], binding.WorktreePath); err != nil {
				return false, false
			}
			wtExists = true
		}
	}

	if wtExists {
		removeOwnedCleanupWorktreeLocks(binding.Identity.AdminGitDir, binding.Identity.AdminMarker)
		if verifyCheckoutFSIdentity(binding) == nil && verifyAdminDirOwnership(binding) == nil {
			return true, false
		}
		return false, false
	}

	// Checkout and quarantine are strictly absent; remove verified admin dir ONLY
	// if it still belongs to binding.WorktreePath (not moved via git worktree move).
	if err := removeVerifiedAdminDirForRecovery(binding, false); err != nil {
		return false, false
	}
	return false, allCleanupPathsAbsentStrict(binding, nil)
}

func scanCleanupQuarantineStrict(quarantineRoot, requestID string) (stagedPaths, deletingPaths []string, err error) {
	entries, rErr := os.ReadDir(quarantineRoot)
	if rErr != nil {
		if errors.Is(rErr, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, rErr
	}
	prefix := requestID + "-"
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		full := filepath.Join(quarantineRoot, name)
		switch {
		case strings.HasSuffix(name, cleanupDeleteSuffix):
			deletingPaths = append(deletingPaths, full)
		case strings.HasSuffix(name, cleanupStageSuffix):
			stagedPaths = append(stagedPaths, full)
		}
	}
	return stagedPaths, deletingPaths, nil
}

func removeVerifiedAdminDirForRecovery(binding store.RequestWorkspace, pastDeletingPoint bool) error {
	adminDir := binding.Identity.AdminGitDir
	exists, err := pathExistsStrict(adminDir)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if adminDir == "" || !filepath.IsAbs(adminDir) || filepath.Clean(adminDir) != adminDir ||
		filepath.Dir(adminDir) != filepath.Join(binding.RepoCommonDir, "worktrees") {
		return ErrWorkspaceReplaced
	}
	// If a crash happened after removeAdminDirMarkerLast unlinked the marker
	// and before os.Remove(adminDir), the directory is strictly empty.
	entries, rErr := os.ReadDir(adminDir)
	if rErr != nil {
		return rErr
	}
	if len(entries) == 0 {
		return os.Remove(adminDir)
	}
	if err := verifyAdminDirOwnership(binding); err != nil {
		return err
	}
	// Unless we already observed a .deleting directory, check the gitdir backpointer
	// when present so a checkout relocated with `git worktree move` is NEVER deleted!
	if !pastDeletingPoint {
		gitdirFile := filepath.Join(adminDir, "gitdir")
		// #nosec G304 -- verified private worktree admin directory
		raw, gErr := os.ReadFile(gitdirFile)
		if gErr == nil {
			expectedGitFile := filepath.Join(binding.WorktreePath, ".git")
			if strings.TrimSpace(string(raw)) != expectedGitFile {
				return fmt.Errorf("%w: admin gitdir backpointer moved", ErrWorkspaceReplaced)
			}
		} else if !errors.Is(gErr, os.ErrNotExist) {
			return gErr
		}
	}
	return removeAdminDirMarkerLast(adminDir)
}

func pathExistsStrict(path string) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, ErrInvalidInput
	}
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func allCleanupPathsAbsentStrict(binding store.RequestWorkspace, extra []string) bool {
	if exists, err := pathExistsStrict(binding.WorktreePath); err != nil || exists {
		return false
	}
	if exists, err := pathExistsStrict(binding.Identity.AdminGitDir); err != nil || exists {
		return false
	}
	for _, p := range extra {
		if exists, err := pathExistsStrict(p); err != nil || exists {
			return false
		}
	}
	return true
}

// hasNestedGitMetadata walks worktreePath without following symlinks and
// reports true if any subdirectory contains a nested '.git' directory, file,
// or symlink (excluding the top-level worktree '.git' file). Any directory
// read error fails closed.
func hasNestedGitMetadata(worktreePath string) (bool, error) {
	found := false
	errStop := errors.New("nested git found")
	err := filepath.WalkDir(worktreePath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == worktreePath {
			return nil
		}
		rel, err := filepath.Rel(worktreePath, path)
		if err != nil {
			return err
		}
		if rel == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".git" {
			found = true
			return errStop
		}
		return nil
	})
	if errors.Is(err, errStop) {
		return true, nil
	}
	return found, err
}

// WorktreePathExists reports whether path still exists on disk.
func WorktreePathExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}

// hasRetainedAdminData fails closed if the linked worktree's admin directory
// holds retained submodule repositories ('modules') or local object storage
// ('objects') whose unpushed commits would be lost if the admin dir is deleted.
func hasRetainedAdminData(adminGitDir string) bool {
	if adminGitDir == "" {
		return true
	}
	for _, name := range []string{"modules", "objects"} {
		_, err := os.Lstat(filepath.Join(adminGitDir, name))
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// VerifyCandidateTipForCards delegates directly to ValidateCloseRevisions on
// binding's live verified HEAD so close-readiness matches the exact Git close,
// run-checks, and review admission rules (including single-card exact match,
// HEAD != base, and card revisions strictly in (base, tip]).
func (m Manager) VerifyCandidateTipForCards(ctx context.Context, binding store.RequestWorkspace, cardRevs []string) (string, error) {
	verified, err := m.Verify(ctx, binding)
	if err != nil {
		return "", err
	}
	if _, err := m.ValidateCloseRevisions(ctx, binding, verified.HeadRevision, cardRevs); err != nil {
		return "", err
	}
	return verified.HeadRevision, nil
}
