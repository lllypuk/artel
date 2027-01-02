package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
)

func (w *ACPWorkers) runTechOp(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	claimed *store.ClaimedTechOp,
	lock *os.File,
	workspaces *RequestWorkspaces,
) error {
	if err := w.checkAdmission(); err != nil {
		return err
	}
	policy := store.TechOpPolicy{
		MaxReviewRounds: projectReviewMaxRounds(proj),
	}
	switch claimed.Op.Kind {
	case domain.TechOpKindCandidateCheck:
		return w.runCandidateCheckTechOp(ctx, snap, proj, claimed, lock, policy)
	case domain.TechOpKindCandidateReview:
		return w.runCandidateReviewTechOp(ctx, snap, proj, claimed, lock, workspaces, policy)
	default:
		return w.finishTechOpSafe(ctx, claimed, store.TechOpFinish{
			Status:    domain.TechOpStatusUnavailable,
			Summary:   fmt.Sprintf("unsupported technical operation kind %q", claimed.Op.Kind),
			ErrorCode: "unsupported_kind",
			Policy:    policy,
		})
	}
}

func (w *ACPWorkers) finishTechOpSafe(ctx context.Context, claimed *store.ClaimedTechOp, fin store.TechOpFinish) error {
	if ctx.Err() != nil {
		return nil
	}
	if err := w.checkAdmission(); err != nil {
		return err
	}
	_, err := w.Database.FinishTechOp(ctx, claimed.Op.ID, claimed.Op.Claim, fin)
	if err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return nil
		}
		return err
	}
	return nil
}

func (w *ACPWorkers) verifyTechOpDeliveryCheckBinding(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	claimed *store.ClaimedTechOp,
	rawCfg *acp.DeliveryChecksConfig,
) (string, error) {
	if w.Database == nil {
		return "", nil
	}
	binding, bound, err := w.Database.DispatchProjectACPBinding(ctx, claimed.ProjectID, claimed.Workspace.ProjectRoot)
	if errors.Is(err, store.ErrACPNoLongerReady) {
		return "project registration is archived or root changed before candidate check dispatch", nil
	}
	if err != nil {
		return "", err
	}
	if snap != nil {
		if expected, expectedBound := snap.Resolved.BoundProjects[claimed.ProjectID]; expectedBound {
			if !bound || !sameProjectACPBinding(binding, expected) {
				return "bound check profile or project binding changed before candidate check dispatch", nil
			}
		}
	}
	if !bound {
		return "", nil
	}
	if binding.CanonicalRoot != claimed.Workspace.ProjectRoot ||
		binding.RepoCommonDir != claimed.Workspace.RepoCommonDir ||
		acp.VerifyDeliveryChecksProfileBinding(rawCfg, binding) != nil {
		return "bound check profile or repository identity changed before candidate check dispatch", nil
	}
	_, matched, repoErr := verifyLiveBoundRepo(ctx, claimed.Workspace.ProjectRoot, binding)
	if repoErr != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "bound project repository could not be verified before candidate check dispatch", nil
	}
	if !matched {
		return "bound project repository identity changed before candidate check dispatch", nil
	}
	return "", nil
}

type preparedCandidateCheck struct {
	checkName      string
	spec           DeliveryUnitCheckSpec
	timeout        time.Duration
	profileVersion string
	gitBin         string
	protected      []string
}

