package local

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// TrustedSystemPATH is the fixed system executable search path used for
// trusted local tooling such as git without consulting ambient PATH.
const TrustedSystemPATH = "/usr/local/bin:/usr/bin:/bin"

const maxGitDirPointerBytes = 4096

// ResolveTrustedGitBinary locates a regular executable git binary strictly
// inside TrustedSystemPATH without consulting ambient PATH.
func ResolveTrustedGitBinary() (string, error) {
	for dir := range strings.SplitSeq(TrustedSystemPATH, string(os.PathListSeparator)) {
		candidate := filepath.Join(dir, "git")
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 && unix.Faccessat(unix.AT_FDCWD, candidate, unix.X_OK, unix.AT_EACCESS) == nil {
			return candidate, nil
		}
	}
	return "", errors.New("trusted git binary unavailable")
}

// ReadGitDirPointer safely opens a regular ".git" pointer file inside dir
// without following symlinks or blocking on special files, reads at most
// maxGitDirPointerBytes, and resolves its "gitdir:" target path.
func ReadGitDirPointer(dir string) (string, bool) {
	if dir == "" || !filepath.IsAbs(dir) {
		return "", false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", false
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(".git", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxGitDirPointerBytes {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitDirPointerBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxGitDirPointerBytes {
		return "", false
	}
	line := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", false
	}
	target = strings.TrimSpace(target)
	if target == "" || strings.ContainsRune(target, 0) {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return filepath.Clean(target), true
}
