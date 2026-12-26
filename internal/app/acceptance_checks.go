package app

import (
	"bufio"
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

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	acceptanceSnapshotMaxBytes    = 128 << 20 // 128 MiB clean source snapshot cap
	acceptanceSnapshotMaxEntries  = 20000
	acceptanceCheckMaxMemoryBytes = 4 << 30 // 4 GiB RLIMIT_AS cap
	acceptanceCheckMaxFSizeBytes  = 256 << 20
	acceptanceCheckMaxOpenFiles   = 1024
	acceptanceCheckMaxOutputBytes = 4096
)

var (
	// Test seams for fail-closed unavailable verification.
	lookupAcceptanceBwrapBin   = findTrustedBwrapBinary
	lookupAcceptancePrlimitBin = findTrustedPrlimitBinary
)

func findTrustedSystemBinary(name string) (string, error) {
	for _, dir := range filepath.SplitList(local.TrustedSystemPATH) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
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
	return "", fmt.Errorf("%s executable not found in trusted system PATH", name)
}

func findTrustedBwrapBinary() (string, error) {
	return findTrustedSystemBinary("bwrap")
}

func findTrustedPrlimitBinary() (string, error) {
	return findTrustedSystemBinary("prlimit")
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

// RunIsolatedAcceptanceCheck exports an exact raw Git tree snapshot of
// in.Revision via ls-tree + cat-file --batch (bypassing .gitattributes
// export-ignore/export-subst, smudge filters, and replace refs, without .git),
// enforces mandatory prlimit resource caps fail-closed, prepares private
// ephemeral HOME/TMPDIR/TMPDB directories with a token-free environment, and
// runs the owner-configured verifier in external mode (default) or strict
// empty-root bwrap mode (failing closed as unavailable when bwrap is absent).
// Summaries are strictly structured and never copy raw stdout/stderr into
// channel messages or API outcomes.
func RunIsolatedAcceptanceCheck(ctx context.Context, in IsolatedAcceptanceCheckInput) (store.AcceptanceCheckFinish, error) {
	if len(in.Command) == 0 {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "empty check command"}, nil
	}
	if !acp.ValidDeliveryCheckIsolation(in.Isolation) {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "unsupported check isolation mode"}, nil
	}
	prlimitBin, err := lookupAcceptancePrlimitBin()
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "mandatory resource limiter (prlimit) unavailable"}, nil
	}
	useBwrap := in.Isolation == acp.DeliveryCheckIsolationBwrap
	var bwrapBin string
	if useBwrap {
		bwrapBin, err = lookupAcceptanceBwrapBin()
		if err != nil {
			return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "isolated check sandbox (bwrap) unavailable"}, nil
		}
		if !within("/usr", prlimitBin) {
			return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "mandatory resource limiter (prlimit) unavailable inside bwrap"}, nil
		}
	}
	if in.GitBin == "" {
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

	if err := exportExactRevisionTreeSnapshot(ctx, in.GitBin, in.RepoDir, in.Revision, workDir); err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckError, Summary: fmt.Sprintf("failed to export pinned revision snapshot (%s)", in.CheckID)}, nil
	}

	timeout := in.Timeout
	if timeout <= 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	runCmd, runDir, runEnv := prepareAcceptanceCheckCommand(useBwrap, bwrapBin, prlimitBin, stableExec, in, sandboxRoot, workDir, homeDir, tmpDir, tmpDBDir, timeout)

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
	return classifySupervisedAcceptanceOutcome(ctx, runCtx, in, timeout, res, runErr)
}

