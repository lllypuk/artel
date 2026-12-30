package revmuxrun

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func writeDiagnosticFakeRevmuxBinary(t *testing.T, modeFile string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-revmux-diag")
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!" + python + `
import json, os, sys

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
profile = flag_val("--profile=")
idle_flag = flag_val("--idle-timeout=")
hard_flag = flag_val("--hard-timeout=")

idle_val, idle_src = ("2m0s", "default")
if idle_flag:
    idle_val, idle_src = (idle_flag, "flag")
hard_val, hard_src = ("20m0s", "default")
if hard_flag:
    hard_val, hard_src = (hard_flag, "flag")

if argv and argv[-1] == "config":
    print(json.dumps({
        "knobs": [
            {"name": "idle-timeout", "value": idle_val, "source": idle_src},
            {"name": "hard-timeout", "value": hard_val, "source": hard_src},
        ],
        "profiles": [{"name": profile, "roster": [{"executor": "agy"}], "stages": [{"executor": "codex"}]}],
    }))
    sys.exit(0)

if argv and argv[-1] == "new":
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

round_dir = os.path.join(tasks_dir, task, run_name)
stages_dir = os.path.join(round_dir, "stages")
os.makedirs(stages_dir, exist_ok=True)

if mode == "synthesis_idle_timeout":
    # 4/4 finders completed and wrote stages/1-found.json; synthesis watchdog-killed around 122s (exit 2).
    with open(os.path.join(stages_dir, "1-found.json"), "w") as f:
        json.dump({
            "sources": {
                "expected": 4,
                "reported": 4,
                "degraded": [],
                "agents": [
                    {"name": "bugs", "degraded": False},
                    {"name": "impl", "degraded": False},
                    {"name": "security", "degraded": False},
                    {"name": "peer", "degraded": False},
                ],
            }
        }, f)
    with open(os.path.join(round_dir, "events.jsonl"), "w") as f:
        for ev in [
            {"kind": "stage", "stage": "find", "at": "2026-12-30T10:00:00Z"},
            {"kind": "agent_done", "agent": "bugs", "at": "2026-12-30T10:01:00Z"},
            {"kind": "stage", "stage": "synthesis", "at": "2026-12-30T10:02:00Z"},
            {"kind": "agent_retried", "agent": "synthesis", "text": "synthesis exited -1", "at": "2026-12-30T10:04:02Z"},
        ]:
            f.write(json.dumps(ev) + "\n")
    sys.stderr.write("synthesis stage: synthesis exited -1 (SECRET_INTERNAL_STDERR)\n")
    sys.exit(2)

if mode == "synthesis_passes_with_6m":
    assert idle_flag == "6m0s", f"expected --idle-timeout=6m0s, got {argv}"
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {
            "expected": 4,
            "reported": 4,
            "degraded": [],
            "agents": [
                {"name": "bugs", "degraded": False},
                {"name": "impl", "degraded": False},
                {"name": "security", "degraded": False},
                {"name": "peer", "degraded": False},
            ],
        },
        "findings": [],
        "gate_passed": True,
        "gating_count": 0,
    }))
    sys.exit(0)

if mode == "degraded_hybrid_final_6m":
    assert idle_flag == "6m0s", f"expected --idle-timeout=6m0s, got {argv}"
    with open(os.path.join(round_dir, "events.jsonl"), "w") as f:
        for ev in [
            {"kind": "stage", "stage": "find", "at": "2026-12-30T10:00:00Z"},
            {"kind": "agent_done", "agent": "peer", "at": "2026-12-30T10:02:00Z"},
            {"kind": "agent_retried", "agent": "bugs+impl", "text": "agent bugs+impl stalled", "at": "2026-12-30T10:06:01Z"},
            {"kind": "agent_degraded", "agent": "bugs+impl", "text": "agent bugs+impl stalled", "at": "2026-12-30T10:12:02Z"},
            {"kind": "stage", "stage": "synthesis", "at": "2026-12-30T10:12:03Z"},
        ]:
            f.write(json.dumps(ev) + "\n")
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {
            "expected": 2,
            "reported": 1,
            "degraded": ["bugs+impl"],
            "agents": [
                {"name": "bugs+impl", "degraded": True},
                {"name": "peer", "degraded": False},
            ],
        },
        "findings": [],
        "gate_passed": False,
        "gating_count": 0,
    }))
    sys.exit(0)

