package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	defaultDeliveryCheckTimeout = time.Duration(acp.DefaultDeliveryCheckTimeoutSeconds) * time.Second
	maxDeliveryCheckTimeout     = time.Duration(acp.MaxDeliveryCheckTimeoutSeconds) * time.Second
	deliveryCheckGitTimeout     = 10 * time.Second
	deliveryCheckContextReserve = 5 * time.Second
	deliveryCheckWaitDelay      = time.Second
	deliveryCheckFixedPath      = "/usr/local/bin:/usr/bin:/bin"
	maxExecutableSymlinkDepth   = 40
	maxGitPointerFileBytes      = 4096
)

var (
	// ErrDeliveryCheckLaunch reports that the configured delivery check binary
	// could not be started or terminated abnormally by a signal rather than
	// producing a normal check exit code.
	ErrDeliveryCheckLaunch = errors.New("delivery unit check failed to launch")

	// ErrDeliveryCheckTimeout reports that a delivery check exceeded its
	// configured or request timeout budget and ended with an unknown outcome.
	ErrDeliveryCheckTimeout = errors.New("delivery unit check timed out")
)

// DeliveryUnitCheckSpec defines one owner-configured trusted local check with a
// fixed argument vector (never executed through a shell).
type DeliveryUnitCheckSpec struct {
	Command []string
}

// ProjectDeliveryChecks binds named trusted local checks and the active default
// check to a single project UUID.
type ProjectDeliveryChecks struct {
	Default string
	Timeout time.Duration
	Checks  map[string]DeliveryUnitCheckSpec
}

// TrustedDeliveryUnitCheckRunner executes an owner-configured named check
// command directly inside an isolated detached checkout after verifying
// detached HEAD and AssembledRevision both before and after execution.
type TrustedDeliveryUnitCheckRunner struct {
	projects map[string]ProjectDeliveryChecks
	runtime  *ACPRuntime
	store    *store.Store
	gitBin   string
}

func buildProjectDeliveryChecks(cfg acp.Config) map[string]ProjectDeliveryChecks {
	projects := make(map[string]ProjectDeliveryChecks)
	for projectID, proj := range cfg.Projects {
		if proj.DeliveryChecks == nil {
			continue
		}
		specs := make(map[string]DeliveryUnitCheckSpec, len(proj.DeliveryChecks.Checks))
		for name, chk := range proj.DeliveryChecks.Checks {
			specs[name] = DeliveryUnitCheckSpec{
				Command: append([]string(nil), chk.Command...),
			}
		}
		timeout := time.Duration(proj.DeliveryChecks.TimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = defaultDeliveryCheckTimeout
		}
		projects[projectID] = ProjectDeliveryChecks{
			Default: proj.DeliveryChecks.Default,
			Timeout: timeout,
			Checks:  specs,
		}
	}
	return projects
}

// NewDeliveryUnitCheckRunnerFromACP builds a TrustedDeliveryUnitCheckRunner
// from projects declaring delivery_checks in --acp-config. It returns nil when
// no project configures delivery checks so arteld preserves fail-closed
// unconfigured behavior.
func NewDeliveryUnitCheckRunnerFromACP(cfg acp.Config) *TrustedDeliveryUnitCheckRunner {
	projects := buildProjectDeliveryChecks(cfg)
	if len(projects) == 0 {
		return nil
	}
	return NewTrustedDeliveryUnitCheckRunner(projects)
}

// NewDeliveryUnitCheckRunnerFromRuntime builds a TrustedDeliveryUnitCheckRunner
// backed by runtime's shared immutable snapshots and optional durable binding
// verification against db.
func NewDeliveryUnitCheckRunnerFromRuntime(db *store.Store, runtime *ACPRuntime) *TrustedDeliveryUnitCheckRunner {
	return &TrustedDeliveryUnitCheckRunner{
		runtime: runtime,
		store:   db,
	}
}

