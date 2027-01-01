package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const mixedClaudeFixtureAgent = `import json, os, subprocess, sys, uuid
from pathlib import Path

adapter_kind = sys.argv[1]  # claude | codex
behavior = sys.argv[2]      # normal | rework | substitute-model | drop-level | plain-claude-cli
role = os.environ["ARTEL_ACP_PARTICIPANT"]

if behavior == "plain-claude-cli":
    print("Claude Code CLI (not ACP) SECRET_PLAIN_CLAUDE_STDOUT", flush=True)
    print("SECRET_PLAIN_CLAUDE_STDERR", file=sys.stderr, flush=True)
    sys.exit(1)

session_id = ""
current_model = "default"
current_mode = "default"
current_level = "low"

def send(obj):
    print(json.dumps({"jsonrpc": "2.0", **obj}), flush=True)

def cli(command, *args):
    return json.loads(subprocess.check_output(
        [os.environ["ARTEL_ACP_CLI"], "requests", command,
         "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"], *args],
        text=True, timeout=15,
    ))

def assert_setup_grant_rejected_and_save():
    res = subprocess.run(
        [os.environ["ARTEL_ACP_CLI"], "requests", "show",
         "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"]],
        text=True, capture_output=True, timeout=15, check=False,
    )
    assert res.returncode == 1 and "HTTP 401" in res.stderr, (res.returncode, res.stdout, res.stderr)
    src = os.environ.get("ARTEL_REQUEST_CREDENTIAL_FILE", "")
    if src and Path(src).exists():
        priv = Path("stale-grants")
        priv.mkdir(mode=0o700, exist_ok=True)
        priv.chmod(0o700)
        dst = priv / "saved-claude-grant.json"
        if not dst.exists():
            dst.write_bytes(Path(src).read_bytes())
            dst.chmod(0o600)

def config_options():
    if adapter_kind == "claude":
        opts = [
            {
                "id": "mode",
                "category": "mode",
                "type": "select",
                "currentValue": current_mode,
                "options": [
                    {"value": "default", "name": "Default"},
                    {"value": "acceptEdits", "name": "Accept Edits"},
                    {"value": "dontAsk", "name": "Don't Ask"},
                    {"value": "bypassPermissions", "name": "Bypass Permissions"},
                ],
            },
            {
                "id": "model",
                "category": "model",
                "type": "select",
                "currentValue": current_model,
                "options": [
                    {"value": "default", "name": "Default"},
                    {"value": "sonnet[1m]", "name": "Sonnet 1M"},
                    {"value": "claude-opus-4-6[1m]", "name": "Opus 4.6 1M"},
                    {"value": "haiku", "name": "Haiku"},
                ],
            },
        ]
        if current_model != "haiku":
            opts.append({
                "id": "thought_level",
                "category": "thought_level",
                "type": "select",
                "currentValue": current_level,
                "options": [
                    {"value": "low", "name": "Low"},
                    {"value": "medium", "name": "Medium"},
                    {"value": "high", "name": "High"},
                ],
            })
        return opts
    return [
        {
            "id": "model",
            "category": "model",
            "type": "select",
            "currentValue": current_model,
            "options": [
                {"value": "default", "name": "Default"},
                {"value": "gpt-6.2-astra", "name": "Astra"},
            ],
        },
        {
            "id": "reasoning_effort",
            "type": "select",
            "currentValue": current_level,
            "options": [{"value": "low"}, {"value": "high"}],
        },
    ]

def agent_info():
    if adapter_kind == "claude":
        name = "@agentclientprotocol/claude-agent-acp" if role == "coordinator" else "claude-agent-acp"
        return {"name": name, "title": "Claude Agent", "version": "0.21.0"}
    return {"name": "codex-acp", "version": "2.13.0"}

def count_role_turns():
    log = Path("mixed-turns.jsonl")
    if not log.exists():
        return 0
    return sum(1 for line in log.read_text(encoding="utf-8").splitlines() if json.loads(line)["role"] == role)

def record_turn():
    with open("mixed-turns.jsonl", "a", encoding="utf-8") as handle:
        handle.write(json.dumps({"role": role, "adapter": adapter_kind, "model": current_model, "mode": current_mode, "level": current_level}) + "\n")

def check_permission_cancelled():
    # Verify Artel's ACP client cancels interactive session/request_permission calls.
    send({
        "id": 999,
        "method": "session/request_permission",
        "params": {"sessionId": session_id, "options": [{"optionId": "allow", "kind": "allow_once", "name": "Allow"}]},
    })
    reply = json.loads(sys.stdin.readline())
    assert reply["id"] == 999 and reply["result"]["outcome"]["outcome"] == "cancelled", reply

def run_mixed_work():
    request = cli("show")
    cards = cli("cards")["items"]
    messages = cli("channel")["items"]

    if role == "coordinator":
        if request["state"] == "todo":
            cli("start")
            cli("add-card", "--title", "Implement mixed Claude card")
            return
        card = cards[0]
        if card["state"] == "development":
            dev_asks = [m for m in messages if m["author"] == card["id"] and m["recipient"] == "coordinator"]
            coord_replies = [m for m in messages if m["author"] == "coordinator" and m["recipient"] == card["id"]]
            assert len(dev_asks) > len(coord_replies), messages
            cli("message", "--recipient", card["id"], "--text", "Use value: cedar")
            return
        if card["state"] == "review" and card.get("review_status") == "pending_review":
            rev = card["revision"]
            content = subprocess.check_output(["git", "show", f"{rev}:mixed.txt"], text=True)
            if behavior == "rework" and content == "cedar":
                cli("move", "--card", card["id"], "--state", "review", "--review-action", "rework",
                    "--expected-version", str(card["version"]), "--reason", "Add v2 suffix")
                cli("message", "--recipient", card["id"], "--text", "Fix: use cedar-v2")
                return
            want = "cedar-v2\n" if behavior == "rework" else "cedar"
            assert content == want, repr(content)
            done = cli("move", "--card", card["id"], "--state", "review", "--review-action", "accept",
                       "--expected-version", str(card["version"]), "--reason", "Verified mixed.txt")
            if request["review_required"]:
                cli("request-review", "--revision", rev,
                    "--verification", f"verified mixed.txt at {rev}",
                    "--card-version", f"{card['id']}@{done['version']}")
                return
            cli("close", "--revision", rev,
                "--verification", f"verified mixed.txt at {rev}",
                "--summary", "Completed mixed Claude and Codex request")
            return
        assert card["state"] == "review" and card.get("review_status") == "accepted" and request["review_required"], (card, request)
        reviews = cli("reviews")["items"]
        assert reviews and reviews[-1]["state"] == "passed", reviews
        cli("close", "--revision", card["revision"],
            "--verification", f"verified mixed.txt after revmux at {card['revision']}",
            "--summary", "Completed mixed Claude coordinator request after revmux pass",
            "--card-version", f"{card['id']}@{card['version']}")
        return

    card = cards[0]
    def move(state, *args):
        return cli("move", "--card", role, "--state", state, "--expected-version", str(card["version"]), *args)

    if card["state"] == "planned":
        move("development")
        cli("message", "--recipient", "coordinator", "--text", "Which token should mixed.txt contain?")
        return

    rework_mode = card["state"] == "review" and card.get("review_status") == "rework_requested"
    assert card["state"] == "development" or rework_mode, card
    replies = [m for m in messages if m["author"] == "coordinator" and m["recipient"] == role]
    assert replies, messages
    last = replies[-1]["text"]
    if rework_mode or last == "Fix: use cedar-v2":
        assert card["revision"] == ""
        Path("mixed.txt").write_text("cedar-v2\n", encoding="utf-8")
    else:
        assert last == "Use value: cedar", last
        Path("mixed.txt").write_text("cedar", encoding="utf-8")
    subprocess.run(["git", "add", "mixed.txt"], check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-qm", "record mixed.txt", "--", "mixed.txt"], check=True)
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    if rework_mode:
        move("review", "--review-action", "resubmit", "--revision", rev)
    else:
        move("review", "--revision", rev)

for line in sys.stdin:
    req = json.loads(line)
    m = req["method"]
    if m == "initialize":
        if adapter_kind == "claude" and role != "coordinator" and behavior == "rework":
            assert_setup_grant_rejected_and_save()
        send({
            "id": req["id"],
            "result": {
                "protocolVersion": 1,
                "agentCapabilities": {"loadSession": True},
                "agentInfo": agent_info(),
            },
        })
    elif m in ("session/new", "session/load"):
        session_id = req["params"].get("sessionId") or (f"{adapter_kind}-{role}-" + str(uuid.uuid4()))
        if m == "session/load" and adapter_kind == "claude" and count_role_turns() == 1:
            send({"method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "usage_update", "used": 600, "size": 200000, "cost": {"amount": 0.09, "currency": "USD"}}}})
        res = {"configOptions": config_options()}
        if m == "session/new":
            res["sessionId"] = session_id
        send({"id": req["id"], "result": res})
    elif m == "session/set_config_option":
        cid = req["params"]["configId"]
        val = req["params"]["value"]
        if cid == "model":
            if behavior != "substitute-model":
                current_model = val
        elif cid in ("thought_level", "reasoning_effort"):
            current_level = val
        elif cid == "mode":
            current_mode = val
        send({"id": req["id"], "result": {"configOptions": config_options()}})
    elif m == "session/prompt":
        prior = count_role_turns()
        record_turn()
        if adapter_kind == "claude" and role != "coordinator" and prior == 0:
            check_permission_cancelled()
        run_mixed_work()
        result = {"stopReason": "end_turn"}
        if adapter_kind == "claude":
            if prior == 0:
                send({"method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "usage_update", "used": 600, "size": 200000, "cost": {"amount": 0.09, "currency": "USD"}}}})
                result["usage"] = {"inputTokens": 140, "outputTokens": 35, "cachedReadTokens": 400, "cachedWriteTokens": 60}
            else:
                # Omit token counters and cost on subsequent turns so missing coverage stays explicit.
                send({"method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "usage_update", "used": 1100, "size": 200000}}})
        else:
            result["usage"] = {"inputTokens": 80, "outputTokens": 20, "modelCalls": 1}
        send({"id": req["id"], "result": result})
`

