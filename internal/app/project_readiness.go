package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// CheckStatus reports the outcome of a local readiness check section.
type CheckStatus string

const (
	CheckPass        CheckStatus = "pass"
	CheckFail        CheckStatus = "fail"
	CheckNotChecked  CheckStatus = "not_checked"
	CheckNotRequired CheckStatus = "not_required"
)

// ProjectSummary contains minimal owner-visible project fields for lookup and
// readiness reporting without loading tasks or queues.
type ProjectSummary struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	RootPath   string            `json:"root_path"`
	ReviewMode domain.ReviewMode `json:"review_mode"`
	Archived   bool              `json:"archived"`
	Version    int64             `json:"version"`
}

// ReadinessIssue is a sanitized, path-free diagnostic for a failed local check.
type ReadinessIssue struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// UnverifiedItem explicitly documents a runtime condition that local readiness
// does not execute or prove.
type UnverifiedItem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// DeliveryBoundary states the local delivery scope permitted for autonomous
// requests on this project.
type DeliveryBoundary struct {
	Scope                string   `json:"scope"`
	WorktreeBranchPrefix string   `json:"worktree_branch_prefix"`
	Allowed              []string `json:"allowed"`
	Disallowed           []string `json:"disallowed"`
}

// BindingSource reports how a project's effective ACP configuration is sourced.
type BindingSource string

const (
	BindingSourceNone           BindingSource = "none"
	BindingSourceStatic         BindingSource = "static"
	BindingSourceDurable        BindingSource = "durable"
	BindingSourceDurableInvalid BindingSource = "durable_invalid"
)

// ProjectConfiguredSummary separates declared project and daemon settings from
// live check outcomes without exposing paths, arguments, or arbitrary config strings.
type ProjectConfiguredSummary struct {
	ReviewMode                   domain.ReviewMode  `json:"review_mode"`
	ReviewRequiredForNewRequests bool               `json:"review_required_for_new_requests"`
	ACPConfigLoaded              bool               `json:"acp_config_loaded"`
	TurnTimeoutSeconds           *int               `json:"turn_timeout_seconds"`
	ACPProjectConfigured         bool               `json:"acp_project_configured"`
	BindingSource                BindingSource      `json:"binding_source,omitempty"`
	BindingVersion               *int64             `json:"binding_version,omitempty"`
	MaxConcurrentRequests        *int               `json:"max_concurrent_requests,omitempty"`
	CoordinatorProfileConfigured bool               `json:"coordinator_profile_configured"`
	DeveloperProfileConfigured   bool               `json:"developer_profile_configured"`
	CoordinatorProfile           *domain.ProfileRef `json:"coordinator_profile,omitempty"`
	DeveloperProfile             *domain.ProfileRef `json:"developer_profile,omitempty"`
	ReviewProfile                *domain.ProfileRef `json:"review_profile,omitempty"`
	ResearchProfile              *domain.ProfileRef `json:"research_profile,omitempty"`
	DeliveryChecksProfile        *domain.ProfileRef `json:"delivery_checks_profile,omitempty"`
	ResearchMode                 *acp.ResearchMode  `json:"research_mode,omitempty"`
	RevmuxConfigured             bool               `json:"revmux_configured"`
	RevmuxMaxRounds              *int               `json:"revmux_max_rounds"`
	RevmuxTimeoutSeconds         *int               `json:"revmux_timeout_seconds"`
	RevmuxCodexSandbox           *string            `json:"revmux_codex_sandbox"`
}

// BasicCheck reports status and sanitized issues for a single check group.
type BasicCheck struct {
	Status   CheckStatus      `json:"status"`
	Required bool             `json:"required"`
	Issues   []ReadinessIssue `json:"issues"`
}

// WorkspaceReadinessCheck reports read-only Git, HEAD, and worktree checks.
type WorkspaceReadinessCheck struct {
	Status                CheckStatus      `json:"status"`
	Required              bool             `json:"required"`
	GitRepository         bool             `json:"git_repository"`
	HeadCommitPresent     bool             `json:"head_commit_present"`
	HeadRevision          *string          `json:"head_revision"`
	ObjectFormat          *string          `json:"object_format"`
	WorktreeConstraintsOK bool             `json:"worktree_constraints_ok"`
	Issues                []ReadinessIssue `json:"issues"`
}

// RoleReadinessCheck reports non-executing availability checks for one ACP role.
type RoleReadinessCheck struct {
	Status               CheckStatus      `json:"status"`
	Required             bool             `json:"required"`
	ExecutableOK         *bool            `json:"executable_ok"`
	HomeOK               *bool            `json:"home_ok"`
	Sandboxed            *bool            `json:"sandboxed,omitempty"`
	ArtelTransport       string           `json:"artel_transport,omitempty"`
	ArtelTransportSource string           `json:"artel_transport_source,omitempty"`
	ArtelTransportCheck  string           `json:"artel_transport_check,omitempty"`
	Issues               []ReadinessIssue `json:"issues"`
}

// ACPReadinessCheck reports non-executing daemon ACP readiness for both roles.
type ACPReadinessCheck struct {
	Status      CheckStatus        `json:"status"`
	Required    bool               `json:"required"`
	Artelctl    BasicCheck         `json:"artelctl"`
	Coordinator RoleReadinessCheck `json:"coordinator"`
	Developer   RoleReadinessCheck `json:"developer"`
	Issues      []ReadinessIssue   `json:"issues"`
}

// ReviewReadinessCheck reports review mode requirements and non-executing
// revmux checks when configured.
type ReviewReadinessCheck struct {
	Status           CheckStatus       `json:"status"`
	Required         bool              `json:"required"`
	Mode             domain.ReviewMode `json:"mode"`
	BinaryOK         *bool             `json:"binary_ok"`
	ConfigDirOK      *bool             `json:"config_dir_ok"`
	HomeOK           *bool             `json:"home_ok"`
	PathDirsOK       *bool             `json:"path_dirs_ok"`
	AgyBinConfigured bool              `json:"agy_bin_configured"`
	AgyBinOK         *bool             `json:"agy_bin_ok"`
	ReviewsRootOK    *bool             `json:"reviews_root_ok"`
	Issues           []ReadinessIssue  `json:"issues"`
}

// ProjectReadinessChecks groups all local read-only checks.
type ProjectReadinessChecks struct {
	Project   BasicCheck              `json:"project"`
	Workspace WorkspaceReadinessCheck `json:"workspace"`
	ACP       ACPReadinessCheck       `json:"acp"`
	Review    ReviewReadinessCheck    `json:"review"`
	Verifier  VerifierReadinessCheck  `json:"verifier"`
}