func (w *ACPWorkers) prepareCandidateCheckTechOp(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	claimed *store.ClaimedTechOp,
	policy store.TechOpPolicy,
) (*preparedCandidateCheck, *store.TechOpFinish, error) {
	projChecks, ok := snap.DeliveryChecks[claimed.ProjectID]
	if !ok || proj.DeliveryChecks == nil {
		return nil, &store.TechOpFinish{
			Status:    domain.TechOpStatusUnavailable,
			Summary:   "delivery_checks profile is not configured for candidate_check",
			ErrorCode: "check_profile_unavailable",
			Policy:    policy,
		}, nil
	}
	checkName := strings.TrimSpace(claimed.Op.ProfileName)
	if checkName == "" {
		checkName = proj.DeliveryChecks.Default
	}
	if checkName == "" {
		checkName = projChecks.Default
	}
	spec, ok := projChecks.Checks[checkName]
	if !ok || !acp.ValidDeliveryCheckCommand(spec.Command) {
		return nil, &store.TechOpFinish{
			Status:    domain.TechOpStatusUnavailable,
			Summary:   fmt.Sprintf("delivery check %q is missing or invalid", checkName),
			ErrorCode: "check_profile_invalid",
			Policy:    policy,
		}, nil
	}
	timeout := projChecks.Timeout
	if timeout <= 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	if reason, bindErr := w.verifyTechOpDeliveryCheckBinding(ctx, snap, claimed, proj.DeliveryChecks); bindErr != nil {
		return nil, nil, bindErr
	} else if ctx.Err() != nil {
		return nil, nil, nil
	} else if reason != "" {
		return nil, &store.TechOpFinish{
			Status:    domain.TechOpStatusUnavailable,
			Summary:   reason,
			ErrorCode: "binding_changed",
			Policy:    policy,
		}, nil
	}
	profileVersion := acceptanceCheckConfigDigest(spec, timeout)
	if claimed.Op.ProfileVersion != "" && claimed.Op.ProfileVersion != profileVersion {
		return nil, &store.TechOpFinish{
			Status:    domain.TechOpStatusUnavailable,
			Summary:   fmt.Sprintf("delivery check profile %q changed after admission", checkName),
			ErrorCode: "check_profile_changed",
			Policy:    policy,
		}, nil
	}
	if err := w.Database.RecordTechOpProfile(ctx, claimed.Op.ID, claimed.Op.Claim, checkName, profileVersion); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	gitBin, err := resolveTrustedGitBinary()
	if err != nil {
		return nil, &store.TechOpFinish{
			Status:                 domain.TechOpStatusUnavailable,
			Summary:                "trusted git executable unavailable",
			ErrorCode:              "git_unavailable",
			ExpectedProfileName:    checkName,
			ExpectedProfileVersion: profileVersion,
			Policy:                 policy,
		}, nil
	}
	protected, err := collectProtectedRepoRoots(ctx, gitBin, claimed.Workspace.ProjectRoot, claimed.Workspace.WorktreePath, claimed.Workspace.RepoCommonDir)
	if err != nil {
		return nil, &store.TechOpFinish{
			Status:                 domain.TechOpStatusUnavailable,
			Summary:                "project repository roots could not be verified",
			ErrorCode:              "repo_roots_unverified",
			ExpectedProfileName:    checkName,
			ExpectedProfileVersion: profileVersion,
			Policy:                 policy,
		}, nil
	}
	if w.Paths.DataDir != "" {
		protected = append(protected, filepath.Clean(w.Paths.DataDir))
	}
	if w.Paths.TokenFile != "" {
		protected = append(protected, filepath.Clean(w.Paths.TokenFile))
	}
	return &preparedCandidateCheck{
		checkName:      checkName,
		spec:           spec,
		timeout:        timeout,
		profileVersion: profileVersion,
		gitBin:         gitBin,
		protected:      protected,
	}, nil, nil
}