type mixedClaudeEnv struct {
	t          *testing.T
	f          *fixture
	project    domain.Project
	baseSHA    string
	cli        string
	tokenFile  string
	endpoint   string
	workers    app.ACPWorkers
	readiness  *app.ProjectReadiness
	configPath string
}

func writeMixedClaudeFixture(t *testing.T) (string, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(python); err == nil {
		python = resolved
	}
	script := filepath.Join(t.TempDir(), "mixed_claude_agent.py")
	if err := os.WriteFile(script, []byte(mixedClaudeFixtureAgent), 0o600); err != nil {
		t.Fatal(err)
	}
	return python, script
}

func writePassRevmuxStub(t *testing.T) (binPath, cfgDir, revHome, pathDir string) {
	t.Helper()
	base := t.TempDir()
	binDir := filepath.Join(base, "bin")
	cfgDir = filepath.Join(base, "revmux-config")
	revHome = filepath.Join(base, "revmux-home")
	for _, dir := range []string{binDir, cfgDir, revHome} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"agy", "codex"} {
		toolPath := filepath.Join(binDir, tool)
		if err := os.WriteFile(toolPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- Executable test stub in private temp dir.
			t.Fatal(err)
		}
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	binPath = filepath.Join(binDir, "fake-revmux")
	src := "#!" + python + `
import json, os, sys
from pathlib import Path

argv = sys.argv[1:]
def flag_val(prefix):
    for a in argv:
        if a.startswith(prefix):
            return a[len(prefix):]
    return ""

task = flag_val("--task=")
run_name = flag_val("--run=")
tasks_dir = flag_val("--tasks-dir=")
profile = flag_val("--profile=")

if argv and argv[-1] == "config":
    print(json.dumps({"profiles": [{"name": profile, "roster": [{"executor": "agy"}], "stages": [{"executor": "codex"}]}]}))
    sys.exit(0)
if argv and argv[-1] == "new":
    task_dir = os.path.join(tasks_dir, task)
    round_dir = os.path.join(task_dir, run_name)
    input_dir = os.path.join(round_dir, "input")
    os.makedirs(input_dir, exist_ok=True)
    task_file = os.path.join(task_dir, "task.md")
    if not os.path.exists(task_file):
        Path(task_file).write_text("# template\n", encoding="utf-8")
    print(json.dumps({
        "task_dir": task_dir, "task_file": task_file, "round_dir": round_dir,
        "input_dir": input_dir, "scope": os.path.join(input_dir, "scope.md"),
        "goal": os.path.join(input_dir, "goal.md"), "created": ["round_dir", "input_dir"],
    }))
    sys.exit(0)
print(json.dumps({
    "scope": {"task": task, "run": run_name},
    "sources": {"expected": 2, "reported": 2, "degraded": [], "agents": [{"name": "r1", "degraded": False}, {"name": "r2", "degraded": False}]},
    "findings": [], "open_questions": [], "gate_passed": True, "gating_count": 0,
}))
sys.exit(0)
`
	if err := os.WriteFile(binPath, []byte(src), 0o700); err != nil { // #nosec G306 -- Executable test stub in private temp dir.
		t.Fatal(err)
	}
	return binPath, cfgDir, revHome, binDir
}

