package main

import (
	"os"
	"path/filepath"

	"github.com/lllypuk/artel/internal/store"
)

func init() {
	store.EnableFreshTemplateForTest(
		os.Getenv("ARTEL_TEST_BLANK_DB"),
		os.Getenv("ARTEL_TEST_BLANK_DB_SHA256"),
	)
}

func sameCanonicalDir(a, b string) bool {
	ca, err := filepath.EvalSymlinks(filepath.Clean(a))
	if err != nil {
		ca = filepath.Clean(a)
	}
	cb, err := filepath.EvalSymlinks(filepath.Clean(b))
	if err != nil {
		cb = filepath.Clean(b)
	}
	return ca == cb
}

// reuseCachedTestBinary hardlinks (or copies) a prebuilt artel_e2e binary from
// ARTEL_TEST_BIN_CACHE into dst when dst's parent matches scope (so
// dirname(os.Executable()) yields the exact requested ownerLockBase).
func reuseCachedTestBinary(name, dst, scope string) bool {
	if !sameCanonicalDir(filepath.Dir(dst), scope) {
		return false
	}
	binCache := os.Getenv("ARTEL_TEST_BIN_CACHE")
	if binCache == "" || !filepath.IsAbs(binCache) {
		return false
	}
	cached := filepath.Join(filepath.Clean(binCache), name)
	// #nosec G703 -- Runner-provided absolute test binary cache directory.
	info, err := os.Stat(cached)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if err := os.Link(cached, dst); err == nil {
		return true
	}
	// #nosec G304 G703 -- Trusted runner-owned test binary cache path.
	data, err := os.ReadFile(cached)
	if err != nil {
		return false
	}
	// #nosec G306 G703 -- Executable fixture binary in private test temp dir.
	return os.WriteFile(dst, data, 0o700) == nil
}
