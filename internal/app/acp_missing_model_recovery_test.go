package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

const missingModelWorkerAgent = `import json, os, subprocess, sys, time, uuid
from pathlib import Path

scenario = sys.argv[1]
event_log = Path(sys.argv[2])
role = os.environ["ARTEL_ACP_PARTICIPANT"]
req_id = os.environ["ARTEL_ACP_REQUEST"]
EX_TEMPFAIL = 75

coord_model = "gpt-6.2-astra"
dev_model = sys.argv[3] if len(sys.argv) > 3 else "gemini-4-neon"
want_model = coord_model if role == "coordinator" else dev_model
want_level_id = "reasoning_effort" if role == "coordinator" else "thought_level"
want_level_val = "high"

model_val = "other"
level_val = "low"
session_id = ""

def send(obj):
    print(json.dumps({"jsonrpc": "2.0", **obj}), flush=True)

def log_event(kind, **extra):
    rec = {"event": kind, "request_id": req_id, "role": role, "pid": os.getpid(), **extra}
    with open(event_log, "a", encoding="utf-8") as handle:
        handle.write(json.dumps(rec) + "\n")

def cli(*args):
    return json.loads(subprocess.check_output(
        [os.environ["ARTEL_ACP_CLI"], "requests", *args, "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"]],
        text=True, timeout=15,
    ))

def assert_setup_grant_rejected():
    res = subprocess.run(
        [os.environ["ARTEL_ACP_CLI"], "requests", "show", "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"]],
        text=True, capture_output=True, timeout=15, check=False,
    )
    assert res.returncode == 1 and "HTTP 401" in res.stderr, (res.returncode, res.stdout, res.stderr)

def save_stale_grant(name):
    src = os.environ.get("ARTEL_REQUEST_CREDENTIAL_FILE", "")
    if not src or not Path(src).exists():
        return
    priv = Path("stale-grants")
    priv.mkdir(mode=0o700, exist_ok=True)
    priv.chmod(0o700)
    dst = priv / name
    if not dst.exists():
        dst.write_bytes(Path(src).read_bytes())
        dst.chmod(0o600)

def spawn_detached_child(tag):
    child = subprocess.Popen(
        [sys.executable, "-c", "import time; time.sleep(30)"],
        start_new_session=True,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    Path(f"child-pids-{tag}").write_text(f"{os.getpid()} {child.pid}", encoding="utf-8")

def next_counter(name):
    p = Path(f"counter-{name}")
    n = int(p.read_text(encoding="utf-8")) if p.exists() else 0
    p.write_text(str(n + 1), encoding="utf-8")
    return n + 1

def full_options():
    return [
        {"id": "mode", "type": "select", "category": "mode", "currentValue": "auto", "options": [{"value": "auto"}]},
        {"id": "model", "type": "select", "category": "model", "currentValue": model_val,
         "options": [{"value": want_model}, {"value": "other"}]},
        {"id": want_level_id, "type": "select", "currentValue": level_val,
         "options": [{"value": "low"}, {"value": "high"}]},
    ]

def mode_only_options():
    return [
        {"id": "mode", "type": "select", "category": "mode", "currentValue": "auto", "options": [{"value": "auto"}]},
    ]

log_event("spawn")

for line in sys.stdin:
    call = json.loads(line)
    m, p = call["method"], call["params"]
    if m == "initialize":
        if scenario == "tempfail-then-missing" and role != "coordinator" and Path("dev-turn1-done").exists():
            attempt = next_counter("dev-cont-init")
            if attempt == 1:
                sys.exit(EX_TEMPFAIL)
        elif scenario == "tempfail-twice-then-missing" and role != "coordinator" and Path("dev-turn1-done").exists():
            attempt = next_counter("dev-cont-init")
            if attempt in (1, 2):
                sys.exit(EX_TEMPFAIL)
        elif scenario == "tempfail-standalone-dev" and role != "coordinator":
            attempt = next_counter("dev-tempfail-standalone")
            if attempt == 1:
                sys.exit(EX_TEMPFAIL)
        load_cap = scenario not in ("no-load-tempfail-config", "no-load-missing-model")
        send({"id": call["id"], "result": {"protocolVersion": 1, "agentCapabilities": {"loadSession": load_cap},
                                            "agentInfo": {"name": "codex-acp" if role == "coordinator" else "agy-acp", "version": "1.0.0"}}})
    elif m in ("session/load", "session/new"):
        if m == "session/load":
            session_id = p["sessionId"]
        else:
            session_id = f"{role}-{uuid.uuid4()}"
        log_event("session_call", method=m, session_id=session_id)
        incomplete = False
        if scenario == "first-run-missing":
            incomplete = True
        elif scenario == "changed-profile-missing" and role != "coordinator" and Path("dev-turn1-done").exists():
            incomplete = True
        elif scenario == "both-roles-recover":
            if role == "coordinator" and Path("coord-turn1-done").exists() and not Path("coord-turn2-done").exists():
                attempt = next_counter("coord-cont")
                if attempt == 1:
                    assert_setup_grant_rejected()
                    save_stale_grant("coord-stale.json")
                    spawn_detached_child("coord")
                    incomplete = True
            elif role != "coordinator" and Path("dev-turn1-done").exists() and not Path("dev-turn2-done").exists():
                attempt = next_counter("dev-cont")
                if attempt == 1:
                    assert_setup_grant_rejected()
                    save_stale_grant("dev-stale.json")
                    spawn_detached_child("dev")
                    incomplete = True
        elif scenario == "repeat-across-restart" and role != "coordinator" and Path("dev-turn1-done").exists():
            assert_setup_grant_rejected()
            save_stale_grant("dev-repeat-stale.json")
            incomplete = True
        elif scenario == "missing-then-profile-b" and role != "coordinator" and Path("dev-turn1-done").exists():
            attempt = next_counter("dev-missing-then-b")
            if attempt == 1:
                incomplete = True
        elif scenario == "no-load-missing-model" and role != "coordinator" and Path("dev-turn1-done").exists():
            attempt = next_counter("dev-no-load-missing")
            if attempt == 1:
                incomplete = True
        elif scenario == "tempfail-then-missing" and role != "coordinator" and Path("dev-turn1-done").exists():
            attempt = next_counter("dev-cont-sess")
            if attempt == 1:
                incomplete = True
        elif scenario == "tempfail-twice-then-missing" and role != "coordinator" and Path("dev-turn1-done").exists():
            incomplete = True
        opts = mode_only_options() if incomplete else full_options()
        res = {"configOptions": opts}
        if m == "session/new":
            res["sessionId"] = session_id
        send({"id": call["id"], "result": res})
    elif m == "session/set_config_option":
        if scenario == "no-load-tempfail-config" and role != "coordinator" and Path("dev-turn1-done").exists():
            attempt = next_counter("dev-no-load-tempfail-cfg")
            if attempt == 1:
                sys.exit(EX_TEMPFAIL)
        if p["configId"] == "model":
            assert p["value"] == want_model
            model_val = p["value"]
        else:
            assert p["configId"] == want_level_id and p["value"] == want_level_val
            level_val = p["value"]
        send({"id": call["id"], "result": {"configOptions": full_options()}})
    elif m == "session/prompt":
        assert model_val == want_model and level_val == want_level_val
        log_event("prompt", session_id=session_id, model=model_val, level=level_val)
        req = cli("show")
        goal = req["goal"]
        cards = cli("cards")["items"]
        if goal.startswith("Peer "):
            if role == "coordinator":
                if req["state"] == "todo":
                    cli("start")
                    cli("add-card", "--title", "Peer card")
                else:
                    card, = cards
                    cli("move", "--card", card["id"], "--state", "review", "--review-action", "accept", "--expected-version", str(card["version"]), "--reason", "peer ok")
                    cli("close", "--revision", card["revision"], "--verification", "peer verified", "--summary", "Peer completed")
            else:
                card, = cards
                mv = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
                Path("peer.txt").write_text("peer\n", encoding="utf-8")
                subprocess.run(["git", "add", "peer.txt"], check=True)
                subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "peer"], check=True)
                rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
                cli("move", "--card", role, "--state", "review", "--expected-version", str(mv["version"]), "--revision", rev)
            send({"id": call["id"], "result": {"stopReason": "end_turn"}})
            continue

        if role == "coordinator":
            if req["state"] == "todo":
                cli("start")
                cli("add-card", "--title", "Continuation work")
                Path("coord-turn1-done").touch()
            elif cards[0]["state"] == "development":
                cli("message", "--recipient", cards[0]["id"], "--text", "Proceed with continuation")
                Path("coord-turn2-done").touch()
            else:
                card, = cards
                assert card["state"] == "review", card
                cli("move", "--card", card["id"], "--state", "review", "--review-action", "accept", "--expected-version", str(card["version"]), "--reason", "verified")
                cli("close", "--revision", card["revision"], "--verification", "verified continuation", "--summary", "Completed continuation recovery")
        else:
            card, = cards
            if card["state"] == "planned":
                cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
                if scenario == "changed-profile-missing":
                    cli("message", "--recipient", "owner", "--text", "Initial dev turn done")
                else:
                    cli("message", "--recipient", "coordinator", "--text", "Need spec before commit")
                Path("dev-turn1-done").touch()
            else:
                Path("continuation.txt").write_text("recovered\n", encoding="utf-8")
                subprocess.run(["git", "add", "continuation.txt"], check=True)
                subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "continuation"], check=True)
                rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
                cli("move", "--card", role, "--state", "review", "--expected-version", str(card["version"]), "--revision", rev)
                Path("dev-turn2-done").touch()
        send({"id": call["id"], "result": {"stopReason": "end_turn"}})
`

