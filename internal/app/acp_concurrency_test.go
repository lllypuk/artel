package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

const parallelFixtureAgent = `import json, os, subprocess, sys, time, uuid
from pathlib import Path

sync_dir = Path(sys.argv[1])
role = os.environ["ARTEL_ACP_PARTICIPANT"]
req_id = os.environ["ARTEL_ACP_REQUEST"]
model = "m-coord" if role == "coordinator" else "m-dev"
model_val = "other"
session_id = ""

def send(obj):
    print(json.dumps({"jsonrpc": "2.0", **obj}), flush=True)

def cli(*args):
    return json.loads(subprocess.check_output(
        [os.environ["ARTEL_ACP_CLI"], "requests", *args, "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"]],
        text=True, timeout=15,
    ))

def opts():
    return [{"id": "model", "type": "select", "currentValue": model_val,
             "options": [{"group": "m", "name": "M", "options": [{"value": model, "name": model}, {"value": "other", "name": "other"}]}]}]

for line in sys.stdin:
    call = json.loads(line)
    m, p = call["method"], call["params"]
    if m == "initialize":
        res = {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}}
    elif m in ("session/new", "session/load"):
        session_id = p.get("sessionId") or (role + "-" + str(uuid.uuid4()))
        res = {"sessionId": session_id, "configOptions": opts()} if m == "session/new" else {"configOptions": opts()}
    elif m == "session/set_config_option":
        model_val = p["value"]
        res = {"configOptions": opts()}
    elif m == "session/prompt":
        req = cli("show")
        goal = req["goal"]
        tag = goal.split(":", 1)[0]
        if role == "coordinator" and req["state"] == "todo":
            cli("start")
            (sync_dir / f"entered-{tag}").write_text(req_id, encoding="utf-8")
            gate = sync_dir / f"release-{tag}"
            deadline = time.monotonic() + 15
            while not gate.exists() and time.monotonic() < deadline:
                time.sleep(0.02)
            if tag == "A":
                cli("ask", "--question", "Pick A?", "--scope", "A", "--option", "x", "--option", "y", "--recommendation", "x")
            else:
                cli("add-card", "--title", f"Card {tag}")
        elif role == "coordinator":
            cards = cli("cards")["items"]
            if not cards:
                cli("add-card", "--title", f"Card {tag}")
            else:
                c = cards[0]
                if c["state"] == "review" and c.get("review_status") == "pending_review":
                    done = cli("move", "--card", c["id"], "--state", "review", "--review-action", "accept", "--expected-version", str(c["version"]), "--reason", "ok")
                    if req.get("review_required"):
                        cli("request-review", "--revision", c["revision"], "--verification", f"verified {tag}",
                            "--card-version", f"{c['id']}@{done['version']}")
                    else:
                        cli("close", "--revision", c["revision"], "--verification", f"verified {tag}",
                            "--summary", f"Closed {tag}", "--card-version", f"{c['id']}@{done['version']}")
                else:
                    cli("close", "--revision", c["revision"], "--verification", f"verified {tag}",
                        "--summary", f"Closed {tag} after review", "--card-version", f"{c['id']}@{c['version']}")
        else:
            c = cli("cards")["items"][0]
            mv = cli("move", "--card", role, "--state", "development", "--expected-version", str(c["version"]))
            Path("shared.txt").write_text(f"base\n{tag}\n", encoding="utf-8")
            subprocess.run(["git", "add", "shared.txt"], check=True)
            subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                            "commit", "-qm", f"commit {tag}", "--", "shared.txt"], check=True)
            rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
            cli("move", "--card", role, "--state", "review", "--expected-version", str(mv["version"]), "--revision", rev)
        res = {"stopReason": "end_turn"}
    else:
        raise ValueError(m)
    send({"id": call["id"], "result": res})
`

type timedSpan struct {
	start, end time.Time
	kind       string
}

func writeParallelFixtureScript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "parallel_agent.py")
	if err := os.WriteFile(path, []byte(parallelFixtureAgent), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustMutateReq(t *testing.T, s *store.Store, projectID, goal string) store.Result {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projectID, Goal: goal, ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func startParallelWorkers(t *testing.T, w app.ACPWorkers) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("worker shutdown timed out")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func waitRequestsDone(t *testing.T, s *store.Store, projectID string, reqIDs ...string) {
	t.Helper()
	for _, id := range reqIDs {
		acpEventually(t, func() bool {
			val, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: id}, store.RequestQuery{})
			if err != nil {
				t.Fatal(err)
			}
			return val.(domain.Request).State == "done"
		})
	}
	acpEventually(t, func() bool {
		rep, err := s.ProjectMetrics(t.Context(), store.ProjectMetricsQuery{ProjectID: projectID})
		if err != nil {
			t.Fatal(err)
		}
		return rep.Live.Counts.RunningAssignments == 0
	})
}

