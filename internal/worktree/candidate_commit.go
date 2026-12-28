package worktree

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/store"
)

// PreparedCandidateCommit captures the deterministic Git objects created from
// a submitted developer worktree BEFORE any branch reference is updated.
type PreparedCandidateCommit struct {
	ExpectedTip  string
	IndexTreeOID string
	TreeOID      string
	TargetSHA    string
}

// CandidateCommitApplyResult reports whether the atomic CAS updated the branch
// or reconciled a branch that had already advanced to TargetSHA before a crash.
type CandidateCommitApplyResult struct {
	TargetSHA      string
	AlreadyApplied bool
	Verified       VerifiedWorkspace
}

// PrepareCandidateCommit validates the request worktree (including unsafe Git
// filters, gitlinks, hidden index flags, and sensitive/forbidden dirty paths),
// enforces the pinned turn-start requiredExpectedTip against drift before
// prepare, snapshots the current worktree index tree OID, stages the working
// tree into an isolated temporary GIT_INDEX_FILE, and creates a detached commit
// object on top of the verified branch tip without advancing any branch ref.
func (m Manager) PrepareCandidateCommit(ctx context.Context, binding store.RequestWorkspace, requiredExpectedTip, summary string) (PreparedCandidateCommit, error) {
	if strings.TrimSpace(summary) == "" {
		return PreparedCandidateCommit{}, ErrInvalidInput
	}
	verified, err := m.Verify(ctx, binding)
	if err != nil {
		return PreparedCandidateCommit{}, err
	}
	if verified.HeadRevision != verified.BranchRevision || !validAnyCommitSHA(verified.BranchRevision) {
		return PreparedCandidateCommit{}, ErrRevisionMismatch
	}
	if !validAnyCommitSHA(requiredExpectedTip) || verified.BranchRevision != requiredExpectedTip {
		return PreparedCandidateCommit{}, fmt.Errorf("%w: branch tip drifted before candidate prepare", ErrRevisionMismatch)
	}
	if err := verifyWorktreeCommitEligibility(ctx, binding); err != nil {
		return PreparedCandidateCommit{}, err
	}
	indexTreeOID, err := readCurrentWorktreeIndexTreeOID(ctx, binding.WorktreePath)
	if err != nil {
		return PreparedCandidateCommit{}, err
	}
	treeOID, err := buildCandidateTreeFromTempIndex(ctx, binding.WorktreePath, verified.BranchRevision)
	if err != nil {
		return PreparedCandidateCommit{}, err
	}
	baseTree, err := resolveCommitTreeOID(ctx, binding.WorktreePath, verified.BranchRevision)
	if err != nil {
		return PreparedCandidateCommit{}, err
	}
	if treeOID == baseTree {
		return PreparedCandidateCommit{}, ErrNoSubmittedWork
	}
	if err := verifyTreeChangedPathsSafe(ctx, binding.WorktreePath, baseTree, treeOID); err != nil {
		return PreparedCandidateCommit{}, err
	}
	targetSHA, err := createCandidateCommitObject(ctx, binding.WorktreePath, treeOID, verified.BranchRevision, summary)
	if err != nil {
		return PreparedCandidateCommit{}, err
	}
	return PreparedCandidateCommit{
		ExpectedTip:  verified.BranchRevision,
		IndexTreeOID: indexTreeOID,
		TreeOID:      treeOID,
		TargetSHA:    targetSHA,
	}, nil
}

// VerifyPreparedCandidateForRecovery re-checks a durable 'prepared' intent on
// restart when the branch tip is still at expectedTip (crash before CAS). It
// verifies binding, exact branch symbolic-ref, zero forbidden dirty paths or
// unsafe filters/gitlinks, identical computed working-tree OID, and existence
// of targetSHA.
func (m Manager) VerifyPreparedCandidateForRecovery(
	ctx context.Context,
	binding store.RequestWorkspace,
	expectedTip, expectedTreeOID, expectedTargetSHA string,
) error {
	verified, err := m.Verify(ctx, binding)
	if err != nil {
		return err
	}
	if verified.HeadRevision != expectedTip || verified.BranchRevision != expectedTip {
		return ErrRevisionMismatch
	}
	if err := verifyWorktreeCommitEligibility(ctx, binding); err != nil {
		return err
	}
	gotTree, err := buildCandidateTreeFromTempIndex(ctx, binding.WorktreePath, expectedTip)
	if err != nil {
		return err
	}
	if gotTree != expectedTreeOID {
		return fmt.Errorf("%w: working tree changed before prepared candidate CAS", ErrWorkspaceAmbiguous)
	}
	commitTree, parentSHA, err := inspectCommitTreeAndParent(ctx, binding.WorktreePath, expectedTargetSHA)
	if err != nil {
		return err
	}
	if commitTree != expectedTreeOID || parentSHA != expectedTip {
		return fmt.Errorf("%w: prepared commit object does not match expected tree/parent", ErrWorkspaceAmbiguous)
	}
	baseTree, err := resolveCommitTreeOID(ctx, binding.WorktreePath, expectedTip)
	if err != nil {
		return err
	}
	return verifyTreeChangedPathsSafe(ctx, binding.WorktreePath, baseTree, expectedTreeOID)
}