// RoleSmokeSummary is an owner-only read-only projection of the latest opt-in
// live adapter smoke run for a role. It never launches models or alters ready.
type RoleSmokeSummary struct {
	State          string                       `json:"state"`
	OK             *bool                        `json:"ok,omitempty"`
	Diagnosis      domain.ProjectSmokeDiagnosis `json:"diagnosis,omitempty"`
	ProfileName    string                       `json:"profile_name,omitempty"`
	ProfileVersion string                       `json:"profile_version,omitempty"`
	AdapterName    string                       `json:"adapter_name,omitempty"`
	AdapterVersion string                       `json:"adapter_version,omitempty"`
	Transport      string                       `json:"transport,omitempty"`
	MCPVerified    *bool                        `json:"mcp_verified,omitempty"`
	DurationMS     *int64                       `json:"duration_ms,omitempty"`
	StartedAt      string                       `json:"started_at,omitempty"`
	FinishedAt     string                       `json:"finished_at,omitempty"`
	Stale          bool                         `json:"stale"`
}

// ProjectLastSmokeSummary groups latest per-role opt-in smoke runs for a project.
type ProjectLastSmokeSummary struct {
	Developer   *RoleSmokeSummary `json:"developer,omitempty"`
	Coordinator *RoleSmokeSummary `json:"coordinator,omitempty"`
}

// ProjectReadinessReport is the owner-only diagnostic snapshot for a project.
type ProjectReadinessReport struct {
	Ready            bool                     `json:"ready"`
	Project          ProjectSummary           `json:"project"`
	Configured       ProjectConfiguredSummary `json:"configured"`
	Checks           ProjectReadinessChecks   `json:"checks"`
	LastSmoke        *ProjectLastSmokeSummary `json:"last_smoke,omitempty"`
	Unverified       []UnverifiedItem         `json:"unverified"`
	DeliveryBoundary DeliveryBoundary         `json:"delivery_boundary"`
}

// ProjectReadiness inspects a registered project's local readiness against the
// daemon's loaded configuration without launching adapters, revmux, or worktrees.
type ProjectReadiness struct {
	store      *store.Store
	paths      local.Paths
	instance   string
	acpLoaded  bool
	config     acp.Config
	manager    worktree.Manager
	runtime    *ACPRuntime
	staticSnap *ACPRuntimeSnapshot
}

// NewProjectReadiness constructs a read-only readiness checker using the same
// protected-root constraints as RequestWorkspaces and ACPWorkers.
func NewProjectReadiness(s *store.Store, paths local.Paths, instance string, acpLoaded bool, cfg acp.Config) *ProjectReadiness {
	if paths.DataDir == "" && s != nil {
		paths.DataDir = s.DataDir()
	}
	var forbidden []string
	if acpLoaded {
		forbidden = WorkspaceForbiddenRoots(paths, instance, cfg)
	} else {
		forbidden = WorkspaceForbiddenRoots(paths, instance, acp.Config{})
	}
	return &ProjectReadiness{
		store:     s,
		paths:     paths,
		instance:  instance,
		acpLoaded: acpLoaded,
		config:    cfg,
		manager: worktree.Manager{
			Store:          s,
			DataDir:        paths.DataDir,
			ForbiddenRoots: forbidden,
		},
	}
}

// NewProjectReadinessWithRuntime constructs a read-only readiness checker
// backed by runtime's shared immutable configuration snapshots.
func NewProjectReadinessWithRuntime(s *store.Store, paths local.Paths, instance string, runtime *ACPRuntime) *ProjectReadiness {
	if paths.DataDir == "" && s != nil {
		paths.DataDir = s.DataDir()
	}
	return &ProjectReadiness{
		store:    s,
		paths:    paths,
		instance: instance,
		runtime:  runtime,
		manager: worktree.Manager{
			Store:   s,
			DataDir: paths.DataDir,
		},
	}
}

func (r *ProjectReadiness) snapshot() *ACPRuntimeSnapshot {
	if r == nil {
		return &ACPRuntimeSnapshot{}
	}
	if r.runtime != nil {
		if snap := r.runtime.Snapshot(); snap != nil {
			return snap
		}
	}
	if r.staticSnap != nil {
		return r.staticSnap
	}
	cfg := acp.Config{}
	if r.acpLoaded {
		cfg = r.config
	}
	forbidden := r.manager.ForbiddenRoots
	if len(forbidden) == 0 {
		forbidden = WorkspaceForbiddenRoots(r.paths, r.instance, cfg)
	}
	return &ACPRuntimeSnapshot{
		ACPLoaded: r.acpLoaded,
		Resolved: acp.ResolvedConfig{
			Config: cfg,
		},
		ForbiddenRoots:      forbidden,
		ResearchDeniedPaths: ResearchPrivateDeniedPaths(r.paths, r.instance, cfg),
	}
}

// SummarizeProject maps a domain.Project to its owner-facing lookup summary.
func SummarizeProject(p domain.Project) ProjectSummary {
	return ProjectSummary{
		ID:         p.ID,
		Name:       p.Name,
		RootPath:   p.RootPath,
		ReviewMode: p.EffectiveReviewMode(),
		Archived:   p.Archived,
		Version:    p.Version,
	}
}

// Check evaluates local readiness for projectID without launching external
// adapters, revmux, or modifying Git/disk state.
func (r *ProjectReadiness) Check(ctx context.Context, projectID string) (ProjectReadinessReport, error) {
	rep, _, _, _, _, err := r.checkWithState(ctx, projectID)
	return rep, err
}

