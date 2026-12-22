package app_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

func TestMain(m *testing.M) {
	acp.SupervisorEntrypoint()
	os.Exit(m.Run())
}

func acpEventually(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatal("timed out waiting for fixture assignment")
		}
	}
}

func buildFixtureCLI(t *testing.T) string {
	t.Helper()
	ctl := filepath.Join(t.TempDir(), "artelctl")
	// #nosec G204 -- Only build this repository's CLI to the private fixture directory.
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-tags", "artel_e2e", "-ldflags", "-X github.com/lllypuk/artel/internal/local.ownerLockBase="+filepath.Dir(ctl), "-o", ctl, "../../cmd/artelctl").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	return ctl
}

func serveACPFixture(t *testing.T, cli string, db *store.Store, token string, handler http.Handler) *local.DaemonRecord {
	t.Helper()
	instance, err := db.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	address := server.Listener.Addr().String()
	record, config, err := local.NewDaemonTLS(address, instance)
	if err != nil {
		t.Fatal(err)
	}
	server.TLS = config
	server.Config.Handler = api.Protect(token, address, handler, record)
	server.StartTLS()

	_, port, _ := strings.Cut(address, ":")
	dir := filepath.Join(local.OwnerDirectory(filepath.Dir(cli)), "fixtures", port)
	lock, err := local.AcquireOwner(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err = local.PublishDaemonRecord(dir, lock, record); err != nil {
		t.Fatal(err)
	}
	return &record
}

func TestACPWorkerInterruptedSubmissionAndUnsupportedProfile(t *testing.T) {
	ctl := buildFixtureCLI(t)
	for _, mode := range []string{"interrupt-result", "substitute", "deadline"} {
		t.Run(mode, func(t *testing.T) { exerciseWorker(t, mode, ctl) })
	}
}

func initFixtureGitRepo(t *testing.T, dir string) string {
	t.Helper()
	gitFixtureCmd(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixtureCmd(t, dir, "add", "base.txt")
	gitFixtureCmd(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
	return gitFixtureCmd(t, dir, "rev-parse", "HEAD")
}

func gitFixtureCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed local git command in temporary test directory.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupGitACPFixture(t *testing.T) (*fixture, domain.Project, string) {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repoDir := filepath.Join(base, "repo")
	for _, dir := range []string{dataDir, repoDir} {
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
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	f := &fixture{t: t, s: s, a: app.New(s), path: dbPath}
	baseSHA := initFixtureGitRepo(t, repoDir)
	p := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("Проект"), RootPath: ptr(repoDir)}))
	return f, p, baseSHA
}

func setupACPWorker(t *testing.T, mode, cli string) (*fixture, domain.Project, string, acp.Profile, acp.Profile, string, app.ACPWorkers) {
	t.Helper()
	f, p, baseSHA := setupGitACPFixture(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("../acp/testdata/agent.py")
	if err != nil {
		t.Fatal(err)
	}
	coord := acp.Profile{Command: []string{python, script, mode}, Home: t.TempDir(), Model: "gpt-6.2-astra", Level: &acp.Level{ID: "reasoning_effort", Value: "high"}}
	dev := acp.Profile{Command: []string{python, script, mode}, Home: t.TempDir(), Model: "gemini-pro-orchestrator-neon"}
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
	return f, p, baseSHA, coord, dev, owner, w
}

func requestWorktreePath(w app.ACPWorkers, requestID string) string {
	return filepath.Join(w.Paths.DataDir+".worktrees", requestID)
}

func assertMainRepoUntouched(t *testing.T, repoDir, wantHead string) {
	t.Helper()
	if got := gitFixtureCmd(t, repoDir, "rev-parse", "HEAD"); got != wantHead {
		t.Fatalf("main repo HEAD changed: got %s want %s", got, wantHead)
	}
	if status := gitFixtureCmd(t, repoDir, "status", "--porcelain"); status != "" {
		t.Fatalf("main repo has unexpected files or edits: %q", status)
	}
}

func exerciseWorker(t *testing.T, mode, cli string) {
	f, p, baseSHA, coord, dev, owner, w := setupACPWorker(t, mode, cli)
	if mode == "deadline" {
		w.Config.TurnTimeoutSeconds = 2
	}
	action := store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}
	created, err := f.s.MutateRequest(t.Context(), action, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "write a verified local fixture"})
	if err != nil {
		t.Fatal(err)
	}
	action.RequestID = decode[domain.Request](t, created).ID
	wtDir := requestWorktreePath(w, action.RequestID)
	run := func() func() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- w.Run(ctx); close(done) }()
		stop := func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		t.Cleanup(stop)
		return stop
	}
	stop := run()
	if mode == "deadline" {
		checkSetupDeadline(t, f, p, wtDir, w, action)
		assertMainRepoUntouched(t, p.RootPath, baseSHA)
		return
	}
	if mode == "substitute" {
		checkUnavailableModel(t, f, wtDir, action)
		assertMainRepoUntouched(t, p.RootPath, baseSHA)
		return
	}
	acpEventually(t, func() bool { _, e := os.Stat(filepath.Join(wtDir, "result-handed-off")); return e == nil })
	cardID := requireOpenDevTurn(t, f.s, action.RequestID)
	stop() // The adapter is paused after the durable revision and before its RPC response.
	run()
	action.Action = "show"
	acpEventually(t, func() bool {
		value, e := f.s.ReadRequest(t.Context(), action, store.RequestQuery{})
		if e != nil {
			t.Fatal(e)
		}
		r := value.(domain.Request)
		return r.State == "done" && r.Result != nil && r.Result.Verification == "read orchard from fixture-result.txt"
	})
	verifyInterruptedTurns(t, f.s, action.RequestID, cardID, p.RootPath, wtDir, w.Paths.DataDir, coord.Home, dev.Home, owner)
	data, e := os.ReadFile(filepath.Join(wtDir, "fixture-turns")) // #nosec G304 -- Temp worktree fixture.
	if e != nil {
		t.Fatal(e)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected five bounded turns, got %d", len(lines))
	}
	sessions := map[string]string{}
	for _, line := range lines {
		var turn [2]string
		if e = json.Unmarshal([]byte(line), &turn); e != nil {
			t.Fatal(e)
		}
		if prior := sessions[turn[0]]; prior != "" && prior != turn[1] {
			t.Fatal("assignment session changed")
		}
		sessions[turn[0]] = turn[1]
	}
	if len(sessions) != 2 {
		t.Fatal("missing participant")
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func checkSetupDeadline(t *testing.T, f *fixture, p domain.Project, wtDir string, w app.ACPWorkers, action store.RequestTarget) {
	t.Helper()
	acpEventually(t, func() bool { _, e := os.Stat(filepath.Join(wtDir, "setting-profile")); return e == nil })
	// Hold the store's single connection across the setup deadline, after
	// the adapter has negotiated its profile and can send its last reply.
	_, err := f.s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(*store.Snapshot) (store.Result, *store.Event, error) {
		if e := os.WriteFile(filepath.Join(wtDir, "continue-setup"), nil, 0o600); e != nil {
			return store.Result{}, nil, e
		}
		time.Sleep(2100 * time.Millisecond)
		return store.Result{}, nil, context.DeadlineExceeded
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	action.Action = "channel"
	acpEventually(t, func() bool {
		v, e := f.s.ReadRequest(t.Context(), action, store.RequestQuery{})
		if e != nil {
			t.Fatal(e)
		}
		items := v.(store.RequestPage).Items
		return len(items) == 1 && strings.Contains(string(items[0]), "timed out during prompt setup")
	})
	turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: action.RequestID})
	if err != nil || len(turns) != 1 || turns[0].Phase != "setup" || turns[0].Outcome == nil || *turns[0].Outcome != "timeout" || turns[0].FailureKind == nil || *turns[0].FailureKind != "timeout" || !turns[0].Blocked {
		t.Fatalf("expected setup timeout turn, got %+v %v", turns, err)
	}
	action.Action, action.RequestID = "create", ""
	created2, err := f.s.MutateRequest(t.Context(), action, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "serve another request after the timeout"})
	if err != nil {
		t.Fatal(err)
	}
	wt2 := requestWorktreePath(w, decode[domain.Request](t, created2).ID)
	acpEventually(t, func() bool { _, e := os.Stat(filepath.Join(wt2, "setting-profile")); return e == nil })
	if e := os.WriteFile(filepath.Join(wt2, "continue-setup"), nil, 0o600); e != nil {
		t.Fatal(e)
	}
	acpEventually(t, func() bool { _, e := os.Stat(filepath.Join(wt2, "fixture-turns")); return e == nil })
}