func classifySupervisedAcceptanceOutcome(
	parentCtx, runCtx context.Context,
	in IsolatedAcceptanceCheckInput,
	timeout time.Duration,
	res acp.SupervisedResult,
	runErr error,
) (store.AcceptanceCheckFinish, error) {
	if parentCtx.Err() != nil {
		return store.AcceptanceCheckFinish{}, parentCtx.Err()
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckTimedOut,
			Summary: fmt.Sprintf("check %s (%s) timed out after %s (profile %s)", in.CheckID, in.CheckKind, timeout.Round(time.Second), in.Profile),
		}, runErr
	}
	if runErr != nil {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckError,
			Summary: fmt.Sprintf("check %s (%s) execution error (profile %s)", in.CheckID, in.CheckKind, in.Profile),
		}, runErr
	}
	if res.Signaled || res.ExitCode < 0 {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckError,
			Summary: fmt.Sprintf("check %s (%s) terminated by signal (profile %s)", in.CheckID, in.CheckKind, in.Profile),
		}, nil
	}
	exitCode := res.ExitCode
	if exitCode == 0 {
		return store.AcceptanceCheckFinish{
			State:    domain.AcceptanceCheckPassed,
			ExitCode: &exitCode,
			Summary:  fmt.Sprintf("check %s (%s) passed (profile %s)", in.CheckID, in.CheckKind, in.Profile),
		}, nil
	}
	return store.AcceptanceCheckFinish{
		State:    domain.AcceptanceCheckFailed,
		ExitCode: &exitCode,
		Summary:  fmt.Sprintf("check %s (%s) failed with exit %d (profile %s)", in.CheckID, in.CheckKind, exitCode, in.Profile),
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

type gitTreeEntry struct {
	mode string
	kind string
	oid  string
	path string
}

func safeGitEnv() []string {
	return []string{
		"PATH=" + local.TrustedSystemPATH,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
}

// exportExactRevisionTreeSnapshot materializes the exact raw Git tree of
// revision using --no-replace-objects ls-tree -r -z and cat-file --batch,
// immune to .gitattributes export-ignore/export-subst, smudge filters, and
// replace refs. Gitlinks (submodules) fail closed.
func exportExactRevisionTreeSnapshot(ctx context.Context, gitBin, repoDir, revision, destDir string) error {
	exportCtx, cancel := context.WithTimeout(ctx, deliveryCheckGitTimeout)
	defer cancel()

	entries, err := listRawGitTreeEntries(exportCtx, gitBin, repoDir, revision)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	return materializeRawGitBlobs(exportCtx, gitBin, repoDir, destDir, entries)
}

func listRawGitTreeEntries(ctx context.Context, gitBin, repoDir, revision string) ([]gitTreeEntry, error) {
	// #nosec G204 -- trusted absolute git binary inspecting a verified hex SHA
	cmd := exec.CommandContext(ctx, gitBin, "--no-replace-objects", "-C", repoDir, "ls-tree", "-r", "-z", revision)
	cmd.Env = safeGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	records := bytes.Split(out, []byte{0})
	entries := make([]gitTreeEntry, 0, len(records))
	for _, rec := range records {
		if len(rec) == 0 {
			continue
		}
		if len(entries) >= acceptanceSnapshotMaxEntries {
			return nil, errors.New("revision snapshot exceeds file entry limit")
		}
		meta, relPath, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			return nil, errors.New("malformed ls-tree entry")
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 3 {
			return nil, errors.New("malformed ls-tree metadata")
		}
		entry := gitTreeEntry{
			mode: fields[0],
			kind: fields[1],
			oid:  fields[2],
			path: string(relPath),
		}
		if entry.mode == "160000" || entry.kind == "commit" {
			return nil, errors.New("gitlink/submodule entries are unsupported in acceptance check snapshots")
		}
		if entry.kind != "blob" {
			return nil, errors.New("unexpected non-blob git tree entry")
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func materializeRawGitBlobs(ctx context.Context, gitBin, repoDir, destDir string, entries []gitTreeEntry) error {
	var inBuf bytes.Buffer
	for _, e := range entries {
		inBuf.WriteString(e.oid)
		inBuf.WriteByte('\n')
	}
	// #nosec G204 -- trusted absolute git binary reading raw blobs by object ID
	cmd := exec.CommandContext(ctx, gitBin, "--no-replace-objects", "-C", repoDir, "cat-file", "--batch")
	cmd.Env = safeGitEnv()
	cmd.Stdin = &inBuf
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	readErr := readBatchBlobsIntoDir(stdout, destDir, entries)
	waitErr := cmd.Wait()
	if readErr != nil {
		return readErr
	}
	return waitErr
}

func readBatchBlobsIntoDir(r io.Reader, destDir string, entries []gitTreeEntry) error {
	br := bufio.NewReader(r)
	var totalBytes int64
	for _, e := range entries {
		headerLine, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		parts := strings.Fields(strings.TrimSpace(headerLine))
		if len(parts) != 3 || parts[0] != e.oid || parts[1] != "blob" {
			return errors.New("unexpected cat-file batch header")
		}
		size, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || size < 0 || totalBytes+size > acceptanceSnapshotMaxBytes {
			return errors.New("revision snapshot exceeds size limit")
		}
		if err := writeSnapshotBlobEntry(br, destDir, e, size); err != nil {
			return err
		}
		trailing, err := br.ReadByte()
		if err != nil || trailing != '\n' {
			return errors.New("malformed cat-file batch delimiter")
		}
		totalBytes += size
	}
	return nil
}

func writeSnapshotBlobEntry(r io.Reader, destDir string, e gitTreeEntry, size int64) error {
	target, skip, err := validateSnapshotPath(destDir, e.path)
	if err != nil || skip {
		return err
	}
	if e.mode == "120000" {
		linkBytes, err := io.ReadAll(io.LimitReader(r, size))
		if err != nil || int64(len(linkBytes)) != size {
			return errors.New("failed to read symlink blob")
		}
		return extractSnapshotSymlink(destDir, target, string(linkBytes))
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if e.mode == "100755" {
		mode = 0o700
	}
	// #nosec G304 -- target validated within ephemeral destDir by validateSnapshotPath
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(r, size))
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n != size {
		return errors.New("truncated blob read")
	}
	return nil
}

func validateSnapshotPath(destDir, name string) (string, bool, error) {
	clean := filepath.Clean(name)
	if clean == "." || clean == "" {
		return "", true, nil
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", false, errors.New("invalid snapshot entry path")
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git"+string(os.PathSeparator)) {
		return "", false, errors.New("snapshot must not contain .git metadata")
	}
	// #nosec G305 -- clean is verified relative without traversal and checked with within(destDir, target) below
	target := filepath.Join(destDir, clean)
	if !within(destDir, target) {
		return "", false, errors.New("snapshot entry escapes destination")
	}
	return target, false, nil
}

func extractSnapshotSymlink(destDir, target, linkTarget string) error {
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

func prlimitCommandPrefix(prlimitBin string, timeout time.Duration) []string {
	cpuSec := max(int(timeout.Seconds()), 1)
	return []string{
		prlimitBin,
		"--cpu=" + strconv.Itoa(cpuSec),
		"--as=" + strconv.FormatInt(acceptanceCheckMaxMemoryBytes, 10),
		"--fsize=" + strconv.Itoa(acceptanceCheckMaxFSizeBytes),
		"--nofile=" + strconv.Itoa(acceptanceCheckMaxOpenFiles),
		"--",
	}
}

func prepareAcceptanceCheckCommand(
	useBwrap bool,
	bwrapBin, prlimitBin, stableExec string,
	in IsolatedAcceptanceCheckInput,
	sandboxRoot, workDir, homeDir, tmpDir, tmpDBDir string,
	timeout time.Duration,
) (cmd []string, dir string, env []string) {
	if useBwrap {
		cmd = buildEmptyRootBwrapCommand(bwrapBin, prlimitBin, stableExec, in.Command[1:], in, workDir, homeDir, tmpDir, tmpDBDir, timeout)
		return cmd, sandboxRoot, []string{"PATH=" + local.TrustedSystemPATH}
	}
	cmd = append(prlimitCommandPrefix(prlimitBin, timeout), stableExec)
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
	return cmd, workDir, env
}

func buildEmptyRootBwrapCommand(
	bwrapBin, prlimitBin, stableExec string,
	rawArgs []string,
	in IsolatedAcceptanceCheckInput,
	workDir, homeDir, tmpDir, tmpDBDir string,
	timeout time.Duration,
) []string {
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
	args = append(args, prlimitCommandPrefix(prlimitBin, timeout)...)
	args = append(args, execInside)
	args = append(args, rawArgs...)
	return args
}
