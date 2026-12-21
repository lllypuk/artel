package local

import (
	"errors"
	"os"
	"path/filepath"
)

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

// WritePrivateFile atomically publishes data with mode 0600 inside a private
// 0700 directory, fsyncing file and directory. Initial publication refuses to
// replace an existing path; replace=true is only for validated transitions of
// a file this process read immediately before.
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
	f, err := os.CreateTemp(filepath.Dir(path), ".artel-*")
	if err != nil {
		return errors.New("private artifact creation failed")
	}
	// #nosec G703 -- CreateTemp name in validated private directory.
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.New("private artifact write failed")
	}
	if replace {
		// #nosec G703 -- CreateTemp source and absolute destination validated in private no-symlink directory.
		err = os.Rename(f.Name(), path)
	} else {
		err = os.Link(f.Name(), path)
	}
	if err != nil {
		return errors.New("private artifact publication failed")
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