type missingModelEvent struct {
	Event     string `json:"event"`
	RequestID string `json:"request_id"`
	Role      string `json:"role"`
	PID       int    `json:"pid"`
	Method    string `json:"method"`
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
	Level     string `json:"level"`
}

func readMissingModelEvents(t *testing.T, logPath, reqID, role string) []missingModelEvent {
	t.Helper()
	data, err := os.ReadFile(logPath) // #nosec G304 -- Temp test log path.
	if err != nil {
		t.Fatal(err)
	}
	var out []missingModelEvent
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var ev missingModelEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		if (reqID == "" || ev.RequestID == reqID) && (role == "" || ev.Role == role) {
			out = append(out, ev)
		}
	}
	return out
}

func setupMissingModelWorker(t *testing.T, cli, scenario, devModel string) (*fixture, domain.Project, string, string, app.ACPWorkers) {
	t.Helper()
	f, p, baseSHA := setupGitACPFixture(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "missing_model_worker_agent.py")
	if err := os.WriteFile(script, []byte(missingModelWorkerAgent), 0o600); err != nil {
		t.Fatal(err)
	}
	eventLog := filepath.Join(t.TempDir(), "events.jsonl")
	cmd := []string{python, script, scenario, eventLog, devModel}
	coord := acp.Profile{
		Command: cmd,
		Home:    t.TempDir(),
		Model:   "gpt-6.2-astra",
		Level:   &acp.Level{ID: "reasoning_effort", Value: "high"},
	}
	dev := acp.Profile{
		Command: cmd,
		Home:    t.TempDir(),
		Model:   devModel,
		Level:   &acp.Level{ID: "thought_level", Value: "high"},
	}
	const owner = "private-fixture-owner"
	t.Setenv("ARTEL_OWNER_TOKEN", owner)
	dataDir := filepath.Dir(f.path)
	tokenFile := filepath.Join(t.TempDir(), "owner.token")
	workspaces := app.NewRequestWorkspaces(f.s, dataDir, tokenFile, cli, coord.Home, dev.Home)
	record := serveACPFixture(t, cli, f.s, owner, api.New(t.Context(), f.s, api.WithRequestWorkspaces(workspaces)))
	w := app.ACPWorkers{
		Config:     acp.Config{Artelctl: cli, TurnTimeoutSeconds: 30, Projects: map[string]acp.Project{p.ID: {Coordinator: coord, Developer: dev}}},
		Database:   f.s,
		Paths:      local.Paths{DataDir: dataDir, TokenFile: tokenFile},
		OwnerToken: owner,
		Endpoint:   record.Endpoint,
		Daemon:     record,
		Workspaces: workspaces,
	}
	return f, p, baseSHA, eventLog, w
}

