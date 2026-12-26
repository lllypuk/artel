package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	supervisorName         = "arteld-acp-turn-supervisor"
	commandSupervisorName  = "arteld-command-supervisor"
	researchSupervisorName = "arteld-acp-research-supervisor"
	cleanupTimeout         = 5 * time.Second
	teardownSettleTimeout  = 100 * time.Millisecond
	defaultMaxCmdStdout    = 8 << 20
	defaultMaxCmdStderr    = 64 << 10

	// SetupTempFailExitCode (BSD EX_TEMPFAIL = 75) is the narrow positive exit
	// signal an ACP adapter emits when setup fails due to a proven transient
	// condition strictly before StartACPPrompt. Any other exit code (including
	// generic exit 1, argument error exit 2, config error exit 78, exit 0, or
	// signals) is treated as non-retryable and blocks fail-closed.
	SetupTempFailExitCode = 75
)

var ErrCleanupPending = errors.New("ACP process cleanup still pending")

// SupervisedCommand describes a bounded, process-tree-supervised external command.
type SupervisedCommand struct {
	Command        []string
	Dir            string
	Env            []string
	MaxStdoutBytes int
	MaxStderrBytes int
	CleanupLock    *os.File
}

// SupervisedResult holds the bounded stdout/stderr and exit metadata from a
// supervised external command.
type SupervisedResult struct {
	ExitCode        int
	Stdout          []byte
	Stderr          []byte
	StdoutTruncated bool
	StderrTruncated bool
	Signaled        bool
}

type supervisedStatus struct {
	ExitCode int  `json:"exit_code"`
	Signaled bool `json:"signaled"`
	// Teardown marks a signal termination caused by expected cleanup (this
	// supervisor's SIGKILL of an adapter still running after lifetime EOF),
	// not an adapter crash.
	Teardown bool `json:"teardown,omitempty"`
}

type adapterSupervision struct {
	tryWait      func() (supervisedStatus, bool)
	waitEvent    func() bool
	settle       func()
	kill         func() error
	waitBlocking func(killErr error) supervisedStatus
}

type pipeReadResult struct {
	data      []byte
	truncated bool
	err       error
}