func setupMixedClaudeEnv(t *testing.T, cli string, reviewMode domain.ReviewMode, coord, dev acp.Profile, rev *acp.ReviewConfig) *mixedClaudeEnv {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repoDir := filepath.Join(base, "repo")
	privDir := filepath.Join(base, "private")
	for _, dir := range []string{dataDir, repoDir, privDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := filepath.Join(dataDir, "artel.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	f := &fixture{t: t, s: s, a: app.New(s), path: dbPath}
	baseSHA := initFixtureGitRepo(t, repoDir)
	proj := decode[domain.Project](t, f.run(app.Command{
		Action:     app.CreateProject,
		Name:       ptr("Claude mixed pilot"),
		RootPath:   ptr(repoDir),
		ReviewMode: &reviewMode,
	}))

	tokenFile := filepath.Join(privDir, "owner.token")
	owner, err := local.InitToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	cfg := acp.Config{
		Artelctl:           cli,
		TurnTimeoutSeconds: 30,
		Projects: map[string]acp.Project{
			proj.ID: {Coordinator: coord, Developer: dev, Review: rev},
		},
	}
	cfgPath := filepath.Join(privDir, "acp.json")
	rawCfg, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(cfgPath, rawCfg, false); err != nil {
		t.Fatal(err)
	}
	parsedCfg, err := acp.ReadConfig(cfgPath)
	if err != nil {
		t.Fatalf("ReadConfig rejected mixed Claude config: %v", err)
	}

	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: tokenFile}
	workspaces := app.NewRequestWorkspaces(s, dataDir, app.WorkspaceForbiddenRoots(paths, instance, parsedCfg)...)
	workspaces.SetReviewPolicies(app.ReviewPoliciesFromACP(parsedCfg))
	readiness := app.NewProjectReadiness(s, paths, instance, true, parsedCfg)

	record := serveACPFixture(t, cli, s, owner, api.New(
		t.Context(),
		s,
		api.WithRequestWorkspaces(workspaces),
		api.WithProjectReadiness(readiness),
	))

	workers := app.ACPWorkers{
		Config:     parsedCfg,
		Database:   s,
		Paths:      paths,
		OwnerToken: owner,
		Endpoint:   record.Endpoint,
		Daemon:     record,
		Workspaces: workspaces,
	}
	return &mixedClaudeEnv{
		t:          t,
		f:          f,
		project:    proj,
		baseSHA:    baseSHA,
		cli:        cli,
		tokenFile:  tokenFile,
		endpoint:   record.Endpoint,
		workers:    workers,
		readiness:  readiness,
		configPath: cfgPath,
	}
}

func (e *mixedClaudeEnv) startWorkers() func() {
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan error, 1)
	go func() { done <- e.workers.Run(ctx); close(done) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			e.t.Error(err)
		}
	}
	e.t.Cleanup(stop)
	return stop
}

