package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	acceptanceSnapshotMaxBytes     = 128 << 20 // 128 MiB clean source snapshot cap
	acceptanceSnapshotMaxMetaBytes = 16 << 20  // 16 MiB ls-tree metadata stream cap
	acceptanceSnapshotMaxEntries   = 20000
	acceptanceSymlinkMaxExpansions = 40
	acceptanceSymlinkMaxPending    = 4096
	acceptanceCheckMaxMemoryBytes  = 4 << 30 // 4 GiB RLIMIT_AS cap
	acceptanceCheckMaxFSizeBytes   = 256 << 20
	acceptanceCheckMaxOpenFiles    = 1024
	acceptanceCheckMaxOutputBytes  = 4096
	acceptanceLaunchHelperName     = "artel-check-launch"
	acceptanceLaunchEntered        = "entered\n"
	acceptanceLaunchExecFailed     = "exec_failed\n"
)

func init() {
	if len(os.Args) >= 3 && filepath.Base(os.Args[0]) == acceptanceLaunchHelperName {
		runAcceptanceLaunchHelper(os.Args[1], os.Args[2:])
	}
}

func writeLaunchStatus(statusPath, val string) error {
	// #nosec G304,G703 -- private ephemeral status path passed directly by arteld
	f, err := os.OpenFile(statusPath, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, wErr := f.WriteString(val)
	cErr := f.Close()
	if wErr != nil {
		return wErr
	}
	return cErr
}

func runAcceptanceLaunchHelper(statusPath string, cmd []string) {
	if err := writeLaunchStatus(statusPath, acceptanceLaunchEntered); err != nil {
		os.Exit(126)
	}
	// #nosec G204,G702 -- trusted verifier executable verified by arteld before launch
	_ = syscall.Exec(cmd[0], cmd, os.Environ())
	_ = writeLaunchStatus(statusPath, acceptanceLaunchExecFailed)
	os.Exit(126)
}

var (
	// Test seams for fail-closed unavailable verification.
	lookupAcceptanceBwrapBin   = findTrustedBwrapBinary
	lookupAcceptancePrlimitBin = findTrustedPrlimitBinary
)

// AcceptanceCheckConfigDigest returns the canonical digest for a delivery check
// spec and effective timeout so admission and execution can pin the profile.
func AcceptanceCheckConfigDigest(spec DeliveryUnitCheckSpec, timeout time.Duration) string {
	return acceptanceCheckConfigDigest(spec, timeout)
}

func acceptanceCheckConfigDigest(spec DeliveryUnitCheckSpec, timeout time.Duration) string {
	if timeout <= 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	isolation := spec.Isolation
	if isolation == "" {
		isolation = acp.DeliveryCheckIsolationExternal
	}
	payload, _ := json.Marshal(struct {
		Command        []string `json:"command"`
		Isolation      string   `json:"isolation"`
		TimeoutSeconds int      `json:"timeout_seconds"`
	}{
		Command:        spec.Command,
		Isolation:      isolation,
		TimeoutSeconds: int(timeout.Seconds()),
	})
	h := sha256.New()
	_, _ = h.Write([]byte("artel.acceptance.check.v1\x00"))
	_, _ = h.Write(payload)
	return hex.EncodeToString(h.Sum(nil))
}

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
	if runErr != nil && finish.State == "" {
		return runErr
	}
	if err := w.checkAdmission(); err != nil {
		return err
	}
	var err error
	if claimed.CardID != "" {
		_, err = w.Database.FinishCardAcceptanceCheck(ctx, claimed, finish)
	} else {
		_, err = w.Database.FinishAcceptanceCheck(ctx, claimed, finish)
	}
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
	timeout := projChecks.Timeout
	if timeout <= 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	if claimed.Run.ConfigDigest != "" && claimed.Run.ConfigDigest != acceptanceCheckConfigDigest(spec, timeout) {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: fmt.Sprintf("acceptance check profile %q configuration changed after queuing", claimed.Run.Profile),
		}, nil
	}
	isArtifact := claimed.ArtifactDigest != ""
	var gitBin string
	if !isArtifact || claimed.Workspace.RepoCommonDir != "" {
		var err error
		gitBin, err = resolveTrustedGitBinary()
		if err != nil {
			return store.AcceptanceCheckFinish{
				State:   domain.AcceptanceCheckUnavailable,
				Summary: "trusted git executable unavailable",
			}, nil
		}
	}
	if reason, bindErr := w.verifyAcceptanceCheckBinding(ctx, snap, claimed, rawCfg); bindErr != nil {
		return store.AcceptanceCheckFinish{}, bindErr
	} else if reason != "" {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: reason,
		}, nil
	}
	var protected []string
	if claimed.Workspace.RepoCommonDir != "" {
		var err error
		protected, err = collectProtectedRepoRoots(ctx, gitBin, claimed.ProjectRoot, claimed.Workspace.WorktreePath, claimed.Workspace.RepoCommonDir)
		if err != nil {
			return store.AcceptanceCheckFinish{
				State:   domain.AcceptanceCheckUnavailable,
				Summary: "project repository roots could not be verified",
			}, nil
		}
	} else if claimed.ProjectRoot != "" {
		protected = []string{filepath.Clean(claimed.ProjectRoot)}
	}
	if w.Paths.DataDir != "" {
		protected = append(protected, filepath.Clean(w.Paths.DataDir))
	}
	if w.Paths.TokenFile != "" {
		protected = append(protected, filepath.Clean(w.Paths.TokenFile))
	}
	return runIsolatedAcceptanceCheck(ctx, isolatedAcceptanceCheckInput{
		GitBin:            gitBin,
		RepoDir:           claimed.Workspace.WorktreePath,
		RepoCommonDir:     claimed.Workspace.RepoCommonDir,
		Revision:          claimed.Run.Revision,
		ArtifactID:        claimed.ArtifactID,
		ArtifactDigest:    claimed.ArtifactDigest,
		ArtifactMediaType: claimed.ArtifactMediaType,
		ArtifactContent:   claimed.ArtifactContent,
		CheckID:           claimed.Run.CheckID,
		CheckKind:         claimed.Run.Kind,
		Profile:           claimed.Run.Profile,
		Command:           spec.Command,
		Isolation:         spec.Isolation,
		Timeout:           timeout,
		Protected:         protected,
		CleanupLock:       lock,
	})
}

