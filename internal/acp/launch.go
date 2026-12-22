package acp

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// binprmBufSize matches Linux BINPRM_BUF_SIZE (/usr/include/linux/binfmts.h).
const binprmBufSize = 256

type launchScope string

const (
	launchScopeRole     launchScope = "role"
	launchScopeResearch launchScope = "research"
)

const (
	launchRoleExecutable       = "executable"
	launchRoleEnvWrapper       = "env_wrapper"
	launchRoleTargetExecutable = "target_executable"
	launchRoleInterpreter      = "interpreter"
	launchRoleScript           = "script"
	launchRoleCodexCLI         = "codex_cli"

	launchAccessExecute     = "execute"
	launchAccessRead        = "read"
	launchAccessReadExecute = "read_execute"
)

// LaunchError is a sanitized, path-free error returned when parsing or verifying
// an ACP launch command fails.
type LaunchError struct {
	Code    string
	Message string
}

func (e *LaunchError) Error() string { return e.Message }

func newLaunchError(code, msg string) *LaunchError {
	return &LaunchError{Code: code, Message: msg}
}

var (
	errExecInvalid    = newLaunchError("executable_path_invalid", "configured executable must be a clean absolute path")
	errEnvAmbiguous   = newLaunchError("launch_env_ambiguous", "configured env wrapper resolves to a different executable name; specify an explicit absolute command instead")
	errEnvUnsupported = newLaunchError("launch_env_unsupported", "unsupported env wrapper syntax or nested env chain; use simple NAME=value assignments with an explicit absolute command")
	errEnvForbidden   = newLaunchError("launch_env_forbidden", "configured env wrapper overrides a protected runtime environment variable; remove HOME, TMPDIR, ARTEL_*, or research GIT_* overrides")
	errPathInvalid    = newLaunchError("launch_path_invalid", "configured PATH override must contain only clean non-empty absolute directories")
	errShebangInvalid = newLaunchError("launch_shebang_invalid", "configured adapter script shebang is unsupported, nested, or exceeds Linux limit; use a direct absolute executable or supported env/node command")
	errPathBlocked    = newLaunchError("launch_path_blocked", "configured ACP command dependency overlaps repository or protected path")
	errLandlockDenied = newLaunchError("launch_landlock_denied", "configured ACP command dependency is outside allowed Landlock read paths")
	errInterpNotFound = newLaunchError("launch_interpreter_not_found", "configured adapter interpreter is not available on launch PATH")
)

type envAssignment struct {
	name  string
	value string
}

type launchSpec struct {
	originalCommand []string
	envWrapper      string
	envAssignments  []envAssignment
	targetCommand   []string
}

// LaunchDependency records one resolved filesystem dependency of an ACP command.
type LaunchDependency struct {
	Role       string `json:"role"`
	Access     string `json:"access"`
	Resolved   string `json:"resolved"`
	configured string
}

// ResolvedLaunch captures the verified canonical executable and ordered canonical
// dependencies for an ACP command while preserving the original argument vector.
type ResolvedLaunch struct {
	Command      []string
	Executable   string
	Dependencies []LaunchDependency
}

type launchLandlockPolicy struct {
	allowedDirs  []string
	allowedFiles []string
	rawDirs      []string
	rawFiles     []string
}

type launchOptions struct {
	scope        launchScope
	path         string
	blockedPaths []string
	landlock     *launchLandlockPolicy
}

// RoleLaunchPATH returns the deterministic PATH used for ordinary coordinator and
// developer ACP turns and readiness checks.
func RoleLaunchPATH(artelctl string) string {
	if artelctl != "" && absolute(artelctl) {
		return filepath.Dir(artelctl) + ":" + researchFixedPATH
	}
	return researchFixedPATH
}

// VerifyRoleLaunch parses and verifies an ordinary coordinator or developer ACP
// command in RoleLaunchPATH(artelctl) without executing the command.
func VerifyRoleLaunch(command []string, artelctl string) (ResolvedLaunch, error) {
	return verifyLaunch(command, launchOptions{
		scope: launchScopeRole,
		path:  RoleLaunchPATH(artelctl),
	})
}