func checkUnavailableModel(t *testing.T, f *fixture, wtDir string, action store.RequestTarget) {
	t.Helper()
	action.Action = "channel"
	acpEventually(t, func() bool {
		value, e := f.s.ReadRequest(t.Context(), action, store.RequestQuery{})
		if e != nil {
			t.Fatal(e)
		}
		page := value.(store.RequestPage)
		return len(page.Items) == 1 && strings.Contains(string(page.Items[0]), "did not confirm configured model")
	})
	turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: action.RequestID})
	if err != nil || len(turns) != 1 || turns[0].Phase != "setup" || turns[0].Outcome == nil || *turns[0].Outcome != "failed_start" || turns[0].FailureKind == nil || *turns[0].FailureKind != "config" || !turns[0].Blocked {
		t.Fatalf("expected setup config failure turn, got %+v %v", turns, err)
	}
	if _, e := os.Stat(filepath.Join(wtDir, "fixture-turns")); !os.IsNotExist(e) {
		t.Fatal("profile substitution prompted")
	}
}

func assertNoTurnSecrets(t *testing.T, turns []store.ACPTurn, forbidden ...string) {
	t.Helper()
	raw, err := json.Marshal(turns)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("secret or path %q leaked into turn records", secret)
		}
	}
}

func waitForClosedTurns(t *testing.T, s *store.Store, requestID string, count int) []store.ACPTurn {
	t.Helper()
	var turns []store.ACPTurn
	acpEventually(t, func() bool {
		var err error
		turns, err = s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: requestID})
		if err != nil || len(turns) != count {
			return false
		}
		for _, turn := range turns {
			if turn.Status != "closed" {
				return false
			}
		}
		return true
	})
	return turns
}