// NewTrustedDeliveryUnitCheckRunner constructs a runner from explicit
// per-project check definitions, defensively copying all maps and slices.
func NewTrustedDeliveryUnitCheckRunner(projects map[string]ProjectDeliveryChecks) *TrustedDeliveryUnitCheckRunner {
	copied := make(map[string]ProjectDeliveryChecks, len(projects))
	for projectID, cfg := range projects {
		specs := make(map[string]DeliveryUnitCheckSpec, len(cfg.Checks))
		for name, chk := range cfg.Checks {
			specs[name] = DeliveryUnitCheckSpec{
				Command: append([]string(nil), chk.Command...),
			}
		}
		copied[projectID] = ProjectDeliveryChecks{
			Default: cfg.Default,
			Timeout: cfg.Timeout,
			Checks:  specs,
		}
	}
	return &TrustedDeliveryUnitCheckRunner{projects: copied}
}

func (r *TrustedDeliveryUnitCheckRunner) lookupProjectChecks(projectID string) (ProjectDeliveryChecks, *acp.DeliveryChecksConfig, bool) {
	if r == nil {
		return ProjectDeliveryChecks{}, nil, false
	}
	if r.runtime != nil {
		snap := r.runtime.Snapshot()
		if snap == nil || !snap.ACPLoaded {
			return ProjectDeliveryChecks{}, nil, false
		}
		projCfg, ok := snap.DeliveryChecks[projectID]
		if !ok {
			return ProjectDeliveryChecks{}, nil, false
		}
		return projCfg, snap.Resolved.Config.Projects[projectID].DeliveryChecks, true
	}
	projCfg, ok := r.projects[projectID]
	return projCfg, nil, ok
}

// HasProjectCheck reports whether projectID has a configured default named
// delivery check so VerifyUnit can fail closed before Git inspection or checkout.
func (r *TrustedDeliveryUnitCheckRunner) HasProjectCheck(projectID string) bool {
	if r == nil || !validCanonicalUUID(projectID) {
		return false
	}
	projCfg, _, ok := r.lookupProjectChecks(projectID)
	if !ok || !acp.ValidDeliveryCheckName(projCfg.Default) {
		return false
	}
	spec, ok := projCfg.Checks[projCfg.Default]
	return ok && acp.ValidDeliveryCheckCommand(spec.Command)
}

// RunChecks executes the project's configured default named check against req.
func (r *TrustedDeliveryUnitCheckRunner) RunChecks(ctx context.Context, req DeliveryUnitVerifyRequest) (DeliveryUnitCheckOutcome, error) {
	if r == nil {
		return DeliveryUnitCheckOutcome{}, domain.Conflict("delivery unit verification runner is unavailable")
	}
	if !validCanonicalUUID(req.ProjectID) {
		return DeliveryUnitCheckOutcome{}, domain.Conflict("invalid project identifier for delivery unit check")
	}
	projCfg, _, ok := r.lookupProjectChecks(req.ProjectID)
	if !ok {
		return DeliveryUnitCheckOutcome{}, domain.Conflict("delivery unit verification check is not configured for this project")
	}
	return r.RunNamedCheck(ctx, req, projCfg.Default)
}

// RunNamedCheck executes a specific owner-configured named check for
// req.ProjectID in req.Workdir without invoking a shell.
func (r *TrustedDeliveryUnitCheckRunner) RunNamedCheck(ctx context.Context, req DeliveryUnitVerifyRequest, checkName string) (DeliveryUnitCheckOutcome, error) {
	spec, rawCfg, timeout, err := r.resolveProjectCheck(req, checkName)
	if err != nil {
		return DeliveryUnitCheckOutcome{}, err
	}
	gitBin, err := r.resolveTrustedGit()
	if err != nil {
		return DeliveryUnitCheckOutcome{}, err
	}
	commonDir, err := verifyDetachedCheckoutHead(ctx, gitBin, req.Workdir, req.AssembledRevision, "")
	if err != nil {
		return DeliveryUnitCheckOutcome{}, err
	}
	if err := r.verifyDeliveryBinding(ctx, req, rawCfg, commonDir); err != nil {
		return DeliveryUnitCheckOutcome{}, err
	}
	protected, err := collectProtectedRepoRoots(ctx, gitBin, req.ProjectRoot, req.Workdir, commonDir)
	if err != nil {
		return DeliveryUnitCheckOutcome{}, err
	}
	stableExec, err := resolveVerifiedCheckExecutable(spec.Command[0], protected, commonDir)
	if err != nil {
		return DeliveryUnitCheckOutcome{}, err
	}
	effectiveTimeout, err := boundedCheckTimeout(ctx, timeout)
	if err != nil {
		return DeliveryUnitCheckOutcome{}, err
	}
	runCommand := append([]string{stableExec}, spec.Command[1:]...)
	exitCode, err := executeIsolatedDeliveryCheck(ctx, req.Workdir, runCommand, effectiveTimeout, protected)
	if err != nil {
		return DeliveryUnitCheckOutcome{}, err
	}
	if _, err := verifyDetachedCheckoutHead(ctx, gitBin, req.Workdir, req.AssembledRevision, commonDir); err != nil {
		return DeliveryUnitCheckOutcome{}, mapPostRunHeadError(err)
	}
	if exitCode == 0 {
		return DeliveryUnitCheckOutcome{
			Passed:  true,
			Summary: fmt.Sprintf("check %s passed", checkName),
		}, nil
	}
	return DeliveryUnitCheckOutcome{
		Passed:  false,
		Summary: fmt.Sprintf("check %s failed (exit %d)", checkName, exitCode),
	}, nil
}