func startWorkerRunner(t *testing.T, w app.ACPWorkers) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(stop)
	return stop
}

func firstRequestCard(t *testing.T, s *store.Store, reqID string) domain.RequestCard {
	t.Helper()
	cardsVal, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "cards", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardsVal.(store.RequestPage).Items[0], &card); err != nil {
		t.Fatal(err)
	}
	return card
}

type acpTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newACPTestClock() *acpTestClock {
	// Anchor slightly ahead of wall clock so MutateRequest timestamps never exceed AsOf.
	return &acpTestClock{now: time.Now().UTC().Add(1 * time.Minute)}
}

func (c *acpTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *acpTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func safeRequestMetricsDiag(ctx context.Context, s *store.Store, reqID string, asOf time.Time) string {
	rep, err := s.RequestMetrics(ctx, store.RequestMetricsQuery{
		RequestID: reqID,
		Period:    store.MetricsPeriod{AsOf: asOf},
	})
	if err != nil {
		return fmt.Sprintf("metrics_err=%v", err)
	}
	var running, queued, blocked []string
	for _, r := range rep.Live.Running {
		running = append(running, fmt.Sprintf("%s:%s", r.Role, r.TurnPhase))
	}
	for _, q := range rep.Live.Queued {
		queued = append(queued, fmt.Sprintf("%s:%s(retries=%d)", q.Role, q.QueueReason, q.SetupRetryCount))
	}
	for _, b := range rep.Live.Blocked {
		blocked = append(blocked, fmt.Sprintf("%s:%s", b.Role, b.Blocker.Kind))
	}
	rel := rep.Reliability
	return fmt.Sprintf("state=%s running=%v queued=%v blocked=%v turns(total=%d setup=%d prompted=%d retries=%d blocked=%d)",
		rep.Flow.State, running, queued, blocked,
		rel.TotalTurns, rel.SetupOnlyAttempts, rel.PromptedTurns, rel.AutomaticSetupRetries, rel.BlockedTurns)
}

func acpEventuallyWithDiag(t *testing.T, ready func() bool, diag func() string) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatalf("timed out waiting for fixture condition (%s)", diag())
		}
	}
}

func waitForRoleBackoff(t *testing.T, s *store.Store, reqID string, wantCoord bool, wantRetryCount int, clock *acpTestClock) {
	t.Helper()
	acpEventuallyWithDiag(t, func() bool {
		rep, err := s.RequestMetrics(t.Context(), store.RequestMetricsQuery{
			RequestID: reqID,
			Period:    store.MetricsPeriod{AsOf: clock.Now()},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range rep.Live.Queued {
			isCoord := q.Participant == domain.Coordinator
			if isCoord == wantCoord && q.QueueReason == "setup_retry_backoff" && q.SetupRetryCount == wantRetryCount && q.RetryAfter != nil {
				return true
			}
		}
		return false
	}, func() string {
		return safeRequestMetricsDiag(t.Context(), s, reqID, clock.Now())
	})
}

func assertReapedPIDFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- Temp test workspace.
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range strings.Fields(string(data)) {
		pid, convErr := strconv.Atoi(field)
		if convErr != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			t.Fatalf("process %q survived cleanup (%s)", field, path)
		}
	}
}

