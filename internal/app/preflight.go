package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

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
	Role                 string                `json:"role"`
	Status               CheckStatus           `json:"status"`
	SandboxIsolated      bool                  `json:"sandbox_isolated"`
	ArtelTransport       string                `json:"artel_transport,omitempty"`
	ArtelTransportSource string                `json:"artel_transport_source,omitempty"`
	ArtelTransportCheck  string                `json:"artel_transport_check,omitempty"`
	Tools                []ToolPreflightStatus `json:"tools"`
	Issues               []ReadinessIssue      `json:"issues"`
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
	Status              CheckStatus                `json:"status"`
	Required            bool                       `json:"required"`
	Configured          bool                       `json:"configured"`
	CheckedHeadRevision string                     `json:"checked_head_revision,omitempty"`
	PrlimitOK           *bool                      `json:"prlimit_ok,omitempty"`
	Profiles            []VerifierProfilePreflight `json:"profiles"`
	Issues              []ReadinessIssue           `json:"issues"`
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

	headRev := ""
	if readinessRep.Checks.Workspace.HeadRevision != nil {
		headRev = *readinessRep.Checks.Workspace.HeadRevision
	}
	wsInspect := r.manager.InspectProject(ctx, p.RootPath)
	execRoles := buildExecutorPreflight(snap, hasACPProj, acpProj, readinessRep.Checks.ACP)
	verifierCheck, requiredOutcomes := r.buildVerifierPreflight(
		ctx, snap, p.RootPath, wsInspect.RepoCommonDir, headRev, hasACPProj, acpProj, reqChecks, checkProfiles,
	)

	execOK := readinessRep.Checks.Project.Status == CheckPass &&
		readinessRep.Checks.Workspace.Status == CheckPass &&
		readinessRep.Checks.ACP.Status == CheckPass
	for _, er := range execRoles {
		if er.Status == CheckFail {
			execOK = false
		}
	}
	verifierOK := (!verifierCheck.Required && !verifierCheck.Configured) || verifierCheck.Status == CheckPass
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
		if hasACPProj && name == "coordinator" && !proj.HasCoordinator() {
			return ExecutorRolePreflight{
				Role:   name,
				Status: CheckNotRequired,
				Tools:  []ToolPreflightStatus{},
				Issues: []ReadinessIssue{},
			}
		}
		out := ExecutorRolePreflight{
			Role:                 name,
			Status:               base.Status,
			SandboxIsolated:      hasACPProj && acp.ProfileUsesSandbox(prof.Command),
			ArtelTransport:       base.ArtelTransport,
			ArtelTransportSource: base.ArtelTransportSource,
			ArtelTransportCheck:  base.ArtelTransportCheck,
			Tools:                []ToolPreflightStatus{},
			Issues:               append([]ReadinessIssue{}, base.Issues...),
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

type headTreeSnapshotIndex struct {
	headRev      string
	available    bool
	regularFiles map[string]struct{}
	dirs         map[string]struct{}
	symlinks     map[string]string
	errReason    string
}

func loadHeadTreeSnapshotIndex(ctx context.Context, projectRoot, headRev string) headTreeSnapshotIndex {
	if projectRoot == "" || headRev == "" {
		return headTreeSnapshotIndex{errReason: "head_revision_unavailable"}
	}
	gitBin, err := resolveTrustedGitBinary()
	if err != nil {
		return headTreeSnapshotIndex{headRev: headRev, errReason: "git_unavailable"}
	}
	entries, err := listRawGitTreeEntries(ctx, gitBin, projectRoot, headRev)
	if err != nil {
		return headTreeSnapshotIndex{headRev: headRev, errReason: "git_tree_unreadable"}
	}
	regularFiles, dirs, err := validateTreeEntryPaths("/snapshot", entries)
	if err != nil {
		return headTreeSnapshotIndex{headRev: headRev, errReason: "invalid_git_tree"}
	}
	var symlinkEntries []gitTreeEntry
	for _, e := range entries {
		if e.mode == "120000" {
			symlinkEntries = append(symlinkEntries, e)
		}
	}
	symlinks, err := readRawGitSymlinkTargets(ctx, gitBin, projectRoot, symlinkEntries)
	if err != nil {
		return headTreeSnapshotIndex{headRev: headRev, errReason: "invalid_git_tree"}
	}
	if err := validateSnapshotSymlinkGraph(symlinks, regularFiles, dirs); err != nil {
		return headTreeSnapshotIndex{headRev: headRev, errReason: "unsafe_symlink_in_head"}
	}
	if err := verifyRawGitSnapshotBlobs(ctx, gitBin, projectRoot, entries); err != nil {
		return headTreeSnapshotIndex{headRev: headRev, errReason: err.Error()}
	}
	return headTreeSnapshotIndex{
		headRev:      headRev,
		available:    true,
		regularFiles: regularFiles,
		dirs:         dirs,
		symlinks:     symlinks,
	}
}

const (
	maxSymlinkTargetBytes      = 4096
	maxSymlinkTotalStreamBytes = 1 << 20 // 1 MiB total symlink target stream budget
)

func readRawGitSymlinkTargets(ctx context.Context, gitBin, repoDir string, symlinkEntries []gitTreeEntry) (map[string]string, error) {
	symlinks := make(map[string]string, len(symlinkEntries))
	if len(symlinkEntries) == 0 {
		return symlinks, nil
	}
	uniqueOIDs := make([]string, 0, len(symlinkEntries))
	seenOID := make(map[string]struct{}, len(symlinkEntries))
	for _, e := range symlinkEntries {
		if _, ok := seenOID[e.oid]; ok {
			continue
		}
		seenOID[e.oid] = struct{}{}
		uniqueOIDs = append(uniqueOIDs, e.oid)
	}
	oidTargets, err := streamGitSymlinkBlobTargets(ctx, gitBin, repoDir, uniqueOIDs)
	if err != nil {
		return nil, err
	}
	for _, e := range symlinkEntries {
		_, cleanRel, skip, vErr := validateSnapshotPath("/snapshot", e.path)
		if vErr != nil || skip {
			return nil, errors.New("invalid symlink path")
		}
		target, ok := oidTargets[e.oid]
		if !ok {
			return nil, errors.New("missing symlink target blob")
		}
		symlinks[filepath.ToSlash(cleanRel)] = target
	}
	return symlinks, nil
}

func streamGitSymlinkBlobTargets(ctx context.Context, gitBin, repoDir string, uniqueOIDs []string) (map[string]string, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var inBuf bytes.Buffer
	for _, oid := range uniqueOIDs {
		inBuf.WriteString(oid)
		inBuf.WriteByte('\n')
	}
	// #nosec G204 -- trusted absolute git binary streaming raw symlink blob targets with GIT_NO_LAZY_FETCH=1
	cmd := exec.CommandContext(streamCtx, gitBin, "--no-replace-objects", "-C", repoDir, "cat-file", "--batch")
	cmd.Env = safeGitEnv()
	cmd.Stdin = &inBuf
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	targets, readErr := parseGitSymlinkBatchStream(bufio.NewReader(stdout), uniqueOIDs)
	if readErr != nil {
		cancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return nil, readErr
	}
	if err := cmd.Wait(); err != nil {
		return nil, err
	}
	return targets, nil
}

func parseGitSymlinkBatchStream(br *bufio.Reader, uniqueOIDs []string) (map[string]string, error) {
	targets := make(map[string]string, len(uniqueOIDs))
	var totalBytes int64
	for _, oid := range uniqueOIDs {
		headerLine, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		parts := strings.Fields(strings.TrimSpace(headerLine))
		if len(parts) != 3 || parts[0] != oid || parts[1] != "blob" {
			return nil, errors.New("unexpected cat-file batch header")
		}
		size, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || size < 0 || size > maxSymlinkTargetBytes {
			return nil, errors.New("invalid symlink target size")
		}
		totalBytes += size
		if totalBytes > maxSymlinkTotalStreamBytes {
			return nil, errors.New("symlink target stream exceeded budget")
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		if _, err := br.ReadByte(); err != nil { // trailing LF
			return nil, err
		}
		target := string(buf)
		if strings.ContainsRune(target, 0) || filepath.IsAbs(target) || strings.HasPrefix(target, "/") {
			return nil, errors.New("unsafe symlink target")
		}
		targets[oid] = target
	}
	return targets, nil
}

// verifyRawGitSnapshotBlobs streams `git cat-file --batch-check` metadata (with
// GIT_NO_LAZY_FETCH=1 and zero blob body reads) to prove EVERY exported blob in
// HEAD (regular files AND symlinks) exists locally and that the combined
// exported snapshot size matches readBatchBlobsIntoDir's acceptanceSnapshotMaxBytes
// (128 MiB) budget.
func verifyRawGitSnapshotBlobs(ctx context.Context, gitBin, repoDir string, entries []gitTreeEntry) error {
	oidCounts := make(map[string]int64)
	uniqueOIDs := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.mode != "100644" && e.mode != "100755" && e.mode != "120000" {
			continue
		}
		if oidCounts[e.oid] == 0 {
			uniqueOIDs = append(uniqueOIDs, e.oid)
		}
		oidCounts[e.oid]++
	}
	if len(uniqueOIDs) == 0 {
		return nil
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var inBuf bytes.Buffer
	for _, oid := range uniqueOIDs {
		inBuf.WriteString(oid)
		inBuf.WriteByte('\n')
	}
	// #nosec G204 -- trusted absolute git binary checking local blob metadata only
	cmd := exec.CommandContext(streamCtx, gitBin, "--no-replace-objects", "-C", repoDir, "cat-file", "--batch-check=%(objecttype) %(objectsize)")
	cmd.Env = safeGitEnv()
	cmd.Stdin = &inBuf
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return errors.New("snapshot_blob_unavailable")
	}
	if err := cmd.Start(); err != nil {
		return errors.New("snapshot_blob_unavailable")
	}
	checkErr := parseGitSnapshotBlobMetaStream(bufio.NewReader(stdout), uniqueOIDs, oidCounts)
	if checkErr != nil {
		cancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return checkErr
	}
	if err := cmd.Wait(); err != nil {
		return errors.New("snapshot_blob_unavailable")
	}
	return nil
}

func parseGitSnapshotBlobMetaStream(br *bufio.Reader, uniqueOIDs []string, oidCounts map[string]int64) error {
	var totalBytes int64
	for _, oid := range uniqueOIDs {
		line, err := br.ReadString('\n')
		if err != nil {
			return errors.New("snapshot_blob_unavailable")
		}
		parts := strings.Fields(strings.TrimSpace(line))
		if len(parts) != 2 || parts[0] != "blob" {
			return errors.New("snapshot_blob_unavailable")
		}
		size, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || size < 0 {
			return errors.New("snapshot_blob_unavailable")
		}
		count := oidCounts[oid]
		if size > acceptanceSnapshotMaxBytes || count > 0 && size > (acceptanceSnapshotMaxBytes-totalBytes)/count {
			return errors.New("snapshot_size_exceeded")
		}
		totalBytes += size * count
	}
	return nil
}

func (r *ProjectReadiness) buildVerifierPreflight(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectRoot, repoCommonDir, headRev string,
	hasACPProj bool,
	proj acp.Project,
	reqChecks []domain.AcceptanceCheckSpec,
	filterProfiles []string,
) (VerifierReadinessCheck, []RequiredCheckPreflight) {
	required := len(reqChecks) > 0 || len(filterProfiles) > 0
	out := VerifierReadinessCheck{
		Required:            required,
		Configured:          hasACPProj && proj.DeliveryChecks != nil && len(proj.DeliveryChecks.Checks) > 0,
		CheckedHeadRevision: headRev,
		Profiles:            []VerifierProfilePreflight{},
		Issues:              []ReadinessIssue{},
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

	protected, repoRootErr := r.preflightProtectedPaths(ctx, snap, projectRoot, repoCommonDir)
	if repoRootErr != nil {
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "verifier_repo_roots_unverified",
			Message: "project repository boundary roots could not be verified for verifier isolation",
		})
	}
	// Always validate the committed HEAD tree snapshot whenever a verifier is
	// configured: runtime export rejects gitlinks, unsafe/dangling symlinks,
	// and unreadable trees regardless of whether required_paths is declared.
	idx := loadHeadTreeSnapshotIndex(ctx, projectRoot, headRev)
	headTree := &idx
	if !headTree.available {
		reason := headTree.errReason
		if reason == "" {
			reason = "head_snapshot_invalid"
		}
		out.Issues = append(out.Issues, ReadinessIssue{
			Code:    "verifier_head_snapshot_invalid",
			Message: "committed HEAD snapshot cannot be exported safely for verifier execution (" + reason + ")",
		})
	}

	names := collectVerifierProfileNames(proj.DeliveryChecks.Checks, filterProfiles)
	profileReady, profiles, allPass := inspectVerifierProfiles(names, proj.DeliveryChecks.Checks, prlimitBin, prlimitOK, repoCommonDir, protected, headTree)
	out.Profiles = profiles
	if !prlimitOK || repoRootErr != nil {
		allPass = false
	}

	reqOutcomes, reqOK, reqIssues := evaluateRequiredCheckPreflights(reqChecks, proj.DeliveryChecks.Checks, profileReady, prlimitBin, prlimitOK, repoCommonDir, protected, headTree)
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

func (r *ProjectReadiness) preflightProtectedPaths(ctx context.Context, snap *ACPRuntimeSnapshot, projectRoot, repoCommonDir string) ([]string, error) {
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
	if projectRoot != "" {
		roots, err := collectRepositoryBoundaryRoots(ctx, projectRoot, "", repoCommonDir)
		if err != nil {
			protected = append(protected, repositoryBoundaryRoots(projectRoot, repoCommonDir)...)
			return protected, err
		}
		protected = append(protected, roots...)
	}
	return protected, nil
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
	repoCommonDir string,
	protected []string,
	headTree *headTreeSnapshotIndex,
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
		pf := inspectVerifierProfile(name, chk, prlimitBin, prlimitOK, repoCommonDir, protected, headTree)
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
	repoCommonDir string,
	protected []string,
	headTree *headTreeSnapshotIndex,
) ([]RequiredCheckPreflight, bool, []ReadinessIssue) {
	reqOutcomes := make([]RequiredCheckPreflight, 0, len(reqChecks))
	var issues []ReadinessIssue
	allOK := true
	for _, rc := range reqChecks {
		pf, ok := profileReady[rc.Profile]
		if !ok {
			if chk, exists := checks[rc.Profile]; exists {
				pf = inspectVerifierProfile(rc.Profile, chk, prlimitBin, prlimitOK, repoCommonDir, protected, headTree)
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
	repoCommonDir string,
	protected []string,
	headTree *headTreeSnapshotIndex,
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
	if headTree == nil || !headTree.available {
		pf.Issues = append(pf.Issues, ReadinessIssue{
			Code:    "verifier_head_snapshot_invalid",
			Message: "committed HEAD snapshot is not safely exportable for verifier execution",
		})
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
	} else if _, err := resolveVerifiedCheckExecutable(chk.Command[0], protected, repoCommonDir); err != nil {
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
		ps := checkRequiredCommittedPath(headTree, relPath)
		pf.Paths = append(pf.Paths, ps)
		if !ps.Available {
			pf.Issues = append(pf.Issues, ReadinessIssue{
				Code:    "verifier_dependency_path_missing",
				Message: "required committed project dependency path " + relPath + " is missing from pinned HEAD",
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
		if unix.Faccessat(unix.AT_FDCWD, resolved, unix.X_OK, unix.AT_EACCESS) != nil {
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

func checkRequiredCommittedPath(headTree *headTreeSnapshotIndex, relPath string) PathPreflightStatus {
	clean := filepath.Clean(relPath)
	if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return PathPreflightStatus{Path: relPath, Available: false, Reason: "invalid_path"}
	}
	if headTree == nil || !headTree.available {
		reason := "head_revision_unavailable"
		if headTree != nil && headTree.errReason != "" {
			reason = headTree.errReason
		}
		return PathPreflightStatus{Path: relPath, Available: false, Reason: reason}
	}
	finalPath, reason := resolveHeadTreePath(headTree, filepath.ToSlash(clean))
	if reason != "" {
		return PathPreflightStatus{Path: relPath, Available: false, Reason: reason}
	}
	if _, ok := headTree.regularFiles[finalPath]; ok {
		return PathPreflightStatus{Path: relPath, Available: true}
	}
	if _, ok := headTree.dirs[finalPath]; ok {
		return PathPreflightStatus{Path: relPath, Available: true}
	}
	return PathPreflightStatus{Path: relPath, Available: false, Reason: "not_committed_in_head"}
}

func resolveHeadTreePath(headTree *headTreeSnapshotIndex, slashPath string) (string, string) {
	// Resolve component-by-component through validated committed symlinks so
	// paths through valid in-tree directory symlinks resolve accurately and
	// dangling/escaping links fail closed.
	pending := strings.Split(slashPath, "/")
	var resolved []string
	expansions := 0
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(resolved) == 0 {
				return "", "unsafe_symlink"
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		resolved = append(resolved, comp)
		cur := strings.Join(resolved, "/")
		if target, isLink := headTree.symlinks[cur]; isLink {
			expansions++
			nextParts := strings.Split(target, "/")
			if expansions > acceptanceSymlinkMaxExpansions || len(nextParts)+len(pending) > acceptanceSymlinkMaxPending {
				return "", "unsafe_symlink"
			}
			resolved = resolved[:len(resolved)-1]
			pending = append(nextParts, pending...)
			continue
		}
		if len(pending) > 0 {
			if _, isDir := headTree.dirs[cur]; !isDir {
				return "", "not_committed_in_head"
			}
		}
	}
	return strings.Join(resolved, "/"), ""
}