if mode == "code_findings":
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {
            "expected": 2,
            "reported": 2,
            "degraded": [],
            "agents": [
                {"name": "bugs", "degraded": False},
                {"name": "peer", "degraded": False},
            ],
        },
        "findings": [{
            "id": "f1",
            "file": "app.go",
            "line": 12,
            "end_line": 12,
            "severity": "major",
            "confidence": 90,
            "title": "Real bug",
            "body": "Must fix",
            "fix": "Handle error",
            "verdict": "confirmed",
            "reason": "verified",
            "sources": ["bugs"],
            "lenses": ["bugs"],
        }],
        "gate_passed": False,
        "gating_count": 1,
    }))
    sys.exit(1)

if mode == "symlink_trap":
    found_secret = os.path.join(tasks_dir, "outside-found.json")
    open(found_secret, "w").write(json.dumps({
        "sources": {
            "expected": 2,
            "reported": 2,
            "degraded": [],
            "agents": [
                {"name": "bugs", "degraded": False},
                {"name": "peer", "degraded": False},
            ],
        }
    }))
    events_secret = os.path.join(tasks_dir, "outside-events.jsonl")
    open(events_secret, "w").write(json.dumps({"kind": "stage", "stage": "synthesis", "at": "2026-12-30T10:02:00Z"}) + "\n")
    os.symlink(found_secret, os.path.join(stages_dir, "1-found.json"))
    os.symlink(events_secret, os.path.join(round_dir, "events.jsonl"))
    sys.exit(2)

if mode == "invalid_report_after_synthesis":
    with open(os.path.join(round_dir, "events.jsonl"), "w") as f:
        for ev in [
            {"kind": "stage", "stage": "synthesis", "at": "2026-12-30T10:02:00Z"},
            {"kind": "agent_retried", "agent": "synthesis", "text": "synthesis exited -1", "at": "2026-12-30T10:04:05Z"},
        ]:
            f.write(json.dumps(ev) + "\n")
    sys.stdout.write("{invalid-json")
    sys.exit(0)

if mode == "not_installed_degraded":
    with open(os.path.join(round_dir, "events.jsonl"), "w") as f:
        for ev in [
            {"kind": "stage", "stage": "find", "at": "2026-12-30T10:00:00Z"},
            {"kind": "agent_degraded", "agent": "bugs+impl", "text": "executor pi not installed", "at": "2026-12-30T10:00:01Z"},
        ]:
            f.write(json.dumps(ev) + "\n")
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {
            "expected": 2,
            "reported": 1,
            "degraded": ["bugs+impl"],
            "agents": [
                {"name": "bugs+impl", "degraded": True},
                {"name": "peer", "degraded": False},
            ],
        },
        "findings": [],
        "gate_passed": False,
        "gating_count": 0,
    }))
    sys.exit(0)

sys.exit(2)
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	return bin
}

func assertReasonTokens(t *testing.T, reason string, want []string, forbid ...string) {
	t.Helper()
	for _, f := range forbid {
		if strings.Contains(reason, f) {
			t.Fatalf("diagnostic reason leaked %q: %q", f, reason)
		}
	}
	for _, w := range want {
		if !strings.Contains(reason, w) {
			t.Fatalf("diagnostic reason missing %q: %q", w, reason)
		}
	}
}

