package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

// ProjectConfiguredSummary separates declared project and daemon settings from
// live check outcomes without exposing paths, arguments, or arbitrary config strings.
type ProjectConfiguredSummary struct {
	ReviewMode                   domain.ReviewMode `json:"review_mode"`
	ReviewRequiredForNewRequests bool              `json:"review_required_for_new_requests"`
	ACPConfigLoaded              bool              `json:"acp_config_loaded"`
	TurnTimeoutSeconds           *int              `json:"turn_timeout_seconds"`
	ACPProjectConfigured         bool              `json:"acp_project_configured"`
	CoordinatorProfileConfigured bool              `json:"coordinator_profile_configured"`
	DeveloperProfileConfigured   bool              `json:"developer_profile_configured"`
	RevmuxConfigured             bool              `json:"revmux_configured"`
	RevmuxMaxRounds              *int              `json:"revmux_max_rounds"`
	RevmuxTimeoutSeconds         *int              `json:"revmux_timeout_seconds"`
	RevmuxCodexSandbox           *string           `json:"revmux_codex_sandbox"`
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
	Status       CheckStatus      `json:"status"`
	Required     bool             `json:"required"`
	ExecutableOK *bool            `json:"executable_ok"`
	HomeOK       *bool            `json:"home_ok"`
	Issues       []ReadinessIssue `json:"issues"`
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
}

// ProjectReadinessReport is the owner-only diagnostic snapshot for a project.
type ProjectReadinessReport struct {
	Ready            bool                     `json:"ready"`
	Project          ProjectSummary           `json:"project"`
	Configured       ProjectConfiguredSummary `json:"configured"`
	Checks           ProjectReadinessChecks   `json:"checks"`
	Unverified       []UnverifiedItem         `json:"unverified"`
	DeliveryBoundary DeliveryBoundary         `json:"delivery_boundary"`
}

// ProjectReadiness inspects a registered project's local readiness against the
// daemon's loaded configuration without launching adapters, revmux, or worktrees.
type ProjectReadiness struct {
	store     *store.Store
	paths     local.Paths
	instance  string
	acpLoaded bool
	config    acp.Config
	manager   worktree.Manager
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
	p, found, err := r.store.Project(ctx, projectID)
	if err != nil {
		return ProjectReadinessReport{}, err
	}
	if !found {
		return ProjectReadinessReport{}, &domain.Error{Code: "not_found", Message: "project not found"}
	}

	summary := SummarizeProject(p)
	acpProj, hasACPProj := r.loadedProject(p.ID)
	configured := r.buildConfigured(summary.ReviewMode, hasACPProj, acpProj)

	projectCheck := checkProjectActive(p)
	wsInspect := r.manager.InspectProject(ctx, p.RootPath)
	wsCheck := r.buildWorkspaceCheck(p.RootPath, wsInspect)
	acpCheck := r.buildACPCheck(hasACPProj, acpProj, p.RootPath, wsInspect.RepoCommonDir, wsInspect.WorktreesRoot)
	reviewCheck := r.buildReviewCheck(summary.ReviewMode, hasACPProj, acpProj.Review, p.RootPath, wsInspect.RepoCommonDir, wsInspect.WorktreesRoot)

	ready := projectCheck.Status == CheckPass &&
		wsCheck.Status == CheckPass &&
		acpCheck.Status == CheckPass &&
		(!reviewCheck.Required || reviewCheck.Status == CheckPass)

	return ProjectReadinessReport{
		Ready:      ready,
		Project:    summary,
		Configured: configured,
		Checks: ProjectReadinessChecks{
			Project:   projectCheck,
			Workspace: wsCheck,
			ACP:       acpCheck,
			Review:    reviewCheck,
		},
		Unverified:       buildUnverified(summary.ReviewMode, configured.RevmuxConfigured),
		DeliveryBoundary: localDeliveryBoundary(),
	}, nil
}

