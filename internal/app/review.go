package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
)

var runRevmux = revmuxrun.Run

func reviewCleanupPendingErr(res revmuxrun.RunResult) error {
	if res.Outcome != revmuxrun.OutcomeCleanupPending && !errors.Is(res.Err, acp.ErrCleanupPending) {
		return nil
	}
	if res.Err != nil {
		return res.Err
	}
	return acp.ErrCleanupPending
}

func projectReviewMaxRounds(p acp.Project) int {
	if p.Review != nil && p.Review.MaxRounds > 0 {
		return p.Review.MaxRounds
	}
	return store.DefaultReviewMaxRounds
}

func reviewTimeout(cfg *acp.ReviewConfig) time.Duration {
	if cfg != nil && cfg.TimeoutSeconds > 0 {
		return time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return time.Duration(acp.DefaultReviewTimeoutSeconds) * time.Second
}

func reviewOptionalDuration(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

func buildRevmuxRunConfig(cfg *acp.ReviewConfig, timeout time.Duration) revmuxrun.Config {
	return revmuxrun.Config{
		Binary:       cfg.Binary,
		ConfigDir:    cfg.ConfigDir,
		Home:         cfg.Home,
		PathDirs:     cfg.PathDirs,
		Timeout:      timeout,
		IdleTimeout:  reviewOptionalDuration(cfg.IdleTimeoutSeconds),
		HardTimeout:  reviewOptionalDuration(cfg.HardTimeoutSeconds),
		AgyBin:       cfg.AgyBin,
		CodexSandbox: cfg.CodexSandbox,
	}
}

// ProjectReviewMaxRoundsMap returns the configured revmux max_rounds per
// project from a resolved ACP runtime snapshot for startup reconciliation.
func ProjectReviewMaxRoundsMap(snap *ACPRuntimeSnapshot) map[string]int {
	if snap == nil || len(snap.Resolved.Config.Projects) == 0 {
		return nil
	}
	out := make(map[string]int, len(snap.Resolved.Config.Projects))
	for id, proj := range snap.Resolved.Config.Projects {
		if proj.Review != nil && proj.Review.MaxRounds > 0 {
			out[id] = proj.Review.MaxRounds
		}
	}
	return out
}

func reviewAppliedLimitsFromConfig(cfg *acp.ReviewConfig, maxRounds int) *domain.RequestReviewAppliedLimits {
	limits := &domain.RequestReviewAppliedLimits{
		TimeoutSeconds: int(reviewTimeout(cfg) / time.Second),
		MaxRounds:      maxRounds,
	}
	if cfg != nil {
		if cfg.IdleTimeoutSeconds > 0 {
			limits.IdleTimeoutSeconds = cfg.IdleTimeoutSeconds
			limits.IdleTimeoutSource = "flag"
		}
		if cfg.HardTimeoutSeconds > 0 {
			limits.HardTimeoutSeconds = cfg.HardTimeoutSeconds
			limits.HardTimeoutSource = "flag"
		}
	}
	return limits
}

func preflightReviewDiagnostic(cfg *acp.ReviewConfig, maxRounds int) *domain.RequestReviewDiagnostic {
	return &domain.RequestReviewDiagnostic{
		Category:      domain.RequestReviewDiagnosticPreflightFailed,
		Stage:         "preflight",
		ReasonCode:    "preflight_error",
		AppliedLimits: reviewAppliedLimitsFromConfig(cfg, maxRounds),
		NextStep:      "fix_config_and_retry",
	}
}

func (w *ACPWorkers) safeReviewsRoot(reviewsRoot string) bool {
	if reviewsRoot == "" || !filepath.IsAbs(reviewsRoot) || filepath.Clean(reviewsRoot) != reviewsRoot {
		return false
	}
	if within(w.Paths.DataDir, reviewsRoot) || within(reviewsRoot, w.Paths.DataDir) || within(reviewsRoot, w.Paths.TokenFile) {
		return false
	}
	if local.CheckNoSymlinks(reviewsRoot) != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(reviewsRoot); err == nil && resolved != reviewsRoot {
		return false
	}
	return true
}

func toStoreReviewFinish(res revmuxrun.RunResult) store.ReviewFinish {
	var exitCode *int
	if res.ExitCode >= 0 {
		code := res.ExitCode
		exitCode = &code
	}
	findings := res.Findings
	if findings == nil {
		findings = []domain.RequestReviewFinding{}
	}
	finish := store.ReviewFinish{
		ExitCode:          exitCode,
		GatePassed:        res.GatePassed,
		GatingCount:       res.GatingCount,
		Sources:           res.Sources,
		Findings:          findings,
		OpenQuestions:     res.OpenQuestions,
		FindingsTruncated: res.FindingsTruncated,
		Diagnostic:        res.Diagnostic,
		Telemetry:         res.Telemetry,
		StopReason:        res.Reason,
	}
	switch res.Outcome {
	case revmuxrun.OutcomePassed:
		finish.State = domain.RequestReviewPassed
	case revmuxrun.OutcomeFailed:
		finish.State = domain.RequestReviewFailed
	case revmuxrun.OutcomeDegraded:
		finish.State = domain.RequestReviewDegraded
	default:
		finish.State = domain.RequestReviewError
	}
	return finish
}

func (w *ACPWorkers) finishReviewDirect(ctx context.Context, claimed *store.ClaimedReview, finish store.ReviewFinish, maxRounds int) error {
	if err := w.checkAdmission(); err != nil {
		return err
	}
	var err error
	if claimed.CardID != "" {
		_, err = w.Database.FinishCardReview(ctx, claimed, finish, maxRounds)
	} else {
		_, err = w.Database.FinishReview(ctx, claimed, finish, maxRounds)
	}
	if errors.Is(err, store.ErrReviewClaimMismatch) {
		return nil
	}
	return err
}

func (w *ACPWorkers) verifyReviewBinding(ctx context.Context, claimed *store.ClaimedReview, cfg *acp.ReviewConfig) (string, error) {
	binding, bound, err := w.Database.ProjectACPBinding(ctx, claimed.ProjectID)
	if err != nil {
		return "", err
	}
	if !bound {
		if snap := w.Runtime.Snapshot(); snap != nil {
			if _, wasBound := snap.Resolved.BoundProjects[claimed.ProjectID]; wasBound {
				return "bound revmux profile or repository identity changed before dispatch", nil
			}
		}
		return "", nil
	}
	projRow, found, err := w.Database.Project(ctx, claimed.ProjectID)
	if err != nil {
		return "", err
	}
	if !found || projRow.Archived || projRow.RootPath != binding.CanonicalRoot || projRow.RootPath != claimed.Workspace.ProjectRoot {
		return "bound revmux profile or repository identity changed before dispatch", nil
	}
	if binding.CanonicalRoot != claimed.Workspace.ProjectRoot ||
		binding.RepoCommonDir != claimed.Workspace.RepoCommonDir ||
		acp.VerifyReviewProfileBinding(cfg, binding) != nil {
		return "bound revmux profile or repository identity changed before dispatch", nil
	}
	_, matched, repoErr := verifyLiveBoundRepo(ctx, claimed.Workspace.ProjectRoot, binding)
	if repoErr != nil {
		if ctx.Err() != nil {
			return "", nil
		}
		return "bound revmux profile or repository identity changed before dispatch", nil
	}
	if !matched {
		return "bound revmux profile or repository identity changed before dispatch", nil
	}
	return "", nil
}

func (w *ACPWorkers) verifyReviewBoundaryPaths(ctx context.Context, projectRoot, worktreePath, repoCommonDir, reviewsRoot string, cfg *acp.ReviewConfig) ([]string, string) {
	repoRoots, err := collectRepositoryBoundaryRoots(ctx, projectRoot, worktreePath, repoCommonDir)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ""
		}
		return nil, "project repository worktree roots could not be verified"
	}
	worktreesRoot := filepath.Clean(w.Paths.DataDir) + ".worktrees"
	revCheck := verifyReviewPathsWithRoots(w.Paths, projectRoot, repoCommonDir, worktreesRoot, reviewsRoot, cfg, repoRoots)
	if revCheck.Status != CheckPass {
		return nil, firstIssueMessage(revCheck.Issues, "review configuration or workspace path is unsafe or overlaps daemon state")
	}
	protected := deduplicateCleanPaths(append(
		nonEmptyPaths(projectRoot, repoCommonDir, w.Paths.DataDir, w.Paths.TokenFile, worktreesRoot),
		repoRoots...,
	))
	return protected, ""
}

