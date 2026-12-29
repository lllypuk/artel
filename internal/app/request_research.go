package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

type preparedRequestResearch struct {
	headSHA            string
	repoCommonDir      string
	resolvedLaunch     acp.ResolvedLaunch
	blockedLaunchPaths []string
	expectedBinding    *domain.ProjectACPBinding
}

func (w *ACPWorkers) runRequestResearch(
	ctx context.Context,
	instance string,
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	work *store.ClaimedRequestResearch,
	claimedRepoDir string,
	lock *os.File,
	workspaces *RequestWorkspaces,
) error {
	if err := w.checkAdmission(); err != nil {
		return err
	}
	prep, reasonCode, fatalErr := w.preflightRequestResearch(ctx, instance, snap, proj, work, claimedRepoDir, workspaces)
	if fatalErr != nil {
		return fatalErr
	}
	if ctx.Err() != nil {
		return nil
	}
	if reasonCode != "" {
		if err := w.checkAdmission(); err != nil {
			return err
		}
		return w.failRequestResearchDetached(work, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, reasonCode)
	}

	timeout := DefaultResearchTimeout
	if sec := snap.Resolved.Config.TurnTimeoutSeconds; sec > 0 {
		timeout = time.Duration(sec) * time.Second
		if timeout > MaxResearchTimeout {
			timeout = MaxResearchTimeout
		}
	}
	exec := &ResearchExecutor{
		DataDir:                w.Paths.DataDir,
		ForbiddenRoots:         snap.ForbiddenRoots,
		PrivateReadDeniedPaths: ResearchPrivateDeniedPaths(w.Paths, instance, snap.Resolved.Config),
		CleanupLock:            lock,
		LockProject:            workspaces.lockPath,
	}

	promptStarted := false
	var admissionErr error
	outcome, err := exec.Run(ctx, ResearchRequest{
		ProjectRoot:           work.Workspace,
		ExpectedRepoCommonDir: prep.repoCommonDir,
		PinnedSHA:             prep.headSHA,
		Profile:               *proj.Research.Profile,
		Executable:            prep.resolvedLaunch.Executable,
		Dependencies:          prep.resolvedLaunch.Dependencies,
		Mode:                  acp.ResearchNative,
		SandboxOption:         proj.Research.SandboxOption,
		BlockedLaunchPaths:    prep.blockedLaunchPaths,
		Prompt:                buildRequestResearchPrompt(work, prep.headSHA),
		Timeout:               timeout,
		MaxOutputBytes:        domain.RequestProposalMaxTextBytes,
		BeforeLaunch: func() error {
			if admErr := w.checkAdmission(); admErr != nil {
				admissionErr = admErr
				return admErr
			}
			return nil
		},
		BeforePrompt: func(beforeCtx context.Context, _ string, _ acp.SessionInfo) error {
			if admErr := w.checkAdmission(); admErr != nil {
				admissionErr = admErr
				return admErr
			}
			if startErr := w.Database.StartRequestResearchPrompt(beforeCtx, work.OperationID, work.Claim, prep.headSHA, prep.repoCommonDir, prep.expectedBinding); startErr != nil {
				return startErr
			}
			promptStarted = true
			return nil
		},
	})
	return w.finalizeRequestResearchRun(ctx, work, outcome, err, admissionErr, promptStarted)
}

func (w *ACPWorkers) finalizeRequestResearchRun(
	ctx context.Context,
	work *store.ClaimedRequestResearch,
	outcome ResearchOutcome,
	runErr, admissionErr error,
	promptStarted bool,
) error {
	if admissionErr != nil {
		return admissionErr
	}
	if err := w.checkAdmission(); err != nil {
		return err
	}
	if runErr != nil {
		// Retain the active claim while descendant cleanup is still pending.
		if errors.Is(runErr, acp.ErrCleanupPending) {
			return runErr
		}
		// On daemon shutdown leave the durable setup/running state for startup recovery.
		if ctx.Err() != nil {
			return nil
		}
		fromState := domain.BackgroundOperationSetup
		if promptStarted {
			fromState = domain.BackgroundOperationRunning
		}
		toState, reasonCode := classifyRequestResearchFailure(runErr, outcome, promptStarted)
		return w.failRequestResearchDetached(work, fromState, toState, reasonCode)
	}
	if ctx.Err() != nil {
		return nil
	}
	if _, err := w.Database.CompleteRequestResearch(ctx, work.OperationID, work.Claim, outcome.BaseRevision, outcome.RepoCommonDir, outcome.Output); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if admErr := w.checkAdmission(); admErr != nil {
			return admErr
		}
		return w.failRequestResearchDetached(work, domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, "research_proposal_commit_failed")
	}
	return nil
}

func (w *ACPWorkers) resolveResearchTargetHead(ctx context.Context, requestID, claimedRepoDir, liveHead string) (string, bool) {
	pinnedRev, pinnedCommonDir, pinned, pinErr := w.Database.RequestPinnedBase(ctx, requestID)
	if pinErr != nil {
		return "", false
	}
	if !pinned {
		return liveHead, true
	}
	if pinnedCommonDir != "" && pinnedCommonDir != claimedRepoDir {
		return "", false
	}
	return pinnedRev, true
}

