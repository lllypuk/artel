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

func (w *ACPWorkers) runRequestResearch(
	ctx context.Context,
	instance string,
	snap *ACPRuntimeSnapshot,
	work *store.ClaimedRequestResearch,
	cfg *acp.ResearchConfig,
	lock *os.File,
	workspaces *RequestWorkspaces,
) error {
	if cfg == nil || cfg.EffectiveMode() != acp.ResearchNative || !cfg.ValidNative() {
		return w.failRequestResearchDetached(work, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_profile_missing")
	}
	if w.CheckAdmission != nil {
		if err := w.CheckAdmission(); err != nil {
			_ = w.failRequestResearchDetached(work, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "daemon_admission_lost")
			return err
		}
	}
	insp := workspaces.currentManager().InspectProjectWithTrustedGit(ctx, work.Workspace)
	if !insp.GitRepository || !insp.HeadCommitPresent || !domain.ValidGitRevision(insp.HeadRevision) || strings.TrimSpace(insp.RepoCommonDir) == "" {
		return w.failRequestResearchDetached(work, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_repo_unready")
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
		ForbiddenRoots:         WorkspaceForbiddenRoots(w.Paths, instance, snap.Resolved.Config),
		PrivateReadDeniedPaths: ResearchPrivateDeniedPaths(w.Paths, instance, snap.Resolved.Config),
		CleanupLock:            lock,
		LockProject:            workspaces.lockPath,
	}

	promptStarted := false
	outcome, err := exec.Run(ctx, ResearchRequest{
		ProjectRoot:           work.Workspace,
		ExpectedRepoCommonDir: insp.RepoCommonDir,
		PinnedSHA:             insp.HeadRevision,
		Profile:               *cfg.Profile,
		Mode:                  acp.ResearchNative,
		SandboxOption:         cfg.SandboxOption,
		Prompt:                buildRequestResearchPrompt(work, insp.HeadRevision),
		Timeout:               timeout,
		MaxOutputBytes:        domain.RequestProposalMaxTextBytes,
		BeforePrompt: func(beforeCtx context.Context, _ string, _ acp.SessionInfo) error {
			if w.CheckAdmission != nil {
				if admErr := w.CheckAdmission(); admErr != nil {
					return admErr
				}
			}
			if startErr := w.Database.StartRequestResearchPrompt(beforeCtx, work.OperationID, work.Claim, insp.HeadRevision, insp.RepoCommonDir); startErr != nil {
				return startErr
			}
			promptStarted = true
			return nil
		},
	})
	if err != nil {
		fromState := domain.BackgroundOperationSetup
		if promptStarted {
			fromState = domain.BackgroundOperationRunning
		}
		toState, reasonCode := classifyRequestResearchFailure(err, outcome, promptStarted)
		return w.failRequestResearchDetached(work, fromState, toState, reasonCode)
	}
	if _, err := w.Database.CompleteRequestResearch(ctx, work.OperationID, work.Claim, outcome.BaseRevision, outcome.RepoCommonDir, outcome.Output); err != nil {
		return w.failRequestResearchDetached(work, domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, "research_proposal_commit_failed")
	}
	return nil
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
			errors.Is(err, acp.ErrCleanupPending) || outcome.Observation.FailureKind == acp.FailureTimeout {
			toState = domain.BackgroundOperationUnknown
		}
	}
	switch {
	case errors.Is(err, acp.ErrResearchSupervisionUnavailable):
		return toState, "research_supervision_unavailable"
	case errors.Is(err, acp.ErrResearchPolicyUnconfirmed), errors.Is(err, acp.ErrResearchPolicyLost), errors.Is(err, acp.ErrResearchSessionRefused):
		return toState, "research_policy_unconfirmed"
	case errors.Is(err, acp.ErrCleanupPending):
		return toState, "research_cleanup_pending"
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
