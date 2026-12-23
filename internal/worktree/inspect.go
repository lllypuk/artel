package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

// ProjectInspectionIssue describes a sanitized local Git or worktree constraint
// failure discovered during read-only project inspection.
type ProjectInspectionIssue struct {
	Code    string
	Message string
}

// RepoIdentity holds the verified canonical Git common directory and storage
// object format ("sha1" or "sha256") for a non-bare local Git checkout root.
type RepoIdentity struct {
	CommonDir    string
	ObjectFormat string
}

// InspectRepoIdentity performs read-only verification that projectRoot is a
// canonical, symlink-free, non-bare Git worktree root and returns its canonical
// Git common directory and storage object format.
func InspectRepoIdentity(ctx context.Context, projectRoot string) (RepoIdentity, error) {
	if err := validateProjectRootPath(projectRoot); err != nil {
		return RepoIdentity{}, err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return RepoIdentity{}, err
	}
	return RepoIdentity{
		CommonDir:    repo.commonDir,
		ObjectFormat: repo.objectFormat,
	}, nil
}

// ProjectFilesystemChecks captures the pure-filesystem verification inputs
// resolved during InspectProject (daemon data dir for managed worktrees root,
// canonical Git common dir, and the exact Git metadata target paths for the
// repository's ref format and reflog config) so callers can re-verify worktree
// root privacy/writability and Git metadata writability without running Git or
// querying SQLite.
type ProjectFilesystemChecks struct {
	DataDir         string
	CommonDir       string
	MetadataTargets []string
}

// Verify re-checks managed worktrees root privacy/writability (including a
// legitimately absent worktrees root via its parent directory) and Git
// metadata target writability using pure filesystem syscalls only.
func (c ProjectFilesystemChecks) Verify() bool {
	if c.DataDir == "" || c.CommonDir == "" || len(c.MetadataTargets) == 0 {
		return false
	}
	if _, ok := (Manager{DataDir: c.DataDir}).inspectWorktreesRoot(func(string, string) {}); !ok {
		return false
	}
	return verifyGitMetadataTargetsWritable(c.CommonDir, c.MetadataTargets)
}

// ProjectInspection reports read-only Git, HEAD, and worktree constraint checks
// for a registered project without creating branches, worktrees, or files.
type ProjectInspection struct {
	GitRepository         bool
	HeadCommitPresent     bool
	HeadRevision          string
	ObjectFormat          string
	RepoCommonDir         string
	MainWorktreeRoot      string
	WorktreesRoot         string
	WorktreeConstraintsOK bool
	FilesystemChecks      ProjectFilesystemChecks
	Issues                []ProjectInspectionIssue
}

// InspectProject checks local Git repository validity, committed HEAD, and
// worktree path/namespace constraints without mutating disk or Git state.
func (m Manager) InspectProject(ctx context.Context, projectRoot string) ProjectInspection {
	return m.inspectProject(ctx, projectRoot, false)
}

// InspectProjectWithTrustedGit performs the same read-only inspection as
// InspectProject, but resolves and executes Git strictly from the trusted
// system PATH without consulting ambient PATH.
func (m Manager) InspectProjectWithTrustedGit(ctx context.Context, projectRoot string) ProjectInspection {
	return m.inspectProject(ctx, projectRoot, true)
}