func parseLaunch(command []string) (launchSpec, error) {
	if len(command) == 0 {
		return launchSpec{}, errExecInvalid
	}
	for _, arg := range command {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return launchSpec{}, errExecInvalid
		}
	}
	if !isSafeAbsoluteFilePath(command[0]) {
		return launchSpec{}, errExecInvalid
	}
	spec := launchSpec{originalCommand: slices.Clone(command)}
	if filepath.Base(command[0]) != "env" {
		spec.targetCommand = slices.Clone(command)
		return spec, nil
	}
	assignments, rest, err := parseEnvTokens(command[1:])
	if err != nil {
		return launchSpec{}, err
	}
	target := rest[0]
	if !isSafeAbsoluteFilePath(target) {
		return launchSpec{}, fileErr("launch_target", "invalid")
	}
	if filepath.Base(target) == "env" {
		return launchSpec{}, errEnvUnsupported
	}
	spec.envWrapper = command[0]
	spec.envAssignments = assignments
	spec.targetCommand = slices.Clone(rest)
	return spec, nil
}

// parseEnvTokens splits leading simple NAME=value assignments from the remaining
// target tokens. Any token containing '=' before the target must be a valid
// assignment name so a path containing '=' is never ambiguous with GNU env.
func parseEnvTokens(tokens []string) ([]envAssignment, []string, error) {
	var assignments []envAssignment
	for i, tok := range tokens {
		if strings.HasPrefix(tok, "-") {
			return nil, nil, errEnvUnsupported
		}
		if name, val, ok := strings.Cut(tok, "="); ok {
			if !isValidEnvName(name) {
				return nil, nil, errEnvUnsupported
			}
			assignments = append(assignments, envAssignment{name: name, value: val})
			continue
		}
		return assignments, tokens[i:], nil
	}
	return nil, nil, errEnvUnsupported
}

func verifyLaunch(command []string, opts launchOptions) (ResolvedLaunch, error) {
	spec, err := parseLaunch(command)
	if err != nil {
		return ResolvedLaunch{}, err
	}
	return resolveLaunch(spec, opts)
}

func resolveLaunch(spec launchSpec, opts launchOptions) (ResolvedLaunch, error) {
	if len(spec.originalCommand) == 0 || len(spec.targetCommand) == 0 {
		return ResolvedLaunch{}, errExecInvalid
	}
	envState := launchEnvState{scope: opts.scope, path: opts.path, blocked: opts.blockedPaths}
	if envState.path == "" {
		envState.path = researchFixedPATH
	}
	deps := make([]LaunchDependency, 0, 4)

	var primaryExec string
	targetRole, targetPrefix := launchRoleExecutable, "executable"
	if spec.envWrapper != "" {
		resolvedEnv, err := verifyEnvBinary(spec.envWrapper, "executable")
		if err != nil {
			return ResolvedLaunch{}, err
		}
		primaryExec = resolvedEnv
		deps = append(deps, LaunchDependency{
			Role: launchRoleEnvWrapper, Access: launchAccessExecute, Resolved: resolvedEnv, configured: spec.envWrapper,
		})
		if err := envState.applyAssignments(spec.envAssignments); err != nil {
			return ResolvedLaunch{}, err
		}
		targetRole, targetPrefix = launchRoleTargetExecutable, "launch_target"
	}

	resolvedTarget, err := verifyRegularFile(spec.targetCommand[0], true, targetPrefix)
	if err != nil {
		return ResolvedLaunch{}, err
	}
	if filepath.Base(resolvedTarget) == "env" {
		if spec.envWrapper != "" {
			return ResolvedLaunch{}, errEnvUnsupported
		}
		return ResolvedLaunch{}, errEnvAmbiguous
	}
	if primaryExec == "" {
		primaryExec = resolvedTarget
	}

	targetIdx := len(deps)
	deps = append(deps, LaunchDependency{
		Role: targetRole, Access: launchAccessExecute, Resolved: resolvedTarget, configured: spec.targetCommand[0],
	})

	shebangDeps, hasShebang, err := inspectExecutableShebang(resolvedTarget, &envState, true)
	if err != nil {
		return ResolvedLaunch{}, err
	}
	if hasShebang {
		deps[targetIdx].Access = launchAccessReadExecute
		deps = append(deps, shebangDeps...)
	}

	if isNodeExecutable(spec.targetCommand[0], resolvedTarget) {
		scriptDep, err := verifyNodeScriptDependency(spec.targetCommand[1:])
		if err != nil {
			return ResolvedLaunch{}, err
		}
		deps = append(deps, scriptDep)
	}

	if envState.codexPath != "" {
		codexDeps, err := verifyCodexCLIDependency(envState.codexPath, envState)
		if err != nil {
			return ResolvedLaunch{}, err
		}
		deps = append(deps, codexDeps...)
	}

	if err := validateLaunchDependencyBoundaries(primaryExec, deps, opts); err != nil {
		return ResolvedLaunch{}, err
	}
	return ResolvedLaunch{
		Command:      slices.Clone(spec.originalCommand),
		Executable:   primaryExec,
		Dependencies: deps,
	}, nil
}