// ApplyPreparedCandidateCommitCAS validates the real worktree index BEFORE
// moving the branch, atomically updates ONLY the request's own branch ref via
// a standalone --no-deref CAS ref transaction (NEVER nested inside verify-only
// WithLockedTip), safely publishes the replacement worktree index under an
// atomic daemon-owned sentinel index.lock, and confirms the worktree is clean
// at targetSHA.
func (m Manager) ApplyPreparedCandidateCommitCAS(
	ctx context.Context,
	binding store.RequestWorkspace,
	intentID, expectedTip, expectedIndexTreeOID, expectedTreeOID, targetSHA string,
	isRecovery bool,
	afterCASBeforeSync func() error,
) (CandidateCommitApplyResult, error) {
	verified, err := m.Verify(ctx, binding)
	if err != nil {
		return CandidateCommitApplyResult{}, err
	}
	wantRef, ok := expectedBranchRef(binding.Branch)
	if !ok {
		return CandidateCommitApplyResult{}, ErrInvalidInput
	}
	if err := verifyCandidateHeadSymbolicRef(ctx, binding.WorktreePath, wantRef); err != nil {
		return CandidateCommitApplyResult{}, err
	}

	alreadyApplied := verified.BranchRevision == targetSHA
	if isRecovery && alreadyApplied {
		// Under exclusive startup cleanupLock, remove ONLY a stale index.lock
		// whose bytes match this intent's own daemon sentinel (never a foreign lock).
		removeOwnedCandidateIndexLock(ctx, binding.WorktreePath, intentID)
	}
	if err := verifyWorktreeIndexMatchesExpected(ctx, binding.WorktreePath, expectedIndexTreeOID, expectedTreeOID, alreadyApplied); err != nil {
		return CandidateCommitApplyResult{}, err
	}

	if !alreadyApplied {
		if verified.BranchRevision != expectedTip {
			return CandidateCommitApplyResult{}, fmt.Errorf("%w: branch tip %s drifted from expected %s", ErrRevisionMismatch, verified.BranchRevision, expectedTip)
		}
		// Atomically lock and verify the worktree's HEAD (Git 2.43+ compatible
		// --no-deref verify HEAD + direct symbolic-ref check under the lock,
		// blocking concurrent git checkout/switch in the worktree) while
		// executing the standalone branch CAS from binding.ProjectRoot.
		releaseHeadLock, headErr := lockCandidateHeadVerifyOnly(ctx, binding.WorktreePath, binding.RepoCommonDir, wantRef, expectedTip)
		if headErr != nil {
			return CandidateCommitApplyResult{}, headErr
		}
		casErr := applyCandidateRefCAS(ctx, binding.ProjectRoot, wantRef, expectedTip, targetSHA)
		releaseHeadLock()
		if casErr != nil {
			return CandidateCommitApplyResult{}, casErr
		}
		if afterCASBeforeSync != nil {
			if hookErr := afterCASBeforeSync(); hookErr != nil {
				return CandidateCommitApplyResult{TargetSHA: targetSHA}, hookErr
			}
		}
	}

	if err := verifyCandidateHeadSymbolicRef(ctx, binding.WorktreePath, wantRef); err != nil {
		return CandidateCommitApplyResult{TargetSHA: targetSHA}, err
	}
	if err := syncWorktreeIndexSafelyAfterCAS(ctx, binding.WorktreePath, intentID, expectedIndexTreeOID, expectedTreeOID, targetSHA); err != nil {
		return CandidateCommitApplyResult{TargetSHA: targetSHA}, err
	}
	clean, err := m.VerifyCleanWorkspace(ctx, binding, ActivityOptions{
		Timeout:  defaultGitTimeout,
		MaxBytes: DefaultActivityMaxBytes,
	})
	if err != nil {
		return CandidateCommitApplyResult{TargetSHA: targetSHA}, err
	}
	if clean.HeadRevision != targetSHA || clean.BranchRevision != targetSHA {
		return CandidateCommitApplyResult{TargetSHA: targetSHA}, ErrRevisionMismatch
	}
	if err := verifyNoCandidateDirtyOrIgnoredPaths(ctx, binding.WorktreePath); err != nil {
		return CandidateCommitApplyResult{TargetSHA: targetSHA}, err
	}
	return CandidateCommitApplyResult{
		TargetSHA:      targetSHA,
		AlreadyApplied: alreadyApplied,
		Verified:       clean,
	}, nil
}

