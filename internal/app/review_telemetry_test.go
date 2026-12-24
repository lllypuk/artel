package app_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func writeTelemetryStubRevmux(t *testing.T, modeFile string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-revmux-telemetry")
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!" + python + `
import json, os, subprocess, sys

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

if argv[-1] == "config":
    print(json.dumps({"profiles": [{"name": profile, "roster": [{"executor": "agy"}], "stages": [{"executor": "codex"}]}]}))
    sys.exit(0)

if len(argv) > 0 and argv[-1] == "new":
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
scope_path = os.path.join(round_dir, "input", "scope.md")

if mode == "round1_major_report_stats":
    print(json.dumps({
        "scope": {"task": task, "run": run_name, "scope_path": scope_path},
        "sources": {
            "expected": 2, "reported": 2, "degraded": [],
            "agents": [
                {"name": "reviewer", "degraded": False, "tokens": 9000},
                {"name": "adversarial", "degraded": False, "tokens": 3000},
            ],
        },
        "findings": [{
            "id": "m1", "file": "f1.txt", "line": 1, "severity": "major", "confidence": 95,
            "title": "Fix defect", "body": "defect", "fix": "fix it",
            "verdict": "confirmed", "sources": ["reviewer"], "lenses": ["bugs"],
        }],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 1,
        "stats": {
            "started_at": "2026-12-15T12:00:00Z",
            "finished_at": "2026-12-15T12:00:04.1Z",
            "duration_ms": 4100,
            "tokens": 12000,
            "stages": [
                {"name": "find", "duration_ms": 3000, "tokens": 10000},
                {"name": "verify", "duration_ms": 1100, "tokens": 2000},
            ],
        },
    }))
    sys.exit(1)

if mode == "round2_pass_manifest_only":
    manifest = {
        "task": task,
        "run": run_name,
        "profile": profile,
        "scope_path": "/private/secret/never-store.md",
        "started_at": "2026-12-15T12:05:00Z",
        "finished_at": "2026-12-15T12:05:02.3Z",
        "duration_ms": 2300,
        "tokens": 6500,
        "degraded": [],
        "prompts": [{"text": "PRIVATE_PROMPT_SECRET"}],
        "agents": [{"name": "reviewer", "degraded": False, "tokens": 4500}],
        "stages": [
            {"name": "find", "duration_ms": 1800, "tokens": 4500},
            {"name": "verify", "duration_ms": 500, "tokens": 2000},
        ],
    }
    open(os.path.join(round_dir, "manifest.json"), "w").write(json.dumps(manifest))
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {
            "expected": 2, "reported": 2, "degraded": [],
            "agents": [
                {"name": "reviewer", "degraded": False},
                {"name": "adversarial", "degraded": False},
            ],
        },
        "findings": [],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }))
    sys.exit(0)

if mode == "drift_before_pass":
    open(os.path.join(workdir, "drift.txt"), "w").write("drift\n")
    subprocess.check_call(["git", "-C", workdir, "add", "drift.txt"])
    subprocess.check_call(["git", "-C", workdir, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-qm", "drift"])
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {
            "expected": 2, "reported": 2, "degraded": [],
            "agents": [
                {"name": "reviewer", "degraded": False},
                {"name": "adversarial", "degraded": False},
            ],
        },
        "findings": [],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
        "stats": {"duration_ms": 1900, "tokens": 4400},
    }))
    sys.exit(0)