func (r *TrustedDeliveryUnitCheckRunner) verifyDeliveryBinding(ctx context.Context, req DeliveryUnitVerifyRequest, rawCfg *acp.DeliveryChecksConfig, checkoutCommonDir string) error {
	if r.store == nil {
		return nil
	}
	binding, bound, err := r.store.ProjectACPBinding(ctx, req.ProjectID)
	if err != nil || !bound {
		return err
	}
	if binding.CanonicalRoot != req.ProjectRoot ||
		binding.RepoCommonDir != checkoutCommonDir ||
		acp.VerifyDeliveryChecksProfileBinding(rawCfg, binding) != nil {
		return domain.Conflict("bound delivery checks profile or repository identity changed before dispatch")
	}
	_, matched, repoErr := verifyLiveBoundRepo(ctx, req.ProjectRoot, binding)
	if repoErr != nil {
		if ctx.Err() != nil {
			return mapCheckContextError(ctx.Err())
		}
		return domain.Conflict("bound delivery checks profile or repository identity changed before dispatch")
	}
	if !matched {
		return domain.Conflict("bound delivery checks profile or repository identity changed before dispatch")
	}
	return nil
}

func (r *TrustedDeliveryUnitCheckRunner) resolveProjectCheck(req DeliveryUnitVerifyRequest, checkName string) (DeliveryUnitCheckSpec, *acp.DeliveryChecksConfig, time.Duration, error) {
	if r == nil {
		return DeliveryUnitCheckSpec{}, nil, 0, domain.Conflict("delivery unit verification runner is unavailable")
	}
	if !validCanonicalUUID(req.ProjectID) {
		return DeliveryUnitCheckSpec{}, nil, 0, domain.Conflict("invalid project identifier for delivery unit check")
	}
	if err := validateCheckWorkdirAndRevision(req.ProjectRoot, req.Workdir, req.AssembledRevision); err != nil {
		return DeliveryUnitCheckSpec{}, nil, 0, err
	}
	projCfg, rawCfg, ok := r.lookupProjectChecks(req.ProjectID)
	if !ok {
		return DeliveryUnitCheckSpec{}, nil, 0, domain.Conflict("delivery unit verification check is not configured for this project")
	}
	if !acp.ValidDeliveryCheckName(checkName) {
		return DeliveryUnitCheckSpec{}, nil, 0, domain.Conflict("configured delivery check name is invalid")
	}
	spec, ok := projCfg.Checks[checkName]
	if !ok {
		return DeliveryUnitCheckSpec{}, nil, 0, domain.Conflict("configured delivery check is unknown for this project")
	}
	if !acp.ValidDeliveryCheckCommand(spec.Command) {
		return DeliveryUnitCheckSpec{}, nil, 0, domain.Conflict("configured delivery check command is invalid")
	}
	timeout := projCfg.Timeout
	if timeout == 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	if timeout < 0 || timeout > maxDeliveryCheckTimeout {
		return DeliveryUnitCheckSpec{}, nil, 0, domain.Conflict("configured delivery check timeout exceeds limit")
	}
	return spec, rawCfg, timeout, nil
}