func requireOpenDevTurn(t *testing.T, s *store.Store, requestID string) string {
	t.Helper()
	turns, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: requestID, Status: "open"})
	if err != nil || len(turns) != 1 || turns[0].Phase != "running" || turns[0].Role != "developer" || turns[0].CardID == nil {
		t.Fatalf("expected open running developer turn, got %+v %v", turns, err)
	}
	return *turns[0].CardID
}

func verifyTurnMetadata(t *testing.T, i int, turn store.ACPTurn, cardID string) {
	t.Helper()
	if i%2 == 0 {
		if turn.Role != domain.Coordinator || turn.CardID != nil || turn.ConfiguredModel == nil || *turn.ConfiguredModel != "gpt-6.2-astra" {
			t.Fatalf("turn %d unexpected coordinator turn: %+v", i, turn)
		}
		return
	}
	if turn.Role != "developer" || turn.CardID == nil || *turn.CardID != cardID || turn.ConfiguredModel == nil || *turn.ConfiguredModel != "gemini-pro-orchestrator-neon" || turn.ConfiguredLevelID != nil {
		t.Fatalf("turn %d unexpected developer turn: %+v", i, turn)
	}
}

func verifyInterruptedTurns(t *testing.T, s *store.Store, requestID, cardID string, forbidden ...string) {
	t.Helper()
	turns := waitForClosedTurns(t, s, requestID, 5)
	assertNoTurnSecrets(t, turns, forbidden...)
	for i, turn := range turns {
		verifyTurnMetadata(t, i, turn, cardID)
	}
	interrupted := turns[3]
	if interrupted.Outcome == nil || *interrupted.Outcome != "interrupted" || interrupted.FailureKind == nil || *interrupted.FailureKind != "daemon_restart" {
		t.Fatalf("unexpected interrupted turn 3 outcome: %+v", interrupted)
	}
	if interrupted.EndedAt != nil || interrupted.ReconciledAt == nil || interrupted.HandedOff != 2 || interrupted.Blocked {
		t.Fatalf("unexpected interrupted turn 3 state: %+v", interrupted)
	}
	if turns[4].Outcome == nil || *turns[4].Outcome != "completed" || turns[4].EndedAt == nil {
		t.Fatalf("unexpected final coordinator turn 4: %+v", turns[4])
	}
}

func assertCoordinatorUsageTurns(t *testing.T, turns []store.ACPTurn) {
	t.Helper()
	var total float64
	for _, i := range []int{0, 2, 4} {
		turn := turns[i]
		if turn.Adapter == nil || *turn.Adapter != acp.AdapterCodex || turn.AdapterVersion == nil || *turn.AdapterVersion != "2.13.0" {
			t.Fatalf("turn %d unexpected coordinator adapter: %+v", i, turn)
		}
		if turn.CardID != nil || turn.Usage.Cost == nil || turn.Usage.Cost.Currency != "USD" || turn.Usage.ModelCalls == nil {
			t.Fatalf("turn %d unexpected coordinator usage: %+v", i, turn)
		}
		total += turn.Usage.Cost.Amount
	}
	if math.Abs(total-0.35) > 1e-9 {
		t.Fatalf("expected nonduplicated coordinator total cost 0.35, got %.6f", total)
	}
	if turns[0].Usage.CachedReadTokens == nil || *turns[0].Usage.CachedReadTokens != 0 || turns[0].Usage.TotalTokens != nil {
		t.Fatalf("expected explicit 0 cachedReadTokens and nil totalTokens on turn 0: %+v", turns[0].Usage)
	}
}

