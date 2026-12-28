package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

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
}

// PrepareCandidateCommit validates the request worktree, enforces any pinned
// turn-start requiredExpectedTip against drift before prepare, rejects any
// forbidden or sensitive dirty paths fail-closed, snapshots the real index
// tree OID before CAS, stages the working tree into an isolated temporary
// GIT_INDEX_FILE (never touching the real index before CAS), and creates a
// detached commit object on top of the verified branch tip.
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
// verifies binding, exact branch symbolic-ref, zero forbidden dirty paths,
// identical computed working-tree OID, and existence of targetSHA.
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
	return nil
}

// ApplyPreparedCandidateCommitCAS validates the real worktree index BEFORE
// moving the branch, atomically updates ONLY the request's own branch ref via
// a standalone --no-deref CAS ref transaction (NEVER nested inside verify-only
// WithLockedTip), safely synchronizes the worktree index only when unchanged
// from the expected pre-CAS index, and confirms the worktree is clean at
// targetSHA.
func (m Manager) ApplyPreparedCandidateCommitCAS(
	ctx context.Context,
	binding store.RequestWorkspace,
	expectedTip, expectedIndexTreeOID, expectedTreeOID, targetSHA string,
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
	// Recheck direct symbolic-ref target so an equal-SHA foreign branch is rejected.
	symRef, _, err := gitRunString(ctx, defaultGitTimeout, binding.WorktreePath, true, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	if err != nil || symRef != wantRef {
		return CandidateCommitApplyResult{}, gitFailure(err, ErrBranchMismatch)
	}

	alreadyApplied := verified.BranchRevision == targetSHA
	// Verify real worktree index BEFORE executing Git CAS: before CAS it must
	// match the exact snapshotted expectedIndexTreeOID (detecting unstaging or
	// external index edits); on post-CAS reconciliation it may match either
	// expectedIndexTreeOID or expectedTreeOID.
	if err := verifyWorktreeIndexMatchesExpected(ctx, binding.WorktreePath, expectedIndexTreeOID, expectedTreeOID, alreadyApplied); err != nil {
		return CandidateCommitApplyResult{}, err
	}

	if !alreadyApplied {
		if verified.BranchRevision != expectedTip {
			return CandidateCommitApplyResult{}, fmt.Errorf("%w: branch tip %s drifted from expected %s", ErrRevisionMismatch, verified.BranchRevision, expectedTip)
		}
		if err := applyCandidateRefCAS(ctx, binding.WorktreePath, wantRef, expectedTip, targetSHA); err != nil {
			return CandidateCommitApplyResult{}, err
		}
		if afterCASBeforeSync != nil {
			if hookErr := afterCASBeforeSync(); hookErr != nil {
				return CandidateCommitApplyResult{TargetSHA: targetSHA}, hookErr
			}
		}
	}

	// Recheck direct symbolic-ref target after CAS and before touching the index,
	// so any concurrent HEAD switch to a foreign branch never has its index overwritten.
	if symAfter, _, sErr := gitRunString(ctx, defaultGitTimeout, binding.WorktreePath, true, "symbolic-ref", "--no-recurse", "-q", "HEAD"); sErr != nil || symAfter != wantRef {
		return CandidateCommitApplyResult{TargetSHA: targetSHA}, gitFailure(sErr, ErrBranchMismatch)
	}
	if err := syncWorktreeIndexSafelyAfterCAS(ctx, binding.WorktreePath, expectedIndexTreeOID, expectedTreeOID, targetSHA); err != nil {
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
	return CandidateCommitApplyResult{
		TargetSHA:      targetSHA,
		AlreadyApplied: alreadyApplied,
	}, nil
}

func verifyWorktreeCommitEligibility(ctx context.Context, binding store.RequestWorkspace) error {
	if hasGitOperationInProgress(binding.Identity.AdminGitDir) {
		return fmt.Errorf("%w: git operation in progress", ErrWorkspaceAmbiguous)
	}
	hidden, err := worktreeHasHiddenIndexFlags(ctx, binding)
	if err != nil {
		return err
	}
	if hidden {
		return fmt.Errorf("%w: hidden index flags present", ErrWorkspaceAmbiguous)
	}
	dirtyPaths, err := listPorcelainDirtyPaths(ctx, binding.WorktreePath)
	if err != nil {
		return err
	}
	for _, p := range dirtyPaths {
		if !isSafeActivityPath(p) {
			return fmt.Errorf("%w: forbidden or sensitive dirty path in candidate worktree", ErrUnsafePath)
		}
		if err := checkNoEscapingSymlink(binding.WorktreePath, p); err != nil {
			return err
		}
	}
	return nil
}

func checkNoEscapingSymlink(wtRoot, rel string) error {
	full := filepath.Join(wtRoot, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil // deleted file
	}
	if err != nil {
		return fmt.Errorf("%w: cannot inspect candidate path", ErrWorkspaceAmbiguous)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	target, err := filepath.EvalSymlinks(full)
	if err != nil {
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
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, isolatedGitEnv(true), nil,
		"status", "--porcelain=v1", "-z", "--untracked-files=all",
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWorkspaceAmbiguous, err)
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

func buildCandidateTreeFromTempIndex(ctx context.Context, wtDir, baseCommit string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "artel-cand-idx-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.Chmod(tmpDir, 0o700); err != nil { // #nosec G302 -- private temp dir for staging index
		return "", err
	}
	idxPath := filepath.Join(tmpDir, "index")
	env := append(isolatedGitEnv(false), "GIT_INDEX_FILE="+idxPath)

	if _, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, env, nil, "read-tree", baseCommit); err != nil {
		return "", err
	}
	if _, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, env, nil, "add", "-A"); err != nil {
		return "", err
	}
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	treeOID := strings.TrimSpace(string(out))
	if !validAnyCommitSHA(treeOID) {
		return "", ErrWorkspaceAmbiguous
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
	out, _, err := gitRunString(ctx, defaultGitTimeout, wtDir, true, "show", "-s", "--format=%T %P", commitSHA)
	if err != nil {
		return "", "", gitFailure(err, ErrWorkspaceAmbiguous)
	}
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) != 2 || !validAnyCommitSHA(fields[0]) || !validAnyCommitSHA(fields[1]) {
		return "", "", ErrWorkspaceAmbiguous
	}
	return fields[0], fields[1], nil
}

func createCandidateCommitObject(ctx context.Context, wtDir, treeOID, parentSHA, summary string) (string, error) {
	env := append(isolatedGitEnv(false),
		"GIT_AUTHOR_NAME=Artel Daemon",
		"GIT_AUTHOR_EMAIL=artel@local",
		"GIT_COMMITTER_NAME=Artel Daemon",
		"GIT_COMMITTER_EMAIL=artel@local",
	)
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, env, strings.NewReader(strings.TrimSpace(summary)+"\n"),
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
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, isolatedGitEnv(false), nil, "write-tree")
	if err != nil {
		return "", fmt.Errorf("%w: cannot inspect worktree index", ErrWorkspaceAmbiguous)
	}
	oid := strings.TrimSpace(string(out))
	if !validAnyCommitSHA(oid) {
		return "", ErrWorkspaceAmbiguous
	}
	return oid, nil
}

