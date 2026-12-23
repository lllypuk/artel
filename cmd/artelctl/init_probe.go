package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/worktree"
)

var (
	probeLandlockIsolation   = acp.ProbeResearchIsolation
	probeResearchSupervision = acp.ProbeResearchSupervision
)

func probeInitResearchMode(mode acp.ResearchMode) error {
	return acp.ProbeResearchModeWith(mode, probeResearchSupervision, probeLandlockIsolation)
}

type initEnvironment struct {
	paths                    local.Paths
	installation             initInstallationInfo
	existingCfg              initExistingConfigInfo
	loadedExisting           acp.Config
	hasLoadedCfg             bool
	workspace                initWorkspaceInfo
	repoBoundaryRoots        []string
	daemon                   initDaemonInfo
	daemonProjects           []app.ProjectSummary
	currentProject           *initCurrentProjectInfo
	currentReadiness         *app.ProjectReadinessReport
	currentReadinessErr      error
	agents                   []initAgentInfo
	agentByID                map[string]initAgentInfo
	piPackageDir             string
	dependencies             initDependenciesInfo
	protectedRoots           []string
	daemonStateExclWorktrees []string
	binForbidden             []string
	launchBlocked            []string
}

func inspectInitEnvironment(ctx context.Context, opts initCLIOptions) (*initEnvironment, error) {
	paths, err := local.Resolve(opts.dataDir, opts.tokenPath)
	if err != nil {
		return nil, errors.New("local paths unavailable")
	}
	acpCfgPath := opts.acpConfigPath
	if acpCfgPath == "" {
		acpCfgPath = filepath.Join(filepath.Dir(paths.TokenFile), "acp.json")
	}
	profilesDir := opts.profilesDir
	if profilesDir == "" {
		profilesDir = filepath.Join(filepath.Dir(acpCfgPath), "profiles")
	}

	env := &initEnvironment{
		paths: paths,
	}
	env.installation = probeInstallation(opts, paths, acpCfgPath, profilesDir)
	env.existingCfg, env.loadedExisting, env.hasLoadedCfg = probeExistingConfig(acpCfgPath)

	wsProtected := make([]string, 0, 8)
	for _, p := range []string{paths.TokenFile, app.ReviewsRoot(paths.DataDir), env.installation.ACPConfigPath, env.installation.ProfilesDir} {
		if p != "" {
			wsProtected = append(wsProtected, p)
		}
	}
	if env.hasLoadedCfg {
		wsProtected = append(wsProtected, app.WorkspaceForbiddenRoots(paths, "", env.loadedExisting)...)
	}
	daemonExclWT := appendNonEmptyPaths(make([]string, 0, len(wsProtected)+1), paths.DataDir)
	daemonExclWT = append(daemonExclWT, wsProtected...)

	binForbidden := collectInitBinaryForbiddenRoots(paths, env.installation, env.loadedExisting, env.hasLoadedCfg)
	env.protectedRoots = wsProtected
	env.daemonStateExclWorktrees = daemonExclWT
	env.binForbidden = binForbidden
	env.workspace, env.repoBoundaryRoots = probeWorkspace(ctx, opts, paths, wsProtected, daemonExclWT)
	env.launchBlocked = combineNonEmptyPaths(env.repoBoundaryRoots, env.binForbidden)
	env.dependencies = probeDependencies(opts, effectiveInitArtelctlPath(env), env.launchBlocked)
	env.agents, env.agentByID, env.piPackageDir = probeAgents(opts, effectiveInitArtelctlPath(env), env.dependencies, env.launchBlocked)
	probeDaemonState(ctx, opts, env)
	return env, nil
}

func probeInstallation(opts initCLIOptions, paths local.Paths, acpCfgPath, profilesDir string) initInstallationInfo {
	artelctlPath, artelctlOK := resolveArtelBinary(opts.artelctlBin, "artelctl", true)
	if artelctlOK && strings.ContainsRune(filepath.Dir(artelctlPath), os.PathListSeparator) {
		artelctlOK = false
	}
	arteldPath, arteldOK := resolveSiblingOrPathBinary(opts.arteldBin, artelctlPath, "arteld")
	arteltuiPath, arteltuiOK := resolveSiblingOrPathBinary("", artelctlPath, "arteltui")
	_, tokenStatErr := os.Lstat(paths.TokenFile)
	return initInstallationInfo{
		ArtelctlVersion:  artelctlVersion,
		ArtelctlPath:     artelctlPath,
		ArtelctlOK:       artelctlOK,
		ArteldPath:       arteldPath,
		ArteldOK:         arteldOK,
		ArteltuiPath:     arteltuiPath,
		ArteltuiOK:       arteltuiOK,
		DataDir:          paths.DataDir,
		TokenFile:        paths.TokenFile,
		TokenFilePresent: tokenStatErr == nil,
		ACPConfigPath:    acpCfgPath,
		ProfilesDir:      profilesDir,
	}
}