// AcquireCleanupLock fences startup reconciliation against supervisors from a
// killed daemon. An inherited copy keeps this flock until the last turn exits.
func AcquireCleanupLock(ctx context.Context, dataDir string) (*os.File, error) {
	// #nosec G304 -- The daemon owns and locks this private data directory.
	file, err := os.OpenFile(filepath.Join(dataDir, "acp.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	timeout, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	for {
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB) // #nosec G115 -- Valid open descriptor.
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = file.Close()
			return nil, err
		}
		select {
		case <-timeout.Done():
			_ = file.Close()
			return nil, ErrCleanupPending
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// SupervisorEntrypoint handles a private re-exec of the running executable.
// The adapter's stdin/stdout carry ACP. FD 3 reads EOF on daemon death, even
// if the daemon was killed. FD 4 reports the adapter/command exit status after
// reaping descendants, and FD 5 holds the optional cleanup lock out of child
// processes.
func SupervisorEntrypoint() {
	switch os.Args[0] {
	case supervisorName:
		acpSupervisorEntrypoint()
	case commandSupervisorName:
		commandSupervisorEntrypoint()
	case researchSupervisorName:
		researchSupervisorEntrypoint()
	}
}

func acpSupervisorEntrypoint() {
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	unix.CloseOnExec(5)
	if _, err := os.Stat("/proc/thread-self/children"); err != nil || unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != nil {
		os.Exit(126)
	}
	lifetime := os.NewFile(3, "turn lifetime")
	statusOut := os.NewFile(4, "turn status")
	// Only the explicitly configured absolute executable is valid. Give the
	// adapter the three ACP streams, keeping supervisor descriptors private.
	var command []string
	if json.NewDecoder(lifetime).Decode(&command) != nil || len(command) == 0 || !absolute(command[0]) {
		os.Exit(127)
	}
	adapter, err := os.StartProcess(command[0], command, &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
		Sys:   &unix.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		os.Exit(127)
	}
	pid := adapter.Pid
	status := superviseAdapterProcess(pid, lifetime, func(pidfd int) error {
		return killAdapterPID(pid, pidfd)
	})
	_ = adapter.Release()
	reapDescendants()
	_ = json.NewEncoder(statusOut).Encode(status)
	_ = statusOut.Close()
	os.Exit(0)
}

func processExitStatus(st *os.ProcessState) supervisedStatus {
	if st == nil {
		return supervisedStatus{ExitCode: -1, Signaled: true}
	}
	if ws, ok := st.Sys().(syscall.WaitStatus); ok {
		if ws.Signaled() {
			return supervisedStatus{ExitCode: -1, Signaled: true}
		}
		return supervisedStatus{ExitCode: ws.ExitStatus(), Signaled: false}
	}
	return supervisedStatus{ExitCode: st.ExitCode(), Signaled: false}
}

func waitStatusToSupervised(ws unix.WaitStatus, teardownKillSucceeded bool) supervisedStatus {
	if ws.Signaled() {
		return supervisedStatus{
			ExitCode: -1,
			Signaled: true,
			Teardown: teardownForSignal(ws.Signal(), teardownKillSucceeded),
		}
	}
	return supervisedStatus{ExitCode: ws.ExitStatus(), Signaled: false}
}

// teardownForSignal reports whether a signal termination is expected supervisor
// teardown. Only this supervisor's own SIGKILL of an adapter confirmed to be
// still running in the kernel after lifetime EOF counts as teardown; any
// spontaneous signal (including independent SIGKILL and SIGPIPE) vetoes.
func teardownForSignal(sig syscall.Signal, teardownKillSucceeded bool) bool {
	return teardownKillSucceeded && sig == unix.SIGKILL
}

// waitSupervisedAdapter coordinates non-blocking kernel exit detection with
// cleanup signaling in one goroutine. It always checks kernel exit readiness
// before invoking kill (and allows a brief kernel exit settle window after
// lifetime EOF so an adapter already dying from an independent SIGKILL is
// reaped as non-teardown instead of being signaled).
func waitSupervisedAdapter(ops adapterSupervision) supervisedStatus {
	for {
		if status, exited := ops.tryWait(); exited {
			return status
		}
		stopped := ops.waitEvent()
		if status, exited := ops.tryWait(); exited {
			return status
		}
		if stopped {
			if ops.settle != nil {
				ops.settle()
				if status, exited := ops.tryWait(); exited {
					return status
				}
			}
			killErr := ops.kill()
			return ops.waitBlocking(killErr)
		}
	}
}

func superviseAdapterProcess(pid int, lifetime *os.File, kill func(pidfd int) error) supervisedStatus {
	stopR, stopW, pipeErr := os.Pipe()
	if pipeErr == nil {
		defer func() { _ = stopR.Close() }()
		go func() {
			_, _ = io.Copy(io.Discard, lifetime)
			_ = stopW.Close()
		}()
	}
	pidfd, pidfdErr := unix.PidfdOpen(pid, 0)
	if pidfdErr == nil {
		defer func() { _ = unix.Close(pidfd) }()
	}
	return waitSupervisedAdapter(adapterSupervision{
		tryWait: func() (supervisedStatus, bool) {
			return tryReapAdapter(pid)
		},
		waitEvent: func() bool {
			if pidfdErr == nil && pipeErr == nil {
				return pollAdapterOrStop(pidfd, int(stopR.Fd()))
			}
			if pipeErr == nil {
				return pollStopFallback(int(stopR.Fd()))
			}
			_, _ = io.Copy(io.Discard, lifetime)
			return true
		},
		settle: func() {
			if pidfdErr == nil {
				pollAdapterExitSettle(pidfd, teardownSettleTimeout)
			} else {
				time.Sleep(teardownSettleTimeout)
			}
		},
		kill: func() error {
			if pidfdErr == nil {
				return kill(pidfd)
			}
			return kill(-1)
		},
		waitBlocking: func(killErr error) supervisedStatus {
			return reapAdapterBlocking(pid, killErr == nil)
		},
	})
}

func pollAdapterExitSettle(pidfd int, timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}} // #nosec G115 -- Valid open descriptor.
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		ms := max(int(remaining/time.Millisecond), 1)
		n, err := unix.Poll(fds, ms)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || n > 0 {
			return
		}
	}
}

func killAdapterPID(pid, pidfd int) error {
	if pidfd >= 0 {
		return unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0)
	}
	return unix.Kill(pid, unix.SIGKILL)
}

