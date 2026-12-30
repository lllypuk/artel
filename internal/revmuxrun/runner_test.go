package revmuxrun

import (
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
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
)

func TestMain(m *testing.M) {
	acp.SupervisorEntrypoint()
	os.Exit(m.Run())
}

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed local git command in temporary test directory.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupGitRange(t *testing.T) (repoDir, base, head string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitFixture(t, repoDir, "init", "-q")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitFixture(t, repoDir, "add", "a.txt")
	runGitFixture(t, repoDir, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-qm", "base")
	base = runGitFixture(t, repoDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitFixture(t, repoDir, "add", "a.txt")
	runGitFixture(t, repoDir, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-qm", "change")
	head = runGitFixture(t, repoDir, "rev-parse", "HEAD")
	return repoDir, base, head
}

func writeFakeRevmuxBinary(t *testing.T, modeFile string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-revmux")
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!" + python + `
import json, os, subprocess, sys, time

argv = sys.argv[1:]
mode = open(` + strconv.Quote(modeFile) + `).read().strip()

def flag_val(prefix):
    for a in argv:
        if a.startswith(prefix):
            return a[len(prefix):]
    return ""

task = flag_val("--task=")
run_name = flag_val("--run=")
tasks_dir = flag_val("--tasks-dir=")
workdir = flag_val("--workdir=")
profile = flag_val("--profile=")
config_dir = flag_val("--config-dir=")

if "--force" in argv or "--markdown" in argv:
    sys.stderr.write("forbidden flag\n")
    sys.exit(2)

if argv[-1] == "config":
    assert "--agy-bin=agy" in argv, argv
    print(json.dumps({"profiles": [{"name": profile, "roster": [{"executor": "agy"}], "stages": [{"executor": "codex"}]}]}))
    sys.exit(0)

if len(argv) > 0 and argv[-1] == "new":
    if mode == "escape_path":
        print(json.dumps({
            "task_dir": "/tmp/evil",
            "task_file": "/tmp/evil/task.md",
            "round_dir": "/tmp/evil/r",
            "input_dir": "/tmp/evil/r/input",
            "scope": "/tmp/evil/r/input/scope.md",
            "goal": "/tmp/evil/r/input/goal.md",
            "created": ["task_file"]
        }))
        sys.exit(0)
    task_dir = os.path.join(tasks_dir, task)
    round_dir = os.path.join(task_dir, run_name)
    input_dir = os.path.join(round_dir, "input")
    os.makedirs(input_dir, exist_ok=True)
    task_file = os.path.join(task_dir, "task.md")
    created = ["round_dir", "input_dir"]
    if not os.path.exists(task_file):
        open(task_file, "w").write("# template\n")
        created.extend(["task_dir", "task_file"])
    print(json.dumps({
        "task_dir": task_dir,
        "task_file": task_file,
        "round_dir": round_dir,
        "input_dir": input_dir,
        "scope": os.path.join(input_dir, "scope.md"),
        "goal": os.path.join(input_dir, "goal.md"),
        "created": created,
    }))
    sys.exit(0)

# Verify clean cwd and stripped environment.
assert not os.path.exists(os.path.join(os.getcwd(), ".revmux")), "cwd must not contain .revmux"
assert "ANTHROPIC_API_KEY" not in os.environ
assert "CLAUDECODE" not in os.environ
assert "ARTEL_OWNER_TOKEN" not in os.environ
assert "GIT_DIR" not in os.environ

round_dir = os.path.join(tasks_dir, task, run_name)
input_dir = os.path.join(round_dir, "input")
assert os.path.isfile(os.path.join(input_dir, "scope.md"))
assert os.path.isfile(os.path.join(input_dir, "goal.md"))
assert not os.path.exists(os.path.join(input_dir, "profile.md"))
open(os.path.join(round_dir, "recorded-args.json"), "w").write(json.dumps({
    "argv": argv, "cwd": os.getcwd(), "workdir": workdir, "config_dir": config_dir, "profile": profile,
    "home": os.environ.get("HOME", ""), "tmpdir": os.environ.get("TMPDIR", ""),
    "scope": open(os.path.join(input_dir, "scope.md")).read(),
    "goal": open(os.path.join(input_dir, "goal.md")).read(),
}))

if mode == "timeout":
    proc = subprocess.Popen(
        [sys.executable, "-c", "import time; time.sleep(30)"],
        start_new_session=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL
    )
    open(os.path.join(tasks_dir, "grandchild.pid"), "w").write(str(proc.pid))
    time.sleep(30)

if mode == "minor_pass":
    sys.stderr.write("stderr progress must not pollute json\n")
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {"expected": 2, "reported": 2, "degraded": [], "agents": [{"name": "reviewer", "degraded": False}, {"name": "adversarial", "degraded": False}]},
        "findings": [{"id": "m1", "file": "a.txt", "line": 1, "severity": "minor", "confidence": 75, "title": "minor", "verdict": "confirmed", "sources": ["bugs+impl"], "lenses": ["quality"]}],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }))
    sys.exit(1)

if mode == "degraded":
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {"expected": 2, "reported": 1, "degraded": ["adversarial"], "agents": [{"name": "reviewer", "degraded": False}, {"name": "adversarial", "degraded": True}]},
        "findings": [],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 0,
    }))
    sys.exit(0)

