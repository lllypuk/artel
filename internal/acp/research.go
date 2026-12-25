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
	"strings"
	"sync"
	"syscall"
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

	researchFixedPATH = "/usr/local/bin:/usr/bin:/bin"
)

var (
	// ErrResearchModeUnsupported reports that a caller requested a research mode
	// other than the supported native adapter sandbox mode.
	ErrResearchModeUnsupported = errors.New("unsupported ACP research mode")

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
	researchSupervisionProbeHook func() error
	researchSkipReapReceipt      bool
)

// ResearchTurn configures one supervised ACP turn in a detached worktree using
// the dedicated profile HOME and the trusted adapter's confirmed native policy.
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
	DeniedPaths          []string
	BlockedLaunchPaths   []string
	Prompt               string
	MaxOutputBytes       int
	BeforePrompt         func(sessionID string, info SessionInfo) error
	CleanupLock          *os.File
}

// ResearchLaunchOptions configures non-executing research launch verification
// for enqueue/claim preflight and execution-time launch setup.
type ResearchLaunchOptions struct {
	Mode                 ResearchMode
	Workspace            string
	ProjectRoot          string
	RepoCommonDir        string
	ManagedWorktreesRoot string
	HomeDir              string
	TempDir              string
	DeniedPaths          []string
	BlockedLaunchPaths   []string
}

// ResearchTurnResult holds the verified ACP observation and bounded text output
// from a single completed research turn. Output is populated only on success
// after confirmed descendant reaping.
type ResearchTurnResult struct {
	Observation TurnObservation
	Output      string
}

type researchSupervisorPayload struct {
	Command           []string `json:"command"`
	Executable        string   `json:"executable"`
	OmitReapedReceipt bool     `json:"omit_reaped_receipt,omitempty"`
}