func (m Manager) inspectProject(ctx context.Context, projectRoot string, trustedGit bool) ProjectInspection {
	res := ProjectInspection{Issues: []ProjectInspectionIssue{}}
	addIssue := func(code, message string) {
		for _, existing := range res.Issues {
			if existing.Code == code {
				return
			}
		}
		res.Issues = append(res.Issues, ProjectInspectionIssue{Code: code, Message: message})
	}

	worktreesRoot, worktreesRootOK := m.inspectWorktreesRoot(addIssue)
	res.WorktreesRoot = worktreesRoot

	projectRootOK := inspectProjectRoot(projectRoot, addIssue)
	if !projectRootOK {
		return res
	}

	overlapOK := true
	if worktreesRootOK && rejectPathOverlaps(worktreesRoot, worktreesRoot, m.DataDir, projectRoot, "", m.ForbiddenRoots) != nil {
		overlapOK = false
		addIssue("workspace_path_overlap", "project root or worktrees root overlaps daemon state or protected paths")
	}

	var runner gitRunner
	if trustedGit {
		var err error
		runner, err = trustedGitRunner()
		if err != nil {
			addIssue("git_unavailable", "git executable is not available in trusted system PATH")
			return res
		}
	} else {
		if _, err := exec.LookPath("git"); err != nil {
			addIssue("git_unavailable", "git executable is not available in PATH")
			return res
		}
		runner = defaultGitRunner()
	}

	repo, repoOK := inspectGitIdentityReadOnly(ctx, runner, projectRoot, addIssue)
	if !repoOK {
		return res
	}
	res.GitRepository = true
	res.ObjectFormat = repo.objectFormat
	res.RepoCommonDir = repo.commonDir

	if worktreesRootOK && overlapOK && rejectPathOverlaps(worktreesRoot, worktreesRoot, m.DataDir, projectRoot, repo.commonDir, m.ForbiddenRoots) != nil {
		overlapOK = false
		addIssue("workspace_path_overlap", "project Git common directory or worktrees root overlaps daemon state or protected paths")
	}

	sha, err := resolveHeadCommitWith(ctx, runner, defaultGitTimeout, projectRoot, repo.objectFormat)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("head_commit_missing", "Git repository has no committed HEAD to pin as request base")
		}
	} else {
		res.HeadCommitPresent = true
		res.HeadRevision = sha
	}

	mainWT, worktreeListOK := inspectWorktreeListAndNamespace(ctx, runner, projectRoot, repo.commonDir, addIssue)
	res.MainWorktreeRoot = mainWT
	metadataTargets, metadataWritableOK := inspectGitMetadataWritable(ctx, runner, projectRoot, repo.commonDir, addIssue)
	res.WorktreeConstraintsOK = worktreesRootOK && overlapOK && worktreeListOK && metadataWritableOK
	if res.WorktreeConstraintsOK {
		res.FilesystemChecks = ProjectFilesystemChecks{
			DataDir:         m.DataDir,
			CommonDir:       repo.commonDir,
			MetadataTargets: metadataTargets,
		}
	}
	return res
}

func (m Manager) inspectWorktreesRoot(addIssue func(code, message string)) (string, bool) {
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		addIssue("worktrees_root_unsafe", "daemon worktrees root path is unsafe or non-canonical")
		return "", false
	}
	err = local.ValidatePrivateDir(worktreesRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if unix.Access(filepath.Dir(worktreesRoot), unix.W_OK|unix.X_OK) != nil {
				addIssue("worktrees_root_not_writable", "daemon worktrees root parent directory is not writable or traversable")
				return worktreesRoot, false
			}
			return worktreesRoot, true
		}
		addIssue("worktrees_root_unsafe", "daemon worktrees root must be a private 0700 directory without symlinks")
		return worktreesRoot, false
	}
	if unix.Access(worktreesRoot, unix.W_OK|unix.X_OK) != nil {
		addIssue("worktrees_root_not_writable", "daemon worktrees root directory is not writable or traversable")
		return worktreesRoot, false
	}
	return worktreesRoot, true
}

func inspectProjectRoot(projectRoot string, addIssue func(code, message string)) bool {
	if projectRoot == "" || !filepath.IsAbs(projectRoot) || filepath.Clean(projectRoot) != projectRoot {
		addIssue("root_unsafe_path", "project root must be a clean canonical absolute directory")
		return false
	}
	if err := local.CheckNoSymlinks(projectRoot); err != nil {
		addIssue("root_unsafe_path", "project root must not traverse symlinks")
		return false
	}
	info, err := os.Lstat(projectRoot)
	if errors.Is(err, os.ErrNotExist) {
		addIssue("root_not_found", "project root directory does not exist")
		return false
	}
	if err != nil || !info.IsDir() {
		addIssue("root_not_directory", "project root is not an accessible directory")
		return false
	}
	resolved, err := filepath.EvalSymlinks(projectRoot)
	if err != nil || resolved != projectRoot {
		addIssue("root_unsafe_path", "project root must be a canonical directory without symlinks")
		return false
	}
	return true
}

func isContextErr(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func inspectGitIdentityReadOnly(ctx context.Context, runner gitRunner, projectRoot string, addIssue func(code, message string)) (repoIdentity, bool) {
	if !inspectGitWorktreeRoot(ctx, runner, projectRoot, addIssue) {
		return repoIdentity{}, false
	}
	objectFormat, _, err := runner.runString(ctx, defaultGitTimeout, projectRoot, true, "rev-parse", "--show-object-format=storage")
	if err != nil || (objectFormat != "sha1" && objectFormat != "sha256") {
		if isContextErr(err) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("unsupported_object_format", "Git repository object format is unsupported")
		}
		return repoIdentity{}, false
	}
	commonDir, ok := inspectGitCommonDir(ctx, runner, projectRoot, addIssue)
	if !ok {
		return repoIdentity{}, false
	}
	return repoIdentity{commonDir: commonDir, objectFormat: objectFormat}, true
}