func applyCandidateRefCAS(ctx context.Context, wtDir, branchRef, expectedTip, targetSHA string) error {
	// Standalone atomic ref-transaction verifying old OID (expectedTip) and
	// updating ONLY the request's own branchRef via --no-deref CAS.
	// Note: Git forbids combining symref-verify HEAD <branchRef> with update
	// <branchRef> in one ref-transaction ("multiple updates for 'HEAD'"), so
	// HEAD==branchRef is verified immediately before and after this CAS under
	// the per-project workspace lock.
	txScript := fmt.Sprintf("start\nupdate %s %s %s\nprepare\ncommit\n", branchRef, targetSHA, expectedTip)
	_, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, isolatedGitEnv(false), strings.NewReader(txScript),
		"-c", "core.hooksPath="+os.DevNull,
		"update-ref", "--no-deref", "--stdin",
	)
	if err != nil {
		return fmt.Errorf("%w: atomic branch CAS failed", ErrRevisionMismatch)
	}
	return nil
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
		return "", fmt.Errorf("%w: cannot locate worktree index", ErrWorkspaceAmbiguous)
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
	env := append(isolatedGitEnv(false), "GIT_INDEX_FILE="+indexPath)
	out, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, env, nil, "write-tree")
	if err != nil {
		return "", fmt.Errorf("%w: cannot inspect worktree index", ErrWorkspaceAmbiguous)
	}
	oid := strings.TrimSpace(string(out))
	if !validAnyCommitSHA(oid) {
		return "", ErrWorkspaceAmbiguous
	}
	return oid, nil
}