func resolveArtelBinary(override, name string, preferSelf bool) (string, bool) {
	if override != "" {
		return resolveRunnablePath(override)
	}
	if preferSelf {
		if exe, err := os.Executable(); err == nil {
			if p, ok := resolveRunnablePath(exe); ok && filepath.Base(p) == name {
				return p, true
			}
		}
	}
	if found, err := exec.LookPath(name); err == nil {
		return resolveRunnablePath(found)
	}
	if preferSelf {
		if exe, err := os.Executable(); err == nil {
			return resolveRunnablePath(exe)
		}
	}
	return "", false
}

func resolveSiblingOrPathBinary(override, refBinary, name string) (string, bool) {
	if override != "" {
		return resolveRunnablePath(override)
	}
	if refBinary != "" {
		sibling := filepath.Join(filepath.Dir(refBinary), name)
		if p, ok := resolveRunnablePath(sibling); ok {
			return p, true
		}
	}
	if found, err := exec.LookPath(name); err == nil {
		return resolveRunnablePath(found)
	}
	return "", false
}

func resolveRunnablePath(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 || unix.Access(abs, unix.X_OK) != nil {
		return "", false
	}
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil && filepath.IsAbs(resolved) {
		return filepath.Clean(resolved), true
	}
	return filepath.Clean(abs), true
}

func probeExistingConfig(acpCfgPath string) (initExistingConfigInfo, acp.Config, bool) {
	out := initExistingConfigInfo{Path: acpCfgPath}
	if _, err := os.Lstat(acpCfgPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, acp.Config{}, false
		}
		out.Exists = true
		out.Issue = &initIssue{Code: "acp_config_unreadable", Message: "existing ACP config path cannot be inspected safely"}
		return out, acp.Config{}, false
	}
	out.Exists = true
	cfg, err := acp.ReadConfig(acpCfgPath)
	if err != nil {
		out.Issue = &initIssue{Code: "acp_config_invalid", Message: err.Error()}
		return out, acp.Config{}, false
	}
	summary := acp.SummarizeCatalog(cfg)
	out.Valid = true
	out.StaticProjectCount = len(cfg.Projects)
	out.Catalog = &summary
	return out, cfg, true
}

func appendNonEmptyPaths(dst []string, paths ...string) []string {
	for _, p := range paths {
		if p != "" {
			dst = append(dst, p)
		}
	}
	return dst
}

func collectInitBinaryForbiddenRoots(paths local.Paths, inst initInstallationInfo, cfg acp.Config, cfgLoaded bool) []string {
	roots := appendNonEmptyPaths(make([]string, 0, 8),
		paths.DataDir, paths.TokenFile, paths.DataDir+".worktrees", paths.DataDir+".reviews",
		inst.ACPConfigPath, inst.ProfilesDir,
	)
	if !cfgLoaded {
		return roots
	}
	for _, prof := range cfg.Profiles {
		roots = appendNonEmptyPaths(roots, prof.Home)
	}
	for _, rev := range cfg.ReviewProfiles {
		roots = appendNonEmptyPaths(roots, rev.ConfigDir, rev.Home)
	}
	for _, res := range cfg.ResearchProfiles {
		if res.Profile != nil {
			roots = appendNonEmptyPaths(roots, res.Profile.Home)
		}
	}
	for _, proj := range cfg.Projects {
		roots = appendNonEmptyPaths(roots, proj.Coordinator.Home, proj.Developer.Home)
		if proj.Review != nil {
			roots = appendNonEmptyPaths(roots, proj.Review.ConfigDir, proj.Review.Home)
		}
		if proj.Research != nil && proj.Research.Profile != nil {
			roots = appendNonEmptyPaths(roots, proj.Research.Profile.Home)
		}
	}
	return roots
}

