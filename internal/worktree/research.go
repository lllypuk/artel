package worktree

import (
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

	"github.com/lllypuk/artel/internal/local"
)

const (
	researchWorktreesDirName = ".research"
	researchCleanupTimeout   = 15 * time.Second
)

var (
	// ErrResearchWorktreeDirty reports that a temporary research checkout has
	// modified, staged, or untracked files after the research turn completed.
	ErrResearchWorktreeDirty = errors.New("research worktree is not clean")

	// ErrResearchHeadChanged reports that a temporary research checkout's HEAD
	// is no longer detached at the pinned commit SHA.
	ErrResearchHeadChanged = errors.New("research worktree HEAD changed or attached")

	// ErrResearchCleanupFailed reports that the temporary research worktree or
	// its Git admin entry could not be safely removed.
	ErrResearchCleanupFailed = errors.New("research worktree cleanup failed")

	// ErrUnsafeGitFilter reports that the repository configures external Git
	// clean/smudge/process filters that could execute arbitrary commands or leak
	// host secrets during checkout or status inspection.
	ErrUnsafeGitFilter = errors.New("repository configures unsafe external Git filters")
)

// ResearchWorktree represents one ephemeral, detached Git worktree pinned to a
// verified commit SHA for a single read-only research turn.
type ResearchWorktree struct {
	ProjectRoot   string
	RepoCommonDir string
	ObjectFormat  string
	BaseRevision  string
	Path          string
	AdminGitDir   string

	reserved    reservedResearchDir
	gitFileDev  string
	gitFileIno  string
	adminMarker string

	mu         sync.Mutex
	cleaned    bool
	cleanupErr error
}

type reservedResearchDir struct {
	path   string
	parent string
	dir    *os.File
	info   os.FileInfo
}

// PrepareResearchWorktree validates projectRoot, optional expectedRepoCommonDir,
// and pinnedSHA, then creates a fresh ephemeral detached worktree under
// <dataDir>.worktrees/.research/<uuid> without creating any Git branch.
// On success the returned worktree owns the open directory descriptor. Its
// caller must end ownership via Cleanup or, if cleanup cannot safely begin,
// AbandonCleanup. Preparation failures release the descriptor before returning.
func (m Manager) PrepareResearchWorktree(
	ctx context.Context,
	projectRoot, expectedRepoCommonDir, pinnedSHA string,
) (*ResearchWorktree, error) {
	if err := validateProjectRootPath(projectRoot); err != nil {
		return nil, err
	}
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return nil, err
	}
	repo, err := inspectRepoIdentityResearchRO(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return nil, err
	}
	if expectedRepoCommonDir != "" {
		if err := local.CheckNoSymlinks(expectedRepoCommonDir); err != nil || repo.commonDir != expectedRepoCommonDir {
			return nil, fmt.Errorf("%w: pinned source repository common-dir mismatch", ErrRepositoryMismatch)
		}
	}
	if !validSHAForFormat(pinnedSHA, repo.objectFormat) {
		return nil, fmt.Errorf("%w: canonical full commit SHA required", ErrInvalidInput)
	}
	commitOK, err := isCommitObjectResearchRO(ctx, defaultGitTimeout, projectRoot, pinnedSHA, repo.objectFormat)
	if err != nil {
		return nil, err
	}
	if !commitOK {
		return nil, fmt.Errorf("%w: pinned research commit unavailable", ErrInvalidRepository)
	}
	if err := rejectUnsafeResearchGitFilters(ctx, projectRoot); err != nil {
		return nil, err
	}
	if err := local.EnsurePrivateDir(worktreesRoot); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	researchParent := filepath.Join(worktreesRoot, researchWorktreesDirName)
	if err := local.CheckNoSymlinks(researchParent); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := local.EnsurePrivateDir(researchParent); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	wtPath := filepath.Join(researchParent, uuid.NewV4().String())
	if err := rejectPathOverlaps(worktreesRoot, wtPath, m.DataDir, projectRoot, repo.commonDir, m.ForbiddenRoots); err != nil {
		return nil, err
	}
	if err := local.CheckNoSymlinks(wtPath); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	// Reserve and pin the empty directory before invoking git worktree add.
	reserved, err := reserveResearchDir(researchParent, wtPath)
	if err != nil {
		return nil, err
	}
	wtGitDir, err := materializeResearchWorktree(ctx, projectRoot, repo.commonDir, pinnedSHA, reserved)
	if err != nil {
		return nil, joinPartialCleanupErr(err, cleanupPartialResearchWorktree(projectRoot, repo.commonDir, reserved))
	}
	return m.finalizeResearchWorktree(ctx, projectRoot, repo, pinnedSHA, reserved, wtGitDir)
}

