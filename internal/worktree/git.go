package worktree

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type repoIdentity struct {
	commonDir    string
	objectFormat string
}

type worktreeEntry struct {
	index    int
	path     string
	head     string
	branch   string
	detached bool
	bare     bool
	locked   bool
	prunable bool
}

func isolatedGitEnv(readOnly bool) []string {
	return isolatedGitEnvWithPATH(readOnly, "")
}

func isolatedGitEnvWithPATH(readOnly bool, fixedPATH string) []string {
	if fixedPATH != "" {
		// Trusted inspection uses a minimal allowlisted environment so ambient
		// file-writing trace/hook variables (such as GIT_TRACE / GIT_TRACE2_EVENT)
		// are never inherited during read-only preview.
		env := []string{
			"HOME=" + os.DevNull,
			"PATH=" + fixedPATH,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_NO_LAZY_FETCH=1",
			"GIT_NO_REPLACE_OBJECTS=1",
		}
		if readOnly {
			env = append(env, "GIT_OPTIONAL_LOCKS=0")
		}
		return env
	}
	blocked := map[string]bool{
		"GIT_DIR":                          true,
		"GIT_WORK_TREE":                    true,
		"GIT_COMMON_DIR":                   true,
		"GIT_OBJECT_DIRECTORY":             true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_INDEX_FILE":                   true,
		"GIT_NAMESPACE":                    true,
		"GIT_CEILING_DIRECTORIES":          true,
		"GIT_DISCOVERY_ACROSS_FILESYSTEM":  true,
		"GIT_CONFIG_PARAMETERS":            true,
		"GIT_CONFIG_COUNT":                 true,
		"GIT_OPTIONAL_LOCKS":               true,
	}
	env := make([]string, 0, len(os.Environ())+5)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if blocked[name] || strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
	)
	if readOnly {
		env = append(env, "GIT_OPTIONAL_LOCKS=0")
	}
	return env
}

// A checkout may start hooks and filters. Bound both the process group
// lifetime and the wait for any inherited output pipes.
func gitCommand(ctx context.Context, dir string, readOnly bool, args ...string) *exec.Cmd {
	return gitCommandWith(ctx, "git", "", dir, readOnly, args...)
}

var gitCommandWaitDelay = time.Second

func gitCommandWith(ctx context.Context, gitBin, fixedPATH, dir string, readOnly bool, args ...string) *exec.Cmd {
	var cmdArgs []string
	if fixedPATH != "" && readOnly {
		cmdArgs = append([]string{"-C", dir, "-c", "core.hooksPath=" + os.DevNull}, args...)
	} else {
		cmdArgs = append([]string{"-C", dir}, args...)
	}
	// #nosec G204 -- Fixed local Git executable and argument vector, no shell.
	cmd := exec.CommandContext(ctx, gitBin, cmdArgs...)
	cmd.Env = isolatedGitEnvWithPATH(readOnly, fixedPATH)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = gitCommandWaitDelay
	return cmd
}

type gitRunner struct {
	bin       string
	fixedPATH string
}

func defaultGitRunner() gitRunner {
	return gitRunner{bin: "git"}
}

func trustedGitRunner() (gitRunner, error) {
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return gitRunner{}, err
	}
	return gitRunner{bin: gitBin, fixedPATH: local.TrustedSystemPATH}, nil
}

func (r gitRunner) run(ctx context.Context, timeout time.Duration, dir string, readOnly bool, args ...string) ([]byte, int, error) {
	if r.bin == "" {
		return nil, -1, errors.New("git binary unavailable")
	}
	return gitRunWith(ctx, r.bin, r.fixedPATH, timeout, dir, readOnly, args...)
}

func (r gitRunner) runString(ctx context.Context, timeout time.Duration, dir string, readOnly bool, args ...string) (string, int, error) {
	out, code, err := r.run(ctx, timeout, dir, readOnly, args...)
	return strings.TrimSuffix(string(out), "\n"), code, err
}