type researchSupervisedStatus struct {
	ExitCode          int  `json:"exit_code"`
	Signaled          bool `json:"signaled"`
	Teardown          bool `json:"teardown,omitempty"`
	DescendantsReaped bool `json:"descendants_reaped"`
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
// Native requires process supervision; any other mode is rejected.
func ProbeResearchMode(mode ResearchMode) error {
	return ProbeResearchModeWith(mode, ProbeResearchSupervision)
}

// ProbeResearchModeWith evaluates the research capability requirements for mode
// using the supplied supervision probe (defaulting nil to ProbeResearchSupervision).
func ProbeResearchModeWith(mode ResearchMode, probeSupervision func() error) error {
	if probeSupervision == nil {
		probeSupervision = ProbeResearchSupervision
	}
	if mode != ResearchNative {
		return ErrResearchModeUnsupported
	}
	return probeSupervision()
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
	if err := prepareResearchTurn(&t); err != nil {
		return ResearchTurnResult{Observation: TurnObservation{FailureKind: FailurePreflight}}, err
	}
	return runSupervisedResearch(ctx, t, maxOutput)
}

func (t ResearchTurn) probe() error {
	if t.Mode != ResearchNative {
		return ErrResearchModeUnsupported
	}
	if !validSandboxOption(t.Profile, t.SandboxOption) || t.HomeDir != t.Profile.Home ||
		local.ValidatePrivateDir(t.HomeDir) != nil {
		return ErrResearchPolicyUnconfirmed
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

func prepareResearchTurn(t *ResearchTurn) error {
	if !t.Profile.valid() || strings.TrimSpace(t.Prompt) == "" || !utf8.ValidString(t.Prompt) {
		return errors.New("invalid ACP research turn profile or prompt")
	}
	if err := validateResearchTurnDirs(*t); err != nil {
		return err
	}
	denied, err := normalizeDeniedPathList(t.DeniedPaths)
	if err != nil {
		return err
	}
	if err := validateResearchPathBoundaries(*t, denied); err != nil {
		return err
	}
	blocked := researchBlockedPaths(t.Workspace, t.RepoCommonDir, t.HomeDir, t.TempDir, t.ProjectRoot, t.ManagedWorktreesRoot, denied)
	launchBlocked := researchLaunchBlockedPaths(t.Mode, blocked, t.BlockedLaunchPaths)
	resolved, err := verifyLaunch(t.Profile.Command, launchOptions{
		scope:        launchScopeResearch,
		path:         researchFixedPATH,
		blockedPaths: launchBlocked,
		boundProfile: len(t.BlockedLaunchPaths) > 0,
	})
	if err != nil {
		return err
	}
	if t.Executable != "" && t.Executable != resolved.Executable {
		return newLaunchError("launch_pin_mismatch", "research adapter executable changed after policy checks")
	}
	if len(t.Dependencies) > 0 && !launchDependenciesEqual(t.Dependencies, resolved.Dependencies) {
		return newLaunchError("launch_pin_mismatch", "research adapter dependencies changed after policy checks")
	}
	t.Executable = resolved.Executable
	t.Dependencies = resolved.Dependencies
	return nil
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

func researchLaunchBlockedPaths(mode ResearchMode, baseBlocked, extraLaunchBlocked []string) []string {
	if mode != ResearchNative || len(extraLaunchBlocked) == 0 {
		return baseBlocked
	}
	out := make([]string, 0, len(baseBlocked)+len(extraLaunchBlocked)*2)
	out = append(out, baseBlocked...)
	for _, p := range extraLaunchBlocked {
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if !absolute(clean) || clean == "/" {
			continue
		}
		out = append(out, clean)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != clean && absolute(resolved) && resolved != "/" {
			out = append(out, resolved)
		}
	}
	return out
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
// its required dependencies in researchFixedPATH against protected/denied paths.
func ValidateResearchLaunch(command []string, opts ResearchLaunchOptions) (ResolvedLaunch, error) {
	if opts.Mode != ResearchNative {
		return ResolvedLaunch{}, ErrResearchModeUnsupported
	}
	denied, err := normalizeDeniedPathList(opts.DeniedPaths)
	if err != nil {
		return ResolvedLaunch{}, err
	}
	blocked := researchBlockedPaths(opts.Workspace, opts.RepoCommonDir, opts.HomeDir, opts.TempDir, opts.ProjectRoot, opts.ManagedWorktreesRoot, denied)
	launchBlocked := researchLaunchBlockedPaths(opts.Mode, blocked, opts.BlockedLaunchPaths)
	return verifyLaunch(command, launchOptions{
		scope:        launchScopeResearch,
		path:         researchFixedPATH,
		boundProfile: len(opts.BlockedLaunchPaths) > 0,
		blockedPaths: launchBlocked,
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
	started := startResearchAdapter(payload.Executable, payload.Command)
	adapter, exitCode := started.proc, started.exitCode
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
		wo := <-exited
		baseStatus = processExitStatus(wo.state)
		if baseStatus.Signaled && teardownSignal(exitSignal(wo.state)) {
			baseStatus.Teardown = true
		}
	case wo := <-exited:
		baseStatus = processExitStatus(wo.state)
		if baseStatus.Signaled && exitSignal(wo.state) == syscall.SIGPIPE && lifetimeClosed(lifetime) {
			baseStatus.Teardown = true
		}
	}
	reapDescendants()
	if payload.OmitReapedReceipt {
		_ = statusOut.Close()
		os.Exit(0)
	}
	receipt := researchSupervisedStatus{
		ExitCode:          baseStatus.ExitCode,
		Signaled:          baseStatus.Signaled,
		Teardown:          baseStatus.Teardown,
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

func runSupervisedResearch(ctx context.Context, t ResearchTurn, maxOutput int) (res ResearchTurnResult, result error) {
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
		OmitReapedReceipt: omitReceipt,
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
	readCtx, stopReading := context.WithCancel(ctx)
	defer stopReading()
	client.research = newResearchExchange(readCtx, client.out, t.SandboxOption, stop)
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
	classifySupervisedSetupStatus(&res.Observation, result, supervisedStatus{ExitCode: st.ExitCode, Signaled: st.Signaled, Teardown: st.Teardown}, true, ctxErr)
	return true
}