func (w *ACPWorkers) preflightReview(ctx context.Context, claimed *store.ClaimedReview, cfg *acp.ReviewConfig) (reviewsRoot, stopReason string, err error) {
	if err := w.checkAdmission(); err != nil {
		return "", "", err
	}
	if reason, checkErr := w.verifyReviewBinding(ctx, claimed, cfg); checkErr != nil {
		return "", "", checkErr
	} else if ctx.Err() != nil {
		return "", "", nil
	} else if reason != "" {
		return "", reason, nil
	}
	if err := w.checkAdmission(); err != nil {
		return "", "", err
	}
	if cfg == nil {
		return "", "trusted revmux configuration is missing for project", nil
	}
	reviewsRoot = ReviewsRoot(w.Paths.DataDir)
	if !w.safeRoots(claimed.Workspace.WorktreePath, cfg.Home) ||
		!w.safeRoots(cfg.ConfigDir, cfg.Home) ||
		!w.safeReviewsRoot(reviewsRoot) {
		return "", "review configuration or workspace path is unsafe or overlaps daemon state", nil
	}
	if _, reason := w.verifyReviewBoundaryPaths(ctx, claimed.Workspace.ProjectRoot, claimed.Workspace.WorktreePath, claimed.Workspace.RepoCommonDir, reviewsRoot, cfg); ctx.Err() != nil {
		return "", "", nil
	} else if reason != "" {
		return "", reason, nil
	}
	return reviewsRoot, "", nil
}

