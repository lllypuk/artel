package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

// CollectRepositoryBoundaryRoots returns the canonical project root, optional
// workdir, Git common directory, main checkout, and all linked worktree roots
// (including resolved symlink targets) using the trusted local Git binary.
func CollectRepositoryBoundaryRoots(ctx context.Context, projectRoot, workdir, commonDir string) ([]string, error) {
	return collectRepositoryBoundaryRoots(ctx, projectRoot, workdir, commonDir)
}

// RepositoryBoundaryRoots returns deduplicated canonical and resolved roots
// for projectRoot, repoCommonDir (plus its parent checkout when named .git),
// and extraRoots without invoking Git.
func RepositoryBoundaryRoots(projectRoot, repoCommonDir string, extraRoots ...string) []string {
	return repositoryBoundaryRoots(projectRoot, repoCommonDir, extraRoots...)
}

// PathOverlapsAnyRoot reports whether target, its resolved path, any
// intermediate symlink hop, or a separate .git checkout pointer enters or
// overlaps any root in roots.
func PathOverlapsAnyRoot(target string, roots []string) bool {
	return pathOverlapsAnyRoot(target, roots)
}

func repositoryBoundaryRoots(projectRoot, repoCommonDir string, extraRoots ...string) []string {
	roots := make([]string, 0, len(extraRoots)*2+6)
	appendRootWithResolved := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		roots = append(roots, clean)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" && resolved != "/" {
			roots = append(roots, filepath.Clean(resolved))
		}
	}
	appendCommonDir := func(commonDir string) {
		if commonDir == "" {
			return
		}
		clean := filepath.Clean(commonDir)
		roots = append(roots, clean)
		if filepath.Base(clean) == ".git" {
			if parent := filepath.Dir(clean); parent != "" && parent != "/" {
				roots = append(roots, parent)
			}
		}
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" && resolved != "/" {
			resClean := filepath.Clean(resolved)
			roots = append(roots, resClean)
			if filepath.Base(resClean) == ".git" {
				if parent := filepath.Dir(resClean); parent != "" && parent != "/" {
					roots = append(roots, parent)
				}
			}
		}
	}
	appendRootWithResolved(projectRoot)
	appendCommonDir(repoCommonDir)
	for _, r := range extraRoots {
		appendRootWithResolved(r)
	}
	return deduplicateCleanPaths(roots)
}

// pathOverlapsAnyRoot checks whether target, its resolved path, or any
// intermediate symlink hop enters or overlaps any root in roots. For missing
// trailing components it checks the joined unresolved tail against roots; on
// unexpected filesystem errors or symlink loops it fails closed.
func pathOverlapsAnyRoot(target string, roots []string) bool {
	return pathOverlapsRoots(target, roots, true)
}
func pathOverlapsRoots(target string, roots []string, checkPointers bool) bool {
	if target == "" || len(roots) == 0 {
		return false
	}
	clean := filepath.Clean(target)
	if overlapsAnyPath(clean, roots) {
		return true
	}
	if !filepath.IsAbs(clean) || clean == "/" {
		return overlapsAnyPath(clean, roots)
	}
	resolved, hit := walkPathAgainstRoots(clean, roots, checkPointers)
	if hit {
		return true
	}
	return overlapsAnyPath(resolved, roots)
}

func walkPathAgainstRoots(clean string, roots []string, checkPointers bool) (string, bool) {
	resolved := "/"
	remaining := splitRawPathComponents(clean)
	linksFollowed := 0

	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]
		if part == "." {
			continue
		}
		if part == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		if pathWithinAnyRoot(roots, next) {
			return next, true
		}
		info, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
				tail := append([]string{next}, remaining...)
				return filepath.Join(tail...), false
			}
			return next, true
		}
		if checkPointers && info.IsDir() && local.CheckoutAt(next, roots) {
			return next, true
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = next
			continue
		}
		linksFollowed++
		if linksFollowed > maxExecutableSymlinkDepth {
			return next, true
		}
		linkTarget, err := os.Readlink(next)
		if err != nil || linkTarget == "" {
			return next, true
		}
		if strings.HasPrefix(linkTarget, "/") {
			resolved = "/"
		}
		remaining = append(splitRawPathComponents(linkTarget), remaining...)
	}
	return resolved, false
}

func daemonProtectedPaths(paths local.Paths, instance, worktreesRoot string) []string {
	if worktreesRoot == "" && paths.DataDir != "" {
		worktreesRoot = filepath.Clean(paths.DataDir) + ".worktrees"
	}
	var grants string
	if paths.DataDir != "" && instance != "" {
		grants = GrantDirectory(paths.DataDir, instance)
	}
	var reviews string
	if paths.DataDir != "" {
		reviews = ReviewsRoot(paths.DataDir)
	}
	return deduplicateCleanPaths(nonEmptyPaths(paths.DataDir, paths.TokenFile, worktreesRoot, reviews, grants))
}

func verifyRoleHomeAgainstRoots(home, dataDir, tokenFile, worktreesRoot string, repoRoots []string, issues *[]ReadinessIssue) bool {
	homeOK := true
	if homeCode, homeMsg := checkCanonicalDir(home, "home"); homeCode != "" {
		homeOK = false
		appendUniqueIssue(issues, homeCode, homeMsg)
	}
	if pathOverlapsAnyRoot(home, nonEmptyPaths(dataDir, tokenFile, worktreesRoot)) {
		homeOK = false
		appendUniqueIssue(issues, "home_overlaps_daemon_state", "profile HOME overlaps daemon data, credential, or worktrees state")
	}
	if pathOverlapsAnyRoot(home, repoRoots) {
		homeOK = false
		appendUniqueIssue(issues, "home_overlaps_project_root", "profile HOME overlaps registered project repository or Git common directory")
	}
	return homeOK
}