func verifyCandidateHeadSymbolicRef(ctx context.Context, wtDir, wantRef string) error {
	symRef, code, err := gitRunString(ctx, defaultGitTimeout, wtDir, true, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	if err != nil {
		if code == 1 {
			return ErrBranchMismatch
		}
		return err
	}
	if symRef != wantRef {
		return ErrBranchMismatch
	}
	return nil
}

// VerifyNoCandidateDirtyOrIgnoredPaths verifies fail-closed that no tracked,
// untracked, unmerged, or ignored/excluded (!!) paths remain in the candidate
// worktree after CAS and index synchronization.
func (v VerifiedWorkspace) VerifyNoCandidateDirtyOrIgnoredPaths(ctx context.Context) error {
	if v.Binding.State != store.RequestWorkspaceReady {
		return ErrWorkspaceNotReady
	}
	return verifyNoCandidateDirtyOrIgnoredPaths(ctx, v.Binding.WorktreePath)
}

func verifyNoCandidateDirtyOrIgnoredPaths(ctx context.Context, wtDir string) error {
	dirtyPaths, err := listPorcelainDirtyPaths(ctx, wtDir)
	if err != nil {
		return err
	}
	if len(dirtyPaths) > 0 {
		return ErrWorktreeDirty
	}
	return nil
}

func verifyWorktreeCommitEligibility(ctx context.Context, binding store.RequestWorkspace) error {
	if hasGitOperationInProgress(binding.Identity.AdminGitDir) {
		return fmt.Errorf("%w: git operation in progress", ErrWorkspaceAmbiguous)
	}
	if err := rejectUnsafeActivityGitFilters(ctx, binding.WorktreePath, DefaultActivityMaxBytes, rejectGitStderr); err != nil {
		return err
	}
	hasGitlinks, err := worktreeHasGitlinkEntries(ctx, binding, rejectGitStderr)
	if err != nil {
		return err
	}
	if hasGitlinks {
		return fmt.Errorf("%w: gitlink/submodule entries are not supported in candidate commit", ErrWorkspaceAmbiguous)
	}
	hidden, err := worktreeHasHiddenIndexFlags(ctx, binding)
	if err != nil {
		return err
	}
	if hidden {
		return fmt.Errorf("%w: hidden index flags present", ErrWorkspaceAmbiguous)
	}
	// Require a warning-free untracked-file scan using the strict activity runner
	// (rejects unreadable directories / Git warnings as ErrWorkspaceAmbiguous
	// while preserving operational pipe/start/Git failures for retry).
	if _, _, err := gitRunActivityStream(
		ctx, binding.WorktreePath, binding.Identity.AdminGitDir, binding.WorktreePath,
		DefaultActivityMaxBytes, rejectGitStderr,
		"ls-files", "--others", "--exclude-standard", "-z", "--",
	); err != nil {
		return err
	}
	dirtyPaths, err := listPorcelainDirtyPaths(ctx, binding.WorktreePath)
	if err != nil {
		return err
	}
	for _, p := range dirtyPaths {
		if !isSafeActivityPath(p) {
			return fmt.Errorf("%w: forbidden or sensitive dirty path in candidate worktree", ErrUnsafePath)
		}
		if err := checkCandidateDirtyPath(binding.WorktreePath, p); err != nil {
			return err
		}
	}
	return nil
}

func checkCandidateDirtyPath(wtRoot, rel string) error {
	full := filepath.Join(wtRoot, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil // deleted file
	}
	if err != nil {
		if isOperationalOSError(err) {
			return err
		}
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w: unreadable candidate path", ErrUnsafePath)
		}
		return fmt.Errorf("%w: cannot inspect candidate path", ErrWorkspaceAmbiguous)
	}
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 {
		return checkSymlinkWithinWorktree(wtRoot, full)
	}
	if mode.IsDir() {
		// Ordinary tracked-file-to-directory replacements are allowed; any files
		// under the directory appear individually via --untracked-files=all.
		return nil
	}
	if !mode.IsRegular() {
		return fmt.Errorf("%w: unsupported special file type in candidate worktree", ErrUnsafePath)
	}
	// Probe readability of regular files Git will stage so chmod-000 files under
	// a non-root daemon fail closed deterministically before git add -A.
	// #nosec G304 -- full is a verified safe relative path under wtRoot opened with O_NOFOLLOW.
	f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if isOperationalOSError(err) {
			return err
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w: unreadable file in candidate worktree", ErrUnsafePath)
		}
		return fmt.Errorf("%w: cannot open candidate file", ErrWorkspaceAmbiguous)
	}
	_ = f.Close()
	return nil
}

