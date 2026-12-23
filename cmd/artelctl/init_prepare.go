package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/worktree"
)

func canonicalMainCheckoutPath(env *initEnvironment) (string, bool) {
	if env == nil || !env.workspace.GitRepository {
		return "", false
	}
	return app.CanonicalMainCheckoutPath(env.workspace.GitRoot, env.workspace.RepoCommonDir, env.mainCheckoutRoot)
}

var agentRecommendationOrder = []string{"codex", "agy", "claude", "pi"}

func buildInitReport(opts initCLIOptions, env *initEnvironment) initReport {
	report := initReport{
		Mode:           "preview",
		Status:         "preview",
		Applied:        false,
		Installation:   env.installation,
		Workspace:      env.workspace,
		Daemon:         env.daemon,
		ExistingConfig: env.existingCfg,
		Agents:         env.agents,
		Dependencies:   env.dependencies,
		Roles:          buildInitRoleCapabilities(env),
		CurrentProject: env.currentProject,
		Readiness:      env.currentReadiness,
		Blockers:       []initIssue{},
		MissingInputs:  []initMissingInput{},
		Limitations:    buildInitLimitations(env),
		Unverified:     buildInitUnverified(opts, env),
		NextSteps:      []string{},
	}

	switch env.daemon.State {
	case "discovery_error":
		if env.daemon.Issue != nil {
			appendUniqueInitIssue(&report.Blockers, env.daemon.Issue.Code, env.daemon.Issue.Message)
		} else {
			appendUniqueInitIssue(&report.Blockers, "daemon_discovery_error", "verified daemon discovery failed")
		}
		report.Team = emptyInitTeam("daemon_catalog", opts)
		report.NextSteps = append(report.NextSteps, "Verify running arteld endpoint/version and discovery metadata before connecting; do not start a second daemon.")
	case "running":
		planLiveDaemonInit(opts, env, &report)
	default:
		planOfflineInit(opts, env, &report)
	}
	if report.Team.Mode == "indeterminate" {
		report.Limitations = append(report.Limitations, "team adapter mix is indeterminate because at least one selected catalog profile uses an unrecognized adapter command")
	}
	report.Isolation = buildInitIsolationInfo(opts, env, report.Team, report.CurrentProject)
	return report
}