// HasResearchCoordinator checks that arteld loaded --acp-config and configured
// a coordinator profile for projectID without inspecting disk or Git.
func (r *ProjectReadiness) HasResearchCoordinator(projectID string) error {
	if r == nil || !r.acpLoaded {
		return domain.Conflict("ACP coordinator is not configured; manual propose remains available")
	}
	proj, ok := r.loadedProject(projectID)
	if !ok {
		return domain.Conflict("project coordinator profile is not configured; manual propose remains available")
	}
	if len(proj.Coordinator.Command) == 0 || proj.Coordinator.Home == "" || proj.Coordinator.Model == "" {
		return domain.Conflict("project coordinator profile is incomplete; manual propose remains available")
	}
	return nil
}

func (r *ProjectReadiness) checkResearchCoordinator(proj acp.Project, projectRoot, repoCommonDir, worktreesRoot string) (acp.ResolvedLaunch, error) {
	if len(proj.Coordinator.Command) == 0 || proj.Coordinator.Home == "" || proj.Coordinator.Model == "" {
		return acp.ResolvedLaunch{}, domain.Conflict("project coordinator profile is incomplete; manual propose remains available")
	}
	var homeIssues []ReadinessIssue
	if !r.checkProfileHome(proj.Coordinator.Home, projectRoot, repoCommonDir, worktreesRoot, &homeIssues) {
		if len(homeIssues) > 0 && homeIssues[0].Message != "" {
			return acp.ResolvedLaunch{}, domain.Conflict(homeIssues[0].Message)
		}
		return acp.ResolvedLaunch{}, domain.Conflict("project coordinator HOME is unavailable; manual propose remains available")
	}
	denied := ResearchPrivateDeniedPaths(r.paths, r.instance, r.config)
	resolved, err := acp.ValidateResearchLaunch(proj.Coordinator.Command, acp.ResearchLaunchOptions{
		Mode:                 acp.ResearchLandlock,
		ProjectRoot:          projectRoot,
		RepoCommonDir:        repoCommonDir,
		ManagedWorktreesRoot: worktreesRoot,
		DeniedPaths:          denied,
	})
	if err != nil {
		if errors.Is(err, acp.ErrIsolationUnavailable) {
			return acp.ResolvedLaunch{}, domain.Conflict("research isolation is unavailable on this host; manual propose remains available")
		}
		return acp.ResolvedLaunch{}, domain.Conflict(err.Error())
	}
	return resolved, nil
}

// CheckResearchProjectPaths protects private state and managed worktrees
// before enqueue and when revalidating a claim in either mode.
func (r *ProjectReadiness) CheckResearchProjectPaths(projectRoot, repoCommonDir string) error {
	protected := ResearchPrivateDeniedPaths(r.paths, r.instance, r.config)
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
	if r == nil || !r.acpLoaded {
		return "", domain.Conflict("ACP coordinator is not configured; manual propose remains available")
	}
	proj, ok := r.loadedProject(projectID)
	if !ok {
		return "", domain.Conflict("project coordinator profile is not configured; manual propose remains available")
	}
	switch proj.Research.EffectiveMode() {
	case acp.ResearchLandlock:
		return acp.ResearchLandlock, r.HasResearchCoordinator(projectID)
	case acp.ResearchNative:
		if proj.Research.ValidNative() {
			return acp.ResearchNative, nil
		}
	}
	return "", domain.Conflict("trusted research profile is not configured; manual propose remains available")
}

// ResearchBinding pins the private launch settings verified at enqueue or
// claim. Only the resulting digest is persisted.
func (r *ProjectReadiness) ResearchBinding(projectID, projectRoot, repoCommonDir, worktreesRoot string) (store.EpicResearchBinding, error) {
	launch, err := r.researchLaunch(projectID, projectRoot, repoCommonDir, worktreesRoot)
	return launch.binding, err
}

type researchLaunch struct {
	binding      store.EpicResearchBinding
	profile      acp.Profile
	executable   string
	dependencies []acp.LaunchDependency
	sandbox      *acp.Option
}