func checkSymlinkWithinWorktree(wtRoot, full string) error {
	target, err := filepath.EvalSymlinks(full)
	if err != nil {
		if isOperationalOSError(err) {
			return err
		}
		return fmt.Errorf("%w: dangling or unreadable symlink in candidate worktree", ErrUnsafePath)
	}
	cleanRoot := filepath.Clean(wtRoot)
	cleanTarget := filepath.Clean(target)
	if cleanTarget != cleanRoot && !strings.HasPrefix(cleanTarget, cleanRoot+string(os.PathSeparator)) {
		return fmt.Errorf("%w: symlink escapes candidate worktree", ErrUnsafePath)
	}
	return nil
}

func listPorcelainDirtyPaths(ctx context.Context, wtDir string) ([]string, error) {
	// Include --ignored=matching so excluded/ignored dirty paths (reported as
	// "!!") fail closed before prepare (while explicitly force-added staged
	// files appear as "A ", not "!!", and remain allowed).
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, true, nil, nil, true,
		"-c", "core.hooksPath="+os.DevNull,
		"-c", "core.fsmonitor=false",
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching",
	)
	if err != nil {
		return nil, err
	}
	var paths []string
	records := bytes.Split(out, []byte{0})
	for i := 0; i < len(records); i++ {
		rec := records[i]
		if len(rec) == 0 {
			continue
		}
		if len(rec) < 4 {
			return nil, ErrWorkspaceAmbiguous
		}
		xy := string(rec[:2])
		p := string(rec[3:])
		if isPorcelainUnmergedState(xy) {
			return nil, fmt.Errorf("%w: unmerged index entries present in candidate worktree", ErrWorkspaceAmbiguous)
		}
		if xy == "!!" {
			return nil, fmt.Errorf("%w: excluded/ignored dirty path in candidate worktree", ErrIgnoredCandidateFiles)
		}
		paths = append(paths, p)
		// Rename/copy records in -z porcelain are followed by an extra NUL-terminated source path.
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			if i+1 < len(records) && len(records[i+1]) > 0 {
				paths = append(paths, string(records[i+1]))
				i++
			}
		}
	}
	return paths, nil
}

func isPorcelainUnmergedState(xy string) bool {
	if len(xy) != 2 {
		return false
	}
	return xy[0] == 'U' || xy[1] == 'U' || xy == "AA" || xy == "DD"
}

func verifyTreeContainsNoGitlinks(ctx context.Context, wtDir, treeOID string) error {
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, true, nil, nil, false,
		"-c", "core.hooksPath="+os.DevNull,
		"-c", "core.fsmonitor=false",
		"ls-tree", "-r", "-z", treeOID,
	)
	if err != nil {
		return err
	}
	for _, entry := range bytes.Split(out, []byte{0}) {
		if bytes.HasPrefix(entry, []byte("160000 ")) {
			return fmt.Errorf("%w: prepared candidate tree contains gitlink entry", ErrWorkspaceAmbiguous)
		}
	}
	return nil
}

// verifyTreeChangedPathsSafe checks every path added, modified, or deleted
// between baseTreeOID and treeOID (with rename detection disabled) against the
// forbidden/sensitive path policy, closing any TOCTOU window between the
// initial porcelain status scan and git add -A.
func verifyTreeChangedPathsSafe(ctx context.Context, wtDir, baseTreeOID, treeOID string) error {
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, true, nil, nil, true,
		"-c", "core.hooksPath="+os.DevNull,
		"-c", "core.fsmonitor=false",
		"diff-tree", "-r", "--no-renames", "--name-only", "-z", baseTreeOID, treeOID,
	)
	if err != nil {
		return err
	}
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		if !isSafeActivityPath(string(rec)) {
			return fmt.Errorf("%w: forbidden or sensitive path in prepared candidate tree", ErrUnsafePath)
		}
	}
	return nil
}