func (w *ACPWorkers) verifyAcceptanceCheckBinding(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	claimed *store.ClaimedAcceptanceCheck,
	rawCfg *acp.DeliveryChecksConfig,
) (string, error) {
	if w.Database == nil {
		return "", nil
	}
	binding, bound, err := w.Database.DispatchProjectACPBinding(ctx, claimed.ProjectID, claimed.ProjectRoot)
	if errors.Is(err, store.ErrACPNoLongerReady) {
		return "project registration is archived or root changed before check dispatch", nil
	}
	if err != nil {
		return "", err
	}
	if snap != nil {
		if expected, expectedBound := snap.Resolved.BoundProjects[claimed.ProjectID]; expectedBound {
			if !bound || !sameProjectACPBinding(binding, expected) {
				return "bound check profile or project binding changed before dispatch", nil
			}
		}
	}
	if !bound {
		return "", nil
	}
	if binding.CanonicalRoot != claimed.ProjectRoot ||
		acp.VerifyDeliveryChecksProfileBinding(rawCfg, binding) != nil {
		return "bound check profile or repository identity changed before dispatch", nil
	}
	if binding.RepoCommonDir == "" {
		return "", nil
	}
	if claimed.Workspace.RepoCommonDir != "" && binding.RepoCommonDir != claimed.Workspace.RepoCommonDir {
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

// isolatedAcceptanceCheckInput describes one owner-configured check run against
// a pinned Git revision via an external trusted verifier (default) or an
// opt-in empty-root bubblewrap sandbox ("bwrap").
type isolatedAcceptanceCheckInput struct {
	GitBin            string
	RepoDir           string
	RepoCommonDir     string
	Revision          string
	ArtifactID        string
	ArtifactDigest    string
	ArtifactMediaType string
	ArtifactContent   string
	CheckID           string
	CheckKind         domain.AcceptanceCheckKind
	Profile           string
	Command           []string
	Isolation         string
	Timeout           time.Duration
	Protected         []string
	CleanupLock       *os.File
}

type acceptanceWrapperBins struct {
	useBwrap   bool
	bwrapBin   string
	prlimitBin string
	selfExe    string
}

func resolveAcceptanceWrapperBins(isolation string) (acceptanceWrapperBins, string) {
	prlimitBin, err := lookupAcceptancePrlimitBin()
	if err != nil {
		return acceptanceWrapperBins{}, "mandatory resource limiter (prlimit) unavailable"
	}
	selfExe, err := os.Executable()
	if err != nil {
		return acceptanceWrapperBins{}, "artel launcher executable unavailable"
	}
	if resolved, evalErr := filepath.EvalSymlinks(selfExe); evalErr == nil && filepath.IsAbs(resolved) {
		selfExe = resolved
	}
	useBwrap := isolation == acp.DeliveryCheckIsolationBwrap
	var bwrapBin string
	if useBwrap {
		bwrapBin, err = lookupAcceptanceBwrapBin()
		if err != nil {
			return acceptanceWrapperBins{}, "isolated check sandbox (bwrap) unavailable"
		}
		if !within("/usr", prlimitBin) {
			return acceptanceWrapperBins{}, "mandatory resource limiter (prlimit) unavailable inside bwrap"
		}
	}
	return acceptanceWrapperBins{
		useBwrap:   useBwrap,
		bwrapBin:   bwrapBin,
		prlimitBin: prlimitBin,
		selfExe:    selfExe,
	}, ""
}

// runIsolatedAcceptanceCheck exports an exact raw Git tree snapshot of
// in.Revision via streaming ls-tree + cat-file --batch (bypassing
// .gitattributes export-ignore/export-subst, smudge filters, and replace refs,
// without .git, rejecting conflicting paths and validating the complete
// resolved symlink graph before installing any symlinks), enforces mandatory
// prlimit resource caps fail-closed, verifies wrapper launch and execve via a
// dedicated Go helper, prepares private ephemeral HOME/TMPDIR/TMPDB
// directories with a token-free environment, and runs the owner-configured
// verifier in external mode (default) or strict empty-root bwrap mode (failing
// closed as unavailable when bwrap is absent or cannot initialize). Summaries
// are strictly structured and never copy raw stdout/stderr into channel
// messages or API outcomes.
func runIsolatedAcceptanceCheck(ctx context.Context, in isolatedAcceptanceCheckInput) (store.AcceptanceCheckFinish, error) {
	if len(in.Command) == 0 {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "empty check command"}, nil
	}
	if !acp.ValidDeliveryCheckIsolation(in.Isolation) {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "unsupported check isolation mode"}, nil
	}
	bins, binErrMsg := resolveAcceptanceWrapperBins(in.Isolation)
	if binErrMsg != "" {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: binErrMsg}, nil
	}
	var err error
	if in.ArtifactDigest == "" && in.GitBin == "" {
		in.GitBin, err = resolveTrustedGitBinary()
		if err != nil {
			return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "trusted git executable unavailable"}, nil
		}
	}
	stableExec, err := resolveVerifiedCheckExecutable(in.Command[0], in.Protected, in.RepoCommonDir)
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "configured check executable unavailable or inside protected root"}, nil
	}
	dirs, err := createAcceptanceSandboxDirs(in.Protected)
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "failed to prepare isolated check directories"}, nil
	}
	defer func() { _ = os.RemoveAll(dirs.root) }()

	if in.ArtifactDigest != "" {
		if err := materializeArtifactCheckInput(dirs.work, in); err != nil {
			return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckError, Summary: fmt.Sprintf("failed to materialize pinned artifact snapshot (%s)", in.CheckID)}, nil
		}
	} else if err := exportExactRevisionTreeSnapshot(ctx, in.GitBin, in.RepoDir, in.Revision, dirs.work); err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckError, Summary: fmt.Sprintf("failed to export pinned revision snapshot (%s)", in.CheckID)}, nil
	}

	timeout := in.Timeout
	if timeout <= 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	statusHostPath := filepath.Join(dirs.launch, "status")
	// Pre-open the regular status file FD before spawning the child so we read
	// from the original regular inode via bounded ReadAt afterward and never
	// reopen a path inside the writable launch dir (immune to FIFO/symlink swap).
	// #nosec G304 -- private ephemeral 0700 launch directory created by arteld
	statusFile, err := os.OpenFile(statusHostPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "failed to prepare isolated check status file"}, nil
	}
	defer func() { _ = statusFile.Close() }()

	reportHostPath := filepath.Join(dirs.report, "report.json")
	// Pre-open an isolated regular report file FD in a dedicated directory
	// separate from dirs.launch so verifiers can optionally emit a bounded
	// structured v1 failure report without touching the launch status dir.
	// #nosec G304 -- private ephemeral 0700 report directory created by arteld
	reportFile, err := os.OpenFile(reportHostPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "failed to prepare isolated check report file"}, nil
	}
	defer func() { _ = reportFile.Close() }()

	runCmd, runDir, runEnv, err := prepareAcceptanceCheckCommand(bins, stableExec, in, dirs, statusHostPath, reportHostPath, timeout)
	if err != nil {
		return store.AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, Summary: "failed to prepare isolated check launcher"}, nil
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
	return classifySupervisedAcceptanceOutcome(ctx, runCtx, in, timeout, statusFile, reportFile, res, runErr)
}