func assertRoleRecoveredWithFreshSession(t *testing.T, events []missingModelEvent, role string, wantPrompts int) {
	t.Helper()
	var sessCalls, prompts []missingModelEvent
	for _, ev := range events {
		switch ev.Event {
		case "session_call":
			sessCalls = append(sessCalls, ev)
		case "prompt":
			prompts = append(prompts, ev)
		}
	}
	if len(prompts) != wantPrompts {
		t.Fatalf("%s: expected %d prompts, got %d (%+v)", role, wantPrompts, len(prompts), prompts)
	}
	if len(sessCalls) < 3 {
		t.Fatalf("%s: expected at least 3 session calls (initial + failed load + fresh new), got %+v", role, sessCalls)
	}
	initial, failedLoad, freshNew := sessCalls[0], sessCalls[1], sessCalls[2]
	if initial.Method != "session/new" || failedLoad.Method != "session/load" || failedLoad.SessionID != initial.SessionID {
		t.Fatalf("%s: unexpected initial/load sequence: %+v", role, sessCalls[:3])
	}
	if freshNew.Method != "session/new" || freshNew.PID == failedLoad.PID || freshNew.SessionID == "" || freshNew.SessionID == initial.SessionID {
		t.Fatalf("%s: retry must use session/new in a new process with a new session: failed=%+v fresh=%+v", role, failedLoad, freshNew)
	}
	if prompts[1].SessionID != freshNew.SessionID || prompts[1].PID != freshNew.PID {
		t.Fatalf("%s: continuation prompt did not run in fresh session: prompt=%+v fresh=%+v", role, prompts[1], freshNew)
	}
}