func assertSynthesisIdleTimeoutDiagnostic(t *testing.T, baseCfg Config, modeFile string, makeIn func(string, string) RunInput) {
	t.Helper()
	if err := os.WriteFile(modeFile, []byte("synthesis_idle_timeout"), 0o600); err != nil {
		t.Fatal(err)
	}
	synRes := Run(t.Context(), baseCfg, makeIn("hybrid", "01-syn-fail"))
	if synRes.Outcome != OutcomeError || synRes.GatePassed || synRes.ExitCode != 2 {
		t.Fatalf("unexpected synthesis failure result: %+v", synRes)
	}
	if synRes.Sources == nil || synRes.Sources.Expected != 4 || synRes.Sources.Reported != 4 || len(synRes.Sources.Degraded) != 0 {
		t.Fatalf("expected 4/4 find sources preserved on synthesis failure, got %+v", synRes.Sources)
	}
	d := synRes.Diagnostic
	if d == nil || d.Category != domain.RequestReviewDiagnosticSynthesisFailed || d.Stage != "synthesis" ||
		d.ReasonCode != "idle_timeout" || d.NextStep != "adjust_limits_and_retry" || d.AppliedLimits == nil ||
		d.AppliedLimits.IdleTimeoutSeconds != 120 || d.AppliedLimits.IdleTimeoutSource != "default" || d.AppliedLimits.HardTimeoutSeconds != 1200 {
		t.Fatalf("unexpected synthesis diagnostic: %+v (reason=%q)", d, synRes.Reason)
	}
	assertReasonTokens(t, synRes.Reason, []string{"synthesis", "idle_timeout", "4/4", "idle=120s[default]", "adjust_limits_and_retry"}, "SECRET_INTERNAL_STDERR")
}

func assertIncompleteRoster6mDiagnostic(t *testing.T, cfg6m Config, modeFile string, makeIn func(string, string) RunInput) {
	t.Helper()
	if err := os.WriteFile(modeFile, []byte("degraded_hybrid_final_6m"), 0o600); err != nil {
		t.Fatal(err)
	}
	degRes := Run(t.Context(), cfg6m, makeIn("hybrid-final", "03-degraded"))
	if degRes.Outcome != OutcomeDegraded || degRes.GatePassed || degRes.Sources == nil ||
		degRes.Sources.Expected != 2 || degRes.Sources.Reported != 1 || len(degRes.Sources.Degraded) != 1 || degRes.Sources.Degraded[0] != "bugs+impl" {
		t.Fatalf("unexpected degraded result: %+v", degRes)
	}
	d := degRes.Diagnostic
	if d == nil || d.Category != domain.RequestReviewDiagnosticIncompleteRoster || d.Stage != "find" ||
		d.ReasonCode != "idle_timeout" || d.NextStep != "adjust_limits_and_retry" || d.AppliedLimits == nil ||
		d.AppliedLimits.IdleTimeoutSeconds != 360 || d.AppliedLimits.IdleTimeoutSource != "flag" {
		t.Fatalf("unexpected degraded diagnostic: %+v (reason=%q)", d, degRes.Reason)
	}
	for _, want := range []string{"incomplete roster", "find", "idle_timeout", "1/2", "bugs+impl", "idle=360s[flag]", "adjust_limits_and_retry"} {
		if !strings.Contains(degRes.Reason, want) {
			t.Fatalf("degraded reason missing %q: %q", want, degRes.Reason)
		}
	}
}

func assertCodeFindingsAndSymlinkDiagnostics(t *testing.T, baseCfg, cfg6m Config, modeFile string, makeIn func(string, string) RunInput) {
	t.Helper()
	if err := os.WriteFile(modeFile, []byte("synthesis_passes_with_6m"), 0o600); err != nil {
		t.Fatal(err)
	}
	if passRes := Run(t.Context(), cfg6m, makeIn("hybrid", "02-syn-pass")); passRes.Outcome != OutcomePassed || !passRes.GatePassed || passRes.Diagnostic != nil {
		t.Fatalf("expected clean pass with 6m idle-timeout, got %+v", passRes)
	}
	if err := os.WriteFile(modeFile, []byte("code_findings"), 0o600); err != nil {
		t.Fatal(err)
	}
	failRes := Run(t.Context(), cfg6m, makeIn("hybrid", "04-findings"))
	if failRes.Outcome != OutcomeFailed || failRes.GatingCount != 1 || failRes.Diagnostic == nil ||
		failRes.Diagnostic.Category != domain.RequestReviewDiagnosticCodeFindings || failRes.Diagnostic.Stage != "gate" ||
		failRes.Diagnostic.ReasonCode != "gating_findings" || failRes.Diagnostic.NextStep != "rework_and_new_revision" {
		t.Fatalf("unexpected code findings diagnostic: %+v", failRes)
	}
	if err := os.WriteFile(modeFile, []byte("symlink_trap"), 0o600); err != nil {
		t.Fatal(err)
	}
	symRes := Run(t.Context(), baseCfg, makeIn("hybrid", "05-symlink"))
	if symRes.Outcome != OutcomeError || symRes.Sources != nil || (symRes.Diagnostic != nil && symRes.Diagnostic.Stage == "synthesis") {
		t.Fatalf("symlinked stages/1-found.json or events.jsonl must not be followed: %+v (diag=%+v)", symRes, symRes.Diagnostic)
	}
	assertReportAndNotInstalledDiagnostics(t, baseCfg, modeFile, makeIn)
}