func (r *ProjectReadiness) checkWithState(ctx context.Context, projectID string) (ProjectReadinessReport, *ACPRuntimeSnapshot, acp.Project, bool, store.ProjectReadinessState, error) {
	snap, state, found, err := r.syncedStateForProject(ctx, projectID)
	if err != nil {
		return ProjectReadinessReport{}, nil, acp.Project{}, false, store.ProjectReadinessState{}, err
	}
	if !found {
		return ProjectReadinessReport{}, nil, acp.Project{}, false, store.ProjectReadinessState{}, &domain.Error{Code: "not_found", Message: "project not found"}
	}
	p := state.Project
	summary := SummarizeProject(p)
	acpProj, hasACPProj := loadedProjectFromSnapshot(snap, p.ID)
	configured := buildConfiguredFromSnapshot(snap, p.ID, summary.ReviewMode, hasACPProj, acpProj)
	attachBindingVersion(&configured, state.HasBinding, state.Binding)

	projectCheck := checkProjectActive(p)
	manager := worktree.Manager{
		Store:          r.store,
		DataDir:        r.paths.DataDir,
		ForbiddenRoots: snap.ForbiddenRoots,
	}
	wsInspect := manager.InspectProject(ctx, p.RootPath)
	wsCheck := r.buildWorkspaceCheck(p.RootPath, wsInspect)
	var (
		boundaryRoots []string
		rootErr       error
	)
	if wsInspect.GitRepository {
		boundaryRoots, rootErr = collectRepositoryBoundaryRoots(ctx, p.RootPath, "", wsInspect.RepoCommonDir)
	}
	if rootErr != nil || len(boundaryRoots) == 0 {
		boundaryRoots = repositoryBoundaryRoots(p.RootPath, wsInspect.RepoCommonDir)
	}
	_, bound := snap.Resolved.BoundProjects[p.ID]
	acpCheck := r.buildACPCheck(snap, p.ID, bound, hasACPProj, acpProj, p.RootPath, wsInspect, boundaryRoots, rootErr)
	applyStaleBindingSnapshotCheck(&acpCheck, snap, p.ID, state.HasBinding, state.Binding)
	reviewCheck := r.buildReviewCheckWithRoots(snap, summary.ReviewMode, bound, hasACPProj, acpProj.Review, p.RootPath, wsInspect.RepoCommonDir, wsInspect.WorktreesRoot, boundaryRoots, wsInspect.GitRepository, rootErr)
	verifierCheck, _ := r.buildVerifierPreflight(ctx, snap, p.RootPath, wsInspect.RepoCommonDir, wsInspect.HeadRevision, hasACPProj, acpProj, state.AcceptanceChecks, nil)

	ready := projectCheck.Status == CheckPass &&
		wsCheck.Status == CheckPass &&
		acpCheck.Status == CheckPass &&
		(!reviewCheck.Required || reviewCheck.Status == CheckPass) &&
		(!verifierCheck.Required || verifierCheck.Status == CheckPass)

	lastSmoke, smokeErr := r.buildLastSmokeSummary(ctx, p.ID, configured)
	if smokeErr != nil {
		return ProjectReadinessReport{}, nil, acp.Project{}, false, store.ProjectReadinessState{}, smokeErr
	}
	hasSandboxedRole := hasACPProj && ((acpProj.HasCoordinator() && acp.ProfileUsesSandbox(acpProj.Coordinator.Command)) ||
		acp.ProfileUsesSandbox(acpProj.Developer.Command))
	rep := ProjectReadinessReport{
		Ready:      ready,
		Project:    summary,
		Configured: configured,
		Checks: ProjectReadinessChecks{
			Project:   projectCheck,
			Workspace: wsCheck,
			ACP:       acpCheck,
			Review:    reviewCheck,
			Verifier:  verifierCheck,
		},
		LastSmoke:        lastSmoke,
		Unverified:       buildUnverified(summary.ReviewMode, configured.RevmuxConfigured, hasSandboxedRole),
		DeliveryBoundary: localDeliveryBoundary(),
	}
	return rep, snap, acpProj, hasACPProj, state, nil
}

func (r *ProjectReadiness) syncedStateForProject(ctx context.Context, projectID string) (*ACPRuntimeSnapshot, store.ProjectReadinessState, bool, error) {
	snap := r.snapshot()
	state, found, err := r.store.ProjectReadinessState(ctx, projectID)
	if err != nil || !found {
		return nil, store.ProjectReadinessState{}, found, err
	}
	if state.HasBinding && snap != nil && snap.ACPLoaded && r.runtime != nil && readinessSnapshotNeedsSync(snap, state.Project, state.Binding) {
		if refreshed, rErr := r.runtime.RefreshAfterCommit(ctx, DefaultPostCommitRefreshTimeout); rErr == nil && refreshed != nil {
			snap = refreshed
			if reState, reFound, reErr := r.store.ProjectReadinessState(ctx, projectID); reErr != nil || !reFound {
				return nil, store.ProjectReadinessState{}, reFound, reErr
			} else {
				state = reState
			}
		}
	}
	return snap, state, true, nil
}

func attachBindingVersion(configured *ProjectConfiguredSummary, hasBinding bool, sqlBinding domain.ProjectACPBinding) {
	if hasBinding && sqlBinding.Version >= 1 {
		v := sqlBinding.Version
		configured.BindingVersion = &v
	}
}

func applyStaleBindingSnapshotCheck(acpCheck *ACPReadinessCheck, snap *ACPRuntimeSnapshot, projectID string, hasBinding bool, sqlBinding domain.ProjectACPBinding) {
	if hasBinding && snap != nil && snap.ACPLoaded && readinessBindingVersionMismatched(snap, projectID, sqlBinding) {
		acpCheck.Status = CheckFail
		acpCheck.Issues = append(acpCheck.Issues, ReadinessIssue{
			Code:    "binding_snapshot_stale",
			Message: "project ACP binding version is not yet synchronized in runtime snapshot",
		})
	}
}

func readinessSnapshotNeedsSync(snap *ACPRuntimeSnapshot, p domain.Project, sqlBinding domain.ProjectACPBinding) bool {
	if snapBinding, inSnap := snap.Resolved.BoundProjects[p.ID]; inSnap {
		return snapBinding.Version != sqlBinding.Version
	}
	return !p.Archived && len(snap.Resolved.BindingIssues[p.ID]) == 0
}

func readinessBindingVersionMismatched(snap *ACPRuntimeSnapshot, projectID string, sqlBinding domain.ProjectACPBinding) bool {
	snapBinding, inSnap := snap.Resolved.BoundProjects[projectID]
	return inSnap && snapBinding.Version != sqlBinding.Version
}

func (r *ProjectReadiness) buildLastSmokeSummary(ctx context.Context, projectID string, configured ProjectConfiguredSummary) (*ProjectLastSmokeSummary, error) {
	if r.store == nil {
		return nil, nil
	}
	runs, err := r.store.LatestProjectSmokeRuns(ctx, projectID)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	summary := &ProjectLastSmokeSummary{}
	if rec, ok := runs["developer"]; ok {
		summary.Developer = mapRoleSmokeSummary(rec, configured, "developer")
	}
	if rec, ok := runs["coordinator"]; ok {
		summary.Coordinator = mapRoleSmokeSummary(rec, configured, "coordinator")
	}
	if summary.Developer == nil && summary.Coordinator == nil {
		return nil, nil
	}
	return summary, nil
}

func mapRoleSmokeSummary(rec store.ProjectSmokeHistoryRecord, configured ProjectConfiguredSummary, role string) *RoleSmokeSummary {
	out := &RoleSmokeSummary{
		State:      rec.State,
		StartedAt:  rec.StartedAt,
		FinishedAt: rec.FinishedAt,
		Stale:      rec.State != "completed" || rec.Report == nil,
	}
	if rec.Report == nil {
		return out
	}
	okVal := rec.Report.OK
	mcpVal := rec.Report.MCPVerified
	durVal := rec.Report.DurationMS
	out.OK = &okVal
	out.Diagnosis = rec.Report.Diagnosis
	out.AdapterName = rec.Report.AdapterName
	out.AdapterVersion = rec.Report.AdapterVersion
	out.Transport = rec.Report.Transport
	out.MCPVerified = &mcpVal
	out.DurationMS = &durVal
	if configured.BindingSource != BindingSourceDurableInvalid {
		out.ProfileName = rec.Report.ProfileName
		out.ProfileVersion = rec.Report.ProfileVersion
	}
	if !roleSmokeMatchesCurrentConfig(rec.Report, configured, role) {
		out.Stale = true
	}
	return out
}