func daemonStatePathsExcludingWorktrees(paths local.Paths, instance string) []string {
	var grants string
	if paths.DataDir != "" && instance != "" {
		grants = GrantDirectory(paths.DataDir, instance)
	}
	var reviews string
	if paths.DataDir != "" {
		reviews = ReviewsRoot(paths.DataDir)
	}
	return deduplicateCleanPaths(nonEmptyPaths(paths.DataDir, paths.TokenFile, reviews, grants))
}

func verifyPlanningSkillPathAgainstRoots(skill *acp.PlanningSkill, paths local.Paths, instance, worktreesRoot string, repoRoots []string, checkDaemonState bool, issues *[]ReadinessIssue) bool {
	if skill == nil || skill.File == "" {
		return true
	}
	if pathOverlapsAnyRoot(skill.File, repoRoots) {
		appendUniqueIssue(issues, "planning_skill_path_overlap", "configured planning skill file overlaps registered project repository or worktree")
		return false
	}
	if checkDaemonState && pathOverlapsAnyRoot(skill.File, daemonProtectedPaths(paths, instance, worktreesRoot)) {
		appendUniqueIssue(issues, "planning_skill_path_overlap", "configured planning skill file overlaps daemon state")
		return false
	}
	return true
}

func verifyReviewPathsWithRoots(
	paths local.Paths,
	projectRoot, repoCommonDir, worktreesRoot, reviewsRoot string,
	cfg *acp.ReviewConfig,
	repoRoots []string,
) ReviewReadinessCheck {
	out := ReviewReadinessCheck{
		Required: true,
		Mode:     domain.ReviewModeRevmux,
		Issues:   []ReadinessIssue{},
	}
	boundaryRoots := repositoryBoundaryRoots(projectRoot, repoCommonDir, repoRoots...)
	protected := deduplicateCleanPaths(append(
		nonEmptyPaths(paths.DataDir, paths.TokenFile, worktreesRoot, reviewsRoot),
		boundaryRoots...,
	))

	reviewsRootOK := checkReviewsRootAgainstRoots(paths, reviewsRoot, worktreesRoot, boundaryRoots, &out.Issues)
	out.ReviewsRootOK = &reviewsRootOK

	binaryOK := checkRevmuxBinary(cfg.Binary, protected, &out.Issues)
	out.BinaryOK = &binaryOK

	configDirOK := checkRevmuxDir(cfg.ConfigDir, "revmux_config_dir", protected, &out.Issues)
	out.ConfigDirOK = &configDirOK

	homeOK := checkRevmuxDir(cfg.Home, "revmux_home", protected, &out.Issues)
	out.HomeOK = &homeOK

	pathDirsOK := checkRevmuxPathDirs(cfg.PathDirs, protected, &out.Issues)
	out.PathDirsOK = &pathDirsOK

	agyOK := true
	if cfg.AgyBin != "" {
		out.AgyBinConfigured = true
		agyOK = checkRevmuxAgyBin(cfg.AgyBin, protected, &out.Issues)
		out.AgyBinOK = &agyOK
	}

	if reviewsRootOK && binaryOK && configDirOK && homeOK && pathDirsOK && agyOK && len(out.Issues) == 0 {
		out.Status = CheckPass
	} else {
		out.Status = CheckFail
	}
	return out
}

func checkReviewsRootAgainstRoots(paths local.Paths, reviewsRoot, worktreesRoot string, repoRoots []string, issues *[]ReadinessIssue) bool {
	if reviewsRoot == "" || !filepath.IsAbs(reviewsRoot) || filepath.Clean(reviewsRoot) != reviewsRoot {
		appendUniqueIssue(issues, "reviews_root_unsafe", "daemon reviews root path is unsafe or non-canonical")
		return false
	}
	if local.CheckNoSymlinks(reviewsRoot) != nil {
		appendUniqueIssue(issues, "reviews_root_unsafe", "daemon reviews root must not traverse symlinks")
		return false
	}
	err := local.ValidatePrivateDir(reviewsRoot)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if unix.Access(filepath.Dir(reviewsRoot), unix.W_OK|unix.X_OK) != nil {
			appendUniqueIssue(issues, "reviews_root_not_writable", "daemon reviews root parent directory is not writable or traversable")
			return false
		}
	case err != nil:
		appendUniqueIssue(issues, "reviews_root_unsafe", "daemon reviews root must be a private 0700 directory without symlinks")
		return false
	default:
		if resolved, evalErr := filepath.EvalSymlinks(reviewsRoot); evalErr != nil || resolved != reviewsRoot {
			appendUniqueIssue(issues, "reviews_root_unsafe", "daemon reviews root must be canonical")
			return false
		}
		if unix.Access(reviewsRoot, unix.W_OK|unix.X_OK) != nil {
			appendUniqueIssue(issues, "reviews_root_not_writable", "daemon reviews root directory is not writable or traversable")
			return false
		}
	}
	protected := deduplicateCleanPaths(append(nonEmptyPaths(paths.DataDir, paths.TokenFile, worktreesRoot), repoRoots...))
	if pathOverlapsAnyRoot(reviewsRoot, protected) {
		appendUniqueIssue(issues, "revmux_path_overlap", "revmux reviews root overlaps daemon or repository state")
		return false
	}
	return true
}
