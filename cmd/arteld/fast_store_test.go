package main

import (
	"os"
	"path/filepath"

	"github.com/lllypuk/artel/internal/localtest"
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

// reuseCachedTestBinary hardlinks (or copies) a verified prebuilt artel_e2e
// binary from ARTEL_TEST_BIN_CACHE into dst when dst's parent matches scope.
func reuseCachedTestBinary(name, dst, scope string) bool {
	if !sameCanonicalDir(filepath.Dir(dst), scope) {
		return false
	}
	ok, err := localtest.ReuseCachedTestBinary(name, dst)
	return err == nil && ok
}