func syncWorktreeIndexSafelyAfterCAS(ctx context.Context, wtDir, expectedIndexTreeOID, expectedTreeOID, targetSHA string) error {
	indexPath, err := resolveWorktreeIndexPath(ctx, wtDir)
	if err != nil {
		return err
	}
	curIndexTree, err := readIndexTreeOIDForFile(ctx, wtDir, indexPath)
	if err != nil {
		return err
	}
	if curIndexTree == expectedTreeOID {
		return nil
	}
	if curIndexTree != expectedIndexTreeOID {
		return fmt.Errorf("%w: worktree index modified externally; refusing read-tree overwrite", ErrWorkspaceAmbiguous)
	}

	// Build replacement index into a private temp file first, then acquire
	// Git's native index.lock (O_CREAT|O_EXCL), re-verify the locked index
	// tree OID with zero TOCTOU window, write+fsync, and atomically rename.
	tmpDir, err := os.MkdirTemp("", "artel-sync-idx-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.Chmod(tmpDir, 0o700); err != nil { // #nosec G302 -- private temp dir for index materialization
		return err
	}
	stagedIdx := filepath.Join(tmpDir, "index")
	env := append(isolatedGitEnv(false), "GIT_INDEX_FILE="+stagedIdx)
	if _, err := runGitWithCustomEnv(ctx, defaultGitTimeout, wtDir, env, nil, "read-tree", targetSHA); err != nil {
		return fmt.Errorf("%w: cannot materialize target worktree index", ErrWorkspaceAmbiguous)
	}
	// #nosec G304 -- stagedIdx is created inside our own private os.MkdirTemp directory.
	newIdxBytes, err := os.ReadFile(stagedIdx)
	if err != nil {
		return fmt.Errorf("%w: cannot read materialized target index", ErrWorkspaceAmbiguous)
	}

	lockPath := indexPath + ".lock"
	// #nosec G304 -- lockPath is Git's canonical <adminGitDir>/index.lock resolved from verified worktree.
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("%w: worktree index is locked", ErrWorkspaceAmbiguous)
	}
	committed := false
	defer func() {
		if !committed {
			_ = lockFile.Close()
			_ = os.Remove(lockPath)
		}
	}()

	// Re-verify the real index WHILE holding Git's index.lock by snapshotting
	// the frozen index file into our private temp dir (since git write-tree
	// writes cache-tree via index.lock if pointed at indexPath directly).
	// #nosec G304 -- indexPath is Git's canonical <adminGitDir>/index frozen by our index.lock.
	curIdxBytes, err := os.ReadFile(indexPath)
	if err != nil {
		return fmt.Errorf("%w: cannot read locked worktree index", ErrWorkspaceAmbiguous)
	}
	verifyIdx := filepath.Join(tmpDir, "verify-index")
	// #nosec G703 -- verifyIdx is a fixed filename inside our own private os.MkdirTemp directory.
	if err := os.WriteFile(verifyIdx, curIdxBytes, 0o600); err != nil {
		return fmt.Errorf("%w: cannot snapshot locked worktree index", ErrWorkspaceAmbiguous)
	}
	lockedTree, err := readIndexTreeOIDForFile(ctx, wtDir, verifyIdx)
	if err != nil {
		return err
	}
	if lockedTree == expectedTreeOID {
		return nil
	}
	if lockedTree != expectedIndexTreeOID {
		return fmt.Errorf("%w: worktree index modified externally before lock; refusing overwrite", ErrWorkspaceAmbiguous)
	}
	if _, err := lockFile.Write(newIdxBytes); err != nil {
		return fmt.Errorf("%w: cannot write locked target index", ErrWorkspaceAmbiguous)
	}
	if err := lockFile.Sync(); err != nil {
		return fmt.Errorf("%w: cannot fsync locked target index", ErrWorkspaceAmbiguous)
	}
	if err := lockFile.Close(); err != nil {
		return fmt.Errorf("%w: cannot close locked target index", ErrWorkspaceAmbiguous)
	}
	if err := os.Rename(lockPath, indexPath); err != nil {
		return fmt.Errorf("%w: cannot publish locked target index", ErrWorkspaceAmbiguous)
	}
	committed = true
	return nil
}

func runGitWithCustomEnv(ctx context.Context, timeout time.Duration, dir string, env []string, stdin *strings.Reader, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// #nosec G204 -- Fixed local git executable with controlled argument vector, no shell.
	cmd := exec.CommandContext(runCtx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = stdin
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, fmt.Errorf("git %s failed: %w", args[0], err)
	}
	return stdout.Bytes(), nil
}