func materializeResearchWorktree(ctx context.Context, projectRoot, repoCommonDir, pinnedSHA string, reserved reservedResearchDir) (string, error) {
	wtPath := reserved.path
	// Create without checking out files first so worktree identity, geometry,
	// and conditional includeIf filters can all be verified BEFORE materializing.
	if _, _, err := gitRunResearchWrite(ctx, time.Minute, projectRoot,
		"worktree", "add", "--no-checkout", "--detach", "--", wtPath, pinnedSHA); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidRepository, err)
	}
	if err := requireReservedDir(reserved); err != nil {
		return "", err
	}
	wtGitDir, err := verifyDetachedWorktreeInternalGit(ctx, defaultGitTimeout, wtPath, repoCommonDir)
	if err != nil {
		return "", err
	}
	if err := rejectUnsafeResearchGitFilters(ctx, wtPath); err != nil {
		return "", err
	}
	// Pin checkout explicitly to the verified temporary worktree and its admin
	// gitdir so repo-local worktreeConfig cannot redirect checkout to ProjectRoot.
	if _, _, err := gitRunResearchWritePinned(ctx, time.Minute, wtPath, wtGitDir,
		"checkout", "--force", "--detach", pinnedSHA); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidRepository, err)
	}
	return wtGitDir, nil
}

func reserveResearchDir(researchParent, wtPath string) (reservedResearchDir, error) {
	if err := os.Mkdir(wtPath, 0o700); err != nil {
		return reservedResearchDir{}, fmt.Errorf("%w: cannot reserve research worktree directory: %w", ErrWorkspaceCollision, err)
	}
	info, err := os.Lstat(wtPath)
	if err != nil {
		return reservedResearchDir{}, fmt.Errorf("%w: cannot capture reserved worktree identity: %w", ErrUnsafePath, err)
	}
	reserved := reservedResearchDir{path: wtPath, parent: researchParent, info: info}
	// Holding the open directory prevents its inode from being recycled even
	// after unlink. os.OpenFile opens the descriptor close-on-exec.
	// #nosec G304 -- Opens only the reserved directory without following a symlink.
	dir, err := os.OpenFile(wtPath, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return reservedResearchDir{}, joinPartialCleanupErr(
			fmt.Errorf("%w: cannot pin reserved worktree directory: %w", ErrUnsafePath, err),
			removeEmptyReservedResearchDir(reserved),
		)
	}
	opened, err := dir.Stat()
	if err != nil {
		defer func() { _ = dir.Close() }()
		return reservedResearchDir{}, joinPartialCleanupErr(
			fmt.Errorf("%w: cannot stat reserved worktree descriptor: %w", ErrUnsafePath, err),
			removeEmptyReservedResearchDir(reserved),
		)
	}
	if !os.SameFile(info, opened) {
		_ = dir.Close()
		return reservedResearchDir{}, fmt.Errorf("%w: reserved research worktree changed while opening", ErrWorkspaceReplaced)
	}
	reserved.dir = dir
	if err := requireReservedDir(reserved); err != nil {
		_ = dir.Close()
		return reservedResearchDir{}, err
	}
	return reserved, nil
}