func inspectGitWorktreeRoot(ctx context.Context, runner gitRunner, projectRoot string, addIssue func(code, message string)) bool {
	isBare, _, err := runner.runString(ctx, defaultGitTimeout, projectRoot, true, "rev-parse", "--is-bare-repository")
	if err != nil {
		if isContextErr(err) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("not_git_repository", "project root is not a valid local Git repository")
		}
		return false
	}
	if isBare == "true" {
		addIssue("bare_repository", "project root must be a non-bare Git working tree")
		return false
	}
	if isBare != "false" {
		addIssue("not_git_repository", "project root is not a valid local Git repository")
		return false
	}

	topLevel, _, err := runner.runString(ctx, defaultGitTimeout, projectRoot, true, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil {
		if isContextErr(err) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("not_git_repository", "Git repository top-level directory could not be resolved")
		}
		return false
	}
	if err := local.CheckNoSymlinks(topLevel); err != nil {
		addIssue("root_unsafe_path", "Git repository top-level path must not traverse symlinks")
		return false
	}
	resolvedTop, err := filepath.EvalSymlinks(topLevel)
	if err != nil || resolvedTop != projectRoot {
		addIssue("not_git_toplevel", "project root must be the top-level directory of a Git working tree")
		return false
	}
	return true
}

func inspectGitCommonDir(ctx context.Context, runner gitRunner, projectRoot string, addIssue func(code, message string)) (string, bool) {
	commonDir, _, err := runner.runString(ctx, defaultGitTimeout, projectRoot, true, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		if isContextErr(err) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("not_git_repository", "Git common directory could not be resolved")
		}
		return "", false
	}
	if err := local.CheckNoSymlinks(commonDir); err != nil {
		addIssue("git_common_dir_unsafe", "Git common directory must not traverse symlinks")
		return "", false
	}
	info, err := os.Lstat(commonDir)
	if err != nil || !info.IsDir() {
		addIssue("git_common_dir_unsafe", "Git common directory is missing or not a directory")
		return "", false
	}
	resolvedCommon, err := filepath.EvalSymlinks(commonDir)
	if err != nil || resolvedCommon != commonDir {
		addIssue("git_common_dir_unsafe", "Git common directory must be canonical")
		return "", false
	}
	return commonDir, true
}

func verifiedMainCheckoutRoot(cand, commonDir string) string {
	if cand == "" || commonDir == "" {
		return ""
	}
	cand = filepath.Clean(cand)
	commonDir = filepath.Clean(commonDir)
	if !filepath.IsAbs(cand) || local.CheckNoSymlinks(cand) != nil {
		return ""
	}
	info, err := os.Lstat(cand)
	if err != nil || !info.IsDir() {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(cand)
	if err != nil || resolved != cand {
		return ""
	}
	if cand == commonDir || isWithinDir(commonDir, cand) {
		return ""
	}
	dotGit := filepath.Join(cand, ".git")
	dotInfo, err := os.Lstat(dotGit)
	if err != nil {
		return ""
	}
	if dotInfo.IsDir() {
		if dotGit == commonDir {
			return cand
		}
		return ""
	}
	if !dotInfo.Mode().IsRegular() {
		return ""
	}
	target, ok := local.ReadGitDirPointer(cand)
	if !ok || local.CheckNoSymlinks(target) != nil {
		return ""
	}
	evalTarget, err := filepath.EvalSymlinks(target)
	if err != nil || filepath.Clean(evalTarget) != commonDir {
		return ""
	}
	return cand
}

func isWithinDir(parent, target string) bool {
	rel, err := filepath.Rel(parent, target)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func inspectWorktreeListAndNamespace(ctx context.Context, runner gitRunner, projectRoot, commonDir string, addIssue func(code, message string)) (string, bool) {
	ok := true
	mainWT := ""
	entries, err := listWorktreesWith(ctx, runner, defaultGitTimeout, projectRoot)
	if err != nil {
		ok = false
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("worktree_list_failed", "Git worktree metadata could not be inspected")
		}
	} else if len(entries) > 0 && !entries[0].bare && entries[0].path != "" {
		mainWT = verifiedMainCheckoutRoot(entries[0].path, commonDir)
	}
	prefix := strings.TrimSuffix(store.RequestWorkspaceBranchPrefix, "/")
	root, _, _ := strings.Cut(prefix, "/")
	out, _, err := runner.runString(ctx, defaultGitTimeout, projectRoot, true, "for-each-ref", "--format=%(refname)", "--", "refs/heads/"+root)
	if err != nil {
		ok = false
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("branch_namespace_check_failed", "Git request branch namespace could not be inspected")
		}
		return mainWT, ok
	}
	blockedExact := map[string]bool{
		"refs/heads/" + root:   true,
		"refs/heads/" + prefix: true,
	}
	for name := range strings.SplitSeq(out, "\n") {
		if blockedExact[name] {
			ok = false
			addIssue("branch_namespace_blocked", "Git branch namespace artel/request/ is blocked by an existing branch ref")
			break
		}
	}
	return mainWT, ok
}

