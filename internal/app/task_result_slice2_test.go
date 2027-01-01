package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func writeTaskResultSlice2RevmuxStub(t *testing.T, callsLog string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-revmux-tr")
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!" + python + `
import json, os, subprocess, sys

argv = sys.argv[1:]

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

if argv[-1] == "new":
    task_dir = os.path.join(tasks_dir, task)
    round_dir = os.path.join(task_dir, run_name)
    input_dir = os.path.join(round_dir, "input")
    os.makedirs(input_dir, exist_ok=True)
    task_file = os.path.join(task_dir, "task.md")
    if not os.path.exists(task_file):
        open(task_file, "w").write("# template\n")
    print(json.dumps({
        "task_dir": task_dir,
        "task_file": task_file,
        "round_dir": round_dir,
        "input_dir": input_dir,
        "scope": os.path.join(input_dir, "scope.md"),
        "goal": os.path.join(input_dir, "goal.md"),
        "created": ["round_dir", "input_dir"],
    }))
    sys.exit(0)

head_sha = subprocess.check_output(["git", "-C", workdir, "rev-parse", "HEAD"], text=True).strip()
branch = subprocess.check_output(["git", "-C", workdir, "rev-parse", "--abbrev-ref", "HEAD"], text=True).strip()

# Determine deterministic verdict strictly from the isolated card worktree contents:
# - Card B (feat_b.txt without report_c.txt) fails until feat_b.txt contains "fixed_v3"
# - Card C (report_c.txt) passes only if feat_b.txt in its worktree contains "fixed_v3"
# - Cards A and D pass immediately on round 1
feat_b_path = os.path.join(workdir, "feat_b.txt")
report_c_path = os.path.join(workdir, "report_c.txt")
passed = True
finding_title = ""
if os.path.exists(report_c_path):
    if not os.path.exists(feat_b_path) or "fixed_v3" not in open(feat_b_path).read():
        passed = False
        finding_title = "C missing B v3 ancestry"
elif os.path.exists(feat_b_path):
    if "fixed_v3" not in open(feat_b_path).read():
        passed = False
        finding_title = "B defect not yet fixed"

with open(` + strconv.Quote(callsLog) + `, "a") as f:
    f.write(json.dumps({
        "task": task, "run": run_name, "branch": branch,
        "workdir": workdir, "head": head_sha, "passed": passed,
    }) + "\n")

if not passed:
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {"expected": 2, "reported": 2, "degraded": [], "agents": [
            {"name": "reviewer", "degraded": False},
            {"name": "adversarial", "degraded": False},
        ]},
        "findings": [{
            "id": "m1", "file": "feat_b.txt", "line": 1, "severity": "major",
            "confidence": 95, "title": finding_title, "body": finding_title,
            "fix": "fix feat_b.txt", "verdict": "confirmed",
            "sources": ["bugs+impl"], "lenses": ["bugs"],
        }],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 1,
    }))
    sys.exit(1)

print(json.dumps({
    "scope": {"task": task, "run": run_name},
    "sources": {"expected": 2, "reported": 2, "degraded": [], "agents": [
        {"name": "reviewer", "degraded": False},
        {"name": "adversarial", "degraded": False},
    ]},
    "findings": [],
    "open_questions": [],
    "gate_passed": True,
    "gating_count": 0,
}))
sys.exit(0)
`
	// #nosec G306 -- Executable fake revmux fixture binary inside temporary test directory.
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func writeTaskResultSlice2FakeACP(t *testing.T, stateFile string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-acp-tr.py")
	src := `import json, os, subprocess, sys, uuid

STATE_FILE = ` + strconv.Quote(stateFile) + `

def load_state():
    if os.path.exists(STATE_FILE):
        with open(STATE_FILE) as f:
            return json.load(f)
    return {}

def save_state(st):
    tmp = STATE_FILE + ".tmp"
    with open(tmp, "w") as f:
        json.dump(st, f)
    os.replace(tmp, STATE_FILE)

def ctl(args, mutate=False):
    cmd = [
        os.environ["ARTEL_ACP_CLI"], "requests",
        *args,
        "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"],
        "--agent-file", os.environ["ARTEL_REQUEST_CREDENTIAL_FILE"],
    ]
    if mutate:
        cmd.extend(["--request-id", str(uuid.uuid4())])
    out = subprocess.check_output(cmd, text=True)
    return json.loads(out) if out.strip() else {}