func roleSmokeMatchesCurrentConfig(rep *domain.ProjectSmokeReport, configured ProjectConfiguredSummary, role string) bool {
	if rep == nil || !configured.ACPConfigLoaded || !configured.ACPProjectConfigured || configured.BindingSource == BindingSourceDurableInvalid {
		return false
	}
	var roleConfigured bool
	var currentProfile *domain.ProfileRef
	switch role {
	case "developer":
		roleConfigured = configured.DeveloperProfileConfigured
		currentProfile = configured.DeveloperProfile
	case "coordinator":
		roleConfigured = configured.CoordinatorProfileConfigured
		currentProfile = configured.CoordinatorProfile
	default:
		return false
	}
	if !roleConfigured || currentProfile == nil {
		return false
	}
	return rep.ProfileName != "" && rep.ProfileVersion != "" &&
		currentProfile.Name == rep.ProfileName && currentProfile.Version == rep.ProfileVersion
}

// CheckResearchProjectPaths protects private state and managed worktrees
// before enqueue and when revalidating a claim.
func (r *ProjectReadiness) CheckResearchProjectPaths(projectRoot, repoCommonDir string) error {
	return r.checkResearchProjectPathsWithSnapshot(r.snapshot(), projectRoot, repoCommonDir)
}

func (r *ProjectReadiness) checkResearchProjectPathsWithSnapshot(snap *ACPRuntimeSnapshot, projectRoot, repoCommonDir string) error {
	protected := append([]string(nil), snap.ResearchDeniedPaths...)
	if r.paths.DataDir != "" {
		protected = append(protected, r.paths.DataDir+".worktrees")
	}
	for _, root := range protected {
		if homeOverlapsProject(root, projectRoot, repoCommonDir) {
			return domain.Conflict("research repository overlaps a protected Artel path; manual propose remains available")
		}
	}
	return nil
}

// ResearchMode selects the isolation contract from private project settings.
func (r *ProjectReadiness) ResearchMode(projectID string) (acp.ResearchMode, error) {
	return researchModeInSnapshot(r.snapshot(), projectID)
}

func researchModeInSnapshot(snap *ACPRuntimeSnapshot, projectID string) (acp.ResearchMode, error) {
	if snap == nil || !snap.ACPLoaded {
		return "", domain.Conflict("ACP coordinator is not configured; manual propose remains available")
	}
	proj, ok := loadedProjectFromSnapshot(snap, projectID)
	if !ok || !proj.HasCoordinator() {
		return "", domain.Conflict("project coordinator profile is not configured; manual propose remains available")
	}
	if proj.Research.ValidNative() {
		return acp.ResearchNative, nil
	}
	return "", domain.Conflict("trusted research profile is not configured")
}

func resolveResearchRepoBoundaryRoots(ctx context.Context, snap *ACPRuntimeSnapshot, projectID, projectRoot, repoCommonDir string) (boundaryRoots, blockedLaunchPaths []string, err error) {
	if snap == nil {
		return nil, nil, domain.Conflict("research profile is unavailable")
	}
	binding, bound := snap.Resolved.BoundProjects[projectID]
	if bound && (binding.CanonicalRoot != projectRoot || binding.RepoCommonDir != repoCommonDir) {
		return nil, nil, domain.Conflict("research target does not match the bound repository")
	}
	roots, collectErr := collectRepositoryBoundaryRoots(ctx, projectRoot, "", repoCommonDir)
	if collectErr != nil {
		if errors.Is(collectErr, context.DeadlineExceeded) || errors.Is(collectErr, context.Canceled) {
			return nil, nil, collectErr
		}
		if bound {
			return nil, nil, domain.Conflict("bound project repository worktree roots could not be verified")
		}
		return repositoryBoundaryRoots(projectRoot, repoCommonDir), nil, nil
	}
	if bound {
		return roots, roots, nil
	}
	return roots, nil, nil
}

// CheckNativeResearchPaths verifies the declared HOME and command dependencies
// without starting an adapter. Policy support is verified during the ACP session.
func (r *ProjectReadiness) CheckNativeResearchPaths(projectID, projectRoot, repoCommonDir, worktreesRoot string) (string, error) {
	snap := r.snapshot()
	boundaryRoots, blockedLaunchPaths, err := resolveResearchRepoBoundaryRoots(context.Background(), snap, projectID, projectRoot, repoCommonDir)
	if err != nil {
		return "", err
	}
	resolved, err := r.checkNativeResearchLaunchWithSnapshot(snap, projectID, projectRoot, repoCommonDir, worktreesRoot, boundaryRoots, blockedLaunchPaths)
	return resolved.Executable, err
}

func (r *ProjectReadiness) checkNativeResearchLaunchWithSnapshot(snap *ACPRuntimeSnapshot, projectID, projectRoot, repoCommonDir, worktreesRoot string, boundaryRoots, blockedLaunchPaths []string) (acp.ResolvedLaunch, error) {
	proj, ok := loadedProjectFromSnapshot(snap, projectID)
	if !ok || !proj.Research.ValidNative() {
		return acp.ResolvedLaunch{}, domain.Conflict("trusted research profile is not configured; manual propose remains available")
	}
	return r.checkNativeResearchProfileWithSnapshot(snap, projectID, proj, projectRoot, repoCommonDir, worktreesRoot, boundaryRoots, blockedLaunchPaths)
}

