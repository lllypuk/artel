package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/local"
)

const (
	// DefaultResearchMaxOutputBytes caps collected agent_message_chunk UTF-8 text
	// for a single read-only research turn when MaxOutputBytes is unset.
	DefaultResearchMaxOutputBytes = 256 << 10

	// MaxResearchOutputBytesLimit bounds caller-configured output caps.
	MaxResearchOutputBytesLimit = 1 << 20

	researchSupervisorIsolationExitCode = 125
	researchFixedPATH                   = "/usr/local/bin:/usr/bin:/bin"
)

var (
	// ErrIsolationUnavailable reports that required OS-level read/write and
	// metadata isolation cannot be enforced before adapter launch.
	ErrIsolationUnavailable = errors.New("OS research isolation unavailable")

	ErrResearchSupervisionUnavailable = errors.New("kernel support for ACP research supervision unavailable")
	ErrResearchPolicyUnconfirmed      = errors.New("adapter did not confirm the configured research policy")
	ErrResearchPolicyLost             = errors.New("adapter reported a change to the confirmed research policy")
	ErrResearchSessionRefused         = errors.New("adapter refused the research session")

	// ErrOutputTooLarge reports that the adapter emitted more research output
	// text than the configured byte cap.
	ErrOutputTooLarge = errors.New("ACP research output exceeded byte limit")

	// ErrInvalidResearchOutput reports that an adapter research output chunk
	// contained invalid UTF-8 bytes or an unpaired UTF-16 surrogate escape.
	ErrInvalidResearchOutput = errors.New("ACP research output contained invalid UTF-8")
)

var (
	researchTestMu               sync.RWMutex
	researchIsolationProbeHook   func() error
	researchSupervisionProbeHook func() error
	researchForceSupervisorErr   bool
	researchSkipReapReceipt      bool
	researchOptionalReadHook     func() []string
)

// ResearchTurn configures one supervised ACP turn in a detached worktree.
// Landlock uses an ephemeral HOME and daemon-enforced restrictions. Native uses
// the dedicated profile HOME and relies on the adapter's confirmed policy.
type ResearchTurn struct {
	Profile              Profile
	Executable           string             // canonical path pinned by the queue, when provided
	Dependencies         []LaunchDependency // ordered canonical dependencies pinned by the queue, when provided
	Mode                 ResearchMode
	SandboxOption        *Option
	Workspace            string
	RepoCommonDir        string
	ProjectRoot          string
	ManagedWorktreesRoot string
	HomeDir              string
	TempDir              string
	AllowedReadPaths     []string
	DeniedPaths          []string
	Prompt               string
	MaxOutputBytes       int
	BeforePrompt         func(sessionID string, info SessionInfo) error
	CleanupLock          *os.File
}

// ResearchLaunchOptions configures non-executing research launch verification
// for enqueue/claim preflight and execution-time isolation setup.
type ResearchLaunchOptions struct {
	Mode                 ResearchMode
	Workspace            string
	ProjectRoot          string
	RepoCommonDir        string
	ManagedWorktreesRoot string
	HomeDir              string
	TempDir              string
	AllowedReadPaths     []string
	DeniedPaths          []string
}

// ResearchTurnResult holds the verified ACP observation and bounded text output
// from a single completed research turn. Output is populated only on success
// after confirmed descendant reaping.
type ResearchTurnResult struct {
	Observation TurnObservation
	Output      string
}

type researchSupervisorPayload struct {
	Command           []string              `json:"command"`
	Executable        string                `json:"executable"`
	Isolation         researchIsolationSpec `json:"isolation"`
	OmitReapedReceipt bool                  `json:"omit_reaped_receipt,omitempty"`
	Native            bool                  `json:"native,omitempty"`
}

type researchSupervisedStatus struct {
	ExitCode          int  `json:"exit_code"`
	Signaled          bool `json:"signaled"`
	DescendantsReaped bool `json:"descendants_reaped"`
}

var researchStaticOptionalReadPaths = []string{
	"/usr",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/etc/alternatives",
	"/etc/ssl",
	"/etc/ca-certificates",
	"/etc/ld.so.conf.d",
	"/etc/ld.so.cache",
	"/etc/ld.so.conf",
	"/etc/resolv.conf",
	"/etc/hosts",
	"/etc/nsswitch.conf",
	"/etc/passwd",
	"/etc/group",
	"/etc/localtime",
	"/etc/timezone",
	"/etc/gitconfig",
	"/proc/sys",
	"/proc/cpuinfo",
	"/proc/meminfo",
}