if mode == "exit2":
    sys.stderr.write("fatal tool error\n")
    sys.exit(2)

print(json.dumps({
    "scope": {"task": task, "run": run_name},
    "sources": {"expected": 2, "reported": 2, "degraded": [], "agents": [{"name": "reviewer", "degraded": False}, {"name": "adversarial", "degraded": False}]},
    "findings": [],
    "open_questions": [],
    "gate_passed": True,
    "gating_count": 0,
}))
sys.exit(0)
`
	// #nosec G306 -- Executable test fixture binary inside temporary test directory.
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func setupRunnerTestFixture(t *testing.T) (modeFile string, cfg Config, in RunInput, reviewsRoot, reqID string) {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "secret-should-not-leak")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("ARTEL_OWNER_TOKEN", "owner-secret")
	t.Setenv("GIT_DIR", "/nonexistent-parent-git")

	repoDir, base, head := setupGitRange(t)
	if err := os.MkdirAll(filepath.Join(repoDir, ".revmux"), 0o700); err != nil {
		t.Fatal(err)
	}
	modeFile = filepath.Join(t.TempDir(), "mode")
	bin := writeFakeRevmuxBinary(t, modeFile)
	cfgDir := filepath.Join(t.TempDir(), "revmux-cfg")
	homeDir := filepath.Join(t.TempDir(), "revmux-home")
	for _, d := range []string{cfgDir, homeDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	reviewsRoot = filepath.Join(t.TempDir(), "data.reviews")
	reqID = uuid.NewV4().String()

	cfg = Config{
		Binary:       bin,
		ConfigDir:    cfgDir,
		Home:         homeDir,
		Timeout:      5 * time.Second,
		CodexSandbox: "read-only",
	}
	in = RunInput{
		RequestID:    reqID,
		Branch:       "artel/request/" + reqID,
		BaseRevision: base,
		HeadRevision: head,
		RevmuxTask:   "artel-" + reqID,
		RevmuxRun:    "01-initial",
		Profile:      "hybrid",
		MaxRounds:    3,
		Workdir:      repoDir,
		ReviewsRoot:  reviewsRoot,
		Goal:         "Implement feature",
		Verification: "All tests pass",
		CardTitles:   []string{"Card 1"},
	}
	return modeFile, cfg, in, reviewsRoot, reqID
}

func TestRunnerIsolationAndMinorPass(t *testing.T) {
	modeFile, cfg, in, reviewsRoot, reqID := setupRunnerTestFixture(t)

	in.Goal = strings.Repeat("x", 16000) + "last criterion"
	in.Verification = strings.Repeat("y", 8000) + "last check"
	if err := os.WriteFile(modeFile, []byte("minor_pass"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := Run(t.Context(), cfg, in)
	if res.Outcome != OutcomePassed || res.ExitCode != 1 || !res.GatePassed || len(res.Findings) != 1 {
		t.Fatalf("unexpected minor_pass result: %+v", res)
	}

	rawArgs, err := os.ReadFile(filepath.Join(reviewsRoot, reqID, "tasks", in.RevmuxTask, in.RevmuxRun, "recorded-args.json")) // #nosec G304 -- Test dir.
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(rawArgs)
	if !strings.Contains(argsStr, in.Goal) || !strings.Contains(argsStr, in.Verification) {
		t.Fatal("reviewer did not receive full goal and verification")
	}
	if strings.Contains(argsStr, "--force") || strings.Contains(argsStr, "--markdown") ||
		!strings.Contains(argsStr, in.BaseRevision) || !strings.Contains(argsStr, in.HeadRevision) || !strings.Contains(argsStr, "--max-rounds=3") {
		t.Fatalf("unexpected recorded args/scope: %s", argsStr)
	}
}

func TestRunnerAcceptsMaxEffectiveReviewRoundsAndRejectsAboveCeiling(t *testing.T) {
	modeFile, cfg, in, reviewsRoot, reqID := setupRunnerTestFixture(t)
	if err := os.WriteFile(modeFile, []byte("minor_pass"), 0o600); err != nil {
		t.Fatal(err)
	}
	in.RevmuxRun = "06-max-effective"
	in.MaxRounds = domain.MaxEffectiveReviewMaxRounds
	res := Run(t.Context(), cfg, in)
	if res.Outcome != OutcomePassed || !res.GatePassed {
		t.Fatalf("expected MaxRounds=%d to succeed, got %+v", domain.MaxEffectiveReviewMaxRounds, res)
	}
	rawArgs, err := os.ReadFile(filepath.Join(reviewsRoot, reqID, "tasks", in.RevmuxTask, in.RevmuxRun, "recorded-args.json")) // #nosec G304 -- Test dir.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawArgs), "--max-rounds=8") {
		t.Fatalf("expected --max-rounds=8 forwarded to revmux, got: %s", string(rawArgs))
	}

	in.RevmuxRun = "07-over-ceiling"
	in.MaxRounds = domain.MaxEffectiveReviewMaxRounds + 1
	over := Run(t.Context(), cfg, in)
	if over.Outcome != OutcomeError || !strings.Contains(over.Reason, "invalid revmux max_rounds") {
		t.Fatalf("expected MaxRounds=%d rejected, got %+v", in.MaxRounds, over)
	}
}

func TestRunnerDegradedErrorAndPathEscape(t *testing.T) {
	modeFile, cfg, in, _, _ := setupRunnerTestFixture(t)

	in.RevmuxRun = "02-retry"
	if err := os.WriteFile(modeFile, []byte("degraded"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := Run(t.Context(), cfg, in)
	if res.Outcome != OutcomeDegraded || !strings.Contains(res.Reason, "adversarial") {
		t.Fatalf("expected degraded outcome, got %+v", res)
	}

	in.RevmuxRun = "03-err"
	if err := os.WriteFile(modeFile, []byte("exit2"), 0o600); err != nil {
		t.Fatal(err)
	}
	res = Run(t.Context(), cfg, in)
	if res.Outcome != OutcomeError || res.ExitCode != 2 {
		t.Fatalf("expected exit 2 error outcome, got %+v", res)
	}

	in.RevmuxRun = "04-escape"
	if err := os.WriteFile(modeFile, []byte("escape_path"), 0o600); err != nil {
		t.Fatal(err)
	}
	res = Run(t.Context(), cfg, in)
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "escaped") {
		t.Fatalf("expected path escape error, got %+v", res)
	}
}

func TestRunnerTimeoutReapsGrandchild(t *testing.T) {
	modeFile, cfg, in, reviewsRoot, reqID := setupRunnerTestFixture(t)
	in.RevmuxRun = "05-timeout"
	// Keep the fixture’s five-second budget. Race builds also wait for the
	// new and config supervisors to exit before the review starts.
	if err := os.WriteFile(modeFile, []byte("timeout"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := Run(t.Context(), cfg, in)
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "timed out") {
		t.Fatalf("expected timeout outcome, got %+v", res)
	}
	pidBytes, err := os.ReadFile(filepath.Join(reviewsRoot, reqID, "tasks", "grandchild.pid")) // #nosec G304 -- Test dir.
	if err != nil {
		t.Fatal(err)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if convErr != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Fatalf("expected timeout grandchild %d reaped, err=%v", pid, convErr)
	}
}

func TestRunnerSymlinkedBinaryAndWorkdirEscapeRejection(t *testing.T) {
	modeFile, cfg, in, _, _ := setupRunnerTestFixture(t)
	if err := os.WriteFile(modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(t.TempDir(), "revmux-link")
	if err := os.Symlink(cfg.Binary, linkPath); err != nil {
		t.Fatal(err)
	}
	cfg.Binary = linkPath
	res := Run(t.Context(), cfg, in)
	if res.Outcome != OutcomePassed || !res.GatePassed {
		t.Fatalf("expected symlinked revmux binary to succeed, got %+v", res)
	}

	inWorkdirBin := filepath.Join(in.Workdir, "evil-revmux")
	// #nosec G306 -- Executable test fixture inside temporary repo directory.
	if err := os.WriteFile(inWorkdirBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	badLink := filepath.Join(t.TempDir(), "bad-revmux-link")
	if err := os.Symlink(inWorkdirBin, badLink); err != nil {
		t.Fatal(err)
	}
	cfg.Binary = badLink
	in.RevmuxRun = "02-after-fix"
	res = Run(t.Context(), cfg, in)
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "resolves inside workdir") {
		t.Fatalf("expected workdir symlink rejection, got %+v", res)
	}

	tools := t.TempDir()
	cfg.Binary = linkPath
	cfg.PathDirs = []string{tools}
	if err := os.Symlink(inWorkdirBin, filepath.Join(tools, "pi")); err != nil {
		t.Fatal(err)
	}
	if res = Run(t.Context(), cfg, in); res.Outcome != OutcomePassed {
		t.Fatalf("unused pi must not block review: %+v", res)
	}
	in.RevmuxRun = "03-final"
	if err := os.Symlink(inWorkdirBin, filepath.Join(tools, "codex")); err != nil {
		t.Fatal(err)
	}
	if res = Run(t.Context(), cfg, in); res.Outcome != OutcomeError || !strings.Contains(res.Reason, "resolves inside workdir") {
		t.Fatalf("expected checkout-controlled PATH executable rejection, got %+v", res)
	}
}

func TestRunnerRejectsIntermediateSymlinkHopInProtectedRoots(t *testing.T) {
	_, cfg, in, _, _ := setupRunnerTestFixture(t)
	siblingWT := t.TempDir()
	in.ProtectedRoots = append(in.ProtectedRoots, siblingWT)

	bounceBin := filepath.Join(siblingWT, "revmux-bounce")
	if err := os.Symlink(cfg.Binary, bounceBin); err != nil {
		t.Fatal(err)
	}
	extViaBounce := filepath.Join(t.TempDir(), "revmux-via-sibling")
	if err := os.Symlink(bounceBin, extViaBounce); err != nil {
		t.Fatal(err)
	}
	cfgBounce := cfg
	cfgBounce.Binary = extViaBounce
	res := Run(t.Context(), cfgBounce, in)
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "overlaps protected paths") {
		t.Fatalf("expected intermediate symlink hop through protected sibling worktree to fail, got %+v", res)
	}

	agyBounce := filepath.Join(siblingWT, "agy-bounce")
	if err := os.Symlink(cfg.Binary, agyBounce); err != nil {
		t.Fatal(err)
	}
	extAgyViaBounce := filepath.Join(t.TempDir(), "agy-via-sibling")
	if err := os.Symlink(agyBounce, extAgyViaBounce); err != nil {
		t.Fatal(err)
	}
	cfgAgy := cfg
	cfgAgy.AgyBin = extAgyViaBounce
	res = Run(t.Context(), cfgAgy, in)
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "overlaps protected paths") {
		t.Fatalf("expected AgyBin intermediate symlink hop through protected sibling worktree to fail, got %+v", res)
	}
}

func TestRunnerCleanupPendingPreservesTypedError(t *testing.T) {
	_, cfg, in, reviewsRoot, reqID := setupRunnerTestFixture(t)
	orig := runSupervisedCommand
	t.Cleanup(func() { runSupervisedCommand = orig })

	t.Run("new-stage", func(t *testing.T) {
		calls := 0
		runSupervisedCommand = func(context.Context, acp.SupervisedCommand) (acp.SupervisedResult, error) {
			calls++
			return acp.SupervisedResult{}, acp.ErrCleanupPending
		}
		res := Run(t.Context(), cfg, in)
		if calls != 1 || res.Outcome != OutcomeCleanupPending || !errors.Is(res.Err, acp.ErrCleanupPending) {
			t.Fatalf("expected cleanup pending from new stage without second call, calls=%d res=%+v", calls, res)
		}
	})

	t.Run("review-stage", func(t *testing.T) {
		calls := 0
		runSupervisedCommand = func(_ context.Context, cmd acp.SupervisedCommand) (acp.SupervisedResult, error) {
			calls++
			if cmd.Command[len(cmd.Command)-1] == "config" {
				return acp.SupervisedResult{Stdout: []byte(`{"profiles":[{"name":"hybrid","roster":[{"executor":"codex"}],"stages":[]}]}`)}, nil
			}
			if calls == 1 {
				roundDir := filepath.Join(reviewsRoot, reqID, "tasks", in.RevmuxTask, in.RevmuxRun)
				inputDir := filepath.Join(roundDir, "input")
				if err := os.MkdirAll(inputDir, 0o700); err != nil {
					t.Fatal(err)
				}
				taskFile := filepath.Join(reviewsRoot, reqID, "tasks", in.RevmuxTask, "task.md")
				if err := os.WriteFile(taskFile, []byte("# task\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				payload := `{"task_dir":` + strconv.Quote(filepath.Dir(roundDir)) +
					`,"task_file":` + strconv.Quote(taskFile) +
					`,"round_dir":` + strconv.Quote(roundDir) +
					`,"input_dir":` + strconv.Quote(inputDir) +
					`,"scope":` + strconv.Quote(filepath.Join(inputDir, "scope.md")) +
					`,"goal":` + strconv.Quote(filepath.Join(inputDir, "goal.md")) +
					`,"created":["input_dir"]}`
				return acp.SupervisedResult{ExitCode: 0, Stdout: []byte(payload)}, nil
			}
			return acp.SupervisedResult{}, acp.ErrCleanupPending
		}
		in.RevmuxRun = "02-after-fix"
		res := Run(t.Context(), cfg, in)
		if calls != 3 || res.Outcome != OutcomeCleanupPending || !errors.Is(res.Err, acp.ErrCleanupPending) {
			t.Fatalf("expected cleanup pending from review stage, calls=%d res=%+v", calls, res)
		}
	})
}

func TestRunnerRechecksDispatchBeforeEachCommand(t *testing.T) {
	orig := runSupervisedCommand
	for _, stop := range []int{1, 2, 3} {
		t.Run(strconv.Itoa(stop), func(t *testing.T) {
			mode, cfg, in, _, _ := setupRunnerTestFixture(t)
			if err := os.WriteFile(mode, []byte("minor_pass"), 0o600); err != nil {
				t.Fatal(err)
			}
			checks, starts := 0, 0
			in.BeforeCommand = func(context.Context) error {
				checks++
				if starts+1 != checks {
					t.Fatal("check was not adjacent to a launch")
				}
				if checks == stop {
					return errors.New("private rejection")
				}
				return nil
			}
			t.Cleanup(func() { runSupervisedCommand = orig })
			runSupervisedCommand = func(ctx context.Context, cmd acp.SupervisedCommand) (acp.SupervisedResult, error) {
				starts++
				return orig(ctx, cmd)
			}
			result := Run(t.Context(), cfg, in)
			if result.Outcome != OutcomeError || starts != stop-1 || checks != stop || strings.Contains(result.Reason, "private rejection") {
				t.Fatalf("fence %d: starts=%d checks=%d result=%+v", stop, starts, checks, result)
			}
		})
	}
}

func TestBeforeReviewLaunchRespectsFinalGuardAndPreSpawnFailure(t *testing.T) {
	orig := runSupervisedCommand
	t.Cleanup(func() { runSupervisedCommand = orig })

	t.Run("final_before_command_rejection_skips_launch_hook", func(t *testing.T) {
		mode, cfg, in, _, _ := setupRunnerTestFixture(t)
		if err := os.WriteFile(mode, []byte("minor_pass"), 0o600); err != nil {
			t.Fatal(err)
		}
		checks, launches := 0, 0
		in.BeforeCommand = func(context.Context) error {
			checks++
			if checks == 3 {
				return errors.New("project archived right before spawn")
			}
			return nil
		}
		in.BeforeReviewLaunch = func(context.Context) error {
			launches++
			return nil
		}
		res := Run(t.Context(), cfg, in)
		if res.Outcome != OutcomeError || checks != 3 || launches != 0 {
			t.Fatalf("expected 0 launch hooks when 3rd BeforeCommand rejects, checks=%d launches=%d res=%+v", checks, launches, res)
		}
	})

	t.Run("real_supervisor_missing_binary_on_launch_sets_pre_spawn", func(t *testing.T) {
		mode, cfg, in, _, _ := setupRunnerTestFixture(t)
		if err := os.WriteFile(mode, []byte("minor_pass"), 0o600); err != nil {
			t.Fatal(err)
		}
		calls := 0
		runSupervisedCommand = func(ctx context.Context, cmd acp.SupervisedCommand) (acp.SupervisedResult, error) {
			calls++
			if calls == 3 {
				// Use the real command supervisor with a missing executable to exercise exit 127.
				broken := cmd
				broken.Command = append([]string{filepath.Join(t.TempDir(), "missing-revmux")}, cmd.Command[1:]...)
				return orig(ctx, broken)
			}
			return orig(ctx, cmd)
		}
		res := Run(t.Context(), cfg, in)
		if res.Outcome != OutcomeError || !res.PreSpawnFailed {
			t.Fatalf("expected real supervisor exit 127 to set PreSpawnFailed=true, res=%+v", res)
		}
	})
}