type launchEnvState struct {
	scope     launchScope
	path      string
	codexPath string
	blocked   []string
}

func (s *launchEnvState) applyAssignments(assignments []envAssignment) error {
	for _, a := range assignments {
		if a.name == "HOME" || a.name == "TMPDIR" || strings.HasPrefix(a.name, "ARTEL_") ||
			(s.scope == launchScopeResearch && strings.HasPrefix(a.name, "GIT_")) {
			return errEnvForbidden
		}
		switch a.name {
		case "PATH":
			if err := s.validatePathOverride(a.value); err != nil {
				return err
			}
			s.path = a.value
		case "CODEX_PATH":
			if !isSafeAbsoluteFilePath(a.value) {
				return fileErr("launch_codex_path", "invalid")
			}
			s.codexPath = a.value
		}
	}
	return nil
}

func (s *launchEnvState) validatePathOverride(val string) error {
	if val == "" {
		return errPathInvalid
	}
	for dir := range strings.SplitSeq(val, string(os.PathListSeparator)) {
		if dir == "" || !absolute(dir) || isProcessMagicLinkPath(dir) {
			return errPathInvalid
		}
		if s.scope == launchScopeResearch && len(s.blocked) > 0 {
			if overlapsAnyPath(dir, s.blocked) {
				return errPathBlocked
			}
			if resolved, err := filepath.EvalSymlinks(dir); err == nil && overlapsAnyPath(resolved, s.blocked) {
				return errPathBlocked
			}
		}
	}
	return nil
}

func isSafeAbsoluteFilePath(path string) bool {
	return path != "" && absolute(path) && path != "/" && !isProcessMagicLinkPath(path)
}

func isValidEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		ch := name[i]
		letter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
		digit := ch >= '0' && ch <= '9'
		if (i == 0 && !letter) || (!letter && !digit) {
			return false
		}
	}
	return true
}

func isNodeExecutable(configured, resolved string) bool {
	for _, p := range []string{configured, resolved} {
		if base := filepath.Base(p); base == "node" || base == "nodejs" {
			return true
		}
	}
	return false
}

func verifyEnvBinary(path, prefix string) (string, error) {
	resolved, err := verifyRegularFile(path, true, prefix)
	if err != nil {
		return "", err
	}
	if filepath.Base(path) != "env" || filepath.Base(resolved) != "env" {
		return "", errEnvAmbiguous
	}
	if err := verifyNoNestedShebang(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func verifyRegularFile(path string, needExec bool, prefix string) (string, error) {
	if !isSafeAbsoluteFilePath(path) {
		return "", fileErr(prefix, "invalid")
	}
	accessErrKind := "not_readable"
	if needExec {
		accessErrKind = "not_executable"
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			return "", fileErr(prefix, "not_found")
		}
		return "", fileErr(prefix, accessErrKind)
	}
	if !isSafeAbsoluteFilePath(resolved) {
		return "", fileErr(prefix, "invalid")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			return "", fileErr(prefix, "not_found")
		}
		return "", fileErr(prefix, accessErrKind)
	}
	if !info.Mode().IsRegular() {
		return "", fileErr(prefix, "not_regular")
	}
	if needExec {
		if info.Mode().Perm()&0o111 == 0 || unix.Faccessat(unix.AT_FDCWD, resolved, unix.X_OK, unix.AT_EACCESS) != nil {
			return "", fileErr(prefix, "not_executable")
		}
		return resolved, nil
	}
	if unix.Faccessat(unix.AT_FDCWD, resolved, unix.R_OK, unix.AT_EACCESS) != nil {
		return "", fileErr(prefix, "not_readable")
	}
	return resolved, nil
}

