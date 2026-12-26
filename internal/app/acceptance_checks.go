package app

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	acceptanceArchiveMaxBytes       = 128 << 20 // 128 MiB clean source snapshot cap
	acceptanceArchiveMaxEntries     = 20000
	acceptanceCheckMaxFSizeBytes    = 256 << 20 // 256 MiB file size cap inside sandbox
	acceptanceCheckMaxOpenFiles     = 1024
	acceptanceCheckMaxOutputBytes   = 4096
	acceptanceCheckMaxSummaryLength = 240
)

var (
	// lookupAcceptanceBwrapBin can be overridden in unit tests to verify
	// fail-closed unavailable behavior when bubblewrap is absent.
	lookupAcceptanceBwrapBin = findTrustedBwrapBinary
)

func findTrustedBwrapBinary() (string, error) {
	for _, dir := range filepath.SplitList(local.TrustedSystemPATH) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, "bwrap")
		info, err := os.Stat(cand)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		resolved, err := filepath.EvalSymlinks(cand)
		if err != nil {
			continue
		}
		return resolved, nil
	}
	return "", errors.New("bwrap executable not found in trusted system PATH")
}

func findTrustedPrlimitBinary() string {
	for _, dir := range filepath.SplitList(local.TrustedSystemPATH) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, "prlimit")
		info, err := os.Stat(cand)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(cand); err == nil {
			return resolved
		}
	}
	return ""
}

func (w *ACPWorkers) runAcceptanceCheck(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	claimed *store.ClaimedAcceptanceCheck,
	rawCfg *acp.DeliveryChecksConfig,
	lock *os.File,
) error {
	if err := w.checkAdmission(); err != nil {
		return err
	}
	finish, runErr := w.executeClaimedAcceptanceCheck(ctx, snap, claimed, rawCfg, lock)
	if ctx.Err() != nil {
		// On daemon shutdown leave the row running for startup recovery -> interrupted.
		return nil
	}
	if errors.Is(runErr, acp.ErrCleanupPending) {
		return runErr
	}
	if err := w.checkAdmission(); err != nil {
		return err
	}
	_, err := w.Database.FinishAcceptanceCheck(ctx, claimed, finish)
	if errors.Is(err, store.ErrAcceptanceCheckClaimMismatch) {
		return nil
	}
	return err
}

func (w *ACPWorkers) executeClaimedAcceptanceCheck(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	claimed *store.ClaimedAcceptanceCheck,
	rawCfg *acp.DeliveryChecksConfig,
	lock *os.File,
) (store.AcceptanceCheckFinish, error) {
	projChecks, ok := snap.DeliveryChecks[claimed.ProjectID]
	if !ok {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: fmt.Sprintf("acceptance check profile %q is not configured for this project", claimed.Run.Profile),
		}, nil
	}
	spec, ok := projChecks.Checks[claimed.Run.Profile]
	if !ok || !acp.ValidDeliveryCheckCommand(spec.Command) {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: fmt.Sprintf("acceptance check profile %q is missing or invalid", claimed.Run.Profile),
		}, nil
	}
	gitBin, err := (&TrustedDeliveryUnitCheckRunner{}).resolveTrustedGit()
	if err != nil {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: "trusted git executable unavailable",
		}, nil
	}
	if reason, bindErr := w.verifyAcceptanceCheckBinding(ctx, claimed, rawCfg); bindErr != nil {
		return store.AcceptanceCheckFinish{}, bindErr
	} else if reason != "" {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: reason,
		}, nil
	}
	protected, err := collectProtectedRepoRoots(ctx, gitBin, claimed.ProjectRoot, claimed.Workspace.WorktreePath, claimed.Workspace.RepoCommonDir)
	if err != nil {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: "project repository roots could not be verified",
		}, nil
	}
	if w.Paths.DataDir != "" {
		protected = append(protected, filepath.Clean(w.Paths.DataDir))
	}
	if w.Paths.TokenFile != "" {
		protected = append(protected, filepath.Clean(w.Paths.TokenFile))
	}
	timeout := projChecks.Timeout
	if timeout <= 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	return RunIsolatedAcceptanceCheck(ctx, IsolatedAcceptanceCheckInput{
		GitBin:        gitBin,
		RepoDir:       claimed.Workspace.WorktreePath,
		RepoCommonDir: claimed.Workspace.RepoCommonDir,
		Revision:      claimed.Run.Revision,
		CheckID:       claimed.Run.CheckID,
		CheckKind:     claimed.Run.Kind,
		Profile:       claimed.Run.Profile,
		Command:       spec.Command,
		Isolation:     spec.Isolation,
		Timeout:       timeout,
		Protected:     protected,
		CleanupLock:   lock,
	})
}