func isExplicitIdempotentLiveAttach(opts initCLIOptions) bool {
	return opts.apply && opts.approveAttach && opts.requestID != ""
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func buildInitIsolationInfo(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation, cur *initCurrentProjectInfo) initIsolationInfo {
	notes := []string{
		"native agent sandboxes are enabled by default where supported (agy --sandbox, Codex workspace/research policy)",
		"Landlock research isolation is strictly opt-in (--isolation landlock) and never weakens existing policies",
	}
	effective := resolveEffectiveIsolation(opts, env, team, cur)
	landlockOptIn := opts.isolation == initIsolationLandloc
	if cur != nil && cur.Attached && cur.Configured != nil {
		landlockOptIn = cur.Configured.ResearchMode != nil && *cur.Configured.ResearchMode == acp.ResearchLandlock
	}
	if opts.isolation == initIsolationLandloc && !env.dependencies.LandlockSupported {
		notes = append(notes, "host lacks Linux Landlock ABI >= 9 or seccomp-BPF; --isolation landlock fails closed")
	}
	return initIsolationInfo{
		RequestedMode:           opts.isolation,
		EffectiveMode:           effective,
		NativeSandboxDefault:    true,
		LandlockOptIn:           landlockOptIn,
		LandlockSupported:       env.dependencies.LandlockSupported,
		PreservesExistingPolicy: true,
		Notes:                   notes,
	}
}

func resolveEffectiveIsolation(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation, cur *initCurrentProjectInfo) string {
	if env.daemon.State == "running" && cur != nil && cur.Attached {
		if cur.Configured != nil && cur.Configured.ResearchMode != nil {
			return string(*cur.Configured.ResearchMode)
		}
		return initIsolationNative
	}
	if env.daemon.State == "running" {
		if opts.isolation == initIsolationLandloc || daemonResearchProfileIsLandlock(env.daemon.Catalog, team.ResearchProfile) {
			if !env.dependencies.LandlockSupported || !daemonResearchProfileIsLandlock(env.daemon.Catalog, team.ResearchProfile) {
				return "unavailable"
			}
			if opts.hasIsolation && opts.isolation == initIsolationNative {
				return "unavailable"
			}
			return initIsolationLandloc
		}
		return initIsolationNative
	}
	offlineLandlock := opts.isolation == initIsolationLandloc || offlineResearchProfileIsLandlock(env, team.ResearchProfile)
	if offlineLandlock {
		if !env.dependencies.LandlockSupported {
			return "unavailable"
		}
		if opts.hasIsolation && opts.isolation == initIsolationNative {
			return "unavailable"
		}
		return initIsolationLandloc
	}
	return initIsolationNative
}

func offlineResearchProfileIsLandlock(env *initEnvironment, name string) bool {
	if !env.hasLoadedCfg || name == "" {
		return false
	}
	res, ok := env.loadedExisting.ResearchProfiles[name]
	return ok && res.EffectiveMode() == acp.ResearchLandlock
}

func daemonResearchProfileIsLandlock(cat *app.ACPProfileCatalogResponse, name string) bool {
	if cat == nil || name == "" {
		return false
	}
	for _, r := range cat.ResearchProfiles {
		if r.Name == name {
			return r.Mode == acp.ResearchLandlock
		}
	}
	return false
}

func hasAnyCatalogReview(env *initEnvironment) bool {
	return (env.daemon.Catalog != nil && len(env.daemon.Catalog.ReviewProfiles) > 0) ||
		(env.existingCfg.Catalog != nil && len(env.existingCfg.Catalog.ReviewProfiles) > 0)
}

func hasAnyCatalogResearch(env *initEnvironment) bool {
	return (env.daemon.Catalog != nil && len(env.daemon.Catalog.ResearchProfiles) > 0) ||
		(env.existingCfg.Catalog != nil && len(env.existingCfg.Catalog.ResearchProfiles) > 0)
}

func hasAnyCatalogDeliveryChecks(env *initEnvironment) bool {
	return (env.daemon.Catalog != nil && len(env.daemon.Catalog.DeliveryCheckProfiles) > 0) ||
		(env.existingCfg.Catalog != nil && len(env.existingCfg.Catalog.DeliveryCheckProfiles) > 0)
}

func buildInitRoleCapabilities(env *initEnvironment) initRoleCapabilities {
	roles := []string{"coordinator", "developer"}
	if env.dependencies.RevmuxInstalled || hasAnyCatalogReview(env) {
		roles = append(roles, "review")
	}
	if env.dependencies.LandlockSupported || canCreateNativeResearchProfile(env) || hasAnyCatalogResearch(env) {
		roles = append(roles, "research")
	}
	if hasAnyCatalogDeliveryChecks(env) {
		roles = append(roles, "delivery_checks")
	}

	profiles := collectInitAvailableProfileNames(env)
	availAgents := make([]string, 0, len(env.agents))
	for _, a := range env.agents {
		if a.ACPReady {
			availAgents = append(availAgents, a.ID)
		}
	}

	return initRoleCapabilities{
		AvailableRoles:      roles,
		AvailableProfiles:   profiles,
		AvailableAgents:     availAgents,
		ManualModeAvailable: true,
	}
}

func collectInitAvailableProfileNames(env *initEnvironment) []string {
	profiles := make([]string, 0, 8)
	if env.daemon.State == "running" && env.daemon.Catalog != nil {
		for _, p := range env.daemon.Catalog.Profiles {
			profiles = append(profiles, p.Name)
		}
		return profiles
	}
	if env.existingCfg.Catalog != nil {
		for _, p := range env.existingCfg.Catalog.Profiles {
			profiles = append(profiles, p.Name)
		}
	}
	return profiles
}

func buildInitLimitations(env *initEnvironment) []string {
	out := []string{
		"artelctl init never starts or restarts arteld, never enables autostart, and never runs models, adapters, research, or revmux",
		"local init and projects readiness never verify provider login, API keys, quotas, or model availability",
		"autonomous requests stay within local verified Git revisions (no git push, remote PR, publish, or deploy)",
	}
	if !env.dependencies.LandlockSupported {
		out = append(out, "host kernel does not support Linux Landlock ABI >= 9 + seccomp research isolation")
	}
	return out
}

func buildInitUnverified(opts initCLIOptions, env *initEnvironment) []app.UnverifiedItem {
	items := []app.UnverifiedItem{
		{
			Code:    "adapter_execution_not_run",
			Message: "ACP adapter processes were not launched; startup and ACP protocol handshake are unverified",
		},
		{
			Code:    "adapter_auth_and_model_not_checked",
			Message: "Adapter sign-in, credentials, quotas, and model availability were not checked or guessed",
		},
		{
			Code:    "live_session_not_checked",
			Message: "No model turn, research run, or live agent session was started during init",
		},
		{
			Code:    "worktree_creation_not_executed",
			Message: "No trial project, request, branch, or Git worktree was created during init",
		},
	}
	if opts.reviewMode == string(domain.ReviewModeRevmux) || opts.review != "" ||
		(env.currentProject != nil && env.currentProject.Project.ReviewMode == domain.ReviewModeRevmux) {
		items = append(items, app.UnverifiedItem{
			Code:    "revmux_execution_not_run",
			Message: "External revmux review process, profiles, and reviewer model backends were not executed",
		})
	}
	return items
}

func planLiveDaemonInit(opts initCLIOptions, env *initEnvironment, report *initReport) {
	if env.daemon.Issue != nil {
		appendUniqueInitIssue(&report.Blockers, env.daemon.Issue.Code, env.daemon.Issue.Message)
	}
	if !env.daemon.OwnerAuthOK {
		report.Team = emptyInitTeam("daemon_catalog", opts)
		return
	}
	if env.currentReadinessErr != nil {
		appendUniqueInitIssue(&report.Blockers, "readiness_check_failed", env.currentReadinessErr.Error())
		report.Team = emptyInitTeam("daemon_catalog", opts)
		return
	}
	if opts.projectID != "" && env.currentProject == nil {
		appendUniqueInitIssue(&report.Blockers, "unknown_project", "specified --project UUID was not found in running arteld")
		report.Team = emptyInitTeam("daemon_catalog", opts)
		return
	}
	if env.currentProject != nil && env.currentProject.Attached && !isExplicitIdempotentLiveAttach(opts) {
		planLiveAlreadyConfigured(opts, env, report)
		return
	}
	if !env.daemon.ACPConfigLoaded {
		appendUniqueInitIssue(&report.Blockers, "daemon_manual_mode", "running arteld has no --acp-config loaded (manual mode preserved; stop arteld manually and restart with --acp-config to enable live project attachment)")
		report.Team = emptyInitTeam("daemon_catalog", opts)
		report.NextSteps = append(report.NextSteps, "Stop the manual arteld instance explicitly when ready, prepare private config offline with artelctl init --apply, then start arteld manually with --acp-config.")
		return
	}
	planLiveUnattachedProject(opts, env, report)
}

func emptyInitTeam(source string, opts initCLIOptions) initTeamRecommendation {
	return initTeamRecommendation{
		Mode:                     "unavailable",
		Source:                   source,
		ReviewMode:               opts.reviewMode,
		MaxConcurrentRequests:    opts.maxConcurrent,
		CanCustomizeRoles:        true,
		SeparateSessionsEnforced: true,
	}
}

func planLiveAlreadyConfigured(opts initCLIOptions, env *initEnvironment, report *initReport) {
	cur := env.currentProject
	report.Status = "already_configured"
	team := initTeamRecommendation{
		Mode:                     "existing_catalog",
		Source:                   "daemon_catalog",
		ReviewMode:               string(cur.Project.ReviewMode),
		MaxConcurrentRequests:    1,
		CanCustomizeRoles:        false,
		SeparateSessionsEnforced: true,
	}
	populateTeamFromConfigured(cur.Configured, &team)
	report.Team = team

	checkLiveRepeatConflicts(opts, env, cur, &report.Blockers)
	if env.currentReadiness != nil && !env.currentReadiness.Ready {
		report.NextSteps = append(report.NextSteps, "Inspect readiness issues above; local readiness is separate from provider login and model checks.")
	} else {
		report.NextSteps = append(report.NextSteps, "Project is already configured in the running arteld instance (no duplicate registration or rebind needed).")
	}
}

func populateTeamFromConfigured(cfg *app.ProjectConfiguredSummary, team *initTeamRecommendation) {
	if cfg == nil {
		return
	}
	if cfg.MaxConcurrentRequests != nil {
		team.MaxConcurrentRequests = *cfg.MaxConcurrentRequests
	}
	if cfg.CoordinatorProfile != nil {
		team.Coordinator = initRolePlan{
			Selection:       cfg.CoordinatorProfile.Name,
			ProfileName:     cfg.CoordinatorProfile.Name,
			ProfileVersion:  cfg.CoordinatorProfile.Version,
			ReusesExisting:  true,
			IsolatedSession: true,
		}
	}
	if cfg.DeveloperProfile != nil {
		team.Developer = initRolePlan{
			Selection:       cfg.DeveloperProfile.Name,
			ProfileName:     cfg.DeveloperProfile.Name,
			ProfileVersion:  cfg.DeveloperProfile.Version,
			ReusesExisting:  true,
			IsolatedSession: true,
		}
	}
	if cfg.ReviewProfile != nil {
		team.ReviewProfile = cfg.ReviewProfile.Name
		team.ReviewProfileVersion = cfg.ReviewProfile.Version
	}
	if cfg.ResearchProfile != nil {
		team.ResearchProfile = cfg.ResearchProfile.Name
		team.ResearchProfileVersion = cfg.ResearchProfile.Version
	}
	if cfg.DeliveryChecksProfile != nil {
		team.DeliveryChecksProfile = cfg.DeliveryChecksProfile.Name
		team.DeliveryChecksVersion = cfg.DeliveryChecksProfile.Version
	}
}

func checkExpectedGitRepoIdentityPins(opts initCLIOptions, ws initWorkspaceInfo, blockers *[]initIssue) {
	if opts.expectedRepoCommonDir != "" && (!ws.GitRepository || ws.RepoCommonDir != opts.expectedRepoCommonDir) {
		appendUniqueInitIssue(blockers, "expected_repo_common_dir_mismatch", "current Git common directory does not match --expected-repo-common-dir")
	}
	if opts.expectedObjectFormat != "" && (!ws.GitRepository || ws.ObjectFormat != opts.expectedObjectFormat) {
		appendUniqueInitIssue(blockers, "expected_object_format_mismatch", "current Git object format does not match --expected-object-format")
	}
}

func checkExpectedGitIdentityPins(opts initCLIOptions, ws initWorkspaceInfo, blockers *[]initIssue) {
	if opts.expectedHead != "" && (!ws.HeadPresent || ws.HeadRevision != opts.expectedHead) {
		appendUniqueInitIssue(blockers, "expected_head_mismatch", "current Git HEAD does not match --expected-head")
	}
	checkExpectedGitRepoIdentityPins(opts, ws, blockers)
}

func checkLiveRepeatConflicts(opts initCLIOptions, env *initEnvironment, cur *initCurrentProjectInfo, blockers *[]initIssue) {
	if opts.hasRoot && (!env.workspace.GitRepository || env.workspace.GitRoot != cur.Project.RootPath) {
		appendUniqueInitIssue(blockers, "project_root_mismatch", "specified --root does not match registered project root")
	}
	checkExpectedGitIdentityPins(opts, env.workspace, blockers)
	if cur.BindingSource == app.BindingSourceDurableInvalid {
		appendUniqueInitIssue(blockers, "existing_binding_invalid", "project has an existing durable ACP binding that failed catalog verification; restore matching profile versions before continuing")
		return
	}
	if opts.hasReviewMode && domain.ReviewMode(opts.reviewMode) != cur.Project.ReviewMode {
		if cur.Project.ReviewMode == domain.ReviewModeRevmux && domain.ReviewMode(opts.reviewMode) == domain.ReviewModeCoordinator {
			appendUniqueInitIssue(blockers, "policy_weakening_rejected", "cannot weaken existing project review_mode from revmux to coordinator")
		} else {
			appendUniqueInitIssue(blockers, "existing_binding_immutable", "project is already attached with a different review_mode and cannot be silently altered")
		}
	}
	if cur.Configured == nil {
		return
	}
	if opts.hasMaxConcurrent && cur.Configured.MaxConcurrentRequests != nil && opts.maxConcurrent != *cur.Configured.MaxConcurrentRequests {
		appendUniqueInitIssue(blockers, "existing_binding_immutable", "project is already attached with a different max_concurrent_requests")
	}
	checkLiveRepeatIsolationConflict(opts, env, cur.Configured, blockers)
	checkLiveProfileRefConflict(opts.coordinator, opts.coordinatorVersion, cur.Configured.CoordinatorProfile, "coordinator", blockers)
	checkLiveProfileRefConflict(opts.developer, opts.developerVersion, cur.Configured.DeveloperProfile, "developer", blockers)
	checkLiveProfileRefConflict(opts.review, opts.reviewVersion, cur.Configured.ReviewProfile, "review", blockers)
	checkLiveProfileRefConflict(opts.research, opts.researchVersion, cur.Configured.ResearchProfile, "research", blockers)
	checkLiveProfileRefConflict(opts.deliveryChecks, opts.deliveryChecksVersion, cur.Configured.DeliveryChecksProfile, "delivery_checks", blockers)
}

func checkLiveRepeatIsolationConflict(opts initCLIOptions, env *initEnvironment, cfg *app.ProjectConfiguredSummary, blockers *[]initIssue) {
	if !opts.hasIsolation {
		return
	}
	actualLandlock := cfg.ResearchMode != nil && *cfg.ResearchMode == acp.ResearchLandlock
	switch opts.isolation {
	case initIsolationLandloc:
		if !env.dependencies.LandlockSupported {
			appendUniqueInitIssue(blockers, "landlock_unavailable", "requested --isolation landlock is unavailable on this host")
		}
		if !actualLandlock {
			appendUniqueInitIssue(blockers, "existing_binding_immutable", "project is already configured without landlock research isolation")
		}
	case initIsolationNative:
		if actualLandlock {
			appendUniqueInitIssue(blockers, "policy_weakening_rejected", "cannot weaken existing project research isolation from landlock to native")
		}
	}
}

func checkLiveProfileRefConflict(name, version string, current *domain.ProfileRef, role string, blockers *[]initIssue) {
	if name == "" {
		return
	}
	if current == nil || current.Name != name || (version != "" && current.Version != version) {
		appendUniqueInitIssue(blockers, "existing_binding_immutable", "project is already configured; cannot replace active "+role+" binding via init")
	}
}

func planLiveUnattachedProject(opts initCLIOptions, env *initEnvironment, report *initReport) {
	pinnedReplay := isExplicitIdempotentLiveAttach(opts) && opts.expectedHead != ""
	switch {
	case !env.workspace.GitRepository:
		appendUniqueInitIssue(&report.Blockers, "not_git_repository", "target directory must be inside a non-bare local Git repository to attach")
	case !pinnedReplay && !env.workspace.HeadPresent:
		appendUniqueInitIssue(&report.Blockers, "head_commit_missing", "Git repository must have a committed HEAD before attaching")
	case !pinnedReplay && !env.workspace.WorktreeConstraintsOK:
		appendUniqueInitIssue(&report.Blockers, "worktree_constraints_failed", "repository failed local worktree or protected path readiness checks")
	}
	if pinnedReplay {
		checkExpectedGitRepoIdentityPins(opts, env.workspace, &report.Blockers)
	} else {
		checkExpectedGitIdentityPins(opts, env.workspace, &report.Blockers)
	}

	effectiveReviewMode := domain.ReviewMode(opts.reviewMode)
	if env.currentProject != nil && (opts.projectID != "" || !opts.apply) {
		if opts.hasRoot && env.workspace.GitRoot != env.currentProject.Project.RootPath {
			appendUniqueInitIssue(&report.Blockers, "project_root_mismatch", "specified --root does not match registered project root")
		}
		if env.currentProject.Project.Archived {
			appendUniqueInitIssue(&report.Blockers, "project_archived", "registered project is archived and cannot be attached")
		}
		switch {
		case !opts.hasReviewMode:
			effectiveReviewMode = env.currentProject.Project.ReviewMode
		case env.currentProject.Project.ReviewMode == domain.ReviewModeRevmux && effectiveReviewMode == domain.ReviewModeCoordinator:
			appendUniqueInitIssue(&report.Blockers, "policy_weakening_rejected", "cannot weaken existing project review_mode from revmux to coordinator")
		case env.currentProject.Project.ReviewMode != effectiveReviewMode:
			appendUniqueInitIssue(&report.Blockers, "review_mode_mismatch", "requested --review-mode does not match existing registered project review_mode")
		}
	}

	cat := env.daemon.Catalog
	team := selectDaemonTeam(opts, env, cat, effectiveReviewMode, &report.Blockers, &report.MissingInputs)
	report.Team = team
	if len(report.Blockers) > 0 {
		report.NextSteps = append(report.NextSteps, "Resolve the reported blockers above and re-run artelctl init to preview before attaching.")
		return
	}
	if attachCmd := buildLiveAttachCommand(opts, env, team, false); attachCmd != "" {
		report.NextSteps = append(report.NextSteps, "To attach this repository to the running arteld with explicit owner permission: "+attachCmd)
	} else {
		report.NextSteps = append(report.NextSteps, artelctlHintUnavailableStep(env, "Live attach command omitted"))
	}
}

func selectDaemonTeam(
	opts initCLIOptions,
	env *initEnvironment,
	cat *app.ACPProfileCatalogResponse,
	reviewMode domain.ReviewMode,
	blockers *[]initIssue,
	missing *[]initMissingInput,
) initTeamRecommendation {
	team := initTeamRecommendation{
		Mode:                     "unavailable",
		Source:                   "daemon_catalog",
		ReviewMode:               string(reviewMode),
		MaxConcurrentRequests:    opts.maxConcurrent,
		CanCustomizeRoles:        true,
		SeparateSessionsEnforced: true,
	}
	if cat == nil || len(cat.Profiles) == 0 {
		appendUniqueInitIssue(blockers, "no_daemon_profiles", "running arteld catalog has no trusted named role profiles available")
		return team
	}

	byName := make(map[string]acp.SafeRoleProfileSummary, len(cat.Profiles))
	for _, p := range cat.Profiles {
		byName[p.Name] = p
	}
	defaultCoord, defaultDev := recommendDaemonRolePair(cat.Profiles)
	coord, coordOK := resolveDaemonRoleProfile(opts.coordinator, opts.coordinatorVersion, defaultCoord, byName, "coordinator", blockers)
	dev, devOK := resolveDaemonRoleProfile(opts.developer, opts.developerVersion, defaultDev, byName, "developer", blockers)
	if coordOK {
		team.Coordinator = initRolePlan{
			Selection:       coord.Name,
			ProfileName:     coord.Name,
			ProfileVersion:  coord.Version,
			Agent:           derefString(coord.Adapter),
			ReusesExisting:  true,
			IsolatedSession: true,
			ModelProvided:   coord.Model != nil && *coord.Model != "",
		}
	}
	if devOK {
		team.Developer = initRolePlan{
			Selection:       dev.Name,
			ProfileName:     dev.Name,
			ProfileVersion:  dev.Version,
			Agent:           derefString(dev.Adapter),
			ReusesExisting:  true,
			IsolatedSession: true,
			ModelProvided:   dev.Model != nil && *dev.Model != "",
		}
	}
	if coordOK && devOK {
		team.Mode = classifyInitTeamMode(team.Coordinator, team.Developer)
	}

	resolveDaemonOptionalProfiles(opts, env, cat, reviewMode, &team, blockers, missing)
	return team
}

func recommendDaemonRolePair(profiles []acp.SafeRoleProfileSummary) (acp.SafeRoleProfileSummary, acp.SafeRoleProfileSummary) {
	if len(profiles) == 0 {
		return acp.SafeRoleProfileSummary{}, acp.SafeRoleProfileSummary{}
	}
	if len(profiles) == 1 {
		return profiles[0], profiles[0]
	}
	coordIdx := -1
	for i, p := range profiles {
		if strings.Contains(strings.ToLower(p.Name), "coord") {
			coordIdx = i
			break
		}
	}
	if coordIdx < 0 {
		coordIdx = 0
	}
	devIdx := pickDaemonDevIndex(profiles, coordIdx)
	return profiles[coordIdx], profiles[devIdx]
}

func pickDaemonDevIndex(profiles []acp.SafeRoleProfileSummary, coordIdx int) int {
	coordAdapter := derefString(profiles[coordIdx].Adapter)
	devNameDiffAdapter := -1
	anyDiffAdapter := -1
	devNameIdx := -1
	fallbackIdx := -1
	for i, p := range profiles {
		if i == coordIdx {
			continue
		}
		if fallbackIdx < 0 {
			fallbackIdx = i
		}
		isDevName := strings.Contains(strings.ToLower(p.Name), "dev")
		if isDevName && devNameIdx < 0 {
			devNameIdx = i
		}
		pAdapter := derefString(p.Adapter)
		diffAdapter := coordAdapter != "" && pAdapter != "" && pAdapter != coordAdapter
		if diffAdapter && anyDiffAdapter < 0 {
			anyDiffAdapter = i
		}
		if diffAdapter && isDevName && devNameDiffAdapter < 0 {
			devNameDiffAdapter = i
		}
	}
	for _, idx := range []int{devNameDiffAdapter, anyDiffAdapter, devNameIdx, fallbackIdx} {
		if idx >= 0 {
			return idx
		}
	}
	return coordIdx
}

func resolveDaemonRoleProfile(
	selectedName, selectedVersion string,
	fallback acp.SafeRoleProfileSummary,
	byName map[string]acp.SafeRoleProfileSummary,
	role string,
	blockers *[]initIssue,
) (acp.SafeRoleProfileSummary, bool) {
	if selectedName == "" {
		return fallback, true
	}
	prof, ok := byName[selectedName]
	if !ok {
		appendUniqueInitIssue(blockers, "unknown_"+role+"_profile", role+" profile is not available in running arteld catalog")
		return acp.SafeRoleProfileSummary{}, false
	}
	if selectedVersion != "" && selectedVersion != prof.Version {
		appendUniqueInitIssue(blockers, role+"_profile_version_mismatch", role+" profile version does not match running arteld catalog")
		return acp.SafeRoleProfileSummary{}, false
	}
	return prof, true
}

func matchCatalogVersion(name, wantVersion, role string, lookup func() (string, bool), blockers *[]initIssue) (string, string, bool) {
	gotVer, ok := lookup()
	if !ok {
		appendUniqueInitIssue(blockers, "unknown_"+role+"_profile", role+" profile is not available in running arteld catalog")
		return "", "", false
	}
	if wantVersion != "" && wantVersion != gotVer {
		appendUniqueInitIssue(blockers, role+"_profile_version_mismatch", role+" profile version does not match running arteld catalog")
		return "", "", false
	}
	return name, gotVer, true
}

func resolveDaemonOptionalProfiles(
	opts initCLIOptions,
	env *initEnvironment,
	cat *app.ACPProfileCatalogResponse,
	reviewMode domain.ReviewMode,
	team *initTeamRecommendation,
	blockers *[]initIssue,
	missing *[]initMissingInput,
) {
	resolveDaemonReviewSelection(opts, cat, reviewMode, team, blockers, missing)
	resolveDaemonResearchSelection(opts, env, cat, team, blockers, missing)
	if opts.deliveryChecks != "" {
		name, ver, ok := matchCatalogVersion(opts.deliveryChecks, opts.deliveryChecksVersion, "delivery_checks", func() (string, bool) {
			for _, d := range cat.DeliveryCheckProfiles {
				if d.Name == opts.deliveryChecks {
					return d.Version, true
				}
			}
			return "", false
		}, blockers)
		if ok {
			team.DeliveryChecksProfile = name
			team.DeliveryChecksVersion = ver
		}
	}
}

func validateLocalMatchingDaemonNativeResearch(opts initCLIOptions, env *initEnvironment, matched *acp.SafeResearchProfileSummary, blockers *[]initIssue) bool {
	if matched == nil || matched.Mode == acp.ResearchLandlock || isExplicitIdempotentLiveAttach(opts) || env == nil || !env.hasLoadedCfg {
		return true
	}
	localRes, ok := env.loadedExisting.ResearchProfiles[matched.Name]
	if !ok || localRes.Version() != matched.Version || localRes.EffectiveMode() != acp.ResearchNative {
		return true
	}
	mainCheckout, _ := canonicalMainCheckoutPath(env)
	if err := app.ValidateNativeResearchPolicyFile(localRes, mainCheckout); err != nil {
		appendUniqueInitIssue(blockers, "native_research_policy_invalid", err.Error())
		return false
	}
	return true
}

func selectNamedDaemonResearch(
	opts initCLIOptions,
	env *initEnvironment,
	cat *app.ACPProfileCatalogResponse,
	team *initTeamRecommendation,
	blockers *[]initIssue,
) {
	var matched *acp.SafeResearchProfileSummary
	for i := range cat.ResearchProfiles {
		if cat.ResearchProfiles[i].Name == opts.research {
			matched = &cat.ResearchProfiles[i]
			break
		}
	}
	if matched == nil {
		appendUniqueInitIssue(blockers, "unknown_research_profile", "research profile is not available in running arteld catalog")
		return
	}
	if opts.researchVersion != "" && opts.researchVersion != matched.Version {
		appendUniqueInitIssue(blockers, "research_profile_version_mismatch", "research profile version does not match running arteld catalog")
		return
	}
	if matched.Mode == acp.ResearchLandlock {
		if err := probeInitResearchMode(acp.ResearchLandlock); err != nil {
			appendInitResearchHostBlocker(err, blockers)
			return
		}
	} else if err := probeInitResearchMode(acp.ResearchNative); err != nil {
		appendInitResearchHostBlocker(err, blockers)
		return
	}
	if opts.isolation == initIsolationLandloc && matched.Mode != acp.ResearchLandlock {
		appendUniqueInitIssue(blockers, "research_isolation_conflict", "selected --research profile does not use landlock isolation")
		return
	}
	if opts.hasIsolation && opts.isolation == initIsolationNative && matched.Mode == acp.ResearchLandlock {
		appendUniqueInitIssue(blockers, "research_isolation_conflict", "selected --research profile uses landlock which conflicts with --isolation native")
		return
	}
	if !validateLocalMatchingDaemonNativeResearch(opts, env, matched, blockers) {
		return
	}
	team.ResearchProfile = matched.Name
	team.ResearchProfileVersion = matched.Version
}

func appendInitResearchHostBlocker(err error, blockers *[]initIssue) {
	if err == nil {
		return
	}
	if errors.Is(err, acp.ErrResearchSupervisionUnavailable) {
		appendUniqueInitIssue(blockers, "research_supervision_unavailable", "research supervision is unavailable on this host; continue without a research profile")
		return
	}
	appendUniqueInitIssue(blockers, "landlock_unavailable", "requested --isolation landlock or Landlock research profile is unavailable on this host")
}

func resolveDaemonResearchSelection(
	opts initCLIOptions,
	env *initEnvironment,
	cat *app.ACPProfileCatalogResponse,
	team *initTeamRecommendation,
	blockers *[]initIssue,
	missing *[]initMissingInput,
) {
	if opts.isolation == initIsolationLandloc {
		if err := probeInitResearchMode(acp.ResearchLandlock); err != nil {
			appendInitResearchHostBlocker(err, blockers)
		}
	}
	if opts.research != "" {
		selectNamedDaemonResearch(opts, env, cat, team, blockers)
		return
	}
	if opts.isolation != initIsolationLandloc {
		return
	}
	landlockProfiles := make([]acp.SafeResearchProfileSummary, 0, len(cat.ResearchProfiles))
	for _, r := range cat.ResearchProfiles {
		if r.Mode == acp.ResearchLandlock {
			landlockProfiles = append(landlockProfiles, r)
		}
	}
	switch len(landlockProfiles) {
	case 0:
		appendUniqueInitIssue(blockers, "missing_landlock_research_profile", "requested --isolation landlock requires a landlock research profile in running arteld catalog")
	case 1:
		team.ResearchProfile = landlockProfiles[0].Name
		team.ResearchProfileVersion = landlockProfiles[0].Version
	default:
		*missing = append(*missing, initMissingInput{
			Flag:        "--research",
			Description: "select one landlock research profile from running arteld catalog",
		})
	}
}

func resolveDaemonReviewSelection(
	opts initCLIOptions,
	cat *app.ACPProfileCatalogResponse,
	reviewMode domain.ReviewMode,
	team *initTeamRecommendation,
	blockers *[]initIssue,
	missing *[]initMissingInput,
) {
	if opts.review != "" {
		name, ver, ok := matchCatalogVersion(opts.review, opts.reviewVersion, "review", func() (string, bool) {
			for _, r := range cat.ReviewProfiles {
				if r.Name == opts.review {
					return r.Version, true
				}
			}
			return "", false
		}, blockers)
		if ok {
			team.ReviewProfile = name
			team.ReviewProfileVersion = ver
		}
		return
	}
	if reviewMode != domain.ReviewModeRevmux {
		return
	}
	switch len(cat.ReviewProfiles) {
	case 0:
		appendUniqueInitIssue(blockers, "missing_review_profile", "review_mode revmux requires a trusted review profile in arteld catalog")
	case 1:
		team.ReviewProfile = cat.ReviewProfiles[0].Name
		team.ReviewProfileVersion = cat.ReviewProfiles[0].Version
	default:
		*missing = append(*missing, initMissingInput{
			Flag:        "--review",
			Description: "select one trusted review profile from daemon catalog for review_mode revmux",
		})
	}
}

func appendCommandFlag(args *[]string, flagName, value string) {
	if value == "" {
		return
	}
	*args = append(*args, flagName, shellQuote(value))
}

func buildLiveAttachCommand(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation, afterPrepare bool) string {
	cli := preferredArtelctlBin(env)
	if cli == "" {
		return ""
	}
	args := []string{shellQuote(cli), "init", "--apply", "--approve-attach"}
	appendLiveAttachTargetFlags(&args, opts, env)
	appendLiveAttachRoleFlags(&args, opts, team, afterPrepare)
	return strings.Join(args, " ")
}

func buildLivePreviewCommand(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation, afterPrepare bool) string {
	cli := preferredArtelctlBin(env)
	if cli == "" {
		return ""
	}
	args := []string{shellQuote(cli), "init"}
	appendLiveAttachTargetFlags(&args, opts, env)
	appendLiveAttachRoleFlags(&args, opts, team, afterPrepare)
	return strings.Join(args, " ")
}

func buildOfflineLiveFollowUpStep(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation) string {
	if env.workspace.GitRoot == "" && opts.projectID == "" {
		return ""
	}
	if opts.projectID == "" && env.workspace.GitRepository && env.workspace.HeadPresent && env.workspace.HeadRevision != "" {
		if cmd := buildLiveAttachCommand(opts, env, team, true); cmd != "" {
			return "Once arteld is running, attach this repository explicitly with: " + cmd
		}
		return artelctlHintUnavailableStep(env, "Follow-up live attach command omitted")
	}
	if cmd := buildLivePreviewCommand(opts, env, team, true); cmd != "" {
		return "Once arteld is running, run live preview to inspect the target repository and its committed HEAD before attaching: " + cmd
	}
	return artelctlHintUnavailableStep(env, "Follow-up live preview command omitted")
}

func appendLiveAttachTargetFlags(args *[]string, opts initCLIOptions, env *initEnvironment) {
	switch {
	case opts.projectID != "":
		appendCommandFlag(args, "--project", opts.projectID)
	case env.currentProject != nil:
		appendCommandFlag(args, "--project", env.currentProject.Project.ID)
	default:
		appendCommandFlag(args, "--name", opts.name)
		if opts.hasDescription {
			*args = append(*args, "--description", shellQuote(opts.description))
		}
	}
	if env.workspace.GitRoot != "" {
		appendCommandFlag(args, "--root", env.workspace.GitRoot)
	} else if opts.hasRoot {
		appendCommandFlag(args, "--root", opts.root)
	}
	if env.workspace.HeadRevision != "" && (opts.projectID == "" || env.daemon.State == "running") {
		appendCommandFlag(args, "--expected-head", env.workspace.HeadRevision)
	} else if opts.expectedHead != "" {
		appendCommandFlag(args, "--expected-head", opts.expectedHead)
	}
	if env.workspace.RepoCommonDir != "" && (opts.projectID == "" || env.daemon.State == "running") {
		appendCommandFlag(args, "--expected-repo-common-dir", env.workspace.RepoCommonDir)
	} else if opts.expectedRepoCommonDir != "" {
		appendCommandFlag(args, "--expected-repo-common-dir", opts.expectedRepoCommonDir)
	}
	if env.workspace.ObjectFormat != "" && (opts.projectID == "" || env.daemon.State == "running") {
		appendCommandFlag(args, "--expected-object-format", env.workspace.ObjectFormat)
	} else if opts.expectedObjectFormat != "" {
		appendCommandFlag(args, "--expected-object-format", opts.expectedObjectFormat)
	}
	appendCommandFlag(args, "--endpoint", opts.endpoint)
	appendCommandFlag(args, "--token-file", opts.tokenPath)
	appendCommandFlag(args, "--data-dir", opts.dataDir)
}

func appendCommandProfileFlags(args *[]string, role, name, version, explicitVersion string, afterPrepare bool) {
	appendCommandFlag(args, "--"+role, name)
	if version != "" && (!afterPrepare || explicitVersion != "") {
		appendCommandFlag(args, "--"+role+"-version", version)
	}
}

func appendLiveAttachRoleFlags(args *[]string, opts initCLIOptions, team initTeamRecommendation, afterPrepare bool) {
	appendCommandProfileFlags(args, "coordinator", team.Coordinator.ProfileName, team.Coordinator.ProfileVersion, opts.coordinatorVersion, afterPrepare)
	appendCommandProfileFlags(args, "developer", team.Developer.ProfileName, team.Developer.ProfileVersion, opts.developerVersion, afterPrepare)
	if team.ReviewMode == string(domain.ReviewModeRevmux) || opts.hasReviewMode {
		appendCommandFlag(args, "--review-mode", team.ReviewMode)
	}
	appendCommandProfileFlags(args, "review", team.ReviewProfile, team.ReviewProfileVersion, opts.reviewVersion, afterPrepare)
	appendCommandProfileFlags(args, "research", team.ResearchProfile, team.ResearchProfileVersion, opts.researchVersion, afterPrepare)
	appendCommandProfileFlags(args, "delivery-checks", team.DeliveryChecksProfile, team.DeliveryChecksVersion, opts.deliveryChecksVersion, afterPrepare)
	if team.MaxConcurrentRequests > 1 || opts.hasMaxConcurrent {
		appendCommandFlag(args, "--max-concurrent", strconv.Itoa(team.MaxConcurrentRequests))
	}
	if opts.isolation == initIsolationLandloc || opts.hasIsolation {
		appendCommandFlag(args, "--isolation", opts.isolation)
	}
}

func checkOfflineArtelctlPreflight(opts initCLIOptions, env *initEnvironment, blockers *[]initIssue) {
	if effectiveArtelctl := effectiveInitArtelctlPath(env); effectiveArtelctl != "" &&
		strings.ContainsRune(filepath.Dir(effectiveArtelctl), os.PathListSeparator) {
		appendUniqueInitIssue(blockers, "artelctl_path_invalid", "artelctl executable directory must not contain PATH separator ':'")
		return
	}
	if env.hasLoadedCfg && env.loadedExisting.Artelctl != "" {
		_, savedOK, savedBlocked := checkBinaryOutsideBlocked(env.loadedExisting.Artelctl, env.launchBlocked)
		if savedBlocked {
			appendUniqueInitIssue(blockers, "existing_artelctl_path_blocked", "existing ACP config artelctl path overlaps repository or protected paths")
			return
		}
		if !savedOK {
			appendUniqueInitIssue(blockers, "existing_artelctl_unavailable", "existing ACP config artelctl executable is missing, not a regular file, or not executable")
			return
		}
	}
	if env.artelctlBlocked && (opts.artelctlBin != "" || !env.hasLoadedCfg) {
		appendUniqueInitIssue(blockers, "artelctl_path_blocked", "artelctl executable overlaps repository or protected paths; pass --artelctl pointing to an installed binary outside the repository")
		return
	}
	if !env.installation.ArtelctlOK && !env.hasLoadedCfg {
		appendUniqueInitIssue(blockers, "artelctl_unavailable", "artelctl executable path could not be verified")
	}
}

func offlineWorkspaceBoundaryBlocker(env *initEnvironment) (string, string) {
	if env != nil {
		for _, iss := range env.workspace.Issues {
			switch iss.Code {
			case "git_toplevel_mismatch":
				return "git_toplevel_mismatch", "Git repository top-level does not contain target directory; refusing offline preparation with unverified repository boundaries"
			case "repo_roots_unavailable", "worktree_list_failed":
				return "repo_roots_unavailable", "project repository worktree roots could not be verified; refusing offline preparation with incomplete repository boundaries"
			}
		}
	}
	return "workspace_boundaries_unverified", "target workspace Git boundaries could not be verified; refusing offline preparation"
}

func checkOfflinePreflightIssues(opts initCLIOptions, env *initEnvironment, report *initReport) {
	if opts.approveAttach || opts.requestID != "" {
		appendUniqueInitIssue(&report.Blockers, "daemon_not_running", "live attach flags (--approve-attach / --request-id) require a running verified arteld; refusing offline config preparation")
	}
	if env.existingCfg.Exists && !env.existingCfg.Valid {
		appendUniqueInitIssue(&report.Blockers, "existing_config_invalid", "existing ACP config file is invalid or unsafe; fix or relocate it manually instead of overwriting")
	}
	checkOfflineArtelctlPreflight(opts, env, &report.Blockers)
	if opts.arteldBin != "" && !env.installation.ArteldOK {
		if env.arteldBlocked {
			appendUniqueInitIssue(&report.Blockers, "arteld_path_blocked", "explicit --arteld binary overlaps repository or protected paths; pass --arteld pointing to an installed binary outside the repository")
		} else {
			appendUniqueInitIssue(&report.Blockers, "arteld_unavailable", "explicit --arteld binary is not runnable")
		}
	}
	if !env.workspaceBoundariesReliable {
		code, msg := offlineWorkspaceBoundaryBlocker(env)
		appendUniqueInitIssue(&report.Blockers, code, msg)
	} else if err := validateOfflineDestinationPaths(env); err != nil {
		appendUniqueInitIssue(&report.Blockers, "offline_destination_invalid", err.Error())
	}
	if env.hasLoadedCfg {
		if err := checkOfflineCatalogPathOverlaps(env.loadedExisting, env); err != nil {
			appendUniqueInitIssue(&report.Blockers, "workspace_path_overlap", err.Error())
		}
	}
	for _, iss := range env.workspace.Issues {
		if iss.Code == "workspace_path_overlap" {
			appendUniqueInitIssue(&report.Blockers, iss.Code, iss.Message)
		}
	}
	if opts.isolation == initIsolationLandloc {
		if err := probeInitResearchMode(acp.ResearchLandlock); err != nil {
			appendInitResearchHostBlocker(err, &report.Blockers)
		}
	}
	if env.workspace.GitRepository || opts.hasRoot {
		checkExpectedGitIdentityPins(opts, env.workspace, &report.Blockers)
	}
	if env.artelctlBlocked {
		report.Limitations = append(report.Limitations, "detected artelctl binary overlaps repository or protected paths and was ignored; pass --artelctl pointing to an installed binary outside the repository")
	}
	if env.arteldBlocked {
		report.Limitations = append(report.Limitations, "detected arteld binary overlaps repository or protected paths and was ignored; pass --arteld pointing to an installed binary outside the repository")
	}
}

func daemonPathsForHomeCheck(env *initEnvironment) []string {
	if env == nil {
		return nil
	}
	paths := appendNonEmptyPaths(make([]string, 0, 5),
		env.paths.DataDir,
		env.paths.TokenFile,
		app.ReviewsRoot(env.paths.DataDir),
		env.installation.ACPConfigPath,
	)
	if env.paths.DataDir != "" {
		paths = append(paths, filepath.Clean(env.paths.DataDir)+".worktrees")
	}
	return paths
}

func validateExistingOfflineRoleProfile(role, name string, prof acp.Profile, env *initEnvironment, blockers *[]initIssue) {
	if env == nil {
		return
	}
	if ok, lerr := verifyInitRoleLaunch(prof.Command, effectiveInitArtelctlPath(env), env.launchBlocked); !ok && lerr != nil {
		appendUniqueInitIssue(blockers, "existing_"+role+"_launch_invalid", "existing "+role+" profile "+name+" failed launch verification: "+lerr.Message)
	}
	daemonBlocked := daemonPathsForHomeCheck(env)
	if local.ValidatePrivateDir(prof.Home) != nil ||
		app.PathOverlapsAnyRoot(prof.Home, env.repoBoundaryRoots) ||
		app.PathOverlapsAnyRoot(prof.Home, daemonBlocked) {
		appendUniqueInitIssue(blockers, "existing_"+role+"_home_invalid", "existing "+role+" profile "+name+" HOME must be a private 0700 directory outside the repository and daemon state")
	}
	if prof.PlanningSkill != nil && prof.PlanningSkill.File != "" {
		if app.PathOverlapsAnyRoot(prof.PlanningSkill.File, env.repoBoundaryRoots) ||
			app.PathOverlapsAnyRoot(prof.PlanningSkill.File, daemonBlocked) {
			appendUniqueInitIssue(blockers, "existing_"+role+"_skill_invalid", "existing "+role+" profile "+name+" planning skill file overlaps repository or daemon state")
		}
	}
}

func planOfflineExistingTeam(env *initEnvironment, opts initCLIOptions, blockers *[]initIssue) initTeamRecommendation {
	coordRef, devRef := recommendDaemonRolePair(env.existingCfg.Catalog.Profiles)
	if coordProf, ok := env.loadedExisting.Profiles[coordRef.Name]; ok {
		checkExistingOfflineProfileConflict("coordinator", coordRef.Name, coordProf, opts.coordinatorModel, opts.coordinatorLevel, blockers)
		validateExistingOfflineRoleProfile("coordinator", coordRef.Name, coordProf, env, blockers)
	}
	if devProf, ok := env.loadedExisting.Profiles[devRef.Name]; ok {
		checkExistingOfflineProfileConflict("developer", devRef.Name, devProf, opts.developerModel, opts.developerLevel, blockers)
		validateExistingOfflineRoleProfile("developer", devRef.Name, devProf, env, blockers)
	}
	coordPlan := initRolePlan{
		Selection:       coordRef.Name,
		ProfileName:     coordRef.Name,
		ProfileVersion:  coordRef.Version,
		Agent:           derefString(coordRef.Adapter),
		ReusesExisting:  true,
		IsolatedSession: true,
		ModelProvided:   true,
	}
	devPlan := initRolePlan{
		Selection:       devRef.Name,
		ProfileName:     devRef.Name,
		ProfileVersion:  devRef.Version,
		Agent:           derefString(devRef.Adapter),
		ReusesExisting:  true,
		IsolatedSession: true,
		ModelProvided:   true,
	}
	return initTeamRecommendation{
		Mode:                     classifyInitTeamMode(coordPlan, devPlan),
		Source:                   "existing_config",
		Coordinator:              coordPlan,
		Developer:                devPlan,
		ReviewMode:               opts.reviewMode,
		MaxConcurrentRequests:    opts.maxConcurrent,
		CanCustomizeRoles:        true,
		SeparateSessionsEnforced: true,
	}
}

func classifyInitTeamMode(coordPlan, devPlan initRolePlan) string {
	if coordPlan.ProfileName == "" || devPlan.ProfileName == "" {
		return "unavailable"
	}
	if coordPlan.Agent != "" && devPlan.Agent != "" {
		if coordPlan.Agent != devPlan.Agent {
			return "mixed"
		}
		return "single_agent_isolated_sessions"
	}
	if coordPlan.ProfileName == devPlan.ProfileName {
		return "single_agent_isolated_sessions"
	}
	return "indeterminate"
}

func planOfflineInit(opts initCLIOptions, env *initEnvironment, report *initReport) {
	checkOfflinePreflightIssues(opts, env, report)

	var team initTeamRecommendation
	if env.hasLoadedCfg && len(env.loadedExisting.Profiles) > 0 && opts.coordinator == "" && opts.developer == "" {
		team = planOfflineExistingTeam(env, opts, &report.Blockers)
	} else {
		readyAgents := make([]string, 0, len(agentRecommendationOrder))
		for _, id := range agentRecommendationOrder {
			if env.agentByID[id].ACPReady {
				readyAgents = append(readyAgents, id)
			}
		}
		fallbackCoord, fallbackDev := recommendOfflineRoleFallbacks(env, readyAgents, opts.coordinator, opts.developer)
		coordPlan := resolveOfflineRolePlan(env, "coordinator", opts.coordinator, opts.coordinatorModel, opts.coordinatorLevel, opts.coordinatorVersion, fallbackCoord, &report.Blockers, &report.MissingInputs)
		devPlan := resolveOfflineRolePlan(env, "developer", opts.developer, opts.developerModel, opts.developerLevel, opts.developerVersion, fallbackDev, &report.Blockers, &report.MissingInputs)
		team = initTeamRecommendation{
			Mode:                     classifyInitTeamMode(coordPlan, devPlan),
			Source:                   "local_agents",
			Coordinator:              coordPlan,
			Developer:                devPlan,
			ReviewMode:               opts.reviewMode,
			MaxConcurrentRequests:    opts.maxConcurrent,
			CanCustomizeRoles:        true,
			SeparateSessionsEnforced: true,
		}
		if team.Mode == "unavailable" && len(readyAgents) == 0 && !env.hasLoadedCfg {
			appendUniqueInitIssue(&report.Blockers, "no_acp_ready_agents", "no ACP-ready agent adapter found (need codex+codex-acp, claude-agent-acp, agy, or openma-pi-acp)")
		}
	}
	if team.Coordinator.ProfileName == "" || team.Developer.ProfileName == "" {
		appendUniqueInitIssue(&report.Blockers, "incomplete_offline_team", "both coordinator and developer role profiles are required for offline preparation")
	}

	planOfflineOptionalProfiles(opts, env, &team, &report.Blockers, &report.MissingInputs)
	report.Team = team
	if len(report.Blockers) > 0 {
		report.NextSteps = append(report.NextSteps, "Resolve the reported blockers above and re-run artelctl init to preview before applying.")
		return
	}
	report.NextSteps = append(report.NextSteps, buildOfflineNextSteps(opts, env, team)...)
}

func recommendOfflineRoleFallbacks(env *initEnvironment, readyAgents []string, explicitCoord, explicitDev string) (string, string) {
	fallbackCoord, fallbackDev := recommendOfflineAgents(readyAgents)
	if env == nil || !env.hasLoadedCfg || env.existingCfg.Catalog == nil || len(env.existingCfg.Catalog.Profiles) == 0 {
		return fallbackCoord, fallbackDev
	}
	exCoord, exDev := recommendDaemonRolePair(env.existingCfg.Catalog.Profiles)
	if explicitCoord == "" && exCoord.Name != "" {
		fallbackCoord = exCoord.Name
		if explicitDev != "" && fallbackCoord == explicitDev && exDev.Name != "" && exDev.Name != explicitDev {
			fallbackCoord = exDev.Name
		}
	}
	if explicitDev == "" && exDev.Name != "" {
		fallbackDev = exDev.Name
		if explicitCoord != "" && fallbackDev == explicitCoord && exCoord.Name != "" && exCoord.Name != explicitCoord {
			fallbackDev = exCoord.Name
		}
	}
	return fallbackCoord, fallbackDev
}

func recommendOfflineAgents(ready []string) (string, string) {
	switch len(ready) {
	case 0:
		return "", ""
	case 1:
		return ready[0], ready[0]
	default:
		return ready[0], ready[1]
	}
}

func resolveOfflineRolePlan(
	env *initEnvironment,
	role, explicitSel, explicitModel, explicitLevel, explicitVersion, fallbackAgent string,
	blockers *[]initIssue,
	missing *[]initMissingInput,
) initRolePlan {
	sel := explicitSel
	if sel == "" {
		sel = fallbackAgent
	}
	if sel == "" {
		return initRolePlan{IsolatedSession: true}
	}

	if env.hasLoadedCfg {
		if existingProf, ok := env.loadedExisting.Profiles[sel]; ok {
			checkExistingOfflineProfileConflict(role, sel, existingProf, explicitModel, explicitLevel, blockers)
			validateExistingOfflineRoleProfile(role, sel, existingProf, env, blockers)
			ver := existingProf.Version()
			adapter := derefString(acp.SafeCommandAdapter(existingProf.Command))
			if explicitVersion != "" && explicitVersion != ver {
				appendUniqueInitIssue(blockers, role+"_profile_version_mismatch", role+" profile version does not match existing ACP config")
				return initRolePlan{Selection: sel, ProfileName: sel, Agent: adapter, ReusesExisting: true, IsolatedSession: true}
			}
			return initRolePlan{
				Selection:       sel,
				ProfileName:     sel,
				ProfileVersion:  ver,
				Agent:           adapter,
				ReusesExisting:  true,
				IsolatedSession: true,
				ModelProvided:   true,
			}
		}
	}

	agent, isAgent := env.agentByID[sel]
	if !isAgent {
		appendUniqueInitIssue(blockers, "unknown_"+role+"_selection", role+" selection is neither an existing profile nor a supported agent (codex, claude, agy, pi)")
		return initRolePlan{Selection: sel, IsolatedSession: true}
	}
	if !agent.ACPReady {
		msg := fmt.Sprintf("%s agent %s is missing required dependencies (%s)", role, agent.DisplayName, strings.Join(agent.MissingDependencies, ", "))
		appendUniqueInitIssue(blockers, role+"_agent_unavailable", msg)
		return initRolePlan{Selection: sel, Agent: agent.ID, IsolatedSession: true}
	}

	profileName := agent.ID + "-" + role
	if env.hasLoadedCfg {
		if existingProf, exists := env.loadedExisting.Profiles[profileName]; exists {
			checkExistingOfflineProfileConflict(role, profileName, existingProf, explicitModel, explicitLevel, blockers)
			validateExistingOfflineRoleProfile(role, profileName, existingProf, env, blockers)
			ver := existingProf.Version()
			adapter := derefString(acp.SafeCommandAdapter(existingProf.Command))
			if explicitVersion != "" && explicitVersion != ver {
				appendUniqueInitIssue(blockers, role+"_profile_version_mismatch", role+" profile version does not match existing ACP config")
				return initRolePlan{Selection: sel, ProfileName: profileName, Agent: adapter, ReusesExisting: true, IsolatedSession: true}
			}
			return initRolePlan{
				Selection:       sel,
				ProfileName:     profileName,
				ProfileVersion:  ver,
				Agent:           adapter,
				ReusesExisting:  true,
				IsolatedSession: true,
				ModelProvided:   true,
			}
		}
	}

	plan := initRolePlan{
		Selection:       sel,
		ProfileName:     profileName,
		Agent:           agent.ID,
		ReusesExisting:  false,
		IsolatedSession: true,
		ModelRequired:   true,
		ModelProvided:   explicitModel != "",
	}
	if explicitModel == "" {
		*missing = append(*missing, initMissingInput{
			Flag:        "--" + role + "-model",
			Description: "explicit model ID for new " + role + " profile (" + agent.DisplayName + "); Artel never guesses models or logins",
		})
		if explicitVersion != "" {
			appendUniqueInitIssue(blockers, role+"_profile_version_mismatch", "cannot verify explicit --"+role+"-version without an existing profile or complete candidate")
		}
		return plan
	}
	if explicitVersion != "" {
		cand, _, _, err := buildRoleProfileCandidate(env, plan, explicitModel, explicitLevel)
		if err != nil || cand.Version() != explicitVersion {
			appendUniqueInitIssue(blockers, role+"_profile_version_mismatch", role+" candidate profile version does not match --"+role+"-version")
		} else {
			plan.ProfileVersion = cand.Version()
		}
	}
	return plan
}

func checkExistingOfflineProfileConflict(role, name string, existing acp.Profile, explicitModel, explicitLevel string, blockers *[]initIssue) {
	if explicitModel != "" && explicitModel != existing.Model {
		appendUniqueInitIssue(blockers, "existing_"+role+"_model_conflict", "existing profile "+name+" already declares a different model; refusing to overwrite or weaken existing configuration")
	}
	if explicitLevel != "" {
		lvl, err := parseInitLevel(explicitLevel)
		if err == nil && (existing.Level == nil || existing.Level.ID != lvl.ID || existing.Level.Value != lvl.Value) {
			appendUniqueInitIssue(blockers, "existing_"+role+"_level_conflict", "existing profile "+name+" already declares a different level; refusing to overwrite existing configuration")
		}
	}
}

func planOfflineOptionalProfiles(
	opts initCLIOptions,
	env *initEnvironment,
	team *initTeamRecommendation,
	blockers *[]initIssue,
	missing *[]initMissingInput,
) {
	planOfflineReview(opts, env, team, blockers)
	planOfflineDeliveryChecks(opts, env, team, blockers)
	planOfflineResearch(opts, env, team, blockers, missing)
}

func validateExistingOfflineReviewProfile(rev acp.ReviewConfig, env *initEnvironment, blockers *[]initIssue) bool {
	if env == nil {
		return true
	}
	protected := combineNonEmptyPaths(env.repoBoundaryRoots, daemonPathsForHomeCheck(env))
	if issues := app.VerifyReviewProfilePaths(rev, protected); len(issues) > 0 {
		appendUniqueInitIssue(blockers, "existing_review_invalid", issues[0].Message)
		return false
	}
	return true
}

func planOfflineReview(opts initCLIOptions, env *initEnvironment, team *initTeamRecommendation, blockers *[]initIssue) {
	if opts.reviewMode != string(domain.ReviewModeRevmux) && opts.review == "" {
		return
	}
	revName := opts.review
	if revName == "" {
		revName = "revmux-default"
	}
	existingRev, hasExistingRev := acp.ReviewConfig{}, false
	if env.hasLoadedCfg {
		existingRev, hasExistingRev = env.loadedExisting.ReviewProfiles[revName]
	}
	switch {
	case hasExistingRev:
		ver := existingRev.Version()
		if opts.reviewVersion != "" && opts.reviewVersion != ver {
			appendUniqueInitIssue(blockers, "review_profile_version_mismatch", "review profile version does not match existing ACP config")
			return
		}
		if !validateExistingOfflineReviewProfile(existingRev, env, blockers) {
			return
		}
		team.ReviewProfile = revName
		team.ReviewProfileVersion = ver
	case !env.dependencies.RevmuxInstalled:
		appendUniqueInitIssue(blockers, "revmux_unavailable", "review_mode revmux requires an installed revmux executable outside the repository")
	default:
		cand := buildOfflineReviewCandidate(env, revName)
		protected := combineNonEmptyPaths(env.repoBoundaryRoots, daemonPathsForHomeCheck(env))
		if issues := app.VerifyReviewProfileCandidate(cand, protected, []string{cand.ConfigDir, cand.Home}); len(issues) > 0 {
			appendUniqueInitIssue(blockers, "revmux_invalid", issues[0].Message)
			return
		}
		ver := cand.Version()
		if opts.reviewVersion != "" && opts.reviewVersion != ver {
			appendUniqueInitIssue(blockers, "review_profile_version_mismatch", "review candidate profile version does not match --review-version")
			return
		}
		team.ReviewProfile = revName
		if opts.reviewVersion != "" {
			team.ReviewProfileVersion = ver
		}
	}
}

func buildOfflineReviewCandidate(env *initEnvironment, revName string) acp.ReviewConfig {
	return acp.ReviewConfig{
		Binary:         env.dependencies.RevmuxPath,
		ConfigDir:      filepath.Join(env.installation.ProfilesDir, revName+"-config"),
		Home:           filepath.Join(env.installation.ProfilesDir, revName+"-home"),
		TimeoutSeconds: acp.DefaultReviewTimeoutSeconds,
		InitialProfile: acp.DefaultReviewInitialProfile,
		ConfirmProfile: acp.DefaultReviewConfirmProfile,
		MaxRounds:      acp.DefaultReviewMaxRounds,
		CodexSandbox:   acp.DefaultReviewCodexSandbox,
	}
}

func planOfflineDeliveryChecks(opts initCLIOptions, env *initEnvironment, team *initTeamRecommendation, blockers *[]initIssue) {
	if opts.deliveryChecks == "" {
		return
	}
	if !env.hasLoadedCfg {
		appendUniqueInitIssue(blockers, "unknown_delivery_checks_profile", "selected --delivery-checks profile does not exist in existing ACP config")
		return
	}
	existingChk, ok := env.loadedExisting.DeliveryCheckProfiles[opts.deliveryChecks]
	if !ok {
		appendUniqueInitIssue(blockers, "unknown_delivery_checks_profile", "selected --delivery-checks profile does not exist in existing ACP config")
		return
	}
	ver := existingChk.Version()
	if opts.deliveryChecksVersion != "" && opts.deliveryChecksVersion != ver {
		appendUniqueInitIssue(blockers, "delivery_checks_profile_version_mismatch", "delivery_checks profile version does not match existing ACP config")
		return
	}
	protected := combineNonEmptyPaths(env.repoBoundaryRoots, daemonPathsForHomeCheck(env))
	if err := app.VerifyDeliveryChecksReadiness(&existingChk, protected, env.workspace.RepoCommonDir); err != nil {
		appendUniqueInitIssue(blockers, "delivery_checks_invalid", err.Error())
		return
	}
	team.DeliveryChecksProfile = opts.deliveryChecks
	team.DeliveryChecksVersion = ver
}

func buildCodexNativeResearchCommand(env *initEnvironment) ([]string, bool) {
	if env == nil || !env.dependencies.EnvBinaryOK {
		return nil, false
	}
	codex := env.agentByID["codex"]
	if !codex.CLIInstalled || !codex.AdapterInstalled || codex.CLIPath == "" || codex.AdapterPath == "" {
		return nil, false
	}
	return []string{"/usr/bin/env", "CODEX_PATH=" + codex.CLIPath, codex.AdapterPath}, true
}

func canCreateNativeResearchProfile(env *initEnvironment) bool {
	if env == nil || probeInitResearchMode(acp.ResearchNative) != nil {
		return false
	}
	cmd, ok := buildCodexNativeResearchCommand(env)
	if !ok {
		return false
	}
	return validateInitResearchLaunch(acp.ResearchNative, cmd, env) == nil
}

func resolvePlannedOfflineCoordinatorCommand(env *initEnvironment, team initTeamRecommendation) []string {
	if env == nil {
		return nil
	}
	if team.Coordinator.ReusesExisting && env.hasLoadedCfg {
		if existingProf, ok := env.loadedExisting.Profiles[team.Coordinator.ProfileName]; ok {
			return existingProf.Command
		}
	}
	agent, ok := env.agentByID[team.Coordinator.Agent]
	if !ok {
		return nil
	}
	if team.Coordinator.Agent == "codex" && (!agent.CLIInstalled || !agent.AdapterInstalled) {
		return nil
	}
	if !agent.AdapterInstalled {
		return nil
	}
	cmd, _, _ := buildAgentCommandAndHint(env, agent, env.piPackageDir, "")
	return cmd
}

func validateExistingOfflineResearchReady(
	opts initCLIOptions,
	env *initEnvironment,
	team initTeamRecommendation,
	existingRes acp.ResearchConfig,
	blockers *[]initIssue,
) bool {
	if existingRes.EffectiveMode() == acp.ResearchLandlock {
		if opts.researchModel != "" {
			appendUniqueInitIssue(blockers, "research_model_unsupported_for_landlock", "--research-model cannot be used with Landlock research isolation")
			return false
		}
		if err := probeInitResearchMode(acp.ResearchLandlock); err != nil {
			appendInitResearchHostBlocker(err, blockers)
			return false
		}
		if opts.hasIsolation && opts.isolation == initIsolationNative {
			appendUniqueInitIssue(blockers, "research_isolation_conflict", "selected --research profile uses landlock which conflicts with --isolation native")
			return false
		}
		if coordCmd := resolvePlannedOfflineCoordinatorCommand(env, team); len(coordCmd) > 0 &&
			validateInitResearchLaunch(acp.ResearchLandlock, coordCmd, env) != nil {
			appendUniqueInitIssue(blockers, "landlock_research_unavailable", "selected coordinator profile or its executable dependencies are unavailable under Landlock research rules")
			return false
		}
		return true
	}
	if err := probeInitResearchMode(acp.ResearchNative); err != nil {
		appendInitResearchHostBlocker(err, blockers)
		return false
	}
	if !existingRes.ValidNative() {
		appendUniqueInitIssue(blockers, "native_research_agent_unavailable", "selected native research profile is incomplete")
		return false
	}
	if opts.researchModel != "" && existingRes.Profile.Model != opts.researchModel {
		appendUniqueInitIssue(blockers, "existing_research_model_conflict", "existing native research profile already declares a different model; refusing to overwrite")
		return false
	}
	daemonBlocked := daemonPathsForHomeCheck(env)
	if local.ValidatePrivateDir(existingRes.Profile.Home) != nil ||
		app.PathOverlapsAnyRoot(existingRes.Profile.Home, env.repoBoundaryRoots) ||
		app.PathOverlapsAnyRoot(existingRes.Profile.Home, daemonBlocked) ||
		app.PathOverlapsAnyRoot(existingRes.PolicyFile, env.repoBoundaryRoots) ||
		app.PathOverlapsAnyRoot(existingRes.PolicyFile, daemonBlocked) {
		appendUniqueInitIssue(blockers, "native_research_home_invalid", "selected native research profile HOME or policy file overlaps repository or daemon state")
		return false
	}
	mainCheckout, _ := canonicalMainCheckoutPath(env)
	if err := app.ValidateNativeResearchPolicyFile(existingRes, mainCheckout); err != nil {
		appendUniqueInitIssue(blockers, "native_research_policy_invalid", err.Error())
		return false
	}
	if validateInitResearchLaunch(acp.ResearchNative, existingRes.Profile.Command, env, existingRes.Profile.Home) != nil {
		appendUniqueInitIssue(blockers, "native_research_agent_unavailable", "selected native research profile executable or its interpreter dependency is unavailable on the research execution PATH (/usr/local/bin:/usr/bin:/bin)")
		return false
	}
	return true
}

func planOfflineResearch(
	opts initCLIOptions,
	env *initEnvironment,
	team *initTeamRecommendation,
	blockers *[]initIssue,
	missing *[]initMissingInput,
) {
	if opts.isolation == initIsolationLandloc {
		if opts.researchModel != "" {
			appendUniqueInitIssue(blockers, "research_model_unsupported_for_landlock", "--research-model cannot be used with Landlock research isolation")
			return
		}
		if err := probeInitResearchMode(acp.ResearchLandlock); err != nil {
			appendInitResearchHostBlocker(err, blockers)
			return
		}
		resName := opts.research
		if resName == "" {
			resName = "landlock"
		}
		if coordCmd := resolvePlannedOfflineCoordinatorCommand(env, *team); len(coordCmd) > 0 &&
			validateInitResearchLaunch(acp.ResearchLandlock, coordCmd, env) != nil {
			appendUniqueInitIssue(blockers, "landlock_research_unavailable", "selected coordinator profile or its executable dependencies are unavailable under Landlock research rules")
			return
		}
		if env.hasLoadedCfg {
			if existingRes, ok := env.loadedExisting.ResearchProfiles[resName]; ok {
				if existingRes.EffectiveMode() != acp.ResearchLandlock {
					appendUniqueInitIssue(blockers, "existing_research_conflict", "existing research profile "+resName+" uses a different isolation mode; refusing to overwrite")
					return
				}
				ver := existingRes.Version()
				if opts.researchVersion != "" && opts.researchVersion != ver {
					appendUniqueInitIssue(blockers, "research_profile_version_mismatch", "research profile version does not match existing ACP config")
					return
				}
				team.ResearchProfile = resName
				team.ResearchProfileVersion = ver
				return
			}
		}
		candVer := (acp.ResearchConfig{Mode: acp.ResearchLandlock}).Version()
		if opts.researchVersion != "" && opts.researchVersion != candVer {
			appendUniqueInitIssue(blockers, "research_profile_version_mismatch", "research candidate profile version does not match --research-version")
			return
		}
		team.ResearchProfile = resName
		if opts.researchVersion != "" {
			team.ResearchProfileVersion = candVer
		}
		return
	}

	if opts.withResearch {
		planOfflineNativeResearch(opts, env, team, blockers, missing)
		return
	}

	if opts.research != "" {
		planOfflineExistingResearchSelection(opts, env, team, blockers)
	}
}

func planOfflineExistingResearchSelection(opts initCLIOptions, env *initEnvironment, team *initTeamRecommendation, blockers *[]initIssue) {
	if !env.hasLoadedCfg {
		appendUniqueInitIssue(blockers, "unknown_research_profile", "selected --research profile does not exist in existing ACP config (pass --with-research to prepare a new research profile)")
		return
	}
	existingRes, ok := env.loadedExisting.ResearchProfiles[opts.research]
	if !ok {
		appendUniqueInitIssue(blockers, "unknown_research_profile", "selected --research profile does not exist in existing ACP config (pass --with-research to prepare a new research profile)")
		return
	}
	ver := existingRes.Version()
	if opts.researchVersion != "" && opts.researchVersion != ver {
		appendUniqueInitIssue(blockers, "research_profile_version_mismatch", "research profile version does not match existing ACP config")
		return
	}
	if !validateExistingOfflineResearchReady(opts, env, *team, existingRes, blockers) {
		return
	}
	team.ResearchProfile = opts.research
	team.ResearchProfileVersion = ver
}

func planOfflineNativeResearch(
	opts initCLIOptions,
	env *initEnvironment,
	team *initTeamRecommendation,
	blockers *[]initIssue,
	missing *[]initMissingInput,
) {
	resName := opts.research
	if resName == "" {
		resName = "codex-native"
	}
	if env.hasLoadedCfg {
		if existingRes, ok := env.loadedExisting.ResearchProfiles[resName]; ok {
			ver := existingRes.Version()
			if opts.researchVersion != "" && opts.researchVersion != ver {
				appendUniqueInitIssue(blockers, "research_profile_version_mismatch", "research profile version does not match existing ACP config")
				return
			}
			if !validateExistingOfflineResearchReady(opts, env, *team, existingRes, blockers) {
				return
			}
			team.ResearchProfile = resName
			team.ResearchProfileVersion = ver
			return
		}
	}
	if err := probeInitResearchMode(acp.ResearchNative); err != nil {
		appendInitResearchHostBlocker(err, blockers)
		return
	}
	if !canCreateNativeResearchProfile(env) {
		appendUniqueInitIssue(blockers, "native_research_agent_unavailable", "native read-only research template requires codex and codex-acp executable on the research execution PATH (/usr/local/bin:/usr/bin:/bin) (or use --isolation landlock on Landlock ABI >= 9 hosts)")
		return
	}
	if _, ok := canonicalMainCheckoutPath(env); !ok {
		appendUniqueInitIssue(blockers, "native_research_checkout_unavailable", "cannot generate native Codex research policy untrusted-project entry without an identified canonical Git main checkout")
		return
	}
	resHome := filepath.Join(env.installation.ProfilesDir, resName+"-home")
	occupied := collectOfflineOccupiedHomes(env, *team)
	if app.PathOverlapsAnyRoot(resHome, occupied) ||
		app.PathOverlapsAnyRoot(resHome, env.repoBoundaryRoots) ||
		app.PathOverlapsAnyRoot(resHome, daemonPathsForHomeCheck(env)) {
		appendUniqueInitIssue(blockers, "research_home_overlap", "new native research profile HOME overlaps another configured profile or private path; choose a distinct --research name")
		return
	}
	team.ResearchProfile = resName
	resModel := effectiveOfflineResearchModel(opts, *team)
	if resModel == "" {
		*missing = append(*missing, initMissingInput{
			Flag:        "--research-model",
			Description: "explicit model ID for new native research profile; Artel never guesses models",
		})
		if opts.researchVersion != "" {
			appendUniqueInitIssue(blockers, "research_profile_version_mismatch", "cannot verify explicit --research-version without an existing profile or --research-model")
		}
		return
	}
	if opts.researchVersion != "" {
		cand := buildOfflineNativeResearchConfig(env, resName, resModel)
		if cand.Version() != opts.researchVersion {
			appendUniqueInitIssue(blockers, "research_profile_version_mismatch", "research candidate profile version does not match --research-version")
			return
		}
		team.ResearchProfileVersion = cand.Version()
	}
}

func buildOfflineNativeResearchConfig(env *initEnvironment, resName, resModel string) acp.ResearchConfig {
	cmd, _ := buildCodexNativeResearchCommand(env)
	resHome := filepath.Join(env.installation.ProfilesDir, resName+"-home")
	policyPath := filepath.Join(resHome, ".codex", "config.toml")
	return acp.ResearchConfig{
		Mode:           acp.ResearchNative,
		TrustedAdapter: true,
		Profile: &acp.Profile{
			Command: cmd,
			Home:    resHome,
			Model:   resModel,
		},
		SandboxOption: &acp.Option{ID: "mode", Value: "permission-profile:artel-research"},
		PolicyFile:    policyPath,
	}
}

func collectOfflineOccupiedHomes(env *initEnvironment, team initTeamRecommendation) []string {
	occupied := make([]string, 0, 12)
	if env.hasLoadedCfg {
		occupied = append(occupied, collectConfigHomes(env.loadedExisting)...)
	}
	for _, plan := range []initRolePlan{team.Coordinator, team.Developer} {
		if plan.ProfileName != "" && !plan.ReusesExisting {
			occupied = appendNonEmptyPaths(occupied, filepath.Join(env.installation.ProfilesDir, plan.ProfileName+"-home"))
		}
	}
	if team.ReviewProfile != "" {
		if !env.hasLoadedCfg || env.loadedExisting.ReviewProfiles[team.ReviewProfile].Home == "" {
			occupied = appendNonEmptyPaths(occupied,
				filepath.Join(env.installation.ProfilesDir, team.ReviewProfile+"-home"),
				filepath.Join(env.installation.ProfilesDir, team.ReviewProfile+"-config"),
			)
		}
	}
	return occupied
}

func effectiveOfflineResearchModel(opts initCLIOptions, team initTeamRecommendation) string {
	if opts.researchModel != "" {
		return opts.researchModel
	}
	if team.Coordinator.Agent == "codex" && opts.coordinatorModel != "" {
		return opts.coordinatorModel
	}
	return ""
}

func manualStartUnavailableStep(env *initEnvironment) string {
	if env != nil && !env.dependencies.EnvBinaryOK {
		return "Manual arteld start command omitted: /usr/bin/env could not be verified outside repository or protected paths."
	}
	if env != nil && env.arteldBlocked {
		return "Manual arteld start command omitted: detected arteld overlaps the repository or protected paths; install arteld outside the repository and pass --arteld <PATH>."
	}
	return "Manual arteld start command omitted: no verified arteld binary was found outside the repository or protected paths; install arteld outside the repository and pass --arteld <PATH>."
}

func artelctlHintUnavailableStep(env *initEnvironment, prefix string) string {
	if env != nil && env.artelctlBlocked {
		return prefix + ": detected artelctl overlaps the repository or protected paths; pass --artelctl <PATH> pointing to an installed binary outside the repository."
	}
	return prefix + ": no verified artelctl binary was found outside the repository or protected paths; pass --artelctl <PATH> pointing to an installed binary outside the repository."
}

func buildOfflineNextSteps(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation) []string {
	steps := make([]string, 0, 3)
	if applyCmd := buildOfflinePrepareCommand(opts, env, team); applyCmd != "" {
		steps = append(steps, "Prepare private configuration without starting arteld: "+applyCmd)
	} else {
		steps = append(steps, artelctlHintUnavailableStep(env, "Offline prepare command omitted"))
	}
	if manualShell := formatManualStartShell(buildManualStartCommand(opts, env)); manualShell != "" {
		steps = append(steps, "Start arteld manually after preparing config: "+manualShell)
	} else {
		steps = append(steps, manualStartUnavailableStep(env))
	}
	if followUp := buildOfflineLiveFollowUpStep(opts, env, team); followUp != "" {
		steps = append(steps, followUp)
	}
	return steps
}

func buildOfflinePrepareCommand(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation) string {
	cli := preferredArtelctlBin(env)
	if cli == "" {
		return ""
	}
	args := []string{shellQuote(cli), "init", "--apply"}
	if opts.hasRoot {
		appendCommandFlag(&args, "--root", opts.root)
	}
	appendCommandFlag(&args, "--project", opts.projectID)
	appendCommandFlag(&args, "--name", opts.name)
	appendCommandFlag(&args, "--expected-head", opts.expectedHead)
	appendCommandFlag(&args, "--expected-repo-common-dir", opts.expectedRepoCommonDir)
	appendCommandFlag(&args, "--expected-object-format", opts.expectedObjectFormat)
	appendCommandFlag(&args, "--data-dir", opts.dataDir)
	appendCommandFlag(&args, "--token-file", opts.tokenPath)
	if opts.hasListen {
		appendCommandFlag(&args, "--listen", opts.listen)
	}
	appendCommandFlag(&args, "--acp-config", opts.acpConfigPath)
	appendCommandFlag(&args, "--profiles-dir", opts.profilesDir)
	appendOfflinePrepareBinaryFlags(&args, opts, env.launchBlocked)
	appendOfflinePrepareRoleFlags(&args, opts, team)
	return strings.Join(args, " ")
}

func appendSafeBinaryFlag(args *[]string, flagName, value string, blocked []string) {
	if value == "" || app.PathOverlapsAnyRoot(value, blocked) {
		return
	}
	appendCommandFlag(args, flagName, value)
}

func appendOfflinePrepareBinaryFlags(args *[]string, opts initCLIOptions, blocked []string) {
	appendSafeBinaryFlag(args, "--artelctl", opts.artelctlBin, blocked)
	appendSafeBinaryFlag(args, "--arteld", opts.arteldBin, blocked)
	appendSafeBinaryFlag(args, "--codex-bin", opts.codexBin, blocked)
	appendSafeBinaryFlag(args, "--codex-acp-bin", opts.codexACPBin, blocked)
	appendSafeBinaryFlag(args, "--claude-bin", opts.claudeBin, blocked)
	appendSafeBinaryFlag(args, "--claude-acp-bin", opts.claudeACPBin, blocked)
	appendSafeBinaryFlag(args, "--agy-bin", opts.agyBin, blocked)
	appendSafeBinaryFlag(args, "--pi-bin", opts.piBin, blocked)
	appendSafeBinaryFlag(args, "--pi-acp-bin", opts.piACPBin, blocked)
	appendSafeBinaryFlag(args, "--pi-package-dir", opts.piPackageDir, blocked)
	appendSafeBinaryFlag(args, "--revmux-bin", opts.revmuxBin, blocked)
}

func appendOfflinePrepareRoleFlags(args *[]string, opts initCLIOptions, team initTeamRecommendation) {
	appendCommandFlag(args, "--coordinator", team.Coordinator.Selection)
	appendCommandFlag(args, "--coordinator-version", opts.coordinatorVersion)
	switch {
	case opts.coordinatorModel != "":
		appendCommandFlag(args, "--coordinator-model", opts.coordinatorModel)
	case team.Coordinator.ModelRequired:
		*args = append(*args, "--coordinator-model", "<EXACT_MODEL_ID>")
	}
	appendCommandFlag(args, "--coordinator-level", opts.coordinatorLevel)
	appendCommandFlag(args, "--developer", team.Developer.Selection)
	appendCommandFlag(args, "--developer-version", opts.developerVersion)
	switch {
	case opts.developerModel != "":
		appendCommandFlag(args, "--developer-model", opts.developerModel)
	case team.Developer.ModelRequired:
		*args = append(*args, "--developer-model", "<EXACT_MODEL_ID>")
	}
	appendCommandFlag(args, "--developer-level", opts.developerLevel)
	appendOfflinePrepareOptionalFlags(args, opts, team)
}

func appendOfflinePrepareOptionalFlags(args *[]string, opts initCLIOptions, team initTeamRecommendation) {
	if team.ReviewMode == string(domain.ReviewModeRevmux) || opts.hasReviewMode {
		appendCommandFlag(args, "--review-mode", team.ReviewMode)
	}
	appendCommandFlag(args, "--review", opts.review)
	appendCommandFlag(args, "--review-version", opts.reviewVersion)
	if team.MaxConcurrentRequests > 1 || opts.hasMaxConcurrent {
		appendCommandFlag(args, "--max-concurrent", strconv.Itoa(team.MaxConcurrentRequests))
	}
	if opts.isolation == initIsolationLandloc || opts.hasIsolation {
		appendCommandFlag(args, "--isolation", opts.isolation)
	}
	if opts.withResearch {
		*args = append(*args, "--with-research")
		appendCommandFlag(args, "--research", opts.research)
		appendCommandFlag(args, "--research-version", opts.researchVersion)
		if opts.researchModel != "" {
			appendCommandFlag(args, "--research-model", opts.researchModel)
		} else if effectiveOfflineResearchModel(opts, team) == "" && opts.isolation == initIsolationNative {
			*args = append(*args, "--research-model", "<EXACT_MODEL_ID>")
		}
	} else {
		appendCommandFlag(args, "--research", opts.research)
		appendCommandFlag(args, "--research-version", opts.researchVersion)
	}
	appendCommandFlag(args, "--delivery-checks", opts.deliveryChecks)
	appendCommandFlag(args, "--delivery-checks-version", opts.deliveryChecksVersion)
}

func preferredArtelctlBin(env *initEnvironment) string {
	if env == nil {
		return ""
	}
	if env.installation.ArtelctlOK && env.installation.ArtelctlPath != "" &&
		!app.PathOverlapsAnyRoot(env.installation.ArtelctlPath, env.launchBlocked) {
		return env.installation.ArtelctlPath
	}
	if env.hasLoadedCfg && env.loadedExisting.Artelctl != "" {
		if resolved, ok, _ := checkBinaryOutsideBlocked(env.loadedExisting.Artelctl, env.launchBlocked); ok {
			return resolved
		}
	}
	return ""
}

func buildManualStartCommand(opts initCLIOptions, env *initEnvironment) []string {
	if env == nil || !env.installation.ArteldOK || env.installation.ArteldPath == "" ||
		!env.dependencies.EnvBinaryOK ||
		app.PathOverlapsAnyRoot(env.installation.ArteldPath, env.launchBlocked) {
		return []string{}
	}
	return []string{
		"/usr/bin/env",
		"PATH=" + local.TrustedSystemPATH,
		env.installation.ArteldPath,
		"--data-dir", env.paths.DataDir,
		"--token-file", env.paths.TokenFile,
		"--listen", opts.listen,
		"--acp-config", env.installation.ACPConfigPath,
	}
}

func formatManualStartShell(cmd []string) string {
	if len(cmd) == 0 {
		return ""
	}
	quoted := make([]string, len(cmd))
	for i, part := range cmd {
		quoted[i] = shellQuote(part)
	}
	return strings.Join(quoted, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := range len(s) {
		c := s[i]
		isSafe := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '/' || c == '.' || c == '-' || c == '_' || c == ':'
		if !isSafe {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func applyInitOfflinePrepare(opts initCLIOptions, env *initEnvironment, report initReport, out, errOut io.Writer) int {
	if len(report.Blockers) > 0 {
		return initFail(errOut, 1, report.Blockers[0].Message)
	}
	if len(report.MissingInputs) > 0 {
		return initFail(errOut, 2, "missing required input "+report.MissingInputs[0].Flag+": "+report.MissingInputs[0].Description)
	}
	if report.Team.Coordinator.ProfileName == "" || report.Team.Developer.ProfileName == "" {
		return initFail(errOut, 1, "both coordinator and developer role profiles are required for live project attachment")
	}
	if err := validateOfflineDestinationPaths(env); err != nil {
		return initFail(errOut, 1, err.Error())
	}

	prepared, err := writeAndValidateOfflineConfig(opts, env, report.Team)
	if err != nil {
		return initFail(errOut, 1, err.Error())
	}

	reloadedInfo, _, _ := probeExistingConfig(env.installation.ACPConfigPath)
	report.Mode = "apply"
	report.Status = "prepared"
	report.Applied = true
	report.ExistingConfig = reloadedInfo
	report.Prepared = &prepared
	manualStartStep := manualStartUnavailableStep(env)
	if prepared.ManualStartShell != "" {
		manualStartStep = "Start arteld manually: " + prepared.ManualStartShell
	}
	report.NextSteps = []string{
		"Sign in manually inside each new private role HOME before running tasks (Artel never guesses credentials or runs models during init).",
		manualStartStep,
	}
	if followUp := buildOfflineLiveFollowUpStep(opts, env, report.Team); followUp != "" {
		report.NextSteps = append(report.NextSteps, followUp)
	}
	return renderInitReport(out, errOut, opts.asJSON, report)
}

func offlineConfigLockPath(cfgPath string) string {
	sum := sha256.Sum256([]byte(filepath.Base(cfgPath)))
	return filepath.Join(filepath.Dir(cfgPath), ".artel-"+hex.EncodeToString(sum[:])+".lock")
}

func validateOfflineDestinationPaths(env *initEnvironment) error {
	if env == nil || !env.workspaceBoundariesReliable {
		_, msg := offlineWorkspaceBoundaryBlocker(env)
		return errors.New(msg)
	}
	cfgPath := env.installation.ACPConfigPath
	profDir := env.installation.ProfilesDir
	lockPath := offlineConfigLockPath(cfgPath)
	if err := local.CheckNoSymlinks(cfgPath); err != nil {
		return errors.New("acp-config path must be absolute and free of symlinks")
	}
	if err := local.CheckNoSymlinks(lockPath); err != nil {
		return errors.New("acp-config lock path must be absolute and free of symlinks")
	}
	if err := local.CheckNoSymlinks(profDir); err != nil {
		return errors.New("profiles-dir path must be absolute and free of symlinks")
	}
	if app.PathOverlapsAnyRoot(env.paths.DataDir, env.repoBoundaryRoots) ||
		app.PathOverlapsAnyRoot(env.paths.TokenFile, env.repoBoundaryRoots) {
		return errors.New("daemon data-dir or token-file overlaps repository boundaries")
	}
	if env.paths.DataDir != "" {
		wtRoot := filepath.Clean(env.paths.DataDir) + ".worktrees"
		wtCheckRoots := app.RepositoryBoundaryRoots(env.workspace.GitRoot, env.workspace.RepoCommonDir, env.mainCheckoutRoot)
		if !env.workspace.GitRepository && len(env.repoBoundaryRoots) > 0 {
			wtCheckRoots = env.repoBoundaryRoots
		}
		if app.PathOverlapsAnyRoot(wtRoot, wtCheckRoots) ||
			app.PathOverlapsAnyRoot(app.ReviewsRoot(env.paths.DataDir), env.repoBoundaryRoots) {
			return errors.New("daemon worktrees or reviews directory overlaps repository boundaries")
		}
	}
	forbidden := append(slices.Clone(env.repoBoundaryRoots),
		env.paths.DataDir,
		filepath.Clean(env.paths.DataDir)+".worktrees",
		app.ReviewsRoot(env.paths.DataDir),
		env.paths.TokenFile,
	)
	if app.PathOverlapsAnyRoot(cfgPath, forbidden) || app.PathOverlapsAnyRoot(lockPath, forbidden) {
		return errors.New("acp-config or lock path overlaps repository, daemon data, or token file")
	}
	if app.PathOverlapsAnyRoot(profDir, forbidden) {
		return errors.New("profiles-dir overlaps repository, daemon data, or token file")
	}
	return nil
}

type rawOfflineConfigDoc map[string]json.RawMessage

type pendingPrivateFile struct {
	path string
	data []byte
}

type offlineCandidateStage struct {
	createdProfiles   []string
	preservedProfiles []string
	createdHomes      []string
	loginSteps        []string
	dirsToCreate      []string
	filesToWrite      []pendingPrivateFile
	occupiedHomes     []string
	changed           bool
}

func writeAndValidateOfflineConfig(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation) (initPreparedResult, error) {
	cfgPath := env.installation.ACPConfigPath
	if err := ensurePrivateDirTree(filepath.Dir(cfgPath)); err != nil {
		return initPreparedResult{}, err
	}
	lock, err := local.AcquireFileLock(cfgPath)
	if err != nil {
		return initPreparedResult{}, errors.New("cannot lock private ACP config destination")
	}
	defer func() { _ = lock.Close() }()

	doc, existingCfg, existed, err := loadLockedOfflineConfig(cfgPath)
	if err != nil {
		return initPreparedResult{}, err
	}

	stage := &offlineCandidateStage{
		createdProfiles:   make([]string, 0, 4),
		preservedProfiles: make([]string, 0, 4),
		createdHomes:      make([]string, 0, 4),
		loginSteps:        make([]string, 0, 4),
		dirsToCreate:      make([]string, 0, 4),
		filesToWrite:      make([]pendingPrivateFile, 0, 2),
		occupiedHomes:     collectConfigHomes(existingCfg),
		changed:           !existed,
	}

	// Phase 1: stage candidate JSON in memory, validate a temporary candidate config file via acp.ReadConfig,
	// and verify all path/policy/version invariants under the lock before creating role HOMEs, policy files, or the final config.
	if err := stageOfflineRoleProfiles(opts, env, team, doc, existingCfg, stage); err != nil {
		return initPreparedResult{}, err
	}
	if err := stageOfflineOptionalSections(opts, env, team, doc, existingCfg, stage); err != nil {
		return initPreparedResult{}, err
	}
	if _, hasCLI := doc["artelctl"]; !hasCLI {
		rawCLI, _ := json.Marshal(env.installation.ArtelctlPath)
		doc["artelctl"] = rawCLI
		stage.changed = true
	}
	if _, hasTimeout := doc["turn_timeout_seconds"]; !hasTimeout {
		doc["turn_timeout_seconds"] = json.RawMessage("900")
		stage.changed = true
	}

	var encoded []byte
	candidateCfg := existingCfg
	if stage.changed {
		encoded, err = json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return initPreparedResult{}, err
		}
		encoded = append(encoded, '\n')
		candidateCfg, err = validateCandidateACPConfig(filepath.Dir(cfgPath), encoded)
		if err != nil {
			return initPreparedResult{}, err
		}
	}
	if err := verifyLockedOfflineCandidate(opts, env, team, existingCfg, candidateCfg, stage); err != nil {
		return initPreparedResult{}, err
	}

	// Phase 2: commit validated directories, policy files, and atomic acp.json replacement.
	if err := commitOfflineStage(cfgPath, existed, encoded, stage); err != nil {
		return initPreparedResult{}, err
	}
	if _, err := acp.ReadConfig(cfgPath); err != nil {
		return initPreparedResult{}, errors.New("prepared ACP config failed validation: " + err.Error())
	}

	manualCmd := buildManualStartCommand(opts, env)
	return initPreparedResult{
		ACPConfigPath:      cfgPath,
		ConfigValid:        true,
		Changed:            stage.changed,
		CreatedProfiles:    stage.createdProfiles,
		PreservedProfiles:  stage.preservedProfiles,
		CreatedHomeDirs:    stage.createdHomes,
		ManualStartCommand: manualCmd,
		ManualStartShell:   formatManualStartShell(manualCmd),
		LoginSteps:         stage.loginSteps,
	}, nil
}

func collectConfigHomes(cfg acp.Config) []string {
	homes := make([]string, 0, 8)
	for _, p := range cfg.Profiles {
		homes = appendNonEmptyPaths(homes, p.Home)
	}
	for _, r := range cfg.ReviewProfiles {
		homes = appendNonEmptyPaths(homes, r.Home, r.ConfigDir)
	}
	for _, r := range cfg.ResearchProfiles {
		if r.Profile != nil {
			homes = appendNonEmptyPaths(homes, r.Profile.Home)
		}
	}
	for _, proj := range cfg.Projects {
		homes = appendNonEmptyPaths(homes, proj.Coordinator.Home, proj.Developer.Home)
		if proj.Review != nil {
			homes = appendNonEmptyPaths(homes, proj.Review.Home, proj.Review.ConfigDir)
		}
		if proj.Research != nil && proj.Research.Profile != nil {
			homes = appendNonEmptyPaths(homes, proj.Research.Profile.Home)
		}
	}
	return homes
}

func validateCandidateACPConfig(dir string, encoded []byte) (acp.Config, error) {
	tmp, err := os.CreateTemp(dir, ".artel-validate-*")
	if err != nil {
		return acp.Config{}, errors.New("cannot stage candidate ACP config for validation")
	}
	tmpPath := tmp.Name()
	// #nosec G703 -- CreateTemp path in already-validated private directory.
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err = tmp.Write(encoded); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		return acp.Config{}, errors.New("cannot write candidate ACP config for validation")
	}
	cfg, err := acp.ReadConfig(tmpPath)
	if err != nil {
		return acp.Config{}, errors.New("candidate ACP config failed validation: " + err.Error())
	}
	return cfg, nil
}

func verifyLockedOfflineResearch(opts initCLIOptions, env *initEnvironment, name string, cfg acp.Config, stage *offlineCandidateStage) error {
	if name == "" {
		return nil
	}
	r, ok := cfg.ResearchProfiles[name]
	if !ok {
		return errors.New("selected research profile is missing from candidate ACP config")
	}
	if opts.researchVersion != "" && r.Version() != opts.researchVersion {
		return errors.New("research profile version does not match --research-version")
	}
	if r.EffectiveMode() == acp.ResearchLandlock {
		if opts.researchModel != "" {
			return errors.New("--research-model cannot be used with Landlock research isolation")
		}
		if err := probeInitResearchMode(acp.ResearchLandlock); err != nil {
			if errors.Is(err, acp.ErrResearchSupervisionUnavailable) {
				return errors.New("research supervision is unavailable on this host")
			}
			return errors.New("selected research profile uses Landlock, which is unavailable on this host")
		}
		if opts.hasIsolation && opts.isolation == initIsolationNative {
			return errors.New("selected research profile uses landlock which conflicts with --isolation native")
		}
		return nil
	}
	if err := probeInitResearchMode(acp.ResearchNative); err != nil {
		return errors.New("research supervision is unavailable on this host")
	}
	if !r.ValidNative() {
		return errors.New("selected native research profile is incomplete")
	}
	if opts.researchModel != "" && r.Profile.Model != opts.researchModel {
		return errors.New("existing native research profile already declares a different model; refusing to overwrite")
	}
	if !stagePendingWritesPath(stage, r.PolicyFile) {
		mainCheckout, _ := canonicalMainCheckoutPath(env)
		if err := app.ValidateNativeResearchPolicyFile(r, mainCheckout); err != nil {
			return err
		}
	}
	if err := validateInitResearchLaunch(acp.ResearchNative, r.Profile.Command, env, r.Profile.Home); err != nil {
		return errors.New("selected native research profile executable or its interpreter dependency failed research launch verification: " + err.Error())
	}
	return nil
}

func stagePendingWritesPath(stage *offlineCandidateStage, target string) bool {
	if stage == nil || target == "" {
		return false
	}
	cleanTarget := filepath.Clean(target)
	for _, pf := range stage.filesToWrite {
		if filepath.Clean(pf.path) == cleanTarget {
			return true
		}
	}
	return false
}

func verifyLockedOfflinePreservedEntries(existingCfg, candidateCfg acp.Config) error {
	for id := range existingCfg.Projects {
		if _, ok := candidateCfg.Projects[id]; !ok {
			return errors.New("candidate ACP config lost an existing static project entry")
		}
	}
	for name := range existingCfg.Profiles {
		if _, ok := candidateCfg.Profiles[name]; !ok {
			return errors.New("candidate ACP config lost an existing role profile")
		}
	}
	for name := range existingCfg.ReviewProfiles {
		if _, ok := candidateCfg.ReviewProfiles[name]; !ok {
			return errors.New("candidate ACP config lost an existing review profile")
		}
	}
	for name := range existingCfg.ResearchProfiles {
		if _, ok := candidateCfg.ResearchProfiles[name]; !ok {
			return errors.New("candidate ACP config lost an existing research profile")
		}
	}
	for name := range existingCfg.DeliveryCheckProfiles {
		if _, ok := candidateCfg.DeliveryCheckProfiles[name]; !ok {
			return errors.New("candidate ACP config lost an existing delivery checks profile")
		}
	}
	return nil
}

func verifyLockedOfflineReviewAndDeliveryChecks(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation, existingCfg, cfg acp.Config, stage *offlineCandidateStage) error {
	if team.ReviewProfile != "" {
		r, ok := cfg.ReviewProfiles[team.ReviewProfile]
		if !ok {
			return errors.New("selected review profile is missing from candidate ACP config")
		}
		if opts.reviewVersion != "" && r.Version() != opts.reviewVersion {
			return errors.New("review profile version does not match --review-version")
		}
		protected := combineNonEmptyPaths(env.repoBoundaryRoots, daemonPathsForHomeCheck(env))
		var stagedDirs []string
		if _, existed := existingCfg.ReviewProfiles[team.ReviewProfile]; !existed && stage != nil {
			stagedDirs = stage.dirsToCreate
		}
		if issues := app.VerifyReviewProfileCandidate(r, protected, stagedDirs); len(issues) > 0 {
			return errors.New(issues[0].Message)
		}
	}
	if opts.deliveryChecks != "" {
		d, ok := cfg.DeliveryCheckProfiles[opts.deliveryChecks]
		if !ok {
			return errors.New("selected delivery_checks profile is missing from ACP config")
		}
		if opts.deliveryChecksVersion != "" && d.Version() != opts.deliveryChecksVersion {
			return errors.New("delivery_checks profile version does not match --delivery-checks-version")
		}
		protected := combineNonEmptyPaths(env.repoBoundaryRoots, daemonPathsForHomeCheck(env))
		if err := app.VerifyDeliveryChecksReadiness(&d, protected, env.workspace.RepoCommonDir); err != nil {
			return err
		}
	}
	return nil
}

func collectCatalogPrivatePaths(cfg acp.Config) []string {
	paths := make([]string, 0, 12)
	for _, p := range cfg.Profiles {
		paths = appendNonEmptyPaths(paths, p.Home)
		if p.PlanningSkill != nil {
			paths = appendNonEmptyPaths(paths, p.PlanningSkill.File)
		}
	}
	for _, r := range cfg.ReviewProfiles {
		paths = appendNonEmptyPaths(paths, r.Home, r.ConfigDir, r.Binary, r.AgyBin)
		paths = appendNonEmptyPaths(paths, r.PathDirs...)
	}
	for _, r := range cfg.ResearchProfiles {
		if r.Profile != nil {
			paths = appendNonEmptyPaths(paths, r.Profile.Home)
		}
		paths = appendNonEmptyPaths(paths, r.PolicyFile)
	}
	for _, proj := range cfg.Projects {
		paths = appendNonEmptyPaths(paths, proj.Coordinator.Home, proj.Developer.Home)
		if proj.Coordinator.PlanningSkill != nil {
			paths = appendNonEmptyPaths(paths, proj.Coordinator.PlanningSkill.File)
		}
		if proj.Developer.PlanningSkill != nil {
			paths = appendNonEmptyPaths(paths, proj.Developer.PlanningSkill.File)
		}
		if proj.Review != nil {
			paths = appendNonEmptyPaths(paths, proj.Review.Home, proj.Review.ConfigDir, proj.Review.Binary, proj.Review.AgyBin)
			paths = appendNonEmptyPaths(paths, proj.Review.PathDirs...)
		}
		if proj.Research != nil {
			if proj.Research.Profile != nil {
				paths = appendNonEmptyPaths(paths, proj.Research.Profile.Home)
			}
			paths = appendNonEmptyPaths(paths, proj.Research.PolicyFile)
		}
	}
	return paths
}

func checkOfflineCatalogPathOverlaps(cfg acp.Config, env *initEnvironment) error {
	if env == nil {
		return nil
	}
	daemonBlocked := daemonPathsForHomeCheck(env)
	for _, p := range collectCatalogPrivatePaths(cfg) {
		if app.PathOverlapsAnyRoot(p, env.repoBoundaryRoots) {
			return errors.New("ACP catalog contains a profile path overlapping the repository, Git common directory, or linked worktree")
		}
		if app.PathOverlapsAnyRoot(p, daemonBlocked) {
			return errors.New("ACP catalog contains a profile path overlapping Artel daemon state")
		}
	}
	return nil
}

func verifyLockedOfflineCandidate(opts initCLIOptions, env *initEnvironment, team initTeamRecommendation, existingCfg, cfg acp.Config, stage *offlineCandidateStage) error {
	if err := verifyLockedOfflinePreservedEntries(existingCfg, cfg); err != nil {
		return err
	}
	if err := checkOfflineCatalogPathOverlaps(cfg, env); err != nil {
		return err
	}
	if cfg.Artelctl != "" {
		_, ok, blocked := checkBinaryOutsideBlocked(cfg.Artelctl, env.launchBlocked)
		if blocked {
			return errors.New("ACP config artelctl path overlaps repository or protected paths")
		}
		if !ok {
			return errors.New("ACP config artelctl executable is missing, not a regular file, or not executable")
		}
	}
	if opts.coordinatorVersion != "" {
		if p, ok := cfg.Profiles[team.Coordinator.ProfileName]; !ok || p.Version() != opts.coordinatorVersion {
			return errors.New("coordinator profile version does not match --coordinator-version")
		}
	}
	if opts.developerVersion != "" {
		if p, ok := cfg.Profiles[team.Developer.ProfileName]; !ok || p.Version() != opts.developerVersion {
			return errors.New("developer profile version does not match --developer-version")
		}
	}
	if err := verifyLockedOfflineResearch(opts, env, team.ResearchProfile, cfg, stage); err != nil {
		return err
	}
	return verifyLockedOfflineReviewAndDeliveryChecks(opts, env, team, existingCfg, cfg, stage)
}

func commitOfflineStage(cfgPath string, existed bool, encoded []byte, stage *offlineCandidateStage) error {
	for _, dir := range stage.dirsToCreate {
		if err := ensurePrivateDirTree(dir); err != nil {
			return err
		}
	}
	for _, pf := range stage.filesToWrite {
		if err := local.WritePrivateFile(pf.path, pf.data, false); err != nil {
			return errors.New("cannot write private research policy file")
		}
	}
	if stage.changed {
		if err := local.WritePrivateFile(cfgPath, encoded, existed); err != nil {
			return errors.New("failed to write private ACP config atomically")
		}
	}
	return nil
}

func stageOfflineRoleProfiles(
	opts initCLIOptions,
	env *initEnvironment,
	team initTeamRecommendation,
	doc rawOfflineConfigDoc,
	existingCfg acp.Config,
	stage *offlineCandidateStage,
) error {
	profilesMap, err := decodeRawSection(doc, "profiles")
	if err != nil {
		return err
	}
	for _, roleSpec := range []struct {
		role  string
		plan  initRolePlan
		model string
		level string
	}{
		{"coordinator", team.Coordinator, opts.coordinatorModel, opts.coordinatorLevel},
		{"developer", team.Developer, opts.developerModel, opts.developerLevel},
	} {
		if roleSpec.plan.ProfileName == "" {
			continue
		}
		if existingProf, ok := existingCfg.Profiles[roleSpec.plan.ProfileName]; ok {
			var conflicts []initIssue
			checkExistingOfflineProfileConflict(roleSpec.role, roleSpec.plan.ProfileName, existingProf, roleSpec.model, roleSpec.level, &conflicts)
			if len(conflicts) > 0 {
				return errors.New(conflicts[0].Message)
			}
			appendUniqueString(&stage.preservedProfiles, roleSpec.plan.ProfileName)
			continue
		}
		if _, alreadyAdded := profilesMap[roleSpec.plan.ProfileName]; alreadyAdded {
			continue
		}
		prof, homeDir, loginCmd, buildErr := buildRoleProfileCandidate(env, roleSpec.plan, roleSpec.model, roleSpec.level)
		if buildErr != nil {
			return buildErr
		}
		if app.PathOverlapsAnyRoot(homeDir, stage.occupiedHomes) ||
			app.PathOverlapsAnyRoot(homeDir, env.repoBoundaryRoots) ||
			app.PathOverlapsAnyRoot(homeDir, daemonPathsForHomeCheck(env)) {
			return errors.New("profile HOME directory overlaps another configured private path")
		}
		rawProf, marshalErr := json.Marshal(prof)
		if marshalErr != nil {
			return marshalErr
		}
		profilesMap[roleSpec.plan.ProfileName] = rawProf
		stage.occupiedHomes = append(stage.occupiedHomes, homeDir)
		stage.dirsToCreate = append(stage.dirsToCreate, homeDir)
		appendUniqueString(&stage.createdProfiles, roleSpec.plan.ProfileName)
		appendUniqueString(&stage.createdHomes, homeDir)
		appendUniqueString(&stage.loginSteps, loginCmd)
		stage.changed = true
	}
	return setRawSection(doc, "profiles", profilesMap)
}

func loadLockedOfflineConfig(cfgPath string) (rawOfflineConfigDoc, acp.Config, bool, error) {
	if _, err := os.Lstat(cfgPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(rawOfflineConfigDoc), acp.Config{}, false, nil
		}
		return nil, acp.Config{}, false, errors.New("cannot inspect existing ACP config")
	}
	existingCfg, err := acp.ReadConfig(cfgPath)
	if err != nil {
		return nil, acp.Config{}, true, errors.New("existing ACP config is invalid or unsafe: " + err.Error())
	}
	data, err := local.ReadPrivateFile(cfgPath)
	if err != nil {
		return nil, acp.Config{}, true, errors.New("cannot read existing private ACP config")
	}
	if err := rejectDuplicateACPConfigKeys(data); err != nil {
		return nil, acp.Config{}, true, err
	}
	var doc rawOfflineConfigDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return nil, acp.Config{}, true, errors.New("existing ACP config JSON is invalid")
	}
	return doc, existingCfg, true, nil
}

func rejectDuplicateACPConfigKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return errors.New("existing ACP config JSON is invalid")
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return errors.New("existing ACP config JSON must be an object")
	}
	seenTop := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return errors.New("existing ACP config JSON is invalid")
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("existing ACP config JSON is invalid")
		}
		fold := strings.ToLower(key)
		if key != fold {
			return errors.New("existing ACP config contains non-canonical top-level key " + key + "; fix it manually before rewriting")
		}
		if _, dup := seenTop[fold]; dup {
			return errors.New("existing ACP config contains duplicate or case-equivalent top-level key " + key + "; fix it manually before rewriting")
		}
		seenTop[fold] = struct{}{}
		var rawVal json.RawMessage
		if err := dec.Decode(&rawVal); err != nil {
			return errors.New("existing ACP config JSON is invalid")
		}
		if err := rejectDuplicateMapSectionKeys(fold, rawVal); err != nil {
			return err
		}
	}
	return nil
}