func (r *ProjectReadiness) researchLaunch(projectID, projectRoot, repoCommonDir, worktreesRoot string) (researchLaunch, error) {
	mode, err := r.ResearchMode(projectID)
	if err != nil {
		return researchLaunch{}, err
	}
	if err := r.CheckResearchProjectPaths(projectRoot, repoCommonDir); err != nil {
		return researchLaunch{}, err
	}
	if worktreesRoot == "" && r.paths.DataDir != "" {
		worktreesRoot = r.paths.DataDir + ".worktrees"
	}
	proj, _ := r.loadedProject(projectID)
	input := struct {
		Mode         acp.ResearchMode
		Profile      acp.Profile
		Executable   string
		Dependencies []acp.LaunchDependency
		Sandbox      *acp.Option
		PolicyFile   string
		Policy       [sha256.Size]byte
	}{Mode: mode}
	var resolved acp.ResolvedLaunch
	if mode == acp.ResearchNative {
		resolved, err = r.checkNativeResearchLaunch(projectID, projectRoot, repoCommonDir, worktreesRoot)
		if err != nil {
			return researchLaunch{}, err
		}
		input.Profile = *proj.Research.Profile
		input.Sandbox = proj.Research.SandboxOption
		input.PolicyFile = proj.Research.PolicyFile
		policy, err := local.ReadSingleLinkPrivateFile(input.PolicyFile)
		if err != nil || len(policy) == 0 {
			return researchLaunch{}, domain.Conflict("trusted research policy file is unavailable; manual propose remains available")
		}
		input.Policy = sha256.Sum256(policy)
	} else {
		input.Profile = proj.Coordinator
		resolved, err = r.checkResearchCoordinator(proj, projectRoot, repoCommonDir, worktreesRoot)
		if err != nil {
			return researchLaunch{}, err
		}
	}
	input.Executable = resolved.Executable
	input.Dependencies = resolved.Dependencies
	data, err := json.Marshal(input)
	if err != nil {
		return researchLaunch{}, domain.Conflict("research policy fingerprint unavailable")
	}
	sum := sha256.Sum256(data)
	return researchLaunch{
		binding:      store.EpicResearchBinding{Mode: string(mode), Fingerprint: hex.EncodeToString(sum[:])},
		profile:      input.Profile,
		executable:   resolved.Executable,
		dependencies: resolved.Dependencies,
		sandbox:      input.Sandbox,
	}, nil
}

// CheckNativeResearchPaths verifies the declared HOME and command dependencies
// without starting an adapter. Policy support is verified during the ACP session.
func (r *ProjectReadiness) CheckNativeResearchPaths(projectID, projectRoot, repoCommonDir, worktreesRoot string) (string, error) {
	resolved, err := r.checkNativeResearchLaunch(projectID, projectRoot, repoCommonDir, worktreesRoot)
	return resolved.Executable, err
}

func (r *ProjectReadiness) checkNativeResearchLaunch(projectID, projectRoot, repoCommonDir, worktreesRoot string) (acp.ResolvedLaunch, error) {
	proj, ok := r.loadedProject(projectID)
	if !ok || !proj.Research.ValidNative() {
		return acp.ResolvedLaunch{}, domain.Conflict("trusted research profile is not configured; manual propose remains available")
	}
	profile := proj.Research.Profile
	if worktreesRoot == "" && r.paths.DataDir != "" {
		worktreesRoot = r.paths.DataDir + ".worktrees"
	}
	if local.ValidatePrivateDir(profile.Home) != nil ||
		homeOverlapsDaemon(profile.Home, r.paths.DataDir, r.paths.TokenFile, worktreesRoot) ||
		homeOverlapsProject(profile.Home, projectRoot, repoCommonDir) {
		return acp.ResolvedLaunch{}, domain.Conflict("trusted research HOME must be private and separate from project and daemon state")
	}
	// Check the selected HOME against other roles even when another role uses
	// a symlink alias, or two profiles declare the same HOME.
	otherConfig := r.config
	otherConfig.Projects = make(map[string]acp.Project, len(r.config.Projects))
	for id, other := range r.config.Projects {
		if id == projectID {
			other.Research = nil
		}
		otherConfig.Projects[id] = other
	}
	protected := ResearchPrivateDeniedPaths(r.paths, r.instance, otherConfig)
	if err := checkNativeResearchHome(profile.Home, protected); err != nil {
		return acp.ResolvedLaunch{}, err
	}
	if err := checkNativeResearchHome(profile.Home, WorkspaceForbiddenRoots(r.paths, r.instance, otherConfig)); err != nil {
		return acp.ResolvedLaunch{}, err
	}
	protected = append(protected, profile.Home)
	resolved, err := acp.ValidateResearchLaunch(profile.Command, acp.ResearchLaunchOptions{
		Mode:                 acp.ResearchNative,
		ProjectRoot:          projectRoot,
		RepoCommonDir:        repoCommonDir,
		ManagedWorktreesRoot: worktreesRoot,
		DeniedPaths:          protected,
	})
	if err != nil {
		return acp.ResolvedLaunch{}, domain.Conflict(err.Error())
	}
	return resolved, nil
}