func combineNonEmptyPaths(groups ...[]string) []string {
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	out := make([]string, 0, total)
	for _, g := range groups {
		for _, p := range g {
			if p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func probeWorkspace(ctx context.Context, opts initCLIOptions, paths local.Paths, protected, daemonExclWT []string) (initWorkspaceInfo, []string) {
	inputPath := opts.root
	if inputPath == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return initWorkspaceInfo{
				Issues: []initIssue{{Code: "cwd_unavailable", Message: "current working directory is unavailable"}},
			}, nil
		}
		inputPath = cwd
	}
	absInput, ok := resolveProjectRoot(inputPath)
	if !ok {
		return initWorkspaceInfo{
			InputPath: inputPath,
			Issues:    []initIssue{{Code: "root_unsafe_path", Message: "target directory could not be resolved cleanly"}},
		}, nil
	}

	out := initWorkspaceInfo{InputPath: absInput, Issues: []initIssue{}}
	info, err := os.Lstat(absInput)
	if err != nil || !info.IsDir() {
		out.Issues = append(out.Issues, initIssue{Code: "root_not_found", Message: "target directory does not exist or is not a directory"})
		return out, nil
	}

	inspectRoot := absInput
	gitTop, topErr := detectGitTopLevel(ctx, absInput)
	if topErr != nil {
		out.Issues = append(out.Issues, initIssue{
			Code:    "git_toplevel_mismatch",
			Message: "Git repository top-level does not contain target directory",
		})
		return out, nil
	}
	if gitTop != "" {
		inspectRoot = gitTop
	}
	mgr := worktree.Manager{
		DataDir:        paths.DataDir,
		ForbiddenRoots: protected,
	}
	insp := mgr.InspectProjectWithTrustedGit(ctx, inspectRoot)
	out.GitRoot = inspectRoot
	out.GitRepository = insp.GitRepository
	out.HeadPresent = insp.HeadCommitPresent
	out.HeadRevision = insp.HeadRevision
	out.ObjectFormat = insp.ObjectFormat
	out.RepoCommonDir = insp.RepoCommonDir
	out.WorktreeConstraintsOK = insp.WorktreeConstraintsOK
	for _, iss := range insp.Issues {
		out.Issues = append(out.Issues, initIssue{Code: iss.Code, Message: iss.Message})
	}
	if !out.GitRepository {
		out.GitRoot = ""
		return out, nil
	}

	repoRoots, rootErr := app.CollectRepositoryBoundaryRoots(ctx, out.GitRoot, "", out.RepoCommonDir)
	if rootErr != nil {
		out.WorktreeConstraintsOK = false
		appendUniqueInitIssue(&out.Issues, "repo_roots_unavailable", "project repository worktree roots could not be verified")
		repoRoots = app.RepositoryBoundaryRoots(out.GitRoot, out.RepoCommonDir)
	}
	for _, root := range daemonExclWT {
		if app.PathOverlapsAnyRoot(root, repoRoots) {
			out.WorktreeConstraintsOK = false
			appendUniqueInitIssue(&out.Issues, "workspace_path_overlap", "project repository or linked worktree overlaps a protected Artel path")
			break
		}
	}
	if paths.DataDir != "" {
		wtRoot := filepath.Clean(paths.DataDir) + ".worktrees"
		if app.PathOverlapsAnyRoot(wtRoot, app.RepositoryBoundaryRoots(out.GitRoot, out.RepoCommonDir)) {
			out.WorktreeConstraintsOK = false
			appendUniqueInitIssue(&out.Issues, "workspace_path_overlap", "project repository or Git common directory overlaps daemon worktrees root")
		}
	}
	return out, repoRoots
}

var errGitTopLevelMismatch = errors.New("git repository top-level mismatch")

func detectGitTopLevel(ctx context.Context, dir string) (string, error) {
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return "", nil
	}
	cleanDir := filepath.Clean(dir)
	if cleanDir == "" || !filepath.IsAbs(cleanDir) {
		return "", errGitTopLevelMismatch
	}
	// #nosec G204 -- Validated trusted local read-only git rev-parse invocation without shell.
	cmd := exec.CommandContext(ctx, gitBin, "-C", cleanDir, "-c", "core.hooksPath="+os.DevNull, "rev-parse", "--path-format=absolute", "--show-toplevel")
	cmd.Env = []string{
		"HOME=" + os.DevNull,
		"PATH=" + local.TrustedSystemPATH,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
	}
	raw, err := cmd.Output()
	if err != nil {
		return "", nil
	}
	top := strings.TrimSuffix(string(raw), "\n")
	if top == "" || !filepath.IsAbs(top) || strings.ContainsRune(top, 0) || filepath.Clean(top) != top {
		return "", errGitTopLevelMismatch
	}
	if err := local.CheckNoSymlinks(top); err != nil {
		return "", errGitTopLevelMismatch
	}
	resolved, err := filepath.EvalSymlinks(top)
	if err != nil || !filepath.IsAbs(resolved) || filepath.Clean(resolved) != top {
		return "", errGitTopLevelMismatch
	}
	info, err := os.Lstat(resolved)
	if err != nil || !info.IsDir() {
		return "", errGitTopLevelMismatch
	}
	if !initPathWithin(resolved, cleanDir) {
		return "", errGitTopLevelMismatch
	}
	return resolved, nil
}