func readBoundedLaunchStatus(f *os.File) (string, bool) {
	if f == nil {
		return "", false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 32 {
		return "", false
	}
	var buf [32]byte
	n, err := f.ReadAt(buf[:info.Size()], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false
	}
	if int64(n) != info.Size() {
		return "", false
	}
	return string(buf[:n]), true
}

func classifySupervisedAcceptanceOutcome(
	parentCtx, runCtx context.Context,
	in isolatedAcceptanceCheckInput,
	timeout time.Duration,
	statusFile *os.File,
	reportFile *os.File,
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
	statusText, ok := readBoundedLaunchStatus(statusFile)
	if !ok {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: fmt.Sprintf("check %s (%s) isolation wrapper setup failed before verifier launch (profile %s)", in.CheckID, in.CheckKind, in.Profile),
		}, nil
	}
	if statusText != acceptanceLaunchEntered {
		return store.AcceptanceCheckFinish{
			State:   domain.AcceptanceCheckUnavailable,
			Summary: fmt.Sprintf("check %s (%s) verifier executable failed to launch (profile %s)", in.CheckID, in.CheckKind, in.Profile),
		}, nil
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
	baseSummary := fmt.Sprintf("check %s (%s) failed with exit %d (profile %s)", in.CheckID, in.CheckKind, exitCode, in.Profile)
	fin := store.AcceptanceCheckFinish{
		State:    domain.AcceptanceCheckFailed,
		ExitCode: &exitCode,
		Summary:  baseSummary,
	}
	if structuredSummary, findings, ok := readBoundedStructuredCheckReport(reportFile, baseSummary); ok {
		fin.Summary = structuredSummary
		fin.Findings = findings
	}
	return fin, nil
}

const (
	acceptanceCheckReportMaxBytes     = 16 * 1024
	acceptanceCheckReportMaxCases     = 8
	acceptanceCheckReportMaxSummary   = 240
	acceptanceCheckReportMaxName      = 120
	acceptanceCheckReportMaxCategory  = 48
	acceptanceCheckReportMaxMessage   = 240
	acceptanceCheckReportMaxReproduce = 200
	acceptanceCheckSummaryMaxBytes    = 1024
)

type structuredCheckReportV1 struct {
	Version     int                       `json:"version"`
	Summary     string                    `json:"summary,omitempty"`
	FailedCases []structuredCheckFailCase `json:"failed_cases"`
}

type structuredCheckFailCase struct {
	Name      string `json:"name"`
	Category  string `json:"category,omitempty"`
	Message   string `json:"message"`
	Reproduce string `json:"reproduce,omitempty"`
}

func readBoundedStructuredCheckReport(f *os.File, baseSummary string) (string, []domain.TechOpFinding, bool) {
	raw, ok := readBoundedRegularFileBytes(f, acceptanceCheckReportMaxBytes)
	if !ok {
		return "", nil, false
	}
	rep, ok := parseStructuredCheckReportV1(raw)
	if !ok {
		return "", nil, false
	}
	return formatStructuredCheckFailure(baseSummary, rep)
}

func readBoundedRegularFileBytes(f *os.File, maxBytes int64) ([]byte, bool) {
	if f == nil || maxBytes <= 0 {
		return nil, false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
		return nil, false
	}
	buf := make([]byte, maxBytes+1)
	n, err := f.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	}
	if n <= 0 || int64(n) > maxBytes {
		return nil, false
	}
	return buf[:n], true
}

