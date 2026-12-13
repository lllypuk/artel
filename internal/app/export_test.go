package app

import (
	"context"

	"github.com/lllypuk/artel/internal/revmuxrun"
)

// SetRunRevmuxForTest replaces the revmux runner hook used by ACPWorkers for the
// duration of a test and returns a restore function.
func SetRunRevmuxForTest(fn func(context.Context, revmuxrun.Config, revmuxrun.RunInput) revmuxrun.RunResult) func() {
	prev := runRevmux
	runRevmux = fn
	return func() {
		runRevmux = prev
	}
}