// ProbeResearchIsolation checks whether the host OS supports the mandatory
// research isolation primitives (Linux Landlock ABI >= 9 and seccomp-BPF).
func ProbeResearchIsolation() error {
	researchTestMu.RLock()
	hook := researchIsolationProbeHook
	researchTestMu.RUnlock()
	if hook != nil {
		return hook()
	}
	return probeOSResearchIsolation()
}

// ProbeResearchSupervision checks the host interface used by the process
// supervisor. The supervisor independently enables subreaping before spawn.
func ProbeResearchSupervision() error {
	researchTestMu.RLock()
	hook := researchSupervisionProbeHook
	researchTestMu.RUnlock()
	if hook != nil {
		return hook()
	}
	return probeOSResearchSupervision()
}

func probeOSResearchSupervision() error {
	if _, err := os.Stat("/proc/thread-self/children"); err != nil {
		return ErrResearchSupervisionUnavailable
	}
	var enabled int32
	// #nosec G103 -- PR_GET_CHILD_SUBREAPER writes an int to this address.
	if unix.Prctl(unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(&enabled)), 0, 0, 0) != nil {
		return ErrResearchSupervisionUnavailable
	}
	return nil
}

// ProbeResearchMode checks the host capabilities required for mode.
// Native requires process supervision and does not check Landlock.
// Landlock requires both process supervision and OS research isolation.
// Unknown modes are rejected with ErrIsolationUnavailable.
func ProbeResearchMode(mode ResearchMode) error {
	return ProbeResearchModeWith(mode, ProbeResearchSupervision, ProbeResearchIsolation)
}

// ProbeResearchModeWith evaluates the research capability requirements for mode
// using the supplied supervision and isolation probes (defaulting nil probes to
// ProbeResearchSupervision and ProbeResearchIsolation).
func ProbeResearchModeWith(mode ResearchMode, probeSupervision, probeIsolation func() error) error {
	if probeSupervision == nil {
		probeSupervision = ProbeResearchSupervision
	}
	if probeIsolation == nil {
		probeIsolation = ProbeResearchIsolation
	}
	switch mode {
	case ResearchNative:
		return probeSupervision()
	case ResearchLandlock:
		if err := probeSupervision(); err != nil {
			return err
		}
		return probeIsolation()
	default:
		return ErrIsolationUnavailable
	}
}

// RunResearch executes a bounded, fresh-session ACP v1 turn and returns output
// only after a successful turn and confirmed descendant cleanup.
func RunResearch(ctx context.Context, t ResearchTurn) (ResearchTurnResult, error) {
	if _, ok := ctx.Deadline(); !ok {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailurePreflight}}, errors.New("ACP deadline required")
	}
	if err := t.probe(); err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailurePreflight}}, err
	}
	maxOutput, err := resolveResearchMaxOutputBytes(t.MaxOutputBytes)
	if err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailurePreflight}}, err
	}
	spec, err := prepareResearchIsolation(&t)
	if err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailurePreflight}}, err
	}
	return runSupervisedResearch(ctx, t, spec, maxOutput)
}

func (t ResearchTurn) probe() error {
	if t.Mode == ResearchNative {
		if !validSandboxOption(t.Profile, t.SandboxOption) || t.HomeDir != t.Profile.Home ||
			local.ValidatePrivateDir(t.HomeDir) != nil {
			return ErrResearchPolicyUnconfirmed
		}
	}
	return ProbeResearchMode(t.Mode)
}

func resolveResearchMaxOutputBytes(limit int) (int, error) {
	if limit == 0 {
		return DefaultResearchMaxOutputBytes, nil
	}
	if limit < 0 || limit > MaxResearchOutputBytesLimit {
		return 0, errors.New("invalid ACP research output byte limit")
	}
	return limit, nil
}

func researchEnvironment(homeDir, tempDir string) []string {
	return []string{
		"HOME=" + homeDir,
		"TMPDIR=" + tempDir,
		"PATH=" + researchFixedPATH,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"ARTEL_ACP_MODE=read_only",
	}
}