func parseStructuredCheckReportV1(raw []byte) (structuredCheckReportV1, bool) {
	if len(raw) == 0 || len(raw) > acceptanceCheckReportMaxBytes || !utf8.Valid(raw) {
		return structuredCheckReportV1{}, false
	}
	if !validateStrictCheckReportJSON(raw) {
		return structuredCheckReportV1{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rep structuredCheckReportV1
	if err := dec.Decode(&rep); err != nil {
		return structuredCheckReportV1{}, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return structuredCheckReportV1{}, false
	}
	if rep.Version != 1 || len(rep.FailedCases) == 0 || len(rep.FailedCases) > acceptanceCheckReportMaxCases {
		return structuredCheckReportV1{}, false
	}
	if rep.Summary != "" {
		cleanSummary, ok := sanitizeStructuredReportField(rep.Summary, acceptanceCheckReportMaxSummary)
		if !ok {
			return structuredCheckReportV1{}, false
		}
		rep.Summary = cleanSummary
	}
	seen := make(map[string]struct{}, len(rep.FailedCases))
	for i := range rep.FailedCases {
		fc, ok := sanitizeStructuredFailCase(rep.FailedCases[i], seen)
		if !ok {
			return structuredCheckReportV1{}, false
		}
		rep.FailedCases[i] = fc
	}
	return rep, true
}

func validateStrictCheckReportJSON(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	seenTop := make(map[string]bool, 3)
	for dec.More() {
		kTok, err := dec.Token()
		key, ok := kTok.(string)
		if err != nil || !ok || seenTop[key] {
			return false
		}
		seenTop[key] = true
		switch key {
		case "version":
			vTok, err := dec.Token()
			if err != nil {
				return false
			}
			if _, ok := vTok.(json.Number); !ok {
				return false
			}
		case "summary":
			vTok, err := dec.Token()
			if err != nil {
				return false
			}
			if _, ok := vTok.(string); !ok {
				return false
			}
		case "failed_cases":
			if !validateStrictFailedCasesArray(dec) {
				return false
			}
		default:
			return false
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return false
	}
	_, err = dec.Token()
	return errors.Is(err, io.EOF)
}

func validateStrictFailedCasesArray(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return false
	}
	count := 0
	for dec.More() {
		count++
		if count > acceptanceCheckReportMaxCases || !validateStrictFailedCaseObject(dec) {
			return false
		}
	}
	endTok, err := dec.Token()
	return err == nil && endTok == json.Delim(']') && count > 0
}

func validateStrictFailedCaseObject(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool, 4)
	for dec.More() {
		kTok, err := dec.Token()
		key, ok := kTok.(string)
		if err != nil || !ok || seen[key] {
			return false
		}
		seen[key] = true
		switch key {
		case "name", "category", "message", "reproduce":
			vTok, err := dec.Token()
			if err != nil {
				return false
			}
			if _, ok := vTok.(string); !ok {
				return false
			}
		default:
			return false
		}
	}
	endTok, err := dec.Token()
	return err == nil && endTok == json.Delim('}')
}

func sanitizeStructuredFailCase(fc structuredCheckFailCase, seen map[string]struct{}) (structuredCheckFailCase, bool) {
	name, ok := sanitizeStructuredReportField(fc.Name, acceptanceCheckReportMaxName)
	if !ok || name == "" {
		return structuredCheckFailCase{}, false
	}
	if _, dup := seen[name]; dup {
		return structuredCheckFailCase{}, false
	}
	seen[name] = struct{}{}
	msg, ok := sanitizeStructuredReportField(fc.Message, acceptanceCheckReportMaxMessage)
	if !ok || msg == "" {
		return structuredCheckFailCase{}, false
	}
	cat := ""
	if fc.Category != "" {
		cat, ok = sanitizeStructuredReportField(fc.Category, acceptanceCheckReportMaxCategory)
		if !ok {
			return structuredCheckFailCase{}, false
		}
	}
	repro := ""
	if fc.Reproduce != "" {
		repro, ok = sanitizeStructuredReportField(fc.Reproduce, acceptanceCheckReportMaxReproduce)
		if !ok {
			return structuredCheckFailCase{}, false
		}
	}
	return structuredCheckFailCase{Name: name, Category: cat, Message: msg, Reproduce: repro}, true
}

func sanitizeStructuredReportField(s string, maxBytes int) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == 0 || r == 0x7f || (r < 0x20 && r != '\t' && r != '\n' && r != '\r') {
			return "", false
		}
		if r == '\t' || r == '\n' || r == '\r' || r == ' ' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	clean := strings.TrimSpace(b.String())
	if len(clean) > maxBytes || containsSensitiveCheckReportText(clean) {
		return "", false
	}
	return clean, true
}

