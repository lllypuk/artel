package observerapi_test

import (
	"os"

	"github.com/lllypuk/artel/internal/store"
)

func init() {
	store.EnableFreshTemplateForTest(
		os.Getenv("ARTEL_TEST_BLANK_DB"),
		os.Getenv("ARTEL_TEST_BLANK_DB_SHA256"),
	)
}