sys.exit(2)
`
	// #nosec G306 -- Executable test fixture inside temporary test directory.
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func assertAppReviewMetrics(t *testing.T, rec domain.RequestReviewMetricsRecord, wantID string, wantRound, wantCycle int, wantHead string, wantStatus domain.RequestReviewTelemetryStatus, wantSource domain.RequestReviewTelemetrySource, wantDur, wantTok int64) {
	t.Helper()
	if rec.ReviewID != wantID || rec.Round != wantRound || rec.Cycle != wantCycle || rec.HeadRevision != wantHead {
		t.Fatalf("unexpected persisted identity: %+v", rec)
	}
	if rec.Telemetry.Status != wantStatus || rec.Telemetry.Source != wantSource ||
		rec.Telemetry.DurationMS == nil || *rec.Telemetry.DurationMS != wantDur ||
		rec.Telemetry.Tokens == nil || *rec.Telemetry.Tokens != wantTok {
		t.Fatalf("unexpected persisted telemetry: %+v (want %s/%s dur=%d tok=%d)", rec.Telemetry, wantStatus, wantSource, wantDur, wantTok)
	}
}

func runReworkTwoRoundTelemetryFlow(t *testing.T, env *reviewAppEnv) (reqID, tip1, tip2 string, r1, r2 domain.RequestReview) {
	t.Helper()
	reqID, wtPath, tip1, cardIDs, cv1 := env.prepareCards(1, false)
	coord := env.coordCred(reqID)
	dev := env.cardCred(reqID, cardIDs[0])

	if err := os.WriteFile(env.modeFile, []byte("round1_major_report_stats"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.requestReview(reqID, tip1, "initial check", "", cv1)
	r1 = env.runWorkerUntilReviewRound(reqID, 1, env.defaultReviewConfig(3, 5*time.Second))
	if r1.State != domain.RequestReviewFailed || r1.GatingCount != 1 {
		t.Fatalf("expected round 1 failed with 1 major, got %+v", r1)
	}

	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 4, "reason": "fix major finding",
	}, 200)
	tip2 = env.commitInWorktree(wtPath, "f1.txt", "fixed\n", "fix major")
	env.httpCall(dev, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": 5, "revision": tip2,
	}, 200)
	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 6, "reason": "verified fix",
	}, 200)
	cv2 := []string{cardIDs[0] + "@7"}

	if err := os.WriteFile(env.modeFile, []byte("round2_pass_manifest_only"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.requestReview(reqID, tip2, "rechecked after fix", "", cv2)
	r2 = env.runWorkerUntilReviewRound(reqID, 2, env.defaultReviewConfig(3, 5*time.Second))
	if r2.State != domain.RequestReviewPassed || r2.Profile != "hybrid-final" {
		t.Fatalf("expected round 2 hybrid-final passed, got %+v", r2)
	}
	return reqID, tip1, tip2, r1, r2
}

func TestReviewDaemonPersistsBoundRevmuxTelemetryAcrossRestartAndDrift(t *testing.T) {
	cli := buildFixtureCLI(t)
	env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
	env.fakeBin = writeTelemetryStubRevmux(t, env.modeFile)

	reqID, tip1, tip2, r1, r2 := runReworkTwoRoundTelemetryFlow(t, env)

	reqDrift, _, tipDrift, _, cvDrift := env.prepareCards(1, false)
	if err := os.WriteFile(env.modeFile, []byte("drift_before_pass"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.requestReview(reqDrift, tipDrift, "check drift", "", cvDrift)
	rDrift := env.runWorkerUntilReviewRound(reqDrift, 1, env.defaultReviewConfig(3, 5*time.Second))
	if rDrift.State != domain.RequestReviewError {
		t.Fatalf("expected drifted review downgraded to error, got %+v", rDrift)
	}

	if err := os.RemoveAll(app.ReviewsRoot(filepath.Dir(env.f.path))); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(t.Context(), env.f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	recs, err := reopened.ListRequestReviewMetrics(t.Context(), reqID)
	if err != nil || len(recs) != 2 {
		t.Fatalf("ListRequestReviewMetrics after restart & archive delete: %+v %v", recs, err)
	}
	assertAppReviewMetrics(t, recs[0], r1.ID, 1, 1, tip1, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceReport, 4100, 12000)
	assertAppReviewMetrics(t, recs[1], r2.ID, 2, 1, tip2, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceManifest, 2300, 6500)
	encoded, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "PRIVATE_PROMPT_SECRET") || strings.Contains(string(encoded), "/private/secret/never-store.md") {
		t.Fatalf("private manifest content leaked into stored metrics: %s", encoded)
	}

	driftRec, err := reopened.RequestReviewMetrics(t.Context(), reqDrift, rDrift.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertAppReviewMetrics(t, driftRec, rDrift.ID, 1, 1, tipDrift, domain.RequestReviewTelemetryPartial, domain.RequestReviewTelemetrySourceReport, 1900, 4400)
}