func waitAndAnswerSingleDecision(t *testing.T, s *store.Store, reqID, choice string) {
	t.Helper()
	var decID string
	acpEventually(t, func() bool {
		val, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "decisions", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		items := val.(store.RequestPage).Items
		if len(items) != 1 {
			return false
		}
		var d domain.RequestDecision
		if err := json.Unmarshal(items[0], &d); err != nil {
			t.Fatal(err)
		}
		decID = d.ID
		return true
	})
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.RequestOwner, DecisionID: decID, Action: "answer",
	}, uuid.NewV4().String(), store.RequestInput{Choice: choice}); err != nil {
		t.Fatal(err)
	}
}

func assertSpansDisjoint(t *testing.T, spans []timedSpan) {
	t.Helper()
	for i := range spans {
		for j := i + 1; j < len(spans); j++ {
			a, b := spans[i], spans[j]
			if a.start.Before(b.end) && b.start.Before(a.end) {
				t.Fatalf("limit=1 overlap detected between %s [%v,%v] and %s [%v,%v]", a.kind, a.start, a.end, b.kind, b.start, b.end)
			}
		}
	}
}

func newParallelWorkerHarness(t *testing.T, f *fixture, cfg acp.Config, owner string) app.ACPWorkers {
	t.Helper()
	dataDir := filepath.Dir(f.path)
	tokenFile := filepath.Join(t.TempDir(), "owner.token")
	forbidden := app.WorkspaceForbiddenRoots(local.Paths{DataDir: dataDir, TokenFile: tokenFile}, "inst", cfg)
	workspaces := app.NewRequestWorkspaces(f.s, dataDir, forbidden...)
	workspaces.SetReviewPolicies(app.ReviewPoliciesFromACP(cfg))
	record := serveACPFixture(t, cfg.Artelctl, f.s, owner, api.New(t.Context(), f.s, api.WithRequestWorkspaces(workspaces)))
	return app.ACPWorkers{
		Config:     cfg,
		Database:   f.s,
		Paths:      local.Paths{DataDir: dataDir, TokenFile: tokenFile},
		OwnerToken: owner,
		Endpoint:   record.Endpoint,
		Daemon:     record,
		Workspaces: workspaces,
	}
}

func touchGateFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func assertSharedTextResults(t *testing.T, s *store.Store, repoRoot string, byTag map[string]string) {
	t.Helper()
	for tag, id := range byTag {
		val, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: id}, store.RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		req := val.(domain.Request)
		if req.Result == nil || gitFixtureCmd(t, repoRoot, "show", req.Result.Revision+":shared.txt") != "base\n"+tag {
			t.Fatalf("unexpected result for %s: %+v", tag, req.Result)
		}
	}
}