func (e *mixedClaudeEnv) runCLI(wantCode int, args ...string) (string, string) {
	e.t.Helper()
	// #nosec G204 -- Fixed locally built artelctl binary against ephemeral test loopback server.
	cmd := exec.CommandContext(e.t.Context(), e.cli, args...)
	cmd.Env = []string{"HOME=" + e.t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin"}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			e.t.Fatalf("exec artelctl %v: %v", args, err)
		}
		code = exitErr.ExitCode()
	}
	if code != wantCode {
		e.t.Fatalf("artelctl %v exit=%d want %d\nstdout=%s\nstderr=%s", args, code, wantCode, stdout.String(), stderr.String())
	}
	return stdout.String(), stderr.String()
}

func (e *mixedClaudeEnv) ownerCLIJSON(wantCode int, args ...string) []byte {
	e.t.Helper()
	full := make([]string, 0, len(args)+4)
	full = append(full, args...)
	full = append(full, "--endpoint", e.endpoint, "--token-file", e.tokenFile)
	out, stderr := e.runCLI(wantCode, full...)
	if (wantCode == 0 || wantCode == 3) && stderr != "" {
		e.t.Fatalf("unexpected stderr on exit %d: %q", wantCode, stderr)
	}
	return []byte(out)
}

func (e *mixedClaudeEnv) waitRequestDone(reqID string) domain.Request {
	e.t.Helper()
	var got domain.Request
	acpEventually(e.t, func() bool {
		raw, err := e.f.s.ReadRequest(e.t.Context(), store.RequestTarget{
			Actor: domain.RequestOwner, RequestID: reqID, Action: "show",
		}, store.RequestQuery{})
		if err != nil {
			return false
		}
		got = raw.(domain.Request)
		return got.State == "done" && got.Result != nil
	})
	acpEventually(e.t, func() bool {
		rep, err := e.f.s.RequestMetrics(e.t.Context(), store.RequestMetricsQuery{RequestID: reqID})
		return err == nil && rep.Live.Counts.RunningAssignments == 0
	})
	return got
}