func rejectDuplicateMapSectionKeys(section string, raw json.RawMessage) error {
	switch section {
	case "profiles", "review_profiles", "research_profiles", "delivery_check_profiles", "projects":
	default:
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return errors.New("existing ACP config " + section + " section is invalid")
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return errors.New("existing ACP config " + section + " section must be an object")
	}
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return errors.New("existing ACP config " + section + " section is invalid")
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("existing ACP config " + section + " section is invalid")
		}
		if _, dup := seen[key]; dup {
			return errors.New("existing ACP config " + section + " section contains duplicate key " + key + "; fix it manually before rewriting")
		}
		seen[key] = struct{}{}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return errors.New("existing ACP config " + section + " section is invalid")
		}
	}
	return nil
}

func decodeRawSection(doc rawOfflineConfigDoc, key string) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage)
	raw, ok := doc[key]
	if !ok {
		return out, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return out, nil
	}
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, errors.New("invalid " + key + " section in existing ACP config")
	}
	if out == nil {
		out = make(map[string]json.RawMessage)
	}
	return out, nil
}

func setRawSection(doc rawOfflineConfigDoc, key string, m map[string]json.RawMessage) error {
	if len(m) == 0 {
		return nil
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		return err
	}
	doc[key] = encoded
	return nil
}