func tryReapAdapter(pid int) (supervisedStatus, bool) {
	for {
		var ws unix.WaitStatus
		wpid, err := unix.Wait4(pid, &ws, unix.WNOHANG, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return supervisedStatus{ExitCode: -1, Signaled: true}, true
		}
		if wpid == 0 {
			return supervisedStatus{}, false
		}
		return waitStatusToSupervised(ws, false), true
	}
}

func reapAdapterBlocking(pid int, teardownKillSucceeded bool) supervisedStatus {
	for {
		var ws unix.WaitStatus
		wpid, err := unix.Wait4(pid, &ws, 0, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || wpid <= 0 {
			return supervisedStatus{ExitCode: -1, Signaled: true}
		}
		return waitStatusToSupervised(ws, teardownKillSucceeded)
	}
}

func pollAdapterOrStop(pidfd, stopFd int) bool {
	fds := []unix.PollFd{
		{Fd: int32(pidfd), Events: unix.POLLIN},  // #nosec G115 -- Valid open descriptor.
		{Fd: int32(stopFd), Events: unix.POLLIN}, // #nosec G115 -- Valid open descriptor.
	}
	for {
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			time.Sleep(5 * time.Millisecond)
			return false
		}
		return fds[1].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0
	}
}

func pollStopFallback(stopFd int) bool {
	fds := []unix.PollFd{{Fd: int32(stopFd), Events: unix.POLLIN}} // #nosec G115 -- Valid open descriptor.
	for {
		n, err := unix.Poll(fds, 5)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			time.Sleep(5 * time.Millisecond)
			return false
		}
		if n == 0 {
			return false
		}
		return fds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0
	}
}