// This reservation has not been used by Git. Remove only the original empty
// directory after checking the parent, type and identity again. Rmdir also
// rejects a symlink or nonempty directory if one appears before the syscall.
func removeEmptyReservedResearchDir(reserved reservedResearchDir) error {
	matches, _, err := verifyReservedDirIdentity(reserved)
	if err == nil && matches {
		err = syscall.Rmdir(reserved.path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: cannot remove unused research reservation: %w", ErrResearchCleanupFailed, err)
	}
	return nil
}

func requireReservedDir(reserved reservedResearchDir) error {
	matches, _, err := verifyReservedDirIdentity(reserved)
	if err == nil && !matches {
		return fmt.Errorf("%w: reserved research worktree disappeared", ErrWorkspaceReplaced)
	}
	return err
}

func joinPartialCleanupErr(primary, cleanupErr error) error {
	if cleanupErr == nil {
		return primary
	}
	return errors.Join(primary, cleanupErr)
}

func (m Manager) finalizeResearchWorktree(
	ctx context.Context,
	projectRoot string,
	repo repoIdentity,
	pinnedSHA string,
	reserved reservedResearchDir,
	expectedAdminDir string,
) (*ResearchWorktree, error) {
	wtPath := reserved.path
	if err := requireReservedDir(reserved); err != nil {
		return nil, joinPartialCleanupErr(err, cleanupPartialResearchWorktree(projectRoot, repo.commonDir, reserved))
	}
	wtGitDir, err := verifyDetachedWorktreeInternalGit(ctx, defaultGitTimeout, wtPath, repo.commonDir)
	if err != nil {
		return nil, joinPartialCleanupErr(err, cleanupPartialResearchWorktree(projectRoot, repo.commonDir, reserved))
	}
	if expectedAdminDir != "" && wtGitDir != expectedAdminDir {
		return nil, joinPartialCleanupErr(
			fmt.Errorf("%w: research worktree admin directory changed during checkout", ErrWorkspaceReplaced),
			cleanupPartialResearchWorktree(projectRoot, repo.commonDir, reserved),
		)
	}
	marker, err := createAdminMarker(wtGitDir)
	if err != nil {
		return nil, joinPartialCleanupErr(err, cleanupPartialResearchWorktree(projectRoot, repo.commonDir, reserved))
	}
	gfDev, gfIno, err := statDevIno(filepath.Join(wtPath, ".git"), false)
	if err != nil {
		return nil, joinPartialCleanupErr(err, cleanupPartialResearchWorktree(projectRoot, repo.commonDir, reserved))
	}
	wt := &ResearchWorktree{
		ProjectRoot:   projectRoot,
		RepoCommonDir: repo.commonDir,
		ObjectFormat:  repo.objectFormat,
		BaseRevision:  pinnedSHA,
		Path:          wtPath,
		AdminGitDir:   wtGitDir,
		reserved:      reserved,
		gitFileDev:    gfDev,
		gitFileIno:    gfIno,
		adminMarker:   marker,
	}
	// Once identity is captured, only targeted wt.Cleanup may remove the checkout.
	if err := wt.VerifyClean(ctx); err != nil {
		return nil, joinPartialCleanupErr(err, wt.Cleanup(ctx))
	}
	return wt, nil
}

// VerifyClean independently checks that this ephemeral research worktree retains
// its original filesystem/Git identity, has a detached HEAD at BaseRevision, and
// has an empty `git status --porcelain --untracked-files=all`.
func (w *ResearchWorktree) VerifyClean(ctx context.Context) error {
	if w == nil || w.Path == "" || w.AdminGitDir == "" || w.RepoCommonDir == "" || w.BaseRevision == "" {
		return fmt.Errorf("%w: uninitialized research worktree", ErrInvalidInput)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cleaned {
		return fmt.Errorf("%w: research worktree already cleaned up", ErrWorkspaceLost)
	}
	if err := w.verifyFSAndAdminIdentity(ctx); err != nil {
		return err
	}
	if err := w.verifyDetachedHead(ctx); err != nil {
		return err
	}
	if err := rejectUnsafeResearchGitFilters(ctx, w.Path); err != nil {
		return err
	}
	return w.verifyStatusClean(ctx)
}

func (w *ResearchWorktree) verifyFSAndAdminIdentity(ctx context.Context) error {
	for _, p := range []string{w.Path, filepath.Join(w.Path, ".git"), w.AdminGitDir, w.RepoCommonDir} {
		if err := local.CheckNoSymlinks(p); err != nil {
			return fmt.Errorf("%w: %w", ErrUnsafePath, err)
		}
	}
	info, err := os.Lstat(w.Path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrWorkspaceLost, w.Path)
	}
	if err != nil || !os.SameFile(info, w.reserved.info) {
		return fmt.Errorf("%w: research worktree directory identity changed", ErrWorkspaceReplaced)
	}
	gfDev, gfIno, err := statDevIno(filepath.Join(w.Path, ".git"), false)
	if err != nil || gfDev != w.gitFileDev || gfIno != w.gitFileIno {
		return fmt.Errorf("%w: research worktree .git file identity changed", ErrWorkspaceReplaced)
	}
	if err := validateProjectRootPath(w.ProjectRoot); err != nil {
		return err
	}
	repo, err := inspectRepoIdentityResearchRO(ctx, defaultGitTimeout, w.ProjectRoot)
	if err != nil {
		return err
	}
	if repo.commonDir != w.RepoCommonDir {
		return fmt.Errorf("%w: source repository common-dir changed", ErrRepositoryMismatch)
	}
	wtGitDir, err := verifyDetachedWorktreeInternalGit(ctx, defaultGitTimeout, w.Path, w.RepoCommonDir)
	if err != nil {
		return err
	}
	if wtGitDir != w.AdminGitDir {
		return fmt.Errorf("%w: research worktree admin directory changed", ErrWorkspaceReplaced)
	}
	marker, exists, err := readAdminMarker(w.AdminGitDir)
	if err != nil {
		return err
	}
	if !exists || marker != w.adminMarker {
		return fmt.Errorf("%w: research worktree admin marker mismatch", ErrWorkspaceReplaced)
	}
	return nil
}

func (w *ResearchWorktree) verifyDetachedHead(ctx context.Context) error {
	entries, err := listWorktreesResearchRO(ctx, defaultGitTimeout, w.ProjectRoot)
	if err != nil {
		return err
	}
	matched, err := matchDetachedResearchWorktree(entries, w.Path)
	if err != nil {
		return err
	}
	if !matched.detached || matched.branch != "" {
		return fmt.Errorf("%w: worktree HEAD is attached to %q", ErrResearchHeadChanged, matched.branch)
	}
	if matched.head != w.BaseRevision {
		return fmt.Errorf("%w: registered worktree HEAD %s != %s", ErrResearchHeadChanged, matched.head, w.BaseRevision)
	}
	symRef, symCode, symErr := gitRunResearchRO(ctx, defaultGitTimeout, w.Path, "symbolic-ref", "-q", "HEAD")
	if symErr == nil {
		return fmt.Errorf("%w: HEAD is symbolic ref %q", ErrResearchHeadChanged, strings.TrimSpace(string(symRef)))
	}
	if symCode != 1 || len(symRef) != 0 {
		return gitFailure(symErr, fmt.Errorf("%w: cannot verify detached HEAD", ErrResearchHeadChanged))
	}
	headOut, _, err := gitRunResearchRO(ctx, defaultGitTimeout, w.Path, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil {
		return gitFailure(err, fmt.Errorf("%w: cannot resolve worktree HEAD commit", ErrResearchHeadChanged))
	}
	headSHA := strings.TrimSuffix(string(headOut), "\n")
	if !validSHAForFormat(headSHA, w.ObjectFormat) || headSHA != w.BaseRevision {
		return fmt.Errorf("%w: worktree HEAD %s != pinned %s", ErrResearchHeadChanged, headSHA, w.BaseRevision)
	}
	return nil
}

func (w *ResearchWorktree) verifyStatusClean(ctx context.Context) error {
	out, _, err := gitRunResearchRO(ctx, defaultGitTimeout, w.Path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return gitFailure(err, fmt.Errorf("%w: cannot inspect research worktree status", ErrResearchWorktreeDirty))
	}
	if len(out) != 0 {
		return fmt.Errorf("%w: unexpected working tree or index changes", ErrResearchWorktreeDirty)
	}
	return nil
}

// Cleanup removes ONLY this ephemeral detached worktree and its own admin
// entry, using a detached timeout context so cancellation cannot skip cleanup.
// It refuses to follow symlinks or remove replaced paths and never runs global
// `git worktree prune`.
// The first Cleanup or AbandonCleanup ends ownership and closes the directory
// descriptor even on error. Subsequent calls return the stored result.
func (w *ResearchWorktree) Cleanup(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cleaned {
		return w.cleanupErr
	}
	return w.finishCleanup(w.cleanup(ctx))
}

// AbandonCleanup releases the directory pin when the caller can no longer
// acquire the project lock. It leaves the checkout and Git registration alone.
// Like Cleanup it is terminal. It records cause for subsequent calls to either method.
func (w *ResearchWorktree) AbandonCleanup(cause error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cleaned {
		return w.cleanupErr
	}
	return w.finishCleanup(cause)
}

func (w *ResearchWorktree) finishCleanup(err error) error {
	w.cleaned = true
	w.cleanupErr = err
	if w.reserved.dir != nil {
		_ = w.reserved.dir.Close()
	}
	return err
}

func (w *ResearchWorktree) cleanup(ctx context.Context) error {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), researchCleanupTimeout)
	defer cancel()

	var errs []error
	wtMatches, wtExists, err := w.verifyOwnedCheckoutForCleanup()
	if err != nil {
		errs = append(errs, err)
	}
	adminMatches, _, err := w.verifyOwnedAdminForCleanup()
	if err != nil {
		errs = append(errs, err)
	}
	if wtExists && wtMatches && adminMatches && w.repoMatchesForCleanup(cleanCtx) {
		_, _, _ = gitRunResearchWrite(cleanCtx, 10*time.Second, w.ProjectRoot, "worktree", "remove", "--force", "--", w.Path)
	}
	// Re-verify ownership fresh after git worktree remove; never rely on stale checks.
	if postWTMatches, postWTExists, postErr := w.verifyOwnedCheckoutForCleanup(); postErr != nil {
		errs = append(errs, postErr)
	} else if postWTExists && postWTMatches {
		if err := removeOwnedTree(w.Path); err != nil {
			errs = append(errs, err)
		}
	}
	if postAdminMatches, postAdminExists, postErr := w.verifyOwnedAdminForCleanup(); postErr != nil {
		errs = append(errs, postErr)
	} else if postAdminExists && postAdminMatches {
		if err := removeOwnedTree(w.AdminGitDir); err != nil {
			errs = append(errs, err)
		}
	}
	if err := ensurePathAbsent(w.Path); err != nil {
		errs = append(errs, err)
	}
	if err := ensurePathAbsent(w.AdminGitDir); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrResearchCleanupFailed, errors.Join(errs...))
	}
	return nil
}