func validateCheckWorkdirAndRevision(projectRoot, workdir, revision string) error {
	if err := local.CheckNoSymlinks(projectRoot); err != nil {
		return domain.Conflict("delivery unit project root path is unsafe")
	}
	rootInfo, err := os.Lstat(projectRoot)
	if err != nil || !rootInfo.IsDir() {
		return domain.Conflict("delivery unit project root directory is unavailable")
	}
	if err := local.CheckNoSymlinks(workdir); err != nil {
		return domain.Conflict("delivery unit checkout path is unsafe")
	}
	info, err := os.Lstat(workdir)
	if err != nil || !info.IsDir() {
		return domain.Conflict("delivery unit checkout directory is unavailable")
	}
	if !domain.ValidGitRevision(revision) {
		return domain.Conflict("delivery unit assembled revision is invalid")
	}
	return nil
}

func resolveTrustedGitBinary() (string, error) {
	for dir := range strings.SplitSeq(deliveryCheckFixedPath, string(os.PathListSeparator)) {
		candidate := filepath.Join(dir, "git")
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 && unix.Faccessat(unix.AT_FDCWD, candidate, unix.X_OK, unix.AT_EACCESS) == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: trusted git binary unavailable", ErrDeliveryCheckLaunch)
}

func (r *TrustedDeliveryUnitCheckRunner) resolveTrustedGit() (string, error) {
	if r.gitBin != "" {
		return r.gitBin, nil
	}
	return resolveTrustedGitBinary()
}

func boundedCheckTimeout(ctx context.Context, configured time.Duration) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, mapCheckContextError(err)
	}
	effective := configured
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, mapCheckContextError(context.DeadlineExceeded)
		}
		if remaining > deliveryCheckContextReserve && effective > remaining-deliveryCheckContextReserve {
			effective = remaining - deliveryCheckContextReserve
		}
	}
	return effective, nil
}

func isMagicLinkExecutablePath(path string) bool {
	clean := filepath.Clean(path)
	return within("/proc", clean) || within("/dev/fd", clean)
}

func pathWithinAnyRoot(roots []string, target string) bool {
	if target == "" {
		return false
	}
	for _, root := range roots {
		if root != "" && within(root, target) {
			return true
		}
	}
	return false
}

func checkExecutablePathBoundary(candidate string, protected []string) error {
	clean := filepath.Clean(candidate)
	if !filepath.IsAbs(clean) || clean == "/" || isMagicLinkExecutablePath(clean) {
		return domain.Conflict("delivery check executable path is unsafe")
	}
	if pathWithinAnyRoot(protected, clean) {
		return domain.Conflict("delivery check executable must reside outside the checked repository")
	}
	return nil
}

func splitRawPathComponents(p string) []string {
	var parts []string
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) > 0 && strings.HasSuffix(p, "/") {
		parts = append(parts, ".")
	}
	return parts
}

type gitPointerReadStatus int

const (
	gitPointerNotPresent gitPointerReadStatus = iota
	gitPointerNotRegular
	gitPointerOK
	gitPointerAmbiguous
)

func isMissingPathError(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func readBoundedRegularFile(path string) (string, gitPointerReadStatus) {
	// Open without following symlinks or blocking on FIFOs/special files.
	// #nosec G304 -- Path is derived from a canonical directory during repository boundary inspection.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if isMissingPathError(err) {
			return "", gitPointerNotPresent
		}
		return "", gitPointerAmbiguous
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", gitPointerAmbiguous
	}
	if !info.Mode().IsRegular() {
		return "", gitPointerNotRegular
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitPointerFileBytes+1))
	if err != nil || len(data) > maxGitPointerFileBytes {
		return "", gitPointerAmbiguous
	}
	return string(data), gitPointerOK
}

func readBoundedGitPointerFile(path string) (string, gitPointerReadStatus) {
	info, err := os.Lstat(path)
	if err != nil {
		if isMissingPathError(err) {
			return "", gitPointerNotPresent
		}
		return "", gitPointerAmbiguous
	}
	target := path
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, evalErr := filepath.EvalSymlinks(path)
		if evalErr != nil {
			if isMissingPathError(evalErr) {
				return "", gitPointerNotPresent
			}
			return "", gitPointerAmbiguous
		}
		target = resolved
		linfo, lerr := os.Lstat(target)
		if lerr != nil {
			if isMissingPathError(lerr) {
				return "", gitPointerNotPresent
			}
			return "", gitPointerAmbiguous
		}
		info = linfo
	}
	if !info.Mode().IsRegular() {
		return "", gitPointerNotRegular
	}
	return readBoundedRegularFile(target)
}