def git(cwd, *args):
    return subprocess.check_output(["git", "-C", cwd, *args], text=True).strip()

def handle_coordinator(req_id):
    req = ctl(["show", "--request", req_id])
    if req.get("state") == "todo":
        ctl(["start", "--request", req_id], mutate=True)
        cA = ctl(["add-card", "--request", req_id,
            "--title", "Task A: independent fix",
            "--subject", "Task A",
            "--deliverable-kind", "git", "--delivery-target", "local",
            "--expected-result", "fix_a.txt committed",
            "--acceptance-criteria", "fix_a.txt verified",
            "--verification-method", "revmux"], mutate=True)
        cB = ctl(["add-card", "--request", req_id,
            "--title", "Task B: feature with tests",
            "--subject", "Task B",
            "--deliverable-kind", "git", "--delivery-target", "local",
            "--expected-result", "feat_b.txt implemented",
            "--acceptance-criteria", "feat_b.txt passes revmux",
            "--verification-method", "revmux"], mutate=True)
        ctl(["add-card", "--request", req_id,
            "--title", "Task C: dependent on B",
            "--depends-on", cB["id"],
            "--subject", "Task C",
            "--deliverable-kind", "git", "--delivery-target", "local",
            "--expected-result", "report_c.txt built on B",
            "--acceptance-criteria", "report_c.txt inherits verified B",
            "--verification-method", "revmux"], mutate=True)
        ctl(["add-card", "--request", req_id,
            "--title", "Task D: independent module",
            "--subject", "Task D",
            "--deliverable-kind", "git", "--delivery-target", "local",
            "--expected-result", "mod_d.txt implemented",
            "--acceptance-criteria", "mod_d.txt passes revmux",
            "--verification-method", "revmux"], mutate=True)
        return

    cards = ctl(["cards", "--request", req_id]).get("items", [])
    acted = False
    for c in cards:
        if c["state"] != "review":
            continue
        if c.get("review_status") not in ("pending_review", "reverify_required"):
            continue
        cid = c["id"]
        budget = ctl(["review-budget", "--request", req_id, "--card", cid])
        if budget.get("active_review_id"):
            continue
        if budget.get("latest_review_state") == "passed" and budget.get("latest_head_revision") == c.get("revision"):
            ctl(["move", "--request", req_id, "--card", cid,
                 "--state", "review", "--review-action", "accept",
                 "--expected-version", str(c["version"]),
                 "--reason", "revmux passed for " + c["title"]], mutate=True)
            acted = True
            continue
        if budget.get("exhausted"):
            pause = budget.get("pause")
            if pause and pause.get("mode") == "local_rework" and c.get("revision") == budget.get("latest_head_revision"):
                ctl(["move", "--request", req_id, "--card", cid,
                     "--state", "review", "--review-action", "rework",
                     "--expected-version", str(c["version"]),
                     "--reason", "apply local rework before owner +1"], mutate=True)
                acted = True
            continue
        if budget.get("latest_review_state") == "failed" and budget.get("latest_head_revision") == c.get("revision"):
            ctl(["move", "--request", req_id, "--card", cid,
                 "--state", "review", "--review-action", "rework",
                 "--expected-version", str(c["version"]),
                 "--reason", "fix revmux findings"], mutate=True)
            acted = True
            continue
        if "request_review" in (budget.get("available_actions") or []):
            ctl(["request-review", "--request", req_id, "--card", cid,
                 "--revision", c["revision"],
                 "--verification", "card tests passed"], mutate=True)
            acted = True
            continue

    cards = ctl(["cards", "--request", req_id]).get("items", [])
    if cards and all(c["state"] == "done" for c in cards):
        close_args = [
            "close", "--request", req_id,
            "--verification", "all 4 tasks independently verified by revmux",
            "--summary", "Completed A, B, C, D",
        ]
        for c in cards:
            close_args.extend(["--card-version", f"{c['id']}@{c['version']}"])
        ctl(close_args, mutate=True)
        return
    if not acted:
        ctl(["message", "--request", req_id, "--recipient", "owner", "--text", "coordinator idle"], mutate=True)