func (w *ResearchWorktree) verifyOwnedCheckoutForCleanup() (matches, exists bool, err error) {
	if w.Path == "" {
		return false, false, nil
	}
	if err := local.CheckNoSymlinks(filepath.Dir(w.Path)); err != nil {
		return false, true, fmt.Errorf("%w: unsafe research worktree parent", ErrUnsafePath)
	}
	info, lerr := os.Lstat(w.Path)
	if errors.Is(lerr, os.ErrNotExist) {
		return false, false, nil
	}
	if lerr != nil {
		return false, true, lerr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, true, fmt.Errorf("%w: research worktree path replaced", ErrWorkspaceReplaced)
	}
	if !os.SameFile(info, w.reserved.info) {
		return false, true, fmt.Errorf("%w: research worktree identity mismatch on cleanup", ErrWorkspaceReplaced)
	}
	return true, true, nil
}

func (w *ResearchWorktree) verifyOwnedAdminForCleanup() (matches, exists bool, err error) {
	if w.AdminGitDir == "" || w.RepoCommonDir == "" {
		return false, false, nil
	}
	worktreesAdmin := filepath.Join(w.RepoCommonDir, "worktrees")
	if w.AdminGitDir == worktreesAdmin || !within(worktreesAdmin, w.AdminGitDir) {
		return false, true, fmt.Errorf("%w: research admin dir outside repository worktrees", ErrUnsafePath)
	}
	if err := local.CheckNoSymlinks(filepath.Dir(w.AdminGitDir)); err != nil {
		return false, true, fmt.Errorf("%w: unsafe repository worktrees admin parent", ErrUnsafePath)
	}
	info, lerr := os.Lstat(w.AdminGitDir)
	if errors.Is(lerr, os.ErrNotExist) {
		return false, false, nil
	}
	if lerr != nil {
		return false, true, lerr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, true, fmt.Errorf("%w: research admin dir replaced", ErrWorkspaceReplaced)
	}
	marker, found, merr := readAdminMarker(w.AdminGitDir)
	if merr != nil || !found || marker != w.adminMarker {
		return false, true, fmt.Errorf("%w: research admin marker mismatch on cleanup", ErrWorkspaceReplaced)
	}
	return true, true, nil
}

