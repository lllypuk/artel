package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

var errCandidateCommitPostCASPending = errors.New("candidate commit branch already moved or post-CAS state pending reconciliation")

// CandidateCommitHooks exposes deterministic crash/injection points for tests
// verifying restart reconciliation before and after the atomic Git branch CAS.
type CandidateCommitHooks struct {
	AfterPreparedBeforeCAS func(intentID, targetSHA string) error
	AfterCASBeforeSync     func(intentID, targetSHA string) error
	AfterCASBeforeSQLite   func(intentID, targetSHA string) error
}

func isTransientContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// isDeterministicCandidateWorktreeFailure reports whether err is a known
// deterministic candidate/worktree conflict (never a transient OS/temp-FS
// error such as ENOSPC/EMFILE or cancellation/timeout).
func isDeterministicCandidateWorktreeFailure(err error) bool {
	if err == nil || isTransientContextError(err) {
		return false
	}
	for _, target := range []error{
		worktree.ErrRevisionMismatch,
		worktree.ErrBranchMismatch,
		worktree.ErrUnsafePath,
		worktree.ErrNoSubmittedWork,
		worktree.ErrInvalidInput,
		worktree.ErrUnsafeGitFilter,
		worktree.ErrAncestryViolation,
		worktree.ErrRepositoryMismatch,
		worktree.ErrWorkspaceNotReady,
		worktree.ErrWorkspaceLost,
		worktree.ErrWorkspaceReplaced,
		worktree.ErrWorkspaceAmbiguous,
		worktree.ErrBranchCollision,
		worktree.ErrActivityOutputLimit,
		worktree.ErrIgnoredCandidateFiles,
		worktree.ErrCandidateStagingRejected,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (w *RequestWorkspaces) verifyCardCandidateDepsBeforePrepare(
	ctx context.Context,
	mgr worktree.Manager,
	ws store.RequestWorkspace,
	intent domain.CandidateCommitIntent,
	obs store.ACPTurnFinish,
) (domain.CandidateCommitIntent, bool, error) {
	if !ws.IsCardWorkspace() {
		return intent, false, nil
	}
	_, _, depRevs, dErr := w.store.CardWorkspaceBaseCandidates(ctx, intent.RequestID, intent.CardID)
	if dErr != nil {
		if isDeterministicDomainConflict(dErr) {
			aborted, aErr := w.store.AbortCandidateCommitIntent(ctx, intent.ID, dErr.Error(), obs)
			return aborted, true, aErr
		}
		return intent, true, dErr
	}
	if len(depRevs) == 0 {
		return intent, false, nil
	}
	ver, vErr := mgr.Verify(ctx, ws)
	if vErr != nil {
		if isDeterministicCandidateWorktreeFailure(vErr) {
			aborted, aErr := w.store.AbortCandidateCommitIntent(ctx, intent.ID, SafeWorkspaceReason(vErr), obs)
			return aborted, true, aErr
		}
		return intent, true, vErr
	}
	if ancErr := mgr.ValidateCardDependenciesAncestry(ctx, ws, ver.HeadRevision, depRevs); ancErr != nil {
		if isDeterministicCandidateWorktreeFailure(ancErr) {
			aborted, aErr := w.store.AbortCandidateCommitIntent(ctx, intent.ID, SafeWorkspaceReason(ancErr), obs)
			return aborted, true, aErr
		}
		return intent, true, ancErr
	}
	return intent, false, nil
}

func (w *RequestWorkspaces) prepareOrVerifyCandidateIntent(
	ctx context.Context,
	mgr worktree.Manager,
	ws store.RequestWorkspace,
	intent domain.CandidateCommitIntent,
	obs store.ACPTurnFinish,
	hooks *CandidateCommitHooks,
) (domain.CandidateCommitIntent, bool, error) {
	switch intent.Status {
	case domain.CandidateCommitSubmitted:
		if checked, stop, cErr := w.verifyCardCandidateDepsBeforePrepare(ctx, mgr, ws, intent, obs); stop || cErr != nil {
			return checked, stop, cErr
		}
		prepared, pErr := mgr.PrepareCandidateCommit(ctx, ws, intent.ExpectedTip, intent.Summary)
		if pErr != nil {
			if !isDeterministicCandidateWorktreeFailure(pErr) {
				// Leave pre-CAS intent open on transient cancellation/timeout/FS errors.
				return intent, true, pErr
			}
			aborted, aErr := w.store.AbortCandidateCommitIntent(ctx, intent.ID, SafeWorkspaceReason(pErr), obs)
			return aborted, true, aErr
		}
		if err := w.store.MarkCandidateCommitIntentPrepared(ctx, intent.ID, prepared.ExpectedTip, prepared.IndexTreeOID, prepared.TreeOID, prepared.TargetSHA); err != nil {
			return domain.CandidateCommitIntent{}, true, err
		}
		intent.ExpectedTip = prepared.ExpectedTip
		intent.IndexTreeOID = prepared.IndexTreeOID
		intent.TreeOID = prepared.TreeOID
		intent.TargetSHA = prepared.TargetSHA
		intent.Status = domain.CandidateCommitPrepared
		if hooks != nil && hooks.AfterPreparedBeforeCAS != nil {
			if hookErr := hooks.AfterPreparedBeforeCAS(intent.ID, intent.TargetSHA); hookErr != nil {
				return intent, true, hookErr
			}
		}
		return intent, false, nil
	case domain.CandidateCommitPrepared:
		verified, vErr := mgr.Verify(ctx, ws)
		if vErr != nil {
			// Branch state is unknown (repo temporarily unavailable or timed out):
			// NEVER abort a prepared intent without proving the branch did not move!
			return intent, true, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, vErr)
		}
		if verified.BranchRevision == intent.ExpectedTip {
			if rErr := mgr.VerifyPreparedCandidateForRecovery(ctx, ws, intent.ExpectedTip, intent.TreeOID, intent.TargetSHA); rErr != nil {
				if !isDeterministicCandidateWorktreeFailure(rErr) {
					return intent, true, rErr
				}
				aborted, aErr := w.store.AbortCandidateCommitIntent(ctx, intent.ID, SafeWorkspaceReason(rErr), obs)
				return aborted, true, aErr
			}
		} else if verified.BranchRevision != intent.TargetSHA {
			aborted, aErr := w.store.AbortCandidateCommitIntent(ctx, intent.ID, "request branch tip drifted from prepared candidate commit", obs)
			return aborted, true, aErr
		}
		return intent, false, nil
	default:
		return intent, false, nil
	}
}

func isDeterministicDomainConflict(err error) bool {
	var dErr *domain.Error
	return errors.As(err, &dErr) && (dErr.Code == "conflict" || dErr.Code == "invalid_request" || dErr.Code == "not_found" || dErr.Code == "forbidden")
}

func (w *RequestWorkspaces) verifyIntentBeforeGit(
	ctx context.Context,
	mgr worktree.Manager,
	ws store.RequestWorkspace,
	intent domain.CandidateCommitIntent,
	obs store.ACPTurnFinish,
) (domain.CandidateCommitIntent, bool, error) {
	activeIntent, vErr := w.store.VerifyCandidateCommitIntentActiveForGit(ctx, intent.ID)
	if vErr == nil {
		return activeIntent, false, nil
	}
	// Never abort on transient DB/IO errors, and for 'prepared' intents NEVER
	// abort without first proving the branch did NOT already move to TargetSHA!
	if !isDeterministicDomainConflict(vErr) {
		if intent.Status == domain.CandidateCommitPrepared {
			return intent, true, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, vErr)
		}
		return intent, true, vErr
	}
	if intent.Status == domain.CandidateCommitPrepared {
		if verified, verErr := mgr.Verify(ctx, ws); verErr != nil || verified.BranchRevision == intent.TargetSHA {
			return intent, true, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, vErr)
		}
	}
	aborted, aErr := w.store.AbortCandidateCommitIntent(ctx, intent.ID, vErr.Error(), obs)
	return aborted, true, aErr
}