func gitRun(ctx context.Context, timeout time.Duration, dir string, readOnly bool, args ...string) ([]byte, int, error) {
	return defaultGitRunner().run(ctx, timeout, dir, readOnly, args...)
}

func gitRunWith(ctx context.Context, gitBin, fixedPATH string, timeout time.Duration, dir string, readOnly bool, args ...string) ([]byte, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := gitCommandWith(runCtx, gitBin, fixedPATH, dir, readOnly, args...)
	// Only queries need output. Worktree creation uses the exit status alone:
	// a successful hook can leave a background helper holding stderr open.
	var stdout bytes.Buffer
	if readOnly {
		cmd.Stdout = &stdout
	}
	err := cmd.Run()
	if cmd.Process != nil && (!readOnly || errors.Is(err, exec.ErrWaitDelay)) {
		// The leader has exited. Terminate any remaining helpers in its group.
		_ = cmd.Cancel()
	}
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		// ErrWaitDelay is only returned for a successful process exit.
		return stdout.Bytes(), 0, nil
	}
	if runCtx.Err() != nil {
		return nil, -1, runCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.Bytes(), exitErr.ExitCode(), fmt.Errorf("git %s failed: %w", args[0], exitErr)
	}
	return stdout.Bytes(), -1, fmt.Errorf("git %s failed: %w", args[0], err)
}

func gitRunString(ctx context.Context, timeout time.Duration, dir string, readOnly bool, args ...string) (string, int, error) {
	return defaultGitRunner().runString(ctx, timeout, dir, readOnly, args...)
}