func (w *ResearchWorktree) repoMatchesForCleanup(ctx context.Context) bool {
	if validateProjectRootPath(w.ProjectRoot) != nil {
		return false
	}
	repo, err := inspectRepoIdentityResearchRO(ctx, defaultGitTimeout, w.ProjectRoot)
	return err == nil && repo.commonDir == w.RepoCommonDir
}

func removeOwnedTree(path string) error {
	if path == "" {
		return nil
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return os.RemoveAll(path)
}

func ensurePathAbsent(path string) error {
	if path == "" {
		return nil
	}
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("path still exists after cleanup: %s", filepath.Base(path))
}

func isOwnedNonSymlinkDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(st.Uid) == int64(os.Getuid())
}

func verifyReservedDirIdentity(reserved reservedResearchDir) (matches, exists bool, err error) {
	if reserved.path == "" || reserved.parent == "" || filepath.Dir(reserved.path) != reserved.parent {
		return false, true, fmt.Errorf("%w: invalid reserved research worktree path", ErrUnsafePath)
	}
	if err := local.CheckNoSymlinks(reserved.parent); err != nil {
		return false, true, fmt.Errorf("%w: unsafe research worktree parent", ErrUnsafePath)
	}
	info, lerr := os.Lstat(reserved.path)
	if errors.Is(lerr, os.ErrNotExist) {
		return false, false, nil
	}
	if lerr != nil {
		return false, true, lerr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, true, fmt.Errorf("%w: reserved research worktree path replaced", ErrWorkspaceReplaced)
	}
	if !os.SameFile(info, reserved.info) {
		return false, true, fmt.Errorf("%w: reserved research worktree identity mismatch", ErrWorkspaceReplaced)
	}
	return true, true, nil
}