func containsSensitiveCheckReportText(clean string) bool {
	lower := strings.ToLower(clean)
	for _, forbidden := range []string{
		"bearer ", "basic ", "/home/", "/root/", "artel_token", "authorization:",
		"password=", "passwd=", "secret=", "api_key=", "apikey=", "token=",
		"access_token=", "refresh_token=", "private_key", "-----begin ",
		"ghp_", "glpat-", "xoxb-", "xoxp-", "sk-",
		"?key=", "&key=", "?auth=", "&auth=", "?sig=", "&sig=", "?signature=", "&signature=",
	} {
		if strings.Contains(lower, forbidden) {
			return true
		}
	}
	return containsCredentialBearingURL(lower)
}

func containsCredentialBearingURL(lower string) bool {
	for start := 0; start < len(lower); {
		idx := strings.Index(lower[start:], "://")
		if idx < 0 {
			return false
		}
		authStart := start + idx + 3
		rest := lower[authStart:]
		end := strings.IndexAny(rest, "/?# \t")
		authority := rest
		if end >= 0 {
			authority = rest[:end]
		}
		if strings.Contains(authority, "@") {
			return true
		}
		start = authStart
	}
	return false
}

func formatStructuredCheckFailure(baseSummary string, rep structuredCheckReportV1) (string, []domain.TechOpFinding, bool) {
	findings := make([]domain.TechOpFinding, 0, len(rep.FailedCases))
	var b strings.Builder
	b.WriteString(baseSummary)
	if rep.Summary != "" {
		b.WriteString(" — ")
		b.WriteString(rep.Summary)
	}
	b.WriteString(":")
	for i, fc := range rep.FailedCases {
		title := fc.Name
		if fc.Category != "" {
			title = fmt.Sprintf("[%s] %s", fc.Category, fc.Name)
		}
		msg := fc.Message
		if fc.Reproduce != "" {
			msg = fmt.Sprintf("%s (reproduce: %s)", fc.Message, fc.Reproduce)
		}
		findings = append(findings, domain.TechOpFinding{
			Severity: "major",
			Title:    title,
			Message:  msg,
		})
		if i > 0 {
			b.WriteString(";")
		}
		fmt.Fprintf(&b, " %s: %s", title, msg)
	}
	return truncateUTF8AppBytes(b.String(), acceptanceCheckSummaryMaxBytes), findings, true
}

type acceptanceSandboxDirs struct {
	root   string
	work   string
	home   string
	tmp    string
	tmpDB  string
	launch string
	report string
}

func createAcceptanceSandboxDirs(protected []string) (acceptanceSandboxDirs, error) {
	baseDir := resolveEphemeralCheckBaseDir(protected)
	root, err := os.MkdirTemp(baseDir, "artel-accept-*")
	if err != nil && baseDir != "/tmp" {
		root, err = os.MkdirTemp("/tmp", "artel-accept-*")
	}
	if err != nil {
		return acceptanceSandboxDirs{}, err
	}
	if resolved, evalErr := filepath.EvalSymlinks(root); evalErr == nil && filepath.IsAbs(resolved) {
		root = resolved
	}
	// #nosec G302 -- Ephemeral sandbox staging directory requires 0700 owner permissions.
	if err = os.Chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return acceptanceSandboxDirs{}, err
	}
	dirs := acceptanceSandboxDirs{
		root:   root,
		work:   filepath.Join(root, "work"),
		home:   filepath.Join(root, "home"),
		tmp:    filepath.Join(root, "tmp"),
		tmpDB:  filepath.Join(root, "tmpdb"),
		launch: filepath.Join(root, "launch"),
		report: filepath.Join(root, "report"),
	}
	for _, dir := range []string{dirs.work, dirs.home, dirs.tmp, dirs.tmpDB, dirs.launch, dirs.report} {
		if err = os.Mkdir(dir, 0o700); err != nil {
			_ = os.RemoveAll(root)
			return acceptanceSandboxDirs{}, err
		}
	}
	return dirs, nil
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
		"GIT_NO_LAZY_FETCH=1",
	}
}

// exportExactRevisionTreeSnapshot materializes the exact raw Git tree of
// revision using streaming --no-replace-objects ls-tree -r -z and
// cat-file --batch, immune to .gitattributes export-ignore/export-subst,
// smudge filters, and replace refs. Conflicting paths, gitlinks (submodules),
// dangling symlinks, and any symlink resolving outside the snapshot root fail
// closed before any symlinks are installed on disk.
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
	regularFiles, dirs, err := validateTreeEntryPaths(destDir, entries)
	if err != nil {
		return err
	}
	return materializeRawGitBlobs(exportCtx, gitBin, repoDir, destDir, entries, regularFiles, dirs)
}