func effectiveInitArtelctlPath(env *initEnvironment) string {
	if env != nil && env.hasLoadedCfg && env.loadedExisting.Artelctl != "" {
		return env.loadedExisting.Artelctl
	}
	if env != nil {
		return env.installation.ArtelctlPath
	}
	return ""
}

func probeDependencies(opts initCLIOptions, artelctlPath string, blocked []string) initDependenciesInfo {
	gitPath, gitOK := resolveTrustedGitOutsideBlocked(blocked)
	nodePath, nodeOK := resolveExecutableInPATH("node", acp.RoleLaunchPATH(artelctlPath), blocked)
	revmuxPath, revmuxOK := resolvePathBinaryOutsideBlocked(opts.revmuxBin, "revmux", blocked)
	_, envOK := resolveAbsoluteOutsideBlocked("/usr/bin/env", blocked)

	supOK := probeInitResearchMode(acp.ResearchNative) == nil
	landlockErr := probeInitResearchMode(acp.ResearchLandlock)
	landlockOK := landlockErr == nil
	landlockDetail := "Linux Landlock ABI >= 9 and seccomp-BPF available (opt-in via --isolation landlock)"
	if landlockErr != nil {
		landlockDetail = "unavailable on this host (" + sanitizeSingleLine(landlockErr.Error()) + ")"
	}

	missing := make([]string, 0, 3)
	if !gitOK {
		missing = append(missing, "git")
	}
	if !envOK {
		missing = append(missing, "/usr/bin/env")
	}
	if opts.reviewMode == string(domain.ReviewModeRevmux) && !revmuxOK {
		missing = append(missing, "revmux")
	}

	return initDependenciesInfo{
		GitInstalled:                 gitOK,
		GitPath:                      gitPath,
		NodeInstalled:                nodeOK,
		NodePath:                     nodePath,
		RevmuxInstalled:              revmuxOK,
		RevmuxPath:                   revmuxPath,
		EnvBinaryOK:                  envOK,
		LandlockSupported:            landlockOK,
		LandlockDetail:               landlockDetail,
		ResearchSupervisionSupported: supOK,
		Missing:                      missing,
	}
}

func resolveTrustedGitOutsideBlocked(blocked []string) (string, bool) {
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return "", false
	}
	return resolveAbsoluteOutsideBlocked(gitBin, blocked)
}

func resolvePathBinaryOutsideBlocked(override, name string, blocked []string) (string, bool) {
	raw := override
	if raw == "" {
		found, err := exec.LookPath(name)
		if err != nil {
			return "", false
		}
		raw = found
	}
	abs, err := filepath.Abs(raw)
	if err != nil || app.PathOverlapsAnyRoot(abs, blocked) {
		return "", false
	}
	resolved, ok := resolveRunnablePath(abs)
	if !ok || app.PathOverlapsAnyRoot(resolved, blocked) {
		return "", false
	}
	return resolved, true
}

func resolveAbsoluteOutsideBlocked(raw string, blocked []string) (string, bool) {
	if raw == "" || !filepath.IsAbs(raw) || filepath.Clean(raw) != raw {
		return "", false
	}
	if app.PathOverlapsAnyRoot(raw, blocked) {
		return "", false
	}
	resolved, ok := resolveRunnablePath(raw)
	if !ok || app.PathOverlapsAnyRoot(resolved, blocked) {
		return "", false
	}
	return resolved, true
}

func resolveExecutableInPATH(name, pathList string, blocked []string) (string, bool) {
	for dir := range strings.SplitSeq(pathList, string(os.PathListSeparator)) {
		if dir == "" || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || app.PathOverlapsAnyRoot(dir, blocked) {
			return "", false
		}
		cand := filepath.Join(dir, name)
		if _, err := os.Lstat(cand); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
				continue
			}
			return "", false
		}
		if app.PathOverlapsAnyRoot(cand, blocked) {
			return "", false
		}
		resolved, ok := resolveRunnablePath(cand)
		if !ok {
			if info, statErr := os.Stat(cand); statErr == nil && (info.IsDir() || (info.Mode().IsRegular() && info.Mode().Perm()&0o111 == 0)) {
				continue
			}
			return "", false
		}
		if app.PathOverlapsAnyRoot(resolved, blocked) {
			return "", false
		}
		return resolved, true
	}
	return "", false
}

