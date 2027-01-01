package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
)

const (
	defaultDeliveryCheckTimeout = time.Duration(acp.DefaultDeliveryCheckTimeoutSeconds) * time.Second
	deliveryCheckGitTimeout     = 10 * time.Second
	deliveryCheckWaitDelay      = time.Second
	deliveryCheckFixedPath      = local.TrustedSystemPATH
	maxExecutableSymlinkDepth   = 40
)

var (
	// ErrDeliveryCheckLaunch reports that a configured trusted check or git
	// binary could not be resolved or started safely.
	ErrDeliveryCheckLaunch = errors.New("delivery check failed to launch")

	// ErrDeliveryCheckTimeout reports that a trusted check helper exceeded its
	// timeout budget.
	ErrDeliveryCheckTimeout = errors.New("delivery check timed out")
)

// DeliveryUnitCheckSpec defines one owner-configured trusted local check with a
// fixed argument vector (never executed through a shell).
type DeliveryUnitCheckSpec struct {
	Command       []string
	Isolation     string
	RequiredTools []string
	RequiredPaths []string
}

// ProjectDeliveryChecks binds named trusted local checks and the active default
// check to a single project UUID.
type ProjectDeliveryChecks struct {
	Default string
	Timeout time.Duration
	Checks  map[string]DeliveryUnitCheckSpec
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
				Command:       append([]string(nil), chk.Command...),
				Isolation:     chk.Isolation,
				RequiredTools: append([]string(nil), chk.RequiredTools...),
				RequiredPaths: append([]string(nil), chk.RequiredPaths...),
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

func resolveTrustedGitBinary() (string, error) {
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return "", fmt.Errorf("%w: trusted git binary unavailable", ErrDeliveryCheckLaunch)
	}
	return gitBin, nil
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
			if info.IsDir() && local.DirectoryBelongsToGitCommonDir(next, commonDir, commonInfo) {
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
			return "", domain.Conflict("checkout git common-dir verification failed")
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
	roots := repositoryBoundaryRoots(projectRoot, commonDir, workdir)
	if commonDir == "" {
		return deduplicateCleanPaths(roots), nil
	}
	inspectDir := workdir
	if inspectDir == "" {
		inspectDir = projectRoot
	} else if projectRoot != "" {
		if _, err := os.Stat(filepath.Join(inspectDir, ".git")); err != nil {
			inspectDir = projectRoot
		}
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
		return nil, mapGitVerifyError(err, "checkout worktree verification failed")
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

func mapGitVerifyError(err error, fallback string) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return mapCheckContextError(err)
	}
	return domain.Conflict(fallback)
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
			Message: "delivery check timed out",
		})
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return err
}
