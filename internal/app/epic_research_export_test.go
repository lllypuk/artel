package app

import (
	"context"
	"time"

	"github.com/lllypuk/artel/internal/acp"
)

// SetProbeResearchSupervisionForTest overrides the OS research supervision
// preflight probe for tests and returns a restore function.
func SetProbeResearchSupervisionForTest(fn func() error) func() {
	researchHooksMu.Lock()
	prev := probeResearchSupervision
	probeResearchSupervision = fn
	researchHooksMu.Unlock()
	return func() {
		researchHooksMu.Lock()
		probeResearchSupervision = prev
		researchHooksMu.Unlock()
	}
}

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

// SetResearchCleanupWaitTimeoutForTest overrides the caller wait budget for
// acquiring the project lock during worktree cleanup and returns a restore
// function.
func SetResearchCleanupWaitTimeoutForTest(e *ResearchExecutor, d time.Duration) func() {
	e.mu.Lock()
	prev := e.cleanupWaitTimeout
	e.cleanupWaitTimeout = d
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		e.cleanupWaitTimeout = prev
		e.mu.Unlock()
	}
}

// LockResearchProjectForTest acquires the executor's project lock (internal or
// custom LockProject) for test synchronization.
func LockResearchProjectForTest(ctx context.Context, e *ResearchExecutor, projectRoot string) (func(), error) {
	return e.lockProject(ctx, projectRoot)
}

// WaitPendingResearchCleanupsForTest waits until all asynchronous worktree
// cleanup goroutines started by e finish or ctx expires.
func WaitPendingResearchCleanupsForTest(ctx context.Context, e *ResearchExecutor) error {
	done := make(chan struct{})
	go func() {
		e.pendingCleanups.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
