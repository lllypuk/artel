package worktree

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"uuid"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const adminMarkerFile = "artel-workspace-id"

func canonicalUUID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil() && u.String() == id
}

// branchName returns the deterministic local Git branch name for requestID.
func branchName(requestID string) (string, error) {
	if !canonicalUUID(requestID) {
		return "", fmt.Errorf("%w: canonical request UUID required", ErrInvalidInput)
	}
	return store.RequestWorkspaceBranchPrefix + requestID, nil
}

// worktreesRootPath derives the daemon-managed linked worktree root sibling to
// dataDir without creating it, rejecting symlinks and non-canonical paths.
func worktreesRootPath(dataDir string) (string, error) {
	if dataDir == "" || !filepath.IsAbs(dataDir) || filepath.Clean(dataDir) != dataDir || filepath.Dir(dataDir) == dataDir {
		return "", fmt.Errorf("%w: data directory must be a non-root canonical absolute path", ErrUnsafePath)
	}
	if err := local.CheckNoSymlinks(dataDir); err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	info, err := os.Lstat(dataDir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: data directory unavailable", ErrUnsafePath)
	}
	resolved, err := filepath.EvalSymlinks(dataDir)
	if err != nil || resolved != dataDir {
		return "", fmt.Errorf("%w: data directory must be canonical", ErrUnsafePath)
	}
	root := dataDir + ".worktrees"
	if err := local.CheckNoSymlinks(root); err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	return root, nil
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func pathsOverlap(a, b string) bool {
	return within(a, b) || within(b, a)
}

func rejectPathOverlaps(worktreesRoot, worktreePath, dataDir, projectRoot, repoCommonDir string, forbiddenRoots []string) error {
	if pathsOverlap(projectRoot, dataDir) {
		return fmt.Errorf("%w: project root overlaps daemon data directory", ErrUnsafePath)
	}
	targets := []string{worktreesRoot, worktreePath}
	disallowed := []string{dataDir, projectRoot}
	if repoCommonDir != "" {
		disallowed = append(disallowed, repoCommonDir)
	}
	for _, target := range targets {
		for _, other := range disallowed {
			if pathsOverlap(target, other) {
				return fmt.Errorf("%w: request worktree overlaps daemon or repository path", ErrUnsafePath)
			}
		}
	}
	for _, forbidden := range forbiddenRoots {
		if forbidden == "" {
			continue
		}
		if !filepath.IsAbs(forbidden) || filepath.Clean(forbidden) != forbidden {
			return fmt.Errorf("%w: forbidden root must be an absolute clean path", ErrUnsafePath)
		}
		if overlapsAny(targets, forbidden) {
			return fmt.Errorf("%w: request worktree overlaps protected path", ErrUnsafePath)
		}
		if resolved, err := filepath.EvalSymlinks(forbidden); err == nil && resolved != forbidden && overlapsAny(targets, resolved) {
			return fmt.Errorf("%w: request worktree overlaps resolved protected path", ErrUnsafePath)
		}
	}
	return nil
}

func overlapsAny(targets []string, path string) bool {
	for _, target := range targets {
		if pathsOverlap(target, path) {
			return true
		}
	}
	return false
}

func validateProjectRootPath(projectRoot string) error {
	if projectRoot == "" || !filepath.IsAbs(projectRoot) || filepath.Clean(projectRoot) != projectRoot {
		return fmt.Errorf("%w: project root must be an absolute clean path", ErrUnsafePath)
	}
	if err := local.CheckNoSymlinks(projectRoot); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	info, err := os.Lstat(projectRoot)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%w: project root unavailable", ErrInvalidRepository)
	}
	resolved, err := filepath.EvalSymlinks(projectRoot)
	if err != nil || resolved != projectRoot {
		return fmt.Errorf("%w: project root must be canonical", ErrUnsafePath)
	}
	return nil
}

func inspectTargetWorktreePath(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: cannot inspect worktree path", ErrWorkspaceCollision)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: worktree path must not be a symlink", ErrUnsafePath)
	}
	return true, nil
}