def handle_developer(req_id, card_id, cwd):
    card = ctl(["card", "--request", req_id, "--card", card_id])
    title = card["title"]
    st = load_state()
    attempt = st.get(card_id, 0) + 1
    st[card_id] = attempt
    save_state(st)

    if card["state"] == "planned":
        card = ctl(["move", "--request", req_id, "--card", card_id,
                    "--state", "development",
                    "--expected-version", str(card["version"])], mutate=True)

    if title.startswith("Task A"):
        fname, body = "fix_a.txt", "fix A v1\n"
    elif title.startswith("Task B"):
        fname = "feat_b.txt"
        body = "fixed_v3\n" if attempt >= 3 else f"draft_v{attempt}\n"
    elif title.startswith("Task C"):
        fname, body = "report_c.txt", "report C built on B\n"
    else:
        fname, body = "mod_d.txt", "module D v1\n"

    with open(os.path.join(cwd, fname), "w") as f:
        f.write(body)
    git(cwd, "add", fname)
    git(cwd, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-qm", f"{title} attempt {attempt}")
    sha = git(cwd, "rev-parse", "HEAD")

    if card["state"] == "review" and card.get("review_status") == "rework_requested":
        ctl(["move", "--request", req_id, "--card", card_id,
             "--state", "review", "--review-action", "resubmit",
             "--expected-version", str(card["version"]),
             "--revision", sha, "--reason", f"resubmit {attempt}",
             "--evidence", f"verified {fname} attempt {attempt}"], mutate=True)
    else:
        ctl(["move", "--request", req_id, "--card", card_id,
             "--state", "review", "--expected-version", str(card["version"]),
             "--revision", sha, "--reason", f"submit {attempt}",
             "--evidence", f"verified {fname} attempt {attempt}"], mutate=True)

cwd = os.getcwd()
cred = json.load(open(os.environ["ARTEL_REQUEST_CREDENTIAL_FILE"]))
req_id = cred["request_id"]
participant = cred["participant"]

for line in sys.stdin:
    req = json.loads(line)
    mid = req.get("id")
    m = req.get("method")
    if m == "initialize":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "protocolVersion": 1,
            "agentCapabilities": {"loadSession": False},
            "agentInfo": {"name": "fake-acp-tr", "version": "1"},
        }}), flush=True)
    elif m == "session/new":
        cwd = req.get("params", {}).get("cwd") or cwd
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "sessionId": "s-" + participant,
            "configOptions": [{"id": "model", "type": "select", "currentValue": "m", "options": [{"value": "m"}]}],
        }}), flush=True)
    elif m == "session/set_config_option":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "sessionId": "s-" + participant,
            "configOptions": [{"id": "model", "type": "select", "currentValue": req["params"]["value"], "options": [{"value": "m"}]}],
        }}), flush=True)
    elif m == "session/prompt":
        if participant == "coordinator":
            handle_coordinator(req_id)
        else:
            handle_developer(req_id, participant, cwd)
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}}), flush=True)
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runOwnerArtelctlJSON(t *testing.T, cli, endpoint, tokenFile string, args ...string) []byte {
	t.Helper()
	full := append([]string{"requests"}, args...)
	full = append(full, "--endpoint", endpoint, "--token-file", tokenFile)
	// #nosec G204 G702 -- Executing freshly built test artelctl against ephemeral local HTTP fixture.
	cmd := exec.CommandContext(t.Context(), cli, full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("artelctl %v failed: %v\nstdout: %s\nstderr: %s", args, err, stdout.String(), stderr.String())
	}
	return stdout.Bytes()
}

type taskResultSlice2Env struct {
	t          *testing.T
	cli        string
	endpoint   string
	tokenFile  string
	callsLog   string
	workspaces *app.RequestWorkspaces
	project    domain.Project
	request    domain.Request
}