func (w *ACPWorkers) reviewDispatchPaths(ctx context.Context, snap *ACPRuntimeSnapshot, id string, ws store.RequestWorkspace, reviewsRoot string, cfg *acp.ReviewConfig) ([]string, string, error) {
	roots, reason := w.verifyReviewBoundaryPaths(ctx, ws.ProjectRoot, ws.WorktreePath, ws.RepoCommonDir, reviewsRoot, cfg)
	if reason != "" {
		return nil, reason, nil
	}
	if err := w.checkAdmission(); err != nil {
		return nil, "", err
	}
	current, err := w.dispatchBindingCurrent(ctx, snap, id)
	switch {
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		return nil, "review timed out before dispatch", nil
	case err != nil:
		return nil, "", err
	case !current:
		return nil, "bound revmux project changed before dispatch", nil
	}
	return roots, "", nil
}

// Runner preparation spans Git queries and multiple supervised commands.
// Recheck daemon ownership and the claimed registration before each one.
func (w *ACPWorkers) reviewCommandGuard(snap *ACPRuntimeSnapshot, id string, fatal *error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := w.checkAdmission(); err != nil {
			*fatal = err
			return err
		}
		current, err := w.dispatchBindingCurrent(ctx, snap, id)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
				*fatal = err
			}
			return err
		}
		if !current {
			return errors.New("review registration changed")
		}
		return ctx.Err()
	}
}