func validateResearchTurnDirs(t ResearchTurn) error {
	for _, dir := range []string{t.Workspace, t.RepoCommonDir, t.HomeDir, t.TempDir} {
		if err := validateCanonicalDir(dir); err != nil {
			return err
		}
	}
	for _, optDir := range []string{t.ProjectRoot, t.ManagedWorktreesRoot} {
		if optDir != "" {
			if err := validateCanonicalDir(optDir); err != nil {
				return err
			}
		}
	}
	return nil
}

func prepareResearchIsolation(t *ResearchTurn) (researchIsolationSpec, error) {
	if !t.Profile.valid() || strings.TrimSpace(t.Prompt) == "" || !utf8.ValidString(t.Prompt) {
		return researchIsolationSpec{}, errors.New("invalid ACP research turn profile or prompt")
	}
	if err := validateResearchTurnDirs(*t); err != nil {
		return researchIsolationSpec{}, err
	}
	denied, err := normalizeDeniedPaths(*t)
	if err != nil {
		return researchIsolationSpec{}, err
	}
	if err := validateResearchPathBoundaries(*t, denied); err != nil {
		return researchIsolationSpec{}, err
	}
	blocked := researchBlockedPaths(t.Workspace, t.RepoCommonDir, t.HomeDir, t.TempDir, t.ProjectRoot, t.ManagedWorktreesRoot, denied)
	var extraDirs, extraFiles []string
	var optRead resolvedOptionalRead
	var landlockPolicy *launchLandlockPolicy
	if t.Mode == ResearchLandlock {
		extraDirs, extraFiles, err = validateExtraReadPathsForBlocked(t.AllowedReadPaths, blocked)
		if err != nil {
			return researchIsolationSpec{}, err
		}
		optRead, err = resolveOptionalReadPathsForBlocked(blocked)
		if err != nil {
			return researchIsolationSpec{}, err
		}
		landlockPolicy = buildLaunchLandlockPolicy(extraDirs, extraFiles, optRead)
	}
	resolved, err := verifyLaunch(t.Profile.Command, launchOptions{
		scope:        launchScopeResearch,
		path:         researchFixedPATH,
		blockedPaths: blocked,
		landlock:     landlockPolicy,
	})
	if err != nil {
		return researchIsolationSpec{}, err
	}
	if t.Executable != "" && t.Executable != resolved.Executable {
		return researchIsolationSpec{}, newLaunchError("launch_pin_mismatch", "research adapter executable changed after policy checks")
	}
	if len(t.Dependencies) > 0 && !launchDependenciesEqual(t.Dependencies, resolved.Dependencies) {
		return researchIsolationSpec{}, newLaunchError("launch_pin_mismatch", "research adapter dependencies changed after policy checks")
	}
	t.Executable = resolved.Executable
	t.Dependencies = resolved.Dependencies
	if t.Mode == ResearchNative {
		return researchIsolationSpec{}, nil
	}
	// Expose ONLY the detached worktree checkout (never RepoCommonDir, which
	// can contain remote URL/header credentials in config and sibling worktree
	// admin metadata). Git verification runs exclusively in the trusted core.
	readDirs := append([]string{t.Workspace}, extraDirs...)
	readExecFiles := append([]string{resolved.Executable}, extraFiles...)

	researchTestMu.RLock()
	forceFail := researchForceSupervisorErr
	researchTestMu.RUnlock()

	return researchIsolationSpec{
		ReadDirs:      readDirs,
		ReadExecFiles: readExecFiles,
		WriteDirs:     []string{t.HomeDir, t.TempDir},
		OptionalRead:  optRead.resolved,
		ForceFail:     forceFail,
	}, nil
}

type resolvedOptionalRead struct {
	resolved []string
	raw      []string
}

func researchBlockedPaths(workspace, repoCommonDir, homeDir, tempDir, projectRoot, managedWorktreesRoot string, denied []string) []string {
	blocked := make([]string, 0, len(denied)+6)
	for _, p := range []string{workspace, repoCommonDir, homeDir, tempDir, projectRoot, managedWorktreesRoot} {
		if p != "" {
			blocked = append(blocked, p)
		}
	}
	return append(blocked, denied...)
}