type fileErrSpec struct {
	label       string
	invalidCode string
	invalidMsg  string
}

var fileErrSpecs = map[string]fileErrSpec{
	"executable": {
		label:       "executable",
		invalidCode: "executable_path_invalid",
		invalidMsg:  "configured executable must be a clean absolute path",
	},
	"launch_target": {
		label:       "wrapper target executable",
		invalidCode: "launch_target_invalid",
		invalidMsg:  "configured wrapper target command must be a clean absolute path",
	},
	"launch_codex_path": {
		label:       "CODEX_PATH executable",
		invalidCode: "launch_codex_path_invalid",
		invalidMsg:  "configured CODEX_PATH must be a clean absolute executable path",
	},
	"launch_interpreter": {
		label:       "adapter interpreter",
		invalidCode: "launch_shebang_invalid",
		invalidMsg:  errShebangInvalid.Message,
	},
	"launch_script": {
		label:       "adapter script",
		invalidCode: "launch_script_invalid",
		invalidMsg:  "configured Node command must specify a clean absolute script path without pre-script flags",
	},
}

func fileErr(prefix, kind string) *LaunchError {
	spec, ok := fileErrSpecs[prefix]
	if !ok {
		spec = fileErrSpecs["launch_interpreter"]
	}
	switch kind {
	case "invalid":
		return newLaunchError(spec.invalidCode, spec.invalidMsg)
	case "not_found":
		return newLaunchError(prefix+"_not_found", "configured "+spec.label+" does not exist")
	case "not_regular":
		return newLaunchError(prefix+"_not_regular", "configured "+spec.label+" is not a regular file")
	case "not_readable":
		return newLaunchError(prefix+"_not_readable", "configured "+spec.label+" is not readable")
	default:
		return newLaunchError(prefix+"_not_executable", "configured "+spec.label+" is not executable")
	}
}

func verifyNodeScriptDependency(args []string) (LaunchDependency, error) {
	if len(args) == 0 {
		return LaunchDependency{}, fileErr("launch_script", "invalid")
	}
	scriptArg := args[0]
	if scriptArg == "--" {
		if len(args) < 2 {
			return LaunchDependency{}, fileErr("launch_script", "invalid")
		}
		scriptArg = args[1]
	} else if strings.HasPrefix(scriptArg, "-") {
		return LaunchDependency{}, fileErr("launch_script", "invalid")
	}
	resolved, err := verifyRegularFile(scriptArg, false, "launch_script")
	if err != nil {
		return LaunchDependency{}, err
	}
	return LaunchDependency{
		Role: launchRoleScript, Access: launchAccessRead, Resolved: resolved, configured: scriptArg,
	}, nil
}

func verifyCodexCLIDependency(codexPath string, envState launchEnvState) ([]LaunchDependency, error) {
	resolved, err := verifyRegularFile(codexPath, true, "launch_codex_path")
	if err != nil {
		return nil, err
	}
	if filepath.Base(resolved) == "env" {
		return nil, fileErr("launch_codex_path", "invalid")
	}
	dep := LaunchDependency{
		Role: launchRoleCodexCLI, Access: launchAccessExecute, Resolved: resolved, configured: codexPath,
	}
	subState := envState
	subState.codexPath = ""
	shebangDeps, hasShebang, err := inspectExecutableShebang(resolved, &subState, false)
	if err != nil {
		return nil, err
	}
	if hasShebang {
		dep.Access = launchAccessReadExecute
	}
	return append([]LaunchDependency{dep}, shebangDeps...), nil
}