func joinRawGitPointerPath(baseDir, rawTarget string) string {
	if rawTarget == "" {
		return ""
	}
	if filepath.IsAbs(rawTarget) || baseDir == "" {
		return rawTarget
	}
	if strings.HasSuffix(baseDir, "/") {
		return baseDir + rawTarget
	}
	return baseDir + "/" + rawTarget
}

func gitTargetMatchesCommonDir(rawPath, commonDir string, commonInfo os.FileInfo) (string, bool, bool) {
	if rawPath == "" || commonDir == "" || commonInfo == nil {
		return "", false, false
	}
	statInfo, statErr := os.Stat(rawPath)
	if statErr != nil {
		if isMissingPathError(statErr) {
			return "", false, false
		}
		return "", true, false
	}
	if os.SameFile(statInfo, commonInfo) {
		return "", true, true
	}
	if !statInfo.IsDir() {
		return "", false, false
	}
	resolved, evalErr := filepath.EvalSymlinks(rawPath)
	if evalErr != nil {
		return "", true, true
	}
	cleanResolved := filepath.Clean(resolved)
	if cleanResolved == commonDir || within(commonDir, cleanResolved) {
		return cleanResolved, true, true
	}
	evalInfo, evalStatErr := os.Stat(cleanResolved)
	if evalStatErr != nil || os.SameFile(evalInfo, commonInfo) {
		return cleanResolved, true, true
	}
	return cleanResolved, false, true
}

func gitDirMatchesCommonDir(rawGitDir, commonDir string, commonInfo os.FileInfo) bool {
	resolvedGitDir, matched, exists := gitTargetMatchesCommonDir(rawGitDir, commonDir, commonInfo)
	if matched {
		return true
	}
	if !exists || resolvedGitDir == "" {
		return false
	}
	// Worktree gitdir may point to commonDir via its commondir file (including symlinked commondir).
	rawCommonContent, status := readBoundedGitPointerFile(joinRawGitPointerPath(resolvedGitDir, "commondir"))
	if status == gitPointerAmbiguous {
		return true
	}
	if status != gitPointerOK {
		return false
	}
	rawCommon := strings.TrimRight(rawCommonContent, "\r\n")
	if rawCommon == "" {
		return false
	}
	if _, ok, _ := gitTargetMatchesCommonDir(joinRawGitPointerPath(resolvedGitDir, rawCommon), commonDir, commonInfo); ok {
		return true
	}
	if rawGitDir != resolvedGitDir && !filepath.IsAbs(rawCommon) {
		if _, ok, _ := gitTargetMatchesCommonDir(joinRawGitPointerPath(rawGitDir, rawCommon), commonDir, commonInfo); ok {
			return true
		}
	}
	return false
}

func gitFileBelongsToCommonDir(baseDir, gitFilePath, commonDir string, commonInfo os.FileInfo) bool {
	content, status := readBoundedRegularFile(gitFilePath)
	if status == gitPointerAmbiguous {
		return true
	}
	if status != gitPointerOK {
		return false
	}
	line := strings.TrimRight(content, "\r\n")
	rawTarget, hasPrefix := strings.CutPrefix(line, "gitdir: ")
	if !hasPrefix {
		return false
	}
	if rawTarget == "" {
		return true
	}
	return gitDirMatchesCommonDir(joinRawGitPointerPath(baseDir, rawTarget), commonDir, commonInfo)
}

func dirBelongsToRepoCommonDir(dir, commonDir string, commonInfo os.FileInfo) bool {
	if dir == "" || commonDir == "" || commonInfo == nil {
		return false
	}
	dotGit := joinRawGitPointerPath(dir, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return !isMissingPathError(err)
	}
	mode := info.Mode()
	switch {
	case mode.IsDir():
		return gitDirMatchesCommonDir(dotGit, commonDir, commonInfo)
	case mode&os.ModeSymlink != 0:
		statInfo, statErr := os.Stat(dotGit)
		if statErr != nil {
			return !isMissingPathError(statErr)
		}
		if os.SameFile(statInfo, commonInfo) {
			return true
		}
		if statInfo.IsDir() {
			return gitDirMatchesCommonDir(dotGit, commonDir, commonInfo)
		}
		if !statInfo.Mode().IsRegular() {
			return false
		}
		resolved, evalErr := filepath.EvalSymlinks(dotGit)
		if evalErr != nil {
			return true
		}
		return gitFileBelongsToCommonDir(dir, resolved, commonDir, commonInfo)
	case mode.IsRegular():
		return gitFileBelongsToCommonDir(dir, dotGit, commonDir, commonInfo)
	default:
		return false
	}
}