// FinalizeSubmittedCandidateCommit runs strictly AFTER the developer writer
// process has stopped (or under the daemon's startup cleanup lock). Under the
// per-project workspace lock it prepares the deterministic commit object,
// persists durable 'prepared' state BEFORE Git CAS, applies the standalone
// atomic branch CAS, safely synchronizes the worktree index, and commits the
// final card submission and assignment completion in SQLite.
func (w *RequestWorkspaces) FinalizeSubmittedCandidateCommit(
	ctx context.Context,
	intent domain.CandidateCommitIntent,
	obs store.ACPTurnFinish,
	hooks *CandidateCommitHooks,
) (domain.CandidateCommitIntent, error) {
	ws, hasWS, err := w.store.CardWorkspace(ctx, intent.CardID)
	if err != nil {
		if intent.Status == domain.CandidateCommitPrepared {
			return intent, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, err)
		}
		return domain.CandidateCommitIntent{}, err
	}
	if !hasWS {
		ws, hasWS, err = w.store.RequestWorkspace(ctx, intent.RequestID)
	}
	if err != nil {
		if intent.Status == domain.CandidateCommitPrepared {
			return intent, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, err)
		}
		return domain.CandidateCommitIntent{}, err
	}
	if !hasWS || ws.State != store.RequestWorkspaceReady {
		if intent.Status == domain.CandidateCommitPrepared {
			return intent, fmt.Errorf("%w: request workspace is not ready for prepared candidate commit", errCandidateCommitPostCASPending)
		}
		return w.store.AbortCandidateCommitIntent(ctx, intent.ID, "request workspace is not ready for candidate commit", obs)
	}
	unlock, err := w.lockPath(ctx, ws.ProjectRoot)
	if err != nil {
		if intent.Status == domain.CandidateCommitPrepared {
			return intent, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, err)
		}
		return domain.CandidateCommitIntent{}, err
	}
	defer unlock()

	mgr := w.currentManager()
	intent, done, err := w.verifyIntentBeforeGit(ctx, mgr, ws, intent, obs)
	if done || err != nil {
		return intent, err
	}
	intent, done, err = w.prepareOrVerifyCandidateIntent(ctx, mgr, ws, intent, obs, hooks)
	if done || err != nil {
		return intent, err
	}
	return w.applyAndCompleteCandidateCommit(ctx, mgr, ws, intent, obs, hooks)
}

