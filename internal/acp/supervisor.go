package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const supervisorName = "arteld-acp-turn-supervisor"
const cleanupTimeout = 5 * time.Second

var ErrCleanupPending = errors.New("ACP process cleanup still pending")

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
// if the daemon was killed. FD 4 holds its cleanup lock out of the adapter.
func SupervisorEntrypoint() {
	if os.Args[0] != supervisorName {
		return
	}
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	if _, err := os.Stat("/proc/thread-self/children"); err != nil || unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != nil {
		os.Exit(126)
	}
	lifetime := os.NewFile(3, "turn lifetime")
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
	exited := make(chan struct{})
	go func() { _, _ = adapter.Wait(); close(exited) }()
	stopped := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, lifetime); close(stopped) }()
	select {
	case <-stopped:
		_ = adapter.Kill()
		<-exited
	case <-exited:
	}
	reapDescendants()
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

func runSupervised(ctx context.Context, t Turn) (obs TurnObservation, result error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, errWire
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	cmd := exec.Command("/proc/self/exe") //nolint:noctx // Close the lifetime writer to cancel; the supervisor must survive to reap children.
	cmd.Args[0] = supervisorName
	cmd.Dir, cmd.Env = t.Workspace, t.environment()
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{reader}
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
	stop := func() { _ = writer.Close(); _ = out.Close(); _ = in.Close() }
	cancel := context.AfterFunc(ctx, stop)
	defer cancel()
	defer func() {
		stop()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			var exit *exec.ExitError
			if errors.As(err, &exit) {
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
			} else if err != nil {
				result = ErrCleanupPending
			}
		case <-time.After(cleanupTimeout):
			result = ErrCleanupPending
		}
		if result != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			obs.FailureKind = FailureTimeout
		}
	}()
	if err := json.NewEncoder(writer).Encode(t.Profile.Command); err != nil {
		return TurnObservation{FailureKind: FailureSpawn}, errWire
	}
	client := rpc{in: json.NewEncoder(in), out: bufio.NewScanner(out)}
	client.out.Buffer(make([]byte, 8192), 4<<20)
	return client.run(t)
}