func (e *mixedClaudeEnv) waitBlocked(reqID string) store.RequestMetricsReport {
	e.t.Helper()
	var rep store.RequestMetricsReport
	acpEventually(e.t, func() bool {
		var err error
		rep, err = e.f.s.RequestMetrics(e.t.Context(), store.RequestMetricsQuery{RequestID: reqID})
		return err == nil && rep.Live.Counts.BlockedAssignments == 1 && rep.Live.Counts.RunningAssignments == 0
	})
	return rep
}

func assertUnverifiedHasCodes(t *testing.T, items []app.UnverifiedItem, codes ...string) {
	t.Helper()
	have := make(map[string]bool, len(items))
	for _, item := range items {
		have[item.Code] = true
	}
	for _, code := range codes {
		if !have[code] {
			t.Fatalf("readiness unverified missing %q: %+v", code, items)
		}
	}
}

func assertClaudeCoordinatorStats(t *testing.T, env *mixedClaudeEnv) {
	t.Helper()
	rawClaudeStats := env.ownerCLIJSON(0, "stats", "agents", "--project", env.project.ID, "--adapter", "claude")
	var claudeStats store.AgentMetricsReport
	if err := json.Unmarshal(rawClaudeStats, &claudeStats); err != nil {
		t.Fatal(err)
	}
	if len(claudeStats.Groups) != 1 {
		t.Fatalf("expected 1 claude group, got %+v", claudeStats.Groups)
	}
	assertClaudeGroupKey(t, claudeStats.Groups[0].Key, "coordinator", "claude-opus-4-6[1m]", "thought_level", "high")
	assertClaudeUsageAndCost(t, claudeStats.Totals.Usage)

	rawModelFiltered := env.ownerCLIJSON(0, "stats", "agents", "--project", env.project.ID, "--adapter", "claude", "--role", "coordinator", "--model", "claude-opus-4-6[1m]")
	var modelFiltered store.AgentMetricsReport
	if err := json.Unmarshal(rawModelFiltered, &modelFiltered); err != nil {
		t.Fatal(err)
	}
	if modelFiltered.Totals.Usage.ACPTurns != claudeStats.Totals.Usage.ACPTurns {
		t.Fatalf("model filter mismatch: got %d want %d", modelFiltered.Totals.Usage.ACPTurns, claudeStats.Totals.Usage.ACPTurns)
	}

	rawCodexStats := env.ownerCLIJSON(0, "stats", "agents", "--project", env.project.ID, "--adapter", "codex")
	var codexStats store.AgentMetricsReport
	if err := json.Unmarshal(rawCodexStats, &codexStats); err != nil {
		t.Fatal(err)
	}
	if len(codexStats.Groups) != 1 || codexStats.Groups[0].Key.Role != "developer" || codexStats.Totals.Usage.ACPTurns < 2 {
		t.Fatalf("unexpected codex developer stats: %+v", codexStats)
	}
}

func assertClaudeGroupKey(t *testing.T, key store.AgentGroupKey, role, model, levelID, levelVal string) {
	t.Helper()
	if key.Role != role || key.Adapter == nil || *key.Adapter != "claude" {
		t.Fatalf("unexpected role/adapter key: %+v", key)
	}
	if key.ConfiguredModel == nil || *key.ConfiguredModel != model {
		t.Fatalf("unexpected configured model key: %+v", key)
	}
	if key.ConfiguredLevelID == nil || *key.ConfiguredLevelID != levelID ||
		key.ConfiguredLevelValue == nil || *key.ConfiguredLevelValue != levelVal {
		t.Fatalf("unexpected configured level key: %+v", key)
	}
}

func assertClaudeUsageAndCost(t *testing.T, u store.UsageMetrics) {
	t.Helper()
	assertClaudeUsageCounters(t, u)
	assertClaudeCostCoverage(t, u)
}

func assertClaudeUsageCounters(t *testing.T, u store.UsageMetrics) {
	t.Helper()
	if u.ACPTurns < 3 ||
		u.InputTokens.Total == nil || *u.InputTokens.Total != 140 || u.InputTokens.ReportedTurns != 1 || u.InputTokens.MissingTurns != u.ACPTurns-1 {
		t.Fatalf("unexpected claude input token counters: %+v", u)
	}
	if u.CachedReadTokens.Total == nil || *u.CachedReadTokens.Total != 400 ||
		u.CachedWriteTokens.Total == nil || *u.CachedWriteTokens.Total != 60 {
		t.Fatalf("unexpected claude cached token counters: %+v", u)
	}
	if u.ModelCalls.Total != nil || u.ModelCalls.ReportedTurns != 0 ||
		u.ThoughtTokens.Total != nil || u.ThoughtTokens.ReportedTurns != 0 ||
		u.TotalTokens.Total != nil || u.TotalTokens.ReportedTurns != 0 {
		t.Fatalf("unexpected claude missing-field counters: %+v", u)
	}
}