func commandSupervisorEntrypoint() {
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	unix.CloseOnExec(5)
	if _, err := os.Stat("/proc/thread-self/children"); err != nil || unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != nil {
		os.Exit(126)
	}
	lifetime := os.NewFile(3, "command lifetime")
	statusOut := os.NewFile(4, "command status")
	var command []string
	if json.NewDecoder(lifetime).Decode(&command) != nil || len(command) == 0 || !absolute(command[0]) {
		os.Exit(127)
	}
	adapter, err := os.StartProcess(command[0], command, &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
		Sys:   &unix.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		os.Exit(127)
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
	status := supervisedStatus{ExitCode: -1, Signaled: true}
	select {
	case <-stopped:
		_ = unix.Kill(-adapter.Pid, unix.SIGTERM)
		select {
		case <-exited:
		case <-time.After(500 * time.Millisecond):
			_ = unix.Kill(-adapter.Pid, unix.SIGKILL)
			<-exited
		}
	case wo := <-exited:
		status = processExitStatus(wo.state)
	}
	reapDescendants()
	_ = json.NewEncoder(statusOut).Encode(status)
	_ = statusOut.Close()
	os.Exit(0)
}

// Linux reparents orphans, including descendants which created new sessions,
// to this subreaper. Wait4's ECHILD is the completion condition. Never release
// the cleanup lock while an uninterruptible child could still write later.
func reapDescendants() {
	for {
		pid, err := unix.Wait4(-1, nil, unix.WNOHANG, nil)
		if errors.Is(err, unix.ECHILD) {
			return
		}
		if pid > 0 || errors.Is(err, unix.EINTR) {
			continue
		}
		// Children can attach to any Go runtime thread. Kill direct children
		// first, then collect their adopted descendants on subsequent passes.
		files, _ := filepath.Glob("/proc/self/task/*/children")
		for _, path := range files {
			// #nosec G304 -- Paths come exclusively from this process's procfs.
			data, _ := os.ReadFile(path)
			for _, id := range strings.Fields(string(data)) {
				if child, err := strconv.Atoi(id); err == nil && child > 0 {
					_ = unix.Kill(child, unix.SIGKILL)
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func classifySupervisedSetupExit(obs *TurnObservation, result *error, statusRes pipeReadResult, ctxErr error) {
	var st supervisedStatus
	statusOK := statusRes.err == nil && json.Unmarshal(statusRes.data, &st) == nil
	classifySupervisedSetupStatus(obs, result, st, statusOK, ctxErr)
}

// applySupervisedExitVeto keeps a prompted turn's ordinary success but vetoes
// server-side handoff recovery after a confirmed spontaneous adapter exit: a
// nonzero exit code or any signal termination that was not expected supervisor
// teardown (including independent SIGKILL and spontaneous SIGPIPE). Teardown of
// an adapter still running after the prompt (this supervisor's SIGKILL) does
// not veto.
func applySupervisedExitVeto(obs *TurnObservation, result *error, st supervisedStatus, statusOK bool) {
	if !obs.PromptStarted || result == nil || *result != nil || !statusOK {
		return
	}
	if !st.Signaled && st.ExitCode == 0 {
		return
	}
	if st.Signaled && st.Teardown {
		return
	}
	if obs.HandoffClearance != HandoffClearanceDenied {
		obs.HandoffClearance = HandoffClearanceVeto
	}
}

func classifySupervisedSetupStatus(obs *TurnObservation, result *error, st supervisedStatus, statusOK bool, ctxErr error) {
	obs.SetupRetryable = false
	applySupervisedExitVeto(obs, result, st, statusOK)
	if ctxErr != nil || obs.PromptStarted || *result == nil {
		obs.SetupMissingModelOption = false
		return
	}
	if obs.SetupMissingModelOption {
		if !statusOK || (!st.Signaled && st.ExitCode != 0) {
			obs.SetupMissingModelOption = false
			if statusOK && !st.Signaled && st.ExitCode != 0 {
				*result = fmt.Errorf("%w (adapter exited with code %d before prompt)", *result, st.ExitCode)
			}
		}
		return
	}
	if !obs.setupTransportClosed || !errors.Is(*result, errTransportClosed) || !statusOK {
		return
	}
	if !st.Signaled && st.ExitCode == SetupTempFailExitCode {
		obs.SetupRetryable = true
		obs.SetupMissingModelOption = false
		return
	}
	switch {
	case st.Signaled:
		*result = fmt.Errorf("%w (adapter terminated by signal before prompt)", errWire)
	case st.ExitCode != 0:
		*result = fmt.Errorf("%w (adapter exited with code %d before prompt)", errWire, st.ExitCode)
	default:
		*result = fmt.Errorf("%w (adapter exited before completing setup)", errWire)
	}
}

func finalizeSupervisedTurn(obs *TurnObservation, result *error, cleaned bool, statusCh <-chan pipeReadResult, ctxErr error) {
	if cleaned {
		classifySupervisedSetupExit(obs, result, <-statusCh, ctxErr)
	} else {
		obs.SetupRetryable = false
		obs.SetupMissingModelOption = false
	}
	if ctxErr != nil {
		obs.SetupRetryable = false
		obs.SetupMissingModelOption = false
		if *result != nil && errors.Is(ctxErr, context.DeadlineExceeded) {
			obs.FailureKind = FailureTimeout
		}
	}
	if obs.PromptStarted {
		obs.SetupRetryable = false
		obs.SetupMissingModelOption = false
	}
}

func runSupervised(ctx context.Context, t Turn) (obs TurnObservation, result error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, errWire
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	statusR, statusW, err := os.Pipe()
	if err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, errWire
	}
	defer func() { _ = statusR.Close(); _ = statusW.Close() }()
	cmd := exec.Command("/proc/self/exe") //nolint:noctx // Close the lifetime writer to cancel; the supervisor must survive to reap children.
	cmd.Args[0] = supervisorName
	cmd.Dir, cmd.Env = t.Workspace, t.environment()
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{reader, statusW}
	if t.CleanupLock != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, t.CleanupLock)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, errWire
	}
	defer func() { _ = in.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, errWire
	}
	defer func() { _ = out.Close() }()
	if err = cmd.Start(); err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, errors.New("could not start ACP supervisor")
	}
	_ = reader.Close()
	_ = statusW.Close()
	statusCh := make(chan pipeReadResult, 1)
	go func() { statusCh <- readBoundedPipe(statusR, 4096) }()
	var stopOnce sync.Once
	stopAll := func() {
		stopOnce.Do(func() {
			_ = writer.Close()
			_ = out.Close()
			_ = in.Close()
		})
	}
	cancel := context.AfterFunc(ctx, stopAll)
	defer func() {
		cancelUnfired := cancel()
		if result == nil && ctx.Err() == nil && cancelUnfired {
			// Normal prompt completion: close only the lifetime pipe so the
			// supervisor terminates any still-running adapter while ACP stdout
			// stays open, preventing cleanup-induced SIGPIPE on stdout.
			_ = writer.Close()
		} else {
			stopAll()
		}
		cleaned := false
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			var exit *exec.ExitError
			switch {
			case errors.As(err, &exit):
				obs.SetupRetryable = false
				switch exit.ExitCode() {
				case 126:
					obs.FailureKind = FailureSpawn
					result = errors.New("kernel support for ACP process supervision unavailable")
				case 127:
					obs.FailureKind = FailureSpawn
					result = errors.New("configured ACP command unavailable")
				default:
					result = ErrCleanupPending
				}
			case err != nil:
				obs.SetupRetryable = false
				result = ErrCleanupPending
			default:
				cleaned = true
			}
		case <-time.After(cleanupTimeout):
			obs.SetupRetryable = false
			result = ErrCleanupPending
		}
		stopAll()
		finalizeSupervisedTurn(&obs, &result, cleaned, statusCh, ctx.Err())
	}()
	if err := json.NewEncoder(writer).Encode(t.Profile.Command); err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, errWire
	}
	client := rpc{in: json.NewEncoder(in), out: bufio.NewScanner(out)}
	client.out.Buffer(make([]byte, 8192), 4<<20)
	return client.run(t)
}