func mapAcceptanceToTechOpFinish(acFin store.AcceptanceCheckFinish, profileName, profileVersion string, policy store.TechOpPolicy) store.TechOpFinish {
	fin := store.TechOpFinish{
		Summary:                acFin.Summary,
		ExpectedProfileName:    profileName,
		ExpectedProfileVersion: profileVersion,
		Policy:                 policy,
	}
	switch acFin.State {
	case domain.AcceptanceCheckPassed:
		fin.Status = domain.TechOpStatusPassed
	case domain.AcceptanceCheckFailed:
		fin.Status = domain.TechOpStatusFailed
		fin.ErrorCode = "check_failed"
		if len(acFin.Findings) > 0 {
			fin.Findings = acFin.Findings
		} else {
			fin.Findings = []domain.TechOpFinding{{Severity: "major", Title: "Candidate check failed", Message: acFin.Summary}}
		}
	case domain.AcceptanceCheckTimedOut:
		// Verifier timeout is an environment/execution bound rather than a
		// confirmed code defect; fail closed as unavailable without burning an
		// automatic rework turn.
		fin.Status = domain.TechOpStatusUnavailable
		fin.ErrorCode = "check_timed_out"
	case domain.AcceptanceCheckUnavailable:
		fin.Status = domain.TechOpStatusUnavailable
		fin.ErrorCode = "check_unavailable"
	default:
		// Infrastructure, snapshot-export, and pre-spawn supervisor errors are
		// verifier unavailability, not developer code failures.
		fin.Status = domain.TechOpStatusUnavailable
		fin.ErrorCode = "check_error"
	}
	return fin
}

func (w *ACPWorkers) runCandidateCheckTechOp(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	claimed *store.ClaimedTechOp,
	lock *os.File,
	policy store.TechOpPolicy,
) error {
	prep, earlyFin, err := w.prepareCandidateCheckTechOp(ctx, snap, proj, claimed, policy)
	if err != nil {
		return err
	}
	if earlyFin != nil {
		return w.finishTechOpSafe(ctx, claimed, *earlyFin)
	}
	if prep == nil {
		return nil
	}
	acFin, runErr := runIsolatedAcceptanceCheck(ctx, isolatedAcceptanceCheckInput{
		GitBin:        prep.gitBin,
		RepoDir:       claimed.Workspace.WorktreePath,
		RepoCommonDir: claimed.Workspace.RepoCommonDir,
		Revision:      claimed.Op.Revision,
		CheckID:       "candidate-check",
		CheckKind:     domain.AcceptanceCheckKindIntegration,
		Profile:       prep.checkName,
		Command:       prep.spec.Command,
		Isolation:     prep.spec.Isolation,
		Timeout:       prep.timeout,
		Protected:     prep.protected,
		CleanupLock:   lock,
	})
	if ctx.Err() != nil {
		return nil
	}
	if errors.Is(runErr, acp.ErrCleanupPending) {
		return runErr
	}
	if runErr != nil && acFin.State == "" {
		return runErr
	}
	return w.finishTechOpSafe(ctx, claimed, mapAcceptanceToTechOpFinish(acFin, prep.checkName, prep.profileVersion, policy))
}

func (w *ACPWorkers) verifyTechOpReviewBinding(
	ctx context.Context,
	claimed *store.ClaimedTechOp,
	cfg *acp.ReviewConfig,
) (string, error) {
	binding, bound, err := w.Database.ProjectACPBinding(ctx, claimed.ProjectID)
	if err != nil {
		return "", err
	}
	if !bound {
		if snap := w.Runtime.Snapshot(); snap != nil {
			if _, wasBound := snap.Resolved.BoundProjects[claimed.ProjectID]; wasBound {
				return "bound revmux profile or repository identity changed before candidate review dispatch", nil
			}
		}
		return "", nil
	}
	projRow, found, err := w.Database.Project(ctx, claimed.ProjectID)
	if err != nil {
		return "", err
	}
	if !found || projRow.Archived || projRow.RootPath != binding.CanonicalRoot || projRow.RootPath != claimed.Workspace.ProjectRoot {
		return "bound revmux profile or repository identity changed before candidate review dispatch", nil
	}
	if binding.CanonicalRoot != claimed.Workspace.ProjectRoot ||
		binding.RepoCommonDir != claimed.Workspace.RepoCommonDir ||
		acp.VerifyReviewProfileBinding(cfg, binding) != nil {
		return "bound revmux profile or repository identity changed before candidate review dispatch", nil
	}
	_, matched, repoErr := verifyLiveBoundRepo(ctx, claimed.Workspace.ProjectRoot, binding)
	if repoErr != nil {
		if ctx.Err() != nil {
			return "", nil
		}
		return "bound revmux profile or repository identity changed before candidate review dispatch", nil
	}
	if !matched {
		return "bound revmux profile or repository identity changed before candidate review dispatch", nil
	}
	return "", nil
}

