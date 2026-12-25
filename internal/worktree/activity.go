package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	// DefaultActivityTimeout bounds the full read-only worktree observation.
	DefaultActivityTimeout = 3 * time.Second
	// DefaultActivityMaxPaths caps the number of safe relative paths returned.
	DefaultActivityMaxPaths = 50
	// DefaultActivityMaxBytes caps the shared stdout budget across the three
	// changed-path Git queries within a single collection attempt. Pre/post
	// binding verification commands enforce separate per-command limits, and a
	// single retry on concurrent HEAD advancement starts a fresh collection budget.
	DefaultActivityMaxBytes = 512 * 1024

	maxActivityPathBytes = 512
)

// ErrActivityOutputLimit reports that read-only Git path output exceeded the
// configured stream byte cap before completion; interrupted output is never
// treated as a valid snapshot.
var ErrActivityOutputLimit = errors.New("worktree activity output exceeded stream limit")

// ErrWorktreeDirty reports that a verified request worktree has staged,
// unstaged, or non-ignored untracked changes relative to its bound HEAD.
var ErrWorktreeDirty = errors.New("worktree has uncommitted changes")

// ActivityOptions tunes timeouts, bounds, and test hooks for ObserveActivity.
type ActivityOptions struct {
	Timeout  time.Duration
	MaxPaths int
	MaxBytes int

	// AfterReadHook is an optional test hook invoked after the first read-only
	// Git read and before post-read re-verification to test concurrent commits
	// and binding drift deterministically.
	AfterReadHook func()
}

// WorkspaceActivity is a bounded, sanitized snapshot of changed repository-
// relative paths from the request's pinned base commit to its verified worktree.
type WorkspaceActivity struct {
	ObservedAt   string   `json:"observed_at"`
	BaseRevision string   `json:"base_revision"`
	HeadRevision string   `json:"head_revision"`
	Files        []string `json:"files"`
	Incomplete   bool     `json:"incomplete"`
	Truncated    bool     `json:"truncated"`
	Hidden       bool     `json:"hidden"`
}

func normalizeActivityOptions(opts ActivityOptions) ActivityOptions {
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultActivityTimeout
	}
	if opts.MaxPaths <= 0 {
		opts.MaxPaths = DefaultActivityMaxPaths
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultActivityMaxBytes
	}
	return opts
}

// ObserveActivity verifies the ready worktree binding, collects committed,
// staged, unstaged, untracked non-ignored, and deleted paths from BaseRevision
// to the current worktree state without mutating the index or invoking external
// filters/fsmonitor, and re-verifies the binding after reading.
// If a concurrent commit advances HEAD once during the read, ObserveActivity
// retries once within the same timeout budget to return a coherent snapshot.
func (m Manager) ObserveActivity(ctx context.Context, binding store.RequestWorkspace, opts ActivityOptions) (WorkspaceActivity, error) {
	opts = normalizeActivityOptions(opts)
	actCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	for attempt := range 2 {
		verifiedBefore, err := m.verifyActivityBinding(actCtx, binding, DefaultActivityMaxBytes, false)
		if err != nil {
			return WorkspaceActivity{}, err
		}
		rawPaths, hasSubmodules, err := collectWorktreeChangedPaths(actCtx, binding, opts.MaxBytes)
		if err != nil {
			return WorkspaceActivity{}, err
		}
		if attempt == 0 && opts.AfterReadHook != nil {
			opts.AfterReadHook()
		}
		verifiedAfter, err := m.verifyActivityBinding(actCtx, binding, DefaultActivityMaxBytes, false)
		if err != nil {
			return WorkspaceActivity{}, err
		}
		if verifiedAfter.HeadRevision != verifiedBefore.HeadRevision {
			if attempt == 0 {
				continue
			}
			return WorkspaceActivity{}, fmt.Errorf("%w: worktree HEAD kept changing during observation", ErrWorkspaceAmbiguous)
		}
		files, truncated, hidden := filterAndBoundActivityPaths(rawPaths, opts.MaxPaths)
		return WorkspaceActivity{
			ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
			BaseRevision: binding.BaseRevision,
			HeadRevision: verifiedAfter.HeadRevision,
			Files:        files,
			Incomplete:   truncated || hidden || hasSubmodules,
			Truncated:    truncated,
			Hidden:       hidden,
		}, nil
	}
	return WorkspaceActivity{}, fmt.Errorf("%w: worktree observation could not stabilize", ErrWorkspaceAmbiguous)
}