func resolveExecutablePathStepByStep(executable string, protected []string, commonDir string, commonInfo os.FileInfo) (string, error) {
	if !filepath.IsAbs(executable) || executable == "/" {
		return "", domain.Conflict("delivery check executable path is unsafe")
	}
	resolved := "/"
	resolvedIsDir := true
	remaining := splitRawPathComponents(executable)
	linksFollowed := 0

	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]
		if !resolvedIsDir {
			return "", fmt.Errorf("%w", ErrDeliveryCheckLaunch)
		}
		if part == "." {
			continue
		}
		if part == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		if err := checkExecutablePathBoundary(next, protected); err != nil {
			return "", err
		}
		info, err := os.Lstat(next)
		if err != nil {
			return "", fmt.Errorf("%w", ErrDeliveryCheckLaunch)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if info.IsDir() && dirBelongsToRepoCommonDir(next, commonDir, commonInfo) {
				return "", domain.Conflict("delivery check executable must reside outside the checked repository")
			}
			resolved = next
			resolvedIsDir = info.IsDir()
			continue
		}
		linksFollowed++
		if linksFollowed > maxExecutableSymlinkDepth {
			return "", domain.Conflict("delivery check executable symlink chain exceeds limit")
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", fmt.Errorf("%w", ErrDeliveryCheckLaunch)
		}
		if target == "" {
			return "", domain.Conflict("delivery check executable path is unsafe")
		}
		if strings.HasPrefix(target, "/") {
			resolved = "/"
			resolvedIsDir = true
		}
		remaining = append(splitRawPathComponents(target), remaining...)
	}
	return resolved, nil
}

func resolveVerifiedCheckExecutable(executable string, protected []string, commonDir string) (string, error) {
	var commonInfo os.FileInfo
	if commonDir != "" {
		info, err := os.Stat(commonDir)
		if err != nil || !info.IsDir() {
			return "", domain.Conflict("delivery unit checkout git common-dir verification failed")
		}
		commonInfo = info
	}
	stableExec, err := resolveExecutablePathStepByStep(executable, protected, commonDir, commonInfo)
	if err != nil {
		return "", err
	}
	if err := checkExecutablePathBoundary(stableExec, protected); err != nil {
		return "", err
	}
	info, err := os.Lstat(stableExec)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 || unix.Faccessat(unix.AT_FDCWD, stableExec, unix.X_OK, unix.AT_EACCESS) != nil {
		return "", fmt.Errorf("%w", ErrDeliveryCheckLaunch)
	}
	origInfo, err := os.Stat(executable)
	if err != nil || !os.SameFile(origInfo, info) {
		return "", fmt.Errorf("%w", ErrDeliveryCheckLaunch)
	}
	return stableExec, nil
}

func collectRepositoryBoundaryRoots(ctx context.Context, projectRoot, workdir, commonDir string) ([]string, error) {
	gitBin, err := resolveTrustedGitBinary()
	if err != nil {
		return nil, err
	}
	return collectProtectedRepoRoots(ctx, gitBin, projectRoot, workdir, commonDir)
}

func collectProtectedRepoRoots(ctx context.Context, gitBin, projectRoot, workdir, commonDir string) ([]string, error) {
	roots := nonEmptyPaths(workdir, commonDir)
	if commonDir != "" && filepath.Base(commonDir) == ".git" {
		if parent := filepath.Dir(commonDir); parent != "" && parent != "/" {
			roots = append(roots, parent)
		}
	}
	if projectRoot != "" {
		roots = append(roots, projectRoot)
		if resolved, err := filepath.EvalSymlinks(projectRoot); err == nil && resolved != "" {
			roots = append(roots, resolved)
		}
	}
	inspectDir := workdir
	if inspectDir == "" {
		inspectDir = projectRoot
	}
	if inspectDir != "" {
		wtRoots, err := listCheckoutWorktreeRoots(ctx, gitBin, inspectDir)
		if err != nil {
			return nil, err
		}
		roots = append(roots, wtRoots...)
	}
	return deduplicateCleanPaths(roots), nil
}

func deduplicateCleanPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func listCheckoutWorktreeRoots(ctx context.Context, gitBin, workdir string) ([]string, error) {
	out, code, err := runTrustedCheckGit(ctx, gitBin, workdir, "worktree", "list", "--porcelain", "-z")
	if err != nil || code != 0 {
		return nil, mapGitVerifyError(err, "delivery unit checkout worktree verification failed")
	}
	var roots []string
	for tok := range strings.SplitSeq(out, "\x00") {
		rawPath, ok := strings.CutPrefix(tok, "worktree ")
		if !ok || rawPath == "" {
			continue
		}
		cleanPath := filepath.Clean(rawPath)
		if filepath.IsAbs(cleanPath) && cleanPath != "/" {
			roots = append(roots, cleanPath)
			if resolved, evalErr := filepath.EvalSymlinks(cleanPath); evalErr == nil && resolved != "" && resolved != "/" {
				roots = append(roots, resolved)
			}
		}
	}
	return roots, nil
}

func verifyDetachedCheckoutHead(ctx context.Context, gitBin, workdir, wantSHA, expectedCommonDir string) (string, error) {
	topLevel, code, err := runTrustedCheckGit(ctx, gitBin, workdir, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil || code != 0 {
		return "", mapGitVerifyError(err, "delivery unit checkout git verification failed")
	}
	if err := local.CheckNoSymlinks(topLevel); err != nil {
		return "", domain.Conflict("delivery unit checkout toplevel is unsafe")
	}
	resolvedTop, err := filepath.EvalSymlinks(topLevel)
	if err != nil || resolvedTop != workdir {
		return "", domain.Conflict("delivery unit checkout toplevel mismatch")
	}

	commonDir, code, err := runTrustedCheckGit(ctx, gitBin, workdir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || code != 0 {
		return "", mapGitVerifyError(err, "delivery unit checkout git common-dir verification failed")
	}
	if err := local.CheckNoSymlinks(commonDir); err != nil {
		return "", domain.Conflict("delivery unit checkout git common-dir is unsafe")
	}
	resolvedCommon, err := filepath.EvalSymlinks(commonDir)
	if err != nil || resolvedCommon != commonDir {
		return "", domain.Conflict("delivery unit checkout git common-dir must be canonical")
	}
	if expectedCommonDir != "" && commonDir != expectedCommonDir {
		return "", domain.Conflict("delivery unit checkout repository identity changed during verification")
	}

	// Distinguish attached HEAD (exit 0), detached HEAD (exit 1), and Git failure (exit >1 or error).
	_, symCode, symErr := runTrustedCheckGit(ctx, gitBin, workdir, "symbolic-ref", "-q", "HEAD")
	switch {
	case symErr == nil && symCode == 0:
		return "", domain.Conflict("delivery unit checkout HEAD is not detached")
	case symCode == 1:
		// Confirmed HEAD is not a symbolic ref.
	default:
		return "", mapGitVerifyError(symErr, "delivery unit checkout HEAD verification failed")
	}

	headSHA, code, err := runTrustedCheckGit(ctx, gitBin, workdir, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || code != 0 {
		return "", mapGitVerifyError(err, "delivery unit checkout HEAD commit verification failed")
	}
	if headSHA != wantSHA {
		return "", domain.Conflict("delivery unit checkout HEAD does not match assembled revision")
	}
	return commonDir, nil
}

func mapGitVerifyError(err error, fallback string) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return mapCheckContextError(err)
	}
	return domain.Conflict(fallback)
}

func mapPostRunHeadError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	var dErr *domain.Error
	if errors.As(err, &dErr) && dErr.Code == "conflict" {
		return domain.Conflict("delivery unit checkout HEAD changed during verification")
	}
	return err
}