func validateTreeEntryPaths(destDir string, entries []gitTreeEntry) (regularFiles, dirs map[string]struct{}, err error) {
	seen := make(map[string]struct{}, len(entries))
	regularFiles = make(map[string]struct{}, len(entries))
	dirs = make(map[string]struct{})
	for _, e := range entries {
		_, cleanRel, skip, vErr := validateSnapshotPath(destDir, e.path)
		if vErr != nil {
			return nil, nil, vErr
		}
		if skip {
			return nil, nil, errors.New("invalid root snapshot entry path")
		}
		slashRel := filepath.ToSlash(cleanRel)
		if _, dup := seen[slashRel]; dup {
			return nil, nil, errors.New("duplicate path in revision snapshot")
		}
		seen[slashRel] = struct{}{}
		if e.mode != "120000" {
			regularFiles[slashRel] = struct{}{}
		}
		for dir := path.Dir(slashRel); dir != "." && dir != ""; dir = path.Dir(dir) {
			dirs[dir] = struct{}{}
		}
	}
	for p := range seen {
		if _, isDir := dirs[p]; isDir {
			return nil, nil, errors.New("conflicting file and directory path in revision snapshot")
		}
	}
	return regularFiles, dirs, nil
}

func listRawGitTreeEntries(ctx context.Context, gitBin, repoDir, revision string) ([]gitTreeEntry, error) {
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// #nosec G204 -- trusted absolute git binary inspecting a verified hex SHA
	cmd := exec.CommandContext(listCtx, gitBin, "--no-replace-objects", "-C", repoDir, "ls-tree", "-r", "-z", revision)
	cmd.Env = safeGitEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	entries, readErr := readRawGitTreeStream(stdout)
	if readErr != nil {
		cancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return nil, readErr
	}
	if err := cmd.Wait(); err != nil {
		return nil, err
	}
	return entries, nil
}