func (w *RequestWorkspaces) applyAndCompleteCandidateCommit(
	ctx context.Context,
	mgr worktree.Manager,
	ws store.RequestWorkspace,
	intent domain.CandidateCommitIntent,
	obs store.ACPTurnFinish,
	hooks *CandidateCommitHooks,
) (domain.CandidateCommitIntent, error) {
	var afterCASBeforeSync func() error
	if hooks != nil && hooks.AfterCASBeforeSync != nil {
		afterCASBeforeSync = func() error {
			return hooks.AfterCASBeforeSync(intent.ID, intent.TargetSHA)
		}
	}
	applied, aErr := mgr.ApplyPreparedCandidateCommitCAS(ctx, ws, intent.ID, intent.ExpectedTip, intent.IndexTreeOID, intent.TreeOID, intent.TargetSHA, obs.IsRecovery, afterCASBeforeSync)
	if aErr != nil {
		verified, vErr := mgr.Verify(ctx, ws)
		if vErr != nil || verified.BranchRevision == intent.TargetSHA {
			return intent, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, aErr)
		}
		// If the branch positively drifted to a foreign SHA (neither ExpectedTip
		// nor TargetSHA), abort fail-closed. If the branch is still at ExpectedTip
		// and aErr is an operational error (e.g. transient ref lock or ENOSPC),
		// preserve 'prepared' for retry instead of aborting.
		if verified.BranchRevision != intent.ExpectedTip {
			return w.store.AbortCandidateCommitIntent(ctx, intent.ID, "request branch tip drifted from prepared candidate commit", obs)
		}
		if !isDeterministicCandidateWorktreeFailure(aErr) {
			return intent, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, aErr)
		}
		return w.store.AbortCandidateCommitIntent(ctx, intent.ID, SafeWorkspaceReason(aErr), obs)
	}
	if hooks != nil && hooks.AfterCASBeforeSQLite != nil {
		if hookErr := hooks.AfterCASBeforeSQLite(intent.ID, applied.TargetSHA); hookErr != nil {
			return intent, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, hookErr)
		}
	}
	finalStatus := domain.CandidateCommitApplied
	if applied.AlreadyApplied {
		finalStatus = domain.CandidateCommitReconciled
	}
	// Hold verify-only Git ref lock on TargetSHA while recording the final
	// SQLite submission so an external Git ref change between CAS and SQLite
	// completion never records a stale tip as applied.
	hasRuntimeChecks := w.requestHasRuntimeDeliveryChecks(ctx, intent.RequestID)
	var completed domain.CandidateCommitIntent
	lockErr := applied.Verified.WithLockedTip(ctx, func() error {
		if cleanErr := applied.Verified.VerifyCleanTree(ctx, worktree.ActivityOptions{
			MaxBytes: worktree.DefaultActivityMaxBytes,
		}); cleanErr != nil {
			return cleanErr
		}
		if candErr := applied.Verified.VerifyNoCandidateDirtyOrIgnoredPaths(ctx); candErr != nil {
			return candErr
		}
		var cErr error
		completed, cErr = w.store.CompleteCandidateCommitIntentWithVerifier(ctx, intent.ID, finalStatus, obs, hasRuntimeChecks)
		return cErr
	})
	if lockErr != nil {
		return intent, fmt.Errorf("%w: %w", errCandidateCommitPostCASPending, lockErr)
	}
	return completed, nil
}