func (w *ACPWorkers) preflightRequestResearch(
	ctx context.Context,
	instance string,
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	work *store.ClaimedRequestResearch,
	claimedRepoDir string,
	workspaces *RequestWorkspaces,
) (preparedRequestResearch, string, error) {
	cfg := proj.Research
	if cfg == nil || cfg.EffectiveMode() != acp.ResearchNative || !cfg.ValidNative() {
		return preparedRequestResearch{}, "research_profile_missing", nil
	}
	if strings.TrimSpace(claimedRepoDir) == "" {
		return preparedRequestResearch{}, "research_repo_unready", nil
	}
	expectedBinding, bindReason, err := w.verifyResearchDispatchBinding(ctx, snap, proj, work, claimedRepoDir)
	if err != nil || bindReason != "" {
		return preparedRequestResearch{}, bindReason, err
	}
	insp := workspaces.currentManager().InspectProjectWithTrustedGit(ctx, work.Workspace)
	if ctx.Err() != nil {
		return preparedRequestResearch{}, "", nil
	}
	if !insp.GitRepository || !insp.HeadCommitPresent || !domain.ValidGitRevision(insp.HeadRevision) ||
		strings.TrimSpace(insp.RepoCommonDir) == "" || insp.RepoCommonDir != claimedRepoDir {
		return preparedRequestResearch{}, "research_repo_unready", nil
	}
	researchHead, headOK := w.resolveResearchTargetHead(ctx, work.RequestID, claimedRepoDir, insp.HeadRevision)
	if !headOK {
		return preparedRequestResearch{}, "research_repo_unready", nil
	}
	boundaryRoots, blockedLaunchPaths, err := resolveResearchRepoBoundaryRoots(ctx, snap, work.ProjectID, work.Workspace, claimedRepoDir)
	if err != nil {
		if ctx.Err() != nil {
			return preparedRequestResearch{}, "", nil
		}
		return preparedRequestResearch{}, "research_boundary_invalid", nil
	}
	readiness := NewProjectReadinessWithRuntime(w.Database, w.Paths, instance, w.Runtime)
	resolvedLaunch, err := readiness.checkNativeResearchProfileWithSnapshot(
		snap, work.ProjectID, proj, work.Workspace, claimedRepoDir, w.Paths.DataDir+".worktrees", boundaryRoots, blockedLaunchPaths,
	)
	if err != nil {
		return preparedRequestResearch{}, "research_profile_invalid", nil
	}
	mainCheckout, ok := CanonicalMainCheckoutPath(work.Workspace, claimedRepoDir, insp.MainWorktreeRoot)
	if !ok {
		mainCheckout = ""
	}
	if err := ValidateNativeResearchPolicyFile(*cfg, mainCheckout); err != nil {
		return preparedRequestResearch{}, "research_policy_invalid", nil
	}
	return preparedRequestResearch{
		headSHA:            researchHead,
		repoCommonDir:      claimedRepoDir,
		resolvedLaunch:     resolvedLaunch,
		blockedLaunchPaths: blockedLaunchPaths,
		expectedBinding:    expectedBinding,
	}, "", nil
}

func (w *ACPWorkers) verifyResearchDispatchBinding(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	work *store.ClaimedRequestResearch,
	claimedRepoDir string,
) (*domain.ProjectACPBinding, string, error) {
	if w.Database == nil {
		return nil, "", nil
	}
	binding, bound, err := w.Database.DispatchProjectACPBinding(ctx, work.ProjectID, work.Workspace)
	if errors.Is(err, store.ErrACPNoLongerReady) {
		return nil, "research_project_unready", nil
	}
	if err != nil {
		return nil, "", err
	}
	if snap != nil {
		if expected, expectedBound := snap.Resolved.BoundProjects[work.ProjectID]; expectedBound {
			if !bound || !sameProjectACPBinding(binding, expected) {
				return nil, "research_binding_changed", nil
			}
		}
	}
	if !bound {
		return nil, "", nil
	}
	if binding.CanonicalRoot != work.Workspace ||
		binding.RepoCommonDir != claimedRepoDir ||
		acp.VerifyResearchProfileBinding(proj, binding) != nil {
		return nil, "research_binding_changed", nil
	}
	_, matched, repoErr := verifyLiveBoundRepo(ctx, work.Workspace, binding)
	if repoErr != nil {
		if ctx.Err() != nil {
			return nil, "", nil
		}
		return nil, "research_repo_unready", nil
	}
	if !matched {
		return nil, "research_repo_unready", nil
	}
	out := binding
	return &out, "", nil
}

func (w *ACPWorkers) failRequestResearchDetached(
	work *store.ClaimedRequestResearch,
	fromState, toState domain.BackgroundOperationState,
	reasonCode string,
) error {
	bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return w.Database.FailRequestResearch(bgCtx, work.OperationID, work.Claim, fromState, toState, reasonCode)
}