func assertClaudeCostCoverage(t *testing.T, u store.UsageMetrics) {
	t.Helper()
	cost := u.Cost
	if len(cost.ByCurrency) != 1 || cost.ByCurrency[0].Currency != "USD" ||
		cost.ByCurrency[0].Total == nil || math.Abs(*cost.ByCurrency[0].Total-0.09) > 1e-9 ||
		cost.ReportedTurns != 1 || cost.MissingTurns != u.ACPTurns-1 {
		t.Fatalf("unexpected claude cost coverage: %+v", cost)
	}
}

func assertReadinessReadyNoLeaks(t *testing.T, env *mixedClaudeEnv, wantReviewPass bool, secrets ...string) {
	t.Helper()
	rawReadiness := env.ownerCLIJSON(0, "projects", "readiness", "--project", env.project.ID)
	var report app.ProjectReadinessReport
	if err := json.Unmarshal(rawReadiness, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Ready || report.Checks.ACP.Status != app.CheckPass {
		t.Fatalf("unexpected readiness report: %+v", report)
	}
	if wantReviewPass && report.Checks.Review.Status != app.CheckPass {
		t.Fatalf("expected review readiness pass, got %+v", report.Checks.Review)
	}
	assertUnverifiedHasCodes(t, report.Unverified, "adapter_execution_not_run", "adapter_auth_and_model_not_checked")
	for _, secret := range secrets {
		if strings.Contains(string(rawReadiness), secret) {
			t.Fatalf("readiness output leaked %q", secret)
		}
	}
}

func runClaudeCoordinatorMixedTest(t *testing.T, cli, python, script string) {
	revBin, revCfg, revHome, revPathDir := writePassRevmuxStub(t)
	coord := acp.Profile{
		Command: []string{python, script, "claude", "normal"},
		Home:    t.TempDir(),
		Model:   "claude-opus-4-6[1m]",
		Level:   &acp.Level{ID: "thought_level", Value: "high"},
		Options: []acp.Option{{ID: "mode", Value: "dontAsk"}},
	}
	dev := acp.Profile{
		Command: []string{python, script, "codex", "normal"},
		Home:    t.TempDir(),
		Model:   "gpt-6.2-astra",
		Level:   &acp.Level{ID: "reasoning_effort", Value: "high"},
	}
	rev := &acp.ReviewConfig{
		Binary:    revBin,
		ConfigDir: revCfg,
		Home:      revHome,
		PathDirs:  []string{revPathDir, filepath.Dir(python)},
	}
	env := setupMixedClaudeEnv(t, cli, domain.ReviewModeRevmux, coord, dev, rev)
	assertReadinessReadyNoLeaks(t, env, true, coord.Home, dev.Home, coord.Model, "dontAsk", "thought_level")

	stop := env.startWorkers()
	created, err := env.f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:       env.project.ID,
		Goal:            "Mixed run 1: Claude coordinator and Codex developer",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	done := env.waitRequestDone(reqID)
	stop()

	assertMainRepoUntouched(t, env.project.RootPath, env.baseSHA)
	if !done.ReviewRequired || done.Result == nil || done.Result.Revision == "" {
		t.Fatalf("unexpected completed request: %+v", done)
	}
	if got := gitFixtureCmd(t, env.project.RootPath, "show", done.Result.Revision+":mixed.txt"); got != "cedar" {
		t.Fatalf("unexpected verified blob: %q", got)
	}
	channel := mustReadChannelMessages(t, env.f.s, reqID)
	if len(channel) != 2 || channel[0].Recipient != domain.Coordinator || channel[1].Author != domain.Coordinator {
		t.Fatalf("expected developer-coordinator channel handoff, got %+v", channel)
	}
	assertClaudeCoordinatorStats(t, env)
}

func runClaudeDeveloperMixedTest(t *testing.T, cli, python, script string) {
	coord := acp.Profile{
		Command: []string{python, script, "codex", "rework"},
		Home:    t.TempDir(),
		Model:   "gpt-6.2-astra",
		Level:   &acp.Level{ID: "reasoning_effort", Value: "high"},
	}
	dev := acp.Profile{
		Command: []string{python, script, "claude", "rework"},
		Home:    t.TempDir(),
		Model:   "sonnet[1m]",
		Level:   &acp.Level{ID: "thought_level", Value: "medium"},
		Options: []acp.Option{{ID: "mode", Value: "acceptEdits"}},
	}
	env := setupMixedClaudeEnv(t, cli, domain.ReviewModeCoordinator, coord, dev, nil)
	stop := env.startWorkers()
	created, err := env.f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:       env.project.ID,
		Goal:            "Mixed run 2: Codex coordinator and Claude developer",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	done := env.waitRequestDone(reqID)
	stop()

	assertMainRepoUntouched(t, env.project.RootPath, env.baseSHA)
	if done.Result == nil || done.Result.Revision == "" {
		t.Fatalf("missing completed result: %+v", done)
	}
	if got := gitFixtureCmd(t, env.project.RootPath, "show", done.Result.Revision+":mixed.txt"); got != "cedar-v2" {
		t.Fatalf("unexpected verified blob: %q", got)
	}
	staleGrant := filepath.Join(requestWorktreePath(env.workers, reqID), "stale-grants", "saved-claude-grant.json")
	_, stderr := env.runCLI(1, "requests", "show", "--endpoint", env.endpoint, "--agent-file", staleGrant)
	if !strings.Contains(stderr, "HTTP 401") {
		t.Fatalf("expected HTTP 401 for stale Claude developer grant, got %q", stderr)
	}
	rawClaudeStats := env.ownerCLIJSON(0, "stats", "agents", "--project", env.project.ID, "--adapter", "claude", "--role", "developer", "--model", "sonnet[1m]")
	var claudeStats store.AgentMetricsReport
	if err := json.Unmarshal(rawClaudeStats, &claudeStats); err != nil {
		t.Fatal(err)
	}
	if len(claudeStats.Groups) != 1 {
		t.Fatalf("expected 1 claude developer group, got %+v", claudeStats.Groups)
	}
	assertClaudeGroupKey(t, claudeStats.Groups[0].Key, "developer", "sonnet[1m]", "thought_level", "medium")
	u := claudeStats.Totals.Usage
	if u.ACPTurns != 3 || u.InputTokens.ReportedTurns != 1 || u.InputTokens.MissingTurns != 2 || u.ModelCalls.Total != nil {
		t.Fatalf("unexpected claude developer usage coverage: %+v", u)
	}
	reqStats, err := env.f.s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	if reqStats.Quality.ReviewReturns != 1 || reqStats.Quality.ReworkReturns != 1 {
		t.Fatalf("expected 1 review return in mixed rework run, got %+v", reqStats.Quality)
	}
}

func TestACPClaudeCoordinatorCodexDeveloperWithRevmux(t *testing.T) {
	cli := buildFixtureCLI(t)
	python, script := writeMixedClaudeFixture(t)
	runClaudeCoordinatorMixedTest(t, cli, python, script)
}

func TestACPCodexCoordinatorClaudeDeveloperWithReworkAndClaimScope(t *testing.T) {
	cli := buildFixtureCLI(t)
	python, script := writeMixedClaudeFixture(t)
	runClaudeDeveloperMixedTest(t, cli, python, script)
}

func mustReadChannelMessages(t *testing.T, s *store.Store, reqID string) []domain.ChannelMessage {
	t.Helper()
	raw, err := s.ReadRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, RequestID: reqID, Action: "channel",
	}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	page := raw.(store.RequestPage)
	msgs := make([]domain.ChannelMessage, 0, len(page.Items))
	for _, item := range page.Items {
		var m domain.ChannelMessage
		if err := json.Unmarshal(item, &m); err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func assertSingleSetupBlock(t *testing.T, env *mixedClaudeEnv, goal, failureKind, wantNotice, forbidNotice string) {
	t.Helper()
	stop := env.startWorkers()
	created, err := env.f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:       env.project.ID,
		Goal:            goal,
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	stats := env.waitBlocked(reqID)
	stop()

	if stats.Reliability.PromptedTurns != 0 || stats.Reliability.SetupOnlyAttempts != 1 || stats.Reliability.AutomaticSetupRetries != 0 {
		t.Fatalf("unexpected setup-block reliability: %+v", stats.Reliability)
	}
	if stats.Reliability.ByFailureKind[failureKind] != 1 {
		t.Fatalf("expected failure kind %q, got %+v", failureKind, stats.Reliability.ByFailureKind)
	}
	msgs := mustReadChannelMessages(t, env.f.s, reqID)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, wantNotice) {
		t.Fatalf("expected channel notice containing %q, got %+v", wantNotice, msgs)
	}
	if forbidNotice != "" && strings.Contains(msgs[0].Text, forbidNotice) {
		t.Fatalf("channel notice leaked %q: %+v", forbidNotice, msgs)
	}
	assertMainRepoUntouched(t, env.project.RootPath, env.baseSHA)
}

func runMissingClaudeAdapterTest(t *testing.T, cli, python, script string) {
	missingBin := filepath.Join(t.TempDir(), "missing-claude-agent-acp")
	coord := acp.Profile{Command: []string{missingBin}, Home: t.TempDir(), Model: "sonnet[1m]"}
	dev := acp.Profile{Command: []string{python, script, "codex", "normal"}, Home: t.TempDir(), Model: "gpt-6.2-astra"}
	env := setupMixedClaudeEnv(t, cli, domain.ReviewModeCoordinator, coord, dev, nil)

	rawReadiness := env.ownerCLIJSON(3, "projects", "readiness", "--project", env.project.ID)
	if strings.Contains(string(rawReadiness), missingBin) {
		t.Fatalf("readiness leaked missing executable path: %s", rawReadiness)
	}
	var rep app.ProjectReadinessReport
	if err := json.Unmarshal(rawReadiness, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Ready || rep.Checks.ACP.Coordinator.ExecutableOK == nil || *rep.Checks.ACP.Coordinator.ExecutableOK {
		t.Fatalf("expected coordinator executable_ok=false, got %+v", rep.Checks.ACP.Coordinator)
	}
	if len(rep.Checks.ACP.Coordinator.Issues) == 0 || rep.Checks.ACP.Coordinator.Issues[0].Code != "executable_not_found" {
		t.Fatalf("expected executable_not_found issue, got %+v", rep.Checks.ACP.Coordinator.Issues)
	}
	assertSingleSetupBlock(t, env, "Missing adapter diagnostic", acp.FailureSpawn, "configured ACP command unavailable", missingBin)
}

func runPlainNonACPClaudeTest(t *testing.T, cli, python, script string) {
	coord := acp.Profile{Command: []string{python, script, "claude", "plain-claude-cli"}, Home: t.TempDir(), Model: "sonnet[1m]"}
	dev := acp.Profile{Command: []string{python, script, "codex", "normal"}, Home: t.TempDir(), Model: "gpt-6.2-astra"}
	env := setupMixedClaudeEnv(t, cli, domain.ReviewModeCoordinator, coord, dev, nil)
	assertReadinessReadyNoLeaks(t, env, false, coord.Home, dev.Home)
	assertSingleSetupBlock(t, env, "Plain non-ACP claude diagnostic", acp.FailureInit, "invalid or interrupted ACP exchange", "SECRET_PLAIN_CLAUDE_")
}

func TestACPClaudeMissingAdapterBinaryReadinessAndRuntimeBlock(t *testing.T) {
	cli := buildFixtureCLI(t)
	python, script := writeMixedClaudeFixture(t)
	runMissingClaudeAdapterTest(t, cli, python, script)
}

func TestACPClaudePlainNonACPBinaryBlockedWithoutLeak(t *testing.T) {
	cli := buildFixtureCLI(t)
	python, script := writeMixedClaudeFixture(t)
	runPlainNonACPClaudeTest(t, cli, python, script)
}

func runUnsupportedClaudeParamTest(t *testing.T, name, behavior, model string, level *acp.Level, options []acp.Option, wantError string) {
	t.Helper()
	cli := buildFixtureCLI(t)
	python, script := writeMixedClaudeFixture(t)
	coord := acp.Profile{
		Command: []string{python, script, "claude", behavior},
		Home:    t.TempDir(),
		Model:   model,
		Level:   level,
		Options: options,
	}
	dev := acp.Profile{Command: []string{python, script, "codex", "normal"}, Home: t.TempDir(), Model: "gpt-6.2-astra"}
	env := setupMixedClaudeEnv(t, cli, domain.ReviewModeCoordinator, coord, dev, nil)
	assertSingleSetupBlock(t, env, "Unsupported Claude parameter: "+name, acp.FailureConfig, wantError, "")
}

func TestACPClaudeSilentModelSubstitutionBlocked(t *testing.T) {
	runUnsupportedClaudeParamTest(t, "silent_model_substitution", "substitute-model", "claude-opus-4-6[1m]", nil, nil, "adapter did not confirm configured model")
}

func TestACPClaudeUnsupportedModeOptionBlocked(t *testing.T) {
	runUnsupportedClaudeParamTest(t, "unsupported_mode_option", "normal", "sonnet[1m]", nil, []acp.Option{{ID: "mode", Value: "unsupportedMode"}}, "configured mode value is unavailable")
}

func TestACPClaudeUnsupportedThoughtLevelBlocked(t *testing.T) {
	runUnsupportedClaudeParamTest(t, "thought_level_unsupported_for_selected_model", "normal", "haiku", &acp.Level{ID: "thought_level", Value: "high"}, nil, "configured thought_level value is unavailable")
}
