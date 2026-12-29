//go:build race

package acp

import (
	"os"
	"slices"
	"strings"
	"testing"
)

const testSupervisorGORACE = "atexit_sleep_ms=0"

func supervisorChildEnv(env []string) []string {
	if !testing.Testing() {
		return env
	}
	var out []string
	if env == nil {
		out = slices.Clone(os.Environ())
	} else {
		out = slices.Clone(env)
	}
	for _, entry := range out {
		if strings.HasPrefix(entry, "GORACE=") {
			return out
		}
	}
	return append(out, "GORACE="+testSupervisorGORACE)
}

func clearSupervisorTestEnv() {
	if !testing.Testing() {
		return
	}
	if os.Getenv("GORACE") == testSupervisorGORACE {
		_ = os.Unsetenv("GORACE")
	}
}