func (r *ProjectReadiness) checkNativeResearchProfileWithSnapshot(snap *ACPRuntimeSnapshot, projectID string, proj acp.Project, projectRoot, repoCommonDir, worktreesRoot string, boundaryRoots, blockedLaunchPaths []string) (acp.ResolvedLaunch, error) {
	if !proj.Research.ValidNative() {
		return acp.ResolvedLaunch{}, domain.Conflict("trusted research profile is incomplete")
	}
	profile := proj.Research.Profile
	if worktreesRoot == "" && r.paths.DataDir != "" {
		worktreesRoot = r.paths.DataDir + ".worktrees"
	}
	repoRoots := repositoryBoundaryRoots(projectRoot, repoCommonDir, append(boundaryRoots, blockedLaunchPaths...)...)
	daemonProtected := daemonProtectedPaths(r.paths, r.instance, worktreesRoot)
	if local.ValidatePrivateDir(profile.Home) != nil ||
		pathOverlapsAnyRoot(profile.Home, daemonProtected) ||
		pathOverlapsAnyRoot(profile.Home, repoRoots) {
		return acp.ResolvedLaunch{}, domain.Conflict("trusted research HOME must be private and separate from project and daemon state")
	}
	if local.CheckNoSymlinks(proj.Research.PolicyFile) != nil ||
		pathOverlapsAnyRoot(proj.Research.PolicyFile, daemonProtected) ||
		pathOverlapsAnyRoot(proj.Research.PolicyFile, repoRoots) {
		return acp.ResolvedLaunch{}, domain.Conflict("trusted research policy file must be canonical and separate from project and daemon state")
	}
	// Check the selected HOME and policy file against other roles even when
	// another role uses a symlink alias, or two profiles declare the same HOME.
	otherConfig := configExcludingProjectResearch(snap.Resolved.Config, projectID, proj)
	protected := ResearchPrivateDeniedPaths(r.paths, r.instance, otherConfig)
	forbidden := WorkspaceForbiddenRoots(r.paths, r.instance, otherConfig)
	if err := checkNativeResearchHome(profile.Home, protected); err != nil {
		return acp.ResolvedLaunch{}, err
	}
	if err := checkNativeResearchHome(profile.Home, forbidden); err != nil {
		return acp.ResolvedLaunch{}, err
	}
	if err := checkNativeResearchHome(proj.Research.PolicyFile, protected); err != nil {
		return acp.ResolvedLaunch{}, err
	}
	if err := checkNativeResearchHome(proj.Research.PolicyFile, forbidden); err != nil {
		return acp.ResolvedLaunch{}, err
	}
	protected = append(protected, profile.Home)
	resolved, err := acp.ValidateResearchLaunch(profile.Command, acp.ResearchLaunchOptions{
		Mode:                 acp.ResearchNative,
		ProjectRoot:          projectRoot,
		RepoCommonDir:        repoCommonDir,
		ManagedWorktreesRoot: worktreesRoot,
		DeniedPaths:          protected,
		BlockedLaunchPaths:   blockedLaunchPaths,
	})
	if err != nil {
		return acp.ResolvedLaunch{}, domain.Conflict(err.Error())
	}
	return resolved, nil
}

func configExcludingProjectResearch(cfg acp.Config, projectID string, proj acp.Project) acp.Config {
	otherConfig := cfg
	otherConfig.Projects = make(map[string]acp.Project, len(cfg.Projects))
	sharedResearchName := ""
	if proj.ProfileRefs.Research != nil {
		sharedResearchName = proj.ProfileRefs.Research.Name
	}
	for id, other := range cfg.Projects {
		if id == projectID || (sharedResearchName != "" && other.ProfileRefs.Research != nil && other.ProfileRefs.Research.Name == sharedResearchName) {
			other.Research = nil
		}
		otherConfig.Projects[id] = other
	}
	if sharedResearchName != "" && len(cfg.ResearchProfiles) > 0 {
		otherConfig.ResearchProfiles = make(map[string]acp.ResearchConfig, len(cfg.ResearchProfiles))
		for name, res := range cfg.ResearchProfiles {
			if name == sharedResearchName {
				continue
			}
			otherConfig.ResearchProfiles[name] = res
		}
	}
	return otherConfig
}

func checkNativeResearchHome(home string, protected []string) error {
	for _, root := range protected {
		if pathOverlapsAnyRoot(root, []string{home}) {
			return domain.Conflict("trusted research HOME overlaps another configured private path")
		}
	}
	return nil
}

func loadedProjectFromSnapshot(snap *ACPRuntimeSnapshot, projectID string) (acp.Project, bool) {
	if snap == nil || !snap.ACPLoaded || snap.Resolved.Config.Projects == nil {
		return acp.Project{}, false
	}
	p, ok := snap.Resolved.Config.Projects[projectID]
	return p, ok
}

func cloneConfiguredProfileRef(ref *domain.ProfileRef) *domain.ProfileRef {
	if ref == nil {
		return nil
	}
	copied := *ref
	return &copied
}

func buildConfiguredFromSnapshot(snap *ACPRuntimeSnapshot, projectID string, mode domain.ReviewMode, hasACPProj bool, proj acp.Project) ProjectConfiguredSummary {
	out := ProjectConfiguredSummary{
		ReviewMode:                   mode,
		ReviewRequiredForNewRequests: mode == domain.ReviewModeRevmux,
		ACPConfigLoaded:              snap != nil && snap.ACPLoaded,
		BindingSource:                BindingSourceNone,
	}
	if snap == nil || !snap.ACPLoaded {
		return out
	}
	turnTimeout := snap.Resolved.Config.TurnTimeoutSeconds
	if turnTimeout == 0 {
		turnTimeout = 900
	}
	out.TurnTimeoutSeconds = &turnTimeout
	if !hasACPProj {
		if len(snap.Resolved.BindingIssues[projectID]) > 0 {
			out.BindingSource = BindingSourceDurableInvalid
		}
		return out
	}
	out.ACPProjectConfigured = true
	if _, bound := snap.Resolved.BoundProjects[projectID]; bound {
		out.BindingSource = BindingSourceDurable
	} else {
		out.BindingSource = BindingSourceStatic
	}
	maxConc := proj.EffectiveMaxConcurrentRequests()
	out.MaxConcurrentRequests = &maxConc
	out.CoordinatorProfileConfigured = proj.HasCoordinator()
	out.DeveloperProfileConfigured = len(proj.Developer.Command) > 0 && proj.Developer.Home != "" && proj.Developer.Model != ""
	out.CoordinatorProfile = cloneConfiguredProfileRef(proj.ProfileRefs.Coordinator)
	out.DeveloperProfile = cloneConfiguredProfileRef(proj.ProfileRefs.Developer)
	out.ReviewProfile = cloneConfiguredProfileRef(proj.ProfileRefs.Review)
	out.ResearchProfile = cloneConfiguredProfileRef(proj.ProfileRefs.Research)
	out.DeliveryChecksProfile = cloneConfiguredProfileRef(proj.ProfileRefs.DeliveryChecks)
	if proj.Research != nil {
		resMode := proj.Research.EffectiveMode()
		out.ResearchMode = &resMode
	}
	if proj.Review != nil {
		out.RevmuxConfigured = true
		maxRounds := proj.Review.MaxRounds
		if maxRounds == 0 {
			maxRounds = acp.DefaultReviewMaxRounds
		}
		timeout := proj.Review.TimeoutSeconds
		if timeout == 0 {
			timeout = acp.DefaultReviewTimeoutSeconds
		}
		sandbox := proj.Review.CodexSandbox
		if sandbox == "" {
			sandbox = acp.DefaultReviewCodexSandbox
		}
		out.RevmuxMaxRounds = &maxRounds
		out.RevmuxTimeoutSeconds = &timeout
		out.RevmuxCodexSandbox = &sandbox
	}
	return out
}

func checkProjectActive(p domain.Project) BasicCheck {
	if p.Archived {
		return BasicCheck{
			Status:   CheckFail,
			Required: true,
			Issues: []ReadinessIssue{{
				Code:    "project_archived",
				Message: "project is archived and cannot accept new autonomous requests",
			}},
		}
	}
	return BasicCheck{Status: CheckPass, Required: true, Issues: []ReadinessIssue{}}
}