func buildRoleProfileCandidate(env *initEnvironment, plan initRolePlan, model, levelStr string) (acp.Profile, string, string, error) {
	agent, ok := env.agentByID[plan.Agent]
	if !ok || !agent.ACPReady {
		return acp.Profile{}, "", "", errors.New("selected agent adapter is unavailable")
	}
	homeDir := filepath.Join(env.installation.ProfilesDir, plan.ProfileName+"-home")
	if err := local.CheckNoSymlinks(homeDir); err != nil {
		return acp.Profile{}, "", "", errors.New("private profile HOME path must be free of symlinks")
	}
	cmd, options, loginHint := buildAgentCommandAndHint(env, agent, env.piPackageDir, homeDir)
	prof := acp.Profile{
		Command: cmd,
		Home:    homeDir,
		Model:   model,
		Options: options,
	}
	if levelStr != "" {
		lvl, err := parseInitLevel(levelStr)
		if err != nil {
			return acp.Profile{}, "", "", err
		}
		prof.Level = lvl
	}
	return prof, homeDir, loginHint, nil
}

type initLoginHintSpec struct {
	binPath    string
	homeDir    string
	label      string
	unsetEnv   []string
	subcommand []string
	research   bool
}

var (
	baseLoginUnsetEnv   = []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"}
	codexLoginUnsetEnv  = append([]string{"CODEX_HOME"}, baseLoginUnsetEnv...)
	claudeLoginUnsetEnv = append([]string{"CLAUDE_CONFIG_DIR"}, baseLoginUnsetEnv...)
)