func makePrivateAbsAdminTempDir(adminDir, pattern string) (string, error) {
	absBase, err := filepath.Abs(adminDir)
	if err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp(absBase, pattern)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil { // #nosec G302 -- private temp dir for staging index
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	return tmpDir, nil
}

func isDeterministicGitAddConversionError(stderr string) bool {
	lower := strings.ToLower(stderr)
	for _, pattern := range []string{
		"crlf would be replaced by lf",
		"lf would be replaced by crlf",
		"bom is required in",
		"failed to encode",
		"working-tree-encoding",
		"and back is not the same",
		"cannot encode",
	} {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

func runGitAddAllCandidateIndex(ctx context.Context, wtDir, idxPath string) error {
	runCtx, cancel := context.WithTimeout(ctx, defaultGitTimeout)
	defer cancel()
	cmd := gitCommand(runCtx, wtDir, false, "-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "add", "-A")
	cmd.Env = append(researchGitEnv(false), "LC_ALL=C", "GIT_INDEX_FILE="+idxPath)
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && !isOperationalOSError(err) && isDeterministicGitAddConversionError(stderr.String()) {
			return fmt.Errorf("%w: git staging content conversion failed", ErrCandidateStagingRejected)
		}
		return fmt.Errorf("git add failed: %w", err)
	}
	if stderr.Len() > 0 {
		return fmt.Errorf("%w: git add reported warnings", ErrWorkspaceAmbiguous)
	}
	return nil
}

func buildCandidateTreeFromTempIndex(ctx context.Context, wtDir, _ string) (string, error) {
	realIdxPath, err := resolveWorktreeIndexPath(ctx, wtDir)
	if err != nil {
		return "", err
	}
	// Preserve raw OS/IO errors (e.g. EMFILE, ENOSPC) so transient filesystem
	// failures are never misclassified as deterministic candidate conflicts.
	// #nosec G304 -- realIdxPath is Git's canonical <adminGitDir>/index resolved from verified worktree.
	realIdxBytes, err := os.ReadFile(realIdxPath)
	if err != nil {
		return "", err
	}
	// Create the private temp index inside verified <adminGitDir> (strictly
	// outside wtDir and always absolute) so TMPDIR=. or TMPDIR=<wtDir> can
	// never place staging files inside the worktree being committed.
	tmpDir, err := makePrivateAbsAdminTempDir(filepath.Dir(realIdxPath), ".artel-cand-idx-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	idxPath := filepath.Join(tmpDir, "index")
	// Seed temporary index from a snapshot of the verified real index so
	// force-added ignored files staged by the developer are never dropped.
	// #nosec G703 -- idxPath is a fixed filename inside our own private os.MkdirTemp directory.
	if err := os.WriteFile(idxPath, realIdxBytes, 0o600); err != nil {
		return "", err
	}
	if err := runGitAddAllCandidateIndex(ctx, wtDir, idxPath); err != nil {
		return "", err
	}
	extraEnv := []string{"GIT_INDEX_FILE=" + idxPath}
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, false, extraEnv, nil, false,
		"-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "write-tree",
	)
	if err != nil {
		return "", err
	}
	treeOID := strings.TrimSpace(string(out))
	if !validAnyCommitSHA(treeOID) {
		return "", ErrWorkspaceAmbiguous
	}
	if err := verifyTreeContainsNoGitlinks(ctx, wtDir, treeOID); err != nil {
		return "", err
	}
	return treeOID, nil
}

func resolveCommitTreeOID(ctx context.Context, wtDir, commitSHA string) (string, error) {
	out, _, err := gitRunString(ctx, defaultGitTimeout, wtDir, true, "rev-parse", "--verify", commitSHA+"^{tree}")
	if err != nil {
		return "", gitFailure(err, ErrInvalidRepository)
	}
	return strings.TrimSpace(out), nil
}

func inspectCommitTreeAndParent(ctx context.Context, wtDir, commitSHA string) (treeOID, parentSHA string, err error) {
	// rev-parse --verify --quiet exits 1 specifically when the commit object is
	// missing/invalid, while operational launch/resource failures propagate raw.
	if _, code, vErr := gitRunString(ctx, defaultGitTimeout, wtDir, true, "rev-parse", "--verify", "--quiet", "--end-of-options", commitSHA+"^{commit}"); vErr != nil {
		if code == 1 {
			return "", "", fmt.Errorf("%w: prepared commit object is missing", ErrWorkspaceAmbiguous)
		}
		return "", "", vErr
	}
	out, _, err := gitRunString(ctx, defaultGitTimeout, wtDir, true, "show", "-s", "--format=%T %P", commitSHA)
	if err != nil {
		return "", "", err
	}
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) != 2 || !validAnyCommitSHA(fields[0]) || !validAnyCommitSHA(fields[1]) {
		return "", "", ErrWorkspaceAmbiguous
	}
	return fields[0], fields[1], nil
}

func createCandidateCommitObject(ctx context.Context, wtDir, treeOID, parentSHA, summary string) (string, error) {
	extraEnv := []string{
		"GIT_AUTHOR_NAME=Artel Daemon",
		"GIT_AUTHOR_EMAIL=artel@local",
		"GIT_COMMITTER_NAME=Artel Daemon",
		"GIT_COMMITTER_EMAIL=artel@local",
	}
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, false, extraEnv, strings.NewReader(strings.TrimSpace(summary)+"\n"), false,
		"-c", "core.hooksPath="+os.DevNull,
		"commit-tree", treeOID, "-p", parentSHA,
	)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if !validAnyCommitSHA(sha) {
		return "", ErrWorkspaceAmbiguous
	}
	return sha, nil
}

func readCurrentWorktreeIndexTreeOID(ctx context.Context, wtDir string) (string, error) {
	indexPath, err := resolveWorktreeIndexPath(ctx, wtDir)
	if err != nil {
		return "", err
	}
	return readIndexTreeOIDForSnapshot(ctx, wtDir, indexPath)
}

func isHeadVerifyTipMismatchStderr(stderr string) bool {
	return strings.Contains(stderr, "is at ") || strings.Contains(stderr, "but expected")
}

// lockCandidateHeadVerifyOnly opens a Git 2.43+-compatible HEAD-only
// verify-only --no-deref ref transaction on the linked worktree (using verified
// dir FDs just like lockHeadVerifyOnly in ref.go, without acquiring the branch
// verification lock) and re-checks the direct symbolic HEAD target while
// holding HEAD.lock. External git checkout/switch/symbolic-ref operations in
// wtDir are blocked while applyCandidateRefCAS advances refs/heads/<branch>
// from ProjectRoot (compatible with both files and reftable ref backends).
func lockCandidateHeadVerifyOnly(ctx context.Context, wtDir, expectedCommonDir, wantRef, expectedTip string) (func(), error) {
	if !validAnyCommitSHA(expectedTip) {
		return nil, ErrRevisionMismatch
	}
	gitDirPath, commonDirPath, err := resolveGitDirsForLock(wtDir)
	if err != nil {
		return nil, err
	}
	if commonDirPath == "" || (expectedCommonDir != "" && filepath.Clean(expectedCommonDir) != commonDirPath) {
		return nil, ErrInvalidRepository
	}
	gitDirFile, err := openVerifiedDirFD(gitDirPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = gitDirFile.Close() }()
	commonDirFile, err := openVerifiedDirFD(commonDirPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = commonDirFile.Close() }()

	release, err := startCandidateHeadVerifyLock(ctx, gitDirFile, commonDirFile, expectedTip)
	if err != nil {
		return nil, err
	}
	ref, symErr := readLockedHeadSymref(ctx, gitDirFile, commonDirFile)
	if symErr != nil {
		release()
		var exitErr *exec.ExitError
		if errors.As(symErr, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, ErrBranchMismatch
		}
		return nil, symErr
	}
	if ref != wantRef {
		release()
		return nil, ErrBranchMismatch
	}
	return release, nil
}

func startCandidateHeadVerifyLock(ctx context.Context, gitDirFile, commonDirFile *os.File, expectedTip string) (func(), error) {
	lockCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// #nosec G204 -- Fixed local Git executable and argument vector, no shell.
	cmd := exec.CommandContext(lockCtx, "git", "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", "--stdin")
	cmd.Env = append(researchGitEnv(false), "LC_ALL=C", "GIT_DIR=/proc/self/fd/3", "GIT_COMMON_DIR=/proc/self/fd/4")
	cmd.ExtraFiles = []*os.File{gitDirFile, commonDirFile}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		cancel()
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		cancel()
		return nil, err
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			timer := time.AfterFunc(time.Second, cancel)
			defer timer.Stop()
			_, _ = io.WriteString(in, "abort\n")
			_ = in.Close()
			_ = cmd.Wait()
			cancel()
		})
	}
	prepareCtx, done := context.WithTimeout(ctx, defaultGitTimeout)
	defer done()
	stop := context.AfterFunc(prepareCtx, cancel)
	if _, err := fmt.Fprintf(in, "start\nverify HEAD %s\nprepare\n", expectedTip); err != nil {
		stop()
		release()
		if prepareCtx.Err() != nil {
			return nil, prepareCtx.Err()
		}
		return nil, err
	}
	scanner := bufio.NewScanner(out)
	if !scanner.Scan() || scanner.Text() != "start: ok" || !scanner.Scan() || scanner.Text() != "prepare: ok" || !stop() {
		stop()
		release()
		if prepareCtx.Err() != nil {
			return nil, prepareCtx.Err()
		}
		if isHeadVerifyTipMismatchStderr(stderr.String()) {
			return nil, ErrRevisionMismatch
		}
		return nil, errors.New("candidate HEAD verify-only lock failed")
	}
	return release, nil
}