// VerifyCleanWorkspace verifies a ready request workspace binding read-only
// without creating or repairing the checkout. It proves that the worktree is
// on its bound branch, HEAD matches the branch tip, and the index, working
// tree, and non-ignored untracked files are clean relative to HEAD. Any Git
// failure, unsafe filter, submodule uncertainty, or concurrent drift fails
// closed.
func (m Manager) VerifyCleanWorkspace(ctx context.Context, binding store.RequestWorkspace, opts ActivityOptions) (VerifiedWorkspace, error) {
	opts = normalizeActivityOptions(opts)
	checkCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	before, err := m.verifyActivityBinding(checkCtx, binding, DefaultActivityMaxBytes, true)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if err := verifyCleanTreeRelativeToHead(checkCtx, before, opts.MaxBytes); err != nil {
		return VerifiedWorkspace{}, err
	}
	if opts.AfterReadHook != nil {
		opts.AfterReadHook()
	}
	after, err := m.verifyActivityBinding(checkCtx, binding, DefaultActivityMaxBytes, true)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if after.HeadRevision != before.HeadRevision || after.BranchRevision != before.BranchRevision || after.Binding != before.Binding {
		return VerifiedWorkspace{}, fmt.Errorf("%w: worktree changed during clean verification", ErrWorkspaceAmbiguous)
	}
	// A tree-only change (edited tracked file or new non-ignored file) does not
	// alter refs or binding, so cleanliness must be re-proved after binding
	// revalidation before the caller records a clean start snapshot.
	if err := verifyCleanTreeRelativeToHead(checkCtx, after, opts.MaxBytes); err != nil {
		return VerifiedWorkspace{}, err
	}
	return after, nil
}

// VerifyCleanTree re-checks that the verified worktree still points at its
// verified HEAD and stays clean relative to it using only read-only Git
// primitives. Callers may invoke it under WithLockedTip before committing a
// verified finish.
func (v VerifiedWorkspace) VerifyCleanTree(ctx context.Context, opts ActivityOptions) error {
	opts = normalizeActivityOptions(opts)
	if v.Binding.State != store.RequestWorkspaceReady {
		return ErrWorkspaceNotReady
	}
	if !validAnyCommitSHA(v.HeadRevision) || v.HeadRevision != v.BranchRevision {
		return fmt.Errorf("%w: verified worktree head mismatch", ErrRevisionMismatch)
	}
	checkCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	return verifyCleanTreeRelativeToHead(checkCtx, v, opts.MaxBytes)
}

// AncestorOfHead reports whether ancestor is a commit object in the bound
// repository and an ancestor of the verified worktree HEAD. It performs only
// read-only Git queries and fails closed on uncertainty.
func (v VerifiedWorkspace) AncestorOfHead(ctx context.Context, ancestor string, opts ActivityOptions) (bool, error) {
	opts = normalizeActivityOptions(opts)
	if v.Binding.State != store.RequestWorkspaceReady {
		return false, ErrWorkspaceNotReady
	}
	if !validAnyCommitSHA(v.HeadRevision) || !validAnyCommitSHA(ancestor) || len(v.HeadRevision) != len(ancestor) {
		return false, fmt.Errorf("%w: canonical commit SHA required", ErrInvalidInput)
	}
	checkCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	objectFormat := "sha1"
	if len(v.HeadRevision) == 64 {
		objectFormat = "sha256"
	}
	commitOK, err := isCommitObjectActivityRO(checkCtx, v.Binding.ProjectRoot, ancestor, objectFormat, opts.MaxBytes, true)
	if err != nil {
		return false, err
	}
	if !commitOK {
		return false, fmt.Errorf("%w: ancestor %s is not a commit object", ErrAncestryViolation, ancestor)
	}
	return isAncestorActivityRO(checkCtx, v.Binding.ProjectRoot, ancestor, v.HeadRevision, opts.MaxBytes, true)
}