func (w *RequestWorkspaces) requestHasRuntimeDeliveryChecks(ctx context.Context, requestID string) bool {
	if w.runtime == nil || w.store == nil {
		return false
	}
	snap := w.runtime.Snapshot()
	if snap == nil {
		return false
	}
	projectID, err := w.store.RequestProjectID(ctx, requestID)
	if err != nil || projectID == "" {
		return false
	}
	proj, ok := snap.Resolved.Config.Projects[projectID]
	return ok && proj.DeliveryChecks != nil
}

// RecoverCandidateCommits reconciles every open ('submitted' or 'prepared')
// candidate commit intent on daemon startup under the exclusive cleanup lock,
// BEFORE generic RecoverACP runs, ensuring every interrupted candidate commit
// either finishes cleanly (applying or reconciling the exact target_sha once)
// or aborts fail-closed without overwriting branch refs or leaving orphaned
// running assignments.
func (w *RequestWorkspaces) RecoverCandidateCommits(ctx context.Context) error {
	if w == nil || w.store == nil {
		return nil
	}
	open, err := w.store.ListOpenCandidateCommitIntents(ctx)
	if err != nil {
		return err
	}
	for _, intent := range open {
		if _, err := w.FinalizeSubmittedCandidateCommit(ctx, intent, store.ACPTurnFinish{IsRecovery: true}, nil); err != nil {
			if isTransientContextError(err) || errors.Is(err, errCandidateCommitPostCASPending) || !isDeterministicDomainConflict(err) {
				return err
			}
			// Abort ONLY on a confirmed deterministic pre-CAS domain conflict.
			if _, aErr := w.store.AbortCandidateCommitIntent(ctx, intent.ID, err.Error(), store.ACPTurnFinish{IsRecovery: true}); aErr != nil {
				return aErr
			}
		}
	}
	return nil
}

// IsCandidateCommitConflict reports whether err is a worktree revision/path
// mismatch during candidate commit finalization.
func IsCandidateCommitConflict(err error) bool {
	return errors.Is(err, worktree.ErrRevisionMismatch) ||
		errors.Is(err, worktree.ErrUnsafePath) ||
		errors.Is(err, worktree.ErrWorkspaceAmbiguous) ||
		errors.Is(err, worktree.ErrActivityOutputLimit) ||
		errors.Is(err, worktree.ErrIgnoredCandidateFiles) ||
		errors.Is(err, worktree.ErrCandidateStagingRejected)
}