func assertNoBlocksOrArteldNotices(t *testing.T, s *store.Store, reqID string) {
	t.Helper()
	evPage, err := s.RequestEvents(t.Context(), store.RequestEventQuery{RequestID: reqID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evPage.Events {
		if ev.Kind == domain.RequestEventWorkBlocked {
			t.Fatalf("unexpected work_blocked event during missing-model recovery: %+v", ev)
		}
	}
	chVal, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range chVal.(store.RequestPage).Items {
		if strings.Contains(string(raw), `"author":"arteld"`) {
			t.Fatalf("unexpected arteld block notice: %s", string(raw))
		}
	}
}

func assertPeerRanDuringDevBackoff(t *testing.T, eventLog, reqID, cardID, peerID string) {
	t.Helper()
	allEvents := readMissingModelEvents(t, eventLog, "", "")
	peerFirstIdx, devRetryIdx := -1, -1
	for idx, ev := range allEvents {
		if peerFirstIdx == -1 && ev.RequestID == peerID && ev.Event == "spawn" {
			peerFirstIdx = idx
		}
		if ev.RequestID == reqID && ev.Role == cardID && ev.Event == "session_call" && ev.Method == "session/new" {
			devRetryIdx = idx
		}
	}
	if peerFirstIdx == -1 || devRetryIdx == -1 || peerFirstIdx > devRetryIdx {
		t.Fatalf("expected peer request to take slot during developer backoff (peerFirstIdx=%d devRetryIdx=%d)", peerFirstIdx, devRetryIdx)
	}
}

func assertFreshFollowUpTurns(t *testing.T, s *store.Store, reqID string, wantCount int, forbidden ...string) {
	t.Helper()
	turns, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	assertNoTurnSecrets(t, turns, forbidden...)
	var freshFollowUps int
	for i := 1; i < len(turns); i++ {
		prev := turns[i-1]
		if prev.RecoveryMode == nil || *prev.RecoveryMode != store.ACPRecoveryModeSetupMissingModelRetry {
			continue
		}
		if prev.FailureKind == nil || *prev.FailureKind != "config" || prev.Blocked {
			t.Fatalf("unexpected retry setup turn: %+v", prev)
		}
		for j := i; j < len(turns); j++ {
			if turns[j].Participant == prev.Participant {
				if turns[j].SessionReused == nil || *turns[j].SessionReused {
					t.Fatalf("follow-up turn after missing-model retry must have session_reused=false: %+v", turns[j])
				}
				freshFollowUps++
				break
			}
		}
	}
	if freshFollowUps != wantCount {
		t.Fatalf("expected %d fresh-session follow-up turns, got %d", wantCount, freshFollowUps)
	}
}

func TestACPWorkerMissingModelOptionRecoveryBothRolesAndDiagnostics(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, eventLog, w := setupMissingModelWorker(t, cli, "both-roles-recover", "gemini-4-neon")
	clock := newACPTestClock()
	f.s.SetACPClock(clock.Now)
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 2 * time.Second, MaxDelay: 4 * time.Second})

	reqID := createRequestForMissingModelTest(t, f.s, p.ID, "Recover missing model option on both roles")
	wtDir := requestWorktreePath(w, reqID)

	stop := startWorkerRunner(t, w)
	// Coordinator continuation enters backoff; advance clock deterministically to trigger its fresh-session retry.
	waitForRoleBackoff(t, f.s, reqID, true, 1, clock)
	clock.Advance(2 * time.Second)

	// Developer continuation enters backoff; keep clock frozen so peer request runs and finishes while developer waits.
	waitForRoleBackoff(t, f.s, reqID, false, 1, clock)
	peerID := createRequestForMissingModelTest(t, f.s, p.ID, "Peer request during missing-model backoff")
	waitForRequestDone(t, f.s, peerID)

	// Release developer backoff and finish original request.
	clock.Advance(2 * time.Second)
	waitForRequestDone(t, f.s, reqID)
	stop()

	assertNoBlocksOrArteldNotices(t, f.s, reqID)
	card := firstRequestCard(t, f.s, reqID)
	assertRoleRecoveredWithFreshSession(t, readMissingModelEvents(t, eventLog, reqID, domain.Coordinator), domain.Coordinator, 3)
	assertRoleRecoveredWithFreshSession(t, readMissingModelEvents(t, eventLog, reqID, card.ID), card.ID, 2)
	assertPeerRanDuringDevBackoff(t, eventLog, reqID, card.ID, peerID)
	assertReapedPIDFile(t, filepath.Join(wtDir, "child-pids-coord"))
	assertReapedPIDFile(t, filepath.Join(wtDir, "child-pids-dev"))
	assertStaleGrantsRejected(t, cli, w.Endpoint, wtDir, "coord-stale.json", "dev-stale.json")

	rep, err := f.s.RequestMetrics(t.Context(), store.RequestMetricsQuery{
		RequestID: reqID,
		Period:    store.MetricsPeriod{AsOf: clock.Now().Add(time.Second)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rel := rep.Reliability
	if rel.TotalTurns != 7 || rel.SetupOnlyAttempts != 2 || rel.PromptedTurns != 5 ||
		rel.FailedStarts != 2 || rel.ByFailureKind["config"] != 2 ||
		rel.AutomaticSetupRetries != 2 || rel.ByRecoveryMode[store.ACPRecoveryModeSetupMissingModelRetry] != 2 ||
		rel.ByRecoveryMode[store.ACPRecoveryModeSetupRetry] != 0 ||
		rel.FollowUpAfterSetupRetry != 2 || rel.BlockedTurns != 0 {
		t.Fatalf("unexpected reliability metrics after both-role recovery: %+v", rel)
	}
	if rep.Autonomy.CompletedWithoutRecordedOwnerHelp == nil || !*rep.Autonomy.CompletedWithoutRecordedOwnerHelp {
		t.Fatalf("expected autonomous completion without owner help, got %+v", rep.Autonomy)
	}
	assertFreshFollowUpTurns(t, f.s, reqID, 2, p.RootPath, wtDir, w.Paths.DataDir, w.OwnerToken)
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func createRequestForMissingModelTest(t *testing.T, s *store.Store, projectID, goal string) string {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: projectID, Goal: goal, ProtocolVersion: domain.RequestProtocolReviewFlow})
	if err != nil {
		t.Fatal(err)
	}
	return decode[domain.Request](t, res).ID
}

func waitForBlockedRequest(t *testing.T, s *store.Store, reqID string, asOf func() time.Time) store.RequestMetricsReport {
	t.Helper()
	var rep store.RequestMetricsReport
	acpEventuallyWithDiag(t, func() bool {
		var err error
		var period store.MetricsPeriod
		if asOf != nil {
			period.AsOf = asOf()
		}
		rep, err = s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: reqID, Period: period})
		if err != nil {
			t.Fatal(err)
		}
		return len(rep.Live.Blocked) == 1
	}, func() string {
		now := time.Now().UTC()
		if asOf != nil {
			now = asOf()
		}
		return safeRequestMetricsDiag(t.Context(), s, reqID, now)
	})
	return rep
}

func assertSingleArteldBlockNotice(t *testing.T, s *store.Store, reqID, wantSubstr string) {
	t.Helper()
	chVal, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var blockNotices int
	for _, raw := range chVal.(store.RequestPage).Items {
		text := string(raw)
		if strings.Contains(text, `"author":"arteld"`) {
			blockNotices++
			if !strings.Contains(text, wantSubstr) {
				t.Fatalf("unexpected block notice text (want %q): %s", wantSubstr, text)
			}
		}
	}
	if blockNotices != 1 {
		t.Fatalf("expected exactly 1 arteld block notice, got %d", blockNotices)
	}
}