type preparedCandidateReview struct {
	cfg            *acp.ReviewConfig
	reviewsRoot    string
	workdir        string
	protectedRoots []string
	profileName    string
	profileVersion string
	taskSlug       string
}

func unavailableTechOpFinish(code, summary string, policy store.TechOpPolicy) *store.TechOpFinish {
	return &store.TechOpFinish{
		Status:         domain.TechOpStatusUnavailable,
		BudgetConsumed: false,
		Summary:        summary,
		ErrorCode:      code,
		Policy:         policy,
	}
}

func (w *ACPWorkers) preflightCandidateReviewStatic(ctx context.Context, cfg *acp.ReviewConfig, claimed *store.ClaimedTechOp, policy store.TechOpPolicy) (string, *store.TechOpFinish, error) {
	if cfg == nil {
		return "", unavailableTechOpFinish("review_profile_missing", "trusted revmux configuration is missing for candidate_review", policy), nil
	}
	if reason, bindErr := w.verifyTechOpReviewBinding(ctx, claimed, cfg); bindErr != nil {
		return "", nil, bindErr
	} else if ctx.Err() != nil {
		return "", nil, nil
	} else if reason != "" {
		return "", unavailableTechOpFinish("binding_changed", reason, policy), nil
	}
	reviewsRoot := ReviewsRoot(w.Paths.DataDir)
	if !w.safeRoots(claimed.Workspace.WorktreePath, cfg.Home) ||
		!w.safeRoots(cfg.ConfigDir, cfg.Home) ||
		!w.safeReviewsRoot(reviewsRoot) {
		return "", unavailableTechOpFinish("review_paths_unsafe", "review configuration or workspace path is unsafe or overlaps daemon state", policy), nil
	}
	if errCode, msg := checkExecutable(cfg.Binary, "revmux"); errCode != "" {
		return "", unavailableTechOpFinish("review_binary_unavailable", msg, policy), nil
	}
	return reviewsRoot, nil, nil
}