func buildSafeLoginHint(env *initEnvironment, spec initLoginHintSpec) string {
	if len(spec.subcommand) == 0 {
		return "Configure authentication manually under dedicated private HOME=" + shellQuote(spec.homeDir) + " for " + spec.label + " (no guessed login command emitted)"
	}
	if env == nil || spec.binPath == "" || !env.dependencies.EnvBinaryOK {
		return "Manual login command omitted for " + spec.label + " under dedicated private HOME=" + shellQuote(spec.homeDir) + ": verified executable or /usr/bin/env unavailable outside repository or protected paths"
	}
	var execPATH string
	if spec.research {
		execPATH = local.TrustedSystemPATH
		if validateInitResearchLaunch(acp.ResearchNative, []string{spec.binPath}, env) != nil {
			return "Manual login command omitted for " + spec.label + " under dedicated private HOME=" + shellQuote(spec.homeDir) + ": executable or required interpreter failed verification on trusted research PATH"
		}
	} else {
		artelctl := effectiveInitArtelctlPath(env)
		execPATH = acp.RoleLaunchPATH(artelctl)
		if ok, _ := verifyInitRoleLaunch([]string{spec.binPath}, artelctl, env.launchBlocked); !ok {
			return "Manual login command omitted for " + spec.label + " under dedicated private HOME=" + shellQuote(spec.homeDir) + ": executable or required interpreter failed verification on safe role execution PATH"
		}
	}
	parts := make([]string, 0, 4+2*len(spec.unsetEnv)+len(spec.subcommand))
	parts = append(parts, "/usr/bin/env")
	for _, key := range spec.unsetEnv {
		parts = append(parts, "-u", key)
	}
	parts = append(parts, "PATH="+shellQuote(execPATH), "HOME="+shellQuote(spec.homeDir), shellQuote(spec.binPath))
	for _, arg := range spec.subcommand {
		parts = append(parts, shellQuote(arg))
	}
	return strings.Join(parts, " ")
}

