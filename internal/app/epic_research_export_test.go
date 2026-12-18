package app

import (
	"context"

	"github.com/lllypuk/artel/internal/acp"
)

// SetProbeResearchIsolationForTest overrides the OS research isolation
// preflight probe for tests and returns a restore function.
func SetProbeResearchIsolationForTest(fn func() error) func() {
	researchHooksMu.Lock()
	prev := probeResearchIsolation
	probeResearchIsolation = fn
	researchHooksMu.Unlock()
	return func() {
		researchHooksMu.Lock()
		probeResearchIsolation = prev
		researchHooksMu.Unlock()
	}
}

// SetRunResearchACPForTest overrides the isolated ACP research runner hook for
// tests and returns a restore function.
func SetRunResearchACPForTest(fn func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error)) func() {
	researchHooksMu.Lock()
	prev := runResearchACP
	runResearchACP = fn
	researchHooksMu.Unlock()
	return func() {
		researchHooksMu.Lock()
		runResearchACP = prev
		researchHooksMu.Unlock()
	}
}

// SetAfterResearchTurnBeforeVerifyForTest installs a test-only hook invoked
// strictly after the isolated ACP turn finishes and descendants are reaped,
// immediately before independent post-turn Git verification runs.
func SetAfterResearchTurnBeforeVerifyForTest(fn func(worktreePath string)) func() {
	researchHooksMu.Lock()
	prev := afterResearchTurnBeforeVerify
	afterResearchTurnBeforeVerify = fn
	researchHooksMu.Unlock()
	return func() {
		researchHooksMu.Lock()
		afterResearchTurnBeforeVerify = prev
		researchHooksMu.Unlock()
	}
}

// SetBeforeResearchCleanupForTest installs a test-only hook invoked immediately
// before temporary worktree and runtime cleanup runs.
func SetBeforeResearchCleanupForTest(fn func(worktreePath, runtimeRoot string)) func() {
	researchHooksMu.Lock()
	prev := beforeResearchCleanupHook
	beforeResearchCleanupHook = fn
	researchHooksMu.Unlock()
	return func() {
		researchHooksMu.Lock()
		beforeResearchCleanupHook = prev
		researchHooksMu.Unlock()
	}
}