func detectGitRefFormat(ctx context.Context, runner gitRunner, projectRoot string, addIssue func(code, message string)) (string, bool) {
	out, _, err := runner.runString(ctx, defaultGitTimeout, projectRoot, true, "rev-parse", "--show-ref-format")
	if err != nil {
		if isContextErr(err) {
			addIssue("git_check_timeout", "git repository inspection timed out")
			return "", false
		}
		return "files", true
	}
	switch strings.TrimSpace(out) {
	case "files", "reftable":
		return strings.TrimSpace(out), true
	case "", "--show-ref-format":
		return "files", true
	default:
		addIssue("unsupported_ref_format", "Git repository reference format is unsupported")
		return "", false
	}
}

func branchReflogEnabled(ctx context.Context, runner gitRunner, projectRoot string, addIssue func(code, message string)) (bool, bool) {
	out, code, err := runner.runString(ctx, defaultGitTimeout, projectRoot, true, "config", "--get", "core.logAllRefUpdates")
	if err != nil {
		if code == 1 {
			// In a non-bare working repository, Git enables branch reflogs by default when unset.
			return true, true
		}
		if isContextErr(err) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("git_config_invalid", "Git reflog configuration could not be read")
		}
		return false, false
	}
	if strings.EqualFold(strings.TrimSpace(out), "always") {
		return true, true
	}
	boolOut, _, boolErr := runner.runString(ctx, defaultGitTimeout, projectRoot, true, "config", "--get", "--type=bool", "core.logAllRefUpdates")
	if boolErr != nil {
		if isContextErr(boolErr) {
			addIssue("git_check_timeout", "git repository inspection timed out")
		} else {
			addIssue("git_config_invalid", "Git reflog configuration value is invalid")
		}
		return false, false
	}
	return strings.TrimSpace(boolOut) == "true", true
}

func gitMetadataTargets(commonDir, refFormat string, reflogOn bool) []string {
	prefix := strings.TrimSuffix(store.RequestWorkspaceBranchPrefix, "/")
	targets := []string{filepath.Join(commonDir, "worktrees")}
	if refFormat == "reftable" {
		return append(targets, filepath.Join(commonDir, "reftable"))
	}
	targets = append(targets, filepath.Join(commonDir, "refs", "heads", filepath.FromSlash(prefix)))
	if reflogOn {
		targets = append(targets, filepath.Join(commonDir, "logs", "refs", "heads", filepath.FromSlash(prefix)))
	}
	return targets
}

func verifyGitMetadataTargetsWritable(commonDir string, targets []string) bool {
	if commonDir == "" || len(targets) == 0 {
		return false
	}
	for _, target := range targets {
		if !nearestExistingDirWritable(commonDir, target) {
			return false
		}
	}
	return true
}

func inspectGitMetadataWritable(ctx context.Context, runner gitRunner, projectRoot, commonDir string, addIssue func(code, message string)) ([]string, bool) {
	refFormat, ok := detectGitRefFormat(ctx, runner, projectRoot, addIssue)
	if !ok {
		return nil, false
	}
	reflogOn := false
	if refFormat != "reftable" {
		var cfgOK bool
		reflogOn, cfgOK = branchReflogEnabled(ctx, runner, projectRoot, addIssue)
		if !cfgOK {
			return nil, false
		}
	}
	targets := gitMetadataTargets(commonDir, refFormat, reflogOn)
	if !verifyGitMetadataTargetsWritable(commonDir, targets) {
		addIssue("git_metadata_not_writable", "Git worktree or request branch metadata directory is not writable or traversable")
		return nil, false
	}
	return targets, true
}

func nearestExistingDirWritable(root, target string) bool {
	if !within(root, target) {
		return false
	}
	for cur := target; ; {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return false
			}
			if local.CheckNoSymlinks(cur) != nil {
				return false
			}
			return unix.Access(cur, unix.W_OK|unix.X_OK) == nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if cur == root {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur || !within(root, parent) {
			return false
		}
		cur = parent
	}
}
