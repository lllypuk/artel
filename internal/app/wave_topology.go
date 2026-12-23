package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

// Approval uses Git outside SQLite. Retain the filesystem inputs of that
// calculation so a wait for the writer cannot silently invalidate it.
type waveTopology map[string]wavePathState

type wavePathState struct {
	resolved string
	dev, ino uint64
	mode     uint32
	change   unix.Timespec
	registry bool
}

func wavePathAt(path string, registry bool) (wavePathState, bool) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return wavePathState{registry: registry}, errors.Is(err, os.ErrNotExist)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return wavePathState{}, false
	}
	state := wavePathState{resolved: resolved, dev: st.Dev, ino: st.Ino, mode: st.Mode, registry: registry}
	// Only membership changes matter for the worktrees directory. Ignore
	// ordinary file creation in checkouts and Git's transient ref locks.
	if registry || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		state.change = st.Ctim
	}
	return state, true
}

func (paths waveTopology) remember(path string, registry bool) bool {
	if prev, seen := paths[path]; seen {
		return prev.registry || !registry
	}
	state, ok := wavePathAt(path, registry)
	if ok {
		paths[path] = state
	}
	return ok
}

func (paths waveTopology) stable() bool {
	for path, prev := range paths {
		if cur, ok := wavePathAt(path, prev.registry); !ok || cur != prev {
			return false
		}
	}
	return true
}

// Observe the registry before asking Git for the complete boundary. A
// worktree can move by rewriting its gitdir file without adding an entry.
func (paths waveTopology) rememberRegistry(common string) bool {
	dir := filepath.Join(common, "worktrees")
	if _, seen := paths[dir]; seen {
		return paths[dir].registry
	}
	if !paths.remember(dir, true) {
		return false
	}
	if paths[dir].mode == 0 {
		return true
	}
	if paths[dir].mode&unix.S_IFMT != unix.S_IFDIR {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() || !paths.remember(filepath.Join(dir, entry.Name(), "gitdir"), false) {
			return false
		}
	}
	return true
}

func (paths waveTopology) rememberPeer(root string) bool {
	dir := filepath.Join(root, ".git")
	if !paths.remember(root, false) || !paths.remember(dir, false) {
		return false
	}
	if paths[dir].mode&unix.S_IFMT == unix.S_IFREG {
		target, ok := local.ReadGitDirPointer(root)
		if !ok {
			// A malformed pointer stays unresolved unless its file changes.
			return true
		}
		dir = target
		if !paths.remember(dir, false) {
			return false
		}
	}
	pointer := filepath.Join(dir, "commondir")
	if !paths.remember(pointer, false) {
		return false
	}
	if paths[pointer].mode == 0 {
		return true
	}
	raw, ok := readBoundedRegularFile(pointer, maxGitPointerFileBytes)
	if !ok {
		return false
	}
	common := strings.TrimRight(string(raw), "\r\n")
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	return paths.remember(common, false)
}

// Use the same set of unpinned roots as the capacity calculation, including
// unbound registered neighbors and outstanding work outside this wave.
func (paths waveTopology) rememberPeers(eval waveEvaluationResult, inspected map[string]string) bool {
	archived := make(map[string]bool, len(eval.projectsList))
	for _, p := range eval.projectsList {
		archived[p.ID] = p.Archived
	}
	for _, root := range collectWaveSharedRepoInspectPaths(eval.projectsList, archived, eval.repoWork, inspected, nil) {
		if !paths.rememberPeer(root) {
			return false
		}
	}
	return true
}

func (eval *waveEvaluationResult) refreshWaveBoundaries(ctx context.Context, p domain.WaveProjectSpec) error {
	if !eval.topology.rememberRegistry(p.RepoCommonDir) {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	roots, err := collectRepositoryBoundaryRoots(ctx, p.RootPath, "", p.RepoCommonDir)
	if err != nil || len(roots) == 0 {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	for _, root := range roots {
		if !eval.topology.remember(root, false) {
			return waveConditionChangedConflict(eval.currentVersion)
		}
	}
	target := eval.readinessTargets[p.Key]
	target.boundaryRoots = roots
	if target.bound {
		target.launchBlockedPaths = roots
	}
	eval.readinessTargets[p.Key] = target
	return nil
}