func readBoundedPipe(r io.Reader, limit int) pipeReadResult {
	if limit <= 0 {
		_, err := io.Copy(io.Discard, r)
		return pipeReadResult{err: err}
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return pipeReadResult{err: err}
	}
	if n > int64(limit) {
		_, drainErr := io.Copy(io.Discard, r)
		return pipeReadResult{data: bytes.Clone(buf.Bytes()[:limit]), truncated: true, err: drainErr}
	}
	return pipeReadResult{data: bytes.Clone(buf.Bytes())}
}

func waitSupervisorProcess(cmd *exec.Cmd, kind string) error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			switch exit.ExitCode() {
			case 126:
				return errors.New("kernel support for " + kind + " supervision unavailable")
			case 127:
				return errors.New("configured " + kind + " command unavailable")
			default:
				return ErrCleanupPending
			}
		}
		if err != nil {
			return ErrCleanupPending
		}
		return nil
	case <-time.After(cleanupTimeout):
		return ErrCleanupPending
	}
}

type commandPipes struct {
	lifeR, lifeW     *os.File
	statusR, statusW *os.File
	outR, outW       *os.File
	errR, errW       *os.File
}

func openCommandPipes() (commandPipes, error) {
	var p commandPipes
	var err error
	if p.lifeR, p.lifeW, err = os.Pipe(); err != nil {
		return p, errWire
	}
	if p.statusR, p.statusW, err = os.Pipe(); err != nil {
		p.closeAll()
		return p, errWire
	}
	if p.outR, p.outW, err = os.Pipe(); err != nil {
		p.closeAll()
		return p, errWire
	}
	if p.errR, p.errW, err = os.Pipe(); err != nil {
		p.closeAll()
		return p, errWire
	}
	return p, nil
}

func (p commandPipes) closeChildSides() {
	_ = p.lifeR.Close()
	_ = p.statusW.Close()
	_ = p.outW.Close()
	_ = p.errW.Close()
}

func (p commandPipes) closeParentSides() {
	_ = p.lifeW.Close()
	_ = p.statusR.Close()
	_ = p.outR.Close()
	_ = p.errR.Close()
}

func (p commandPipes) closeAll() {
	for _, f := range []*os.File{p.lifeR, p.lifeW, p.statusR, p.statusW, p.outR, p.outW, p.errR, p.errW} {
		if f != nil {
			_ = f.Close()
		}
	}
}

func validateSupervisedCommand(ctx context.Context, cfg SupervisedCommand) (int, int, error) {
	if _, ok := ctx.Deadline(); !ok {
		return 0, 0, errors.New("command deadline required")
	}
	if len(cfg.Command) == 0 || !absolute(cfg.Command[0]) || !absolute(cfg.Dir) {
		return 0, 0, errors.New("absolute command and working directory required")
	}
	maxOut, maxErr := cfg.MaxStdoutBytes, cfg.MaxStderrBytes
	if maxOut <= 0 {
		maxOut = defaultMaxCmdStdout
	}
	if maxErr <= 0 {
		maxErr = defaultMaxCmdStderr
	}
	return maxOut, maxErr, nil
}

