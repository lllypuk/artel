package acp

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/local"
)

// binprmBufSize matches Linux BINPRM_BUF_SIZE (/usr/include/linux/binfmts.h).
const (
	binprmBufSize  = 256
	maxSymlinkHops = 40
)

var errMagicLinkPath = errors.New("process magic link path")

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
	errPathInvalid    = newLaunchError("launch_path_invalid", "configured launch PATH must contain only clean non-empty absolute directories without path-list separators")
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
	boundProfile bool
	scope        launchScope
	path         string
	blockedPaths []string
	landlock     *launchLandlockPolicy
}

// RoleLaunchPATH returns the deterministic PATH used for ordinary coordinator and
// developer ACP turns and readiness checks.
func RoleLaunchPATH(artelctl string) string {
	if p, err := roleLaunchPATHChecked(artelctl); err == nil {
		return p
	}
	return researchFixedPATH
}

func roleLaunchPATHChecked(artelctl string) (string, error) {
	if artelctl == "" || !absolute(artelctl) {
		return researchFixedPATH, nil
	}
	dir := filepath.Dir(artelctl)
	if strings.ContainsRune(dir, os.PathListSeparator) {
		return "", errPathInvalid
	}
	return dir + string(os.PathListSeparator) + researchFixedPATH, nil
}

// VerifyRoleLaunch parses and verifies an ordinary coordinator or developer ACP
// command in RoleLaunchPATH(artelctl) without executing the command.
func VerifyRoleLaunch(command []string, artelctl string) (ResolvedLaunch, error) {
	return VerifyRoleLaunchWithBlockedPaths(command, artelctl)
}

// VerifyRoleLaunchWithBlockedPaths parses and verifies an ordinary coordinator
// or developer ACP command in RoleLaunchPATH(artelctl) without executing it,
// rejecting any configured path, resolved target, intermediate symlink hop,
// PATH directory, or artelctl path that overlaps blockedPaths.
func VerifyRoleLaunchWithBlockedPaths(command []string, artelctl string, blockedPaths ...string) (ResolvedLaunch, error) {
	blocked := cleanNonEmptyPaths(blockedPaths)
	if len(blocked) > 0 && artelctl != "" {
		if err := verifyArtelctlOutsideBlockedPaths(artelctl, blocked); err != nil {
			return ResolvedLaunch{}, err
		}
	}
	launchPATH, err := roleLaunchPATHChecked(artelctl)
	if err != nil {
		return ResolvedLaunch{}, err
	}
	return verifyLaunch(command, launchOptions{
		scope:        launchScopeRole,
		path:         launchPATH,
		blockedPaths: blocked,
		boundProfile: len(blocked) > 0,
	})
}

func cleanNonEmptyPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" {
			out = append(out, filepath.Clean(p))
		}
	}
	return out
}