func setupTaskResultSlice2Env(t *testing.T, maxRounds int) (*taskResultSlice2Env, func()) {
	t.Helper()
	ctx := t.Context()
	cli := buildFixtureCLI(t)
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repoDir := filepath.Join(base, "repo")
	cfgDir := filepath.Join(base, "rev-cfg")
	revHome := filepath.Join(base, "rev-home")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	ownerDir := filepath.Join(base, "owner")
	for _, d := range []string{dataDir, repoDir, cfgDir, revHome, coordHome, devHome, ownerDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	initFixtureGitRepo(t, repoDir)
	s, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	f := &fixture{t: t, s: s, a: app.New(s), path: filepath.Join(dataDir, "artel.sqlite")}
	mode := domain.ReviewModeRevmux
	proj := decode[domain.Project](t, f.run(app.Command{
		Action: app.CreateProject, Name: ptr("TaskResultRevmuxE2E"), RootPath: ptr(repoDir), ReviewMode: &mode,
	}))
	callsLog := filepath.Join(base, "revmux-calls.jsonl")
	stateFile := filepath.Join(base, "acp-dev-state.json")
	fakeRevmux := writeTaskResultSlice2RevmuxStub(t, callsLog)
	fakeACP := writeTaskResultSlice2FakeACP(t, stateFile)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(ownerDir, "owner.token")
	ownerToken, err := local.InitToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	acpCfg := acp.Config{
		Artelctl:           cli,
		TurnTimeoutSeconds: 30,
		Projects: map[string]acp.Project{
			proj.ID: {
				MaxConcurrentRequests: 1,
				Coordinator:           acp.Profile{Command: []string{python, fakeACP}, Home: coordHome, Model: "m"},
				Developer:             acp.Profile{Command: []string{python, fakeACP}, Home: devHome, Model: "m"},
				Review: &acp.ReviewConfig{
					Binary: fakeRevmux, ConfigDir: cfgDir, Home: revHome,
					TimeoutSeconds: 10, InitialProfile: acp.DefaultReviewInitialProfile,
					ConfirmProfile: acp.DefaultReviewConfirmProfile, MaxRounds: maxRounds,
					CodexSandbox: acp.DefaultReviewCodexSandbox,
				},
			},
		},
	}
	inst, err := s.RequestInstance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspaces(s, dataDir, app.GrantDirectory(dataDir, inst), tokenFile, cli, cfgDir, revHome, coordHome, devHome)
	workspaces.SetReviewPolicies(app.ReviewPoliciesFromACP(acpCfg))
	record := serveACPFixture(t, cli, s, ownerToken, api.New(ctx, s, api.WithRequestWorkspaces(workspaces)))

	var created domain.Request
	rawCreate := runOwnerArtelctlJSON(t, cli, record.Endpoint, tokenFile,
		"create", "--project", proj.ID,
		"--goal", "Deliver A, B, C(dep B), and D with isolated revmux rounds",
		"--protocol", domain.RequestProtocolTaskResult,
		"--request-id", uuid.NewV4().String(),
	)
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatal(err)
	}

	workers := app.ACPWorkers{
		Config: acpCfg, Database: s,
		Paths:      local.Paths{DataDir: dataDir, TokenFile: tokenFile},
		OwnerToken: ownerToken, Endpoint: record.Endpoint, Daemon: record, Workspaces: workspaces,
	}
	wCtx, cancel := context.WithCancel(ctx)
	wDone := make(chan error, 1)
	go func() { wDone <- workers.Run(wCtx) }()
	stop := func() {
		cancel()
		if err := <-wDone; err != nil {
			t.Errorf("ACPWorkers.Run: %v", err)
		}
	}
	return &taskResultSlice2Env{
		t: t, cli: cli, endpoint: record.Endpoint, tokenFile: tokenFile,
		callsLog: callsLog, workspaces: workspaces, project: proj, request: created,
	}, stop
}