func assertDeveloperUsageTurns(t *testing.T, turns []store.ACPTurn) {
	t.Helper()
	for _, i := range []int{1, 3} {
		turn := turns[i]
		if turn.Adapter == nil || *turn.Adapter != acp.AdapterAgy || turn.AdapterVersion == nil || *turn.AdapterVersion != "1.5.28" {
			t.Fatalf("turn %d unexpected developer adapter: %+v", i, turn)
		}
		if turn.CardID == nil || turn.Usage.Cost != nil || turn.Usage.ModelCalls != nil || turn.Usage.InputTokens == nil {
			t.Fatalf("turn %d unexpected developer usage: %+v", i, turn)
		}
	}
}

func TestACPWorkerPersistsNonduplicatedUsageAndSafeMetadata(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, coord, dev, owner, w := setupACPWorker(t, "pilot-usage", cli)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if e := <-done; e != nil {
			t.Error(e)
		}
	})
	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "verify reported usage"})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	wtDir := requestWorktreePath(w, reqID)
	turns := waitForClosedTurns(t, f.s, reqID, 5)
	assertNoTurnSecrets(t, turns, p.RootPath, wtDir, w.Paths.DataDir, coord.Home, dev.Home, owner)
	assertCoordinatorUsageTurns(t, turns)
	assertDeveloperUsageTurns(t, turns)
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func TestACPWorkerActivityIsBestEffort(t *testing.T) {
	cli := buildFixtureCLI(t)
	for _, scenario := range []string{"activity", "silent", "refused", "busy"} {
		t.Run(scenario, func(t *testing.T) {
			testACPWorkerActivity(t, cli, scenario)
		})
	}
}