func wrapWorkspaceReplacedOrOperational(err error, msg string) error {
	if isOperationalOSError(err) {
		return err
	}
	return fmt.Errorf("%w: %s", ErrWorkspaceReplaced, msg)
}

func verifyGitDirBackpointer(wtGitDir, worktreePath string) error {
	root, err := os.OpenRoot(wtGitDir)
	if err != nil {
		return wrapWorkspaceReplacedOrOperational(err, "cannot open worktree admin directory")
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open("gitdir")
	if err != nil {
		return wrapWorkspaceReplacedOrOperational(err, "missing worktree gitdir backpointer")
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return wrapWorkspaceReplacedOrOperational(err, "invalid worktree gitdir backpointer")
	}
	if !info.Mode().IsRegular() || info.Size() > 8192 {
		return fmt.Errorf("%w: invalid worktree gitdir backpointer", ErrWorkspaceReplaced)
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil {
		return wrapWorkspaceReplacedOrOperational(err, "unreadable worktree gitdir backpointer")
	}
	if len(data) > 8192 {
		return fmt.Errorf("%w: unreadable worktree gitdir backpointer", ErrWorkspaceReplaced)
	}
	target := strings.TrimSuffix(string(data), "\n")
	target = strings.TrimSuffix(target, "\r")
	if target == "" || strings.ContainsRune(target, 0) {
		return fmt.Errorf("%w: invalid worktree gitdir target", ErrWorkspaceReplaced)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(wtGitDir, target)
	}
	cleanTarget := filepath.Clean(target)
	if err := local.CheckNoSymlinks(cleanTarget); err != nil {
		return wrapWorkspaceReplacedOrOperational(err, "symlinked worktree gitdir target")
	}
	resolved, err := filepath.EvalSymlinks(cleanTarget)
	if err != nil {
		return wrapWorkspaceReplacedOrOperational(err, "worktree gitdir backpointer mismatch")
	}
	if resolved != filepath.Join(worktreePath, ".git") {
		return fmt.Errorf("%w: worktree gitdir backpointer mismatch", ErrWorkspaceReplaced)
	}
	return nil
}

func statDevIno(path string, wantDir bool) (string, string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || info.IsDir() != wantDir || (!wantDir && !info.Mode().IsRegular()) {
		return "", "", fmt.Errorf("%w: unexpected checkout entry type at %s", ErrWorkspaceReplaced, path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", "", fmt.Errorf("%w: checkout stat unavailable for %s", ErrWorkspaceReplaced, path)
	}
	return strconv.FormatUint(stat.Dev, 10), strconv.FormatUint(stat.Ino, 10), nil
}

func captureCheckoutIdentity(worktreePath, wtGitDir, marker string) (store.RequestWorkspaceIdentity, error) {
	wtDev, wtIno, err := statDevIno(worktreePath, true)
	if err != nil {
		return store.RequestWorkspaceIdentity{}, err
	}
	gfDev, gfIno, err := statDevIno(filepath.Join(worktreePath, ".git"), false)
	if err != nil {
		return store.RequestWorkspaceIdentity{}, err
	}
	return store.RequestWorkspaceIdentity{
		WorktreeDev: wtDev,
		WorktreeIno: wtIno,
		GitFileDev:  gfDev,
		GitFileIno:  gfIno,
		AdminGitDir: wtGitDir,
		AdminMarker: marker,
	}, nil
}

func validUint64Decimal(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && strconv.FormatUint(n, 10) == s
}

func validateReadyIdentityFields(id store.RequestWorkspaceIdentity) error {
	if !validUint64Decimal(id.WorktreeDev) || !validUint64Decimal(id.WorktreeIno) ||
		!validUint64Decimal(id.GitFileDev) || !validUint64Decimal(id.GitFileIno) {
		return fmt.Errorf("%w: invalid ready checkout device or inode", ErrWorkspaceReplaced)
	}
	if id.AdminGitDir == "" || !filepath.IsAbs(id.AdminGitDir) || filepath.Clean(id.AdminGitDir) != id.AdminGitDir {
		return fmt.Errorf("%w: invalid ready checkout admin directory", ErrWorkspaceReplaced)
	}
	if !canonicalUUID(id.AdminMarker) {
		return fmt.Errorf("%w: invalid ready checkout admin marker", ErrWorkspaceReplaced)
	}
	return nil
}

func verifyCheckoutFSIdentity(binding store.RequestWorkspace) error {
	if err := validateReadyIdentityFields(binding.Identity); err != nil {
		return err
	}
	wtDev, wtIno, err := statDevIno(binding.WorktreePath, true)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrWorkspaceLost, binding.WorktreePath)
	}
	if err != nil {
		if isOperationalOSError(err) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrWorkspaceReplaced, err)
	}
	if wtDev != binding.Identity.WorktreeDev || wtIno != binding.Identity.WorktreeIno {
		return fmt.Errorf("%w: worktree directory identity changed", ErrWorkspaceReplaced)
	}
	gfDev, gfIno, err := statDevIno(filepath.Join(binding.WorktreePath, ".git"), false)
	if err != nil {
		if isOperationalOSError(err) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrWorkspaceReplaced, err)
	}
	if gfDev != binding.Identity.GitFileDev || gfIno != binding.Identity.GitFileIno {
		return fmt.Errorf("%w: worktree .git file identity changed", ErrWorkspaceReplaced)
	}
	return nil
}