// A cancelled worktree add can leave a locked registration before HEAD
// exists. Read the two Git links directly, without repository discovery.
func readResearchLink(dir, name string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 8192 {
		return "", fmt.Errorf("%w: invalid worktree link", ErrWorkspaceReplaced)
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", fmt.Errorf("%w: worktree link changed", ErrWorkspaceReplaced)
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(data) > 8192 {
		return "", fmt.Errorf("%w: unreadable worktree link", ErrWorkspaceReplaced)
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"), nil
}

func verifyGitDirBackpointerTarget(wtGitDir, wtPath string) error {
	target, err := readResearchLink(wtGitDir, "gitdir")
	want := filepath.Join(wtPath, ".git")
	relative, relErr := filepath.Rel(wtGitDir, want)
	if err != nil || (target != want && (relErr != nil || target != relative)) {
		return fmt.Errorf("%w: worktree gitdir backpointer mismatch", ErrWorkspaceReplaced)
	}
	return nil
}

// Git names the registration after the reserved UUID, adding a numeric
// suffix on collision. Without a checkout .git file, a name is only a hint:
// a matching backpointer is still mandatory before removing anything.
func partialAdminCandidate(wtPath, parent string) (string, error) {
	link, err := readResearchLink(wtPath, ".git")
	if err == nil {
		target, ok := strings.CutPrefix(link, "gitdir: ")
		if !ok || target == "" {
			return "", fmt.Errorf("%w: invalid research gitfile", ErrWorkspaceReplaced)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(wtPath, target)
		}
		return target, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var candidate string
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), filepath.Base(wtPath))
		if !ok || strings.Trim(suffix, "0123456789") != "" {
			continue
		}
		dir := filepath.Join(parent, entry.Name())
		if !entry.IsDir() || verifyGitDirBackpointerTarget(dir, wtPath) != nil || candidate != "" {
			return "", fmt.Errorf("%w: unverified partial registration", ErrWorkspaceReplaced)
		}
		candidate = dir
	}
	return candidate, nil
}

func resolveVerifiedPartialAdmin(wtPath, repoCommonDir string) (adminDir, dev, ino string, err error) {
	parent := filepath.Join(repoCommonDir, "worktrees")
	if err := local.CheckNoSymlinks(parent); err != nil {
		return "", "", "", err
	}
	dir, err := partialAdminCandidate(wtPath, parent)
	if err != nil || dir == "" {
		return "", "", "", err
	}
	if filepath.Dir(dir) != parent || local.CheckNoSymlinks(dir) != nil || !isOwnedNonSymlinkDir(dir) {
		return "", "", "", fmt.Errorf("%w: unsafe partial registration", ErrWorkspaceReplaced)
	}
	d, i, err := statDevIno(dir, true)
	if err != nil {
		return "", "", "", err
	}
	if err := verifyGitDirBackpointerTarget(dir, wtPath); err != nil {
		return "", "", "", err
	}
	return dir, d, i, nil
}

func cleanupPartialResearchWorktree(projectRoot, repoCommonDir string, reserved reservedResearchDir) error {
	defer func() { _ = reserved.dir.Close() }()
	cleanCtx, cancel := context.WithTimeout(context.Background(), researchCleanupTimeout)
	defer cancel()

	wtMatches, wtExists, wtErr := verifyReservedDirIdentity(reserved)
	if wtErr != nil {
		return fmt.Errorf("%w: %w", ErrResearchCleanupFailed, wtErr)
	}
	if !wtExists || !wtMatches {
		return nil
	}

	wtGitDir, adminDev, adminIno, err := resolveVerifiedPartialAdmin(reserved.path, repoCommonDir)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrResearchCleanupFailed, err)
	}
	if wtGitDir != "" {
		_, _, _ = gitRunResearchWrite(cleanCtx, 10*time.Second, projectRoot, "worktree", "remove", "--force", "--", reserved.path)
	}

	var errs []error
	// Re-verify reserved checkout identity fresh after git worktree remove.
	postMatches, postExists, postErr := verifyReservedDirIdentity(reserved)
	if postErr != nil {
		errs = append(errs, postErr)
	} else if postExists && postMatches {
		if err := os.RemoveAll(reserved.path); err != nil {
			errs = append(errs, err)
		}
	}

	if wtGitDir != "" {
		if err := removeVerifiedPartialAdmin(wtGitDir, repoCommonDir, reserved.path, adminDev, adminIno); err != nil {
			errs = append(errs, err)
		}
	}
	if err := ensurePathAbsent(reserved.path); err != nil {
		errs = append(errs, err)
	}
	if wtGitDir != "" {
		if err := ensurePathAbsent(wtGitDir); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrResearchCleanupFailed, errors.Join(errs...))
	}
	return nil
}

func removeVerifiedPartialAdmin(wtGitDir, repoCommonDir, wtPath, wantDev, wantIno string) error {
	worktreesAdmin := filepath.Join(repoCommonDir, "worktrees")
	if wtGitDir == worktreesAdmin || !within(worktreesAdmin, wtGitDir) {
		return fmt.Errorf("%w: partial admin dir outside repository worktrees", ErrUnsafePath)
	}
	if err := local.CheckNoSymlinks(filepath.Dir(wtGitDir)); err != nil {
		return fmt.Errorf("%w: unsafe partial admin parent", ErrUnsafePath)
	}
	info, err := os.Lstat(wtGitDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: partial admin dir replaced", ErrWorkspaceReplaced)
	}
	dev, ino, serr := statDevIno(wtGitDir, true)
	if serr != nil || dev != wantDev || ino != wantIno {
		return fmt.Errorf("%w: partial admin dir identity mismatch", ErrWorkspaceReplaced)
	}
	if err := verifyGitDirBackpointerTarget(wtGitDir, wtPath); err != nil {
		return err
	}
	return os.RemoveAll(wtGitDir)
}