func TestACPWorkerMissingModelOptionRepeatedFailureAcrossRestart(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, eventLog, w := setupMissingModelWorker(t, cli, "repeat-across-restart", "gemini-4-neon")
	clock := newACPTestClock()
	f.s.SetACPClock(clock.Now)
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 2 * time.Second, MaxDelay: 4 * time.Second})

	reqID := createRequestForMissingModelTest(t, f.s, p.ID, "Repeat missing model option across restart")
	wtDir := requestWorktreePath(w, reqID)

	stop1 := startWorkerRunner(t, w)
	waitForRoleBackoff(t, f.s, reqID, false, 1, clock)
	stop1()

	card := firstRequestCard(t, f.s, reqID)
	beforeRestartEvents := len(readMissingModelEvents(t, eventLog, reqID, card.ID))

	// Restart worker (runs RecoverACP); backoff deadline and missing-model counter must survive.
	stop2 := startWorkerRunner(t, w)
	clock.Advance(1 * time.Second)
	waitForRoleBackoff(t, f.s, reqID, false, 1, clock)
	if got := len(readMissingModelEvents(t, eventLog, reqID, card.ID)); got != beforeRestartEvents {
		t.Fatalf("retry fired before backoff deadline elapsed after restart: before=%d after=%d", beforeRestartEvents, got)
	}

	// Advance past 2s backoff -> attempt 2 runs session/new, fails again, and blocks immediately.
	clock.Advance(1500 * time.Millisecond)
	rep := waitForBlockedRequest(t, f.s, reqID, clock.Now)
	stop2()

	if rep.Reliability.AutomaticSetupRetries != 1 || rep.Reliability.BlockedTurns != 1 ||
		rep.Reliability.SetupOnlyAttempts != 2 || rep.Reliability.PromptedTurns != 3 ||
		rep.Reliability.ByRecoveryMode[store.ACPRecoveryModeSetupMissingModelRetry] != 1 {
		t.Fatalf("unexpected reliability after repeated missing-model failure: %+v", rep.Reliability)
	}

	devEvents := readMissingModelEvents(t, eventLog, reqID, card.ID)
	var sessCalls, prompts []missingModelEvent
	for _, ev := range devEvents {
		switch ev.Event {
		case "session_call":
			sessCalls = append(sessCalls, ev)
		case "prompt":
			prompts = append(prompts, ev)
		}
	}
	if len(prompts) != 1 || len(sessCalls) != 3 || sessCalls[1].Method != "session/load" || sessCalls[2].Method != "session/new" || sessCalls[2].PID == sessCalls[1].PID {
		t.Fatalf("expected 1 initial prompt, 1 failed load, 1 failed fresh new; got prompts=%+v sessCalls=%+v", prompts, sessCalls)
	}
	assertStaleGrantsRejected(t, cli, w.Endpoint, wtDir, "dev-repeat-stale.json")
	assertSingleArteldBlockNotice(t, f.s, reqID, "persisted after fresh-session retry (1 retry after 2 attempts)")

	// Restart again while blocked: must remain blocked without resetting retries or spawning adapter.
	clock.Advance(10 * time.Second)
	stop3 := startWorkerRunner(t, w)
	time.Sleep(250 * time.Millisecond)
	stop3()
	if got := len(readMissingModelEvents(t, eventLog, reqID, card.ID)); got != len(devEvents) {
		t.Fatalf("restart after block spawned unexpected adapter events: before=%d after=%d", len(devEvents), got)
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func runFirstRunMissingModelBlocksTest(t *testing.T, cli string) {
	f, p, baseSHA, eventLog, w := setupMissingModelWorker(t, cli, "first-run-missing", "gemini-4-neon")
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})
	reqID := createRequestForMissingModelTest(t, f.s, p.ID, "First run missing model option")
	stop := startWorkerRunner(t, w)
	rep := waitForBlockedRequest(t, f.s, reqID, nil)
	time.Sleep(150 * time.Millisecond)
	stop()
	if rep.Reliability.TotalTurns != 1 || rep.Reliability.AutomaticSetupRetries != 0 || rep.Reliability.BlockedTurns != 1 {
		t.Fatalf("first run must block with 0 retries: %+v", rep.Reliability)
	}
	for _, ev := range readMissingModelEvents(t, eventLog, reqID, "") {
		if ev.Event == "prompt" {
			t.Fatalf("first run unexpectedly prompted: %+v", ev)
		}
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func runChangedProfileMissingModelBlocksTest(t *testing.T, cli string) {
	f, p, baseSHA, eventLog, w := setupMissingModelWorker(t, cli, "changed-profile-missing", "gemini-4-neon")
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})

	reqID := createRequestForMissingModelTest(t, f.s, p.ID, "Changed profile missing model option")
	stop1 := startWorkerRunner(t, w)
	acpEventually(t, func() bool {
		turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqID})
		return err == nil && len(turns) == 2 && turns[0].Status == "closed" && turns[1].Status == "closed"
	})
	stop1()

	card := firstRequestCard(t, f.s, reqID)
	proj := w.Config.Projects[p.ID]
	proj.Developer.Model = "gemini-5-changed"
	proj.Developer.Command = append([]string(nil), proj.Developer.Command...)
	proj.Developer.Command[4] = "gemini-5-changed"
	w.Config.Projects[p.ID] = proj

	if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "message", RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{Recipient: card.ID, Text: "Continue with updated profile"}); err != nil {
		t.Fatal(err)
	}

	stop2 := startWorkerRunner(t, w)
	rep := waitForBlockedRequest(t, f.s, reqID, nil)
	time.Sleep(150 * time.Millisecond)
	stop2()
	if rep.Reliability.AutomaticSetupRetries != 0 || rep.Reliability.BlockedTurns != 1 {
		t.Fatalf("changed profile must block immediately with 0 retries: %+v", rep.Reliability)
	}
	var devSpawns int
	for _, ev := range readMissingModelEvents(t, eventLog, reqID, card.ID) {
		if ev.Event == "spawn" {
			devSpawns++
		}
	}
	if devSpawns != 2 {
		t.Fatalf("expected 1 initial + 1 blocked continuation spawn for changed profile, got %d", devSpawns)
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func runTempFailThenMissingModelRecoversTest(t *testing.T, cli string) {
	f, p, baseSHA, eventLog, w := setupMissingModelWorker(t, cli, "tempfail-then-missing", "gemini-4-neon")
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})
	reqID := createRequestForMissingModelTest(t, f.s, p.ID, "TempFail then missing model option")
	stop := startWorkerRunner(t, w)
	waitForRequestDone(t, f.s, reqID)
	stop()
	rep, err := f.s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Reliability.AutomaticSetupRetries != 2 || rep.Reliability.BlockedTurns != 0 ||
		rep.Reliability.ByFailureKind["init"] != 1 || rep.Reliability.ByFailureKind["config"] != 1 ||
		rep.Reliability.ByRecoveryMode[store.ACPRecoveryModeSetupRetry] != 1 ||
		rep.Reliability.ByRecoveryMode[store.ACPRecoveryModeSetupMissingModelRetry] != 1 {
		t.Fatalf("unexpected combined tempfail+missing-model metrics: %+v", rep.Reliability)
	}
	card := firstRequestCard(t, f.s, reqID)
	assertRoleRecoveredWithFreshSession(t, readMissingModelEvents(t, eventLog, reqID, card.ID), card.ID, 2)
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func runTempFailTwiceExhaustsBeforeMissingModelTest(t *testing.T, cli string) {
	f, p, baseSHA, _, w := setupMissingModelWorker(t, cli, "tempfail-twice-then-missing", "gemini-4-neon")
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})
	reqID := createRequestForMissingModelTest(t, f.s, p.ID, "TempFail twice then missing model option")
	stop := startWorkerRunner(t, w)
	rep := waitForBlockedRequest(t, f.s, reqID, nil)
	time.Sleep(150 * time.Millisecond)
	stop()
	if rep.Reliability.AutomaticSetupRetries != 2 || rep.Reliability.BlockedTurns != 1 ||
		rep.Reliability.SetupOnlyAttempts != 3 || rep.Reliability.ByFailureKind["init"] != 2 || rep.Reliability.ByFailureKind["config"] != 1 {
		t.Fatalf("expected immediate block when shared budget already exhausted by EX_TEMPFAIL: %+v", rep.Reliability)
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func runProfileChangedBetweenMissingModelRetryBlocksTest(t *testing.T, cli string) {
	f, p, baseSHA, eventLog, w := setupMissingModelWorker(t, cli, "missing-then-profile-b", "gemini-4-neon")
	clock := newACPTestClock()
	f.s.SetACPClock(clock.Now)
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 2 * time.Second, MaxDelay: 4 * time.Second})

	reqID := createRequestForMissingModelTest(t, f.s, p.ID, "Profile changed during pending missing-model retry")
	stop1 := startWorkerRunner(t, w)
	waitForRoleBackoff(t, f.s, reqID, false, 1, clock)
	stop1()

	card := firstRequestCard(t, f.s, reqID)
	beforeEvents := len(readMissingModelEvents(t, eventLog, reqID, card.ID))

	// Restart worker with healthy Profile B (different model -> different profile_key).
	proj := w.Config.Projects[p.ID]
	proj.Developer.Model = "gemini-5-changed"
	proj.Developer.Command = append([]string(nil), proj.Developer.Command...)
	proj.Developer.Command[4] = "gemini-5-changed"
	w.Config.Projects[p.ID] = proj

	stop2 := startWorkerRunner(t, w)
	clock.Advance(2 * time.Second)
	rep := waitForBlockedRequest(t, f.s, reqID, clock.Now)
	time.Sleep(150 * time.Millisecond)
	stop2()

	if got := len(readMissingModelEvents(t, eventLog, reqID, card.ID)); got != beforeEvents {
		t.Fatalf("profile B must never spawn on pending missing-model retry: before=%d after=%d", beforeEvents, got)
	}
	if rep.Reliability.AutomaticSetupRetries != 1 || rep.Reliability.BlockedTurns != 1 ||
		rep.Reliability.ByRecoveryMode[store.ACPRecoveryModeSetupMissingModelRetry] != 1 {
		t.Fatalf("unexpected reliability after profile change mid-backoff: %+v", rep.Reliability)
	}
	assertSingleArteldBlockNotice(t, f.s, reqID, "ACP profile changed before pending missing-model-option retry")

	// After explicit owner unblock, Profile B is allowed to run and finish cleanly.
	if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "message", RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{Recipient: card.ID, Text: "Approved switched profile B, continue"}); err != nil {
		t.Fatal(err)
	}
	stop3 := startWorkerRunner(t, w)
	waitForRequestDone(t, f.s, reqID)
	stop3()
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func runStandaloneTempFailAllowsProfileChangeTest(t *testing.T, cli string) {
	f, p, baseSHA, _, w := setupMissingModelWorker(t, cli, "tempfail-standalone-dev", "gemini-4-neon")
	clock := newACPTestClock()
	f.s.SetACPClock(clock.Now)
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 2 * time.Second, MaxDelay: 4 * time.Second})

	reqID := createRequestForMissingModelTest(t, f.s, p.ID, "Standalone EX_TEMPFAIL allows profile change")
	stop1 := startWorkerRunner(t, w)
	waitForRoleBackoff(t, f.s, reqID, false, 1, clock)
	stop1()

	proj := w.Config.Projects[p.ID]
	proj.Developer.Model = "gemini-5-changed"
	proj.Developer.Command = append([]string(nil), proj.Developer.Command...)
	proj.Developer.Command[4] = "gemini-5-changed"
	w.Config.Projects[p.ID] = proj

	stop2 := startWorkerRunner(t, w)
	clock.Advance(2 * time.Second)
	waitForRequestDone(t, f.s, reqID)
	stop2()
	assertNoBlocksOrArteldNotices(t, f.s, reqID)
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func runNoLoadTempFailConfigVsMissingModelDistinctTest(t *testing.T, cli string) {
	// 1) EX_TEMPFAIL on session/set_config_option without loadSession support -> automatic_setup_retry.
	f1, p1, base1, _, w1 := setupMissingModelWorker(t, cli, "no-load-tempfail-config", "gemini-4-neon")
	f1.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})
	req1 := createRequestForMissingModelTest(t, f1.s, p1.ID, "No-load EX_TEMPFAIL on set_config_option")
	stop1 := startWorkerRunner(t, w1)
	waitForRequestDone(t, f1.s, req1)
	stop1()
	rep1, err := f1.s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: req1})
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Reliability.ByFailureKind["config"] != 1 ||
		rep1.Reliability.ByRecoveryMode[store.ACPRecoveryModeSetupRetry] != 1 ||
		rep1.Reliability.ByRecoveryMode[store.ACPRecoveryModeSetupMissingModelRetry] != 0 ||
		rep1.Reliability.AutomaticSetupRetries != 1 || rep1.Reliability.FollowUpAfterSetupRetry != 1 {
		t.Fatalf("unexpected no-load EX_TEMPFAIL config diagnostics: %+v", rep1.Reliability)
	}
	assertMainRepoUntouched(t, p1.RootPath, base1)

	// 2) Clean session/new (no loadSession) missing model option on continuation -> automatic_setup_missing_model_retry.
	f2, p2, base2, _, w2 := setupMissingModelWorker(t, cli, "no-load-missing-model", "gemini-4-neon")
	f2.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})
	req2 := createRequestForMissingModelTest(t, f2.s, p2.ID, "No-load clean session/new missing model option")
	stop2 := startWorkerRunner(t, w2)
	waitForRequestDone(t, f2.s, req2)
	stop2()
	rep2, err := f2.s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: req2})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Reliability.ByFailureKind["config"] != 1 ||
		rep2.Reliability.ByRecoveryMode[store.ACPRecoveryModeSetupMissingModelRetry] != 1 ||
		rep2.Reliability.ByRecoveryMode[store.ACPRecoveryModeSetupRetry] != 0 ||
		rep2.Reliability.AutomaticSetupRetries != 1 || rep2.Reliability.FollowUpAfterSetupRetry != 1 {
		t.Fatalf("unexpected no-load missing-model diagnostics: %+v", rep2.Reliability)
	}
	assertMainRepoUntouched(t, p2.RootPath, base2)
}