func validSHAForFormat(sha, format string) bool {
	wantLen := 40
	if format == "sha256" {
		wantLen = 64
	} else if format != "sha1" {
		return false
	}
	if len(sha) != wantLen || strings.ToLower(sha) != sha {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}

func validAnyCommitSHA(sha string) bool {
	if (len(sha) != 40 && len(sha) != 64) || strings.ToLower(sha) != sha {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}

func isOperationalOSError(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range []error{
		syscall.EMFILE,
		syscall.ENFILE,
		syscall.ENOMEM,
		syscall.EAGAIN,
		syscall.EINTR,
		syscall.EIO,
		syscall.ENOSPC,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func gitFailure(err, fallback error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || isOperationalOSError(err) {
			// Preserve operational launch/pipe/resource failures (e.g. EMFILE,
			// EAGAIN, ENOMEM) instead of converting them into deterministic
			// repository/workspace conflicts.
			return err
		}
	}
	return fallback
}

func inspectRepoIdentity(ctx context.Context, timeout time.Duration, projectRoot string) (repoIdentity, error) {
	isBare, _, err := gitRunString(ctx, timeout, projectRoot, true, "rev-parse", "--is-bare-repository")
	if err != nil || isBare != "false" {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: non-bare Git worktree required", ErrInvalidRepository))
	}
	topLevel, _, err := gitRunString(ctx, timeout, projectRoot, true, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: repository toplevel unavailable", ErrInvalidRepository))
	}
	if err := local.CheckNoSymlinks(topLevel); err != nil {
		return repoIdentity{}, fmt.Errorf("%w: unsafe repository toplevel", ErrUnsafePath)
	}
	resolvedTop, err := filepath.EvalSymlinks(topLevel)
	if err != nil || resolvedTop != projectRoot {
		return repoIdentity{}, fmt.Errorf("%w: project root must be a Git checkout root", ErrInvalidRepository)
	}
	objectFormat, _, err := gitRunString(ctx, timeout, projectRoot, true, "rev-parse", "--show-object-format=storage")
	if err != nil || (objectFormat != "sha1" && objectFormat != "sha256") {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: unsupported repository object format", ErrInvalidRepository))
	}
	commonDir, _, err := gitRunString(ctx, timeout, projectRoot, true, "rev-parse", "--path-format=absolute", "--git-common-dir")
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
	resolvedCommon, err := filepath.EvalSymlinks(commonDir)
	if err != nil || resolvedCommon != commonDir {
		return repoIdentity{}, fmt.Errorf("%w: repository common-dir must be canonical", ErrUnsafePath)
	}
	return repoIdentity{commonDir: commonDir, objectFormat: objectFormat}, nil
}

func resolveHeadCommit(ctx context.Context, timeout time.Duration, projectRoot, objectFormat string) (string, error) {
	return resolveHeadCommitWith(ctx, defaultGitRunner(), timeout, projectRoot, objectFormat)
}

func resolveHeadCommitWith(ctx context.Context, runner gitRunner, timeout time.Duration, projectRoot, objectFormat string) (string, error) {
	sha, _, err := runner.runString(ctx, timeout, projectRoot, true, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || !validSHAForFormat(sha, objectFormat) {
		return "", gitFailure(err, fmt.Errorf("%w: repository HEAD commit unavailable", ErrInvalidRepository))
	}
	ok, err := isCommitObjectWith(ctx, runner, timeout, projectRoot, sha, objectFormat)
	if err != nil || !ok {
		return "", gitFailure(err, fmt.Errorf("%w: repository HEAD is not a commit object", ErrInvalidRepository))
	}
	return sha, nil
}

func isCommitObject(ctx context.Context, timeout time.Duration, repoDir, sha, objectFormat string) (bool, error) {
	return isCommitObjectWith(ctx, defaultGitRunner(), timeout, repoDir, sha, objectFormat)
}

func isCommitObjectWith(ctx context.Context, runner gitRunner, timeout time.Duration, repoDir, sha, objectFormat string) (bool, error) {
	if !validSHAForFormat(sha, objectFormat) {
		return false, nil
	}
	kind, code, err := runner.runString(ctx, timeout, repoDir, true, "cat-file", "-t", sha)
	if err != nil {
		if code > 0 {
			return false, nil
		}
		return false, err
	}
	return kind == "commit", nil
}

func isAncestor(ctx context.Context, timeout time.Duration, repoDir, ancestor, descendant string) (bool, error) {
	_, code, err := gitRun(ctx, timeout, repoDir, true, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if code == 1 {
		return false, nil
	}
	return false, gitFailure(err, fmt.Errorf("%w: ancestry check failed", ErrAncestryViolation))
}

// A ref cannot be both a branch and a directory containing other branches.
// for-each-ref includes descendants, so filter out unrelated siblings.
func branchNamespaceOccupied(ctx context.Context, dir, branch string) (bool, error) {
	ref := "refs/heads/" + branch
	root, _, _ := strings.Cut(branch, "/")
	out, _, err := gitRunString(ctx, defaultGitTimeout, dir, true, "for-each-ref", "--format=%(refname)", "--", "refs/heads/"+root)
	if err != nil {
		return false, err
	}
	for name := range strings.SplitSeq(out, "\n") {
		if name == ref || strings.HasPrefix(name, ref+"/") || strings.HasPrefix(ref, name+"/") {
			return true, nil
		}
	}
	return false, nil
}

func lookupBranchRef(ctx context.Context, timeout time.Duration, repoDir, branch, objectFormat string) (string, bool, error) {
	ref := "refs/heads/" + branch
	out, _, err := gitRunString(ctx, timeout, repoDir, true, "for-each-ref", "--format=%(refname)\t%(objectname)", "--", ref)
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
		commitOK, err := isCommitObject(ctx, timeout, repoDir, sha, objectFormat)
		if err != nil {
			return "", true, err
		}
		if !commitOK {
			return "", true, fmt.Errorf("%w: branch %s does not point to a commit", ErrBranchMismatch, branch)
		}
		return sha, true, nil
	}
	return "", false, nil
}

func listWorktrees(ctx context.Context, timeout time.Duration, repoDir string) ([]worktreeEntry, error) {
	return listWorktreesWith(ctx, defaultGitRunner(), timeout, repoDir)
}

func listWorktreesWith(ctx context.Context, runner gitRunner, timeout time.Duration, repoDir string) ([]worktreeEntry, error) {
	out, _, err := runner.run(ctx, timeout, repoDir, true, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, gitFailure(err, fmt.Errorf("%w: cannot list git worktrees", ErrInvalidRepository))
	}
	return parseWorktreesPorcelainZ(out)
}

func parseWorktreesPorcelainZ(out []byte) ([]worktreeEntry, error) {
	var entries []worktreeEntry
	var cur *worktreeEntry
	for _, tok := range bytes.Split(out, []byte{0}) {
		line := string(tok)
		if line == "" {
			if cur != nil {
				entries = append(entries, *cur)
				cur = nil
			}
			continue
		}
		if after, ok := strings.CutPrefix(line, "worktree "); ok {
			if cur != nil {
				entries = append(entries, *cur)
			}
			cur = &worktreeEntry{index: len(entries), path: after}
			continue
		}
		if cur == nil {
			return nil, fmt.Errorf("%w: malformed git worktree list output", ErrInvalidRepository)
		}
		applyWorktreeAttribute(cur, line)
	}
	if cur != nil {
		entries = append(entries, *cur)
	}
	return entries, nil
}

func applyWorktreeAttribute(cur *worktreeEntry, line string) {
	switch {
	case strings.HasPrefix(line, "HEAD "):
		cur.head = strings.TrimPrefix(line, "HEAD ")
	case strings.HasPrefix(line, "branch "):
		cur.branch = strings.TrimPrefix(line, "branch ")
	case line == "detached":
		cur.detached = true
	case line == "bare":
		cur.bare = true
	case line == "locked" || strings.HasPrefix(line, "locked "):
		cur.locked = true
	case line == "prunable" || strings.HasPrefix(line, "prunable "):
		cur.prunable = true
	}
}

func matchWorktreePath(entryPath, wantPath string) bool {
	if filepath.Clean(entryPath) == wantPath {
		return true
	}
	resolved, err := filepath.EvalSymlinks(entryPath)
	return err == nil && resolved == wantPath
}

func matchRegisteredWorktree(entries []worktreeEntry, binding store.RequestWorkspace) (*worktreeEntry, error) {
	wantRef := "refs/heads/" + binding.Branch
	var matched *worktreeEntry
	for i := range entries {
		e := &entries[i]
		if matchWorktreePath(e.path, binding.WorktreePath) {
			matched = e
			continue
		}
		if e.branch == wantRef {
			return nil, fmt.Errorf("%w: branch %s checked out in another worktree", ErrBranchCollision, binding.Branch)
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("%w: worktree not registered with repository", ErrWorkspaceReplaced)
	}
	if matched.index == 0 || matched.bare {
		return nil, fmt.Errorf("%w: worktree cannot reference main or bare repository", ErrWorkspaceReplaced)
	}
	if matched.prunable {
		if _, err := os.Lstat(binding.WorktreePath); errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: registered worktree directory is missing", ErrWorkspaceLost)
		}
		return nil, fmt.Errorf("%w: registered worktree directory was replaced", ErrWorkspaceReplaced)
	}
	if matched.locked {
		return nil, fmt.Errorf("%w: worktree is locked", ErrWorkspaceAmbiguous)
	}
	if filepath.Clean(matched.path) != binding.WorktreePath {
		return nil, fmt.Errorf("%w: registered worktree path mismatch", ErrWorkspaceReplaced)
	}
	if matched.detached || matched.branch != wantRef {
		return nil, fmt.Errorf("%w: worktree branch %q != %q", ErrBranchMismatch, matched.branch, wantRef)
	}
	return matched, nil
}

func evalWorktreePathMatches(path, want, mismatchMsg string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return wrapWorkspaceReplacedOrOperational(err, mismatchMsg)
	}
	if resolved != want {
		return fmt.Errorf("%w: %s", ErrWorkspaceReplaced, mismatchMsg)
	}
	return nil
}

func verifyWorktreeInternalGit(ctx context.Context, timeout time.Duration, binding store.RequestWorkspace) (string, error) {
	dotGitInfo, err := os.Lstat(filepath.Join(binding.WorktreePath, ".git"))
	if err != nil {
		return "", wrapWorkspaceReplacedOrOperational(err, "linked worktree .git file missing or invalid")
	}
	if !dotGitInfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: linked worktree .git file missing or invalid", ErrWorkspaceReplaced)
	}
	topLevel, _, err := gitRunString(ctx, timeout, binding.WorktreePath, true, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil || local.CheckNoSymlinks(topLevel) != nil {
		return "", gitFailure(err, fmt.Errorf("%w: worktree toplevel invalid", ErrWorkspaceReplaced))
	}
	if err := evalWorktreePathMatches(topLevel, binding.WorktreePath, "worktree toplevel mismatch"); err != nil {
		return "", err
	}
	commonDir, _, err := gitRunString(ctx, timeout, binding.WorktreePath, true, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || local.CheckNoSymlinks(commonDir) != nil {
		return "", gitFailure(err, fmt.Errorf("%w: worktree common-dir invalid", ErrWorkspaceReplaced))
	}
	if err := evalWorktreePathMatches(commonDir, binding.RepoCommonDir, "worktree belongs to different repository"); err != nil {
		return "", err
	}
	wtGitDir, _, err := gitRunString(ctx, timeout, binding.WorktreePath, true, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil || local.CheckNoSymlinks(wtGitDir) != nil {
		return "", gitFailure(err, fmt.Errorf("%w: worktree git-dir invalid", ErrWorkspaceReplaced))
	}
	resolvedGitDir, err := filepath.EvalSymlinks(wtGitDir)
	if err != nil {
		return "", wrapWorkspaceReplacedOrOperational(err, "worktree git-dir outside repository worktrees admin")
	}
	worktreesAdmin := filepath.Join(binding.RepoCommonDir, "worktrees")
	if resolvedGitDir != wtGitDir || wtGitDir == worktreesAdmin || !within(worktreesAdmin, wtGitDir) {
		return "", fmt.Errorf("%w: worktree git-dir outside repository worktrees admin", ErrWorkspaceReplaced)
	}
	if err := verifyGitDirBackpointer(wtGitDir, binding.WorktreePath); err != nil {
		return "", err
	}
	return wtGitDir, nil
}

func verifyWorktreeAdminIdentity(wtGitDir string, binding store.RequestWorkspace) error {
	if wtGitDir != binding.Identity.AdminGitDir {
		return fmt.Errorf("%w: worktree admin directory identity changed", ErrWorkspaceReplaced)
	}
	marker, exists, err := readAdminMarker(wtGitDir)
	if err != nil {
		return err
	}
	if !exists || marker != binding.Identity.AdminMarker {
		return fmt.Errorf("%w: worktree admin marker mismatch or missing", ErrWorkspaceReplaced)
	}
	return nil
}

func verifyWorktreeGit(ctx context.Context, timeout time.Duration, binding store.RequestWorkspace, objectFormat string, entries []worktreeEntry, requireIdentity bool) (VerifiedWorkspace, string, error) {
	matched, err := matchRegisteredWorktree(entries, binding)
	if err != nil {
		return VerifiedWorkspace{}, "", err
	}
	wtGitDir, err := verifyWorktreeInternalGit(ctx, timeout, binding)
	if err != nil {
		return VerifiedWorkspace{}, "", err
	}
	if requireIdentity {
		if err := verifyWorktreeAdminIdentity(wtGitDir, binding); err != nil {
			return VerifiedWorkspace{}, "", err
		}
	}
	wantRef := "refs/heads/" + binding.Branch
	symRef, _, err := gitRunString(ctx, timeout, binding.WorktreePath, true, "symbolic-ref", "-q", "HEAD")
	if err != nil || symRef != wantRef {
		return VerifiedWorkspace{}, "", gitFailure(err, fmt.Errorf("%w: worktree HEAD is not on %s", ErrBranchMismatch, wantRef))
	}
	headSHA, _, err := gitRunString(ctx, timeout, binding.WorktreePath, true, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || !validSHAForFormat(headSHA, objectFormat) {
		return VerifiedWorkspace{}, "", gitFailure(err, fmt.Errorf("%w: worktree HEAD commit invalid", ErrBranchMismatch))
	}
	headIsCommit, err := isCommitObject(ctx, timeout, binding.WorktreePath, headSHA, objectFormat)
	if err != nil {
		return VerifiedWorkspace{}, "", err
	}
	if !headIsCommit {
		return VerifiedWorkspace{}, "", gitFailure(err, fmt.Errorf("%w: worktree HEAD is not a commit", ErrBranchMismatch))
	}
	branchSHA, exists, err := lookupBranchRef(ctx, timeout, binding.ProjectRoot, binding.Branch, objectFormat)
	if err != nil {
		return VerifiedWorkspace{}, "", err
	}
	if !exists || branchSHA != headSHA || (matched.head != "" && matched.head != headSHA) {
		return VerifiedWorkspace{}, "", fmt.Errorf("%w: worktree HEAD %s diverges from branch ref %s", ErrBranchMismatch, headSHA, branchSHA)
	}
	baseIsCommit, err := isCommitObject(ctx, timeout, binding.ProjectRoot, binding.BaseRevision, objectFormat)
	if err != nil {
		return VerifiedWorkspace{}, "", err
	}
	if !baseIsCommit {
		return VerifiedWorkspace{}, "", fmt.Errorf("%w: pinned base %s is missing from repository", ErrAncestryViolation, binding.BaseRevision)
	}
	descends, err := isAncestor(ctx, timeout, binding.ProjectRoot, binding.BaseRevision, headSHA)
	if err != nil {
		return VerifiedWorkspace{}, "", err
	}
	if !descends {
		return VerifiedWorkspace{}, "", fmt.Errorf("%w: worktree HEAD %s does not descend from pinned base %s", ErrAncestryViolation, headSHA, binding.BaseRevision)
	}
	return VerifiedWorkspace{
		Binding:        binding,
		HeadRevision:   headSHA,
		BranchRevision: branchSHA,
	}, wtGitDir, nil
}

func validateRevisionInRange(ctx context.Context, timeout time.Duration, repoDir, objectFormat, base, tip, card string) error {
	for _, sha := range []string{base, tip, card} {
		ok, err := isCommitObject(ctx, timeout, repoDir, sha, objectFormat)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: revision %s is not a commit in repository", ErrAncestryViolation, sha)
		}
	}
	if tip == base {
		return fmt.Errorf("%w: %w", ErrAncestryViolation, ErrNoSubmittedWork)
	}
	tipFromBase, err := isAncestor(ctx, timeout, repoDir, base, tip)
	if err != nil {
		return err
	}
	if !tipFromBase {
		return fmt.Errorf("%w: tip %s does not descend from pinned base %s", ErrAncestryViolation, tip, base)
	}
	if card == base {
		return fmt.Errorf("%w: %w", ErrAncestryViolation, ErrNoSubmittedWork)
	}
	cardFromBase, err := isAncestor(ctx, timeout, repoDir, base, card)
	if err != nil {
		return err
	}
	if !cardFromBase {
		return fmt.Errorf("%w: card revision %s does not descend from pinned base %s", ErrAncestryViolation, card, base)
	}
	cardInTip, err := isAncestor(ctx, timeout, repoDir, card, tip)
	if err != nil {
		return err
	}
	if !cardInTip {
		return fmt.Errorf("%w: card revision %s is not reachable from tip %s", ErrAncestryViolation, card, tip)
	}
	return nil
}