func inspectExecutableShebang(resolvedPath string, envState *launchEnvState, allowCodexUpdate bool) ([]LaunchDependency, bool, error) {
	line, hasShebang, err := readShebangLine(resolvedPath)
	if err != nil || !hasShebang {
		return nil, hasShebang, err
	}
	if unix.Faccessat(unix.AT_FDCWD, resolvedPath, unix.R_OK, unix.AT_EACCESS) != nil {
		return nil, true, fileErr("launch_script", "not_readable")
	}
	interpPath, interpArg, err := splitShebangHeader(line)
	if err != nil {
		return nil, true, err
	}
	if !isSafeAbsoluteFilePath(interpPath) {
		return nil, true, errShebangInvalid
	}
	if filepath.Base(interpPath) != "env" {
		resolvedInterp, err := verifyRegularFile(interpPath, true, "launch_interpreter")
		if err != nil {
			return nil, true, err
		}
		if filepath.Base(resolvedInterp) == "env" {
			return nil, true, errEnvAmbiguous
		}
		if err := verifyNoNestedShebang(resolvedInterp); err != nil {
			return nil, true, err
		}
		return []LaunchDependency{{
			Role: launchRoleInterpreter, Access: launchAccessExecute, Resolved: resolvedInterp, configured: interpPath,
		}}, true, nil
	}

	resolvedEnv, err := verifyEnvBinary(interpPath, "launch_interpreter")
	if err != nil {
		return nil, true, err
	}
	assignments, prog, err := parseEnvShebangArg(interpArg)
	if err != nil {
		return nil, true, err
	}
	prevCodex := envState.codexPath
	if err := envState.applyAssignments(assignments); err != nil {
		return nil, true, err
	}
	if !allowCodexUpdate {
		envState.codexPath = prevCodex
	}
	progConfigured, progResolved, err := resolveShebangProgram(prog, envState.path)
	if err != nil {
		return nil, true, err
	}
	if err := verifyNoNestedShebang(progResolved); err != nil {
		return nil, true, err
	}
	return []LaunchDependency{
		{Role: launchRoleEnvWrapper, Access: launchAccessExecute, Resolved: resolvedEnv, configured: interpPath},
		{Role: launchRoleInterpreter, Access: launchAccessExecute, Resolved: progResolved, configured: progConfigured},
	}, true, nil
}

func verifyNoNestedShebang(resolvedInterp string) error {
	_, hasShebang, err := readShebangLine(resolvedInterp)
	if err != nil {
		return err
	}
	if hasShebang {
		return errShebangInvalid
	}
	return nil
}

func readShebangLine(resolvedPath string) (string, bool, error) {
	// #nosec G304 -- Path is an already-validated canonical executable path.
	f, err := os.Open(resolvedPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "", false, fileErr("launch_script", "not_readable")
		}
		return "", false, fileErr("executable", "not_executable")
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, binprmBufSize)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", false, fileErr("launch_script", "not_readable")
	}
	data := buf[:n]
	if len(data) < 2 || data[0] != '#' || data[1] != '!' {
		return "", false, nil
	}
	// Linux binfmt_script (BINPRM_BUF_SIZE=256) writes '\0' at buf[255] before
	// scanning for '\n'. Require '\n' in bytes 0..254 or EOF within 255 bytes
	// so the kernel never truncates the interpreter or arguments.
	nl := bytes.IndexByte(data, '\n')
	var rest []byte
	switch {
	case nl >= 0 && nl < binprmBufSize-1:
		rest = data[2:nl]
	case nl < 0 && n < binprmBufSize:
		rest = data[2:]
	default:
		return "", true, errShebangInvalid
	}
	if !utf8.Valid(rest) || bytes.ContainsAny(rest, "\x00\r") {
		return "", true, errShebangInvalid
	}
	return string(rest), true, nil
}

func splitShebangHeader(line string) (interpPath, interpArg string, err error) {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" {
		return "", "", errShebangInvalid
	}
	sep := strings.IndexAny(trimmed, " \t")
	if sep < 0 {
		return trimmed, "", nil
	}
	return trimmed[:sep], strings.Trim(trimmed[sep:], " \t"), nil
}

