package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

const (
	maxNonGitSnapshotFiles = 512
	maxNonGitSnapshotBytes = 32 << 20
	maxNonGitSnapshotDepth = 16
)

type artifactDepMeta struct {
	CardID            string `json:"card_id"`
	ResultVersion     int64  `json:"result_version"`
	ArtifactID        string `json:"artifact_id"`
	ArtifactMediaType string `json:"artifact_media_type"`
	ArtifactDigest    string `json:"artifact_digest"`
}

func (w *ACPWorkers) prepareNonGitArtifactTurnWorkspace(
	ctx context.Context,
	a *store.ACPAssignment,
) (worktree.VerifiedWorkspace, func(), error) {
	parentDir := filepath.Join(filepath.Clean(w.Paths.DataDir)+".worktrees", "artifact-inputs")
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return worktree.VerifiedWorkspace{}, nil, err
	}
	rawSnapDir, err := os.MkdirTemp(parentDir, a.Participant+"-*")
	if err != nil {
		return worktree.VerifiedWorkspace{}, nil, err
	}
	snapDir := rawSnapDir
	if resolved, evalErr := filepath.EvalSymlinks(rawSnapDir); evalErr == nil && filepath.IsAbs(resolved) {
		snapDir = resolved
	}
	cleanup := func() { removeReadOnlyTree(snapDir) }
	// #nosec G302 -- Private ephemeral per-turn workspace for isolated non-Git artifact task.
	if err := os.Chmod(snapDir, 0o700); err != nil {
		cleanup()
		return worktree.VerifiedWorkspace{}, nil, err
	}
	if err := copyNonGitWorkspaceFiles(a.Workspace, snapDir); err != nil {
		cleanup()
		return worktree.VerifiedWorkspace{}, nil, err
	}
	if w.Database != nil && a.Participant != domain.Coordinator {
		inputs, err := w.Database.LoadArtifactTurnInputs(ctx, a.RequestID, a.Participant)
		if err != nil {
			cleanup()
			return worktree.VerifiedWorkspace{}, nil, err
		}
		if len(inputs.ArtifactDeps) > 0 {
			if err := writeArtifactDepSnapshots(snapDir, inputs.ArtifactDeps); err != nil {
				cleanup()
				return worktree.VerifiedWorkspace{}, nil, err
			}
			if err := chmodArtifactSnapshotFilesReadOnly(filepath.Join(snapDir, "deps", "artifacts")); err != nil {
				cleanup()
				return worktree.VerifiedWorkspace{}, nil, err
			}
		}
	}
	return worktree.VerifiedWorkspace{
		Binding: store.RequestWorkspace{
			RequestID:    a.RequestID,
			ProjectRoot:  a.Workspace,
			WorktreePath: snapDir,
			State:        store.RequestWorkspaceReady,
		},
	}, cleanup, nil
}

func copyNonGitWorkspaceFiles(srcDir, dstDir string) error {
	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	var files int
	var copied int64
	return copyNonGitDir(srcRoot, dstRoot, ".", 0, &files, &copied)
}

func copyNonGitDir(srcRoot, dstRoot *os.Root, dir string, depth int, files *int, copied *int64) error {
	if depth > maxNonGitSnapshotDepth {
		return errors.New("non-git workspace directory nesting exceeds snapshot limit")
	}
	f, err := srcRoot.Open(dir)
	if err != nil {
		return err
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return readErr
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		rel := name
		if dir != "." {
			rel = filepath.Join(dir, name)
		}
		if entry.IsDir() {
			if err := dstRoot.Mkdir(rel, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			if err := copyNonGitDir(srcRoot, dstRoot, rel, depth+1, files, copied); err != nil {
				return err
			}
			continue
		}
		if !entry.Type().IsRegular() {
			continue
		}
		*files++
		if *files > maxNonGitSnapshotFiles {
			return fmt.Errorf("non-git workspace exceeds %d files snapshot limit", maxNonGitSnapshotFiles)
		}
		if err := copyBoundedRootFile(srcRoot, dstRoot, rel, copied); err != nil {
			return err
		}
	}
	return nil
}

func copyBoundedRootFile(srcRoot, dstRoot *os.Root, rel string, copied *int64) error {
	src, err := srcRoot.Open(rel)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	perm := os.FileMode(0o600)
	if info.Mode().Perm()&0o100 != 0 {
		perm = 0o700
	}
	dst, err := dstRoot.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	remaining := int64(maxNonGitSnapshotBytes) - *copied
	n, copyErr := io.Copy(dst, io.LimitReader(src, remaining+1))
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	*copied += n
	if *copied > maxNonGitSnapshotBytes {
		return fmt.Errorf("non-git workspace exceeds %d bytes snapshot limit", maxNonGitSnapshotBytes)
	}
	return nil
}

func writeArtifactDepSnapshots(destRoot string, artDeps []store.ArtifactDepInput) error {
	if len(artDeps) == 0 {
		return nil
	}
	root, err := os.OpenRoot(destRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, dep := range artDeps {
		if dep.CardID == "" || strings.ContainsAny(dep.CardID, "/\\") || dep.CardID == "." || dep.CardID == ".." {
			return errors.New("invalid artifact dependency card id")
		}
		depRelDir := filepath.Join("deps", "artifacts", dep.CardID)
		if err := mkdirAllInRoot(root, depRelDir, 0o700); err != nil {
			return err
		}
		if err := writeRootFile(root, filepath.Join(depRelDir, "artifact"), []byte(dep.ArtifactContent)); err != nil {
			return err
		}
		metaBytes, err := json.MarshalIndent(artifactDepMeta{
			CardID:            dep.CardID,
			ResultVersion:     dep.ResultVersion,
			ArtifactID:        dep.ArtifactID,
			ArtifactMediaType: dep.ArtifactMediaType,
			ArtifactDigest:    dep.ArtifactDigest,
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := writeRootFile(root, filepath.Join(depRelDir, "artifact.meta.json"), append(metaBytes, '\n')); err != nil {
			return err
		}
	}
	return nil
}

func mkdirAllInRoot(root *os.Root, rel string, perm os.FileMode) error {
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = filepath.Join(cur, p)
		}
		if err := root.Mkdir(cur, perm); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func writeRootFile(root *os.Root, rel string, data []byte) error {
	f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func makeTreeWritableForRemoval(root *os.Root, dir string) {
	f, err := root.Open(dir)
	if err != nil {
		return
	}
	_ = f.Chmod(0o700)
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		rel := entry.Name()
		if dir != "." {
			rel = filepath.Join(dir, rel)
		}
		makeTreeWritableForRemoval(root, rel)
	}
}

func removeReadOnlyTree(rootPath string) {
	// #nosec G302 -- Restoring owner-only write permission on ephemeral snapshot dir for removal.
	_ = os.Chmod(rootPath, 0o700)
	if root, err := os.OpenRoot(rootPath); err == nil {
		makeTreeWritableForRemoval(root, ".")
		_ = root.Close()
	}
	_ = os.RemoveAll(rootPath)
}
