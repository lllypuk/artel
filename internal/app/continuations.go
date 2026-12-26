package app

import (
	"context"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
)

// InspectRequestChain returns the ordered continuation chain containing
// requestID alongside bounded read-only Git diffs (both the target request's
// local diff and the full chain's combined delivery diff from the root base
// revision) and a live permission/availability re-check of the original team.
func (w *RequestWorkspaces) InspectRequestChain(
	ctx context.Context,
	requestID string,
	readiness *ProjectReadiness,
) (domain.RequestChain, error) {
	data, err := w.store.LoadRequestChainData(ctx, requestID)
	if err != nil {
		return domain.RequestChain{}, err
	}
	chain := data.Chain
	var rootBase, targetBase, targetHead string
	if len(chain.Nodes) > 0 {
		rootBase = chain.Nodes[0].BaseRevision
	}
	for i := range chain.Nodes {
		n := &chain.Nodes[i]
		// If the node is still in_progress with a live ready worktree and no
		// result yet, inspect live branch tip as HeadRevision.
		if n.HeadRevision == "" {
			if ws, ok := data.Workspaces[n.RequestID]; ok && ws.State == "ready" {
				if verified, vErr := w.currentManager().Verify(ctx, ws); vErr == nil && verified.HeadRevision != "" {
					n.HeadRevision = verified.HeadRevision
					if n.BaseRevision != "" {
						n.LocalDiffRange = n.BaseRevision + ".." + n.HeadRevision
					}
				}
			}
		}
		if n.RequestID == chain.TargetRequestID {
			targetBase = n.BaseRevision
			targetHead = n.HeadRevision
		}
	}

	if data.ProjectRoot != "" && targetHead != "" {
		unlock, lockErr := w.lockPath(ctx, data.ProjectRoot)
		if lockErr == nil {
			defer unlock()
			m := w.currentManager()
			if targetBase != "" {
				localDiff := m.InspectRevisionRangeDiff(ctx, data.ProjectRoot, data.RepoCommonDir, targetBase, targetHead, 0)
				chain.LocalDiff = &localDiff
			}
			if rootBase != "" {
				combinedDiff := m.InspectRevisionRangeDiff(ctx, data.ProjectRoot, data.RepoCommonDir, rootBase, targetHead, 0)
				chain.CombinedDiff = &combinedDiff
			}
		}
	}
	if readiness != nil {
		suggestion := readiness.EvaluateTeamSuggestion(ctx, chain.ProjectID, data.TargetParent)
		chain.TeamSuggestion = &suggestion
	}
	return chain, nil
}

// EvaluateTeamSuggestion re-checks current project permissions and live daemon
// readiness for the original team observed on a parent request without copying
// assignments, claims, or credentials.
func (r *ProjectReadiness) EvaluateTeamSuggestion(
	ctx context.Context,
	projectID string,
	parentTeam *domain.ContinuationTeamSnapshot,
) domain.ContinuationTeamSuggestion {
	coord := domain.ContinuationTeamRole{Role: "coordinator"}
	dev := domain.ContinuationTeamRole{Role: "developer"}
	if parentTeam != nil {
		coord.SuggestedProfile = cloneConfiguredProfileRef(parentTeam.Coordinator.SuggestedProfile)
		coord.ObservedAdapter = parentTeam.Coordinator.ObservedAdapter
		coord.ObservedModel = parentTeam.Coordinator.ObservedModel
		dev.SuggestedProfile = cloneConfiguredProfileRef(parentTeam.Developer.SuggestedProfile)
		dev.ObservedAdapter = parentTeam.Developer.ObservedAdapter
		dev.ObservedModel = parentTeam.Developer.ObservedModel
	}

	rep, err := r.Check(ctx, projectID)
	if err != nil {
		coord.Issues = append(coord.Issues, "project_readiness_unavailable")
		dev.Issues = append(dev.Issues, "project_readiness_unavailable")
		return domain.ContinuationTeamSuggestion{Coordinator: coord, Developer: dev, CanReuseAll: false}
	}

	snap := r.snapshot()
	acpProj, hasACPProj := loadedProjectFromSnapshot(snap, projectID)
	projectPermitted := rep.Checks.Project.Status == CheckPass && rep.Checks.Workspace.Status == CheckPass
	evaluateContinuationRole(&coord, rep, projectPermitted, hasACPProj, rep.Configured.CoordinatorProfile, acpProj.Coordinator, rep.Checks.ACP.Coordinator)
	evaluateContinuationRole(&dev, rep, projectPermitted, hasACPProj, rep.Configured.DeveloperProfile, acpProj.Developer, rep.Checks.ACP.Developer)

	return domain.ContinuationTeamSuggestion{
		Coordinator: coord,
		Developer:   dev,
		CanReuseAll: coord.Available && dev.Available,
	}
}

func evaluateContinuationRole(
	dst *domain.ContinuationTeamRole,
	rep ProjectReadinessReport,
	projectPermitted, hasACPProj bool,
	currentProfileRef *domain.ProfileRef,
	currentProfile acp.Profile,
	roleCheck RoleReadinessCheck,
) {
	if dst.SuggestedProfile == nil && currentProfileRef != nil {
		dst.SuggestedProfile = cloneConfiguredProfileRef(currentProfileRef)
	}
	dst.PermissionsOK = projectPermitted && rep.Configured.ACPProjectConfigured && hasACPProj
	dst.Available = dst.PermissionsOK && rep.Checks.ACP.Artelctl.Status == CheckPass && roleCheck.Status == CheckPass
	for _, iss := range rep.Checks.Project.Issues {
		dst.Issues = append(dst.Issues, iss.Code)
	}
	for _, iss := range rep.Checks.Workspace.Issues {
		dst.Issues = append(dst.Issues, iss.Code)
	}
	for _, iss := range rep.Checks.ACP.Issues {
		dst.Issues = append(dst.Issues, iss.Code)
	}
	for _, iss := range rep.Checks.ACP.Artelctl.Issues {
		dst.Issues = append(dst.Issues, iss.Code)
	}
	for _, iss := range roleCheck.Issues {
		dst.Issues = append(dst.Issues, iss.Code)
	}
	if dst.SuggestedProfile != nil && (currentProfileRef == nil ||
		currentProfileRef.Name != dst.SuggestedProfile.Name ||
		(dst.SuggestedProfile.Version != "" && currentProfileRef.Version != dst.SuggestedProfile.Version)) {
		dst.Available = false
		dst.Issues = append(dst.Issues, "suggested_profile_changed")
	}
	if dst.ObservedModel != "" && (!hasACPProj || currentProfile.Model != dst.ObservedModel) {
		dst.Available = false
		dst.Issues = append(dst.Issues, "observed_model_changed")
	}
}