func checkNativeResearchHome(home string, protected []string) error {
	for _, root := range protected {
		if homeOverlapsProject(root, home, "") {
			return domain.Conflict("trusted research HOME overlaps another configured private path")
		}
	}
	return nil
}

func (r *ProjectReadiness) loadedProject(projectID string) (acp.Project, bool) {
	if !r.acpLoaded || r.config.Projects == nil {
		return acp.Project{}, false
	}
	p, ok := r.config.Projects[projectID]
	return p, ok
}

func (r *ProjectReadiness) buildConfigured(mode domain.ReviewMode, hasACPProj bool, proj acp.Project) ProjectConfiguredSummary {
	out := ProjectConfiguredSummary{
		ReviewMode:                   mode,
		ReviewRequiredForNewRequests: mode == domain.ReviewModeRevmux,
		ACPConfigLoaded:              r.acpLoaded,
	}
	if !r.acpLoaded {
		return out
	}
	turnTimeout := r.config.TurnTimeoutSeconds
	if turnTimeout == 0 {
		turnTimeout = 900
	}
	out.TurnTimeoutSeconds = &turnTimeout
	if !hasACPProj {
		return out
	}
	out.ACPProjectConfigured = true
	out.CoordinatorProfileConfigured = len(proj.Coordinator.Command) > 0 && proj.Coordinator.Home != "" && proj.Coordinator.Model != ""
	out.DeveloperProfileConfigured = len(proj.Developer.Command) > 0 && proj.Developer.Home != "" && proj.Developer.Model != ""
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

func (r *ProjectReadiness) buildACPCheck(hasACPProj bool, proj acp.Project, projectRoot, repoCommonDir, worktreesRoot string) ACPReadinessCheck {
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
	if !r.acpLoaded {
		out.Status = CheckFail
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "acp_config_not_loaded",
			Message: "arteld is running without --acp-config; configure ACP profiles and restart arteld",
		})
		return out
	}

	out.Artelctl = checkArtelctlExecutable(r.config.Artelctl)
	if !hasACPProj {
		out.Status = CheckFail
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "acp_project_not_configured",
			Message: "project is not configured in arteld --acp-config; add coordinator and developer profiles and restart arteld",
		})
		return out
	}

	out.Coordinator = r.checkRoleProfile(proj.Coordinator, projectRoot, repoCommonDir, worktreesRoot)
	out.Developer = r.checkRoleProfile(proj.Developer, projectRoot, repoCommonDir, worktreesRoot)
	if out.Artelctl.Status == CheckPass && out.Coordinator.Status == CheckPass && out.Developer.Status == CheckPass && len(out.Issues) == 0 {
		out.Status = CheckPass
	} else {
		out.Status = CheckFail
	}
	return out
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