func readRawGitTreeStream(r io.Reader) ([]gitTreeEntry, error) {
	limited := io.LimitReader(r, acceptanceSnapshotMaxMetaBytes+1)
	br := bufio.NewReader(limited)
	var entries []gitTreeEntry
	var metaBytes int64
	for {
		rec, err := br.ReadBytes(0)
		metaBytes += int64(len(rec))
		if metaBytes > acceptanceSnapshotMaxMetaBytes {
			return nil, errors.New("revision snapshot tree metadata exceeds limit")
		}
		if len(rec) > 0 && rec[len(rec)-1] == 0 {
			rec = rec[:len(rec)-1]
		}
		if len(rec) > 0 {
			entry, parseErr := parseRawGitTreeRecord(rec)
			if parseErr != nil {
				return nil, parseErr
			}
			if len(entries) >= acceptanceSnapshotMaxEntries {
				return nil, errors.New("revision snapshot exceeds file entry limit")
			}
			entries = append(entries, entry)
		}
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func parseRawGitTreeRecord(rec []byte) (gitTreeEntry, error) {
	meta, relPath, ok := bytes.Cut(rec, []byte{'\t'})
	if !ok {
		return gitTreeEntry{}, errors.New("malformed ls-tree entry")
	}
	fields := strings.Fields(string(meta))
	if len(fields) != 3 {
		return gitTreeEntry{}, errors.New("malformed ls-tree metadata")
	}
	entry := gitTreeEntry{
		mode: fields[0],
		kind: fields[1],
		oid:  fields[2],
		path: string(relPath),
	}
	if entry.mode == "160000" || entry.kind == "commit" {
		return gitTreeEntry{}, errors.New("gitlink/submodule entries are unsupported in acceptance check snapshots")
	}
	if entry.kind != "blob" {
		return gitTreeEntry{}, errors.New("unexpected non-blob git tree entry")
	}
	return entry, nil
}

func materializeRawGitBlobs(ctx context.Context, gitBin, repoDir, destDir string, entries []gitTreeEntry, regularFiles, dirs map[string]struct{}) error {
	blobCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var inBuf bytes.Buffer
	for _, e := range entries {
		inBuf.WriteString(e.oid)
		inBuf.WriteByte('\n')
	}
	// #nosec G204 -- trusted absolute git binary reading raw blobs by object ID
	cmd := exec.CommandContext(blobCtx, gitBin, "--no-replace-objects", "-C", repoDir, "cat-file", "--batch")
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
	symlinks, readErr := readBatchBlobsIntoDir(stdout, destDir, entries)
	if readErr != nil {
		cancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return readErr
	}
	if err := cmd.Wait(); err != nil {
		return err
	}
	if err := validateSnapshotSymlinkGraph(symlinks, regularFiles, dirs); err != nil {
		return err
	}
	return installValidatedSnapshotSymlinks(destDir, symlinks)
}

func readBatchBlobsIntoDir(r io.Reader, destDir string, entries []gitTreeEntry) (map[string]string, error) {
	br := bufio.NewReader(r)
	var totalBytes int64
	symlinks := make(map[string]string)
	for _, e := range entries {
		headerLine, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		parts := strings.Fields(strings.TrimSpace(headerLine))
		if len(parts) != 3 || parts[0] != e.oid || parts[1] != "blob" {
			return nil, errors.New("unexpected cat-file batch header")
		}
		size, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || size < 0 || totalBytes+size > acceptanceSnapshotMaxBytes {
			return nil, errors.New("revision snapshot exceeds size limit")
		}
		if err := writeSnapshotBlobEntry(br, destDir, e, size, symlinks); err != nil {
			return nil, err
		}
		trailing, err := br.ReadByte()
		if err != nil || trailing != '\n' {
			return nil, errors.New("malformed cat-file batch delimiter")
		}
		totalBytes += size
	}
	return symlinks, nil
}

func writeSnapshotBlobEntry(r io.Reader, destDir string, e gitTreeEntry, size int64, symlinks map[string]string) error {
	target, cleanRel, skip, err := validateSnapshotPath(destDir, e.path)
	if err != nil || skip {
		return err
	}
	if e.mode == "120000" {
		linkBytes, err := io.ReadAll(io.LimitReader(r, size))
		if err != nil || int64(len(linkBytes)) != size {
			return errors.New("failed to read symlink blob")
		}
		linkTarget := string(linkBytes)
		if linkTarget == "" || strings.ContainsRune(linkTarget, 0) {
			return errors.New("invalid symlink target in snapshot")
		}
		if strings.HasPrefix(linkTarget, "/") || filepath.IsAbs(linkTarget) {
			return errors.New("absolute symlink disallowed in snapshot")
		}
		symlinks[filepath.ToSlash(cleanRel)] = linkTarget
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if e.mode == "100755" {
		mode = 0o700
	}
	// #nosec G304 -- target validated within ephemeral destDir without any symlinks installed yet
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

func installValidatedSnapshotSymlinks(destDir string, symlinks map[string]string) error {
	for slashRel, linkTarget := range symlinks {
		target, _, _, err := validateSnapshotPath(destDir, filepath.FromSlash(slashRel))
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := os.Symlink(linkTarget, target); err != nil {
			return err
		}
	}
	return nil
}

func validateSnapshotPath(destDir, name string) (target, clean string, skip bool, err error) {
	if strings.ContainsRune(name, 0) {
		return "", "", false, errors.New("invalid NUL byte in snapshot entry path")
	}
	clean = filepath.Clean(name)
	if clean == "." || clean == "" {
		return "", "", true, nil
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", "", false, errors.New("invalid snapshot entry path")
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git"+string(os.PathSeparator)) {
		return "", "", false, errors.New("snapshot must not contain .git metadata")
	}
	// #nosec G305 -- clean is verified relative without traversal and checked with within(destDir, target) below
	target = filepath.Join(destDir, clean)
	if !within(destDir, target) {
		return "", "", false, errors.New("snapshot entry escapes destination")
	}
	return target, clean, false, nil
}

// validateSnapshotSymlinkGraph resolves every symlink in the snapshot
// component by component against regularFiles and dirs with bounded expansion,
// rejecting any escape above the snapshot root, .git target, loop,
// non-directory intermediate component, or dangling in-tree target.
func validateSnapshotSymlinkGraph(symlinks map[string]string, regularFiles, dirs map[string]struct{}) error {
	for relPath, target := range symlinks {
		if err := resolveContainedSymlinkTarget(relPath, target, symlinks, regularFiles, dirs); err != nil {
			return err
		}
	}
	return nil
}

func resolveContainedSymlinkTarget(relPath, target string, symlinks map[string]string, regularFiles, dirs map[string]struct{}) error {
	var resolved []string
	parent := path.Dir(relPath)
	if parent != "." && parent != "" {
		resolved = strings.Split(parent, "/")
	}
	pending := strings.Split(target, "/")
	expansions := 0
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(resolved) == 0 {
				return errors.New("symlink escapes snapshot destination")
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		resolved = append(resolved, comp)
		if resolved[0] == ".git" {
			return errors.New("symlink targets disallowed .git metadata")
		}
		cur := strings.Join(resolved, "/")
		if nextTarget, isLink := symlinks[cur]; isLink {
			expansions++
			if expansions > acceptanceSymlinkMaxExpansions {
				return errors.New("symlink expansion limit exceeded in snapshot")
			}
			if strings.HasPrefix(nextTarget, "/") || filepath.IsAbs(nextTarget) {
				return errors.New("absolute symlink disallowed in snapshot")
			}
			resolved = resolved[:len(resolved)-1]
			nextParts := strings.Split(nextTarget, "/")
			if len(nextParts)+len(pending) > acceptanceSymlinkMaxPending {
				return errors.New("symlink path depth limit exceeded in snapshot")
			}
			pending = append(nextParts, pending...)
			continue
		}
		if len(pending) > 0 {
			if _, isDir := dirs[cur]; !isDir {
				return errors.New("symlink traverses missing or non-directory intermediate component")
			}
		}
	}
	if len(resolved) == 0 {
		return nil
	}
	finalPath := strings.Join(resolved, "/")
	if _, isFile := regularFiles[finalPath]; isFile {
		return nil
	}
	if _, isDir := dirs[finalPath]; isDir {
		return nil
	}
	return errors.New("dangling symlink target disallowed in snapshot")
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

func launchWrappedVerifierCommand(prlimitBin, helperPath, statusPath, execInside string, rawArgs []string, timeout time.Duration) []string {
	cmd := prlimitCommandPrefix(prlimitBin, timeout)
	cmd = append(cmd, helperPath, statusPath, execInside)
	cmd = append(cmd, rawArgs...)
	return cmd
}

func materializeArtifactCheckInput(workDir string, in isolatedAcceptanceCheckInput) error {
	sum := sha256.Sum256([]byte(in.ArtifactContent))
	if hex.EncodeToString(sum[:]) != in.ArtifactDigest {
		return errors.New("artifact content digest mismatch")
	}
	if err := os.WriteFile(filepath.Join(workDir, "artifact"), []byte(in.ArtifactContent), 0o600); err != nil {
		return err
	}
	meta, err := json.Marshal(struct {
		ArtifactID string `json:"artifact_id"`
		Digest     string `json:"digest"`
		MediaType  string `json:"media_type"`
		SizeBytes  int    `json:"size_bytes"`
	}{
		ArtifactID: in.ArtifactID,
		Digest:     in.ArtifactDigest,
		MediaType:  in.ArtifactMediaType,
		SizeBytes:  len(in.ArtifactContent),
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(workDir, "artifact.meta.json"), meta, 0o600)
}

func prepareAcceptanceCheckCommand(
	bins acceptanceWrapperBins,
	stableExec string,
	in isolatedAcceptanceCheckInput,
	dirs acceptanceSandboxDirs,
	statusHostPath string,
	reportHostPath string,
	timeout time.Duration,
) (cmd []string, dir string, env []string, err error) {
	if bins.useBwrap {
		cmd = buildEmptyRootBwrapCommand(bins, stableExec, in.Command[1:], in, dirs, timeout)
		return cmd, dirs.root, []string{"PATH=" + local.TrustedSystemPATH}, nil
	}
	helperLink := filepath.Join(dirs.launch, acceptanceLaunchHelperName)
	if err = os.Symlink(bins.selfExe, helperLink); err != nil {
		return nil, "", nil, err
	}
	cmd = launchWrappedVerifierCommand(bins.prlimitBin, helperLink, statusHostPath, stableExec, in.Command[1:], timeout)
	env = []string{
		"PATH=" + local.TrustedSystemPATH,
		"HOME=" + dirs.home,
		"TMPDIR=" + dirs.tmp,
		"ARTEL_CHECK_WORKDIR=" + dirs.work,
		"ARTEL_CHECK_TMPDB_DIR=" + dirs.tmpDB,
		"ARTEL_CHECK_REVISION=" + in.Revision,
		"ARTEL_CHECK_ID=" + in.CheckID,
		"ARTEL_CHECK_KIND=" + string(in.CheckKind),
		"ARTEL_CHECK_PROFILE=" + in.Profile,
		"ARTEL_CHECK_REPORT_FILE=" + reportHostPath,
	}
	if in.ArtifactDigest != "" {
		env = append(env,
			"ARTEL_CHECK_ARTIFACT_FILE="+filepath.Join(dirs.work, "artifact"),
			"ARTEL_CHECK_ARTIFACT_DIGEST="+in.ArtifactDigest,
			"ARTEL_CHECK_ARTIFACT_MEDIA_TYPE="+in.ArtifactMediaType,
		)
	}
	return cmd, dirs.work, env, nil
}

func buildEmptyRootBwrapCommand(
	bins acceptanceWrapperBins,
	stableExec string,
	rawArgs []string,
	in isolatedAcceptanceCheckInput,
	dirs acceptanceSandboxDirs,
	timeout time.Duration,
) []string {
	args := []string{
		bins.bwrapBin,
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
	helperInside := "/.artel-launch/" + acceptanceLaunchHelperName
	args = append(args,
		"--proc", "/proc",
		"--dev", "/dev",
		"--dir", "/work",
		"--dir", "/home/check",
		"--dir", "/tmp",
		"--dir", "/tmpdb",
		"--dir", "/verifier",
		"--dir", "/.artel-launch",
		"--dir", "/.artel-report",
		"--bind", dirs.work, "/work",
		"--bind", dirs.home, "/home/check",
		"--bind", dirs.tmp, "/tmp",
		"--bind", dirs.tmpDB, "/tmpdb",
		"--bind", dirs.launch, "/.artel-launch",
		"--bind", dirs.report, "/.artel-report",
		"--ro-bind", bins.selfExe, helperInside,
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
		"--setenv", "ARTEL_CHECK_REPORT_FILE", "/.artel-report/report.json",
	)
	if in.ArtifactDigest != "" {
		args = append(args,
			"--setenv", "ARTEL_CHECK_ARTIFACT_FILE", "/work/artifact",
			"--setenv", "ARTEL_CHECK_ARTIFACT_DIGEST", in.ArtifactDigest,
			"--setenv", "ARTEL_CHECK_ARTIFACT_MEDIA_TYPE", in.ArtifactMediaType,
		)
	}

	execInside := stableExec
	if !within("/usr", stableExec) {
		execInside = "/verifier/check"
		args = append(args, "--ro-bind", stableExec, execInside)
	}
	args = append(args, "--")
	args = append(args, launchWrappedVerifierCommand(bins.prlimitBin, helperInside, "/.artel-launch/status", execInside, rawArgs, timeout)...)
	return args
}