func (w *ACPWorkers) prepareCandidateReviewTechOp(
	ctx, reviewCtx context.Context,
	snap *ACPRuntimeSnapshot,
	cfg *acp.ReviewConfig,
	claimed *store.ClaimedTechOp,
	workspaces *RequestWorkspaces,
	policy store.TechOpPolicy,
) (*preparedCandidateReview, *store.TechOpFinish, error) {
	reviewsRoot, earlyFin, err := w.preflightCandidateReviewStatic(ctx, cfg, claimed, policy)
	if err != nil || earlyFin != nil || reviewsRoot == "" {
		return nil, earlyFin, err
	}
	verifiedCards := []domain.VerifiedCard{{
		CardID:   claimed.Op.CardID,
		Version:  claimed.Op.CardVersion,
		Revision: claimed.Op.Revision,
	}}
	verified, err := workspaces.VerifyReviewTarget(reviewCtx, claimed.Workspace, claimed.Op.Revision, verifiedCards)
	if ctx.Err() != nil {
		return nil, nil, nil
	}
	if err != nil {
		return nil, unavailableTechOpFinish("review_target_invalid", SafeWorkspaceReason(err), policy), nil
	}
	protectedRoots, preLaunchReason, err := w.reviewDispatchPaths(reviewCtx, snap, claimed.ProjectID, verified.Binding, reviewsRoot, cfg)
	if ctx.Err() != nil {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if preLaunchReason != "" {
		return nil, unavailableTechOpFinish("binding_changed", preLaunchReason, policy), nil
	}
	profileName := cfg.InitialProfile
	if profileName == "" {
		profileName = acp.DefaultReviewInitialProfile
	}
	if claimed.UsedReviewRounds >= 3 && cfg.ConfirmProfile != "" {
		profileName = cfg.ConfirmProfile
	}
	profileVersion := cfg.Version()
	if err := w.Database.RecordTechOpProfile(ctx, claimed.Op.ID, claimed.Op.Claim, profileName, profileVersion); err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "conflict" {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	taskSlug := "artel-techop-" + claimed.Op.ID
	if len(claimed.Op.ID) >= 8 {
		taskSlug = "artel-techop-" + claimed.Op.ID[:8]
	}
	return &preparedCandidateReview{
		cfg:            cfg,
		reviewsRoot:    reviewsRoot,
		workdir:        verified.Binding.WorktreePath,
		protectedRoots: protectedRoots,
		profileName:    profileName,
		profileVersion: profileVersion,
		taskSlug:       taskSlug,
	}, nil, nil
}

func mapRevmuxToTechOpFinish(res revmuxrun.RunResult, budgetSpent bool, profileName, profileVersion string, policy store.TechOpPolicy) store.TechOpFinish {
	if !budgetSpent && res.Outcome != revmuxrun.OutcomePassed && res.Outcome != revmuxrun.OutcomeFailed {
		reason := strings.TrimSpace(res.Reason)
		if reason == "" {
			reason = "candidate review preparation failed before spawn"
		}
		return store.TechOpFinish{
			Status:                 domain.TechOpStatusUnavailable,
			BudgetConsumed:         false,
			Summary:                reason,
			ErrorCode:              "review_pre_spawn_unavailable",
			ExpectedProfileName:    profileName,
			ExpectedProfileVersion: profileVersion,
			Policy:                 policy,
		}
	}
	fin := store.TechOpFinish{
		BudgetConsumed:         budgetSpent,
		ExpectedProfileName:    profileName,
		ExpectedProfileVersion: profileVersion,
		Policy:                 policy,
	}
	switch res.Outcome {
	case revmuxrun.OutcomePassed:
		fin.Status = domain.TechOpStatusPassed
		fin.Summary = "candidate review passed (pre-close final review still required)"
	case revmuxrun.OutcomeFailed:
		fin.Status = domain.TechOpStatusFailed
		fin.ErrorCode = "review_failed"
		fin.Summary = fmt.Sprintf("candidate review found %d gating finding(s)", res.GatingCount)
		fin.Findings = convertRevmuxFindingsToTechOp(res.Findings)
		fin.GatingCount = res.GatingCount
		fin.FindingsTruncated = res.FindingsTruncated
	case revmuxrun.OutcomeDegraded:
		fin.Status = domain.TechOpStatusFailed
		fin.Degraded = true
		fin.ErrorCode = "review_degraded"
		fin.Summary = strings.TrimSpace(res.Reason)
		if fin.Summary == "" {
			fin.Summary = "candidate review returned degraded results"
		}
	default:
		fin.Status = domain.TechOpStatusFailed
		fin.Degraded = true
		fin.ErrorCode = "review_error"
		if res.Diagnostic != nil && res.Diagnostic.Category == domain.RequestReviewDiagnosticSynthesisFailed {
			fin.ErrorCode = "review_synthesis_failed"
		}
		fin.Summary = strings.TrimSpace(res.Reason)
		if fin.Summary == "" {
			fin.Summary = "candidate review execution error"
		}
	}
	return fin
}

func (w *ACPWorkers) runCandidateReviewTechOp(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	claimed *store.ClaimedTechOp,
	lock *os.File,
	workspaces *RequestWorkspaces,
	policy store.TechOpPolicy,
) error {
	timeout := reviewTimeout(proj.Review)
	reviewCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	prep, earlyFin, err := w.prepareCandidateReviewTechOp(ctx, reviewCtx, snap, proj.Review, claimed, workspaces, policy)
	if err != nil {
		return err
	}
	if earlyFin != nil {
		return w.finishTechOpSafe(ctx, claimed, *earlyFin)
	}
	if prep == nil {
		return nil
	}

	var (
		dispatchErr      error
		budgetSpent      atomic.Bool
		budgetClaimLost  atomic.Bool
		budgetPersistErr error
	)
	baseRevision := claimed.Workspace.BaseRevision
	if claimed.BaseRevision != "" {
		baseRevision = claimed.BaseRevision
	}
	res := runRevmux(reviewCtx, buildRevmuxRunConfig(prep.cfg, timeout), revmuxrun.RunInput{
		BeforeCommand: w.reviewCommandGuard(snap, claimed.ProjectID, &dispatchErr),
		BeforeReviewLaunch: func(launchCtx context.Context) error {
			if launchCtx.Err() != nil {
				return launchCtx.Err()
			}
			if err := w.Database.MarkTechOpBudgetConsumed(launchCtx, claimed.Op.ID, claimed.Op.Claim); err != nil {
				var dErr *domain.Error
				if errors.As(err, &dErr) && dErr.Code == "conflict" {
					budgetClaimLost.Store(true)
				} else if launchCtx.Err() == nil && ctx.Err() == nil {
					budgetPersistErr = err
				}
				return err
			}
			budgetSpent.Store(true)
			return nil
		},
		RequestID:         claimed.Op.RequestID,
		Branch:            claimed.Workspace.Branch,
		BaseRevision:      baseRevision,
		HeadRevision:      claimed.Op.Revision,
		RevmuxTask:        prep.taskSlug,
		RevmuxRun:         fmt.Sprintf("a%02d", claimed.Op.AttemptNo),
		Profile:           prep.profileName,
		MaxRounds:         max(policy.MaxReviewRounds, claimed.EffectiveMaxReviewRounds),
		Workdir:           prep.workdir,
		ReviewsRoot:       prep.reviewsRoot,
		ProtectedRoots:    prep.protectedRoots,
		Goal:              claimed.Request.Goal,
		ReviewPolicy:      claimed.Request.EffectiveReviewPolicy(),
		TaskContract:      claimed.TaskContract,
		IsCandidateReview: true,
		Verification:      "candidate_review tech op",
		CleanupLock:       lock,
	})
	if reviewErr := errors.Join(reviewCleanupPendingErr(res), dispatchErr, budgetPersistErr); reviewErr != nil {
		return reviewErr
	}
	if budgetClaimLost.Load() || ctx.Err() != nil {
		return nil
	}
	spent := budgetSpent.Load()
	if res.PreSpawnFailed {
		spent = false
	}
	return w.finishTechOpSafe(ctx, claimed, mapRevmuxToTechOpFinish(res, spent, prep.profileName, prep.profileVersion, policy))
}

func convertRevmuxFindingsToTechOp(in []domain.RequestReviewFinding) []domain.TechOpFinding {
	if len(in) == 0 {
		return nil
	}
	out := make([]domain.TechOpFinding, 0, len(in))
	for _, f := range in {
		msg := strings.TrimSpace(f.Body)
		if f.Title != "" && msg != "" {
			msg = strings.TrimSpace(f.Title) + ": " + msg
		} else if msg == "" {
			msg = strings.TrimSpace(f.Title)
		}
		if msg == "" {
			msg = "review finding"
		}
		out = append(out, domain.TechOpFinding{
			FindingID: strings.TrimSpace(f.ID),
			Severity:  f.Severity,
			File:      f.File,
			Line:      f.Line,
			Title:     f.Title,
			Body:      f.Body,
			Reason:    f.Reason,
			Sources:   slices.Clone(f.Sources),
			Lenses:    slices.Clone(f.Lenses),
			Message:   msg,
		})
	}
	return out
}