func (w *ACPWorkers) runReview(ctx context.Context, snap *ACPRuntimeSnapshot, claimed *store.ClaimedReview, cfg *acp.ReviewConfig, lock *os.File, workspaces *RequestWorkspaces) error {
	maxRounds := store.DefaultReviewMaxRounds
	if cfg != nil && cfg.MaxRounds > 0 {
		maxRounds = cfg.MaxRounds
	}
	reviewsRoot, stopReason, err := w.preflightReview(ctx, claimed, cfg)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	if stopReason != "" {
		return w.finishReviewDirect(ctx, claimed, store.ReviewFinish{
			State:      domain.RequestReviewError,
			Findings:   []domain.RequestReviewFinding{},
			Diagnostic: preflightReviewDiagnostic(cfg, maxRounds),
			StopReason: stopReason,
		}, maxRounds)
	}

	timeout := reviewTimeout(cfg)
	reviewCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	verified, err := workspaces.VerifyReviewTarget(reviewCtx, claimed.Workspace, claimed.Review.HeadRevision, claimed.Review.Cards)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return w.finishReviewDirect(ctx, claimed, store.ReviewFinish{
			State:      domain.RequestReviewError,
			Findings:   []domain.RequestReviewFinding{},
			Diagnostic: preflightReviewDiagnostic(cfg, maxRounds),
			StopReason: SafeWorkspaceReason(err),
		}, maxRounds)
	}
	protectedRoots, preLaunchReason, err := w.reviewDispatchPaths(reviewCtx, snap, claimed.ProjectID, verified.Binding, reviewsRoot, cfg)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return err
	}
	if preLaunchReason != "" {
		return w.finishReviewDirect(ctx, claimed, store.ReviewFinish{
			State:      domain.RequestReviewError,
			Findings:   []domain.RequestReviewFinding{},
			Diagnostic: preflightReviewDiagnostic(cfg, maxRounds),
			StopReason: preLaunchReason,
		}, maxRounds)
	}

	var dispatchErr error
	res := runRevmux(reviewCtx, buildRevmuxRunConfig(cfg, timeout), revmuxrun.RunInput{
		BeforeCommand:  w.reviewCommandGuard(snap, claimed.ProjectID, &dispatchErr),
		RequestID:      claimed.Review.RequestID,
		Branch:         claimed.Workspace.Branch,
		BaseRevision:   claimed.Review.BaseRevision,
		HeadRevision:   claimed.Review.HeadRevision,
		RevmuxTask:     claimed.Review.RevmuxTask,
		RevmuxRun:      claimed.Review.RevmuxRun,
		Profile:        claimed.Review.Profile,
		MaxRounds:      claimed.TaskMaxRounds,
		Workdir:        verified.Binding.WorktreePath,
		ReviewsRoot:    reviewsRoot,
		ProtectedRoots: protectedRoots,
		Goal:           claimed.RequestGoal,
		ReviewPolicy:   claimed.ReviewPolicy,
		TaskContract:   claimed.TaskContract,
		Verification:   claimed.Review.Verification,
		CardTitles:     claimed.CardTitles,
		CleanupLock:    lock,
	})
	if reviewErr := errors.Join(reviewCleanupPendingErr(res), dispatchErr); reviewErr != nil {
		return reviewErr
	}
	if ctx.Err() != nil {
		// Leave the review running in SQLite so startup RecoverReviews reconciles it.
		return nil
	}

	finish := toStoreReviewFinish(res)
	if finish.State != domain.RequestReviewPassed {
		return w.finishReviewDirect(ctx, claimed, finish, maxRounds)
	}
	return w.finishPassedReviewWithVerify(ctx, workspaces, claimed, finish, maxRounds)
}

func (w *ACPWorkers) finishPassedReviewWithVerify(
	ctx context.Context,
	workspaces *RequestWorkspaces,
	claimed *store.ClaimedReview,
	finish store.ReviewFinish,
	maxRounds int,
) error {
	var storeErr error
	verifyErr, lockErr := workspaces.FinishVerifiedReview(ctx, claimed.Workspace, claimed.Review.HeadRevision, claimed.Review.Cards, func() error {
		if err := w.checkAdmission(); err != nil {
			storeErr = err
			return err
		}
		if claimed.CardID != "" {
			_, storeErr = w.Database.FinishCardReview(ctx, claimed, finish, maxRounds)
		} else {
			_, storeErr = w.Database.FinishReview(ctx, claimed, finish, maxRounds)
		}
		return storeErr
	})
	if ctx.Err() != nil {
		return nil
	}
	if verifyErr != nil {
		return w.finishReviewDirect(ctx, claimed, store.ReviewFinish{
			State:      domain.RequestReviewError,
			ExitCode:   finish.ExitCode,
			Findings:   []domain.RequestReviewFinding{},
			Telemetry:  finish.Telemetry,
			StopReason: SafeWorkspaceReason(verifyErr),
		}, maxRounds)
	}
	if errors.Is(storeErr, store.ErrReviewClaimMismatch) {
		return nil
	}
	if storeErr != nil {
		return storeErr
	}
	if lockErr != nil {
		return w.finishReviewDirect(ctx, claimed, store.ReviewFinish{
			State:      domain.RequestReviewError,
			ExitCode:   finish.ExitCode,
			Findings:   []domain.RequestReviewFinding{},
			Telemetry:  finish.Telemetry,
			StopReason: SafeWorkspaceReason(lockErr),
		}, maxRounds)
	}
	return nil
}