// verifyCleanTreeRelativeToHead proves a clean recovery tree fail-closed. Every
// Git query here treats any stderr output as uncertainty because Git can warn
// about a skipped unreadable directory and still exit successfully.
func verifyCleanTreeRelativeToHead(ctx context.Context, verified VerifiedWorkspace, maxBytes int) error {
	wtPath := verified.Binding.WorktreePath
	gitDir := verified.Binding.Identity.AdminGitDir
	if err := rejectUnsafeActivityGitFilters(ctx, wtPath, maxBytes, true); err != nil {
		return err
	}
	head, _, err := gitRunActivityString(ctx, wtPath, gitDir, wtPath, maxBytes, true,
		"rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || head != verified.HeadRevision {
		return gitFailure(err, fmt.Errorf("%w: worktree HEAD does not match verified revision", ErrBranchMismatch))
	}
	queries := [][]string{
		// Index vs HEAD: staged changes even if reverted or deleted on disk.
		{"diff", "--cached", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", "--name-only", "-z", verified.HeadRevision, "--"},
		// Working tree vs HEAD: unstaged edits and deletions.
		{"diff", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", "--name-only", "-z", verified.HeadRevision, "--"},
		// New untracked non-ignored files in the worktree.
		{"ls-files", "--others", "--exclude-standard", "-z", "--"},
	}
	for _, args := range queries {
		raw, _, err := gitRunActivityStream(ctx, wtPath, gitDir, wtPath, maxBytes, true, args...)
		if err != nil {
			return err
		}
		if len(raw) != 0 {
			return ErrWorktreeDirty
		}
	}
	hidden, err := worktreeHasHiddenIndexFlags(ctx, verified.Binding)
	if err != nil {
		return err
	}
	if hidden {
		return fmt.Errorf("%w: assume-unchanged or skip-worktree index entries prevent a clean-tree proof", ErrWorkspaceAmbiguous)
	}
	hasSubmodules, err := worktreeHasGitlinkEntries(ctx, verified.Binding, true)
	if err != nil {
		return err
	}
	if hasSubmodules {
		return fmt.Errorf("%w: submodule entries prevent a clean-tree proof", ErrWorkspaceAmbiguous)
	}
	return nil
}

func (m Manager) verifyActivityBinding(ctx context.Context, binding store.RequestWorkspace, maxBytes int, strict bool) (VerifiedWorkspace, error) {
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
	return verifyActivityGitBinding(ctx, binding, maxBytes, strict)
}

func verifyActivityGitBinding(ctx context.Context, binding store.RequestWorkspace, maxBytes int, strict bool) (VerifiedWorkspace, error) {
	repo, err := inspectRepoIdentityActivityRO(ctx, binding.ProjectRoot, maxBytes, strict)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if repo.commonDir != binding.RepoCommonDir {
		return VerifiedWorkspace{}, fmt.Errorf("%w: expected %s, got %s", ErrRepositoryMismatch, binding.RepoCommonDir, repo.commonDir)
	}
	if !validSHAForFormat(binding.BaseRevision, repo.objectFormat) {
		return VerifiedWorkspace{}, fmt.Errorf("%w: base revision length does not match repository object format", ErrInvalidInput)
	}
	entries, err := listWorktreesActivityRO(ctx, binding.ProjectRoot, maxBytes, strict)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	verified, err := verifyWorktreeGitActivityRO(ctx, binding, repo.objectFormat, entries, maxBytes, strict)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if err := rejectUnsafeActivityGitFilters(ctx, binding.WorktreePath, maxBytes, strict); err != nil {
		return VerifiedWorkspace{}, err
	}
	return verified, nil
}

func inspectRepoIdentityActivityRO(ctx context.Context, projectRoot string, maxBytes int, strict bool) (repoIdentity, error) {
	isBare, _, err := gitRunActivityString(ctx, projectRoot, "", "", maxBytes, strict, "rev-parse", "--is-bare-repository")
	if err != nil || isBare != "false" {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: non-bare Git worktree required", ErrInvalidRepository))
	}
	topLevel, _, err := gitRunActivityString(ctx, projectRoot, "", "", maxBytes, strict, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: repository toplevel unavailable", ErrInvalidRepository))
	}
	if err := local.CheckNoSymlinks(topLevel); err != nil {
		return repoIdentity{}, fmt.Errorf("%w: unsafe repository toplevel", ErrUnsafePath)
	}
	if resolved, e := filepath.EvalSymlinks(topLevel); e != nil || resolved != projectRoot {
		return repoIdentity{}, fmt.Errorf("%w: project root must be a Git checkout root", ErrInvalidRepository)
	}
	objectFormat, _, err := gitRunActivityString(ctx, projectRoot, "", "", maxBytes, strict, "rev-parse", "--show-object-format=storage")
	if err != nil || (objectFormat != "sha1" && objectFormat != "sha256") {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: unsupported repository object format", ErrInvalidRepository))
	}
	commonDir, _, err := gitRunActivityString(ctx, projectRoot, "", "", maxBytes, strict, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: repository common-dir unavailable", ErrInvalidRepository))
	}
	if err := local.CheckNoSymlinks(commonDir); err != nil {
		return repoIdentity{}, fmt.Errorf("%w: unsafe repository common-dir", ErrUnsafePath)
	}
	info, err := os.Lstat(commonDir)
	if err != nil || !info.IsDir() {
		return repoIdentity{}, fmt.Errorf("%w: repository common-dir missing", ErrInvalidRepository)
	}
	if resolved, e := filepath.EvalSymlinks(commonDir); e != nil || resolved != commonDir {
		return repoIdentity{}, fmt.Errorf("%w: repository common-dir must be canonical", ErrUnsafePath)
	}
	return repoIdentity{commonDir: commonDir, objectFormat: objectFormat}, nil
}

func listWorktreesActivityRO(ctx context.Context, repoDir string, maxBytes int, strict bool) ([]worktreeEntry, error) {
	out, _, err := gitRunActivityStream(ctx, repoDir, "", "", maxBytes, strict, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, gitFailure(err, fmt.Errorf("%w: cannot list git worktrees", ErrInvalidRepository))
	}
	return parseWorktreesPorcelainZ(out)
}

func verifyWorktreeInternalActivityRO(ctx context.Context, binding store.RequestWorkspace, maxBytes int, strict bool) (string, error) {
	dotGitInfo, err := os.Lstat(filepath.Join(binding.WorktreePath, ".git"))
	if err != nil || !dotGitInfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: linked worktree .git file missing or invalid", ErrWorkspaceReplaced)
	}
	topLevel, _, err := gitRunActivityString(ctx, binding.WorktreePath, "", "", maxBytes, strict, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil || local.CheckNoSymlinks(topLevel) != nil {
		return "", gitFailure(err, fmt.Errorf("%w: worktree toplevel invalid", ErrWorkspaceReplaced))
	}
	if resolved, e := filepath.EvalSymlinks(topLevel); e != nil || resolved != binding.WorktreePath {
		return "", fmt.Errorf("%w: worktree toplevel mismatch", ErrWorkspaceReplaced)
	}
	commonDir, _, err := gitRunActivityString(ctx, binding.WorktreePath, "", "", maxBytes, strict, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || local.CheckNoSymlinks(commonDir) != nil {
		return "", gitFailure(err, fmt.Errorf("%w: worktree common-dir invalid", ErrWorkspaceReplaced))
	}
	if resolved, e := filepath.EvalSymlinks(commonDir); e != nil || resolved != binding.RepoCommonDir {
		return "", fmt.Errorf("%w: worktree belongs to different repository", ErrWorkspaceReplaced)
	}
	wtGitDir, _, err := gitRunActivityString(ctx, binding.WorktreePath, "", "", maxBytes, strict, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil || local.CheckNoSymlinks(wtGitDir) != nil {
		return "", gitFailure(err, fmt.Errorf("%w: worktree git-dir invalid", ErrWorkspaceReplaced))
	}
	resolvedGitDir, err := filepath.EvalSymlinks(wtGitDir)
	worktreesAdmin := filepath.Join(binding.RepoCommonDir, "worktrees")
	if err != nil || resolvedGitDir != wtGitDir || wtGitDir == worktreesAdmin || !within(worktreesAdmin, wtGitDir) {
		return "", fmt.Errorf("%w: worktree git-dir outside repository worktrees admin", ErrWorkspaceReplaced)
	}
	if err := verifyGitDirBackpointer(wtGitDir, binding.WorktreePath); err != nil {
		return "", err
	}
	return wtGitDir, nil
}

func isCommitObjectActivityRO(ctx context.Context, repoDir, sha, objectFormat string, maxBytes int, strict bool) (bool, error) {
	if !validSHAForFormat(sha, objectFormat) {
		return false, nil
	}
	kind, code, err := gitRunActivityString(ctx, repoDir, "", "", maxBytes, strict, "cat-file", "-t", sha)
	if err != nil {
		if code > 0 {
			return false, nil
		}
		return false, err
	}
	return kind == "commit", nil
}

func lookupBranchRefActivityRO(ctx context.Context, repoDir, branch, objectFormat string, maxBytes int, strict bool) (string, bool, error) {
	ref := "refs/heads/" + branch
	out, _, err := gitRunActivityString(ctx, repoDir, "", "", maxBytes, strict, "for-each-ref", "--format=%(refname)\t%(objectname)", "--", ref)
	if err != nil {
		return "", false, err
	}
	if out == "" {
		return "", false, nil
	}
	for _, line := range strings.Split(out, "\n") {
		name, sha, ok := strings.Cut(line, "\t")
		if !ok || name != ref {
			continue
		}
		if !validSHAForFormat(sha, objectFormat) {
			return "", true, fmt.Errorf("%w: invalid branch commit SHA for %s", ErrBranchMismatch, branch)
		}
		commitOK, err := isCommitObjectActivityRO(ctx, repoDir, sha, objectFormat, maxBytes, strict)
		if err != nil || !commitOK {
			return "", true, gitFailure(err, fmt.Errorf("%w: branch %s does not point to a commit", ErrBranchMismatch, branch))
		}
		return sha, true, nil
	}
	return "", false, nil
}

func isAncestorActivityRO(ctx context.Context, repoDir, ancestor, descendant string, maxBytes int, strict bool) (bool, error) {
	_, code, err := gitRunActivityStream(ctx, repoDir, "", "", maxBytes, strict, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if code == 1 {
		return false, nil
	}
	return false, gitFailure(err, fmt.Errorf("%w: ancestry check failed", ErrAncestryViolation))
}

func verifyWorktreeGitActivityRO(
	ctx context.Context,
	binding store.RequestWorkspace,
	objectFormat string,
	entries []worktreeEntry,
	maxBytes int,
	strict bool,
) (VerifiedWorkspace, error) {
	matched, err := matchRegisteredWorktree(entries, binding)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	wtGitDir, err := verifyWorktreeInternalActivityRO(ctx, binding, maxBytes, strict)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if err := verifyWorktreeAdminIdentity(wtGitDir, binding); err != nil {
		return VerifiedWorkspace{}, err
	}
	wantRef := "refs/heads/" + binding.Branch
	symRef, _, err := gitRunActivityString(ctx, binding.WorktreePath, wtGitDir, binding.WorktreePath, maxBytes, strict, "symbolic-ref", "-q", "HEAD")
	if err != nil || symRef != wantRef {
		return VerifiedWorkspace{}, gitFailure(err, fmt.Errorf("%w: worktree HEAD is not on %s", ErrBranchMismatch, wantRef))
	}
	headSHA, _, err := gitRunActivityString(ctx, binding.WorktreePath, wtGitDir, binding.WorktreePath, maxBytes, strict, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || !validSHAForFormat(headSHA, objectFormat) {
		return VerifiedWorkspace{}, gitFailure(err, fmt.Errorf("%w: worktree HEAD commit invalid", ErrBranchMismatch))
	}
	if ok, err := isCommitObjectActivityRO(ctx, binding.WorktreePath, headSHA, objectFormat, maxBytes, strict); err != nil || !ok {
		return VerifiedWorkspace{}, gitFailure(err, fmt.Errorf("%w: worktree HEAD is not a commit", ErrBranchMismatch))
	}
	branchSHA, exists, err := lookupBranchRefActivityRO(ctx, binding.ProjectRoot, binding.Branch, objectFormat, maxBytes, strict)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if !exists || branchSHA != headSHA || (matched.head != "" && matched.head != headSHA) {
		return VerifiedWorkspace{}, fmt.Errorf("%w: worktree HEAD %s diverges from branch ref %s", ErrBranchMismatch, headSHA, branchSHA)
	}
	if ok, err := isCommitObjectActivityRO(ctx, binding.ProjectRoot, binding.BaseRevision, objectFormat, maxBytes, strict); err != nil || !ok {
		return VerifiedWorkspace{}, gitFailure(err, fmt.Errorf("%w: pinned base %s is missing from repository", ErrAncestryViolation, binding.BaseRevision))
	}
	descends, err := isAncestorActivityRO(ctx, binding.ProjectRoot, binding.BaseRevision, headSHA, maxBytes, strict)
	if err != nil {
		return VerifiedWorkspace{}, err
	}
	if !descends {
		return VerifiedWorkspace{}, fmt.Errorf("%w: worktree HEAD %s does not descend from pinned base %s", ErrAncestryViolation, headSHA, binding.BaseRevision)
	}
	return VerifiedWorkspace{Binding: binding, HeadRevision: headSHA, BranchRevision: branchSHA}, nil
}

func rejectUnsafeActivityGitFilters(ctx context.Context, dir string, maxBytes int, strict bool) error {
	out, _, err := gitRunActivityStream(ctx, dir, "", "", maxBytes, strict, "config", "--list", "-z")
	if err != nil {
		return gitFailure(err, fmt.Errorf("%w: cannot inspect repository Git config", ErrInvalidRepository))
	}
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		key, val, _ := strings.Cut(string(entry), "\n")
		lower := strings.ToLower(strings.TrimSpace(key))
		if !strings.HasPrefix(lower, "filter.") || strings.TrimSpace(val) == "" {
			continue
		}
		if strings.HasSuffix(lower, ".smudge") || strings.HasSuffix(lower, ".clean") || strings.HasSuffix(lower, ".process") {
			return fmt.Errorf("%w: %w (%s)", ErrInvalidRepository, ErrUnsafeGitFilter, lower)
		}
	}
	return nil
}

func collectWorktreeChangedPaths(ctx context.Context, binding store.RequestWorkspace, maxBytes int) ([]string, bool, error) {
	wtPath := binding.WorktreePath
	gitDir := binding.Identity.AdminGitDir
	remaining := maxBytes
	seen := make(map[string]bool)
	var out []string

	queries := [][]string{
		// Working tree vs pinned base: committed, unstaged, staged+present, and deleted tracked files.
		// --ignore-submodules=dirty preserves gitlink revision changes without entering nested
		// submodule working trees or invoking their local Git filters.
		{"diff", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", "--name-only", "-z", binding.BaseRevision, "--"},
		// Index vs pinned base: staged changes even if subsequently reverted or deleted on disk.
		{"diff", "--cached", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", "--name-only", "-z", binding.BaseRevision, "--"},
		// New untracked non-ignored files in the worktree.
		{"ls-files", "--others", "--exclude-standard", "-z", "--"},
	}
	for _, args := range queries {
		if remaining <= 0 {
			return nil, false, ErrActivityOutputLimit
		}
		raw, _, err := gitRunActivityStream(ctx, wtPath, gitDir, wtPath, remaining, false, args...)
		if err != nil {
			return nil, false, err
		}
		remaining -= len(raw)
		for _, tok := range bytes.Split(raw, []byte{0}) {
			if len(tok) == 0 {
				continue
			}
			p := string(tok)
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	hasSubmodules, err := worktreeHasGitlinkEntries(ctx, binding, false)
	if err != nil {
		return nil, false, err
	}
	return out, hasSubmodules, nil
}

// worktreeHasHiddenIndexFlags scans `git ls-files -v -z` read-only without
// buffering the full index and reports assume-unchanged (lowercase tag) or
// skip-worktree (S) entries. Such entries hide edits from `git diff` and the
// untracked scan, so a clean-tree proof cannot be established without changing
// the index. Any stderr output fails closed as uncertainty.
func worktreeHasHiddenIndexFlags(ctx context.Context, binding store.RequestWorkspace) (bool, error) {
	wtPath := binding.WorktreePath
	gitDir := binding.Identity.AdminGitDir
	args := buildActivityGitArgs(gitDir, wtPath, "ls-files", "-v", "-z", "--")
	cmd := gitCommand(ctx, wtPath, true, args...)
	cmd.Env = researchGitEnv(true)
	var stderr stderrPresence
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	found, scanErr := scanNULRecordsForHiddenIndexFlag(stdout)
	waitErr := cmd.Wait()
	if cmd.Process != nil && errors.Is(waitErr, exec.ErrWaitDelay) {
		_ = cmd.Cancel()
	}
	if scanErr != nil {
		return false, scanErr
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, waitErr
	}
	if stderr.seen {
		return false, fmt.Errorf("%w: git ls-files wrote to stderr during recovery verification", ErrWorkspaceAmbiguous)
	}
	return found, nil
}

func scanNULRecordsForHiddenIndexFlag(r io.Reader) (bool, error) {
	buf := make([]byte, 16*1024)
	atRecordStart := true
	found := false
	for {
		n, err := r.Read(buf)
		for i := range n {
			b := buf[i]
			if b == 0 {
				atRecordStart = true
				continue
			}
			if found || !atRecordStart {
				continue
			}
			atRecordStart = false
			if b == 'S' || (b >= 'a' && b <= 'z') {
				found = true
			}
		}
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// worktreeHasGitlinkEntries inspects only the superproject index for mode 160000
// gitlink entries without entering any submodule or buffering the full index.
// Strict recovery checks treat any stderr output as uncertainty.
func worktreeHasGitlinkEntries(ctx context.Context, binding store.RequestWorkspace, strict bool) (bool, error) {
	wtPath := binding.WorktreePath
	gitDir := binding.Identity.AdminGitDir
	args := buildActivityGitArgs(gitDir, wtPath, "ls-files", "--stage", "-z", "--")
	cmd := gitCommand(ctx, wtPath, true, args...)
	cmd.Env = researchGitEnv(true)
	var stderr stderrPresence
	if strict {
		cmd.Stderr = &stderr
	} else {
		cmd.Stderr = io.Discard
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	found, scanErr := scanNULRecordsForPrefix(stdout, []byte("160000 "))
	waitErr := cmd.Wait()
	if cmd.Process != nil && errors.Is(waitErr, exec.ErrWaitDelay) {
		_ = cmd.Cancel()
	}
	if scanErr != nil {
		return false, scanErr
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, waitErr
	}
	if strict && stderr.seen {
		return false, fmt.Errorf("%w: git ls-files wrote to stderr during recovery verification", ErrWorkspaceAmbiguous)
	}
	return found, nil
}

func scanNULRecordsForPrefix(r io.Reader, prefix []byte) (bool, error) {
	buf := make([]byte, 16*1024)
	atRecordStart := true
	matchPos := 0
	found := false
	for {
		n, err := r.Read(buf)
		for i := range n {
			b := buf[i]
			if b == 0 {
				atRecordStart = true
				matchPos = 0
				continue
			}
			if found || !atRecordStart {
				continue
			}
			if b == prefix[matchPos] {
				matchPos++
				if matchPos == len(prefix) {
					found = true
					atRecordStart = false
				}
			} else {
				atRecordStart = false
			}
		}
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// stderrPresence discards Git diagnostic output while recording whether any
// bytes were produced. Recovery cleanliness proofs fail closed on any stderr
// output because Git can warn about skipped unreadable directories and still
// exit successfully; diagnostic contents are never retained.
type stderrPresence struct {
	seen bool
}

func (w *stderrPresence) Write(p []byte) (int, error) {
	if len(p) > 0 {
		w.seen = true
	}
	return len(p), nil
}

func gitRunActivityString(ctx context.Context, dir, gitDir, workTree string, maxBytes int, strict bool, args ...string) (string, int, error) {
	out, code, err := gitRunActivityStream(ctx, dir, gitDir, workTree, maxBytes, strict, args...)
	return strings.TrimSuffix(string(out), "\n"), code, err
}

func buildActivityGitArgs(gitDir, workTree string, args ...string) []string {
	fullArgs := make([]string, 0, len(args)+18)
	if gitDir != "" {
		fullArgs = append(fullArgs, "--git-dir="+gitDir)
	}
	if workTree != "" {
		fullArgs = append(fullArgs, "--work-tree="+workTree)
	}
	fullArgs = append(fullArgs,
		"-c", "core.hooksPath="+os.DevNull,
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.quotePath=false",
		"-c", "core.pager=cat",
		"-c", "diff.external=",
		"-c", "diff.renames=false",
		"-c", "protocol.ext.allow=never",
	)
	return append(fullArgs, args...)
}

// gitRunActivityStream runs a read-only Git command with global/system config,
// hooks, fsmonitor, untracked cache, optional locks, and external diff helpers
// disabled, capping stdout BEFORE buffering. Any truncation, timeout, signal,
// or non-zero exit is returned as an error and never treated as success. In
// strict recovery mode any stderr output is also returned as uncertainty
// without retaining its contents.
func gitRunActivityStream(ctx context.Context, dir, gitDir, workTree string, maxBytes int, strict bool, args ...string) ([]byte, int, error) {
	fullArgs := buildActivityGitArgs(gitDir, workTree, args...)

	cmd := gitCommand(ctx, dir, true, fullArgs...)
	cmd.Env = researchGitEnv(true)
	var stderr stderrPresence
	if strict {
		cmd.Stderr = &stderr
	} else {
		cmd.Stderr = io.Discard
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, -1, fmt.Errorf("git %s stdout pipe failed: %w", args[0], err)
	}
	if err := cmd.Start(); err != nil {
		return nil, -1, fmt.Errorf("git %s start failed: %w", args[0], err)
	}
	data, readErr := io.ReadAll(io.LimitReader(pipe, int64(maxBytes+1)))
	if len(data) > maxBytes {
		if cmd.Process != nil {
			_ = cmd.Cancel()
		}
		_ = pipe.Close()
		_ = cmd.Wait()
		return nil, -1, ErrActivityOutputLimit
	}
	waitErr := cmd.Wait()
	if cmd.Process != nil && errors.Is(waitErr, exec.ErrWaitDelay) {
		_ = cmd.Cancel()
	}
	if readErr != nil {
		return nil, -1, fmt.Errorf("git %s read failed: %w", args[0], readErr)
	}
	if waitErr == nil {
		if strict && stderr.seen {
			return nil, 0, fmt.Errorf("%w: git %s wrote to stderr during recovery verification", ErrWorkspaceAmbiguous, args[0])
		}
		return data, 0, nil
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		return nil, -1, fmt.Errorf("git %s output wait failed: %w", args[0], waitErr)
	}
	if ctx.Err() != nil {
		return nil, -1, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return nil, exitErr.ExitCode(), fmt.Errorf("git %s failed: %w", args[0], exitErr)
	}
	return nil, -1, fmt.Errorf("git %s failed: %w", args[0], waitErr)
}

func filterAndBoundActivityPaths(rawPaths []string, maxPaths int) (files []string, truncated, hidden bool) {
	safe := make([]string, 0, min(len(rawPaths), maxPaths))
	for _, raw := range rawPaths {
		if !isSafeActivityPath(raw) {
			hidden = true
			continue
		}
		safe = append(safe, raw)
	}
	slices.Sort(safe)
	if len(safe) > maxPaths {
		safe = safe[:maxPaths]
		truncated = true
	}
	return safe, truncated, hidden
}

func hasUnsafeActivityRunes(raw string) bool {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

func isSafeActivityPath(raw string) bool {
	if raw == "" || len(raw) > maxActivityPathBytes || !utf8.ValidString(raw) {
		return false
	}
	if strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") || strings.Contains(raw, "\\") || filepath.IsAbs(raw) {
		return false
	}
	if (len(raw) >= 2 && raw[1] == ':') || hasUnsafeActivityRunes(raw) || path.Clean(raw) != raw {
		return false
	}
	segments := strings.Split(raw, "/")
	for i, seg := range segments {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			return false
		}
		if isSensitiveActivitySegment(seg, i == len(segments)-1) {
			return false
		}
	}
	return true
}

var sensitiveExactNames = map[string]bool{
	".env":             true,
	".netrc":           true,
	".npmrc":           true,
	".pypirc":          true,
	".pgpass":          true,
	".my.cnf":          true,
	".htpasswd":        true,
	".dockercfg":       true,
	".git-credentials": true,
	".ssh":             true,
	".aws":             true,
	".gnupg":           true,
	".kube":            true,
	".token":           true,
	"id_rsa":           true,
	"id_ed25519":       true,
	"id_ecdsa":         true,
	"id_dsa":           true,
}

var sensitiveSubstrings = []string{
	".env.", "secret", "credential", "private_key", "private-key", "privkey",
	"api_key", "api-key", "apikey", "password", "passwd",
}

var sensitivePrefixes = []string{
	".env.", "id_rsa.", "id_ed25519.", "id_ecdsa.", "id_dsa.",
}

var sensitiveKeyExtensions = []string{
	".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".ppk", ".ovpn", ".age", ".gpg", ".pgp",
}

func hasSensitiveKeyword(lower string) bool {
	if strings.HasPrefix(lower, ".env") || strings.HasSuffix(lower, ".env") {
		return true
	}
	for _, pfx := range sensitivePrefixes {
		if strings.HasPrefix(lower, pfx) {
			return true
		}
	}
	for _, sub := range sensitiveSubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

func hasSensitiveKeyBase(lower string) bool {
	if strings.Contains(lower, ".key.") || strings.Contains(lower, ".pem.") {
		return true
	}
	for _, ext := range sensitiveKeyExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func hasSensitiveTokenWord(lower string) bool {
	for _, word := range splitSensitiveWords(lower) {
		if word == "token" || word == "tokens" || strings.HasSuffix(word, "token") || strings.HasSuffix(word, "tokens") {
			return true
		}
	}
	return false
}

func isSensitiveActivitySegment(seg string, isBase bool) bool {
	lower := strings.ToLower(seg)
	if sensitiveExactNames[lower] || hasSensitiveKeyword(lower) || hasSensitiveTokenWord(lower) {
		return true
	}
	return isBase && hasSensitiveKeyBase(lower)
}

func splitSensitiveWords(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == '.' || r == '_' || r == '-'
	})
}
