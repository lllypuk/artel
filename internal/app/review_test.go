package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
)

type reviewAppEnv struct {
	t          *testing.T
	f          *fixture
	project    domain.Project
	repoDir    string
	baseSHA    string
	modeFile   string
	callsLog   string
	signalFile string
	fakeBin    string
	acpBin     string
	cfgDir     string
	revHome    string
	coordHome  string
	devHome    string
	tokenFile  string
	cli        string
	endpoint   string
	ownerToken string
	workspaces *app.RequestWorkspaces
	handler    http.Handler
	daemon     *local.DaemonRecord
}

func writeFakeReviewACP(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-acp.py")
	src := `import json, os, subprocess, sys, uuid

for line in sys.stdin:
    req = json.loads(line)
    mid = req.get("id")
    m = req.get("method")
    if m == "initialize":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "protocolVersion": 1,
            "agentCapabilities": {"loadSession": False},
            "agentInfo": {"name": "fake-acp", "version": "1"}
        }}), flush=True)
    elif m == "session/new":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "sessionId": "s-1",
            "configOptions": [{"id": "model", "type": "select", "currentValue": "other", "options": [{"value": "m"}]}]
        }}), flush=True)
    elif m == "session/set_config_option":
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {
            "sessionId": "s-1",
            "configOptions": [{"id": "model", "type": "select", "currentValue": req["params"]["value"], "options": [{"value": "m"}]}]
        }}), flush=True)
    elif m == "session/prompt":
        subprocess.check_call([
            os.environ["ARTEL_ACP_CLI"], "requests", "message",
            "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"],
            "--agent-file", os.environ["ARTEL_REQUEST_CREDENTIAL_FILE"],
            "--recipient", "owner",
            "--request-id", str(uuid.uuid4()),
            "--text", "observed wakeup"
        ], stdout=subprocess.DEVNULL)
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}}), flush=True)
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeReviewStubRevmux(t *testing.T, modeFile, callsLog, signalFile string) string {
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
max_rounds = flag_val("--max-rounds=")

if "--force" in argv or "--markdown" in argv:
    sys.exit(2)

if argv[-1] == "config":
    assert "--agy-bin=agy" in argv, argv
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

head_sha = subprocess.check_output(["git", "-C", workdir, "rev-parse", "HEAD"], text=True).strip()
entry = {
    "task": task, "run": run_name, "profile": profile,
    "max_rounds": max_rounds, "mode": mode, "head": head_sha,
    "scope": open(os.path.join(tasks_dir, task, run_name, "input", "scope.md")).read(),
}
with open(` + strconv.Quote(callsLog) + `, "a") as f:
    f.write(json.dumps(entry) + "\n")

if mode == "timeout":
    proc = subprocess.Popen(
        [sys.executable, "-c", "import time; time.sleep(30)"],
        start_new_session=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL
    )
    with open(` + strconv.Quote(signalFile) + `, "w") as sf:
        sf.write(str(proc.pid))
        sf.flush()
    time.sleep(30)

if mode == "drift_before_pass":
    open(os.path.join(workdir, "drift.txt"), "w").write("drift\n")
    subprocess.check_call(["git", "-C", workdir, "add", "drift.txt"])
    subprocess.check_call(["git", "-C", workdir, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-qm", "drift"])

# Simulate a clean archive written before the daemon records the result.
passed = os.path.join(tasks_dir, task, "passed")
if os.path.exists(passed):
    sys.exit(2)
if mode == "wait_signal":
    open(passed, "w").close()
    open(` + strconv.Quote(signalFile) + ` + ".ready", "w").write("1")
    while not os.path.exists(` + strconv.Quote(signalFile) + ` + ".go"):
        time.sleep(0.02)

if mode == "exit2":
    sys.stderr.write("tool crash\n")
    sys.exit(2)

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

if mode == "major_fail":
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {"expected": 2, "reported": 2, "degraded": [], "agents": [{"name": "reviewer", "degraded": False}, {"name": "adversarial", "degraded": False}]},
        "findings": [{"id": "m1", "file": "f1.txt", "line": 1, "severity": "major", "confidence": 95, "title": "Fix defect", "body": "defect", "fix": "fix it", "verdict": "confirmed", "sources": ["bugs+impl"], "lenses": ["bugs"]}],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 1,
    }))
    sys.exit(1)

if mode == "minor_pass":
    print(json.dumps({
        "scope": {"task": task, "run": run_name},
        "sources": {"expected": 2, "reported": 2, "degraded": [], "agents": [{"name": "reviewer", "degraded": False}, {"name": "adversarial", "degraded": False}]},
        "findings": [{"id": "n1", "file": "f1.txt", "line": 1, "severity": "minor", "confidence": 75, "title": "Nit", "verdict": "confirmed", "sources": ["bugs+impl"], "lenses": ["quality"]}],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }))
    sys.exit(1)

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
	// #nosec G306 -- Executable test fixture binary inside temporary directory.
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func setupReviewEnv(t *testing.T, cli string, mode domain.ReviewMode, withReviewConfig bool, maxRounds int) *reviewAppEnv {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repoDir := filepath.Join(base, "repo")
	cfgDir := filepath.Join(base, "rev-cfg")
	revHome := filepath.Join(base, "rev-home")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	for _, d := range []string{dataDir, repoDir, cfgDir, revHome, coordHome, devHome} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	baseSHA := initFixtureGitRepo(t, repoDir)
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	f := &fixture{t: t, s: s, a: app.New(s), path: filepath.Join(dataDir, "artel.sqlite")}
	p := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("RevProject"), RootPath: ptr(repoDir), ReviewMode: &mode}))

	modeFile := filepath.Join(base, "revmux.mode")
	callsLog := filepath.Join(base, "revmux.calls")
	signalFile := filepath.Join(base, "revmux.signal")
	if err := os.WriteFile(modeFile, []byte("minor_pass"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeBin := writeReviewStubRevmux(t, modeFile, callsLog, signalFile)
	acpBin := writeFakeReviewACP(t)
	tokenFile := filepath.Join(base, "owner.token")
	const ownerToken = "private-review-owner-token"
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}

	var policies map[string]store.ReviewPolicy
	if withReviewConfig {
		cfg := acp.Config{
			Artelctl:           cli,
			TurnTimeoutSeconds: 30,
			Projects: map[string]acp.Project{
				p.ID: {
					Coordinator: acp.Profile{Command: []string{python, acpBin}, Home: coordHome, Model: "m"},
					Developer:   acp.Profile{Command: []string{python, acpBin}, Home: devHome, Model: "m"},
					Review: &acp.ReviewConfig{
						Binary:         fakeBin,
						ConfigDir:      cfgDir,
						Home:           revHome,
						TimeoutSeconds: 5,
						InitialProfile: acp.DefaultReviewInitialProfile,
						ConfirmProfile: acp.DefaultReviewConfirmProfile,
						MaxRounds:      maxRounds,
						CodexSandbox:   acp.DefaultReviewCodexSandbox,
					},
				},
			},
		}
		policies = app.ReviewPoliciesFromACP(cfg)
	}
	inst, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	workspaces := app.NewRequestWorkspaces(s, dataDir, app.GrantDirectory(dataDir, inst), tokenFile, cli, cfgDir, revHome, coordHome, devHome)
	if len(policies) > 0 {
		workspaces.SetReviewPolicies(policies)
	}
	handler := api.Protect(ownerToken, "127.0.0.1:7331", api.New(t.Context(), s, api.WithRequestWorkspaces(workspaces)))
	record := serveACPFixture(t, cli, s, ownerToken, api.New(t.Context(), s, api.WithRequestWorkspaces(workspaces)))
	return &reviewAppEnv{
		t:          t,
		f:          f,
		project:    p,
		repoDir:    repoDir,
		baseSHA:    baseSHA,
		modeFile:   modeFile,
		callsLog:   callsLog,
		signalFile: signalFile,
		fakeBin:    fakeBin,
		acpBin:     acpBin,
		cfgDir:     cfgDir,
		revHome:    revHome,
		coordHome:  coordHome,
		devHome:    devHome,
		tokenFile:  tokenFile,
		cli:        cli,
		endpoint:   record.Endpoint,
		daemon:     record,
		ownerToken: ownerToken,
		workspaces: workspaces,
		handler:    handler,
	}
}

func (e *reviewAppEnv) httpCall(who app.RequestCredential, method, path, key string, body any, wantStatus int) []byte {
	e.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			e.t.Fatal(err)
		}
	}
	req := httptest.NewRequestWithContext(e.t.Context(), method, path, &buf)
	req.Host = "127.0.0.1:7331"
	req.Header.Set("Authorization", "Bearer "+who.Token)
	if who.Participant != "" {
		req.Header.Set("X-Artel-Participant", who.Participant)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		e.t.Fatalf("%s %s returned %d want %d: %s", method, path, rec.Code, wantStatus, rec.Body.String())
	}
	return rec.Body.Bytes()
}

func (e *reviewAppEnv) ownerCred() app.RequestCredential {
	return app.RequestCredential{Token: e.ownerToken}
}

func (e *reviewAppEnv) coordCred(reqID string) app.RequestCredential {
	e.t.Helper()
	raw := e.httpCall(e.ownerCred(), "GET", "/acp/v1/requests/"+reqID+"/credentials/coordinator", "", nil, 200)
	var cred app.RequestCredential
	if err := json.Unmarshal(raw, &cred); err != nil {
		e.t.Fatal(err)
	}
	return cred
}

func (e *reviewAppEnv) cardCred(reqID, cardID string) app.RequestCredential {
	e.t.Helper()
	raw := e.httpCall(e.ownerCred(), "GET", "/acp/v1/requests/"+reqID+"/credentials/"+cardID, "", nil, 200)
	var cred app.RequestCredential
	if err := json.Unmarshal(raw, &cred); err != nil {
		e.t.Fatal(err)
	}
	return cred
}

func (e *reviewAppEnv) commitInWorktree(wtPath, file, content, msg string) string {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(wtPath, file), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	gitFixtureCmd(e.t, wtPath, "add", file)
	gitFixtureCmd(e.t, wtPath, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-qm", msg)
	return gitFixtureCmd(e.t, wtPath, "rev-parse", "HEAD")
}

func (e *reviewAppEnv) prepareCards(numCards int, integrate bool) (reqID, wtPath, tipSHA string, cardIDs, cardVersions []string) {
	e.t.Helper()
	var req domain.Request
	raw := e.httpCall(e.ownerCred(), "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id":       e.project.ID,
		"goal":             "Implement multi-card request",
		"protocol_version": domain.RequestProtocolReviewFlow,
	}, 200)
	if err := json.Unmarshal(raw, &req); err != nil {
		e.t.Fatal(err)
	}
	coord := e.coordCred(req.ID)
	raw = e.httpCall(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	if err := json.Unmarshal(raw, &req); err != nil {
		e.t.Fatal(err)
	}
	wtPath = req.Workspace.Path

	for i := range numCards {
		var card domain.RequestCard
		raw = e.httpCall(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]any{
			"title": "Card " + strconv.Itoa(i+1),
		}, 200)
		if err := json.Unmarshal(raw, &card); err != nil {
			e.t.Fatal(err)
		}
		dev := e.cardCred(req.ID, card.ID)
		e.httpCall(dev, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "development", "expected_version": 1,
		}, 200)
		tipSHA = e.commitInWorktree(wtPath, "f"+strconv.Itoa(i+1)+".txt", "v1\n", "card "+strconv.Itoa(i+1))
		e.httpCall(dev, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "review", "expected_version": 2, "revision": tipSHA,
		}, 200)
		raw = e.httpCall(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "review", "review_action": "accept", "expected_version": 3, "reason": "accepted",
		}, 200)
		if err := json.Unmarshal(raw, &card); err != nil {
			e.t.Fatal(err)
		}
		cardIDs = append(cardIDs, card.ID)
		cardVersions = append(cardVersions, card.ID+"@"+strconv.FormatInt(card.Version, 10))
	}
	if integrate {
		tipSHA = e.commitInWorktree(wtPath, "integrated.txt", "ready\n", "integration")
	}
	return req.ID, wtPath, tipSHA, cardIDs, cardVersions
}

func (e *reviewAppEnv) requestReview(reqID, tipSHA, verification, retryOf string, cardVersions []string) domain.RequestReview {
	e.t.Helper()
	res, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: tipSHA, Verification: verification, RetryOf: retryOf, CardVersions: cardVersions,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(res.Body, &rv); err != nil {
		e.t.Fatal(err)
	}
	return rv
}

func (e *reviewAppEnv) channelMessages(reqID string) []domain.ChannelMessage {
	e.t.Helper()
	raw := e.httpCall(e.ownerCred(), "GET", "/acp/v1/requests/"+reqID+"/channel?limit=50", "", nil, 200)
	var page struct {
		Items []domain.ChannelMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		e.t.Fatal(err)
	}
	return page.Items
}

func (e *reviewAppEnv) countCoordinatorWakeups(reqID string) int {
	e.t.Helper()
	count := 0
	for _, m := range e.channelMessages(reqID) {
		if m.Author == domain.Coordinator && m.Text == "observed wakeup" {
			count++
		}
	}
	return count
}

func (e *reviewAppEnv) runWorkerUntilReviewRound(reqID string, round int, revCfg *acp.ReviewConfig) domain.RequestReview {
	e.t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		e.t.Fatal(err)
	}
	baseWakeups := e.countCoordinatorWakeups(reqID)
	workers := app.ACPWorkers{
		Config: acp.Config{
			Artelctl:           e.cli,
			TurnTimeoutSeconds: 15,
			Projects: map[string]acp.Project{
				e.project.ID: {
					Coordinator: acp.Profile{Command: []string{python, e.acpBin}, Home: e.coordHome, Model: "m"},
					Developer:   acp.Profile{Command: []string{python, e.acpBin}, Home: e.devHome, Model: "m"},
					Review:      revCfg,
				},
			},
		},
		Database:   e.f.s,
		Paths:      local.Paths{DataDir: filepath.Dir(e.f.path), TokenFile: e.tokenFile},
		OwnerToken: e.ownerToken,
		Endpoint:   e.endpoint,
		Daemon:     e.daemon,
		Workspaces: e.workspaces,
	}
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan error, 1)
	go func() { done <- workers.Run(ctx) }()

	var out domain.RequestReview
	acpEventually(e.t, func() bool {
		list, err := e.f.s.ListRequestReviews(e.t.Context(), reqID)
		if err != nil || len(list) < round {
			return false
		}
		st := list[round-1].State
		if st == domain.RequestReviewPending || st == domain.RequestReviewRunning {
			return false
		}
		turns, err := e.f.s.ListACPTurns(e.t.Context(), store.ACPTurnFilter{RequestID: reqID, Status: "open"})
		if err != nil || len(turns) > 0 {
			return false
		}
		if st == domain.RequestReviewPassed || st == domain.RequestReviewFailed || st == domain.RequestReviewDegraded {
			if e.countCoordinatorWakeups(reqID) <= baseWakeups {
				return false
			}
		}
		out = list[round-1]
		return true
	})
	cancel()
	if err := <-done; err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *reviewAppEnv) defaultReviewConfig(maxRounds int, timeout time.Duration) *acp.ReviewConfig {
	return &acp.ReviewConfig{
		Binary:         e.fakeBin,
		ConfigDir:      e.cfgDir,
		Home:           e.revHome,
		TimeoutSeconds: max(1, int(timeout.Seconds())),
		InitialProfile: acp.DefaultReviewInitialProfile,
		ConfirmProfile: acp.DefaultReviewConfirmProfile,
		MaxRounds:      maxRounds,
		CodexSandbox:   acp.DefaultReviewCodexSandbox,
	}
}

func (e *reviewAppEnv) readCallLog() []map[string]any {
	e.t.Helper()
	raw, err := os.ReadFile(e.callsLog) // #nosec G304 -- Test log file inside T.TempDir.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		e.t.Fatal(err)
	}
	var calls []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			e.t.Fatal(err)
		}
		calls = append(calls, m)
	}
	return calls
}

func TestReviewThreeCardsSingleRunAndCloseProtection(t *testing.T) {
	cli := buildFixtureCLI(t)
	env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)

	coordOnly := domain.ReviewModeCoordinator
	plainProj := env.f.project()
	noop := decode[domain.Project](t, env.f.run(app.Command{Action: app.EditProject, ProjectID: plainProj.ID, ReviewMode: &coordOnly, ExpectedVersion: 1}))
	if noop.Version != 1 {
		t.Fatalf("expected no-op coordinator edit to keep version 1, got %d", noop.Version)
	}
	revmuxMode := domain.ReviewModeRevmux
	switched := decode[domain.Project](t, env.f.run(app.Command{Action: app.EditProject, ProjectID: plainProj.ID, ReviewMode: &revmuxMode, ExpectedVersion: 1}))
	if switched.ReviewMode != domain.ReviewModeRevmux || switched.Version != 2 {
		t.Fatalf("expected switched revmux v2, got %+v", switched)
	}

	reqID, _, tipSHA, _, cardVersions := env.prepareCards(3, true)
	coord := env.coordCred(reqID)

	// Direct HTTP close without --acp-config policies must still be blocked before review.
	noPolicyWS := app.NewRequestWorkspaces(env.f.s, filepath.Dir(env.f.path))
	noPolicyHandler := api.Protect(env.ownerToken, "127.0.0.1:7331", api.New(t.Context(), env.f.s, api.WithRequestWorkspaces(noPolicyWS)))
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), "POST", "/acp/v1/requests/"+reqID+"/close", strings.NewReader(`{"revision":"`+tipSHA+`","verification":"all ok","summary":"summary before review","card_versions":`+mustJSON(t, cardVersions)+`}`))
	req.Host = "127.0.0.1:7331"
	req.Header.Set("Authorization", "Bearer "+coord.Token)
	req.Header.Set("X-Artel-Participant", coord.Participant)
	req.Header.Set("Idempotency-Key", uuid.NewV4().String())
	noPolicyHandler.ServeHTTP(rec, req)
	if rec.Code != 409 {
		t.Fatalf("expected unreviewed close rejected with 409 even without acp-config, got %d %s", rec.Code, rec.Body.String())
	}

	env.requestReview(reqID, tipSHA, "all 3 cards verified with integration commit", "", cardVersions)
	rv := env.runWorkerUntilReviewRound(reqID, 1, env.defaultReviewConfig(3, 5*time.Second))
	if rv.State != domain.RequestReviewPassed || rv.Profile != "hybrid" || rv.ExitCode == nil || *rv.ExitCode != 1 || !rv.GatePassed || len(rv.Findings) != 1 {
		t.Fatalf("unexpected minor-only passed review: %+v", rv)
	}
	calls := env.readCallLog()
	if len(calls) != 1 || calls[0]["profile"] != "hybrid" || calls[0]["head"] != tipSHA {
		t.Fatalf("expected exactly 1 revmux invocation on integrated tip, got %+v", calls)
	}
	scopeText, _ := calls[0]["scope"].(string)
	if !strings.Contains(scopeText, env.baseSHA) || !strings.Contains(scopeText, tipSHA) {
		t.Fatalf("expected base..tip range in scope.md, got %s", scopeText)
	}

	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tipSHA, "verification": "all 3 cards verified with integration commit", "summary": "completed 3 cards", "card_versions": cardVersions,
	}, 200)
}

func TestReviewBlockingFindingsReworkAndHybridFinalConfirm(t *testing.T) {
	cli := buildFixtureCLI(t)
	env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
	reqID, wtPath, tip1, cardIDs, cv1 := env.prepareCards(1, false)
	coord := env.coordCred(reqID)
	dev := env.cardCred(reqID, cardIDs[0])

	if err := os.WriteFile(env.modeFile, []byte("major_fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.requestReview(reqID, tip1, "initial check", "", cv1)
	r1 := env.runWorkerUntilReviewRound(reqID, 1, env.defaultReviewConfig(3, 5*time.Second))
	if r1.State != domain.RequestReviewFailed || r1.GatingCount != 1 || r1.Profile != "hybrid" {
		t.Fatalf("expected round 1 failed with 1 major finding, got %+v", r1)
	}
	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tip1, "verification": "initial check", "summary": "initial summary",
	}, 409)

	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 4, "reason": "fix major finding",
	}, 200)
	tip2 := env.commitInWorktree(wtPath, "f1.txt", "fixed\n", "fix major")
	env.httpCall(dev, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": 5, "revision": tip2,
	}, 200)
	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 6, "reason": "verified fix",
	}, 200)
	cv2 := []string{cardIDs[0] + "@7"}

	if err := os.WriteFile(env.modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.requestReview(reqID, tip2, "rechecked after fix", "", cv2)
	r2 := env.runWorkerUntilReviewRound(reqID, 2, env.defaultReviewConfig(3, 5*time.Second))
	if r2.State != domain.RequestReviewPassed || r2.Profile != "hybrid-final" || r2.RevmuxRun != "02-after-fix" || r2.Cycle != 1 {
		t.Fatalf("expected round 2 hybrid-final pass on same task, got %+v", r2)
	}
	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tip2, "verification": "rechecked after fix", "summary": "fixed major finding", "card_versions": cv2,
	}, 200)
	hist, err := env.f.s.ListRequestReviews(t.Context(), reqID)
	if err != nil || len(hist) != 2 || hist[0].HeadRevision != tip1 || hist[1].HeadRevision != tip2 {
		t.Fatalf("expected both ranges retained in history, got %+v %v", hist, err)
	}
}

func TestReviewDegradedRetryAndPostPassReopenCycle(t *testing.T) {
	cli := buildFixtureCLI(t)
	env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
	reqID, wtPath, tip1, cardIDs, cv1 := env.prepareCards(1, false)
	coord := env.coordCred(reqID)
	dev := env.cardCred(reqID, cardIDs[0])

	if err := os.WriteFile(env.modeFile, []byte("degraded"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.requestReview(reqID, tip1, "v1", "", cv1)
	r1 := env.runWorkerUntilReviewRound(reqID, 1, env.defaultReviewConfig(3, 5*time.Second))
	if r1.State != domain.RequestReviewDegraded {
		t.Fatalf("expected degraded round 1, got %+v", r1)
	}
	hasOwnerNotice := false
	for _, m := range env.channelMessages(reqID) {
		if m.Author == "arteld" && m.Recipient == domain.RequestOwner && strings.Contains(m.Text, "incomplete report") {
			hasOwnerNotice = true
			break
		}
	}
	if !hasOwnerNotice {
		t.Fatal("expected arteld owner notification on degraded report")
	}
	if _, err := env.workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{Revision: tip1, Verification: "v1", CardVersions: cv1}); err == nil {
		t.Fatal("expected missing retry_of rejected for degraded round")
	}

	if err := os.WriteFile(env.modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.requestReview(reqID, tip1, "v1", r1.ID, cv1)
	r2 := env.runWorkerUntilReviewRound(reqID, 2, env.defaultReviewConfig(3, 5*time.Second))
	if r2.State != domain.RequestReviewPassed || r2.Profile != "hybrid" || r2.RevmuxRun != "02-retry" {
		t.Fatalf("expected degraded retry pass with hybrid, got %+v", r2)
	}

	// Request rework after passing; old confirmation is stale, new Cycle=2 runs hybrid-final.
	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 4, "reason": "late polish",
	}, 200)
	tip2 := env.commitInWorktree(wtPath, "f1.txt", "polished\n", "polish")
	env.httpCall(dev, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": 5, "revision": tip2,
	}, 200)
	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/cards/"+cardIDs[0]+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 6, "reason": "polished",
	}, 200)
	cv2 := []string{cardIDs[0] + "@7"}

	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tip2, "verification": "v2", "summary": "s2",
	}, 409)
	env.requestReview(reqID, tip2, "v2", "", cv2)
	r3 := env.runWorkerUntilReviewRound(reqID, 3, env.defaultReviewConfig(3, 5*time.Second))
	if r3.State != domain.RequestReviewPassed || r3.Cycle != 2 || r3.Profile != "hybrid-final" {
		t.Fatalf("expected cycle 2 pass with hybrid-final, got %+v", r3)
	}
	calls := env.readCallLog()
	if len(calls) != 3 || calls[2]["max_rounds"] != "1" {
		t.Fatalf("expected cycle 2 task max_rounds=1, got %+v", calls)
	}
	env.httpCall(coord, "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tip2, "verification": "v2", "summary": "s2 final", "card_versions": cv2,
	}, 200)
}

func assertConflictMutation(t *testing.T, err error, substr string) {
	t.Helper()
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != "conflict" || !strings.Contains(dErr.Message, substr) {
		t.Fatalf("expected conflict error containing %q, got %v", substr, err)
	}
}

func assertUnservicedRejectsReviewAndClose(t *testing.T, env *reviewAppEnv, reqID, tip string, cv []string) {
	t.Helper()
	before, err := env.f.s.ListRequestReviews(t.Context(), reqID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: tip, Verification: "v", CardVersions: cv,
	})
	assertConflictMutation(t, err, "not configured")
	after, err := env.f.s.ListRequestReviews(t.Context(), reqID)
	if err != nil || len(after) != len(before) {
		t.Fatalf("expected no pending review inserted, before=%d after=%d err=%v", len(before), len(after), err)
	}
	env.httpCall(env.coordCred(reqID), "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tip, "verification": "v", "summary": "s", "card_versions": cv,
	}, 409)
}

func runDefensiveNilReviewWorker(t *testing.T, env *reviewAppEnv, reqID string) domain.RequestReview {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Dir(env.f.path)
	lock, err := acp.AcquireCleanupLock(t.Context(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	workers := app.ACPWorkers{
		Config: acp.Config{
			Artelctl:           env.cli,
			TurnTimeoutSeconds: 15,
			Projects: map[string]acp.Project{
				env.project.ID: {
					Coordinator: acp.Profile{Command: []string{python, env.acpBin}, Home: env.coordHome, Model: "m"},
					Developer:   acp.Profile{Command: []string{python, env.acpBin}, Home: env.devHome, Model: "m"},
					Review:      nil,
				},
			},
		},
		Database: env.f.s, Paths: local.Paths{DataDir: dataDir, TokenFile: env.tokenFile},
		OwnerToken: env.ownerToken, Endpoint: env.endpoint, Daemon: env.daemon, CleanupLock: lock, Workspaces: env.workspaces,
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- workers.Run(ctx) }()
	var out domain.RequestReview
	acpEventually(t, func() bool {
		hist, err := env.f.s.ListRequestReviews(t.Context(), reqID)
		if err != nil || len(hist) == 0 {
			return false
		}
		if hist[0].State == domain.RequestReviewPending || hist[0].State == domain.RequestReviewRunning {
			return false
		}
		out = hist[0]
		return true
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReviewRejectsProjectControlledConfig(t *testing.T) {
	cli := buildFixtureCLI(t)
	env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
	reqID, _, tip, _, cv := env.prepareCards(1, false)
	cfg := env.defaultReviewConfig(3, 5*time.Second)
	cfg.ConfigDir = env.repoDir
	env.requestReview(reqID, tip, "v", "", cv)
	rv := env.runWorkerUntilReviewRound(reqID, 1, cfg)
	if rv.State != domain.RequestReviewError || len(env.readCallLog()) != 0 {
		t.Fatalf("review ran with checkout-controlled config: %+v", rv)
	}
}

func TestReviewFailClosedMissingConfigExit2AndTimeout(t *testing.T) {
	cli := buildFixtureCLI(t)

	t.Run("missing-acp-config", func(t *testing.T) {
		env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, false, 3)
		reqID, _, tip, _, cv := env.prepareCards(1, false)
		// Unauthorized caller must still fail with 403/forbidden before unavailable check.
		_, unauthErr := env.workspaces.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqID, Actor: domain.RequestOwner, Action: "request-review",
		}, uuid.NewV4().String(), store.RequestInput{Revision: tip, Verification: "v", CardVersions: cv})
		var dErr *domain.Error
		if !errors.As(unauthErr, &dErr) || dErr.Code != "forbidden" {
			t.Fatalf("expected forbidden for owner request-review, got %v", unauthErr)
		}
		assertUnservicedRejectsReviewAndClose(t, env, reqID, tip, cv)

		// Existing receipt recorded while serviced replays cleanly even after ACP config is removed.
		env.workspaces.SetReviewPolicies(map[string]store.ReviewPolicy{env.project.ID: {MaxRounds: 3}})
		replayKey := uuid.NewV4().String()
		first, err := env.workspaces.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
		}, replayKey, store.RequestInput{Revision: tip, Verification: "v", CardVersions: cv})
		if err != nil {
			t.Fatal(err)
		}
		env.workspaces.SetReviewPolicies(nil)
		replay, err := env.workspaces.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
		}, replayKey, store.RequestInput{Revision: tip, Verification: "v", CardVersions: cv})
		if err != nil || !bytes.Equal(replay.Body, first.Body) {
			t.Fatalf("expected receipt replay after config removal, got %v", err)
		}
	})

	t.Run("other-project-only", func(t *testing.T) {
		env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, false, 3)
		otherCfg := acp.Config{Projects: map[string]acp.Project{uuid.NewV4().String(): {Review: env.defaultReviewConfig(3, 5*time.Second)}}}
		env.workspaces.SetReviewPolicies(app.ReviewPoliciesFromACP(otherCfg))
		reqID, _, tip, _, cv := env.prepareCards(1, false)
		assertUnservicedRejectsReviewAndClose(t, env, reqID, tip, cv)
	})

	t.Run("project-missing-review-and-defensive-worker", func(t *testing.T) {
		env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, false, 3)
		noRevCfg := acp.Config{Projects: map[string]acp.Project{env.project.ID: {Review: nil}}}
		env.workspaces.SetReviewPolicies(app.ReviewPoliciesFromACP(noRevCfg))
		reqID, _, tip, _, cv := env.prepareCards(1, false)
		assertUnservicedRejectsReviewAndClose(t, env, reqID, tip, cv)

		// Pre-existing pending row fails closed inside runReview when cfg == nil without invoking binary.
		if _, err := env.f.s.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
		}, uuid.NewV4().String(), store.RequestInput{Revision: tip, Verification: "v", CardVersions: cv}); err != nil {
			t.Fatal(err)
		}
		rv := runDefensiveNilReviewWorker(t, env, reqID)
		if rv.State != domain.RequestReviewError || !strings.Contains(rv.StopReason, "trusted revmux configuration is missing") || len(env.readCallLog()) != 0 {
			t.Fatalf("expected missing config error without invoking binary, got %+v", rv)
		}
		env.httpCall(env.coordCred(reqID), "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
			"revision": tip, "verification": "v", "summary": "s",
		}, 409)
	})

	t.Run("exit2", func(t *testing.T) {
		env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
		if err := os.WriteFile(env.modeFile, []byte("exit2"), 0o600); err != nil {
			t.Fatal(err)
		}
		reqID, _, tip, _, cv := env.prepareCards(1, false)
		env.requestReview(reqID, tip, "v", "", cv)
		rv := env.runWorkerUntilReviewRound(reqID, 1, env.defaultReviewConfig(3, 5*time.Second))
		if rv.State != domain.RequestReviewError || rv.ExitCode == nil || *rv.ExitCode != 2 {
			t.Fatalf("expected exit2 error, got %+v", rv)
		}
	})

	t.Run("timeout-reaps", func(t *testing.T) {
		env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
		if err := os.WriteFile(env.modeFile, []byte("timeout"), 0o600); err != nil {
			t.Fatal(err)
		}
		reqID, _, tip, _, cv := env.prepareCards(1, false)
		env.requestReview(reqID, tip, "v", "", cv)
		rv := env.runWorkerUntilReviewRound(reqID, 1, env.defaultReviewConfig(3, 5*time.Second))
		if rv.State != domain.RequestReviewError || rv.ExitCode != nil {
			t.Fatalf("expected timeout error with nil ExitCode, got %+v", rv)
		}
		rawPID, err := os.ReadFile(env.signalFile) // #nosec G304 -- Test fixture PID file.
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			t.Fatalf("expected timeout grandchild %d reaped, err=%v", pid, err)
		}
	})
}

func TestReviewFailClosedGitDriftAndRestartRecovery(t *testing.T) {
	cli := buildFixtureCLI(t)

	t.Run("mid-review-git-drift", func(t *testing.T) {
		env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
		if err := os.WriteFile(env.modeFile, []byte("drift_before_pass"), 0o600); err != nil {
			t.Fatal(err)
		}
		reqID, _, tip, _, cv := env.prepareCards(1, false)
		env.requestReview(reqID, tip, "v", "", cv)
		rv := env.runWorkerUntilReviewRound(reqID, 1, env.defaultReviewConfig(3, 5*time.Second))
		if rv.State != domain.RequestReviewError || rv.GatePassed {
			t.Fatalf("expected mid-review HEAD drift to block passed state, got %+v", rv)
		}
	})

	t.Run("restart-recovery-no-autoretry", func(t *testing.T) {
		env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
		if err := os.WriteFile(env.modeFile, []byte("wait_signal"), 0o600); err != nil {
			t.Fatal(err)
		}
		reqID, _, tip, _, cv := env.prepareCards(1, false)
		env.requestReview(reqID, tip, "v", "", cv)

		python, _ := exec.LookPath("python3")
		workers := app.ACPWorkers{
			Config: acp.Config{
				Artelctl:           env.cli,
				TurnTimeoutSeconds: 10,
				Projects: map[string]acp.Project{
					env.project.ID: {
						Coordinator: acp.Profile{Command: []string{python, env.acpBin}, Home: env.coordHome, Model: "m"},
						Developer:   acp.Profile{Command: []string{python, env.acpBin}, Home: env.devHome, Model: "m"},
						Review:      env.defaultReviewConfig(3, 10*time.Second),
					},
				},
			},
			Database:   env.f.s,
			Paths:      local.Paths{DataDir: filepath.Dir(env.f.path), TokenFile: env.tokenFile},
			OwnerToken: env.ownerToken,
			Endpoint:   env.endpoint,
			Daemon:     env.daemon,
			Workspaces: env.workspaces,
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- workers.Run(ctx) }()
		acpEventually(t, func() bool {
			_, err := os.Stat(env.signalFile + ".ready")
			return err == nil
		})
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := env.f.s.RecoverACP(t.Context()); err != nil {
			t.Fatal(err)
		}
		hist, err := env.f.s.ListRequestReviews(t.Context(), reqID)
		if err != nil || len(hist) != 1 || hist[0].State != domain.RequestReviewInterrupted {
			t.Fatalf("expected interrupted review on restart, got %+v %v", hist, err)
		}
		if claimed, err := env.f.s.ClaimReview(t.Context(), env.project.ID, 3); err != nil || claimed != nil {
			t.Fatalf("expected no auto-retry after restart interruption, got %+v %v", claimed, err)
		}
		env.httpCall(env.ownerCred(), "POST", "/acp/v1/requests/"+reqID+"/channel", uuid.NewV4().String(), map[string]any{
			"recipient": "coordinator", "text": "retry after checking interrupted review",
		}, 200)
		if err := os.WriteFile(env.modeFile, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		env.requestReview(reqID, tip, "v", hist[0].ID, cv)
		retry := env.runWorkerUntilReviewRound(reqID, 2, env.defaultReviewConfig(3, 5*time.Second))
		if retry.State != domain.RequestReviewPassed || retry.RevmuxTask == hist[0].RevmuxTask || retry.RetryOf != hist[0].ID {
			t.Fatalf("interrupted review must retain its archive and allow an explicit retry: %+v", retry)
		}
	})
}

func TestCoordinatorOnlyProjectClosesWithoutRevmux(t *testing.T) {
	cli := buildFixtureCLI(t)
	env := setupReviewEnv(t, cli, domain.ReviewModeCoordinator, true, 3)
	reqID, _, tip, _, cv := env.prepareCards(1, false)
	env.httpCall(env.coordCred(reqID), "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tip, "verification": "manual coordinator check", "summary": "coordinator-only summary", "card_versions": cv,
	}, 200)
	if len(env.readCallLog()) != 0 {
		t.Fatal("revmux ran for coordinator-mode project")
	}
}

func assertSlotFencedUntilUnlock(t *testing.T, env *reviewAppEnv, req1, req2, tip1 string, cv1 []string, dataDir string, lock, heldDup *os.File) {
	t.Helper()
	hist, err := env.f.s.ListRequestReviews(t.Context(), req1)
	if err != nil || len(hist) != 1 || hist[0].State != domain.RequestReviewRunning {
		t.Fatalf("expected req1 review left running under cleanup fence, got %+v %v", hist, err)
	}
	if env.countCoordinatorWakeups(req2) != 0 {
		t.Fatal("project slot ran req2 ACP turn while req1 cleanup was pending")
	}
	// Owner message cannot unblock new request-review or close while req1 review is running.
	env.httpCall(env.ownerCred(), "POST", "/acp/v1/requests/"+req1+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": "coordinator", "text": "retry",
	}, 200)
	_, err = env.workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req1, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: tip1, Verification: "v1", RetryOf: hist[0].ID, CardVersions: cv1,
	})
	assertConflictMutation(t, err, "already pending or running")
	env.httpCall(env.coordCred(req1), "POST", "/acp/v1/requests/"+req1+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tip1, "verification": "v1", "summary": "s1", "card_versions": cv1,
	}, 409)

	// Closing daemon's lock while heldDup remains open must still fence recovery.
	_ = lock.Close()
	shortCtx, cancelShort := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelShort()
	if _, lockErr := acp.AcquireCleanupLock(shortCtx, dataDir); !errors.Is(lockErr, acp.ErrCleanupPending) {
		t.Fatalf("expected ErrCleanupPending while supervisor holds cleanup lock, got %v", lockErr)
	}
	_ = heldDup.Close()
	lock2, err := acp.AcquireCleanupLock(t.Context(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock2.Close() }()
	if err := env.f.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	hist, err = env.f.s.ListRequestReviews(t.Context(), req1)
	if err != nil || len(hist) != 1 || hist[0].State != domain.RequestReviewInterrupted {
		t.Fatalf("expected req1 interrupted after cleanup lock recovery, got %+v %v", hist, err)
	}
}

func TestReviewCleanupPendingFencesSlotUntilLockRecovery(t *testing.T) {
	cli := buildFixtureCLI(t)
	env := setupReviewEnv(t, cli, domain.ReviewModeRevmux, true, 3)
	req1, _, tip1, _, cv1 := env.prepareCards(1, false)
	env.requestReview(req1, tip1, "v1", "", cv1)

	req2, _, _, _, _ := env.prepareCards(1, false)
	env.httpCall(env.ownerCred(), "POST", "/acp/v1/requests/"+req2+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": "coordinator", "text": "check req2",
	}, 200)

	dataDir := filepath.Dir(env.f.path)
	lock, err := acp.AcquireCleanupLock(t.Context(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var heldDup *os.File
	t.Cleanup(app.SetRunRevmuxForTest(func(_ context.Context, _ revmuxrun.Config, in revmuxrun.RunInput) revmuxrun.RunResult {
		if in.CleanupLock == nil {
			t.Fatal("expected CleanupLock passed to revmux runner")
		}
		dupFD, dupErr := syscall.Dup(int(in.CleanupLock.Fd())) // #nosec G115 -- Test duplicates valid cleanup lock descriptor.
		if dupErr != nil {
			t.Fatal(dupErr)
		}
		heldDup = os.NewFile(uintptr(dupFD), "held-cleanup-lock") // #nosec G115 -- Non-negative duplicated FD.
		return revmuxrun.RunResult{
			Outcome: revmuxrun.OutcomeCleanupPending, ExitCode: -1,
			Reason: "revmux cleanup pending", Err: fmt.Errorf("revmux: %w", acp.ErrCleanupPending),
		}
	}))

	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	workers := app.ACPWorkers{
		Config: acp.Config{
			Artelctl:           env.cli,
			TurnTimeoutSeconds: 15,
			Projects: map[string]acp.Project{
				env.project.ID: {
					Coordinator: acp.Profile{Command: []string{python, env.acpBin}, Home: env.coordHome, Model: "m"},
					Developer:   acp.Profile{Command: []string{python, env.acpBin}, Home: env.devHome, Model: "m"},
					Review:      env.defaultReviewConfig(3, 5*time.Second),
				},
			},
		},
		Database: env.f.s, Paths: local.Paths{DataDir: dataDir, TokenFile: env.tokenFile},
		OwnerToken: env.ownerToken, Endpoint: env.endpoint, Daemon: env.daemon, CleanupLock: lock, Workspaces: env.workspaces,
	}
	runErr := workers.Run(t.Context())
	if !errors.Is(runErr, acp.ErrCleanupPending) {
		t.Fatalf("expected workers.Run to stop with ErrCleanupPending, got %v", runErr)
	}
	assertSlotFencedUntilUnlock(t, env, req1, req2, tip1, cv1, dataDir, lock, heldDup)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