func buildAgentCommandAndHint(env *initEnvironment, agent initAgentInfo, piPackageDir, homeDir string) ([]string, []acp.Option, string) {
	switch agent.ID {
	case "codex":
		cmd := []string{"/usr/bin/env", "CODEX_PATH=" + agent.CLIPath, agent.AdapterPath}
		hint := buildSafeLoginHint(env, initLoginHintSpec{
			binPath:    agent.CLIPath,
			homeDir:    homeDir,
			label:      "codex",
			unsetEnv:   codexLoginUnsetEnv,
			subcommand: []string{"login"},
		})
		return cmd, nil, hint
	case "agy":
		cmd := []string{agent.AdapterPath, "acp", "--sandbox", "--disable-telemetry", "--include-default-customizations=false"}
		hint := buildSafeLoginHint(env, initLoginHintSpec{
			binPath:    agent.AdapterPath,
			homeDir:    homeDir,
			label:      "agy",
			unsetEnv:   baseLoginUnsetEnv,
			subcommand: []string{"login"},
		})
		return cmd, nil, hint
	case "claude":
		cmd := []string{agent.AdapterPath}
		opts := []acp.Option{{ID: "mode", Value: "dontAsk"}}
		hint := buildSafeLoginHint(env, initLoginHintSpec{
			binPath:    agent.CLIPath,
			homeDir:    homeDir,
			label:      "claude",
			unsetEnv:   claudeLoginUnsetEnv,
			subcommand: []string{"auth", "login"},
		})
		return cmd, opts, hint
	case "pi":
		cmd := []string{agent.AdapterPath}
		if piPackageDir != "" {
			cmd = append(cmd, "--pi-package-dir", piPackageDir)
		}
		cmd = append(cmd, "--no-delegation")
		hint := "Configure provider credentials manually under dedicated private HOME=" + shellQuote(homeDir) + " for Pi ACP"
		return cmd, nil, hint
	default:
		return []string{agent.AdapterPath}, nil, "Configure login manually under HOME=" + shellQuote(homeDir)
	}
}

