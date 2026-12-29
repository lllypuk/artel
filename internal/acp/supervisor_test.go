package acp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunSupervisedCommandStreamsExitCodesAndTruncation(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "cmd.py")
	src := `import sys
mode = sys.argv[1]
if mode == "exit1":
    sys.stdout.write('{"ok":true}')
    sys.stderr.write("progress-line\n")
    sys.exit(1)
if mode == "exit2":
    sys.stderr.write("boom\n")
    sys.exit(2)
if mode == "big":
    sys.stdout.write("A" * 200)
    sys.stderr.write("B" * 100)
    sys.exit(0)
sys.stdout.write("ok")
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := RunSupervisedCommand(ctx, SupervisedCommand{
		Command: []string{python, script, "exit1"},
		Dir:     dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 1 || res.Signaled || string(res.Stdout) != `{"ok":true}` || string(res.Stderr) != "progress-line\n" {
		t.Fatalf("unexpected exit1 result: %+v", res)
	}

	res, err = RunSupervisedCommand(ctx, SupervisedCommand{
		Command: []string{python, script, "exit2"},
		Dir:     dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 2 || res.Signaled || len(res.Stdout) != 0 || string(res.Stderr) != "boom\n" {
		t.Fatalf("unexpected exit2 result: %+v", res)
	}

	res, err = RunSupervisedCommand(ctx, SupervisedCommand{
		Command:        []string{python, script, "big"},
		Dir:            dir,
		MaxStdoutBytes: 32,
		MaxStderrBytes: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || !res.StdoutTruncated || !res.StderrTruncated ||
		!bytes.Equal(res.Stdout, bytes.Repeat([]byte("A"), 32)) ||
		!bytes.Equal(res.Stderr, bytes.Repeat([]byte("B"), 16)) {
		t.Fatalf("unexpected truncated result: %+v", res)
	}
}

func TestRunSupervisedCommandTimeoutReapsSetsidGrandchild(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	childPidFile := filepath.Join(dir, "child.pid")
	script := filepath.Join(dir, "hang.py")
	src := `import os, subprocess, sys, time
pid_file, child_file = sys.argv[1], sys.argv[2]
with open(child_file, "w") as f:
    f.write(str(os.getpid()))
proc = subprocess.Popen(
    [sys.executable, "-c", "import time; time.sleep(30)"],
    start_new_session=True,
    stdin=subprocess.DEVNULL,
    stdout=subprocess.DEVNULL,
    stderr=subprocess.DEVNULL,
)
with open(pid_file, "w") as f:
    f.write(str(proc.pid))
sys.stdout.write("started\n")
sys.stdout.flush()
time.sleep(30)
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
	defer cancel()
	res, err := RunSupervisedCommand(ctx, SupervisedCommand{
		Command: []string{python, script, pidFile, childPidFile},
		Dir:     dir,
	})
	if !errors.Is(err, context.DeadlineExceeded) || !res.Signaled {
		t.Fatalf("expected deadline signaled error, got res=%+v err=%v", res, err)
	}
	for _, p := range []string{childPidFile, pidFile} {
		raw, readErr := os.ReadFile(p) // #nosec G304 -- Test temp dir PID file.
		if readErr != nil {
			t.Fatalf("missing PID file %s: %v", p, readErr)
		}
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		if convErr != nil || pid <= 0 {
			t.Fatalf("invalid PID %q: %v", string(raw), convErr)
		}
		if killErr := syscall.Kill(pid, 0); !errors.Is(killErr, syscall.ESRCH) {
			t.Fatalf("process %d from %s still alive: %v", pid, p, killErr)
		}
	}
}

func TestSupervisorDoesNotLeakTestGORACEToChildren(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "check_env.py")
	src := `import os, sys
if "GORACE" in os.environ:
    sys.stderr.write("leaked GORACE=" + os.environ["GORACE"] + "\n")
    sys.exit(9)
sys.stdout.write("clean:" + os.environ.get("ARTEL_SENTINEL", ""))
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	backing := []string{"PATH=/usr/bin:/bin", "ARTEL_SENTINEL=ok", "ARTEL_BEYOND_LEN=untouched"}
	wantBacking := append([]string(nil), backing...)
	callerEnv := backing[:2]
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := RunSupervisedCommand(ctx, SupervisedCommand{
		Command: []string{python, script},
		Dir:     dir,
		Env:     callerEnv,
	})
	if err != nil {
		t.Fatalf("RunSupervisedCommand failed: %v", err)
	}
	if res.ExitCode != 0 || string(res.Stdout) != "clean:ok" || len(res.Stderr) != 0 {
		t.Fatalf("unexpected command result: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
	for i := range wantBacking {
		if backing[i] != wantBacking[i] {
			t.Fatalf("caller backing env[%d] mutated: got %q want %q", i, backing[i], wantBacking[i])
		}
	}
}