func (w *ACPWorkers) verifyAcceptanceCheckBinding(
	ctx context.Context,
	claimed *store.ClaimedAcceptanceCheck,
	rawCfg *acp.DeliveryChecksConfig,
) (string, error) {
	if w.Database == nil {
		return "", nil
	}
	binding, bound, err := w.Database.ProjectACPBinding(ctx, claimed.ProjectID)
	if err != nil {
		return "", err
	}
	if !bound {
		return "", nil
	}
	if binding.CanonicalRoot != claimed.ProjectRoot ||
		binding.RepoCommonDir != claimed.Workspace.RepoCommonDir ||
		acp.VerifyDeliveryChecksProfileBinding(rawCfg, binding) != nil {
		return "bound check profile or repository identity changed before dispatch", nil
	}
	_, matched, repoErr := verifyLiveBoundRepo(ctx, claimed.ProjectRoot, binding)
	if repoErr != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "bound project repository could not be verified before check dispatch", nil
	}
	if !matched {
		return "bound project repository identity changed before check dispatch", nil
	}
	return "", nil
}

// IsolatedAcceptanceCheckInput describes one owner-configured check run against
// a pinned Git revision via an external trusted verifier (default) or an
// opt-in empty-root bubblewrap sandbox ("bwrap").
type IsolatedAcceptanceCheckInput struct {
	GitBin        string
	RepoDir       string
	RepoCommonDir string
	Revision      string
	CheckID       string
	CheckKind     domain.AcceptanceCheckKind
	Profile       string
	Command       []string
	Isolation     string
	Timeout       time.Duration
	Protected     []string
	CleanupLock   *os.File
}

// RunIsolatedAcceptanceCheck exports an independent clean source snapshot of
// in.Revision (without .git), prepares private ephemeral HOME/TMPDIR/TMPDB
// directories with a token-free environment, enforces time and resource limits,
// and executes the owner-configured verifier either directly as an external
// trusted verifier (default / "external") or inside an empty-root bubblewrap
// sandbox ("bwrap", failing closed as unavailable when bwrap is absent).
func RunIsolatedAcceptanceCheck(ctx context.Context, in IsolatedAcceptanceCheckInput) (store.AcceptanceCheckFinish, error) {
	if len(in.Command) == 0 {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "empty check command"}, nil
	}
	if !acp.ValidDeliveryCheckIsolation(in.Isolation) {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "unsupported check isolation mode"}, nil
	}
	useBwrap := in.Isolation == acp.DeliveryCheckIsolationBwrap
	var bwrapBin string
	if useBwrap {
		var err error
		bwrapBin, err = lookupAcceptanceBwrapBin()
		if err != nil {
			return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "isolated check sandbox (bwrap) unavailable"}, nil
		}
	}
	if in.GitBin == "" {
		var err error
		in.GitBin, err = (&TrustedDeliveryUnitCheckRunner{}).resolveTrustedGit()
		if err != nil {
			return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "trusted git executable unavailable"}, nil
		}
	}
	stableExec, err := resolveVerifiedCheckExecutable(in.Command[0], in.Protected, in.RepoCommonDir)
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "configured check executable unavailable or inside protected root"}, nil
	}
	sandboxRoot, workDir, homeDir, tmpDir, tmpDBDir, err := createAcceptanceSandboxDirs(in.Protected)
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "failed to prepare isolated check directories"}, nil
	}
	defer func() { _ = os.RemoveAll(sandboxRoot) }()

	if err := exportCleanRevisionSnapshot(ctx, in.GitBin, in.RepoDir, in.Revision, workDir); err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckError, Summary: "failed to export pinned revision snapshot"}, nil
	}

	timeout := in.Timeout
	if timeout <= 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	runCmd, runDir, runEnv, err := prepareAcceptanceCheckCommand(useBwrap, bwrapBin, stableExec, in, sandboxRoot, workDir, homeDir, tmpDir, tmpDBDir, timeout)
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: err.Error()}, nil
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, runErr := acp.RunSupervisedCommand(runCtx, acp.SupervisedCommand{
		Command:        runCmd,
		Dir:            runDir,
		Env:            runEnv,
		MaxStdoutBytes: acceptanceCheckMaxOutputBytes,
		MaxStderrBytes: acceptanceCheckMaxOutputBytes,
		CleanupLock:    in.CleanupLock,
	})
	if ctx.Err() != nil {
		return store.AcceptanceCheckFinish{}, ctx.Err()
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckTimedOut,
			Summary: fmt.Sprintf("check %s timed out after %s", in.CheckID, timeout.Round(time.Second)),
		}, runErr
	}
	if runErr != nil {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckError,
			Summary: sanitizeAcceptanceDiagnostic(fmt.Sprintf("check %s execution failed", in.CheckID), res.Stderr, res.Stdout, sandboxRoot),
		}, runErr
	}
	if res.Signaled || res.ExitCode < 0 {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckError,
			Summary: sanitizeAcceptanceDiagnostic(fmt.Sprintf("check %s terminated by signal", in.CheckID), res.Stderr, res.Stdout, sandboxRoot),
		}, nil
	}
	exitCode := res.ExitCode
	if exitCode == 0 {
		return store.AcceptanceCheckFinish{
			State:    domain.AcceptanceCheckPassed,
			ExitCode: &exitCode,
			Summary:  sanitizeAcceptanceDiagnostic(fmt.Sprintf("check %s passed", in.CheckID), res.Stdout, nil, sandboxRoot),
		}, nil
	}
	return store.AcceptanceCheckFinish{
		State:    domain.AcceptanceCheckFailed,
		ExitCode: &exitCode,
		Summary:  sanitizeAcceptanceDiagnostic(fmt.Sprintf("check %s failed (exit %d)", in.CheckID, exitCode), res.Stderr, res.Stdout, sandboxRoot),
	}, nil
}