func resolveOptionalReadPathsForBlocked(blocked []string) (resolvedOptionalRead, error) {
	researchTestMu.RLock()
	optHook := researchOptionalReadHook
	researchTestMu.RUnlock()
	candidates := researchStaticOptionalReadPaths
	if optHook != nil {
		candidates = optHook()
	}

	seen := make(map[string]struct{}, len(candidates))
	seenRaw := make(map[string]struct{}, len(candidates))
	out := resolvedOptionalRead{
		resolved: make([]string, 0, len(candidates)),
		raw:      make([]string, 0, len(candidates)),
	}
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if !absolute(raw) || raw == "/" {
			return resolvedOptionalRead{}, ErrIsolationUnavailable
		}
		resolved, err := filepath.EvalSymlinks(raw)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
				continue
			}
			return resolvedOptionalRead{}, ErrIsolationUnavailable
		}
		if !absolute(resolved) || resolved == "/" {
			return resolvedOptionalRead{}, ErrIsolationUnavailable
		}
		if overlapsAnyPath(raw, blocked) || overlapsAnyPath(resolved, blocked) {
			return resolvedOptionalRead{}, ErrIsolationUnavailable
		}
		if _, dup := seenRaw[raw]; !dup {
			seenRaw[raw] = struct{}{}
			out.raw = append(out.raw, raw)
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		out.resolved = append(out.resolved, resolved)
	}
	return out, nil
}

func buildLaunchLandlockPolicy(extraDirs, extraFiles []string, optRead resolvedOptionalRead) *launchLandlockPolicy {
	policy := &launchLandlockPolicy{
		allowedDirs:  append([]string(nil), extraDirs...),
		allowedFiles: append([]string(nil), extraFiles...),
	}
	classifyPaths := func(paths []string, dirs, files *[]string) {
		for _, p := range paths {
			info, err := os.Stat(p)
			if err != nil {
				continue
			}
			if info.IsDir() {
				*dirs = append(*dirs, p)
			} else if info.Mode().IsRegular() {
				*files = append(*files, p)
			}
		}
	}
	classifyPaths(optRead.resolved, &policy.allowedDirs, &policy.allowedFiles)
	classifyPaths(optRead.raw, &policy.rawDirs, &policy.rawFiles)
	return policy
}

func launchDependenciesEqual(a, b []LaunchDependency) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Role != b[i].Role || a[i].Access != b[i].Access || a[i].Resolved != b[i].Resolved {
			return false
		}
	}
	return true
}

// ValidateResearchLaunch parses and verifies a research ACP command and all of
// its required dependencies in researchFixedPATH against protected/denied paths
// and, when Mode is ResearchLandlock, against the existing Landlock allow-list
// without expanding allowed paths.
func ValidateResearchLaunch(command []string, opts ResearchLaunchOptions) (ResolvedLaunch, error) {
	if opts.Mode != ResearchNative && opts.Mode != ResearchLandlock {
		return ResolvedLaunch{}, ErrIsolationUnavailable
	}
	denied, err := normalizeDeniedPathList(opts.DeniedPaths)
	if err != nil {
		return ResolvedLaunch{}, err
	}
	blocked := researchBlockedPaths(opts.Workspace, opts.RepoCommonDir, opts.HomeDir, opts.TempDir, opts.ProjectRoot, opts.ManagedWorktreesRoot, denied)
	var landlockPolicy *launchLandlockPolicy
	if opts.Mode == ResearchLandlock {
		extraDirs, extraFiles, err := validateExtraReadPathsForBlocked(opts.AllowedReadPaths, blocked)
		if err != nil {
			return ResolvedLaunch{}, err
		}
		optRead, err := resolveOptionalReadPathsForBlocked(blocked)
		if err != nil {
			return ResolvedLaunch{}, err
		}
		landlockPolicy = buildLaunchLandlockPolicy(extraDirs, extraFiles, optRead)
	}
	return verifyLaunch(command, launchOptions{
		scope:        launchScopeResearch,
		path:         researchFixedPATH,
		blockedPaths: blocked,
		landlock:     landlockPolicy,
	})
}