func rejectUnsafeResearchGitFilters(ctx context.Context, dir string) error {
	out, _, err := gitRunResearchRO(ctx, defaultGitTimeout, dir, "config", "--list", "-z")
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

func gitRunResearchWrite(ctx context.Context, timeout time.Duration, dir string, args ...string) ([]byte, int, error) {
	return gitRunResearchWriteCmd(ctx, timeout, dir, "", "", args...)
}

func gitRunResearchWritePinned(ctx context.Context, timeout time.Duration, workTreeDir, gitDir string, args ...string) ([]byte, int, error) {
	return gitRunResearchWriteCmd(ctx, timeout, workTreeDir, workTreeDir, gitDir, args...)
}

func gitRunResearchWriteCmd(ctx context.Context, timeout time.Duration, dir, pinnedWorkTree, pinnedGitDir string, args ...string) ([]byte, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fullArgs := make([]string, 0, len(args)+8)
	if pinnedGitDir != "" {
		fullArgs = append(fullArgs, "--git-dir="+pinnedGitDir)
	}
	if pinnedWorkTree != "" {
		fullArgs = append(fullArgs, "--work-tree="+pinnedWorkTree)
	}
	fullArgs = append(fullArgs,
		"-c", "core.hooksPath="+os.DevNull,
		"-c", "core.fsmonitor=false",
		"-c", "commit.gpgsign=false",
	)
	fullArgs = append(fullArgs, args...)
	cmd := gitCommand(runCtx, dir, false, fullArgs...)
	cmd.Env = researchGitEnv(false)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if cmd.Process != nil {
		_ = cmd.Cancel()
	}
	if err == nil {
		return out.Bytes(), 0, nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil, -1, fmt.Errorf("git %s output wait failed: %w", args[0], err)
	}
	if runCtx.Err() != nil {
		return nil, -1, runCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return out.Bytes(), exitErr.ExitCode(), fmt.Errorf("git %s failed: %w", args[0], exitErr)
	}
	return out.Bytes(), -1, fmt.Errorf("git %s failed: %w", args[0], err)
}

func isCommitObjectResearchRO(ctx context.Context, timeout time.Duration, repoDir, sha, objectFormat string) (bool, error) {
	if !validSHAForFormat(sha, objectFormat) {
		return false, nil
	}
	kind, code, err := gitRunResearchROString(ctx, timeout, repoDir, "cat-file", "-t", sha)
	if err != nil {
		if code > 0 {
			return false, nil
		}
		return false, err
	}
	return kind == "commit", nil
}

func verifyDetachedWorktreeInternalGit(ctx context.Context, timeout time.Duration, wtPath, repoCommonDir string) (string, error) {
	dotGitInfo, err := os.Lstat(filepath.Join(wtPath, ".git"))
	if err != nil || !dotGitInfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: detached worktree .git file missing or invalid", ErrWorkspaceReplaced)
	}
	topLevel, _, err := gitRunResearchRO(ctx, timeout, wtPath, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: detached worktree toplevel invalid", ErrWorkspaceReplaced))
	}
	topStr := strings.TrimSuffix(string(topLevel), "\n")
	if err := local.CheckNoSymlinks(topStr); err != nil {
		return "", fmt.Errorf("%w: detached worktree toplevel unsafe", ErrWorkspaceReplaced)
	}
	if resolved, e := filepath.EvalSymlinks(topStr); e != nil || resolved != wtPath {
		return "", fmt.Errorf("%w: detached worktree toplevel mismatch", ErrWorkspaceReplaced)
	}
	commonOut, _, err := gitRunResearchRO(ctx, timeout, wtPath, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: detached worktree common-dir invalid", ErrWorkspaceReplaced))
	}
	commonStr := strings.TrimSuffix(string(commonOut), "\n")
	if err := local.CheckNoSymlinks(commonStr); err != nil {
		return "", fmt.Errorf("%w: detached worktree common-dir unsafe", ErrWorkspaceReplaced)
	}
	if resolved, e := filepath.EvalSymlinks(commonStr); e != nil || resolved != repoCommonDir {
		return "", fmt.Errorf("%w: detached worktree belongs to different repository", ErrWorkspaceReplaced)
	}
	gitDirOut, _, err := gitRunResearchRO(ctx, timeout, wtPath, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: detached worktree git-dir invalid", ErrWorkspaceReplaced))
	}
	wtGitDir := strings.TrimSuffix(string(gitDirOut), "\n")
	if err := local.CheckNoSymlinks(wtGitDir); err != nil {
		return "", fmt.Errorf("%w: detached worktree git-dir unsafe", ErrWorkspaceReplaced)
	}
	resolvedGitDir, err := filepath.EvalSymlinks(wtGitDir)
	worktreesAdmin := filepath.Join(repoCommonDir, "worktrees")
	if err != nil || resolvedGitDir != wtGitDir || wtGitDir == worktreesAdmin || !within(worktreesAdmin, wtGitDir) {
		return "", fmt.Errorf("%w: detached worktree git-dir outside repository worktrees admin", ErrWorkspaceReplaced)
	}
	if err := verifyGitDirBackpointer(wtGitDir, wtPath); err != nil {
		return "", err
	}
	return wtGitDir, nil
}