func applyCandidateRefCAS(ctx context.Context, repoDir, branchRef, expectedTip, targetSHA string) error {
	// Standalone atomic ref-transaction verifying old OID (expectedTip) and
	// updating ONLY the request's own branchRef via --no-deref CAS.
	// Preserve operational update-ref errors (such as a transient ref lock) so
	// callers only abort when branch drift is positively verified.
	txScript := fmt.Sprintf("start\nupdate %s %s %s\nprepare\ncommit\n", branchRef, targetSHA, expectedTip)
	_, err := runGitWithCustomEnv(ctx, defaultGitTimeout, repoDir, false, nil, strings.NewReader(txScript), false,
		"-c", "core.hooksPath="+os.DevNull,
		"update-ref", "--no-deref", "--stdin",
	)
	return err
}

func verifyWorktreeIndexMatchesExpected(ctx context.Context, wtDir, expectedIndexTreeOID, expectedTreeOID string, alreadyApplied bool) error {
	curIndexTree, err := readCurrentWorktreeIndexTreeOID(ctx, wtDir)
	if err != nil {
		return err
	}
	if curIndexTree == expectedIndexTreeOID {
		return nil
	}
	if alreadyApplied && curIndexTree == expectedTreeOID {
		return nil
	}
	return fmt.Errorf("%w: worktree index modified externally; refusing read-tree overwrite", ErrWorkspaceAmbiguous)
}