func classifyRequestResearchFailure(err error, outcome ResearchOutcome, promptStarted bool) (domain.BackgroundOperationState, string) {
	toState := domain.BackgroundOperationFailed
	if promptStarted {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			outcome.Observation.FailureKind == acp.FailureTimeout {
			toState = domain.BackgroundOperationUnknown
		}
	}
	switch {
	case errors.Is(err, store.ErrACPNoLongerReady):
		return toState, "research_no_longer_ready"
	case errors.Is(err, acp.ErrResearchSupervisionUnavailable):
		return toState, "research_supervision_unavailable"
	case errors.Is(err, acp.ErrResearchPolicyUnconfirmed), errors.Is(err, acp.ErrResearchPolicyLost), errors.Is(err, acp.ErrResearchSessionRefused):
		return toState, "research_policy_unconfirmed"
	case errors.Is(err, worktree.ErrUnsafeGitFilter):
		return toState, "research_unsafe_git_filter"
	case errors.Is(err, ErrResearchVerifyFailed):
		return toState, "research_verify_failed"
	case errors.Is(err, ErrEmptyResearchOutput), errors.Is(err, acp.ErrOutputTooLarge), errors.Is(err, acp.ErrInvalidResearchOutput):
		return toState, "research_invalid_output"
	case errors.Is(err, worktree.ErrResearchCleanupFailed), errors.Is(err, ErrResearchRuntimeCleanup):
		return toState, "research_cleanup_failed"
	case errors.Is(err, context.DeadlineExceeded), outcome.Observation.FailureKind == acp.FailureTimeout:
		return toState, "research_timeout"
	case errors.Is(err, context.Canceled):
		return toState, "research_interrupted"
	default:
		return toState, "research_failed"
	}
}

func buildRequestResearchPrompt(work *store.ClaimedRequestResearch, pinnedSHA string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Prepare a concise implementation plan proposal with clear scope, acceptance criteria, risks, and test strategy for Artel request %s at pinned commit %s.\n", work.RequestID, pinnedSHA)
	b.WriteString("Inspect the repository strictly read-only. Do not modify files, create commits, or execute mutating actions.\n\n")
	b.WriteString("Request goal:\n")
	b.WriteString(work.Goal)
	b.WriteString("\n")
	if work.ExpectedVersion > 0 && strings.TrimSpace(work.PreviousProposal) != "" {
		fmt.Fprintf(&b, "\nPrevious proposal (version %d):\n%s\n", work.ExpectedVersion, work.PreviousProposal)
	}
	if strings.TrimSpace(work.RevisionNote) != "" {
		fmt.Fprintf(&b, "\nOwner revision note:\n%s\n", work.RevisionNote)
	}
	b.WriteString("\nReturn only the updated plan proposal and concrete acceptance criteria for owner approval.\n")
	return b.String()
}

func appendApprovedPlanProposal(prompt string, prop domain.RequestProposal) string {
	return prompt + fmt.Sprintf(
		"\nOwner-approved plan proposal (version %d, researched at base %s):\n%s\n\nFollow this approved outcome and acceptance criteria. Technical card reordering via save-plan/add-card within the agreed outcome requires no new owner approval; if the agreed outcome itself must change, stop and ask the owner for plan re-approval.\n",
		prop.Version,
		prop.BaseRevision,
		prop.ProposalText,
	)
}

func (w *ACPWorkers) injectApprovedProposalForTurn(ctx context.Context, a *store.ACPAssignment, turn *acp.Turn) string {
	if a.Participant != domain.Coordinator && a.ExecutionMode != domain.ExecutionModeDirect {
		return ""
	}
	prop, ok, err := w.Database.ApprovedRequestProposal(ctx, a.RequestID)
	if err != nil {
		return "approved plan proposal unavailable for turn"
	}
	if !ok {
		return ""
	}
	appendFn := appendApprovedPlanProposal
	if a.ExecutionMode == domain.ExecutionModeDirect {
		appendFn = appendDirectApprovedPlanProposal
	}
	turn.Prompt = appendFn(turn.Prompt, prop)
	if turn.MCPPrompt != "" {
		turn.MCPPrompt = appendFn(turn.MCPPrompt, prop)
	}
	return ""
}

func appendDirectApprovedPlanProposal(prompt string, prop domain.RequestProposal) string {
	noteSection := ""
	if strings.TrimSpace(prop.DecisionNote) != "" {
		noteSection = "\nOwner decision note:\n" + strings.TrimSpace(prop.DecisionNote) + "\n"
	}
	return prompt + fmt.Sprintf(
		"\nOwner-approved plan proposal (version %d, researched at base %s):\n%s\n%s\nFollow this approved outcome and acceptance criteria. If the agreed outcome itself must change, stop and ask the owner via artel_ask_owner / ask.\n",
		prop.Version,
		prop.BaseRevision,
		prop.ProposalText,
		noteSection,
	)
}