func testACPWorkerActivity(t *testing.T, cli, scenario string) {
	t.Helper()
	mode := "activity-worker"
	if scenario == "silent" {
		mode = "activity-worker-silent"
	}
	f, p, _, _, _, _, w := setupACPWorker(t, mode, cli)
	if scenario == "refused" {
		rejectACPActivityWrites(t, f.path)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	created, err := f.s.MutateRequest(ctx, store.RequestTarget{Actor: domain.RequestOwner, Action: "create"},
		uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "Activity worker fixture"})
	if err != nil {
		t.Fatal(err)
	}
	req := decode[domain.Request](t, created)
	worktree := requestWorktreePath(w, req.ID)
	waitMarker := func(name string) {
		acpEventually(t, func() bool {
			_, err := os.Stat(filepath.Join(worktree, name))
			return err == nil
		})
	}
	mark := func(name string) {
		if err := os.WriteFile(filepath.Join(worktree, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	waitMarker("fixture-activity-ready")
	if scenario == "busy" {
		// Hold the same pool connection a worker would use to save its fact.
		// The adapter can finish sending its burst while the connection is held.
		_, err := f.s.Apply(ctx, store.Mutation{Key: uuid.NewV4().String()}, func(*store.Snapshot) (store.Result, *store.Event, error) {
			mark("fixture-activity-emit")
			waitMarker("fixture-activity-emitted")
			mark("fixture-activity-release")
			return store.Result{}, nil, context.Canceled
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	} else {
		mark("fixture-activity-emit")
		waitMarker("fixture-activity-emitted")
		if scenario == "activity" {
			acpEventually(t, func() bool {
				rep, err := f.s.Overview(ctx, store.OverviewQuery{})
				if err != nil || len(rep.OpenRequests) != 1 || rep.OpenRequests[0].Running == nil {
					return false
				}
				a := rep.OpenRequests[0].Running.LastActivity
				return a != nil && a.Kind == "read" && a.Status == "failed"
			})
		}
		mark("fixture-activity-release")
	}
	assertACPActivityWorkerOutcome(t, f.s, req.ID)
}

func rejectACPActivityWrites(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_test_activity BEFORE UPDATE OF activity_kind ON acp_turns
		BEGIN SELECT RAISE(ABORT, 'fixture-private-database-diagnostic'); END;`)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("install activity fault: %v %v", err, closeErr)
	}
}

func assertACPActivityWorkerOutcome(t *testing.T, s *store.Store, requestID string) {
	t.Helper()
	turn := waitForClosedTurns(t, s, requestID, 1)[0]
	if turn.Outcome == nil || *turn.Outcome != "stalled" || turn.FailureKind == nil || *turn.FailureKind != "no_handoff" ||
		turn.Usage.Cost == nil || turn.Usage.Cost.Amount != 0.27 || turn.Usage.Cost.Currency != "USD" {
		t.Fatalf("activity changed outcome or cost: %+v", turn)
	}
	notice := waitForChannelNotice(t, s, requestID, "turn ended without a recorded handoff")
	if strings.Contains(notice, "fixture-private") || strings.Contains(notice, "/fixture/private/path") {
		t.Fatal("activity leaked into the turn diagnostic")
	}
}

func startRequestViaStoreOrAPI(t *testing.T, w app.ACPWorkers, requestID string) domain.Request {
	t.Helper()
	res, err := w.Workspaces.MutateRequest(t.Context(), store.RequestTarget{
		Actor:     domain.Coordinator,
		Action:    "start",
		RequestID: requestID,
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	return decode[domain.Request](t, res)
}

func waitForRequestDone(t *testing.T, s *store.Store, requestID string) domain.Request {
	t.Helper()
	var req domain.Request
	acpEventually(t, func() bool {
		val, err := s.ReadRequest(t.Context(), store.RequestTarget{
			Actor:     domain.RequestOwner,
			Action:    "show",
			RequestID: requestID,
		}, store.RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		req = val.(domain.Request)
		return req.State == "done" && req.Result != nil
	})
	return req
}

func waitForChannelNotice(t *testing.T, s *store.Store, requestID, substr string) string {
	t.Helper()
	var msg string
	acpEventually(t, func() bool {
		val, err := s.ReadRequest(t.Context(), store.RequestTarget{
			Actor: domain.RequestOwner, Action: "channel", RequestID: requestID,
		}, store.RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		items := val.(store.RequestPage).Items
		if len(items) == 1 && strings.Contains(string(items[0]), substr) {
			msg = string(items[0])
			return true
		}
		return false
	})
	return msg
}

func assertSameRoleProfileKeys(t *testing.T, s *store.Store, reqA, reqB string) {
	t.Helper()
	turns1, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqA})
	if err != nil {
		t.Fatal(err)
	}
	turns2, err := s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqB})
	if err != nil {
		t.Fatal(err)
	}
	if *turns1[0].ProfileKey != *turns2[0].ProfileKey || *turns1[1].ProfileKey != *turns2[1].ProfileKey {
		t.Fatalf("profile_key split across worktrees: req1=(%v,%v) req2=(%v,%v)",
			*turns1[0].ProfileKey, *turns1[1].ProfileKey, *turns2[0].ProfileKey, *turns2[1].ProfileKey)
	}
}

func TestACPWorkerBlocksLostOrUnsafeWorkspaceWithoutBlockingPeerRequest(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, _, _, owner, w := setupACPWorker(t, "pilot", cli)

	// Configure a second non-Git project on the same worker set to verify unsafe roots block cleanly.
	nonGitRoot := t.TempDir()
	badProj := decode[domain.Project](t, f.run(app.Command{
		Action:   app.CreateProject,
		Name:     ptr("BadProject"),
		RootPath: &nonGitRoot,
	}))
	w.Config.Projects[badProj.ID] = w.Config.Projects[p.ID]

	createReq := func(projID, goal string) string {
		res, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
			Actor:  domain.RequestOwner,
			Action: "create",
		}, uuid.NewV4().String(), store.RequestInput{ProjectID: projID, Goal: goal})
		if err != nil {
			t.Fatal(err)
		}
		return decode[domain.Request](t, res).ID
	}

	reqLost := createReq(p.ID, "lost worktree request")
	startedLost := startRequestViaStoreOrAPI(t, w, reqLost)
	if startedLost.Workspace == nil {
		t.Fatalf("missing workspace after direct start: %+v", startedLost)
	}
	if err := os.RemoveAll(startedLost.Workspace.Path); err != nil {
		t.Fatal(err)
	}
	reqPeer := createReq(p.ID, "peer request should proceed")
	reqNonGit := createReq(badProj.ID, "non-git project blocks")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	// reqLost blocks with owner-visible cause and does not recreate its deleted worktree.
	lostMsg := waitForChannelNotice(t, f.s, reqLost, "request worktree is missing")
	for _, secret := range []string{p.RootPath, startedLost.Workspace.Path, w.Paths.DataDir, owner} {
		if strings.Contains(lostMsg, secret) {
			t.Fatalf("lost workspace notice leaked %q: %s", secret, lostMsg)
		}
	}
	if _, statErr := os.Stat(startedLost.Workspace.Path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("worker recreated deleted worktree: %v", statErr)
	}

	// reqNonGit also blocks cleanly with zero adapter spawns.
	waitForChannelNotice(t, f.s, reqNonGit, "not a valid git repository")
	if _, statErr := os.Stat(filepath.Join(nonGitRoot, "fixture-turns")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("non-git project spawned adapter: %v", statErr)
	}

	// Peer requests complete in distinct worktrees while sharing identical profile_key per role.
	donePeer := waitForRequestDone(t, f.s, reqPeer)
	reqPeer2 := createReq(p.ID, "second peer request")
	donePeer2 := waitForRequestDone(t, f.s, reqPeer2)
	if donePeer.Workspace == nil || donePeer2.Workspace == nil || donePeer.Workspace.Path == donePeer2.Workspace.Path {
		t.Fatalf("expected distinct worktree paths: %+v %+v", donePeer.Workspace, donePeer2.Workspace)
	}
	assertSameRoleProfileKeys(t, f.s, reqPeer, reqPeer2)
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func TestACPWorkerReusesDirectStartBindingWithoutRepinning(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, base1, _, _, _, w := setupACPWorker(t, "pilot", cli)

	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor:  domain.RequestOwner,
		Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "reuse direct start pin"})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	started := startRequestViaStoreOrAPI(t, w, reqID)
	if started.Workspace == nil || started.Workspace.BaseRevision != base1 {
		t.Fatalf("unexpected direct start workspace: %+v", started.Workspace)
	}

	// Advance the registered project root after direct start; ACP turns must keep base1.
	base2 := commitFile(t, p.RootPath, "later-main.txt", "main-only\n")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if runErr := <-done; runErr != nil {
			t.Error(runErr)
		}
	})

	finished := waitForRequestDone(t, f.s, reqID)
	if finished.Workspace == nil || finished.Workspace.BaseRevision != base1 {
		t.Fatalf("binding repinned away from base1: %+v", finished.Workspace)
	}
	if _, err := gitFixtureOutput(t, p.RootPath, "merge-base", "--is-ancestor", base1, finished.Result.Revision); err != nil {
		t.Fatalf("result %s does not descend from base1 %s: %v", finished.Result.Revision, base1, err)
	}
	if _, err := gitFixtureOutput(t, p.RootPath, "merge-base", "--is-ancestor", base2, finished.Result.Revision); err == nil {
		t.Fatalf("result %s unexpectedly includes later main commit %s", finished.Result.Revision, base2)
	}
	assertMainRepoUntouched(t, p.RootPath, base2)
}

func commitFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixtureCmd(t, dir, "add", name)
	gitFixtureCmd(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "advance main")
	return gitFixtureCmd(t, dir, "rev-parse", "HEAD")
}

func gitFixtureOutput(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	// #nosec G204 -- Fixed local git command in temporary test directory.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func assertStaleGrantsRejected(t *testing.T, cli, endpoint, wtDir string, names ...string) {
	t.Helper()
	for _, grantName := range names {
		grantPath := filepath.Join(wtDir, "stale-grants", grantName)
		if _, statErr := os.Stat(grantPath); statErr != nil {
			t.Fatalf("missing saved stale grant %s: %v", grantName, statErr)
		}
		// #nosec G204 -- Fixed local fixture artelctl binary and temp grant path.
		cmd := exec.CommandContext(t.Context(), cli, "requests", "show", "--endpoint", endpoint, "--agent-file", grantPath)
		out, runErr := cmd.CombinedOutput()
		if runErr == nil || !strings.Contains(string(out), "HTTP 401") {
			t.Fatalf("stale grant %s must be rejected with HTTP 401, got err=%v out=%s", grantName, runErr, string(out))
		}
	}
}

func assertNoWorkBlockedOrChannelNotices(t *testing.T, s *store.Store, reqID string) {
	t.Helper()
	evPage, err := s.RequestEvents(t.Context(), store.RequestEventQuery{RequestID: reqID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evPage.Events {
		if ev.Kind == domain.RequestEventWorkBlocked {
			t.Fatalf("unexpected work_blocked event during transient setup recovery: %+v", ev)
		}
	}
	chVal, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(chVal.(store.RequestPage).Items) != 0 {
		t.Fatalf("unexpected channel block notices: %+v", chVal)
	}
}

func assertRecoveryRequestMetrics(t *testing.T, s *store.Store, reqID string) {
	t.Helper()
	rep, err := s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	rel := rep.Reliability
	if rel.TotalTurns != 5 || rel.SetupOnlyAttempts != 2 || rel.PromptedTurns != 3 ||
		rel.AutomaticSetupRetries != 2 || rel.BlockedTurns != 0 ||
		rel.ByRecoveryMode[store.ACPRecoveryModeSetupRetry] != 2 ||
		rel.FollowUpAfterSetupRetry != 2 {
		t.Fatalf("unexpected recovery reliability metrics: %+v", rel)
	}
	if rep.Autonomy.CompletedWithoutRecordedOwnerHelp == nil || !*rep.Autonomy.CompletedWithoutRecordedOwnerHelp {
		t.Fatalf("expected completed_without_recorded_owner_help=true, got %+v", rep.Autonomy)
	}
}

func TestACPWorkerTransientSetupRecoveryBothRolesAndStaleGrantRejection(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, _, _, _, w := setupACPWorker(t, "setup-retry-once", cli)
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})

	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "recover setup for coordinator and developer"})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	wtDir := requestWorktreePath(w, reqID)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if runErr := <-done; runErr != nil {
			t.Error(runErr)
		}
	})

	finished := waitForRequestDone(t, f.s, reqID)
	if finished.Result == nil || !strings.Contains(finished.Result.Summary, "automatic setup recovery") {
		t.Fatalf("unexpected finished request: %+v", finished)
	}
	assertNoWorkBlockedOrChannelNotices(t, f.s, reqID)
	turnData, err := os.ReadFile(filepath.Join(wtDir, "fixture-turns")) // #nosec G304 -- Temp worktree fixture.
	if err != nil {
		t.Fatal(err)
	}
	if promptLines := strings.Split(strings.TrimSpace(string(turnData)), "\n"); len(promptLines) != 3 {
		t.Fatalf("expected exactly 3 prompted turns across request, got %d: %s", len(promptLines), string(turnData))
	}
	assertStaleGrantsRejected(t, cli, w.Endpoint, wtDir, "stale-grant-coordinator.json", "stale-grant-developer.json")
	assertRecoveryRequestMetrics(t, f.s, reqID)
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func TestACPWorkerPostPromptTimeoutNeverRetries(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, _, _, _, w := setupACPWorker(t, "hang", cli)
	w.Config.TurnTimeoutSeconds = 1
	f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})

	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "post-prompt timeout must never retry"})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	wtDir := requestWorktreePath(w, reqID)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if runErr := <-done; runErr != nil {
			t.Error(runErr)
		}
	})

	waitForChannelNotice(t, f.s, reqID, "turn outcome unknown")
	// Give the worker loop a short grace window to prove no retry fires after blocking.
	time.Sleep(200 * time.Millisecond)

	turnData, err := os.ReadFile(filepath.Join(wtDir, "fixture-turns")) // #nosec G304 -- Temp worktree fixture.
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(turnData)), "\n"); len(lines) != 1 {
		t.Fatalf("post-prompt timeout retried prompt! got %d lines: %s", len(lines), string(turnData))
	}
	rep, err := f.s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Reliability.TotalTurns != 1 || rep.Reliability.SetupOnlyAttempts != 0 || rep.Reliability.PromptedTurns != 1 ||
		rep.Reliability.AutomaticSetupRetries != 0 || rep.Reliability.BlockedTurns != 1 || rep.Reliability.Timeouts != 1 {
		t.Fatalf("unexpected post-prompt timeout reliability metrics: %+v", rep.Reliability)
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func TestACPWorkerEarlyNonTempFailExitBlocksImmediately(t *testing.T) {
	cli := buildFixtureCLI(t)
	for _, tc := range []struct {
		mode, wantReason string
	}{
		{"setup-exit1-init", "adapter exited with code 1 before prompt"},
		{"setup-exit78-init", "adapter exited with code 78 before prompt"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f, p, baseSHA, _, _, _, w := setupACPWorker(t, tc.mode, cli)
			f.s.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond})

			created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
				Actor: domain.RequestOwner, Action: "create",
			}, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "early permanent exit must block immediately"})
			if err != nil {
				t.Fatal(err)
			}
			reqID := decode[domain.Request](t, created).ID

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- w.Run(ctx); close(done) }()
			t.Cleanup(func() {
				cancel()
				if runErr := <-done; runErr != nil {
					t.Error(runErr)
				}
			})

			waitForChannelNotice(t, f.s, reqID, tc.wantReason)
			time.Sleep(150 * time.Millisecond)

			rep, err := f.s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: reqID})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Reliability.TotalTurns != 1 || rep.Reliability.SetupOnlyAttempts != 1 || rep.Reliability.PromptedTurns != 0 ||
				rep.Reliability.AutomaticSetupRetries != 0 || rep.Reliability.BlockedTurns != 1 {
				t.Fatalf("early permanent exit must block without retry: %+v", rep.Reliability)
			}
			assertMainRepoUntouched(t, p.RootPath, baseSHA)
		})
	}
}

// TestACPWorkersStandaloneRunReconcilesUnservicedEpicResearch verifies that
// standalone ACPWorkers.Run (with CleanupLock == nil) reconciles queued epic
// research against configured coordinator profiles rather than revmux reviews.
func TestACPWorkersStandaloneRunReconcilesUnservicedEpicResearch(t *testing.T) {
	f, pServiced, baseSHA := setupGitACPFixture(t)
	otherRepo := filepath.Join(t.TempDir(), "other-repo")
	if err := os.Mkdir(otherRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	otherSHA := initFixtureGitRepo(t, otherRepo)
	pUnserviced := decode[domain.Project](t, f.run(app.Command{Action: app.CreateProject, Name: ptr("Unserviced"), RootPath: ptr(otherRepo)}))

	enqueue := func(p domain.Project, sha string) string {
		t.Helper()
		gRes, err := f.s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
			ProjectID: p.ID, Brief: "Standalone worker reconcile",
		})
		if err != nil {
			t.Fatal(err)
		}
		var g domain.EpicGoal
		if err := json.Unmarshal(gRes.Body, &g); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, g.ID, uuid.NewV4().String(), store.EnqueueEpicResearchInput{
			ProjectID: p.ID, ExpectedVersion: 0, ProjectRoot: p.RootPath, RepoCommonDir: filepath.Join(p.RootPath, ".git"), BaseSHA: sha,
			Binding: store.EpicResearchBinding{Mode: "landlock", Fingerprint: strings.Repeat("a", 64)},
		}); err != nil {
			t.Fatal(err)
		}
		return g.ID
	}
	gServiced := enqueue(pServiced, baseSHA)
	gUnserviced := enqueue(pUnserviced, otherSHA)

	// Configure pServiced with coordinator profile ONLY (no revmux block); omit pUnserviced.
	cfg := acp.Config{
		Artelctl:           "/usr/bin/true",
		TurnTimeoutSeconds: 30,
		Projects: map[string]acp.Project{
			pServiced.ID: {
				Coordinator: acp.Profile{Command: []string{"/usr/bin/true"}, Home: t.TempDir(), Model: "m"},
				Developer:   acp.Profile{Command: []string{"/usr/bin/true"}, Home: t.TempDir(), Model: "m"},
			},
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	workers := app.ACPWorkers{
		Config:         cfg,
		Database:       f.s,
		Paths:          local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")},
		Endpoint:       "http://127.0.0.1:1",
		BackgroundWork: app.NewBackgroundOperations(),
	}
	done := make(chan error, 1)
	go func() { done <- workers.Run(ctx) }()
	acpEventually(t, func() bool {
		v, err := f.s.ReadEpicGoal(t.Context(), pUnserviced.ID, gUnserviced)
		return err == nil && v.Research != nil && v.Research.State == domain.EpicResearchFailed
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	vUn, err := f.s.ReadEpicGoal(t.Context(), pUnserviced.ID, gUnserviced)
	if err != nil || vUn.Research == nil || vUn.Research.State != domain.EpicResearchFailed || vUn.Research.ReasonCode != "coordinator_profile_not_configured" {
		t.Fatalf("unserviced research not reconciled in standalone Run: %+v err=%v", vUn.Research, err)
	}
	vSrv, err := f.s.ReadEpicGoal(t.Context(), pServiced.ID, gServiced)
	if err != nil || vSrv.Research == nil || vSrv.Research.State != domain.EpicResearchQueued {
		t.Fatalf("serviced coordinator-only research should remain queued until Task 3 handler connects: %+v err=%v", vSrv.Research, err)
	}
}