func stageOfflineOptionalSections(
	opts initCLIOptions,
	env *initEnvironment,
	team initTeamRecommendation,
	doc rawOfflineConfigDoc,
	existingCfg acp.Config,
	stage *offlineCandidateStage,
) error {
	if team.ReviewProfile != "" {
		if err := stageOfflineReviewProfile(env, team, doc, existingCfg, stage); err != nil {
			return err
		}
	}
	if team.ResearchProfile != "" {
		if err := stageOfflineResearchProfile(opts, env, team, doc, existingCfg, stage); err != nil {
			return err
		}
	}
	return nil
}

func stageOfflineReviewProfile(
	env *initEnvironment,
	team initTeamRecommendation,
	doc rawOfflineConfigDoc,
	existingCfg acp.Config,
	stage *offlineCandidateStage,
) error {
	revMap, err := decodeRawSection(doc, "review_profiles")
	if err != nil {
		return err
	}
	if _, ok := existingCfg.ReviewProfiles[team.ReviewProfile]; ok {
		appendUniqueString(&stage.preservedProfiles, "review:"+team.ReviewProfile)
		return nil
	}
	revHome := filepath.Join(env.installation.ProfilesDir, team.ReviewProfile+"-home")
	revCfgDir := filepath.Join(env.installation.ProfilesDir, team.ReviewProfile+"-config")
	if err := local.CheckNoSymlinks(revHome); err != nil {
		return errors.New("private revmux HOME path must be free of symlinks")
	}
	if err := local.CheckNoSymlinks(revCfgDir); err != nil {
		return errors.New("private revmux config path must be free of symlinks")
	}
	homeBlocked := combineNonEmptyPaths(stage.occupiedHomes, env.repoBoundaryRoots, daemonPathsForHomeCheck(env))
	if app.PathOverlapsAnyRoot(revHome, homeBlocked) || app.PathOverlapsAnyRoot(revCfgDir, homeBlocked) {
		return errors.New("revmux profile directory overlaps another configured private path")
	}
	revCfg := buildOfflineReviewCandidate(env, team.ReviewProfile)
	rawRev, err := json.Marshal(revCfg)
	if err != nil {
		return err
	}
	revMap[team.ReviewProfile] = rawRev
	if err := setRawSection(doc, "review_profiles", revMap); err != nil {
		return err
	}
	stage.occupiedHomes = append(stage.occupiedHomes, revHome, revCfgDir)
	stage.dirsToCreate = append(stage.dirsToCreate, revHome, revCfgDir)
	appendUniqueString(&stage.createdProfiles, "review:"+team.ReviewProfile)
	appendUniqueString(&stage.createdHomes, revHome)
	appendUniqueString(&stage.createdHomes, revCfgDir)
	stage.changed = true
	return nil
}

func stageOfflineResearchProfile(
	opts initCLIOptions,
	env *initEnvironment,
	team initTeamRecommendation,
	doc rawOfflineConfigDoc,
	existingCfg acp.Config,
	stage *offlineCandidateStage,
) error {
	resMap, err := decodeRawSection(doc, "research_profiles")
	if err != nil {
		return err
	}
	if existingRes, ok := existingCfg.ResearchProfiles[team.ResearchProfile]; ok {
		if opts.isolation == initIsolationLandloc && existingRes.EffectiveMode() != acp.ResearchLandlock {
			return errors.New("existing research profile uses a different isolation mode; refusing to overwrite")
		}
		appendUniqueString(&stage.preservedProfiles, "research:"+team.ResearchProfile)
		return nil
	}
	if !opts.withResearch && opts.isolation != initIsolationLandloc {
		return errors.New("selected research profile is missing from existing ACP config")
	}

	var resCfg acp.ResearchConfig
	if opts.isolation == initIsolationLandloc {
		resCfg = acp.ResearchConfig{Mode: acp.ResearchLandlock}
	} else {
		var buildErr error
		resCfg, buildErr = stageOfflineNativeResearchCandidate(opts, env, team, stage)
		if buildErr != nil {
			return buildErr
		}
	}

	rawRes, err := json.Marshal(resCfg)
	if err != nil {
		return err
	}
	resMap[team.ResearchProfile] = rawRes
	if err := setRawSection(doc, "research_profiles", resMap); err != nil {
		return err
	}
	appendUniqueString(&stage.createdProfiles, "research:"+team.ResearchProfile)
	stage.changed = true
	return nil
}

func stageOfflineNativeResearchCandidate(
	opts initCLIOptions,
	env *initEnvironment,
	team initTeamRecommendation,
	stage *offlineCandidateStage,
) (acp.ResearchConfig, error) {
	codex := env.agentByID["codex"]
	resHome := filepath.Join(env.installation.ProfilesDir, team.ResearchProfile+"-home")
	codexDir := filepath.Join(resHome, ".codex")
	policyPath := filepath.Join(codexDir, "config.toml")
	mainCheckout, hasCheckout := canonicalMainCheckoutPath(env)
	if !hasCheckout {
		return acp.ResearchConfig{}, errors.New("cannot generate native Codex research policy untrusted-project entry without an identified canonical Git main checkout")
	}
	wantPolicy := []byte(app.RenderCodexResearchPolicyTOML(mainCheckout))
	if err := local.CheckNoSymlinks(policyPath); err != nil {
		return acp.ResearchConfig{}, errors.New("private research policy path must be free of symlinks")
	}
	if err := local.ValidatePrivateDir(resHome); err != nil && !errors.Is(err, os.ErrNotExist) {
		return acp.ResearchConfig{}, errors.New("existing research profile HOME must be a private 0700 directory without symlinks")
	}
	if err := local.ValidatePrivateDir(codexDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return acp.ResearchConfig{}, errors.New("existing research .codex directory must be a private 0700 directory without symlinks")
	}
	homeBlocked := combineNonEmptyPaths(stage.occupiedHomes, env.repoBoundaryRoots, daemonPathsForHomeCheck(env))
	if app.PathOverlapsAnyRoot(resHome, homeBlocked) ||
		app.PathOverlapsAnyRoot(codexDir, homeBlocked) ||
		app.PathOverlapsAnyRoot(policyPath, homeBlocked) {
		return acp.ResearchConfig{}, errors.New("research profile HOME or policy path overlaps another configured profile or private path")
	}

	// Never treat an unverified pre-existing policy file as trusted solely by file permissions.
	if _, err := os.Lstat(policyPath); errors.Is(err, os.ErrNotExist) {
		stage.filesToWrite = append(stage.filesToWrite, pendingPrivateFile{
			path: policyPath,
			data: wantPolicy,
		})
	} else if err != nil {
		return acp.ResearchConfig{}, errors.New("cannot inspect existing research policy file")
	} else {
		existingPolicy, readErr := local.ReadSingleLinkPrivateFile(policyPath)
		if readErr != nil {
			return acp.ResearchConfig{}, errors.New("existing research policy file is unsafe")
		}
		if !bytes.Equal(existingPolicy, wantPolicy) {
			return acp.ResearchConfig{}, errors.New("existing research policy file has unverified contents; refusing to trust or overwrite it")
		}
	}

	resModel := effectiveOfflineResearchModel(opts, team)
	resCfg := buildOfflineNativeResearchConfig(env, team.ResearchProfile, resModel)
	stage.occupiedHomes = append(stage.occupiedHomes, resHome)
	stage.dirsToCreate = append(stage.dirsToCreate, resHome, codexDir)
	appendUniqueString(&stage.createdHomes, resHome)
	appendUniqueString(&stage.loginSteps, buildSafeLoginHint(env, initLoginHintSpec{
		binPath:    codex.CLIPath,
		homeDir:    resHome,
		label:      "codex research",
		unsetEnv:   codexLoginUnsetEnv,
		subcommand: []string{"login"},
		research:   true,
	}))
	return resCfg, nil
}

func ensurePrivateDirTree(dir string) error {
	if err := local.CheckNoSymlinks(dir); err != nil {
		return errors.New("private directory path must be absolute and free of symlinks")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("cannot create private directory")
	}
	return local.ValidatePrivateDir(dir)
}

func renderLiveAlreadyConfigured(opts initCLIOptions, report initReport, out, errOut io.Writer) int {
	if len(report.Blockers) > 0 {
		return initFail(errOut, 1, report.Blockers[0].Message)
	}
	report.Mode = "apply"
	report.Status = "already_configured"
	report.Applied = false
	code := renderInitReport(out, errOut, opts.asJSON, report)
	if code != 0 {
		return code
	}
	if report.Readiness != nil && !report.Readiness.Ready {
		return projectNotReadyExitCode
	}
	return 0
}

func applyInitLiveDaemon(ctx context.Context, opts initCLIOptions, env *initEnvironment, report initReport, out, errOut io.Writer) int {
	if isExplicitIdempotentLiveAttach(opts) {
		return applyInitLivePinnedReplay(ctx, opts, env, report, out, errOut)
	}
	if env.currentProject != nil && env.currentProject.Attached {
		return renderLiveAlreadyConfigured(opts, report, out, errOut)
	}

	if !opts.approveAttach {
		return initFail(errOut, 2, "attaching this repository to the running arteld requires explicit owner authorization (--approve-attach)")
	}
	if env.currentProject != nil && !env.currentProject.Attached && opts.projectID == "" && opts.requestID == "" {
		return initFail(errOut, 1, "repository is already registered as unbound project "+env.currentProject.Project.ID+"; pass --project "+env.currentProject.Project.ID+" to attach it (or --request-id to replay a previous new-project attach)")
	}
	if len(report.Blockers) > 0 {
		return initFail(errOut, 1, report.Blockers[0].Message)
	}
	if len(report.MissingInputs) > 0 {
		return initFail(errOut, 2, "missing required input "+report.MissingInputs[0].Flag+": "+report.MissingInputs[0].Description)
	}
	if report.Team.Coordinator.ProfileName == "" || report.Team.Developer.ProfileName == "" {
		return initFail(errOut, 1, "both coordinator and developer role profiles are required for live project attachment")
	}

	payload, exitCode, err := buildNormalizedLiveAttachPayload(ctx, opts, env)
	if err != nil {
		return initFail(errOut, exitCode, err.Error())
	}
	return executeLiveAttachRequest(opts, env, report, payload, out, errOut)
}

func applyInitLivePinnedReplay(ctx context.Context, opts initCLIOptions, env *initEnvironment, report initReport, out, errOut io.Writer) int {
	if env.daemon.Issue != nil && (!env.daemon.OwnerAuthOK || !env.daemon.ACPConfigLoaded || env.daemon.Issue.Code != "daemon_projects_unavailable") {
		return initFail(errOut, 1, env.daemon.Issue.Message)
	}
	if !env.daemon.OwnerAuthOK {
		return initFail(errOut, 1, "owner authentication failed against running arteld")
	}
	if !env.daemon.ACPConfigLoaded {
		return initFail(errOut, 1, "running arteld has no --acp-config loaded (manual mode preserved)")
	}
	payload, exitCode, err := buildNormalizedLiveAttachPayload(ctx, opts, env)
	if err != nil {
		return initFail(errOut, exitCode, err.Error())
	}
	return executeLiveAttachRequest(opts, env, report, payload, out, errOut)
}