func (r *ProjectReadiness) checkRoleProfile(profile acp.Profile, projectRoot, repoCommonDir, worktreesRoot string) RoleReadinessCheck {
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

	_, launchErr := acp.VerifyRoleLaunch(profile.Command, r.config.Artelctl)
	execOK := launchErr == nil
	out.ExecutableOK = &execOK
	if !execOK {
		execCode, execMsg := launchIssue(launchErr)
		appendUniqueIssue(&out.Issues, execCode, execMsg)
	}

	homeOK := r.checkProfileHome(profile.Home, projectRoot, repoCommonDir, worktreesRoot, &out.Issues)
	out.HomeOK = &homeOK

	if execOK && homeOK && len(out.Issues) == 0 {
		out.Status = CheckPass
	} else {
		out.Status = CheckFail
	}
	return out
}

func (r *ProjectReadiness) checkProfileHome(home, projectRoot, repoCommonDir, worktreesRoot string, issues *[]ReadinessIssue) bool {
	homeOK := true
	if homeCode, homeMsg := checkCanonicalDir(home, "home"); homeCode != "" {
		homeOK = false
		appendUniqueIssue(issues, homeCode, homeMsg)
	}
	if homeOverlapsDaemon(home, r.paths.DataDir, r.paths.TokenFile, worktreesRoot) {
		homeOK = false
		appendUniqueIssue(issues, "home_overlaps_daemon_state", "profile HOME overlaps daemon data, credential, or worktrees state")
	}
	if homeOverlapsProject(home, projectRoot, repoCommonDir) {
		homeOK = false
		appendUniqueIssue(issues, "home_overlaps_project_root", "profile HOME overlaps registered project repository or Git common directory")
	}
	return homeOK
}

func launchIssue(err error) (code, msg string) {
	var lerr *acp.LaunchError
	if errors.As(err, &lerr) && lerr.Code != "" && lerr.Message != "" {
		return lerr.Code, lerr.Message
	}
	return "executable_not_executable", "configured executable is not executable"
}

func (r *ProjectReadiness) buildReviewCheck(mode domain.ReviewMode, hasACPProj bool, cfg *acp.ReviewConfig, projectRoot, repoCommonDir, worktreesRoot string) ReviewReadinessCheck {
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
		case !r.acpLoaded:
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
	protected := nonEmptyPaths(r.paths.DataDir, r.paths.TokenFile, projectRoot, repoCommonDir, worktreesRoot, reviewsRoot)

	reviewsRootOK := r.checkReviewsRoot(reviewsRoot, projectRoot, repoCommonDir, worktreesRoot, &out.Issues)
	out.ReviewsRootOK = &reviewsRootOK

	binaryOK := checkRevmuxBinary(cfg.Binary, protected, &out.Issues)
	out.BinaryOK = &binaryOK

	configDirOK := checkRevmuxDir(cfg.ConfigDir, "revmux_config_dir", protected, &out.Issues)
	out.ConfigDirOK = &configDirOK

	homeOK := checkRevmuxDir(cfg.Home, "revmux_home", protected, &out.Issues)
	out.HomeOK = &homeOK

	pathDirsOK := checkRevmuxPathDirs(cfg.PathDirs, protected, &out.Issues)
	out.PathDirsOK = &pathDirsOK

	agyOK := true
	if cfg.AgyBin != "" {
		out.AgyBinConfigured = true
		agyOK = checkRevmuxAgyBin(cfg.AgyBin, protected, &out.Issues)
		out.AgyBinOK = &agyOK
	}

	if reviewsRootOK && binaryOK && configDirOK && homeOK && pathDirsOK && agyOK && len(out.Issues) == 0 {
		out.Status = CheckPass
	} else {
		out.Status = CheckFail
	}
	return out
}