func (e *taskResultSlice2Env) findCardsByPrefix() map[string]domain.RequestCard {
	raw := runOwnerArtelctlJSON(e.t, e.cli, e.endpoint, e.tokenFile, "cards", "--request", e.request.ID)
	var page struct {
		Items []domain.RequestCard `json:"items"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		e.t.Fatal(err)
	}
	out := map[string]domain.RequestCard{}
	for _, c := range page.Items {
		for _, prefix := range []string{"Task A", "Task B", "Task C", "Task D"} {
			if strings.HasPrefix(c.Title, prefix) {
				out[prefix] = c
			}
		}
	}
	return out
}

func (e *taskResultSlice2Env) readCardBudget(cardID string) domain.CardReviewBudget {
	var b domain.CardReviewBudget
	raw := runOwnerArtelctlJSON(e.t, e.cli, e.endpoint, e.tokenFile, "review-budget", "--request", e.request.ID, "--card", cardID)
	if err := json.Unmarshal(raw, &b); err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *taskResultSlice2Env) waitPhase1IsolatedBlock() (map[string]domain.RequestCard, domain.CardReviewBudget) {
	var cards map[string]domain.RequestCard
	var budgetB domain.CardReviewBudget
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		cards = e.findCardsByPrefix()
		if len(cards) == 4 && cards["Task A"].State == "done" && cards["Task D"].State == "done" && cards["Task C"].State == "planned" {
			budgetB = e.readCardBudget(cards["Task B"].ID)
			if budgetB.Exhausted && budgetB.CurrentReviewBlockEventID != "" {
				return cards, budgetB
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	e.t.Fatalf("Phase 1 did not reach expected isolated state (A=done, D=done, C=planned, B=2/2 blocked): cards=%+v budgetB=%+v", cards, budgetB)
	return nil, domain.CardReviewBudget{}
}

func (e *taskResultSlice2Env) verifyPhase1BudgetsAndDiffs(cards map[string]domain.RequestCard, budgetB domain.CardReviewBudget) {
	assertCardPatchFiles(e.t, e.workspaces, e.request.ID, cards["Task A"].ID, "task", []string{"fix_a.txt"}, []string{"feat_b.txt", "mod_d.txt"})
	assertCardPatchFiles(e.t, e.workspaces, e.request.ID, cards["Task D"].ID, "task", []string{"mod_d.txt"}, []string{"fix_a.txt", "feat_b.txt"})
	bA := e.readCardBudget(cards["Task A"].ID)
	bC := e.readCardBudget(cards["Task C"].ID)
	bD := e.readCardBudget(cards["Task D"].ID)
	if bA.ConsumedRounds != 1 || bD.ConsumedRounds != 1 || bC.ConsumedRounds != 0 || budgetB.ConsumedRounds != 2 || budgetB.OwnerGrantsRemaining != 3 {
		e.t.Fatalf("unexpected Phase 1 per-card budgets: A=%+v B=%+v C=%+v D=%+v", bA, budgetB, bC, bD)
	}
}

func (e *taskResultSlice2Env) runLocalReworkAndGrantPlusOne(cardBID string, budgetB domain.CardReviewBudget) {
	var pausedB domain.CardReviewPauseResult
	rawPause := runOwnerArtelctlJSON(e.t, e.cli, e.endpoint, e.tokenFile,
		"review-pause", "--request", e.request.ID, "--card", cardBID,
		"--mode", domain.ReviewPauseModeLocalRework,
		"--expected-review-id", budgetB.LatestReviewID,
		"--expected-block-event-id", budgetB.CurrentReviewBlockEventID,
		"--reason", "fix B locally before granting +1",
		"--request-id", uuid.NewV4().String(),
	)
	if err := json.Unmarshal(rawPause, &pausedB); err != nil {
		e.t.Fatal(err)
	}
	runOwnerArtelctlJSON(e.t, e.cli, e.endpoint, e.tokenFile,
		"message", "--request", e.request.ID,
		"--recipient", domain.Coordinator,
		"--text", "Please rework card B to produce fixed_v3",
		"--request-id", uuid.NewV4().String(),
	)

	var bV3SHA string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		curB := e.readCardBudget(cardBID)
		if curB.CandidateResultVersion == 3 && curB.CandidateRevision != "" && !curB.ActiveTurn {
			bV3SHA = curB.CandidateRevision
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if bV3SHA == "" {
		e.t.Fatalf("developer B did not submit v3 under local_rework")
	}

	var contB domain.CardReviewContinueResult
	rawCont := runOwnerArtelctlJSON(e.t, e.cli, e.endpoint, e.tokenFile,
		"review-continue", "--request", e.request.ID, "--card", cardBID,
		"--revision", bV3SHA,
		"--verification", "fixed_v3 ready",
		"--reason", "audited +1 round for B@v3",
		"--expected-review-id", budgetB.LatestReviewID,
		"--expected-pause-id", pausedB.Pause.PauseID,
		"--expected-result-version", "3",
		"--request-id", uuid.NewV4().String(),
	)
	if err := json.Unmarshal(rawCont, &contB); err != nil {
		e.t.Fatal(err)
	}
	if contB.Review.Round != 3 || contB.Grant.GrantNo != 1 || contB.Budget.EffectiveMaxRounds != 3 || contB.Budget.OwnerGrantsRemaining != 2 {
		e.t.Fatalf("unexpected B review-continue result: %+v", contB)
	}
}

func (e *taskResultSlice2Env) verifyFinalCompletionAndRevmuxIsolation(cards map[string]domain.RequestCard) {
	var finalReq domain.Request
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		_ = json.Unmarshal(runOwnerArtelctlJSON(e.t, e.cli, e.endpoint, e.tokenFile, "show", "--request", e.request.ID), &finalReq)
		if finalReq.State == "done" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if finalReq.State != "done" || finalReq.Result == nil || len(finalReq.Result.Cards) != 4 {
		curCards := e.findCardsByPrefix()
		rawChan := runOwnerArtelctlJSON(e.t, e.cli, e.endpoint, e.tokenFile, "channel", "--request", e.request.ID)
		// #nosec G304 -- Reading test-private revmux calls log inside t.TempDir().
		rawCalls, _ := os.ReadFile(e.callsLog)
		e.t.Fatalf("expected request done with 4 verified cards, got state=%s cards=%+v calls=%s channel=%s",
			finalReq.State, curCards, string(rawCalls), string(rawChan))
	}

	bA := e.readCardBudget(cards["Task A"].ID)
	bB := e.readCardBudget(cards["Task B"].ID)
	bC := e.readCardBudget(cards["Task C"].ID)
	bD := e.readCardBudget(cards["Task D"].ID)
	if bB.ConsumedRounds != 3 || bB.OwnerGrantedRounds != 1 || bB.OwnerGrantsRemaining != 2 ||
		bA.ConsumedRounds != 1 || bA.OwnerGrantedRounds != 0 ||
		bC.ConsumedRounds != 1 || bC.OwnerGrantedRounds != 0 ||
		bD.ConsumedRounds != 1 || bD.OwnerGrantedRounds != 0 {
		e.t.Fatalf("unexpected final budgets: A=%+v B=%+v C=%+v D=%+v", bA, bB, bC, bD)
	}
	e.verifyRevmuxCallLogIsolation(cards)
}

func (e *taskResultSlice2Env) verifyRevmuxCallLogIsolation(cards map[string]domain.RequestCard) {
	// #nosec G304 -- Reading test-private revmux calls log inside t.TempDir().
	rawCalls, err := os.ReadFile(e.callsLog)
	if err != nil {
		e.t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawCalls)), "\n")
	if len(lines) != 6 {
		e.t.Fatalf("expected exactly 6 revmux calls (A:1, B:3, C:1, D:1), got %d:\n%s", len(lines), string(rawCalls))
	}
	seenTasks := map[string]int{}
	for _, ln := range lines {
		var entry struct {
			Task   string `json:"task"`
			Branch string `json:"branch"`
		}
		if err := json.Unmarshal([]byte(ln), &entry); err != nil {
			e.t.Fatal(err)
		}
		if !strings.HasPrefix(entry.Task, "artel-card-") || !strings.HasPrefix(entry.Branch, store.CardWorkspaceBranchPrefix) {
			e.t.Fatalf("expected isolated card revmux task & branch, got %+v", entry)
		}
		seenTasks[entry.Task]++
	}
	if seenTasks["artel-card-"+cards["Task A"].ID] != 1 ||
		seenTasks["artel-card-"+cards["Task B"].ID] != 3 ||
		seenTasks["artel-card-"+cards["Task C"].ID] != 1 ||
		seenTasks["artel-card-"+cards["Task D"].ID] != 1 {
		e.t.Fatalf("unexpected per-card revmux call counts: %+v", seenTasks)
	}
}

// Observable failure: under real ACPWorkers + real mock revmux + real artelctl
// CLI with max_concurrent=1 and max_rounds=2, one task_result_v1 Request
// decomposed into A (fix), B (feature+tests), C (depends on B), D (independent)
// must isolate B's 2/2 review failure so A and D pass their own revmux rounds
// and reach done BEFORE B is unblocked, C waits strictly on B, owner pause
// (local_rework) + owner +1 grant on B@v3 via artelctl --card passes B without
// touching A/C/D budgets, C inherits B@v3 and passes, and Request closes done.
func TestTaskResultV1RealRevmuxAndACPWorkersPerCardIsolationAndPlusOneGrant(t *testing.T) {
	env, stop := setupTaskResultSlice2Env(t, 2)
	defer stop()

	cards, budgetB := env.waitPhase1IsolatedBlock()
	env.verifyPhase1BudgetsAndDiffs(cards, budgetB)
	env.runLocalReworkAndGrantPlusOne(cards["Task B"].ID, budgetB)
	env.verifyFinalCompletionAndRevmuxIsolation(cards)
}