func (r *ProjectReadiness) buildWorkspaceCheck(projectRoot string, inspect worktree.ProjectInspection) WorkspaceReadinessCheck {
	check := WorkspaceReadinessCheck{
		Required:              true,
		GitRepository:         inspect.GitRepository,
		HeadCommitPresent:     inspect.HeadCommitPresent,
		WorktreeConstraintsOK: inspect.WorktreeConstraintsOK,
		Issues:                make([]ReadinessIssue, 0, len(inspect.Issues)+1),
	}
	if inspect.HeadRevision != "" {
		rev := inspect.HeadRevision
		check.HeadRevision = &rev
	}
	if inspect.ObjectFormat != "" {
		format := inspect.ObjectFormat
		check.ObjectFormat = &format
	}
	for _, iss := range inspect.Issues {
		check.Issues = append(check.Issues, ReadinessIssue{Code: iss.Code, Message: iss.Message})
	}
	// ACPWorkers.safeRoots rejects a project root that contains or overlaps the
	// daemon's owner token file.
	if r.paths.TokenFile != "" && projectRoot != "" && pathsOverlap(projectRoot, r.paths.TokenFile) {
		check.WorktreeConstraintsOK = false
		appendUniqueIssue(&check.Issues, "workspace_path_overlap", "project root overlaps private daemon credential path")
	}
	if check.GitRepository && check.HeadCommitPresent && check.WorktreeConstraintsOK && len(check.Issues) == 0 {
		check.Status = CheckPass
	} else {
		check.Status = CheckFail
	}
	return check
}

func (r *ProjectReadiness) buildACPCheck(
	snap *ACPRuntimeSnapshot,
	projectID string,
	bound, hasACPProj bool,
	proj acp.Project,
	projectRoot string,
	wsInspect worktree.ProjectInspection,
	boundaryRoots []string,
	rootErr error,
) ACPReadinessCheck {
	out := ACPReadinessCheck{
		Required: true,
		Artelctl: BasicCheck{Status: CheckNotChecked, Required: true, Issues: []ReadinessIssue{}},
		Coordinator: RoleReadinessCheck{
			Status:   CheckNotChecked,
			Required: true,
			Issues:   []ReadinessIssue{},
		},
		Developer: RoleReadinessCheck{
			Status:   CheckNotChecked,
			Required: true,
			Issues:   []ReadinessIssue{},
		},
		Issues: []ReadinessIssue{},
	}
	if snap == nil || !snap.ACPLoaded {
		out.Status = CheckFail
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "acp_config_not_loaded",
			Message: "arteld is running without --acp-config; configure ACP profiles and restart arteld",
		})
		return out
	}

	out.Artelctl = checkArtelctlExecutable(snap.Resolved.Config.Artelctl)
	if !hasACPProj {
		out.Status = CheckFail
		if issues := snap.Resolved.BindingIssues[projectID]; len(issues) > 0 {
			for _, iss := range issues {
				appendUniqueIssue(&out.Issues, string(iss.Code), iss.Message)
			}
			return out
		}
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "acp_project_not_configured",
			Message: "project is not configured in arteld --acp-config; add coordinator and developer profiles and restart arteld",
		})
		return out
	}

	var launchBlockedPaths []string
	if bound {
		appendBoundProjectACPIssues(&out.Issues, snap.Resolved.BoundProjects[projectID], projectRoot, wsInspect, rootErr)
		launchBlockedPaths = boundaryRoots
	}

	if proj.HasCoordinator() {
		out.Coordinator = r.checkRoleProfileWithRoots(snap, proj.Coordinator, wsInspect.WorktreesRoot, launchBlockedPaths, boundaryRoots)
	} else {
		out.Coordinator = RoleReadinessCheck{
			Status:   CheckNotRequired,
			Required: false,
			Issues:   []ReadinessIssue{},
		}
	}
	out.Developer = r.checkRoleProfileWithRoots(snap, proj.Developer, wsInspect.WorktreesRoot, launchBlockedPaths, boundaryRoots)
	if out.Artelctl.Status == CheckPass && (!out.Coordinator.Required || out.Coordinator.Status == CheckPass) && out.Developer.Status == CheckPass && len(out.Issues) == 0 {
		out.Status = CheckPass
	} else {
		out.Status = CheckFail
	}
	return out
}

func appendBoundProjectACPIssues(issues *[]ReadinessIssue, binding domain.ProjectACPBinding, projectRoot string, wsInspect worktree.ProjectInspection, rootErr error) {
	if binding.CanonicalRoot != "" && projectRoot != binding.CanonicalRoot {
		appendUniqueIssue(issues, string(acp.BindingIssueRootMismatch), "stored project ACP binding root does not match registered project root")
	}
	if !wsInspect.GitRepository {
		return
	}
	if wsInspect.RepoCommonDir != "" && wsInspect.RepoCommonDir != binding.RepoCommonDir {
		appendUniqueIssue(issues, string(acp.BindingIssueRepoCommonDirMismatch), "bound project Git common directory does not match stored binding")
	}
	if binding.ObjectFormat != "" && wsInspect.ObjectFormat != "" && wsInspect.ObjectFormat != binding.ObjectFormat {
		appendUniqueIssue(issues, string(acp.BindingIssueObjectFormatMismatch), "bound project Git object format does not match stored binding")
	}
	if rootErr != nil {
		appendUniqueIssue(issues, "acp_repo_roots_unavailable", "bound project repository worktree roots could not be verified")
	}
}

func checkArtelctlExecutable(path string) BasicCheck {
	check := BasicCheck{Required: true, Issues: []ReadinessIssue{}}
	if errCode, msg := checkExecutable(path, "artelctl"); errCode != "" {
		check.Status = CheckFail
		check.Issues = append(check.Issues, ReadinessIssue{Code: errCode, Message: msg})
		return check
	}
	check.Status = CheckPass
	return check
}

