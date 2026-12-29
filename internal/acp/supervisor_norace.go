//go:build !race

package acp

func supervisorChildEnv(env []string) []string { return env }

func clearSupervisorTestEnv() {}