func parseEnvShebangArg(arg string) ([]envAssignment, string, error) {
	if arg == "" || hasUnsupportedShebangChars(arg) {
		return nil, "", errShebangInvalid
	}
	tokens := strings.Fields(arg)
	if len(tokens) == 0 {
		return nil, "", errShebangInvalid
	}
	if tokens[0] != "-S" {
		if len(tokens) != 1 || strings.HasPrefix(tokens[0], "-") || strings.ContainsRune(tokens[0], '=') {
			return nil, "", errEnvUnsupported
		}
		if err := validateShebangProgramToken(tokens[0]); err != nil {
			return nil, "", err
		}
		return nil, tokens[0], nil
	}
	assignments, rest, err := parseEnvTokens(tokens[1:])
	if err != nil {
		return nil, "", err
	}
	if len(rest) != 1 {
		return nil, "", errEnvUnsupported
	}
	if err := validateShebangProgramToken(rest[0]); err != nil {
		return nil, "", err
	}
	return assignments, rest[0], nil
}

func hasUnsupportedShebangChars(s string) bool {
	for _, r := range s {
		if (r < 0x20 && r != '\t') || strings.ContainsRune("'\"\\$`;&|<>()*?[]{}#", r) {
			return true
		}
	}
	return false
}

func validateShebangProgramToken(prog string) error {
	if prog == "" || strings.HasPrefix(prog, "-") || strings.ContainsRune(prog, '=') {
		return errShebangInvalid
	}
	if strings.ContainsRune(prog, '/') {
		if !isSafeAbsoluteFilePath(prog) {
			return errShebangInvalid
		}
		if filepath.Base(prog) == "env" {
			return errEnvUnsupported
		}
		return nil
	}
	if prog == "env" || prog == "." || prog == ".." {
		return errEnvUnsupported
	}
	return nil
}

func resolveShebangProgram(prog, searchPATH string) (configured, resolved string, err error) {
	if strings.HasPrefix(prog, "/") {
		resolved, err = verifyRegularFile(prog, true, "launch_interpreter")
		if err != nil {
			return "", "", err
		}
		if filepath.Base(resolved) == "env" {
			return "", "", errEnvUnsupported
		}
		return prog, resolved, nil
	}
	for dir := range strings.SplitSeq(searchPATH, string(os.PathListSeparator)) {
		if dir == "" || !absolute(dir) || isProcessMagicLinkPath(dir) {
			continue
		}
		candidate := filepath.Join(dir, prog)
		resolved, verifyErr := verifyRegularFile(candidate, true, "launch_interpreter")
		if verifyErr != nil {
			continue
		}
		if filepath.Base(resolved) == "env" {
			return "", "", errEnvUnsupported
		}
		return candidate, resolved, nil
	}
	return "", "", errInterpNotFound
}

func validateLaunchDependencyBoundaries(primaryExec string, deps []LaunchDependency, opts launchOptions) error {
	if len(opts.blockedPaths) > 0 {
		for _, dep := range deps {
			if overlapsAnyPath(dep.configured, opts.blockedPaths) || overlapsAnyPath(dep.Resolved, opts.blockedPaths) {
				return errPathBlocked
			}
		}
	}
	if opts.landlock != nil {
		for i, dep := range deps {
			if i == 0 {
				continue
			}
			resolvedOK := dep.Resolved == primaryExec || isPathCovered(dep.Resolved, opts.landlock.allowedDirs, opts.landlock.allowedFiles)
			configuredOK := dep.configured == primaryExec ||
				isPathCovered(dep.configured, opts.landlock.allowedDirs, opts.landlock.allowedFiles) ||
				isPathCovered(dep.configured, opts.landlock.rawDirs, opts.landlock.rawFiles)
			if !resolvedOK || !configuredOK {
				return errLandlockDenied
			}
		}
	}
	return nil
}

func isPathCovered(target string, dirs, files []string) bool {
	if slices.Contains(files, target) {
		return true
	}
	for _, dir := range dirs {
		if dir != "" && acpWithin(dir, target) {
			return true
		}
	}
	return false
}
