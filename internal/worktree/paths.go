package worktree

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func canonicalUUID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil() && u.String() == id
}

// BranchName returns the deterministic local Git branch name for requestID.
func BranchName(requestID string) (string, error) {
	if !canonicalUUID(requestID) {
		return "", fmt.Errorf("%w: canonical request UUID required", ErrInvalidInput)
	}
	return store.RequestWorkspaceBranchPrefix + requestID, nil
}

// WorktreesRoot derives the daemon-managed linked worktree root sibling to
// dataDir without creating it, rejecting symlinks and non-canonical paths.
func WorktreesRoot(dataDir string) (string, error) {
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

func verifyGitDirBackpointer(wtGitDir, worktreePath string) error {
	root, err := os.OpenRoot(wtGitDir)
	if err != nil {
		return fmt.Errorf("%w: cannot open worktree admin directory", ErrWorkspaceReplaced)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open("gitdir")
	if err != nil {
		return fmt.Errorf("%w: missing worktree gitdir backpointer", ErrWorkspaceReplaced)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
		return fmt.Errorf("%w: invalid worktree gitdir backpointer", ErrWorkspaceReplaced)
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(data) > 8192 {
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
		return fmt.Errorf("%w: symlinked worktree gitdir target", ErrWorkspaceReplaced)
	}
	resolved, err := filepath.EvalSymlinks(cleanTarget)
	if err != nil || resolved != filepath.Join(worktreePath, ".git") {
		return fmt.Errorf("%w: worktree gitdir backpointer mismatch", ErrWorkspaceReplaced)
	}
	return nil
}