func validateInitResearchLaunch(mode acp.ResearchMode, command []string, env *initEnvironment, extraDenied ...string) error {
	if env == nil || len(command) == 0 {
		return errors.New("research command unavailable")
	}
	worktreesRoot := ""
	if env.paths.DataDir != "" {
		worktreesRoot = filepath.Clean(env.paths.DataDir) + ".worktrees"
	}
	denied := make([]string, 0, len(env.binForbidden)+len(extraDenied))
	denied = append(denied, env.binForbidden...)
	denied = append(denied, extraDenied...)
	_, err := acp.ValidateResearchLaunch(command, acp.ResearchLaunchOptions{
		Mode:                 mode,
		ProjectRoot:          env.workspace.GitRoot,
		RepoCommonDir:        env.workspace.RepoCommonDir,
		ManagedWorktreesRoot: worktreesRoot,
		DeniedPaths:          denied,
		BlockedLaunchPaths:   env.launchBlocked,
	})
	return err
}

func verifyInitRoleLaunch(cmd []string, artelctlPath string, blocked []string) (bool, *acp.LaunchError) {
	_, err := acp.VerifyRoleLaunchWithBlockedPaths(cmd, artelctlPath, blocked...)
	if err == nil {
		return true, nil
	}
	var lerr *acp.LaunchError
	if errors.As(err, &lerr) && lerr.Code != "" && lerr.Message != "" {
		return false, lerr
	}
	return false, &acp.LaunchError{Code: "executable_not_executable", Message: sanitizeSingleLine(err.Error())}
}

func appendInitLaunchFailure(lerr *acp.LaunchError, label string, deps initDependenciesInfo, missing, notes *[]string) {
	if lerr == nil {
		return
	}
	switch lerr.Code {
	case "launch_interpreter_not_found", "launch_interpreter_not_executable", "launch_interpreter_not_regular":
		if !deps.NodeInstalled && (label == "codex" || label == "codex-acp" || label == "claude-agent-acp" || label == "openma-pi-acp") {
			appendUniqueString(missing, "node")
		} else {
			appendUniqueString(missing, lerr.Code)
		}
	default:
		appendUniqueString(missing, lerr.Code)
	}
	*notes = append(*notes, label+": "+lerr.Message)
}

func probeAgents(opts initCLIOptions, artelctlPath string, deps initDependenciesInfo, blocked []string) ([]initAgentInfo, map[string]initAgentInfo, string) {
	codex := probeCodexAgent(opts, artelctlPath, deps, blocked)
	claude := probeClaudeAgent(opts, artelctlPath, deps, blocked)
	agy := probeAgyAgent(opts, artelctlPath, deps, blocked)
	pi, piPkgDir := probePiAgent(opts, artelctlPath, deps, blocked)

	list := []initAgentInfo{codex, claude, agy, pi}
	byID := make(map[string]initAgentInfo, len(list))
	for _, a := range list {
		byID[a.ID] = a
	}
	return list, byID, piPkgDir
}

func probeCodexAgent(opts initCLIOptions, artelctlPath string, deps initDependenciesInfo, blocked []string) initAgentInfo {
	cliPath, cliOK := resolvePathBinaryOutsideBlocked(opts.codexBin, "codex", blocked)
	adapterPath, adapterOK := resolvePathBinaryOutsideBlocked(opts.codexACPBin, "codex-acp", blocked)
	missing := make([]string, 0, 3)
	notes := make([]string, 0, 2)
	if !cliOK {
		missing = append(missing, "codex")
	}
	if !adapterOK {
		missing = append(missing, "codex-acp")
	}
	if !deps.EnvBinaryOK {
		missing = append(missing, "/usr/bin/env")
	}
	if cliOK && !adapterOK {
		notes = append(notes, "codex CLI found without codex-acp; install codex-acp separately for ACP execution")
	}
	launchOK := false
	if cliOK && adapterOK && deps.EnvBinaryOK {
		var lerr *acp.LaunchError
		launchOK, lerr = verifyInitRoleLaunch([]string{"/usr/bin/env", "CODEX_PATH=" + cliPath, adapterPath}, artelctlPath, blocked)
		if !launchOK {
			appendInitLaunchFailure(lerr, "codex-acp", deps, &missing, &notes)
		}
	}
	return initAgentInfo{
		ID:                     "codex",
		DisplayName:            "Codex",
		CLIBinary:              "codex",
		CLIInstalled:           cliOK,
		CLIPath:                cliPath,
		AdapterBinary:          "codex-acp",
		AdapterInstalled:       adapterOK,
		AdapterPath:            adapterPath,
		ACPReady:               cliOK && adapterOK && deps.EnvBinaryOK && launchOK,
		NativeSandboxSupported: true,
		NativeSandboxNote:      "supports native Codex workspace sandbox and read-only native research policy (.codex/config.toml)",
		MissingDependencies:    missing,
		Notes:                  notes,
	}
}