func awaitCommandIO(ctx context.Context, outCh, errCh, statusCh <-chan pipeReadResult) (pipeReadResult, pipeReadResult, pipeReadResult, bool) {
	type streams struct{ out, stderr, status pipeReadResult }
	ioDone := make(chan streams, 1)
	go func() {
		ioDone <- streams{<-outCh, <-errCh, <-statusCh}
	}()
	select {
	case res := <-ioDone:
		return res.out, res.stderr, res.status, true
	case <-ctx.Done():
		select {
		case res := <-ioDone:
			return res.out, res.stderr, res.status, true
		case <-time.After(cleanupTimeout):
			return pipeReadResult{}, pipeReadResult{}, pipeReadResult{}, false
		}
	}
}

// RunSupervisedCommand executes a non-ACP command under a dedicated subreaper
// supervisor, capturing bounded stdout and stderr and reaping all descendants
// on completion, cancellation, or timeout.
func RunSupervisedCommand(ctx context.Context, cfg SupervisedCommand) (SupervisedResult, error) {
	maxOut, maxErr, err := validateSupervisedCommand(ctx, cfg)
	if err != nil {
		return SupervisedResult{}, err
	}
	pipes, err := openCommandPipes()
	if err != nil {
		return SupervisedResult{}, err
	}
	cmd := exec.Command("/proc/self/exe") //nolint:noctx // Close the lifetime writer to cancel; the supervisor must survive to reap children.
	cmd.Args[0] = commandSupervisorName
	cmd.Dir, cmd.Env = cfg.Dir, cfg.Env
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	cmd.Stdout = pipes.outW
	cmd.Stderr = pipes.errW
	cmd.ExtraFiles = []*os.File{pipes.lifeR, pipes.statusW}
	if cfg.CleanupLock != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, cfg.CleanupLock)
	}
	if err = cmd.Start(); err != nil {
		pipes.closeAll()
		return SupervisedResult{}, errors.New("could not start command supervisor")
	}
	pipes.closeChildSides()
	defer pipes.closeParentSides()

	outCh := make(chan pipeReadResult, 1)
	errCh := make(chan pipeReadResult, 1)
	statusCh := make(chan pipeReadResult, 1)
	go func() { outCh <- readBoundedPipe(pipes.outR, maxOut) }()
	go func() { errCh <- readBoundedPipe(pipes.errR, maxErr) }()
	go func() { statusCh <- readBoundedPipe(pipes.statusR, 4096) }()

	stop := context.AfterFunc(ctx, func() { _ = pipes.lifeW.Close() })
	defer stop()
	if err = json.NewEncoder(pipes.lifeW).Encode(cfg.Command); err != nil {
		_ = pipes.lifeW.Close()
		if waitErr := waitSupervisorProcess(cmd, "command"); waitErr != nil {
			return SupervisedResult{}, waitErr
		}
		return SupervisedResult{}, errWire
	}
	outRes, errRes, statusRes, ok := awaitCommandIO(ctx, outCh, errCh, statusCh)
	if !ok {
		go func() { _ = cmd.Wait() }()
		return SupervisedResult{}, ErrCleanupPending
	}
	_ = pipes.lifeW.Close()
	stop()
	if err = waitSupervisorProcess(cmd, "command"); err != nil {
		return SupervisedResult{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return SupervisedResult{
			ExitCode:        -1,
			Stdout:          outRes.data,
			Stderr:          errRes.data,
			StdoutTruncated: outRes.truncated,
			StderrTruncated: errRes.truncated,
			Signaled:        true,
		}, ctxErr
	}
	var st supervisedStatus
	if statusRes.err != nil || json.Unmarshal(statusRes.data, &st) != nil || outRes.err != nil || errRes.err != nil {
		return SupervisedResult{}, errWire
	}
	return SupervisedResult{
		ExitCode:        st.ExitCode,
		Stdout:          outRes.data,
		Stderr:          errRes.data,
		StdoutTruncated: outRes.truncated,
		StderrTruncated: errRes.truncated,
		Signaled:        st.Signaled,
	}, nil
}