func (r *ProjectReadiness) checkReviewsRoot(reviewsRoot, projectRoot, repoCommonDir, worktreesRoot string, issues *[]ReadinessIssue) bool {
	if reviewsRoot == "" || !filepath.IsAbs(reviewsRoot) || filepath.Clean(reviewsRoot) != reviewsRoot {
		appendUniqueIssue(issues, "reviews_root_unsafe", "daemon reviews root path is unsafe or non-canonical")
		return false
	}
	if local.CheckNoSymlinks(reviewsRoot) != nil {
		appendUniqueIssue(issues, "reviews_root_unsafe", "daemon reviews root must not traverse symlinks")
		return false
	}
	err := local.ValidatePrivateDir(reviewsRoot)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if unix.Access(filepath.Dir(reviewsRoot), unix.W_OK|unix.X_OK) != nil {
			appendUniqueIssue(issues, "reviews_root_not_writable", "daemon reviews root parent directory is not writable or traversable")
			return false
		}
	case err != nil:
		appendUniqueIssue(issues, "reviews_root_unsafe", "daemon reviews root must be a private 0700 directory without symlinks")
		return false
	default:
		if resolved, evalErr := filepath.EvalSymlinks(reviewsRoot); evalErr != nil || resolved != reviewsRoot {
			appendUniqueIssue(issues, "reviews_root_unsafe", "daemon reviews root must be canonical")
			return false
		}
		if unix.Access(reviewsRoot, unix.W_OK|unix.X_OK) != nil {
			appendUniqueIssue(issues, "reviews_root_not_writable", "daemon reviews root directory is not writable or traversable")
			return false
		}
	}
	for _, other := range nonEmptyPaths(r.paths.DataDir, r.paths.TokenFile, projectRoot, repoCommonDir, worktreesRoot) {
		if pathsOverlap(reviewsRoot, other) {
			appendUniqueIssue(issues, "revmux_path_overlap", "revmux reviews root overlaps daemon or repository state")
			return false
		}
	}
	return true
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
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		appendUniqueIssue(issues, "revmux_binary_not_found", "configured revmux binary could not be resolved")
		return false
	}
	for _, candidate := range []string{path, filepath.Dir(path), resolved} {
		if overlapsAnyPath(candidate, protected) {
			appendUniqueIssue(issues, "revmux_path_overlap", "revmux binary or its directory overlaps protected repository or daemon paths")
			return false
		}
	}
	return ok
}

func checkRevmuxAgyBin(path string, protected []string, issues *[]ReadinessIssue) bool {
	code, msg := checkExecutable(path, "revmux_agy_bin")
	if code != "" {
		appendUniqueIssue(issues, code, msg)
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		appendUniqueIssue(issues, "revmux_agy_bin_not_found", "configured revmux agy binary could not be resolved")
		return false
	}
	for _, candidate := range []string{path, resolved} {
		if overlapsAnyPath(candidate, protected) {
			appendUniqueIssue(issues, "revmux_path_overlap", "revmux agy binary overlaps protected repository or daemon paths")
			return false
		}
	}
	return true
}

func checkRevmuxDir(path, prefix string, protected []string, issues *[]ReadinessIssue) bool {
	ok := true
	if code, msg := checkCanonicalDir(path, prefix); code != "" {
		ok = false
		appendUniqueIssue(issues, code, msg)
	}
	if path != "" && overlapsAnyPath(path, protected) {
		ok = false
		appendUniqueIssue(issues, "revmux_path_overlap", "revmux configuration or home directory overlaps protected repository or daemon paths")
	}
	return ok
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
		if overlapsAnyPath(dir, protected) {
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

func homeOverlapsDaemon(home, dataDir, tokenFile, worktreesRoot string) bool {
	if home == "" {
		return false
	}
	for _, protected := range nonEmptyPaths(dataDir, tokenFile, worktreesRoot) {
		if pathsOverlap(home, protected) {
			return true
		}
	}
	return false
}

func homeOverlapsProject(home, projectRoot, repoCommonDir string) bool {
	if home == "" {
		return false
	}
	candidates := []string{home}
	if resolved, err := filepath.EvalSymlinks(home); err == nil && resolved != home {
		candidates = append(candidates, resolved)
	}
	for _, candidate := range candidates {
		for _, protected := range nonEmptyPaths(projectRoot, repoCommonDir) {
			if pathsOverlap(candidate, protected) {
				return true
			}
		}
	}
	return false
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

func buildUnverified(mode domain.ReviewMode, revmuxConfigured bool) []UnverifiedItem {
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