func probeClaudeAgent(opts initCLIOptions, artelctlPath string, deps initDependenciesInfo, blocked []string) initAgentInfo {
	cliPath, cliOK := resolvePathBinaryOutsideBlocked(opts.claudeBin, "claude", blocked)
	adapterPath, adapterOK := resolvePathBinaryOutsideBlocked(opts.claudeACPBin, "claude-agent-acp", blocked)
	missing := make([]string, 0, 2)
	notes := make([]string, 0, 2)
	if !adapterOK {
		missing = append(missing, "claude-agent-acp")
	}
	if cliOK && !adapterOK {
		notes = append(notes, "plain claude CLI does not speak ACP; install @agentclientprotocol/claude-agent-acp separately")
	}
	launchOK := false
	if adapterOK {
		var lerr *acp.LaunchError
		launchOK, lerr = verifyInitRoleLaunch([]string{adapterPath}, artelctlPath, blocked)
		if !launchOK {
			appendInitLaunchFailure(lerr, "claude-agent-acp", deps, &missing, &notes)
		}
	}
	return initAgentInfo{
		ID:                     "claude",
		DisplayName:            "Claude Code",
		CLIBinary:              "claude",
		CLIInstalled:           cliOK,
		CLIPath:                cliPath,
		AdapterBinary:          "claude-agent-acp",
		AdapterInstalled:       adapterOK,
		AdapterPath:            adapterPath,
		ACPReady:               adapterOK && launchOK,
		NativeSandboxSupported: false,
		NativeSandboxNote:      "uses adapter-managed permissions under dedicated private HOME (no Artel CLI sandbox flag)",
		MissingDependencies:    missing,
		Notes:                  notes,
	}
}

func probeAgyAgent(opts initCLIOptions, artelctlPath string, deps initDependenciesInfo, blocked []string) initAgentInfo {
	binPath, binOK := resolvePathBinaryOutsideBlocked(opts.agyBin, "agy", blocked)
	missing := make([]string, 0, 2)
	notes := make([]string, 0, 1)
	if !binOK {
		missing = append(missing, "agy")
	}
	launchOK := false
	if binOK {
		cmd := []string{binPath, "acp", "--sandbox", "--disable-telemetry", "--include-default-customizations=false"}
		var lerr *acp.LaunchError
		launchOK, lerr = verifyInitRoleLaunch(cmd, artelctlPath, blocked)
		if !launchOK {
			appendInitLaunchFailure(lerr, "agy", deps, &missing, &notes)
		}
	}
	return initAgentInfo{
		ID:                     "agy",
		DisplayName:            "agy",
		CLIBinary:              "agy",
		CLIInstalled:           binOK,
		CLIPath:                binPath,
		AdapterBinary:          "agy",
		AdapterInstalled:       binOK,
		AdapterPath:            binPath,
		ACPReady:               binOK && launchOK,
		NativeSandboxSupported: true,
		NativeSandboxNote:      "native --sandbox enabled by default with --disable-telemetry and --include-default-customizations=false",
		MissingDependencies:    missing,
		Notes:                  notes,
	}
}