func runTrustedCheckGit(ctx context.Context, gitBin, workdir string, args ...string) (string, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, deliveryCheckGitTimeout)
	defer cancel()
	cmdArgs := append([]string{"-C", workdir, "-c", "core.hooksPath=" + os.DevNull}, args...)
	// #nosec G204 -- Validated trusted git binary and fixed read-only verification arguments.
	cmd := exec.CommandContext(runCtx, gitBin, cmdArgs...)
	cmd.Env = []string{
		"HOME=" + os.DevNull,
		"PATH=" + deliveryCheckFixedPath,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_OPTIONAL_LOCKS=0",
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = killCmdProcessGroup(cmd)
	cmd.WaitDelay = deliveryCheckWaitDelay
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err == nil {
		return strings.TrimSuffix(stdout.String(), "\n"), 0, nil
	}
	if runCtx.Err() != nil {
		return "", -1, runCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return strings.TrimSuffix(stdout.String(), "\n"), exitErr.ExitCode(), err
	}
	return "", -1, err
}

func executeIsolatedDeliveryCheck(ctx context.Context, workdir string, command []string, timeout time.Duration, protected []string) (int, error) {
	ephemeralRoot, privateHome, privateTmp, err := createEphemeralCheckDirs(protected)
	if err != nil {
		return -1, fmt.Errorf("%w: could not prepare private check environment", ErrDeliveryCheckLaunch)
	}
	defer func() { _ = os.RemoveAll(ephemeralRoot) }()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, runErr := acp.RunSupervisedCommand(runCtx, acp.SupervisedCommand{
		Command:        command,
		Dir:            workdir,
		Env:            buildDeliveryCheckEnv(privateHome, privateTmp),
		MaxStdoutBytes: 1,
		MaxStderrBytes: 1,
	})
	if runCtx.Err() != nil {
		ctxMapped := mapCheckContextError(runCtx.Err())
		if errors.Is(runErr, acp.ErrCleanupPending) {
			return -1, errors.Join(ctxMapped, acp.ErrCleanupPending)
		}
		return -1, ctxMapped
	}
	if runErr != nil {
		return -1, fmt.Errorf("%w: %w", ErrDeliveryCheckLaunch, runErr)
	}
	if res.Signaled || res.ExitCode < 0 {
		return -1, fmt.Errorf("%w: terminated by signal", ErrDeliveryCheckLaunch)
	}
	return res.ExitCode, nil
}

func resolveEphemeralCheckBaseDir(protected []string) string {
	const fallback = "/tmp"
	raw := os.TempDir()
	absDir, err := filepath.Abs(raw)
	if err != nil || !filepath.IsAbs(absDir) || pathWithinAnyRoot(protected, absDir) {
		return fallback
	}
	if resolved, evalErr := filepath.EvalSymlinks(absDir); evalErr == nil && resolved != "" {
		if pathWithinAnyRoot(protected, resolved) {
			return fallback
		}
		return resolved
	}
	return absDir
}

func createEphemeralCheckDirs(protected []string) (root, home, tmp string, err error) {
	baseDir := resolveEphemeralCheckBaseDir(protected)
	root, err = os.MkdirTemp(baseDir, "artel-check-*")
	if err != nil && baseDir != "/tmp" {
		root, err = os.MkdirTemp("/tmp", "artel-check-*")
	}
	if err != nil {
		return "", "", "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(root); evalErr == nil && filepath.IsAbs(resolved) {
		root = resolved
	}
	// #nosec G302 -- Ephemeral private directory requires 0700 owner permissions.
	if err = os.Chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return "", "", "", err
	}
	home = filepath.Join(root, "home")
	tmp = filepath.Join(root, "tmp")
	if err = os.Mkdir(home, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return "", "", "", err
	}
	if err = os.Mkdir(tmp, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return "", "", "", err
	}
	return root, home, tmp, nil
}

func buildDeliveryCheckEnv(privateHome, privateTmp string) []string {
	return []string{
		"HOME=" + privateHome,
		"TMPDIR=" + privateTmp,
		"PATH=" + deliveryCheckFixedPath,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
	}
}

func killCmdProcessGroup(cmd *exec.Cmd) func() error {
	return func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

func mapCheckContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w: %w", ErrDeliveryCheckTimeout, context.DeadlineExceeded, &domain.Error{
			Code:    "timeout",
			Message: "delivery unit check timed out",
		})
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return err
}
