package local

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// TokenVerifier computes the canonical lowercase SHA-256 hex digest of a secret token.
func TokenVerifier(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func readPrivate(path string) ([]byte, error) {
	return readPrivateWithLinks(path, false)
}

func readPrivateWithLinks(path string, requireSingleLink bool) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("private path must be absolute")
	}
	if err := noSymlinks(path); err != nil {
		return nil, err
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if err = privateInfo(info, true); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("private file unavailable")
	}
	// #nosec G115 -- Successful syscall.Open returns a nonnegative descriptor.
	f := os.NewFile(uintptr(fd), "private file")
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if err = privateInfo(info, false); err != nil {
		return nil, err
	}
	if requireSingleLink {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Nlink != 1 {
			return nil, errors.New("private file must have exactly one link")
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil || len(b) > 16384 {
		return nil, errors.New("invalid private file")
	}
	return b, nil
}

var (
	privateFileHooksMu       sync.RWMutex
	beforePrivatePublishHook func(tmpPath, dstPath string)
	afterPrivatePublishHook  func(tmpPath, dstPath string) error
)

func privateFileHooks() (func(tmpPath, dstPath string), func(tmpPath, dstPath string) error) {
	privateFileHooksMu.RLock()
	defer privateFileHooksMu.RUnlock()
	return beforePrivatePublishHook, afterPrivatePublishHook
}

// ReadPrivateFile reads a small private regular file after the same ownership,
// permission and symlink checks as observer configs. Callers decode and
// validate the payload; the file itself holds no implicit trust.
func ReadPrivateFile(path string) ([]byte, error) { return readPrivate(path) }

// ReadSingleLinkPrivateFile also requires the opened file to have one link.
// Use it for research policy files, whose contents must be independent of credentials.
func ReadSingleLinkPrivateFile(path string) ([]byte, error) {
	return readPrivateWithLinks(path, true)
}

// ValidatePrivateFileDestination applies the same parent ownership,
// permissions and no-symlink checks as WritePrivateFile without publishing the
// final file. It may create a missing private parent directory.
func ValidatePrivateFileDestination(path string) error {
	return validatePrivateFileDestination(path)
}

func validatePrivateFileDestination(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("private path must be absolute")
	}
	if err := privateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return noSymlinks(path)
}

// CheckNoSymlinks verifies path is an absolute clean path whose components are
// free of symlinks (missing components are permitted).
func CheckNoSymlinks(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("private path must be absolute")
	}
	return noSymlinks(path)
}

// ValidatePrivateDir verifies path is an existing private 0700 directory free
// of symlinks. A missing path returns os.ErrNotExist.
func ValidatePrivateDir(path string) error {
	if err := CheckNoSymlinks(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return err
		}
		return errors.New("cannot inspect private directory")
	}
	return privateInfo(info, true)
}

// EnsurePrivateDir creates path with mode 0700 (without creating missing parent
// directories) or validates an existing 0700 directory, rejecting symlinks.
func EnsurePrivateDir(path string) error {
	if err := CheckNoSymlinks(path); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return errors.New("cannot create private directory")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("cannot inspect private directory")
	}
	return privateInfo(info, true)
}

func openPrivateDirFD(dirPath string) (*os.File, int, error) {
	fd, err := unix.Open(dirPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, -1, errors.New("private artifact directory unavailable")
	}
	// #nosec G115 -- Successful unix.Open returns a nonnegative descriptor.
	dir := os.NewFile(uintptr(fd), "private directory")
	info, err := dir.Stat()
	if err != nil {
		_ = dir.Close()
		return nil, -1, errors.New("cannot inspect private directory")
	}
	if err = privateInfo(info, true); err != nil {
		_ = dir.Close()
		return nil, -1, err
	}
	return dir, fd, nil
}

func writeTempPrivateFile(dirPath string, data []byte) (string, error) {
	f, err := os.CreateTemp(dirPath, ".artel-*")
	if err != nil {
		return "", errors.New("private artifact creation failed")
	}
	tmpPath := f.Name()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		// #nosec G703 -- CreateTemp name in validated private directory.
		_ = os.Remove(tmpPath)
		return "", errors.New("private artifact write failed")
	}
	return tmpPath, nil
}

func publishPrivateFileAt(dirFD int, tmpName, dstName string, replace bool) error {
	if replace {
		return unix.Renameat(dirFD, tmpName, dirFD, dstName)
	}
	return unix.Renameat2(dirFD, tmpName, dirFD, dstName, unix.RENAME_NOREPLACE)
}

// WritePrivateFile atomically publishes data with mode 0600 inside a private
// 0700 directory, fsyncing file and directory. Initial publication uses an
// atomic no-replace rename so an interruption never leaves a second hard link
// behind and an existing path is never overwritten; replace=true is only for
// callers that either validated the transition of a file they just read or hold
// the governing lock and verified the existing destination's ownership,
// permissions and single-link metadata (for example replacing stale or corrupt
// daemon discovery).
func WritePrivateFile(path string, data []byte, replace bool) error {
	if err := validatePrivateFileDestination(path); err != nil {
		return err
	}
	if !replace {
		if _, err := os.Lstat(path); err == nil {
			return errors.New("private artifact already exists")
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.New("private artifact unavailable")
		}
	}
	parent := filepath.Dir(path)
	dir, dirFD, err := openPrivateDirFD(parent)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	tmpPath, err := writeTempPrivateFile(parent, data)
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			// #nosec G703 -- CreateTemp name in validated private directory.
			_ = os.Remove(tmpPath)
		}
	}()
	beforeHook, afterHook := privateFileHooks()
	if beforeHook != nil {
		beforeHook(tmpPath, path)
	}
	if err = publishPrivateFileAt(dirFD, filepath.Base(tmpPath), filepath.Base(path), replace); err != nil {
		if !replace && errors.Is(err, unix.EEXIST) {
			return errors.New("private artifact already exists")
		}
		return errors.New("private artifact publication failed")
	}
	published = true
	if afterHook != nil {
		if err = afterHook(tmpPath, path); err != nil {
			return err
		}
	}
	return dir.Sync()
}