func assertReportAndNotInstalledDiagnostics(t *testing.T, baseCfg Config, modeFile string, makeIn func(string, string) RunInput) {
	t.Helper()
	// Normal exit 0 with invalid stdout after synthesis must stay stage=report, never synthesis_failed.
	if err := os.WriteFile(modeFile, []byte("invalid_report_after_synthesis"), 0o600); err != nil {
		t.Fatal(err)
	}
	repRes := Run(t.Context(), baseCfg, makeIn("hybrid", "06-bad-report"))
	if repRes.Outcome != OutcomeError || repRes.Diagnostic == nil ||
		repRes.Diagnostic.Category != domain.RequestReviewDiagnosticExecutionError ||
		repRes.Diagnostic.Stage != "report" || repRes.Diagnostic.ReasonCode != "invalid_report" {
		t.Fatalf("expected stage=report invalid_report diagnostic, got %+v (diag=%+v)", repRes, repRes.Diagnostic)
	}
	if !strings.Contains(repRes.Reason, "invalid revmux JSON report") {
		t.Fatalf("expected original report parse error preserved, got %q", repRes.Reason)
	}

	// "not installed" contains substring "stalled" — must classify as degraded_sources, never idle_timeout.
	if err := os.WriteFile(modeFile, []byte("not_installed_degraded"), 0o600); err != nil {
		t.Fatal(err)
	}
	niRes := Run(t.Context(), baseCfg, makeIn("hybrid-final", "07-not-installed"))
	if niRes.Outcome != OutcomeDegraded || niRes.Diagnostic == nil ||
		niRes.Diagnostic.ReasonCode != "degraded_sources" || niRes.Diagnostic.NextStep != "retry_review" {
		t.Fatalf("not installed must classify as degraded_sources/retry_review, got %+v (diag=%+v)", niRes, niRes.Diagnostic)
	}
}

func TestRunDiagnosticsDistinguishesSynthesisFailureIncompleteRosterAndCodeFindings(t *testing.T) {
	repoDir, base, head := setupGitRange(t)
	modeFile := filepath.Join(t.TempDir(), "mode")
	bin := writeDiagnosticFakeRevmuxBinary(t, modeFile)
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	homeDir := filepath.Join(t.TempDir(), "home")
	reviewsRoot := filepath.Join(t.TempDir(), "reviews")
	for _, d := range []string{cfgDir, homeDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	baseCfg := Config{Binary: bin, ConfigDir: cfgDir, Home: homeDir, Timeout: 600 * time.Second}
	cfg6m := baseCfg
	cfg6m.IdleTimeout = 6 * time.Minute
	makeIn := func(profile, runName string) RunInput {
		return RunInput{
			RequestID: uuid.NewV4().String(), Branch: "feat/ops", BaseRevision: base, HeadRevision: head,
			RevmuxTask: "req-diag", RevmuxRun: runName, Profile: profile, MaxRounds: 3,
			Workdir: repoDir, ReviewsRoot: reviewsRoot, Goal: "Verify revmux diagnostics", Verification: "go test ./...",
		}
	}
	assertSynthesisIdleTimeoutDiagnostic(t, baseCfg, modeFile, makeIn)
	assertIncompleteRoster6mDiagnostic(t, cfg6m, modeFile, makeIn)
	assertCodeFindingsAndSymlinkDiagnostics(t, baseCfg, cfg6m, modeFile, makeIn)
}
