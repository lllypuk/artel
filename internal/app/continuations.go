package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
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
		// For any open in_progress node with a ready worktree, ALWAYS sync
		// HeadRevision and LocalDiffRange to the live verified branch tip (or
		// clear stale head/diff fields if the worktree is detached/invalid) so
		// head, diffs, acceptance status, and progress never diverge.
		if n.State == "in_progress" {
			n.HeadRevision = ""
			n.LocalDiffRange = ""
			if ws, ok := data.Workspaces[n.RequestID]; ok && ws.State == "ready" {
				if verified, vErr := w.currentManager().Verify(ctx, ws); vErr == nil && verified.HeadRevision != "" {
					n.HeadRevision = verified.HeadRevision
					if n.BaseRevision != "" {
						n.LocalDiffRange = n.BaseRevision + ".." + n.HeadRevision
					}
				}
			}
			w.enrichOpenChainNodeProgress(ctx, chain.ProjectID, n)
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

func (w *RequestWorkspaces) resolveDiffTargetRevisions(
	ctx context.Context,
	data store.RequestChainData,
	requestID, scope string,
) (baseRev, headRev, unavailableReason string) {
	chain := data.Chain
	var rootBase, targetBase, targetHead, targetState string
	if len(chain.Nodes) > 0 {
		rootBase = chain.Nodes[0].BaseRevision
	}
	for i := range chain.Nodes {
		n := &chain.Nodes[i]
		if n.RequestID != requestID {
			continue
		}
		targetState = n.State
		targetBase = n.BaseRevision
		targetHead = n.HeadRevision
		if n.State == "in_progress" {
			targetHead = ""
			if ws, ok := data.Workspaces[n.RequestID]; ok && ws.State == "ready" {
				if verified, vErr := w.currentManager().Verify(ctx, ws); vErr == nil && verified.HeadRevision != "" {
					targetHead = verified.HeadRevision
				}
			}
		}
	}
	if targetState == domain.RequestClosedExternal || targetState == domain.RequestPlanRejected {
		return "", "", "no_result_revision"
	}
	baseRev = targetBase
	if scope == "chain" && rootBase != "" {
		baseRev = rootBase
	}
	if baseRev == "" || targetHead == "" {
		return "", "", "revisions_unavailable"
	}
	return baseRev, targetHead, ""
}

// InspectRequestDiffPatch returns a bounded, read-only unified patch for a
// request ("local" = request base..head, "chain" = continuation root..head).
// Completed requests always use their immutable result revision.
func (w *RequestWorkspaces) InspectRequestDiffPatch(
	ctx context.Context,
	requestID, scope string,
) (domain.RequestDiffPatch, error) {
	if scope == "" {
		scope = "local"
	}
	if scope != "local" && scope != "chain" {
		return domain.RequestDiffPatch{}, domain.Invalid("scope must be local or chain")
	}
	data, err := w.store.LoadRequestChainData(ctx, requestID)
	if err != nil {
		return domain.RequestDiffPatch{}, err
	}
	chain := data.Chain
	out := domain.RequestDiffPatch{
		RequestID: requestID,
		ProjectID: chain.ProjectID,
		Scope:     scope,
	}
	if domain.ProtocolUsesTaskResult(data.TargetProtocolVersion) && data.TargetResultRevision == "" {
		return w.inspectTaskResultRequestDiffPatch(ctx, data, requestID, scope)
	}
	baseRev, targetHead, reason := w.resolveDiffTargetRevisions(ctx, data, requestID, scope)
	if reason != "" {
		out.UnavailableReason = reason
		return out, nil
	}
	if data.ProjectRoot == "" {
		out.UnavailableReason = "invalid_repository"
		return out, nil
	}
	unlock, lockErr := w.lockPath(ctx, data.ProjectRoot)
	if lockErr != nil {
		return domain.RequestDiffPatch{}, lockErr
	}
	defer unlock()
	patch := w.currentManager().InspectRevisionRangePatch(ctx, data.ProjectRoot, data.RepoCommonDir, baseRev, targetHead, 0)
	patch.RequestID = requestID
	patch.ProjectID = chain.ProjectID
	patch.Scope = scope
	if scope == "chain" && len(chain.Nodes) > 1 {
		patch.Note = "Объединённый diff всей follow-up-цепочки от базового коммита корня до результата."
	}
	return patch, nil
}

func selectTaskResultSingleGitCard(data store.RequestChainData, requestID string) (cardID, rootBase, unavailableReason, note string) {
	chain := data.Chain
	var targetState string
	if len(chain.Nodes) > 0 {
		rootBase = chain.Nodes[0].BaseRevision
	}
	for _, n := range chain.Nodes {
		if n.RequestID == requestID {
			targetState = n.State
			break
		}
	}
	if targetState == domain.RequestClosedExternal || targetState == domain.RequestPlanRejected {
		return "", rootBase, "no_result_revision", ""
	}
	if len(data.TargetCards) == 0 {
		return "", rootBase, "revisions_unavailable", "В task_result_v1 изменения появляются в изолированных ветках карточек после декомпозиции."
	}
	var gitCards []store.RequestChainCardRef
	for _, c := range data.TargetCards {
		if c.DeliverableKind == "" || c.DeliverableKind == domain.DeliverableKindGit {
			gitCards = append(gitCards, c)
		}
	}
	switch len(gitCards) {
	case 0:
		return "", rootBase, "artifact_deliverable", "В этом task_result_v1-запросе только artifact-карточки без Git-diff; результаты доступны в card-results."
	case 1:
		return gitCards[0].ID, rootBase, "", ""
	default:
		return "", rootBase, "task_result_select_card", fmt.Sprintf("В task_result_v1 изменения изолированы по карточкам (%s) — откройте diff конкретной карточки с Канбана или командой artel diff <N>.", formatChainCardRefs(gitCards))
	}
}

func (w *RequestWorkspaces) inspectTaskResultRequestDiffPatch(
	ctx context.Context,
	data store.RequestChainData,
	requestID, scope string,
) (domain.RequestDiffPatch, error) {
	chain := data.Chain
	out := domain.RequestDiffPatch{
		RequestID: requestID,
		ProjectID: chain.ProjectID,
		Scope:     scope,
	}
	cardID, rootBase, reason, note := selectTaskResultSingleGitCard(data, requestID)
	if reason != "" {
		out.UnavailableReason = reason
		out.Note = note
		return out, nil
	}
	cardData, err := w.store.LoadCardDiffData(ctx, requestID, cardID)
	if err != nil {
		return domain.RequestDiffPatch{}, err
	}
	baseRev, headRev, resultVer, reason := w.resolveCardDiffRevisions(ctx, cardData, "task")
	if reason != "" {
		out.CardID = cardID
		out.ResultVersion = resultVer
		out.UnavailableReason = reason
		return out, nil
	}
	if scope == "chain" {
		if rootBase != "" {
			baseRev = rootBase
		} else if cardData.RequestBaseRevision != "" {
			baseRev = cardData.RequestBaseRevision
		}
	}
	projectRoot := firstNonEmpty(cardData.ProjectRoot, data.ProjectRoot)
	repoCommonDir := firstNonEmpty(cardData.RepoCommonDir, data.RepoCommonDir)
	if projectRoot == "" {
		out.CardID = cardID
		out.ResultVersion = resultVer
		out.UnavailableReason = "invalid_repository"
		return out, nil
	}
	unlock, lockErr := w.lockPath(ctx, projectRoot)
	if lockErr != nil {
		return domain.RequestDiffPatch{}, lockErr
	}
	defer unlock()
	patch := w.currentManager().InspectRevisionRangePatch(ctx, projectRoot, repoCommonDir, baseRev, headRev, 0)
	patch.RequestID = requestID
	patch.CardID = cardID
	patch.ResultVersion = resultVer
	patch.ProjectID = chain.ProjectID
	patch.Scope = scope
	if scope == "chain" && len(chain.Nodes) > 1 {
		patch.Note = "Объединённый diff всей follow-up-цепочки от базового коммита корня до результата."
	}
	return patch, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func formatChainCardRefs(cards []store.RequestChainCardRef) string {
	parts := make([]string, 0, len(cards))
	for _, c := range cards {
		if c.ShortID > 0 {
			parts = append(parts, fmt.Sprintf("#%d", c.ShortID))
			continue
		}
		if len(c.ID) >= 8 {
			parts = append(parts, c.ID[:8])
		} else {
			parts = append(parts, c.ID)
		}
	}
	return strings.Join(parts, ", ")
}

func isLiveReworkCardDiff(data store.CardDiffData) bool {
	if data.CardWorkspace == nil || data.CardWorkspace.State != store.RequestWorkspaceReady {
		return false
	}
	return data.Card.State == "development" || data.Card.ReviewStatus == domain.CardReviewStatusReworkRequested
}

func (w *RequestWorkspaces) resolveCardDiffRevisions(ctx context.Context, data store.CardDiffData, scope string) (baseRev, headRev string, resultVer int64, unavailableReason string) {
	if data.Card.Spec != nil && data.Card.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact {
		return "", "", 0, "artifact_deliverable"
	}
	switch {
	case data.AcceptedResult != nil && data.AcceptedResult.HeadRevision != "":
		baseRev = data.AcceptedResult.BaseRevision
		headRev = data.AcceptedResult.HeadRevision
		resultVer = data.AcceptedResult.ResultVersion
	case isLiveReworkCardDiff(data):
		baseRev, headRev, resultVer, unavailableReason = w.resolveLiveReworkCardDiffRevisions(ctx, data)
		if unavailableReason != "" {
			return "", "", resultVer, unavailableReason
		}
	case data.LatestResult != nil && data.LatestResult.HeadRevision != "":
		baseRev = data.LatestResult.BaseRevision
		headRev = data.LatestResult.HeadRevision
		resultVer = data.LatestResult.ResultVersion
	case data.CardWorkspace != nil && data.CardWorkspace.State == store.RequestWorkspaceReady:
		baseRev, headRev = w.resolveReadyCardWorkspaceRevisions(ctx, data)
	case data.Card.Revision != "":
		baseRev = data.RequestBaseRevision
		headRev = data.Card.Revision
	}
	if scope == "chain" && data.RequestBaseRevision != "" {
		baseRev = data.RequestBaseRevision
	}
	if baseRev == "" || headRev == "" {
		return "", "", resultVer, "revisions_unavailable"
	}
	return baseRev, headRev, resultVer, ""
}

func (w *RequestWorkspaces) resolveReadyCardWorkspaceRevisions(ctx context.Context, data store.CardDiffData) (baseRev, headRev string) {
	cws := *data.CardWorkspace
	baseRev = cws.BaseRevision
	if verified, vErr := w.currentManager().Verify(ctx, cws); vErr == nil && verified.HeadRevision != "" {
		baseRev = w.effectiveLiveCardBase(ctx, data, verified.HeadRevision, baseRev)
		if verified.HeadRevision != baseRev {
			headRev = verified.HeadRevision
		}
	}
	return baseRev, headRev
}

func (w *RequestWorkspaces) resolveLiveReworkCardDiffRevisions(ctx context.Context, data store.CardDiffData) (baseRev, headRev string, resultVer int64, unavailableReason string) {
	baseRev = data.CardWorkspace.BaseRevision
	verified, vErr := w.currentManager().Verify(ctx, *data.CardWorkspace)
	if vErr != nil {
		return "", "", 0, mapActivityUnavailableReason(vErr)
	}
	baseRev = w.effectiveLiveCardBase(ctx, data, verified.HeadRevision, baseRev)
	if verified.HeadRevision == "" || verified.HeadRevision == baseRev {
		return baseRev, "", 0, "revisions_unavailable"
	}
	if data.LatestResult != nil && data.LatestResult.HeadRevision == verified.HeadRevision && data.LatestResult.BaseRevision == baseRev {
		return data.LatestResult.BaseRevision, data.LatestResult.HeadRevision, data.LatestResult.ResultVersion, ""
	}
	return baseRev, verified.HeadRevision, 0, ""
}

func (w *RequestWorkspaces) effectiveLiveCardBase(ctx context.Context, data store.CardDiffData, headRev, baseRev string) string {
	if data.CardWorkspace == nil || data.AcceptedGitDepBase == "" || data.AcceptedGitDepBase == baseRev || headRev == "" {
		return baseRev
	}
	if w.currentManager().ValidateCardDependenciesAncestry(ctx, *data.CardWorkspace, headRev, []string{data.AcceptedGitDepBase}) == nil {
		return data.AcceptedGitDepBase
	}
	return baseRev
}

// InspectCardDiffPatch returns a bounded, read-only unified patch for a single
// task card ("task" = card base..head without prerequisites or unrelated
// siblings, "chain" = request base..head including this task's dependency chain
// while still excluding unrelated sibling branches).
func (w *RequestWorkspaces) InspectCardDiffPatch(
	ctx context.Context,
	requestID, cardID, scope string,
) (domain.RequestDiffPatch, error) {
	if scope == "" || scope == "local" {
		scope = "task"
	}
	if scope != "task" && scope != "chain" {
		return domain.RequestDiffPatch{}, domain.Invalid("scope must be task or chain")
	}
	data, err := w.store.LoadCardDiffData(ctx, requestID, cardID)
	if err != nil {
		return domain.RequestDiffPatch{}, err
	}
	out := domain.RequestDiffPatch{
		RequestID: requestID,
		CardID:    cardID,
		ProjectID: data.Request.ProjectID,
		Scope:     scope,
	}
	baseRev, headRev, resultVer, reason := w.resolveCardDiffRevisions(ctx, data, scope)
	if reason != "" {
		out.UnavailableReason = reason
		return out, nil
	}
	if data.ProjectRoot == "" {
		out.UnavailableReason = "invalid_repository"
		return out, nil
	}
	unlock, lockErr := w.lockPath(ctx, data.ProjectRoot)
	if lockErr != nil {
		return domain.RequestDiffPatch{}, lockErr
	}
	defer unlock()
	patch := w.currentManager().InspectRevisionRangePatch(ctx, data.ProjectRoot, data.RepoCommonDir, baseRev, headRev, 0)
	patch.RequestID = requestID
	patch.CardID = cardID
	patch.ResultVersion = resultVer
	patch.ProjectID = data.Request.ProjectID
	patch.Scope = scope
	if scope == "chain" && data.CardWorkspace != nil && data.RequestBaseRevision != "" && data.CardWorkspace.BaseRevision != data.RequestBaseRevision {
		patch.Note = "Объединённый diff цепочки зависимостей задачи (без изменений независимых соседних задач)."
	}
	return patch, nil
}

func (w *RequestWorkspaces) enrichOpenChainNodeProgress(ctx context.Context, projectID string, n *domain.RequestChainNode) {
	hint, ok := w.ResolveVerifiedCandidateHint(ctx, n.RequestID)
	policy := w.acceptanceCheckPolicyForProject(projectID)
	if !ok && policy == nil {
		return
	}
	raw, err := w.store.ReadRequest(ctx, store.RequestTarget{
		Action: "show", Actor: domain.RequestOwner, RequestID: n.RequestID,
	}, store.RequestQuery{ResolvedCandidate: hint, AcceptancePolicy: policy})
	if err != nil {
		return
	}
	if req, ok := raw.(domain.Request); ok {
		n.AcceptanceStatus = req.AcceptanceStatus
		n.Progress = req.Progress
	}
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
	execPreflight := buildExecutorPreflight(snap, hasACPProj, acpProj, rep.Checks.ACP)
	coordToolsOK := len(execPreflight) > 0 && (execPreflight[0].Status == CheckPass || execPreflight[0].Status == CheckNotRequired)
	devToolsOK := len(execPreflight) > 1 && execPreflight[1].Status == CheckPass
	var coordPreflightIssues, devPreflightIssues []ReadinessIssue
	if len(execPreflight) > 0 {
		coordPreflightIssues = execPreflight[0].Issues
	}
	if len(execPreflight) > 1 {
		devPreflightIssues = execPreflight[1].Issues
	}
	evaluateContinuationRole(&coord, rep, projectPermitted, hasACPProj, coordToolsOK, rep.Configured.CoordinatorProfile, acpProj.Coordinator, rep.Checks.ACP.Coordinator, coordPreflightIssues)
	evaluateContinuationRole(&dev, rep, projectPermitted, hasACPProj, devToolsOK, rep.Configured.DeveloperProfile, acpProj.Developer, rep.Checks.ACP.Developer, devPreflightIssues)

	canReuseAll := coord.Available && dev.Available
	if hasACPProj && !acpProj.HasCoordinator() && (parentTeam == nil || parentTeam.Coordinator.SuggestedProfile == nil) {
		canReuseAll = dev.Available
	}
	return domain.ContinuationTeamSuggestion{
		Coordinator: coord,
		Developer:   dev,
		CanReuseAll: canReuseAll,
	}
}

func evaluateContinuationRole(
	dst *domain.ContinuationTeamRole,
	rep ProjectReadinessReport,
	projectPermitted, hasACPProj, rolePreflightOK bool,
	currentProfileRef *domain.ProfileRef,
	currentProfile acp.Profile,
	roleCheck RoleReadinessCheck,
	preflightIssues []ReadinessIssue,
) {
	if dst.SuggestedProfile == nil && currentProfileRef != nil {
		dst.SuggestedProfile = cloneConfiguredProfileRef(currentProfileRef)
	}
	dst.PermissionsOK = projectPermitted && rep.Configured.ACPProjectConfigured && hasACPProj && rep.Checks.ACP.Status == CheckPass
	dst.Available = dst.PermissionsOK && rep.Checks.ACP.Artelctl.Status == CheckPass && roleCheck.Status == CheckPass && rolePreflightOK
	dst.Issues = collectUniqueIssueCodes(dst.Issues,
		rep.Checks.Project.Issues,
		rep.Checks.Workspace.Issues,
		rep.Checks.ACP.Issues,
		rep.Checks.ACP.Artelctl.Issues,
		roleCheck.Issues,
		preflightIssues,
	)
	if suggestedProfileChanged(dst.SuggestedProfile, currentProfileRef) {
		dst.Available = false
		dst.Issues = appendUniqueString(dst.Issues, "suggested_profile_changed")
	}
	if dst.ObservedModel != "" && (!hasACPProj || currentProfile.Model != dst.ObservedModel) {
		dst.Available = false
		dst.Issues = appendUniqueString(dst.Issues, "observed_model_changed")
	}
}

func collectUniqueIssueCodes(dst []string, groups ...[]ReadinessIssue) []string {
	for _, group := range groups {
		for _, iss := range group {
			dst = appendUniqueString(dst, iss.Code)
		}
	}
	return dst
}

func appendUniqueString(dst []string, val string) []string {
	for _, existing := range dst {
		if existing == val {
			return dst
		}
	}
	return append(dst, val)
}

func suggestedProfileChanged(suggested, current *domain.ProfileRef) bool {
	if suggested == nil {
		return false
	}
	if current == nil || current.Name != suggested.Name {
		return true
	}
	return suggested.Version != "" && current.Version != suggested.Version
}