func createAcceptanceSandboxDirs(protected []string) (root, work, home, tmp, tmpDB string, err error) {
	baseDir := resolveEphemeralCheckBaseDir(protected)
	root, err = os.MkdirTemp(baseDir, "artel-accept-*")
	if err != nil && baseDir != "/tmp" {
		root, err = os.MkdirTemp("/tmp", "artel-accept-*")
	}
	if err != nil {
		return "", "", "", "", "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(root); evalErr == nil && filepath.IsAbs(resolved) {
		root = resolved
	}
	// #nosec G302 -- Ephemeral sandbox staging directory requires 0700 owner permissions.
	if err = os.Chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return "", "", "", "", "", err
	}
	work = filepath.Join(root, "work")
	home = filepath.Join(root, "home")
	tmp = filepath.Join(root, "tmp")
	tmpDB = filepath.Join(root, "tmpdb")
	for _, dir := range []string{work, home, tmp, tmpDB} {
		if err = os.Mkdir(dir, 0o700); err != nil {
			_ = os.RemoveAll(root)
			return "", "", "", "", "", err
		}
	}
	return root, work, home, tmp, tmpDB, nil
}

func exportCleanRevisionSnapshot(ctx context.Context, gitBin, repoDir, revision, destDir string) error {
	archiveCtx, cancel := context.WithTimeout(ctx, deliveryCheckGitTimeout)
	defer cancel()
	// #nosec G204 -- trusted absolute git binary exporting a verified hex commit SHA
	cmd := exec.CommandContext(archiveCtx, gitBin, "-C", repoDir, "archive", "--format=tar", revision)
	cmd.Env = []string{
		"PATH=" + local.TrustedSystemPATH,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	extractErr := extractSafeTarSnapshot(stdout, destDir)
	waitErr := cmd.Wait()
	if extractErr != nil {
		return extractErr
	}
	return waitErr
}

func extractSafeTarSnapshot(r io.Reader, destDir string) error {
	tr := tar.NewReader(r)
	var totalBytes int64
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		entries++
		if entries > acceptanceArchiveMaxEntries {
			return errors.New("revision snapshot exceeds file entry limit")
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		if err := extractSafeTarEntry(tr, hdr, destDir, &totalBytes); err != nil {
			return err
		}
	}
}

func validateTarEntryTarget(destDir, name string) (string, bool, error) {
	clean := filepath.Clean(name)
	if clean == "." || clean == "" {
		return "", true, nil
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", false, errors.New("invalid archive entry path")
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git"+string(os.PathSeparator)) {
		return "", false, errors.New("archive must not contain .git metadata")
	}
	// #nosec G305 -- clean is verified relative without traversal and checked with within(destDir, target) below
	target := filepath.Join(destDir, clean)
	if !within(destDir, target) {
		return "", false, errors.New("archive entry escapes destination")
	}
	return target, false, nil
}

func extractSafeTarEntry(tr *tar.Reader, hdr *tar.Header, destDir string, totalBytes *int64) error {
	target, skip, err := validateTarEntryTarget(destDir, hdr.Name)
	if err != nil || skip {
		return err
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return os.MkdirAll(target, 0o700)
	case tar.TypeReg:
		return extractTarRegularFile(tr, hdr, target, totalBytes)
	case tar.TypeSymlink:
		return extractTarSymlink(destDir, target, hdr.Linkname)
	default:
		return errors.New("unsupported tar entry type in revision snapshot")
	}
}

func extractTarRegularFile(tr *tar.Reader, hdr *tar.Header, target string, totalBytes *int64) error {
	if hdr.Size < 0 || *totalBytes+hdr.Size > acceptanceArchiveMaxBytes {
		return errors.New("revision snapshot exceeds size limit")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	maskedMode := uint32(hdr.Mode & 0o755)
	mode := os.FileMode(maskedMode)
	if mode&0o600 == 0 {
		mode |= 0o600
	}
	// #nosec G304 -- target verified within ephemeral destDir
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(tr, hdr.Size+1))
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n != hdr.Size {
		return errors.New("unexpected archive entry size")
	}
	*totalBytes += n
	return nil
}

func extractTarSymlink(destDir, target, linkTarget string) error {
	if filepath.IsAbs(linkTarget) {
		return errors.New("absolute symlink disallowed in snapshot")
	}
	// #nosec G305 -- linkTarget is verified relative and checked with within(destDir, resolved) immediately below
	resolved := filepath.Clean(filepath.Join(filepath.Dir(target), linkTarget))
	if !within(destDir, resolved) {
		return errors.New("symlink escapes snapshot destination")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	return os.Symlink(linkTarget, target)
}

func prepareAcceptanceCheckCommand(
	useBwrap bool,
	bwrapBin, stableExec string,
	in IsolatedAcceptanceCheckInput,
	sandboxRoot, workDir, homeDir, tmpDir, tmpDBDir string,
	timeout time.Duration,
) (cmd []string, dir string, env []string, err error) {
	if useBwrap {
		cmd, err = buildEmptyRootBwrapCommand(bwrapBin, stableExec, in.Command[1:], in, workDir, homeDir, tmpDir, tmpDBDir, timeout)
		return cmd, sandboxRoot, []string{"PATH=" + local.TrustedSystemPATH}, err
	}
	if prlimitBin := findTrustedPrlimitBinary(); prlimitBin != "" {
		cpuSec := max(int(timeout.Seconds()), 1)
		cmd = append(cmd,
			prlimitBin,
			"--cpu="+strconv.Itoa(cpuSec),
			"--fsize="+strconv.Itoa(acceptanceCheckMaxFSizeBytes),
			"--nofile="+strconv.Itoa(acceptanceCheckMaxOpenFiles),
			"--",
		)
	}
	cmd = append(cmd, stableExec)
	cmd = append(cmd, in.Command[1:]...)
	env = []string{
		"PATH=" + local.TrustedSystemPATH,
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"ARTEL_CHECK_WORKDIR=" + workDir,
		"ARTEL_CHECK_TMPDB_DIR=" + tmpDBDir,
		"ARTEL_CHECK_REVISION=" + in.Revision,
		"ARTEL_CHECK_ID=" + in.CheckID,
		"ARTEL_CHECK_KIND=" + string(in.CheckKind),
		"ARTEL_CHECK_PROFILE=" + in.Profile,
	}
	return cmd, workDir, env, nil
}

func buildEmptyRootBwrapCommand(
	bwrapBin, stableExec string,
	rawArgs []string,
	in IsolatedAcceptanceCheckInput,
	workDir, homeDir, tmpDir, tmpDBDir string,
	timeout time.Duration,
) ([]string, error) {
	args := []string{
		bwrapBin,
		"--unshare-all",
		"--die-with-parent",
		"--new-session",
		"--clearenv",
		"--tmpfs", "/",
		"--ro-bind", "/usr", "/usr",
	}
	for _, sysPath := range []string{"/bin", "/lib", "/lib64", "/sbin"} {
		info, err := os.Lstat(sysPath)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if target, rErr := os.Readlink(sysPath); rErr == nil {
				args = append(args, "--symlink", target, sysPath)
			}
		} else if info.IsDir() {
			args = append(args, "--ro-bind", sysPath, sysPath)
		}
	}
	for _, etcPath := range []string{
		"/etc/ld.so.cache",
		"/etc/ld.so.conf",
		"/etc/ld.so.conf.d",
		"/etc/alternatives",
		"/etc/ssl/certs",
		"/etc/ca-certificates",
		"/etc/localtime",
		"/etc/hosts",
		"/etc/passwd",
		"/etc/group",
	} {
		args = append(args, "--ro-bind-try", etcPath, etcPath)
	}
	args = append(args,
		"--proc", "/proc",
		"--dev", "/dev",
		"--dir", "/work",
		"--dir", "/home/check",
		"--dir", "/tmp",
		"--dir", "/tmpdb",
		"--dir", "/verifier",
		"--bind", workDir, "/work",
		"--bind", homeDir, "/home/check",
		"--bind", tmpDir, "/tmp",
		"--bind", tmpDBDir, "/tmpdb",
		"--chdir", "/work",
		"--setenv", "PATH", "/usr/bin:/bin",
		"--setenv", "HOME", "/home/check",
		"--setenv", "TMPDIR", "/tmp",
		"--setenv", "ARTEL_CHECK_WORKDIR", "/work",
		"--setenv", "ARTEL_CHECK_TMPDB_DIR", "/tmpdb",
		"--setenv", "ARTEL_CHECK_REVISION", in.Revision,
		"--setenv", "ARTEL_CHECK_ID", in.CheckID,
		"--setenv", "ARTEL_CHECK_KIND", string(in.CheckKind),
		"--setenv", "ARTEL_CHECK_PROFILE", in.Profile,
	)

	execInside := stableExec
	if !within("/usr", stableExec) {
		execInside = "/verifier/check"
		args = append(args, "--ro-bind", stableExec, execInside)
	}
	args = append(args, "--")
	if prlimitBin := findTrustedPrlimitBinary(); prlimitBin != "" && within("/usr", prlimitBin) {
		cpuSec := max(int(timeout.Seconds()), 1)
		args = append(args,
			prlimitBin,
			"--cpu="+strconv.Itoa(cpuSec),
			"--fsize="+strconv.Itoa(acceptanceCheckMaxFSizeBytes),
			"--nofile="+strconv.Itoa(acceptanceCheckMaxOpenFiles),
			"--",
		)
	}
	args = append(args, execInside)
	args = append(args, rawArgs...)
	return args, nil
}

func sanitizeAcceptanceDiagnostic(prefix string, primary, secondary []byte, stripRoot string) string {
	raw := strings.TrimSpace(string(primary))
	if raw == "" && len(secondary) > 0 {
		raw = strings.TrimSpace(string(secondary))
	}
	if raw == "" {
		return prefix
	}
	if stripRoot != "" {
		raw = strings.ReplaceAll(raw, stripRoot, "<sandbox>")
	}
	lines := strings.Split(raw, "\n")
	last := ""
	for i := len(lines) - 1; i >= 0; i-- {
		cand := strings.TrimSpace(lines[i])
		if cand != "" {
			last = cand
			break
		}
	}
	if last == "" {
		return prefix
	}
	var b strings.Builder
	for _, r := range last {
		if r == '\r' || r == '\n' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsPrint(r) && utf8.ValidRune(r) {
			b.WriteRune(r)
		}
	}
	clean := strings.TrimSpace(b.String())
	if clean == "" {
		return prefix
	}
	combined := prefix + ": " + clean
	if len(combined) > acceptanceCheckMaxSummaryLength {
		combined = combined[:acceptanceCheckMaxSummaryLength]
	}
	return combined
}