func probePiAgent(opts initCLIOptions, artelctlPath string, deps initDependenciesInfo, blocked []string) (initAgentInfo, string) {
	cliPath, cliOK := resolvePathBinaryOutsideBlocked(opts.piBin, "pi", blocked)
	adapterPath, adapterOK := resolvePathBinaryOutsideBlocked(opts.piACPBin, "openma-pi-acp", blocked)
	pkgDir := resolvePiPackageDir(opts.piPackageDir, adapterPath, blocked)
	missing := make([]string, 0, 2)
	notes := make([]string, 0, 2)
	if !adapterOK {
		missing = append(missing, "openma-pi-acp")
	}
	if cliOK && !adapterOK {
		notes = append(notes, "plain pi CLI supports opt-in manual observer/delivery only; install @openma/pi-acp for ACP execution")
	}
	launchOK := false
	if adapterOK {
		cmd := []string{adapterPath}
		if pkgDir != "" {
			cmd = append(cmd, "--pi-package-dir", pkgDir)
		}
		cmd = append(cmd, "--no-delegation")
		var lerr *acp.LaunchError
		launchOK, lerr = verifyInitRoleLaunch(cmd, artelctlPath, blocked)
		if !launchOK {
			appendInitLaunchFailure(lerr, "openma-pi-acp", deps, &missing, &notes)
		}
	}
	return initAgentInfo{
		ID:                     "pi",
		DisplayName:            "Pi",
		CLIBinary:              "pi",
		CLIInstalled:           cliOK,
		CLIPath:                cliPath,
		AdapterBinary:          "openma-pi-acp",
		AdapterInstalled:       adapterOK,
		AdapterPath:            adapterPath,
		ACPReady:               adapterOK && launchOK,
		NativeSandboxSupported: false,
		NativeSandboxNote:      "no built-in agent sandbox flag; runs in isolated private HOME (opt-in Landlock available for research)",
		MissingDependencies:    missing,
		Notes:                  notes,
	}, pkgDir
}

func resolvePiPackageDir(explicit, adapterPath string, blocked []string) string {
	checkDir := func(cand string) string {
		if cand == "" || app.PathOverlapsAnyRoot(cand, blocked) {
			return ""
		}
		info, err := os.Stat(cand)
		if err != nil || !info.IsDir() {
			return ""
		}
		resolved := filepath.Clean(cand)
		if evalPath, evalErr := filepath.EvalSymlinks(cand); evalErr == nil && filepath.IsAbs(evalPath) {
			resolved = filepath.Clean(evalPath)
		}
		if app.PathOverlapsAnyRoot(resolved, blocked) {
			return ""
		}
		return resolved
	}
	if explicit != "" {
		return checkDir(explicit)
	}
	if adapterPath == "" {
		return ""
	}
	// npm --prefix <dir> places openma-pi-acp in <dir>/node_modules/.bin/ or <dir>/node_modules/@openma/pi-acp/...
	for _, rel := range []string{
		filepath.Join("..", "@earendil-works", "pi-coding-agent"),
		filepath.Join("..", "..", "@earendil-works", "pi-coding-agent"),
		filepath.Join("..", "..", "..", "@earendil-works", "pi-coding-agent"),
	} {
		cand := filepath.Clean(filepath.Join(filepath.Dir(adapterPath), rel))
		if resolved := checkDir(cand); resolved != "" {
			return resolved
		}
	}
	return ""
}

func probeDaemonState(ctx context.Context, opts initCLIOptions, env *initEnvironment) {
	conn, err := discoverDaemon(opts.endpoint)
	if err != nil {
		if opts.endpoint == "" && errors.Is(err, local.ErrDaemonDiscoveryNotFound) {
			env.daemon = initDaemonInfo{State: "not_running"}
			return
		}
		env.daemon = initDaemonInfo{
			State: "discovery_error",
			Issue: &initIssue{Code: "daemon_discovery_failed", Message: err.Error()},
		}
		return
	}

	healthStatus, healthErr := probeDaemonHealth(ctx, conn)
	if healthErr != nil {
		if isConnectionRefused(healthErr) {
			env.daemon = initDaemonInfo{
				State:          "not_running",
				Endpoint:       conn.Endpoint(),
				StaleDiscovery: true,
			}
			return
		}
		env.daemon = initDaemonInfo{
			State:    "discovery_error",
			Endpoint: conn.Endpoint(),
			Issue:    &initIssue{Code: "daemon_verification_failed", Message: "discovered daemon failed verified TLS health check; do not send credentials"},
		}
		return
	}
	if !healthStatus {
		env.daemon = initDaemonInfo{
			State:    "discovery_error",
			Endpoint: conn.Endpoint(),
			Issue:    &initIssue{Code: "daemon_unhealthy", Message: "discovered daemon returned an invalid /healthz response"},
		}
		return
	}

	env.daemon = initDaemonInfo{
		State:    "running",
		Endpoint: conn.Endpoint(),
	}
	probeRunningDaemonDetails(ctx, opts, env)
}

func probeDaemonHealth(ctx context.Context, conn local.DaemonConnection) (bool, error) {
	healthCtx, cancel := context.WithTimeout(ctx, initHealthzTimeout)
	defer cancel()
	client := conn.HTTPClient(initHealthzTimeout)
	defer client.CloseIdleConnections()
	// #nosec G704 -- Endpoint is verified loopback HTTPS from trusted discovery.
	req, err := http.NewRequestWithContext(healthCtx, http.MethodGet, conn.Endpoint()+"/healthz", nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return false, err
	}
	return validResponse("status", body), nil
}

func isConnectionRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && errors.Is(opErr.Err, syscall.ECONNREFUSED) {
		return true
	}
	return strings.Contains(err.Error(), "connection refused")
}

func probeRunningDaemonDetails(ctx context.Context, opts initCLIOptions, env *initEnvironment) {
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		env.daemon.Issue = &initIssue{Code: "owner_credential_unavailable", Message: err.Error()}
		return
	}

	var catalog app.ACPProfileCatalogResponse
	if _, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/acp/profiles", "", projectDefaultClientTimeout, nil, &catalog); err != nil {
		env.daemon.Issue = &initIssue{Code: "daemon_profiles_unavailable", Message: formatProjectError(err, "", false)}
		return
	}
	if !validACPProfileCatalog(catalog) {
		env.daemon.Issue = &initIssue{Code: "invalid_daemon_response", Message: "invalid /v1/acp/profiles response"}
		return
	}
	env.daemon.OwnerAuthOK = true
	env.daemon.ACPConfigLoaded = catalog.ACPConfigLoaded
	env.daemon.Catalog = &catalog

	var list projectListResponse
	if _, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects", "", projectDefaultClientTimeout, nil, &list); err != nil {
		env.daemon.Issue = &initIssue{Code: "daemon_projects_unavailable", Message: formatProjectError(err, "", false)}
		return
	}
	if !validProjectList(list) {
		env.daemon.Issue = &initIssue{Code: "invalid_daemon_response", Message: "invalid /v1/projects response"}
		return
	}
	env.daemonProjects = list.Items

	matched := findMatchingDaemonProject(opts, env.workspace, list.Items)
	if matched == nil {
		return
	}
	if opts.projectID != "" && !opts.hasRoot && matched.RootPath != "" && env.workspace.GitRoot != matched.RootPath {
		reprobeOpts := opts
		reprobeOpts.root = matched.RootPath
		env.workspace, env.repoBoundaryRoots = probeWorkspace(ctx, reprobeOpts, env.paths, env.protectedRoots, env.daemonStateExclWorktrees)
		env.launchBlocked = combineNonEmptyPaths(env.repoBoundaryRoots, env.binForbidden)
	}

	var report app.ProjectReadinessReport
	_, err = doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects/"+matched.ID+"/readiness", "", projectReadinessClientTimeout, nil, &report)
	if err != nil {
		env.currentReadinessErr = errors.New("failed to inspect current project readiness: " + formatProjectError(err, "", true))
		env.currentProject = &initCurrentProjectInfo{
			Project:       *matched,
			Attached:      false,
			BindingSource: app.BindingSourceNone,
		}
		return
	}
	if !validProjectReadinessReport(matched.ID, report) {
		env.currentReadinessErr = errors.New("invalid readiness response for registered project")
		env.currentProject = &initCurrentProjectInfo{
			Project:       *matched,
			Attached:      false,
			BindingSource: app.BindingSourceNone,
		}
		return
	}

	env.currentReadiness = &report
	src := report.Configured.BindingSource
	if src == "" {
		if report.Configured.ACPProjectConfigured {
			src = app.BindingSourceStatic
		} else {
			src = app.BindingSourceNone
		}
	}
	cfgCopy := report.Configured
	env.currentProject = &initCurrentProjectInfo{
		Project:       *matched,
		Attached:      report.Configured.ACPProjectConfigured || src == app.BindingSourceDurableInvalid,
		BindingSource: src,
		Configured:    &cfgCopy,
	}
}

func findMatchingDaemonProject(opts initCLIOptions, ws initWorkspaceInfo, items []app.ProjectSummary) *app.ProjectSummary {
	if opts.projectID != "" {
		for i := range items {
			if items[i].ID == opts.projectID {
				p := items[i]
				return &p
			}
		}
		return nil
	}
	if ws.GitRoot == "" {
		return nil
	}
	for i := range items {
		if !items[i].Archived && items[i].RootPath == ws.GitRoot {
			p := items[i]
			return &p
		}
	}
	return nil
}

func initPathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func sanitizeSingleLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func appendUniqueInitIssue(dst *[]initIssue, code, message string) {
	for _, existing := range *dst {
		if existing.Code == code {
			return
		}
	}
	*dst = append(*dst, initIssue{Code: code, Message: message})
}

func appendUniqueString(dst *[]string, val string) {
	if val == "" || slices.Contains(*dst, val) {
		return
	}
	*dst = append(*dst, val)
}