func (r *ProjectReadiness) checkRoleProfileWithRoots(snap *ACPRuntimeSnapshot, profile acp.Profile, worktreesRoot string, launchBlockedPaths, repoBoundaryRoots []string) RoleReadinessCheck {
	out := RoleReadinessCheck{Required: true, Issues: []ReadinessIssue{}}
	if len(profile.Command) == 0 || profile.Home == "" || profile.Model == "" {
		execOK := false
		homeOK := false
		out.ExecutableOK = &execOK
		out.HomeOK = &homeOK
		out.Status = CheckFail
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "profile_incomplete",
			Message: "role profile in --acp-config is missing required command, home, or model fields",
		})
		return out
	}

	artelctl := ""
	if snap != nil {
		artelctl = snap.Resolved.Config.Artelctl
		if artelctl == "" {
			artelctl = snap.BaseConfig.Artelctl
		}
	}
	_, launchErr := acp.VerifyRoleLaunchWithBlockedPaths(profile.Command, artelctl, launchBlockedPaths...)
	execOK := launchErr == nil
	out.ExecutableOK = &execOK
	if !execOK {
		execCode, execMsg := launchIssue(launchErr)
		appendUniqueIssue(&out.Issues, execCode, execMsg)
	}

	homeOK := verifyRoleHomeAgainstRoots(profile.Home, r.paths.DataDir, r.paths.TokenFile, worktreesRoot, repoBoundaryRoots, &out.Issues)
	out.HomeOK = &homeOK
	skillOK := verifyPlanningSkillPathAgainstRoots(profile.PlanningSkill, r.paths, r.instance, worktreesRoot, repoBoundaryRoots, len(launchBlockedPaths) > 0, &out.Issues)

	transport, transportSource := profile.EffectiveArtelTransport()
	sandboxed := acp.ProfileUsesSandbox(profile.Command)
	out.Sandboxed = &sandboxed
	out.ArtelTransport = transport
	out.ArtelTransportSource = transportSource
	artelctlOK := artelctl != "" && checkArtelctlExecutable(artelctl).Status == CheckPass
	switch {
	case sandboxed && transport == acp.ArtelTransportCLI:
		out.ArtelTransportCheck = "unavailable"
		appendUniqueIssue(&out.Issues, "sandbox_cli_transport_unsupported",
			"terminal sandbox (--sandbox) blocks host artelctl CLI and loopback TCP; configure artel_transport=mcp or use an externally isolated environment")
	case !artelctlOK:
		out.ArtelTransportCheck = "unavailable"
	case transport == acp.ArtelTransportMCP:
		// Static host checks never prove live MCP handshake or tool execution.
		out.ArtelTransportCheck = "not_checked"
	default:
		out.ArtelTransportCheck = "ready"
	}

	if execOK && homeOK && skillOK && len(out.Issues) == 0 {
		out.Status = CheckPass
	} else {
		out.Status = CheckFail
	}
	return out
}

func launchIssue(err error) (code, msg string) {
	var lerr *acp.LaunchError
	if errors.As(err, &lerr) && lerr.Code != "" && lerr.Message != "" {
		return lerr.Code, lerr.Message
	}
	return "executable_not_executable", "configured executable is not executable"
}

func (r *ProjectReadiness) buildReviewCheckWithRoots(
	snap *ACPRuntimeSnapshot,
	mode domain.ReviewMode,
	bound, hasACPProj bool,
	cfg *acp.ReviewConfig,
	projectRoot, repoCommonDir, worktreesRoot string,
	repoRoots []string,
	gitRepo bool,
	rootErr error,
) ReviewReadinessCheck {
	required := mode == domain.ReviewModeRevmux
	out := ReviewReadinessCheck{
		Required: required,
		Mode:     mode,
		Issues:   []ReadinessIssue{},
	}
	if cfg == nil {
		if !required {
			out.Status = CheckNotRequired
			return out
		}
		out.Status = CheckFail
		switch {
		case snap == nil || !snap.ACPLoaded:
			out.Issues = append(out.Issues, ReadinessIssue{
				Code:    "acp_config_not_loaded",
				Message: "arteld is running without --acp-config; revmux review worker is unavailable",
			})
		case !hasACPProj:
			out.Issues = append(out.Issues, ReadinessIssue{
				Code:    "revmux_not_configured",
				Message: "project is not configured in --acp-config with a revmux review section",
			})
		default:
			out.Issues = append(out.Issues, ReadinessIssue{
				Code:    "revmux_not_configured",
				Message: "project review_mode is revmux, but no review configuration is loaded in arteld",
			})
		}
		return out
	}

	reviewsRoot := ReviewsRoot(r.paths.DataDir)
	checked := verifyReviewPathsWithRoots(r.paths, projectRoot, repoCommonDir, worktreesRoot, reviewsRoot, cfg, repoRoots)
	checked.Required = required
	checked.Mode = mode
	if bound && gitRepo && rootErr != nil {
		appendUniqueIssue(&checked.Issues, "revmux_repo_roots_unavailable", "bound project repository worktree roots could not be verified")
		checked.Status = CheckFail
	}
	return checked
}

func checkRevmuxBinary(path string, protected []string, issues *[]ReadinessIssue) bool {
	code, msg := checkExecutable(path, "revmux_binary")
	if code != "" {
		appendUniqueIssue(issues, code, msg)
		return false
	}
	ok := true
	if strings.ContainsRune(filepath.Dir(path), os.PathListSeparator) {
		ok = false
		appendUniqueIssue(issues, "revmux_binary_path_invalid", "configured revmux binary directory contains a PATH separator")
	}
	if _, err := filepath.EvalSymlinks(path); err != nil {
		appendUniqueIssue(issues, "revmux_binary_not_found", "configured revmux binary could not be resolved")
		return false
	}
	if pathOverlapsAnyRoot(path, protected) || pathOverlapsAnyRoot(filepath.Dir(path), protected) {
		appendUniqueIssue(issues, "revmux_path_overlap", "revmux binary or its directory overlaps protected repository or daemon paths")
		return false
	}
	return ok
}

func checkRevmuxAgyBin(path string, protected []string, issues *[]ReadinessIssue) bool {
	code, msg := checkExecutable(path, "revmux_agy_bin")
	if code != "" {
		appendUniqueIssue(issues, code, msg)
		return false
	}
	if _, err := filepath.EvalSymlinks(path); err != nil {
		appendUniqueIssue(issues, "revmux_agy_bin_not_found", "configured revmux agy binary could not be resolved")
		return false
	}
	if pathOverlapsAnyRoot(path, protected) {
		appendUniqueIssue(issues, "revmux_path_overlap", "revmux agy binary overlaps protected repository or daemon paths")
		return false
	}
	return true
}

func checkRevmuxDir(path, prefix string, protected []string, issues *[]ReadinessIssue) bool {
	ok := true
	if code, msg := checkCanonicalDir(path, prefix); code != "" {
		ok = false
		appendUniqueIssue(issues, code, msg)
	}
	if path != "" && pathOverlapsAnyRoot(path, protected) {
		ok = false
		appendUniqueIssue(issues, "revmux_path_overlap", "revmux configuration or home directory overlaps protected repository or daemon paths")
	}
	return ok
}

// VerifyReviewBinaryPath validates a revmux executable path against canonicality,
// PATH-separator safety, and protected path boundaries (including its parent dir)
// without executing revmux.
func VerifyReviewBinaryPath(path string, protected []string) []ReadinessIssue {
	issues := make([]ReadinessIssue, 0, 2)
	checkRevmuxBinary(path, protected, &issues)
	return issues
}

// VerifyReviewProfilePaths validates an existing revmux review profile's binary,
// config_dir, home, path_dirs, and optional agy_bin against canonicality,
// existence/accessibility, and protected path boundaries without running revmux.
func VerifyReviewProfilePaths(cfg acp.ReviewConfig, protected []string) []ReadinessIssue {
	return VerifyReviewProfileCandidate(cfg, protected, nil)
}