func TestACPWorkerMissingModelFirstRunBlocksWithoutRetry(t *testing.T) {
	runFirstRunMissingModelBlocksTest(t, buildFixtureCLI(t))
}

func TestACPWorkerMissingModelChangedProfileBlocksWithoutRetry(t *testing.T) {
	runChangedProfileMissingModelBlocksTest(t, buildFixtureCLI(t))
}

func TestACPWorkerMissingModelProfileChangedBetweenRetryBlocks(t *testing.T) {
	runProfileChangedBetweenMissingModelRetryBlocksTest(t, buildFixtureCLI(t))
}

func TestACPWorkerMissingModelStandaloneTempFailAllowsProfileChange(t *testing.T) {
	runStandaloneTempFailAllowsProfileChangeTest(t, buildFixtureCLI(t))
}

func TestACPWorkerMissingModelNoLoadTempFailConfigDistinct(t *testing.T) {
	runNoLoadTempFailConfigVsMissingModelDistinctTest(t, buildFixtureCLI(t))
}

func TestACPWorkerMissingModelTempFailThenMissingModelRecoversInSharedBudget(t *testing.T) {
	runTempFailThenMissingModelRecoversTest(t, buildFixtureCLI(t))
}

func TestACPWorkerMissingModelTempFailTwiceExhaustsBudgetBeforeMissingModel(t *testing.T) {
	runTempFailTwiceExhaustsBeforeMissingModelTest(t, buildFixtureCLI(t))
}
