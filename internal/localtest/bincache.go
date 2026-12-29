package localtest

import (
	"os"
	"path/filepath"
	"syscall"
)

// ReuseCachedTestBinary hardlinks (or copies at 0700) a prebuilt artel_e2e
// binary from ARTEL_TEST_BIN_CACHE into dst only when the cache directory is a
// private 0700 non-symlink directory owned by the current UID and the cached
// binary is a UID-owned executable non-symlink regular file.
func ReuseCachedTestBinary(name, dst string) (bool, error) {
	binCache := os.Getenv("ARTEL_TEST_BIN_CACHE")
	if binCache == "" || !filepath.IsAbs(binCache) {
		return false, nil
	}
	cacheDir := filepath.Clean(binCache)
	// #nosec G703 -- Checking private 0700 UID ownership on runner-provided test cache dir.
	dirInfo, err := os.Lstat(cacheDir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || dirInfo.Mode().Perm() != 0o700 {
		return false, nil
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || int(dirStat.Uid) != os.Getuid() {
		return false, nil
	}
	cached := filepath.Join(cacheDir, name)
	// #nosec G703 -- Verified private 0700 UID-owned cache directory immediately above.
	binInfo, err := os.Lstat(cached)
	if err != nil || !binInfo.Mode().IsRegular() || binInfo.Mode()&os.ModeSymlink != 0 || binInfo.Mode().Perm()&0o100 == 0 {
		return false, nil
	}
	binStat, ok := binInfo.Sys().(*syscall.Stat_t)
	if !ok || int(binStat.Uid) != os.Getuid() {
		return false, nil
	}
	// #nosec G703 -- Verified private UID-owned non-symlink cached fixture binary.
	if err := os.Link(cached, dst); err == nil {
		return true, nil
	}
	// #nosec G304 G703 -- Verified private UID-owned non-symlink cached fixture binary.
	data, err := os.ReadFile(cached)
	if err != nil {
		return false, err
	}
	// #nosec G306 G703 -- Executable fixture binary in private test temp dir.
	if err := os.WriteFile(dst, data, 0o700); err != nil {
		return false, err
	}
	return true, nil
}