// VerifyReviewProfileCandidate validates a revmux review profile (either existing
// or staged for creation) using the daemon's exact path rules without running revmux.
// Only directories explicitly listed in stagedDirs are permitted to be absent;
// if a staged directory already exists it is validated with checkRevmuxDir too.
func VerifyReviewProfileCandidate(cfg acp.ReviewConfig, protected, stagedDirs []string) []ReadinessIssue {
	issues := make([]ReadinessIssue, 0, 4)
	checkRevmuxBinary(cfg.Binary, protected, &issues)
	checkRevmuxCandidateDir(cfg.ConfigDir, "revmux_config_dir", protected, stagedDirs, &issues)
	checkRevmuxCandidateDir(cfg.Home, "revmux_home", protected, stagedDirs, &issues)
	checkRevmuxPathDirs(cfg.PathDirs, protected, &issues)
	if cfg.AgyBin != "" {
		checkRevmuxAgyBin(cfg.AgyBin, protected, &issues)
	}
	return issues
}

func checkRevmuxCandidateDir(path, prefix string, protected, stagedDirs []string, issues *[]ReadinessIssue) {
	if path != "" && slices.Contains(stagedDirs, filepath.Clean(path)) {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || local.CheckNoSymlinks(path) != nil {
			appendUniqueIssue(issues, prefix+"_not_canonical", "configured "+strings.ReplaceAll(prefix, "_", " ")+" must be a clean canonical absolute directory")
			return
		}
		if pathOverlapsAnyRoot(path, protected) {
			appendUniqueIssue(issues, "revmux_path_overlap", "revmux configuration or home directory overlaps protected repository or daemon paths")
			return
		}
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
	}
	checkRevmuxDir(path, prefix, protected, issues)
}

func checkRevmuxPathDirs(dirs, protected []string, issues *[]ReadinessIssue) bool {
	ok := true
	for _, dir := range dirs {
		if strings.ContainsRune(dir, os.PathListSeparator) {
			ok = false
			appendUniqueIssue(issues, "revmux_path_dir_invalid", "revmux path_dirs entry contains a PATH separator")
			continue
		}
		if code, _ := checkCanonicalDir(dir, "revmux_path_dir"); code != "" {
			ok = false
			appendUniqueIssue(issues, "revmux_path_dir_invalid", "revmux path_dirs entry is missing, non-canonical, or inaccessible")
		}
		if pathOverlapsAnyRoot(dir, protected) {
			ok = false
			appendUniqueIssue(issues, "revmux_path_overlap", "revmux path_dirs entry overlaps protected repository or daemon paths")
		}
	}
	return ok
}

func checkExecutable(path, prefix string) (string, string) {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return prefix + "_path_invalid", "configured " + strings.ReplaceAll(prefix, "_", " ") + " must be a clean absolute path"
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return prefix + "_not_found", "configured " + strings.ReplaceAll(prefix, "_", " ") + " does not exist"
	}
	if err != nil {
		return prefix + "_not_executable", "configured " + strings.ReplaceAll(prefix, "_", " ") + " is not accessible"
	}
	if !info.Mode().IsRegular() {
		return prefix + "_not_regular", "configured " + strings.ReplaceAll(prefix, "_", " ") + " is not a regular file"
	}
	if info.Mode().Perm()&0o111 == 0 || unix.Access(path, unix.X_OK) != nil {
		return prefix + "_not_executable", "configured " + strings.ReplaceAll(prefix, "_", " ") + " is not executable"
	}
	return "", ""
}

func checkCanonicalDir(path, prefix string) (string, string) {
	label := strings.ReplaceAll(prefix, "_", " ")
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return prefix + "_not_canonical", "configured " + label + " must be a clean canonical absolute directory"
	}
	if local.CheckNoSymlinks(path) != nil {
		return prefix + "_not_canonical", "configured " + label + " must not traverse symlinks"
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return prefix + "_not_found", "configured " + label + " directory does not exist"
	}
	if err != nil || !info.IsDir() {
		return prefix + "_not_directory", "configured " + label + " is not a directory"
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return prefix + "_not_canonical", "configured " + label + " must be a canonical directory"
	}
	if unix.Access(path, unix.R_OK|unix.X_OK) != nil {
		return prefix + "_not_accessible", "configured " + label + " directory is not readable or traversable"
	}
	return "", ""
}

func pathsOverlap(a, b string) bool {
	return within(a, b) || within(b, a)
}

func overlapsAnyPath(candidate string, protected []string) bool {
	if candidate == "" {
		return false
	}
	for _, root := range protected {
		if root != "" && pathsOverlap(candidate, root) {
			return true
		}
	}
	return false
}

func homeOverlapsProject(home, projectRoot, repoCommonDir string) bool {
	// This check covers the entire catalog, including unselected profiles.
	// Selected profiles are checked against every checkout and Git pointer.
	return pathOverlapsRoots(home, nonEmptyPaths(projectRoot, repoCommonDir), false)
}

func nonEmptyPaths(paths ...string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func appendUniqueIssue(issues *[]ReadinessIssue, code, message string) {
	for _, existing := range *issues {
		if existing.Code == code {
			return
		}
	}
	*issues = append(*issues, ReadinessIssue{Code: code, Message: message})
}

func buildUnverified(mode domain.ReviewMode, revmuxConfigured, hasSandboxedRole bool) []UnverifiedItem {
	items := []UnverifiedItem{
		{
			Code:    "adapter_execution_not_run",
			Message: "ACP adapter processes were not launched; startup and ACP protocol handshake are unverified",
		},
		{
			Code:    "adapter_auth_and_model_not_checked",
			Message: "Adapter authentication, credentials, quotas, and model availability were not verified",
		},
		{
			Code:    "live_session_not_checked",
			Message: "No paid model turn or live agent session was started",
		},
		{
			Code:    "worktree_creation_not_executed",
			Message: "Git worktree creation was checked read-only without creating a branch, directory, or running checkout hooks",
		},
	}
	if hasSandboxedRole {
		items = append(items, UnverifiedItem{
			Code:    "sandbox_artel_access_not_checked",
			Message: "Host-only readiness checked executables on the host; in-sandbox access to artelctl, loopback arteld, and the ACP stdio MCP bridge was not executed",
		})
	}
	if mode == domain.ReviewModeRevmux || revmuxConfigured {
		items = append(items, UnverifiedItem{
			Code:    "revmux_execution_not_run",
			Message: "External revmux review process, profile catalog, reviewer executors, and model backends were not executed",
		})
	}
	return items
}

func localDeliveryBoundary() DeliveryBoundary {
	return DeliveryBoundary{
		Scope:                "local_verified_git_revision",
		WorktreeBranchPrefix: store.RequestWorkspaceBranchPrefix,
		Allowed: []string{
			"local_git_worktree_commits",
			"local_revision_verification",
		},
		Disallowed: []string{
			"git_push",
			"remote_pull_request",
			"publish",
			"deploy",
			"network_delivery",
		},
	}
}