func TestACPWorkersParallelProjectConcurrencyAndMetrics(t *testing.T) {
	cli := buildFixtureCLI(t)
	script := writeParallelFixtureScript(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	f, p, baseSHA := setupGitACPFixture(t)
	syncDir := t.TempDir()
	coord := acp.Profile{Command: []string{python, "-B", script, syncDir}, Home: t.TempDir(), Model: "m-coord"}
	dev := acp.Profile{Command: []string{python, "-B", script, syncDir}, Home: t.TempDir(), Model: "m-dev"}
	w := newParallelWorkerHarness(t, f, acp.Config{
		Artelctl:           cli,
		TurnTimeoutSeconds: 30,
		Projects:           map[string]acp.Project{p.ID: {Coordinator: coord, Developer: dev, MaxConcurrentRequests: 2}},
	}, "parallel-fixture-owner")

	reqA := decode[domain.Request](t, mustMutateReq(t, f.s, p.ID, "A: parallel first")).ID
	reqB := decode[domain.Request](t, mustMutateReq(t, f.s, p.ID, "B: parallel second")).ID
	reqC := decode[domain.Request](t, mustMutateReq(t, f.s, p.ID, "C: parallel third")).ID
	startParallelWorkers(t, w)

	acpEventually(t, func() bool {
		_, errA := os.Stat(filepath.Join(syncDir, "entered-A"))
		_, errB := os.Stat(filepath.Join(syncDir, "entered-B"))
		return errA == nil && errB == nil
	})
	if _, err := os.Stat(filepath.Join(syncDir, "entered-C")); !os.IsNotExist(err) {
		t.Fatal("reqC started while 2 slots were already occupied")
	}

	liveReport, err := f.s.ProjectMetrics(t.Context(), store.ProjectMetricsQuery{ProjectID: p.ID})
	if err != nil || liveReport.Live.Counts.RunningAssignments != 2 || liveReport.Live.Counts.QueuedAssignments != 1 {
		t.Fatalf("expected 2 running + 1 queued, got %+v err=%v", liveReport.Live.Counts, err)
	}

	time.Sleep(120 * time.Millisecond)
	touchGateFiles(t, syncDir, "release-A")
	acpEventually(t, func() bool { _, e := os.Stat(filepath.Join(syncDir, "entered-C")); return e == nil })
	liveWithC, err := f.s.ProjectMetrics(t.Context(), store.ProjectMetricsQuery{ProjectID: p.ID})
	if err != nil || liveWithC.Live.Counts.RunningAssignments != 2 || liveWithC.Live.Counts.WaitingForOwnerRequests != 1 {
		t.Fatalf("expected B+C running and A waiting for owner, got %+v err=%v", liveWithC.Live.Counts, err)
	}

	touchGateFiles(t, syncDir, "release-B", "release-C")
	waitAndAnswerSingleDecision(t, f.s, reqA, "y")
	waitRequestsDone(t, f.s, p.ID, reqA, reqB, reqC)

	finalReport, err := f.s.ProjectMetrics(t.Context(), store.ProjectMetricsQuery{ProjectID: p.ID})
	if err != nil || finalReport.Effort.Total.TotalMS == nil || finalReport.Effort.Total.WallClockActiveMS == nil ||
		*finalReport.Effort.Total.TotalMS <= *finalReport.Effort.Total.WallClockActiveMS {
		t.Fatalf("expected overlapping turns (total_ms > wall_clock_active_ms), got %+v err=%v", finalReport.Effort.Total, err)
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
	assertSharedTextResults(t, f.s, p.RootPath, map[string]string{"A": reqA, "B": reqB, "C": reqC})
}

func TestACPWorkersLimitOneSerializesACPAndRevmux(t *testing.T) {
	cli := buildFixtureCLI(t)
	script := writeParallelFixtureScript(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	f, p, baseSHA := setupGitACPFixture(t)
	if _, err := f.s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		snap.Projects[0].ReviewMode = domain.ReviewModeRevmux
		snap.Projects[0].Version++
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{
			Action: "project.edit", ProjectID: p.ID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Changes: []store.Change{},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	syncDir := t.TempDir()
	for _, tag := range []string{"B", "C"} {
		if err := os.WriteFile(filepath.Join(syncDir, "release-"+tag), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var reviewSpans []timedSpan
	t.Cleanup(app.SetRunRevmuxForTest(func(_ context.Context, _ revmuxrun.Config, _ revmuxrun.RunInput) revmuxrun.RunResult {
		start := time.Now().UTC()
		time.Sleep(80 * time.Millisecond)
		end := time.Now().UTC()
		mu.Lock()
		reviewSpans = append(reviewSpans, timedSpan{start: start, end: end, kind: "review"})
		mu.Unlock()
		return revmuxrun.RunResult{
			Outcome:    revmuxrun.OutcomePassed,
			ExitCode:   0,
			GatePassed: true,
			Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
			Findings:   []domain.RequestReviewFinding{},
		}
	}))

	coord := acp.Profile{Command: []string{python, "-B", script, syncDir}, Home: t.TempDir(), Model: "m-coord"}
	dev := acp.Profile{Command: []string{python, "-B", script, syncDir}, Home: t.TempDir(), Model: "m-dev"}
	revCfg := &acp.ReviewConfig{
		Binary: "/bin/true", ConfigDir: t.TempDir(), Home: t.TempDir(),
		TimeoutSeconds: 10, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3, CodexSandbox: "read-only",
	}
	w := newParallelWorkerHarness(t, f, acp.Config{
		Artelctl:           cli,
		TurnTimeoutSeconds: 30,
		Projects:           map[string]acp.Project{p.ID: {Coordinator: coord, Developer: dev, Review: revCfg}},
	}, "serial-fixture-owner")

	req1 := decode[domain.Request](t, mustMutateReq(t, f.s, p.ID, "B: serial revmux 1")).ID
	req2 := decode[domain.Request](t, mustMutateReq(t, f.s, p.ID, "C: serial revmux 2")).ID
	stop := startParallelWorkers(t, w)
	waitRequestsDone(t, f.s, p.ID, req1, req2)
	stop()

	turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{ProjectID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	all := append([]timedSpan{}, reviewSpans...)
	mu.Unlock()
	if len(all) != 2 {
		t.Fatalf("expected 2 review runs, got %d", len(all))
	}
	for _, tr := range turns {
		if tr.EndedAt == nil {
			t.Fatalf("unexpected open turn: %+v", tr)
		}
		s, err1 := time.Parse(time.RFC3339Nano, tr.ClaimedAt)
		e, err2 := time.Parse(time.RFC3339Nano, *tr.EndedAt)
		if err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		all = append(all, timedSpan{start: s, end: e, kind: "acp:" + tr.RequestID})
	}
	assertSpansDisjoint(t, all)

	report, err := f.s.ProjectMetrics(t.Context(), store.ProjectMetricsQuery{ProjectID: p.ID})
	if err != nil || report.Effort.Total.TotalMS == nil || report.Effort.Total.WallClockActiveMS == nil ||
		*report.Effort.Total.TotalMS != *report.Effort.Total.WallClockActiveMS {
		t.Fatalf("expected non-overlapping effort under limit=1, got %+v err=%v", report.Effort.Total, err)
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func TestACPWorkersDistinctProjectsStillRunInParallel(t *testing.T) {
	cli := buildFixtureCLI(t)
	script := writeParallelFixtureScript(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	f, p1, base1 := setupGitACPFixture(t)
	repo2 := filepath.Join(t.TempDir(), "repo2")
	if err := os.Mkdir(repo2, 0o700); err != nil {
		t.Fatal(err)
	}
	base2 := initFixtureGitRepo(t, repo2)
	p2 := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("Проект 2"), RootPath: ptr(repo2)}))

	syncDir := t.TempDir()
	coord := acp.Profile{Command: []string{python, "-B", script, syncDir}, Home: t.TempDir(), Model: "m-coord"}
	dev := acp.Profile{Command: []string{python, "-B", script, syncDir}, Home: t.TempDir(), Model: "m-dev"}
	w := newParallelWorkerHarness(t, f, acp.Config{
		Artelctl:           cli,
		TurnTimeoutSeconds: 30,
		Projects: map[string]acp.Project{
			p1.ID: {Coordinator: coord, Developer: dev},
			p2.ID: {Coordinator: coord, Developer: dev},
		},
	}, "inter-project-owner")

	req1 := decode[domain.Request](t, mustMutateReq(t, f.s, p1.ID, "B: project 1")).ID
	req2 := decode[domain.Request](t, mustMutateReq(t, f.s, p2.ID, "C: project 2")).ID
	startParallelWorkers(t, w)

	acpEventually(t, func() bool {
		_, errB := os.Stat(filepath.Join(syncDir, "entered-B"))
		_, errC := os.Stat(filepath.Join(syncDir, "entered-C"))
		return errB == nil && errC == nil
	})
	for _, name := range []string{"release-B", "release-C"} {
		if err := os.WriteFile(filepath.Join(syncDir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	waitRequestsDone(t, f.s, p1.ID, req1)
	waitRequestsDone(t, f.s, p2.ID, req2)
	if !strings.HasPrefix(gitFixtureCmd(t, p1.RootPath, "rev-parse", "HEAD"), base1) ||
		!strings.HasPrefix(gitFixtureCmd(t, p2.RootPath, "rev-parse", "HEAD"), base2) {
		t.Fatal("main repos modified")
	}
}

func prepareRequestForManualReview(t *testing.T, f *fixture, w app.ACPWorkers, projID, repoRoot string) (reqID, cardID, headRev string) {
	t.Helper()
	if _, err := f.s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		snap.Projects[0].ReviewMode = domain.ReviewModeRevmux
		snap.Projects[0].Version++
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{
			Action: "project.edit", ProjectID: projID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Changes: []store.Change{},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	reqID = decode[domain.Request](t, mustMutateReq(t, f.s, projID, "Setup fence revmux request")).ID
	if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "start",
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	verified, err := w.Workspaces.Prepare(t.Context(), reqID, repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verified.Binding.WorktreePath, "shared.txt"), []byte("base\nfence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixtureCmd(t, verified.Binding.WorktreePath, "add", "shared.txt")
	gitFixtureCmd(t, verified.Binding.WorktreePath, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fence commit", "--", "shared.txt")
	headRev = gitFixtureCmd(t, verified.Binding.WorktreePath, "rev-parse", "HEAD")

	cardRes, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "add-card",
	}, uuid.NewV4().String(), store.RequestInput{Title: "Fence card"})
	if err != nil {
		t.Fatal(err)
	}
	card := decode[domain.RequestCard](t, cardRes)
	for _, step := range []struct {
		actor string
		in    store.RequestInput
	}{
		{card.ID, store.RequestInput{State: "development", ExpectedVersion: 1}},
		{card.ID, store.RequestInput{State: "review", ExpectedVersion: 2, Revision: headRev}},
		{domain.Coordinator, store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "checked"}},
	} {
		if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqID, Actor: step.actor, CardID: card.ID, Action: "move",
		}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatal(err)
		}
	}
	return reqID, card.ID, headRev
}

func queueManualRevmuxReview(t *testing.T, s *store.Store, reqID, cardID, headRev string) {
	t.Helper()
	if _, err := s.MutateRequestVerified(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: headRev, Verification: "verified", CardVersions: []string{cardID + "@4"},
	}, &store.RequestCommitGuard{
		ReviewPolicy: &store.ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3},
	}); err != nil {
		t.Fatalf("queue manual request-review: %v", err)
	}
}

func newSetupFenceWorker(t *testing.T, cli string) (*fixture, domain.Project, app.ACPWorkers) {
	t.Helper()
	f, p, _ := setupGitACPFixture(t)
	coord := acp.Profile{Command: []string{"/bin/true"}, Home: t.TempDir(), Model: "m-coord"}
	dev := acp.Profile{Command: []string{"/bin/true"}, Home: t.TempDir(), Model: "m-dev"}
	revCfg := &acp.ReviewConfig{
		Binary: "/bin/true", ConfigDir: t.TempDir(), Home: t.TempDir(),
		TimeoutSeconds: 10, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3, CodexSandbox: "read-only",
	}
	w := newParallelWorkerHarness(t, f, acp.Config{
		Artelctl:           cli,
		TurnTimeoutSeconds: 30,
		Projects:           map[string]acp.Project{p.ID: {Coordinator: coord, Developer: dev, Review: revCfg, MaxConcurrentRequests: 2}},
	}, "setup-fence-owner")
	return f, p, w
}

func waitFenceSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func TestACPWorkersHoldsSetupClaimUntilCleanupBeforeRevmux(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, w := newSetupFenceWorker(t, cli)
	reqID, cardID, headRev := prepareRequestForManualReview(t, f, w, p.ID, p.RootPath)

	var revmuxStarted atomic.Bool
	revmuxDone := make(chan struct{})
	t.Cleanup(app.SetRunRevmuxForTest(func(_ context.Context, _ revmuxrun.Config, _ revmuxrun.RunInput) revmuxrun.RunResult {
		revmuxStarted.Store(true)
		defer close(revmuxDone)
		return revmuxrun.RunResult{
			Outcome:    revmuxrun.OutcomePassed,
			ExitCode:   0,
			GatePassed: true,
			Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
			Findings:   []domain.RequestReviewFinding{},
		}
	}))

	setupEntered := make(chan struct{})
	reviewQueued := make(chan struct{})
	beforePromptReturned := make(chan struct{})
	allowCleanupFinish := make(chan struct{})
	var acpCalls atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if acpCalls.Add(1) == 1 {
			close(setupEntered)
			select {
			case <-reviewQueued:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
			err := turn.BeforePrompt("sess-1", acp.SessionInfo{Adapter: ptr("agy"), AdapterVersion: ptr("1.0"), SessionReused: false})
			close(beforePromptReturned)
			select {
			case <-allowCleanupFinish:
			case <-ctx.Done():
				return acp.TurnObservation{}, ctx.Err()
			}
			return acp.TurnObservation{SessionInfo: acp.SessionInfo{Adapter: ptr("agy"), AdapterVersion: ptr("1.0")}}, err
		}
		// Post-review wake: start prompt and finish cleanly with an owner message.
		if err := turn.BeforePrompt("sess-2", acp.SessionInfo{Adapter: ptr("agy"), AdapterVersion: ptr("1.0")}); err != nil {
			return acp.TurnObservation{}, err
		}
		_, _ = f.s.MutateRequest(ctx, store.RequestTarget{
			RequestID: turn.RequestID, Actor: domain.Coordinator, Action: "message",
		}, uuid.NewV4().String(), store.RequestInput{Recipient: domain.RequestOwner, Text: "review checked"})
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, nil
	}))

	stop := startParallelWorkers(t, w)
	waitFenceSignal(t, setupEntered, "setupEntered")
	queueManualRevmuxReview(t, f.s, reqID, cardID, headRev)
	close(reviewQueued)
	waitFenceSignal(t, beforePromptReturned, "beforePromptReturned")

	// Worker slot 2 polls every 250ms; while cleanup is still running, revmux MUST NOT start and setup turn stays open.
	time.Sleep(350 * time.Millisecond)
	if revmuxStarted.Load() {
		t.Fatal("revmux started before adapter cleanup completed after ErrACPNoLongerReady")
	}
	turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqID})
	if err != nil || len(turns) != 1 || turns[0].Status != "open" || turns[0].Phase != "setup" {
		t.Fatalf("expected setup claim held open during cleanup, got %+v err=%v", turns, err)
	}

	// Finish cleanup -> ReleaseACPSetup runs once -> revmux is claimed and completes.
	close(allowCleanupFinish)
	waitFenceSignal(t, revmuxDone, "revmux after setup cleanup")
	acpEventually(t, func() bool {
		revs, err := f.s.ListRequestReviews(t.Context(), reqID)
		return err == nil && len(revs) == 1 && revs[0].State == domain.RequestReviewPassed
	})
	stop()

	rep, err := f.s.AgentMetrics(t.Context(), store.AgentMetricsQuery{RequestID: reqID})
	if err != nil || rep.Totals.Reliability.ReleasedTurns != 1 || rep.Totals.Reliability.ByFailureKind["no_longer_ready"] != 1 {
		t.Fatalf("expected exactly one released no_longer_ready turn, got %+v err=%v", rep.Totals.Reliability, err)
	}
}

func TestACPWorkersCleanupPendingKeepsSetupClaimFenced(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, w := newSetupFenceWorker(t, cli)
	reqID, cardID, headRev := prepareRequestForManualReview(t, f, w, p.ID, p.RootPath)

	var revmuxStarted atomic.Bool
	t.Cleanup(app.SetRunRevmuxForTest(func(_ context.Context, _ revmuxrun.Config, _ revmuxrun.RunInput) revmuxrun.RunResult {
		revmuxStarted.Store(true)
		return revmuxrun.RunResult{Outcome: revmuxrun.OutcomePassed, GatePassed: true}
	}))

	setupEntered := make(chan struct{})
	reviewQueued := make(chan struct{})
	t.Cleanup(app.SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		close(setupEntered)
		select {
		case <-reviewQueued:
		case <-ctx.Done():
			return acp.TurnObservation{}, ctx.Err()
		}
		_ = turn.BeforePrompt("sess-1", acp.SessionInfo{Adapter: ptr("agy"), AdapterVersion: ptr("1.0")})
		return acp.TurnObservation{}, acp.ErrCleanupPending
	}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- w.Run(ctx) }()

	waitFenceSignal(t, setupEntered, "setupEntered")
	queueManualRevmuxReview(t, f.s, reqID, cardID, headRev)
	close(reviewQueued)

	var runErr error
	select {
	case runErr = <-runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for ACPWorkers.Run to abort on ErrCleanupPending")
	}
	if !errors.Is(runErr, acp.ErrCleanupPending) {
		t.Fatalf("expected ErrCleanupPending, got %v", runErr)
	}
	if revmuxStarted.Load() {
		t.Fatal("revmux started despite ErrCleanupPending")
	}
	turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqID})
	if err != nil || len(turns) != 1 || turns[0].Status != "open" || turns[0].Phase != "setup" {
		t.Fatalf("expected setup turn to remain open/fenced on ErrCleanupPending, got %+v err=%v", turns, err)
	}
	if work, err := f.s.ClaimProjectWork(t.Context(), p.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 3}); err != nil || work != nil {
		t.Fatalf("expected fenced setup claim to keep blocking revmux, got %+v err=%v", work, err)
	}
	// Existing startup recovery policy reconciles the fenced setup claim safely.
	if err := f.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	work, err := f.s.ClaimProjectWork(t.Context(), p.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 3})
	if err != nil || work == nil || work.Review == nil || work.Review.Review.RequestID != reqID {
		t.Fatalf("expected pending revmux review claimable after RecoverACP, got %+v err=%v", work, err)
	}
}
