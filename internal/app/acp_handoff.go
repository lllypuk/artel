package app

import (
	"context"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// handoffRecoveryCandidate limits server-side handoff workspace checks to
// developer turns of review-flow requests. Coordinator turns, legacy requests,
// and unknown protocols keep the previous finish path.
func handoffRecoveryCandidate(a *store.ACPAssignment) bool {
	if a == nil || a.Claim == "" || !domain.ProtocolUsesReviewFlow(a.ProtocolVersion) {
		return false
	}
	if a.Participant == "" || a.Participant == domain.Coordinator || a.Participant == domain.RequestOwner {
		return false
	}
	return true
}

func handoffActivityOptions() worktree.ActivityOptions {
	return worktree.ActivityOptions{
		Timeout:  WorkspaceActivityTimeout,
		MaxBytes: worktree.DefaultActivityMaxBytes,
	}
}

// verifyHandoffTurnStart checks the prepared worktree read-only before the
// prompt is recorded. Failure returns no snapshot values and never blocks the
// prompt itself.
func (w *ACPWorkers) verifyHandoffTurnStart(
	ctx context.Context,
	workspaces *RequestWorkspaces,
	verified worktree.VerifiedWorkspace,
) (string, string, bool) {
	if workspaces == nil || ctx.Err() != nil {
		return "", "", false
	}
	clean, err := workspaces.VerifyCleanTurnWorkspace(ctx, verified.Binding)
	if err != nil {
		return "", "", false
	}
	branch := clean.Binding.Branch
	head := clean.HeadRevision
	if branch == "" || head == "" || clean.BranchRevision != head {
		return "", "", false
	}
	if !domain.ValidDeliveryBranchName(branch) || !domain.ValidGitRevision(head) {
		return "", "", false
	}
	return branch, head, true
}

func handoffClearanceAllowed(clearance string) bool {
	switch clearance {
	case "", store.HandoffClearanceUnknown, store.HandoffClearanceClear:
		return true
	default:
		return false
	}
}

// handoffFinishStart reports the verified start snapshot values when the turn
// outcome is eligible for server-side handoff recovery. Store checks remain
// authoritative; this only avoids workspace reads for clearly ineligible turns.
func handoffFinishStart(
	a *store.ACPAssignment,
	profile acp.Profile,
	reason string,
	obs store.ACPTurnFinish,
	profileKey string,
	startMeta store.ACPTurnStart,
) (string, string, bool) {
	if !handoffRecoveryCandidate(a) || reason != "" {
		return "", "", false
	}
	if startMeta.VerifiedBranch == nil || startMeta.VerifiedHead == nil {
		return "", "", false
	}
	branch, startHead := *startMeta.VerifiedBranch, *startMeta.VerifiedHead
	if !domain.ValidDeliveryBranchName(branch) || !domain.ValidGitRevision(startHead) {
		return "", "", false
	}
	if !obs.PromptFinished || obs.IsRecovery || obs.FailureKind != "" {
		return "", "", false
	}
	if obs.StopReason == nil || *obs.StopReason != "end_turn" || !handoffClearanceAllowed(obs.HandoffClearance) {
		return "", "", false
	}
	if profileKey == "" || obs.ProfileKey != profileKey || profile.Key(a.Workspace) != profileKey {
		return "", "", false
	}
	return branch, startHead, true
}

// handoffWorkspaceActual checks that the durable project, repository binding,
// workspace binding, and current loaded profile still match this turn before
// any finish evidence is collected.
func (w *ACPWorkers) handoffWorkspaceActual(
	ctx context.Context,
	a *store.ACPAssignment,
	profile acp.Profile,
	profileKey, branch string,
) (store.RequestWorkspace, bool) {
	if ctx.Err() != nil {
		return store.RequestWorkspace{}, false
	}
	ws, ok := w.handoffWorkspaceBindingActual(ctx, a, branch)
	if !ok {
		return store.RequestWorkspace{}, false
	}
	if !w.handoffBindingProfileActual(ctx, a, profile, ws, profileKey) {
		return store.RequestWorkspace{}, false
	}
	return ws, true
}

func (w *ACPWorkers) handoffWorkspaceBindingActual(ctx context.Context, a *store.ACPAssignment, branch string) (store.RequestWorkspace, bool) {
	projRow, found, err := w.Database.Project(ctx, a.ProjectID)
	if err != nil || !found || projRow.Archived || projRow.RootPath != a.Workspace {
		return store.RequestWorkspace{}, false
	}
	var ws store.RequestWorkspace
	var hasWS bool
	if domain.ProtocolUsesTaskResult(a.ProtocolVersion) && a.Participant != domain.Coordinator {
		ws, hasWS, err = w.Database.CardWorkspace(ctx, a.Participant)
	} else {
		ws, hasWS, err = w.Database.RequestWorkspace(ctx, a.RequestID)
	}
	if err != nil || !hasWS || ws.State != store.RequestWorkspaceReady {
		return store.RequestWorkspace{}, false
	}
	if ws.ProjectRoot != a.Workspace || ws.RepoCommonDir == "" || ws.Branch != ws.ExpectedBranch() || ws.Branch != branch {
		return store.RequestWorkspace{}, false
	}
	return ws, true
}

func (w *ACPWorkers) handoffOverrideMatches(ctx context.Context, a *store.ACPAssignment, profile acp.Profile) (*domain.RequestProfileOverride, bool) {
	if !a.ClaimedFromOverride {
		return nil, true
	}
	ov, ovErr := w.Database.EffectiveProfileOverride(ctx, a.RequestID, a.Participant)
	if ovErr != nil || ov == nil {
		return nil, false
	}
	if ov.ProfileName != a.ClaimedProfileName || ov.ProfileVersion != a.ClaimedProfileVersion || ov.AttemptNo != a.AttemptNo || profile.Version() != ov.ProfileVersion {
		return nil, false
	}
	return ov, true
}

func (w *ACPWorkers) handoffBindingProfileActual(ctx context.Context, a *store.ACPAssignment, profile acp.Profile, ws store.RequestWorkspace, profileKey string) bool {
	binding, bound, err := w.Database.ProjectACPBinding(ctx, a.ProjectID)
	if err != nil {
		return false
	}
	currentOverride, ok := w.handoffOverrideMatches(ctx, a, profile)
	if !ok {
		return false
	}
	if bound {
		if binding.CanonicalRoot != a.Workspace || binding.RepoCommonDir != ws.RepoCommonDir {
			return false
		}
		if !a.ClaimedFromOverride && acp.VerifyRoleProfileBinding(a.Participant, profile, binding) != nil {
			return false
		}
	}
	return w.handoffSnapshotProfileActual(a, binding, bound, currentOverride, profileKey)
}

func (w *ACPWorkers) handoffSnapshotProfileActual(a *store.ACPAssignment, binding domain.ProjectACPBinding, bound bool, currentOverride *domain.RequestProfileOverride, profileKey string) bool {
	if w.Runtime == nil {
		return true
	}
	snap := w.Runtime.Snapshot()
	if snap == nil || !snap.ACPLoaded {
		return true
	}
	if bound {
		if snapBinding, ok := snap.Resolved.BoundProjects[a.ProjectID]; ok && snapBinding.Version != binding.Version {
			return false
		}
	}
	currentProj, loaded := loadedProjectFromSnapshot(snap, a.ProjectID)
	if !loaded {
		return false
	}
	current, _, _, resolveErr := resolveProfileForAssignment(snap, currentProj, a.Participant, currentOverride)
	if resolveErr != nil || current.Key(a.Workspace) != profileKey {
		return false
	}
	if a.ClaimedFromOverride {
		return current.Version() == currentOverride.ProfileVersion
	}
	return !bound || acp.VerifyRoleProfileBinding(a.Participant, current, binding) == nil
}

// finishACPWork completes a turn after adapter cleanup. For eligible developer
// review-flow ends it performs the bounded read-only finish check under the
// verified tip lock and passes evidence to the single finish transaction. Any
// deviation keeps the previous finish path with no evidence and zero server
// messages.
func (w *ACPWorkers) finishACPWork(
	ctx context.Context,
	workspaces *RequestWorkspaces,
	a *store.ACPAssignment,
	profile acp.Profile,
	reason string,
	obs store.ACPTurnFinish,
	profileKey string,
	startMeta store.ACPTurnStart,
) error {
	plainObs := obs
	plainObs.HandoffEvidence = nil
	finishPlain := func() error {
		return w.Database.FinishACPWithObservation(ctx, a, reason, plainObs)
	}
	branch, startHead, ok := handoffFinishStart(a, profile, reason, obs, profileKey, startMeta)
	if !ok || workspaces == nil {
		return finishPlain()
	}
	ws, ok := w.handoffWorkspaceActual(ctx, a, profile, profileKey, branch)
	if !ok {
		return finishPlain()
	}
	finished, err := workspaces.FinishVerifiedHandoffTurn(ctx, ws, branch, startHead, func(ev *store.ACPHandoffFinishEvidence) error {
		obsWithEvidence := obs
		obsWithEvidence.HandoffEvidence = ev
		return w.Database.FinishACPWithObservation(ctx, a, reason, obsWithEvidence)
	})
	if finished {
		return err
	}
	return finishPlain()
}