func validateCanonicalDir(path string) error {
	if !absolute(path) || path == "/" {
		return errors.New("research directory must be a non-root canonical absolute path")
	}
	if err := local.CheckNoSymlinks(path); err != nil {
		return errors.New("research directory must not traverse symlinks")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return errors.New("research directory unavailable")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return errors.New("research directory must be canonical")
	}
	return nil
}

func normalizeDeniedPathList(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw)*2)
	for _, p := range raw {
		if p == "" {
			continue
		}
		if !absolute(p) || p == "/" {
			return nil, errors.New("denied path must be a non-root absolute clean path")
		}
		out = append(out, p)
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != p && absolute(resolved) && resolved != "/" {
			out = append(out, resolved)
		}
	}
	return out, nil
}

func normalizeDeniedPaths(t ResearchTurn) ([]string, error) {
	raw := make([]string, 0, len(t.DeniedPaths)+1)
	raw = append(raw, t.DeniedPaths...)
	if t.Mode != ResearchNative && t.Profile.Home != "" {
		raw = append(raw, t.Profile.Home)
	}
	return normalizeDeniedPathList(raw)
}

func validateResearchPathBoundaries(t ResearchTurn, denied []string) error {
	writable := []string{t.HomeDir, t.TempDir}
	if acpPathsOverlap(t.HomeDir, t.TempDir) {
		return errors.New("research HOME and TMPDIR must be disjoint")
	}
	protected := []string{t.Workspace, t.RepoCommonDir}
	if t.ProjectRoot != "" {
		protected = append(protected, t.ProjectRoot)
	}
	for _, w := range writable {
		if overlapsAnyPath(w, protected) || overlapsAnyPath(w, denied) {
			return errors.New("research writable directory overlaps protected or denied path")
		}
	}
	if overlapsAnyPath(t.Workspace, denied) || overlapsAnyPath(t.RepoCommonDir, denied) {
		return errors.New("research worktree or git common-dir overlaps denied path")
	}
	if acpPathsOverlap(t.Workspace, t.RepoCommonDir) {
		return errors.New("research worktree must be disjoint from git common-dir")
	}
	if t.ProjectRoot != "" && acpPathsOverlap(t.Workspace, t.ProjectRoot) {
		return errors.New("research worktree must be disjoint from project root")
	}
	return nil
}

// ValidateResearchExecutable verifies that cmdPath is a runnable non-magic-link
// absolute executable whose configured and symlink-resolved paths do not overlap
// projectRoot, repoCommonDir, managedWorktreesRoot, or deniedPaths (including
// symlink-resolved denied paths). Both enqueue preflight and execution-time
// isolation setup share this check.
func ValidateResearchExecutable(cmdPath, projectRoot, repoCommonDir, managedWorktreesRoot string, deniedPaths []string) (string, error) {
	denied, err := normalizeDeniedPathList(deniedPaths)
	if err != nil {
		return "", err
	}
	blocked := make([]string, 0, len(denied)+3)
	for _, p := range []string{projectRoot, repoCommonDir, managedWorktreesRoot} {
		if p != "" {
			blocked = append(blocked, p)
		}
	}
	blocked = append(blocked, denied...)
	return validateResearchExecutableAgainstBlocked(cmdPath, blocked)
}