func verifyArtelctlOutsideBlockedPaths(artelctl string, blocked []string) error {
	if !isSafeAbsoluteFilePath(artelctl) {
		return errExecInvalid
	}
	if overlapsAnyPath(artelctl, blocked) {
		return errPathBlocked
	}
	resolved, err := evalSymlinksNoMagicLinks(artelctl, blocked)
	if err != nil {
		if errors.Is(err, errPathBlocked) {
			return errPathBlocked
		}
		if errors.Is(err, errMagicLinkPath) {
			return errExecInvalid
		}
		return nil
	}
	if overlapsAnyPath(resolved, blocked) {
		return errPathBlocked
	}
	return nil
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
	envState := launchEnvState{boundProfile: opts.boundProfile, scope: opts.scope, path: opts.path, blocked: opts.blockedPaths}
	if envState.path == "" {
		envState.path = researchFixedPATH
	}
	if err := envState.validatePathList(envState.path); err != nil {
		return ResolvedLaunch{}, err
	}
	deps := make([]LaunchDependency, 0, 4)

	var primaryExec string
	targetRole, targetPrefix := launchRoleExecutable, "executable"
	if spec.envWrapper != "" {
		resolvedEnv, err := verifyEnvBinary(spec.envWrapper, "executable", envState.blocked)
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

	resolvedTarget, err := verifyRegularFileBlocked(spec.targetCommand[0], true, targetPrefix, envState.blocked)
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

	if requiresScript(spec.targetCommand[0], resolvedTarget, opts.boundProfile) {
		scriptDep, err := verifyScriptDependency(spec.targetCommand[1:], envState.blocked)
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
	boundProfile bool
	scope        launchScope
	path         string
	codexPath    string
	blocked      []string
}

func (s *launchEnvState) applyAssignments(assignments []envAssignment) error {
	for _, a := range assignments {
		if a.name == "HOME" || a.name == "TMPDIR" || strings.HasPrefix(a.name, "ARTEL_") ||
			(s.scope == launchScopeResearch && strings.HasPrefix(a.name, "GIT_")) {
			return errEnvForbidden
		}
		switch a.name {
		case "PATH":
			if err := s.validatePathList(a.value); err != nil {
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

func (s *launchEnvState) validatePathList(val string) error {
	if val == "" || !utf8.ValidString(val) || strings.ContainsRune(val, 0) {
		return errPathInvalid
	}
	for dir := range strings.SplitSeq(val, string(os.PathListSeparator)) {
		if dir == "" || !absolute(dir) || isProcessMagicLinkPath(dir) {
			return errPathInvalid
		}
		if len(s.blocked) > 0 && overlapsAnyPath(dir, s.blocked) {
			return errPathBlocked
		}
		resolved, err := evalSymlinksNoMagicLinks(dir, s.blocked)
		if err != nil {
			if errors.Is(err, errPathBlocked) {
				return errPathBlocked
			}
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
				continue
			}
			return errPathInvalid
		}
		if !utf8.ValidString(resolved) || strings.ContainsRune(resolved, 0) {
			return errPathInvalid
		}
		if len(s.blocked) > 0 && overlapsAnyPath(resolved, s.blocked) {
			return errPathBlocked
		}
	}
	return nil
}

func isSafeAbsoluteFilePath(path string) bool {
	return path != "" && utf8.ValidString(path) && !strings.ContainsRune(path, 0) &&
		absolute(path) && path != "/" && !isProcessMagicLinkPath(path)
}

func isWithinAnyBlocked(path string, blocked []string) bool {
	for _, root := range blocked {
		if root != "" && acpWithin(root, path) {
			return true
		}
	}
	return false
}

func evalSymlinksNoMagicLinks(path string, blocked []string) (string, error) {
	if isProcessMagicLinkPath(path) {
		return "", errMagicLinkPath
	}
	cur := "/"
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	hops := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, part)
		if isProcessMagicLinkPath(next) {
			return "", errMagicLinkPath
		}
		if len(blocked) > 0 && isWithinAnyBlocked(next, blocked) {
			return "", errPathBlocked
		}
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.IsDir() && local.CheckoutAt(next, blocked) {
			return "", errPathBlocked
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if len(parts) > 0 && !info.IsDir() {
				return "", unix.ENOTDIR
			}
			cur = next
			continue
		}
		hops++
		if hops > maxSymlinkHops {
			return "", unix.ELOOP
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		var targetParts []string
		if filepath.IsAbs(target) {
			if isProcessMagicLinkPath(target) {
				return "", errMagicLinkPath
			}
			cur = "/"
			targetParts = strings.Split(strings.TrimPrefix(target, "/"), "/")
		} else {
			targetParts = strings.Split(target, "/")
		}
		parts = slices.Concat(targetParts, parts)
	}
	if isProcessMagicLinkPath(cur) {
		return "", errMagicLinkPath
	}
	return cur, nil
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

func requiresScript(configured, resolved string, bound bool) bool {
	return isNodeExecutable(configured, resolved) || (bound && isScriptInterpreter(configured, resolved))
}

// A bound interpreter can execute a file from the request checkout even
// when the interpreter itself is trusted. Require an explicit entrypoint.
func isScriptInterpreter(configured, resolved string) bool {
	return isInterpreterName(filepath.Base(configured)) || isInterpreterName(filepath.Base(resolved))
}

func isInterpreterName(name string) bool {
	switch name {
	case "sh", "bash", "dash", "zsh", "ksh", "fish", "ash", "bun", "mksh", "ksh93", "yash", "csh", "tcsh":
		return true
	}
	for _, prefix := range []string{"python", "pypy", "ruby", "perl", "lua", "php"} {
		if suffix, ok := strings.CutPrefix(name, prefix); ok {
			if suffix == "" {
				return true
			}
			if prefix == "python" {
				suffix = strings.TrimSuffix(suffix, "t")
			}
			return suffix != "" && suffix[0] >= '0' && suffix[0] <= '9' && strings.Trim(suffix, "0123456789.") == ""
		}
	}
	return false
}

func isNodeExecutable(configured, resolved string) bool {
	for _, p := range []string{configured, resolved} {
		if base := filepath.Base(p); base == "node" || base == "nodejs" {
			return true
		}
	}
	return false
}

func verifyEnvBinary(path, prefix string, blocked []string) (string, error) {
	resolved, err := verifyRegularFileBlocked(path, true, prefix, blocked)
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

type fileVerifyResult struct {
	resolved       string
	err            *LaunchError
	searchContinue bool
}

func verifyRegularFile(path string, needExec bool, prefix string) (string, error) {
	return verifyRegularFileBlocked(path, needExec, prefix, nil)
}

func verifyRegularFileBlocked(path string, needExec bool, prefix string, blocked []string) (string, error) {
	res := verifyRegularFileDetail(path, needExec, prefix, blocked)
	if res.err != nil {
		return "", res.err
	}
	return res.resolved, nil
}

func classifyEvalPathErr(err error, prefix, accessErrKind string) fileVerifyResult {
	switch {
	case errors.Is(err, errPathBlocked):
		return fileVerifyResult{err: errPathBlocked}
	case errors.Is(err, errMagicLinkPath):
		return fileVerifyResult{err: fileErr(prefix, "invalid")}
	case errors.Is(err, unix.ELOOP):
		return fileVerifyResult{err: fileErr(prefix, accessErrKind)}
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR):
		return fileVerifyResult{err: fileErr(prefix, "not_found"), searchContinue: true}
	case errors.Is(err, unix.EACCES) || errors.Is(err, os.ErrPermission):
		return fileVerifyResult{err: fileErr(prefix, accessErrKind), searchContinue: true}
	default:
		return fileVerifyResult{err: fileErr(prefix, accessErrKind)}
	}
}

func verifyRegularFileDetail(path string, needExec bool, prefix string, blocked []string) fileVerifyResult {
	if !isSafeAbsoluteFilePath(path) {
		return fileVerifyResult{err: fileErr(prefix, "invalid")}
	}
	if len(blocked) > 0 && overlapsAnyPath(path, blocked) {
		return fileVerifyResult{err: errPathBlocked}
	}
	accessErrKind := "not_readable"
	if needExec {
		accessErrKind = "not_executable"
	}
	resolved, err := evalSymlinksNoMagicLinks(path, blocked)
	if err != nil {
		return classifyEvalPathErr(err, prefix, accessErrKind)
	}
	if !isSafeAbsoluteFilePath(resolved) {
		return fileVerifyResult{err: fileErr(prefix, "invalid")}
	}
	if len(blocked) > 0 && overlapsAnyPath(resolved, blocked) {
		return fileVerifyResult{err: errPathBlocked}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return classifyEvalPathErr(err, prefix, accessErrKind)
	}
	if !info.Mode().IsRegular() {
		return fileVerifyResult{err: fileErr(prefix, "not_regular"), searchContinue: info.IsDir()}
	}
	if needExec {
		if info.Mode().Perm()&0o111 == 0 {
			return fileVerifyResult{err: fileErr(prefix, "not_executable"), searchContinue: true}
		}
		if err := unix.Faccessat(unix.AT_FDCWD, resolved, unix.X_OK, unix.AT_EACCESS); err != nil {
			canContinue := errors.Is(err, unix.EACCES) || errors.Is(err, os.ErrPermission)
			return fileVerifyResult{err: fileErr(prefix, "not_executable"), searchContinue: canContinue}
		}
		return fileVerifyResult{resolved: resolved}
	}
	if unix.Faccessat(unix.AT_FDCWD, resolved, unix.R_OK, unix.AT_EACCESS) != nil {
		return fileVerifyResult{err: fileErr(prefix, "not_readable")}
	}
	return fileVerifyResult{resolved: resolved}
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
		invalidMsg:  "configured interpreter command must specify a clean absolute script path without pre-script flags",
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

func verifyScriptDependency(args, blocked []string) (LaunchDependency, error) {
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
	resolved, err := verifyRegularFileBlocked(scriptArg, false, "launch_script", blocked)
	if err != nil {
		return LaunchDependency{}, err
	}
	return LaunchDependency{
		Role: launchRoleScript, Access: launchAccessRead, Resolved: resolved, configured: scriptArg,
	}, nil
}

func verifyCodexCLIDependency(codexPath string, envState launchEnvState) ([]LaunchDependency, error) {
	resolved, err := verifyRegularFileBlocked(codexPath, true, "launch_codex_path", envState.blocked)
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

// Linux passes a direct shebang argument as one token before the script
// path. An entrypoint there would replace the already verified script.
func safeShebangArg(configured, resolved, arg string, bound bool) bool {
	if arg == "" {
		return true
	}
	if isNodeExecutable(configured, resolved) {
		return false
	}
	if !bound {
		return true
	}
	// Only the resolved interpreter can establish option semantics. An
	// alias named after a supported interpreter is insufficient.
	name := filepath.Base(resolved)
	if !isInterpreterName(name) {
		return false
	}
	if strings.HasPrefix(name, "python") || strings.HasPrefix(name, "pypy") {
		switch arg {
		case "--", "-u", "-I", "-B", "-E", "-s", "-S", "-O", "-OO":
			return true
		}
	}
	switch name {
	case "sh", "bash", "dash", "zsh", "ksh", "ash":
		return arg == "--" || arg == "-e" || arg == "-u" || arg == "-eu" || arg == "-ue"
	}
	return false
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
		resolvedInterp, err := verifyRegularFileBlocked(interpPath, true, "launch_interpreter", envState.blocked)
		if err != nil {
			return nil, true, err
		}
		if filepath.Base(resolvedInterp) == "env" {
			return nil, true, errEnvAmbiguous
		}
		if !safeShebangArg(interpPath, resolvedInterp, interpArg, envState.boundProfile) {
			return nil, true, errShebangInvalid
		}
		if err := verifyNoNestedShebang(resolvedInterp); err != nil {
			return nil, true, err
		}
		return []LaunchDependency{{
			Role: launchRoleInterpreter, Access: launchAccessExecute, Resolved: resolvedInterp, configured: interpPath,
		}}, true, nil
	}

	resolvedEnv, err := verifyEnvBinary(interpPath, "launch_interpreter", envState.blocked)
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
	progConfigured, progResolved, err := resolveShebangProgram(prog, envState.path, envState.blocked)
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
	tokens := strings.FieldsFunc(arg, func(r rune) bool { return r == ' ' || r == '\t' })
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
		if (r < 0x20 && r != '\t') || r == 0x7f || (unicode.IsSpace(r) && r != ' ' && r != '\t') ||
			strings.ContainsRune("'\"\\$`;&|<>()*?[]{}#", r) {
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

func resolveShebangProgram(prog, searchPATH string, blocked []string) (configured, resolved string, err error) {
	if strings.HasPrefix(prog, "/") {
		res := verifyRegularFileDetail(prog, true, "launch_interpreter", blocked)
		if res.err != nil {
			return "", "", res.err
		}
		if filepath.Base(res.resolved) == "env" {
			return "", "", errEnvUnsupported
		}
		return prog, res.resolved, nil
	}
	var firstAccessErr *LaunchError
	for dir := range strings.SplitSeq(searchPATH, string(os.PathListSeparator)) {
		if dir == "" || !absolute(dir) || isProcessMagicLinkPath(dir) {
			return "", "", errPathInvalid
		}
		candidate := filepath.Join(dir, prog)
		res := verifyRegularFileDetail(candidate, true, "launch_interpreter", blocked)
		if res.err != nil {
			if !res.searchContinue {
				return "", "", res.err
			}
			if res.err.Code != "launch_interpreter_not_found" && firstAccessErr == nil {
				firstAccessErr = res.err
			}
			continue
		}
		if filepath.Base(res.resolved) == "env" {
			return "", "", errEnvUnsupported
		}
		return candidate, res.resolved, nil
	}
	if firstAccessErr != nil {
		return "", "", firstAccessErr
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
