package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const bwrapVerifierPATH = "/usr/bin:/bin"

// ToolPreflightStatus reports non-executing availability of one declared
// required tool inside the exact runtime PATH of an executor or verifier.
type ToolPreflightStatus struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// PathPreflightStatus reports read-only presence of one declared repository-
// relative dependency path inside the project root without executing anything.
type PathPreflightStatus struct {
	Path      string `json:"path"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// ExecutorRolePreflight reports read-only environment and tool availability
// inside one ACP role's effective launch PATH.
type ExecutorRolePreflight struct {
	Role            string                `json:"role"`
	Status          CheckStatus           `json:"status"`
	SandboxIsolated bool                  `json:"sandbox_isolated"`
	Tools           []ToolPreflightStatus `json:"tools"`
	Issues          []ReadinessIssue      `json:"issues"`
}

// VerifierProfilePreflight reports non-executing availability of one named
// trusted verifier profile inside its exact isolation/PATH environment.
type VerifierProfilePreflight struct {
	Profile      string                `json:"profile"`
	Isolation    string                `json:"isolation"`
	Status       CheckStatus           `json:"status"`
	ExecutableOK bool                  `json:"executable_ok"`
	PrlimitOK    bool                  `json:"prlimit_ok"`
	BwrapOK      *bool                 `json:"bwrap_ok,omitempty"`
	Tools        []ToolPreflightStatus `json:"tools"`
	Paths        []PathPreflightStatus `json:"paths"`
	Issues       []ReadinessIssue      `json:"issues"`
}

// RequiredCheckPreflight maps one project-level required acceptance check to
// its resolved verifier profile preflight outcome.
type RequiredCheckPreflight struct {
	CheckID   string                     `json:"check_id"`
	Kind      domain.AcceptanceCheckKind `json:"kind"`
	Profile   string                     `json:"profile"`
	Available bool                       `json:"available"`
	Reason    string                     `json:"reason,omitempty"`
}

// VerifierReadinessCheck summarizes trusted verifier availability inside
// ProjectReadinessReport without leaking host filesystem paths or secrets.
type VerifierReadinessCheck struct {
	Status     CheckStatus                `json:"status"`
	Required   bool                       `json:"required"`
	Configured bool                       `json:"configured"`
	PrlimitOK  *bool                      `json:"prlimit_ok,omitempty"`
	Profiles   []VerifierProfilePreflight `json:"profiles"`
	Issues     []ReadinessIssue           `json:"issues"`
}

// ProjectPreflightReport is the dedicated read-only dependency and tool
// preflight report for both executor roles and trusted verifier profiles.
// It never launches models, runs --version probes, or mutates host state.
type ProjectPreflightReport struct {
	Ready             bool                           `json:"ready"`
	EnvironmentStatus domain.EnvironmentAvailability `json:"environment_status"`
	Project           ProjectSummary                 `json:"project"`
	Executor          []ExecutorRolePreflight        `json:"executor"`
	Verifier          VerifierReadinessCheck         `json:"verifier"`
	RequiredChecks    []RequiredCheckPreflight       `json:"required_checks"`
	Unverified        []UnverifiedItem               `json:"unverified"`
}

// Preflight performs strictly read-only, non-executing dependency and tool
// checks inside the exact effective environments of the project's executor
// roles and dedicated verifier profiles (optionally filtered to checkProfiles).
func (r *ProjectReadiness) Preflight(ctx context.Context, projectID string, checkProfiles []string) (ProjectPreflightReport, error) {
	p, found, err := r.store.Project(ctx, projectID)
	if err != nil {
		return ProjectPreflightReport{}, err
	}
	if !found {
		return ProjectPreflightReport{}, &domain.Error{Code: "not_found", Message: "project not found"}
	}
	for _, prof := range checkProfiles {
		if !acp.ValidDeliveryCheckName(prof) {
			return ProjectPreflightReport{}, domain.Invalid("invalid verifier check profile identifier")
		}
	}

	snap := r.snapshot()
	summary := SummarizeProject(p)
	acpProj, hasACPProj := loadedProjectFromSnapshot(snap, p.ID)
	reqChecks, err := r.store.ProjectAcceptanceChecks(ctx, p.ID)
	if err != nil {
		return ProjectPreflightReport{}, err
	}

	readinessRep, err := r.Check(ctx, p.ID)
	if err != nil {
		return ProjectPreflightReport{}, err
	}

	execRoles := buildExecutorPreflight(snap, hasACPProj, acpProj, readinessRep.Checks.ACP)
	verifierCheck, requiredOutcomes := r.buildVerifierPreflight(
		snap, p.RootPath, hasACPProj, acpProj, reqChecks, checkProfiles,
	)

	execOK := readinessRep.Checks.Project.Status == CheckPass &&
		readinessRep.Checks.Workspace.Status == CheckPass &&
		readinessRep.Checks.ACP.Status == CheckPass
	for _, er := range execRoles {
		if er.Status == CheckFail {
			execOK = false
		}
	}
	verifierOK := !verifierCheck.Required || verifierCheck.Status == CheckPass
	for _, rc := range requiredOutcomes {
		if !rc.Available {
			verifierOK = false
		}
	}
	ready := execOK && verifierOK
	envStatus := domain.EnvironmentAvailable
	if !ready {
		envStatus = domain.EnvironmentUnavailable
	}

	unverified := []UnverifiedItem{
		{
			Code:    "no_model_or_binary_execution",
			Message: "preflight verifies executable permissions, PATH visibility, isolation helpers, and repo paths without invoking models, --version commands, or modifying host state",
		},
	}
	for _, er := range execRoles {
		if er.SandboxIsolated {
			unverified = append(unverified, UnverifiedItem{
				Code:    "executor_sandbox_runtime_" + er.Role,
				Message: er.Role + " runs with --sandbox; host PATH checks do not prove inner sandbox filesystem or network policy allows every tool at runtime",
			})
		}
	}

	return ProjectPreflightReport{
		Ready:             ready,
		EnvironmentStatus: envStatus,
		Project:           summary,
		Executor:          execRoles,
		Verifier:          verifierCheck,
		RequiredChecks:    requiredOutcomes,
		Unverified:        unverified,
	}, nil
}

func buildExecutorPreflight(
	snap *ACPRuntimeSnapshot,
	hasACPProj bool,
	proj acp.Project,
	acpCheck ACPReadinessCheck,
) []ExecutorRolePreflight {
	artelctlPath := ""
	if snap != nil && snap.ACPLoaded {
		artelctlPath = snap.Resolved.Config.Artelctl
	}
	rolePATH := acp.RoleLaunchPATH(artelctlPath)

	evalRole := func(name string, prof acp.Profile, base RoleReadinessCheck) ExecutorRolePreflight {
		out := ExecutorRolePreflight{
			Role:            name,
			Status:          base.Status,
			SandboxIsolated: hasACPProj && acp.ProfileUsesSandbox(prof.Command),
			Tools:           []ToolPreflightStatus{},
			Issues:          append([]ReadinessIssue{}, base.Issues...),
		}
		if !hasACPProj {
			out.Status = CheckFail
			if len(out.Issues) == 0 {
				out.Issues = append(out.Issues, ReadinessIssue{
					Code:    "acp_project_not_configured",
					Message: "project ACP role profile is not configured",
				})
			}
			return out
		}
		for _, tool := range prof.RequiredTools {
			st := checkToolInPATH(tool, rolePATH, false)
			out.Tools = append(out.Tools, st)
			if !st.Available {
				out.Status = CheckFail
				out.Issues = append(out.Issues, ReadinessIssue{
					Code:    "executor_tool_unavailable",
					Message: "required tool " + tool + " is unavailable in " + name + " launch PATH",
				})
			}
		}
		if out.Status == CheckNotChecked {
			out.Status = CheckPass
		}
		return out
	}

	return []ExecutorRolePreflight{
		evalRole("coordinator", proj.Coordinator, acpCheck.Coordinator),
		evalRole("developer", proj.Developer, acpCheck.Developer),
	}
}

func (r *ProjectReadiness) buildVerifierPreflight(
	snap *ACPRuntimeSnapshot,
	projectRoot string,
	hasACPProj bool,
	proj acp.Project,
	reqChecks []domain.AcceptanceCheckSpec,
	filterProfiles []string,
) (VerifierReadinessCheck, []RequiredCheckPreflight) {
	required := len(reqChecks) > 0 || len(filterProfiles) > 0
	out := VerifierReadinessCheck{
		Required:   required,
		Configured: hasACPProj && proj.DeliveryChecks != nil && len(proj.DeliveryChecks.Checks) > 0,
		Profiles:   []VerifierProfilePreflight{},
		Issues:     []ReadinessIssue{},
	}
	reqOutcomes := make([]RequiredCheckPreflight, 0, len(reqChecks))

	if !out.Configured && !required {
		out.Status = CheckNotRequired
		return out, reqOutcomes
	}
	if !out.Configured {
		out.Status = CheckFail
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "verifier_not_configured",
			Message: "project requires acceptance checks or requested preflight profiles, but delivery_checks is not configured",
		})
		for _, rc := range reqChecks {
			reqOutcomes = append(reqOutcomes, RequiredCheckPreflight{
				CheckID:   rc.ID,
				Kind:      rc.Kind,
				Profile:   rc.Profile,
				Available: false,
				Reason:    "verifier_not_configured",
			})
		}
		return out, reqOutcomes
	}

	prlimitBin, prlimitErr := lookupAcceptancePrlimitBin()
	prlimitOK := prlimitErr == nil
	out.PrlimitOK = &prlimitOK
	if !prlimitOK {
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "verifier_prlimit_unavailable",
			Message: "mandatory resource limiter (prlimit) is unavailable in trusted system PATH",
		})
	}

	protected := r.preflightProtectedPaths(snap)
	names := collectVerifierProfileNames(proj.DeliveryChecks.Checks, filterProfiles)
	profileReady, profiles, allPass := inspectVerifierProfiles(names, proj.DeliveryChecks.Checks, prlimitBin, prlimitOK, projectRoot, protected)
	out.Profiles = profiles
	if !prlimitOK {
		allPass = false
	}

	reqOutcomes, reqOK, reqIssues := evaluateRequiredCheckPreflights(reqChecks, proj.DeliveryChecks.Checks, profileReady, prlimitBin, prlimitOK, projectRoot, protected)
	out.Issues = append(out.Issues, reqIssues...)
	if !reqOK {
		allPass = false
	}

	if allPass && len(out.Issues) == 0 {
		out.Status = CheckPass
	} else {
		out.Status = CheckFail
	}
	return out, reqOutcomes
}

func (r *ProjectReadiness) preflightProtectedPaths(snap *ACPRuntimeSnapshot) []string {
	var protected []string
	if snap != nil {
		protected = append(protected, snap.ForbiddenRoots...)
	}
	if r.paths.DataDir != "" {
		protected = append(protected, filepath.Clean(r.paths.DataDir))
	}
	if r.paths.TokenFile != "" {
		protected = append(protected, filepath.Clean(r.paths.TokenFile))
	}
	return protected
}

func collectVerifierProfileNames(checks map[string]acp.DeliveryCheck, filterProfiles []string) []string {
	names := make([]string, 0, len(checks))
	if len(filterProfiles) > 0 {
		for _, prof := range filterProfiles {
			if !slices.Contains(names, prof) {
				names = append(names, prof)
			}
		}
	} else {
		for name := range checks {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func inspectVerifierProfiles(
	names []string,
	checks map[string]acp.DeliveryCheck,
	prlimitBin string,
	prlimitOK bool,
	projectRoot string,
	protected []string,
) (map[string]VerifierProfilePreflight, []VerifierProfilePreflight, bool) {
	profileReady := make(map[string]VerifierProfilePreflight, len(names))
	profiles := make([]VerifierProfilePreflight, 0, len(names))
	allPass := true
	for _, name := range names {
		chk, exists := checks[name]
		if !exists {
			pf := VerifierProfilePreflight{
				Profile: name,
				Status:  CheckFail,
				Tools:   []ToolPreflightStatus{},
				Paths:   []PathPreflightStatus{},
				Issues: []ReadinessIssue{{
					Code:    "verifier_profile_not_found",
					Message: "requested verifier profile " + name + " is not configured in delivery_checks",
				}},
			}
			profiles = append(profiles, pf)
			profileReady[name] = pf
			allPass = false
			continue
		}
		pf := inspectVerifierProfile(name, chk, prlimitBin, prlimitOK, projectRoot, protected)
		profiles = append(profiles, pf)
		profileReady[name] = pf
		if pf.Status != CheckPass {
			allPass = false
		}
	}
	return profileReady, profiles, allPass
}

func evaluateRequiredCheckPreflights(
	reqChecks []domain.AcceptanceCheckSpec,
	checks map[string]acp.DeliveryCheck,
	profileReady map[string]VerifierProfilePreflight,
	prlimitBin string,
	prlimitOK bool,
	projectRoot string,
	protected []string,
) ([]RequiredCheckPreflight, bool, []ReadinessIssue) {
	reqOutcomes := make([]RequiredCheckPreflight, 0, len(reqChecks))
	var issues []ReadinessIssue
	allOK := true
	for _, rc := range reqChecks {
		pf, ok := profileReady[rc.Profile]
		if !ok {
			if chk, exists := checks[rc.Profile]; exists {
				pf = inspectVerifierProfile(rc.Profile, chk, prlimitBin, prlimitOK, projectRoot, protected)
				profileReady[rc.Profile] = pf
				ok = true
			}
		}
		if !ok {
			reqOutcomes = append(reqOutcomes, RequiredCheckPreflight{
				CheckID:   rc.ID,
				Kind:      rc.Kind,
				Profile:   rc.Profile,
				Available: false,
				Reason:    "missing_verifier_profile",
			})
			issues = append(issues, ReadinessIssue{
				Code:    "missing_verifier_profile",
				Message: "required acceptance check " + rc.ID + " references unconfigured verifier profile " + rc.Profile,
			})
			allOK = false
			continue
		}
		avail := pf.Status == CheckPass
		reason := ""
		if !avail && len(pf.Issues) > 0 {
			reason = pf.Issues[0].Code
		}
		reqOutcomes = append(reqOutcomes, RequiredCheckPreflight{
			CheckID:   rc.ID,
			Kind:      rc.Kind,
			Profile:   rc.Profile,
			Available: avail,
			Reason:    reason,
		})
		if !avail {
			allOK = false
		}
	}
	return reqOutcomes, allOK, issues
}

func inspectVerifierProfile(
	name string,
	chk acp.DeliveryCheck,
	prlimitBin string,
	prlimitOK bool,
	projectRoot string,
	protected []string,
) VerifierProfilePreflight {
	isolation := chk.Isolation
	if isolation == "" {
		isolation = acp.DeliveryCheckIsolationExternal
	}
	pf := VerifierProfilePreflight{
		Profile:   name,
		Isolation: isolation,
		PrlimitOK: prlimitOK,
		Tools:     []ToolPreflightStatus{},
		Paths:     []PathPreflightStatus{},
		Issues:    []ReadinessIssue{},
	}
	if !prlimitOK {
		pf.Issues = append(pf.Issues, ReadinessIssue{
			Code:    "verifier_prlimit_unavailable",
			Message: "mandatory resource limiter (prlimit) is unavailable",
		})
	}
	useBwrap := isolation == acp.DeliveryCheckIsolationBwrap
	if useBwrap {
		_, bErr := lookupAcceptanceBwrapBin()
		bOK := bErr == nil
		pf.BwrapOK = &bOK
		if !bOK {
			pf.Issues = append(pf.Issues, ReadinessIssue{
				Code:    "verifier_bwrap_unavailable",
				Message: "bwrap sandbox executable is unavailable in trusted system PATH",
			})
		}
		if prlimitOK && !within("/usr", prlimitBin) {
			pf.PrlimitOK = false
			pf.Issues = append(pf.Issues, ReadinessIssue{
				Code:    "verifier_prlimit_outside_bwrap",
				Message: "prlimit executable is outside /usr and unavailable inside bwrap",
			})
		}
	}

	if len(chk.Command) == 0 {
		pf.Issues = append(pf.Issues, ReadinessIssue{
			Code:    "verifier_executable_unavailable",
			Message: "verifier command is empty",
		})
	} else if _, err := resolveVerifiedCheckExecutable(chk.Command[0], protected, ""); err != nil {
		pf.Issues = append(pf.Issues, ReadinessIssue{
			Code:    "verifier_executable_unavailable",
			Message: "verifier executable is missing, not executable, or inside a protected root",
		})
	} else {
		pf.ExecutableOK = true
	}

	runtimePATH := local.TrustedSystemPATH
	if useBwrap {
		runtimePATH = bwrapVerifierPATH
	}
	for _, tool := range chk.RequiredTools {
		st := checkToolInPATH(tool, runtimePATH, useBwrap)
		pf.Tools = append(pf.Tools, st)
		if !st.Available {
			pf.Issues = append(pf.Issues, ReadinessIssue{
				Code:    "verifier_tool_unavailable",
				Message: "required tool " + tool + " is unavailable in verifier " + isolation + " runtime PATH",
			})
		}
	}

	for _, relPath := range chk.RequiredPaths {
		ps := checkRequiredRepoPath(projectRoot, relPath)
		pf.Paths = append(pf.Paths, ps)
		if !ps.Available {
			pf.Issues = append(pf.Issues, ReadinessIssue{
				Code:    "verifier_dependency_path_missing",
				Message: "required project dependency path " + relPath + " is missing or inaccessible",
			})
		}
	}

	if len(pf.Issues) == 0 {
		pf.Status = CheckPass
	} else {
		pf.Status = CheckFail
	}
	return pf
}

func checkToolInPATH(tool, pathEnv string, requireBwrapMounted bool) ToolPreflightStatus {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, tool)
		info, err := os.Stat(cand)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		resolved, err := filepath.EvalSymlinks(cand)
		if err != nil {
			continue
		}
		if requireBwrapMounted && !isBwrapMountedSystemPath(resolved) {
			return ToolPreflightStatus{
				Name:      tool,
				Available: false,
				Reason:    "outside_bwrap_mounts",
			}
		}
		return ToolPreflightStatus{Name: tool, Available: true}
	}
	return ToolPreflightStatus{
		Name:      tool,
		Available: false,
		Reason:    "not_found_in_runtime_path",
	}
}

func isBwrapMountedSystemPath(resolved string) bool {
	clean := filepath.Clean(resolved)
	for _, root := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64"} {
		if clean == root || strings.HasPrefix(clean, root+"/") {
			return true
		}
	}
	return false
}

func checkRequiredRepoPath(projectRoot, relPath string) PathPreflightStatus {
	clean := filepath.Clean(relPath)
	if projectRoot == "" || filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return PathPreflightStatus{Path: relPath, Available: false, Reason: "invalid_path"}
	}
	full := filepath.Join(projectRoot, clean)
	if !within(projectRoot, full) {
		return PathPreflightStatus{Path: relPath, Available: false, Reason: "path_escapes_project"}
	}
	if _, err := os.Lstat(full); err != nil {
		return PathPreflightStatus{Path: relPath, Available: false, Reason: "not_found"}
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil || !within(projectRoot, resolved) {
		return PathPreflightStatus{Path: relPath, Available: false, Reason: "unsafe_symlink"}
	}
	return PathPreflightStatus{Path: relPath, Available: true}
}
