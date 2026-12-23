package local

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const maxGitPointerFileBytes = 4096

// CheckoutAt reports whether a path component is a checkout of a protected
// repository. A separate Git directory may hide its main checkout from git
// worktree list. Callers walk every component, including symlink hops.
func CheckoutAt(dir string, protected []string) bool {
	if len(protected) == 0 {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		return !isMissingPathError(err)
	}
	for _, root := range protected {
		if root == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil {
			if !isMissingPathError(err) {
				return true
			}
			continue
		}
		if info.IsDir() && DirectoryBelongsToGitCommonDir(dir, root, info) {
			return true
		}
	}
	return false
}

type gitPointerReadStatus int

const (
	gitPointerNotPresent gitPointerReadStatus = iota
	gitPointerNotRegular
	gitPointerOK
	gitPointerAmbiguous
)

func isMissingPathError(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func readBoundedRegularFile(path string) (string, gitPointerReadStatus) {
	// Open without following symlinks or blocking on FIFOs/special files.
	// #nosec G304 -- Path is derived from a canonical directory during repository boundary inspection.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if isMissingPathError(err) {
			return "", gitPointerNotPresent
		}
		return "", gitPointerAmbiguous
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", gitPointerAmbiguous
	}
	if !info.Mode().IsRegular() {
		return "", gitPointerNotRegular
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitPointerFileBytes+1))
	if err != nil || len(data) > maxGitPointerFileBytes {
		return "", gitPointerAmbiguous
	}
	return string(data), gitPointerOK
}

func readBoundedGitPointerFile(path string) (string, gitPointerReadStatus) {
	info, err := os.Lstat(path)
	if err != nil {
		if isMissingPathError(err) {
			return "", gitPointerNotPresent
		}
		return "", gitPointerAmbiguous
	}
	target := path
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, evalErr := filepath.EvalSymlinks(path)
		if evalErr != nil {
			if isMissingPathError(evalErr) {
				return "", gitPointerNotPresent
			}
			return "", gitPointerAmbiguous
		}
		target = resolved
		linfo, lerr := os.Lstat(target)
		if lerr != nil {
			if isMissingPathError(lerr) {
				return "", gitPointerNotPresent
			}
			return "", gitPointerAmbiguous
		}
		info = linfo
	}
	if !info.Mode().IsRegular() {
		return "", gitPointerNotRegular
	}
	return readBoundedRegularFile(target)
}

func joinRawGitPointerPath(baseDir, rawTarget string) string {
	if rawTarget == "" {
		return ""
	}
	if filepath.IsAbs(rawTarget) || baseDir == "" {
		return rawTarget
	}
	if strings.HasSuffix(baseDir, "/") {
		return baseDir + rawTarget
	}
	return baseDir + "/" + rawTarget
}

func gitTargetMatchesCommonDir(rawPath, commonDir string, commonInfo os.FileInfo) (string, bool, bool) {
	if rawPath == "" || commonDir == "" || commonInfo == nil {
		return "", false, false
	}
	statInfo, statErr := os.Stat(rawPath)
	if statErr != nil {
		if isMissingPathError(statErr) {
			return "", false, false
		}
		return "", true, false
	}
	if os.SameFile(statInfo, commonInfo) {
		return "", true, true
	}
	if !statInfo.IsDir() {
		return "", false, false
	}
	resolved, evalErr := filepath.EvalSymlinks(rawPath)
	if evalErr != nil {
		return "", true, true
	}
	cleanResolved := filepath.Clean(resolved)
	if cleanResolved == commonDir || strings.HasPrefix(cleanResolved, commonDir+string(filepath.Separator)) {
		return cleanResolved, true, true
	}
	evalInfo, evalStatErr := os.Stat(cleanResolved)
	if evalStatErr != nil || os.SameFile(evalInfo, commonInfo) {
		return cleanResolved, true, true
	}
	return cleanResolved, false, true
}

func gitDirMatchesCommonDir(rawGitDir, commonDir string, commonInfo os.FileInfo) bool {
	resolvedGitDir, matched, exists := gitTargetMatchesCommonDir(rawGitDir, commonDir, commonInfo)
	if matched {
		return true
	}
	if !exists || resolvedGitDir == "" {
		return false
	}
	// Worktree gitdir may point to commonDir via its commondir file (including symlinked commondir).
	rawCommonContent, status := readBoundedGitPointerFile(joinRawGitPointerPath(resolvedGitDir, "commondir"))
	if status == gitPointerAmbiguous {
		return true
	}
	if status != gitPointerOK {
		return false
	}
	rawCommon := strings.TrimRight(rawCommonContent, "\r\n")
	if rawCommon == "" {
		return false
	}
	if _, ok, _ := gitTargetMatchesCommonDir(joinRawGitPointerPath(resolvedGitDir, rawCommon), commonDir, commonInfo); ok {
		return true
	}
	if rawGitDir != resolvedGitDir && !filepath.IsAbs(rawCommon) {
		if _, ok, _ := gitTargetMatchesCommonDir(joinRawGitPointerPath(rawGitDir, rawCommon), commonDir, commonInfo); ok {
			return true
		}
	}
	return false
}

func gitFileBelongsToCommonDir(baseDir, gitFilePath, commonDir string, commonInfo os.FileInfo) bool {
	content, status := readBoundedRegularFile(gitFilePath)
	if status == gitPointerAmbiguous {
		return true
	}
	if status != gitPointerOK {
		return false
	}
	line := strings.TrimRight(content, "\r\n")
	rawTarget, hasPrefix := strings.CutPrefix(line, "gitdir: ")
	if !hasPrefix {
		return false
	}
	if rawTarget == "" {
		return true
	}
	return gitDirMatchesCommonDir(joinRawGitPointerPath(baseDir, rawTarget), commonDir, commonInfo)
}

// DirectoryBelongsToGitCommonDir checks a directory's Git metadata and
// pointer files against the already verified common directory.
func DirectoryBelongsToGitCommonDir(dir, commonDir string, commonInfo os.FileInfo) bool {
	if dir == "" || commonDir == "" || commonInfo == nil {
		return false
	}
	dotGit := joinRawGitPointerPath(dir, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return !isMissingPathError(err)
	}
	mode := info.Mode()
	switch {
	case mode.IsDir():
		return gitDirMatchesCommonDir(dotGit, commonDir, commonInfo)
	case mode&os.ModeSymlink != 0:
		statInfo, statErr := os.Stat(dotGit)
		if statErr != nil {
			return !isMissingPathError(statErr)
		}
		if os.SameFile(statInfo, commonInfo) {
			return true
		}
		if statInfo.IsDir() {
			return gitDirMatchesCommonDir(dotGit, commonDir, commonInfo)
		}
		if !statInfo.Mode().IsRegular() {
			return false
		}
		resolved, evalErr := filepath.EvalSymlinks(dotGit)
		if evalErr != nil {
			return true
		}
		return gitFileBelongsToCommonDir(dir, resolved, commonDir, commonInfo)
	case mode.IsRegular():
		return gitFileBelongsToCommonDir(dir, dotGit, commonDir, commonInfo)
	default:
		return false
	}
}