func resolveWorktreeIndexPath(ctx context.Context, wtDir string) (string, error) {
	out, _, err := gitRunString(ctx, defaultGitTimeout, wtDir, true, "rev-parse", "--git-path", "index")
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(out)
	if p == "" {
		return "", fmt.Errorf("%w: empty worktree index path", ErrWorkspaceAmbiguous)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(wtDir, p)
	}
	return filepath.Clean(p), nil
}

func readIndexTreeOIDForFile(ctx context.Context, wtDir, indexPath string) (string, error) {
	extraEnv := []string{"GIT_INDEX_FILE=" + indexPath}
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, false, extraEnv, nil, false,
		"-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "write-tree",
	)
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(out))
	if !validAnyCommitSHA(oid) {
		return "", ErrWorkspaceAmbiguous
	}
	return oid, nil
}

// readIndexTreeOIDForSnapshot copies indexPath into a private temp directory
// before running git write-tree so inspecting the real index never touches or
// contends with index.lock. Raw OS/IO errors are preserved without converting
// transient ENOSPC/EMFILE failures into deterministic candidate conflicts.
func readIndexTreeOIDForSnapshot(ctx context.Context, wtDir, indexPath string) (string, error) {
	tmpDir, err := makePrivateAbsAdminTempDir(filepath.Dir(indexPath), ".artel-snap-idx-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	// #nosec G304 -- indexPath is Git's canonical <adminGitDir>/index resolved from verified worktree.
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		return "", err
	}
	snapPath := filepath.Join(tmpDir, "index")
	// #nosec G703 -- snapPath is a fixed filename inside our own private os.MkdirTemp directory.
	if err := os.WriteFile(snapPath, raw, 0o600); err != nil {
		return "", err
	}
	return readIndexTreeOIDForFile(ctx, wtDir, snapPath)
}

// CandidateIndexLockSentinel returns the exact deterministic sentinel bytes
// written to <adminGitDir>/index.lock via atomic hardlink during index
// publication so crash recovery removes ONLY daemon-owned locks.
func CandidateIndexLockSentinel(intentID string) []byte {
	return []byte("artel-candidate-index-lock:" + intentID + "\n")
}