func matchDetachedResearchWorktree(entries []worktreeEntry, wtPath string) (*worktreeEntry, error) {
	var matched *worktreeEntry
	for i := range entries {
		if matchWorktreePath(entries[i].path, wtPath) {
			matched = &entries[i]
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("%w: research worktree not registered with repository", ErrWorkspaceReplaced)
	}
	if matched.index == 0 || matched.bare {
		return nil, fmt.Errorf("%w: research worktree cannot reference main or bare repository", ErrWorkspaceReplaced)
	}
	if matched.prunable {
		if _, err := os.Lstat(wtPath); errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: research worktree directory missing", ErrWorkspaceLost)
		}
		return nil, fmt.Errorf("%w: research worktree directory replaced", ErrWorkspaceReplaced)
	}
	if matched.locked {
		return nil, fmt.Errorf("%w: research worktree is locked", ErrWorkspaceAmbiguous)
	}
	if filepath.Clean(matched.path) != wtPath {
		return nil, fmt.Errorf("%w: research worktree registered path mismatch", ErrWorkspaceReplaced)
	}
	return matched, nil
}

func gitRunResearchROString(ctx context.Context, timeout time.Duration, dir string, args ...string) (string, int, error) {
	out, code, err := gitRunResearchRO(ctx, timeout, dir, args...)
	return strings.TrimSuffix(string(out), "\n"), code, err
}

func inspectRepoIdentityResearchRO(ctx context.Context, timeout time.Duration, projectRoot string) (repoIdentity, error) {
	isBare, _, err := gitRunResearchROString(ctx, timeout, projectRoot, "rev-parse", "--is-bare-repository")
	if err != nil || isBare != "false" {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: non-bare Git worktree required", ErrInvalidRepository))
	}
	topLevel, _, err := gitRunResearchROString(ctx, timeout, projectRoot, "rev-parse", "--path-format=absolute", "--show-toplevel")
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
	objectFormat, _, err := gitRunResearchROString(ctx, timeout, projectRoot, "rev-parse", "--show-object-format=storage")
	if err != nil || (objectFormat != "sha1" && objectFormat != "sha256") {
		return repoIdentity{}, gitFailure(err, fmt.Errorf("%w: unsupported repository object format", ErrInvalidRepository))
	}
	commonDir, _, err := gitRunResearchROString(ctx, timeout, projectRoot, "rev-parse", "--path-format=absolute", "--git-common-dir")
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

func listWorktreesResearchRO(ctx context.Context, timeout time.Duration, repoDir string) ([]worktreeEntry, error) {
	out, _, err := gitRunResearchRO(ctx, timeout, repoDir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, gitFailure(err, fmt.Errorf("%w: cannot list git worktrees", ErrInvalidRepository))
	}
	return parseWorktreesPorcelainZ(out)
}

// gitRunResearchRO executes a read-only Git query with hooks, global/system
// config, optional locks, and fsmonitor disabled. Unlike ordinary gitRun,
// exec.ErrWaitDelay is treated as a hard failure because stdout may be
// truncated or incomplete.
func gitRunResearchRO(ctx context.Context, timeout time.Duration, dir string, args ...string) ([]byte, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fullArgs := append([]string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.fsmonitor=false",
	}, args...)
	cmd := gitCommand(runCtx, dir, true, fullArgs...)
	cmd.Env = researchGitEnv(true)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if cmd.Process != nil && errors.Is(err, exec.ErrWaitDelay) {
		_ = cmd.Cancel()
	}
	if err == nil {
		return stdout.Bytes(), 0, nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil, -1, fmt.Errorf("git %s output wait failed: %w", args[0], err)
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

// researchGitEnv strips all inherited GIT_* variables (including GIT_CONFIG,
// which would otherwise redirect `git config --list` away from repository-local
// filters) so filter inspection, checkout, verification, and cleanup share one
// consistent sanitized Git environment.
func researchGitEnv(readOnly bool) []string {
	env := make([]string, 0, len(os.Environ())+8)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "GIT_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
	)
	if readOnly {
		env = append(env, "GIT_OPTIONAL_LOCKS=0")
	}
	return env
}