func executeLiveAttachRequest(opts initCLIOptions, env *initEnvironment, report initReport, payload app.AttachProjectRequest, out, errOut io.Writer) int {
	key, err := resultKey(opts.requestID)
	if err != nil {
		return initFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return initFail(errOut, 1, err.Error())
	}

	var receipt domain.ProjectAttachmentReceipt
	if _, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/projects/attach", key, projectReadinessClientTimeout, payload, &receipt); err != nil {
		return initFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validProjectAttachmentReceipt(receipt) {
		return initFail(errOut, 1, "invalid attachment receipt; retry with --request-id "+key)
	}

	var readiness app.ProjectReadinessReport
	if _, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects/"+receipt.Project.ID+"/readiness", "", projectReadinessClientTimeout, nil, &readiness); err != nil {
		return initFail(errOut, 1, "project attached (ID "+receipt.Project.ID+"; retry with --request-id "+key+") but readiness check failed: "+formatProjectError(err, "", true))
	}
	if !validProjectReadinessReport(receipt.Project.ID, readiness) {
		return initFail(errOut, 1, "project attached (ID "+receipt.Project.ID+"; retry with --request-id "+key+") but readiness API returned an invalid response")
	}
	return finishLiveAttachReport(opts, env, report, receipt, readiness, key, out, errOut)
}

type liveAttachWorkspaceIdentity struct {
	rootPath      string
	headRevision  string
	repoCommonDir string
	objectFormat  string
}

func resolveLiveAttachWorkspace(ctx context.Context, opts initCLIOptions, env *initEnvironment) (liveAttachWorkspaceIdentity, error) {
	// When attaching an existing project by --project without --root, omit root_path
	// and never derive workspace identity from an unrelated cwd or mutable GET /v1/projects.
	if opts.projectID != "" && !opts.hasRoot {
		return liveAttachWorkspaceIdentity{}, nil
	}
	if env != nil && env.workspace.GitRoot != "" {
		return liveAttachWorkspaceIdentity{
			rootPath:      env.workspace.GitRoot,
			headRevision:  env.workspace.HeadRevision,
			repoCommonDir: env.workspace.RepoCommonDir,
			objectFormat:  env.workspace.ObjectFormat,
		}, nil
	}
	if !opts.hasRoot {
		return liveAttachWorkspaceIdentity{}, errors.New("target directory must be inside a non-bare local Git repository to attach")
	}
	absRoot, err := filepath.Abs(opts.root)
	if err != nil {
		return liveAttachWorkspaceIdentity{}, errors.New("target directory could not be resolved cleanly")
	}
	absRoot = filepath.Clean(absRoot)
	if !filepath.IsAbs(absRoot) || local.CheckNoSymlinks(absRoot) != nil {
		return liveAttachWorkspaceIdentity{}, errors.New("target directory must be a canonical path free of symlinks")
	}
	info, statErr := os.Lstat(absRoot)
	if statErr == nil {
		if !info.IsDir() {
			return liveAttachWorkspaceIdentity{}, errors.New("target directory is not a directory")
		}
		if resolved, evalErr := filepath.EvalSymlinks(absRoot); evalErr != nil || filepath.Clean(resolved) != absRoot {
			return liveAttachWorkspaceIdentity{}, errors.New("target directory must be a canonical path free of symlinks")
		}
		return liveAttachWorkspaceIdentity{rootPath: absRoot}, nil
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return liveAttachWorkspaceIdentity{}, errors.New("target directory could not be inspected")
	}
	if ws, ok := resolveExistingGitAncestorForMissingSubdir(ctx, absRoot, opts, env); ok {
		return ws, nil
	}
	return liveAttachWorkspaceIdentity{rootPath: absRoot}, nil
}

func resolveExistingGitAncestorForMissingSubdir(
	ctx context.Context,
	absRoot string,
	opts initCLIOptions,
	env *initEnvironment,
) (liveAttachWorkspaceIdentity, bool) {
	anc := nearestExistingNonStickyDir(absRoot)
	if anc == "" {
		return liveAttachWorkspaceIdentity{}, false
	}
	resolvedAnc, err := filepath.EvalSymlinks(anc)
	if err != nil || filepath.Clean(resolvedAnc) != anc {
		return liveAttachWorkspaceIdentity{}, false
	}
	gitTop, _, topErr := detectGitTopLevel(ctx, anc)
	if topErr != nil || gitTop == "" || !initPathWithin(gitTop, anc) || !initPathWithin(gitTop, absRoot) {
		return liveAttachWorkspaceIdentity{}, false
	}
	if !hasConfirmedBoundProjectAtRoot(gitTop, opts, env) {
		return liveAttachWorkspaceIdentity{}, false
	}
	dataDir := ""
	if env != nil {
		dataDir = env.paths.DataDir
	}
	insp := worktree.Manager{DataDir: dataDir}.InspectProjectWithTrustedGit(ctx, gitTop)
	if !insp.GitRepository || insp.RepoCommonDir == "" {
		return liveAttachWorkspaceIdentity{}, false
	}
	if opts.expectedRepoCommonDir != "" && insp.RepoCommonDir != opts.expectedRepoCommonDir {
		return liveAttachWorkspaceIdentity{}, false
	}
	if opts.expectedObjectFormat != "" && insp.ObjectFormat != opts.expectedObjectFormat {
		return liveAttachWorkspaceIdentity{}, false
	}
	return liveAttachWorkspaceIdentity{
		rootPath:      gitTop,
		headRevision:  insp.HeadRevision,
		repoCommonDir: insp.RepoCommonDir,
		objectFormat:  insp.ObjectFormat,
	}, true
}

func fetchDaemonProjectReadinessForReplay(opts initCLIOptions, projectID string) (app.ProjectReadinessReport, bool) {
	if projectID == "" {
		return app.ProjectReadinessReport{}, false
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return app.ProjectReadinessReport{}, false
	}
	var report app.ProjectReadinessReport
	if _, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects/"+projectID+"/readiness", "", projectReadinessClientTimeout, nil, &report); err != nil {
		return app.ProjectReadinessReport{}, false
	}
	if !validProjectReadinessReport(projectID, report) {
		return app.ProjectReadinessReport{}, false
	}
	return report, true
}

func hasConfirmedBoundProjectAtRoot(gitTop string, opts initCLIOptions, env *initEnvironment) bool {
	if env == nil || gitTop == "" {
		return false
	}
	if env.currentProject != nil && env.currentProject.Attached && env.currentProject.Project.RootPath == gitTop {
		if opts.projectID == "" || env.currentProject.Project.ID == opts.projectID {
			return true
		}
	}
	targetID := opts.projectID
	if targetID == "" {
		for _, p := range env.daemonProjects {
			if p.RootPath == gitTop {
				targetID = p.ID
				break
			}
		}
	}
	if targetID == "" {
		return false
	}
	report, ok := fetchDaemonProjectReadinessForReplay(opts, targetID)
	if !ok || report.Project.RootPath != gitTop {
		return false
	}
	return report.Configured.ACPProjectConfigured || report.Configured.BindingSource == app.BindingSourceDurableInvalid
}

func nearestExistingNonStickyDir(absPath string) string {
	for cur := filepath.Dir(absPath); ; cur = filepath.Dir(cur) {
		info, err := os.Lstat(cur)
		if err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeSticky != 0 {
				return ""
			}
			return cur
		}
		if !errors.Is(err, os.ErrNotExist) {
			return ""
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
	}
}

func resolveLiveRoleSelection(explicitName, explicitVersion, fallbackName string, profiles []acp.SafeRoleProfileSummary) app.AttachProfileSelection {
	name := explicitName
	if name == "" {
		name = fallbackName
	}
	if name == "" {
		return app.AttachProfileSelection{}
	}
	ver := explicitVersion
	if ver == "" {
		for _, p := range profiles {
			if p.Name == name {
				ver = p.Version
				break
			}
		}
	}
	return app.AttachProfileSelection{Name: name, Version: ver}
}

func resolveLiveOptionalReview(opts initCLIOptions, effectiveReviewMode domain.ReviewMode, cat *app.ACPProfileCatalogResponse) *app.AttachProfileSelection {
	if opts.review != "" {
		ver := opts.reviewVersion
		if ver == "" && cat != nil {
			for _, r := range cat.ReviewProfiles {
				if r.Name == opts.review {
					ver = r.Version
					break
				}
			}
		}
		return &app.AttachProfileSelection{Name: opts.review, Version: ver}
	}
	if effectiveReviewMode == domain.ReviewModeRevmux && cat != nil && len(cat.ReviewProfiles) == 1 {
		return &app.AttachProfileSelection{Name: cat.ReviewProfiles[0].Name, Version: cat.ReviewProfiles[0].Version}
	}
	return nil
}

func resolveLiveOptionalResearch(opts initCLIOptions, cat *app.ACPProfileCatalogResponse) (*app.AttachProfileSelection, error) {
	if opts.research != "" {
		ver := opts.researchVersion
		var matchedMode acp.ResearchMode
		if cat != nil {
			for _, r := range cat.ResearchProfiles {
				if r.Name == opts.research {
					if ver == "" {
						ver = r.Version
						matchedMode = r.Mode
					} else if r.Version == ver {
						matchedMode = r.Mode
					}
					break
				}
			}
		}
		if opts.isolation == initIsolationLandloc && matchedMode != "" && matchedMode != acp.ResearchLandlock {
			return nil, errors.New("selected --research profile does not use landlock isolation")
		}
		if opts.hasIsolation && opts.isolation == initIsolationNative && matchedMode == acp.ResearchLandlock {
			return nil, errors.New("selected --research profile uses landlock which conflicts with --isolation native")
		}
		return &app.AttachProfileSelection{Name: opts.research, Version: ver}, nil
	}
	if opts.isolation != initIsolationLandloc {
		return nil, nil
	}
	if cat != nil {
		var landlock []acp.SafeResearchProfileSummary
		for _, r := range cat.ResearchProfiles {
			if r.Mode == acp.ResearchLandlock {
				landlock = append(landlock, r)
			}
		}
		if len(landlock) == 1 {
			return &app.AttachProfileSelection{Name: landlock[0].Name, Version: landlock[0].Version}, nil
		}
	}
	return nil, errors.New("requested --isolation landlock requires an explicit or single landlock research profile in arteld catalog")
}

func resolveLiveOptionalDeliveryChecks(opts initCLIOptions, cat *app.ACPProfileCatalogResponse) *app.AttachProfileSelection {
	if opts.deliveryChecks == "" {
		return nil
	}
	ver := opts.deliveryChecksVersion
	if ver == "" && cat != nil {
		for _, d := range cat.DeliveryCheckProfiles {
			if d.Name == opts.deliveryChecks {
				ver = d.Version
				break
			}
		}
	}
	return &app.AttachProfileSelection{Name: opts.deliveryChecks, Version: ver}
}

func effectiveLiveAttachReviewMode(opts initCLIOptions, env *initEnvironment) domain.ReviewMode {
	if opts.hasReviewMode {
		return domain.ReviewMode(opts.reviewMode)
	}
	if opts.projectID != "" {
		if env != nil && env.currentProject != nil {
			return env.currentProject.Project.ReviewMode
		}
		if opts.review == "" && isExplicitIdempotentLiveAttach(opts) {
			if report, ok := fetchDaemonProjectReadinessForReplay(opts, opts.projectID); ok {
				return report.Project.ReviewMode
			}
		}
	}
	return domain.ReviewMode(opts.reviewMode)
}

func buildNormalizedLiveAttachPayload(ctx context.Context, opts initCLIOptions, env *initEnvironment) (app.AttachProjectRequest, int, error) {
	ws, err := resolveLiveAttachWorkspace(ctx, opts, env)
	if err != nil {
		return app.AttachProjectRequest{}, 1, err
	}
	var cat *app.ACPProfileCatalogResponse
	var profiles []acp.SafeRoleProfileSummary
	if env != nil && env.daemon.Catalog != nil {
		cat = env.daemon.Catalog
		profiles = cat.Profiles
	}
	var defCoordName, defDevName string
	if opts.coordinator == "" || opts.developer == "" {
		defCoord, defDev := recommendDaemonRolePair(profiles)
		defCoordName, defDevName = defCoord.Name, defDev.Name
	}
	coordSel := resolveLiveRoleSelection(opts.coordinator, opts.coordinatorVersion, defCoordName, profiles)
	devSel := resolveLiveRoleSelection(opts.developer, opts.developerVersion, defDevName, profiles)
	if coordSel.Name == "" || devSel.Name == "" {
		return app.AttachProjectRequest{}, 1, errors.New("both coordinator and developer role profiles are required for live project attachment")
	}
	researchSel, err := resolveLiveOptionalResearch(opts, cat)
	if err != nil {
		return app.AttachProjectRequest{}, 1, err
	}

	effectiveReviewMode := effectiveLiveAttachReviewMode(opts, env)
	req := app.AttachProjectRequest{
		RootPath:              ws.rootPath,
		ExpectedHead:          firstNonEmptyString(opts.expectedHead, ws.headRevision),
		ExpectedRepoCommonDir: firstNonEmptyString(opts.expectedRepoCommonDir, ws.repoCommonDir),
		ExpectedObjectFormat:  firstNonEmptyString(opts.expectedObjectFormat, ws.objectFormat),
		Coordinator:           coordSel,
		Developer:             devSel,
		Review:                resolveLiveOptionalReview(opts, effectiveReviewMode, cat),
		Research:              researchSel,
		DeliveryChecks:        resolveLiveOptionalDeliveryChecks(opts, cat),
		MaxConcurrentRequests: opts.maxConcurrent,
	}
	populateLiveAttachTarget(&req, opts, ws.rootPath)
	return req, 0, nil
}

func firstNonEmptyString(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

func populateLiveAttachTarget(req *app.AttachProjectRequest, opts initCLIOptions, rootPath string) {
	if opts.projectID != "" {
		req.ProjectID = opts.projectID
		if opts.hasReviewMode {
			mode := domain.ReviewMode(opts.reviewMode)
			req.ReviewMode = &mode
		}
		return
	}
	name := opts.name
	if name == "" {
		name = filepath.Base(rootPath)
	}
	req.Name = name
	if opts.hasDescription {
		desc := opts.description
		req.Description = &desc
	}
	mode := domain.ReviewMode(opts.reviewMode)
	req.ReviewMode = &mode
}

func buildTeamFromAttachedReceipt(receipt domain.ProjectAttachmentReceipt, readiness app.ProjectReadinessReport) initTeamRecommendation {
	mode := readiness.Project.ReviewMode
	if mode == "" {
		mode = receipt.Project.EffectiveReviewMode()
	}
	maxConc := receipt.Binding.MaxConcurrentRequests
	if maxConc <= 0 {
		maxConc = 1
	}
	team := initTeamRecommendation{
		Mode:                     "existing_catalog",
		Source:                   "daemon_catalog",
		ReviewMode:               string(mode),
		MaxConcurrentRequests:    maxConc,
		CanCustomizeRoles:        false,
		SeparateSessionsEnforced: true,
	}
	if receipt.Binding.Coordinator.Name != "" {
		team.Coordinator = initRolePlan{
			Selection:       receipt.Binding.Coordinator.Name,
			ProfileName:     receipt.Binding.Coordinator.Name,
			ProfileVersion:  receipt.Binding.Coordinator.Version,
			ReusesExisting:  true,
			IsolatedSession: true,
		}
	}
	if receipt.Binding.Developer.Name != "" {
		team.Developer = initRolePlan{
			Selection:       receipt.Binding.Developer.Name,
			ProfileName:     receipt.Binding.Developer.Name,
			ProfileVersion:  receipt.Binding.Developer.Version,
			ReusesExisting:  true,
			IsolatedSession: true,
		}
	}
	if receipt.Binding.Review != nil {
		team.ReviewProfile = receipt.Binding.Review.Name
		team.ReviewProfileVersion = receipt.Binding.Review.Version
	}
	if receipt.Binding.Research != nil {
		team.ResearchProfile = receipt.Binding.Research.Name
		team.ResearchProfileVersion = receipt.Binding.Research.Version
	}
	if receipt.Binding.DeliveryChecks != nil {
		team.DeliveryChecksProfile = receipt.Binding.DeliveryChecks.Name
		team.DeliveryChecksVersion = receipt.Binding.DeliveryChecks.Version
	}
	populateTeamFromConfigured(&readiness.Configured, &team)
	return team
}

func finishLiveAttachReport(
	opts initCLIOptions,
	env *initEnvironment,
	report initReport,
	receipt domain.ProjectAttachmentReceipt,
	readiness app.ProjectReadinessReport,
	key string,
	out, errOut io.Writer,
) int {
	cfgCopy := readiness.Configured
	report.Mode = "apply"
	report.Applied = true
	report.Attachment = &receipt
	report.Readiness = &readiness
	report.Blockers = []initIssue{}
	report.MissingInputs = []initMissingInput{}
	report.CurrentProject = &initCurrentProjectInfo{
		Project:       readiness.Project,
		Attached:      true,
		BindingSource: readiness.Configured.BindingSource,
		Configured:    &cfgCopy,
	}
	report.Team = buildTeamFromAttachedReceipt(receipt, readiness)
	report.Isolation = buildInitIsolationInfo(opts, env, report.Team, report.CurrentProject)
	report.Unverified = slices.Clone(readiness.Unverified)
	if readiness.Ready {
		report.Status = "attached"
		report.NextSteps = []string{
			"Project is attached and locally ready in the running arteld instance (provider sign-in and model availability remain separate from local readiness).",
		}
	} else {
		report.Status = "attached_not_ready"
		report.NextSteps = []string{
			"Project was attached, but projects readiness reported ready=false; resolve readiness issues before starting autonomous requests.",
		}
	}

	rendered, err := formatInitReportOutput(opts.asJSON, report)
	if err != nil {
		return initFail(errOut, 1, "operation committed with ID "+receipt.Project.ID+"; unable to encode init report; retry with --request-id "+key)
	}
	if code := printCommittedResult(out, errOut, "init", rendered, receipt.Project.ID, key); code != 0 {
		return code
	}
	if !readiness.Ready {
		return projectNotReadyExitCode
	}
	return 0
}