func removeOwnedCandidateIndexLock(ctx context.Context, wtDir, intentID string) {
	if intentID == "" {
		return
	}
	indexPath, err := resolveWorktreeIndexPath(ctx, wtDir)
	if err != nil {
		return
	}
	adminDir := filepath.Dir(indexPath)
	sentinel := CandidateIndexLockSentinel(intentID)
	lockPath := indexPath + ".lock"
	// #nosec G304 -- verified private worktree admin directory
	if raw, rErr := os.ReadFile(lockPath); rErr == nil && bytes.Equal(raw, sentinel) {
		_ = os.Remove(lockPath)
	}
	entries, err := os.ReadDir(adminDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".artel-cand-idx-") && strings.Contains(name, intentID) {
			_ = os.Remove(filepath.Join(adminDir, name))
		}
	}
}

func acquireCandidateIndexSentinelLock(adminDir, indexPath, intentID string) (func(), error) {
	sentinel := CandidateIndexLockSentinel(intentID)
	tmpSentinel := filepath.Join(adminDir, ".artel-cand-idx-lock-"+intentID+"-"+uuid.NewV4().String())
	// #nosec G703 -- fixed prefix in verified private worktree admin directory
	if err := os.WriteFile(tmpSentinel, sentinel, 0o600); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmpSentinel) }()

	lockPath := indexPath + ".lock"
	// Hardlink provides atomic O_EXCL creation with sentinel content present from nanosecond zero.
	if err := os.Link(tmpSentinel, lockPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%w: worktree index is locked", ErrWorkspaceAmbiguous)
		}
		return nil, err
	}
	return func() { _ = os.Remove(lockPath) }, nil
}

func syncWorktreeIndexSafelyAfterCAS(ctx context.Context, wtDir, intentID, expectedIndexTreeOID, expectedTreeOID, targetSHA string) error {
	indexPath, err := resolveWorktreeIndexPath(ctx, wtDir)
	if err != nil {
		return err
	}
	curIndexTree, err := readIndexTreeOIDForSnapshot(ctx, wtDir, indexPath)
	if err != nil {
		return err
	}
	if curIndexTree == expectedTreeOID {
		return nil
	}
	if curIndexTree != expectedIndexTreeOID {
		return fmt.Errorf("%w: worktree index modified externally; refusing read-tree overwrite", ErrWorkspaceAmbiguous)
	}

	adminDir := filepath.Dir(indexPath)
	newIdxPath := filepath.Join(adminDir, ".artel-cand-idx-new-"+intentID+"-"+uuid.NewV4().String())
	defer func() { _ = os.Remove(newIdxPath) }()
	if _, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, false, []string{"GIT_INDEX_FILE=" + newIdxPath}, nil, false,
		"-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "read-tree", targetSHA,
	); err != nil {
		return err
	}
	// #nosec G304 -- newIdxPath is our freshly materialized sibling index file in adminDir.
	if f, oErr := os.Open(newIdxPath); oErr == nil {
		_ = f.Sync()
		_ = f.Close()
	}

	releaseLock, err := acquireCandidateIndexSentinelLock(adminDir, indexPath, intentID)
	if err != nil {
		return err
	}
	defer releaseLock()

	// Re-verify the real index WHILE holding our sentinel index.lock so no
	// concurrent git add/reset can slip between verification and atomic rename.
	lockedTree, err := readIndexTreeOIDForSnapshot(ctx, wtDir, indexPath)
	if err != nil {
		return err
	}
	if lockedTree == expectedTreeOID {
		return nil
	}
	if lockedTree != expectedIndexTreeOID {
		return fmt.Errorf("%w: worktree index modified externally before lock; refusing overwrite", ErrWorkspaceAmbiguous)
	}
	if err := os.Rename(newIdxPath, indexPath); err != nil {
		return err
	}
	return nil
}

func runGitWithCustomEnv(ctx context.Context, timeout time.Duration, dir string, readOnly bool, extraEnv []string, stdin *strings.Reader, rejectStderr bool, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := gitCommand(runCtx, dir, readOnly, args...)
	// Use researchGitEnv with LC_ALL=C to disable global/system Git
	// configuration and ensure locale-independent Git behavior.
	cmd.Env = append(researchGitEnv(readOnly), "LC_ALL=C")
	if len(extraEnv) > 0 {
		cmd.Env = append(cmd.Env, extraEnv...)
	}
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	if rejectStderr {
		cmd.Stderr = &stderr
	} else {
		cmd.Stderr = io.Discard
	}
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, fmt.Errorf("git %s failed: %w", args[0], err)
	}
	if rejectStderr && stderr.Len() > 0 {
		return nil, fmt.Errorf("%w: git %s reported warnings", ErrWorkspaceAmbiguous, args[0])
	}
	return stdout.Bytes(), nil
}