func validMarkerInfo(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(stat.Uid) == int64(os.Getuid()) && info.Mode().IsRegular() &&
		info.Mode().Perm() == 0o600 && info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0 &&
		info.Size() == 37
}

func readAdminMarker(wtGitDir string) (string, bool, error) {
	root, err := os.OpenRoot(wtGitDir)
	if err != nil {
		return "", false, wrapWorkspaceReplacedOrOperational(err, "cannot open worktree admin directory")
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(adminMarkerFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", true, wrapWorkspaceReplacedOrOperational(err, "invalid worktree admin marker metadata")
	}
	if !validMarkerInfo(info) {
		return "", true, fmt.Errorf("%w: invalid worktree admin marker metadata", ErrWorkspaceReplaced)
	}
	f, err := root.OpenFile(adminMarkerFile, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", true, wrapWorkspaceReplacedOrOperational(err, "cannot open worktree admin marker")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 38))
	if err != nil {
		return "", true, wrapWorkspaceReplacedOrOperational(err, "invalid worktree admin marker contents")
	}
	if len(data) != 37 || data[36] != '\n' {
		return "", true, fmt.Errorf("%w: invalid worktree admin marker contents", ErrWorkspaceReplaced)
	}
	marker := string(data[:36])
	if !canonicalUUID(marker) {
		return "", true, fmt.Errorf("%w: malformed worktree admin marker UUID", ErrWorkspaceReplaced)
	}
	return marker, true, nil
}

func writeAdminMarker(wtGitDir, marker string) error {
	root, err := os.OpenRoot(wtGitDir)
	if err != nil {
		return fmt.Errorf("%w: cannot open worktree admin directory", ErrWorkspaceReplaced)
	}
	defer func() { _ = root.Close() }()
	tmp := ".artel-marker-" + uuid.NewV4().String()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("%w: cannot create worktree admin marker", ErrWorkspaceReplaced)
	}
	defer func() { _ = root.Remove(tmp) }()
	if _, err = f.WriteString(marker + "\n"); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return fmt.Errorf("%w: cannot write worktree admin marker", ErrWorkspaceReplaced)
	}
	if err := root.Link(tmp, adminMarkerFile); err != nil {
		return fmt.Errorf("%w: cannot publish worktree admin marker", ErrWorkspaceReplaced)
	}
	dir, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("%w: cannot open worktree admin directory for sync", ErrWorkspaceReplaced)
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("%w: cannot sync worktree admin directory", ErrWorkspaceReplaced)
	}
	return nil
}

func createAdminMarker(wtGitDir string) (string, error) {
	marker := uuid.NewV4().String()
	if err := writeAdminMarker(wtGitDir, marker); err != nil {
		return "", err
	}
	return marker, nil
}