func validateResearchExecutableAgainstBlocked(cmdPath string, blocked []string) (string, error) {
	if !absolute(cmdPath) || cmdPath == "/" || isProcessMagicLinkPath(cmdPath) {
		return "", errors.New("research adapter executable path is unsafe")
	}
	resolved, err := filepath.EvalSymlinks(cmdPath)
	if err != nil || !absolute(resolved) || resolved == "/" || isProcessMagicLinkPath(resolved) {
		return "", errors.New("research adapter executable unavailable")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 ||
		unix.Faccessat(unix.AT_FDCWD, resolved, unix.X_OK, unix.AT_EACCESS) != nil {
		return "", errors.New("research adapter executable is not runnable")
	}
	if overlapsAnyPath(cmdPath, blocked) || overlapsAnyPath(resolved, blocked) {
		return "", errors.New("research adapter executable overlaps repository or protected path")
	}
	return resolved, nil
}

func validateExtraReadPathsForBlocked(allowedReadPaths, blocked []string) (dirs, files []string, err error) {
	for _, p := range allowedReadPaths {
		if p == "" {
			continue
		}
		if !absolute(p) || isBroadSharedRoot(p) || isProcessMagicLinkPath(p) {
			return nil, nil, errors.New("research allowed read path is overly broad or unsafe")
		}
		if err := local.CheckNoSymlinks(p); err != nil {
			return nil, nil, errors.New("research allowed read path must not traverse symlinks")
		}
		info, lerr := os.Lstat(p)
		if lerr != nil {
			return nil, nil, errors.New("research allowed read path unavailable")
		}
		resolved, rerr := filepath.EvalSymlinks(p)
		if rerr != nil || resolved != p {
			return nil, nil, errors.New("research allowed read path must be canonical")
		}
		if overlapsAnyPath(p, blocked) {
			return nil, nil, errors.New("research allowed read path overlaps protected or denied path")
		}
		switch {
		case info.IsDir():
			dirs = append(dirs, p)
		case info.Mode().IsRegular():
			files = append(files, p)
		default:
			return nil, nil, errors.New("research allowed read path must be a regular file or directory")
		}
	}
	return dirs, files, nil
}

func isBroadSharedRoot(p string) bool {
	clean := filepath.Clean(p)
	switch clean {
	case "/", "/tmp", "/var", "/var/tmp", "/home", "/root", "/etc", "/proc", "/dev":
		return true
	}
	return false
}

func acpWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func acpPathsOverlap(a, b string) bool {
	return acpWithin(a, b) || acpWithin(b, a)
}

func overlapsAnyPath(target string, list []string) bool {
	for _, other := range list {
		if other != "" && acpPathsOverlap(target, other) {
			return true
		}
	}
	return false
}

func parseAgentMessageChunk(params json.RawMessage, expectedSession string) (string, bool, error) {
	if len(bytes.TrimSpace(params)) == 0 || expectedSession == "" {
		return "", false, nil
	}
	var payload struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string          `json:"type"`
				Text json.RawMessage `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &payload) != nil {
		return "", false, nil
	}
	if payload.SessionID != expectedSession ||
		payload.Update.SessionUpdate != "agent_message_chunk" ||
		payload.Update.Content.Type != "text" {
		return "", false, nil
	}
	rawText := bytes.TrimSpace(payload.Update.Content.Text)
	if len(rawText) < 2 || rawText[0] != '"' || rawText[len(rawText)-1] != '"' {
		return "", false, ErrInvalidResearchOutput
	}
	if !utf8.Valid(rawText) || hasUnpairedJSONSurrogate(rawText) {
		return "", false, ErrInvalidResearchOutput
	}
	var text string
	if json.Unmarshal(rawText, &text) != nil {
		return "", false, ErrInvalidResearchOutput
	}
	return text, true, nil
}

func hasUnpairedJSONSurrogate(raw []byte) bool {
	for i := 1; i+1 < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		if i+1 >= len(raw)-1 {
			return true
		}
		if raw[i+1] != 'u' {
			i++
			continue
		}
		if i+6 > len(raw)-1 {
			return true
		}
		code, ok := parseHex4(raw[i+2 : i+6])
		if !ok {
			return true
		}
		switch {
		case code >= 0xDC00 && code <= 0xDFFF:
			return true
		case code >= 0xD800 && code <= 0xDBFF:
			if i+12 > len(raw)-1 || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return true
			}
			low, lowOK := parseHex4(raw[i+8 : i+12])
			if !lowOK || low < 0xDC00 || low > 0xDFFF {
				return true
			}
			i += 11
		default:
			i += 5
		}
	}
	return false
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var v uint16
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= uint16(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

func researchSupervisorEntrypoint() {
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	unix.CloseOnExec(5)
	if _, err := os.Stat("/proc/thread-self/children"); err != nil || unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != nil {
		os.Exit(126)
	}
	lifetime := os.NewFile(3, "research turn lifetime")
	statusOut := os.NewFile(4, "research turn status")
	var payload researchSupervisorPayload
	if json.NewDecoder(lifetime).Decode(&payload) != nil || len(payload.Command) == 0 ||
		!absolute(payload.Command[0]) || !absolute(payload.Executable) {
		os.Exit(127)
	}
	var adapter *os.Process
	var exitCode int
	if payload.Native {
		started := startResearchAdapter(payload.Executable, payload.Command)
		adapter, exitCode = started.proc, started.exitCode
	} else {
		adapter, exitCode = spawnIsolatedResearchAdapter(payload.Executable, payload.Command, payload.Isolation)
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
	type waitOutcome struct {
		state *os.ProcessState
	}
	exited := make(chan waitOutcome, 1)
	go func() {
		st, _ := adapter.Wait()
		exited <- waitOutcome{state: st}
	}()
	stopped := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, lifetime); close(stopped) }()
	baseStatus := supervisedStatus{ExitCode: -1, Signaled: true}
	select {
	case <-stopped:
		_ = unix.Kill(-adapter.Pid, unix.SIGKILL)
		_ = adapter.Kill()
		<-exited
	case wo := <-exited:
		baseStatus = processExitStatus(wo.state)
	}
	reapDescendants()
	if payload.OmitReapedReceipt {
		_ = statusOut.Close()
		os.Exit(0)
	}
	receipt := researchSupervisedStatus{
		ExitCode:          baseStatus.ExitCode,
		Signaled:          baseStatus.Signaled,
		DescendantsReaped: true,
	}
	_ = json.NewEncoder(statusOut).Encode(receipt)
	_ = statusOut.Close()
	os.Exit(0)
}

type researchSpawnResult struct {
	proc     *os.Process
	exitCode int
}

func spawnIsolatedResearchAdapter(executable string, command []string, spec researchIsolationSpec) (*os.Process, int) {
	spawnOnNonLeaderThread := func() researchSpawnResult {
		// Pin this goroutine to a non-leader OS thread (TID != PID) and
		// intentionally never call UnlockOSThread so the Go runtime discards
		// this restricted thread once spawn returns. Keeping the supervisor's
		// thread group leader (TID == PID) outside the child's Landlock domain
		// ensures LANDLOCK_SCOPE_SIGNAL blocks child signals to the supervisor.
		runtime.LockOSThread()
		if unix.Gettid() == os.Getpid() {
			defer runtime.UnlockOSThread()
			inner := make(chan researchSpawnResult, 1)
			go func() {
				runtime.LockOSThread()
				if unix.Gettid() == os.Getpid() {
					inner <- researchSpawnResult{exitCode: researchSupervisorIsolationExitCode}
					return
				}
				inner <- startIsolatedProcessOnCurrentThread(executable, command, spec)
			}()
			return <-inner
		}
		return startIsolatedProcessOnCurrentThread(executable, command, spec)
	}
	ch := make(chan researchSpawnResult, 1)
	go func() {
		ch <- spawnOnNonLeaderThread()
	}()
	res := <-ch
	return res.proc, res.exitCode
}

func startIsolatedProcessOnCurrentThread(executable string, command []string, spec researchIsolationSpec) researchSpawnResult {
	if err := applyResearchIsolationOnCurrentThread(spec); err != nil {
		return researchSpawnResult{exitCode: researchSupervisorIsolationExitCode}
	}
	return startResearchAdapter(executable, command)
}

func startResearchAdapter(executable string, command []string) researchSpawnResult {
	proc, err := os.StartProcess(executable, command, &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
		Sys:   &unix.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		return researchSpawnResult{exitCode: 127}
	}
	return researchSpawnResult{proc: proc}
}

func runSupervisedResearch(ctx context.Context, t ResearchTurn, spec researchIsolationSpec, maxOutput int) (res ResearchTurnResult, result error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailureSpawn}}, errWire
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	statusR, statusW, err := os.Pipe()
	if err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailureSpawn}}, errWire
	}
	defer func() { _ = statusR.Close(); _ = statusW.Close() }()

	cmd := exec.Command("/proc/self/exe") //nolint:noctx // Close the lifetime writer to cancel; the supervisor must survive to reap children.
	cmd.Args[0] = researchSupervisorName
	cmd.Dir = t.Workspace
	cmd.Env = researchEnvironment(t.HomeDir, t.TempDir)
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{reader, statusW}
	if t.CleanupLock != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, t.CleanupLock)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailureSpawn}}, errWire
	}
	defer func() { _ = in.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailureSpawn}}, errWire
	}
	defer func() { _ = out.Close() }()

	if err = cmd.Start(); err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailureSpawn}}, errors.New("could not start ACP research supervisor")
	}
	_ = reader.Close()
	_ = statusW.Close()

	statusCh := make(chan pipeReadResult, 1)
	go func() { statusCh <- readBoundedPipe(statusR, 4096) }()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			_ = writer.Close()
			_ = out.Close()
			_ = in.Close()
		})
	}
	cancel := context.AfterFunc(ctx, stop)
	defer func() {
		cancel()
		stop()
		finalizeResearchSupervisorWait(cmd, statusCh, ctx.Err(), &res, &result)
	}()

	researchTestMu.RLock()
	omitReceipt := researchSkipReapReceipt
	researchTestMu.RUnlock()

	payload := researchSupervisorPayload{
		Command:           t.Profile.Command,
		Executable:        t.Executable,
		Isolation:         spec,
		OmitReapedReceipt: omitReceipt,
		Native:            t.Mode == ResearchNative,
	}
	if err := json.NewEncoder(writer).Encode(payload); err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailureSpawn}}, errWire
	}

	client := rpc{
		in:             json.NewEncoder(in),
		out:            bufio.NewScanner(out),
		captureOutput:  true,
		maxOutputBytes: maxOutput,
	}
	client.out.Buffer(make([]byte, 8192), 4<<20)
	if t.Mode == ResearchNative {
		readCtx, stopReading := context.WithCancel(ctx)
		defer stopReading()
		client.research = newResearchExchange(readCtx, client.out, t.SandboxOption, stop)
	}
	obs, runErr := client.run(Turn{
		Profile:      t.Profile,
		Workspace:    t.Workspace,
		Prompt:       t.Prompt,
		BeforePrompt: t.BeforePrompt,
	})
	res.Observation = obs
	if runErr != nil {
		return res, runErr
	}
	res.Output = client.outputBuf.String()
	return res, nil
}

func finalizeResearchSupervisorWait(
	cmd *exec.Cmd,
	statusCh <-chan pipeReadResult,
	ctxErr error,
	res *ResearchTurnResult,
	result *error,
) {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	reaped := false
	select {
	case err := <-done:
		reaped = applyResearchSupervisorWaitOutcome(err, statusCh, ctxErr, res, result)
	case <-time.After(cleanupTimeout):
		*result = ErrCleanupPending
	}
	if !reaped {
		res.Observation.SetupRetryable = false
		res.Observation.SetupMissingModelOption = false
	}
	if ctxErr != nil {
		res.Observation.SetupRetryable = false
		res.Observation.SetupMissingModelOption = false
		if *result != nil && errors.Is(ctxErr, context.DeadlineExceeded) {
			res.Observation.FailureKind = FailureTimeout
		}
	}
	if res.Observation.PromptStarted {
		res.Observation.SetupRetryable = false
		res.Observation.SetupMissingModelOption = false
	}
	// Never expose captured output if the turn failed or reaping was unconfirmed.
	if !reaped || *result != nil {
		res.Output = ""
	}
}

func applyResearchSupervisorWaitOutcome(
	err error,
	statusCh <-chan pipeReadResult,
	ctxErr error,
	res *ResearchTurnResult,
	result *error,
) bool {
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		switch exit.ExitCode() {
		case researchSupervisorIsolationExitCode:
			res.Observation.FailureKind = FailurePreflight
			*result = ErrIsolationUnavailable
		case 126:
			res.Observation.FailureKind = FailureSpawn
			*result = ErrResearchSupervisionUnavailable
		case 127:
			res.Observation.FailureKind = FailureSpawn
			*result = errors.New("configured ACP command unavailable")
		default:
			*result = ErrCleanupPending
		}
		return false
	case err != nil:
		*result = ErrCleanupPending
		return false
	}
	statusRes := <-statusCh
	var st researchSupervisedStatus
	if statusRes.err != nil || statusRes.truncated || json.Unmarshal(statusRes.data, &st) != nil || !st.DescendantsReaped {
		*result = ErrCleanupPending
		return false
	}
	classifySupervisedSetupStatus(&res.Observation, result, supervisedStatus{ExitCode: st.ExitCode, Signaled: st.Signaled}, true, ctxErr)
	return true
}
